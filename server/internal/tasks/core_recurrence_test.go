package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const recurPostgres = "go_d3_core_recur_"

// A rule as a PATCH body field, decoded as DecodeJSON decodes a body.
func TestRecurrenceDecodesLikeSerde(t *testing.T) {
	decode := func(field string) (httpx.Patch[TaskRecurrence], error) {
		var body struct {
			Recurrence httpx.Patch[TaskRecurrence] `json:"recurrence"`
		}
		err := httpx.DecodeStrict([]byte(`{"recurrence":`+field+`}`), &body)
		return body.Recurrence, err
	}
	valid := map[string]TaskRecurrence{
		`{"frequency":"weekly","interval":2,"weekdays":["wed","mon"],"base":"due"}`: {FrequencyWeekly, 2, []RecurrenceWeekday{"wed", "mon"}, BaseDue},
		`{"base":"completion","interval":1,"frequency":"daily"}`:                    {FrequencyDaily, 1, []RecurrenceWeekday{}, BaseCompletion},
		`{"frequency":"monthly","interval":0,"base":"due"}`:                         {FrequencyMonthly, 0, []RecurrenceWeekday{}, BaseDue},
		`{"frequency":"yearly","interval":65535,"weekdays":[],"base":"due"}`:        {FrequencyYearly, 65535, []RecurrenceWeekday{}, BaseDue},
		`["weekly",1,["sun"],"due"]`:                                                {FrequencyWeekly, 1, []RecurrenceWeekday{"sun"}, BaseDue},
		`{"frequency":{"daily":null},"interval":1,"base":"due"}`:                    {FrequencyDaily, 1, []RecurrenceWeekday{}, BaseDue},
	}
	for field, want := range valid {
		got, err := decode(field)
		if err != nil || !got.Set || got.Value == nil {
			t.Errorf("%s: %v", field, err)
			continue
		}
		encoded, _ := json.Marshal(got.Value)
		expected, _ := json.Marshal(want)
		if string(encoded) != string(expected) {
			t.Errorf("%s decodes as %s, want %s", field, encoded, expected)
		}
	}
	if got, err := decode(`null`); err != nil || !got.Set || got.Value != nil {
		t.Errorf("null: %+v %v", got, err)
	}
	for _, field := range []string{
		`{"frequency":"daily","interval":1}`,
		`{"interval":1,"base":"due"}`,
		`{"frequency":"daily","base":"due"}`,
		`{"frequency":"daily","interval":1,"base":"due","extra":1}`,
		`{"Frequency":"daily","interval":1,"base":"due"}`,
		`{"frequency":"daily","interval":1,"base":"due","base":"due"}`,
		`{"frequency":"Daily","interval":1,"base":"due"}`,
		`{"frequency":null,"interval":1,"base":"due"}`,
		`{"frequency":"daily","interval":1,"weekdays":null,"base":"due"}`,
		`{"frequency":"daily","interval":1,"weekdays":["monday"],"base":"due"}`,
		`{"frequency":"daily","interval":1.0,"base":"due"}`,
		`{"frequency":"daily","interval":-1,"base":"due"}`,
		`{"frequency":"daily","interval":-0,"base":"due"}`,
		`{"frequency":"daily","interval":65536,"base":"due"}`,
		`{"frequency":"daily","interval":"1","base":"due"}`,
		`{"frequency":{"daily":1},"interval":1,"base":"due"}`,
		`{"frequency":{"daily":null,"weekly":null},"interval":1,"base":"due"}`,
		`["daily",1,"due"]`,
		`["daily",1,[],"due",1]`,
		`"daily"`,
		`7`,
	} {
		if _, err := decode(field); err == nil {
			t.Errorf("%s decodes", field)
		}
	}
}

