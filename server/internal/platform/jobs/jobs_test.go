package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const minute = 60_000

var (
	sqliteTemplateOnce sync.Once
	sqliteTemplate     []byte
	sqliteTemplateErr  error
)

// eachBackend runs test on a migrated SQLite file and, when ORBIT_TEST_POSTGRES_URL is set, on a new Postgres
// database.
func eachBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	t.Run("sqlite", func(t *testing.T) { test(t, openSqlite(t)) })
	if server := os.Getenv("ORBIT_TEST_POSTGRES_URL"); server != "" {
		t.Run("postgres", func(t *testing.T) { test(t, openPostgres(t, server)) })
	}
}

func migrate(t *testing.T, database *db.Database) {
	t.Helper()
	runner, err := db.Embedded("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(context.Background(), database); err != nil {
		t.Fatal(err)
	}
}

func openSqlite(t *testing.T) *db.Database {
	t.Helper()
	sqliteTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "w1b-jobs-template")
		if err != nil {
			sqliteTemplateErr = err
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "orbit.sqlite")
		database, err := db.Open(context.Background(), db.NewConfig(path))
		if err != nil {
			sqliteTemplateErr = err
			return
		}
		migrate(t, database)
		database.Pool().Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		database.Close()
		sqliteTemplate, sqliteTemplateErr = os.ReadFile(path)
	})
	if sqliteTemplateErr != nil {
		t.Fatal(sqliteTemplateErr)
	}
	path := filepath.Join(t.TempDir(), "orbit.sqlite")
	if err := os.WriteFile(path, sqliteTemplate, 0o600); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(context.Background(), db.NewConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func openPostgres(t *testing.T, server string) *db.Database {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("w1b_jobs_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' "+
		"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"); err != nil {
		t.Fatal(err)
	}
	c := db.NewConfig(filepath.Join(t.TempDir(), "orbit.sqlite"))
	c.PostgresURL = server[:strings.LastIndex(server, "/")+1] + name
	database, err := db.Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		database.Close()
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	migrate(t, database)
	return database
}

func testJob(kind string, priority JobPriority, at int64) Job {
	payload, _ := json.Marshal(map[string]string{"message": kind})
	return NewJob(NewJobKind(kind), payload, timestamp.Millis(at)).WithPriority(priority)
}

func mustEnqueue(t *testing.T, store *JobStore, job Job) id.ID {
	t.Helper()
	jobID, err := store.Enqueue(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	return jobID
}

func mustClaim(t *testing.T, store *JobStore, now int64) *Claim {
	t.Helper()
	claim, err := store.Claim(context.Background(), timestamp.Millis(now), ClaimAny)
	if err != nil {
		t.Fatal(err)
	}
	return claim
}

func mustGet(t *testing.T, store *JobStore, jobID id.ID) Job {
	t.Helper()
	job, err := store.Get(context.Background(), jobID)
	if err != nil || job == nil {
		t.Fatalf("get %s: %v %v", jobID, job, err)
	}
	return *job
}

func TestClaimsPriorityFirstAndFifoWithinPriority(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		firstNormal := mustEnqueue(t, store, testJob("first", PriorityNormal, 1_000))
		high := mustEnqueue(t, store, testJob("high", PriorityHigh, 1_000))
		secondNormal := mustEnqueue(t, store, testJob("second", PriorityNormal, 1_000))
		low := mustEnqueue(t, store, testJob("low", PriorityLow, 500))
		critical := mustEnqueue(t, store, testJob("critical", PriorityCritical, 1_000))
		mustEnqueue(t, store, testJob("later", PriorityCritical, 5_000))

		for i, want := range []id.ID{critical, high, firstNormal, secondNormal, low} {
			claim := mustClaim(t, store, 1_000)
			if claim == nil || claim.JobID != want {
				t.Fatalf("claim %d: %+v, want %s", i, claim, want)
			}
		}
		if claim := mustClaim(t, store, 1_000); claim != nil {
			t.Fatalf("a job that is not due was claimed: %+v", claim)
		}
	})
}

