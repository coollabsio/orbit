package assistant

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// KindAssistant is the cluster message kind of the assistant: a run's chunk, a piece of a long chunk, or a cancel
// (see hubMessage).
const KindAssistant = "assistant"

const (
	// A cluster message is at most 7,900 bytes with its envelope.
	hubPayloadLimit = 7_600
	// A longer chunk goes in pieces of this many bytes (base64 makes a piece a third longer).
	hubPieceSize = 5_400
	// The longest chunk the other servers get (a tool result is at most maxToolOutput); a longer one is not sent.
	hubChunkLimit = 1 << 20
	// The chunks a run keeps for subscribers that come late, per segment (from a start chunk to its finish).
	hubSegmentLimit = 20_000
	// A subscriber that falls this far behind is dropped; its client reads the saved message again.
	hubSubscriberBuffer = 1_024
	// How long a finished segment stays for late subscribers.
	hubKeep = time.Minute
	// Deltas for the other servers wait this long, or until they hold this many bytes, and go as one chunk.
	hubBatchWait  = 100 * time.Millisecond
	hubBatchBytes = 4_000
	// A segment without a chunk for this long, that no one reads, is forgotten: its finish was lost.
	hubIdle = time.Hour
)

// Hub fans the live chunks of runs out to the requests that stream them, on this server and, over the cluster,
// on the others. It keeps the chunks of each run's current segment, so a subscriber that comes after the run
// started (or ended, for a minute) still gets the whole segment.
type Hub struct {
	server string
	// send sends a message of kind KindAssistant to the other servers; nil on a server alone.
	send func(body json.RawMessage)
	now  func() time.Time
	// segmentLimit is hubSegmentLimit (tests set less).
	segmentLimit int

	mu     sync.Mutex
	runs   map[id.ID]*hubRun
	heard  map[string]time.Time
	pieces map[string][]byte // "<server>/<run>": the pieces of a long chunk received so far
	cancel func(run id.ID)

	// outMu orders what this server sends: the deltas it holds back go before the next chunk of their run.
	outMu sync.Mutex
	out   map[id.ID]*hubOutbox
}

type hubRun struct {
	chunks  []wire.Chunk
	done    bool
	subs    map[int]chan wire.Chunk
	next    int
	cleanup *time.Timer
	// server runs the segment; last is when its last chunk came.
	server string
	last   time.Time
}

// hubOutbox is a delta of a run this server holds back to send with the next ones.
type hubOutbox struct {
	pending *wire.Chunk
	timer   *time.Timer
}

// hubMessage is one cluster message: a chunk, a piece of a chunk too long for one message (the pieces of one
// chunk come in order, the last one without more), or a cancel of the run.
type hubMessage struct {
	RunID  id.ID       `json:"run_id"`
	Chunk  *wire.Chunk `json:"chunk,omitempty"`
	Piece  []byte      `json:"piece,omitempty"`
	More   bool        `json:"more,omitempty"`
	Cancel bool        `json:"cancel,omitempty"`
}

// NewHub is the hub of this server; c is the database's cluster member (nil: this server only).
func NewHub(c *cluster.Cluster) *Hub {
	h := &Hub{now: time.Now, segmentLimit: hubSegmentLimit, runs: map[id.ID]*hubRun{}, heard: map[string]time.Time{},
		pieces: map[string][]byte{}, out: map[id.ID]*hubOutbox{}}
	if c != nil {
		h.server = c.Server()
		h.send = func(body json.RawMessage) { c.Send(KindAssistant, body) }
	}
	return h
}

// Publish sends a chunk of run to its subscribers here and on the other servers. Deltas reach the other servers
// merged, at most hubBatchWait late.
func (h *Hub) Publish(run id.ID, c wire.Chunk) {
	h.deliver(h.server, run, c)
	if h.send == nil {
		return
	}
	h.outMu.Lock()
	defer h.outMu.Unlock()
	box := h.out[run]
	if box != nil && box.pending != nil && deltaSize(*box.pending)+deltaSize(c) <= hubBatchBytes && merge(box.pending, c) {
		return
	}
	h.flush(run)
	if deltaSize(c) > 0 {
		if box == nil {
			box = &hubOutbox{}
			h.out[run] = box
		}
		pending := c
		box.pending = &pending
		box.timer = time.AfterFunc(hubBatchWait, func() {
			h.outMu.Lock()
			defer h.outMu.Unlock()
			if h.out[run] == box {
				h.flush(run)
			}
		})
		return
	}
	h.sendChunk(run, c)
	if c.Type == wire.ChunkFinish {
		delete(h.out, run)
	}
}

// flush sends the delta held back for run; outMu is held.
func (h *Hub) flush(run id.ID) {
	box := h.out[run]
	if box == nil || box.pending == nil {
		return
	}
	box.timer.Stop()
	c := *box.pending
	box.pending = nil
	h.sendChunk(run, c)
}

// sendChunk sends c to the other servers: in one message, or in pieces when it is too long for one.
func (h *Hub) sendChunk(run id.ID, c wire.Chunk) {
	body, err := json.Marshal(hubMessage{RunID: run, Chunk: &c})
	if err != nil {
		return
	}
	if len(body) <= hubPayloadLimit {
		h.send(body)
		return
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return
	}
	if len(raw) > hubChunkLimit {
		slog.Warn("assistant chunk too long for the other servers; their clients see it after a reload", "run", run,
			"bytes", len(raw))
		return
	}
	for start := 0; start < len(raw); start += hubPieceSize {
		end := min(start+hubPieceSize, len(raw))
		piece, err := json.Marshal(hubMessage{RunID: run, Piece: raw[start:end], More: end < len(raw)})
		if err != nil {
			return
		}
		h.send(piece)
	}
}

