package collab

// Rooms: one live Yjs document per open page or task description (DocKey), shared by every connection
// editing it. Pages and tasks have the same table pair each (page_collab_*, task_collab_*); the SQL below names
// the page tables and kindSQL maps it per kind.
//
// Locking rule: a room's lock (room.mu) is always taken before a database transaction is begun, never while
// one is open, so room locks and SQLite's single writer cannot deadlock. A ygo document is used only under its
// room's lock; never open a ygo ReadTxn while a WriteTxn of the same document is open, nor call a ygo function
// that takes one of its own (DocToBlocks, EncodeStateAsUpdate, NewXmlFragment) inside one: the document's lock
// is not reentrant.
//
// Persistence: client updates are applied in memory, broadcast, and queued; the queue is written as one
// merged row of page_collab_updates after 150 ms or 64 updates. The log is folded into
// page_collab_docs.snapshot every 500 updates or 1 MiB of log, and when a room is evicted. The JSON projection
// (pages.content_json / content_text) runs 2 s after the last change, at least every 10 s while people type,
// on eviction and on demand (Hub.Flush).
//
// Several servers (Postgres): each has its own room for a page, and the rooms converge. Small updates and
// cursors go to the other servers at once (hooks.CollabToCluster); the update log is the truth. Before a
// server writes its batch, a server-side replacement or a compaction, it reads the rows (and a newer snapshot)
// that the others wrote, in the same serialized write transaction (catchUp), so a snapshot always holds every
// row it replaces. Applying an update twice changes nothing, so a room may get one both ways.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ygo "github.com/Deln0r/ygo"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Config holds the limits and timings of the co-editing hub (CollabConfig).
type Config struct {
	// MaxFrameBytes is the largest accepted WebSocket frame (the page API's body limit).
	MaxFrameBytes int
	// MaxDocBytes is the largest encoded document state.
	MaxDocBytes                int
	MaxConnectionsPerPage      int
	MaxConnectionsPerUser      int
	MaxConnections             int
	SyncMessagesPerSecond      int
	AwarenessMessagesPerSecond int
	// FlushAfter: the write-behind batch is flushed when its oldest update is this old, or holds
	// FlushMaxUpdates updates.
	FlushAfter      time.Duration
	FlushMaxUpdates int
	// Compaction thresholds for the update log.
	CompactUpdates int
	CompactBytes   int
	// Projection: ProjectIdle after the last change, or at least every ProjectMaxDelay while changes keep coming.
	ProjectIdle     time.Duration
	ProjectMaxDelay time.Duration
	// RoomTTL is how long a room without connections stays loaded (tab switches).
	RoomTTL time.Duration
	// MemoryBudgetBytes is a rough memory budget for loaded documents (estimated as 17x the encoded state).
	MemoryBudgetBytes int
	// AuditInterval: at most one `page.updated` audit event per page per this interval for co-editing.
	AuditInterval   time.Duration
	PingInterval    time.Duration
	RecheckInterval time.Duration
	// Tick is the maintenance tick (flushes, projections, eviction).
	Tick time.Duration
}

// DefaultConfig is the default configuration.
func DefaultConfig() Config {
	return Config{
		MaxFrameBytes:              1024 * 1024,
		MaxDocBytes:                8 * 1024 * 1024,
		MaxConnectionsPerPage:      50,
		MaxConnectionsPerUser:      20,
		MaxConnections:             2_000,
		SyncMessagesPerSecond:      200,
		AwarenessMessagesPerSecond: 30,
		FlushAfter:                 150 * time.Millisecond,
		FlushMaxUpdates:            64,
		CompactUpdates:             500,
		CompactBytes:               1024 * 1024,
		ProjectIdle:                2 * time.Second,
		ProjectMaxDelay:            10 * time.Second,
		RoomTTL:                    30 * time.Second,
		MemoryBudgetBytes:          256 * 1024 * 1024,
		AuditInterval:              10 * time.Minute,
		PingInterval:               20 * time.Second,
		RecheckInterval:            15 * time.Second,
		Tick:                       50 * time.Millisecond,
	}
}

const (
	// Loaded documents take about this many times their encoded size in memory (spike measurement).
	memoryFactor = 17
	// Awareness states a single connection may own (one per tab is normal).
	maxAwarenessClientsPerConnection = 4
	// Largest awareness state (cursor, user) accepted.
	maxAwarenessStateBytes = 16 * 1024
	// Base64 of at most this many bytes goes to the other servers in a message.
	maxMessageData = 6_000
)

