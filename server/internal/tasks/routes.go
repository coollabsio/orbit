package tasks

// The task router and the handler helpers every area shares. Each area registers its
// routes in its own file: registerCore (routes_core.go), registerMeta (routes_meta.go), registerSocial
// (routes_social.go).

import (
	"net/http"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the task routes (tasks and task fields).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	h.registerCore(r)
	h.registerMeta(r)
	h.registerSocial(r)
}

// pageQuery is PageQuery: ?cursor=&limit= (limit 50 when absent).
type pageQuery struct {
	Cursor *string `json:"cursor"`
	Limit  uint64  `json:"limit" default:""`
}

// newPageQuery is a pageQuery with its default limit, to decode into.
func newPageQuery() pageQuery { return pageQuery{Limit: 50} }

// limit is the page size as a store takes it; a limit past int's range is the largest int (stores clamp it).
func (q pageQuery) limit() int {
	if q.Limit > uint64(^uint(0)>>1) {
		return int(^uint(0) >> 1)
	}
	return int(q.Limit)
}

// mutationQuery is MutationQuery: ?expected_version= of a DELETE.
type mutationQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

// restoreBody is RestoreBody.
type restoreBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

// reorderBody is ReorderBody (statuses, milestones, tasks).
type reorderBody struct {
	Items []reorderItem `json:"items"`
}

// reorderItem is ReorderItem. DecodeJSON checks only top-level required fields, so the fields are pointers and
// decoded() rejects a missing or null one.
type reorderItem struct {
	ID              *string `json:"id"`
	ExpectedVersion *uint64 `json:"expected_version"`
	Position        *int64  `json:"position"`
}

// decoded is the 400 of a body whose items miss a field. Call it right after DecodeJSON: such a body is
// rejected before authentication.
func (b reorderBody) decoded() error {
	for _, item := range b.Items {
		if item.ID == nil || item.ExpectedVersion == nil || item.Position == nil {
			return invalidBody()
		}
	}
	return nil
}

// invalidBody is DecodeJSON's 400, for checks of nested fields that DecodeJSON leaves to the handler.
func invalidBody() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The request body is not valid for this endpoint.")
}

// reorderEntry is one parsed reorder item.
type reorderEntry struct {
	ID              id.ID
	ExpectedVersion uint64
	Position        int64
}

// blocksField is a BlockNote blocks body field (description_json, body_json). It
// reads numbers as JSON text (doc.ParseBlocks); a plain []any field of DecodeJSON would make them float64
// and change how they are stored and compared. Use *blocksField for an optional field (null leaves it nil).
type blocksField []any

func (b *blocksField) UnmarshalJSON(data []byte) error {
	blocks, err := doc.ParseBlocks(data)
	if err != nil {
		return err
	}
	*b = blocks
	return nil
}

// descriptionJSONMaxBytes bounds description_json and body_json, measured as their JSON text.
const descriptionJSONMaxBytes = 1_000_000

// blocksTooLarge: the blocks' JSON text is over descriptionJSONMaxBytes (Go writes U+2028 and U+2029 as six-byte
// escapes where the stored form has three bytes, so such text counts a little larger here).
func blocksTooLarge(blocks []any) bool { return len(doc.Marshal(blocks)) > descriptionJSONMaxBytes }

// Scope is the signed-in user (401 first) and the workspace of the path (404 task_resource_not_found) of a
// session route. The views routes use it too.
func Scope(c *httpx.Ctx, auth *session.Authenticator) (workspaceID, actorID id.ID, err error) {
	s, err := auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = ParseID(c.Path("workspace_id"))
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	return workspaceID, s.User.ID, nil
}

func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) { return Scope(c, h.auth) }

// ParseID is a path or body ID of the task routes: one that does not parse is 404 task_resource_not_found, also
// in a body. Body IDs are strings for that reason, never id.ID fields.
func ParseID(value string) (id.ID, error) { return httpx.ParseID(value, NotFound()) }

// optionalID is optional_id: nil stays nil.
func optionalID(value *string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := ParseID(*value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// parseIDs is parse_ids.
func parseIDs(values []string) ([]id.ID, error) {
	ids := make([]id.ID, 0, len(values))
	for _, value := range values {
		parsed, err := ParseID(value)
		if err != nil {
			return nil, err
		}
		ids = append(ids, parsed)
	}
	return ids, nil
}

// parseReorder is parse_reorder: 1 to 100 items with distinct ids. The body passed decoded().
func parseReorder(items []reorderItem) ([]reorderEntry, error) {
	if len(items) == 0 || len(items) > 100 {
		return nil, httpx.Validation("items")
	}
	entries := make([]reorderEntry, 0, len(items))
	ids := make([]id.ID, 0, len(items))
	for _, item := range items {
		parsed, err := ParseID(*item.ID)
		if err != nil {
			return nil, err
		}
		entries = append(entries, reorderEntry{ID: parsed, ExpectedVersion: *item.ExpectedVersion, Position: *item.Position})
		ids = append(ids, parsed)
	}
	if err := rejectDuplicateIDs(ids, "items"); err != nil {
		return nil, err
	}
	return entries, nil
}

// rejectDuplicateIDs is reject_duplicate_ids: the 422 of field when an id repeats.
func rejectDuplicateIDs(ids []id.ID, field string) error {
	seen := make(map[id.ID]bool, len(ids))
	for _, value := range ids {
		if seen[value] {
			return httpx.Validation(field)
		}
		seen[value] = true
	}
	return nil
}

// message is the value as given (not trimmed), when it is not blank and fits the bounds.
func message(value string, maxChars, maxBytes int, field string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", httpx.Validation(field)
	}
	return httpx.Bounded(value, maxChars, maxBytes, field)
}

// projectKey is the key of a project body, normalized (422 key).
func projectKey(value string) (string, error) {
	key, ok := NormalizeProjectKey(value)
	if !ok {
		return "", httpx.Validation("key")
	}
	return key, nil
}

// color is a #rrggbb color, lower-cased (422 color).
func color(value string) (string, error) {
	if len(value) != 7 || value[0] != '#' {
		return "", httpx.Validation("color")
	}
	for i := 1; i < 7; i++ {
		if !isHexDigit(value[i]) {
			return "", httpx.Validation("color")
		}
	}
	return strings.ToLower(value), nil
}

func isHexDigit(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

// category is a status category (422 category).
func category(value string) (string, error) {
	if slices.Contains([]string{"unstarted", "started", "completed", "cancelled", "duplicate"}, value) {
		return value, nil
	}
	return "", httpx.Validation("category")
}

// priority is a task priority (422 priority).
func priority(value string) (string, error) {
	if slices.Contains([]string{"none", "low", "medium", "high", "urgent"}, value) {
		return value, nil
	}
	return "", httpx.Validation("priority")
}
