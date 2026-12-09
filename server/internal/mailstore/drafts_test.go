package mailstore

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// draftFixture is a workspace with the domain one.test: the shared mailbox team (team@, alias support@; members
// owner and ann), ann's personal mailbox (ann@) and the shared mailbox sales (sales@; member bob). A received
// thread in team has a message from carl with Reply-To, To, Cc, an attachment and an inline part.
type draftFixture struct {
	t                                     *testing.T
	database                              *db.Database
	store                                 *Store
	workspace                             id.ID
	owner, ann, bob                       id.ID // memberships
	ownerUser, annUser, bobUser           id.ID
	team, annBox, sales                   id.ID // mailboxes
	teamPrimary, support, annPrimary, sal id.ID // addresses
	thread, message, attachment           id.ID
}

func (f *draftFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *draftFixture) membership(user id.ID) id.ID {
	f.t.Helper()
	var membership id.ID
	if err := f.database.Pool().QueryRowContext(context.Background(),
		"SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2", f.workspace, user).
		Scan(&membership); err != nil {
		f.t.Fatal(err)
	}
	return membership
}

func newDraftFixture(t *testing.T, database *db.Database) *draftFixture {
	t.Helper()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	f := &draftFixture{t: t, database: database, store: NewStore(database, uploads, [32]byte{31})}
	f.ownerUser = testdb.User(t, database, "owner@example.com")
	f.workspace = testdb.Workspace(t, database, f.ownerUser, "Orbit")
	f.annUser = testdb.User(t, database, "ann@example.com")
	f.bobUser = testdb.User(t, database, "bob@example.com")
	testdb.Member(t, database, f.workspace, f.annUser, "member")
	testdb.Member(t, database, f.workspace, f.bobUser, "member")
	f.owner, f.ann, f.bob = f.membership(f.ownerUser), f.membership(f.annUser), f.membership(f.bobUser)
	now := timestamp.Now()
	domain := id.New()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
		"VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $3)", domain, f.workspace, now)
	mailbox := func(kind, name string, owner *id.ID, members ...id.ID) id.ID {
		box := id.New()
		f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
			"updated_at) VALUES ($1, $2, $3, $4, $5, 'active', $6, $6)", box, f.workspace, kind, name, owner, now)
		for _, member := range members {
			f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)",
				box, member, now)
		}
		return box
	}
	address := func(box id.ID, local, kind string) id.ID {
		address := id.New()
		f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6)", address, domain, box, local, kind, now)
		return address
	}
	f.team = mailbox("shared", "Team", nil, f.owner, f.ann)
	f.annBox = mailbox("personal", "Ann", &f.ann, f.ann)
	f.sales = mailbox("shared", "Sales", nil, f.bob)
	f.teamPrimary = address(f.team, "team", "primary")
	f.support = address(f.team, "support", "alias")
	f.annPrimary = address(f.annBox, "ann", "primary")
	f.sal = address(f.sales, "sales", "primary")
	f.thread, f.message, f.attachment = f.deliver(f.team, "Plans")
	return f
}