// userColors are the cursor colors (Tailwind 600: readable on dark and light backgrounds). Each page gives
// every person their own while one is free (roomColor); neighbours differ in hue.
var userColors = [...]string{
	"#e11d48", "#2563eb", "#d97706", "#7c3aed", "#059669", "#ea580c", "#0891b2", "#c026d3", "#65a30d",
}

func closeReason(code int) string {
	switch code {
	case CloseReset:
		return "document reset"
	case CloseLockChanged:
		return "page lock changed"
	default:
		return "document reloaded"
	}
}

type outKind int

const (
	outFrame outKind = iota
	outClose
	outRevalidate
)

// outbound is something every connection of a room receives: a binary frame (except the sending connection),
// a close, or an access re-check.
type outbound struct {
	kind   outKind
	except uint64
	data   []byte
	code   int
	reason string
}

// subscriber is one connection's queue of a room's broadcast (a broadcast queue of 1024): a connection
// that falls 1024 behind is lagged and closes.
type subscriber struct {
	ch      chan outbound
	lagged  chan struct{}
	lagOnce sync.Once
}

type room struct {
	key         DocKey
	workspaceID atomic.Pointer[id.ID]

	// mu guards st; held across database calls (see the locking rule).
	mu sync.Mutex
	st *roomState

	subsMu sync.Mutex
	subs   map[*subscriber]struct{}

	// Lock-free copies for the maintenance scan.
	connections atomic.Int64
	approxBytes atomic.Int64
	idleSinceMs atomic.Int64
}

func (r *room) workspace() (id.ID, bool) {
	if ws := r.workspaceID.Load(); ws != nil {
		return *ws, true
	}
	return id.ID{}, false
}

// policy is the document's content policy (its workspace is known once the room is loaded).
func (r *room) policy() doc.LinkPolicy {
	ws, ok := r.workspace()
	if !ok {
		ws = r.key.ID
	}
	return r.key.policy(ws)
}

func (r *room) send(o outbound) {
	r.subsMu.Lock()
	defer r.subsMu.Unlock()
	for s := range r.subs {
		select {
		case s.ch <- o:
		default:
			s.lagOnce.Do(func() { close(s.lagged) })
		}
	}
}

func (r *room) subscribe() *subscriber {
	s := &subscriber{ch: make(chan outbound, 1024), lagged: make(chan struct{})}
	r.subsMu.Lock()
	r.subs[s] = struct{}{}
	r.subsMu.Unlock()
	return s
}

func (r *room) unsubscribe(s *subscriber) {
	r.subsMu.Lock()
	delete(r.subs, s)
	r.subsMu.Unlock()
}

func (r *room) broadcastUpdate(except uint64, delta []byte) {
	r.send(outbound{kind: outFrame, except: except, data: syncFrame(syncUpdate, delta)})
}

type roomState struct {
	loaded bool
	// initialized: the document has a stored collaborative document (page_collab_docs row).
	initialized bool
	closed      bool
	// locked: content updates from clients are ignored (see Lock).
	locked bool
	doc    *ygo.Doc
	aw     awareness
	// captured holds the deltas of the document's transactions since the last takeCaptured.
	captured [][]byte
	epoch    string
	// Write-behind batch.
	pending        [][]byte
	pendingUpdates int
	pendingSince   time.Time
	// Log rows since the snapshot.
	lastSeq      int64
	logUpdates   int
	logBytes     int
	projectedSeq int64
	// unprojectedSince is set while the document has changes not yet written to pages.content_json.
	unprojectedSince time.Time
	lastChange       time.Time
	lastEditor       *id.ID
	stateBytes       int
	// missingBytes is the size of what the document holds back for a missing dependency
	// (ygo.PendingUpdate): it produces no delta, so stateBytes does not count it.
	missingBytes int
	connections  int
	// awarenessOwners maps an awareness client id to its owning connection.
	awarenessOwners map[uint64]uint64
	// colorHolders maps a connection that published awareness (it holds a color) to its user.
	colorHolders map[uint64]id.ID
	// userColors maps a user to an index into userColors, while one of their connections is in the room.
	userColors map[id.ID]int
}

func newRoomState() *roomState {
	st := &roomState{
		lastChange:      time.Now(),
		awarenessOwners: map[uint64]uint64{},
		colorHolders:    map[uint64]id.ID{},
		userColors:      map[id.ID]int{},
	}
	st.resetDoc()
	return st
}

