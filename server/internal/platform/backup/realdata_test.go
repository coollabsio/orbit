package backup

// A proof on backups that a real server wrote (this version or an older one): every snapshot in ORBIT_PROOF_BACKUPS
// verifies, and its workspaces and attachment blobs read back with the key in ORBIT_APP_KEY. The test skips
// without them and prints only counts.

import (
	"context"
	"os"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

func TestReadsRealSnapshots(t *testing.T) {
	root := os.Getenv("ORBIT_PROOF_BACKUPS")
	appKey, ok := config.ParseAppKey(os.Getenv("ORBIT_APP_KEY"))
	if root == "" || !ok {
		t.Skip("set ORBIT_PROOF_BACKUPS and ORBIT_APP_KEY")
	}
	ctx := context.Background()
	service, err := NewService(root, t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	service.WithAppKey(&appKey)
	snapshots, err := service.List(ctx)
	if err != nil || len(snapshots) == 0 {
		t.Fatalf("list: %d, %v", len(snapshots), err)
	}
	for _, snapshot := range snapshots {
		if _, err := service.VerifiedSnapshot(ctx, snapshot.ID); err != nil {
			t.Fatalf("%s: %v", snapshot.ID, err)
		}
		reader, err := service.SnapshotReader(snapshot)
		if err != nil {
			t.Fatalf("%s: %v", snapshot.ID, err)
		}
		workspaces, err := reader.Rows(ctx, "workspaces", []string{"id", "name"}, func(SnapshotRow) bool { return true })
		if err != nil || len(workspaces) == 0 {
			t.Fatalf("%s workspaces: %d, %v", snapshot.ID, len(workspaces), err)
		}
		blobs, err := reader.Rows(ctx, "attachment_blobs", []string{"storage_key"}, func(SnapshotRow) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, blob := range blobs {
			key, _ := blob.Get("storage_key")
			if _, ok, err := reader.Attachment(key); err != nil {
				t.Fatalf("%s %s: %v", snapshot.ID, key, err)
			} else if ok {
				found++
			}
		}
		reader.Close()
		t.Logf("%s (%s, by %s): %d workspaces, %d of %d blobs read", snapshot.ID, snapshot.Manifest.Database,
			snapshot.Manifest.ApplicationVersion, len(workspaces), found, len(blobs))
	}
}
