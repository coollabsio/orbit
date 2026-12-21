package assistant

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

var (
	// ErrUndoChanged: the item changed after the write, so its inverse would overwrite someone's change.
	ErrUndoChanged = errors.New("assistant: changed since the write")
	// ErrUndoUsed: the write was undone already.
	ErrUndoUsed = errors.New("assistant: already undone")
)

// UndoFailedError is an undo the tool refused for another reason, in the tool's words.
type UndoFailedError struct{ Text string }

func (e *UndoFailedError) Error() string { return "assistant: undo failed: " + e.Text }

// inverse is how a write is undone: a call of another tool. The version the write produced is kept beside it and
// sent as expected_version, so an undo never overwrites a later change.
type inverse struct {
	Tool  string         `json:"tool"`
	Input map[string]any `json:"input"`
}

// undoRecord is the inverse of one call of a run, saved with the run's next save.
type undoRecord struct {
	callID  string
	inverse inverse
	version uint64
}

// undoable are the tools with an inverse (spec §5.4). before reads what an update changes, before the call.
var undoable = map[string]struct {
	before  func(r *Runner, ctx context.Context, p *apitokens.Principal, input map[string]any) map[string]any
	inverse func(input, before, output map[string]any) *inverse
}{
	"create_task": {inverse: func(_, _, out map[string]any) *inverse {
		return created("delete_task", map[string]any{"task_id": out["id"]}, out)
	}},
	"create_doc": {inverse: func(_, _, out map[string]any) *inverse {
		return created("delete_doc", map[string]any{"page_id": out["id"]}, out)
	}},
	"create_comment": {inverse: func(_, _, out map[string]any) *inverse {
		return created("delete_comment", map[string]any{"task_id": out["task_id"], "comment_id": out["id"]}, out)
	}},
	"update_task": {
		before: read("get_task", "task_id"),
		inverse: func(in, before, _ map[string]any) *inverse {
			fields := keys(in, "task_id", "expected_version")
			if _, moved := in["project_id"]; moved { // a move also maps the status, labels, milestone and cycle
				fields = append(fields, "status_id", "label_ids", "milestone_id", "cycle_id")
			}
			return restored("update_task", "task_id", in, before, fields)
		}},
	"update_doc": {
		before: read("get_doc", "page_id"),
		inverse: func(in, before, _ map[string]any) *inverse {
			return restored("update_doc", "page_id", in, before, keys(in, "page_id", "expected_version"))
		}},
	ToolRemember: {inverse: func(_, _, out map[string]any) *inverse {
		return created(ToolForget, map[string]any{"memory_id": out["id"]}, out)
	}},
	ToolUpdateMemory: {
		before: (*Runner).readMemory,
		inverse: func(in, before, _ map[string]any) *inverse {
			return restored(ToolUpdateMemory, "memory_id", in, before, []string{"content"})
		}},
	ToolForget: {
		before: (*Runner).readMemory,
		inverse: func(_, before, _ map[string]any) *inverse {
			if before == nil {
				return nil
			}
			return &inverse{Tool: restoreMemory, Input: before}
		}},
}

// created is the inverse of a create: delete what it made.
func created(tool string, input, out map[string]any) *inverse {
	for _, value := range input {
		if s, _ := value.(string); s == "" {
			return nil
		}
	}
	return &inverse{Tool: tool, Input: input}
}

