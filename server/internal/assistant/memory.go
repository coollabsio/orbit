package assistant

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The memory tools (spec §9.1): ordinary writes with a receipt and Undo. They are core, and left out of a run while
// the member has memory off.
const (
	ToolRemember     = "remember"
	ToolUpdateMemory = "update_memory"
	ToolForget       = "forget"
	memoryGroup      = "memory"
	// restoreMemory is the inverse of forget. It is no tool: Undo runs it itself.
	restoreMemory = "restore_memory"

	// maxMemories is how many memories a member keeps in a workspace; maxMemoryRunes the longest one.
	maxMemories    = 50
	maxMemoryRunes = 300
)

// The sources of a memory: written by the member in settings, or saved by the assistant.
const (
	SourceUser      = "user"
	SourceAssistant = "assistant"
)

var (
	// ErrMemoryFull: the member keeps maxMemories memories already.
	ErrMemoryFull = errors.New("assistant: memory is full")
	// ErrMemoryInvalid: a memory is blank or longer than maxMemoryRunes characters.
	ErrMemoryInvalid = errors.New("assistant: a memory has 1 to 300 characters")
	// errMemoryChanged: a write that expected a version found another one.
	errMemoryChanged = errors.New("The version changed; read the memories again before retrying")
)

const msgMemoryFull = "Memory is full (50 memories). The member can delete some in Account settings → Assistant."

