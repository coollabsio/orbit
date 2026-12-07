package collab

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sort"

	ygo "github.com/Deln0r/ygo"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Write is a server-side replacement of a document, holding the room lock until it is committed or closed
// (CollabWrite; see Hub.Write). Always `defer w.Close()`: closing it after Replace or Prepare without Commit
// (the transaction failed) discards the room, so its clients reload from storage.
type Write struct {
	hub  *Hub
	room *room
	st   *roomState // nil once committed or closed
	// staged is what Prepare changed: its deltas, merged as the update log stores them, and the log row
	// Store wrote.
	staged *staged
	// touched: the in-memory document is ahead of storage until the caller commits.
	touched bool
	// rebuilt: the stored document was rebuilt under a new epoch (another server's rooms must reset).
	rebuilt bool
}

type staged struct {
	deltas [][]byte
	update []byte
	seq    int64
}

// Write locks the document for a server-side content replacement. Pending edits are written and projected
// first, so the caller's transaction reads the current stored content. Call it before the caller's write
// transaction (the locking rule).
func (h *Hub) Write(ctx context.Context, key DocKey) (*Write, error) {
	live := h.lookup(key) != nil
	r, err := h.roomFor(ctx, key, false)
	if err != nil {
		return nil, err
	}
	st := r.st
	// A write that loaded a stored document (bulk writes load one for each item) respects the memory budget
	// like a new connection: idle rooms go first, and if that is not enough the write is refused.
	if !live && st.initialized && !h.enforceBudget(ctx, false) {
		if st.connections == 0 {
			st.closed = true
			h.forget(r)
		}
		r.mu.Unlock()
		return nil, ErrOverloaded
	}
	if st.initialized && (!st.unprojectedSince.IsZero() || len(st.pending) > 0) {
		if err := h.persist(ctx, r, st, true, false); err != nil {
			r.mu.Unlock()
			return nil, err
		}
	}
	return &Write{hub: h, room: r, st: st}, nil
}

// CurrentBlocks are the live document's blocks after catching up with what other servers wrote; ok is false
// for a document without a collaborative document. Read outside a transaction: Store checks that nothing came
// in since.
func (w *Write) CurrentBlocks(ctx context.Context) (blocks []any, ok bool, err error) {
	if w.st == nil || !w.st.initialized {
		return nil, false, nil
	}
	if w.hub.shared() {
		if err := w.hub.catchUpOrReset(ctx, w.hub.database.Pool(), w.room, w.st); err != nil {
			return nil, false, err
		}
	}
	return doc.DocToBlocks(w.st.doc), true, nil
}

// Blocks are the blocks of the document as this room holds it (no catching up, so after Prepare they are the
// prepared change); ok is false for a document without a collaborative document.
func (w *Write) Blocks() (blocks []any, ok bool) {
	if w.st == nil || !w.st.initialized {
		return nil, false
	}
	return doc.DocToBlocks(w.st.doc), true
}

// Prepare changes the document in memory to blocks (sanitized) as one transaction of small edits
// (doc.ReconcileBlocks), the slow part of a replacement, so it runs before the caller's write transaction;
// Store writes it there. Nothing for a document without a collaborative document, or when the document
// already reads as blocks.
func (w *Write) Prepare(blocks []any) error {
	if w.st == nil || !w.st.initialized {
		return nil
	}
	sanitized := doc.SanitizeBlocksFor(blocks, w.room.policy())
	txn := w.st.doc.WriteTxn()
	doc.ReconcileBlocks(txn, ygo.XmlFragmentIn(txn, doc.Fragment), sanitized)
	txn.Commit()
	deltas := w.st.takeCaptured()
	if len(deltas) == 0 {
		return nil
	}
	w.touched = true
	update, err := ygo.MergeUpdates(deltas)
	if err != nil {
		return corrupt(err)
	}
	w.staged = &staged{deltas: deltas, update: update}
	return nil
}

// Store appends what Prepare changed to the update log inside the caller's write transaction tx. It returns
// false, and writes nothing, when other servers changed the document since it was read: the change was made
// to an outdated document (closing w then discards the room).
func (w *Write) Store(ctx context.Context, tx *sql.Tx, actorID id.ID, now timestamp.Millis) (bool, error) {
	if w.st == nil || !w.st.initialized {
		return true, nil
	}
	seen := w.st.lastSeq
	if err := w.hub.catchUpOrReset(ctx, tx, w.room, w.st); err != nil {
		return false, err
	}
	if w.st.lastSeq != seen {
		return false, nil
	}
	if w.staged == nil {
		return true, nil
	}
	workspaceID, ok := w.room.workspace()
	if !ok {
		return false, ErrNotFound
	}
	seq, err := appendLog(ctx, tx, w.room.key, workspaceID, w.staged.update, &actorID, now)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, kindSQL(w.room.key.Kind,
		"UPDATE page_collab_docs SET projected_seq = $1, updated_at = $2 WHERE page_id = $3"),
		seq, now, w.room.key.ID); err != nil {
		return false, err
	}
	w.staged.seq = seq
	return true, nil
}

