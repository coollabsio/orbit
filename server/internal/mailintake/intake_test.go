package mailintake

// A received message is sealed, stored as a blob and recorded as a
// receipt with its ingest job in one transaction; any failure stores nothing for any workspace. Health test
// messages only record their result.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var (
	intakeAppKey = [32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}
	intakeRaw    = []byte("From: Ann <ann@sender.test>\r\nTo: box@one.test\r\nSubject: Hello\r\n\r\nHi there\r\n")
)

// switchableStore is the local store, or an error from Install while fail is set.
type switchableStore struct {
	*files.LocalBlobStore
	fail *atomic.Bool
}

func (s switchableStore) Install(ctx context.Context, upload *files.StagedUpload) (files.StoredObject, error) {
	if s.fail.Load() {
		return files.StoredObject{}, &files.IOError{Path: "blobs", Err: errors.New("disk full")}
	}
	return s.LocalBlobStore.Install(ctx, upload)
}

type intakeFixture struct {
	t             *testing.T
	ctx           context.Context
	database      *db.Database
	store         *mailstore.Store
	intake        *MailIntake
	fail          *atomic.Bool
	first, second id.ID
}

func newIntakeFixture(t *testing.T, database *db.Database, maxMessageBytes uint64) *intakeFixture {
	t.Helper()
	owner := testdb.User(t, database, "owner@example.com")
	f := &intakeFixture{t: t, ctx: context.Background(), database: database, fail: &atomic.Bool{},
		first: testdb.Workspace(t, database, owner, "Orbit")}
	f.second = testdb.Workspace(t, database, owner, "Second")
	mutations := files.NewAttachmentMutationCoordinator()
	store := switchableStore{LocalBlobStore: files.NewLocalBlobStore(t.TempDir()), fail: f.fail}
	uploads := files.NewUploadService(database, store, mutations, files.DefaultUploadLimits())
	f.store = mailstore.NewStore(database, uploads, intakeAppKey)
	f.intake = New(f.store, maxMessageBytes)
	return f
}

func (f *intakeFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *intakeFixture) count(query string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.database.Pool().QueryRowContext(f.ctx, query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// address is a verified domain with a shared mailbox and its primary address local@domain; it returns (domain
// id, address id).
func (f *intakeFixture) address(workspace id.ID, domain, local string) (id.ID, id.ID) {
	f.t.Helper()
	now, domainID, mailboxID, addressID := timestamp.Now(), id.New(), id.New(), id.New()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'verified', 'token', $4, $4)", domainID, workspace, domain, now)
	f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Box', NULL, 'active', $3, $3)", mailboxID, workspace, now)
	f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
		"VALUES ($1, $2, $3, $4, 'primary', $5)", addressID, domainID, mailboxID, local, now)
	return domainID, addressID
}

func (f *intakeFixture) receipts(workspace id.ID) int64 {
	return f.count("SELECT COUNT(*) FROM mail_receipts WHERE workspace_id = $1", workspace)
}

func (f *intakeFixture) blobs(workspace id.ID) int64 {
	return f.count("SELECT COUNT(*) FROM attachment_blobs WHERE workspace_id = $1", workspace)
}

func (f *intakeFixture) jobs() int64 {
	return f.count("SELECT COUNT(*) FROM jobs WHERE kind = $1", "mail.ingest")
}

func intakeAuth() mail.AuthOutcome {
	sender := "sender.test"
	return mail.AuthOutcome{Spf: mail.VerdictPass, Dkim: mail.VerdictNone,
		Dmarc: mail.DmarcVerdictFail(mail.DmarcPolicyReject), SpfDomain: &sender, FromDomain: &sender}
}

func intakeMessage(recipients ...Recipient) InboundMessage {
	from := "ann@sender.test"
	return InboundMessage{Source: Source{Kind: SourceSmtp}, Raw: intakeRaw, MailFrom: &from,
		Recipients: recipients, PeerIP: netip.MustParseAddr("192.0.2.1"), Helo: "mx.sender.test",
		TLS: &smtp.TlsInfo{Version: "TLSv1.3", Cipher: "TLS13_AES_128_GCM_SHA256"}, Auth: intakeAuth()}
}

