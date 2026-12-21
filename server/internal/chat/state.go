package chat

// state.go: each member's read state: cursors, unread and mention counters,
// notify level, favorites and thread follows.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// maxRestore is the cursors that one RestoreRead call may put back.
const maxRestore = 1000

// baselineChunk is the conversations whose thread baselines go in one unreadThreads query: two binds each, far
// below the bind limits of SQLite and Postgres.
const baselineChunk = 500

type StateUpdate struct {
	Notify   *NotifyLevel
	Favorite *bool
}

// ReadSnapshot is the states that "mark all as read" changed, as they were before, so the caller can undo it.
type ReadSnapshot struct {
	States  []ConversationStateRecord `json:"states"`
	Threads []ThreadStateRecord       `json:"threads"`
}

type ConversationCursor struct {
	ConversationID    id.ID
	LastReadMessageID *id.ID
}

type ThreadCursor struct {
	RootID          id.ID
	LastReadReplyID *id.ID
}

func jsonStrings(values []string) (string, error) {
	raw, err := json.Marshal(values)
	return string(raw), err
}

// RequireMember is ErrNotFound unless the caller is a member of the workspace.
func (s *Store) RequireMember(ctx context.Context, workspaceID, actorID id.ID) error {
	_, err := loadActor(ctx, s.db.Pool(), workspaceID, actorID)
	return err
}

// ListStates is the caller's state in every conversation it is a member of. Read from the counters: no message
// is counted here.
func (s *Store) ListStates(ctx context.Context, workspaceID, actorID id.ID) ([]ConversationStateRecord, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	return memberStates(ctx, tx,
		"SELECT "+conversationColumns+", "+memberColumns+" FROM chat_members m "+
			"JOIN chat_conversations c ON c.id = m.conversation_id "+
			"WHERE m.workspace_id = $1 AND m.user_id = $2 AND c.archived_at IS NULL AND "+reachableDm,
		workspaceID, actorID)
}

func memberStates(ctx context.Context, q db.Querier, query string, args ...any) ([]ConversationStateRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := []ConversationStateRecord{}
	for rows.Next() {
		c, m, err := scanConversationMember(rows)
		if err != nil {
			return nil, err
		}
		states = append(states, m.state(c))
	}
	return states, rows.Err()
}

// MarkRead reads the conversation up to its newest message. Writes nothing when it is read already, so a client
// that repeats the call costs one read.
func (s *Store) MarkRead(ctx context.Context, workspaceID, actorID, conversationID id.ID) (*Written[ConversationStateRecord], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	m, err := a.requireMember()
	if err != nil {
		return nil, err
	}
	e := &events{}
	newest, err := newestMainID(ctx, tx, conversationID)
	if err != nil {
		return nil, err
	}
	read := m.ReadCount == a.conversation.MessageCount && m.MentionCount == 0 && m.BroadcastCount == 0 &&
		(newest == nil || sameID(m.LastReadMessageID, newest))
	if read {
		return writtenOnly(e, m.state(a.conversation)), nil
	}
	cursor := newest
	if cursor == nil {
		cursor = m.LastReadMessageID
	}
	marked, err := markReadTo(ctx, tx, conversationID, actorID, cursor)
	if err != nil {
		return nil, err
	}
	if marked {
		e.inbox = append(e.inbox, actorID)
	}
	state, err := emitState(ctx, tx, workspaceID, conversationID, actorID, e)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, state)
}

