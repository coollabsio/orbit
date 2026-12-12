package mailstore

// Store behavior of content.go: only readers of a mailbox that holds a
// message get its content, raw bytes and parts; sender preferences are normalized and per member. The HTTP
// headers and the view document are tested in package mailroutes.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"testing"

	"github.com/coollabsio/orbit/apps/server/migrations"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const itPNG = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRpng-bytes"

// itRelatedMail is HTML with an inline PNG (cid:logo), a PNG attachment and an SVG attachment.
func itRelatedMail(messageID string) []byte {
	png := base64.StdEncoding.EncodeToString([]byte(itPNG))
	svg := base64.StdEncoding.EncodeToString(
		[]byte("<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(1)</script></svg>"))
	return []byte(fmt.Sprintf("From: Carl <carl@sender.test>\r\nTo: team@one.test\r\nSubject: With parts\r\n"+
		"Message-ID: <%s@sender.test>\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n"+
		"--mix\r\nContent-Type: multipart/related; boundary=\"rel\"\r\n\r\n"+
		"--rel\r\nContent-Type: text/html\r\n\r\n<p>Logo <img src=\"cid:logo@x\"></p>\r\n"+
		"--rel\r\nContent-Type: image/png\r\nContent-ID: <logo@x>\r\nContent-Disposition: inline\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n%s\r\n--rel--\r\n"+
		"--mix\r\nContent-Type: image/png\r\nContent-Disposition: attachment; filename=\"photo.png\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n%s\r\n"+
		"--mix\r\nContent-Type: image/svg+xml\r\nContent-Disposition: attachment; filename=\"evil.svg\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n%s\r\n--mix--\r\n", messageID, png, png, svg))
}

func TestContentReadersGetTheMessageItsRawBytesAndParts(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		raw := itRelatedMail("a1")
		message := f.messageOf(f.deliver(raw))

		got, err := f.store.MessageContent(f.ctx, f.workspace, f.owner, message)
		if err != nil || string(got.Raw) != string(raw) || got.HTMLPart == nil || got.Subject != "With parts" ||
			len(got.Parts) != 3 {
			t.Fatalf("content: %+v %v", got, err)
		}
		byName := map[string]MessagePart{}
		for _, part := range got.Parts {
			if part.Filename != nil {
				byName[*part.Filename] = part
			} else if part.ContentID != nil && *part.ContentID == "logo@x" && part.Inline {
				byName["logo"] = part
			}
		}
		photo, svg, logo := byName["photo.png"], byName["evil.svg"], byName["logo"]
		if photo.SniffedType != "image/png" || photo.Inline || svg.SniffedType != "application/octet-stream" ||
			logo.SniffedType != "image/png" {
			t.Fatalf("parts: %+v", got.Parts)
		}
		for _, part := range []MessagePart{photo, logo} {
			content, err := f.store.AttachmentContent(f.ctx, f.workspace, f.owner, part.ID, &message)
			if err != nil || string(content.Bytes) != itPNG || content.Part.ID != part.ID || content.Part.PartID != part.PartID {
				t.Fatalf("part %+v: %v", part, err)
			}
		}
		if content, err := f.store.AttachmentContent(f.ctx, f.workspace, f.owner, svg.ID, nil); err != nil ||
			content.Part.SniffedType != "application/octet-stream" {
			t.Fatalf("svg: %v", err)
		}
		// The attachment of another message is not found under this one.
		otherMessage := id.New()
		if _, err := f.store.AttachmentContent(f.ctx, f.workspace, f.owner, photo.ID, &otherMessage); !errors.Is(
			err, ErrNotFound) {
			t.Fatalf("other message: %v", err)
		}
		original, subject, err := f.store.MessageRaw(f.ctx, f.workspace, f.owner, message)
		if err != nil || string(original) != string(raw) || subject != "With parts" {
			t.Fatalf("raw: %q %v", subject, err)
		}
		if err := f.store.CheckMessageReader(f.ctx, f.workspace, f.owner, message); err != nil {
			t.Fatal(err)
		}
	})
}

func TestContentOutsidersGetNotFound(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		message := f.messageOf(f.deliver(itRelatedMail("n1")))
		got, err := f.store.MessageContent(f.ctx, f.workspace, f.owner, message)
		if err != nil {
			t.Fatal(err)
		}
		photo := got.Parts[1].ID
		guest := f.member("guest@example.com", "guest")
		// A guest in the mailbox still sees only chat.
		f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, 1)",
			f.mailbox, f.membership(guest))
		stranger := testdb.User(t, database, "stranger@example.com")
		otherWorkspace := testdb.Workspace(t, database, f.owner, "Other")
		for _, c := range []struct {
			name      string
			workspace id.ID
			user      id.ID
			message   id.ID
		}{
			{"workspace member outside the mailbox", f.workspace, f.outsider, message},
			{"guest", f.workspace, guest, message},
			{"user outside the workspace", f.workspace, stranger, message},
			{"another workspace of the owner", otherWorkspace, f.owner, message},
			{"unknown message", f.workspace, f.owner, id.New()},
		} {
			if err := f.store.CheckMessageReader(f.ctx, c.workspace, c.user, c.message); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: check: %v", c.name, err)
			}
			if _, err := f.store.MessageContent(f.ctx, c.workspace, c.user, c.message); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: content: %v", c.name, err)
			}
			if _, _, err := f.store.MessageRaw(f.ctx, c.workspace, c.user, c.message); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: raw: %v", c.name, err)
			}
			if c.message == message {
				if _, err := f.store.AttachmentContent(f.ctx, c.workspace, c.user, photo, nil); !errors.Is(err,
					ErrNotFound) {
					t.Fatalf("%s: attachment: %v", c.name, err)
				}
			}
		}
		if _, err := f.store.AttachmentContent(f.ctx, f.workspace, f.owner, id.New(), nil); !errors.Is(err,
			ErrNotFound) {
			t.Fatalf("unknown attachment: %v", err)
		}
	})
}

