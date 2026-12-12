package attachments_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func userID(t *testing.T, database *db.Database, email string) id.ID {
	t.Helper()
	var text string
	if err := database.Pool().QueryRow("SELECT id FROM users WHERE email = $1", email).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return id.MustParse(text)
}

// "Save to Drive" checks an attachment as its download does: whoever may read the task.
func TestAuthorizeDownloadFollowsTheTask(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := setup(t, database)
		store := attachments.NewStore(database, nil)
		open := id.MustParse(f.owner.upload("POST", f.task+"/attachments", "one.png", png).json(t)["id"].(string))
		privateTask := "/api/v1/workspaces/" + f.workspaceID.String() + "/tasks/" + f.privateTask.String()
		hidden := id.MustParse(f.owner.upload("POST", privateTask+"/attachments", "secret.png", png).json(t)["id"].(string))
		member := attachments.MemberCaller(userID(t, database, "member@example.com"))

		attachment, err := store.AuthorizeDownload(ctx, member, f.workspaceID, open)
		if err != nil || attachment.DisplayName != "one.png" || attachment.MediaType != "image/png" ||
			attachment.StorageKey == "" || attachment.Deleted {
			t.Fatalf("%+v %v", attachment, err)
		}
		owner := attachments.MemberCaller(userID(t, database, "owner@example.com"))
		if _, err := store.AuthorizeDownload(ctx, owner, f.workspaceID, hidden); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name      string
			caller    attachments.Caller
			workspace id.ID
			file      id.ID
		}{
			{"a member outside the private project", member, f.workspaceID, hidden},
			{"a guest", attachments.MemberCaller(userID(t, database, "guest@example.com")), f.workspaceID, open},
			{"no member", attachments.MemberCaller(userID(t, database, "outsider@example.com")), f.workspaceID, open},
			{"another workspace", owner, id.New(), open},
			{"an unknown attachment", owner, f.workspaceID, id.New()},
		} {
			if _, err := store.AuthorizeDownload(ctx, c.caller, c.workspace, c.file); !errors.Is(err, attachments.ErrNotFound) {
				t.Errorf("%s: %v", c.name, err)
			}
		}
	})
}

// A Drive file keeps the blob: deleting its last attachment does not quarantine it.
func TestADriveFileKeepsTheBlobOfADeletedAttachment(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		attachment := f.owner.upload("POST", f.task+"/attachments", "one.png", png).json(t)["id"].(string)
		var blobID string
		var before int64
		if err := database.Pool().QueryRow("SELECT id, quarantine_until FROM attachment_blobs").Scan(&blobID, &before); err != nil {
			t.Fatal(err)
		}
		owner, drive := userID(t, database, "owner@example.com"), id.New()
		exec(t, database, "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at) "+
			"VALUES ($1, $2, 'personal', $3, $3, 1, 1)", drive, f.workspaceID, owner)
		exec(t, database, "INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, blob_id, "+
			"media_type, byte_size, created_by, updated_by, created_at, updated_at) VALUES ($1, $2, $3, 'file', "+
			"'one.png', 'one.png', $4, 'image/png', $5, $6, $6, 1, 1)", id.New(), f.workspaceID, drive, blobID,
			int64(len(png)), owner)
		if r := f.member.do("DELETE", f.task+"/attachments/"+attachment, "", nil); r.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", r.status, r.body)
		}
		var after int64
		if err := database.Pool().QueryRow("SELECT quarantine_until FROM attachment_blobs").Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatal("a blob that a Drive file uses was quarantined again")
		}
	})
}

func TestContentHeadersRefuseMetadataThatIsNoHeader(t *testing.T) {
	header, ok := attachments.ContentHeaders(files.DownloadMetadataFor("image/png", "a.png"))
	if !ok || header.Get("Content-Type") != "image/png" ||
		header.Get("Content-Disposition") != `inline; filename="a.png"` || header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(header, ok)
	}
	if _, ok := attachments.ContentHeaders(files.DownloadMetadata{ContentType: "text/plain\r\nX: y"}); ok {
		t.Fatal("a header value with a line break")
	}
}
