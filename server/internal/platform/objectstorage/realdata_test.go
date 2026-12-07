package objectstorage

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

// TestRealDataSettingsAndImages reads the storage settings of a copy of a real database (ORBIT_PROOF_DB; it
// changes it), applies them with and without ORBIT_S3_* overrides, and moves a profile picture kept in the
// database to the blob store.
func TestRealDataSettingsAndImages(t *testing.T) {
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
	appKey := config.AppKey{1}

	saved, err := LoadSaved(ctx, database, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("saved: bucket %v, attachments %v, backups %v, schedule %s, keep %d days, workspace buckets %d",
		saved.Installation.S3 != nil, saved.Installation.AttachmentsInS3, saved.Installation.BackupsInS3,
		saved.Installation.BackupSchedule, saved.Installation.S3KeepDeletedDays, len(saved.Workspaces))
	storage := files.NewObjectStorage()
	applied := NewApplied(database, storage, nil, &appKey)
	if err := applied.ApplyAndKeep(&saved); err != nil {
		t.Fatal(err)
	}
	if err := applied.ReloadSaved(ctx); err != nil {
		t.Fatal(err)
	}

	on, daily, days := true, config.BackupDaily, uint32(7)
	environment := &config.InstanceConfig{
		S3: &config.S3Config{Endpoint: "https://s3.example.com", Bucket: "orbit", Prefix: "/env/",
			AccessKeyID: "key", SecretAccessKey: "secret"},
		AttachmentsInS3: &on, BackupSchedule: &daily, S3KeepDeletedDays: &days,
	}
	overridden, err := LoadSaved(ctx, database, environment)
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(storage, &overridden, &appKey); err != nil {
		t.Fatal(err)
	}
	state := storage.Current()
	if state.Bucket == nil || state.Bucket.Config().Prefix != "env" || !state.Attachments ||
		state.KeepReleasedMillis != 7*24*60*60*1000 || overridden.Installation.BackupSchedule != config.BackupDaily {
		t.Fatalf("%+v %+v", state, overridden.Installation)
	}
	again, _ := LoadSaved(ctx, database, environment)
	if !reflect.DeepEqual(overridden, again) {
		t.Fatal("two reads of the same settings differ")
	}

	// A profile picture saved before migration 0046 moves to the blob store.
	var userID string
	if err := database.Pool().QueryRowContext(ctx,
		"SELECT id FROM users WHERE id NOT IN (SELECT user_id FROM user_avatars) LIMIT 1").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	picture := []byte("\x89PNG\r\n\x1a\nnot really a picture")
	if _, err := database.Pool().ExecContext(ctx,
		"INSERT INTO user_avatars (user_id, mime_type, bytes, updated_at) VALUES ($1, 'image/png', $2, 0)", userID, picture); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	mutations := files.NewAttachmentMutationCoordinator()
	store := files.NewTieredBlobStore(files.NewLocalBlobStore(root), files.NewObjectStorage(), mutations)
	uploads := files.NewUploadService(database, store, mutations, files.DefaultUploadLimits())
	moved, err := MoveImagesToBlobs(ctx, database, uploads)
	if err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	var storageKey string
	if err := database.Pool().QueryRowContext(ctx,
		"SELECT b.storage_key FROM user_avatars a JOIN attachment_blobs b ON b.id = a.blob_id WHERE a.user_id = $1 AND a.bytes IS NULL",
		userID).Scan(&storageKey); err != nil {
		t.Fatal(err)
	}
	data, err := uploads.ReadBlob(ctx, storageKey)
	if err != nil || string(data) != string(picture) {
		t.Fatal(string(data), err)
	}
	t.Logf("moved the profile picture of a user to %s", storageKey)
}
