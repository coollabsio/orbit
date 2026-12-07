package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// Restore replaces the SQLite file at databasePath and the attachment directory with an SQLite snapshot.
func (s *Service) Restore(ctx context.Context, id, databasePath string) error {
	return s.RestoreTo(ctx, id, databasePath, s.attachmentRoot)
}

func (s *Service) RestoreTo(ctx context.Context, id, databasePath, attachmentPath string) error {
	return s.restoreTo(ctx, id, databasePath, attachmentPath, func() error { return nil })
}

// restoreTo stages the database and the attachments next to their targets, then switches both with renames
// under the database's ownership lock. lateHook runs between the two switches (tests fail it to check the
// rollback).
func (s *Service) restoreTo(ctx context.Context, id, databasePath, attachmentPath string, lateHook func() error) error {
	if err := s.validateLayout(); err != nil {
		return err
	}
	snapshot, err := s.Verify(ctx, id)
	if err != nil {
		return err
	}
	if snapshot.Manifest.Database != SqliteDatabase {
		return wrongBackend(snapshot, SqliteDatabase)
	}
	key, err := s.dataKey(snapshot.Manifest)
	if err != nil {
		return err
	}
	if databasePath, err = canonicalizeFuturePath(databasePath); err != nil {
		return err
	}
	if attachmentPath, err = canonicalizeFuturePath(attachmentPath); err != nil {
		return err
	}
	if overlaps(databasePath, attachmentPath) {
		return newError(KindRestorePathOverlap, nil,
			"restore database path %s and attachment path %s must not overlap", databasePath, attachmentPath)
	}
	databaseParent, attachmentParent := parentDirectory(databasePath), parentDirectory(attachmentPath)
	if err := mkdirAll(databaseParent); err != nil {
		return err
	}
	if err := mkdirAll(attachmentParent); err != nil {
		return err
	}
	token := uuid.Must(uuid.NewV7()).String()
	stagedDatabase := filepath.Join(databaseParent, ".orbit-restore-new-db-"+token)
	oldDatabase := filepath.Join(databaseParent, ".orbit-restore-old-db-"+token)
	stagedAttachments := filepath.Join(attachmentParent, ".orbit-restore-new-attachments-"+token)
	oldAttachments := filepath.Join(attachmentParent, ".orbit-restore-old-attachments-"+token)
	defer func() {
		_ = removePathIfExists(stagedDatabase)
		_ = removePathIfExists(stagedAttachments)
	}()

	source := filepath.Join(snapshot.Path, databaseFile)
	if key != nil {
		err = decryptFile(source, stagedDatabase, *key, databaseFile)
	} else {
		err = copyFile(source, stagedDatabase, true, func() error { return nil })
	}
	if err != nil {
		return err
	}
	if err := rotateCollabEpochs(ctx, stagedDatabase); err != nil {
		return err
	}
	if err := copyDirectoryDecrypting(filepath.Join(snapshot.Path, "attachments"), stagedAttachments, snapshot.Path, key); err != nil {
		return err
	}
	stagedLock, err := os.OpenFile(stagedDatabase, os.O_RDWR, 0)
	if err != nil {
		return ioError(stagedDatabase, err)
	}
	defer stagedLock.Close()
	if err := lockExclusive(stagedLock); err != nil {
		return ioError(stagedDatabase, err)
	}

	databaseExisted := exists(databasePath)
	targetLock, err := db.LockDatabaseOwnership(databasePath)
	if err != nil {
		if errors.Is(err, db.ErrOwned) {
			return newError(KindRestoreTargetOwned, err, "database is currently owned by a serving Orbit process: %s", databasePath)
		}
		return newError(KindIO, err, "%v", err)
	}

	var databaseOldMoved, databaseNewInstalled, attachmentsOldMoved, attachmentsNewInstalled bool
	type moved struct{ original, preserved string }
	var movedSidecars []moved
	switchErr := func() error {
		if databaseExisted {
			if err := os.Rename(databasePath, oldDatabase); err != nil {
				return ioError(databasePath, err)
			}
			databaseOldMoved = true
		} else if err := os.Remove(databasePath); err != nil {
			return ioError(databasePath, err)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			original := databasePath + suffix
			if exists(original) {
				preserved := oldDatabase + suffix
				if err := os.Rename(original, preserved); err != nil {
					return ioError(original, err)
				}
				movedSidecars = append(movedSidecars, moved{original, preserved})
			}
		}
		if err := os.Rename(stagedDatabase, databasePath); err != nil {
			return ioError(databasePath, err)
		}
		databaseNewInstalled = true
		if exists(attachmentPath) {
			if err := os.Rename(attachmentPath, oldAttachments); err != nil {
				return ioError(attachmentPath, err)
			}
			attachmentsOldMoved = true
		}
		if err := lateHook(); err != nil {
			return err
		}
		if err := os.Rename(stagedAttachments, attachmentPath); err != nil {
			return ioError(attachmentPath, err)
		}
		attachmentsNewInstalled = true
		return nil
	}()

	if switchErr != nil {
		var first error
		capture := func(err error) {
			if err != nil && first == nil {
				first = err
			}
		}
		if attachmentsNewInstalled {
			capture(removePathIfExists(attachmentPath))
		}
		if attachmentsOldMoved {
			if err := os.Rename(oldAttachments, attachmentPath); err != nil {
				capture(ioError(attachmentPath, err))
			}
		}
		if databaseNewInstalled {
			capture(removePathIfExists(databasePath))
		}
		if databaseOldMoved {
			if err := os.Rename(oldDatabase, databasePath); err != nil {
				capture(ioError(databasePath, err))
			}
		}
		for i := len(movedSidecars) - 1; i >= 0; i-- {
			if err := os.Rename(movedSidecars[i].preserved, movedSidecars[i].original); err != nil {
				capture(ioError(movedSidecars[i].original, err))
			}
		}
		targetLock.Close()
		if first != nil {
			return newError(KindRestoreRollback, switchErr, "restore failed (%v) and rollback was incomplete (%v)", switchErr, first)
		}
		return switchErr
	}
	targetLock.Close()
	_ = removePathIfExists(oldDatabase)
	for _, sidecar := range movedSidecars {
		_ = removePathIfExists(sidecar.preserved)
	}
	_ = removePathIfExists(oldAttachments)
	return nil
}

