package mailstore

// Store behavior of ingest.go, the workspace keys and the receipt tables. Receipts are made as the intake makes them
// (itReceive).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var itAppKey = [32]byte{5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5}

const itDay int64 = 24 * 60 * 60 * 1000

// itSwitchableStore is the blob store; Open fails while failOpen is set (the blob store is down).
type itSwitchableStore struct {
	files.BlobStore
	failOpen *atomic.Bool
}

func (s itSwitchableStore) Open(ctx context.Context, storageKey string) (io.ReadCloser, error) {
	if s.failOpen.Load() {
		return nil, errors.New("store unavailable")
	}
	return s.BlobStore.Open(ctx, storageKey)
}

// itFixture is a workspace with the verified domain one.test and the shared mailbox Box (box@one.test, alias
// team@one.test) whose only member is the owner. outsider is a workspace member outside the mailbox.
type itFixture struct {
	t               *testing.T
	ctx             context.Context
	database        *db.Database
	uploads         *files.UploadService
	store           *Store
	failOpen        *atomic.Bool
	workspace       id.ID
	owner           id.ID
	ownerMembership id.ID
	outsider        id.ID
	domain          id.ID
	mailbox         id.ID
	primary         id.ID
	alias           id.ID
	// sealWith, when set, seals the next receipts with this key in place of the workspace's.
	sealWith *[32]byte
}

func itSetup(t *testing.T, database *db.Database) *itFixture {
	t.Helper()
	f := &itFixture{t: t, ctx: context.Background(), database: database, failOpen: &atomic.Bool{}}
	mutations := files.NewAttachmentMutationCoordinator()
	blobs := files.NewTieredBlobStore(files.NewLocalBlobStore(t.TempDir()), files.NewObjectStorage(), mutations)
	f.uploads = files.NewUploadService(database, itSwitchableStore{blobs, f.failOpen}, mutations,
		files.DefaultUploadLimits())
	f.store = NewStore(database, f.uploads, itAppKey)
	f.owner = testdb.User(t, database, "owner@example.com")
	f.workspace = testdb.Workspace(t, database, f.owner, "Orbit")
	f.ownerMembership = f.membership(f.owner)
	f.outsider = f.member("outsider@example.com", "member")
	f.domain, f.mailbox, f.primary, f.alias = id.New(), id.New(), id.New(), id.New()
	now := timestamp.Now()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
		"VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $4)", f.domain, f.workspace, now, now)
	f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Box', NULL, 'active', $3, $4)", f.mailbox, f.workspace, now, now)
	for _, address := range []struct {
		id          id.ID
		local, kind string
	}{{f.primary, "box", "primary"}, {f.alias, "team", "alias"}} {
		f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6)", address.id, f.domain, f.mailbox, address.local, address.kind, now)
	}
	f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)",
		f.mailbox, f.ownerMembership, now)
	return f
}

// member adds a workspace member; returns the user.
func (f *itFixture) member(email, role string) id.ID {
	f.t.Helper()
	user := testdb.User(f.t, f.database, email)
	testdb.Member(f.t, f.database, f.workspace, user, role)
	return user
}

