package assistant

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// What an automation's inbox notice says (notifications.assistant_notice).
const (
	NoticeAnswered  = "answered"
	NoticeApproval  = "approval"
	NoticeQuestion  = "question"
	NoticeTurnedOff = "turned_off"
)

const (
	// dueBatch bounds the automations one sweep round starts.
	dueBatch = 50
	// noticeDetailRunes is the longest text of a notice.
	noticeDetailRunes = 300
	// automationTitleNameRunes is the longest name in the title of an automation's conversation, which ends with
	// the date (titleRunes in all).
	automationTitleNameRunes = 44
)

// RunAutomation starts a run of one of the member's automations now (Run now); the schedule does not move. It
// returns the run's conversation.
func (r *Runner) RunAutomation(ctx context.Context, ws, user, automation id.ID) (id.ID, error) {
	a, err := r.store.GetAutomation(ctx, ws, user, automation)
	if err != nil {
		return id.ID{}, err
	}
	return r.startAutomation(ctx, a)
}

// startAutomation makes a conversation for a run of a and starts the run with its instruction, as its owner.
func (r *Runner) startAutomation(ctx context.Context, a Automation) (id.ID, error) {
	loc, err := loadZone(a.Timezone)
	if err != nil {
		loc = time.UTC
	}
	name := a.Name
	if utf8.RuneCountInString(name) > automationTitleNameRunes {
		name = strings.TrimSpace(string([]rune(name)[:automationTitleNameRunes-1])) + "…"
	}
	title := name + " — " + r.now().In(loc).Format("2 Jan 2006")
	// a run that would be skipped (the assistant is off, or the owner lost access) makes no conversation first
	if _, err := r.settings.Resolve(ctx, a.workspace); err != nil {
		return id.ID{}, err
	}
	if _, err := r.store.Principal(ctx, a.workspace, a.userID); err != nil {
		return id.ID{}, err
	}
	conv, err := r.store.createAutomationConversation(ctx, a.workspace, a.userID, a.ID, title)
	if err != nil {
		return id.ID{}, err
	}
	message := wire.Message{Role: wire.RoleUser, Parts: []wire.Part{wire.TextPart{Text: a.Instruction}}}
	if _, err := r.Start(ctx, StartInput{WorkspaceID: a.workspace, UserID: a.userID, ConversationID: conv,
		Message: message, Trigger: OriginAutomation}); err != nil {
		if dropErr := r.store.dropEmptyConversation(ctx, a.workspace, conv); dropErr != nil {
			slog.Warn("assistant automation conversation left", "conversation", conv, "error", dropErr)
		}
		return id.ID{}, err
	}
	return conv, nil
}

// skipped says an automation's run did not start because the assistant is not there for its owner: off or not
// set up for the workspace, or the owner lost access. Its schedule moves on and nothing counts as a failure.
func skipped(err error) bool {
	return errors.Is(err, ErrDisabled) || errors.Is(err, ErrNotConfigured) || errors.Is(err, ErrUnavailable) ||
		errors.Is(err, ErrNotFound)
}

// RunDueAutomations starts the runs of the automations that are due. Each is claimed by moving its next run, so
// one server starts it; a server that was down runs a missed automation once.
func (r *Runner) RunDueAutomations(ctx context.Context) error {
	now := r.now()
	due, err := r.store.dueAutomations(ctx, now.UnixMilli())
	if err != nil {
		return err
	}
	for _, a := range due {
		next := a.nextAfter(now)
		a, claimed, err := r.store.claimAutomation(ctx, a, next, now.UnixMilli())
		if err != nil {
			return err
		}
		if !claimed || next == nil {
			continue
		}
		if _, err := r.startAutomation(ctx, a); err != nil && !skipped(err) {
			text := msgFailed
			var quota *QuotaError
			if errors.As(err, &quota) {
				text = quota.Error()
			} else {
				slog.Error("assistant automation did not start", "automation", a.ID, "error", err)
			}
			if err := r.automationFailed(ctx, a, nil, text); err != nil {
				return err
			}
		}
	}
	return nil
}

// nextAfter is the automation's next run after now; nil when its schedule no longer runs (then it turns off).
func (a Automation) nextAfter(now time.Time) *int64 {
	loc, err := loadZone(a.Timezone)
	if err != nil {
		return nil
	}
	s, err := parseSchedule(a.Schedule)
	if err != nil {
		return nil
	}
	at, ok := s.next(now, loc)
	if !ok {
		return nil
	}
	v := at.UnixMilli()
	return &v
}