// keys are the keys of input except skip.
func keys(input map[string]any, skip ...string) []string {
	var out []string
	for key := range input {
		if !contains(skip, key) {
			out = append(out, key)
		}
	}
	return out
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

// restored is the inverse of an update: the values fields had before it. A field the read did not show cannot be
// put back, so such an update has no undo.
func restored(tool, idKey string, in, before map[string]any, fields []string) *inverse {
	if before == nil || in[idKey] == nil {
		return nil
	}
	input := map[string]any{idKey: in[idKey]}
	for _, field := range fields {
		value, ok := before[field]
		if !ok {
			return nil
		}
		input[field] = value
	}
	return &inverse{Tool: tool, Input: input}
}

// read is a before that reads the item an update changes with tool.
func read(tool, idKey string) func(r *Runner, ctx context.Context, p *apitokens.Principal, input map[string]any) map[string]any {
	return func(r *Runner, ctx context.Context, p *apitokens.Principal, input map[string]any) map[string]any {
		args, _ := json.Marshal(map[string]any{idKey: input[idKey]})
		raw, isError, err := r.toolbox.Call(ctx, p, tool, args)
		if err != nil || isError {
			return nil
		}
		output, _ := toolOutput(raw)
		return decodeObject(output)
	}
}

// decodeObject decodes a JSON object with its numbers kept exact (versions pass 2^53).
func decodeObject(raw json.RawMessage) map[string]any {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out map[string]any
	if decoder.Decode(&out) != nil {
		return nil
	}
	return out
}

// beforeWrite reads what an undoable update is about to change; nil for other tools.
func (r *Runner) beforeWrite(ctx context.Context, p *apitokens.Principal, tool string, input json.RawMessage) map[string]any {
	u, ok := undoable[tool]
	if !ok || u.before == nil {
		return nil
	}
	return u.before(r, ctx, p, decodeObject(input))
}

// undoOf is the undo record of a call that succeeded, or nil when the call cannot be undone.
func undoOf(tool, callID string, input json.RawMessage, before map[string]any, output json.RawMessage) *undoRecord {
	u, ok := undoable[tool]
	if !ok {
		return nil
	}
	out := decodeObject(output)
	version, ok := out["version"].(json.Number)
	if !ok {
		return nil
	}
	v, err := version.Int64()
	if err != nil || v < 0 {
		return nil
	}
	inv := u.inverse(decodeObject(input), before, out)
	if inv == nil {
		return nil
	}
	return &undoRecord{callID: callID, inverse: *inv, version: uint64(v)}
}

func (s *Store) addUndo(ctx context.Context, tx *sql.Tx, run id.ID, u undoRecord) error {
	raw, err := json.Marshal(u.inverse)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO assistant_undo (id, run_id, tool_call_id, tool, inverse, expected_version, "+
		"created_at) VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (run_id, tool_call_id) DO NOTHING",
		id.New(), run, u.callID, u.inverse.Tool, string(raw), int64(u.version), int64(timestamp.Now()))
	return err
}

// Undo runs the inverse of a write of the member's run. The member's click is the approval: the inverse runs with
// their credential, refused with ErrUndoChanged when the item changed since the write, ErrUndoUsed when it was
// undone already, ErrRunActive while the run has not ended (its message is still being written).
func (r *Runner) Undo(ctx context.Context, ws, user, run id.ID, callID string) error {
	var (
		undoID, conv id.ID
		rawInverse   string
		version      int64
		used         sql.NullInt64
		status       string
	)
	err := r.store.db.Pool().QueryRowContext(ctx, "SELECT u.id, u.inverse, u.expected_version, u.used_at, "+
		"r.conversation_id, r.status FROM assistant_undo u JOIN assistant_runs r ON r.id = u.run_id "+
		"JOIN assistant_conversations c ON c.id = r.conversation_id WHERE u.run_id = $1 AND u.tool_call_id = $2 AND "+
		"r.workspace_id = $3 AND r.user_id = $4 AND c.deleted_at IS NULL", run, callID, ws, user).
		Scan(&undoID, &rawInverse, &version, &used, &conv, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if used.Valid {
		return ErrUndoUsed
	}
	if !finished(status) {
		return ErrRunActive
	}
	var inv inverse
	if err := json.Unmarshal([]byte(rawInverse), &inv); err != nil {
		return err
	}
	p, err := r.store.Principal(ctx, ws, user)
	if err != nil {
		return err
	}
	if grown, err := r.store.hasChildren(ctx, ws, inv); err != nil {
		return err
	} else if grown {
		return ErrUndoChanged
	}
	if ok, err := r.store.claimUndo(ctx, ws, undoID); err != nil {
		return err
	} else if !ok {
		return ErrUndoUsed
	}
	inv.Input["expected_version"] = version
	args, err := json.Marshal(inv.Input)
	if err == nil && inv.Tool == restoreMemory {
		err = r.store.restore(ctx, ws, user, inv.Input)
	} else if err == nil {
		var raw json.RawMessage
		var isError bool
		raw, isError, err = r.toolbox.Call(ctx, p, inv.Tool, args)
		if err == nil && isError {
			_, text := toolOutput(raw)
			if strings.Contains(strings.ToLower(text), "version changed") {
				err = ErrUndoChanged
			} else {
				err = &UndoFailedError{Text: text}
			}
		}
	}
	if err != nil {
		if release := r.store.releaseUndo(context.WithoutCancel(ctx), ws, undoID); release != nil {
			return errors.Join(err, release)
		}
		return err
	}
	return r.store.markUndone(context.WithoutCancel(ctx), ws, conv, callID)
}

// claimUndo marks an undo used before its inverse runs, so two clicks run it once; false when it was used.
func (s *Store) claimUndo(ctx context.Context, ws, undo id.ID) (bool, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE assistant_undo SET used_at = $1 WHERE id = $2 AND used_at IS NULL",
		int64(timestamp.Now()), undo)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	return true, tx.Commit()
}

// releaseUndo frees an undo whose inverse failed, so the member can try again.
func (s *Store) releaseUndo(ctx context.Context, ws, undo id.ID) error {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE assistant_undo SET used_at = NULL WHERE id = $1", undo); err != nil {
		return err
	}
	return tx.Commit()
}

