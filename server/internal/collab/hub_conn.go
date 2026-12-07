package collab

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	ygo "github.com/Deln0r/ygo"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// peer is who is on the other end of a connection (for awareness and the update log).
type peer struct {
	userID id.ID
	name   string
	// readOnly: the peer may read but not edit (billing guard): its content updates are dropped like those to a
	// locked page.
	readOnly bool
}

// joined is a connection admitted to a room.
type joined struct {
	room       *room
	connection uint64
	sub        *subscriber
	greeting   [][]byte
	epoch      string
}

// closing is how to close a connection: a close code and its reason.
type closing struct {
	code   int
	reason string
}

// handled is what handling one inbound frame produced.
type handled struct {
	replies [][]byte
	close   *closing
}

// messageKind is which token bucket a message draws from.
type messageKind int

const (
	kindSync messageKind = iota
	kindAwareness
)

// join admits a connection of p to the document's room. An error carries a close code.
func (h *Hub) join(ctx context.Context, key DocKey, p peer) (*joined, *closing) {
	config := h.config
	if h.stopping.Load() {
		return nil, &closing{CloseRestart, "server restarting"}
	}
	if h.connections.Load() >= int64(config.MaxConnections) {
		return nil, &closing{CloseOverloaded, "too many connections"}
	}
	h.usersMu.Lock()
	full := h.users[p.userID] >= config.MaxConnectionsPerUser
	h.usersMu.Unlock()
	if full {
		return nil, &closing{CloseOverloaded, "too many connections for this user"}
	}
	if h.lookup(key) == nil && !h.enforceBudget(ctx, true) {
		return nil, &closing{CloseOverloaded, "memory budget exceeded"}
	}
	r, err := h.roomFor(ctx, key, true)
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		return nil, &closing{CloseGone, "document not found"}
	case errors.Is(err, ErrOverloaded):
		return nil, &closing{CloseOverloaded, "overloaded"}
	default:
		slog.Warn("co-editing room failed to load", "doc", key.String(), "error", err.Error())
		return nil, &closing{CloseOverloaded, "document unavailable"}
	}
	defer r.mu.Unlock()
	st := r.st
	if st.connections >= config.MaxConnectionsPerPage {
		return nil, &closing{CloseOverloaded, "too many connections to this document"}
	}
	st.connections++
	r.connections.Store(int64(st.connections))
	h.connections.Add(1)
	h.usersMu.Lock()
	h.users[p.userID]++
	h.usersMu.Unlock()
	connection := h.nextConnection.Add(1) - 1
	sub := r.subscribe()
	greeting := [][]byte{syncFrame(syncStep1, ygo.EncodeStateVector(st.doc))}
	if update := st.aw.update(nil); len(update) > 0 {
		greeting = append(greeting, encodeAwareness(update))
	}
	return &joined{room: r, connection: connection, sub: sub, greeting: greeting, epoch: st.epoch}, nil
}

// leave: a connection left; its awareness states are removed (and everyone is told).
func (h *Hub) leave(r *room, connection uint64, sub *subscriber, p peer) {
	r.unsubscribe(sub)
	h.usersMu.Lock()
	if count, ok := h.users[p.userID]; ok {
		if count <= 1 {
			delete(h.users, p.userID)
		} else {
			h.users[p.userID] = count - 1
		}
	}
	h.usersMu.Unlock()
	h.connections.Add(-1)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	var owned []uint64
	for client, owner := range st.awarenessOwners {
		if owner == connection {
			owned = append(owned, client)
		}
	}
	if len(owned) > 0 {
		for _, client := range owned {
			st.aw.remove(client)
			delete(st.awarenessOwners, client)
		}
		frame := encodeAwareness(st.aw.update(owned))
		h.share(clusterMessage{Type: "awareness", Key: &r.key, Data: base64.StdEncoding.EncodeToString(frame)})
		r.send(outbound{kind: outFrame, data: frame})
	}
	if _, ok := st.colorHolders[connection]; ok {
		delete(st.colorHolders, connection)
		stillHolds := false
		for _, user := range st.colorHolders {
			if user == p.userID {
				stillHolds = true
			}
		}
		if !stillHolds {
			delete(st.userColors, p.userID)
		}
	}
	st.connections = max(st.connections-1, 0)
	r.connections.Store(int64(st.connections))
	if st.connections == 0 {
		r.idleSinceMs.Store(h.nowMs())
	}
}

