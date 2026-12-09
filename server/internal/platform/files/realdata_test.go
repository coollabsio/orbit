package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/jackc/pgx/v5"
)

// TestRealDataBlobs reads every blob that a copy of a real database references from a real attachment directory,
// through the tiered store (no bucket), and checks each against its storage key and row. It runs only with
// ORBIT_PROOF_DB (a copy of the database: it is opened for writing) and ORBIT_PROOF_ATTACHMENTS (read only).
func TestRealDataBlobs(t *testing.T) {
	databasePath, attachments := os.Getenv("ORBIT_PROOF_DB"), os.Getenv("ORBIT_PROOF_ATTACHMENTS")
	if databasePath == "" || attachments == "" {
		t.Skip("set ORBIT_PROOF_DB and ORBIT_PROOF_ATTACHMENTS")
	}
	ctx := context.Background()
	database, err := db.Open(ctx, db.NewConfig(databasePath))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	store := NewTieredBlobStore(NewLocalBlobStore(attachments), NewObjectStorage(), NewAttachmentMutationCoordinator())

	rows, err := database.Pool().QueryContext(ctx, "SELECT storage_key, sha256, byte_size, deleted_at FROM attachment_blobs")
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		key, sha string
		size     int64
		deleted  bool
	}
	var blobs []row
	for rows.Next() {
		var blob row
		var deletedAt sql.NullInt64
		if err := rows.Scan(&blob.key, &blob.sha, &blob.size, &deletedAt); err != nil {
			t.Fatal(err)
		}
		blob.deleted = deletedAt.Valid
		blobs = append(blobs, blob)
	}
	rows.Close()

	tracked := map[string]bool{}
	var found, missing, mismatched, deleted int
	for _, blob := range blobs {
		tracked[blob.key] = true
		if blob.deleted {
			deleted++
			continue
		}
		reader, err := store.Open(ctx, blob.key)
		if err != nil {
			missing++
			t.Logf("missing %s: %v", blob.key, err)
			continue
		}
		digest := sha256.New()
		size, err := io.Copy(digest, reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		sum := hex.EncodeToString(digest.Sum(nil))
		if !strings.HasSuffix(blob.key, fmt.Sprintf("/%s-%d", sum, size)) || sum != blob.sha || size != blob.size {
			mismatched++
			t.Errorf("%s: read sha256 %s size %d, row %s %d", blob.key, sum, size, blob.sha, blob.size)
			continue
		}
		if _, ok, err := store.BlobModifiedAt(ctx, blob.key); err != nil || !ok {
			t.Errorf("%s: no modified time: %v", blob.key, err)
		}
		found++
	}
	inventory, err := store.Blobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	untracked := 0
	for _, object := range inventory {
		if !tracked[object.StorageKey] {
			untracked++
		}
	}
	temporary, err := store.TemporaryFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("rows %d: found %d, missing %d, mismatched %d, deleted %d; files on disk %d, untracked %d; temporary files %d",
		len(blobs), found, missing, mismatched, deleted, len(inventory), untracked, len(temporary))
	if missing > 0 || mismatched > 0 {
		t.Fail()
	}
}

// TestRealDataUploadService stages, prepares, finalizes, discards and reconciles uploads on a copy of a real
// database (ORBIT_PROOF_DB; it changes it), with a new attachment directory.
func TestRealDataUploadService(t *testing.T) {
	databasePath := os.Getenv("ORBIT_PROOF_DB")
	if databasePath == "" {
		t.Skip("set ORBIT_PROOF_DB to a copy of a database")
	}
	ctx := context.Background()
	database, err := db.Open(ctx, db.NewConfig(databasePath))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var workspaceText, userText string
	if err := database.Pool().QueryRowContext(ctx, "SELECT w.id, m.user_id FROM workspaces w JOIN memberships m ON m.workspace_id = w.id LIMIT 1").
		Scan(&workspaceText, &userText); err != nil {
		t.Fatal(err)
	}
	workspace, _ := id.Parse(workspaceText)
	user, _ := id.Parse(userText)
	exerciseUploads(t, database, workspace, user)
}

