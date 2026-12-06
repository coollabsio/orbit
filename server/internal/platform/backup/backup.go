// Package backup makes, lists, verifies and restores Orbit backups in one on-disk and S3 format, which backups
// written by older servers (Orbit 0.5.1 and earlier) also use, so they still restore: a snapshot directory
// with manifest.json, the database (an SQLite file, or zstd-compressed COPY files of Postgres) and the attachment
// files, every file encrypted with the backup's own key when the server has an app key (crypto.go).
package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

const (
	databaseFile = "database.sqlite"
	// VACUUM INTO writes here before the file is encrypted into databaseFile.
	plainDatabaseFile = ".database.sqlite.plain"
	manifestFile      = "manifest.json"
	// Snapshots fetched from S3 for verify, download or restore.
	downloadsDirectory = "downloads"
	downloadCache      = time.Hour
	// VerifiedSnapshot checks a snapshot's hashes again after this long.
	verifiedFor = 10 * time.Minute
	// Retention keeps up to this many snapshots from the last day, so a manual or hourly backup does not replace
	// an earlier one from the same day.
	recentSnapshots = 24
	recentMillis    = 24 * 60 * 60 * 1000
)

// Kind of a snapshot: a regular one, or the one made before a destructive migration.
type BackupKind string

const (
	Snapshot     BackupKind = "snapshot"
	PreMigration BackupKind = "pre_migration"
)

// debugName is the name of the kind that `orbit backup list` prints.
func (k BackupKind) debugName() string {
	if k == PreMigration {
		return "PreMigration"
	}
	return "Snapshot"
}

type File struct {
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	ByteSize uint64 `json:"byte_size"`
}

// Database is what a snapshot holds: an SQLite file, or the COPY rows of a Postgres database. Manifests written
// before Postgres support have no such field and are SQLite.
type Database string

const (
	SqliteDatabase   Database = "sqlite"
	PostgresDatabase Database = "postgres"
)

func databaseOf(backend db.Backend) Database {
	if backend == db.Postgres {
		return PostgresDatabase
	}
	return SqliteDatabase
}

// debugName is the name of the database that `orbit backup list` prints.
func (d Database) debugName() string {
	if d == PostgresDatabase {
		return "Postgres"
	}
	return "Sqlite"
}

type Manifest struct {
	ID                 string      `json:"id"`
	CreatedAt          int64       `json:"created_at"`
	Kind               BackupKind  `json:"kind"`
	SchemaVersion      int64       `json:"schema_version"`
	ApplicationVersion string      `json:"application_version"`
	Database           Database    `json:"database"`
	Files              []File      `json:"files"`
	Encryption         *Encryption `json:"encryption,omitempty"`
}

// UnmarshalJSON defaults the database to SQLite and refuses unknown kinds and databases.
func (m *Manifest) UnmarshalJSON(data []byte) error {
	type plain Manifest
	parsed := plain{Database: SqliteDatabase}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	if parsed.Kind != Snapshot && parsed.Kind != PreMigration {
		return fmt.Errorf("unknown variant `%s`, expected `snapshot` or `pre_migration`", parsed.Kind)
	}
	if parsed.Database != SqliteDatabase && parsed.Database != PostgresDatabase {
		return fmt.Errorf("unknown variant `%s`, expected `sqlite` or `postgres`", parsed.Database)
	}
	if parsed.Files == nil {
		return errors.New("missing field `files`")
	}
	*m = Manifest(parsed)
	return nil
}

// Encryption: every file of an encrypted snapshot is encrypted with the backup's own random key, which is sealed
// with the app key. The manifest itself stays plaintext, so backups are listed and verified without the key.
type Encryption struct {
	Algorithm string `json:"algorithm"`
	KeySealed string `json:"key_sealed"`
}

type BackupSnapshot struct {
	ID string
	// The local snapshot directory. For a snapshot in S3, where Verify fetches it to.
	Path     string
	Manifest Manifest
	// Stored in the S3 bucket instead of the local backup directory.
	InObjectStorage bool
}

type verifiedEntry struct {
	at       time.Time
	snapshot BackupSnapshot
}

type Service struct {
	backupRoot     string
	attachmentRoot string
	mutations      *files.AttachmentMutationCoordinator
	storage        *files.ObjectStorage
	appKey         *config.AppKey
	appVersion     string
	// The newest schema version this binary knows; a newer snapshot is refused.
	latestSchema int64
	// postgresMigrations rebuild the schema of a Postgres snapshot.
	postgresMigrations []db.Migration
	verifiedMu         sync.Mutex
	verified           map[string]verifiedEntry
}