// deliver stores a received message in a new thread of the mailbox, as the ingest does.
func (f *draftFixture) deliver(box id.ID, subject string) (thread, message, attachment id.ID) {
	now := timestamp.Now()
	blob, receipt := id.New(), id.New()
	thread, message, attachment = id.New(), id.New(), id.New()
	sha := strings.ReplaceAll(id.New().String()+id.New().String(), "-", "")
	f.exec("INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, "+
		"quarantine_until) VALUES ($1, $2, $3, 10, $4, $5, $5)", blob, f.workspace, sha, "mail/"+blob.String(), now)
	f.exec("INSERT INTO mail_receipts (id, workspace_id, source, blob_id, key_version, raw_sha256, size, peer_ip, "+
		"helo, auth, status, received_at, updated_at) VALUES ($1, $2, 'smtp', $3, 1, $4, 10, '127.0.0.1', 'h', "+
		"'{}', 'ingested', $5, $5)", receipt, f.workspace, blob, sha, now)
	f.exec("INSERT INTO mail_receipt_recipients (receipt_id, address_id, rcpt) VALUES ($1, $2, 'Support+News@one.test')",
		receipt, f.support)
	f.exec("INSERT INTO mail_messages (id, workspace_id, receipt_id, raw_sha256, from_addr, reply_to, to_addrs, "+
		"cc_addrs, subject, received_at, size, created_at) VALUES ($1, $2, $3, $4, 'carl@sender.test', $5, $6, $7, "+
		"$8, $9, 10, $9)", message, f.workspace, receipt, sha,
		`[{"name":"Carl","address":"carl.work@sender.test"}]`,
		`[{"name":null,"address":"team@one.test"},{"name":null,"address":"dan@sender.test"},`+
			`{"name":null,"address":"support+news@one.test"}]`,
		`[{"name":null,"address":"eve@sender.test"},{"name":null,"address":"DAN@sender.test"}]`, subject, now)
	f.exec("INSERT INTO mail_threads (id, workspace_id, mailbox_id, subject, folder, last_message_at, "+
		"message_count, created_at, updated_at) VALUES ($1, $2, $3, $4, 'inbox', $5, 1, $5, $5)",
		thread, f.workspace, box, subject, now)
	f.exec("INSERT INTO mail_thread_messages (thread_id, message_id, mailbox_id, raw_sha256, created_at) "+
		"VALUES ($1, $2, $3, $4, $5)", thread, message, box, sha, now)
	f.exec("INSERT INTO mail_attachments (id, message_id, filename, declared_type, sniffed_type, size, part_id, "+
		"disposition) VALUES ($1, $2, ' report.pdf ', 'application/pdf', 'application/pdf', 5, 2, 'attachment')",
		attachment, message)
	f.exec("INSERT INTO mail_attachments (id, message_id, filename, declared_type, sniffed_type, size, part_id, "+
		"content_id, disposition) VALUES ($1, $2, 'logo.png', 'image/png', 'image/png', 3, 3, 'logo', 'inline')",
		id.New(), message)
	return thread, message, attachment
}

func (f *draftFixture) reply(membership id.ID, mode DraftMode, thread id.ID) (Draft, bool, error) {
	return f.store.CreateDraft(context.Background(), membership, f.workspace, NewDraft{Mode: mode, ThreadID: &thread})
}

// draftsMust is value, or a failed test (a panic) on err.
func draftsMust[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func draftsWantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func draftsWantList(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestDraftReplyDefaultsAndOnePerThread(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newDraftFixture(t, database)
		reply, created, err := f.reply(f.ann, DraftModeReply, f.thread)
		if err != nil || !created {
			t.Fatal(created, err)
		}
		draftsWantList(t, reply.To, "carl.work@sender.test")
		draftsWantList(t, reply.Cc)
		if reply.Subject != "Re: Plans" || reply.Version != 1 {
			t.Fatal(reply.Subject, reply.Version)
		}
		// The alias that received the parent (its +tag dropped) is the From.
		if reply.FromAddressID != f.support {
			t.Fatal("from", reply.FromAddressID)
		}
		// Reply all: Reply-To, then To, Cc; no address of the mailbox; each address once whatever its case.
		all, created, err := f.reply(f.ann, DraftModeReplyAll, f.thread)
		if err != nil || created || all.ID != reply.ID || all.Version != 2 {
			t.Fatal(created, err, all.Version)
		}
		draftsWantList(t, all.To, "carl.work@sender.test", "dan@sender.test")
		draftsWantList(t, all.Cc, "eve@sender.test")
		// An edited draft keeps its recipients when the mode changes; the unedited subject follows it, and a
		// forward copies the attachments (not the inline part).
		to := []string{" x@y.test ", ""}
		draftsMust(f.store.UpdateDraft(context.Background(), f.ann, reply.ID, DraftChange{Version: 2, To: &to}))
		forward, _, err := f.reply(f.ann, DraftModeForward, f.thread)
		if err != nil {
			t.Fatal(err)
		}
		draftsWantList(t, forward.To, "x@y.test")
		if forward.Subject != "Fwd: Plans" || len(forward.Files) != 1 {
			t.Fatal(forward.Subject, forward.Files)
		}
		file := forward.Files[0]
		if file.Filename != "report.pdf" || file.SourceAttachmentID == nil || *file.SourceAttachmentID != f.attachment {
			t.Fatalf("%+v", file)
		}
		back, _, err := f.reply(f.ann, DraftModeReply, f.thread)
		if err != nil || len(back.Files) != 0 || back.Subject != "Re: Plans" {
			t.Fatal(err, back.Files, back.Subject)
		}
		// Another member of the mailbox has a draft of their own; a member who does not read it has none.
		own, created, err := f.reply(f.owner, DraftModeReply, f.thread)
		if err != nil || !created || own.ID == reply.ID {
			t.Fatal(err, created)
		}
		_, _, err = f.reply(f.bob, DraftModeReply, f.thread)
		draftsWantErr(t, err, ErrNotFound)
		_, _, err = f.reply(f.ann, DraftModeNew, f.thread)
		draftsWantErr(t, err, Invalid("mode"))
	})
}