func (f *itFixture) membership(user id.ID) id.ID {
	f.t.Helper()
	var membership string
	f.scan("SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		[]any{f.workspace, user}, &membership)
	return id.MustParse(membership)
}

func (f *itFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *itFixture) scan(query string, args []any, dest ...any) {
	f.t.Helper()
	if err := f.database.Pool().QueryRowContext(f.ctx, query, args...).Scan(dest...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *itFixture) count(query string, args ...any) int64 {
	f.t.Helper()
	var n int64
	f.scan(query, args, &n)
	return n
}

func itAuth(dmarc mail.DmarcVerdict) string {
	domain := "sender.test"
	encoded, err := jsonx.Marshal(mail.NewAuthOutcome(mail.VerdictPass, mail.VerdictPass, dmarc, &domain, &domain,
		&domain))
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// receiveIn stores raw for addresses of workspace as the intake does (sealed blob, receipt, recipients, ingest
// job); returns the receipt.
func (f *itFixture) receiveIn(workspace id.ID, raw []byte, addresses map[id.ID]string, auth string) id.ID {
	f.t.Helper()
	ctx := f.ctx
	tx, err := f.database.ImmediateTransaction(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	version, key, err := f.store.Keys().Current(ctx, tx, workspace)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	if f.sealWith != nil {
		key = *f.sealWith
	}
	receiptID := id.New()
	sealed, err := SealBlob(&key, ReceiptAAD(receiptID), raw)
	if err != nil {
		f.t.Fatal(err)
	}
	finalization, err := f.uploads.BeginFinalization(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareBytes(ctx, workspace, sealed)
	if err != nil {
		f.t.Fatal(err)
	}
	now := timestamp.Now()
	tx, err = f.database.ImmediateTransaction(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	mailFrom := "ann@sender.test"
	if err := InsertReceipt(ctx, tx, &NewReceipt{ID: receiptID, WorkspaceID: workspace, Source: "smtp",
		BlobID: blob.ID, KeyVersion: version, RawSha256: hex.EncodeToString(sum[:]), Size: int64(len(raw)),
		MailFrom: &mailFrom, PeerIP: "192.0.2.1", Helo: "mx.sender.test", Auth: auth}, now); err != nil {
		f.t.Fatal(err)
	}
	for address, rcpt := range addresses {
		if err := InsertReceiptRecipient(ctx, tx, receiptID, address, rcpt); err != nil {
			f.t.Fatal(err)
		}
	}
	payload, _ := jsonx.Marshal(map[string]string{"receipt_id": receiptID.String()})
	if _, err := jobs.EnqueueIn(ctx, tx, jobs.NewJob(MailIngestKind(), payload, now).
		WithWorkspace(workspace.String())); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	return receiptID
}

// receive stores raw for addresses of the mailbox (box@ or team@).
func (f *itFixture) receive(raw []byte, addresses []id.ID, dmarc mail.DmarcVerdict) id.ID {
	f.t.Helper()
	recipients := map[id.ID]string{}
	for _, address := range addresses {
		recipients[address] = "box@one.test"
		if address == f.alias {
			recipients[address] = "team@one.test"
		}
	}
	return f.receiveIn(f.workspace, raw, recipients, itAuth(dmarc))
}

func (f *itFixture) ingest(receipt id.ID) IngestOutcome {
	f.t.Helper()
	outcome, err := f.store.Ingest(f.ctx, receipt, timestamp.Now())
	if err != nil {
		f.t.Fatalf("ingest: %v", err)
	}
	return outcome
}

// deliver receives and ingests raw for the primary address; returns the receipt.
func (f *itFixture) deliver(raw []byte) id.ID {
	f.t.Helper()
	receipt := f.receive(raw, []id.ID{f.primary}, mail.DmarcVerdictPass)
	f.ingest(receipt)
	return receipt
}

// messageOf is the message of receipt.
func (f *itFixture) messageOf(receipt id.ID) id.ID {
	f.t.Helper()
	var message string
	f.scan("SELECT id FROM mail_messages WHERE receipt_id = $1", []any{receipt}, &message)
	return id.MustParse(message)
}

type itThread struct {
	id             string
	rowID          int64
	subject        string
	folder         string
	count          int64
	snippet        string
	spamReason     *string
	hasAttachments int64
}

func (f *itFixture) threads() []itThread {
	f.t.Helper()
	rows, err := f.database.Pool().QueryContext(f.ctx,
		"SELECT id, row_id, subject, folder, message_count, snippet, spam_reason, has_attachments "+
			"FROM mail_threads WHERE mailbox_id = $1 ORDER BY row_id", f.mailbox)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	threads := []itThread{}
	for rows.Next() {
		var thread itThread
		if err := rows.Scan(&thread.id, &thread.rowID, &thread.subject, &thread.folder, &thread.count,
			&thread.snippet, &thread.spamReason, &thread.hasAttachments); err != nil {
			f.t.Fatal(err)
		}
		threads = append(threads, thread)
	}
	return threads
}

func (f *itFixture) threadMessages() int64 {
	return f.count("SELECT COUNT(*) FROM mail_thread_messages WHERE mailbox_id = $1", f.mailbox)
}

func (f *itFixture) receiptStatus(receipt id.ID) (string, int64, *string) {
	f.t.Helper()
	var status string
	var attempts int64
	var message *string
	f.scan("SELECT status, attempts, error FROM mail_receipts WHERE id = $1", []any{receipt}, &status, &attempts,
		&message)
	return status, attempts, message
}

// search is the row_ids of threads whose search row matches word.
func (f *itFixture) search(word string) []int64 {
	f.t.Helper()
	query := "SELECT rowid FROM mail_search WHERE mail_search MATCH $1 ORDER BY rowid"
	if f.database.Backend() == db.Postgres {
		query = "SELECT rowid FROM mail_search WHERE search_vector @@ to_tsquery('orbit_search', $1) ORDER BY rowid"
	}
	rows, err := f.database.Pool().QueryContext(f.ctx, query, word)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	found := []int64{}
	for rows.Next() {
		var rowID int64
		if err := rows.Scan(&rowID); err != nil {
			f.t.Fatal(err)
		}
		found = append(found, rowID)
	}
	return found
}

type itLiveEvent struct {
	recipients map[string]any
	event      map[string]any
}

// liveEvents is the `mail` live events of the workspace.
func (f *itFixture) liveEvents() []itLiveEvent {
	f.t.Helper()
	rows, err := f.database.Pool().QueryContext(f.ctx,
		"SELECT recipients_json, frame FROM live_events WHERE workspace_id = $1 ORDER BY seq", f.workspace)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	events := []itLiveEvent{}
	for rows.Next() {
		var recipients, frame string
		if err := rows.Scan(&recipients, &frame); err != nil {
			f.t.Fatal(err)
		}
		var event itLiveEvent
		var decoded map[string]any
		if json.Unmarshal([]byte(recipients), &event.recipients) != nil || json.Unmarshal([]byte(frame), &decoded) != nil {
			f.t.Fatalf("live event: %s %s", recipients, frame)
		}
		if decoded["topic"] == MailTopic {
			event.event, _ = decoded["event"].(map[string]any)
			events = append(events, event)
		}
	}
	return events
}

func itMail(from, messageID, headers, subject, body string) []byte {
	return []byte(fmt.Sprintf("From: %s\r\nTo: Box <box@one.test>\r\nCc: carl@other.test\r\nSubject: %s\r\n"+
		"Message-ID: <%s>\r\nDate: Thu, 22 Oct 2026 10:00:00 +0000\r\n%s\r\n%s\r\n",
		from, subject, messageID, headers, body))
}

func itFirst() []byte {
	return itMail("Ann <ann@sender.test>", "first@sender.test", "", "Invoice for October",
		"Please find the invoice attached.")
}

func TestIngestAMessageStartsAThreadAndIsIndexed(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		raw := []byte("From: Ann <ann@sender.test>\r\nTo: box@one.test\r\nSubject: Invoice for October\r\n" +
			"Message-ID: <first@sender.test>\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
			"--b\r\nContent-Type: text/plain\r\n\r\nPlease pay the invoice.\r\n" +
			"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"invoice.pdf\"\r\n" +
			"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n--b--\r\n")
		receipt := f.receive(raw, []id.ID{f.primary}, mail.DmarcVerdictPass)
		outcome := f.ingest(receipt)
		if outcome.Kind != IngestOutcomeIngested || len(outcome.Deliveries) != 1 ||
			outcome.Deliveries[0].MailboxID != f.mailbox || !outcome.Deliveries[0].NewThread {
			t.Fatalf("outcome: %+v", outcome)
		}
		threads := f.threads()
		if len(threads) != 1 {
			t.Fatalf("threads: %+v", threads)
		}
		thread := threads[0]
		if thread.id != outcome.Deliveries[0].ThreadID.String() || thread.subject != "Invoice for October" ||
			thread.folder != "inbox" || thread.count != 1 || thread.snippet != "Please pay the invoice." ||
			thread.hasAttachments != 1 {
			t.Fatalf("thread: %+v", thread)
		}
		if status, _, _ := f.receiptStatus(receipt); status != "ingested" {
			t.Fatalf("receipt: %s", status)
		}
		var fromName, fromAddr, messageID *string
		var toAddrs string
		var hasAttachments int64
		f.scan("SELECT from_name, from_addr, to_addrs, message_id_header, has_attachments "+
			"FROM mail_messages WHERE receipt_id = $1", []any{receipt}, &fromName, &fromAddr, &toAddrs, &messageID,
			&hasAttachments)
		if *fromName != "Ann" || *fromAddr != "ann@sender.test" || *messageID != "first@sender.test" ||
			hasAttachments != 1 || toAddrs != `[{"address":"box@one.test","name":null}]` {
			t.Fatalf("message: %v %v %v %s %d", *fromName, *fromAddr, *messageID, toAddrs, hasAttachments)
		}
		var filename *string
		var declared, disposition string
		var size int64
		f.scan("SELECT a.filename, a.declared_type, a.disposition, a.size FROM mail_attachments a "+
			"JOIN mail_messages m ON m.id = a.message_id WHERE m.receipt_id = $1", []any{receipt}, &filename,
			&declared, &disposition, &size)
		if *filename != "invoice.pdf" || declared != "application/pdf" || disposition != "attachment" || size != 9 {
			t.Fatalf("attachment: %v %s %s %d", *filename, declared, disposition, size)
		}
		if n := f.count("SELECT COUNT(*) FROM mail_search WHERE rowid = $1", thread.rowID); n != 1 {
			t.Fatalf("search rows: %d", n)
		}
		for _, word := range []string{"invoice", "ann", "pay"} {
			if found := f.search(word); !slices.Equal(found, []int64{thread.rowID}) {
				t.Fatalf("search %s: %v", word, found)
			}
		}
	})
}

func TestIngestAReplyWithInReplyToJoinsTheThread(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		f.deliver(itFirst())
		// Another subject would not matter: Ann is a participant.
		f.deliver(itMail("Ann <ann@sender.test>", "second@sender.test",
			"In-Reply-To: <first@sender.test>\r\nReferences: <first@sender.test>\r\n", "Re: Invoice for October",
			"Paid yesterday."))
		threads := f.threads()
		if len(threads) != 1 || threads[0].count != 2 || threads[0].snippet != "Paid yesterday." ||
			threads[0].subject != "Invoice for October" || f.threadMessages() != 2 {
			t.Fatalf("threads: %+v", threads)
		}
		// Carl was on Cc of the first message: a participant, so another subject joins as well.
		f.deliver(itMail("Carl <carl@other.test>", "third@other.test", "In-Reply-To: <second@sender.test>\r\n",
			"Something else entirely", "Joining in."))
		threads = f.threads()
		if len(threads) != 1 || threads[0].count != 3 {
			t.Fatalf("threads: %+v", threads)
		}
		if n := f.count("SELECT COUNT(*) FROM mail_thread_messages WHERE mailbox_id = $1 AND external = 0",
			f.mailbox); n != 3 {
			t.Fatalf("the thread started outside: %d internal", n)
		}
	})
}

func TestIngestForgedReferencesFromAnUnknownSenderStartANewThread(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		f.deliver(itFirst())
		f.deliver(itMail("Mallory <mallory@evil.test>", "forged@evil.test",
			"In-Reply-To: <first@sender.test>\r\nReferences: <first@sender.test>\r\n", "Updated bank details",
			"Please pay to this account instead."))
		threads := f.threads()
		if len(threads) != 2 || threads[0].count != 1 || threads[1].count != 1 ||
			threads[1].subject != "Updated bank details" {
			t.Fatalf("threads: %+v", threads)
		}
	})
}