// NewService is the backups of backupRoot for the attachments at attachmentRoot. appVersion goes into each
// manifest.
func NewService(backupRoot, attachmentRoot, appVersion string) (*Service, error) {
	runner, err := db.Embedded(appVersion)
	if err != nil {
		return nil, err
	}
	_, postgres, err := db.EmbeddedCatalog()
	if err != nil {
		return nil, err
	}
	return &Service{
		backupRoot:         backupRoot,
		attachmentRoot:     attachmentRoot,
		mutations:          files.NewAttachmentMutationCoordinator(),
		storage:            files.NewObjectStorage(),
		appVersion:         appVersion,
		latestSchema:       runner.LatestVersion(),
		postgresMigrations: postgres,
		verified:           map[string]verifiedEntry{},
	}, nil
}

// WithAppKey: with a key, every new backup is encrypted and encrypted backups can be restored. Verify, list and
// delete need no key.
func (s *Service) WithAppKey(key *config.AppKey) *Service {
	s.appKey = key
	return s
}

// WithObjectStorage: new snapshots go to the backup bucket of storage when it has one, and snapshots in its
// bucket are listed and restorable. Pre-migration backups stay local: they run before the settings can be read.
func (s *Service) WithObjectStorage(storage *files.ObjectStorage) *Service {
	s.storage = storage
	return s
}

// WithAttachmentMutations shares the coordinator of the upload service, so a backup pauses uploads.
func (s *Service) WithAttachmentMutations(mutations *files.AttachmentMutationCoordinator) *Service {
	s.mutations = mutations
	return s
}

func (s *Service) AttachmentMutations() *files.AttachmentMutationCoordinator { return s.mutations }

// Create makes a snapshot (moved to S3 when backups go there) and applies retention. Cancel ctx to stop it.
func (s *Service) Create(ctx context.Context, database *db.Database) (BackupSnapshot, error) {
	snapshot, err := s.createStored(ctx, database)
	if err != nil {
		return snapshot, err
	}
	return snapshot, s.applyRetention(ctx)
}

// CreateBeforeRestore is a snapshot of the data that a restore is about to replace. Retention does not run, so
// it cannot remove the snapshot that is restored next.
func (s *Service) CreateBeforeRestore(ctx context.Context, database *db.Database) (BackupSnapshot, error) {
	return s.createStored(ctx, database)
}

func (s *Service) createStored(ctx context.Context, database *db.Database) (BackupSnapshot, error) {
	snapshot, err := s.createKind(ctx, database, Snapshot)
	if err != nil {
		return snapshot, err
	}
	if bucket := s.storage.BackupBucket(); bucket != nil {
		// On failure the local snapshot stays, so the backup is not lost.
		if err := uploadSnapshot(ctx, bucket, snapshot); err != nil {
			return snapshot, err
		}
		if err := removeAll(snapshot.Path); err != nil {
			return snapshot, err
		}
		snapshot.InObjectStorage = true
	}
	return snapshot, nil
}

func (s *Service) CreatePreMigration(ctx context.Context, database *db.Database) (BackupSnapshot, error) {
	return s.createKind(ctx, database, PreMigration)
}

// List is the local snapshots and the snapshots in the S3 bucket, newest first.
func (s *Service) List(ctx context.Context) ([]BackupSnapshot, error) {
	snapshots, err := s.listKind(Snapshot)
	if err != nil {
		return nil, err
	}
	if bucket := s.storage.Bucket(); bucket != nil {
		local := map[string]bool{}
		for _, snapshot := range snapshots {
			local[snapshot.ID] = true
		}
		objects, err := bucket.List(ctx, remotePrefix(Snapshot, ""))
		if err != nil {
			return nil, objectStorageError(err)
		}
		for _, object := range objects {
			path, ok := strings.CutSuffix(object.Key, "/"+manifestFile)
			if !ok {
				continue
			}
			id := path[strings.LastIndex(path, "/")+1:]
			if _, err := uuid.Parse(id); err != nil || local[id] {
				continue
			}
			contents, found, err := bucket.GetBytes(ctx, object.Key)
			if err != nil {
				return nil, objectStorageError(err)
			}
			if !found {
				continue
			}
			var manifest Manifest
			if err := json.Unmarshal(contents, &manifest); err != nil {
				return nil, manifestError(object.Key, err)
			}
			snapshots = append(snapshots, BackupSnapshot{ID: id, Path: filepath.Join(s.backupRoot, downloadsDirectory, id),
				Manifest: manifest, InObjectStorage: true})
		}
	}
	sortNewestFirst(snapshots)
	return snapshots, nil
}

func (s *Service) ListPreMigration() ([]BackupSnapshot, error) { return s.listKind(PreMigration) }

func sortNewestFirst(snapshots []BackupSnapshot) {
	sort.SliceStable(snapshots, func(i, j int) bool {
		if snapshots[i].Manifest.CreatedAt != snapshots[j].Manifest.CreatedAt {
			return snapshots[i].Manifest.CreatedAt > snapshots[j].Manifest.CreatedAt
		}
		return snapshots[i].ID > snapshots[j].ID
	})
}

