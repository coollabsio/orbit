package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func TestStorageKeysAndPaths(t *testing.T) {
	store := NewLocalBlobStore("/data/attachments")
	workspace, err := id.Parse("01890a5d-ac96-774b-bcce-b302099a8057")
	if err != nil {
		t.Fatal(err)
	}
	upload := &StagedUpload{WorkspaceID: workspace, SHA256: "ab12", SizeBytes: 42}
	if key := blobStorageKey(upload); key != "blobs/01890a5d-ac96-774b-bcce-b302099a8057/ab12-42" {
		t.Fatal(key)
	}
	path, err := store.Path("blobs/w/ab12-42")
	if err != nil || path != "/data/attachments/blobs/w/ab12-42" {
		t.Fatal(path, err)
	}
	for _, unsafe := range []string{"/etc/passwd", "../x", "blobs/../../x", "./blobs/x", "blobs/.."} {
		var unsafeError *UnsafeStorageKeyError
		if _, err := store.Path(unsafe); !errors.As(err, &unsafeError) || err.Error() != "unsafe blob storage key "+unsafe {
			t.Errorf("%s: %v", unsafe, err)
		}
	}
	if err := store.DeleteTemporary(context.Background(), "/data/attachments/blobs/w/ab12-42"); err == nil {
		t.Error("deleted a blob as a temporary file")
	}
}

// stage writes data as a staged upload of workspace, as UploadService.Stage does without the database.
func stage(t *testing.T, store BlobStore, workspace id.ID, data []byte) *StagedUpload {
	t.Helper()
	path, err := store.CreateTemporary()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return &StagedUpload{ID: id.New(), WorkspaceID: workspace, OwnerID: id.New(), SHA256: hex.EncodeToString(sum[:]),
		SizeBytes: uint64(len(data)), DetectedMediaType: detectMediaType(data), temporaryPath: path}
}

func read(t *testing.T, store BlobStore, key string) string {
	t.Helper()
	reader, err := store.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("open %s: %v", key, err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestTieredStoreMovesBlobsBetweenDiskAndBuckets(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	local := NewLocalBlobStore(root)
	storage := NewObjectStorage()
	store := NewTieredBlobStore(local, storage, NewAttachmentMutationCoordinator())
	workspace, other := id.New(), id.New()

	// No bucket: the blob is a local file.
	first, err := store.Install(ctx, stage(t, store, workspace, []byte("first file")))
	if err != nil || first.Deduplicated {
		t.Fatal(first, err)
	}
	if _, err := os.Stat(filepath.Join(root, first.StorageKey)); err != nil {
		t.Fatal(err)
	}
	if again, err := store.Install(ctx, stage(t, store, workspace, []byte("first file"))); err != nil || !again.Deduplicated {
		t.Fatal(again, err)
	}

	// Attachments go to S3: the mover uploads the local blob and removes the file; reads find it in S3.
	config, stop := StartFakeS3()
	defer stop()
	bucket, err := NewS3Bucket(config)
	if err != nil {
		t.Fatal(err)
	}
	storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true, KeepReleasedMillis: 1234})
	if _, known := store.Status(); known {
		t.Fatal("status known before a pass")
	}
	moved, err := store.MoveBlobs(ctx)
	if err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	if status, known := store.Status(); !known || status.Remaining != 0 || status.Error != nil {
		t.Fatal(status, known)
	}
	if _, err := os.Stat(filepath.Join(root, first.StorageKey)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("local copy stayed", err)
	}
	if got := read(t, store, first.StorageKey); got != "first file" {
		t.Fatal(got)
	}
	second, err := store.Install(ctx, stage(t, store, other, []byte("second file")))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := store.Install(ctx, stage(t, store, other, []byte("second file"))); err != nil || !again.Deduplicated {
		t.Fatal("an S3 install of the same bytes is a deduplication", again, err)
	}
	blobs, err := store.Blobs(ctx)
	if err != nil || len(blobs) != 2 || blobs[0].Path != "" || blobs[0].KeepUntrackedMillis != 1234 {
		t.Fatalf("%+v %v", blobs, err)
	}
	if _, found, err := store.BlobModifiedAt(ctx, second.StorageKey); err != nil || !found {
		t.Fatal(found, err)
	}
	if temporary, _ := store.TemporaryFiles(ctx); len(temporary) != 0 {
		t.Fatalf("staging files stayed: %+v", temporary)
	}

	// A workspace connects its own bucket: its blob moves there from the installation's bucket.
	ownConfig, stopOwn := StartFakeS3()
	defer stopOwn()
	ownConfig.Prefix = "own"
	own, err := NewS3Bucket(ownConfig)
	if err != nil {
		t.Fatal(err)
	}
	storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true, KeepReleasedMillis: 1234,
		WorkspaceBuckets: map[string]WorkspaceBucket{other.String(): {Bucket: own, Active: true}}})
	if _, err := store.MoveBlobs(ctx); err != nil {
		t.Fatal(err)
	}
	if status, known := store.WorkspaceStatus(other.String()); !known || status.Remaining != 0 || status.Error != nil {
		t.Fatal(status, known)
	}
	if objects, _ := own.List(ctx, "blobs/"); len(objects) != 1 || objects[0].Key != second.StorageKey {
		t.Fatalf("%+v", objects)
	}
	if objects, _ := bucket.List(ctx, "blobs/"); len(objects) != 1 || objects[0].Key != first.StorageKey {
		t.Fatalf("%+v", objects)
	}
	if got := read(t, store, second.StorageKey); got != "second file" {
		t.Fatal(got)
	}

	// Attachments off and the workspace bucket removed: everything comes back to the disk.
	storage.Configure(ObjectStorageState{Bucket: bucket, KeepReleasedMillis: 1234,
		WorkspaceBuckets: map[string]WorkspaceBucket{other.String(): {Bucket: own, Active: false}}})
	if _, err := store.MoveBlobs(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{first.StorageKey, second.StorageKey} {
		if data, err := os.ReadFile(filepath.Join(root, key)); err != nil || len(data) == 0 {
			t.Fatal(key, err)
		}
	}
	if objects, _ := bucket.List(ctx, ""); len(objects) != 0 {
		t.Fatalf("%+v", objects)
	}
	if objects, _ := own.List(ctx, ""); len(objects) != 0 {
		t.Fatalf("%+v", objects)
	}

	// Release removes the local file and keeps nothing else; a missing blob is "not found".
	if err := store.Release(ctx, first.StorageKey); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(ctx, first.StorageKey); !errors.Is(err, fs.ErrNotExist) ||
		err.Error() != "blob storage I/O failed at "+first.StorageKey+": entity not found" {
		t.Fatal(err)
	}
}

func TestPauseWaitsForMutationsAndHonoursCancel(t *testing.T) {
	coordinator := NewAttachmentMutationCoordinator()
	release, err := coordinator.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := coordinator.Pause(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	release()
	resume, err := coordinator.Pause(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Begin(cancelled); err == nil {
		t.Fatal("a mutation started during a pause")
	}
	resume()
}
