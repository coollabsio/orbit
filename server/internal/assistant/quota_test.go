package assistant

import (
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var december = time.Date(2026, time.December, 18, 10, 0, 0, 0, time.UTC)

// quotaHarness is a harness on 18 December with these instance limits; each run answers with one line.
func quotaHarness(t *testing.T, database *db.Database, user, workspace *int64) *harness {
	t.Helper()
	h := newHarness(t, database, 0)
	h.runner.now = func() time.Time { return december }
	in := InstanceInput{Model: ModelInput{Provider: "anthropic", Model: "claude-x"}, UserRunsPerMonth: httpx.Patch[int64]{Set: true, Value: user},
		WorkspaceRunsPerMonth: httpx.Patch[int64]{Set: true, Value: workspace}}
	if _, err := h.runner.settings.SaveInstance(h.ctx, in); err != nil {
		t.Fatal(err)
	}
	return h
}

// startAs starts a run in a new conversation of user and waits for it; err is Start's.
func (h *harness) startAs(user id.ID) error {
	h.t.Helper()
	conv, err := h.store.CreateConversation(h.ctx, h.f.ws, user, DefaultTitle)
	if err != nil {
		h.t.Fatal(err)
	}
	h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Done."})
	_, err = h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: user, ConversationID: conv.ID,
		Message: userMessage("Hi"), Trigger: OriginPanel})
	h.runner.Wait()
	return err
}

func TestQuotaRefusesRunPastUserLimit(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, ptr(int64(2)), nil)
		for range 2 {
			if err := h.startAs(h.f.owner); err != nil {
				t.Fatal(err)
			}
		}
		calls := len(h.stepRequests())
		err := h.startAs(h.f.owner)
		var refused *QuotaError
		if !errors.As(err, &refused) || refused.Quota.Scope != QuotaUser ||
			refused.Error() != "You used your 2 assistant messages for December. Resets on January 1." {
			t.Fatalf("third run: %v", err)
		}
		if len(h.stepRequests()) != calls {
			t.Fatal("a refused run called the model")
		}
		// another member has their own count
		if err := h.startAs(h.f.member); err != nil {
			t.Fatalf("member: %v", err)
		}
		// a new month starts again
		h.runner.now = func() time.Time { return time.Date(2027, time.January, 1, 0, 0, 1, 0, time.UTC) }
		if err := h.startAs(h.f.owner); err != nil {
			t.Fatalf("January: %v", err)
		}
	})
}

func TestQuotaRefusesPastWorkspaceLimit(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, ptr(int64(10)), ptr(int64(1)))
		if err := h.startAs(h.f.owner); err != nil {
			t.Fatal(err)
		}
		err := h.startAs(h.f.member)
		var refused *QuotaError
		if !errors.As(err, &refused) || refused.Quota.Scope != QuotaWorkspace ||
			refused.Error() != "This workspace used its 1 assistant message for December. Resets on January 1." {
			t.Fatalf("member: %v", err)
		}
		if got := runError(err); got.(*httpx.Error).Status != http.StatusTooManyRequests || got.(*httpx.Error).Code != "assistant_quota" {
			t.Fatalf("problem = %+v", got)
		}
	})
}

func TestWorkspaceKeyIsUnlimited(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, ptr(int64(1)), ptr(int64(1)))
		if _, err := h.runner.settings.SaveWorkspace(h.ctx, h.f.ws, WorkspaceInput{Enabled: true, Override: &ModelInput{
			Provider: "anthropic", Model: "claude-own", APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk-own")}}}); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if err := h.startAs(h.f.owner); err != nil {
				t.Fatal(err)
			}
		}
		if q, err := h.runner.settings.Quota(h.ctx, h.f.ws, h.f.owner, december); err != nil || q != nil {
			t.Fatalf("quota = %+v, %v", q, err)
		}
	})
}

