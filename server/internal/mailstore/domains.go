package mailstore

// Mail domains (spec §6.1): the claim, the first DKIM key, catch-all, disable and enable, the results
// of the DNS checks and the status they lead to.
//
// A name belongs to one workspace on the instance. A claim is refused when the name, a parent or a subdomain of it
// belongs to another workspace; the same workspace can add subdomains. A re-added domain is a new row: a new id, a
// new token and a new DKIM key, so nothing of an earlier claim (addresses, catch-all, results) carries over.
//
// Enums with data: RecordStatus is a struct {Status, Found} (Found only for RecordStatusWrong; RecordOk,
// RecordMissing, RecordUnknown are the unit variants and RecordWrong(found) builds the wrong one); SendReadiness
// is a struct whose empty Reason is Ready (SendReady).

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ---------------------------------------------------------------- types

const (
	// PendingCheckMs: pending domains are checked this often for PendingWindowMs after they were added.
	PendingCheckMs int64 = 10 * 60 * 1000
	// PendingWindowMs: how long a new domain is checked every PendingCheckMs; then once a day, still pending.
	PendingWindowMs int64 = 72 * 60 * 60 * 1000
	// DailyCheckMs: verified, suspended and older pending domains are checked once a day.
	DailyCheckMs int64 = 24 * 60 * 60 * 1000
	// SuspendedGraceMs: a suspended domain receives mail for this long after suspended_at, then refuses it.
	SuspendedGraceMs int64 = 7 * 24 * 60 * 60 * 1000
	// scheduleSlackMs: the schedule runs every 10 minutes; a check that ran a little less than an interval ago is
	// due, so a domain does not skip a run.
	scheduleSlackMs int64 = 60 * 1000
	// foundMaxChars is the longest record text kept in a report.
	foundMaxChars = 512
	// DnsCheckJob is the job kind of the DNS checks.
	DnsCheckJob = "mail.dns_check"
	// RetiringKeyMs: a rotated-out DKIM key stays published this long, then it is retired.
	RetiringKeyMs int64 = 7 * 24 * 60 * 60 * 1000
	// dnsCheckRequest is the audit request of the DNS check job.
	dnsCheckRequest = "mail.dns_check"
)

// DomainStatus is a domain's status (snake_case in JSON).
type DomainStatus string

const (
	DomainStatusPending   DomainStatus = "pending"
	DomainStatusVerified  DomainStatus = "verified"
	DomainStatusSuspended DomainStatus = "suspended"
	DomainStatusDisabled  DomainStatus = "disabled"
)

func (s DomainStatus) AsStr() string { return string(s) }

func parseDomainStatus(value string) (DomainStatus, error) {
	switch status := DomainStatus(value); status {
	case DomainStatusPending, DomainStatusVerified, DomainStatusSuspended, DomainStatusDisabled:
		return status, nil
	}
	return "", Invalid("status")
}

// RecordStatusKind is the tag of RecordStatus.
type RecordStatusKind string

const (
	RecordStatusOk      RecordStatusKind = "ok"
	RecordStatusMissing RecordStatusKind = "missing"
	RecordStatusWrong   RecordStatusKind = "wrong"
	RecordStatusUnknown RecordStatusKind = "unknown"
)

// RecordStatus is the result of one DNS record check: the JSON has a "status" tag, so {"status":"ok"} or
// {"status":"wrong","found":"…"}. Found is set for Wrong only.
type RecordStatus struct {
	Status RecordStatusKind
	Found  string
}

var (
	RecordOk      = RecordStatus{Status: RecordStatusOk}
	RecordMissing = RecordStatus{Status: RecordStatusMissing}
	RecordUnknown = RecordStatus{Status: RecordStatusUnknown}
)

// RecordWrong is Wrong with found cut to 512 characters.
func RecordWrong(found string) RecordStatus {
	if utf8.RuneCountInString(found) > foundMaxChars {
		n := 0
		for i := range found {
			if n == foundMaxChars {
				found = found[:i]
				break
			}
			n++
		}
	}
	return RecordStatus{Status: RecordStatusWrong, Found: found}
}

func (r RecordStatus) MarshalJSON() ([]byte, error) {
	if r.Status == RecordStatusWrong {
		return jsonx.Marshal(struct {
			Status RecordStatusKind `json:"status"`
			Found  string           `json:"found"`
		}{r.Status, r.Found})
	}
	return jsonx.Marshal(struct {
		Status RecordStatusKind `json:"status"`
	}{r.Status})
}