func TestClaimSelectionSplitsCriticalWork(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		normal := mustEnqueue(t, store, testJob("normal", PriorityNormal, 0))
		critical := mustEnqueue(t, store, testJob("critical", PriorityCritical, 0))
		ctx := context.Background()
		claim, err := store.Claim(ctx, 0, ClaimNonCritical)
		if err != nil || claim == nil || claim.JobID != normal {
			t.Fatalf("non-critical claim %+v %v", claim, err)
		}
		claim, err = store.Claim(ctx, 0, ClaimCritical)
		if err != nil || claim == nil || claim.JobID != critical {
			t.Fatalf("critical claim %+v %v", claim, err)
		}
	})
}

func TestKindLimitHoldsAcrossTheServersOfTheDatabase(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		one, two := NewJobStore(database), NewJobStore(database)
		kind := NewJobKind("backup").WithConcurrencyLimit(1)
		for _, store := range []*JobStore{one, two} {
			if err := store.RegisterKind(kind); err != nil {
				t.Fatal(err)
			}
		}
		for _, at := range []int64{1_000, 1_001} {
			mustEnqueue(t, one, NewJob(kind, json.RawMessage(`{}`), timestamp.Millis(at)))
		}
		running := mustClaim(t, one, 2_000)
		if running == nil {
			t.Fatal("no claim")
		}
		if claim := mustClaim(t, two, 2_000); claim != nil {
			t.Fatal("the other server must wait for the running backup")
		}
		if ok, err := one.Complete(context.Background(), running, 2_000); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if claim := mustClaim(t, two, 2_000); claim == nil {
			t.Fatal("the second backup must run after the first")
		}
	})
}

func importKind() JobKind {
	return NewJobKind("import").WithConcurrencyLimit(2).WithWorkspaceLimit(1)
}

func enqueueImport(t *testing.T, store *JobStore, workspace string, at int64) id.ID {
	return mustEnqueue(t, store, NewJob(importKind(), json.RawMessage(`{}`), timestamp.Millis(at)).WithWorkspace(workspace))
}

func TestWorkspaceAtItsLimitLetsAnotherWorkspaceGoFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		a1 := enqueueImport(t, store, "a", 1_000)
		a2 := enqueueImport(t, store, "a", 1_001)
		b1 := enqueueImport(t, store, "b", 1_002)

		if claim := mustClaim(t, store, 2_000); claim.JobID != a1 {
			t.Fatalf("first claim %s, want a1", claim.JobID)
		}
		b := mustClaim(t, store, 2_000)
		if b.JobID != b1 {
			t.Fatalf("b must go before a's second import, got %s", b.JobID)
		}
		if claim := mustClaim(t, store, 2_000); claim != nil {
			t.Fatal("the kind runs two at a time")
		}
		store.Complete(context.Background(), b, 2_000)
		if claim := mustClaim(t, store, 2_000); claim == nil || claim.JobID != a2 {
			t.Fatalf("with nobody else waiting, a uses the free slot: %+v", claim)
		}
	})
}

func TestLimitsSavedInTheDatabaseReplaceTheCodeLimits(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		for _, at := range []int64{1_000, 1_001, 1_002} {
			enqueueImport(t, store, "a", at)
		}
		if mustClaim(t, store, 2_000) == nil {
			t.Fatal("first import must run")
		}
		// The code limit (one per workspace) holds only while another workspace waits; nobody waits.
		if _, err := database.Pool().Exec("INSERT INTO job_limits (kind, concurrency, workspace_concurrency, " +
			"updated_at) VALUES ('import', 1, NULL, 0)"); err != nil {
			t.Fatal(err)
		}
		if claim := mustClaim(t, store, 2_000); claim != nil {
			t.Fatal("the saved limit of 1 must hold")
		}
		if _, err := database.Pool().Exec("UPDATE job_limits SET concurrency = 3"); err != nil {
			t.Fatal(err)
		}
		if mustClaim(t, store, 2_000) == nil || mustClaim(t, store, 2_000) == nil {
			t.Fatal("a raised limit must apply on the next claim")
		}
	})
}

