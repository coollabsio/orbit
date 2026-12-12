package files

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type driveFixture struct {
	database *db.Database
	store    *TieredBlobStore
	storage  *ObjectStorage
	uploads  *UploadService
	user     id.ID
	space    id.ID
}

func newDriveFixture(t *testing.T, database *db.Database) *driveFixture {
	t.Helper()
	user := testdb.User(t, database, "d@example.com")
	storage := NewObjectStorage()
	store := NewTieredBlobStore(NewLocalBlobStore(t.TempDir()), storage, NewAttachmentMutationCoordinator())
	return &driveFixture{database: database, store: store, storage: storage, user: user,
		space:   testdb.Workspace(t, database, user, "W"),
		uploads: NewUploadService(database, store, NewAttachmentMutationCoordinator(), DefaultUploadLimits())}
}

// blobHeldByDriveItem stores data as a blob of the fixture's workspace, with a Drive file that refers to it.
func (f *driveFixture) blobHeldByDriveItem(t *testing.T, data []byte) FinalizedBlob {
	t.Helper()
	ctx := context.Background()
	finalization, err := f.uploads.BeginFinalization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareBytes(ctx, f.space, data)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	drive := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, "+
		"created_at, updated_at) VALUES ($1, $2, 'personal', $3, $3, 1, 1)", drive, f.space, f.user); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, "+
		"blob_id, media_type, byte_size, created_by, updated_by, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'file', 'a.png', 'a.png', $4, 'image/png', $5, $6, $6, 1, 1)",
		id.New(), f.space, drive, blob.ID, int64(len(data)), f.user); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return blob
}

func TestBlobReferenceCountCountsDriveItems(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newDriveFixture(t, database)
		blob := f.blobHeldByDriveItem(t, []byte("drive bytes"))
		var count int64
		if err := database.Pool().QueryRow(BlobReferenceCount, blob.ID.String(), blob.ID.String()).Scan(&count); err != nil || count != 1 {
			t.Fatal(count, err)
		}
		// Reconcile keeps it long after its quarantine.
		if _, err := f.uploads.Reconcile(context.Background(), int64(blob.QuarantineUntil)+48*hourMillis); err != nil {
			t.Fatal(err)
		}
		if got := read(t, f.store, blob.StorageKey); got != "drive bytes" {
			t.Fatal(got)
		}
	})
}

func TestReplaceBlobNeverRewritesABlobThatDriveReferences(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newDriveFixture(t, database)
		original := "\x89PNG\r\n\x1a\nexact drive bytes"
		blob := f.blobHeldByDriveItem(t, []byte(original))
		replaced, err := f.uploads.ReplaceBlob(context.Background(), blob.ID.String(), blob.StorageKey,
			[]byte("RIFF\x00\x00\x00\x00WEBPsmaller"), "webp")
		if err != nil || replaced {
			t.Fatal(replaced, err)
		}
		var key string
		if err := database.Pool().QueryRow("SELECT storage_key FROM attachment_blobs WHERE id = $1", blob.ID.String()).
			Scan(&key); err != nil || key != blob.StorageKey {
			t.Fatal(key, err)
		}
		if got := read(t, f.store, key); got != original {
			t.Fatal(got)
		}
	})
}

func TestAdminCannotDeleteDriveBlobFromStorage(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newDriveFixture(t, database)
		blob := f.blobHeldByDriveItem(t, []byte("drive bytes to keep"))
		deleted, err := f.uploads.DeleteBlob(context.Background(), f.space, blob.ID)
		if err != nil || deleted {
			t.Fatal(deleted, err)
		}
		var deletedAt *int64
		var key string
		if err := database.Pool().QueryRow("SELECT deleted_at, storage_key FROM attachment_blobs WHERE id = $1",
			blob.ID.String()).Scan(&deletedAt, &key); err != nil || deletedAt != nil || key != blob.StorageKey {
			t.Fatal(deletedAt, key, err)
		}
	})
}

