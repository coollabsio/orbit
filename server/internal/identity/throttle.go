package identity

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// throttleWindow: failures older than this no longer count.
const (
	throttleWindow  = 15 * 60 * 1000
	ipFailureLimit  = 50
	emailFailureCap = 5
)

type emailFailures struct {
	count        uint32
	lastFailure  int64
	blockedUntil int64
}

type pendingAttempt struct {
	email      string
	ip         netip.Addr
	reservedAt int64
}

// loginThrottler is orbit_platform::LoginThrottler: this server's view of failures and attempts in flight.
type loginThrottler struct {
	emails  map[string]emailFailures
	ips     map[netip.Addr][]int64
	pending map[uint64]pendingAttempt
	next    uint64
}

func newLoginThrottler() *loginThrottler {
	return &loginThrottler{emails: map[string]emailFailures{}, ips: map[netip.Addr][]int64{},
		pending: map[uint64]pendingAttempt{}}
}

// retryAfter returns 0 when allowed.
func (t *loginThrottler) check(email string, ip netip.Addr, now int64) time.Duration {
	t.expireOld(now)
	if f, ok := t.emails[NormalizeEmail(email)]; ok && now < f.blockedUntil {
		return retryAfter(now, f.blockedUntil)
	}
	if f := t.ips[ip]; len(f) >= ipFailureLimit {
		return retryAfter(now, f[0]+throttleWindow)
	}
	return 0
}

func retryAfter(now, until int64) time.Duration {
	return time.Duration(max(until-now, 1)) * time.Millisecond
}

func (t *loginThrottler) reserve(email string, ip netip.Addr, now int64) (uint64, time.Duration) {
	if delay := t.check(email, ip, now); delay != 0 {
		return 0, delay
	}
	email = NormalizeEmail(email)
	emailInFlight, ipInFlight := 0, 0
	for _, a := range t.pending {
		if a.email == email {
			emailInFlight++
		}
		if a.ip == ip {
			ipInFlight++
		}
	}
	failures := int(t.emails[email].count)
	capacity := 1
	if failures < emailFailureCap {
		capacity = emailFailureCap - failures
	}
	if emailInFlight >= capacity {
		return 0, time.Second
	}
	if len(t.ips[ip])+ipInFlight >= ipFailureLimit {
		return 0, time.Second
	}
	reservation := t.next
	t.next++
	t.pending[reservation] = pendingAttempt{email: email, ip: ip, reservedAt: now}
	return reservation, 0
}

func (t *loginThrottler) load(email string, failures *emailFailures, ip netip.Addr, ipFailures []int64) {
	email = NormalizeEmail(email)
	if failures != nil {
		t.emails[email] = *failures
	} else {
		delete(t.emails, email)
	}
	if len(ipFailures) == 0 {
		delete(t.ips, ip)
	} else {
		t.ips[ip] = ipFailures
	}
}

func (t *loginThrottler) recordFailure(email string, ip netip.Addr, now int64) {
	t.expireOld(now)
	t.ips[ip] = append(t.ips[ip], now)
	key := NormalizeEmail(email)
	f, ok := t.emails[key]
	if !ok {
		f = emailFailures{lastFailure: now, blockedUntil: now}
	}
	f.count++
	f.lastFailure = now
	if f.count >= 5 {
		exponent := min(f.count-5, 31)
		seconds := min(uint64(5)<<exponent, 15*60)
		f.blockedUntil = now + int64(seconds*1000)
	}
	t.emails[key] = f
}

func (t *loginThrottler) expireOld(now int64) {
	cutoff := now - throttleWindow
	for k, f := range t.emails {
		if !(f.lastFailure > cutoff || f.blockedUntil >= now) {
			delete(t.emails, k)
		}
	}
	for ip, list := range t.ips {
		i := 0
		for i < len(list) && list[i] <= cutoff {
			i++
		}
		if i == len(list) {
			delete(t.ips, ip)
		} else {
			t.ips[ip] = list[i:]
		}
	}
	for k, a := range t.pending {
		if a.reservedAt <= cutoff {
			delete(t.pending, k)
		}
	}
}

// Throttler is SharedThrottler: failures per email and per IP address are kept in auth_throttle_emails and
// auth_throttle_ips, so the limits hold on every server.
type Throttler struct {
	scope string
	db    *db.Database
	mu    sync.Mutex
	local *loginThrottler
}

func NewThrottler(scope string, database *db.Database) *Throttler {
	return &Throttler{scope: scope, db: database, local: newLoginThrottler()}
}

// Reservation is an attempt in flight; finish it with Failure or Success.
type Reservation uint64