// Replace changes the document to blocks inside the caller's write transaction tx and appends it to the
// update log (Prepare and Store in one); nothing when the document already reads as blocks. content_json is
// the caller's to write in the same transaction.
func (w *Write) Replace(ctx context.Context, tx *sql.Tx, blocks []any, actorID id.ID, now timestamp.Millis) error {
	if w.st == nil {
		return nil
	}
	key := w.room.key
	if !w.st.initialized {
		// Another server may have stored the document after this room was loaded (it opened the document
		// first, from the content this write replaces). Rebuild that document from the new blocks under a new
		// epoch, so its clients reset and load this write.
		var stored string
		err := tx.QueryRowContext(ctx, kindSQL(key.Kind, "SELECT epoch FROM page_collab_docs WHERE page_id = $1"),
			key.ID).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		sanitized := doc.SanitizeBlocksFor(blocks, w.room.policy())
		if _, err := tx.ExecContext(ctx, kindSQL(key.Kind,
			"UPDATE page_collab_docs SET snapshot = $1, snapshot_seq = 0, epoch = $2, "+
				"converter_version = $3, projected_seq = 0, updated_at = $4 WHERE page_id = $5"),
			doc.BlocksToUpdate(sanitized, 0), randomEpoch(), doc.ConverterVersion(), now, key.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, kindSQL(key.Kind,
			"DELETE FROM page_collab_updates WHERE page_id = $1"), key.ID); err != nil {
			return err
		}
		w.rebuilt = true
		return nil
	}
	// The caller's write transaction: the replacement goes after every row it can see.
	if err := w.hub.catchUpOrReset(ctx, tx, w.room, w.st); err != nil {
		return err
	}
	if err := w.Prepare(blocks); err != nil {
		return err
	}
	_, err := w.Store(ctx, tx, actorID, now)
	return err
}

// Commit is called after the caller's transaction committed: the replacement goes to every connection.
func (w *Write) Commit() {
	st := w.st
	if st == nil {
		return
	}
	w.st = nil
	defer w.room.mu.Unlock()
	if w.rebuilt {
		// Other servers' rooms hold the replaced document.
		w.hub.tell(clusterClose(w.room.key, CloseReset))
	}
	if s := w.staged; s != nil {
		w.staged = nil
		for _, delta := range s.deltas {
			st.stateBytes += len(delta)
			w.room.broadcastUpdate(0, delta)
		}
		st.lastSeq = s.seq
		st.projectedSeq = s.seq
		st.logUpdates++
		st.logBytes += len(s.update)
		w.hub.setBytes(w.room, st)
		w.hub.tell(clusterLogged(w.room.key))
	}
	if st.connections == 0 {
		// Written through: nothing to keep in memory for a document nobody has open.
		w.room.idleSinceMs.Store(0)
	}
	w.touched = false
}

// Close releases the room (CollabWrite's Drop). After Commit it does nothing; without Commit, a document
// changed in memory is discarded: clients reconnect and resync against the stored state.
func (w *Write) Close() {
	st := w.st
	if st == nil {
		return
	}
	w.st = nil
	defer w.room.mu.Unlock()
	if w.touched {
		st.closed = true
		w.room.send(outbound{kind: outClose, code: CloseOverloaded, reason: "document reloaded"})
		w.hub.forget(w.room)
	} else if st.connections == 0 {
		w.room.idleSinceMs.Store(0)
	}
}

// Lock is a page lock change in progress, holding the room (CollabLock; see Hub.LockChange). Always
// `defer l.Close()`; closing it without Commit changes nothing.
type Lock struct {
	hub  *Hub
	room *room
	st   *roomState
}

// LockChange holds the page's room for a lock change (taken before the caller's transaction, like Write), so
// no client update slips in between the commit and the flag.
func (h *Hub) LockChange(ctx context.Context, key DocKey) (*Lock, error) {
	r, err := h.roomFor(ctx, key, false)
	if err != nil {
		return nil, err
	}
	return &Lock{hub: h, room: r, st: r.st}, nil
}