// deltaSize is the length of c's delta; 0 when c is no delta.
func deltaSize(c wire.Chunk) int {
	switch c.Type {
	case wire.ChunkTextDelta, wire.ChunkReasoningDelta:
		return max(len(c.Delta), 1)
	case wire.ChunkToolInputDelta:
		return max(len(c.InputTextDelta), 1)
	}
	return 0
}

// merge appends next's delta to *c when both are deltas of one text, reasoning or tool input; false otherwise.
func merge(c *wire.Chunk, next wire.Chunk) bool {
	if c.Type != next.Type || len(c.ProviderMetadata) > 0 || len(next.ProviderMetadata) > 0 {
		return false
	}
	switch c.Type {
	case wire.ChunkTextDelta, wire.ChunkReasoningDelta:
		if c.ID != next.ID {
			return false
		}
		c.Delta += next.Delta
		return true
	case wire.ChunkToolInputDelta:
		if c.ToolCallID != next.ToolCallID {
			return false
		}
		c.InputTextDelta += next.InputTextDelta
		return true
	}
	return false
}

// SendCancel asks the other servers to stop run: the one that runs it cancels it at once.
func (h *Hub) SendCancel(run id.ID) {
	if h.send == nil {
		return
	}
	if body, err := json.Marshal(hubMessage{RunID: run, Cancel: true}); err == nil {
		h.send(body)
	}
}

// OnCancel sets what a cancel from another server does (the runner stops the run if it runs here).
func (h *Hub) OnCancel(stop func(run id.ID)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cancel = stop
}

func (h *Hub) entry(run id.ID) *hubRun {
	r := h.runs[run]
	if r == nil {
		r = &hubRun{subs: map[int]chan wire.Chunk{}}
		h.runs[run] = r
	}
	return r
}

func (h *Hub) deliver(server string, run id.ID, c wire.Chunk) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.entry(run)
	r.server, r.last = server, h.now()
	if c.Type == wire.ChunkStart {
		r.chunks, r.done = nil, false
		if r.cleanup != nil {
			r.cleanup.Stop()
			r.cleanup = nil
		}
	}
	h.keep(r, c)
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

// keep adds c to the segment for late subscribers: a delta joins the one before it, and a full segment drops what
// no late subscriber reads.
func (h *Hub) keep(r *hubRun, c wire.Chunk) {
	if n := len(r.chunks); n > 0 && merge(&r.chunks[n-1], c) {
		return
	}
	if len(r.chunks) >= h.segmentLimit {
		r.chunks = compact(r.chunks)
	}
	if len(r.chunks) < h.segmentLimit {
		r.chunks = append(r.chunks, c)
	}
}

// compact is a segment without the chunks before its last mark but one, keeping its start: a late subscriber
// replays the saved message, saved at the last mark or, until that save commits, at the one before.
func compact(chunks []wire.Chunk) []wire.Chunk {
	marks := 0
	for i := len(chunks) - 1; i > 0; i-- {
		if chunks[i].Type == wire.ChunkData && chunks[i].DataName == runPart {
			if marks++; marks == 2 {
				return append(chunks[:1:1], chunks[i:]...)
			}
		}
	}
	return chunks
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

// prune forgets the segments that will get no finish: of a server that stopped, or idle with no one reading. Their
// streams end; the clients read the saved message.
func (h *Hub) prune() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for run, r := range h.runs {
		if r.done || r.last.IsZero() {
			continue
		}
		gone := r.server != h.server && !h.aliveAt(r.server, now)
		idle := len(r.subs) == 0 && now.Sub(r.last) > hubIdle
		if !gone && !idle {
			continue
		}
		for key, sub := range r.subs {
			close(sub)
			delete(r.subs, key)
		}
		delete(h.runs, run)
	}
}

// receive handles a message of another server.
func (h *Hub) receive(server string, m hubMessage) {
	switch {
	case m.Cancel:
		h.mu.Lock()
		stop := h.cancel
		h.mu.Unlock()
		if stop != nil {
			stop(m.RunID)
		}
	case len(m.Piece) > 0:
		key := server + "/" + m.RunID.String()
		h.mu.Lock()
		whole := append(h.pieces[key], m.Piece...)
		delete(h.pieces, key)
		if m.More && len(whole) <= hubChunkLimit {
			h.pieces[key] = whole
		}
		h.mu.Unlock()
		var c wire.Chunk
		if !m.More && json.Unmarshal(whole, &c) == nil {
			h.deliver(server, m.RunID, c)
		}
	case m.Chunk != nil:
		h.deliver(server, m.RunID, *m.Chunk)
	}
}

// Subscriber is the hub's part of the cluster: chunks of runs on other servers, and which servers are alive.
func (h *Hub) Subscriber() cluster.Subscriber {
	return cluster.Subscriber{
		Kind: KindAssistant,
		Receive: func(_ context.Context, server string, body json.RawMessage) {
			var message hubMessage
			if err := json.Unmarshal(body, &message); err != nil {
				return
			}
			h.receive(server, message)
		},
		Heard: func(server string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.heard[server] = h.now()
		},
		Tick: func(context.Context) { h.prune() },
		Lost: func(context.Context) {
			// a piece may be lost: the chunks being put together are not whole
			h.mu.Lock()
			defer h.mu.Unlock()
			clear(h.pieces)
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
	return h.aliveAt(server, h.now())
}

func (h *Hub) aliveAt(server string, now time.Time) bool {
	heard, ok := h.heard[server]
	return ok && now.Sub(heard) <= cluster.ServerTimeout
}