func (s *Service) Verify(ctx context.Context, id string) (BackupSnapshot, error) {
	snapshot, err := s.find(ctx, id)
	if err != nil {
		return snapshot, err
	}
	return snapshot, s.verifySnapshot(ctx, snapshot)
}

// VerifiedSnapshot is Verify for reading many times: a snapshot verified in the last 10 minutes by this process
// is not checked again while its files are still there (a snapshot fetched from S3 is removed from downloads/ an
// hour after the fetch). A snapshot from S3 counts as fetched again when it is verified, so it stays for an hour
// after that.
func (s *Service) VerifiedSnapshot(ctx context.Context, id string) (BackupSnapshot, error) {
	s.verifiedMu.Lock()
	entry, ok := s.verified[id]
	s.verifiedMu.Unlock()
	if ok && time.Since(entry.at) < verifiedFor && isFile(filepath.Join(entry.snapshot.Path, manifestFile)) {
		return entry.snapshot, nil
	}
	snapshot, err := s.find(ctx, id)
	if err != nil {
		return snapshot, err
	}
	if err := s.verifySnapshot(ctx, snapshot); err != nil {
		return snapshot, err
	}
	if snapshot.InObjectStorage {
		// Best effort: removeStaleDownloads goes by the directory's modification time.
		now := time.Now()
		_ = os.Chtimes(snapshot.Path, now, now)
	}
	s.verifiedMu.Lock()
	defer s.verifiedMu.Unlock()
	for key, entry := range s.verified {
		if time.Since(entry.at) >= verifiedFor {
			delete(s.verified, key)
		}
	}
	s.verified[id] = verifiedEntry{at: time.Now(), snapshot: snapshot}
	return snapshot, nil
}

// Delete removes a snapshot or a pre-migration backup from the S3 bucket and from this server. A snapshot can
// be in both places (its upload worked, but removing the local copy failed). The S3 copy goes first, so when S3
// fails the local copy stays and the delete can be tried again.
func (s *Service) Delete(ctx context.Context, id string) error {
	if _, err := uuid.Parse(id); err != nil {
		return notFound(id)
	}
	found := false
	if bucket := s.storage.Bucket(); bucket != nil {
		prefix := remotePrefix(Snapshot, id)
		contents, exists, err := bucket.GetBytes(ctx, prefix+manifestFile)
		if err != nil {
			return objectStorageError(err)
		}
		if exists {
			var manifest Manifest
			if err := json.Unmarshal(contents, &manifest); err != nil {
				return manifestError(prefix+manifestFile, err)
			}
			snapshot := BackupSnapshot{ID: id, Path: filepath.Join(s.backupRoot, downloadsDirectory, id),
				Manifest: manifest, InObjectStorage: true}
			if err := deleteRemoteSnapshot(ctx, bucket, snapshot); err != nil {
				return err
			}
			found = true
		}
	}
	for _, kind := range []BackupKind{Snapshot, PreMigration} {
		path := filepath.Join(s.kindRoot(kind), id)
		if isDir(path) {
			if err := removeAll(path); err != nil {
				return err
			}
			found = true
		}
	}
	if !found {
		return notFound(id)
	}
	return nil
}

// dataKey is the data key of an encrypted snapshot, opened before a restore touches anything; nil for a
// snapshot without encryption.
func (s *Service) dataKey(manifest Manifest) (*dataKey, error) {
	if manifest.Encryption == nil {
		return nil, nil
	}
	if manifest.Encryption.Algorithm != encryptionAlgorithm {
		return nil, invalidSnapshot("unknown encryption %s", manifest.Encryption.Algorithm)
	}
	if s.appKey == nil {
		return nil, newError(KindKeyRequired, nil,
			"backup %s is encrypted: set ORBIT_APP_KEY to the app key of the server that made it", manifest.ID)
	}
	key, ok := openDataKey(manifest.Encryption.KeySealed, (*[32]byte)(s.appKey), manifest.ID)
	if !ok {
		return nil, newError(KindKeyMismatch, nil, "backup %s was encrypted with a different app key", manifest.ID)
	}
	return &key, nil
}

func (s *Service) kindRoot(kind BackupKind) string {
	if kind == PreMigration {
		return filepath.Join(s.backupRoot, "pre-migration")
	}
	return filepath.Join(s.backupRoot, "snapshots")
}

func (s *Service) validateLayout() error {
	backupRoot, err := canonicalizeFuturePath(s.backupRoot)
	if err != nil {
		return err
	}
	attachmentRoot, err := canonicalizeFuturePath(s.attachmentRoot)
	if err != nil {
		return err
	}
	if overlaps(backupRoot, attachmentRoot) {
		return newError(KindPathOverlap, nil, "backup root %s and attachment root %s must not overlap",
			backupRoot, attachmentRoot)
	}
	return nil
}

