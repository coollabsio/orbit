package jobs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const deadRetentionMillis = 30 * 24 * 60 * 60 * 1_000

// InvalidDataError is a job row the store cannot read (id, payload, state, priority, counts). The worker fails
// or buries such a job instead of stopping.
type InvalidDataError struct{ Err error }

func (e *InvalidDataError) Error() string { return e.Err.Error() }
func (e *InvalidDataError) Unwrap() error { return e.Err }

func invalidData(message string) error {
	return &InvalidDataError{Err: errors.New("invalid durable job data: " + message)}
}

type NotDeadError struct{ ID id.ID }

func (e *NotDeadError) Error() string {
	return fmt.Sprintf("job %s is not dead and cannot be retried", e.ID)
}

type NotFoundError struct{ ID id.ID }

func (e *NotFoundError) Error() string { return fmt.Sprintf("job %s does not exist", e.ID) }

type ClaimSelection int

const (
	ClaimAny ClaimSelection = iota
	ClaimCritical
	ClaimNonCritical
)

// Claim is a running attempt of a job, held by one worker until its lease expires.
type Claim struct {
	JobID          id.ID
	Attempt        uint32
	ClaimToken     string
	LeaseExpiresAt timestamp.Millis
	leaseDuration  time.Duration
}

// JobStore reads and writes the jobs, job_attempts and job_limits tables. Each store is one lease owner.
type JobStore struct {
	database   *db.Database
	leaseOwner string
	kinds      *JobKindRegistry
}

func NewJobStore(database *db.Database) *JobStore {
	return NewJobStoreWithRegistry(database, NewJobKindRegistry())
}

func NewJobStoreWithRegistry(database *db.Database, kinds *JobKindRegistry) *JobStore {
	return &JobStore{database: database, leaseOwner: id.New().String(), kinds: kinds}
}

func (s *JobStore) RegisterKind(kind JobKind) error { return s.kinds.Register(kind) }

func (s *JobStore) resolveKind(name string) JobKind { return s.kinds.Resolve(name) }

func (s *JobStore) Database() *db.Database { return s.database }

// Enqueue registers the job's kind and queues the job. A job whose id exists is left alone.
func (s *JobStore) Enqueue(ctx context.Context, job Job) (id.ID, error) {
	if err := s.RegisterKind(job.Kind); err != nil {
		return id.ID{}, err
	}
	tx, err := s.database.JobsTransaction(ctx)
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	if err := insertJob(ctx, tx, job); err != nil {
		return id.ID{}, err
	}
	return job.ID, tx.Commit()
}

// EnqueueIn queues job inside tx, so it exists only if tx commits. The worker that runs the job registers its
// kind.
func EnqueueIn(ctx context.Context, tx *sql.Tx, job Job) (id.ID, error) {
	if err := insertJob(ctx, tx, job); err != nil {
		return id.ID{}, err
	}
	return job.ID, nil
}

const jobColumns = "id, workspace_id, schedule_id, scheduled_for, manual_retry_of, kind, payload_json, state, " +
	"priority, attempt_count, max_attempts, available_at, created_at, updated_at"

// Get is the job with id, or nil. A row it cannot read gives an *InvalidDataError.
func (s *JobStore) Get(ctx context.Context, jobID id.ID) (*Job, error) {
	row := s.database.Pool().QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id = $1", jobID.String())
	job, err := decodeJob(row, s.kinds)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &job, nil
}