func (r *RecordStatus) UnmarshalJSON(data []byte) error {
	var raw struct {
		Status *string `json:"status"`
		Found  *string `json:"found"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Status == nil {
		return errors.New("missing field `status`")
	}
	switch kind := RecordStatusKind(*raw.Status); kind {
	case RecordStatusOk, RecordStatusMissing, RecordStatusUnknown:
		*r = RecordStatus{Status: kind}
	case RecordStatusWrong:
		if raw.Found == nil {
			return errors.New("missing field `found`")
		}
		*r = RecordStatus{Status: kind, Found: *raw.Found}
	default:
		return errors.New("unknown variant")
	}
	return nil
}

// DnsReport is the last DNS check of a domain: one result for each record.
type DnsReport struct {
	Verify      RecordStatus `json:"verify"`
	Mx          RecordStatus `json:"mx"`
	Dkim        RecordStatus `json:"dkim"`
	Spf         RecordStatus `json:"spf"`
	Dmarc       RecordStatus `json:"dmarc"`
	DmarcPolicy *string      `json:"dmarc_policy"`
	Zone        *string      `json:"zone"`
	Nameservers []string     `json:"nameservers"`
}

// UnknownDnsReport is a report of nothing known yet.
func UnknownDnsReport() DnsReport {
	return DnsReport{Verify: RecordUnknown, Mx: RecordUnknown, Dkim: RecordUnknown, Spf: RecordUnknown,
		Dmarc: RecordUnknown, Nameservers: []string{}}
}

func (r DnsReport) MarshalJSON() ([]byte, error) {
	type plain DnsReport
	if r.Nameservers == nil {
		r.Nameservers = []string{}
	}
	return jsonx.Marshal(plain(r))
}

// ParseDnsReport reads a stored report: the five statuses are required; dmarc_policy, zone and
// nameservers default when absent (nameservers must not be null).
func ParseDnsReport(text string) (DnsReport, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &fields); err != nil {
		return DnsReport{}, err
	}
	for _, name := range []string{"verify", "mx", "dkim", "spf", "dmarc"} {
		if _, ok := fields[name]; !ok {
			return DnsReport{}, errors.New("missing field `" + name + "`")
		}
	}
	if raw, ok := fields["nameservers"]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return DnsReport{}, errors.New("invalid type: null")
	}
	type plain DnsReport
	var report plain
	if err := json.Unmarshal([]byte(text), &report); err != nil {
		return DnsReport{}, err
	}
	if report.Nameservers == nil {
		report.Nameservers = []string{}
	}
	return DnsReport(report), nil
}

// DkimPublic is the DKIM key the setup page shows (the newest pending or active key).
type DkimPublic struct {
	Selector string
	// PublicKey is base64 DER (SPKI), the p= of the record.
	PublicKey string
	Status    string
}

// DomainSendRoute is the route a domain sends through: its own, else the instance default.
type DomainSendRoute struct {
	ID   id.ID
	Kind SendRouteKind
	// Spf is the route's spf setting (nil when absent or blank).
	Spf *string
}

// DomainProvider is the provider a domain is routed to, with the MX hosts it needs.
type DomainProvider struct {
	ID       id.ID
	Kind     ProviderKind
	Name     string
	MxHosts  []string
	Instance bool
}

// Domain is a mail domain.
type Domain struct {
	ID                id.ID
	WorkspaceID       id.ID
	Name              string
	Status            DomainStatus
	VerifyToken       string
	VerifiedAt        *timestamp.Millis
	LastVerifiedAt    *timestamp.Millis
	SuspendedAt       *timestamp.Millis
	CatchAllMailboxID *id.ID
	Report            *DnsReport
	CheckedAt         *timestamp.Millis
	CreatedAt         timestamp.Millis
	UpdatedAt         timestamp.Millis
	Dkim              *DkimPublic
	AddressCount      int64
	Provider          *DomainProvider
	SendRoute         *DomainSendRoute
	OwnSendRouteID    *id.ID
	DkimRotating      bool
}

// GraceEndsAt is when a suspended domain stops receiving mail.
func (d *Domain) GraceEndsAt() *timestamp.Millis {
	if d.Status != DomainStatusSuspended || d.SuspendedAt == nil {
		return nil
	}
	at := timestamp.Millis(int64(*d.SuspendedAt) + SuspendedGraceMs)
	return &at
}

const domainColumns = "d.id, d.workspace_id, d.name, d.status, d.verify_token, d.verified_at, " +
	"d.last_verified_at, d.suspended_at, d.catch_all_mailbox_id, d.dns_report, d.checked_at, " +
	"d.created_at, d.updated_at, " +
	"(SELECT COUNT(*) FROM mail_addresses a WHERE a.domain_id = d.id) AS address_count, " +
	"k.selector AS dkim_selector, k.public_key AS dkim_public_key, k.status AS dkim_status, " +
	"d.provider_id, p.kind AS provider_kind, p.name AS provider_name, " +
	"p.settings AS provider_settings, p.workspace_id AS provider_workspace_id, " +
	"r.id AS send_route_id, r.kind AS send_route_kind, r.settings AS send_route_settings, " +
	"d.send_route_id AS own_send_route_id, " +
	"(EXISTS (SELECT 1 FROM mail_dkim_keys x WHERE x.domain_id = d.id " +
	"AND x.status = 'pending') AND EXISTS (SELECT 1 FROM mail_dkim_keys y " +
	"WHERE y.domain_id = d.id AND y.status = 'active')) AS dkim_rotating"

const domainFrom = "mail_domains d LEFT JOIN mail_dkim_keys k ON k.id = (" +
	"SELECT k2.id FROM mail_dkim_keys k2 WHERE k2.domain_id = d.id " +
	"AND k2.status IN ('pending', 'active') ORDER BY k2.created_at DESC, k2.id DESC LIMIT 1) " +
	"LEFT JOIN mail_providers p ON p.id = d.provider_id " +
	"LEFT JOIN mail_send_routes r ON r.id = COALESCE(d.send_route_id, " +
	"(SELECT s.mail_send_route_id FROM instance_settings s WHERE s.id = 1))"

// scanDomain scans one row of domainColumns.
func scanDomain(row interface{ Scan(...any) error }) (Domain, error) {
	var (
		domainID, workspaceID, name, status, verifyToken   string
		verifiedAt, lastVerifiedAt, suspendedAt, checkedAt sql.NullInt64
		catchAll, report                                   sql.NullString
		createdAt, updatedAt, addressCount                 int64
		selector, publicKey, dkimStatus                    sql.NullString
		providerID, providerKind, providerName             sql.NullString
		providerSettings, providerWorkspace                sql.NullString
		routeID, routeKind, routeSettings, ownRoute        sql.NullString
		rotating                                           db.Flag
	)
	if err := row.Scan(&domainID, &workspaceID, &name, &status, &verifyToken, &verifiedAt, &lastVerifiedAt,
		&suspendedAt, &catchAll, &report, &checkedAt, &createdAt, &updatedAt, &addressCount, &selector,
		&publicKey, &dkimStatus, &providerID, &providerKind, &providerName, &providerSettings,
		&providerWorkspace, &routeID, &routeKind, &routeSettings, &ownRoute, &rotating); err != nil {
		return Domain{}, err
	}
	var domain Domain
	if selector.Valid {
		domain.Dkim = &DkimPublic{Selector: selector.String, PublicKey: publicKey.String, Status: dkimStatus.String}
	}
	if providerID.Valid {
		var settings ProviderSettings
		if providerSettings.Valid {
			if json.Unmarshal([]byte(providerSettings.String), &settings) != nil {
				settings = ProviderSettings{}
			}
		}
		pid, err := parseID(providerID.String)
		if err != nil {
			return Domain{}, err
		}
		kind, ok := ParseProviderKind(providerKind.String)
		if !ok {
			return Domain{}, Invalid("kind")
		}
		domain.Provider = &DomainProvider{ID: pid, Kind: kind, Name: providerName.String,
			MxHosts: settings.MxHosts, Instance: !providerWorkspace.Valid}
	}
	if routeID.Valid {
		var spf *string
		if routeSettings.Valid {
			var settings map[string]any
			if json.Unmarshal([]byte(routeSettings.String), &settings) == nil {
				if value, ok := settings["spf"].(string); ok && strings.TrimSpace(value) != "" {
					spf = &value
				}
			}
		}
		rid, err := parseID(routeID.String)
		if err != nil {
			return Domain{}, err
		}
		kind, ok := ParseSendRouteKind(routeKind.String)
		if !ok {
			return Domain{}, Invalid("kind")
		}
		domain.SendRoute = &DomainSendRoute{ID: rid, Kind: kind, Spf: spf}
	}
	var err error
	if domain.ID, err = parseID(domainID); err != nil {
		return Domain{}, err
	}
	if domain.WorkspaceID, err = parseID(workspaceID); err != nil {
		return Domain{}, err
	}
	domain.Name = name
	if domain.Status, err = parseDomainStatus(status); err != nil {
		return Domain{}, err
	}
	domain.VerifyToken = verifyToken
	domain.VerifiedAt = millisPtr(verifiedAt)
	domain.LastVerifiedAt = millisPtr(lastVerifiedAt)
	domain.SuspendedAt = millisPtr(suspendedAt)
	if catchAll.Valid {
		mailbox, err := parseID(catchAll.String)
		if err != nil {
			return Domain{}, err
		}
		domain.CatchAllMailboxID = &mailbox
	}
	// A report this server cannot read is shown as not checked.
	if report.Valid {
		if parsed, err := ParseDnsReport(report.String); err == nil {
			domain.Report = &parsed
		}
	}
	domain.CheckedAt = millisPtr(checkedAt)
	domain.CreatedAt = timestamp.Millis(createdAt)
	domain.UpdatedAt = timestamp.Millis(updatedAt)
	domain.AddressCount = addressCount
	if ownRoute.Valid {
		own, err := parseID(ownRoute.String)
		if err != nil {
			return Domain{}, err
		}
		domain.OwnSendRouteID = &own
	}
	domain.DkimRotating = bool(rotating)
	return domain, nil
}

// ---------------------------------------------------------------- the DNS check

// DomainForCheck is the domain for the DNS check, whatever its workspace. nil when it is gone.
func (s *Store) DomainForCheck(ctx context.Context, domainID id.ID) (*Domain, error) {
	row := s.database.Pool().QueryRowContext(ctx,
		"SELECT "+domainColumns+" FROM "+domainFrom+" WHERE d.id = $1", domainID.String())
	domain, err := scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &domain, nil
}

// RecordDnsReport stores a check result and applies the state machine: pending + verify ok → verified; verified +
// verify missing or wrong → suspended; suspended + verify ok → verified. An unknown verify result changes neither
// the status nor checked_at. A disabled domain keeps its status. Returns the status after the check, nil for a
// domain that is gone.
func (s *Store) RecordDnsReport(ctx context.Context, domainID id.ID, report DnsReport,
	now timestamp.Millis) (*DomainStatus, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var (
		workspaceText, statusText                          string
		verifiedAt, lastVerifiedAt, suspendedAt, checkedAt sql.NullInt64
		previousReport                                     sql.NullString
	)
	err = tx.QueryRowContext(ctx,
		"SELECT workspace_id, status, verified_at, last_verified_at, suspended_at, checked_at, "+
			"dns_report FROM mail_domains WHERE id = $1", domainID.String()).
		Scan(&workspaceText, &statusText, &verifiedAt, &lastVerifiedAt, &suspendedAt, &checkedAt, &previousReport)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	workspaceID, err := parseID(workspaceText)
	if err != nil {
		return nil, err
	}
	status, err := parseDomainStatus(statusText)
	if err != nil {
		return nil, err
	}
	// A timed-out MX lookup says nothing: keep what the last check found, so a blip does not stop sending.
	if report.Mx == RecordUnknown && previousReport.Valid {
		if previous, err := ParseDnsReport(previousReport.String); err == nil {
			report.Mx = previous.Mx
		}
	}
	verifyOK := report.Verify == RecordOk
	verifyFailed := report.Verify.Status == RecordStatusMissing || report.Verify.Status == RecordStatusWrong
	next := status
	switch {
	case (status == DomainStatusPending || status == DomainStatusSuspended) && verifyOK:
		suspendedAt = sql.NullInt64{}
		next = DomainStatusVerified
	case status == DomainStatusVerified && verifyFailed:
		suspendedAt = sql.NullInt64{Int64: int64(now), Valid: true}
		next = DomainStatusSuspended
	}
	if verifyOK {
		lastVerifiedAt = sql.NullInt64{Int64: int64(now), Valid: true}
	}
	if report.Verify != RecordUnknown {
		checkedAt = sql.NullInt64{Int64: int64(now), Valid: true}
	}
	firstVerifiedAt := verifiedAt
	if !verifiedAt.Valid && next == DomainStatusVerified {
		firstVerifiedAt = sql.NullInt64{Int64: int64(now), Valid: true}
	}
	reportJSON, err := jsonx.Marshal(report)
	if err != nil {
		return nil, ErrCrypto
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE mail_domains SET status = $1, dns_report = $2, verified_at = $3, "+
			"last_verified_at = $4, suspended_at = $5, checked_at = $6, updated_at = $7 "+
			"WHERE id = $8",
		string(next), string(reportJSON), firstVerifiedAt, lastVerifiedAt, suspendedAt, checkedAt, now,
		domainID.String()); err != nil {
		return nil, err
	}
	if next != status {
		resource := domainID
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{Action: "mail.domain_updated",
			Outcome: audit.Success, ResourceType: "mail_domain", ResourceID: &resource, RequestID: dnsCheckRequest,
			Metadata: map[string]any{
				"from":               string(status),
				"status":             string(next),
				"first_verification": !verifiedAt.Valid && next == DomainStatusVerified,
			}, Now: now}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &next, nil
}

// DomainsDue is the domains the scheduled check should look at: pending domains younger than 72 hours every 10
// minutes, all other enabled domains once a day.
func (s *Store) DomainsDue(ctx context.Context, now timestamp.Millis) ([]id.ID, error) {
	at := int64(now)
	rows, err := s.database.Pool().QueryContext(ctx,
		"SELECT id FROM mail_domains WHERE status <> 'disabled' AND (checked_at IS NULL OR "+
			"checked_at <= CASE WHEN status = 'pending' AND created_at > $1 THEN CAST($2 AS BIGINT) ELSE CAST($3 AS BIGINT) END) "+
			"ORDER BY checked_at, id",
		at-PendingWindowMs, at-PendingCheckMs+scheduleSlackMs, at-DailyCheckMs+scheduleSlackMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []id.ID
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		parsed, err := parseID(text)
		if err != nil {
			return nil, err
		}
		ids = append(ids, parsed)
	}
	return ids, rows.Err()
}

// ActivateDkim makes the pending key selector active, after its record was seen. A rotated key replaces the
// active key, which becomes retiring. Returns whether a key was activated.
func (s *Store) ActivateDkim(ctx context.Context, domainID id.ID, selector string, now timestamp.Millis) (bool, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		"UPDATE mail_dkim_keys SET status = 'active', updated_at = $1 "+
			"WHERE domain_id = $2 AND selector = $3 AND status = 'pending'",
		now, domainID.String(), selector)
	if err != nil {
		return false, err
	}
	activated, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if activated == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE mail_dkim_keys SET status = 'retiring', updated_at = $1 "+
			"WHERE domain_id = $2 AND selector <> $3 AND status = 'active'",
		now, domainID.String(), selector); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// RetireDkimKeys retires the keys that were retiring for RetiringKeyMs and drops their private keys. Returns how
// many.
func (s *Store) RetireDkimKeys(ctx context.Context, domainID id.ID, now timestamp.Millis) (uint64, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		"UPDATE mail_dkim_keys SET status = 'retired', private_sealed = $1, updated_at = $2 "+
			"WHERE domain_id = $3 AND status = 'retiring' AND updated_at <= $4",
		[]byte{}, now, domainID.String(), int64(now)-RetiringKeyMs)
	if err != nil {
		return 0, err
	}
	retired, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return uint64(retired), tx.Commit()
}

// DkimKeyView is a DKIM key as the rotation returns it.
type DkimKeyView struct {
	Selector  string
	PublicKey string
	Status    string
	CreatedAt timestamp.Millis
}

// SendReadiness is whether mail can be sent from a domain: Reason "" is Ready, else NotReady(Reason). JSON
// {"status":"ready"} or {"status":"not_ready","reason":"…"}.
type SendReadiness struct {
	Reason NotReadyReason
}

// SendReady is the ready SendReadiness.
var SendReady = SendReadiness{}

func (r SendReadiness) IsReady() bool { return r.Reason == "" }

func (r SendReadiness) MarshalJSON() ([]byte, error) {
	if r.IsReady() {
		return []byte(`{"status":"ready"}`), nil
	}
	return json.Marshal(struct {
		Status string         `json:"status"`
		Reason NotReadyReason `json:"reason"`
	}{"not_ready", r.Reason})
}

// cleanDomain is a normalized name with at least two labels.
func cleanDomain(name string) (string, error) {
	normalized, err := mail.NormalizeDomain(strings.TrimSpace(name))
	if err != nil || !strings.Contains(normalized, ".") {
		return "", Invalid("name")
	}
	return normalized, nil
}

// parents is b.example.com, example.com and com for a.b.example.com.
func parents(name string) []string {
	var out []string
	for index := 0; index < len(name); index++ {
		if name[index] == '.' {
			out = append(out, name[index+1:])
		}
	}
	return out
}

// newToken is 32 random bytes, RFC 4648 base32 in lower case without padding (52 characters).
func newToken() string {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		panic("the OS random source failed: " + err.Error())
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(bytes))
}

// utcYear is the UTC year of at, for the DKIM selector.
func utcYear(at timestamp.Millis) int32 { return int32(time.UnixMilli(at.Int64()).UTC().Year()) }

// dkimAAD is dkim_aad: the associated data of a sealed DKIM private key.
func dkimAAD(domainID id.ID, selector string) string {
	return "dkim:" + domainID.String() + ":" + selector
}

// NewDnsCheckJob is dns_check_job (DnsCheckJob is the kind's name): the job that checks one domain now.
func NewDnsCheckJob(domainID, workspaceID id.ID, now timestamp.Millis) jobs.Job {
	payload, _ := json.Marshal(map[string]string{"domain_id": domainID.String()})
	return jobs.NewJob(DnsCheckKind(), payload, now).WithWorkspace(workspaceID.String())
}

// DnsCheckKind is mail.dns_check: one check at a time on the cluster (the scheduled run and Check now).
func DnsCheckKind() jobs.JobKind { return jobs.NewJobKind(DnsCheckJob).WithConcurrencyLimit(1) }

func domainsLoad(ctx context.Context, q db.Querier, workspaceID, domainID id.ID) (*Domain, error) {
	found, err := scanDomain(q.QueryRowContext(ctx, "SELECT "+domainColumns+" FROM "+domainFrom+
		" WHERE d.id = $1 AND d.workspace_id = $2", domainID, workspaceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &found, nil
}

// checkClaim refuses name when it, a parent or a subdomain belongs to a workspace other than workspaceID, or
// when workspaceID has it already. except leaves one row out (a move).
func checkClaim(ctx context.Context, tx *sql.Tx, workspaceID id.ID, name string, except *id.ID) error {
	candidates := append([]string{name}, parents(name)...)
	b := db.NewSqlBuilder("SELECT workspace_id, name FROM mail_domains WHERE (name LIKE ")
	// Normalized names hold only a-z 0-9 - ., so % and _ cannot occur in them.
	b.PushBind("%." + name)
	for _, candidate := range candidates {
		b.Push(" OR name = ")
		b.PushBind(candidate)
	}
	b.Push(")")
	if except != nil {
		b.Push(" AND id <> ")
		b.PushBind(except.String())
	}
	rows, err := tx.QueryContext(ctx, b.SQL(), b.Args()...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var owner, found string
		if err := rows.Scan(&owner, &found); err != nil {
			return err
		}
		if owner != workspaceID.String() {
			return Conflict("domain_claimed")
		}
		if found == name {
			return Conflict("domain_exists")
		}
	}
	return rows.Err()
}

// claimChecks: the caller manages mail, Mail is on for the instance and name is free to claim. Returns the
// normalized name.
func claimChecks(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, name string) (string, error) {
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return "", err
	}
	var enabled int64
	err := tx.QueryRowContext(ctx, "SELECT mail_enabled FROM instance_settings WHERE id = 1").Scan(&enabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if enabled != 1 {
		return "", Forbidden("mail_disabled")
	}
	clean, err := cleanDomain(name)
	if err != nil {
		return "", err
	}
	if err := checkClaim(ctx, tx, workspaceID, clean, nil); err != nil {
		return "", err
	}
	return clean, nil
}

func domainsRecordAudit(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actorID *id.ID, action string,
	domainID id.ID, requestID string, metadata any, now timestamp.Millis) error {
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: actorID, Action: action, Outcome: audit.Success,
		ResourceType: "mail_domain", ResourceID: &domainID, RequestID: requestID, Metadata: metadata, Now: now})
}

// sealDkim seals a new DKIM private key and returns it with the base64 public key.
func (s *Store) sealDkim(domainID id.ID, selector string, key mail.DkimKey) ([]byte, string, error) {
	sealed, err := secretbox.Seal(&s.appKey, []byte(dkimAAD(domainID, selector)), key.PrivatePkcs8Der)
	if err != nil {
		return nil, "", ErrCrypto
	}
	return sealed, base64.StdEncoding.EncodeToString(key.PublicDer), nil
}

// CreateDomain claims name for the workspace with a new token and a first DKIM key (pending).
func (s *Store) CreateDomain(ctx context.Context, workspaceID, actorID id.ID, name, requestID string) (*Domain, error) {
	// RSA key generation takes a while: it runs outside the writer transaction, and only for a claim that passes
	// the checks (they run again below).
	check, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	name, err = claimChecks(ctx, check, workspaceID, actorID, name)
	check.Rollback()
	if err != nil {
		return nil, err
	}
	key := mail.GenerateDkimKey()
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := claimChecks(ctx, tx, workspaceID, actorID, name); err != nil {
		return nil, err
	}
	domainID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'pending', $4, $5, $5)",
		domainID, workspaceID, name, newToken(), now); err != nil {
		return nil, err
	}
	selector := mail.NewSelector(utcYear(now), 0)
	sealed, publicKey, err := s.sealDkim(domainID, selector, key)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_dkim_keys (id, domain_id, selector, public_key, "+
		"private_sealed, status, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'pending', $6, $6)",
		id.New(), domainID, selector, publicKey, sealed, now); err != nil {
		return nil, err
	}
	if err := domainsRecordAudit(ctx, tx, workspaceID, &actorID, "mail.domain_created", domainID, requestID,
		map[string]any{"name": name}, now); err != nil {
		return nil, err
	}
	created, err := domainsLoad(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	return created, tx.Commit()
}

// ListDomains is the domains of the workspace by name. Owners and admins only.
func (s *Store) ListDomains(ctx context.Context, workspaceID, actorID id.ID) ([]Domain, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+domainColumns+" FROM "+domainFrom+
		" WHERE d.workspace_id = $1 ORDER BY d.name", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	domains := []Domain{}
	for rows.Next() {
		found, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		domains = append(domains, found)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return domains, tx.Commit()
}

func (s *Store) GetDomain(ctx context.Context, workspaceID, actorID, domainID id.ID) (*Domain, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	found, err := domainsLoad(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	return found, tx.Commit()
}

// DeleteDomain removes a domain without addresses (Conflict("domain_has_mailboxes") otherwise). Its DKIM keys go
// with it; mail it received stays in the workspace's mailboxes.
func (s *Store) DeleteDomain(ctx context.Context, workspaceID, actorID, domainID id.ID, requestID string) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	found, err := domainsLoad(ctx, tx, workspaceID, domainID)
	if err != nil {
		return err
	}
	if found.AddressCount > 0 {
		return Conflict("domain_has_mailboxes")
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_domains WHERE id = $1", domainID); err != nil {
		return err
	}
	if err := domainsRecordAudit(ctx, tx, workspaceID, &actorID, "mail.domain_deleted", domainID, requestID,
		map[string]any{"name": found.Name}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetCatchAll sets or clears the mailbox that receives mail for unknown addresses of the domain.
func (s *Store) SetCatchAll(ctx context.Context, workspaceID, actorID, domainID id.ID, mailboxID *id.ID,
	requestID string) (*Domain, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if _, err := domainsLoad(ctx, tx, workspaceID, domainID); err != nil {
		return nil, err
	}
	var metadataID *string
	if mailboxID != nil {
		var found string
		err := tx.QueryRowContext(ctx, "SELECT id FROM mailboxes WHERE id = $1 AND workspace_id = $2",
			*mailboxID, workspaceID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, Invalid("mailbox_id")
		}
		if err != nil {
			return nil, err
		}
		text := mailboxID.String()
		metadataID = &text
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_domains SET catch_all_mailbox_id = $1, updated_at = $2 WHERE id = $3",
		mailboxID, now, domainID); err != nil {
		return nil, err
	}
	if err := domainsRecordAudit(ctx, tx, workspaceID, &actorID, "mail.domain_updated", domainID, requestID,
		map[string]any{"catch_all_mailbox_id": metadataID}, now); err != nil {
		return nil, err
	}
	updated, err := domainsLoad(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	return updated, tx.Commit()
}

// SetDomainEnabled disables a domain (mail is refused), or enables it again. Enabling restores the status the
// dates say: suspended while suspended_at is set, else verified once verified, else pending.
func (s *Store) SetDomainEnabled(ctx context.Context, workspaceID, actorID, domainID id.ID, enabled bool,
	requestID string) (*Domain, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	found, err := domainsLoad(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	var status DomainStatus
	switch {
	case !enabled:
		status = DomainStatusDisabled
	case found.Status != DomainStatusDisabled:
		status = found.Status
	case found.SuspendedAt != nil:
		status = DomainStatusSuspended
	case found.VerifiedAt != nil:
		status = DomainStatusVerified
	default:
		status = DomainStatusPending
	}
	if status != found.Status {
		if _, err := tx.ExecContext(ctx, "UPDATE mail_domains SET status = $1, updated_at = $2 WHERE id = $3",
			string(status), now, domainID); err != nil {
			return nil, err
		}
		if err := domainsRecordAudit(ctx, tx, workspaceID, &actorID, "mail.domain_updated", domainID, requestID,
			map[string]any{"from": string(found.Status), "status": string(status)}, now); err != nil {
			return nil, err
		}
	}
	updated, err := domainsLoad(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	return updated, tx.Commit()
}

// RequestDnsCheck queues a DNS check of the domain (Check now). Returns false when one is waiting already, so
// repeated clicks do not pile up jobs.
func (s *Store) RequestDnsCheck(ctx context.Context, workspaceID, actorID, domainID id.ID) (bool, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return false, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return false, err
	}
	if _, err := domainsLoad(ctx, tx, workspaceID, domainID); err != nil {
		return false, err
	}
	job := NewDnsCheckJob(domainID, workspaceID, now)
	var waiting int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE kind = $1 AND payload_json = $2 "+
		"AND state IN ('queued', 'running')", DnsCheckJob, string(job.Payload)).Scan(&waiting); err != nil {
		return false, err
	}
	if waiting > 0 {
		// Return without commit: the transaction rolls back.
		return false, nil
	}
	if _, err := jobs.EnqueueIn(ctx, tx, job); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// DomainForCheck is the domain for the DNS check, whatever its workspace; nil when it is gone.
// RecordDnsReport stores a check result and applies the state machine: pending + verify ok → verified; verified +
// verify missing or wrong → suspended; suspended + verify ok → verified. An unknown verify result (a timeout)
// changes neither the status nor checked_at, so the next run tries again. A disabled domain keeps its status.
// Returns the status after the check, nil for a domain that is gone.
// DomainsDue is the domains the scheduled check should look at: pending domains younger than 72 hours every 10
// minutes, all other enabled domains once a day.
// ActiveSigningKey is the key that signs the domain's outgoing mail: the active one, unsealed. nil while no key
// is active (the first key waits for its DNS record).
func (s *Store) ActiveSigningKey(ctx context.Context, domainID id.ID) (*mail.SigningKey, error) {
	var name, selector string
	var sealed []byte
	err := s.database.Pool().QueryRowContext(ctx, "SELECT d.name, k.selector, k.private_sealed FROM mail_dkim_keys k "+
		"JOIN mail_domains d ON d.id = k.domain_id WHERE k.domain_id = $1 AND k.status = 'active' "+
		"ORDER BY k.created_at DESC, k.id DESC LIMIT 1", domainID).Scan(&name, &selector, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	der, err := secretbox.Open(&s.appKey, []byte(dkimAAD(domainID, selector)), sealed)
	if err != nil {
		return nil, ErrCrypto
	}
	return &mail.SigningKey{Domain: name, Selector: selector, Pkcs8Der: der}, nil
}

// RotateDkim makes a new DKIM key (pending) next to the active one. The setup page then asks for its record; the
// DNS check switches to it once it is published. One rotation at a time: Conflict("rotation_pending") while a key
// waits for its record.
func (s *Store) RotateDkim(ctx context.Context, workspaceID, actorID, domainID id.ID, requestID string,
	now timestamp.Millis) (*DkimKeyView, error) {
	// RSA key generation takes a while: outside the writer transaction.
	check, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	_, err = manager(ctx, check, workspaceID, actorID)
	if err == nil {
		_, err = domainsLoad(ctx, check, workspaceID, domainID)
	}
	check.Rollback()
	if err != nil {
		return nil, err
	}
	key := mail.GenerateDkimKey()

	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	found, err := domainsLoad(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	var pending int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_dkim_keys WHERE domain_id = $1 AND status = 'pending'",
		domainID).Scan(&pending); err != nil {
		return nil, err
	}
	if pending > 0 {
		return nil, Conflict("rotation_pending")
	}
	// The selector counts the year's keys, so a name is never used twice (o2026b, …).
	year := utcYear(now)
	var made int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_dkim_keys WHERE domain_id = $1 AND selector LIKE $2",
		domainID, fmt.Sprintf("o%d%%", year)).Scan(&made); err != nil {
		return nil, err
	}
	index := uint32(min(made, int64(^uint32(0))))
	var selector string
	for {
		selector = mail.NewSelector(year, index)
		var taken int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_dkim_keys WHERE domain_id = $1 AND selector = $2",
			domainID, selector).Scan(&taken); err != nil {
			return nil, err
		}
		if taken == 0 {
			break
		}
		if index < ^uint32(0) {
			index++
		}
	}
	sealed, publicKey, err := s.sealDkim(domainID, selector, key)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_dkim_keys (id, domain_id, selector, public_key, "+
		"private_sealed, status, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'pending', $6, $6)",
		id.New(), domainID, selector, publicKey, sealed, now); err != nil {
		return nil, err
	}
	if err := domainsRecordAudit(ctx, tx, workspaceID, &actorID, "mail.dkim_rotated", domainID, requestID,
		map[string]any{"name": found.Name, "selector": selector}, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &DkimKeyView{Selector: selector, PublicKey: publicKey, Status: "pending", CreatedAt: now}, nil
}

// ActivateDkim makes the pending key selector active, after its record was seen. The first key becomes active;
// a rotated one replaces the active key, which keeps its record for RetiringKeyMs (retiring). Returns whether a
// key was activated.
// RetireDkimKeys retires the keys that were retiring for RetiringKeyMs and drops their private keys. Returns how
// many.
// SendReadiness is whether mail can be sent from the domain, and if not, the first reason. Inbound is live when
// the MX record of the last DNS check is right. Pass the sending mailboxID to also refuse a suspended mailbox.
func (s *Store) SendReadiness(ctx context.Context, domainID id.ID, mailboxID *id.ID) (SendReadiness, error) {
	domain, err := s.DomainForCheck(ctx, domainID)
	if err != nil {
		return SendReady, err
	}
	if domain == nil {
		return SendReady, ErrNotFound
	}
	if domain.Status != DomainStatusVerified {
		return SendReadiness{Reason: NotReadyDomainUnverified}, nil
	}
	if domain.Report == nil || domain.Report.Mx != RecordOk {
		return SendReadiness{Reason: NotReadyInboundNotLive}, nil
	}
	var active int64
	if err := s.database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_dkim_keys WHERE domain_id = $1 "+
		"AND status = 'active'", domainID).Scan(&active); err != nil {
		return SendReady, err
	}
	if active == 0 {
		return SendReadiness{Reason: NotReadyDkimInactive}, nil
	}
	if domain.SendRoute == nil {
		return SendReadiness{Reason: NotReadyNoRoute}, nil
	}
	if mailboxID != nil {
		var status string
		err := s.database.Pool().QueryRowContext(ctx, "SELECT status FROM mailboxes WHERE id = $1", *mailboxID).
			Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return SendReady, ErrNotFound
		}
		if err != nil {
			return SendReady, err
		}
		if status != "active" {
			return SendReadiness{Reason: NotReadyMailboxSuspended}, nil
		}
	}
	return SendReady, nil
}

// MoveDomain moves a domain to another workspace (instance admins). Only a domain without addresses moves; its
// catch-all is cleared, as that mailbox stays behind, and so are a send route and a provider of the old workspace.
func (s *Store) MoveDomain(ctx context.Context, name string, targetWorkspaceID, actorID id.ID,
	requestID string) (*Domain, error) {
	name, err := cleanDomain(name)
	if err != nil {
		return nil, ErrNotFound
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var domainText, sourceText string
	err = tx.QueryRowContext(ctx, "SELECT id, workspace_id FROM mail_domains WHERE name = $1", name).
		Scan(&domainText, &sourceText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	domainID, err := parseID(domainText)
	if err != nil {
		return nil, err
	}
	sourceWorkspaceID, err := parseID(sourceText)
	if err != nil {
		return nil, err
	}
	var target string
	err = tx.QueryRowContext(ctx, "SELECT id FROM workspaces WHERE id = $1 AND deleted_at IS NULL",
		targetWorkspaceID).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Invalid("workspace_id")
	}
	if err != nil {
		return nil, err
	}
	found, err := domainsLoad(ctx, tx, sourceWorkspaceID, domainID)
	if err != nil {
		return nil, err
	}
	if sourceWorkspaceID == targetWorkspaceID {
		return found, tx.Commit()
	}
	if found.AddressCount > 0 {
		return nil, Conflict("domain_has_mailboxes")
	}
	if err := checkClaim(ctx, tx, targetWorkspaceID, name, &domainID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_domains SET workspace_id = $1, catch_all_mailbox_id = NULL, "+
		"send_route_id = CASE WHEN send_route_id IN "+
		"(SELECT id FROM mail_send_routes WHERE workspace_id IS NOT NULL) "+
		"THEN NULL ELSE send_route_id END, "+
		"provider_id = CASE WHEN provider_id IN "+
		"(SELECT id FROM mail_providers WHERE workspace_id IS NOT NULL) "+
		"THEN NULL ELSE provider_id END, "+
		"updated_at = $2 WHERE id = $3", targetWorkspaceID, now, domainID); err != nil {
		return nil, err
	}
	metadata := map[string]any{"name": name, "from_workspace_id": sourceWorkspaceID.String(),
		"to_workspace_id": targetWorkspaceID.String()}
	for _, workspaceID := range []id.ID{sourceWorkspaceID, targetWorkspaceID} {
		if err := domainsRecordAudit(ctx, tx, workspaceID, &actorID, "mail.domain_updated", domainID, requestID,
			metadata, now); err != nil {
			return nil, err
		}
	}
	moved, err := domainsLoad(ctx, tx, targetWorkspaceID, domainID)
	if err != nil {
		return nil, err
	}
	return moved, tx.Commit()
}
