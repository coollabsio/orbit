package collab

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// What one server tells the others about co-editing (CollabMessage, the body of the cluster's
// `{"kind":"collab","body":…}`). subscribe hands what the cluster hears to Receive and CatchUpAll.

type clusterMessage struct {
	Type string `json:"type"`
	// update, awareness, logged, close
	Key *DocKey `json:"key,omitempty"`
	// update: the epoch, the update (base64; small ones only: the others read larger ones from the log) and its
	// user. awareness: the y-sync awareness frame, base64.
	Epoch  string `json:"epoch,omitempty"`
	Data   string `json:"data,omitempty"`
	UserID *id.ID `json:"user_id,omitempty"`
	// close: the close code.
	Code int `json:"code,omitempty"`
	// revalidate: the workspace (all with null).
	WorkspaceID *id.ID `json:"workspace_id"`
}

// MarshalJSON writes the fields of the message's variant only, in a fixed order.
func (m clusterMessage) MarshalJSON() ([]byte, error) {
	switch m.Type {
	case "update":
		return json.Marshal(struct {
			Type   string  `json:"type"`
			Key    *DocKey `json:"key"`
			Epoch  string  `json:"epoch"`
			Data   string  `json:"data"`
			UserID *id.ID  `json:"user_id"`
		}{m.Type, m.Key, m.Epoch, m.Data, m.UserID})
	case "awareness":
		return json.Marshal(struct {
			Type string  `json:"type"`
			Key  *DocKey `json:"key"`
			Data string  `json:"data"`
		}{m.Type, m.Key, m.Data})
	case "logged":
		return json.Marshal(struct {
			Type string  `json:"type"`
			Key  *DocKey `json:"key"`
		}{m.Type, m.Key})
	case "close":
		return json.Marshal(struct {
			Type string  `json:"type"`
			Key  *DocKey `json:"key"`
			Code int     `json:"code"`
		}{m.Type, m.Key, m.Code})
	default:
		return json.Marshal(struct {
			Type        string `json:"type"`
			WorkspaceID *id.ID `json:"workspace_id"`
		}{m.Type, m.WorkspaceID})
	}
}

func clusterLogged(key DocKey) clusterMessage { return clusterMessage{Type: "logged", Key: &key} }

func clusterClose(key DocKey, code int) clusterMessage {
	return clusterMessage{Type: "close", Key: &key, Code: code}
}

func clusterRevalidate(workspaceID *id.ID) clusterMessage {
	return clusterMessage{Type: "revalidate", WorkspaceID: workspaceID}
}

// tell sends a message to the other servers, while the cluster runs.
func (h *Hub) tell(m clusterMessage) { cluster.Of(h.database).Send(cluster.KindCollab, m) }

// subscribe makes the database's cluster hand co-editing messages to the hub (the live hub subscribes to the same kind for `revalidate`), and read the other servers' writes again on
// its tick and after a lost listener (catch_up_all).
func (h *Hub) subscribe() {
	cluster.Of(h.database).Subscribe(cluster.Subscriber{
		Kind:    cluster.KindCollab,
		Receive: func(ctx context.Context, _ string, body json.RawMessage) { h.Receive(ctx, body) },
		Tick:    h.CatchUpAll,
		Lost:    h.CatchUpAll,
	})
}

// share sends a client's update (if small) or awareness frame to the other servers.
func (h *Hub) share(m clusterMessage) {
	if len(m.Data) <= maxMessageData {
		h.tell(m)
	}
}

// Receive handles a message from another server. The cluster calls it with the body of a
// `collab` message; a `revalidate` message also concerns the live sockets, which the cluster tells itself.
func (h *Hub) Receive(ctx context.Context, body []byte) {
	var m clusterMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return
	}
	if m.Type == "revalidate" {
		h.revalidateHere(m.WorkspaceID)
		return
	}
	if m.Key == nil {
		return
	}
	r := h.lookup(*m.Key)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	if st.closed || !st.initialized {
		return
	}
	switch m.Type {
	case "update":
		update, err := base64.StdEncoding.DecodeString(m.Data)
		if err != nil || m.Epoch != st.epoch {
			return
		}
		applied := applyUpdate(st.doc, update)
		h.syncMissing(r, st)
		deltas := st.takeCaptured()
		if applied != nil {
			return
		}
		for _, delta := range deltas {
			st.stateBytes += len(delta)
			r.broadcastUpdate(0, delta)
		}
		if len(deltas) > 0 {
			st.markChanged(m.UserID)
			h.setBytes(r, st)
		}
	case "awareness":
		frame, err := base64.StdEncoding.DecodeString(m.Data)
		if err != nil {
			return
		}
		messages, ok := readMessages(frame)
		if ok && len(messages) > 0 && messages[0].kind == msgAwareness {
			st.aw.apply(messages[0].awareness)
			r.send(outbound{kind: outFrame, data: frame})
		}
	case "logged":
		h.catchUpLogged(ctx, r, st)
	case "close":
		h.closeRoom(r, st, m.Code)
	}
}

// CatchUpAll reads what the other servers wrote into every loaded room (messages may have been lost).
func (h *Hub) CatchUpAll(ctx context.Context) {
	for _, r := range h.loadedRooms() {
		r.mu.Lock()
		if st := r.st; !st.closed && st.initialized {
			h.catchUpLogged(ctx, r, st)
		}
		r.mu.Unlock()
	}
}

// Revalidate makes every connection of the workspace (all workspaces with nil) re-check its access now;
// connections that lost it are closed (4401/4403/4404). The other servers are told too.
func (h *Hub) Revalidate(workspaceID *id.ID) {
	h.revalidateHere(workspaceID)
	h.tell(clusterRevalidate(workspaceID))
}

func (h *Hub) revalidateHere(workspaceID *id.ID) {
	for _, r := range h.loadedRooms() {
		ws, ok := r.workspace()
		if workspaceID == nil || (ok && ws == *workspaceID) {
			r.send(outbound{kind: outRevalidate})
		}
	}
}

// RevalidateDatabase is Revalidate on the database's hub, the implementation
// of hooks.RevalidateDocs. A server that never opened a co-editing socket has no hub, but the other servers
// may have sockets, so they are told anyway. The /live and /events sockets check their access too, here and,
// through the same cluster message, on the other servers.
func RevalidateDatabase(database *db.Database, workspaceID *id.ID) {
	if l := live.Existing(database); l != nil {
		l.RevalidateHere(workspaceID)
	}
	if h := Existing(database); h != nil {
		h.Revalidate(workspaceID)
		return
	}
	cluster.Of(database).Send(cluster.KindCollab, clusterRevalidate(workspaceID))
}