func TestRetryableFailuresUseAllEightAttemptsAndBoundedJitter(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		ctx := context.Background()
		jobID := mustEnqueue(t, store, testJob("retry", PriorityNormal, 0))
		now := int64(0)
		for index, baseSeconds := range []int64{10, 30, 120, 600, 3_600, 21_600, 86_400} {
			claim := mustClaim(t, store, now)
			if claim == nil || claim.Attempt != uint32(index+1) {
				t.Fatalf("attempt %d: %+v", index+1, claim)
			}
			if ok, err := store.Fail(ctx, claim, &JobError{Message: "temporary"}, timestamp.Millis(now)); !ok || err != nil {
				t.Fatal(ok, err)
			}
			queued := mustGet(t, store, jobID)
			delay := int64(queued.AvailableAt) - now
			if queued.State != StateQueued || delay < baseSeconds*1_000 || delay > baseSeconds*1_200 {
				t.Fatalf("attempt %d: state %s delay %d ms, base %d s", index+1, queued.State, delay, baseSeconds)
			}
			if claim := mustClaim(t, store, int64(queued.AvailableAt)-1); claim != nil {
				t.Fatal("claimed before its retry time")
			}
			now = int64(queued.AvailableAt)
		}
		final := mustClaim(t, store, now)
		if final.Attempt != 8 {
			t.Fatalf("final attempt %d", final.Attempt)
		}
		store.Fail(ctx, final, &JobError{Message: "still broken"}, timestamp.Millis(now))
		if job := mustGet(t, store, jobID); job.State != StateDead {
			t.Fatalf("state %s after the last attempt", job.State)
		}
		var retryable, dead int64
		database.Pool().QueryRow("SELECT COUNT(*) FILTER (WHERE outcome = 'retryable'), "+
			"COUNT(*) FILTER (WHERE outcome = 'dead') FROM job_attempts WHERE job_id = $1", jobID.String()).
			Scan(&retryable, &dead)
		if retryable != 7 || dead != 1 {
			t.Fatalf("attempt outcomes: %d retryable, %d dead", retryable, dead)
		}
	})
}

func TestPermanentFailureIsDeadAtOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		jobID := mustEnqueue(t, store, testJob("invalid", PriorityNormal, 0))
		claim := mustClaim(t, store, 0)
		store.Fail(context.Background(), claim, Permanent("invalid configuration").(*JobError), 1)
		if job := mustGet(t, store, jobID); job.State != StateDead {
			t.Fatalf("state %s", job.State)
		}
	})
}

func TestExpiredLeaseIsANewAttemptAndAnExpiredFinalAttemptIsDead(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		ctx := context.Background()
		mustEnqueue(t, store, testJob("recover", PriorityNormal, 0))
		first := mustClaim(t, store, 0)
		if claim := mustClaim(t, store, 5*minute-1); claim != nil {
			t.Fatal("claimed while the lease runs")
		}
		second := mustClaim(t, store, 5*minute)
		if first.Attempt != 1 || second == nil || second.Attempt != 2 || first.ClaimToken == second.ClaimToken {
			t.Fatalf("first %+v second %+v", first, second)
		}
		if ok, _ := store.Heartbeat(ctx, first, 5*minute); ok {
			t.Fatal("a stale claim must not heartbeat")
		}
		if ok, _ := store.Complete(ctx, first, 5*minute); ok {
			t.Fatal("a stale claim must not complete")
		}

		store.Complete(ctx, second, 5*minute)
		limited := NewJob(NewJobKind("limited").WithRetryPolicy(1, nil), json.RawMessage(`{}`), 0)
		limitedID := mustEnqueue(t, store, limited)
		if claim := mustClaim(t, store, 5*minute); claim == nil || claim.JobID != limitedID {
			t.Fatalf("claim %+v", claim)
		}
		if claim := mustClaim(t, store, 10*minute); claim != nil {
			t.Fatalf("the expired final attempt must not be claimed: %+v", claim)
		}
		if job := mustGet(t, store, limitedID); job.State != StateDead {
			t.Fatalf("state %s", job.State)
		}
	})
}