// resetDoc replaces the document (and its awareness) with a fresh one.
func (st *roomState) resetDoc() {
	d := doc.NewDoc(0)
	d.OnUpdate(func(update []byte, _ any) {
		if !emptyUpdate(update) {
			st.captured = append(st.captured, bytes.Clone(update))
		}
	})
	st.doc = d
	st.aw = awareness{}
	st.captured = nil
	st.missingBytes = 0
}

// emptyUpdate: no structs and no deletes (the update observer does not fire for such a transaction, as in yrs).
func emptyUpdate(update []byte) bool { return len(update) == 2 && update[0] == 0 && update[1] == 0 }

func (st *roomState) takeCaptured() [][]byte {
	captured := st.captured
	st.captured = nil
	return captured
}

func (st *roomState) fullState() []byte { return ygo.EncodeStateAsUpdate(st.doc) }

func (st *roomState) markChanged(editor *id.ID) {
	now := time.Now()
	st.lastChange = now
	if st.unprojectedSince.IsZero() {
		st.unprojectedSince = now
	}
	if editor != nil {
		st.lastEditor = editor
	}
}

// Hub is the co-editing hub of one database (CollabHub; see Of).
type Hub struct {
	database *db.Database
	config   Config

	roomsMu sync.Mutex
	rooms   map[DocKey]*room

	usersMu sync.Mutex
	users   map[id.ID]int

	connections    atomic.Int64
	nextConnection atomic.Uint64
	tickerOnce     sync.Once
	stopping       atomic.Bool
	started        time.Time
}

var hubs sync.Map // *db.Database -> *Hub

// Of is the hub of this database (one per open database; created on first use).
func Of(database *db.Database) *Hub { return Install(database, DefaultConfig()) }

// Install is Of, but creates the hub with config if the database has none yet (tests).
func Install(database *db.Database, config Config) *Hub {
	if h, ok := hubs.Load(database); ok {
		return h.(*Hub)
	}
	h := &Hub{
		database: database,
		config:   config,
		rooms:    map[DocKey]*room{},
		users:    map[id.ID]int{},
		started:  time.Now(),
	}
	h.nextConnection.Store(1)
	actual, loaded := hubs.LoadOrStore(database, h)
	if !loaded {
		h.subscribe()
	}
	return actual.(*Hub)
}

// Existing is the hub of this database if one was ever used, else nil.
func Existing(database *db.Database) *Hub {
	if h, ok := hubs.Load(database); ok {
		return h.(*Hub)
	}
	return nil
}

// Config is the hub's configuration.
func (h *Hub) Config() Config { return h.config }

// begin is a write transaction of the document's workspace, or global for nil. Every writer of a document's
// update log must exclude the others until it commits, so that the log's seq order is its commit order.
func (h *Hub) begin(ctx context.Context, workspaceID *id.ID) (*sql.Tx, error) {
	if workspaceID == nil {
		return h.database.ImmediateTransaction(ctx)
	}
	return h.database.WorkspaceTransaction(ctx, workspaceID.String())
}

// shared: other servers may write the same documents (Postgres).
func (h *Hub) shared() bool { return h.database.Backend() == db.Postgres }

func (h *Hub) nowMs() int64 { return time.Since(h.started).Milliseconds() }

// Stats is the number of loaded rooms and open connections (diagnostics, tests).
func (h *Hub) Stats() (rooms, connections int) {
	h.roomsMu.Lock()
	rooms = len(h.rooms)
	h.roomsMu.Unlock()
	return rooms, int(h.connections.Load())
}

func (h *Hub) loadedRooms() []*room {
	h.roomsMu.Lock()
	defer h.roomsMu.Unlock()
	out := make([]*room, 0, len(h.rooms))
	for _, r := range h.rooms {
		out = append(out, r)
	}
	return out
}

func (h *Hub) lookup(key DocKey) *room {
	h.roomsMu.Lock()
	defer h.roomsMu.Unlock()
	return h.rooms[key]
}

func (h *Hub) forget(r *room) {
	h.roomsMu.Lock()
	defer h.roomsMu.Unlock()
	if h.rooms[r.key] == r {
		delete(h.rooms, r.key)
	}
}

func (h *Hub) startTicker() {
	h.tickerOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(h.config.Tick)
			defer ticker.Stop()
			for range ticker.C {
				if h.stopping.Load() {
					return
				}
				h.maintain(context.Background())
			}
		}()
	})
}

