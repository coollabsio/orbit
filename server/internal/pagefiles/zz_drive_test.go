package pagefiles_test

import (
	"context"
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// "Save to Drive" checks a page file as its download does: whoever may read the page.
func TestAuthorizeDownloadFollowsThePage(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
			files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
		store := pagefiles.NewStore(database, uploads)
		owner := testdb.User(t, database, "owner@example.com")
		member := testdb.User(t, database, "member@example.com")
		guest := testdb.User(t, database, "guest@example.com")
		workspace := testdb.Workspace(t, database, owner, "Orbit")
		testdb.Member(t, database, workspace, member, "member")
		testdb.Member(t, database, workspace, guest, "guest")
		// A private page of the owner: nobody else may read it.
		page, now := id.New(), timestamp.Now()
		if _, err := database.Pool().ExecContext(ctx, "INSERT INTO pages (id, workspace_id, owner_id, title, position, "+
			"creator_id, updated_by, created_at, updated_at) VALUES ($1, $2, $3, 'Notes', 1, $3, $3, $4, $4)",
			page, workspace, owner, now); err != nil {
			t.Fatal(err)
		}
		file, err := store.CreateFromBytes(ctx, workspace, page, owner, "notes.txt", []byte("hello drive"), "")
		if err != nil {
			t.Fatal(err)
		}

		attachment, err := store.AuthorizeDownload(ctx, workspace, file.ID, owner)
		if err != nil || attachment.DisplayName != "notes.txt" || attachment.MediaType != file.MimeType ||
			attachment.StorageKey == "" || attachment.Deleted {
			t.Fatalf("%+v %v", attachment, err)
		}
		for name, c := range map[string]struct{ workspace, file, actor id.ID }{
			"a member who may not read the page": {workspace, file.ID, member},
			"a guest":                            {workspace, file.ID, guest},
			"another workspace":                  {id.New(), file.ID, owner},
			"an unknown file":                    {workspace, id.New(), owner},
		} {
			if _, err := store.AuthorizeDownload(ctx, c.workspace, c.file, c.actor); !errors.Is(err, pagefiles.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := database.Pool().ExecContext(ctx, "UPDATE pages SET deleted_at = $1 WHERE id = $2", now, page); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AuthorizeDownload(ctx, workspace, file.ID, owner); !errors.Is(err, pagefiles.ErrNotFound) {
			t.Errorf("a trashed page: %v", err)
		}
	})
}
