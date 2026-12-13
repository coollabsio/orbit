package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	maxHomeSections    = 32
	maxHomeSectionID   = 32
	defaultHomeColumns = 2
	defaultStartPage   = "home"
)

// homeLayout is the caller's Home page: the order of its sections, which are hidden, the number of columns, and the
// page the apps open on. The apps own the section and page ids; the server only bounds the size.
type homeLayout struct {
	// The page the apps open on (home, tasks, docs, chat, mail, inbox): 1 to 32 characters, a-z, 0-9 or _. A device
	// can override it with its own choice.
	StartPage string `json:"start_page" default:"home"`
	// 1 or 2.
	Columns int `json:"columns"`
	// In display order. A section id that is not in the list keeps its default place and is shown.
	Sections []homeSection `json:"sections"`
}

type homeSection struct {
	// 1 to 32 characters: a-z, 0-9 or _.
	ID string `json:"id"`
	// Required. A pointer, because the decoder does not check the required fields of a nested struct: nil is a
	// missing or null value.
	Hidden *bool `json:"hidden"`
}

func defaultHomeLayout() homeLayout {
	return homeLayout{StartPage: defaultStartPage, Columns: defaultHomeColumns, Sections: []homeSection{}}
}

func (l homeLayout) valid() bool {
	if l.Columns != 1 && l.Columns != 2 || len(l.Sections) > maxHomeSections || !validSectionID(l.StartPage) {
		return false
	}
	seen := make(map[string]bool, len(l.Sections))
	for _, section := range l.Sections {
		if !validSectionID(section.ID) || section.Hidden == nil || seen[section.ID] {
			return false
		}
		seen[section.ID] = true
	}
	return true
}

func validSectionID(value string) bool {
	if len(value) == 0 || len(value) > maxHomeSectionID {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

func (s *Store) HomeLayout(ctx context.Context, userID id.ID) (*string, error) {
	var layout string
	err := s.pool().QueryRowContext(ctx, "SELECT layout_json FROM user_home_layouts WHERE user_id = $1", userID).Scan(&layout)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &layout, nil
}

func (s *Store) SetHomeLayout(ctx context.Context, userID id.ID, layoutJSON string, now timestamp.Millis) error {
	_, err := s.pool().ExecContext(ctx, "INSERT INTO user_home_layouts (user_id, layout_json, updated_at) VALUES ($1, $2, $3) "+
		"ON CONFLICT (user_id) DO UPDATE SET layout_json = excluded.layout_json, updated_at = excluded.updated_at",
		userID, layoutJSON, now)
	return err
}

func (h *routes) getHomeLayout(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	stored, err := h.store.HomeLayout(c.Context(), s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	layout := defaultHomeLayout()
	// A stored layout that no longer parses or passes the rules reads as the default.
	if stored != nil {
		parsed := homeLayout{StartPage: defaultStartPage}
		if json.Unmarshal([]byte(*stored), &parsed) == nil && parsed.valid() {
			layout = parsed
		}
	}
	if layout.Sections == nil {
		layout.Sections = []homeSection{}
	}
	return c.OK(layout)
}

func (h *routes) putHomeLayout(c *httpx.Ctx) error {
	body := homeLayout{StartPage: defaultStartPage}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if !body.valid() {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_home_layout", "Invalid Home layout",
			"Send a start page id, 1 or 2 columns and at most 32 sections with unique ids and a hidden flag. Ids have 1 to 32 characters (a-z, 0-9 or _).")
	}
	if body.Sections == nil {
		body.Sections = []homeSection{}
	}
	encoded, err := jsonx.Marshal(body)
	if err != nil {
		return httpx.Internal(err)
	}
	if err := h.store.SetHomeLayout(c.Context(), s.User.ID, string(encoded), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return c.OK(body)
}