func to(workspace, address id.ID, rcpt string) Recipient {
	return Recipient{Kind: RecipientMailbox, WorkspaceID: workspace, AddressID: address, Rcpt: rcpt}
}

func jsonValue(t *testing.T, text string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return value
}

func TestIngestKindUsesThePlannedLimits(t *testing.T) {
	kind := mailstore.MailIngestKind()
	if kind.Name() != "mail.ingest" {
		t.Fatalf("name %s", kind.Name())
	}
	limits := kind.DefaultLimits()
	if limits.Concurrency == nil || *limits.Concurrency != 4 {
		t.Fatalf("concurrency %v", limits.Concurrency)
	}
	if limits.WorkspaceConcurrency == nil || *limits.WorkspaceConcurrency != 2 {
		t.Fatalf("workspace concurrency %v", limits.WorkspaceConcurrency)
	}
}

func TestAcceptStoresASealedReceiptAndEnqueuesIngest(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_intake_", func(t *testing.T, database *db.Database) {
		f := newIntakeFixture(t, database, 52_428_800)
		_, address := f.address(f.first, "one.test", "box")
		_, alias := f.address(f.first, "two.test", "team")

		ids, err := f.intake.Accept(f.ctx, intakeMessage(to(f.first, address, "box+news@one.test"),
			to(f.first, alias, "team@two.test")))
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 {
			t.Fatalf("%d receipts: want one receipt for one workspace", len(ids))
		}
		receiptID := ids[0]

		var workspaceID, blobID, rawSHA256, peerIP, helo, auth, status string
		var keyVersion, size int64
		var mailFrom, tls sql.NullString
		if err := database.Pool().QueryRowContext(f.ctx, "SELECT workspace_id, blob_id, key_version, raw_sha256, "+
			"size, mail_from, peer_ip, helo, tls, auth, status FROM mail_receipts WHERE id = $1", receiptID).Scan(
			&workspaceID, &blobID, &keyVersion, &rawSHA256, &size, &mailFrom, &peerIP, &helo, &tls, &auth,
			&status); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(intakeRaw)
		if workspaceID != f.first.String() || keyVersion != 1 || rawSHA256 != hex.EncodeToString(sum[:]) ||
			size != int64(len(intakeRaw)) || mailFrom.String != "ann@sender.test" || peerIP != "192.0.2.1" ||
			helo != "mx.sender.test" || status != "pending" {
			t.Fatalf("receipt %s %s %d %s %d %v %s %s %s", workspaceID, blobID, keyVersion, rawSHA256, size,
				mailFrom, peerIP, helo, status)
		}
		if !tls.Valid || jsonValue(t, tls.String)["version"] != "TLSv1.3" {
			t.Fatalf("tls %v", tls)
		}
		authJSON := jsonValue(t, auth)
		dmarc, _ := authJSON["dmarc"].(map[string]any)
		if authJSON["spf"] != "pass" || dmarc["result"] != "fail" || dmarc["policy"] != "reject" {
			t.Fatalf("auth %s", auth)
		}
		var decoded mail.AuthOutcome
		if err := json.Unmarshal([]byte(auth), &decoded); err != nil || !reflect.DeepEqual(decoded, intakeAuth()) {
			t.Fatalf("decoded auth %+v %v", decoded, err)
		}

		rows, err := database.Pool().QueryContext(f.ctx,
			"SELECT rcpt, address_id FROM mail_receipt_recipients WHERE receipt_id = $1 ORDER BY rcpt", receiptID)
		if err != nil {
			t.Fatal(err)
		}
		var recipients []string
		for rows.Next() {
			var rcpt string
			var addressID sql.NullString
			if err := rows.Scan(&rcpt, &addressID); err != nil {
				t.Fatal(err)
			}
			recipients = append(recipients, rcpt+" "+addressID.String)
		}
		rows.Close()
		want := []string{"box+news@one.test " + address.String(), "team@two.test " + alias.String()}
		if !reflect.DeepEqual(recipients, want) {
			t.Fatalf("recipients %v, want %v", recipients, want)
		}

		// The blob is the sealed message: it opens with the workspace key and the receipt's AAD only.
		var storageKey string
		if err := database.Pool().QueryRowContext(f.ctx, "SELECT storage_key FROM attachment_blobs WHERE id = $1",
			blobID).Scan(&storageKey); err != nil {
			t.Fatal(err)
		}
		sealed, err := f.store.Uploads().ReadBlob(f.ctx, storageKey)
		if err != nil {
			t.Fatal(err)
		}
		if string(sealed) == string(intakeRaw) {
			t.Fatal("the blob is not sealed")
		}
		key, err := f.store.Keys().Get(f.ctx, f.first, 1)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := mailstore.OpenBlob(&key, mailstore.ReceiptAAD(receiptID), sealed)
		if err != nil || string(opened) != string(intakeRaw) {
			t.Fatalf("opened %q %v", opened, err)
		}
		if _, err := mailstore.OpenBlob(&key, mailstore.ReceiptAAD(id.New()), sealed); err == nil {
			t.Fatal("the blob opened with another receipt's AAD")
		}

		var kind, payload, state string
		var workspace sql.NullString
		if err := database.Pool().QueryRowContext(f.ctx,
			"SELECT kind, workspace_id, payload_json, state FROM jobs WHERE kind = $1", "mail.ingest").Scan(
			&kind, &workspace, &payload, &state); err != nil {
			t.Fatal(err)
		}
		if kind != "mail.ingest" || workspace.String != f.first.String() || state != "queued" ||
			jsonValue(t, payload)["receipt_id"] != receiptID.String() {
			t.Fatalf("job %s %v %s %s", kind, workspace, payload, state)
		}
	})
}