// Reserve admits an attempt, or returns how long to wait.
func (t *Throttler) Reserve(ctx context.Context, email string, ip netip.Addr, now timestamp.Millis) (Reservation, time.Duration) {
	failures, ipFailures, err := t.stored(ctx, email, ip, now.Int64())
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		slog.Warn("stored sign-in failures", "error", err)
	} else {
		t.local.load(email, failures, ip, ipFailures)
	}
	r, delay := t.local.reserve(email, ip, now.Int64())
	return Reservation(r), delay
}

func (t *Throttler) Failure(ctx context.Context, r Reservation, now timestamp.Millis) {
	t.mu.Lock()
	attempt, ok := t.local.pending[uint64(r)]
	if ok {
		delete(t.local.pending, uint64(r))
		t.local.recordFailure(attempt.email, attempt.ip, now.Int64())
	}
	t.mu.Unlock()
	if ok {
		if err := t.recordFailure(ctx, attempt.email, attempt.ip, now.Int64()); err != nil {
			slog.Warn("recording a sign-in failure", "error", err)
		}
	}
}

func (t *Throttler) Success(ctx context.Context, r Reservation) {
	t.mu.Lock()
	attempt, ok := t.local.pending[uint64(r)]
	if ok {
		delete(t.local.pending, uint64(r))
		delete(t.local.emails, attempt.email)
	}
	t.mu.Unlock()
	if ok {
		if _, err := t.db.Pool().ExecContext(ctx, "DELETE FROM auth_throttle_emails WHERE scope = $1 AND email = $2",
			t.scope, attempt.email); err != nil {
			slog.Warn("clearing sign-in failures", "error", err)
		}
	}
}

const storedEmailFailures = "SELECT failures, last_failure_at, blocked_until FROM auth_throttle_emails " +
	"WHERE scope = $1 AND email = $2 AND (last_failure_at > $3 OR blocked_until >= $4)"

func scanFailures(row *sql.Row) (*emailFailures, error) {
	var f emailFailures
	var count int64
	err := row.Scan(&count, &f.lastFailure, &f.blockedUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.count = uint32(min(max(count, 0), 1<<32-1))
	return &f, nil
}

func (t *Throttler) stored(ctx context.Context, email string, ip netip.Addr, now int64) (*emailFailures, []int64, error) {
	cutoff := now - throttleWindow
	failures, err := scanFailures(t.db.Pool().QueryRowContext(ctx, storedEmailFailures, t.scope, NormalizeEmail(email),
		cutoff, now))
	if err != nil {
		return nil, nil, err
	}
	rows, err := t.db.Pool().QueryContext(ctx, "SELECT failed_at FROM auth_throttle_ips WHERE scope = $1 AND ip = $2 "+
		"AND failed_at > $3 ORDER BY failed_at", t.scope, ip.String(), cutoff)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ipFailures []int64
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return nil, nil, err
		}
		ipFailures = append(ipFailures, at)
	}
	return failures, ipFailures, rows.Err()
}

// recordFailure adds a failure on top of what every server recorded, in one serialized transaction.
func (t *Throttler) recordFailure(ctx context.Context, email string, ip netip.Addr, now int64) error {
	tx, err := t.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cutoff := now - throttleWindow
	stored, err := scanFailures(tx.QueryRowContext(ctx, storedEmailFailures, t.scope, email, cutoff, now))
	if err != nil {
		return err
	}
	counted := newLoginThrottler()
	counted.load(email, stored, ip, nil)
	counted.recordFailure(email, ip, now)
	f, ok := counted.emails[NormalizeEmail(email)]
	if !ok {
		return tx.Commit()
	}
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO auth_throttle_emails (scope, email, failures, last_failure_at, blocked_until) " +
			"VALUES ($1, $2, $3, $4, $5) ON CONFLICT (scope, email) DO UPDATE SET " +
			"failures = excluded.failures, last_failure_at = excluded.last_failure_at, " +
			"blocked_until = excluded.blocked_until", []any{t.scope, email, int64(f.count), f.lastFailure, f.blockedUntil}},
		{"INSERT INTO auth_throttle_ips (scope, ip, failed_at) VALUES ($1, $2, $3)", []any{t.scope, ip.String(), now}},
		{"DELETE FROM auth_throttle_ips WHERE scope = $1 AND failed_at <= $2", []any{t.scope, cutoff}},
		{"DELETE FROM auth_throttle_emails WHERE last_failure_at <= $1 AND blocked_until < $2", []any{cutoff, now}},
	} {
		if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