func TestRecurrenceRuleValidation(t *testing.T) {
	rule := func(frequency RecurrenceFrequency, interval uint16, base RecurrenceBase, days ...RecurrenceWeekday) error {
		_, err := TaskRecurrence{Frequency: frequency, Interval: interval, Weekdays: days, Base: base}.Rule()
		return err
	}
	for _, err := range []error{
		rule(FrequencyDaily, 0, BaseDue),
		rule(FrequencyDaily, 366, BaseDue),
		rule(FrequencyDaily, 1, BaseDue, "mon"),
		rule(FrequencyMonthly, 1, BaseDue, "mon"),
		rule(FrequencyWeekly, 1, BaseCompletion, "mon"),
	} {
		var invalid *InvalidError
		if !errors.As(err, &invalid) || invalid.Field != "recurrence" {
			t.Errorf("want Invalid(recurrence), got %v", err)
		}
	}
	for _, err := range []error{rule(FrequencyDaily, 1, BaseDue), rule(FrequencyYearly, 365, BaseCompletion),
		rule(FrequencyWeekly, 1, BaseCompletion)} {
		if err != nil {
			t.Error(err)
		}
	}
	got, err := TaskRecurrence{Frequency: FrequencyWeekly, Interval: 3, Weekdays: []RecurrenceWeekday{"sun", "mon", "mon"},
		Base: BaseDue}.Rule()
	if err != nil || got != (RecurrenceRule{Frequency: FrequencyWeekly, Interval: 3, Weekdays: 1 | 1<<6, Base: BaseDue}) {
		t.Errorf("weekly rule = %+v, %v", got, err)
	}
}

type recurSeries struct {
	recurrenceID                     *string
	frequency, base, timezone        string
	interval, weekdays, anchor, upAt int64
}

func recurSeriesOf(t *testing.T, database *db.Database, taskID id.ID) recurSeries {
	t.Helper()
	var s recurSeries
	err := database.Pool().QueryRow("SELECT recurrence_id FROM tasks WHERE id = $1", taskID).Scan(&s.recurrenceID)
	if err != nil {
		t.Fatal(err)
	}
	if s.recurrenceID == nil {
		return s
	}
	if err := database.Pool().QueryRow("SELECT frequency, base, timezone, interval_count, weekdays, anchor_at, updated_at "+
		"FROM task_recurrences WHERE id = $1", *s.recurrenceID).
		Scan(&s.frequency, &s.base, &s.timezone, &s.interval, &s.weekdays, &s.anchor, &s.upAt); err != nil {
		t.Fatal(err)
	}
	return s
}

func recurInTx(t *testing.T, database *db.Database, work func(tx *sql.Tx) error) {
	t.Helper()
	tx, err := database.Pool().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestRecurrenceSetReplaceAndStop(t *testing.T) {
	testdb.EachBackendNamed(t, recurPostgres, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		exec(t, database, "UPDATE users SET timezone = 'europe/BUDAPEST' WHERE id = $1", f.owner)
		exec(t, database, "UPDATE users SET timezone = 'Mars/Olympus' WHERE id = $1", f.member)
		now := timestamp.FromMillis(1_800_000_000_000)
		set := func(taskID, actorID id.ID, rule *RecurrenceRule, due *timestamp.Millis, at timestamp.Millis) {
			recurInTx(t, database, func(tx *sql.Tx) error {
				return setRecurrenceInTx(ctx, tx, f.ws, taskID, actorID, rule, due, at)
			})
		}
		weekly := RecurrenceRule{Frequency: FrequencyWeekly, Interval: 2, Weekdays: 0b101, Base: BaseDue}
		set(f.a, f.owner, &weekly, nil, now)
		got := recurSeriesOf(t, database, f.a)
		// a new rule is anchored on now without a due date, in the actor's zone as the profile spells it
		if got.recurrenceID == nil || got.frequency != "weekly" || got.interval != 2 || got.weekdays != 5 ||
			got.base != "due" || got.anchor != now.Int64() || got.timezone != "europe/BUDAPEST" {
			t.Fatalf("new series = %+v", got)
		}
		task, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, f.a, false)
		if err != nil || task.Recurrence == nil || task.Recurrence.Frequency != FrequencyWeekly ||
			!slices.Equal(task.Recurrence.Weekdays, []RecurrenceWeekday{"mon", "wed"}) {
			t.Fatalf("task recurrence = %+v, %v", task.Recurrence, err)
		}

		// replacing keeps the series and its anchor without a due date, and moves the anchor to the due date
		daily := RecurrenceRule{Frequency: FrequencyDaily, Interval: 3, Base: BaseCompletion}
		set(f.a, f.member, &daily, nil, now+5)
		replaced := recurSeriesOf(t, database, f.a)
		if *replaced.recurrenceID != *got.recurrenceID || replaced.frequency != "daily" || replaced.weekdays != 0 ||
			replaced.base != "completion" || replaced.anchor != now.Int64() || replaced.upAt != now.Int64()+5 ||
			replaced.timezone != "europe/BUDAPEST" {
			t.Fatalf("replaced series = %+v", replaced)
		}
		due := timestamp.FromMillis(1_900_000_000_000)
		set(f.a, f.owner, &daily, &due, now+6)
		if moved := recurSeriesOf(t, database, f.a); moved.anchor != due.Int64() {
			t.Fatalf("anchor = %d, want the due date", moved.anchor)
		}

		// an unknown zone and no zone are UTC; a new rule with a due date is anchored on it
		set(f.c, f.member, &weekly, &due, now)
		if other := recurSeriesOf(t, database, f.c); other.timezone != "UTC" || other.anchor != due.Int64() {
			t.Fatalf("series of a member without a known zone = %+v", other)
		}

		// stopping deletes the series, so every occurrence stops; stopping again is a no-op
		exec(t, database, "UPDATE tasks SET recurrence_id = $1 WHERE id = $2", *got.recurrenceID, f.d)
		set(f.a, f.owner, nil, nil, now)
		set(f.a, f.owner, nil, nil, now)
		for _, taskID := range []id.ID{f.a, f.d} {
			if stopped := recurSeriesOf(t, database, taskID); stopped.recurrenceID != nil {
				t.Fatalf("task still repeats: %+v", stopped)
			}
		}
	})
}