// Memory is a fact about the member that the assistant reads at the start of each run. Version is its updated_at,
// so an Undo never overwrites a later edit.
type Memory struct {
	ID             id.ID  `json:"id"`
	Content        string `json:"content"`
	Source         string `json:"source"`
	ConversationID *id.ID `json:"conversation_id"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
	Version        int64  `json:"version"`
}

const memoryColumns = "id, content, source, conversation_id, created_at, updated_at"

func scanMemory(row interface{ Scan(...any) error }) (Memory, error) {
	var (
		m    Memory
		conv sql.Null[id.ID]
	)
	if err := row.Scan(&m.ID, &m.Content, &m.Source, &conv, &m.CreatedAt, &m.UpdatedAt); err != nil {
		return m, err
	}
	if conv.Valid {
		m.ConversationID = &conv.V
	}
	m.Version = m.UpdatedAt
	return m, nil
}

// cleanMemory makes a memory one line (it is one line of the system prompt's list) and checks its length.
func cleanMemory(content string) (string, error) {
	content = strings.Join(strings.Fields(content), " ")
	if content == "" || utf8.RuneCountInString(content) > maxMemoryRunes {
		return "", ErrMemoryInvalid
	}
	return content, nil
}

// ListMemories are the member's memories in the workspace, oldest first.
func (s *Store) ListMemories(ctx context.Context, ws, user id.ID) ([]Memory, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT "+memoryColumns+" FROM assistant_memories WHERE workspace_id = $1 "+
		"AND user_id = $2 AND deleted_at IS NULL ORDER BY created_at, id", ws, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Memory{}
	for rows.Next() {
		m, err := scanMemory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AddMemory saves a memory; ErrMemoryFull at maxMemories.
func (s *Store) AddMemory(ctx context.Context, ws, user id.ID, content, source string, conv *id.ID) (Memory, error) {
	return s.insertMemory(ctx, ws, user, Memory{ID: id.New(), Content: content, Source: source, ConversationID: conv})
}

// insertMemory saves m with its id (a new one, or a forgotten one put back), refused at maxMemories.
func (s *Store) insertMemory(ctx context.Context, ws, user id.ID, m Memory) (Memory, error) {
	content, err := cleanMemory(m.Content)
	if err != nil {
		return Memory{}, err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return Memory{}, err
	}
	defer tx.Rollback()
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM assistant_memories WHERE workspace_id = $1 AND user_id = $2 "+
		"AND deleted_at IS NULL", ws, user).Scan(&count); err != nil {
		return Memory{}, err
	}
	if count >= maxMemories {
		return Memory{}, ErrMemoryFull
	}
	now := int64(timestamp.Now())
	created := now
	if m.CreatedAt != 0 {
		created = m.CreatedAt
	}
	var conv any
	if m.ConversationID != nil {
		conv = *m.ConversationID
	}
	saved, err := scanMemory(tx.QueryRowContext(ctx, "INSERT INTO assistant_memories (id, workspace_id, user_id, content, "+
		"source, conversation_id, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, (SELECT id FROM "+
		"assistant_conversations WHERE id = $6), $7, $8) RETURNING "+memoryColumns, m.ID, ws, user, content, m.Source,
		conv, created, now))
	if err != nil {
		return Memory{}, err
	}
	return saved, tx.Commit()
}

// UpdateMemory changes the text of one of the member's memories.
func (s *Store) UpdateMemory(ctx context.Context, ws, user, memory id.ID, content string) (Memory, error) {
	return s.changeMemory(ctx, ws, user, memory, content, nil)
}

// changeMemory changes a memory; with expected, only while its version is expected.
func (s *Store) changeMemory(ctx context.Context, ws, user, memory id.ID, content string, expected *int64) (Memory, error) {
	content, err := cleanMemory(content)
	if err != nil {
		return Memory{}, err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return Memory{}, err
	}
	defer tx.Rollback()
	current, err := s.memory(ctx, tx, ws, user, memory)
	if err != nil {
		return Memory{}, err
	}
	if expected != nil && current.Version != *expected {
		return Memory{}, errMemoryChanged
	}
	now := max(int64(timestamp.Now()), current.Version+1) // a new version, also within the same millisecond
	saved, err := scanMemory(tx.QueryRowContext(ctx, "UPDATE assistant_memories SET content = $1, updated_at = $2 "+
		"WHERE id = $3 RETURNING "+memoryColumns, content, now, memory))
	if err != nil {
		return Memory{}, err
	}
	return saved, tx.Commit()
}

func (s *Store) memory(ctx context.Context, q queryer, ws, user, memory id.ID) (Memory, error) {
	m, err := scanMemory(q.QueryRowContext(ctx, "SELECT "+memoryColumns+" FROM assistant_memories WHERE id = $1 AND "+
		"workspace_id = $2 AND user_id = $3 AND deleted_at IS NULL", memory, ws, user))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// DeleteMemory deletes one of the member's memories for good.
func (s *Store) DeleteMemory(ctx context.Context, ws, user, memory id.ID) error {
	_, err := s.forgetMemory(ctx, ws, user, memory, nil)
	return err
}

// forgetMemory deletes a memory and returns it as it was; with expected, only while its version is expected.
func (s *Store) forgetMemory(ctx context.Context, ws, user, memory id.ID, expected *int64) (Memory, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return Memory{}, err
	}
	defer tx.Rollback()
	current, err := s.memory(ctx, tx, ws, user, memory)
	if err != nil {
		return Memory{}, err
	}
	if expected != nil && current.Version != *expected {
		return Memory{}, errMemoryChanged
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM assistant_memories WHERE id = $1", memory); err != nil {
		return Memory{}, err
	}
	return current, tx.Commit()
}

// ClearMemories deletes all of the member's memories in the workspace.
func (s *Store) ClearMemories(ctx context.Context, ws, user id.ID) error {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM assistant_memories WHERE workspace_id = $1 AND user_id = $2", ws, user); err != nil {
		return err
	}
	return tx.Commit()
}

// MemoryEnabled says whether the assistant reads and saves the member's memories (default on).
func (s *Store) MemoryEnabled(ctx context.Context, ws, user id.ID) (bool, error) {
	var on db.Flag
	err := s.db.Pool().QueryRowContext(ctx, "SELECT memory_enabled FROM assistant_member_settings WHERE workspace_id = $1 "+
		"AND user_id = $2", ws, user).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return bool(on), err
}

// SetMemoryEnabled turns the member's memory on or off. Off keeps the memories; nothing is read or saved.
func (s *Store) SetMemoryEnabled(ctx context.Context, ws, user id.ID, on bool) error {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	flag := int64(0)
	if on {
		flag = 1
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_member_settings (workspace_id, user_id, memory_enabled, "+
		"updated_at) VALUES ($1, $2, $3, $4) ON CONFLICT (workspace_id, user_id) DO UPDATE SET memory_enabled = $3, "+
		"updated_at = $4", ws, user, flag, int64(timestamp.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

type conversationKey struct{}

// withConversation tells the tools which conversation calls them (remember keeps it as the memory's origin).
func withConversation(ctx context.Context, conv id.ID) context.Context {
	return context.WithValue(ctx, conversationKey{}, conv)
}

func conversationOf(ctx context.Context) *id.ID {
	if conv, ok := ctx.Value(conversationKey{}).(id.ID); ok {
		return &conv
	}
	return nil
}

// memoryError is what the model reads when a memory tool fails.
func memoryError(err error) error {
	switch {
	case errors.Is(err, ErrMemoryFull):
		return errors.New(msgMemoryFull)
	case errors.Is(err, ErrMemoryInvalid):
		return errors.New("A memory has 1 to 300 characters.")
	case errors.Is(err, ErrNotFound):
		return errors.New("There is no such memory.")
	}
	return err
}

type memoryInput struct {
	MemoryID        string `json:"memory_id"`
	Content         string `json:"content"`
	ExpectedVersion *int64 `json:"expected_version"`
}

func parseMemoryInput(args json.RawMessage) (memoryInput, id.ID, error) {
	var in memoryInput
	if err := json.Unmarshal(args, &in); err != nil {
		return in, id.ID{}, errors.New("invalid arguments")
	}
	if in.MemoryID == "" {
		return in, id.ID{}, nil
	}
	memory, err := id.Parse(in.MemoryID)
	if err != nil {
		return in, id.ID{}, errors.New("There is no such memory.")
	}
	return in, memory, nil
}

func registerMemoryTools(b *mcp.Toolbox, store *Store) {
	content := `"content":{"type":"string","maxLength":300,"description":"One short fact, in the third person."}`
	b.Register(mcp.ToolDef{Name: ToolRemember, Group: memoryGroup, Core: true, Touches: touchesNothing, Renders: "MemoryReceipt",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["content"],"properties":{` + content + `}}`),
		Description: "Save a lasting fact about the member for later conversations: a preference, their role, how " +
			"they work. Only when they state one or ask you to remember. Never secrets. The member sees and can undo it."},
		func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			in, _, err := parseMemoryInput(args)
			if err != nil {
				return nil, err
			}
			saved, err := store.AddMemory(ctx, p.WorkspaceID, p.ActorID, in.Content, SourceAssistant, conversationOf(ctx))
			return saved, memoryError(err)
		})
	b.Register(mcp.ToolDef{Name: ToolUpdateMemory, Group: memoryGroup, Core: true, Touches: touchesNothing, Renders: "MemoryReceipt",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["memory_id","content"],` +
			`"properties":{"memory_id":{"type":"string","description":"A memory id from the prompt."},` + content + `}}`),
		Description: "Correct a memory about the member when a fact changed."},
		func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			in, memory, err := parseMemoryInput(args)
			if err != nil {
				return nil, err
			}
			saved, err := store.changeMemory(ctx, p.WorkspaceID, p.ActorID, memory, in.Content, in.ExpectedVersion)
			return saved, memoryError(err)
		})
	b.Register(mcp.ToolDef{Name: ToolForget, Group: memoryGroup, Core: true, Touches: touchesNothing, Renders: "MemoryReceipt",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["memory_id"],` +
			`"properties":{"memory_id":{"type":"string","description":"A memory id from the prompt."}}}`),
		Description: "Forget a memory about the member, when they ask or it is no longer true."},
		func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			in, memory, err := parseMemoryInput(args)
			if err != nil {
				return nil, err
			}
			forgotten, err := store.forgetMemory(ctx, p.WorkspaceID, p.ActorID, memory, in.ExpectedVersion)
			return forgotten, memoryError(err)
		})
}