// automationSettled follows a run of an automation that ended or parked: it tells the owner what needs them, or
// the answer when the run changed nothing, and counts failures.
func (r *Runner) automationSettled(row RunRow) {
	if row.Origin != OriginAutomation {
		return
	}
	ctx := context.Background()
	conv, err := r.store.conversation(ctx, r.store.db.Pool(), row.WorkspaceID, row.UserID, row.ConversationID)
	if err != nil || conv.AutomationID == nil {
		return
	}
	a, err := r.store.GetAutomation(ctx, row.WorkspaceID, row.UserID, *conv.AutomationID)
	if err != nil {
		return
	}
	switch row.Status {
	case RunDone:
		err = r.automationDone(ctx, a, row)
	case RunAwaitingApproval:
		err = r.store.addNotice(ctx, a, &conv.ID, NoticeApproval, approvalText(row.Pending))
	case RunAwaitingInput:
		err = r.store.addNotice(ctx, a, &conv.ID, NoticeQuestion, "Orbit has a question for you.")
	case RunInterrupted:
		// the server stopped in the middle of the run: not the automation's fault, and its next run comes as planned
		return
	case RunFailed:
		text := row.Error
		if text == "" {
			text = msgFailed
		}
		err = r.automationFailed(ctx, a, &conv.ID, text)
	}
	if err != nil {
		slog.Error("assistant automation outcome not saved", "automation", a.ID, "run", row.ID, "error", err)
	}
}

// automationDone clears the automation's failures and, when the run changed nothing (its answer goes nowhere
// else), sends the answer to the inbox.
func (r *Runner) automationDone(ctx context.Context, a Automation, row RunRow) error {
	if _, err := r.store.db.Pool().ExecContext(ctx, "UPDATE assistant_automations SET failures = 0 WHERE id = $1 AND failures > 0",
		a.ID); err != nil {
		return err
	}
	messages, err := r.store.Messages(ctx, row.ConversationID)
	if err != nil {
		return err
	}
	answer, _, err := answerOf(messages, row.ID)
	if err != nil || madeChanges(answer) {
		return err
	}
	return r.store.addNotice(ctx, a, &row.ConversationID, NoticeAnswered, noticeText(answer))
}

var (
	markdownLink     = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	markdownLead     = regexp.MustCompile(`^(#{1,6}\s+|>\s*|[-*+]\s+|\d+[.)]\s+)+`)
	markdownOpening  = regexp.MustCompile(`(^|[\s(\[])(\*{1,3}|_{1,3}|~~)(\S)`)
	markdownClosing  = regexp.MustCompile(`(\S)(\*{1,3}|_{1,3}|~~)($|[\s).,:;!?\]])`)
	markdownSpaces   = regexp.MustCompile(`\s+`)
	markdownFenceTag = "```"
)

// noticeText is an answer's words (answerWords) for the inbox and a push, which show plain text: its Markdown
// (headings, lists, quotes, emphasis, links, code marks) left out. An answer with no words (only a view) says where
// to read it.
func noticeText(m wire.Message) string {
	var words []string
	texts, _ := answerWords(m)
	for _, text := range texts {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, markdownFenceTag) {
				continue
			}
			line = markdownLink.ReplaceAllString(markdownLead.ReplaceAllString(line, ""), "$1")
			// code spans keep their text as written; emphasis marks go only outside them
			spans := strings.Split(line, "`")
			for i := 0; i < len(spans); i += 2 {
				spans[i] = markdownClosing.ReplaceAllString(markdownOpening.ReplaceAllString(spans[i], "$1$3"), "$1$3")
			}
			if line = strings.TrimSpace(strings.Join(spans, "")); line != "" {
				words = append(words, line)
			}
		}
	}
	if text := markdownSpaces.ReplaceAllString(strings.Join(words, " "), " "); text != "" {
		return text
	}
	return "Open it to read the answer."
}

// madeChanges says the run wrote something: a call that ran with a receipt, or one that was approved.
func madeChanges(m wire.Message) bool {
	for _, part := range m.Parts {
		tool, ok := part.(wire.ToolPart)
		if !ok || tool.State != wire.ToolOutputAvailable {
			continue
		}
		var decision string
		_ = json.Unmarshal(tool.ToolMetadata["decision"], &decision)
		if decision == DecideReceipt.String() || decision == DecidePark.String() {
			return true
		}
	}
	return false
}