// roomFor returns the document's room, loaded (and, with init, initialized from its stored content), with
// its lock held: the caller unlocks r.mu.
func (h *Hub) roomFor(ctx context.Context, key DocKey, init bool) (*room, error) {
	h.startTicker()
	for range 8 {
		h.roomsMu.Lock()
		r, ok := h.rooms[key]
		if !ok {
			r = &room{key: key, st: newRoomState(), subs: map[*subscriber]struct{}{}}
			r.idleSinceMs.Store(h.nowMs())
			r.mu.Lock() // a new room's lock is free
			h.rooms[key] = r
			h.roomsMu.Unlock()
		} else {
			h.roomsMu.Unlock()
			r.mu.Lock()
		}
		st := r.st
		if st.closed {
			h.forget(r)
			r.mu.Unlock()
			continue
		}
		if !st.loaded {
			if err := h.load(ctx, r, st); err != nil {
				st.closed = true
				h.forget(r)
				r.mu.Unlock()
				return nil, err
			}
		}
		if init && !st.initialized {
			if err := h.initialize(ctx, r, st); err != nil {
				st.closed = true
				h.forget(r)
				r.mu.Unlock()
				return nil, err
			}
		}
		return r, nil
	}
	return nil, ErrOverloaded
}

func applyUpdate(d *ygo.Doc, data []byte) error {
	if err := ygo.ApplyUpdate(d, data); err != nil {
		return corrupt(err)
	}
	return nil
}

type logRow struct {
	seq    int64
	data   []byte
	userID *string
}

