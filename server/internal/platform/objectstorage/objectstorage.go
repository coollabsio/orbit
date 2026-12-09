// Package objectstorage is object storage (S3) for attachments and backups, as saved by the root user in Admin →
// Storage and by workspaces for their own files in Settings → File storage:
// builds the buckets from the saved settings, applies them while the server runs and moves blobs in the
// background.
package objectstorage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

// MoveInterval: the mover also runs this often without a settings change, to retry after an error.
const MoveInterval = 10 * time.Minute

// Owner is who picked the bucket: a workspace bucket may only be on the public internet (SSRF).
type Owner int

const (
	OwnerInstallation Owner = iota
	OwnerWorkspace
)

// S3Settings is a saved bucket. SecretAccessKey is encrypted under the app key.
type S3Settings struct {
	Endpoint        string
	Region          string
	Bucket          string
	Prefix          string
	AccessKeyID     string
	SecretAccessKey []byte
	PathStyle       bool
	// environmentSecret is the plain secret of the ORBIT_S3_* bucket. It is kept plain so
	// that two reads of the settings compare equal.
	environmentSecret config.Secret
}

// BucketLocation is where a bucket's objects are: two buckets at one location share their objects.
type BucketLocation struct {
	Endpoint string
	Bucket   string
	Prefix   string
}

func (l BucketLocation) String() string {
	return fmt.Sprintf("bucket %s at %s with prefix %q", l.Bucket, l.Endpoint, l.Prefix)
}

// StorageSettings are the installation's storage settings, with the ORBIT_* overrides applied.
type StorageSettings struct {
	S3              *S3Settings
	AttachmentsInS3 bool
	BackupsInS3     bool
	BackupSchedule  config.BackupSchedule
	// S3KeepDeletedDays is how many days a deleted or replaced attachment file stays in S3.
	S3KeepDeletedDays uint32
}

// WorkspaceStorage is the bucket a workspace connected.
type WorkspaceStorage struct {
	WorkspaceID id.ID
	S3          S3Settings
	Active      bool
}

// Bucket builds a bucket; secretAccessKey is in plain text, for a bucket that is not saved yet.
func Bucket(s3 *S3Settings, secretAccessKey string, owner Owner) (*files.S3Bucket, error) {
	bucketConfig := s3Config(s3, secretAccessKey)
	if owner == OwnerWorkspace {
		return files.NewPublicS3Bucket(bucketConfig)
	}
	return files.NewS3Bucket(bucketConfig)
}

func s3Config(s3 *S3Settings, secretAccessKey string) files.S3Config {
	return files.S3Config{Endpoint: s3.Endpoint, Region: s3.Region, Bucket: s3.Bucket, Prefix: s3.Prefix,
		AccessKeyID: s3.AccessKeyID, SecretAccessKey: secretAccessKey, PathStyle: s3.PathStyle}
}

// Overlap reports whether the two buckets can address the same objects. They must not: the mover would treat one
// object as two.
func Overlap(left, right *S3Settings) bool {
	return s3Config(left, "").Overlaps(s3Config(right, ""))
}

// SavedBucket is the saved bucket, with its secret decrypted under the app key.
func SavedBucket(s3 *S3Settings, appKey *config.AppKey, owner Owner) (*files.S3Bucket, error) {
	if appKey == nil {
		return nil, errors.New("the server has no app key to read the S3 secret with")
	}
	secret := s3.environmentSecret.Expose()
	if s3.environmentSecret == "" {
		var err error
		if secret, err = secretbox.DecryptSecret((*[32]byte)(appKey), s3.SecretAccessKey); err != nil {
			return nil, errors.New("the S3 secret cannot be decrypted with this server's app key")
		}
	}
	return Bucket(s3, secret, owner)
}

// SavedStorage is the installation's storage settings and the buckets that workspaces connected.
type SavedStorage struct {
	Installation StorageSettings
	Workspaces   []WorkspaceStorage
}

// LoadSaved reads the saved settings; environment is the ORBIT_* overrides (nil for none).
func LoadSaved(ctx context.Context, database *db.Database, environment *config.InstanceConfig) (SavedStorage, error) {
	installation, err := readStorageSettings(ctx, database, environment)
	if err != nil {
		return SavedStorage{}, err
	}
	workspaces, err := readWorkspaceStorage(ctx, database)
	if err != nil {
		return SavedStorage{}, err
	}
	return SavedStorage{Installation: installation, Workspaces: workspaces}, nil
}