// overlaps is true when one path is the other or below it (whole components, like Path::starts_with).
func overlaps(a, b string) bool {
	return a == b || isBelow(a, b) || isBelow(b, a)
}

func isBelow(path, root string) bool {
	if root == "/" {
		return strings.HasPrefix(path, "/")
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

func (s *Service) createKind(ctx context.Context, database *db.Database, kind BackupKind) (BackupSnapshot, error) {
	if err := s.validateLayout(); err != nil {
		return BackupSnapshot{}, err
	}
	resume, err := s.mutations.Pause(ctx)
	if err != nil {
		return BackupSnapshot{}, errCancelled
	}
	defer resume()
	var schemaVersion int64
	if err := database.Pool().QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&schemaVersion); err != nil {
		if ctx.Err() != nil {
			return BackupSnapshot{}, errCancelled
		}
		return BackupSnapshot{}, newError(KindSchemaVersion, err, "could not read the database schema version: %v", err)
	}
	id := uuid.Must(uuid.NewV7()).String()
	var key *dataKey
	var encryption *Encryption
	if s.appKey != nil {
		generated, err := generateDataKey()
		if err != nil {
			return BackupSnapshot{}, cryptoError(manifestFile)
		}
		sealed, err := generated.seal((*[32]byte)(s.appKey), id)
		if err != nil {
			return BackupSnapshot{}, err
		}
		key = &generated
		encryption = &Encryption{Algorithm: encryptionAlgorithm, KeySealed: sealed}
	}
	kindRoot := s.kindRoot(kind)
	if err := mkdirAll(kindRoot); err != nil {
		return BackupSnapshot{}, err
	}
	temporary := filepath.Join(kindRoot, "."+id+".tmp")
	finalPath := filepath.Join(kindRoot, id)
	if err := mkdirAll(temporary); err != nil {
		return BackupSnapshot{}, err
	}
	snapshot, err := s.writeSnapshot(ctx, database, kind, id, schemaVersion, key, encryption, temporary, finalPath)
	if err != nil {
		_ = os.RemoveAll(temporary)
		if ctx.Err() != nil && !IsKind(err, KindCancelled) {
			return BackupSnapshot{}, errCancelled
		}
		return BackupSnapshot{}, err
	}
	return snapshot, nil
}

func (s *Service) writeSnapshot(ctx context.Context, database *db.Database, kind BackupKind, id string,
	schemaVersion int64, key *dataKey, encryption *Encryption, temporary, finalPath string) (BackupSnapshot, error) {
	cancelled := func() error {
		if ctx.Err() != nil {
			return errCancelled
		}
		return nil
	}
	databasePath := filepath.Join(temporary, databaseFile)
	if database.Backend() == db.Postgres {
		databasePath = filepath.Join(temporary, postgresDatabaseDirectory)
		if err := dumpPostgres(ctx, database, databasePath, key); err != nil {
			return BackupSnapshot{}, err
		}
	} else {
		// An SQLite snapshot is written in plaintext first and encrypted below; Postgres rows are encrypted as
		// they arrive.
		plain := databasePath
		if key != nil {
			plain = filepath.Join(temporary, plainDatabaseFile)
		}
		if err := onlineBackup(ctx, database, plain); err != nil {
			return BackupSnapshot{}, err
		}
		if key != nil {
			encrypted := encryptFile(plain, databasePath, *key, databaseFile, cancelled)
			removed := os.Remove(plain)
			if encrypted != nil {
				return BackupSnapshot{}, encrypted
			}
			if removed != nil {
				return BackupSnapshot{}, ioError(plain, removed)
			}
		}
	}
	var list []File
	if isDir(databasePath) {
		entries, err := os.ReadDir(databasePath)
		if err != nil {
			return BackupSnapshot{}, ioError(databasePath, err)
		}
		for _, entry := range entries {
			file, err := fileManifest(filepath.Join(databasePath, entry.Name()), temporary, cancelled)
			if err != nil {
				return BackupSnapshot{}, err
			}
			list = append(list, file)
		}
	} else {
		file, err := fileManifest(databasePath, temporary, cancelled)
		if err != nil {
			return BackupSnapshot{}, err
		}
		list = append(list, file)
	}
	if err := copyDirectoryEncrypting(s.attachmentRoot, filepath.Join(temporary, "attachments"), temporary,
		filepath.Join(s.attachmentRoot, files.TemporaryDirectory), &list, key, cancelled); err != nil {
		return BackupSnapshot{}, err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })
	manifest := Manifest{
		ID:                 id,
		CreatedAt:          time.Now().UnixMilli(),
		Kind:               kind,
		SchemaVersion:      schemaVersion,
		ApplicationVersion: s.appVersion,
		Database:           databaseOf(database.Backend()),
		Files:              list,
		Encryption:         encryption,
	}
	if err := writeManifest(temporary, manifest); err != nil {
		return BackupSnapshot{}, err
	}
	unpublished := BackupSnapshot{ID: id, Path: temporary, Manifest: manifest}
	if err := s.verifySnapshot(ctx, unpublished); err != nil {
		return BackupSnapshot{}, err
	}
	if err := cancelled(); err != nil {
		return BackupSnapshot{}, err
	}
	if err := os.Rename(temporary, finalPath); err != nil {
		return BackupSnapshot{}, ioError(finalPath, err)
	}
	return BackupSnapshot{ID: id, Path: finalPath, Manifest: manifest}, nil
}