// approvalText says what waits for the owner's approval: "Waiting for your approval to delete task."
func approvalText(raw json.RawMessage) string {
	var waiting pending
	_ = json.Unmarshal(raw, &waiting)
	var names []string
	for _, call := range waiting.Calls {
		name := strings.ReplaceAll(call.Name, "_", " ")
		if call.Kind == kindApproval && !containsString(names, name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "Waiting for your approval."
	}
	return "Waiting for your approval to " + joinWords(names) + "."
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// automationFailed counts a failed run of a; at automationFailureLimit in a row it turns the automation off and,
// when this failure turned it off, tells the owner why.
func (r *Runner) automationFailed(ctx context.Context, a Automation, conv *id.ID, text string) error {
	tx, err := r.store.db.WorkspaceTransaction(ctx, a.workspace.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// a member who paused it turned it off themselves: the failure counts, but no notice says it was turned off
	var wasEnabled int64
	err = tx.QueryRowContext(ctx, "SELECT enabled FROM assistant_automations WHERE id = $1", a.ID).Scan(&wasEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures, enabled int64
	err = tx.QueryRowContext(ctx, "UPDATE assistant_automations SET failures = failures + 1, "+
		"enabled = CASE WHEN failures + 1 >= $1 THEN 0 ELSE enabled END, "+
		"next_run_at = CASE WHEN failures + 1 >= $1 THEN NULL ELSE next_run_at END, updated_at = $2 "+
		"WHERE id = $3 RETURNING failures, enabled", automationFailureLimit, int64(timestamp.Now()), a.ID).
		Scan(&failures, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if wasEnabled == 1 && failures == automationFailureLimit && enabled == 0 {
		if err := r.store.insertNotice(ctx, tx, a, conv, NoticeTurnedOff, text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// createAutomationConversation makes the conversation of a run of automation.
func (s *Store) createAutomationConversation(ctx context.Context, ws, user, automation id.ID, title string) (id.ID, error) {
	conv := id.New()
	now := int64(timestamp.Now())
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return conv, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_conversations (id, workspace_id, user_id, title, automation_id, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $6)", conv, ws, user, title, automation, now); err != nil {
		return conv, err
	}
	return conv, tx.Commit()
}

// dueAutomations are the automations that are on and due at now, the longest due first.
func (s *Store) dueAutomations(ctx context.Context, now int64) ([]Automation, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT "+automationColumns+" FROM assistant_automations "+
		"WHERE enabled = 1 AND next_run_at <= $1 ORDER BY next_run_at, id LIMIT $2", now, dueBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Automation
	for rows.Next() {
		a, err := scanAutomation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// claimAutomation moves a's next run to next (nil turns a broken schedule off) when no other server did: true
// when this call claimed the run, with the automation as it is now.
func (s *Store) claimAutomation(ctx context.Context, a Automation, next *int64, now int64) (Automation, bool, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, a.workspace.String())
	if err != nil {
		return a, false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE assistant_automations SET next_run_at = $1, last_run_at = $2, enabled = $3 "+
		"WHERE id = $4 AND enabled = 1 AND next_run_at = $5", nullable(next), now, onOff(next != nil), a.ID, *a.NextRunAt)
	if err != nil {
		return a, false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return a, false, err
	}
	// the name or instruction may have changed since the sweep read it: the run starts with the row as it is now
	current, err := s.automation(ctx, tx, a.workspace, a.userID, a.ID)
	if err != nil {
		return a, false, err
	}
	return current, true, tx.Commit()
}

// addNotice adds an inbox notice of a for its owner.
func (s *Store) addNotice(ctx context.Context, a Automation, conv *id.ID, notice, detail string) error {
	tx, err := s.db.WorkspaceTransaction(ctx, a.workspace.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.insertNotice(ctx, tx, a, conv, notice, detail); err != nil {
		return err
	}
	return tx.Commit()
}

// insertNotice adds the notice in tx, unless the owner left the workspace.
func (s *Store) insertNotice(ctx context.Context, tx *sql.Tx, a Automation, conv *id.ID, notice, detail string) error {
	detail = strings.TrimSpace(detail)
	if utf8.RuneCountInString(detail) > noticeDetailRunes {
		detail = strings.TrimSpace(string([]rune(detail)[:noticeDetailRunes-1])) + "…"
	}
	var convValue, detailValue any
	if conv != nil {
		convValue = *conv
	}
	if detail != "" {
		detailValue = detail
	}
	notification := id.New()
	_, err := tx.ExecContext(ctx, "INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, "+
		"assistant_conversation_id, assistant_notice, assistant_title, assistant_detail, dedupe_key, created_at) "+
		"SELECT $1, $2, $3, $3, 'assistant', $4, $5, $6, $7, $8, $9 "+
		"WHERE EXISTS (SELECT 1 FROM memberships WHERE workspace_id = $2 AND user_id = $3)",
		notification, a.workspace, a.userID, convValue, notice, a.Name, detailValue,
		"assistant:"+notification.String(), int64(timestamp.Now()))
	return err
}
