package drive_test

// Save to Drive: files of tasks, pages, chat and mail become drive items (drive_save.rs).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// save posts a Save to Drive request as u.
func (f *fixture) save(u tuser, source map[string]any, driveID id.ID, parent *id.ID) (int, js) {
	f.t.Helper()
	body := map[string]any{"source": source, "drive_id": driveID.String(), "parent_id": nil}
	if parent != nil {
		body["parent_id"] = parent.String()
	}
	return f.do("POST", f.path("/save"), u, body)
}

func (f *fixture) blobOf(itemID string) *string {
	return f.text("SELECT blob_id FROM drive_items WHERE id = $1", itemID)
}

// chatFile is a chat file u uploaded and has not sent (only its uploader opens it): the file id and its blob id.
func (f *fixture) chatFile(u tuser, name string, data []byte) (id.ID, string) {
	f.t.Helper()
	ctx := context.Background()
	staged, err := f.uploads.Stage(ctx, f.ws, u.id, name, bytes.NewReader(data))
	if err != nil {
		f.t.Fatal(err)
	}
	file, err := chat.NewStore(f.db).WithUploads(f.uploads).FinalizeFile(ctx, f.ws, u.id, staged, nil, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return file.ID, deref(f.text("SELECT blob_id FROM chat_message_files WHERE id = $1", file.ID))
}

func source(kind string, sourceID any) map[string]any {
	return map[string]any{"kind": kind, "id": fmt.Sprint(sourceID)}
}

func TestSaveTaskAttachmentSharesBlobNoQuotaChange(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		data := bytes.Repeat([]byte("quarterly numbers"), 30)
		attachment, blob := f.taskAttachment("numbers.csv", data)
		used, blobs := f.storageUsed(), f.blobCount()

		status, item := f.save(f.owner, source("task_attachment", attachment), driveID, nil)
		expect(t, status, http.StatusCreated, "save %s", item)
		expect(t, item.str("name"), "numbers.csv", "name")
		expect(t, item.str("kind"), "file", "kind")
		expect(t, item.str("status"), "ready", "status")
		expect(t, item.num("byte_size"), float64(len(data)), "byte_size")
		expect(t, item.str("role"), "owner", "role")
		expect(t, deref(f.blobOf(item.str("id"))), blob, "blob")
		expect(t, f.storageUsed(), used, "storage used")
		expect(t, f.blobCount(), blobs, "blobs")
		// The audit trail names the save.
		expect(t, f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.file_saved'"), int64(1), "audit")
	})
}

func TestSaveWithoutSourceAccess404(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Mia", "member")
		driveID := f.personalDrive(member)
		// An unsent chat file is its uploader's alone.
		file, _ := f.chatFile(f.owner, "private.txt", []byte("secret notes"))
		status, body := f.save(member, source("chat_file", file), driveID, nil)
		expect(t, status, http.StatusNotFound, "chat file %s", body)
		// Nothing is guessable: ids that do not exist answer the same.
		for _, kind := range []string{"task_attachment", "page_file", "chat_file", "mail_file"} {
			status, body := f.save(member, source(kind, id.New()), driveID, nil)
			expect(t, status, http.StatusNotFound, "%s %s", kind, body)
		}
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE kind = 'file'"), int64(0), "files")
	})
}

func TestSaveIntoViewerFolder403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Mia", "member")
		stranger := f.member("Sam", "member")
		guest := f.member("Gus", "guest")
		driveID := f.sharedDrive("Team", nil)
		f.driveMember(driveID, member, "viewer")
		folder := f.item(driveID, nil, "Docs", true)
		file, _ := f.chatFile(member, "mine.txt", []byte("my own file"))
		from := source("chat_file", file)

		for _, parent := range []*id.ID{nil, &folder} {
			status, body := f.save(member, from, driveID, parent)
			expect(t, status, http.StatusForbidden, "viewer %s", body)
		}
		// A drive the caller cannot see is not there.
		status, _ := f.save(stranger, from, driveID, nil)
		expect(t, status, http.StatusNotFound, "stranger")
		// Guests have no Drive.
		status, _ = f.save(guest, from, driveID, nil)
		expect(t, status, http.StatusForbidden, "guest")
	})
}