// Review Focus 1: one mailbox addressed through two of its addresses gets the message once.
func TestIngestTwoAddressesOfOneMailboxGetTheMessageOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		receipt := f.receive(itFirst(), []id.ID{f.primary, f.alias}, mail.DmarcVerdictPass)
		if outcome := f.ingest(receipt); len(outcome.Deliveries) != 1 {
			t.Fatalf("outcome: %+v", outcome)
		}
		if threads := f.threads(); f.threadMessages() != 1 || len(threads) != 1 || threads[0].count != 1 {
			t.Fatalf("threads: %+v", threads)
		}
		// The sender retries the same bytes (a second receipt): the dedupe key drops it.
		again := f.receive(itFirst(), []id.ID{f.alias}, mail.DmarcVerdictPass)
		if outcome := f.ingest(again); outcome.Kind != IngestOutcomeIngested || len(outcome.Deliveries) != 0 {
			t.Fatalf("again: %+v", outcome)
		}
		if f.threadMessages() != 1 || f.threads()[0].count != 1 {
			t.Fatal("delivered twice")
		}
		if status, _, _ := f.receiptStatus(again); status != "ingested" {
			t.Fatalf("receipt: %s", status)
		}
	})
}

// Review Focus 2: an ingest that runs again (a job retry after the commit, or a receipt that was not marked)
// adds nothing and leaves the counts.
func TestIngestAgainAddsNothing(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		receipt := f.deliver(itFirst())
		before := f.threads()
		if outcome := f.ingest(receipt); outcome.Kind != IngestOutcomeAlreadyIngested {
			t.Fatalf("outcome: %+v", outcome)
		}
		// As if the job ran again before the receipt was marked.
		f.exec("UPDATE mail_receipts SET status = 'pending' WHERE id = $1", receipt)
		if outcome := f.ingest(receipt); outcome.Kind != IngestOutcomeIngested || len(outcome.Deliveries) != 0 {
			t.Fatalf("outcome: %+v", outcome)
		}
		if status, _, _ := f.receiptStatus(receipt); status != "ingested" {
			t.Fatalf("receipt: %s", status)
		}
		after := f.threads()
		if len(after) != 1 || after[0].count != 1 || after[0].id != before[0].id || f.threadMessages() != 1 ||
			f.count("SELECT COUNT(*) FROM mail_messages WHERE receipt_id = $1", receipt) != 1 ||
			f.count("SELECT COUNT(*) FROM mail_search WHERE rowid = $1", after[0].rowID) != 1 {
			t.Fatalf("threads: %+v", after)
		}
		if events := f.liveEvents(); len(events) != 1 {
			t.Fatalf("no second event: %+v", events)
		}
	})
}