func TestInvalidRowsAreBuriedOrFailedInsteadOfStoppingTheWorker(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		ctx := context.Background()
		badPayload := mustEnqueue(t, store, testJob("bad", PriorityNormal, 0))
		if _, err := database.Pool().Exec("UPDATE jobs SET payload_json = 'not json' WHERE id = $1",
			badPayload.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Pool().Exec("INSERT INTO jobs (id, kind, payload_json, state, priority, " +
			"attempt_count, max_attempts, available_at, created_at, updated_at) VALUES " +
			"('not-an-id', 'bad', '{}', 'queued', 'high', 0, 8, 0, 0, 0)"); err != nil {
			t.Fatal(err)
		}
		worker := NewWorker(store, DefaultWorkerConfig())
		claim, err := store.ClaimAtDatabaseTime(ctx, ClaimAny)
		if err != nil || claim == nil || claim.JobID != badPayload {
			t.Fatalf("claim %+v %v (the row with a bad id must be buried and skipped)", claim, err)
		}
		var state, lastError string
		database.Pool().QueryRow("SELECT state, last_error FROM jobs WHERE id = 'not-an-id'").Scan(&state, &lastError)
		if state != "dead" || !strings.HasPrefix(lastError, "invalid job data: ") {
			t.Fatalf("bad id row: %s %q", state, lastError)
		}
		metadata, err := worker.spawnClaim(ctx, ctx, 0, claim, make(chan taskDone, 1))
		if err != nil || metadata != nil {
			t.Fatalf("spawn %+v %v", metadata, err)
		}
		database.Pool().QueryRow("SELECT state, last_error FROM jobs WHERE id = $1", badPayload.String()).
			Scan(&state, &lastError)
		if state != "dead" || !strings.HasPrefix(lastError, "invalid job data: ") {
			t.Fatalf("bad payload row: %s %q", state, lastError)
		}
	})
}

func TestScheduleMaterializationIsDeduplicatedAndCatchesUp(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		scheduler := NewScheduler(store)
		ctx := context.Background()
		latest := IntervalSchedule(NewJobKind("minute"), json.RawMessage(`{}`), time.Minute, minute)
		full := IntervalSchedule(NewJobKind("full"), json.RawMessage(`{"a": 1}`), time.Minute, minute).
			WithCatchUp(CatchUpFull)
		for _, schedule := range []RecurringSchedule{latest, full} {
			if err := scheduler.Upsert(ctx, schedule); err != nil {
				t.Fatal(err)
			}
		}
		created, err := scheduler.MaterializeDue(ctx, 5*minute+30_000)
		if err != nil {
			t.Fatal(err)
		}
		// latest: one job for 5 min; full: one for each of 1..5 min.
		if len(created) != 6 {
			t.Fatalf("created %d jobs", len(created))
		}
		first := mustGet(t, store, created[0])
		if first.ScheduledFor == nil || *first.ScheduledFor != 5*minute || string(first.Payload) != `{}` {
			t.Fatalf("latest job %+v", first)
		}
		if last := mustGet(t, store, created[5]); string(last.Payload) != `{"a":1}` || *last.ScheduledFor != 5*minute {
			t.Fatalf("full job %+v %s", last, last.Payload)
		}
		// The same run again (an upsert sets next_run_at back) makes no second job.
		scheduler.Upsert(ctx, latest)
		if created, err := scheduler.MaterializeDue(ctx, 5*minute+30_000); err != nil || len(created) != 0 {
			t.Fatalf("again: %v %v", created, err)
		}
		// Servers that start together keep one instance schedule per kind.
		for range 2 {
			if err := scheduler.Ensure(ctx, IntervalSchedule(NewJobKind("once"), nil, time.Hour, 0)); err != nil {
				t.Fatal(err)
			}
		}
		var count int64
		database.Pool().QueryRow("SELECT COUNT(*) FROM schedules WHERE job_kind = 'once'").Scan(&count)
		if count != 1 {
			t.Fatalf("%d instance schedules", count)
		}
		if err := scheduler.ValidateEnabled(ctx); err != nil {
			t.Fatal(err)
		}
		database.Pool().Exec("UPDATE schedules SET schedule = 'interval:0' WHERE job_kind = 'once'")
		if err := scheduler.ValidateEnabled(ctx); err != ErrZeroInterval {
			t.Fatalf("validate a zero interval: %v", err)
		}
	})
}