func TestSavePageFileAndChatFile(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Inbox", true)
		page, now := id.New(), timestamp.Now()
		f.exec("INSERT INTO pages (id, workspace_id, owner_id, title, position, creator_id, updated_by, created_at, "+
			"updated_at) VALUES ($1, $2, $3, 'Files', 1, $3, $3, $4, $4)", page, f.ws, f.owner.id, now)
		file, err := pagefiles.NewStore(f.db, f.uploads).CreateFromBytes(context.Background(), f.ws, page, f.owner.id,
			"plan.txt", []byte("page file bytes"), "request")
		if err != nil {
			t.Fatal(err)
		}
		pageBlob := deref(f.text("SELECT blob_id FROM page_files WHERE id = $1", file.ID))
		chatID, chatBlob := f.chatFile(f.owner, "chat.txt", []byte("chat file bytes"))
		used, blobs := f.storageUsed(), f.blobCount()

		status, saved := f.save(f.owner, source("page_file", file.ID), driveID, &folder)
		expect(t, status, http.StatusCreated, "page file %s", saved)
		expect(t, saved.str("name"), "plan.txt", "name")
		expect(t, saved.str("parent_id"), folder.String(), "parent")
		expect(t, deref(f.blobOf(saved.str("id"))), pageBlob, "page blob")
		status, saved = f.save(f.owner, source("chat_file", chatID), driveID, nil)
		expect(t, status, http.StatusCreated, "chat file %s", saved)
		expect(t, saved.str("name"), "chat.txt", "name")
		expect(t, deref(f.blobOf(saved.str("id"))), chatBlob, "chat blob")
		expect(t, f.storageUsed(), used, "storage used")
		expect(t, f.blobCount(), blobs, "blobs")
	})
}

func TestSaveCrossWorkspaceSource404(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		// The owner belongs to a second workspace, which holds an unsent chat file of theirs.
		other := f.otherWorkspace(f.owner)
		blob, file := id.New(), id.New()
		f.exec("INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, "+
			"quarantine_until) VALUES ($1, $2, 'abc', 10, 'drive/other-blob', 1, 1)", blob, other)
		f.exec("INSERT INTO chat_message_files (id, workspace_id, blob_id, file_name, mime_type, size_bytes, "+
			"uploaded_by, created_at) VALUES ($1, $2, $3, 'other.txt', 'text/plain', 10, $4, $5)", file, other, blob,
			f.owner.id, timestamp.Now())
		status, body := f.save(f.owner, source("chat_file", file), driveID, nil)
		expect(t, status, http.StatusNotFound, "%s", body)
	})
}

// otherWorkspace is a second workspace that u owns.
func (f *fixture) otherWorkspace(u tuser) id.ID {
	f.t.Helper()
	workspaceID, membership, now := id.New(), id.New(), timestamp.Now()
	tx, err := f.db.Pool().Begin()
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) " +
			"VALUES ($1, 'Other', $2, $3, $3)", []any{workspaceID, membership, now}},
		{"INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) " +
			"VALUES ($1, $2, $3, 'owner', 0, $4, $4)", []any{membership, workspaceID, u.id, now}},
	} {
		if _, err := tx.Exec(statement.query, statement.args...); err != nil {
			f.t.Fatalf("%s: %v", statement.query, err)
		}
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	return workspaceID
}

func TestSaveNameCollisionGetsUniqueName(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		file, _ := f.chatFile(f.owner, "report.txt", []byte("the report"))
		var names []string
		for range 3 {
			status, item := f.save(f.owner, source("chat_file", file), driveID, nil)
			expect(t, status, http.StatusCreated, "%s", item)
			names = append(names, item.str("name"))
		}
		expect(t, strings.Join(names, ","), "report.txt,report (1).txt,report (2).txt", "names")
	})
}

func TestSaveIntoTrashedFolder404(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Old", true)
		plain := f.item(driveID, nil, "plain.txt", false)
		f.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", folder)
		file, _ := f.chatFile(f.owner, "a.txt", []byte("bytes"))
		status, body := f.save(f.owner, source("chat_file", file), driveID, &folder)
		expect(t, status, http.StatusNotFound, "trashed folder %s", body)
		// A file is no parent.
		status, _ = f.save(f.owner, source("chat_file", file), driveID, &plain)
		expect(t, status, http.StatusUnprocessableEntity, "file parent")
	})
}

func TestSaveTooDeep422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		var parent *id.ID
		for depth := range 100 {
			folder := f.item(driveID, parent, fmt.Sprintf("d%d", depth), true)
			parent = &folder
		}
		file, _ := f.chatFile(f.owner, "a.txt", []byte("bytes"))
		status, body := f.save(f.owner, source("chat_file", file), driveID, parent)
		expect(t, status, http.StatusUnprocessableEntity, "%s", body)
		expect(t, body.str("code"), "too_deep", "code")
	})
}

const attached = "attached text of a message, long enough to count as bytes"

type delivered struct{ message, attachment id.ID }

// membershipOf is the membership id of u in the fixture's workspace.
func (f *fixture) membershipOf(u tuser) id.ID {
	return id.MustParse(deref(f.text("SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2", f.ws,
		u.id)))
}