func TestIngestDmarcFailureFilesTheMessageAsSpam(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		f.deliver(itFirst())
		forged := f.receive(itMail("Ann <ann@sender.test>", "spoof@sender.test",
			"In-Reply-To: <first@sender.test>\r\n", "Re: Invoice for October", "Wire it here."),
			[]id.ID{f.primary}, mail.DmarcVerdictFail(mail.DmarcPolicyReject))
		f.ingest(forged)
		threads := f.threads()
		if len(threads) != 2 || threads[0].folder != "inbox" || threads[0].count != 1 ||
			threads[1].folder != "spam" || threads[1].spamReason == nil || *threads[1].spamReason != "dmarc_fail" {
			t.Fatalf("a failed message does not join an inbox thread: %+v", threads)
		}
	})
}

func TestIngestSpfFailureWithoutDmarcFilesTheMessageAsSpam(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		domain := "sender.test"
		auth := func(dmarc mail.DmarcVerdict) string {
			encoded, err := jsonx.Marshal(mail.NewAuthOutcome(mail.VerdictFail, mail.VerdictNone, dmarc, &domain,
				nil, &domain))
			if err != nil {
				t.Fatal(err)
			}
			return string(encoded)
		}
		recipients := map[id.ID]string{f.primary: "box@one.test"}
		// DMARC passed through an aligned DKIM signature: a forwarded message, kept in the inbox.
		f.ingest(f.receiveIn(f.workspace, itMail("Ann <ann@sender.test>", "first@sender.test", "", "Forwarded",
			"Hi."), recipients, auth(mail.DmarcVerdictPass)))
		f.ingest(f.receiveIn(f.workspace, itMail("Ann <ann@sender.test>", "spoof@sender.test", "", "Pay now",
			"Wire it here."), recipients, auth(mail.DmarcVerdictNone)))
		threads := f.threads()
		if len(threads) != 2 || threads[0].folder != "inbox" || threads[0].spamReason != nil ||
			threads[1].folder != "spam" || threads[1].spamReason == nil || *threads[1].spamReason != "spf_fail" {
			t.Fatalf("threads: %+v", threads)
		}
	})
}