func TestQuotaOverride(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, nil, ptr(int64(1)))
		if err := h.runner.settings.SetWorkspaceLimit(h.ctx, h.f.ws, ptr(int64(2))); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := h.startAs(h.f.owner); err != nil {
				t.Fatal(err)
			}
		}
		var refused *QuotaError
		if err := h.startAs(h.f.owner); !errors.As(err, &refused) || refused.Quota.Limit != 2 {
			t.Fatalf("past the override: %v", err)
		}
		var bad *InvalidError
		if err := h.runner.settings.SetWorkspaceLimit(h.ctx, h.f.ws, ptr(int64(-1))); !errors.As(err, &bad) {
			t.Fatalf("negative override: %v", err)
		}
		// cleared: the instance limit again
		if err := h.runner.settings.SetWorkspaceLimit(h.ctx, h.f.ws, nil); err != nil {
			t.Fatal(err)
		}
		q, err := h.runner.settings.Quota(h.ctx, h.f.ws, h.f.owner, december)
		if err != nil || q == nil || q.Limit != 1 || q.Used != 2 || q.Scope != QuotaWorkspace ||
			q.ResetsAt != time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC).UnixMilli() {
			t.Fatalf("quota = %+v, %v", q, err)
		}
		// the switch and the model of the workspace stay
		if s, err := h.runner.settings.Workspace(h.ctx, h.f.ws); err != nil || !s.Enabled || !s.UseInstance {
			t.Fatalf("workspace = %+v, %v", s, err)
		}
	})
}

func TestUsageThisMonth(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, ptr(int64(100)), nil)
		h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Done.", Usage: model.Usage{Input: 100, Output: 20}})
		if err := h.startAs(h.f.member); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := h.startAs(h.f.owner); err != nil {
				t.Fatal(err)
			}
		}
		// last month's run does not count
		if _, err := database.Pool().ExecContext(h.ctx, "UPDATE assistant_quota_runs SET started_at = $1 WHERE run_id = (SELECT run_id "+
			"FROM assistant_quota_runs WHERE user_id = $2 ORDER BY started_at LIMIT 1)",
			time.Date(2026, time.November, 30, 23, 0, 0, 0, time.UTC).UnixMilli(), h.f.owner); err != nil {
			t.Fatal(err)
		}
		usage, err := h.runner.settings.Usage(h.ctx, h.f.ws, december)
		if err != nil {
			t.Fatal(err)
		}
		if usage.Runs != 2 || usage.UserLimit == nil || *usage.UserLimit != 100 || usage.WorkspaceLimit != nil ||
			usage.MonthStart != time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC).UnixMilli() || len(usage.Members) != 2 {
			t.Fatalf("usage = %+v", usage)
		}
		for _, m := range usage.Members {
			if m.Runs != 1 || m.DisplayName == "" {
				t.Fatalf("member = %+v", m)
			}
			if m.UserID == h.f.member && (m.InputTokens != 100 || m.OutputTokens != 20) {
				t.Fatalf("member tokens = %+v", m)
			}
		}
	})
}

func TestQuotaRoutes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, ptr(int64(10)), nil)
		if err := h.startAs(h.f.owner); err != nil {
			t.Fatal(err)
		}
		router := httpx.NewRouter()
		RegisterSettings(router, session.NewAuthenticator(database, session.SecureCookies()), h.runner.settings)
		owner, member := testdb.Session(t, database, h.f.owner), testdb.Session(t, database, h.f.member)
		ws := "/api/v1/workspaces/" + h.f.ws.String() + "/assistant"
		h.runner.settings.now = func() time.Time { return december }

		status, got := call(t, router, member, "GET", ws+"/status", "")
		quota, _ := got["quota"].(map[string]any)
		if status != http.StatusOK || quota["used"] != float64(0) || quota["limit"] != float64(10) || quota["scope"] != "user" {
			t.Fatalf("member status: %d %v", status, got)
		}
		if status, _ := call(t, router, member, "GET", ws+"/usage", ""); status != http.StatusForbidden {
			t.Fatalf("member usage: %d", status)
		}
		status, got = call(t, router, owner, "GET", ws+"/usage", "")
		if status != http.StatusOK || got["runs"] != float64(1) || got["can_override"] != false {
			t.Fatalf("owner usage: %d %v", status, got)
		}
		override := "/api/v1/admin/assistant/workspaces/" + h.f.ws.String()
		if status, _ := call(t, router, owner, "PUT", override, `{"runs_per_month_override":50}`); status != http.StatusForbidden {
			t.Fatalf("owner override: %d", status)
		}
		makeInstallationAdmin(t, database, h.f.owner)
		if status, got := call(t, router, owner, "PUT", override, `{"runs_per_month_override":50}`); status != http.StatusOK ||
			got["runs_per_month_override"] != float64(50) {
			t.Fatalf("admin override: %d %v", status, got)
		}
		status, got = call(t, router, owner, "GET", ws+"/usage", "")
		if status != http.StatusOK || got["can_override"] != true || got["override"] != float64(50) || got["workspace_limit"] != float64(50) {
			t.Fatalf("usage after override: %d %v", status, got)
		}
		if status, _ := call(t, router, owner, "PUT", override, `{"runs_per_month_override":-3}`); status != http.StatusUnprocessableEntity {
			t.Fatalf("negative override: %d", status)
		}
	})
}