// Claim takes the first claimable job in claim order (priority, available_at, created_at, id) that the kind
// limits let run: a queued job that is due, or a running job whose lease expired. Nil when there is none.
func (s *JobStore) Claim(ctx context.Context, now timestamp.Millis, selection ClaimSelection) (*Claim, error) {
	tx, err := s.database.JobsTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Read on every claim, so a change in Admin reaches every server without a restart.
	overrides, err := LoadLimitOverrides(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Claims are serialized (the job queue's write lock), so the counts include the jobs of every server of the
	// database, and no other claim can raise them until this one ends.
	running, err := loadRunningCounts(ctx, tx, now)
	if err != nil {
		return nil, err
	}
	waits := map[string]bool{}
	blocked := newBlocked()
	var after *candidateCursor

	for {
		candidates, err := loadCandidates(ctx, tx, now, selection, after, blocked)
		if err != nil {
			return nil, err
		}
		if len(candidates) == 0 {
			break
		}
		last := candidates[len(candidates)-1]
		after = &last.cursor
		lastPage := len(candidates) < claimPageSize

		for _, row := range candidates {
			if blocked.contains(row.kind, row.workspaceID) {
				continue
			}
			policy := s.kinds.Resolve(row.kind)
			limits, ok := overrides[row.kind]
			if !ok {
				limits = policy.DefaultLimits()
			}
			kindRunning := running[row.kind]
			if limits.Concurrency != nil && kindRunning.total() >= int64(*limits.Concurrency) {
				blocked.kinds[row.kind] = true
				continue
			}
			if limits.WorkspaceConcurrency != nil && row.workspaceID != nil &&
				kindRunning.workspace(*row.workspaceID) >= int64(*limits.WorkspaceConcurrency) {
				anotherWaits, known := waits[row.kind]
				if !known {
					anotherWaits, err = anotherWorkspaceWaits(ctx, tx, row.kind, kindRunning,
						*limits.WorkspaceConcurrency, now)
					if err != nil {
						return nil, err
					}
					waits[row.kind] = anotherWaits
				}
				if anotherWaits {
					blocked.workspaces[kindWorkspace{row.kind, *row.workspaceID}] = true
					continue
				}
			}
			claim, err := s.claimRow(ctx, tx, row, now, policy.lease)
			if err != nil {
				return nil, err
			}
			if claim != nil {
				return claim, tx.Commit()
			}
		}
		if lastPage {
			break
		}
	}
	return nil, tx.Commit()
}

// DatabaseNow is the clock of the database, which every server of the database shares.
func (s *JobStore) DatabaseNow(ctx context.Context) (timestamp.Millis, error) {
	query := "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	if s.database.Backend() == db.Sqlite {
		query = "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 " +
			"+ CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	}
	var millis int64
	if err := s.database.Pool().QueryRowContext(ctx, query).Scan(&millis); err != nil {
		return 0, err
	}
	return timestamp.Millis(millis), nil
}

func (s *JobStore) ClaimAtDatabaseTime(ctx context.Context, selection ClaimSelection) (*Claim, error) {
	now, err := s.DatabaseNow(ctx)
	if err != nil {
		return nil, err
	}
	return s.Claim(ctx, now, selection)
}

func (s *JobStore) claimRow(ctx context.Context, tx *sql.Tx, row candidate, now timestamp.Millis,
	lease time.Duration) (*Claim, error) {
	jobID, err := id.Parse(row.id)
	if err != nil {
		return nil, buryInvalidJob(ctx, tx, row.id, err.Error(), now)
	}
	if row.state == string(StateRunning) {
		if _, err := tx.ExecContext(ctx, "UPDATE job_attempts SET finished_at = $1, outcome = 'lease_expired', "+
			"error = 'job lease expired' WHERE job_id = $2 AND attempt = $3 AND finished_at IS NULL",
			int64(now), row.id, row.attemptCount); err != nil {
			return nil, err
		}
		if row.attemptCount >= row.maxAttempts {
			_, err := tx.ExecContext(ctx, "UPDATE jobs SET state = 'dead', lease_owner = NULL, claim_token = NULL, "+
				"lease_expires_at = NULL, last_error = 'job lease expired', dead_at = $1, updated_at = $2 "+
				"WHERE id = $3 AND state = 'running' AND claim_token = $4",
				int64(now), int64(now), row.id, stringValue(row.claimToken))
			return nil, err
		}
	}

	attempt := row.attemptCount + 1
	claimToken := id.New().String()
	leaseExpiresAt := addDuration(now, lease)
	var result sql.Result
	if row.state == string(StateRunning) {
		result, err = tx.ExecContext(ctx, "UPDATE jobs SET state = 'running', attempt_count = $1, lease_owner = $2, "+
			"claim_token = $3, lease_expires_at = $4, updated_at = $5 "+
			"WHERE id = $6 AND state = 'running' AND claim_token = $7 AND lease_expires_at <= $8",
			attempt, s.leaseOwner, claimToken, int64(leaseExpiresAt), int64(now), row.id, stringValue(row.claimToken), int64(now))
	} else {
		result, err = tx.ExecContext(ctx, "UPDATE jobs SET state = 'running', attempt_count = $1, lease_owner = $2, "+
			"claim_token = $3, lease_expires_at = $4, updated_at = $5 "+
			"WHERE id = $6 AND state = 'queued' AND available_at <= $7",
			attempt, s.leaseOwner, claimToken, int64(leaseExpiresAt), int64(now), row.id, int64(now))
	}
	if err != nil {
		return nil, err
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO job_attempts (job_id, attempt, started_at) VALUES ($1, $2, $3)",
		row.id, attempt, int64(now)); err != nil {
		return nil, err
	}
	if attempt > math.MaxUint32 {
		return nil, invalidData("attempt count overflow")
	}
	return &Claim{JobID: jobID, Attempt: uint32(attempt), ClaimToken: claimToken, LeaseExpiresAt: leaseExpiresAt,
		leaseDuration: lease}, nil
}

// Heartbeat extends the claim's lease; false when the claim is stale (the job was claimed again or finished).
func (s *JobStore) Heartbeat(ctx context.Context, claim *Claim, now timestamp.Millis) (bool, error) {
	return s.heartbeatWithLease(ctx, claim, now, claim.leaseDuration)
}

func (s *JobStore) heartbeatWithLease(ctx context.Context, claim *Claim, now timestamp.Millis,
	lease time.Duration) (bool, error) {
	return s.writeClaim(ctx, func(tx *sql.Tx) (sql.Result, error) {
		return tx.ExecContext(ctx, "UPDATE jobs SET lease_expires_at = $1, updated_at = $2 "+
			"WHERE id = $3 AND state = 'running' AND attempt_count = $4 AND claim_token = $5",
			int64(addDuration(now, lease)), int64(now), claim.JobID.String(), int64(claim.Attempt), claim.ClaimToken)
	}, nil)
}

// writeClaim runs update in a jobs transaction and then, when it changed exactly one row, after; true when it
// did.
func (s *JobStore) writeClaim(ctx context.Context, update func(*sql.Tx) (sql.Result, error),
	after func(*sql.Tx) error) (bool, error) {
	tx, err := s.database.JobsTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := update(tx)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 1 && after != nil {
		if err := after(tx); err != nil {
			return false, err
		}
	}
	return affected == 1, tx.Commit()
}

// Complete marks the job succeeded; false for a stale claim.
func (s *JobStore) Complete(ctx context.Context, claim *Claim, now timestamp.Millis) (bool, error) {
	return s.writeClaim(ctx, func(tx *sql.Tx) (sql.Result, error) {
		return tx.ExecContext(ctx, "UPDATE jobs SET state = 'succeeded', lease_owner = NULL, claim_token = NULL, "+
			"lease_expires_at = NULL, updated_at = $1 "+
			"WHERE id = $2 AND state = 'running' AND attempt_count = $3 AND claim_token = $4",
			int64(now), claim.JobID.String(), int64(claim.Attempt), claim.ClaimToken)
	}, func(tx *sql.Tx) error {
		return finishAttempt(ctx, tx, claim, now, "succeeded", nil)
	})
}

// Fail queues the job again after its kind's retry delay (with jitter) for a retryable error while attempts are
// left; otherwise the job is dead. False for a stale claim.
func (s *JobStore) Fail(ctx context.Context, claim *Claim, jobError *JobError, now timestamp.Millis) (bool, error) {
	tx, err := s.database.JobsTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var maxAttempts int64
	var kindName string
	err = tx.QueryRowContext(ctx, "SELECT max_attempts, kind FROM jobs WHERE id = $1 AND state = 'running' "+
		"AND attempt_count = $2 AND claim_token = $3",
		claim.JobID.String(), int64(claim.Attempt), claim.ClaimToken).Scan(&maxAttempts, &kindName)
	if errors.Is(err, sql.ErrNoRows) {
		return false, tx.Commit()
	}
	if err != nil {
		return false, err
	}
	kind := s.kinds.Resolve(kindName)

	message := jobError.Message
	retryDelay, retry := time.Duration(0), false
	if !jobError.Permanent && int64(claim.Attempt) < maxAttempts {
		retryDelay, retry = kind.retryDelay(claim.Attempt)
	}
	state, availableAt, deadAt, outcome := "dead", int64(now), any(int64(now)), "dead"
	if retry {
		delay := jitteredDelay(retryDelay, claim.ClaimToken, claim.Attempt)
		state, availableAt, deadAt, outcome = "queued", int64(addDuration(now, delay)), nil, "retryable"
	}
	result, err := tx.ExecContext(ctx, "UPDATE jobs SET state = $1, available_at = $2, lease_owner = NULL, "+
		"claim_token = NULL, lease_expires_at = NULL, last_error = $3, dead_at = $4, "+
		"updated_at = $5 WHERE id = $6 AND state = 'running' AND attempt_count = $7 AND claim_token = $8",
		state, availableAt, message, deadAt, int64(now), claim.JobID.String(), int64(claim.Attempt), claim.ClaimToken)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 1 {
		if err := finishAttempt(ctx, tx, claim, now, outcome, &message); err != nil {
			return false, err
		}
	}
	return affected == 1, tx.Commit()
}

// Release puts a running job back in the queue without spending its attempt, for work interrupted by a
// graceful shutdown: the attempt row is removed and attempt_count goes back down, so the next claim reuses the
// attempt number. False for a stale claim.
func (s *JobStore) Release(ctx context.Context, claim *Claim, now timestamp.Millis) (bool, error) {
	return s.writeClaim(ctx, func(tx *sql.Tx) (sql.Result, error) {
		return tx.ExecContext(ctx, "UPDATE jobs SET state = 'queued', attempt_count = attempt_count - 1, "+
			"available_at = $1, lease_owner = NULL, claim_token = NULL, lease_expires_at = NULL, "+
			"updated_at = $2 WHERE id = $3 AND state = 'running' AND attempt_count = $4 AND claim_token = $5",
			int64(now), int64(now), claim.JobID.String(), int64(claim.Attempt), claim.ClaimToken)
	}, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM job_attempts WHERE job_id = $1 AND attempt = $2",
			claim.JobID.String(), int64(claim.Attempt))
		return err
	})
}