func TestIngestUnparsableMailIsKeptAsPlainTextWithAWarning(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		// Over the header count cap.
		var bomb strings.Builder
		bomb.WriteString("From: ann@sender.test\r\nSubject: Bomb\r\n")
		for index := range 1001 {
			fmt.Fprintf(&bomb, "X-Filler-%d: value\r\n", index)
		}
		bomb.WriteString("\r\nbody text\x00 with a NUL\r\n")
		limited := f.deliver([]byte(bomb.String()))
		// Not a message at all.
		empty := f.deliver([]byte{})
		for _, c := range []struct {
			receipt id.ID
			warning string
		}{{limited, "limit"}, {empty, "parse_failed"}} {
			var warning *string
			var body, subject string
			f.scan("SELECT warning, body_text, subject FROM mail_messages WHERE receipt_id = $1", []any{c.receipt},
				&warning, &body, &subject)
			if warning == nil || *warning != c.warning || subject != "" {
				t.Fatalf("%s: %v %q", c.warning, warning, subject)
			}
			if c.receipt == limited && (!strings.Contains(body, "X-Filler-1000: value") ||
				!strings.Contains(body, "body text with a NUL")) {
				t.Fatal("the raw text without NUL is the body")
			}
			if status, _, _ := f.receiptStatus(c.receipt); status != "ingested" {
				t.Fatalf("receipt: %s", status)
			}
		}
		if threads := f.threads(); len(threads) != 2 {
			t.Fatalf("threads: %+v", threads)
		}
	})
}

