// Package assistant is Orbit's built-in AI assistant: model settings, private conversations, the durable run loop
// with its approval policy, and the HTTP routes of the assistant panel. It calls the same tools as the MCP endpoint
// (mcp.Toolbox) with a per-member principal, so tokenapi enforces the same limits.
package assistant

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ErrNotFound: the conversation or run does not exist, is deleted, or belongs to another member; callers must not
// tell these apart.
var ErrNotFound = errors.New("assistant: not found")

// Run statuses (assistant_runs.status).
const (
	RunRunning          = "running"
	RunAwaitingApproval = "awaiting_approval"
	RunAwaitingInput    = "awaiting_input"
	RunDone             = "done"
	RunFailed           = "failed"
	RunInterrupted      = "interrupted"
	RunCancelled        = "cancelled"
)

// Run origins (assistant_runs.origin).
const (
	OriginPanel      = "panel"
	OriginChat       = "chat"
	OriginAutomation = "automation"
)

// Key sources: which settings row provided the model.
const (
	KeyInstance  = "instance"
	KeyWorkspace = "workspace"
)

// DefaultTitle names a conversation until the model names it.
const DefaultTitle = "New chat"

// Store reads and writes conversations, messages, runs and usage.
type Store struct {
	db *db.Database
}

func NewStore(database *db.Database) *Store { return &Store{db: database} }

// Database is the database the store uses.
func (s *Store) Database() *db.Database { return s.db }

// Conversation is one private conversation of a member.
type Conversation struct {
	ID           id.ID    `json:"id"`
	WorkspaceID  id.ID    `json:"workspace_id"`
	UserID       id.ID    `json:"user_id"`
	Title        string   `json:"title"`
	LoadedGroups []string `json:"-"`
	CreatedAt    int64    `json:"created_at"`
	UpdatedAt    int64    `json:"updated_at"`
	// The chat conversation and thread a chat run answers in (nil for the panel); a thread root of nil with a chat
	// conversation is the member's DM with Orbit.
	ChatConversationID *id.ID `json:"-"`
	ChatThreadRootID   *id.ID `json:"-"`
	// AutomationID is the automation whose run made the conversation; nil for the others.
	AutomationID *id.ID `json:"automation_id"`
}

// shared says the conversation answers in a channel or thread that others read (not the panel or the Orbit DM):
// others wrote the chat it reads, and others read what it posts.
func (c Conversation) shared() bool {
	return c.ChatConversationID != nil && c.ChatThreadRootID != nil
}

// Message is one AI SDK UIMessage: its JSON is {"id","role","parts"}. Seq is its place in the conversation.
type Message struct {
	ID    string          `json:"id"`
	Role  string          `json:"role"`
	Parts json.RawMessage `json:"parts"`
	Seq   int64           `json:"-"`
}

// RunRow is an assistant_runs row. Pending holds the parked calls while the run waits.
type RunRow struct {
	ID             id.ID
	ConversationID id.ID
	WorkspaceID    id.ID
	UserID         id.ID
	Origin         string
	Status         string
	ServerID       string
	Steps          int
	Pending        json.RawMessage
	KeySource      string
	Provider       string
	Model          string
	Error          string
	StartedAt      int64
	// ResumedAt is when an answer last resumed the run (0: never); the run's clock counts from it.
	ResumedAt int64
	EndedAt   int64
}

// clockStart is where the run's clock counts from: the waits for the member are not work.
func (r RunRow) clockStart() int64 {
	if r.ResumedAt != 0 {
		return r.ResumedAt
	}
	return r.StartedAt
}

// UsageRow is one model call.
type UsageRow struct {
	WorkspaceID  id.ID
	UserID       id.ID
	RunID        id.ID
	Provider     string
	Model        string
	KeySource    string
	InputTokens  int64
	OutputTokens int64
	CachedTokens int64
}

const conversationColumns = "id, workspace_id, user_id, title, loaded_groups, created_at, updated_at, " +
	"chat_conversation_id, chat_thread_root_id, automation_id"

func scanConversation(row interface{ Scan(...any) error }) (Conversation, error) {
	var (
		c      Conversation
		groups string
	)
	if err := row.Scan(&c.ID, &c.WorkspaceID, &c.UserID, &c.Title, &groups, &c.CreatedAt, &c.UpdatedAt,
		&c.ChatConversationID, &c.ChatThreadRootID, &c.AutomationID); err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(groups), &c.LoadedGroups); err != nil {
		return c, fmt.Errorf("assistant: loaded_groups: %w", err)
	}
	return c, nil
}