// recurClosedSeries makes task c a closed occurrence of a weekly series (Mondays and Wednesdays from Monday
// 2026-11-02 09:00 UTC), due 2026-11-04 09:00 after a two-day range, completed on 2026-11-04, with owner, member
// and a guest assigned, a label, a milestone, a cycle, an estimate and parent a.
func recurClosedSeries(t *testing.T, database *db.Database, f fixture) (guest, recurrenceID id.ID) {
	t.Helper()
	guest = testdb.User(t, database, "guest@example.com")
	testdb.Member(t, database, f.ws, guest, "guest")
	now := timestamp.Now()
	recurrenceID, milestone, cycle := id.New(), id.New(), id.New()
	anchor := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC).UnixMilli()
	exec(t, database, "INSERT INTO task_recurrences (id, workspace_id, frequency, interval_count, weekdays, base, "+
		"anchor_at, timezone, created_at, updated_at) VALUES ($1, $2, 'weekly', 1, 5, 'due', $3, 'UTC', $4, $5)",
		recurrenceID, f.ws, anchor, now, now)
	exec(t, database, "INSERT INTO task_milestones (id, workspace_id, project_id, name, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'v1', $4, $5)", milestone, f.ws, f.project, now, now)
	exec(t, database, "INSERT INTO task_cycles (id, workspace_id, project_id, number, starts_at, ends_at, created_at, "+
		"updated_at) VALUES ($1, $2, $3, 1, $4, $5, $6, $7)", cycle, f.ws, f.project, anchor, anchor+7*86_400_000, now, now)
	due := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC).UnixMilli()
	exec(t, database, "UPDATE tasks SET status_id = $1, recurrence_id = $2, due_start_at = $3, due_at = $4, "+
		"milestone_id = $5, cycle_id = $6, estimate = 3, priority = 'high', parent_task_id = $7 WHERE id = $8",
		f.done, recurrenceID, due-2*86_400_000, due, milestone, cycle, f.a, f.c)
	// completed_at after the status: the status triggers stamp it with the clock
	exec(t, database, "UPDATE tasks SET completed_at = $1 WHERE id = $2",
		time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC).UnixMilli(), f.c)
	exec(t, database, "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", f.c, f.label)
	for _, userID := range []id.ID{f.owner, f.member, guest} {
		exec(t, database, "INSERT INTO task_assignees (task_id, membership_id, user_id) "+
			"SELECT $1, id, user_id FROM memberships WHERE workspace_id = $2 AND user_id = $3", f.c, f.ws, userID)
	}
	return guest, recurrenceID
}

func recurSweep(t *testing.T, database *db.Database, actor automationActor) {
	t.Helper()
	recurInTx(t, database, func(tx *sql.Tx) error {
		return NewStore(database).spawnNextInTx(context.Background(), tx, actor)
	})
}

func recurNextOf(t *testing.T, database *db.Database, taskID id.ID) *id.ID {
	t.Helper()
	var next *id.ID
	if err := database.Pool().QueryRow("SELECT recurrence_next_id FROM tasks WHERE id = $1", taskID).Scan(&next); err != nil {
		t.Fatal(err)
	}
	return next
}