// Apply makes the running server use saved. A workspace bucket that cannot be read (the app key changed) is left
// out, so its workspace uses the installation's storage instead of failing all others.
func Apply(storage *files.ObjectStorage, saved *SavedStorage, appKey *config.AppKey) error {
	settings := &saved.Installation
	var bucket *files.S3Bucket
	if settings.S3 != nil {
		var err error
		if bucket, err = SavedBucket(settings.S3, appKey, OwnerInstallation); err != nil {
			return err
		}
	}
	workspaceBuckets := map[string]files.WorkspaceBucket{}
	for _, workspace := range saved.Workspaces {
		own, err := SavedBucket(&workspace.S3, appKey, OwnerWorkspace)
		if err != nil {
			slog.Warn("a workspace bucket is not used", "workspace_id", workspace.WorkspaceID.String(), "error", err)
			continue
		}
		workspaceBuckets[workspace.WorkspaceID.String()] = files.WorkspaceBucket{Bucket: own, Active: workspace.Active}
	}
	storage.Configure(files.ObjectStorageState{
		Bucket:             bucket,
		Attachments:        settings.AttachmentsInS3,
		Backups:            settings.BackupsInS3,
		WorkspaceBuckets:   workspaceBuckets,
		KeepReleasedMillis: int64(settings.S3KeepDeletedDays) * 24 * 60 * 60 * 1000,
	})
	return nil
}

// LoadStorage is a new storage with the bucket saved in Admin → Storage, for a command that runs without the
// server.
func LoadStorage(ctx context.Context, database *db.Database, environment *config.InstanceConfig, appKey *config.AppKey) (*files.ObjectStorage, error) {
	saved, err := LoadSaved(ctx, database, environment)
	if err != nil {
		return nil, err
	}
	storage := files.NewObjectStorage()
	if err := Apply(storage, &saved, appKey); err != nil {
		return nil, err
	}
	return storage, nil
}

// Applied is the storage the server uses and the settings it applied, so the server can apply what another server
// saved (ReloadSaved). The server keeps this one value.
type Applied struct {
	database    *db.Database
	storage     *files.ObjectStorage
	environment *config.InstanceConfig
	appKey      *config.AppKey
	mu          sync.Mutex
	settings    *SavedStorage
}

func NewApplied(database *db.Database, storage *files.ObjectStorage, environment *config.InstanceConfig, appKey *config.AppKey) *Applied {
	return &Applied{database: database, storage: storage, environment: environment, appKey: appKey}
}

func (a *Applied) Storage() *files.ObjectStorage { return a.storage }

// ApplyAndKeep makes the running server use settings (as Apply) and remembers them for ReloadSaved.
func (a *Applied) ApplyAndKeep(settings *SavedStorage) error {
	if err := Apply(a.storage, settings, a.appKey); err != nil {
		return err
	}
	kept := *settings
	a.mu.Lock()
	a.settings = &kept
	a.mu.Unlock()
	return nil
}

// AttachmentsInS3 reports whether this server keeps new attachments in S3 (false before it applied settings).
func (a *Applied) AttachmentsInS3() (bool, bool) {
	a.mu.Lock()
	applied := a.settings != nil
	a.mu.Unlock()
	if !applied {
		return false, false
	}
	return a.storage.Current().Attachments, true
}

// ReloadSaved applies the saved storage settings if they differ from the ones this server uses (another server
// saved them). Does nothing before the server applied any.
func (a *Applied) ReloadSaved(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	current := a.settings
	a.mu.Unlock()
	if current == nil {
		return nil
	}
	saved, err := LoadSaved(ctx, a.database, a.environment)
	if err != nil {
		return err
	}
	if reflect.DeepEqual(*current, saved) {
		return nil
	}
	return a.ApplyAndKeep(&saved)
}

// Mover is the background move of blobs.
type Mover struct {
	Database    *db.Database
	Uploads     *files.UploadService
	Store       *files.TieredBlobStore
	Storage     *files.ObjectStorage
	Applied     *Applied
	Environment *config.InstanceConfig
	// StorageChanged tells the other servers to reload the storage settings (cluster::Message::StorageChanged);
	// nil until the cluster is ported.
	StorageChanged func()
}