// CreateConversation starts an empty conversation of user in ws.
func (s *Store) CreateConversation(ctx context.Context, ws, user id.ID, title string) (Conversation, error) {
	now := int64(timestamp.Now())
	c := Conversation{ID: id.New(), WorkspaceID: ws, UserID: user, Title: title, LoadedGroups: []string{},
		CreatedAt: now, UpdatedAt: now}
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return c, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_conversations (id, workspace_id, user_id, title, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $5)", c.ID, ws, user, title, now); err != nil {
		return c, err
	}
	return c, tx.Commit()
}

// chatConversation is the member's conversation for a chat thread (root) or their DM with Orbit (root nil), made
// with title when there is none.
func (s *Store) chatConversation(ctx context.Context, ws, user, chatConversation id.ID, root *id.ID, title string) (id.ID, bool, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return id.ID{}, false, err
	}
	defer tx.Rollback()
	var found id.ID
	err = tx.QueryRowContext(ctx, "SELECT id FROM assistant_conversations WHERE workspace_id = $1 AND user_id = $2 "+
		"AND chat_conversation_id = $3 AND chat_thread_root_id IS NOT DISTINCT FROM $4 AND deleted_at IS NULL "+
		"ORDER BY created_at DESC LIMIT 1", ws, user, chatConversation, root).Scan(&found)
	if err == nil {
		return found, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, false, err
	}
	now := int64(timestamp.Now())
	found = id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_conversations (id, workspace_id, user_id, title, "+
		"chat_conversation_id, chat_thread_root_id, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $7)",
		found, ws, user, title, chatConversation, root, now); err != nil {
		return id.ID{}, false, err
	}
	return found, true, tx.Commit()
}

// dropEmptyConversation deletes a chat conversation that chatConversation made for a run that did not start.
func (s *Store) dropEmptyConversation(ctx context.Context, ws, conv id.ID) error {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM assistant_conversations WHERE id = $1 AND workspace_id = $2 AND "+
		"NOT EXISTS (SELECT 1 FROM assistant_messages WHERE conversation_id = $1) AND "+
		"NOT EXISTS (SELECT 1 FROM assistant_runs WHERE conversation_id = $1)", conv, ws); err != nil {
		return err
	}
	return tx.Commit()
}

// ListConversations is a page of the user's live conversations, most recently updated first. cursor is the
// previous page's next cursor ("" for the first page); next is "" on the last page.
func (s *Store) ListConversations(ctx context.Context, ws, user id.ID, cursor string, limit int) ([]Conversation, string, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	query := db.NewSqlBuilder("SELECT " + conversationColumns + " FROM assistant_conversations WHERE workspace_id = ")
	query.PushBind(ws)
	query.Push(" AND user_id = ")
	query.PushBind(user)
	query.Push(" AND deleted_at IS NULL")
	if cursor != "" {
		updated, after, err := decodeCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		query.Push(" AND (updated_at < ")
		query.PushBind(updated)
		query.Push(" OR (updated_at = ")
		query.PushBind(updated)
		query.Push(" AND id < ")
		query.PushBind(after)
		query.Push("))")
	}
	query.Push(" ORDER BY updated_at DESC, id DESC LIMIT ")
	query.PushBind(limit + 1)
	rows, err := s.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []Conversation{}
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = encodeCursor(last.UpdatedAt, last.ID.String())
	}
	return out, next, nil
}

func encodeCursor(updated int64, after string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(updated, 10) + "|" + after))
}

func decodeCursor(cursor string) (int64, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, "", ErrNotFound
	}
	updated, after, ok := strings.Cut(string(raw), "|")
	value, err := strconv.ParseInt(updated, 10, 64)
	if !ok || err != nil {
		return 0, "", ErrNotFound
	}
	return value, after, nil
}