func TestAdminListsWorkspaceLimits(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, nil, ptr(int64(10)))
		if err := h.startAs(h.f.owner); err != nil {
			t.Fatal(err)
		}
		router := httpx.NewRouter()
		RegisterSettings(router, session.NewAuthenticator(database, session.SecureCookies()), h.runner.settings)
		h.runner.settings.now = func() time.Time { return december }
		owner := testdb.Session(t, database, h.f.owner)
		const list = "/api/v1/admin/assistant/workspaces"
		if status, _ := call(t, router, owner, "GET", list, ""); status != http.StatusForbidden {
			t.Fatalf("a workspace owner listed every workspace: %d", status)
		}
		makeInstallationAdmin(t, database, h.f.owner)
		if status, _ := call(t, router, owner, "PUT", list+"/"+h.f.ws.String(), `{"runs_per_month_override":50}`); status != http.StatusOK {
			t.Fatalf("override: %d", status)
		}
		status, got := call(t, router, owner, "GET", list, "")
		items, _ := got["items"].([]any)
		if status != http.StatusOK || len(items) == 0 {
			t.Fatalf("list: %d %v", status, got)
		}
		first, _ := items[0].(map[string]any)
		if first["workspace_id"] != h.f.ws.String() || first["workspace_name"] == "" || first["used"] != float64(1) ||
			first["runs_per_month_override"] != float64(50) {
			t.Fatalf("the busiest workspace first, with its use and override: %v", first)
		}
	})
}

func TestQuotaOfZeroSaysThereAreNoMessages(t *testing.T) {
	january := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for scope, want := range map[string]string{
		QuotaUser:      "You have no assistant messages for December. Resets on January 1.",
		QuotaWorkspace: "This workspace has no assistant messages for December. Resets on January 1.",
	} {
		if got := (&QuotaError{Quota: Quota{Limit: 0, Scope: scope, ResetsAt: january}}).Error(); got != want {
			t.Errorf("%s: %q", scope, got)
		}
	}
}

func TestQuotaHoldsWhenRunsStartTogether(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, nil, ptr(int64(2)))
		const starts = 8
		convs := make([]id.ID, starts)
		for i := range convs {
			conv, err := h.store.CreateConversation(h.ctx, h.f.ws, h.f.owner, DefaultTitle)
			if err != nil {
				t.Fatal(err)
			}
			convs[i] = conv.ID
			h.fake.Steps = append(h.fake.Steps, model.FakeStep{Text: "Done."})
		}
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			started int
		)
		for _, conv := range convs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := h.runner.Start(h.ctx, StartInput{WorkspaceID: h.f.ws, UserID: h.f.owner, ConversationID: conv,
					Message: userMessage("Hi"), Trigger: OriginPanel})
				var refused *QuotaError
				if err != nil && !errors.As(err, &refused) {
					t.Error(err)
				}
				if err == nil {
					mu.Lock()
					started++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		h.runner.Wait()
		if started != 2 {
			t.Fatalf("%d runs started past a limit of 2", started)
		}
	})
}

// A run counts for the month even after its conversation is gone: deleting conversations (or a member removed and
// invited again) does not give the messages back.
func TestQuotaCountsRunsOfDeletedConversations(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := quotaHarness(t, database, ptr(int64(1)), nil)
		if err := h.startAs(h.f.owner); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Pool().ExecContext(h.ctx, "DELETE FROM assistant_conversations WHERE user_id = $1", h.f.owner); err != nil {
			t.Fatal(err)
		}
		var refused *QuotaError
		if err := h.startAs(h.f.owner); !errors.As(err, &refused) || refused.Quota.Scope != QuotaUser {
			t.Fatalf("second run after the delete: %v", err)
		}
		usage, err := h.runner.settings.Usage(h.ctx, h.f.ws, december)
		if err != nil {
			t.Fatal(err)
		}
		if usage.Runs != 1 {
			t.Errorf("usage runs = %d, want 1", usage.Runs)
		}
	})
}