// Run moves blobs to the active tier after every settings change, and every ten minutes to retry after errors.
// Each pass first moves the images older versions kept in the database to the blob store, so they move with all
// other files. It returns when ctx ends.
func (m *Mover) Run(ctx context.Context) {
	for {
		if moved, err := MoveImagesToBlobs(ctx, m.Database, m.Uploads); err != nil {
			slog.Warn("moving images to attachment blobs failed; retrying later", "error", err)
		} else if moved > 0 {
			slog.Info("moved images from the database to attachment blobs", "moved", moved)
		}
		if moved, err := m.Store.MoveBlobs(ctx); err != nil {
			slog.Warn("moving attachment blobs failed; retrying later", "error", err)
		} else if moved > 0 {
			slog.Info("moved attachment blobs between disk and S3", "moved", moved)
		}
		if err := m.forgetDrainedBuckets(ctx); err != nil {
			slog.Warn("removing emptied workspace buckets failed; retrying later", "error", err)
		}
		if err := m.trackFilesBucket(ctx); err != nil {
			slog.Warn("recording the bucket of the attachment files failed; retrying later", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.Storage.Changed():
		case <-time.After(MoveInterval):
		}
	}
}

// trackFilesBucket keeps the record of the bucket that holds the attachment files in step with this server:
// recorded while attachments go to it, forgotten once they are off and no file is left in it. Then the bucket can
// change at the next start (EnvironmentSettings::check_bucket). Recording again on every pass also repairs a record
// that another server cleared just before attachments were turned on.
func (m *Mover) trackFilesBucket(ctx context.Context) error {
	state := m.Storage.Current()
	if state.Bucket == nil {
		return nil
	}
	current := state.Bucket.Config()
	location := BucketLocation{Endpoint: current.Endpoint, Bucket: current.Bucket, Prefix: current.Prefix}
	recorded, err := readFilesBucket(ctx, m.Database)
	if err != nil {
		return err
	}
	same := recorded != nil && *recorded == location
	if state.Attachments {
		if !same {
			return keepFilesBucket(ctx, m.Database, location)
		}
		return nil
	}
	if !same {
		return nil
	}
	if left, err := state.Bucket.Any(ctx, "blobs/"); err != nil || left {
		return err
	}
	// Attachments may be turned on again (on any server) after the check: the record then stays. With
	// `ORBIT_S3_ATTACHMENTS` set, nobody can turn them on, and the saved setting does not count.
	unlessAttachmentsSavedOn := m.Environment == nil || m.Environment.AttachmentsInS3 == nil
	_, err = filesBucketEmptied(ctx, m.Database, location, unlessAttachmentsSavedOn)
	return err
}

// forgetDrainedBuckets drops the removed workspace buckets that have no files left, on every server of the
// database.
func (m *Mover) forgetDrainedBuckets(ctx context.Context) error {
	forgot := false
	state := m.Storage.Current()
	for workspaceID, own := range state.WorkspaceBuckets {
		// Not checked since the removal yet, or files still wait to move back.
		status, known := m.Store.WorkspaceStatus(workspaceID)
		if !known || own.Active || status.Error != nil || status.Remaining > 0 {
			continue
		}
		// At the installation's location, its files are the installation's files.
		empty := state.Bucket != nil && state.Bucket.Config().SameLocation(own.Bucket.Config())
		if !empty {
			left, err := own.Bucket.Any(ctx, "blobs/"+workspaceID+"/")
			if err != nil {
				return err
			}
			empty = !left
		}
		if empty {
			dropped, err := forgetDrained(ctx, m.Database, workspaceID)
			if err != nil {
				return err
			}
			forgot = forgot || dropped
		}
	}
	if forgot {
		if err := m.Applied.ReloadSaved(ctx); err != nil {
			return err
		}
		if m.StorageChanged != nil {
			m.StorageChanged()
		}
	}
	return nil
}

// MoveImagesToBlobs moves the profile pictures, custom emoji and stickers that still keep their bytes in the
// database (saved before migration 0046) to the attachment blob store, which puts them in S3 when attachments go
// there. Returns how many images moved.
func MoveImagesToBlobs(ctx context.Context, database *db.Database, uploads *files.UploadService) (uint64, error) {
	var moved uint64
	// The table, its key and the id its blobs are grouped under (a profile picture has no workspace).
	for _, table := range [][3]string{
		{"user_avatars", "user_id", "user_id"},
		{"custom_emoji", "id", "workspace_id"},
		{"custom_stickers", "id", "workspace_id"},
	} {
		name, key, scope := table[0], table[1], table[2]
		type image struct{ key, scope string }
		var images []image
		rows, err := database.Pool().QueryContext(ctx, "SELECT "+key+" AS key, "+scope+" AS scope FROM "+name+" WHERE bytes IS NOT NULL")
		if err != nil {
			return moved, &files.DatabaseError{Err: err}
		}
		for rows.Next() {
			var found image
			if err := rows.Scan(&found.key, &found.scope); err != nil {
				rows.Close()
				return moved, &files.DatabaseError{Err: err}
			}
			images = append(images, found)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return moved, &files.DatabaseError{Err: err}
		}
		current := "SELECT bytes FROM " + name + " WHERE " + key + " = $1 AND bytes IS NOT NULL"
		for _, found := range images {
			scopeID, err := id.Parse(found.scope)
			if err != nil {
				return moved, files.ErrInvalidState
			}
			done, err := moveImage(ctx, database, uploads, current, name, key, found.key, scopeID)
			if err != nil {
				return moved, err
			}
			if done {
				moved++
			}
		}
	}
	return moved, nil
}

func moveImage(ctx context.Context, database *db.Database, uploads *files.UploadService, current, table, key, rowKey string, scopeID id.ID) (bool, error) {
	finalization, err := uploads.BeginFinalization(ctx)
	if err != nil {
		return false, err
	}
	defer finalization.Close()
	// Replaced or deleted since the list was read.
	var data []byte
	err = database.Pool().QueryRowContext(ctx, current, rowKey).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, &files.DatabaseError{Err: err}
	}
	prepared, err := finalization.PrepareUnmeteredBytes(ctx, scopeID, data)
	if err != nil {
		return false, err
	}
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return false, &files.DatabaseError{Err: err}
	}
	defer tx.Rollback()
	// Replaced or deleted while the bytes went to the store: the next run moves the new image.
	var stored []byte
	err = tx.QueryRowContext(ctx, current, rowKey).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, &files.DatabaseError{Err: err}
	}
	if string(stored) != string(data) {
		return false, nil
	}
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET bytes = NULL, blob_id = $1 WHERE "+key+" = $2", blob.ID.String(), rowKey); err != nil {
		return false, &files.DatabaseError{Err: err}
	}
	if err := tx.Commit(); err != nil {
		return false, &files.DatabaseError{Err: err}
	}
	return true, nil
}