// GetConversation is one live conversation of user with its messages in order.
func (s *Store) GetConversation(ctx context.Context, ws, user, conv id.ID) (Conversation, []Message, error) {
	c, err := s.conversation(ctx, s.db.Pool(), ws, user, conv)
	if err != nil {
		return c, nil, err
	}
	messages, err := s.Messages(ctx, conv)
	return c, messages, err
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) conversation(ctx context.Context, q queryer, ws, user, conv id.ID) (Conversation, error) {
	c, err := scanConversation(q.QueryRowContext(ctx, "SELECT "+conversationColumns+" FROM assistant_conversations "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3 AND deleted_at IS NULL", conv, ws, user))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// Messages are the messages of a conversation in order (no access check: callers check the conversation first).
func (s *Store) Messages(ctx context.Context, conv id.ID) ([]Message, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, role, parts, seq FROM assistant_messages "+
		"WHERE conversation_id = $1 ORDER BY seq", conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var (
			m     Message
			parts string
		)
		if err := rows.Scan(&m.ID, &m.Role, &parts, &m.Seq); err != nil {
			return nil, err
		}
		m.Parts = json.RawMessage(parts)
		out = append(out, m)
	}
	return out, rows.Err()
}

// lastMessage is the last message of conv: the message of its active run. It is sql.ErrNoRows when conv has none.
func (s *Store) lastMessage(ctx context.Context, q queryer, conv id.ID) (Message, error) {
	var (
		m     Message
		parts string
	)
	err := q.QueryRowContext(ctx, "SELECT id, role, parts, seq FROM assistant_messages WHERE conversation_id = $1 "+
		"ORDER BY seq DESC LIMIT 1", conv).Scan(&m.ID, &m.Role, &parts, &m.Seq)
	m.Parts = json.RawMessage(parts)
	return m, err
}

// RenameConversation sets the title of one of user's conversations.
func (s *Store) RenameConversation(ctx context.Context, ws, user, conv id.ID, title string) error {
	return s.changeConversation(ctx, ws, user, conv, "title = $4", title)
}

// NameConversation gives one of user's conversations the title the model chose, unless it has a title already (the
// member named it meanwhile).
func (s *Store) NameConversation(ctx context.Context, ws, user, conv id.ID, title string) error {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE assistant_conversations SET title = $4, updated_at = $5 WHERE id = $1 "+
		"AND workspace_id = $2 AND user_id = $3 AND deleted_at IS NULL AND title = $6", conv, ws, user, title,
		int64(timestamp.Now()), DefaultTitle); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteConversation moves one of user's conversations to the trash (purged after 30 days).
func (s *Store) DeleteConversation(ctx context.Context, ws, user, conv id.ID) error {
	return s.changeConversation(ctx, ws, user, conv, "deleted_at = $4", int64(timestamp.Now()))
}

// purgeBatch is the conversations deleted per write transaction: each takes its messages and runs with it.
const purgeBatch = 200

// PurgeDeleted deletes the conversations moved to the trash before before, with their messages and runs (their
// usage stays), in short transactions of one workspace and at most purgeBatch conversations. A purge that stops
// midway is finished by the next one.
func (s *Store) PurgeDeleted(ctx context.Context, before timestamp.Millis) (int, error) {
	purged := 0
	for {
		rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, workspace_id FROM assistant_conversations WHERE "+
			"deleted_at IS NOT NULL AND deleted_at < $1 ORDER BY workspace_id LIMIT $2", int64(before), purgeBatch)
		if err != nil {
			return purged, err
		}
		batches := map[id.ID][]id.ID{}
		n := 0
		for rows.Next() {
			var conv, ws id.ID
			if err := rows.Scan(&conv, &ws); err != nil {
				rows.Close()
				return purged, err
			}
			batches[ws] = append(batches[ws], conv)
			n++
		}
		if err := rows.Close(); err != nil {
			return purged, err
		}
		if err := rows.Err(); err != nil {
			return purged, err
		}
		for ws, convs := range batches {
			deleted, err := s.purge(ctx, ws, convs, before)
			purged += deleted
			if err != nil {
				return purged, err
			}
		}
		if n < purgeBatch {
			return purged, nil
		}
	}
}

// purge deletes convs of workspace ws that are still in the trash since before.
func (s *Store) purge(ctx context.Context, ws id.ID, convs []id.ID, before timestamp.Millis) (int, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	query := db.NewSqlBuilder("DELETE FROM assistant_conversations WHERE workspace_id = ")
	query.PushBind(ws)
	query.Push(" AND deleted_at IS NOT NULL AND deleted_at < ")
	query.PushBind(int64(before))
	query.Push(" AND id IN (")
	list := query.Separated(", ")
	for _, conv := range convs {
		list.PushBind(conv)
	}
	query.Push(")")
	result, err := tx.ExecContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

func (s *Store) changeConversation(ctx context.Context, ws, user, conv id.ID, set string, value any) error {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE assistant_conversations SET "+set+", updated_at = $5 WHERE id = $1 "+
		"AND workspace_id = $2 AND user_id = $3 AND deleted_at IS NULL", conv, ws, user, value, int64(timestamp.Now()))
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// AppendMessage adds m at the end of the conversation, inside the caller's workspace transaction. An empty ID gets
// a new one. It returns m with its ID and Seq.
func (s *Store) AppendMessage(ctx context.Context, tx *sql.Tx, conv id.ID, m Message) (Message, error) {
	if m.ID == "" {
		m.ID = id.New().String()
	}
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq) + 1, 0) FROM assistant_messages WHERE conversation_id = $1",
		conv).Scan(&m.Seq); err != nil {
		return m, err
	}
	now := int64(timestamp.Now())
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_messages (id, conversation_id, seq, role, parts, created_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6)", m.ID, conv, m.Seq, m.Role, string(m.Parts), now); err != nil {
		return m, err
	}
	_, err := tx.ExecContext(ctx, "UPDATE assistant_conversations SET updated_at = $2 WHERE id = $1", conv, now)
	return m, err
}

