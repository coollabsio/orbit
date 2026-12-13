package search

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth    *session.Authenticator
	service *Service
}

// Register adds ⌘K's routes: the search over everything the caller may open, the task ids of a task list's
// quick search, and the recent items.
func Register(r *httpx.Router, auth *session.Authenticator, service *Service) {
	h := &routes{auth: auth, service: service}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/search", h.search)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/search/task-ids", h.taskIDs)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/search/recent", h.recent)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/search/visits", h.visit)
}

// SectionParam is a section in a query string. It is a struct so that query decoding calls UnmarshalText and
// refuses an unknown section.
type SectionParam struct{ Kind SectionKind }

// UnmarshalText parses a section name.
func (p *SectionParam) UnmarshalText(text []byte) error { return p.Kind.UnmarshalText(text) }

type searchQuery struct {
	// Q is the words to find, ignoring case and diacritics; the last word matches as a prefix. At most 200
	// characters.
	Q string `json:"q"`
	// Section is one tab: more results of that kind only. Without it, every kind (the All tab).
	Section *SectionParam `json:"section"`
	// TasksOnly keeps tasks only in the Tasks section (no comments, projects or pull requests), before the
	// section's limit. Default false.
	TasksOnly *bool `json:"tasks_only"`
	// UTCOffset is the caller's clock in minutes ahead of UTC, for the days of filters. Default 0.
	UTCOffset *int32 `json:"utc_offset"`
}

// ValidRequest checks q and utcOffset of a search request, as the session route, the public API and MCP do.
func ValidRequest(q string, section *SectionParam, utcOffset *int32) (Request, error) {
	text, err := httpx.Bounded(q, 200, 800, "q")
	if err != nil {
		return Request{}, err
	}
	offset := int32(0)
	if utcOffset != nil {
		offset = *utcOffset
	}
	if offset < -14*60 || offset > 14*60 {
		return Request{}, httpx.Validation("utc_offset")
	}
	request := Request{Q: text, UTCOffset: int(offset)}
	if section != nil {
		request.Section = section.Kind
	}
	return request, nil
}

func (h *routes) search(c *httpx.Ctx) error {
	var query searchQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	request, err := ValidRequest(query.Q, query.Section, query.UTCOffset)
	if err != nil {
		return err
	}
	request.TasksOnly = query.TasksOnly != nil && *query.TasksOnly
	results, err := h.service.Search(c.Context(), workspaceID, userID, request)
	if err != nil {
		return problem(err)
	}
	return c.OK(results)
}

type taskIDsQuery struct {
	// Q is the words to find in task titles, descriptions and comments: every word (word forms too, the last as
	// a prefix), or an identifier (ENG-12) or number. At most 200 characters.
	Q string `json:"q"`
}

// MatchingTaskIDs are the ids of the live tasks the caller sees that match, at most 1000, in no order.
type MatchingTaskIDs struct {
	IDs []string `json:"ids"`
	// Complete is false when more tasks matched than ids holds (it keeps the newest matches of the workspace):
	// a task that is not in ids may still match.
	Complete bool `json:"complete"`
}

// taskIDs is the tasks a task list's quick search keeps: the list shows those of its own tasks, in its own
// order.
func (h *routes) taskIDs(c *httpx.Ctx) error {
	var query taskIDsQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	q, err := httpx.Bounded(query.Q, 200, 800, "q")
	if err != nil {
		return err
	}
	ids, complete, err := h.service.MatchingTaskIDs(c.Context(), workspaceID, userID, q)
	if err != nil {
		return problem(err)
	}
	out := MatchingTaskIDs{IDs: make([]string, 0, len(ids)), Complete: complete}
	for _, value := range ids {
		out.IDs = append(out.IDs, value.String())
	}
	return c.OK(out)
}

type recentQuery struct {
	// Limit is at most this many items, from 1 to 30 (default 10).
	Limit *uint64 `json:"limit"`
}

// recent is the tasks, docs, conversations and mail threads the caller opened most recently and may still
// open, newest first (⌘K before typing). A guest gets conversations only.
func (h *routes) recent(c *httpx.Ctx) error {
	var query recentQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	limit := uint64(10)
	if query.Limit != nil {
		limit = *query.Limit
	}
	if limit < 1 || limit > RecentMax {
		return httpx.Validation("limit")
	}
	items, err := h.service.Recent(c.Context(), workspaceID, userID, int(limit))
	if err != nil {
		return problem(err)
	}
	return c.OK(items)
}

// visitBody is an item the caller opened.
type visitBody struct {
	Kind VisitKind `json:"kind"`
	// ID is the task, conversation or mail thread.
	ID string `json:"id"`
}

// visit records that the caller opened a task, conversation or mail thread, for their recent items. Clients
// send it once when the item opens, not on background reads.
func (h *routes) visit(c *httpx.Ctx) error {
	var body visitBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	itemID, err := id.Parse(body.ID)
	if err != nil {
		return httpx.Validation("id")
	}
	if err := h.service.RecordVisit(c.Context(), workspaceID, userID, body.Kind, itemID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// scope is the signed-in user (401 first) and the workspace of the path.
func (h *routes) scope(c *httpx.Ctx) (workspaceID, userID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound())
	return workspaceID, s.User.ID, err
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "workspace_not_found", "Workspace not found",
		"The requested workspace was not found.")
}

// problem maps a service error to its response.
func problem(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, access.ErrNotFound) {
		return notFound()
	}
	return httpx.Internal(err)
}
