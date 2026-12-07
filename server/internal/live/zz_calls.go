package live

import "github.com/coollabsio/orbit/server/internal/platform/id"

// UserActiveIn is whether the user has an active tab (focused and heard from lately) in this workspace, on any
// server. A browser of a user who is at Orbit there gets the in-app ring, not a Web Push.
func (h *Hub) UserActiveIn(workspaceID, userID id.ID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := h.workspaces[workspaceID]
	if w == nil {
		return false
	}
	for _, c := range w.connections {
		if c.userID == userID && c.active(h.heardWindow) {
			return true
		}
	}
	for _, t := range w.remote[userID] {
		if t.Active {
			return true
		}
	}
	return false
}