func wrongBackend(snapshot BackupSnapshot, database Database) error {
	return newError(KindWrongBackend, nil, "backup %s is a %s snapshot and cannot be restored into a %s database",
		snapshot.ID, snapshot.Manifest.Database.debugName(), database.debugName())
}

// rotateCollabEpochs: a restored database is older than the collaborative documents open clients still hold,
// which they would push back on reconnect. Every document therefore gets a new epoch (clients with the old one
// are told to reset), and so does the generation of not yet opened pages.
func rotateCollabEpochs(ctx context.Context, database string) error {
	connection, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=rw&_pragma=journal_mode(DELETE)", percentEncodePath(database)))
	if err != nil {
		return collabEpochsError(err)
	}
	connection.SetMaxOpenConns(1)
	run := func() error {
		hasTable := func(name string) (bool, error) {
			var found bool
			err := connection.QueryRowContext(ctx,
				"SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = $1)", name).Scan(&found)
			return found, err
		}
		pages, err := hasTable("page_collab_meta")
		if err != nil {
			return err
		}
		if pages {
			if _, err := connection.ExecContext(ctx, "UPDATE page_collab_meta SET generation = lower(hex(randomblob(16)))"); err != nil {
				return err
			}
			if _, err := connection.ExecContext(ctx, "UPDATE page_collab_docs SET epoch = lower(hex(randomblob(16)))"); err != nil {
				return err
			}
		}
		// Task descriptions are co-edited since schema 52; older snapshots have no table yet.
		tasks, err := hasTable("task_collab_docs")
		if err != nil {
			return err
		}
		if tasks {
			if _, err := connection.ExecContext(ctx, "UPDATE task_collab_docs SET epoch = lower(hex(randomblob(16)))"); err != nil {
				return err
			}
		}
		return nil
	}
	result := run()
	closed := connection.Close()
	if result != nil {
		return collabEpochsError(result)
	}
	if closed != nil {
		return collabEpochsError(closed)
	}
	return nil
}

// percentEncodePath encodes a path for a file: URI (the same rule as the db package).
func percentEncodePath(path string) string {
	const safe = "/-._~"
	var out []byte
	for _, c := range []byte(path) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || containsByte(safe, c) {
			out = append(out, c)
		} else {
			out = append(out, fmt.Sprintf("%%%02X", c)...)
		}
	}
	return string(out)
}

func containsByte(s string, c byte) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return true
		}
	}
	return false
}