// markUndone sets undone on the receipt of the call in the saved message, so the receipt says "Undone" after a
// reload.
func (s *Store) markUndone(ctx context.Context, ws, conv id.ID, callID string) error {
	// find the message before the write lock: a long conversation is many rows
	var seq int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT seq FROM assistant_messages WHERE conversation_id = $1 AND "+
		"role = 'assistant' AND parts LIKE $2 AND parts LIKE $3 ORDER BY seq DESC LIMIT 1", conv, `%"data-receipt"%`,
		"%"+callID+"%").Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stored string
	err = tx.QueryRowContext(ctx, "SELECT parts FROM assistant_messages WHERE conversation_id = $1 AND seq = $2", conv,
		seq).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	match := struct {
		seq   int64
		parts string
	}{seq, stored}
	var parts []json.RawMessage
	if err := json.Unmarshal([]byte(match.parts), &parts); err != nil {
		return err
	}
	changed := false
	for i, raw := range parts {
		part := decodeObject(raw)
		data, _ := part["data"].(map[string]any)
		if part["type"] != "data-receipt" || data["toolCallId"] != callID {
			continue
		}
		data["undone"] = true
		if parts[i], err = json.Marshal(part); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return tx.Commit()
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE assistant_messages SET parts = $1 WHERE conversation_id = $2 AND seq = $3",
		string(encoded), conv, match.seq); err != nil {
		return err
	}
	return tx.Commit()
}

// hasChildren says whether a created task or doc that inv would trash got live sub-issues or sub-pages since:
// trashing it would trash them too, and adding one does not change its version.
func (s *Store) hasChildren(ctx context.Context, ws id.ID, inv inverse) (bool, error) {
	var query, key string
	switch inv.Tool {
	case "delete_task":
		query, key = "SELECT EXISTS (SELECT 1 FROM tasks WHERE workspace_id = $1 AND parent_task_id = $2 AND deleted_at IS NULL)", "task_id"
	case "delete_doc":
		query, key = "SELECT EXISTS (SELECT 1 FROM pages WHERE workspace_id = $1 AND parent_id = $2 AND deleted_at IS NULL)", "page_id"
	default:
		return false, nil
	}
	parent, _ := inv.Input[key].(string)
	var exists db.Flag
	err := s.db.Pool().QueryRowContext(ctx, query, ws, parent).Scan(&exists)
	return bool(exists), err
}