// MarkUnread moves the read cursor to just before the message. For a thread reply it is the thread's cursor
// that moves, and the caller follows the thread so that it can show as unread.
func (s *Store) MarkUnread(ctx context.Context, workspaceID, actorID, messageID id.ID) (*Written[ConversationStateRecord], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, message, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, messageID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	conversationID := message.ConversationID
	e := &events{}
	if message.ThreadRootID != nil && !message.AlsoInChannel {
		rootID := *message.ThreadRootID
		root, err := s.loadMessage(ctx, tx, rootID)
		if err != nil {
			return nil, err
		}
		if root == nil {
			return nil, ErrNotFound
		}
		previous, err := optionalID(tx.QueryRowContext(ctx,
			"SELECT id FROM chat_messages WHERE thread_root_id = $1 AND id < $2 ORDER BY id DESC LIMIT 1",
			rootID, message.ID))
		if err != nil {
			return nil, err
		}
		if err := setThreadCursor(ctx, tx, workspaceID, root, actorID, previous, true); err != nil {
			return nil, err
		}
		if _, err := emitThreadState(ctx, tx, root, actorID, e); err != nil {
			return nil, err
		}
	} else {
		previous, err := optionalID(tx.QueryRowContext(ctx,
			"SELECT id FROM chat_messages m WHERE m.conversation_id = $1 "+
				"AND (m.thread_root_id IS NULL OR m.also_in_channel = 1) AND m.id < $2 "+
				"ORDER BY m.id DESC LIMIT 1", conversationID, message.ID))
		if err != nil {
			return nil, err
		}
		if err := setCursor(ctx, tx, a.conversation, actorID, previous); err != nil {
			return nil, err
		}
	}
	state, err := emitState(ctx, tx, workspaceID, conversationID, actorID, e)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, state)
}

// optionalID scans one id; nil for no row.
func optionalID(row *sql.Row) (*id.ID, error) {
	var value id.ID
	err := row.Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// MarkThreadRead reads a thread up to its newest reply. It does not make the caller follow the thread.
func (s *Store) MarkThreadRead(ctx context.Context, workspaceID, actorID, rootID id.ID) (*Written[ThreadStateRecord], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	root, err := s.loadRoot(ctx, tx, workspaceID, actorID, rootID)
	if err != nil {
		return nil, err
	}
	current, err := loadThreadMember(ctx, tx, rootID, actorID)
	if err != nil {
		return nil, err
	}
	following := current != nil && current.Following
	if err := upsertThreadMember(ctx, tx, workspaceID, root, actorID, &threadMember{
		Following:       following,
		LastReadReplyID: root.lastReplyID,
		ReadReplyCount:  root.ReplyCount,
	}); err != nil {
		return nil, err
	}
	e := &events{}
	state, err := emitThreadState(ctx, tx, root, actorID, e)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, state)
}

// SetThreadFollow: following starts from now: older replies do not turn unread.
func (s *Store) SetThreadFollow(ctx context.Context, workspaceID, actorID, rootID id.ID, following bool) (*Written[ThreadStateRecord], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	root, err := s.loadRoot(ctx, tx, workspaceID, actorID, rootID)
	if err != nil {
		return nil, err
	}
	current, err := loadThreadMember(ctx, tx, rootID, actorID)
	if err != nil {
		return nil, err
	}
	starts := following && !(current != nil && current.Following)
	var m threadMember
	if current != nil && !starts {
		m = *current
		m.Following = following
	} else {
		m = threadMember{Following: following, LastReadReplyID: root.lastReplyID, ReadReplyCount: root.ReplyCount}
	}
	if err := upsertThreadMember(ctx, tx, workspaceID, root, actorID, &m); err != nil {
		return nil, err
	}
	e := &events{}
	state, err := emitThreadState(ctx, tx, root, actorID, e)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, state)
}