// deliver turns mail on and delivers a message with one text attachment to a shared mailbox of the owner.
func (f *fixture) deliver() delivered {
	f.t.Helper()
	ctx := context.Background()
	f.exec("UPDATE instance_settings SET mail_enabled = 1 WHERE id = 1")
	now := timestamp.Now()
	domain, mailbox, address := id.New(), id.New(), id.New()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
		"VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $3)", domain, f.ws, now)
	f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Team', NULL, 'active', $3, $3)", mailbox, f.ws, now)
	f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
		"VALUES ($1, $2, $3, 'team', 'primary', $4)", address, domain, mailbox, now)
	f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)", mailbox,
		f.membershipOf(f.owner), now)

	encoded := base64.StdEncoding.EncodeToString([]byte(attached))
	raw := []byte("From: Carl <carl@sender.test>\r\nTo: team@one.test\r\nSubject: With a file\r\n" +
		"Message-ID: <save@sender.test>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n" +
		"--mix\r\nContent-Type: text/plain\r\n\r\nSee the file.\r\n" +
		"--mix\r\nContent-Type: text/plain; name=\"notes.txt\"\r\n" +
		"Content-Disposition: attachment; filename=\"notes.txt\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + encoded + "\r\n--mix--\r\n")

	// As the intake stores a received message: the sealed raw bytes as a blob, the receipt and its recipient.
	tx, err := f.db.ImmediateTransaction(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	version, key, err := f.mail.Keys().Current(ctx, tx, f.ws)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	receiptID := id.New()
	sealed, err := mailstore.SealBlob(&key, mailstore.ReceiptAAD(receiptID), raw)
	if err != nil {
		f.t.Fatal(err)
	}
	finalization, err := f.uploads.BeginFinalization(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	release := sync.OnceFunc(finalization.Close)
	defer release()
	prepared, err := finalization.PrepareBytes(ctx, f.ws, sealed)
	if err != nil {
		f.t.Fatal(err)
	}
	domainName := "sender.test"
	auth, _ := jsonx.Marshal(mail.NewAuthOutcome(mail.VerdictPass, mail.VerdictPass, mail.DmarcVerdictPass,
		&domainName, &domainName, &domainName))
	tx, err = f.db.ImmediateTransaction(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	from := "carl@sender.test"
	if err := mailstore.InsertReceipt(ctx, tx, &mailstore.NewReceipt{ID: receiptID, WorkspaceID: f.ws,
		Source: "smtp", BlobID: blob.ID, KeyVersion: version, RawSha256: hex.EncodeToString(sum[:]),
		Size: int64(len(raw)), MailFrom: &from, PeerIP: "192.0.2.1", Helo: "mx.sender.test", Auth: string(auth)},
		now); err != nil {
		f.t.Fatal(err)
	}
	if err := mailstore.InsertReceiptRecipient(ctx, tx, receiptID, address, "team@one.test"); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	release()
	outcome, err := f.mail.Ingest(ctx, receiptID, timestamp.Now())
	if err != nil || outcome.Kind != mailstore.IngestOutcomeIngested {
		f.t.Fatalf("ingest: %+v %v", outcome, err)
	}
	attachment := deref(f.text("SELECT id FROM mail_attachments WHERE message_id = $1 AND filename = 'notes.txt'",
		outcome.MessageID))
	return delivered{message: outcome.MessageID, attachment: id.MustParse(attachment)}
}

func TestSaveMailPartCreatesNewBlobAndCountsQuota(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		message := f.deliver()
		used, blobs := f.storageUsed(), f.blobCount()
		part := map[string]any{"kind": "mail_part", "id": message.message.String(),
			"part_id": message.attachment.String()}

		status, item := f.save(f.owner, part, driveID, nil)
		expect(t, status, http.StatusCreated, "%s", item)
		expect(t, item.str("name"), "notes.txt", "name")
		expect(t, item.str("status"), "ready", "status")
		expect(t, item.num("byte_size"), float64(len(attached)), "byte_size")
		blob := deref(f.blobOf(item.str("id")))
		expect(t, f.blobCount(), blobs+1, "blobs")
		expect(t, f.storageUsed(), used+int64(len(attached)), "storage used")
		// The bytes download as the part had them.
		expect(t, string(f.blobBytes(blob)), attached, "bytes")

		// A second save shares the blob it made: the same bytes cost nothing more.
		status, again := f.save(f.owner, part, driveID, nil)
		expect(t, status, http.StatusCreated, "again %s", again)
		expect(t, again.str("name"), "notes (1).txt", "again name")
		expect(t, f.blobCount(), blobs+1, "blobs")

		// Another member does not read the mailbox: 404, and the part id must belong to the message.
		outsider := f.member("Sam", "member")
		theirs := f.personalDrive(outsider)
		status, _ = f.save(outsider, part, theirs, nil)
		expect(t, status, http.StatusNotFound, "outsider")
		status, _ = f.save(f.owner, map[string]any{"kind": "mail_part", "id": id.New().String(),
			"part_id": message.attachment.String()}, driveID, nil)
		expect(t, status, http.StatusNotFound, "another message")
		status, _ = f.save(f.owner, source("mail_part", message.message), driveID, nil)
		expect(t, status, http.StatusUnprocessableEntity, "no part_id")
	})
}

func TestSaveMailPartOverQuotaOrLimitLeavesNothing(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		message := f.deliver()
		used, blobs := f.storageUsed(), f.blobCount()
		part := map[string]any{"kind": "mail_part", "id": message.message.String(),
			"part_id": message.attachment.String()}

		f.setInstance("workspace_storage_quota_bytes", used+10)
		status, body := f.save(f.owner, part, driveID, nil)
		expect(t, status, http.StatusRequestEntityTooLarge, "quota %s", body)
		expect(t, body.str("code"), "storage_quota_exceeded", "code")
		f.setInstance("workspace_storage_quota_bytes", 0)

		f.setInstance("drive_max_file_bytes", 10)
		status, body = f.save(f.owner, part, driveID, nil)
		expect(t, status, http.StatusRequestEntityTooLarge, "limit %s", body)
		expect(t, body.str("code"), "drive_file_too_large", "code")

		expect(t, f.storageUsed(), used, "storage used")
		expect(t, f.blobCount(), blobs, "blobs")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items"), int64(0), "items")
	})
}