// Commit is called after the lock change committed: from now on the room ignores (locked) or accepts content
// updates, and every connection is closed with 4423 so its client reloads the page (lock state) and resyncs a
// fresh document.
func (l *Lock) Commit(locked bool) {
	st := l.st
	if st == nil {
		return
	}
	l.st = nil
	defer l.room.mu.Unlock()
	if st.locked != locked {
		st.locked = locked
		reason := "page unlocked"
		if locked {
			reason = "page locked"
		}
		l.room.send(outbound{kind: outClose, code: CloseLockChanged, reason: reason})
	}
	// The other servers' rooms reload the lock with the document.
	l.hub.tell(clusterClose(l.room.key, CloseLockChanged))
	if st.connections == 0 {
		l.room.idleSinceMs.Store(0)
	}
}

// Close releases the room (CollabLock's Drop).
func (l *Lock) Close() {
	st := l.st
	if st == nil {
		return
	}
	l.st = nil
	if st.connections == 0 {
		l.room.idleSinceMs.Store(0)
	}
	l.room.mu.Unlock()
}

// FlushPage is Flush of a page.
func (h *Hub) FlushPage(ctx context.Context, pageID id.ID) { h.Flush(ctx, PageKey(pageID)) }

// Flush writes pending edits of the document (if it is loaded) and projects them into its stored content now
// (before duplicate, history, reads). With other servers, it also projects the edits they logged and did not
// project yet.
func (h *Hub) Flush(ctx context.Context, key DocKey) {
	if r := h.lookup(key); r != nil {
		r.mu.Lock()
		if !r.st.closed {
			h.persistLogged(ctx, r, r.st, true, false)
		}
		r.mu.Unlock()
		return
	}
	if !h.shared() {
		return
	}
	var behind db.Flag
	err := h.database.Pool().QueryRowContext(ctx, kindSQL(key.Kind,
		"SELECT EXISTS (SELECT 1 FROM page_collab_docs JOIN page_collab_updates "+
			"ON page_collab_updates.page_id = page_collab_docs.page_id "+
			"AND page_collab_updates.seq > page_collab_docs.projected_seq "+
			"WHERE page_collab_docs.page_id = $1)"), key.ID).Scan(&behind)
	if err != nil || !bool(behind) {
		return
	}
	// Loading reads the log and marks what was not projected.
	r, err := h.roomFor(ctx, key, false)
	if err != nil {
		slog.Warn("co-editing flush failed", "doc", key.String(), "error", err.Error())
		return
	}
	h.persistLogged(ctx, r, r.st, true, false)
	r.mu.Unlock()
}

// FlushWorkspace is Flush for every loaded document of the workspace, and with other servers for every
// document of it with edits that were not projected.
func (h *Hub) FlushWorkspace(ctx context.Context, workspaceID id.ID) {
	var docs []DocKey
	for _, r := range h.loadedRooms() {
		if ws, ok := r.workspace(); ok && ws == workspaceID {
			docs = append(docs, r.key)
		}
	}
	if h.shared() {
		for _, kind := range []DocKind{KindPage, KindTask} {
			rows, err := h.database.Pool().QueryContext(ctx, kindSQL(kind,
				"SELECT DISTINCT page_collab_docs.page_id FROM page_collab_docs "+
					"JOIN page_collab_updates ON page_collab_updates.page_id = page_collab_docs.page_id "+
					"AND page_collab_updates.seq > page_collab_docs.projected_seq "+
					"WHERE page_collab_docs.workspace_id = $1"), workspaceID)
			if err != nil {
				continue
			}
			for rows.Next() {
				var docID string
				if rows.Scan(&docID) != nil {
					continue
				}
				if parsed, err := id.Parse(docID); err == nil {
					docs = append(docs, DocKey{Kind: kind, ID: parsed})
				}
			}
			rows.Close()
		}
		sort.Slice(docs, func(i, j int) bool {
			if (docs[i].Kind == KindTask) != (docs[j].Kind == KindTask) {
				return docs[j].Kind == KindTask
			}
			return docs[i].ID.String() < docs[j].ID.String()
		})
		unique := docs[:0]
		for i, key := range docs {
			if i == 0 || key != docs[i-1] {
				unique = append(unique, key)
			}
		}
		docs = unique
	}
	for _, key := range docs {
		h.Flush(ctx, key)
	}
}

// Shutdown is the server's shutdown: it writes and projects every document and closes every connection (1012).
func (h *Hub) Shutdown(ctx context.Context) {
	h.stopping.Store(true)
	for _, r := range h.loadedRooms() {
		r.mu.Lock()
		if !r.st.closed {
			h.persistLogged(ctx, r, r.st, true, true)
			r.st.closed = true
		}
		r.send(outbound{kind: outClose, code: CloseRestart, reason: "server restarting"})
		h.forget(r)
		r.mu.Unlock()
	}
}