// ManualRetry queues a copy of a dead job, linked to it by manual_retry_of; the dead job stays as it is.
func (s *JobStore) ManualRetry(ctx context.Context, originalID id.ID, now timestamp.Millis) (id.ID, error) {
	original, err := s.Get(ctx, originalID)
	if err != nil {
		return id.ID{}, err
	}
	if original == nil {
		return id.ID{}, &NotFoundError{ID: originalID}
	}
	if original.State != StateDead {
		return id.ID{}, &NotDeadError{ID: originalID}
	}
	retry := NewJob(original.Kind, original.Payload, now).WithPriority(original.Priority)
	retry.WorkspaceID = original.WorkspaceID
	retry.ManualRetryOf = &originalID
	retry.MaxAttempts = original.MaxAttempts
	return s.Enqueue(ctx, retry)
}

// PurgeDead deletes the jobs dead for more than 30 days, except those on incident hold.
func (s *JobStore) PurgeDead(ctx context.Context, now timestamp.Millis) (int64, error) {
	cutoff := int64(now) - deadRetentionMillis
	if int64(now) < math.MinInt64+deadRetentionMillis {
		cutoff = math.MinInt64
	}
	tx, err := s.database.JobsTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		"DELETE FROM jobs WHERE state = 'dead' AND dead_at <= $1 AND incident_hold = 0", cutoff)
	if err != nil {
		return 0, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return deleted, tx.Commit()
}