func TestDraftVersionsPrivacyAndHold(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newDraftFixture(t, database)
		ctx := context.Background()
		subject, body := "Hi", "<p>a</p><script>x()</script>"
		draft, created, err := f.store.CreateDraft(ctx, f.ann, f.workspace, NewDraft{Mode: DraftModeNew,
			FromAddressID: &f.annPrimary, Subject: &subject, BodyHTML: &body})
		if err != nil || !created || draft.BodyHTML != "<p>a</p>" || draft.MailboxID != f.annBox {
			t.Fatal(err, created, draft.BodyHTML)
		}
		changed := "<p>b</p>"
		one := draftsMust(f.store.UpdateDraft(ctx, f.ann, draft.ID, DraftChange{Version: 1, BodyHTML: &changed}))
		if one.Version != 2 || one.Subject != "Hi" {
			t.Fatal(one.Version, one.Subject)
		}
		_, err = f.store.UpdateDraft(ctx, f.ann, draft.ID, DraftChange{Version: 1, BodyHTML: &changed})
		draftsWantErr(t, err, Conflict("draft_conflict"))
		// Private to the author.
		_, err = f.store.GetDraft(ctx, f.bob, draft.ID)
		draftsWantErr(t, err, ErrNotFound)
		draftsWantErr(t, f.store.DeleteDraft(ctx, f.bob, draft.ID), ErrNotFound)
		// Sending as an address of a mailbox the member is not in, or another mailbox for a reply, is refused.
		_, _, err = f.store.CreateDraft(ctx, f.ann, f.workspace, NewDraft{Mode: DraftModeNew, FromAddressID: &f.sal})
		draftsWantErr(t, err, ErrNotFound)
		_, _, err = f.store.CreateDraft(ctx, f.ann, f.workspace, NewDraft{Mode: DraftModeReply, ThreadID: &f.thread,
			FromAddressID: &f.annPrimary})
		draftsWantErr(t, err, Invalid("from_address_id"))
		_, other, _ := f.deliver(f.sales, "Other")
		_, _, err = f.store.CreateDraft(ctx, f.ann, f.workspace, NewDraft{Mode: DraftModeReply, ThreadID: &f.thread,
			ParentMessageID: &other})
		draftsWantErr(t, err, ErrNotFound)
		// A held draft (waiting to be sent) cannot change, is not listed, and a new reply names its send.
		reply, _, err := f.reply(f.ann, DraftModeReply, f.thread)
		if err != nil {
			t.Fatal(err)
		}
		outbound := id.New()
		f.exec("INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, draft_id, status, release_at, "+
			"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'held', 0, 0, 0)", outbound, f.workspace, f.ann, f.team,
			reply.ID)
		_, err = f.store.UpdateDraft(ctx, f.ann, reply.ID, DraftChange{Version: 1, BodyHTML: &changed})
		draftsWantErr(t, err, Conflict("draft_sending"))
		_, _, err = f.reply(f.ann, DraftModeReplyAll, f.thread)
		var sending *Error
		if !errors.As(err, &sending) || sending.Kind != KindDraftSending || sending.OutboundID != outbound {
			t.Fatal(err)
		}
		listed := draftsMust(f.store.ListDrafts(ctx, f.ann, nil))
		if len(listed) != 1 || listed[0].ID != draft.ID {
			t.Fatal(listed)
		}
		if mailboxDrafts := draftsMust(f.store.ListDrafts(ctx, f.ann, &f.team)); len(mailboxDrafts) != 0 {
			t.Fatal(mailboxDrafts)
		}
	})
}