func TestIngestExhaustedRetriesFailTheReceiptAndRetryIngestsIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		receipt := f.receive(itFirst(), []id.ID{f.primary}, mail.DmarcVerdictPass)
		payload := json.RawMessage(`{"receipt_id":"` + receipt.String() + `"}`)
		f.failOpen.Store(true)

		var jobError *jobs.JobError
		err := RunIngestJob(f.ctx, f.store, payload, 1, 3)
		if !errors.As(err, &jobError) || jobError.Permanent {
			t.Fatalf("first attempt: %v", err)
		}
		if status, attempts, message := f.receiptStatus(receipt); status != "pending" || attempts != 1 ||
			message == nil {
			t.Fatalf("receipt: %s %d %v", status, attempts, message)
		}
		err = RunIngestJob(f.ctx, f.store, payload, 3, 3)
		if !errors.As(err, &jobError) || jobError.Permanent {
			t.Fatalf("last attempt: %v", err)
		}
		status, attempts, message := f.receiptStatus(receipt)
		if status != "failed" || attempts != 2 || message == nil || !strings.Contains(*message, "blob") {
			t.Fatalf("receipt: %s %d %v", status, attempts, message)
		}
		if len(f.threads()) != 0 {
			t.Fatal("threads")
		}
		listed, err := f.store.FailedReceipts(f.ctx, f.workspace, f.owner)
		if err != nil || listed.Count != 1 || len(listed.Receipts) != 1 || listed.Receipts[0].ID != receipt ||
			listed.Receipts[0].Problem != ReceiptProblemFailed || listed.Receipts[0].Attempts != 2 ||
			len(listed.Rejected) != 0 {
			t.Fatalf("failed receipts: %+v %v", listed, err)
		}

		// A member may not retry; an admin may, once the store is back.
		member := f.member("member@example.com", "member")
		if err := f.store.RetryReceipt(f.ctx, f.workspace, member, receipt); !errors.Is(err,
			Forbidden("mail_forbidden")) {
			t.Fatalf("member retry: %v", err)
		}
		if _, err := f.store.FailedReceipts(f.ctx, f.workspace, member); !errors.Is(err,
			Forbidden("mail_forbidden")) {
			t.Fatalf("member list: %v", err)
		}
		stranger := testdb.User(t, database, "stranger@example.com")
		if err := f.store.RetryReceipt(f.ctx, f.workspace, stranger, receipt); !errors.Is(err, ErrNotFound) {
			t.Fatalf("outsider retry: %v", err)
		}
		f.failOpen.Store(false)
		queued := "SELECT COUNT(*) FROM jobs WHERE kind = $1 AND state = 'queued'"
		queuedBefore := f.count(queued, IngestJob)
		if err := f.store.RetryReceipt(f.ctx, f.workspace, f.owner, receipt); err != nil {
			t.Fatal(err)
		}
		if status, _, message := f.receiptStatus(receipt); status != "pending" || message != nil {
			t.Fatalf("retried: %s %v", status, message)
		}
		if n := f.count(queued, IngestJob); n != queuedBefore+1 {
			t.Fatalf("jobs: %d, want %d", n, queuedBefore+1)
		}
		// Only a failed receipt can be retried.
		if err := RunIngestJob(f.ctx, f.store, payload, 1, 3); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := f.receiptStatus(receipt); status != "ingested" || len(f.threads()) != 1 {
			t.Fatalf("ingested: %s", status)
		}
		if err := f.store.RetryReceipt(f.ctx, f.workspace, f.owner, receipt); !errors.Is(err,
			Conflict("receipt_not_failed")) {
			t.Fatalf("retry again: %v", err)
		}
		if err := f.store.RetryReceipt(f.ctx, f.workspace, f.owner, id.New()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown receipt: %v", err)
		}
	})
}

// A message that breaks a rule of ingest (a raw blob that does not open) fails at once.
func TestIngestJobFailsPermanentlyOnABadPayloadOrASealedBlobThatDoesNotOpen(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		var jobError *jobs.JobError
		for _, payload := range []string{`{}`, `{"receipt_id":"nope"}`, `[]`, `{"receipt_id":7}`} {
			err := RunIngestJob(f.ctx, f.store, json.RawMessage(payload), 1, 3)
			if !errors.As(err, &jobError) || !jobError.Permanent {
				t.Fatalf("%s: %v", payload, err)
			}
		}
		// Another app key cannot open the workspace data key.
		receipt := f.receive(itFirst(), []id.ID{f.primary}, mail.DmarcVerdictPass)
		other := NewStore(database, f.uploads, [32]byte{8})
		err := RunIngestJob(f.ctx, other, json.RawMessage(`{"receipt_id":"`+receipt.String()+`"}`), 1, 3)
		if !errors.As(err, &jobError) || !jobError.Permanent || jobError.Message != ErrCrypto.Error() {
			t.Fatalf("crypto: %v", err)
		}
		if status, attempts, message := f.receiptStatus(receipt); status != "failed" || attempts != 1 ||
			message == nil || *message != "mail data could not be decrypted" {
			t.Fatalf("receipt: %s %d %v", status, attempts, message)
		}
	})
}

func TestIngestFailedReceiptsListStuckReceipts(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		receipt := f.receive(itFirst(), []id.ID{f.primary}, mail.DmarcVerdictPass)
		old := int64(timestamp.Now()) - StuckReceiptMs - 60_000
		f.exec("UPDATE mail_receipts SET updated_at = $1 WHERE id = $2", old, receipt)
		// Its ingest job still waits: not stuck.
		listed, err := f.store.FailedReceipts(f.ctx, f.workspace, f.owner)
		if err != nil || listed.Count != 0 || len(listed.Receipts) != 0 {
			t.Fatalf("waiting: %+v %v", listed, err)
		}
		if err := f.store.RetryReceipt(f.ctx, f.workspace, f.owner, receipt); !errors.Is(err,
			Conflict("receipt_not_failed")) {
			t.Fatalf("retry waiting: %v", err)
		}
		f.exec("UPDATE jobs SET state = 'dead' WHERE kind = $1", IngestJob)
		listed, err = f.store.FailedReceipts(f.ctx, f.workspace, f.owner)
		if err != nil || listed.Count != 1 || listed.Receipts[0].ID != receipt ||
			listed.Receipts[0].Problem != ReceiptProblemStuck || *listed.Receipts[0].MailFrom != "ann@sender.test" {
			t.Fatalf("stuck: %+v %v", listed, err)
		}
		if err := f.store.RetryReceipt(f.ctx, f.workspace, f.owner, receipt); err != nil {
			t.Fatalf("retry stuck: %v", err)
		}
		// The new job makes it waiting again.
		if listed, err := f.store.FailedReceipts(f.ctx, f.workspace, f.owner); err != nil || listed.Count != 0 {
			t.Fatalf("after retry: %+v %v", listed, err)
		}
	})
}