// JobQueue is the enqueue side of a store.
type JobQueue struct{ store *JobStore }

func NewJobQueue(store *JobStore) JobQueue { return JobQueue{store: store} }

func (q JobQueue) Enqueue(ctx context.Context, job Job) (id.ID, error) {
	return q.store.Enqueue(ctx, job)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// compactPayload is payload as compact JSON text. Empty is JSON null.
func compactPayload(payload json.RawMessage) (string, error) {
	if len(payload) == 0 {
		return "null", nil
	}
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, payload); err != nil {
		return "", err
	}
	return buffer.String(), nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := slices.Collect(maps.Keys(values))
	slices.Sort(keys)
	return keys
}

func sortedKindWorkspaces(values map[kindWorkspace]bool) []kindWorkspace {
	keys := slices.Collect(maps.Keys(values))
	slices.SortFunc(keys, func(a, b kindWorkspace) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.workspaceID, b.workspaceID))
	})
	return keys
}

func idText(value *id.ID) any {
	if value == nil {
		return nil
	}
	return value.String()
}

func millisValue(value *timestamp.Millis) any {
	if value == nil {
		return nil
	}
	return int64(*value)
}

func stringValue(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func insertJob(ctx context.Context, executor execer, job Job) error {
	payload, err := compactPayload(job.Payload)
	if err != nil {
		return err
	}
	_, err = executor.ExecContext(ctx, "INSERT INTO jobs (id, workspace_id, schedule_id, scheduled_for, "+
		"manual_retry_of, kind, payload_json, state, priority, attempt_count, max_attempts, "+
		"available_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 'queued', $8, 0, $9, $10, $11, $12) "+
		"ON CONFLICT DO NOTHING",
		job.ID.String(), stringValue(job.WorkspaceID), idText(job.ScheduleID), millisValue(job.ScheduledFor),
		idText(job.ManualRetryOf), job.Kind.name, payload, string(job.Priority), int64(job.MaxAttempts),
		int64(job.AvailableAt), int64(job.CreatedAt), int64(job.UpdatedAt))
	return err
}

// buryInvalidJob marks a job dead that the worker cannot read, so one bad row does not stop the worker (and the
// server) on every poll. The row stays for an operator to inspect.
func buryInvalidJob(ctx context.Context, tx *sql.Tx, jobID, reason string, now timestamp.Millis) error {
	slog.Error("job worker: a job row is invalid; marking it dead", "job_id", jobID, "reason", reason)
	_, err := tx.ExecContext(ctx, "UPDATE jobs SET state = 'dead', lease_owner = NULL, claim_token = NULL, "+
		"lease_expires_at = NULL, last_error = $1, dead_at = $2, updated_at = $3 "+
		"WHERE id = $4 AND state IN ('queued', 'running')",
		"invalid job data: "+reason, int64(now), int64(now), jobID)
	return err
}

func decodeJob(row *sql.Row, kinds *JobKindRegistry) (Job, error) {
	var (
		jobID, kind, payload, state, priority  string
		workspaceID, scheduleID, manualRetryOf sql.NullString
		scheduledFor                           sql.NullInt64
		attemptCount, maxAttempts              int64
		availableAt, createdAt, updatedAt      int64
	)
	if err := row.Scan(&jobID, &workspaceID, &scheduleID, &scheduledFor, &manualRetryOf, &kind, &payload, &state,
		&priority, &attemptCount, &maxAttempts, &availableAt, &createdAt, &updatedAt); err != nil {
		return Job{}, err
	}
	optionalID := func(value sql.NullString) (*id.ID, error) {
		if !value.Valid {
			return nil, nil
		}
		parsed, err := id.Parse(value.String)
		if err != nil {
			return nil, &InvalidDataError{Err: err}
		}
		return &parsed, nil
	}
	job := Job{Kind: kinds.Resolve(kind), AvailableAt: timestamp.Millis(availableAt),
		CreatedAt: timestamp.Millis(createdAt), UpdatedAt: timestamp.Millis(updatedAt)}
	var err error
	if job.ID, err = id.Parse(jobID); err != nil {
		return Job{}, &InvalidDataError{Err: err}
	}
	if workspaceID.Valid {
		job.WorkspaceID = &workspaceID.String
	}
	if job.ScheduleID, err = optionalID(scheduleID); err != nil {
		return Job{}, err
	}
	if scheduledFor.Valid {
		at := timestamp.Millis(scheduledFor.Int64)
		job.ScheduledFor = &at
	}
	if job.ManualRetryOf, err = optionalID(manualRetryOf); err != nil {
		return Job{}, err
	}
	if !json.Valid([]byte(payload)) {
		var probe any
		return Job{}, &InvalidDataError{Err: json.Unmarshal([]byte(payload), &probe)}
	}
	job.Payload = json.RawMessage(payload)
	if job.State, err = parseState(state); err != nil {
		return Job{}, err
	}
	if job.Priority, err = parsePriority(priority); err != nil {
		return Job{}, err
	}
	if attemptCount < 0 || attemptCount > math.MaxUint32 {
		return Job{}, invalidData("attempt count is negative")
	}
	if maxAttempts < 0 || maxAttempts > math.MaxUint32 {
		return Job{}, invalidData("max attempts is invalid")
	}
	job.AttemptCount, job.MaxAttempts = uint32(attemptCount), uint32(maxAttempts)
	return job, nil
}

func finishAttempt(ctx context.Context, tx *sql.Tx, claim *Claim, now timestamp.Millis, outcome string,
	message *string) error {
	_, err := tx.ExecContext(ctx, "UPDATE job_attempts SET finished_at = $1, outcome = $2, error = $3 "+
		"WHERE job_id = $4 AND attempt = $5 AND finished_at IS NULL",
		int64(now), outcome, stringValue(message), claim.JobID.String(), int64(claim.Attempt))
	return err
}

// LoadLimitOverrides is the job_limits rows: the limits the root user set in Admin, by job kind. q is the pool or
// a transaction.
func LoadLimitOverrides(ctx context.Context, q querier) (map[string]JobLimits, error) {
	rows, err := q.QueryContext(ctx, "SELECT kind, concurrency, workspace_concurrency FROM job_limits")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	limit := func(value sql.NullInt64) *uint32 {
		if !value.Valid || value.Int64 < 0 || value.Int64 > math.MaxUint32 {
			return nil
		}
		limit := uint32(value.Int64)
		return &limit
	}
	overrides := map[string]JobLimits{}
	for rows.Next() {
		var kind string
		var concurrency, workspaceConcurrency sql.NullInt64
		if err := rows.Scan(&kind, &concurrency, &workspaceConcurrency); err != nil {
			return nil, err
		}
		overrides[kind] = JobLimits{Concurrency: limit(concurrency), WorkspaceConcurrency: limit(workspaceConcurrency)}
	}
	return overrides, rows.Err()
}

const (
	claimPageSize = 100
	priorityRank  = "CAST(CASE priority WHEN 'critical' THEN 0 WHEN 'high' THEN 1 " +
		"WHEN 'normal' THEN 2 ELSE 3 END AS BIGINT)"
)

type kindWorkspace struct{ kind, workspaceID string }

// blocked is the kinds at their cluster limit, and the workspaces at their limit of a kind while another
// workspace waits, as found during one claim.
type blocked struct {
	kinds      map[string]bool
	workspaces map[kindWorkspace]bool
}

func newBlocked() *blocked {
	return &blocked{kinds: map[string]bool{}, workspaces: map[kindWorkspace]bool{}}
}

func (b *blocked) contains(kind string, workspaceID *string) bool {
	return b.kinds[kind] || workspaceID != nil && b.workspaces[kindWorkspace{kind, *workspaceID}]
}

// candidateCursor is the claim order key of the last candidate of a page.
type candidateCursor struct {
	priorityRank, availableAt, createdAt int64
	id                                   string
}

type candidate struct {
	id, state, kind           string
	attemptCount, maxAttempts int64
	claimToken                *string
	workspaceID               *string
	cursor                    candidateCursor
}

// loadCandidates is one page of the claimable jobs in claim order, after after, without the blocked ones.
func loadCandidates(ctx context.Context, tx *sql.Tx, now timestamp.Millis, selection ClaimSelection,
	after *candidateCursor, blocked *blocked) ([]candidate, error) {
	query := db.NewSqlBuilder("SELECT id, state, attempt_count, max_attempts, claim_token, kind, workspace_id, " +
		"available_at, created_at, " + priorityRank + " AS priority_rank FROM jobs " +
		"WHERE ((state = 'queued' AND available_at <= ")
	query.PushBind(int64(now)).Push(") OR (state = 'running' AND lease_expires_at <= ").PushBind(int64(now)).Push("))")
	switch selection {
	case ClaimCritical:
		query.Push(" AND priority = 'critical'")
	case ClaimNonCritical:
		query.Push(" AND priority != 'critical'")
	}
	if len(blocked.kinds) > 0 {
		query.Push(" AND kind NOT IN (")
		kinds := query.Separated(", ")
		for _, kind := range sortedKeys(blocked.kinds) {
			kinds.PushBind(kind)
		}
		query.Push(")")
	}
	for _, key := range sortedKindWorkspaces(blocked.workspaces) {
		query.Push(" AND NOT (kind = ").PushBind(key.kind).
			Push(" AND workspace_id IS NOT NULL AND workspace_id = ").PushBind(key.workspaceID).Push(")")
	}
	if after != nil {
		query.Push(" AND (" + priorityRank + ", available_at, created_at, id) > (").
			PushBind(after.priorityRank).Push(", ").PushBind(after.availableAt).Push(", ").
			PushBind(after.createdAt).Push(", ").PushBind(after.id).Push(")")
	}
	query.Push(" ORDER BY " + priorityRank + ", available_at, created_at, id LIMIT ").PushBind(int64(claimPageSize))

	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []candidate
	for rows.Next() {
		var c candidate
		var claimToken, workspaceID sql.NullString
		if err := rows.Scan(&c.id, &c.state, &c.attemptCount, &c.maxAttempts, &claimToken, &c.kind, &workspaceID,
			&c.cursor.availableAt, &c.cursor.createdAt, &c.cursor.priorityRank); err != nil {
			return nil, err
		}
		c.cursor.id = c.id
		if claimToken.Valid {
			c.claimToken = &claimToken.String
		}
		if workspaceID.Valid {
			c.workspaceID = &workspaceID.String
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

// kindRunning is the running jobs of one kind; nil counts as none.
type kindRunning struct {
	count       int64
	byWorkspace map[string]int64
}

func (k *kindRunning) total() int64 {
	if k == nil {
		return 0
	}
	return k.count
}

func (k *kindRunning) workspace(workspaceID string) int64 {
	if k == nil {
		return 0
	}
	return k.byWorkspace[workspaceID]
}

// loadRunningCounts is the jobs that run now (lease not expired), by kind and workspace.
func loadRunningCounts(ctx context.Context, tx *sql.Tx, now timestamp.Millis) (map[string]*kindRunning, error) {
	rows, err := tx.QueryContext(ctx, "SELECT kind, workspace_id, COUNT(*) AS running FROM jobs "+
		"WHERE state = 'running' AND lease_expires_at > $1 GROUP BY kind, workspace_id", int64(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]*kindRunning{}
	for rows.Next() {
		var kind string
		var workspaceID sql.NullString
		var running int64
		if err := rows.Scan(&kind, &workspaceID, &running); err != nil {
			return nil, err
		}
		entry := counts[kind]
		if entry == nil {
			entry = &kindRunning{byWorkspace: map[string]int64{}}
			counts[kind] = entry
		}
		entry.count += running
		if workspaceID.Valid {
			entry.byWorkspace[workspaceID.String] = running
		}
	}
	return counts, rows.Err()
}

// anotherWorkspaceWaits is whether a workspace below limit has a job of kind ready to run. The asking workspace
// is at limit, so it is never one of them.
func anotherWorkspaceWaits(ctx context.Context, tx *sql.Tx, kind string, running *kindRunning, limit uint32,
	now timestamp.Millis) (bool, error) {
	if limit == 0 {
		return false, nil
	}
	query := db.NewSqlBuilder("SELECT EXISTS (SELECT 1 FROM jobs WHERE state = 'queued' AND available_at <= ")
	query.PushBind(int64(now)).Push(" AND kind = ").PushBind(kind).Push(" AND workspace_id IS NOT NULL")
	var full []string
	if running != nil {
		for _, workspaceID := range sortedKeys(running.byWorkspace) {
			if running.byWorkspace[workspaceID] >= int64(limit) {
				full = append(full, workspaceID)
			}
		}
	}
	if len(full) > 0 {
		query.Push(" AND workspace_id NOT IN (")
		workspaces := query.Separated(", ")
		for _, workspaceID := range full {
			workspaces.PushBind(workspaceID)
		}
		query.Push(")")
	}
	query.Push(")")
	var waits db.Flag
	if err := tx.QueryRowContext(ctx, query.SQL(), query.Args()...).Scan(&waits); err != nil {
		return false, err
	}
	return bool(waits), nil
}

// addDuration is timestamp + duration in whole milliseconds, saturating.
func addDuration(at timestamp.Millis, duration time.Duration) timestamp.Millis {
	millis := duration.Milliseconds()
	if int64(at) > 0 && millis > math.MaxInt64-int64(at) {
		return timestamp.Millis(math.MaxInt64)
	}
	return at + timestamp.Millis(millis)
}

// jitteredDelay is base plus 0–20 % of it, chosen by the claim token and attempt (the same on every server).
func jitteredDelay(base time.Duration, token string, attempt uint32) time.Duration {
	digest := sha256.New()
	digest.Write([]byte(token))
	digest.Write(binary.LittleEndian.AppendUint32(nil, attempt))
	basisPoints := binary.LittleEndian.Uint64(digest.Sum(nil)[:8]) % 2_001
	baseMillis := uint64(base.Milliseconds())
	jitter := baseMillis * basisPoints / 10_000
	if basisPoints != 0 && baseMillis > math.MaxUint64/basisPoints {
		jitter = math.MaxUint64 / 10_000
	}
	return time.Duration(min(baseMillis+jitter, math.MaxInt64/uint64(time.Millisecond))) * time.Millisecond
}