func (s *Service) find(ctx context.Context, id string) (BackupSnapshot, error) {
	if _, err := uuid.Parse(id); err != nil {
		return BackupSnapshot{}, notFound(id)
	}
	for _, kind := range []BackupKind{Snapshot, PreMigration} {
		path := filepath.Join(s.kindRoot(kind), id)
		if isDir(path) {
			return readSnapshot(path)
		}
	}
	if bucket := s.storage.Bucket(); bucket != nil {
		return s.fetch(ctx, bucket, id)
	}
	return BackupSnapshot{}, notFound(id)
}

// fetch downloads a snapshot from S3 into the local download cache. The caller verifies it, so a damaged or
// incomplete download is never restored.
func (s *Service) fetch(ctx context.Context, bucket *files.S3Bucket, id string) (BackupSnapshot, error) {
	downloads := filepath.Join(s.backupRoot, downloadsDirectory)
	if err := mkdirAll(downloads); err != nil {
		return BackupSnapshot{}, err
	}
	if err := removeStaleDownloads(downloads); err != nil {
		return BackupSnapshot{}, err
	}
	finalPath := filepath.Join(downloads, id)
	if isDir(finalPath) {
		snapshot, err := readSnapshot(finalPath)
		snapshot.InObjectStorage = true
		return snapshot, err
	}
	prefix := remotePrefix(Snapshot, id)
	contents, found, err := bucket.GetBytes(ctx, prefix+manifestFile)
	if err != nil {
		return BackupSnapshot{}, objectStorageError(err)
	}
	if !found {
		return BackupSnapshot{}, notFound(id)
	}
	var manifest Manifest
	if err := json.Unmarshal(contents, &manifest); err != nil {
		return BackupSnapshot{}, manifestError(prefix+manifestFile, err)
	}
	temporary := filepath.Join(downloads, fmt.Sprintf(".%s.%s.tmp", id, uuid.Must(uuid.NewV7())))
	download := func() error {
		for _, file := range manifest.Files {
			relative, err := safeManifestPath(file.Path)
			if err != nil {
				return err
			}
			destination := filepath.Join(temporary, relative)
			if err := mkdirAll(filepath.Dir(destination)); err != nil {
				return err
			}
			found, err := bucket.GetToFile(ctx, prefix+file.Path, destination)
			if err != nil {
				return objectStorageError(err)
			}
			if !found {
				return errInventoryMismatch
			}
		}
		if err := mkdirAll(temporary); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(temporary, manifestFile), contents, 0o644); err != nil {
			return ioError(filepath.Join(temporary, manifestFile), err)
		}
		if err := os.Rename(temporary, finalPath); err != nil {
			return ioError(finalPath, err)
		}
		return nil
	}
	if err := download(); err != nil {
		_ = os.RemoveAll(temporary)
		return BackupSnapshot{}, err
	}
	snapshot, err := readSnapshot(finalPath)
	snapshot.InObjectStorage = true
	return snapshot, err
}

func (s *Service) listKind(kind BackupKind) ([]BackupSnapshot, error) {
	root := s.kindRoot(kind)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, ioError(root, err)
	}
	var snapshots []BackupSnapshot
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			snapshot, err := readSnapshot(filepath.Join(root, entry.Name()))
			if err != nil {
				return nil, err
			}
			snapshots = append(snapshots, snapshot)
		}
	}
	sortNewestFirst(snapshots)
	return snapshots, nil
}

