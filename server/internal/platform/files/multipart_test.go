package files

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const fiveMiB = 5 * 1024 * 1024

func fakeBucket(t *testing.T) (*S3Bucket, *FakeS3Stats) {
	t.Helper()
	config, stats, stop := StartFakeS3WithStats()
	t.Cleanup(stop)
	bucket, err := NewS3Bucket(config)
	if err != nil {
		t.Fatal(err)
	}
	return bucket, stats
}

func getBytes(t *testing.T, bucket *S3Bucket, key string) ([]byte, bool) {
	t.Helper()
	data, found, err := bucket.GetBytes(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return data, found
}

func pattern(size uint64) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i % 251)
	}
	return data
}

func TestTouchCopiesBySize(t *testing.T) {
	ctx := context.Background()
	bucket, stats := fakeBucket(t)
	if touched, err := bucket.Touch(ctx, "missing"); err != nil || touched {
		t.Fatal(touched, err)
	}
	content := make([]byte, 25)
	for i := range content {
		content[i] = 7
	}
	if err := bucket.PutBytes(ctx, "object", content); err != nil {
		t.Fatal(err)
	}
	if touched, err := bucket.Touch(ctx, "object"); err != nil || !touched || stats.SelfCopies() != 1 {
		t.Fatal(touched, err, stats.SelfCopies())
	}
	if touched, err := bucket.touchInParts(ctx, "object", 20, 10); err != nil || !touched {
		t.Fatal(touched, err)
	}
	if stats.SelfCopies() != 1 {
		t.Fatal("a large touch is a multipart copy", stats.SelfCopies())
	}
	want := []FakePartCopy{{"object", 0, 9}, {"object", 10, 19}, {"object", 20, 24}}
	if got := stats.PartCopies(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if data, _ := getBytes(t, bucket, "object"); !reflect.DeepEqual(data, content) {
		t.Fatal(data)
	}
}

func partFile(t *testing.T, directory, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMultipartRoundtripAssemblesPartsInOrder(t *testing.T) {
	ctx := context.Background()
	bucket, _ := fakeBucket(t)
	directory := t.TempDir()
	first, second := make([]byte, fiveMiB), []byte("tail")
	for i := range first {
		first[i] = 'a'
	}
	uploadID, err := bucket.CreateMultipart(ctx, "big/object")
	if err != nil {
		t.Fatal(err)
	}
	// Uploaded out of order: the object follows the part numbers.
	secondETag, err := bucket.UploadPart(ctx, "big/object", uploadID, 2, partFile(t, directory, "two", second))
	if err != nil {
		t.Fatal(err)
	}
	firstETag, err := bucket.UploadPart(ctx, "big/object", uploadID, 1, partFile(t, directory, "one", first))
	if err != nil {
		t.Fatal(err)
	}
	if _, found := getBytes(t, bucket, "big/object"); found {
		t.Fatal("visible before complete")
	}
	if err := bucket.CompleteMultipart(ctx, "big/object", uploadID,
		[]CompletedPart{{1, firstETag}, {2, secondETag}}, uint64(len(first)+len(second))); err != nil {
		t.Fatal(err)
	}
	if data, _ := getBytes(t, bucket, "big/object"); !reflect.DeepEqual(data, append(first, second...)) {
		t.Fatal("assembled object differs")
	}
}

func TestAbortMultipartLeavesNoObject(t *testing.T) {
	ctx := context.Background()
	bucket, _ := fakeBucket(t)
	uploadID, err := bucket.CreateMultipart(ctx, "aborted")
	if err != nil {
		t.Fatal(err)
	}
	etag, err := bucket.UploadPart(ctx, "aborted", uploadID, 1, partFile(t, t.TempDir(), "one", []byte("data")))
	if err != nil {
		t.Fatal(err)
	}
	if err := bucket.AbortMultipart(ctx, "aborted", uploadID); err != nil {
		t.Fatal(err)
	}
	// Aborting again is not an error.
	if err := bucket.AbortMultipart(ctx, "aborted", uploadID); err != nil {
		t.Fatal(err)
	}
	if _, found := getBytes(t, bucket, "aborted"); found {
		t.Fatal("object after abort")
	}
	if objects, err := bucket.List(ctx, "aborted"); err != nil || len(objects) != 0 {
		t.Fatal(objects, err)
	}
	// The upload is gone: completing it fails.
	if err := bucket.CompleteMultipart(ctx, "aborted", uploadID, []CompletedPart{{1, etag}}, 4); err == nil {
		t.Fatal("completed an aborted upload")
	}
}

func TestGetRangeReturnsRequestedBytes(t *testing.T) {
	ctx := context.Background()
	bucket, _ := fakeBucket(t)
	if err := bucket.PutBytes(ctx, "ranged", []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	reader, found, err := bucket.GetRange(ctx, "ranged", 2, 5)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	data, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || string(data) != "2345" {
		t.Fatal(string(data), err)
	}
	if _, found, err := bucket.GetRange(ctx, "missing", 0, 3); err != nil || found {
		t.Fatal(found, err)
	}
}

func TestCopyLargeCopiesInParts(t *testing.T) {
	ctx := context.Background()
	bucket, stats := fakeBucket(t)
	// 12.5 MiB in 5 MiB parts: two full parts and a shorter last one.
	part := uint64(fiveMiB)
	size := 2*part + part/2
	content := pattern(size)
	if err := bucket.PutBytes(ctx, "source", content); err != nil {
		t.Fatal(err)
	}
	if err := bucket.copyLargeInParts(ctx, "source", "copy", size, part); err != nil {
		t.Fatal(err)
	}
	if data, _ := getBytes(t, bucket, "copy"); !reflect.DeepEqual(data, content) {
		t.Fatal("copy differs")
	}
	want := []FakePartCopy{{"copy", 0, part - 1}, {"copy", part, 2*part - 1}, {"copy", 2 * part, size - 1}}
	if got := stats.PartCopies(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if stats.UploadsInFlight() != 0 {
		t.Fatal(stats.UploadsInFlight())
	}
	// The public entry point copies an object smaller than 1 GiB as one part.
	if err := bucket.CopyLarge(ctx, "source", "copy-2", size); err != nil {
		t.Fatal(err)
	}
	if data, _ := getBytes(t, bucket, "copy-2"); !reflect.DeepEqual(data, content) {
		t.Fatal("copy-2 differs")
	}
	if copies := stats.PartCopies(); len(copies) != 4 || copies[3] != (FakePartCopy{"copy-2", 0, size - 1}) {
		t.Fatalf("%+v", copies)
	}
	// Copy up to 5 GiB is one CopyObject.
	if err := bucket.Copy(ctx, "source", "copy-3", size); err != nil {
		t.Fatal(err)
	}
	if got := stats.ObjectCopies(); !reflect.DeepEqual(got, [][2]string{{"source", "copy-3"}}) {
		t.Fatalf("%+v", got)
	}
	if data, _ := getBytes(t, bucket, "copy-3"); !reflect.DeepEqual(data, content) {
		t.Fatal("copy-3 differs")
	}
}

func TestCopyLargeAbortsTheUploadWhenAPartFails(t *testing.T) {
	ctx := context.Background()
	bucket, stats := fakeBucket(t)
	part := uint64(fiveMiB)
	if err := bucket.PutBytes(ctx, "source", make([]byte, 2*part)); err != nil {
		t.Fatal(err)
	}
	// The size claims a third part that the source does not have: that part copy fails.
	if err := bucket.copyLargeInParts(ctx, "source", "copy", 3*part, part); err == nil {
		t.Fatal("copied a missing part")
	}
	if len(stats.PartCopies()) != 3 {
		t.Fatal("two parts copied, the third failed", stats.PartCopies())
	}
	if _, found := getBytes(t, bucket, "copy"); found {
		t.Fatal("object after a failed copy")
	}
	if stats.UploadsInFlight() != 0 {
		t.Fatal("the upload was not aborted")
	}
}

func readRange(t *testing.T, store BlobStore, key string, start, end uint64) []byte {
	t.Helper()
	reader, err := store.OpenRange(context.Background(), key, start, end)
	if err != nil {
		t.Fatalf("open %s %d-%d: %v", key, start, end, err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestOpenRangeLocalAndS3TiersAgree(t *testing.T) {
	ctx := context.Background()
	local := NewLocalBlobStore(t.TempDir())
	storage := NewObjectStorage()
	store := NewTieredBlobStore(local, storage, NewAttachmentMutationCoordinator())
	content := pattern(1000)
	stored, err := store.Install(ctx, stage(t, store, id.New(), content))
	if err != nil {
		t.Fatal(err)
	}
	key := stored.StorageKey
	ranges := [][2]uint64{{0, 0}, {10, 19}, {999, 999}, {990, 999}, {500, 5000}, {0, 999}, {1000, 1010}, {5, 4}}
	var fromDisk [][]byte
	for _, r := range ranges {
		data := readRange(t, store, key, r[0], r[1])
		want := []byte{}
		if r[0] < 1000 && r[1] >= r[0] {
			want = content[r[0] : min(r[1], 999)+1]
		}
		if !reflect.DeepEqual(data, want) {
			t.Fatalf("local %v: %d bytes", r, len(data))
		}
		fromDisk = append(fromDisk, data)
	}
	uploads := NewUploadService(nil, store, NewAttachmentMutationCoordinator(), DefaultUploadLimits())
	reader, err := uploads.OpenBlobRange(ctx, key, 10, 19)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	// The default of a store that cannot seek reads and skips.
	whole, err := local.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	skipped, err := SkipToRange(whole, 990, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(skipped); !reflect.DeepEqual(data, content[990:]) {
		t.Fatal("skip", len(data))
	}
	skipped.Close()

	// After the move the blob is only in the bucket: the same ranges.
	bucket, _ := fakeBucket(t)
	storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true})
	if moved, err := store.MoveBlobs(ctx); err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	if blobs, _ := local.Blobs(ctx); len(blobs) != 0 {
		t.Fatalf("%+v", blobs)
	}
	for i, r := range ranges {
		// A range that starts past the end is a 416 from S3; only ranges that start inside the object compare.
		if r[0] < 1000 && r[1] >= r[0] {
			if data := readRange(t, store, key, r[0], r[1]); !reflect.DeepEqual(data, fromDisk[i]) {
				t.Fatalf("bucket %v: %d bytes", r, len(data))
			}
		}
	}
	if _, err := store.OpenRange(ctx, "blobs/none/missing", 0, 3); err == nil {
		t.Fatal("opened a missing blob")
	}
}

func TestMoveOverSinglePutLimitUsesMultipart(t *testing.T) {
	ctx := context.Background()
	local := NewLocalBlobStore(t.TempDir())
	storage := NewObjectStorage()
	// Threshold 100 bytes, parts of 64 bytes.
	store := NewTieredBlobStore(local, storage, NewAttachmentMutationCoordinator()).withMultipartLimits(100, 64)
	big, small := pattern(200), make([]byte, 100)
	for i := range small {
		small[i] = 9
	}
	bigStored, err := store.Install(ctx, stage(t, store, id.New(), big))
	if err != nil {
		t.Fatal(err)
	}
	smallStored, err := store.Install(ctx, stage(t, store, id.New(), small))
	if err != nil {
		t.Fatal(err)
	}
	bucket, stats := fakeBucket(t)
	storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true})
	if moved, err := store.MoveBlobs(ctx); err != nil || moved != 2 {
		t.Fatal(moved, err)
	}
	if blobs, _ := local.Blobs(ctx); len(blobs) != 0 {
		t.Fatalf("%+v", blobs)
	}
	if data, _ := getBytes(t, bucket, bigStored.StorageKey); !reflect.DeepEqual(data, big) {
		t.Fatal("big differs")
	}
	if data, _ := getBytes(t, bucket, smallStored.StorageKey); !reflect.DeepEqual(data, small) {
		t.Fatal("small differs")
	}
	// 200 bytes in 64-byte parts: 64, 64, 64, 8. The 100-byte file is not above the threshold: one PUT.
	key := bigStored.StorageKey
	want := []FakePartUpload{{key, 1, 64}, {key, 2, 64}, {key, 3, 64}, {key, 4, 8}}
	if got := stats.PartUploads(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if stats.CompletedUploads() != 1 || stats.UploadsInFlight() != 0 {
		t.Fatal(stats.CompletedUploads(), stats.UploadsInFlight())
	}
	// A new install above the threshold goes up in parts too.
	if _, err := store.Install(ctx, stage(t, store, id.New(), pattern(150))); err != nil {
		t.Fatal(err)
	}
	if stats.CompletedUploads() != 2 {
		t.Fatal(stats.CompletedUploads())
	}

	// A file that vanishes before the upload leaves no open upload.
	if err := bucket.PutFileMultipart(ctx, "gone", "/nonexistent/orbit-part-source", 64); err == nil {
		t.Fatal("uploaded a missing file")
	}
	if stats.UploadsInFlight() != 0 {
		t.Fatal(stats.UploadsInFlight())
	}
}

func TestABlobThatCannotMoveDoesNotStopTheOthers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without permissions")
	}
	ctx := context.Background()
	local := NewLocalBlobStore(t.TempDir())
	storage := NewObjectStorage()
	store := NewTieredBlobStore(local, storage, NewAttachmentMutationCoordinator())
	var keys []string
	for _, contents := range []string{"one", "two", "three"} {
		stored, err := store.Install(ctx, stage(t, store, id.New(), []byte(contents)))
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, stored.StorageKey)
	}
	bucket, _ := fakeBucket(t)
	storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true})
	// The first blob of the pass cannot be read.
	blobs, err := local.Blobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first := blobs[0]
	if err := os.Chmod(first.Path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MoveBlobs(ctx); err == nil {
		t.Fatal("the pass reported no error")
	}
	for _, key := range keys {
		if _, found := getBytes(t, bucket, key); found != (key != first.StorageKey) {
			t.Fatal(key, found)
		}
	}
	if status, known := store.Status(); !known || status.Remaining != 1 || status.Error == nil {
		t.Fatalf("%+v %v", status, known)
	}

	if err := os.Chmod(first.Path, 0o600); err != nil {
		t.Fatal(err)
	}
	if moved, err := store.MoveBlobs(ctx); err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	if _, found := getBytes(t, bucket, first.StorageKey); !found {
		t.Fatal("not moved")
	}
	if status, known := store.Status(); !known || status != (BlobMoveStatus{}) {
		t.Fatalf("%+v", status)
	}
}

func TestAnUnreachableBucketEndsThePass(t *testing.T) {
	ctx := context.Background()
	local := NewLocalBlobStore(t.TempDir())
	storage := NewObjectStorage()
	store := NewTieredBlobStore(local, storage, NewAttachmentMutationCoordinator())
	for _, contents := range []string{"one", "two"} {
		if _, err := store.Install(ctx, stage(t, store, id.New(), []byte(contents))); err != nil {
			t.Fatal(err)
		}
	}
	config, stop := StartFakeS3()
	stop()
	bucket, err := NewS3Bucket(config)
	if err != nil {
		t.Fatal(err)
	}
	storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true})
	_, err = store.MoveBlobs(ctx)
	if !IsUnreachable(err) {
		t.Fatal(err)
	}
	if status, _ := store.Status(); status.Remaining != 2 {
		t.Fatalf("%+v", status)
	}
}
