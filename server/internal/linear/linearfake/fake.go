// Package linearfake is a stateful fake of Linear's GraphQL API and file host, with the fixtures of
// the import API tests. The Linear tests run against it, and the importmock tool serves it for live checks.
package linearfake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

// Key is the API key the fake accepts.
const Key = "lin_api_good"

// PNG is the image /uploads/shot serves.
var PNG = []byte("\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01" +
	"\x08\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01" +
	"\x27\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82")

// Notes is the second file, /uploads/diagram; not an image.
var Notes = []byte("diagram notes")

type object = map[string]any

// Fake serves POST /graphql and GET /uploads/{shot,diagram,gone}.
type Fake struct {
	// Base is the URL the fake's uploads are linked under (descriptions and comments point there).
	Base    string
	Revoked atomic.Bool
	// RateLimitStates answers the first states query with a RATELIMITED error.
	RateLimitStates atomic.Bool
	// RateLimitIssues answers every issues query with a RATELIMITED error asking for an hour's wait.
	RateLimitIssues atomic.Bool
	// Paged serves the Engineering issues in two pages, a sub-issue on the first and its parent on the second.
	Paged atomic.Bool
	// RateLimitPageTwo answers the second page of issues with an hour's RATELIMITED error.
	RateLimitPageTwo atomic.Bool

	mu   sync.Mutex
	hits map[string]int
	// interrupt runs (once) when /uploads/diagram is requested: a shutdown mid-import.
	interrupt func()
}

func New(base string) *Fake { return &Fake{Base: base, hits: map[string]int{}} }

func (f *Fake) Hits(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[name]
}

func (f *Fake) hit(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[name]++
}

// InterruptOnDiagram calls stop once, when the next /uploads/diagram request arrives.
func (f *Fake) InterruptOnDiagram(stop func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupt = stop
}

func page(nodes []any) object {
	if nodes == nil {
		nodes = []any{}
	}
	return object{"nodes": nodes, "pageInfo": object{"hasNextPage": false, "endCursor": nil}}
}

func pageBefore(nodes []any, next string) object {
	return object{"nodes": nodes, "pageInfo": object{"hasNextPage": true, "endCursor": next}}
}

func issue(id, identifier, title, state string) object {
	return object{
		"id": id, "identifier": identifier, "title": title, "description": nil, "priority": 0,
		"url": "https://linear.app/acme/issue/" + identifier, "dueDate": nil,
		"completedAt": nil, "canceledAt": nil, "createdAt": "2024-05-01T08:00:00.000Z",
		"archivedAt": nil, "estimate": nil, "slaBreachesAt": nil, "trashed": false,
		"state": object{"id": state}, "assignee": nil, "parent": nil, "project": nil, "cycle": nil,
		"projectMilestone": nil, "labels": page(nil), "relations": page(nil),
		"attachments": page(nil), "comments": page(nil),
	}
}

func relation(id, kind, related string) object {
	return object{"id": id, "type": kind, "relatedIssue": object{"id": related}}
}