// exerciseUploads stages, prepares, finalizes, discards and reconciles uploads of workspace and user in database,
// with a new attachment directory.
func exerciseUploads(t *testing.T, database *db.Database, workspace, user id.ID) {
	ctx := context.Background()
	workspaceText := workspace.String()
	root := t.TempDir()
	store := NewTieredBlobStore(NewLocalBlobStore(root), NewObjectStorage(), NewAttachmentMutationCoordinator())
	uploads := NewUploadService(database, store, NewAttachmentMutationCoordinator(), DefaultUploadLimits())

	// A staged upload, prepared and finalized as a blob without a reference: reconcile removes it after the
	// quarantine.
	staged, err := uploads.Stage(ctx, workspace, user, "../notes.txt", strings.NewReader("proof bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if staged.DisplayName != "notes.txt" || staged.DetectedMediaType != "application/octet-stream" {
		t.Fatalf("%+v", staged)
	}
	finalization, err := uploads.BeginFinalization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := finalization.Prepare(ctx, staged)
	if err != nil {
		t.Fatal(err)
	}
	now, err := databaseNow(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := finalization.FinalizeBlobInTransaction(ctx, tx, prepared, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	finalization.Close()
	if got := read(t, store, blob.StorageKey); got != "proof bytes" {
		t.Fatal(got)
	}
	var used int64
	if err := database.Pool().QueryRowContext(ctx, WorkspaceStorageUsed, workspaceText).Scan(&used); err != nil || used < 11 {
		t.Fatal(used, err)
	}

	// The blob gets new bytes under its id, then an admin deletes it.
	replaced, err := uploads.ReplaceBlob(ctx, blob.ID.String(), blob.StorageKey, []byte("smaller"), "webp")
	if err != nil || !replaced {
		t.Fatal("replace: ", replaced, err)
	}
	var newKey string
	if err := database.Pool().QueryRowContext(ctx, "SELECT storage_key FROM attachment_blobs WHERE id = $1", blob.ID.String()).Scan(&newKey); err != nil {
		t.Fatal(err)
	}
	if got := read(t, store, newKey); got != "smaller" {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(root, blob.StorageKey)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the old bytes stayed", err)
	}
	if deleted, err := uploads.DeleteBlob(ctx, workspace, blob.ID); err != nil || !deleted {
		t.Fatal("delete: ", deleted, err)
	}
	download, err := uploads.Download(ctx, func(context.Context) (AuthorizedAttachment, error) {
		return AuthorizedAttachment{StorageKey: "deleted:" + blob.ID.String(), Deleted: true}, nil
	})
	if err != nil || !download.Deleted || download.Metadata.ContentType != "image/svg+xml" {
		t.Fatal(download, err)
	}

	// A second upload that is discarded leaves no staging file.
	discarded, err := uploads.Stage(ctx, workspace, user, "gone.bin", strings.NewReader("discard me"))
	if err != nil {
		t.Fatal(err)
	}
	if err := uploads.Discard(ctx, discarded); err != nil {
		t.Fatal(err)
	}

	// Two days later reconcile deletes the unreferenced blob; the real blobs of the copy keep their references.
	result, err := uploads.Reconcile(ctx, int64(now)+2*24*60*60*1000)
	if err != nil {
		t.Fatal(err)
	}
	var left int64
	database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM attachment_blobs WHERE id = $1", blob.ID.String()).Scan(&left)
	if _, err := os.Stat(filepath.Join(root, blob.StorageKey)); !errors.Is(err, fs.ErrNotExist) || left != 0 {
		t.Fatalf("blob stayed: %v rows %d", err, left)
	}
	if result.DeletedBlobs != 1 || result.DeletedUntrackedFiles != 1 {
		t.Fatalf("reconcile: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(root, newKey)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the deleted blob's file stayed", err)
	}
	t.Logf("reconcile: %+v", result)
}

// TestPostgresUploadService runs exerciseUploads on a new Postgres database of ORBIT_TEST_POSTGRES_URL (a server
// URL), with the Go migrations and without foreign key checks, so it needs no workspace or user rows.
func TestPostgresUploadService(t *testing.T) {
	server := os.Getenv("ORBIT_TEST_POSTGRES_URL")
	if server == "" {
		t.Skip("ORBIT_TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("orbit_go_files_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' "+
		"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	c := db.NewConfig(t.TempDir() + "/orbit.sqlite")
	c.PostgresURL = server[:strings.LastIndex(server, "/")+1] + name
	database, err := db.Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := db.Embedded("0.0.0-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(ctx, database); err != nil {
		t.Fatal(err)
	}
	database.Close()
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+name+" SET session_replication_role = replica"); err != nil {
		t.Fatal(err)
	}
	if database, err = db.Open(ctx, c); err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	exerciseUploads(t, database, id.New(), id.New())
}