func TestDraftFiles(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newDraftFixture(t, database)
		ctx := context.Background()
		forward, _, err := f.reply(f.ann, DraftModeForward, f.thread)
		if err != nil {
			t.Fatal(err)
		}
		stage := func(name string, data []byte) *files.StagedUpload {
			return draftsMust(f.store.Uploads().Stage(ctx, f.workspace, f.annUser, name, bytes.NewReader(data)))
		}
		cid := "img-1@orbit"
		inline := draftsMust(f.store.AddDraftFile(ctx, f.ann, f.workspace, forward.ID, stage("a.txt", []byte("hello")), &cid))
		plain := draftsMust(f.store.AddDraftFile(ctx, f.ann, f.workspace, forward.ID, stage("b.txt", []byte("world")), nil))
		if plain.Size != 5 || plain.Filename != "b.txt" || plain.AsLink {
			t.Fatalf("%+v", plain)
		}
		// Only the author's own upload is served; a forwarded file is part of the sealed message.
		file, reader, err := f.store.OpenDraftFile(ctx, f.ann, forward.ID, plain.ID)
		if err != nil {
			t.Fatal(err)
		}
		reader.Close()
		if file.ID != plain.ID {
			t.Fatal(file)
		}
		_, _, err = f.store.OpenDraftFile(ctx, f.ann, forward.ID, forward.Files[0].ID)
		draftsWantErr(t, err, ErrNotFound)
		_, _, err = f.store.OpenDraftFile(ctx, f.bob, forward.ID, plain.ID)
		draftsWantErr(t, err, ErrNotFound)
		// Links: not for a forwarded file or an inline image.
		_, err = f.store.SetFileAsLink(ctx, f.ann, forward.ID, forward.Files[0].ID, true)
		draftsWantErr(t, err, Unprocessable("link_forwarded"))
		_, err = f.store.SetFileAsLink(ctx, f.ann, forward.ID, inline.ID, true)
		draftsWantErr(t, err, Unprocessable("link_inline"))
		linked := draftsMust(f.store.SetFileAsLink(ctx, f.ann, forward.ID, plain.ID, true))
		if !linked.AsLink {
			t.Fatal(linked)
		}
		// A file change does not change the version.
		if current := draftsMust(f.store.GetDraft(ctx, f.ann, forward.ID)); current.Version != 1 || len(current.Files) != 3 {
			t.Fatal(current.Version, current.Files)
		}
		draftsWantErr(t, f.store.RemoveDraftFile(ctx, f.bob, forward.ID, plain.ID), ErrNotFound)
		if err := f.store.RemoveDraftFile(ctx, f.ann, forward.ID, plain.ID); err != nil {
			t.Fatal(err)
		}
		draftsWantErr(t, f.store.RemoveDraftFile(ctx, f.ann, forward.ID, plain.ID), ErrNotFound)
		// The 51st file is refused.
		for i := 0; i < 48; i++ {
			f.exec("INSERT INTO mail_draft_files (id, draft_id, workspace_id, blob_id, filename, content_type, size, "+
				"created_at) SELECT $1, draft_id, workspace_id, blob_id, 'x', 'text/plain', 1, 0 FROM mail_draft_files "+
				"WHERE id = $2", id.New(), inline.ID)
		}
		_, err = f.store.AddDraftFile(ctx, f.ann, f.workspace, forward.ID, stage("c.txt", []byte("more")), nil)
		draftsWantErr(t, err, Unprocessable("draft_files_limit"))
	})
}

