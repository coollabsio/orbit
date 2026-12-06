package mailstore

// Store behavior of links.go: OpenLink (counts, expiry, revocation,
// deleted blobs, rate limits per address, per IPv6 /64 and per link and day), RevokeLink (only the sender), and
// the hashed token. Drafts with link files and the release are tested elsewhere; the HTTP headers in package mailroutes.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// itLinked is a file link of a message the owner sent in the mailbox's thread.
type itLinked struct {
	token    string
	url      string
	file     []byte
	link     FileLink
	outbound id.ID
	message  id.ID
	thread   id.ID
}

// linked makes a sent message of the owner in a thread of the mailbox, with filename as a link.
func (f *itFixture) linked(filename string, file []byte) itLinked {
	f.t.Helper()
	message := f.messageOf(f.deliver(itMail("Ann <ann@sender.test>", id.New().String()+"@sender.test", "",
		"Report", "Sent with a link.")))
	var thread string
	f.scan("SELECT thread_id FROM mail_thread_messages WHERE message_id = $1", []any{message}, &thread)
	now := timestamp.Now()
	outbound := id.New()
	f.exec("INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, message_id, status, "+
		"release_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'done', $6, $7, $8)",
		outbound, f.workspace, f.ownerMembership, f.mailbox, message, now, now, now)
	blob := f.blob(file)
	planned := newPlannedLink("https://content.orbit.test/", blob.String(), filename, int64(len(file)),
		linkExpiry(now, 30))
	tx, err := f.database.ImmediateTransaction(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	made, err := createLinksFor(f.ctx, tx, f.workspace, outbound, []plannedLink{planned}, now)
	if err != nil || len(made) != 1 {
		f.t.Fatalf("create links: %v", err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	return itLinked{token: planned.token, url: planned.url, file: file, link: made[0], outbound: outbound,
		message: message, thread: id.MustParse(thread)}
}

func itAddr(text string) *netip.Addr {
	address := netip.MustParseAddr(text)
	return &address
}

// open opens token from client at now; returns the bytes on success.
func (f *itFixture) open(token string, client string, now timestamp.Millis) (FileLink, []byte, error) {
	f.t.Helper()
	link, reader, err := f.store.OpenLink(f.ctx, token, itAddr(client), now)
	if err != nil {
		return link, nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		f.t.Fatal(err)
	}
	return link, data, nil
}

func (f *itFixture) downloads(link id.ID) int64 {
	return f.count("SELECT downloads FROM mail_file_links WHERE id = $1", link)
}

func TestLinksOpenStreamsTheFileAndCountsTheDownload(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		file := []byte(strings.Repeat("\x07", 5000))
		linked := f.linked("big report.bin", file)
		if len(linked.token) != 43 || linked.url != "https://content.orbit.test/mail/f/"+linked.token ||
			linked.link.URL != linked.url || linked.link.Size != 5000 {
			t.Fatalf("link: %+v", linked)
		}
		link, data, err := f.open(linked.token, "192.0.2.9", timestamp.Now())
		if err != nil || string(data) != string(file) || link.ID != linked.link.ID || link.URL != "" ||
			link.Filename != "big report.bin" || link.ExpiresAt != linked.link.ExpiresAt {
			t.Fatalf("open: %+v %v", link, err)
		}
		if n := f.downloads(link.ID); n != 1 {
			t.Fatalf("downloads: %d", n)
		}
		// Only the SHA-256 of the token is stored.
		var stored string
		f.scan("SELECT token_sha256 FROM mail_file_links", nil, &stored)
		sum := sha256.Sum256([]byte(linked.token))
		if stored != hex.EncodeToString(sum[:]) || strings.Contains(stored, linked.token) {
			t.Fatalf("stored token: %s", stored)
		}
		// The workspace policy's days, clamped to 1..365.
		now := timestamp.Millis(1_000)
		if linkExpiry(now, 7) != now+7*timestamp.Millis(linksDayMS) || linkExpiry(now, 0) != now+timestamp.Millis(linksDayMS) ||
			linkExpiry(now, 9999) != now+365*timestamp.Millis(linksDayMS) {
			t.Fatal("link expiry")
		}
	})
}

func TestLinksExpiredUnknownAndDeletedLinksAreNotFound(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		linked := f.linked("a.bin", []byte("data"))
		now := timestamp.Now()
		for _, token := range []string{"nope", "", strings.Repeat("a", 65)} {
			if _, _, err := f.open(token, "192.0.2.9", now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%q: %v", token, err)
			}
		}
		f.exec("UPDATE mail_file_links SET expires_at = $1", int64(now))
		if _, _, err := f.open(linked.token, "192.0.2.9", now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired: %v", err)
		}
		f.exec("UPDATE mail_file_links SET expires_at = $1", int64(now)+itDay)
		f.exec("UPDATE attachment_blobs SET deleted_at = 1 WHERE id IN (SELECT blob_id FROM mail_file_links)")
		if _, _, err := f.open(linked.token, "192.0.2.9", now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("deleted blob: %v", err)
		}
		if n := f.downloads(linked.link.ID); n != 0 {
			t.Fatalf("not counted: %d", n)
		}
	})
}