func recurCount(t *testing.T, database *db.Database, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := database.Pool().QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestRecurrenceSpawnsTheNextOccurrenceOnce(t *testing.T) {
	testdb.EachBackendNamed(t, recurPostgres, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		_, recurrenceID := recurClosedSeries(t, database, f)
		now := timestamp.Now()
		actor := automationActor{WorkspaceID: f.ws, ActorID: f.owner, RequestID: "recur-req", Now: now}
		recurSweep(t, database, actor)

		nextID := recurNextOf(t, database, f.c)
		if nextID == nil {
			t.Fatal("no next occurrence")
		}
		closed, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, f.c, false)
		if err != nil {
			t.Fatal(err)
		}
		next, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, *nextID, false)
		if err != nil {
			t.Fatal(err)
		}
		wantDue := time.Date(2026, 11, 9, 9, 0, 0, 0, time.UTC).UnixMilli() // the next Monday
		if next.DueAt == nil || next.DueAt.Int64() != wantDue || next.DueStartAt == nil ||
			next.DueStartAt.Int64() != wantDue-2*86_400_000 {
			t.Fatalf("next range = %v .. %v", next.DueStartAt, next.DueAt)
		}
		// the guest cannot be assigned; the open status, no cycle, the rest copied
		if !slices.Equal(next.AssigneeIDs, sortedIDs(f.owner, f.member)) || next.StatusID != f.open ||
			next.CycleID != nil || next.MilestoneID == nil || *next.MilestoneID != *closed.MilestoneID ||
			next.Estimate == nil || *next.Estimate != 3 || next.Priority != "high" || next.Title != closed.Title ||
			!slices.Equal(next.LabelIDs, []id.ID{f.label}) || next.ParentTaskID == nil || *next.ParentTaskID != f.a ||
			next.SourceURL != nil || next.CreatorID == nil || *next.CreatorID != f.owner {
			t.Fatalf("next occurrence = %+v", next)
		}
		if series := recurSeriesOf(t, database, *nextID); series.recurrenceID == nil || *series.recurrenceID != recurrenceID.String() {
			t.Fatalf("next occurrence is not in the series: %+v", series)
		}
		var actorID *id.ID
		var metadata string
		if err := database.Pool().QueryRow("SELECT actor_id, metadata_json FROM audit_events WHERE action = 'task.created' "+
			"AND resource_id = $1 AND request_id = 'recur-req'", *nextID).Scan(&actorID, &metadata); err != nil {
			t.Fatal(err)
		}
		if actorID == nil || *actorID != f.owner || metadata != `{"recurrence_of":"`+f.c.String()+`"}` {
			t.Fatalf("audit = %v %s", actorID, metadata)
		}
		// the actor is not told; the other assignee is
		if n := recurCount(t, database, "SELECT COUNT(*) FROM notifications WHERE task_id = $1 AND kind = 'task_assigned'",
			*nextID); n != 1 {
			t.Fatalf("%d notifications", n)
		}
		if n := recurCount(t, database, "SELECT COUNT(*) FROM notifications WHERE task_id = $1 AND recipient_user_id = $2",
			*nextID, f.member); n != 1 {
			t.Fatal("the member was not notified")
		}

		// idempotent: the closed occurrence has its successor
		recurSweep(t, database, actor)
		if n := recurCount(t, database, "SELECT COUNT(*) FROM tasks WHERE recurrence_id = $1", recurrenceID); n != 2 {
			t.Fatalf("%d occurrences after a second sweep", n)
		}
	})
}