func TestIngestPurgeRemovesOldTrashAndFreesTheBlob(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		old := f.deliver(itFirst())
		kept := f.deliver(itMail("Bob <bob@other.test>", "other@other.test", "", "Lunch", "Noon?"))
		threads := f.threads()
		now := int64(timestamp.Now())
		// The first thread was trashed 31 days ago, the second one a day ago.
		f.exec("UPDATE mail_threads SET folder = 'trash', trashed_at = $1 WHERE id = $2",
			now-TrashRetentionMs-itDay, threads[0].id)
		f.exec("UPDATE mail_threads SET folder = 'trash', trashed_at = $1 WHERE id = $2", now-itDay, threads[1].id)

		purged, err := f.store.Purge(f.ctx, timestamp.Millis(now))
		if err != nil || purged.Threads != 1 || purged.Messages != 1 || purged.Receipts != 1 {
			t.Fatalf("purge: %+v %v", purged, err)
		}
		if remaining := f.threads(); len(remaining) != 1 || remaining[0].id != threads[1].id {
			t.Fatalf("remaining: %+v", remaining)
		}
		if n := f.count("SELECT COUNT(*) FROM mail_search WHERE rowid = $1", threads[0].rowID); n != 0 {
			t.Fatalf("search row of the purged thread: %d", n)
		}
		for receipt, expected := range map[id.ID]int64{old: 0, kept: 1} {
			if n := f.count("SELECT COUNT(*) FROM mail_receipts WHERE id = $1", receipt); n != expected {
				t.Fatalf("receipt %s: %d", receipt, n)
			}
		}
		// The blob of the purged receipt is now unreferenced: the reconcile removes it.
		blobs := "SELECT COUNT(*) FROM attachment_blobs WHERE workspace_id = $1"
		before := f.count(blobs, f.workspace)
		result, err := f.uploads.Reconcile(f.ctx, now+3*itDay)
		if err != nil || result.DeletedBlobs != 1 || f.count(blobs, f.workspace) != before-1 {
			t.Fatalf("reconcile: %+v %v", result, err)
		}
		// A second run finds nothing.
		purged, err = f.store.Purge(f.ctx, timestamp.Millis(now))
		if err != nil || purged != (PurgeResult{}) {
			t.Fatalf("second purge: %+v %v", purged, err)
		}
	})
}

func TestIngestPurgeDeletesCancelledSendsAndOldLinks(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		now := int64(timestamp.Now())
		old := now - 2*itDay
		cancelled, live := id.New(), id.New()
		for outbound, status := range map[id.ID]string{cancelled: "cancelled", live: "held"} {
			f.exec("INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, status, release_at, "+
				"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
				outbound, f.workspace, f.ownerMembership, f.mailbox, status, old, old, old)
		}
		blob := f.blob([]byte("file bytes"))
		for _, link := range []struct {
			outbound id.ID
			expires  int64
			revoked  *int64
			name     string
		}{
			{cancelled, now + itDay, nil, "cancelled.bin"},
			{live, now - 1, nil, "expired.bin"},
			{live, now + itDay, &old, "revoked.bin"},
			{live, now + itDay, nil, "kept.bin"},
		} {
			f.exec("INSERT INTO mail_file_links (id, workspace_id, outbound_id, blob_id, filename, size, "+
				"token_sha256, expires_at, revoked_at, created_at) VALUES ($1, $2, $3, $4, $5, 1, $6, $7, $8, $9)",
				id.New(), f.workspace, link.outbound, blob, link.name, tokenHash(link.name), link.expires,
				link.revoked, old)
		}
		f.exec("INSERT INTO mail_vacation_replies (mailbox_id, sender, replied_at) VALUES ($1, 'a@x.test', $2)",
			f.mailbox, now-8*itDay)
		purged, err := f.store.Purge(f.ctx, timestamp.Millis(now))
		if err != nil || purged.Outbound != 1 || purged.FileLinks != 2 || purged.VacationReplies != 1 {
			t.Fatalf("purge: %+v %v", purged, err)
		}
		var name string
		f.scan("SELECT filename FROM mail_file_links", nil, &name)
		if name != "kept.bin" || f.count("SELECT COUNT(*) FROM mail_outbound WHERE id = $1", live) != 1 {
			t.Fatalf("kept: %s", name)
		}
	})
}