// memoryTools are the memory tools, left out of a run while memory is off.
var memoryTools = []string{ToolRemember, ToolUpdateMemory, ToolForget}

// readMemory is the before of update_memory and forget: the memory as it is.
func (r *Runner) readMemory(ctx context.Context, p *apitokens.Principal, input map[string]any) map[string]any {
	raw, _ := input["memory_id"].(string)
	memory, err := id.Parse(raw)
	if err != nil {
		return nil
	}
	m, err := r.store.memory(ctx, r.store.db.Pool(), p.WorkspaceID, p.ActorID, memory)
	if err != nil {
		return nil
	}
	encoded, _ := json.Marshal(m)
	return decodeObject(encoded)
}

// restore puts back a forgotten memory, for Undo; ErrUndoChanged when a memory with its id exists again.
func (s *Store) restore(ctx context.Context, ws, user id.ID, input map[string]any) error {
	encoded, err := json.Marshal(input)
	if err != nil {
		return err
	}
	var m Memory
	if err := json.Unmarshal(encoded, &m); err != nil {
		return err
	}
	if _, err := s.memory(ctx, s.db.Pool(), ws, user, m.ID); err == nil {
		return ErrUndoChanged
	}
	_, err = s.insertMemory(ctx, ws, user, m)
	switch {
	case errors.Is(err, ErrMemoryFull):
		return &UndoFailedError{Text: msgMemoryFull}
	case err != nil:
		return fmt.Errorf("restore memory: %w", err)
	}
	return nil
}

// memoryPrompt is the memories as facts for the system prompt; none when memory is off.
func (s *Store) memoryPrompt(ctx context.Context, ws, user id.ID) (on bool, facts []Memory, err error) {
	on, err = s.MemoryEnabled(ctx, ws, user)
	if err != nil || !on {
		return on, nil, err
	}
	facts, err = s.ListMemories(ctx, ws, user)
	return on, facts, err
}