// EngIssues is the Engineering team: ENG-1 … ENG-6 (ENG-6 is trashed).
func EngIssues(base string) []any {
	design := issue("i1", "ENG-1", "Design homepage", "s-review")
	design["description"] = fmt.Sprintf("Make it **pop**\n\n![shot.png](%s/uploads/shot)", base)
	design["priority"] = 2
	design["dueDate"] = "1970-01-11"
	design["assignee"] = object{"id": "u2", "name": "Member", "displayName": "member", "email": "MEMBER@example.com"}
	design["labels"] = page([]any{
		object{"id": "l1", "name": "Bug", "parent": object{"name": "Type"}},
		object{"id": "l2", "name": "design", "parent": nil},
	})
	design["project"] = object{"name": "Launch"}
	cycle := func() object {
		return object{"id": "cy3", "number": 3, "name": "Sprint 3",
			"startsAt": "1970-01-05T00:00:00.000Z", "endsAt": "1970-01-19T00:00:00.000Z"}
	}
	milestone := func() object {
		return object{"id": "m1", "name": "Beta", "description": "First beta",
			"targetDate": "1970-01-21", "project": object{"name": "Launch"}}
	}
	design["cycle"] = cycle()
	design["projectMilestone"] = milestone()
	design["estimate"] = 3
	design["attachments"] = page([]any{
		object{"id": "a1", "title": "PR #12", "url": "https://github.com/acme/web/pull/12"},
	})
	design["comments"] = page([]any{
		object{"id": "c2", "body": fmt.Sprintf("Thanks ![d](%s/uploads/diagram)", base),
			"createdAt": "2024-05-01T10:00:00.000Z", "user": nil,
			"botActor": object{"name": "GitHub"}, "externalUser": nil, "parent": object{"id": "c1"}},
		object{"id": "c1", "body": fmt.Sprintf("Looks great, see [old](%s/uploads/gone)", base),
			"createdAt": "2024-05-01T09:30:00.000Z",
			"user":      object{"id": "u3", "name": "Grace Hopper", "displayName": "Grace", "email": "grace@elsewhere.example"},
			"botActor":  nil, "externalUser": nil, "parent": nil},
	})
	design["relations"] = page([]any{relation("r1", "blocks", "i2"), relation("r2", "related", "i3")})

	ship := issue("i2", "ENG-2", "Ship it", "s-done")
	ship["priority"] = 1
	ship["completedAt"] = "1970-01-01T00:01:40.000Z"
	ship["assignee"] = object{"id": "u4", "name": "Ghost", "displayName": "ghost", "email": "ghost@elsewhere.example"}
	// The same pair as r1: Orbit keeps one relation per pair.
	ship["relations"] = page([]any{relation("r3", "related", "i1")})
	ship["cycle"] = cycle()
	ship["projectMilestone"] = milestone()
	ship["estimate"] = 2.5

	sub := issue("i3", "ENG-3", "Sub task", "s-todo")
	sub["parent"] = object{"id": "i1", "identifier": "ENG-1"}
	// Overlaps cycle 3: the task gets no cycle and the description names it.
	sub["cycle"] = object{"id": "cy4", "number": 4, "name": nil,
		"startsAt": "1970-01-10T00:00:00.000Z", "endsAt": "1970-01-24T00:00:00.000Z"}
	// A task duplicates at most one other task.
	sub["relations"] = page([]any{relation("r4", "duplicate", "i4"), relation("r5", "duplicate", "i5")})

	original := issue("i4", "ENG-4", "Original", "s-backlog")
	original["relations"] = page([]any{relation("r6", "similar", "i1"), relation("r7", "blocks", "o1")})

	other := issue("i5", "ENG-5", "Another original", "s-dup")
	trashed := issue("i6", "ENG-6", "Deleted", "s-todo")
	trashed["trashed"] = true
	return []any{design, ship, sub, original, other, trashed}
}