// handle handles one inbound y-sync frame of a connection.
func (h *Hub) handle(ctx context.Context, r *room, connection uint64, p peer, data []byte,
	owned map[uint64]bool, budget func(messageKind) bool) handled {
	var out handled
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	if st.closed || !st.initialized {
		out.close = &closing{CloseRestart, "document reloaded"}
		return out
	}
	messages, wellFormed := readMessages(data)
	changed := false
	for _, m := range messages {
		kind := kindSync
		if m.kind == msgAwareness || m.kind == msgQueryAwareness {
			kind = kindAwareness
		}
		if !budget(kind) {
			out.close = &closing{CloseRateLimited, "too many messages"}
			break
		}
		switch {
		case m.kind == msgSync && m.sync == syncStep1:
			update, err := ygo.EncodeDiff(st.doc, m.payload)
			if err != nil {
				out.close = &closing{CloseBadMessage, "malformed message"}
				goto done
			}
			out.replies = append(out.replies, syncFrame(syncStep2, update))
		case m.kind == msgSync && (st.locked || p.readOnly):
			// A locked page takes no content changes. They are dropped, not applied; the lock and the unlock
			// both close every socket with 4423, so clients start over from the server's document and refused
			// edits never come back.
		case m.kind == msgSync:
			update := m.payload
			if st.stateBytes+st.missingBytes+len(update) > h.config.MaxDocBytes {
				out.close = &closing{CloseTooLarge, "document too large"}
				goto done
			}
			if !ygo.HasPending(st.doc) {
				st.waiting = nil
			}
			deep, err := updateTooDeep(st, update)
			if err != nil {
				out.close = &closing{CloseBadMessage, "malformed update"}
				goto done
			}
			if deep {
				out.close = &closing{CloseTooLarge, "document nested too deeply"}
				goto done
			}
			applied := applyUpdate(st.doc, update)
			missing := 0
			if ygo.HasPending(st.doc) {
				st.waiting = append(st.waiting, update)
				for _, waiting := range st.waiting {
					missing += len(waiting)
				}
			} else {
				st.waiting = nil
			}
			if missing != st.missingBytes {
				st.missingBytes = missing
				h.setBytes(r, st)
			}
			if applied != nil {
				st.takeCaptured()
				out.close = &closing{CloseBadMessage, "malformed update"}
				goto done
			}
			deltas := st.takeCaptured()
			if len(deltas) > 0 && tooDeep(st) {
				// Refused, but already in the room's document: write the batch before it and reload the room
				// without it. Nobody else has seen it.
				out.close = &closing{CloseTooLarge, "document nested too deeply"}
				h.persistLogged(ctx, r, st, false, false)
				h.closeRoom(r, st, CloseRestart)
				changed = false
				goto done
			}
			if len(deltas) > 0 {
				changed = true
				for _, delta := range deltas {
					r.broadcastUpdate(connection, delta)
				}
				if merged, err := ygo.MergeUpdates(deltas); err == nil {
					userID := p.userID
					h.share(clusterMessage{Type: "update", Key: &r.key, Epoch: st.epoch,
						Data: base64.StdEncoding.EncodeToString(merged), UserID: &userID})
				}
				// Links and file URLs can only arrive in changes that name them; the deltas (not update) also
				// hold what was integrated from earlier updates that waited for a missing dependency.
				links := false
				for _, delta := range deltas {
					if bytes.Contains(delta, []byte("link")) || bytes.Contains(delta, []byte("url")) {
						links = true
					}
				}
				if repair(st, r.policy(), links) {
					for _, delta := range st.takeCaptured() {
						r.broadcastUpdate(0, delta)
						deltas = append(deltas, delta)
					}
				}
				for _, delta := range deltas {
					st.stateBytes += len(delta)
					st.pending = append(st.pending, delta)
				}
				st.pendingUpdates++
				if st.pendingSince.IsZero() {
					st.pendingSince = time.Now()
				}
				userID := p.userID
				st.markChanged(&userID)
			}
		case m.kind == msgAwareness:
			if accepted := acceptAwareness(st, connection, p, m.awareness, owned); accepted != nil {
				frame := encodeAwareness(accepted)
				st.aw.apply(accepted)
				h.share(clusterMessage{Type: "awareness", Key: &r.key, Data: base64.StdEncoding.EncodeToString(frame)})
				// Echo to everyone incl. the sender: y-websocket closes a socket that receives nothing for 30 s.
				r.send(outbound{kind: outFrame, data: frame})
			}
		case m.kind == msgQueryAwareness:
			out.replies = append(out.replies, encodeAwareness(st.aw.update(nil)))
		}
	}
	if !wellFormed && out.close == nil {
		out.close = &closing{CloseBadMessage, "malformed message"}
	}
done:
	if changed {
		h.setBytes(r, st)
		if st.pendingUpdates >= h.config.FlushMaxUpdates {
			h.persistLogged(ctx, r, st, false, h.compactionDue(st))
		}
	}
	return out
}

