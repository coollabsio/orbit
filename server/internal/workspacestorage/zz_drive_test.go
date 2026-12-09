package workspacestorage_test

import (
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// A Drive file is listed as a Drive use without its name, and an admin cannot delete it here.
func TestLargestFilesListDriveFilesWithoutNames(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		blobID := f.blob(t, database, 700)
		drive := id.New()
		exec(t, database, "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at) "+
			"VALUES ($1, $2, 'personal', $3, $3, 1, 1)", drive, f.workspaceID, f.ownerID)
		exec(t, database, "INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, blob_id, "+
			"media_type, byte_size, created_by, updated_by, created_at, updated_at) VALUES ($1, $2, $3, 'file', "+
			"'salaries.xlsx', 'salaries.xlsx', $4, 'application/octet-stream', 700, $5, $5, 1, 1)",
			id.New(), f.workspaceID, drive, blobID, f.ownerID)
		status, storage := f.admin.call("GET", f.base, "")
		files := storage["largest_files"].([]any)
		if status != http.StatusOK || len(files) != 1 {
			t.Fatalf("%d %v", status, storage)
		}
		file := files[0].(map[string]any)
		if file["name"] != nil || compact(file["uses"]) != `[{"kind":"drive","title":null}]` {
			t.Fatalf("drive use: %s", compact(file))
		}
		if status, body := f.admin.call("DELETE", f.base+"/files/"+blobID.String(), ""); status != http.StatusNotFound {
			t.Fatalf("delete: %d %v", status, body)
		}
		var deleted *int64
		if err := database.Pool().QueryRow("SELECT deleted_at FROM attachment_blobs WHERE id = $1", blobID).
			Scan(&deleted); err != nil || deleted != nil {
			t.Fatalf("a Drive blob was deleted: %v %v", deleted, err)
		}
	})
}