func TestSignaturesSnippetsAndSettings(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newDraftFixture(t, database)
		ctx := context.Background()
		// The member can send as the team's addresses and their own; not as sales.
		addresses := draftsMust(f.store.FromAddresses(ctx, f.ann, f.workspace, nil))
		var listed []string
		for _, address := range addresses {
			listed = append(listed, address.Address)
		}
		draftsWantList(t, listed, "ann@one.test", "team@one.test", "support@one.test")
		onlyTeam := draftsMust(f.store.FromAddresses(ctx, f.ann, f.workspace, &f.team))
		if len(onlyTeam) != 2 {
			t.Fatal(onlyTeam)
		}
		stored := draftsMust(f.store.PutSignature(ctx, f.ann, f.workspace, f.support, "<b>Ann</b><script>x</script>"))
		if stored != "<b>Ann</b>" {
			t.Fatal(stored)
		}
		_, err := f.store.PutSignature(ctx, f.ann, f.workspace, f.sal, "x")
		draftsWantErr(t, err, ErrNotFound)
		// The owner reads the team but not ann's personal mailbox.
		_, err = f.store.Signature(ctx, f.owner, f.workspace, f.annPrimary)
		draftsWantErr(t, err, ErrNotFound)
		if none := draftsMust(f.store.Signature(ctx, f.owner, f.workspace, f.support)); none != nil {
			t.Fatal(*none)
		}
		addresses = draftsMust(f.store.FromAddresses(ctx, f.ann, f.workspace, nil))
		if signature := addresses[2].SignatureHTML; signature == nil || *signature != "<b>Ann</b>" {
			t.Fatal(signature)
		}
		if err := f.store.DeleteSignature(ctx, f.ann, f.workspace, f.support); err != nil {
			t.Fatal(err)
		}
		if gone := draftsMust(f.store.Signature(ctx, f.ann, f.workspace, f.support)); gone != nil {
			t.Fatal(*gone)
		}
		// The undo delay.
		if seconds := draftsMust(f.store.MemberSettings(ctx, f.ann)); seconds != 10 {
			t.Fatal(seconds)
		}
		_, err = f.store.PutMemberSettings(ctx, f.ann, 7)
		draftsWantErr(t, err, Invalid("undo_send_seconds"))
		draftsMust(f.store.PutMemberSettings(ctx, f.ann, 30))
		draftsMust(f.store.PutMemberSettings(ctx, f.ann, 0))
		if seconds := draftsMust(f.store.MemberSettings(ctx, f.ann)); seconds != 0 {
			t.Fatal(seconds)
		}
		// Snippets are personal and listed by name.
		_, err = f.store.CreateSnippet(ctx, f.ann, f.workspace, "  ", "x")
		draftsWantErr(t, err, Invalid("name"))
		b := draftsMust(f.store.CreateSnippet(ctx, f.ann, f.workspace, "beta", "<p>b</p><script>x</script>"))
		draftsMust(f.store.CreateSnippet(ctx, f.ann, f.workspace, "Alpha", ""))
		if b.BodyHTML != "<p>b</p>" {
			t.Fatal(b.BodyHTML)
		}
		var names []string
		for _, snippet := range draftsMust(f.store.ListSnippets(ctx, f.ann)) {
			names = append(names, snippet.Name)
		}
		draftsWantList(t, names, "Alpha", "beta")
		if others := draftsMust(f.store.ListSnippets(ctx, f.bob)); len(others) != 0 {
			t.Fatal(others)
		}
		name := "Gamma"
		_, err = f.store.UpdateSnippet(ctx, f.bob, b.ID, &name, nil)
		draftsWantErr(t, err, ErrNotFound)
		renamed := draftsMust(f.store.UpdateSnippet(ctx, f.ann, b.ID, &name, nil))
		if renamed.Name != "Gamma" || renamed.BodyHTML != "<p>b</p>" {
			t.Fatal(renamed)
		}
		draftsWantErr(t, f.store.DeleteSnippet(ctx, f.bob, b.ID), ErrNotFound)
		if err := f.store.DeleteSnippet(ctx, f.ann, b.ID); err != nil {
			t.Fatal(err)
		}
	})
}
