package assistant

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// KindAssistant is the cluster message kind of live run chunks: {"run_id", "chunk"}.
const KindAssistant = "assistant"

const (
	// A cluster message is at most 7,900 bytes with its envelope; a longer chunk is not sent and the other servers'
	// clients read it from the saved step.
	hubPayloadLimit = 7_600
	// The chunks a run keeps for subscribers that come late, per segment (from a start chunk to its finish).
	hubSegmentLimit = 20_000
	// A subscriber that falls this far behind is dropped; its client reads the saved message again.
	hubSubscriberBuffer = 1_024
	// How long a finished segment stays for late subscribers.
	hubKeep = time.Minute
)

// Hub fans the live chunks of runs out to the requests that stream them, on this server and, over the cluster,
// on the others. It keeps the chunks of each run's current segment, so a subscriber that comes after the run
// started (or ended, for a minute) still gets the whole segment.
type Hub struct {
	cluster *cluster.Cluster
	server  string

	mu    sync.Mutex
	runs  map[id.ID]*hubRun
	heard map[string]time.Time
}

type hubRun struct {
	chunks  []wire.Chunk
	done    bool
	subs    map[int]chan wire.Chunk
	next    int
	cleanup *time.Timer
}

type hubMessage struct {
	RunID id.ID      `json:"run_id"`
	Chunk wire.Chunk `json:"chunk"`
}

// NewHub is the hub of this server; c is the database's cluster member (nil: this server only).
func NewHub(c *cluster.Cluster) *Hub {
	h := &Hub{cluster: c, runs: map[id.ID]*hubRun{}, heard: map[string]time.Time{}}
	if c != nil {
		h.server = c.Server()
	}
	return h
}

// Publish sends a chunk of run to its subscribers here and on the other servers.
func (h *Hub) Publish(run id.ID, c wire.Chunk) {
	h.deliver(run, c)
	if h.cluster == nil {
		return
	}
	body, err := json.Marshal(hubMessage{RunID: run, Chunk: c})
	if err != nil || len(body) > hubPayloadLimit {
		return
	}
	h.cluster.Send(KindAssistant, json.RawMessage(body))
}

func (h *Hub) entry(run id.ID) *hubRun {
	r := h.runs[run]
	if r == nil {
		r = &hubRun{subs: map[int]chan wire.Chunk{}}
		h.runs[run] = r
	}
	return r
}

func (h *Hub) deliver(run id.ID, c wire.Chunk) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.entry(run)
	if c.Type == wire.ChunkStart {
		r.chunks, r.done = nil, false
		if r.cleanup != nil {
			r.cleanup.Stop()
			r.cleanup = nil
		}
	}
	if len(r.chunks) < hubSegmentLimit {
		r.chunks = append(r.chunks, c)
	}
	for key, sub := range r.subs {
		select {
		case sub <- c:
		default:
			close(sub)
			delete(r.subs, key)
		}
	}
	if c.Type != wire.ChunkFinish {
		return
	}
	r.done = true
	for key, sub := range r.subs {
		close(sub)
		delete(r.subs, key)
	}
	r.cleanup = time.AfterFunc(hubKeep, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if current := h.runs[run]; current == r && r.done && len(r.subs) == 0 {
			delete(h.runs, run)
		}
	})
}

// Subscribe streams run's current segment from its start, then its live chunks; the channel closes after the
// segment's finish chunk, or when the subscriber falls behind. stop ends the subscription.
func (h *Hub) Subscribe(run id.ID) (<-chan wire.Chunk, func()) { return h.subscribe(run, false) }

// SubscribeNext is Subscribe, but a segment that has ended is skipped: the subscription waits for the run's next
// segment. A stream uses it when the run was continued and its new segment may not have reached this server yet.
func (h *Hub) SubscribeNext(run id.ID) (<-chan wire.Chunk, func()) { return h.subscribe(run, true) }

func (h *Hub) subscribe(run id.ID, next bool) (<-chan wire.Chunk, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.entry(run)
	ended := r.done && next
	ch := make(chan wire.Chunk, len(r.chunks)+hubSubscriberBuffer)
	for _, c := range r.chunks {
		if ended {
			break
		}
		ch <- c
	}
	if r.done && !ended {
		close(ch)
		return ch, func() {}
	}
	key := r.next
	r.next++
	r.subs[key] = ch
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if sub, ok := r.subs[key]; ok {
			close(sub)
			delete(r.subs, key)
		}
		if current := h.runs[run]; current == r && len(r.subs) == 0 && (len(r.chunks) == 0 || r.done) {
			delete(h.runs, run)
		}
	}
}

// Subscriber is the hub's part of the cluster: chunks of runs on other servers, and which servers are alive.
func (h *Hub) Subscriber() cluster.Subscriber {
	return cluster.Subscriber{
		Kind: KindAssistant,
		Receive: func(_ context.Context, _ string, body json.RawMessage) {
			var message hubMessage
			if err := json.Unmarshal(body, &message); err != nil {
				return
			}
			h.deliver(message.RunID, message.Chunk)
		},
		Heard: func(server string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.heard[server] = time.Now()
		},
	}
}

// Alive says whether server is this one or was heard from lately.
func (h *Hub) Alive(server string) bool {
	if server == h.server {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	heard, ok := h.heard[server]
	return ok && time.Since(heard) <= cluster.ServerTimeout
}