func TestCronMatchesTheRustCronCrate(t *testing.T) {
	at := func(text string) timestamp.Millis {
		parsed, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		return timestamp.Millis(parsed.UnixMilli())
	}
	for _, tc := range []struct{ expression, after, want string }{
		// Midnight UTC after midday.
		{"0 0 * * *", "2026-01-01T12:00:00Z", "2026-01-02T00:00:00Z"},
		// Strictly after, on whole minutes.
		{"* * * * *", "2026-01-01T12:00:00Z", "2026-01-01T12:01:00Z"},
		{"* * * * *", "2026-01-01T12:00:59.999Z", "2026-01-01T12:01:00Z"},
		// Days of the week count from Sunday = 1: 2 is Monday. 2026-01-01 is a Thursday.
		{"0 9 * * 2", "2026-01-01T00:00:00Z", "2026-01-05T09:00:00Z"},
		{"0 9 * * Mon-Wed/2", "2026-01-06T10:00:00Z", "2026-01-07T09:00:00Z"},
		// Both day fields must match: the 13th that is a Friday (6).
		{"0 0 13 * 6", "2026-01-01T00:00:00Z", "2026-02-13T00:00:00Z"},
		{"*/15 8-9 1 jan,JUL ?", "2026-01-01T09:50:00Z", "2026-07-01T08:00:00Z"},
		{"5/20 * * * *", "2026-01-01T00:46:00Z", "2026-01-01T01:05:00Z"},
		{"0 0 29 2 *", "2026-03-01T00:00:00Z", "2028-02-29T00:00:00Z"},
		{"0 0 31 * *", "2026-04-01T00:00:00Z", "2026-05-31T00:00:00Z"},
	} {
		cron, err := ParseCron(tc.expression)
		if err != nil {
			t.Fatalf("%s: %v", tc.expression, err)
		}
		next, err := cron.NextAfter(at(tc.after))
		if err != nil || next != at(tc.want) {
			t.Errorf("%s after %s: %s %v, want %s", tc.expression, tc.after, next, err, tc.want)
		}
	}
	if _, err := ParseCron("0 0 0 * * *"); err != ErrCronFieldCount {
		t.Errorf("six fields: %v", err)
	}
	for _, invalid := range []string{"0 0 * * 0", "60 * * * *", "*/0 * * * *", "*/60 * * * *", "Mon * * * *",
		"? * * * *", "5-1 * * * *", "* * * * Mon/2", "1,,2 * * * *", "0 0 32 * *", "@daily x y z w"} {
		if _, err := ParseCron(invalid); err == nil {
			t.Errorf("%q must not parse", invalid)
		}
	}
	never, _ := ParseCron("0 0 30 2 *")
	if _, err := never.NextAfter(0); err != ErrTimestampRange {
		t.Errorf("a date that never comes: %v", err)
	}
}