// FromEnv is the bucket for `orbit backup …` from `ORBIT_BACKUP_S3_ENDPOINT`, `_BUCKET`, `_ACCESS_KEY_ID`,
// `_SECRET_ACCESS_KEY` and optional `_REGION`, `_PREFIX`, `_PATH_STYLE=true`. The command line does not read the
// saved settings: the database is locked while the server runs, and after a lost server only the bucket is left.
func FromEnv() (*files.ObjectStorage, error) {
	storage := files.NewObjectStorage()
	variable := func(name string) (string, bool) { return os.LookupEnv("ORBIT_BACKUP_S3_" + name) }
	endpoint, found := variable("ENDPOINT")
	if !found {
		return storage, nil
	}
	required := func(name string) (string, error) {
		value, found := variable(name)
		if !found {
			return "", fmt.Errorf("ORBIT_BACKUP_S3_%s is not set", name)
		}
		return value, nil
	}
	bucketName, err := required("BUCKET")
	if err != nil {
		return nil, err
	}
	accessKeyID, err := required("ACCESS_KEY_ID")
	if err != nil {
		return nil, err
	}
	secretAccessKey, err := required("SECRET_ACCESS_KEY")
	if err != nil {
		return nil, err
	}
	region, _ := variable("REGION")
	prefix, _ := variable("PREFIX")
	pathStyle, _ := variable("PATH_STYLE")
	bucket, err := files.NewS3Bucket(files.S3Config{Endpoint: endpoint, Region: region, Bucket: bucketName,
		Prefix: prefix, AccessKeyID: accessKeyID, SecretAccessKey: secretAccessKey,
		PathStyle: pathStyle == "true" || pathStyle == "1"})
	if err != nil {
		return nil, err
	}
	state := files.DefaultObjectStorageState()
	state.Bucket, state.Backups = bucket, true
	storage.Configure(state)
	return storage, nil
}
