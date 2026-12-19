package assistant

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func automationBase(h *harness) string {
	return "/api/v1/workspaces/" + h.f.ws.String() + "/assistant/automations"
}

func decodeAutomation(t *testing.T, body []byte) Automation {
	t.Helper()
	var a Automation
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatalf("not an automation: %s", body)
	}
	return a
}

func TestAutomationCrud(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		router, owner := routes(database, h.runner), testdb.Session(t, database, h.f.owner)
		base := automationBase(h)
		created := send(t, router, owner, "POST", base, `{"name":"  Weekly summary ","instruction":"Summarize my week",`+
			`"schedule":"0 9 * * 1","timezone":"Europe/Berlin"}`)
		if created.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", created.Code, created.Body)
		}
		a := decodeAutomation(t, created.Body.Bytes())
		if a.Name != "Weekly summary" || !a.Enabled || a.ScheduleText != "Mondays at 9:00 (Berlin time)" || a.NextRunAt == nil {
			t.Fatalf("created = %+v", a)
		}
		next := time.UnixMilli(*a.NextRunAt).In(mustZone(t, "Europe/Berlin"))
		if next.Weekday() != time.Monday || next.Hour() != 9 || next.Minute() != 0 || !next.After(time.Now()) {
			t.Fatalf("next run = %v", next)
		}

		changed := send(t, router, owner, "PATCH", base+"/"+a.ID.String(), `{"enabled":false}`)
		if changed.Code != http.StatusOK {
			t.Fatalf("pause: %d %s", changed.Code, changed.Body)
		}
		if paused := decodeAutomation(t, changed.Body.Bytes()); paused.Enabled || paused.NextRunAt != nil ||
			paused.Instruction != "Summarize my week" {
			t.Fatalf("paused = %+v", paused)
		}
		changed = send(t, router, owner, "PATCH", base+"/"+a.ID.String(),
			`{"enabled":true,"schedule":"30 17 * * 1-5","timezone":"UTC","instruction":"List what is due tomorrow"}`)
		resumed := decodeAutomation(t, changed.Body.Bytes())
		if changed.Code != http.StatusOK || !resumed.Enabled || resumed.NextRunAt == nil ||
			resumed.ScheduleText != "Weekdays at 17:30 (UTC)" || resumed.Instruction != "List what is due tomorrow" {
			t.Fatalf("resume: %d %+v", changed.Code, resumed)
		}

		listed := send(t, router, owner, "GET", base, "")
		var page struct {
			Automations []Automation `json:"automations"`
			Limit       int          `json:"limit"`
		}
		if err := json.Unmarshal(listed.Body.Bytes(), &page); err != nil || len(page.Automations) != 1 || page.Limit != 20 {
			t.Fatalf("list: %d %s", listed.Code, listed.Body)
		}
		if response := send(t, router, owner, "DELETE", base+"/"+a.ID.String(), ""); response.Code != http.StatusNoContent {
			t.Fatalf("delete: %d %s", response.Code, response.Body)
		}
		if response := send(t, router, owner, "PATCH", base+"/"+a.ID.String(), `{"enabled":true}`); response.Code != http.StatusNotFound {
			t.Fatalf("patch after delete: %d", response.Code)
		}
	})
}

func TestAutomationIsPrivateToItsOwner(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		router, owner := routes(database, h.runner), testdb.Session(t, database, h.f.owner)
		created := send(t, router, owner, "POST", automationBase(h),
			`{"name":"Mine","instruction":"Do it","schedule":"0 9 * * *","timezone":"UTC"}`)
		a := decodeAutomation(t, created.Body.Bytes())
		other := testdb.Session(t, database, h.f.member)
		for _, request := range []struct{ method, suffix string }{{"PATCH", ""}, {"DELETE", ""}, {"POST", "/run"}, {"GET", "/runs"}} {
			if response := send(t, router, other, request.method, automationBase(h)+"/"+a.ID.String()+request.suffix,
				`{"name":"Theirs"}`); response.Code != http.StatusNotFound {
				t.Fatalf("another member %s %s: %d", request.method, request.suffix, response.Code)
			}
		}
		listed := send(t, router, other, "GET", automationBase(h), "")
		if !strings.Contains(listed.Body.String(), `"automations":[]`) {
			t.Fatalf("another member lists %s", listed.Body)
		}
		guest := testdb.Session(t, database, h.f.guest)
		if response := send(t, router, guest, "GET", automationBase(h), ""); response.Code != http.StatusForbidden {
			t.Fatalf("guest: %d", response.Code)
		}
	})
}

func TestAutomationRejectsBadInput(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		router, owner := routes(database, h.runner), testdb.Session(t, database, h.f.owner)
		for _, body := range []string{
			`{"name":"Often","instruction":"x","schedule":"*/15 * * * *","timezone":"UTC"}`,
			`{"name":"Zone","instruction":"x","schedule":"0 9 * * *","timezone":"Mars/Olympus"}`,
			`{"name":"Zone","instruction":"x","schedule":"0 9 * * *","timezone":""}`,
			`{"name":"Never","instruction":"x","schedule":"0 9 31 2 *","timezone":"UTC"}`,
			`{"name":" ","instruction":"x","schedule":"0 9 * * *","timezone":"UTC"}`,
			`{"name":"Long","instruction":"` + strings.Repeat("x", 2001) + `","schedule":"0 9 * * *","timezone":"UTC"}`,
			`{"name":"` + strings.Repeat("n", 81) + `","instruction":"x","schedule":"0 9 * * *","timezone":"UTC"}`,
		} {
			response := send(t, router, owner, "POST", automationBase(h), body)
			if response.Code != http.StatusUnprocessableEntity || problemCode(t, response) != "assistant_automation_invalid" {
				t.Errorf("%.60s: %d %s", body, response.Code, response.Body)
			}
		}
	})
}

func TestAutomationLimit(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		h := newHarness(t, database, 0)
		router, owner := routes(database, h.runner), testdb.Session(t, database, h.f.owner)
		for i := range maxAutomations {
			response := send(t, router, owner, "POST", automationBase(h),
				fmt.Sprintf(`{"name":"A%d","instruction":"x","schedule":"0 9 * * *","timezone":"UTC"}`, i))
			if response.Code != http.StatusCreated {
				t.Fatalf("automation %d: %d %s", i, response.Code, response.Body)
			}
		}
		response := send(t, router, owner, "POST", automationBase(h),
			`{"name":"One more","instruction":"x","schedule":"0 9 * * *","timezone":"UTC"}`)
		if response.Code != http.StatusConflict || problemCode(t, response) != "assistant_automation_limit" {
			t.Fatalf("over the limit: %d %s", response.Code, response.Body)
		}
	})
}