// ReplaceMessage replaces the parts of the message at seq (the assistant message of a run grows step by step).
func (s *Store) ReplaceMessage(ctx context.Context, tx *sql.Tx, conv id.ID, seq int64, m Message) error {
	result, err := tx.ExecContext(ctx, "UPDATE assistant_messages SET parts = $3 WHERE conversation_id = $1 AND seq = $2",
		conv, seq, string(m.Parts))
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullJSON(value json.RawMessage) any {
	if len(value) == 0 {
		return nil
	}
	return string(value)
}

func nullMillis(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

// CreateRun inserts a run; StartedAt 0 becomes now.
func (s *Store) CreateRun(ctx context.Context, tx *sql.Tx, r RunRow) error {
	if r.StartedAt == 0 {
		r.StartedAt = int64(timestamp.Now())
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO assistant_runs (id, conversation_id, workspace_id, user_id, origin, "+
		"status, server_id, steps, pending, key_source, provider, model, error, started_at, ended_at) VALUES "+
		"($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)", r.ID, r.ConversationID, r.WorkspaceID,
		r.UserID, r.Origin, r.Status, r.ServerID, r.Steps, nullJSON(r.Pending), r.KeySource, r.Provider, r.Model,
		nullString(r.Error), r.StartedAt, nullMillis(r.EndedAt))
	if err != nil {
		return err
	}
	// the quota's count, which outlives the run
	_, err = tx.ExecContext(ctx, "INSERT INTO assistant_quota_runs (run_id, workspace_id, user_id, key_source, started_at) "+
		"VALUES ($1, $2, $3, $4, $5)", r.ID, r.WorkspaceID, r.UserID, r.KeySource, r.StartedAt)
	return err
}

// finished says whether a status ends a run.
func finished(status string) bool {
	switch status {
	case RunDone, RunFailed, RunInterrupted, RunCancelled:
		return true
	}
	return false
}

// UpdateRun writes the run's status, server, steps, pending calls and error; a finished status sets ended_at once.
func (s *Store) UpdateRun(ctx context.Context, tx *sql.Tx, r RunRow) error {
	if finished(r.Status) && r.EndedAt == 0 {
		r.EndedAt = int64(timestamp.Now())
	}
	_, err := tx.ExecContext(ctx, "UPDATE assistant_runs SET status = $2, server_id = $3, steps = $4, pending = $5, "+
		"error = $6, ended_at = $7, resumed_at = $8 WHERE id = $1", r.ID, r.Status, r.ServerID, r.Steps,
		nullJSON(r.Pending), nullString(r.Error), nullMillis(r.EndedAt), nullMillis(r.ResumedAt))
	return err
}

const runColumns = "id, conversation_id, workspace_id, user_id, origin, status, server_id, steps, pending, key_source, " +
	"provider, model, error, started_at, ended_at, resumed_at"

func scanRun(row interface{ Scan(...any) error }) (RunRow, error) {
	var (
		r            RunRow
		pending, msg sql.NullString
		ended        sql.NullInt64
		resumed      sql.NullInt64
	)
	if err := row.Scan(&r.ID, &r.ConversationID, &r.WorkspaceID, &r.UserID, &r.Origin, &r.Status, &r.ServerID, &r.Steps,
		&pending, &r.KeySource, &r.Provider, &r.Model, &msg, &r.StartedAt, &ended, &resumed); err != nil {
		return r, err
	}
	if pending.Valid {
		r.Pending = json.RawMessage(pending.String)
	}
	r.Error, r.EndedAt, r.ResumedAt = msg.String, ended.Int64, resumed.Int64
	return r, nil
}

// ActiveRun is the conversation's run that has not finished (running or parked), or nil.
func (s *Store) ActiveRun(ctx context.Context, conv id.ID) (*RunRow, error) {
	r, err := scanRun(s.db.Pool().QueryRowContext(ctx, "SELECT "+runColumns+" FROM assistant_runs WHERE conversation_id = $1 "+
		"AND status IN ($2, $3, $4) ORDER BY started_at DESC LIMIT 1", conv, RunRunning, RunAwaitingApproval, RunAwaitingInput))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// GetRun reads one run.
func (s *Store) GetRun(ctx context.Context, run id.ID) (RunRow, error) {
	r, err := scanRun(s.db.Pool().QueryRowContext(ctx, "SELECT "+runColumns+" FROM assistant_runs WHERE id = $1", run))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// AddUsage records one model call.
func (s *Store) AddUsage(ctx context.Context, tx *sql.Tx, u UsageRow) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO assistant_usage (id, workspace_id, user_id, run_id, provider, model, "+
		"key_source, input_tokens, output_tokens, cached_tokens, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, "+
		"$10, $11)", id.New(), u.WorkspaceID, u.UserID, u.RunID, u.Provider, u.Model, u.KeySource, u.InputTokens,
		u.OutputTokens, u.CachedTokens, int64(timestamp.Now()))
	return err
}