// MarkAllRead reads every conversation and thread that has something unread. Returns their states as they were,
// for RestoreRead. It reads at most maxRestore threads, so that the undo accepts the snapshot; the others stay
// unread for a next call.
func (s *Store) MarkAllRead(ctx context.Context, workspaceID, actorID id.ID) (*Written[ReadSnapshot], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	e := &events{}
	states, err := memberStates(ctx, tx,
		"SELECT "+conversationColumns+", "+memberColumns+" FROM chat_members m "+
			"JOIN chat_conversations c ON c.id = m.conversation_id "+
			"WHERE m.workspace_id = $1 AND m.user_id = $2 AND c.archived_at IS NULL "+
			"AND c.message_count > m.read_count AND "+reachableDm,
		workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	for _, state := range states {
		newest, err := newestMainID(ctx, tx, state.ConversationID)
		if err != nil {
			return nil, err
		}
		cursor := newest
		if cursor == nil {
			cursor = state.LastReadMessageID
		}
		marked, err := markReadTo(ctx, tx, state.ConversationID, actorID, cursor)
		if err != nil {
			return nil, err
		}
		if marked && !containsID(e.inbox, actorID) {
			e.inbox = append(e.inbox, actorID)
		}
		if _, err := emitState(ctx, tx, workspaceID, state.ConversationID, actorID, e); err != nil {
			return nil, err
		}
	}

	roots, err := scanIDs(ctx, tx,
		"SELECT t.root_id FROM chat_thread_members t JOIN chat_messages r ON r.id = t.root_id "+
			"WHERE t.workspace_id = $1 AND t.user_id = $2 AND t.following = 1 "+
			"AND r.reply_count > t.read_reply_count", workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	threads := []ThreadStateRecord{}
	for _, rootID := range roots {
		if len(threads) >= maxRestore {
			break
		}
		root, err := s.loadMessage(ctx, tx, rootID)
		if err != nil {
			return nil, err
		}
		m, err := loadThreadMember(ctx, tx, rootID, actorID)
		if err != nil {
			return nil, err
		}
		if root == nil || m == nil {
			continue
		}
		threads = append(threads, m.state(root))
		if err := upsertThreadMember(ctx, tx, workspaceID, root, actorID, &threadMember{
			Following:       true,
			LastReadReplyID: root.lastReplyID,
			ReadReplyCount:  root.ReplyCount,
		}); err != nil {
			return nil, err
		}
		if _, err := emitThreadState(ctx, tx, root, actorID, e); err != nil {
			return nil, err
		}
	}
	// Threads the caller does not follow: those of conversations it has not muted. A thread without a row gets
	// one, and its snapshot cursor puts the same replies back to unread.
	unread, err := s.unreadThreads(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	for _, thread := range unread {
		if len(threads) >= maxRestore {
			break
		}
		if thread.state.Following {
			continue
		}
		root, err := s.loadMessage(ctx, tx, thread.state.RootID)
		if err != nil {
			return nil, err
		}
		if root == nil {
			continue
		}
		threads = append(threads, thread.state)
		if err := upsertThreadMember(ctx, tx, workspaceID, root, actorID, &threadMember{
			Following:       false,
			LastReadReplyID: root.lastReplyID,
			ReadReplyCount:  root.ReplyCount,
		}); err != nil {
			return nil, err
		}
		if _, err := emitThreadState(ctx, tx, root, actorID, e); err != nil {
			return nil, err
		}
	}
	return finish(ctx, tx, e, ReadSnapshot{States: states, Threads: threads})
}

// RestoreRead puts read cursors back (the undo of MarkAllRead) and counts again from them. Cursors of
// conversations and threads that are gone, or that the caller left, are skipped.
func (s *Store) RestoreRead(ctx context.Context, workspaceID, actorID id.ID, states []ConversationCursor, threads []ThreadCursor) (*Written[struct{}], error) {
	if len(states) > maxRestore {
		return nil, invalid("states")
	}
	if len(threads) > maxRestore {
		return nil, invalid("threads")
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	e := &events{}
	for _, cursor := range lastOfEach(states, func(c ConversationCursor) id.ID { return c.ConversationID }) {
		a, err := loadAccess(ctx, tx, workspaceID, actorID, cursor.ConversationID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if a.member == nil {
			continue
		}
		if err := setCursor(ctx, tx, a.conversation, actorID, cursor.LastReadMessageID); err != nil {
			return nil, err
		}
		if _, err := emitState(ctx, tx, workspaceID, cursor.ConversationID, actorID, e); err != nil {
			return nil, err
		}
	}
	for _, cursor := range lastOfEach(threads, func(c ThreadCursor) id.ID { return c.RootID }) {
		root, err := s.loadRoot(ctx, tx, workspaceID, actorID, cursor.RootID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		m, err := loadThreadMember(ctx, tx, root.ID, actorID)
		if err != nil {
			return nil, err
		}
		if m == nil {
			continue
		}
		if err := setThreadCursor(ctx, tx, workspaceID, root, actorID, cursor.LastReadReplyID, m.Following); err != nil {
			return nil, err
		}
		if _, err := emitThreadState(ctx, tx, root, actorID, e); err != nil {
			return nil, err
		}
	}
	return finish(ctx, tx, e, struct{}{})
}

// UpdateState sets the notify level and the favorite flag. A change of the notify level needs no recount:
// @channel and @here have their own counter, which a muted conversation does not show.
func (s *Store) UpdateState(ctx context.Context, workspaceID, actorID, conversationID id.ID, update StateUpdate) (*Written[ConversationStateRecord], error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	m, err := a.requireMember()
	if err != nil {
		return nil, err
	}
	notify, favorite := m.Notify, m.Favorite
	if update.Notify != nil {
		notify = *update.Notify
	}
	if update.Favorite != nil {
		favorite = *update.Favorite
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_members SET notify = $1, favorite = $2 WHERE conversation_id = $3 AND user_id = $4",
		string(notify), db.Flag(favorite), conversationID, actorID); err != nil {
		return nil, err
	}
	e := &events{}
	state, err := emitState(ctx, tx, workspaceID, conversationID, actorID, e)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, state)
}

// UserState is a state of one user, for the live socket.
type UserState[T any] struct {
	UserID id.ID
	State  T
}

// StatesFor is the states of userIDs in a conversation, for those who are members of it. Read outside the
// write's transaction: the states are absolute, so one that is read a moment later is still right.
func (s *Store) StatesFor(ctx context.Context, conversationID id.ID, userIDs []id.ID) ([]UserState[ConversationStateRecord], error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT "+conversationColumns+", "+memberColumns+", m.user_id FROM chat_members m "+
			"JOIN chat_conversations c ON c.id = m.conversation_id "+
			"WHERE m.conversation_id = $1 AND m.user_id "+s.inIDs(2),
		conversationID, idList(userIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []UserState[ConversationStateRecord]
	for rows.Next() {
		var userID id.ID
		c, m, err := scanConversationMember(rows, &userID)
		if err != nil {
			return nil, err
		}
		states = append(states, UserState[ConversationStateRecord]{userID, m.state(c)})
	}
	return states, rows.Err()
}

// ThreadStatesFor is the thread states of those of userIDs who follow the thread and can read its conversation.
func (s *Store) ThreadStatesFor(ctx context.Context, rootID id.ID, userIDs []id.ID) ([]UserState[ThreadStateRecord], error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	root, err := s.loadMessage(ctx, conn, rootID)
	if err != nil || root == nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx,
		"SELECT user_id, last_read_reply_id, read_reply_count, mention_count "+
			"FROM chat_thread_members WHERE root_id = $1 AND following = 1 "+
			"AND user_id "+s.inIDs(2)+" "+
			"AND EXISTS (SELECT 1 FROM chat_conversations c "+
			"WHERE c.id = chat_thread_members.conversation_id "+
			"AND ("+publicFor("chat_thread_members.user_id")+" OR EXISTS ( "+
			"SELECT 1 FROM chat_members m WHERE m.conversation_id = c.id "+
			"AND m.user_id = chat_thread_members.user_id)) "+
			"AND "+reachableDm+")",
		rootID, idList(userIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []UserState[ThreadStateRecord]
	for rows.Next() {
		var (
			userID id.ID
			m      = threadMember{Following: true}
		)
		if err := rows.Scan(&userID, &m.LastReadReplyID, &m.ReadReplyCount, &m.MentionCount); err != nil {
			return nil, err
		}
		states = append(states, UserState[ThreadStateRecord]{userID, m.state(root)})
	}
	return states, rows.Err()
}

// TypingRecipients is who sees that actorID types in a conversation. Only a member may say so.
func (s *Store) TypingRecipients(ctx context.Context, workspaceID, actorID, conversationID id.ID) (live.Recipients, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return live.Recipients{}, err
	}
	defer conn.Close()
	a, err := loadAccess(ctx, conn, workspaceID, actorID, conversationID)
	if err != nil {
		return live.Recipients{}, err
	}
	if _, err := a.requireMember(); err != nil {
		return live.Recipients{}, err
	}
	if err := a.requireOpen(); err != nil {
		return live.Recipients{}, err
	}
	if a.conversation.Kind == KindPublic {
		return live.Workspace(), nil
	}
	members, err := memberIDs(ctx, conn, conversationID)
	if err != nil {
		return live.Recipients{}, err
	}
	return live.Users(members...), nil
}

// loadRoot is a thread root that the caller can read.
func (s *Store) loadRoot(ctx context.Context, q db.Querier, workspaceID, actorID, rootID id.ID) (*MessageRecord, error) {
	_, root, err := s.loadMessageAccess(ctx, q, workspaceID, actorID, rootID)
	if err != nil {
		return nil, err
	}
	if root.ThreadRootID != nil {
		return nil, ErrNotFound
	}
	return root, nil
}

func newestMainID(ctx context.Context, q db.Querier, conversationID id.ID) (*id.ID, error) {
	return optionalID(q.QueryRowContext(ctx, newestMainSQL, conversationID))
}

const newestMainSQL = "SELECT id FROM chat_messages m WHERE m.conversation_id = $1 " +
	"AND (m.thread_root_id IS NULL OR m.also_in_channel = 1) ORDER BY m.id DESC LIMIT 1"

// unreadCountSQL is the unread messages of a member after a cursor (or all of them), and how many of them have
// @channel or @here. Binds: conversation, member, cursor.
func unreadCountSQL(bounded bool) string {
	after := ""
	if bounded {
		after = "AND m.id > $3"
	}
	return "SELECT COUNT(*) AS unread, CAST(COALESCE(SUM(CASE WHEN m.mention_channel <> 0 OR m.mention_here <> 0 THEN 1 ELSE 0 END), 0) AS BIGINT) AS broadcasts " +
		"FROM chat_messages m WHERE m.conversation_id = $1 " +
		"AND (m.thread_root_id IS NULL OR m.also_in_channel = 1) AND m.kind = 'message' " +
		"AND m.deleted_at IS NULL AND (m.author_id <> $2 OR m.webhook_id IS NOT NULL OR m.bot_kind IS NOT NULL) " + after
}

// mentionCountSQL is the main-list messages after a cursor that mention a member. Binds: member, conversation,
// cursor.
func mentionCountSQL(bounded bool) string {
	after := ""
	if bounded {
		after = "AND message_id > $3"
	}
	return "SELECT COUNT(*) FROM chat_message_mentions WHERE user_id = $1 AND conversation_id = $2 " +
		"AND in_main = 1 " + after
}

// emitState is the caller's state after a change, as an event for the caller.
func emitState(ctx context.Context, q db.Querier, workspaceID, conversationID, userID id.ID, e *events) (ConversationStateRecord, error) {
	state, err := currentState(ctx, q, workspaceID, conversationID, userID)
	if err != nil {
		return ConversationStateRecord{}, err
	}
	if state == nil {
		return ConversationStateRecord{}, ErrNotFound
	}
	e.user(userID, StateChanged{State: *state})
	return *state, nil
}

func emitThreadState(ctx context.Context, q db.Querier, root *MessageRecord, userID id.ID, e *events) (ThreadStateRecord, error) {
	m, err := loadThreadMember(ctx, q, root.ID, userID)
	if err != nil {
		return ThreadStateRecord{}, err
	}
	if m == nil {
		return ThreadStateRecord{}, ErrNotFound
	}
	state := m.state(root)
	e.user(userID, ThreadChanged{State: state})
	return state, nil
}

// unreadThread is a thread with unread replies, for the Unreads view and "mark all as read".
type unreadThread struct {
	state       ThreadStateRecord
	lastReplyID *id.ID
}

// unreadThreads is the threads with unread replies, followed or not, in the open conversations the caller is a
// member of and has not muted, newest reply first. A thread the caller has no state in counts the replies after
// its thread baseline (threadBaseline).
func (s *Store) unreadThreads(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) ([]unreadThread, error) {
	scope := "m.workspace_id = $1 AND m.user_id = $2 AND m.notify <> 'muted' " +
		"AND c.archived_at IS NULL AND " + reachableDm
	var threads []unreadThread
	rows, err := q.QueryContext(ctx,
		"SELECT t.root_id, t.conversation_id, t.following, t.last_read_reply_id, t.mention_count, "+
			"r.reply_count - t.read_reply_count AS unread, r.last_reply_id "+
			"FROM chat_members m JOIN chat_conversations c ON c.id = m.conversation_id "+
			"JOIN chat_thread_members t ON t.conversation_id = m.conversation_id AND t.user_id = m.user_id "+
			"JOIN chat_messages r ON r.id = t.root_id "+
			"WHERE "+scope+" AND r.reply_count > t.read_reply_count",
		workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			t         unreadThread
			following db.Flag
			mentions  int64
		)
		if err := rows.Scan(&t.state.RootID, &t.state.ConversationID, &following, &t.state.LastReadReplyID,
			&mentions, &t.state.UnreadReplies, &t.lastReplyID); err != nil {
			rows.Close()
			return nil, err
		}
		t.state.Following = bool(following)
		if t.state.Following {
			t.state.MentionCount = mentions
		}
		threads = append(threads, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	type baselineMember struct {
		conversationID string
		joinedAt       int64
		threadsReadTo  *string
	}
	var members []baselineMember
	rows, err = q.QueryContext(ctx,
		"SELECT m.conversation_id, m.joined_at, m.threads_read_to FROM chat_members m "+
			"JOIN chat_conversations c ON c.id = m.conversation_id WHERE "+scope,
		workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m baselineMember
		if err := rows.Scan(&m.conversationID, &m.joinedAt, &m.threadsReadTo); err != nil {
			rows.Close()
			return nil, err
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	// One query for each chunk of conversations, not one for each conversation: the baselines go in as a VALUES
	// table. chat_messages_threads (partial: reply_count > 0) finds the roots with a reply after the baseline;
	// chat_messages_thread serves the two subqueries.
	for chunk := range slices.Chunk(members, baselineChunk) {
		sqlb := db.NewSqlBuilder("WITH b (conversation_id, baseline) AS (VALUES ")
		for index, m := range chunk {
			if index == 0 {
				sqlb.Push("(")
			} else {
				sqlb.Push(", (")
			}
			sqlb.PushBind(m.conversationID).Push(", ").PushBind(threadBaseline(m.joinedAt, m.threadsReadTo)).Push(")")
		}
		sqlb.Push(") SELECT r.id, r.conversation_id, r.last_reply_id, " +
			"(SELECT MAX(x.id) FROM chat_messages x WHERE x.thread_root_id = r.id " +
			"AND x.id <= b.baseline) AS cursor, " +
			"(SELECT COUNT(*) FROM chat_messages x WHERE x.thread_root_id = r.id " +
			"AND x.id > b.baseline AND (x.bot_kind IS NOT NULL OR x.author_id <> ").
			PushBind(actorID.String()).
			Push(")) AS unread " +
				"FROM b JOIN chat_messages r ON r.conversation_id = b.conversation_id " +
				"WHERE r.reply_count > 0 AND r.last_reply_id > b.baseline " +
				"AND r.thread_root_id IS NULL AND NOT EXISTS (SELECT 1 FROM chat_thread_members t " +
				"WHERE t.root_id = r.id AND t.user_id = ").
			PushBind(actorID.String()).
			Push(")")
		rows, err := q.QueryContext(ctx, sqlb.SQL(), sqlb.Args()...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t unreadThread
			if err := rows.Scan(&t.state.RootID, &t.state.ConversationID, &t.lastReplyID, &t.state.LastReadReplyID,
				&t.state.UnreadReplies); err != nil {
				rows.Close()
				return nil, err
			}
			if t.state.UnreadReplies == 0 {
				continue
			}
			threads = append(threads, t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	// Newest reply first; a thread without a reply id last (stable).
	slices.SortStableFunc(threads, func(a, b unreadThread) int {
		switch {
		case a.lastReplyID == nil && b.lastReplyID == nil:
			return 0
		case a.lastReplyID == nil:
			return 1
		case b.lastReplyID == nil:
			return -1
		}
		return compareIDs(*b.lastReplyID, *a.lastReplyID)
	})
	return threads, nil
}

// lastOfEach is the last entry of each key, in the order of the list. A restore counts a conversation (or a
// thread) once, however often the request names it.
func lastOfEach[T any](entries []T, key func(T) id.ID) []T {
	seen := map[id.ID]bool{}
	var kept []T
	for i := len(entries) - 1; i >= 0; i-- {
		k := key(entries[i])
		if seen[k] {
			continue
		}
		seen[k] = true
		kept = append(kept, entries[i])
	}
	slices.Reverse(kept)
	return kept
}

// setCursor puts a member's cursor at cursor and counts what is unread after it. This is the one place that
// counts messages; its cost is the number of main-list rows after the cursor.
func setCursor(ctx context.Context, q db.Querier, c *conversation, userID id.ID, cursor *id.ID) error {
	args := []any{c.ID, userID}
	if cursor != nil {
		args = append(args, *cursor)
	}
	var unread, broadcasts int64
	if err := q.QueryRowContext(ctx, unreadCountSQL(cursor != nil), args...).Scan(&unread, &broadcasts); err != nil {
		return err
	}
	args = []any{userID, c.ID}
	if cursor != nil {
		args = append(args, *cursor)
	}
	var mentions int64
	if err := q.QueryRowContext(ctx, mentionCountSQL(cursor != nil), args...).Scan(&mentions); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx,
		"UPDATE chat_members SET last_read_message_id = $1, mention_count = $2, broadcast_count = $3, "+
			"read_count = (SELECT CASE WHEN message_count > $4 THEN message_count - $4 ELSE 0 END "+
			"FROM chat_conversations WHERE chat_conversations.id = chat_members.conversation_id) "+
			"WHERE conversation_id = $5 AND user_id = $6",
		cursor, mentions, broadcasts, unread, c.ID, userID)
	return err
}

// setThreadCursor is the thread form of setCursor.
func setThreadCursor(ctx context.Context, q db.Querier, workspaceID id.ID, root *MessageRecord, userID id.ID, cursor *id.ID, following bool) error {
	query := "SELECT COUNT(*) FROM chat_messages WHERE thread_root_id = $1 AND (author_id <> $2 OR bot_kind IS NOT NULL) "
	args := []any{root.ID, userID}
	if cursor != nil {
		query += "AND id > $3"
		args = append(args, *cursor)
	}
	var unread int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&unread); err != nil {
		return err
	}
	query = "SELECT COUNT(*) FROM chat_message_mentions WHERE user_id = $1 AND conversation_id = $2 " +
		"AND thread_root_id = $3 "
	args = []any{userID, root.ConversationID, root.ID}
	if cursor != nil {
		query += "AND message_id > $4"
		args = append(args, *cursor)
	}
	var mentions int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&mentions); err != nil {
		return err
	}
	return upsertThreadMember(ctx, q, workspaceID, root, userID, &threadMember{
		Following:       following,
		LastReadReplyID: cursor,
		ReadReplyCount:  max(root.ReplyCount-unread, 0),
		MentionCount:    mentions,
	})
}