func sortedIDs(ids ...id.ID) []id.ID {
	slices.SortFunc(ids, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

func TestRecurrenceSpawnWaitsForTrialRoomAndCreditsServiceAccounts(t *testing.T) {
	testdb.EachBackendNamed(t, recurPostgres, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		recurClosedSeries(t, database, f)
		full := true
		previous := hooks.EnsureTrialCapacity
		t.Cleanup(func() { hooks.EnsureTrialCapacity = previous })
		hooks.EnsureTrialCapacity = func(ctx context.Context, tx *sql.Tx, workspaceID id.ID, limit hooks.TrialLimit, added int64) error {
			if full && limit == hooks.TrialLimitTasks && added == 1 {
				return &hooks.TrialLimitReached{Limit: limit, Allowed: 1}
			}
			return nil
		}
		account := &ServiceAccount{ID: id.New(), Name: "GitHub"}
		exec(t, database, "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) "+
			"VALUES ($1, $2, $3, $4, $5)", account.ID, f.ws, account.Name, f.owner, timestamp.Now())
		actor := automationActor{WorkspaceID: f.ws, ActorID: f.owner, ServiceAccount: account, RequestID: "recur-sa",
			Now: timestamp.Now()}
		recurSweep(t, database, actor)
		if next := recurNextOf(t, database, f.c); next != nil {
			t.Fatal("a full trial spawned an occurrence")
		}
		full = false
		recurSweep(t, database, actor)
		next := recurNextOf(t, database, f.c)
		if next == nil {
			t.Fatal("the occurrence stayed pending once there was room")
		}
		var actorID *id.ID
		var metadata string
		var creatorAccount *id.ID
		if err := database.Pool().QueryRow("SELECT actor_id, metadata_json FROM audit_events WHERE resource_id = $1 "+
			"AND action = 'task.created'", *next).Scan(&actorID, &metadata); err != nil {
			t.Fatal(err)
		}
		if err := database.Pool().QueryRow("SELECT creator_service_account_id FROM tasks WHERE id = $1", *next).
			Scan(&creatorAccount); err != nil {
			t.Fatal(err)
		}
		want := `{"actor_service_account_id":"` + account.ID.String() + `","actor_service_account_name":"GitHub",` +
			`"recurrence_of":"` + f.c.String() + `"}`
		if actorID != nil || metadata != want || creatorAccount == nil || *creatorAccount != account.ID {
			t.Fatalf("audit = %v %s, creator account %v", actorID, metadata, creatorAccount)
		}
		if n := recurCount(t, database, "SELECT COUNT(*) FROM notifications WHERE task_id = $1", *next); n != 0 {
			t.Fatalf("a service account's occurrence notified %d members", n)
		}
	})
}

// Through the PATCH store path: set a rule, complete the task, and the next occurrence exists; stopping it
// leaves the next completion without a successor.
func TestRecurrenceRepeatsWhenAPatchCompletesTheTask(t *testing.T) {
	testdb.EachBackendNamed(t, recurPostgres, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		store := NewStore(database)
		due := timestamp.FromMillis(time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC).UnixMilli())
		rule := RecurrenceRule{Frequency: FrequencyDaily, Interval: 2, Base: BaseDue}
		updated, err := store.UpdateTask(ctx, f.ws, f.owner, TaskUpdate{ID: f.c, ExpectedVersion: 3, Changes: TaskChanges{
			DueAt:      httpx.Patch[timestamp.Millis]{Set: true, Value: &due},
			Recurrence: httpx.Patch[RecurrenceRule]{Set: true, Value: &rule},
		}}, "recur-set", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if updated.Task.Recurrence == nil || updated.Task.Recurrence.Interval != 2 {
			t.Fatalf("recurrence = %+v", updated.Task.Recurrence)
		}
		done := f.done
		if _, err := store.UpdateTask(ctx, f.ws, f.owner, TaskUpdate{ID: f.c, ExpectedVersion: updated.Task.Version,
			Changes: TaskChanges{StatusID: &done}}, "recur-done", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		nextID := recurNextOf(t, database, f.c)
		if nextID == nil {
			t.Fatal("completing a repeating task spawned nothing")
		}
		next, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, *nextID, false)
		if err != nil {
			t.Fatal(err)
		}
		// every two days from Nov 2 09:00 UTC, after today
		today := dateOf(time.Now().UTC())
		nextDay := dateOf(next.DueAt.Time())
		if next.Recurrence == nil || next.StatusID != f.open || !nextDay.After(today) ||
			daysBetween(dateOf(due.Time()), nextDay)%2 != 0 || next.DueAt.Time().Hour() != 9 {
			t.Fatalf("next occurrence due %v, recurrence %+v", next.DueAt, next.Recurrence)
		}

		if _, err := store.UpdateTask(ctx, f.ws, f.owner, TaskUpdate{ID: *nextID, ExpectedVersion: next.Version,
			Changes: TaskChanges{Recurrence: httpx.Patch[RecurrenceRule]{Set: true}}}, "recur-stop", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		stopped, err := taskInTx(ctx, database.Pool(), database.Backend(), access.ScopeAll, f.ws, f.c, false)
		if err != nil || stopped.Recurrence != nil {
			t.Fatalf("the closed occurrence still repeats: %+v %v", stopped.Recurrence, err)
		}
	})
}
