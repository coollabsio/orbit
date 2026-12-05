package mailsend

// The fixture of deliver_test.go: a workspace with the verified
// domain one.test, an instance direct route, an active DKIM key and the shared mailbox Team (team@one.test), and a
// fake adapter for each delivery context.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const hourMs = int64(3_600_000)

// fakeCall is what one adapter call got.
type fakeCall struct {
	raw, mailFrom, correlation, fromDomain string
	recipients                             []string
}

// fakeAdapter records its calls and answers from a table (accepted with provider id pm-{address} by default).
type fakeAdapter struct {
	mu       sync.Mutex
	calls    []fakeCall
	outcomes map[string]RecipientOutcome
	// How long each call takes.
	delay time.Duration
}

func (f *fakeAdapter) answer(address string, outcome RecipientOutcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.outcomes == nil {
		f.outcomes = map[string]RecipientOutcome{}
	}
	f.outcomes[address] = outcome
}

func (f *fakeAdapter) setDelay(delay time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = delay
}

func (f *fakeAdapter) recorded() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// recipientSet is every recipient of every call, sorted and without repeats.
func (f *fakeAdapter) recipientSet() []string {
	var all []string
	for _, call := range f.recorded() {
		all = append(all, call.recipients...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

func (f *fakeAdapter) Deliver(ctx context.Context, outgoing *Outgoing) []Result {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{raw: string(outgoing.Raw), mailFrom: outgoing.MailFrom,
		correlation: outgoing.Correlation, fromDomain: outgoing.FromDomain,
		recipients: slices.Clone(outgoing.Recipients)})
	delay := f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	results := make([]Result, 0, len(outgoing.Recipients))
	for _, address := range outgoing.Recipients {
		outcome, ok := f.outcomes[address]
		if !ok {
			providerID := "pm-" + address
			outcome = Accept(&providerID)
		}
		results = append(results, Result{address, outcome})
	}
	return results
}

type deliverFixture struct {
	t                                          *testing.T
	ctx                                        context.Context
	database                                   *db.Database
	mail                                       *mailstore.Store
	intake                                     *mailintake.MailIntake
	workspace, user, membership, domain, route id.ID
	mailbox, address                           id.ID
	// fake: direct sending and workspace routes (allowPrivate false); instanceFake: instance routes other than
	// direct (allowPrivate true).
	fake, instanceFake *fakeAdapter
}

// mailReport is a DNS report with the MX result mx (ok, or another domain's MX).
func mailReport(mx string) string {
	mxJSON := `{"status":"ok"}`
	if mx != "ok" {
		mxJSON = fmt.Sprintf(`{"status":"wrong","found":%q}`, mx)
	}
	return `{"verify":{"status":"ok"},"mx":` + mxJSON + `,"dkim":{"status":"ok"},"spf":{"status":"ok"},` +
		`"dmarc":{"status":"ok"}}`
}

func newDeliverFixture(t *testing.T, database *db.Database) *deliverFixture {
	t.Helper()
	ctx := context.Background()
	now := timestamp.Now()
	f := &deliverFixture{t: t, ctx: ctx, database: database, fake: &fakeAdapter{}, instanceFake: &fakeAdapter{}}
	f.user = testdb.User(t, database, "owner@example.com")
	f.workspace = testdb.Workspace(t, database, f.user, "Orbit")
	f.membership = f.membershipOf(f.workspace, f.user)
	if f.exec("UPDATE instance_settings SET mail_enabled = 1 WHERE id = 1") == 0 {
		t.Fatal("no instance_settings row")
	}
	mutations := files.NewAttachmentMutationCoordinator()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()), mutations,
		files.DefaultUploadLimits())
	var appKey [32]byte
	for i := range appKey {
		appKey[i] = 32
	}
	f.mail = mailstore.NewStore(database, uploads, appKey)
	f.intake = mailintake.New(f.mail, 52_428_800)
	f.domain = id.New()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, dns_report, created_at, "+
		"updated_at) VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $4, $4)", f.domain, f.workspace,
		mailReport("ok"), now)
	host := "mx.orbit.test"
	route, err := f.mail.CreateRoute(ctx, mailstore.ProviderScopeInstance, f.user, mailstore.NewRoute{
		Kind: mailstore.SendRouteKindDirect, Name: "Direct", Secrets: mailstore.RouteSecrets{Kind: "none"}},
		&host, "request")
	if err != nil {
		t.Fatal(err)
	}
	f.route = route.ID
	f.exec("UPDATE mail_domains SET send_route_id = $1 WHERE id = $2", f.route, f.domain)
	if _, err := f.mail.RotateDkim(ctx, f.workspace, f.user, f.domain, "request", now); err != nil {
		t.Fatal(err)
	}
	f.exec("UPDATE mail_dkim_keys SET status = 'active' WHERE domain_id = $1", f.domain)
	mailbox, err := f.mail.CreateMailbox(ctx, f.workspace, f.user, mailstore.NewMailbox{
		Kind: mailstore.MailboxKindShared, Name: "Team", DomainID: f.domain, LocalPart: "team",
		MemberIDs: []id.ID{f.membership}}, "request")
	if err != nil {
		t.Fatal(err)
	}
	f.mailbox, f.address = mailbox.ID, mailbox.Addresses[0].ID
	f.exec("INSERT INTO mail_member_settings (membership_id, undo_send_seconds, updated_at) VALUES ($1, 0, 0)",
		f.membership)
	return f
}