// applyRetention keeps the snapshots of the last day (up to 24), one per day for 7 days and one per ISO week for
// 4 weeks, and deletes the others.
func (s *Service) applyRetention(ctx context.Context) error {
	snapshots, err := s.List(ctx)
	if err != nil {
		return err
	}
	type day struct{ year, ordinal int }
	daily, weekly, keep := map[day]bool{}, map[day]bool{}, map[string]bool{}
	recentSince := time.Now().UnixMilli() - recentMillis
	for _, snapshot := range snapshots {
		if ctx.Err() != nil {
			return errCancelled
		}
		if len(keep) < recentSnapshots && snapshot.Manifest.CreatedAt > recentSince {
			keep[snapshot.ID] = true
		}
		created := time.UnixMilli(snapshot.Manifest.CreatedAt).UTC()
		if bucket := (day{created.Year(), created.YearDay()}); len(daily) < 7 && !daily[bucket] {
			daily[bucket] = true
			keep[snapshot.ID] = true
		}
		year, week := created.ISOWeek()
		if bucket := (day{year, week}); len(weekly) < 4 && !weekly[bucket] {
			weekly[bucket] = true
			keep[snapshot.ID] = true
		}
	}
	for _, snapshot := range snapshots {
		if ctx.Err() != nil {
			return errCancelled
		}
		if keep[snapshot.ID] {
			continue
		}
		if snapshot.InObjectStorage {
			if bucket := s.storage.Bucket(); bucket != nil {
				if err := deleteRemoteSnapshot(ctx, bucket, snapshot); err != nil {
					return err
				}
			}
		} else if err := removeAll(snapshot.Path); err != nil {
			return err
		}
	}
	return nil
}

func onlineBackup(ctx context.Context, database *db.Database, destination string) error {
	if ctx.Err() != nil {
		return errCancelled
	}
	if _, err := database.Pool().ExecContext(ctx, "VACUUM INTO $1", destination); err != nil {
		if ctx.Err() != nil {
			return errCancelled
		}
		return newError(KindOnlineBackup, err, "SQLite online backup failed: %v", err)
	}
	if ctx.Err() != nil {
		return errCancelled
	}
	return nil
}

// sortedEntries is the entries of directory, sorted by name.
func sortedEntries(directory string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, ioError(directory, err)
	}
	return entries, nil
}

// copyDirectoryDecrypting copies the snapshot directory source (below snapshotRoot) to destination, decrypting
// with key.
func copyDirectoryDecrypting(source, destination, snapshotRoot string, key *dataKey) error {
	if err := mkdirAll(destination); err != nil {
		return err
	}
	if !exists(source) {
		return nil
	}
	entries, err := sortedEntries(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		sourcePath := filepath.Join(source, entry.Name())
		destinationPath := filepath.Join(destination, entry.Name())
		switch {
		case entry.IsDir():
			if err := copyDirectoryDecrypting(sourcePath, destinationPath, snapshotRoot, key); err != nil {
				return err
			}
		case entry.Type().IsRegular():
			if key != nil {
				if err := decryptFile(sourcePath, destinationPath, *key, snapshotPath(sourcePath, snapshotRoot)); err != nil {
					return err
				}
			} else if err := copyFile(sourcePath, destinationPath, false, func() error { return nil }); err != nil {
				return err
			}
		default:
			return newError(KindUnsupportedAttachment, nil, "backup contains unsupported attachment entry %s", sourcePath)
		}
	}
	return nil
}

// copyDirectoryEncrypting copies the attachments at source into the snapshot (destination below snapshotRoot),
// skipping skip (the upload staging directory), and adds each file to list.
func copyDirectoryEncrypting(source, destination, snapshotRoot, skip string, list *[]File, key *dataKey,
	cancelled func() error) error {
	if err := cancelled(); err != nil {
		return err
	}
	if err := mkdirAll(destination); err != nil {
		return err
	}
	if !exists(source) {
		return nil
	}
	entries, err := sortedEntries(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := cancelled(); err != nil {
			return err
		}
		sourcePath := filepath.Join(source, entry.Name())
		if sourcePath == skip {
			continue
		}
		destinationPath := filepath.Join(destination, entry.Name())
		switch {
		case entry.IsDir():
			if err := copyDirectoryEncrypting(sourcePath, destinationPath, snapshotRoot, skip, list, key, cancelled); err != nil {
				return err
			}
			continue
		case entry.Type().IsRegular():
			if key != nil {
				err = encryptFile(sourcePath, destinationPath, *key, snapshotPath(destinationPath, snapshotRoot), cancelled)
			} else {
				err = copyFile(sourcePath, destinationPath, false, cancelled)
			}
			if err != nil {
				return err
			}
		default:
			return newError(KindUnsupportedAttachment, nil, "backup contains unsupported attachment entry %s", sourcePath)
		}
		file, err := fileManifest(destinationPath, snapshotRoot, cancelled)
		if err != nil {
			return err
		}
		*list = append(*list, file)
	}
	return nil
}