func readLog(ctx context.Context, q db.Querier, key DocKey, after int64) ([]logRow, error) {
	rows, err := q.QueryContext(ctx, kindSQL(key.Kind,
		"SELECT seq, data, user_id FROM page_collab_updates WHERE page_id = $1 AND seq > $2 ORDER BY seq"),
		key.ID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var log []logRow
	for rows.Next() {
		var row logRow
		if err := rows.Scan(&row.seq, &row.data, &row.userID); err != nil {
			return nil, err
		}
		log = append(log, row)
	}
	return log, rows.Err()
}

func logBytes(log []logRow) int {
	n := 0
	for _, row := range log {
		n += len(row.data)
	}
	return n
}

func parseOptionalID(value *string) *id.ID {
	if value == nil {
		return nil
	}
	parsed, err := id.Parse(*value)
	if err != nil {
		return nil
	}
	return &parsed
}

// catchUp reads what other servers wrote to the document's log since this room's last row (and their newer
// snapshot, if they compacted past it) into the room, and sends it to this server's connections. On Postgres
// only; inside a write transaction it sees every committed row.
func (h *Hub) catchUp(ctx context.Context, q db.Querier, r *room, st *roomState) error {
	if !h.shared() || !st.initialized {
		return nil
	}
	key := r.key
	var snapshotSeq int64
	var epoch string
	err := q.QueryRowContext(ctx, kindSQL(key.Kind,
		"SELECT snapshot_seq, epoch FROM page_collab_docs WHERE page_id = $1"), key.ID).Scan(&snapshotSeq, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if epoch != st.epoch {
		return ErrReset
	}
	var snapshot []byte
	if snapshotSeq > st.lastSeq {
		err := q.QueryRowContext(ctx, kindSQL(key.Kind,
			"SELECT snapshot FROM page_collab_docs WHERE page_id = $1"), key.ID).Scan(&snapshot)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	log, err := readLog(ctx, q, key, max(snapshotSeq, st.lastSeq))
	if err != nil {
		return err
	}
	if snapshot == nil && len(log) == 0 {
		return nil
	}
	if snapshot != nil {
		if err := applyUpdate(st.doc, snapshot); err != nil {
			return err
		}
	}
	for _, row := range log {
		if err := applyUpdate(st.doc, row.data); err != nil {
			return err
		}
	}
	if snapshot != nil {
		st.lastSeq = snapshotSeq
		st.logUpdates = 0
		st.logBytes = 0
	}
	if len(log) > 0 {
		last := log[len(log)-1]
		st.lastSeq = last.seq
		st.logUpdates += len(log)
		st.logBytes += logBytes(log)
		if editor := parseOptionalID(last.userID); editor != nil {
			st.lastEditor = editor
		}
	}
	h.syncMissing(r, st)
	deltas := st.takeCaptured()
	for _, delta := range deltas {
		st.stateBytes += len(delta)
		r.broadcastUpdate(0, delta)
	}
	if len(deltas) > 0 {
		st.markChanged(nil)
		h.setBytes(r, st)
	}
	return nil
}

// catchUpOrReset is catchUp; a reset document closes the room.
func (h *Hub) catchUpOrReset(ctx context.Context, q db.Querier, r *room, st *roomState) error {
	err := h.catchUp(ctx, q, r, st)
	if errors.Is(err, ErrReset) {
		h.closeRoom(r, st, CloseReset)
	}
	return err
}

// catchUpLogged is catchUp outside a transaction; a reset document closes the room.
func (h *Hub) catchUpLogged(ctx context.Context, r *room, st *roomState) {
	err := h.catchUp(ctx, h.database.Pool(), r, st)
	switch {
	case err == nil:
	case errors.Is(err, ErrReset):
		h.closeRoom(r, st, CloseReset)
	default:
		slog.Warn("co-editing catch-up failed", "doc", r.key.String(), "error", err.Error())
	}
}

func (h *Hub) closeRoom(r *room, st *roomState, code int) {
	st.closed = true
	r.send(outbound{kind: outClose, code: code, reason: closeReason(code)})
	h.forget(r)
}

// load reads the stored document (snapshot + log) into the room.
func (h *Hub) load(ctx context.Context, r *room, st *roomState) error {
	pool := h.database.Pool()
	key := r.key
	workspaceID, locked, err := meta(ctx, pool, key)
	if err != nil {
		return err
	}
	r.workspaceID.CompareAndSwap(nil, &workspaceID)
	st.locked = locked
	var snapshot []byte
	var snapshotSeq, converterVersion, projectedSeq int64
	var epoch string
	err = pool.QueryRowContext(ctx, kindSQL(key.Kind,
		"SELECT snapshot, snapshot_seq, epoch, converter_version, projected_seq FROM page_collab_docs WHERE page_id = $1"),
		key.ID).Scan(&snapshot, &snapshotSeq, &epoch, &converterVersion, &projectedSeq)
	st.loaded = true
	if errors.Is(err, sql.ErrNoRows) {
		st.initialized = false
		st.epoch, err = generation(ctx, pool)
		return err
	}
	if err != nil {
		return err
	}
	log, err := readLog(ctx, pool, key, snapshotSeq)
	if err != nil {
		return err
	}
	if err := applyUpdate(st.doc, snapshot); err != nil {
		return err
	}
	for _, row := range log {
		if err := applyUpdate(st.doc, row.data); err != nil {
			return err
		}
	}
	st.takeCaptured()
	st.initialized = true
	st.epoch = epoch
	st.lastSeq = snapshotSeq
	if len(log) > 0 {
		st.lastSeq = log[len(log)-1].seq
	}
	st.logUpdates = len(log)
	st.logBytes = logBytes(log)
	st.projectedSeq = projectedSeq
	st.lastEditor = nil
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].userID != nil {
			st.lastEditor = parseOptionalID(log[i].userID)
			break
		}
	}
	if st.lastSeq > st.projectedSeq {
		// Changes that were persisted but never projected (crash): project soon.
		st.markChanged(nil)
	}
	st.stateBytes = len(st.fullState())
	h.setBytes(r, st)
	if converterVersion != doc.ConverterVersion() {
		if err := h.rebuild(ctx, r, st); err != nil {
			return err
		}
	}
	// Another server may have compacted between the reads above.
	return h.catchUp(ctx, pool, r, st)
}

// initialize is the first open of a document: builds it from the stored content (pages.content_json, a task's
// description). Reading the content and storing the document is one write transaction, so a content write on
// another server lands before (and is read) or after (and replaces the stored document, see Write.Replace).
func (h *Hub) initialize(ctx context.Context, r *room, st *roomState) error {
	workspaceID, ok := r.workspace()
	if !ok {
		return ErrNotFound
	}
	tx, err := h.begin(ctx, &workspaceID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	blocks, err := content(ctx, tx, r.key, workspaceID)
	if err != nil {
		return err
	}
	st.resetDoc()
	writeDocument(st, blocks, r.policy())
	st.takeCaptured()
	snapshot := st.fullState()
	now := timestamp.Now()
	result, err := tx.ExecContext(ctx, kindSQL(r.key.Kind,
		"INSERT INTO page_collab_docs (page_id, workspace_id, snapshot, snapshot_seq, epoch, "+
			"converter_version, projected_seq, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 0, $4, $5, 0, $6, $7) ON CONFLICT (page_id) DO NOTHING"),
		r.key.ID, workspaceID, snapshot, st.epoch, doc.ConverterVersion(), now, now)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if inserted == 0 {
		// Another server opened the page first: use its document.
		st.resetDoc()
		return h.load(ctx, r, st)
	}
	st.initialized = true
	st.lastSeq = 0
	st.projectedSeq = 0
	st.logUpdates = 0
	st.logBytes = 0
	st.unprojectedSince = time.Time{}
	st.stateBytes = len(snapshot)
	h.setBytes(r, st)
	return nil
}

// rebuild: the stored document was built by another converter version: project it with this one (if it has
// unprojected changes), then rebuild it from the JSON under a new epoch, so connected clients (old epoch)
// reset.
func (h *Hub) rebuild(ctx context.Context, r *room, st *roomState) error {
	if !st.unprojectedSince.IsZero() {
		if err := h.persist(ctx, r, st, true, false); err != nil {
			return err
		}
	}
	workspaceID, _ := r.workspace()
	blocks, err := content(ctx, h.database.Pool(), r.key, workspaceID)
	if err != nil {
		return err
	}
	st.resetDoc()
	writeDocument(st, blocks, r.policy())
	st.takeCaptured()
	snapshot := st.fullState()
	epoch := randomEpoch()
	tx, err := h.begin(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := timestamp.Now()
	if _, err := tx.ExecContext(ctx, kindSQL(r.key.Kind,
		"UPDATE page_collab_docs SET snapshot = $1, snapshot_seq = $2, epoch = $3, "+
			"converter_version = $4, projected_seq = $5, updated_at = $6 WHERE page_id = $7"),
		snapshot, st.lastSeq, epoch, doc.ConverterVersion(), st.lastSeq, now, r.key.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, kindSQL(r.key.Kind,
		"DELETE FROM page_collab_updates WHERE page_id = $1 AND seq <= $2"), r.key.ID, st.lastSeq); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	st.epoch = epoch
	st.projectedSeq = st.lastSeq
	st.logUpdates = 0
	st.logBytes = 0
	st.unprojectedSince = time.Time{}
	st.stateBytes = len(snapshot)
	h.setBytes(r, st)
	r.send(outbound{kind: outClose, code: CloseReset, reason: "document reset"})
	h.tell(clusterClose(r.key, CloseReset))
	return nil
}

// syncMissing stores the size of what the document holds back (ygo.PendingUpdate). Call it after each apply:
// a later update can integrate what was held back, and the size check of client updates counts it.
func (h *Hub) syncMissing(r *room, st *roomState) {
	missing := 0
	if ygo.HasPending(st.doc) {
		missing = len(ygo.PendingUpdate(st.doc))
	}
	if missing != st.missingBytes {
		st.missingBytes = missing
		h.setBytes(r, st)
	}
}

func (h *Hub) setBytes(r *room, st *roomState) {
	r.approxBytes.Store(int64((st.stateBytes + st.missingBytes) * memoryFactor))
}

func (h *Hub) memoryInUse() int64 {
	var total int64
	for _, r := range h.loadedRooms() {
		total += r.approxBytes.Load()
	}
	return total
}

// persist writes the pending batch and, as asked, the projection and a compaction, in one transaction. On
// failure the room keeps its state and retries on the next tick.
func (h *Hub) persist(ctx context.Context, r *room, st *roomState, project, compact bool) error {
	if !st.initialized {
		st.pending = nil
		return nil
	}
	key := r.key
	workspaceID, ok := r.workspace()
	if !ok {
		return ErrNotFound
	}
	tx, err := h.begin(ctx, &workspaceID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// First what the other servers wrote: the projection and the snapshot must have it.
	if err := h.catchUp(ctx, tx, r, st); err != nil {
		return err
	}
	project = project && !st.unprojectedSince.IsZero()
	if project && repair(st, r.policy(), true) {
		// The repair is an ordinary update: persisted with the batch and broadcast.
		h.queueRepair(r, st)
	}
	compact = compact && (st.logUpdates > 0 || len(st.pending) > 0)
	if len(st.pending) == 0 && !project && !compact {
		return nil
	}
	now := timestamp.Now()
	var merged []byte
	if len(st.pending) > 0 {
		if merged, err = ygo.MergeUpdates(st.pending); err != nil {
			return corrupt(err)
		}
	}
	var blocks []any
	if project {
		blocks = doc.SanitizeBlocksFor(doc.DocToBlocks(st.doc), r.policy())
	}
	var snapshot []byte
	if compact {
		snapshot = st.fullState()
	}
	seq := st.lastSeq
	if merged != nil {
		if seq, err = appendLog(ctx, tx, key, workspaceID, merged, st.lastEditor, now); err != nil {
			return err
		}
	}
	if project {
		var auditedAt *int64
		err := tx.QueryRowContext(ctx, kindSQL(key.Kind,
			"SELECT audited_at FROM page_collab_docs WHERE page_id = $1"), key.ID).Scan(&auditedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		interval := h.config.AuditInterval.Milliseconds()
		audit := st.lastEditor != nil && (auditedAt == nil || now.Int64()-*auditedAt >= interval)
		changed, err := projector(key.Kind)(ctx, tx, key.ID, workspaceID, blocks, st.lastEditor, audit, now)
		if err != nil {
			return err
		}
		audited := changed && audit
		if _, err := tx.ExecContext(ctx, kindSQL(key.Kind,
			"UPDATE page_collab_docs SET projected_seq = $1, "+
				"audited_at = CASE WHEN $2 THEN $3 ELSE audited_at END, updated_at = $4 WHERE page_id = $5"),
			seq, audited, now, now, key.ID); err != nil {
			return err
		}
	}
	if snapshot != nil {
		if err := compactLog(ctx, tx, key, snapshot, seq, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if merged != nil {
		st.logUpdates += max(st.pendingUpdates, 1)
		st.logBytes += len(merged)
	}
	st.pending = nil
	st.pendingUpdates = 0
	st.pendingSince = time.Time{}
	st.lastSeq = seq
	if project {
		st.projectedSeq = seq
		st.unprojectedSince = time.Time{}
	}
	if snapshot != nil {
		st.logUpdates = 0
		st.logBytes = 0
		st.stateBytes = len(snapshot)
		h.setBytes(r, st)
	}
	if merged != nil || compact {
		h.tell(clusterLogged(key))
	}
	return nil
}

// queueRepair queues and broadcasts the deltas of a server-side repair transaction.
func (h *Hub) queueRepair(r *room, st *roomState) {
	for _, delta := range st.takeCaptured() {
		st.stateBytes += len(delta)
		r.broadcastUpdate(0, delta)
		st.pending = append(st.pending, delta)
		st.pendingUpdates++
		if st.pendingSince.IsZero() {
			st.pendingSince = time.Now()
		}
	}
}

// persistLogged persists (and projects) after an error-tolerant attempt; logs failures.
func (h *Hub) persistLogged(ctx context.Context, r *room, st *roomState, project, compact bool) bool {
	err := h.persist(ctx, r, st, project, compact)
	switch {
	case err == nil:
		return true
	case errors.Is(err, ErrNotFound):
		// The page is gone (purged): nothing to keep.
		st.pending = nil
		st.unprojectedSince = time.Time{}
		st.closed = true
		r.send(outbound{kind: outClose, code: CloseGone, reason: "document deleted"})
	case errors.Is(err, ErrReset):
		// Another server reset the document; this room's edits since are dropped, as its clients' are.
		st.pending = nil
		st.unprojectedSince = time.Time{}
		st.closed = true
		r.send(outbound{kind: outClose, code: CloseReset, reason: "document reset"})
	default:
		slog.Warn("co-editing persistence failed", "doc", r.key.String(), "error", err.Error())
	}
	return false
}

func (h *Hub) compactionDue(st *roomState) bool {
	return st.logUpdates+st.pendingUpdates >= h.config.CompactUpdates || st.logBytes >= h.config.CompactBytes
}

// maintain is one maintenance pass: flush batches, project, compact, evict idle rooms.
func (h *Hub) maintain(ctx context.Context) {
	config := h.config
	now := time.Now()
	nowMs := h.nowMs()
	for _, r := range h.loadedRooms() {
		if !r.mu.TryLock() {
			continue
		}
		st := r.st
		if st.closed {
			h.forget(r)
			r.mu.Unlock()
			continue
		}
		idleFor := time.Duration(max(nowMs-r.idleSinceMs.Load(), 0)) * time.Millisecond
		evict := st.connections == 0 && (idleFor >= config.RoomTTL || !st.initialized)
		projectDue := !st.unprojectedSince.IsZero() &&
			(now.Sub(st.lastChange) >= config.ProjectIdle || now.Sub(st.unprojectedSince) >= config.ProjectMaxDelay)
		flushDue := !st.pendingSince.IsZero() && now.Sub(st.pendingSince) >= config.FlushAfter
		if evict {
			if h.persistLogged(ctx, r, st, true, true) || st.closed {
				st.closed = true
				h.forget(r)
			}
		} else if projectDue || flushDue {
			h.persistLogged(ctx, r, st, projectDue, h.compactionDue(st))
		}
		r.mu.Unlock()
	}
	h.enforceBudget(ctx, false)
}

// enforceBudget evicts idle rooms (no connections), least recently used first, while the loaded documents
// exceed the memory budget. It returns whether the budget holds afterwards (with forNew, with room for one
// more document).
func (h *Hub) enforceBudget(ctx context.Context, forNew bool) bool {
	budget := int64(h.config.MemoryBudgetBytes)
	fits := func(used int64) bool {
		if forNew {
			return used < budget
		}
		return used <= budget
	}
	if fits(h.memoryInUse()) {
		return true
	}
	var idle []*room
	for _, r := range h.loadedRooms() {
		if r.connections.Load() == 0 {
			idle = append(idle, r)
		}
	}
	sortByIdleSince(idle)
	for _, r := range idle {
		if fits(h.memoryInUse()) {
			return true
		}
		if !r.mu.TryLock() {
			continue
		}
		st := r.st
		if st.connections == 0 {
			if h.persistLogged(ctx, r, st, true, true) || st.closed {
				st.closed = true
				h.forget(r)
			}
		}
		r.mu.Unlock()
	}
	return fits(h.memoryInUse())
}

func sortByIdleSince(rooms []*room) {
	for i := 1; i < len(rooms); i++ {
		for j := i; j > 0 && rooms[j].idleSinceMs.Load() < rooms[j-1].idleSinceMs.Load(); j-- {
			rooms[j], rooms[j-1] = rooms[j-1], rooms[j]
		}
	}
}

func writeDocument(st *roomState, blocks []any, policy doc.LinkPolicy) {
	sanitized := doc.SanitizeBlocksFor(blocks, policy)
	txn := st.doc.WriteTxn()
	doc.WriteBlocks(txn, ygo.XmlFragmentIn(txn, doc.Fragment), sanitized)
	txn.Commit()
}

// repair runs the mention (and, with links, the link / file URL) repair on the document; the deltas land in
// captured.
func repair(st *roomState, policy doc.LinkPolicy, links bool) bool {
	txn := st.doc.WriteTxn()
	changed := doc.RepairDocumentFor(txn, ygo.XmlFragmentIn(txn, doc.Fragment), policy, links)
	txn.Commit()
	return changed
}

// tooDeep reports whether the document nests deeper than doc.MaxXMLDepth.
func tooDeep(st *roomState) bool {
	fragment := ygo.NewXmlFragment(st.doc, doc.Fragment)
	txn := st.doc.ReadTxn()
	defer txn.Close()
	return doc.TooDeep(fragment)
}

// updateTooDeep reports whether applying update could nest the document too deeply (doc.UpdateTooDeep).
// While the document holds structs back for missing dependencies, they integrate at once when those
// arrive, so the check reads the full state (which includes them) merged with update: a waiting part can
// land under an ancestor that is already integrated. A document that is shallow enough before plus such an
// update stays within twice the limit, which the library handles; the check after applying refuses it.
func updateTooDeep(st *roomState, update []byte) (bool, error) {
	deep, err := doc.UpdateTooDeep(update)
	if err != nil || deep {
		return deep, err
	}
	if !ygo.HasPending(st.doc) {
		return false, nil
	}
	merged, err := ygo.MergeUpdates([][]byte{ygo.EncodeStateAsUpdate(st.doc), update})
	if err != nil {
		return false, err
	}
	return doc.UpdateTooDeep(merged)
}

func randomEpoch() string { return strings.ReplaceAll(id.New().String(), "-", "") }

// generation is the epoch of documents without a collaborative document (rotated by backup restores).
func generation(ctx context.Context, q db.Querier) (string, error) {
	var g string
	err := q.QueryRowContext(ctx, "SELECT generation FROM page_collab_meta WHERE id = 1").Scan(&g)
	return g, err
}

func appendLog(ctx context.Context, tx *sql.Tx, key DocKey, workspaceID id.ID, data []byte, userID *id.ID,
	now timestamp.Millis) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, kindSQL(key.Kind,
		"INSERT INTO page_collab_updates (page_id, workspace_id, data, user_id, created_at) "+
			"VALUES ($1, $2, $3, $4, $5) RETURNING seq"),
		key.ID, workspaceID, data, userID, now).Scan(&seq)
	return seq, err
}

func compactLog(ctx context.Context, tx *sql.Tx, key DocKey, snapshot []byte, seq int64, now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, kindSQL(key.Kind,
		"UPDATE page_collab_docs SET snapshot = $1, snapshot_seq = $2, updated_at = $3 WHERE page_id = $4"),
		snapshot, seq, now, key.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, kindSQL(key.Kind,
		"DELETE FROM page_collab_updates WHERE page_id = $1 AND seq <= $2"), key.ID, seq)
	return err
}
