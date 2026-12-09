package workspaces_test

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// A removed member gets Drive's leaver cleanup in the removal's transaction.
func TestRemovingAMemberRunsDriveCleanup(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		admin := e.person("drive-leaver@example.com")
		membership := e.addMember(admin.userID, "admin")
		type call struct {
			workspace, user id.ID
			membershipRows  int64
		}
		var calls []call
		saved := hooks.DriveLeaverCleanup
		t.Cleanup(func() { hooks.DriveLeaverCleanup = saved })
		hooks.DriveLeaverCleanup = func(ctx context.Context, tx *sql.Tx, workspaceID, userID id.ID, now timestamp.Millis) error {
			c := call{workspace: workspaceID, user: userID}
			err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM memberships WHERE workspace_id = $1 AND user_id = $2",
				workspaceID, userID).Scan(&c.membershipRows)
			calls = append(calls, c)
			return err
		}
		if removed := e.owner.do("DELETE", e.base+"/members/"+membership.String()+"?expected_version=0", nil); removed.status != http.StatusNoContent {
			t.Fatalf("remove: %d %s", removed.status, removed.raw)
		}
		if len(calls) != 1 || calls[0].workspace.String() != e.workspace || calls[0].user != admin.userID ||
			calls[0].membershipRows != 0 {
			t.Fatalf("calls: %+v", calls)
		}
	})
}

// A purged workspace takes its Drive items with it (a folder and the file in it), so its blobs can go.
func TestPurgeDeletesTheDriveItemsOfAnExpiredWorkspace(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		ctx := context.Background()
		owner := e.owner.userID
		if deleted := e.owner.do("DELETE", e.base+"?expected_version=0", nil); deleted.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", deleted.status, deleted.raw)
		}
		old := timestamp.Now().Int64() - 31*day
		e.exec("UPDATE workspaces SET deleted_at = $1 WHERE id = $2", old, e.workspace)
		blobID, drive, folder := id.New(), id.New(), id.New()
		e.exec("INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, quarantine_until) "+
			"VALUES ($1, $2, 'drive-sha', 1, $3, $4, $5)", blobID, e.workspace, "blobs/"+e.workspace+"/drive", old, old)
		e.exec("INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at) "+
			"VALUES ($1, $2, 'personal', $3, $3, 1, 1)", drive, e.workspace, owner)
		e.exec("INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, created_by, updated_by, "+
			"created_at, updated_at) VALUES ($1, $2, $3, 'folder', 'Plans', 'plans', $4, $4, 1, 1)",
			folder, e.workspace, drive, owner)
		e.exec("INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, blob_id, media_type, "+
			"byte_size, created_by, updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, 'file', 'a.txt', 'a.txt', "+
			"$5, 'text/plain', 1, $6, $6, 1, 1)", id.New(), e.workspace, drive, folder, blobID, owner)

		summary, err := e.store.PurgeRetention(ctx, timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if summary.WorkspacesPurged != 1 || summary.AttachmentReferencesPurged < 2 {
			t.Fatalf("summary: %+v", summary)
		}
		for _, table := range []string{"workspaces", "drives", "drive_items", "attachment_blobs"} {
			if n := e.count("SELECT COUNT(*) FROM " + table); n != 0 {
				t.Fatalf("%s was not purged: %d", table, n)
			}
		}
	})
}

// failingReleases is a blob store whose releases fail with the error of their key.
type failingReleases struct {
	files.BlobStore
	failures map[string]error
	released []string
}

func (f *failingReleases) Release(ctx context.Context, key string) error {
	if err := f.failures[key]; err != nil {
		return err
	}
	f.released = append(f.released, key)
	return nil
}

// A file that cannot be deleted does not hold up the others; an unreachable bucket ends the run. A failed file is
// queued again for the next run.
func TestQueuedFileDeletionsGoOnPastAFailure(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		ctx := context.Background()
		queue := func(keys ...string) {
			for i, key := range keys {
				e.exec("INSERT INTO attachment_file_deletions (id, path_kind, path, created_at) VALUES ($1, 'blob', $2, $3)",
					id.New(), key, int64(i+1))
			}
		}
		broken := errors.New("access denied")
		unreachable := &files.S3Error{Kind: files.S3ErrorRequest, Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
		store := &failingReleases{BlobStore: files.NewLocalBlobStore(t.TempDir()),
			failures: map[string]error{"blobs/broken": broken, "blobs/unreachable": unreachable}}
		retention := workspaces.NewRetention(e.store, store, files.NewAttachmentMutationCoordinator())

		queue("blobs/a", "blobs/broken", "blobs/b")
		if err := retention.Run(ctx); !errors.Is(err, broken) {
			t.Fatalf("run: %v", err)
		}
		if len(store.released) != 2 || store.released[0] != "blobs/a" || store.released[1] != "blobs/b" {
			t.Fatalf("released: %v", store.released)
		}
		if queued := e.count("SELECT COUNT(*) FROM attachment_file_deletions WHERE path = 'blobs/broken'"); queued != 1 {
			t.Fatalf("the failed file was not queued again: %d", queued)
		}

		e.exec("DELETE FROM attachment_file_deletions")
		store.released = nil
		queue("blobs/unreachable", "blobs/c")
		if err := retention.Run(ctx); !files.IsUnreachable(err) {
			t.Fatalf("run: %v", err)
		}
		if len(store.released) != 0 || e.count("SELECT COUNT(*) FROM attachment_file_deletions") != 2 {
			t.Fatalf("an unreachable bucket did not end the run: %v", store.released)
		}
	})
}