func TestAFailedBlobInstallStoresNothing(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_intake_", func(t *testing.T, database *db.Database) {
		f := newIntakeFixture(t, database, 52_428_800)
		_, address := f.address(f.first, "one.test", "box")
		f.fail.Store(true)

		_, err := f.intake.Accept(f.ctx, intakeMessage(to(f.first, address, "box@one.test")))
		var temporary *TemporaryError
		if !errors.As(err, &temporary) || !strings.Contains(temporary.Text, "disk full") {
			t.Fatalf("error %v: want Temporary from the blob store", err)
		}
		if f.receipts(f.first) != 0 || f.blobs(f.first) != 0 || f.jobs() != 0 {
			t.Fatalf("stored %d receipts, %d blobs, %d jobs", f.receipts(f.first), f.blobs(f.first), f.jobs())
		}

		f.fail.Store(false)
		ids, err := f.intake.Accept(f.ctx, intakeMessage(to(f.first, address, "box@one.test")))
		if err != nil || len(ids) != 1 {
			t.Fatalf("retry %v %v: want the retry of the sender stored", ids, err)
		}
	})
}

func TestOverQuotaIsRefused(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_intake_", func(t *testing.T, database *db.Database) {
		f := newIntakeFixture(t, database, 52_428_800)
		_, address := f.address(f.first, "one.test", "box")
		f.exec("UPDATE instance_settings SET workspace_storage_quota_bytes = 10 WHERE id = 1")

		_, err := f.intake.Accept(f.ctx, intakeMessage(to(f.first, address, "box@one.test")))
		if !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("error %v: want QuotaExceeded", err)
		}
		if f.receipts(f.first) != 0 || f.jobs() != 0 {
			t.Fatalf("stored %d receipts, %d jobs", f.receipts(f.first), f.jobs())
		}
	})
}

func TestOverTheSizeLimitIsRefused(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_intake_", func(t *testing.T, database *db.Database) {
		f := newIntakeFixture(t, database, 16)
		_, address := f.address(f.first, "one.test", "box")

		_, err := f.intake.Accept(f.ctx, intakeMessage(to(f.first, address, "box@one.test")))
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("error %v: want TooLarge", err)
		}
		if f.receipts(f.first) != 0 {
			t.Fatalf("stored %d receipts", f.receipts(f.first))
		}
	})
}

