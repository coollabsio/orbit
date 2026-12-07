package files

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// TestRealS3 runs the S3 client and the tiered store against a real S3-compatible server (MinIO, MaxIO, ...),
// which checks the signatures the fake server does not. It runs only with ORBIT_PROOF_S3_ENDPOINT,
// ORBIT_PROOF_S3_ACCESS_KEY and ORBIT_PROOF_S3_SECRET_KEY, and creates a bucket of its own.
func TestRealS3(t *testing.T) {
	endpoint := os.Getenv("ORBIT_PROOF_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set ORBIT_PROOF_S3_ENDPOINT, ORBIT_PROOF_S3_ACCESS_KEY and ORBIT_PROOF_S3_SECRET_KEY")
	}
	ctx := context.Background()
	config := S3Config{Endpoint: endpoint, Bucket: "orbit-proof-" + id.New().String()[24:], Prefix: "/proof/",
		AccessKeyID: os.Getenv("ORBIT_PROOF_S3_ACCESS_KEY"), SecretAccessKey: os.Getenv("ORBIT_PROOF_S3_SECRET_KEY"), PathStyle: true}
	bucket, err := NewS3Bucket(config)
	if err != nil {
		t.Fatal(err)
	}
	response, err := bucket.send(bucket.request(ctx, http.MethodPut, "", nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := closeSuccess(response); err != nil {
		t.Fatal("create bucket: ", err)
	}

	if err := bucket.Probe(ctx); err != nil {
		t.Fatal("probe: ", err)
	}
	key := "blobs/odd name/a b+c&d=é~(1).txt"
	if err := bucket.PutBytes(ctx, key, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if data, found, err := bucket.GetBytes(ctx, key); err != nil || !found || string(data) != "hello" {
		t.Fatal(string(data), found, err)
	}
	objects, err := bucket.List(ctx, "blobs/odd name/")
	if err != nil || len(objects) != 1 || objects[0].Key != key || objects[0].Size != 5 || objects[0].LastModifiedMillis == 0 {
		t.Fatalf("%+v %v", objects, err)
	}
	if _, found, err := bucket.LastModified(ctx, key); err != nil || !found {
		t.Fatal(found, err)
	}
	if touched, err := bucket.Touch(ctx, key); err != nil || !touched {
		t.Fatal("touch: ", touched, err)
	}
	if touched, err := bucket.Touch(ctx, "blobs/missing"); err != nil || touched {
		t.Fatal("touch missing: ", touched, err)
	}
	path := filepath.Join(t.TempDir(), "download")
	if found, err := bucket.GetToFile(ctx, key, path); err != nil || !found {
		t.Fatal(found, err)
	}
	if found, err := bucket.GetToFile(ctx, "blobs/missing", path); err != nil || found {
		t.Fatal(found, err)
	}
	if err := bucket.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if any, err := bucket.Any(ctx, "blobs/"); err != nil || any {
		t.Fatal(any, err)
	}

	wrong := config
	wrong.SecretAccessKey = "not the secret"
	refused, _ := NewS3Bucket(wrong)
	var s3Error *S3Error
	if err := refused.PutBytes(ctx, "x", []byte("x")); !errors.As(err, &s3Error) || s3Error.Kind != S3ErrorStatus {
		t.Fatal(err)
	} else {
		t.Logf("wrong secret: %v; summary: %s", err, s3Error.Summary())
	}

	// The tiered store moves a blob to the bucket and back.
	root := t.TempDir()
	storage := NewObjectStorage()
	store := NewTieredBlobStore(NewLocalBlobStore(root), storage, NewAttachmentMutationCoordinator())
	stored, err := store.Install(ctx, stage(t, store, id.New(), []byte("tiered blob")))
	if err != nil {
		t.Fatal(err)
	}
	storage.Configure(ObjectStorageState{Bucket: bucket, Attachments: true, KeepReleasedMillis: S3DeleteDelayMillis})
	if moved, err := store.MoveBlobs(ctx); err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	if got := read(t, store, stored.StorageKey); got != "tiered blob" {
		t.Fatal(got)
	}
	if objects, _ := bucket.List(ctx, "blobs/"); len(objects) != 1 {
		t.Fatalf("%+v", objects)
	}
	storage.Configure(ObjectStorageState{Bucket: bucket, KeepReleasedMillis: S3DeleteDelayMillis})
	if moved, err := store.MoveBlobs(ctx); err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, stored.StorageKey)); err != nil || string(data) != "tiered blob" {
		t.Fatal(string(data), err)
	}
	if err := bucket.Probe(ctx); err != nil {
		t.Fatal(err)
	}
}