// acceptAwareness filters an awareness update to the client ids this connection may speak for and rewrites
// each state's `user` to the session's user (names cannot be spoofed).
func acceptAwareness(st *roomState, connection uint64, p peer, update []awarenessEntry,
	owned map[uint64]bool) []awarenessEntry {
	var accepted []awarenessEntry
	for _, entry := range update {
		client := entry.client
		if owner, ok := st.awarenessOwners[client]; ok && owner != connection {
			continue
		}
		if entry.json == "null" {
			if owned[client] {
				delete(owned, client)
				delete(st.awarenessOwners, client)
			}
			accepted = append(accepted, entry)
			continue
		}
		if len(entry.json) > maxAwarenessStateBytes ||
			(!owned[client] && len(owned) >= maxAwarenessClientsPerConnection) {
			continue
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader([]byte(entry.json)))
		decoder.UseNumber()
		if decoder.Decode(&value) != nil || decoder.More() {
			value = nil
		}
		state, ok := value.(map[string]any)
		if !ok {
			state = map[string]any{}
		}
		state["user"] = map[string]any{
			"id":    p.userID.String(),
			"name":  p.name,
			"color": roomColor(st, connection, p.userID),
		}
		text, err := jsonx.Marshal(state)
		if err != nil {
			continue
		}
		owned[client] = true
		st.awarenessOwners[client] = connection
		accepted = append(accepted, awarenessEntry{client: client, clock: entry.clock, json: string(text)})
	}
	return accepted
}

// roomColor is the user's cursor color on this page: their usual color (picked by id, so it stays the same
// across visits) unless someone else in the room has it, then the next free one. Several tabs of one user
// share a color; it is freed when their last connection leaves.
func roomColor(st *roomState, connection uint64, userID id.ID) string {
	st.colorHolders[connection] = userID
	slot, ok := st.userColors[userID]
	if !ok {
		start := colorSlot(userID)
		slot = start
		for step := range len(userColors) {
			candidate := (start + step) % len(userColors)
			taken := false
			for _, used := range st.userColors {
				if used == candidate {
					taken = true
				}
			}
			if !taken {
				slot = candidate
				break
			}
		}
		st.userColors[userID] = slot
	}
	return userColors[slot]
}

// colorSlot is the user's usual color slot: `hash * 31 + byte` over the id's text.
func colorSlot(userID id.ID) int {
	var hash uint32
	for _, b := range []byte(userID.String()) {
		hash = hash*31 + uint32(b)
	}
	return int(hash % uint32(len(userColors)))
}