func TestTwoWorkspacesGetTheirOwnReceiptsAndFailTogether(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_intake_", func(t *testing.T, database *db.Database) {
		f := newIntakeFixture(t, database, 52_428_800)
		_, first := f.address(f.first, "one.test", "box")
		_, second := f.address(f.second, "two.test", "box")
		both := intakeMessage(to(f.first, first, "box@one.test"), to(f.second, second, "box@two.test"))

		ids, err := f.intake.Accept(f.ctx, both)
		if err != nil || len(ids) != 2 {
			t.Fatalf("%v %v: want two receipts", ids, err)
		}
		rows, err := database.Pool().QueryContext(f.ctx,
			"SELECT workspace_id, blob_id FROM mail_receipts ORDER BY workspace_id")
		if err != nil {
			t.Fatal(err)
		}
		var blobs [][2]string
		for rows.Next() {
			var row [2]string
			if err := rows.Scan(&row[0], &row[1]); err != nil {
				t.Fatal(err)
			}
			blobs = append(blobs, row)
		}
		rows.Close()
		if len(blobs) != 2 || blobs[0][1] == blobs[1][1] || blobs[0][0] == blobs[1][0] {
			t.Fatalf("receipts %v: want each workspace with its own blob", blobs)
		}
		if f.jobs() != 2 {
			t.Fatalf("%d jobs", f.jobs())
		}

		// The second workspace is over the quota (it already stores 1 MB); the first is not, but the reply is for
		// the whole message, so nothing is stored for either.
		f.exec("UPDATE instance_settings SET workspace_storage_quota_bytes = 1000000 WHERE id = 1")
		now := timestamp.Now()
		f.exec("INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, "+
			"quarantine_until) VALUES ($1, $2, $3, 1000000, 'blobs/large', $4, $4)", id.New(), f.second,
			strings.Repeat("b", 64), now)
		firstBlobs := f.blobs(f.first)
		if _, err := f.intake.Accept(f.ctx, both); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("error %v: want QuotaExceeded", err)
		}
		if f.receipts(f.first) != 1 {
			t.Fatalf("first has %d receipts: want it rolled back", f.receipts(f.first))
		}
		if f.receipts(f.second) != 1 || f.blobs(f.first) != firstBlobs || f.jobs() != 2 {
			t.Fatalf("second %d receipts, first %d blobs (was %d), %d jobs", f.receipts(f.second),
				f.blobs(f.first), firstBlobs, f.jobs())
		}
	})
}

func TestAHealthTestRecordsItsResultWithoutAReceipt(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d7b_intake_", func(t *testing.T, database *db.Database) {
		f := newIntakeFixture(t, database, 52_428_800)
		domain, _ := f.address(f.first, "one.test", "box")
		testID, now := id.New(), timestamp.Now()
		f.exec("INSERT INTO mail_health_tests (id, domain_id, address_local, expires_at, created_at) "+
			"VALUES ($1, $2, 'check-abcdefgh', $3, $4)", testID, domain, now.Int64()+3_600_000, now)

		ids, err := f.intake.Accept(f.ctx, intakeMessage(Recipient{Kind: RecipientHealthTest, TestID: testID,
			Rcpt: "check-abcdefgh@one.test"}))
		if err != nil || len(ids) != 0 {
			t.Fatalf("%v %v: want no receipt", ids, err)
		}
		if f.receipts(f.first) != 0 || f.blobs(f.first) != 0 || f.jobs() != 0 {
			t.Fatalf("stored %d receipts, %d blobs, %d jobs", f.receipts(f.first), f.blobs(f.first), f.jobs())
		}

		var result sql.NullString
		var receivedAt sql.NullInt64
		if err := database.Pool().QueryRowContext(f.ctx,
			"SELECT result, received_at FROM mail_health_tests WHERE id = $1", testID).Scan(&result,
			&receivedAt); err != nil {
			t.Fatal(err)
		}
		if !receivedAt.Valid || !result.Valid {
			t.Fatalf("received_at %v, result %v", receivedAt, result)
		}
		value := jsonValue(t, result.String)
		tls, _ := value["tls"].(map[string]any)
		auth, _ := value["auth"].(map[string]any)
		dmarc, _ := auth["dmarc"].(map[string]any)
		if value["peer_ip"] != "192.0.2.1" || tls["cipher"] != "TLS13_AES_128_GCM_SHA256" ||
			auth["spf"] != "pass" || dmarc["result"] != "fail" {
			t.Fatalf("result %s", result.String)
		}
	})
}