func TestContentSenderPrefsAreNormalizedAndPerMember(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		now := timestamp.Now()
		address, err := f.store.SetSenderPref(f.ctx, f.workspace, f.owner, " Carl@Sender.TEST ", true, now)
		if err != nil || address != "carl@sender.test" {
			t.Fatalf("set: %q %v", address, err)
		}
		pref := "SELECT load_images FROM mail_sender_prefs WHERE membership_id = $1 AND address = $2"
		if n := f.count(pref, f.ownerMembership, address); n != 1 {
			t.Fatalf("load images: %d", n)
		}
		if _, err := f.store.SetSenderPref(f.ctx, f.workspace, f.owner, "carl@sender.test", false, now); err != nil {
			t.Fatal(err)
		}
		if n := f.count(pref, f.ownerMembership, address); n != 0 {
			t.Fatalf("turned off: %d", n)
		}
		if n := f.count("SELECT COUNT(*) FROM mail_sender_prefs"); n != 1 {
			t.Fatalf("rows: %d", n)
		}
		for _, invalid := range []string{"nobody", "@x", "a@", "a b@x.test", "a@x\x01"} {
			if _, err := f.store.SetSenderPref(f.ctx, f.workspace, f.owner, invalid, true, now); !errors.Is(err,
				Invalid("address")) {
				t.Fatalf("%q: %v", invalid, err)
			}
		}
		stranger := testdb.User(t, database, "stranger@example.com")
		if _, err := f.store.SetSenderPref(f.ctx, f.workspace, stranger, "carl@sender.test", true, now); !errors.Is(
			err, ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

// #209: a PDF marked `Content-Disposition: inline` without a Content-ID is listed as an attachment and flags its
// thread.
func TestInlinePartWithoutContentIDIsAnAttachment(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		message := f.messageOf(f.deliver([]byte("From: Alice <alice@sender.test>\r\nTo: team@one.test\r\n" +
			"Subject: Inline PDF test\r\nMessage-ID: <inline-pdf@sender.test>\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
			"--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Report attached.</p>\r\n" +
			"--b\r\nContent-Type: application/pdf; name=\"report.pdf\"\r\n" +
			"Content-Disposition: inline; filename=\"report.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
			"JVBERi0xLjQKJSVFT0YK\r\n--b--\r\n")))
		got, err := f.store.MessageContent(f.ctx, f.workspace, f.owner, message)
		if err != nil || len(got.Parts) != 1 || got.Parts[0].Inline || *got.Parts[0].Filename != "report.pdf" {
			t.Fatalf("parts: %+v %v", got, err)
		}
		if threads := f.threads(); len(threads) != 1 || threads[0].hasAttachments != 1 {
			t.Fatalf("threads: %+v", threads)
		}

		// A message stored before the fix: the migration lists the part and flags the message and thread again,
		// and keeps the cid: image of another message inline.
		related := f.messageOf(f.deliver(itRelatedMail("rel")))
		f.exec("UPDATE mail_attachments SET disposition = 'inline' WHERE message_id = $1", message.String())
		f.exec("UPDATE mail_messages SET has_attachments = 0 WHERE id = $1", message.String())
		f.exec("UPDATE mail_threads SET has_attachments = 0")
		file := "20261212103508_mail_inline_attachments.sql"
		if database.Backend() == db.Postgres {
			file = "postgres/" + file
		}
		migration, err := migrations.Files.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		f.exec(string(migration))
		if n := f.count("SELECT COUNT(*) FROM mail_attachments WHERE message_id = $1 AND disposition = 'attachment'",
			message.String()); n != 1 {
			t.Fatalf("migrated pdf attachments: %d", n)
		}
		if n := f.count("SELECT COUNT(*) FROM mail_attachments WHERE message_id = $1 AND content_id = 'logo@x' "+
			"AND disposition = 'inline'", related.String()); n != 1 {
			t.Fatalf("cid image inline rows: %d", n)
		}
		if n := f.count("SELECT COUNT(*) FROM mail_messages WHERE has_attachments = 1"); n != 2 {
			t.Fatalf("flagged messages: %d", n)
		}
		for _, thread := range f.threads() {
			if thread.hasAttachments != 1 {
				t.Fatalf("thread after migration: %+v", thread)
			}
		}
	})
}