func TestLinksOnlyTheSenderRevokes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		linked := f.linked("a.bin", []byte("data"))
		if _, _, err := f.open(linked.token, "192.0.2.9", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		colleague := f.member("colleague@example.com", "admin")
		f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, 1)",
			f.mailbox, f.membership(colleague))
		for name, membership := range map[string]id.ID{"outsider": f.membership(f.outsider),
			"another mailbox member": f.membership(colleague)} {
			if _, err := f.store.RevokeLink(f.ctx, membership, linked.thread, linked.message,
				linked.link.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		// A wrong message or thread is not found for the sender either.
		if _, err := f.store.RevokeLink(f.ctx, f.ownerMembership, linked.thread, id.New(),
			linked.link.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("wrong message: %v", err)
		}
		if _, err := f.store.RevokeLink(f.ctx, f.ownerMembership, id.New(), linked.message,
			linked.link.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("wrong thread: %v", err)
		}
		if _, _, err := f.open(linked.token, "192.0.2.9", timestamp.Now()); err != nil {
			t.Fatalf("still live: %v", err)
		}
		view, err := f.store.RevokeLink(f.ctx, f.ownerMembership, linked.thread, linked.message, linked.link.ID)
		if err != nil || !view.Revoked || view.Downloads != 2 || view.ID != linked.link.ID || view.Filename != "a.bin" ||
			view.Size != 4 || view.ExpiresAt != linked.link.ExpiresAt {
			t.Fatalf("revoke: %+v %v", view, err)
		}
		var revokedAt int64
		f.scan("SELECT revoked_at FROM mail_file_links WHERE id = $1", []any{linked.link.ID}, &revokedAt)
		f.exec("UPDATE mail_file_links SET revoked_at = 5 WHERE id = $1", linked.link.ID)
		if view, err := f.store.RevokeLink(f.ctx, f.ownerMembership, linked.thread, linked.message,
			linked.link.ID); err != nil || !view.Revoked {
			t.Fatalf("revoke twice: %v", err)
		}
		if n := f.count("SELECT revoked_at FROM mail_file_links WHERE id = $1", linked.link.ID); n != 5 {
			t.Fatalf("the first revocation stays: %d", n)
		}
		if _, _, err := f.open(linked.token, "192.0.2.9", timestamp.Now()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("revoked: %v", err)
		}

		// The sender sees the link in the thread; nobody else does.
		tx, err := database.Transaction(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		mine, err := senderLinks(f.ctx, tx, f.ownerMembership, linked.thread)
		if err != nil || len(mine) != 1 || mine[0].messageID != linked.message.String() || !mine[0].view.Revoked ||
			mine[0].view.Downloads != 2 {
			t.Fatalf("sender links: %+v %v", mine, err)
		}
		if others, err := senderLinks(f.ctx, tx, f.membership(colleague), linked.thread); err != nil ||
			len(others) != 0 {
			t.Fatalf("others: %+v %v", others, err)
		}
	})
}

func TestLinksRateLimits(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		linked := f.linked("a.bin", []byte("data"))
		now := timestamp.Now()
		for range LinkIPMinuteLimit {
			if _, _, err := f.open(linked.token, "198.51.100.1", now); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := f.open(linked.token, "198.51.100.1", now); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("over the minute: %v", err)
		}
		// Unknown tokens count as tries too.
		if _, _, err := f.open("nope", "198.51.100.1", now); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("unknown token over the minute: %v", err)
		}
		// Another address is not affected; the next minute starts fresh.
		if _, _, err := f.open(linked.token, "198.51.100.2", now); err != nil {
			t.Fatalf("other address: %v", err)
		}
		if _, _, err := f.open(linked.token, "198.51.100.1", now+60_000); err != nil {
			t.Fatalf("next minute: %v", err)
		}
		// IPv6 addresses of one /64 share a budget; another /64 does not.
		for range LinkIPMinuteLimit {
			if _, _, err := f.open(linked.token, "2001:db8:0:5::1", now); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := f.open(linked.token, "2001:db8:0:5:ffff::9", now); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("same /64: %v", err)
		}
		if _, _, err := f.open(linked.token, "2001:db8:0:6::1", now); err != nil {
			t.Fatalf("other /64: %v", err)
		}
		// Without an address, every client shares the `unknown` bucket.
		for range LinkIPMinuteLimit {
			if _, _, err := f.store.OpenLink(f.ctx, "nope", nil, now); !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
		}
		if _, _, err := f.store.OpenLink(f.ctx, linked.token, nil, now); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("unknown client: %v", err)
		}
		// A day's 1,000 downloads of one link, from many addresses.
		day := int64(now) / linksDayMS
		f.exec(fmt.Sprintf("INSERT INTO rate_limit_windows (bucket, window_minute, hits) "+
			"VALUES ('mailfile:link:%s:%d', %d, 1000) "+
			"ON CONFLICT (bucket, window_minute) DO UPDATE SET hits = 1000", linked.link.ID, day, (day+1)*1440))
		before := f.downloads(linked.link.ID)
		if _, _, err := f.open(linked.token, "198.51.100.3", now); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("over the day: %v", err)
		}
		if f.downloads(linked.link.ID) != before {
			t.Fatal("a refused download is counted")
		}
	})
}

func TestLinksHumanSize(t *testing.T) {
	for bytes, want := range map[int64]string{-5: "0 B", 12: "12 B", 999: "999 B", 1000: "1 KB", 300_400: "300 KB",
		1_500_000: "1.5 MB", 2_250_000_000: "2.2 GB"} {
		if got := humanSize(bytes); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", bytes, got, want)
		}
	}
}
