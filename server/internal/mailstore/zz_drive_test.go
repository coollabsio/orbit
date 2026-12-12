package mailstore

import (
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// "Save to Drive" may take a sent file only for the member who sent it, as RevokeLink.
func TestAuthorizeLinkFileOnlyForTheSender(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		linked := f.linked("report.pdf", []byte("data"))
		colleague := f.member("colleague@example.com", "admin")
		f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, 1)",
			f.mailbox, f.membership(colleague))
		guest := f.member("guest@example.com", "guest")

		file, err := f.store.AuthorizeLinkFile(f.ctx, f.workspace, f.owner, linked.link.ID)
		if err != nil || file.DisplayName != "report.pdf" || file.MediaType != "application/octet-stream" ||
			file.StorageKey == "" || file.Deleted {
			t.Fatalf("%+v %v", file, err)
		}
		for name, c := range map[string]struct{ workspace, user, link id.ID }{
			"an outsider":            {f.workspace, f.outsider, linked.link.ID},
			"another mailbox member": {f.workspace, colleague, linked.link.ID},
			"a guest":                {f.workspace, guest, linked.link.ID},
			"another workspace":      {id.New(), f.owner, linked.link.ID},
			"an unknown link":        {f.workspace, f.owner, id.New()},
		} {
			if _, err := f.store.AuthorizeLinkFile(f.ctx, c.workspace, c.user, c.link); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
		// A deleted blob is still found, marked deleted, as a download sees it.
		f.exec("UPDATE attachment_blobs SET deleted_at = $1", timestamp.Now())
		if file, err := f.store.AuthorizeLinkFile(f.ctx, f.workspace, f.owner, linked.link.ID); err != nil || !file.Deleted {
			t.Fatalf("deleted blob: %+v %v", file, err)
		}
	})
}