func TestWorkerKeepsASlotForCriticalWorkAndRequeuesOnShutdown(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		store := NewJobStore(database)
		interruptible := NewJobKind("normal").WithRetryPolicy(2, []time.Duration{0})
		normalID := mustEnqueue(t, store, NewJob(interruptible, json.RawMessage(`{}`), 0))
		normalStarted, criticalDone := make(chan struct{}), make(chan struct{})
		config, _ := NewWorkerConfig(2)
		worker := NewWorker(store, config.WithPollInterval(5*time.Millisecond))
		var startOnce sync.Once
		worker.WithHandler(interruptible, func(ctx context.Context, _ JobContext) error {
			startOnce.Do(func() { close(normalStarted) })
			<-ctx.Done()
			return Retryable("interrupted by shutdown")
		})
		worker.WithHandler(NewJobKind("critical"), func(context.Context, JobContext) error {
			close(criticalDone)
			return nil
		})
		ctx, shutdown := context.WithCancel(context.Background())
		stopped := make(chan error, 1)
		go func() { stopped <- worker.Run(ctx) }()

		<-normalStarted
		// The second normal job must wait: one of the two slots is kept for critical work.
		waitingID := mustEnqueue(t, store, NewJob(interruptible, json.RawMessage(`{}`), 0))
		time.Sleep(100 * time.Millisecond)
		if job := mustGet(t, store, waitingID); job.State != StateQueued {
			t.Fatalf("the second normal job took the critical slot: %s", job.State)
		}
		criticalID := mustEnqueue(t, store, testJob("critical", PriorityCritical, 0))
		select {
		case <-criticalDone:
		case <-time.After(5 * time.Second):
			t.Fatal("critical work must start while normal work is active")
		}
		shutdown()
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		if job := mustGet(t, store, criticalID); job.State != StateSucceeded {
			t.Fatalf("critical job %s", job.State)
		}
		job := mustGet(t, store, normalID)
		var attempts int64
		database.Pool().QueryRow("SELECT COUNT(*) FROM job_attempts WHERE job_id = $1", normalID.String()).Scan(&attempts)
		if job.State != StateQueued || job.AttemptCount != 0 || attempts != 0 {
			t.Fatalf("after shutdown: state %s attempts %d rows %d", job.State, job.AttemptCount, attempts)
		}
	})
}

func TestPanickingHandlerFreesItsSlotAndIsReported(t *testing.T) {
	database := openSqlite(t)
	store := NewJobStore(database)
	kind := NewJobKind("panic-once").WithConcurrencyLimit(1)
	for range 2 {
		mustEnqueue(t, store, NewJob(kind, json.RawMessage(`{}`), 0))
	}
	var calls int
	secondStarted := make(chan struct{})
	worker := NewWorker(store, DefaultWorkerConfig().WithPollInterval(5*time.Millisecond))
	worker.WithHandler(kind, func(context.Context, JobContext) error {
		calls++
		if calls == 1 {
			panic("controlled handler panic")
		}
		close(secondStarted)
		return nil
	})
	ctx, shutdown := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- worker.Run(ctx) }()
	select {
	case <-secondStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the second limit-one job must run after the first panics")
	}
	shutdown()
	err := <-stopped
	if _, ok := err.(*HandlerPanickedError); !ok {
		t.Fatalf("the worker must report the panic: %v", err)
	}
}

func TestKindPolicyConflictsAreRejected(t *testing.T) {
	registry := NewJobKindRegistry()
	if err := registry.Register(NewJobKind("a").WithConcurrencyLimit(1)); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(NewJobKind("a").WithConcurrencyLimit(1)); err != nil {
		t.Fatalf("the same policy again: %v", err)
	}
	if err := registry.Register(NewJobKind("a").WithConcurrencyLimit(2)); err == nil {
		t.Fatal("a different policy must be rejected")
	}
	redacted := NewJobKind("mail").WithSensitiveFields("token").
		RedactPayload(json.RawMessage(`{"to":"a@b.c","nested":[{"token":"x"}],"token":{"deep":1}}`))
	if string(redacted) != `{"nested":[{"token":"[REDACTED]"}],"to":"a@b.c","token":"[REDACTED]"}` {
		t.Fatalf("redacted %s", redacted)
	}
}