// copyFile copies source to destination; exclusive refuses an existing destination and syncs the copy.
func copyFile(source, destination string, exclusive bool, cancelled func() error) error {
	input, err := os.Open(source)
	if err != nil {
		return ioError(source, err)
	}
	defer input.Close()
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if exclusive {
		flags = os.O_CREATE | os.O_WRONLY | os.O_EXCL
	}
	output, err := os.OpenFile(destination, flags, 0o644)
	if err != nil {
		return ioError(destination, err)
	}
	defer output.Close()
	buffer := make([]byte, readBufferSize)
	for {
		if err := cancelled(); err != nil {
			return err
		}
		n, readErr := input.Read(buffer)
		if n > 0 {
			if _, err := output.Write(buffer[:n]); err != nil {
				return ioError(destination, err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return ioError(source, readErr)
		}
	}
	if exclusive {
		if err := output.Sync(); err != nil {
			return ioError(destination, err)
		}
	}
	return nil
}

func fileManifest(path, root string, cancelled func() error) (File, error) {
	file, err := os.Open(path)
	if err != nil {
		return File{}, ioError(path, err)
	}
	defer file.Close()
	digest := sha256.New()
	var size uint64
	buffer := make([]byte, readBufferSize)
	for {
		if err := cancelled(); err != nil {
			return File{}, err
		}
		n, readErr := file.Read(buffer)
		digest.Write(buffer[:n])
		size += uint64(n)
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return File{}, ioError(path, readErr)
		}
	}
	return File{Path: snapshotPath(path, root), SHA256: hex.EncodeToString(digest.Sum(nil)), ByteSize: size}, nil
}

// snapshotPath is the /-separated path of path in the snapshot at root, as in the manifest.
func snapshotPath(path, root string) string {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		panic("backup files are created below the backup root")
	}
	return filepath.ToSlash(relative)
}

// writeManifest writes the manifest as pretty JSON: two-space indent, no HTML escaping, no final newline.
func writeManifest(directory string, manifest Manifest) error {
	path := filepath.Join(directory, manifestFile)
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(manifest); err != nil {
		return manifestError(path, err)
	}
	contents := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
	file, err := os.Create(path)
	if err != nil {
		return ioError(path, err)
	}
	defer file.Close()
	if _, err := file.Write(contents); err != nil {
		return ioError(path, err)
	}
	if err := file.Sync(); err != nil {
		return ioError(path, err)
	}
	return nil
}

func readSnapshot(path string) (BackupSnapshot, error) {
	manifestPath := filepath.Join(path, manifestFile)
	contents, err := os.ReadFile(manifestPath)
	if err != nil {
		return BackupSnapshot{}, ioError(manifestPath, err)
	}
	var manifest Manifest
	if err := json.Unmarshal(contents, &manifest); err != nil {
		return BackupSnapshot{}, manifestError(manifestPath, err)
	}
	return BackupSnapshot{ID: manifest.ID, Path: path, Manifest: manifest}, nil
}

func (s *Service) verifySnapshot(ctx context.Context, snapshot BackupSnapshot) error {
	cancelled := func() error {
		if ctx.Err() != nil {
			return errCancelled
		}
		return nil
	}
	if err := cancelled(); err != nil {
		return err
	}
	if snapshot.Manifest.SchemaVersion < 0 || snapshot.Manifest.SchemaVersion > s.latestSchema {
		return newError(KindUnsupportedSchema, nil, "backup schema version %d is unsupported; maximum supported is %d",
			snapshot.Manifest.SchemaVersion, s.latestSchema)
	}
	var actual []string
	if err := collectSnapshotFiles(snapshot.Path, snapshot.Path, &actual, cancelled); err != nil {
		return err
	}
	sort.Strings(actual)
	expected := make([]string, len(snapshot.Manifest.Files))
	for i, file := range snapshot.Manifest.Files {
		expected[i] = file.Path
	}
	sort.Strings(expected)
	if strings.Join(actual, "\x00") != strings.Join(expected, "\x00") || len(actual) != len(expected) {
		return errInventoryMismatch
	}
	for _, want := range snapshot.Manifest.Files {
		relative, err := safeManifestPath(want.Path)
		if err != nil {
			return err
		}
		got, err := fileManifest(filepath.Join(snapshot.Path, relative), snapshot.Path, cancelled)
		if err != nil {
			return err
		}
		if got.SHA256 != want.SHA256 || got.ByteSize != want.ByteSize {
			return newError(KindChecksumMismatch, nil, "backup file %s has checksum %s, expected %s",
				want.Path, got.SHA256, want.SHA256)
		}
	}
	return nil
}

func collectSnapshotFiles(root, directory string, list *[]string, cancelled func() error) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return ioError(directory, err)
	}
	for _, entry := range entries {
		if err := cancelled(); err != nil {
			return err
		}
		path := filepath.Join(directory, entry.Name())
		switch {
		case entry.IsDir():
			if err := collectSnapshotFiles(root, path, list, cancelled); err != nil {
				return err
			}
		case entry.Type().IsRegular():
			if relative := snapshotPath(path, root); relative != manifestFile {
				*list = append(*list, relative)
			}
		default:
			return newError(KindUnsupportedAttachment, nil, "backup contains unsupported attachment entry %s", path)
		}
	}
	return nil
}

