// Package asanafake is a stateful fake of Asana's REST API and file host, with the fixtures of
// the Asana import API tests. The Asana tests run against it, and the importmock tool serves it for live checks.
package asanafake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

func New(base string) *Fake { return &Fake{Base: base, hits: map[string]int{}} }

// InterruptOn calls stop when the next /tasks/401/stories request arrives (a shutdown mid-import).
func (f *Fake) InterruptOn(stop func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupt = stop
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

const Token = "2/1200/1234:good"

var PNG = []byte("\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01" +
	"\x08\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01" +
	"\x27\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82")

type Fake struct {
	// Base is the fake's URL; task notes and attachments link under it.
	Base    string
	Revoked atomic.Bool
	mu      sync.Mutex
	hits    map[string]int
	// interrupt is called when /tasks/401/stories is requested (simulates a shutdown mid-import).
	interrupt func()
}

func (f *Fake) Hits(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

type object = map[string]any

func task(gid, name, projectGID, projectName string, section []string) object {
	var sectionValue any
	if section != nil {
		sectionValue = object{"gid": section[0], "name": section[1]}
	}
	return object{
		"gid": gid, "name": name, "notes": "", "html_notes": "<body></body>", "completed": false,
		"completed_at": nil, "due_on": nil, "due_at": nil, "start_on": nil, "start_at": nil,
		"permalink_url": "https://app.asana.com/0/" + projectGID + "/" + gid,
		"assignee":      nil, "tags": []any{}, "custom_fields": []any{}, "num_subtasks": 0,
		"memberships": []any{object{"project": object{"gid": projectGID, "name": projectName}, "section": sectionValue}},
	}
}

func Tasks() map[string]object {
	design := task("400", "Design homepage", "200", "Website Launch", []string{"300", "To do"})
	design["html_notes"] = "<body>Make it <strong>pop</strong></body>"
	design["assignee"] = object{"gid": "7", "name": "Member", "email": "MEMBER@example.com"}
	design["tags"] = []any{object{"gid": "800", "name": "design"}}
	design["custom_fields"] = []any{
		object{"gid": "1", "name": "Priority", "display_value": "High", "enum_value": object{"gid": "2", "name": "High"}},
		object{"gid": "3", "name": "Effort", "display_value": "3", "enum_value": nil},
		object{"gid": "4", "name": "Empty", "display_value": nil, "enum_value": nil},
	}
	design["memberships"] = append(design["memberships"].([]any),
		object{"project": object{"gid": "201", "name": "Ops"}, "section": object{"gid": "310", "name": "Backlog"}})
	design["due_on"] = "1970-01-11"
	design["start_on"] = "1970-01-02"
	design["num_subtasks"] = 1

	ship := task("401", "Ship it", "200", "Website Launch", []string{"301", "In Progress"})
	ship["html_notes"] = nil
	ship["notes"] = "Plain notes"
	ship["completed"] = true
	ship["completed_at"] = "1970-01-01T00:01:40.000Z"
	ship["assignee"] = object{"gid": "8", "name": "Ghost", "email": "ghost@elsewhere.example"}
	ship["tags"] = []any{object{"gid": "801", "name": "Design"}}
	// Start after the end: the start is dropped.
	ship["due_at"] = "1970-01-01T00:00:10.000Z"
	ship["start_at"] = "1970-01-01T00:00:20.000Z"

	colors := task("402", "Pick colors", "200", "Website Launch", nil)
	colors["memberships"] = []any{}
	colors["completed"] = true

	ops := task("410", "Ops task", "201", "Ops", []string{"310", "Backlog"})
	return map[string]object{"400": design, "401": ship, "402": colors, "410": ops}
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, body any) {
		encoded, _ := json.Marshal(body)
		writeJSON(w, status, string(encoded))
	}
	list := func(data ...any) {
		if data == nil {
			data = []any{}
		}
		reply(http.StatusOK, object{"data": data, "next_page": nil})
	}
	fail := func(status int, message string) {
		reply(status, object{"errors": []any{object{"message": message}}})
	}
	if strings.HasPrefix(r.URL.Path, "/files/") {
		w.Header().Set("Content-Type", "image/png")
		w.Write(PNG)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/api/1.0")
	if !ok {
		fail(http.StatusNotFound, "unknown")
		return
	}
	f.mu.Lock()
	f.hits[path]++
	f.mu.Unlock()
	if f.Revoked.Load() || r.Header.Get("Authorization") != "Bearer "+Token {
		fail(http.StatusUnauthorized, "Not Authorized")
		return
	}
	query := r.URL.Query()
	if limit := query.Get("limit"); limit != "" && limit != "100" {
		panic("limit " + limit)
	}
	all := Tasks()
	pick := func(gids ...string) []any {
		var out []any
		for _, gid := range gids {
			out = append(out, all[gid])
		}
		return out
	}
	switch {
	case path == "/users/me":
		reply(http.StatusOK, object{"data": object{"gid": "7", "name": "Ada Asana", "email": "ada@example.com"}})
	case path == "/workspaces":
		list(object{"gid": "100", "name": "Acme"})
	case path == "/projects":
		if query.Get("workspace") != "100" {
			panic("workspace " + query.Get("workspace"))
		}
		list(object{"gid": "201", "name": "Ops", "archived": false, "team": object{"gid": "900", "name": "Eng"}},
			object{"gid": "200", "name": "Website Launch", "archived": false, "team": object{"gid": "900", "name": "Eng"}},
			object{"gid": "202", "name": "Old", "archived": true, "team": nil})
	case path == "/projects/200/sections":
		list(object{"gid": "300", "name": "To do"}, object{"gid": "301", "name": "In Progress"},
			object{"gid": "302", "name": "done"})
	case path == "/projects/201/sections":
		list(object{"gid": "310", "name": "Backlog"})
	case path == "/projects/200/tasks":
		list(pick("400", "401")...)
	case path == "/projects/201/tasks":
		list(pick("400", "410")...)
	case path == "/tasks/400/subtasks":
		list(pick("402")...)
	case path == "/tasks/400/stories":
		list(object{"type": "system", "resource_subtype": "assigned", "text": "assigned to Member",
			"created_at": "2024-05-01T09:00:00.000Z", "created_by": object{"gid": "9", "name": "Grace"}},
			object{"type": "comment", "resource_subtype": "comment_added", "text": "Looks great",
				"html_text":  "<body>Looks <em>great</em></body>",
				"created_at": "2024-05-01T09:30:00.000Z", "created_by": object{"gid": "9", "name": "Grace"}})
	case path == "/tasks/401/stories":
		f.mu.Lock()
		interrupt := f.interrupt
		f.interrupt = nil
		f.mu.Unlock()
		if interrupt != nil {
			interrupt()
		}
		list(object{"type": "comment", "resource_subtype": "comment_added", "text": "Shipped!\nThanks",
			"created_at": "2024-05-02T10:00:00.000Z", "created_by": object{"gid": "7", "name": "Ada Asana"}})
	case path == "/tasks/402/stories" || path == "/tasks/410/stories":
		list()
	case path == "/attachments":
		if query.Get("parent") != "400" {
			list()
			return
		}
		list(object{"gid": "500", "name": "mock.png", "resource_subtype": "asana", "size": len(PNG),
			"view_url": nil, "permanent_url": "https://app.asana.com/app/asana/-/get_asset?asset_id=500"},
			object{"gid": "501", "name": "Spec", "resource_subtype": "gdrive", "size": nil,
				"view_url": "https://drive.google.com/file/d/1", "permanent_url": nil})
	case path == "/attachments/500":
		reply(http.StatusOK, object{"data": object{"gid": "500", "name": "mock.png", "resource_subtype": "asana",
			"size": len(PNG), "download_url": f.Base + "/files/mock.png?X-Amz-Expires=120"}})
	case path == "/tasks/400/time_tracking_entries":
		if !strings.Contains(query.Get("opt_fields"), "duration_minutes") {
			panic("opt_fields " + query.Get("opt_fields"))
		}
		list(
			// Grace has no Orbit account: the importer's, with her name above the note.
			object{"gid": "600", "duration_minutes": 90, "entered_on": "2024-05-01",
				"created_at": "2024-05-01T18:00:00.000Z", "created_by": object{"gid": "9", "name": "Grace"},
				"description": "Wireframes", "billable_status": "billable"},
			// Logged by Ada for Member, who has an account (matched by email).
			object{"gid": "601", "duration_minutes": 30, "entered_on": "2024-05-02",
				"created_at": "2024-05-02T08:00:00.000Z",
				"assignee":   object{"gid": "7", "name": "Member", "email": "MEMBER@example.com"},
				"created_by": object{"gid": "1", "name": "Ada Asana"}, "description": nil,
				"billable_status": "nonBillable"},
			// Orbit cannot hold these.
			object{"gid": "602", "duration_minutes": 0, "entered_on": "2024-05-02"},
			object{"gid": "603", "duration_minutes": 1441, "entered_on": "2024-05-02"},
			object{"gid": "604", "duration_minutes": 10, "entered_on": "2024-13-40"})
	case path == "/tasks/410/time_tracking_entries":
		fail(http.StatusPaymentRequired, "Time tracking needs a paid plan")
	case strings.HasSuffix(path, "/time_tracking_entries"):
		list()
	case path == "/tasks/401/dependencies":
		list(object{"gid": "400", "name": "Design homepage"})
	case path == "/tasks/410/dependencies":
		fail(http.StatusPaymentRequired, "Premium feature")
	case strings.HasSuffix(path, "/dependencies"):
		list()
	default:
		fail(http.StatusNotFound, "unknown")
	}
}
