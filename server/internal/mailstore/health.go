package mailstore

// Test addresses of the Admin health card (spec §8.1), check-<random>@<verified domain>, valid for one
// hour. The intake records what a test message showed (peer, TLS, SPF/DKIM/DMARC) and delivers it to no mailbox.
// Instance admins only; the route checks it.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// HealthTestTTLMs is how long a test address takes mail (spec: 1 hour).
const HealthTestTTLMs int64 = 60 * 60 * 1000

// Old test addresses are deleted when a new one is made this long after they expired.
const healthTestKeptMs int64 = 24 * 60 * 60 * 1000

type HealthTestStatus string

const (
	HealthTestStatusWaiting  HealthTestStatus = "waiting"
	HealthTestStatusReceived HealthTestStatus = "received"
	HealthTestStatusExpired  HealthTestStatus = "expired"
)

// HealthTestResult is what the test message showed: the JSON the intake writes.
type HealthTestResult struct {
	PeerIP   string           `json:"peer_ip"`
	Helo     string           `json:"helo"`
	MailFrom *string          `json:"mail_from"`
	Size     uint64           `json:"size"`
	TLS      *smtp.TlsInfo    `json:"tls"`
	Auth     mail.AuthOutcome `json:"auth"`
}

type HealthTest struct {
	ID       id.ID
	DomainID id.ID
	// Address is check-…@domain.
	Address    string
	ExpiresAt  timestamp.Millis
	ReceivedAt *timestamp.Millis
	Status     HealthTestStatus
	// Result is nil until a message arrived (or when the stored result does not decode).
	Result *HealthTestResult
}

// TestDomain is a verified domain a test address can use.
type TestDomain struct {
	ID          id.ID
	Name        string
	WorkspaceID id.ID
}

// testLocalPart is check- and 8 random base32 characters (lower case).
func testLocalPart() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		panic(err)
	}
	local := []byte("check-")
	for _, b := range random {
		local = append(local, alphabet[b&31])
	}
	return string(local)
}

// HasDirectRoute is whether a send route of any scope sends directly from this installation.
func (s *Store) HasDirectRoute(ctx context.Context) (bool, error) {
	var found db.Flag
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM mail_send_routes WHERE kind = 'direct')").Scan(&found)
	return bool(found), err
}

// TestDomains is the verified domains of all workspaces, by name.
func (s *Store) TestDomains(ctx context.Context) ([]TestDomain, error) {
	rows, err := s.database.Pool().QueryContext(ctx, "SELECT id, name, workspace_id FROM mail_domains "+
		"WHERE status = 'verified' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	domains := []TestDomain{}
	for rows.Next() {
		var domain TestDomain
		var idRaw, workspaceRaw string
		if err := rows.Scan(&idRaw, &domain.Name, &workspaceRaw); err != nil {
			return nil, err
		}
		if domain.ID, err = parseID(idRaw); err != nil {
			return nil, err
		}
		if domain.WorkspaceID, err = parseID(workspaceRaw); err != nil {
			return nil, err
		}
		domains = append(domains, domain)
	}
	return domains, rows.Err()
}

// CreateHealthTest is a new test address on verified domain domainID (any workspace's), valid for
// HealthTestTTLMs. Conflict("domain_not_verified") for a pending, suspended or disabled domain.
func (s *Store) CreateHealthTest(ctx context.Context, domainID id.ID) (HealthTest, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return HealthTest{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return HealthTest{}, err
	}
	defer tx.Rollback()
	var status string
	err = tx.QueryRowContext(ctx, "SELECT status FROM mail_domains WHERE id = $1", domainID.String()).Scan(&status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return HealthTest{}, ErrNotFound
	case err != nil:
		return HealthTest{}, err
	case status != "verified":
		return HealthTest{}, Conflict("domain_not_verified")
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_health_tests WHERE expires_at <= $1",
		now.Int64()-healthTestKeptMs); err != nil {
		return HealthTest{}, err
	}
	testID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_health_tests (id, domain_id, address_local, expires_at, "+
		"created_at) VALUES ($1, $2, $3, $4, $5)", testID.String(), domainID.String(), testLocalPart(),
		now.Int64()+HealthTestTTLMs, now.Int64()); err != nil {
		return HealthTest{}, err
	}
	if err := tx.Commit(); err != nil {
		return HealthTest{}, err
	}
	return s.HealthTest(ctx, testID)
}

// HealthTest is one test address with what its message showed.
func (s *Store) HealthTest(ctx context.Context, testID id.ID) (HealthTest, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return HealthTest{}, err
	}
	var idRaw, domainRaw, local, domain string
	var expiresAt int64
	var receivedAt sql.NullInt64
	var result sql.NullString
	err = s.database.Pool().QueryRowContext(ctx, "SELECT t.id, t.domain_id, t.address_local, d.name, t.expires_at, "+
		"t.received_at, t.result FROM mail_health_tests t JOIN mail_domains d ON d.id = t.domain_id "+
		"WHERE t.id = $1", testID.String()).
		Scan(&idRaw, &domainRaw, &local, &domain, &expiresAt, &receivedAt, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return HealthTest{}, ErrNotFound
	}
	if err != nil {
		return HealthTest{}, err
	}
	test := HealthTest{Address: local + "@" + domain, ExpiresAt: timestamp.Millis(expiresAt),
		ReceivedAt: millisPtr(receivedAt)}
	if result.Valid {
		var parsed HealthTestResult
		if json.Unmarshal([]byte(result.String), &parsed) == nil {
			test.Result = &parsed
		}
	}
	switch {
	case test.ReceivedAt != nil:
		test.Status = HealthTestStatusReceived
	case test.ExpiresAt <= now:
		test.Status = HealthTestStatusExpired
	default:
		test.Status = HealthTestStatusWaiting
	}
	if test.ID, err = parseID(idRaw); err != nil {
		return HealthTest{}, err
	}
	if test.DomainID, err = parseID(domainRaw); err != nil {
		return HealthTest{}, err
	}
	return test, nil
}