func TestStageExistingFileAndAdoptAnObject(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := newDriveFixture(t, database)

		// A resumable upload's staging file is staged as it is, without a shrink, and stays after the finalize.
		uploadID := id.New()
		path, err := f.uploads.TemporaryPathFor(uploadID)
		if err != nil || filepath.Base(path) != "upload-drive-"+uploadID.String() {
			t.Fatal(path, err)
		}
		content := "%PDF-1.7 exact bytes"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		staged, err := f.uploads.StageExistingFile(ctx, f.space, f.user, "dir/report.pdf", path)
		if err != nil {
			t.Fatal(err)
		}
		if staged.DisplayName != "report.pdf" || staged.DetectedMediaType != "application/pdf" ||
			staged.SizeBytes != uint64(len(content)) {
			t.Fatalf("%+v", staged)
		}
		finalization, err := f.uploads.BeginFinalization(ctx)
		if err != nil {
			t.Fatal(err)
		}
		preparedUpload, err := finalization.Prepare(ctx, staged)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := database.ImmediateTransaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pdf, err := finalization.FinalizeBlobInTransaction(ctx, tx, preparedUpload, timestampNow(t, database))
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		finalization.Close()
		if got := read(t, f.store, pdf.StorageKey); got != content {
			t.Fatal(got)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Fatal("the staging file changed", err)
		}
		if _, err := f.uploads.StageExistingFile(ctx, f.space, f.user, "x", path+"-missing"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if err := f.uploads.DeleteTemporary(ctx, path); err != nil {
			t.Fatal(err)
		}

		// The quota: 0 is unlimited, else the used bytes count.
		if _, err := database.Pool().Exec("UPDATE instance_settings SET workspace_storage_quota_bytes = 0 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		if allowed, err := f.uploads.QuotaAllows(ctx, f.space, 1<<40); err != nil || !allowed {
			t.Fatal(allowed, err)
		}
		f.blobHeldByDriveItem(t, []byte("0123456789"))
		var used int64
		if err := database.Pool().QueryRow(WorkspaceStorageUsed, f.space.String()).Scan(&used); err != nil || used != 30 {
			t.Fatal(used, err)
		}
		if _, err := database.Pool().Exec("UPDATE instance_settings SET workspace_storage_quota_bytes = 35 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		if allowed, _ := f.uploads.QuotaAllows(ctx, f.space, 5); !allowed {
			t.Fatal("5 more bytes fit")
		}
		if allowed, _ := f.uploads.QuotaAllows(ctx, f.space, 6); allowed {
			t.Fatal("6 more bytes do not fit")
		}
		if _, err := database.Pool().Exec("UPDATE instance_settings SET workspace_storage_quota_bytes = 0 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}

		// An object staged in the bucket is adopted by a server-side copy to its blob key.
		bucket, stats := fakeBucket(t)
		f.storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true})
		if err := bucket.PutBytes(ctx, "drive-uploads/x", []byte("\x89PNG\r\n\x1a\nstaged in S3")); err != nil {
			t.Fatal(err)
		}
		if _, found, err := f.uploads.AdoptS3Object(ctx, f.space, bucket, "drive-uploads/missing"); err != nil || found {
			t.Fatal(found, err)
		}
		object, found, err := f.uploads.AdoptS3Object(ctx, f.space, bucket, "drive-uploads/x")
		if err != nil || !found || object.DetectedMediaType != "image/png" || object.SizeBytes != 20 {
			t.Fatalf("%+v %v %v", object, found, err)
		}
		prepared, err := f.uploads.PrepareAdoptedUnlocked(ctx, object)
		if err != nil {
			t.Fatal(err)
		}
		finalization, err = f.uploads.BeginFinalization(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tx, err = database.ImmediateTransaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		adopted, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
		tx.Rollback()
		finalization.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, f.store, adopted.StorageKey); got != "\x89PNG\r\n\x1a\nstaged in S3" {
			t.Fatal(got)
		}
		if copies := stats.ObjectCopies(); len(copies) != 1 || copies[0] != [2]string{"drive-uploads/x", adopted.StorageKey} {
			t.Fatalf("%+v", copies)
		}
		// The same bytes again: the bucket has the blob, so nothing is copied.
		again, _, _ := f.uploads.AdoptS3Object(ctx, f.space, bucket, "drive-uploads/x")
		finalization, _ = f.uploads.BeginFinalization(ctx)
		if _, err := finalization.PrepareAdopted(ctx, again); err != nil {
			t.Fatal(err)
		}
		finalization.Close()
		if len(stats.ObjectCopies()) != 1 {
			t.Fatalf("%+v", stats.ObjectCopies())
		}
	})
}

func timestampNow(t *testing.T, database *db.Database) timestamp.Millis {
	t.Helper()
	now, err := databaseNow(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	return now
}