// fileLink is a sent message of membership in the team mailbox that carries a file link to blob: the link id.
func (f *fixture) fileLink(membership id.ID, blob, filename string) id.ID {
	f.t.Helper()
	mailbox := deref(f.text("SELECT id FROM mailboxes LIMIT 1"))
	now := timestamp.Now().Int64()
	outbound, link := id.New(), id.New()
	f.exec("INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, status, release_at, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, 'done', $5, $5, $5)", outbound, f.ws, membership, mailbox, now)
	token := strings.ReplaceAll(id.New().String()+id.New().String(), "-", "")
	f.exec("INSERT INTO mail_file_links (id, workspace_id, outbound_id, blob_id, filename, size, token_sha256, "+
		"expires_at, created_at) VALUES ($1, $2, $3, $4, $5, 20, $6, $7, $8)", link, f.ws, outbound, blob, filename,
		token, now+86_400_000, now)
	return link
}

func TestSaveMailFileFollowsTheSenderRule(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		// Mail on, with a mailbox.
		f.deliver()
		sam := f.member("Sam", "member")
		samDrive := f.personalDrive(sam)
		_, blob := f.taskAttachment("blob.bin", []byte("%PDF-1.4 a large file sent as a link"))
		used, blobs := f.storageUsed(), f.blobCount()

		// An unknown link is not there.
		status, _ := f.save(owner, source("mail_file", id.New()), driveID, nil)
		expect(t, status, http.StatusNotFound, "unknown")

		// A link of another member's message is not the caller's.
		sams := f.fileLink(f.membershipOf(sam), blob, "theirs.pdf")
		status, _ = f.save(owner, source("mail_file", sams), driveID, nil)
		expect(t, status, http.StatusNotFound, "Sam's link")

		// The sender saves it: the blob is shared and its type comes from the bytes.
		mine := f.fileLink(f.membershipOf(owner), blob, "sent.pdf")
		status, item := f.save(owner, source("mail_file", mine), driveID, nil)
		expect(t, status, http.StatusCreated, "own link %s", item)
		expect(t, item.str("name"), "sent.pdf", "name")
		expect(t, item.str("media_type"), "application/pdf", "media type")
		expect(t, deref(f.blobOf(item.str("id"))), blob, "blob")
		expect(t, f.storageUsed(), used, "storage used")
		expect(t, f.blobCount(), blobs, "blobs")
		// Sam, who sent the other one, saves theirs; the owner's is 404 for Sam.
		status, body := f.save(sam, source("mail_file", sams), samDrive, nil)
		expect(t, status, http.StatusCreated, "Sam saves theirs %s", body)
		status, _ = f.save(sam, source("mail_file", mine), samDrive, nil)
		expect(t, status, http.StatusNotFound, "Sam saves the owner's")
	})
}

func TestSaveNamesThatAreNothingBecomeAttachment(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		var names []string
		for _, name := range []string{"..", "   "} {
			file, _ := f.chatFile(f.owner, "plain.txt", []byte(name))
			f.exec("UPDATE chat_message_files SET file_name = $1 WHERE id = $2", name, file)
			status, item := f.save(f.owner, source("chat_file", file), driveID, nil)
			expect(t, status, http.StatusCreated, "%q %s", name, item)
			names = append(names, item.str("name"))
		}
		expect(t, strings.Join(names, ","), "attachment,attachment (1)", "names")
	})
}