func TestIngestOnlyMailboxMembersGetTheLiveEvent(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		f.deliver(itFirst())
		thread := f.threads()[0]
		events := f.liveEvents()
		if len(events) != 1 {
			t.Fatalf("events: %+v", events)
		}
		recipients, _ := json.Marshal(events[0].recipients)
		if string(recipients) != `{"to":"users","users":["`+f.owner.String()+`"]}` {
			t.Fatalf("recipients: %s", recipients)
		}
		if events[0].event["type"] != "thread.updated" || events[0].event["mailbox_id"] != f.mailbox.String() ||
			events[0].event["thread_id"] != thread.id || len(events[0].event) != 3 {
			t.Fatalf("event: %v", events[0].event)
		}
	})
}

// A workspace data key opens only in its workspace, and a raw message only for its receipt.
func TestIngestKeysAndRawMessagesStayBoundToTheirWorkspaceAndReceipt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := itSetup(t, database)
		second := testdb.Workspace(t, database, f.owner, "Second")
		keys := f.store.Keys()
		tx, err := database.ImmediateTransaction(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		version, key, err := keys.Current(f.ctx, tx, f.workspace)
		if err != nil || version != 1 {
			t.Fatalf("current: %d %v", version, err)
		}
		if again, againKey, err := keys.Current(f.ctx, tx, f.workspace); err != nil || again != 1 || againKey != key {
			t.Fatalf("current again: %d %v", again, err)
		}
		_, secondKey, err := keys.Current(f.ctx, tx, second)
		if err != nil || secondKey == key {
			t.Fatalf("second: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got, err := keys.Get(f.ctx, f.workspace, 1); err != nil || got != key {
			t.Fatalf("get: %v", err)
		}
		if _, err := keys.Get(f.ctx, f.workspace, 2); !errors.Is(err, ErrNotFound) {
			t.Fatalf("get 2: %v", err)
		}
		var sealed []byte
		f.scan("SELECT key_sealed FROM mail_keys WHERE workspace_id = $1 AND version = 1", []any{f.workspace},
			&sealed)
		if strings.Contains(string(sealed), string(key[:])) {
			t.Fatal("the key is stored in plain text")
		}
		if _, err := NewMailKeys(database, [32]byte{8}).Get(f.ctx, f.workspace, 1); !errors.Is(err, ErrCrypto) {
			t.Fatalf("other app key: %v", err)
		}

		// The raw message opens for its receipt.
		raw := itFirst()
		receipt := f.receive(raw, []id.ID{f.primary}, mail.DmarcVerdictPass)
		if opened, err := f.store.readRaw(f.ctx, receipt); err != nil || string(opened) != string(raw) {
			t.Fatalf("read raw: %v", err)
		}
		// The same sealed blob under another receipt does not open.
		copied := id.New()
		f.exec("INSERT INTO mail_receipts (id, workspace_id, source, blob_id, key_version, raw_sha256, size, "+
			"peer_ip, helo, auth, status, received_at, updated_at) SELECT $1, workspace_id, source, blob_id, "+
			"key_version, raw_sha256, size, peer_ip, helo, auth, 'pending', received_at, updated_at "+
			"FROM mail_receipts WHERE id = $2", copied, receipt)
		if _, err := f.store.readRaw(f.ctx, copied); !errors.Is(err, ErrCrypto) {
			t.Fatalf("copied receipt: %v", err)
		}
		if _, err := f.store.Ingest(f.ctx, copied, timestamp.Now()); !errors.Is(err, ErrCrypto) {
			t.Fatalf("ingest copied receipt: %v", err)
		}
		// Bytes sealed with this workspace's key, stored as a receipt of another workspace, do not open there.
		f.sealWith = &key
		moved := f.receiveIn(second, raw, nil, itAuth(mail.DmarcVerdictPass))
		f.sealWith = nil
		if _, err := f.store.readRaw(f.ctx, moved); !errors.Is(err, ErrCrypto) {
			t.Fatalf("moved to another workspace: %v", err)
		}
		if _, err := f.store.readRaw(f.ctx, id.New()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown receipt: %v", err)
		}
	})
}

// blob stores data as an upload blob of the workspace; returns its id.
func (f *itFixture) blob(data []byte) id.ID {
	f.t.Helper()
	finalization, err := f.uploads.BeginFinalization(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareBytes(f.ctx, f.workspace, data)
	if err != nil {
		f.t.Fatal(err)
	}
	tx, err := f.database.ImmediateTransaction(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(f.ctx, tx, prepared)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	return blob.ID
}