// OpsIssues is the Ops team: OPS-1, a sub-issue of ENG-1.
func OpsIssues() []any {
	child := issue("o1", "OPS-1", "Ops child", "o-todo")
	child["parent"] = object{"id": "i1", "identifier": "ENG-1"}
	return []any{child}
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func graphqlError(w http.ResponseWriter, status int, code, message, retryAfter string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	reply(w, status, object{"errors": []any{object{"message": message, "extensions": object{"code": code}}}})
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	authorized := !f.Revoked.Load() && r.Header.Get("Authorization") == Key
	if name, ok := strings.CutPrefix(r.URL.Path, "/uploads/"); ok {
		f.hit("upload " + name)
		if !authorized {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if name == "diagram" {
			f.mu.Lock()
			stop := f.interrupt
			f.interrupt = nil
			f.mu.Unlock()
			if stop != nil {
				stop()
			}
		}
		switch name {
		case "shot":
			w.Header().Set("Content-Type", "image/png")
			w.Write(PNG)
		case "diagram":
			w.Header().Set("Content-Type", "text/plain")
			w.Write(Notes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
		http.NotFound(w, r)
		return
	}
	if !authorized {
		graphqlError(w, http.StatusBadRequest, "AUTHENTICATION_ERROR", "Authentication required, not authenticated", "")
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Query     string `json:"query"`
		Variables struct {
			ID    string  `json:"id"`
			After *string `json:"after"`
		} `json:"variables"`
	}
	json.Unmarshal(raw, &body)
	query, teamID := body.Query, body.Variables.ID
	var data object
	switch {
	case strings.Contains(query, "viewer"):
		f.hit("viewer")
		data = object{"viewer": object{"id": "u1", "name": "Ada Linear", "displayName": "ada", "email": "ada@example.com"}}
	case strings.Contains(query, "organization"):
		data = object{"organization": object{"name": "Acme", "urlKey": "acme"}}
	case strings.Contains(query, "teams("):
		data = object{"teams": page([]any{
			object{"id": "t-ops", "key": "OPS", "name": "Ops", "archivedAt": nil, "issueCount": 1},
			object{"id": "t-old", "key": "OLD", "name": "Archive", "archivedAt": "2024-01-01T00:00:00.000Z", "issueCount": 0},
			object{"id": "t-eng", "key": "ENG", "name": "Engineering", "archivedAt": nil, "issueCount": 6},
		})}
	case strings.Contains(query, "states("):
		f.hit("states " + teamID)
		if f.RateLimitStates.Swap(false) {
			graphqlError(w, http.StatusBadRequest, "RATELIMITED", "Rate limit exceeded", "0")
			return
		}
		states := []any{object{"id": "o-todo", "name": "Todo", "type": "unstarted", "position": 0, "color": "nope"}}
		if teamID == "t-eng" {
			states = []any{
				object{"id": "s-done", "name": "Done", "type": "completed", "position": 4, "color": "#5e6ad2"},
				object{"id": "s-backlog", "name": "Backlog", "type": "backlog", "position": 0, "color": "#bec2c8"},
				object{"id": "s-todo", "name": "Todo", "type": "unstarted", "position": 1, "color": "#e2e2e2"},
				object{"id": "s-prog", "name": "In Progress", "type": "started", "position": 2, "color": "#f2c94c"},
				object{"id": "s-review", "name": "In Review", "type": "started", "position": 3, "color": "#0f783c"},
				object{"id": "s-cancel", "name": "Canceled", "type": "canceled", "position": 5, "color": "#95a2b3"},
				object{"id": "s-dup", "name": "Duplicate", "type": "canceled", "position": 6, "color": "#95a2b3"},
			}
		}
		data = object{"team": object{"states": page(states)}}
	case strings.Contains(query, "issues("):
		f.hit("issues " + teamID)
		if f.RateLimitIssues.Load() {
			graphqlError(w, http.StatusBadRequest, "RATELIMITED", "Rate limit exceeded", "3600")
			return
		}
		after := "start"
		if body.Variables.After != nil {
			after = *body.Variables.After
		}
		f.hit("issues " + teamID + " after " + after)
		if teamID == "t-eng" && f.Paged.Load() {
			// i3 (a sub-issue of i1), i2 and i4 first; i1, i5 and the trashed i6 after
			all := EngIssues(f.Base)
			var issues object
			switch {
			case body.Variables.After == nil:
				issues = pageBefore([]any{all[2], all[1], all[3]}, "p2")
			case f.RateLimitPageTwo.Load():
				graphqlError(w, http.StatusBadRequest, "RATELIMITED", "Rate limit exceeded", "3600")
				return
			default:
				issues = page([]any{all[0], all[4], all[5]})
			}
			reply(w, http.StatusOK, object{"data": object{"team": object{"issues": issues}}})
			return
		}
		issues := OpsIssues()
		if teamID == "t-eng" {
			issues = EngIssues(f.Base)
		}
		data = object{"team": object{"issues": page(issues)}}
	default:
		graphqlError(w, http.StatusOK, "INVALID_INPUT", "Entity not found", "")
		return
	}
	reply(w, http.StatusOK, object{"data": data})
}
