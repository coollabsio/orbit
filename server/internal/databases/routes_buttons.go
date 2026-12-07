package databases

// The button press route (spec P3 item 15), POST …/rows/{row_id}/press/{property_id}.

import (
	"net/http"
	"sync"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	pressesPerSecond = 10
	// maxTrackedUsers: users the limiter remembers before it forgets those of past seconds.
	maxTrackedUsers = 10_000
)

// pressLimiter counts presses per user in the current second. It is kept in memory, so each server of a cluster
// counts on its own: a press is a short write that the immediate transaction already serializes, and this limit
// only stops a client from flooding it.
type pressLimiter struct {
	mu      sync.Mutex
	seconds map[id.ID]pressCount
}

type pressCount struct {
	second int64
	count  uint32
}

func newPressLimiter() *pressLimiter { return &pressLimiter{seconds: map[id.ID]pressCount{}} }

func (l *pressLimiter) admit(userID id.ID, now timestamp.Millis) bool {
	second := floorDiv(int64(now), 1000)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.seconds) >= maxTrackedUsers {
		for user, entry := range l.seconds {
			if entry.second != second {
				delete(l.seconds, user)
			}
		}
	}
	entry, ok := l.seconds[userID]
	if !ok || entry.second != second {
		entry = pressCount{second: second}
	}
	entry.count++
	l.seconds[userID] = entry
	return entry.count <= pressesPerSecond
}

type pressButtonBody struct {
	// The caller's local day (YYYY-MM-DD) that "today" values take; default: the UTC day.
	Today *string `json:"today"`
}

func (h *routes) pressButton(c *httpx.Ctx) error {
	var body pressButtonBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	rowID, err := childID(c.Path("row_id"), ErrNotFound)
	if err != nil {
		return err
	}
	propertyID, err := childID(c.Path("property_id"), ErrPropertyNotFound)
	if err != nil {
		return err
	}
	now := timestamp.Now()
	if !h.presses.admit(actorID, now) {
		return httpx.NewError(http.StatusTooManyRequests, "database_button_rate_limit", "Too many button presses",
			"A user presses buttons at most 10 times per second. Try again in a moment.")
	}
	pressed, err := h.store.PressButton(c.Context(), workspaceID, databaseID, rowID, propertyID, actorID, body.Today,
		c.RequestID(), now)
	if err != nil {
		return problem(err)
	}
	return c.OK(pressed)
}