// safeManifestPath accepts only a relative path of plain names (no ., .., root or empty component).
func safeManifestPath(path string) (string, error) {
	unsafe := newError(KindUnsafeManifestPath, nil, "backup manifest contains unsafe file path %s", path)
	if path == "" || strings.HasPrefix(path, "/") {
		return "", unsafe
	}
	// Empty parts and a "." after the first component are allowed, so only "..", a leading "." and a root are
	// refused.
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return "", unsafe
		}
	}
	if strings.HasPrefix(path, "./") || path == "." {
		return "", unsafe
	}
	return filepath.FromSlash(path), nil
}

// remotePrefix is backups/<kind>/<id>/ in the bucket.
func remotePrefix(kind BackupKind, id string) string {
	name := "snapshots"
	if kind == PreMigration {
		name = "pre-migration"
	}
	if id == "" {
		return "backups/" + name + "/"
	}
	return "backups/" + name + "/" + id + "/"
}

// uploadSnapshot uploads the files first and the manifest last: a snapshot is listed only once it is complete.
func uploadSnapshot(ctx context.Context, bucket *files.S3Bucket, snapshot BackupSnapshot) error {
	prefix := remotePrefix(snapshot.Manifest.Kind, snapshot.ID)
	for _, file := range snapshot.Manifest.Files {
		relative, err := safeManifestPath(file.Path)
		if err != nil {
			return err
		}
		if err := bucket.PutFile(ctx, prefix+file.Path, filepath.Join(snapshot.Path, relative)); err != nil {
			return objectStorageError(err)
		}
	}
	if err := bucket.PutFile(ctx, prefix+manifestFile, filepath.Join(snapshot.Path, manifestFile)); err != nil {
		return objectStorageError(err)
	}
	return nil
}

// deleteRemoteSnapshot deletes the manifest first, so a partly deleted snapshot is no longer listed.
func deleteRemoteSnapshot(ctx context.Context, bucket *files.S3Bucket, snapshot BackupSnapshot) error {
	prefix := remotePrefix(snapshot.Manifest.Kind, snapshot.ID)
	if err := bucket.Delete(ctx, prefix+manifestFile); err != nil {
		return objectStorageError(err)
	}
	objects, err := bucket.List(ctx, prefix)
	if err != nil {
		return objectStorageError(err)
	}
	for _, object := range objects {
		if err := bucket.Delete(ctx, object.Key); err != nil {
			return objectStorageError(err)
		}
	}
	if isDir(snapshot.Path) {
		return removeAll(snapshot.Path)
	}
	return nil
}

// removeStaleDownloads removes fetched snapshots after an hour; a fetch for a download or restore uses them for
// a few minutes.
func removeStaleDownloads(downloads string) error {
	entries, err := os.ReadDir(downloads)
	if err != nil {
		return ioError(downloads, err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && time.Since(info.ModTime()) > downloadCache {
			_ = os.RemoveAll(filepath.Join(downloads, entry.Name()))
		}
	}
	return nil
}

func removeAll(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return ioError(path, err)
	}
	return nil
}

func mkdirAll(path string) error {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return ioError(path, err)
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func removePathIfExists(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ioError(path, err)
	}
	if info.IsDir() {
		return removeAll(path)
	}
	if err := os.Remove(path); err != nil {
		return ioError(path, err)
	}
	return nil
}

// parentDirectory is the parent of path, "." for a bare file name.
func parentDirectory(path string) string { return filepath.Dir(path) }

// canonicalizeFuturePath is the absolute path with symlinks resolved, for a path whose last components may not
// exist yet.
func canonicalizeFuturePath(path string) (string, error) {
	absolute := path
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", ioError(path, err)
		}
		absolute = filepath.Join(wd, path)
	}
	existing := filepath.Clean(absolute)
	var missing []string
	for !exists(existing) {
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", ioError(path, errors.New("path has no existing ancestor"))
		}
		missing = append(missing, filepath.Base(existing))
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", ioError(existing, err)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		resolved = filepath.Join(resolved, missing[i])
	}
	return resolved, nil
}

func unwrapPathError(err error) error {
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		return pathError.Err
	}
	var linkError *os.LinkError
	if errors.As(err, &linkError) {
		return linkError.Err
	}
	return err
}

// lockExclusive takes a non-blocking flock on file, like fs2's try_lock_exclusive.
func lockExclusive(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// ListLine is one line of `orbit backup list`: id, created_at, kind (debugName) and where it is.
func ListLine(snapshot BackupSnapshot) string {
	where := "local"
	if snapshot.InObjectStorage {
		where = "s3"
	}
	return fmt.Sprintf("%s\t%d\t%s\t%s", snapshot.ID, snapshot.Manifest.CreatedAt, snapshot.Manifest.Kind.debugName(), where)
}