func (f *deliverFixture) membershipOf(workspaceID, userID id.ID) id.ID {
	f.t.Helper()
	return id.MustParse(f.text("SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		workspaceID, userID))
}

func (f *deliverFixture) state() *SendJobState { return f.stateWith(20 * time.Minute) }

func (f *deliverFixture) stateWith(sendTimeout time.Duration) *SendJobState {
	return &SendJobState{
		Mail: f.mail,
		Delivery: NewDeliveryContext(maildns.FixedHostname("mx.orbit.test"), DnsMx{DNS: maildns.NewFakeDns()},
			false).WithAdapter(f.fake),
		InstanceDelivery: NewDeliveryContext(maildns.FixedHostname("mx.orbit.test"),
			DnsMx{DNS: maildns.NewFakeDns()}, true).WithAdapter(f.instanceFake),
		Intake:      f.intake,
		SendTimeout: sendTimeout,
	}
}

// exec runs a statement and returns the rows it changed.
func (f *deliverFixture) exec(query string, args ...any) int64 {
	f.t.Helper()
	result, err := f.database.Pool().ExecContext(f.ctx, query, args...)
	if err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	changed, _ := result.RowsAffected()
	return changed
}

func (f *deliverFixture) text(query string, args ...any) string {
	f.t.Helper()
	var value sql.NullString
	if err := f.database.Pool().QueryRowContext(f.ctx, query, args...).Scan(&value); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return value.String
}

func (f *deliverFixture) number(query string, args ...any) int64 {
	f.t.Helper()
	var value sql.NullInt64
	if err := f.database.Pool().QueryRowContext(f.ctx, query, args...).Scan(&value); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return value.Int64
}

// sendAs sends a message of membership from team@one.test at now and clears the queued jobs, so a test sees only
// the runs delivery queues. Returns its id and release time.
func (f *deliverFixture) sendAs(membership id.ID, to, cc, bcc []string, now timestamp.Millis) (id.ID, int64) {
	f.t.Helper()
	list := func(items []string) *[]string {
		if items == nil {
			items = []string{}
		}
		return &items
	}
	subject, body := "Hello", "<p>Hi</p>"
	draft, _, err := f.mail.CreateDraft(f.ctx, membership, f.workspace, mailstore.NewDraft{
		Mode: mailstore.DraftModeNew, FromAddressID: &f.address, To: list(to), Cc: list(cc), Bcc: list(bcc),
		Subject: &subject, BodyHTML: &body})
	if err != nil {
		f.t.Fatal(err)
	}
	outbound, err := f.mail.SendDraft(f.ctx, membership, draft.ID, nil, now)
	if err != nil {
		f.t.Fatal(err)
	}
	f.clearRuns()
	return outbound.ID, outbound.ReleaseAt.Int64()
}

func (f *deliverFixture) sendAt(to, cc, bcc []string, now timestamp.Millis) (id.ID, int64) {
	f.t.Helper()
	return f.sendAs(f.membership, to, cc, bcc, now)
}

func (f *deliverFixture) send(to, cc, bcc []string) (id.ID, int64) {
	f.t.Helper()
	return f.sendAt(to, cc, bcc, timestamp.Now())
}

func (f *deliverFixture) run(outboundID id.ID, now int64) {
	f.t.Helper()
	if err := RunSendJob(f.ctx, f.state(), outboundID, timestamp.FromMillis(now)); err != nil {
		f.t.Fatalf("run at %d: %v", now, err)
	}
}

func (f *deliverFixture) release(outboundID id.ID, now int64) {
	f.t.Helper()
	host := "mx.orbit.test"
	released, err := f.mail.Release(f.ctx, outboundID, &host, timestamp.FromMillis(now))
	if err != nil || released == nil {
		f.t.Fatalf("release: %v %v", released, err)
	}
}

func (f *deliverFixture) deliverDue(state *SendJobState, outboundID id.ID, now int64) NextRun {
	f.t.Helper()
	next, err := DeliverDue(f.ctx, state, outboundID, timestamp.FromMillis(now))
	if err != nil {
		f.t.Fatal(err)
	}
	return next
}

// recipientRecord is a row of mail_outbound_recipients.
type recipientRecord struct {
	id, address, status   string
	attempts              int64
	nextAttemptAt         *int64
	lastResponse          *string
	providerMessageID     *string
	bounceKind, releaseAt *string
}

func (f *deliverFixture) recipients(outboundID id.ID) []recipientRecord {
	f.t.Helper()
	rows, err := f.database.Pool().QueryContext(f.ctx, "SELECT id, address, status, attempts, next_attempt_at, "+
		"last_response, provider_message_id, bounce_kind FROM mail_outbound_recipients WHERE outbound_id = $1 "+
		"ORDER BY address", outboundID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []recipientRecord
	for rows.Next() {
		var r recipientRecord
		var next sql.NullInt64
		var response, provider, kind sql.NullString
		if err := rows.Scan(&r.id, &r.address, &r.status, &r.attempts, &next, &response, &provider,
			&kind); err != nil {
			f.t.Fatal(err)
		}
		if next.Valid {
			r.nextAttemptAt = &next.Int64
		}
		if response.Valid {
			r.lastResponse = &response.String
		}
		if provider.Valid {
			r.providerMessageID = &provider.String
		}
		if kind.Valid {
			r.bounceKind = &kind.String
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *deliverFixture) recipient(outboundID id.ID, address string) recipientRecord {
	f.t.Helper()
	for _, r := range f.recipients(outboundID) {
		if r.address == address {
			return r
		}
	}
	f.t.Fatalf("no recipient %s", address)
	return recipientRecord{}
}

func (f *deliverFixture) statusOf(outboundID id.ID, address string) string {
	f.t.Helper()
	return f.recipient(outboundID, address).status
}

// bounceKind is the recipient's bounce_kind, "" for NULL.
func (f *deliverFixture) bounceKind(outboundID id.ID, address string) string {
	f.t.Helper()
	if kind := f.recipient(outboundID, address).bounceKind; kind != nil {
		return *kind
	}
	return ""
}

// outbound is (status, hold_reason, delivery_summary); "" for NULL.
func (f *deliverFixture) outbound(outboundID id.ID) (string, string, string) {
	f.t.Helper()
	var status string
	var hold, summary sql.NullString
	if err := f.database.Pool().QueryRowContext(f.ctx, "SELECT status, hold_reason, delivery_summary "+
		"FROM mail_outbound WHERE id = $1", outboundID).Scan(&status, &hold, &summary); err != nil {
		f.t.Fatal(err)
	}
	return status, hold.String, summary.String
}

// runs is the times of the queued mail.send runs of the message.
func (f *deliverFixture) runs(outboundID id.ID) []int64 {
	f.t.Helper()
	rows, err := f.database.Pool().QueryContext(f.ctx, "SELECT available_at FROM jobs WHERE kind = 'mail.send' "+
		"AND state = 'queued' AND payload_json = $1 ORDER BY available_at",
		`{"outbound_id":"`+outboundID.String()+`"}`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, at)
	}
	return out
}

func (f *deliverFixture) clearRuns() { f.exec("DELETE FROM jobs WHERE kind = 'mail.send'") }

// threadOf is the thread of the message's sent copy.
func (f *deliverFixture) threadOf(outboundID id.ID) string {
	f.t.Helper()
	return f.text("SELECT tm.thread_id FROM mail_outbound o JOIN mail_thread_messages tm "+
		"ON tm.message_id = o.message_id WHERE o.id = $1", outboundID)
}

// threadState is (folder, read by the sender).
func (f *deliverFixture) threadState(thread string) (string, bool) {
	f.t.Helper()
	var folder string
	var read sql.NullInt64
	var last int64
	if err := f.database.Pool().QueryRowContext(f.ctx, "SELECT t.folder, s.last_read_at, t.last_message_at "+
		"FROM mail_threads t LEFT JOIN mail_thread_user_state s ON s.thread_id = t.id AND s.membership_id = $1 "+
		"WHERE t.id = $2", f.membership, thread).Scan(&folder, &read, &last); err != nil {
		f.t.Fatal(err)
	}
	return folder, read.Valid && read.Int64 >= last
}

// mailEvent is a live event of the mail topic: its recipients and event.
type mailEvent struct {
	recipients map[string]any
	event      map[string]any
}

func (f *deliverFixture) mailEvents() []mailEvent {
	f.t.Helper()
	rows, err := f.database.Pool().QueryContext(f.ctx, "SELECT recipients_json, frame FROM live_events "+
		"WHERE workspace_id = $1 ORDER BY seq", f.workspace)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []mailEvent
	for rows.Next() {
		var recipients, frame string
		if err := rows.Scan(&recipients, &frame); err != nil {
			f.t.Fatal(err)
		}
		var e mailEvent
		var parsed struct {
			Topic string         `json:"topic"`
			Event map[string]any `json:"event"`
		}
		if err := json.Unmarshal([]byte(recipients), &e.recipients); err != nil {
			f.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(frame), &parsed); err != nil {
			f.t.Fatal(err)
		}
		if parsed.Topic == "mail" {
			e.event = parsed.Event
			out = append(out, e)
		}
	}
	return out
}

// secondWorkspace is a second workspace with a verified domain two.test (MX mx: ok points here) and the shared
// mailbox of carl@two.test, read by the owner. Returns (workspace, address).
func (f *deliverFixture) secondWorkspace(mx string) (id.ID, id.ID) {
	f.t.Helper()
	now := timestamp.Now()
	second := testdb.Workspace(f.t, f.database, f.user, "Second")
	membership := f.membershipOf(second, f.user)
	domain, mailbox, address := id.New(), id.New(), id.New()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, dns_report, created_at, "+
		"updated_at) VALUES ($1, $2, 'two.test', 'verified', 'token', $3, $4, $4)", domain, second, mailReport(mx),
		now)
	f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Carl', NULL, 'active', $3, $3)", mailbox, second, now)
	f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
		"VALUES ($1, $2, $3, 'carl', 'primary', $4)", address, domain, mailbox, now)
	f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)", mailbox,
		membership, now)
	return second, address
}

// bea is a second member of the Team mailbox, with no undo time. Returns her membership.
func (f *deliverFixture) bea() id.ID {
	f.t.Helper()
	user, membership, now := id.New(), id.New(), timestamp.Now()
	email := user.String() + "@example.com"
	f.exec("INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'Bea', 'unused', $4, $4)", user, email, email, now)
	f.exec("INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'member', 0, $4, $4)", membership, f.workspace, user, now)
	f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)", f.mailbox,
		membership, now)
	f.exec("INSERT INTO mail_member_settings (membership_id, undo_send_seconds, updated_at) VALUES ($1, 0, 0)",
		membership)
	return membership
}

func at(millis int64) timestamp.Millis { return timestamp.FromMillis(millis) }

func deferredOutcome(response string) RecipientOutcome { return Defer(response) }

func strOr(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

func eachDeliverBackend(t *testing.T, short string, test func(t *testing.T, f *deliverFixture)) {
	testdb.EachBackendNamed(t, "go_d7b_"+short+"_", func(t *testing.T, database *db.Database) {
		test(t, newDeliverFixture(t, database))
	})
}
