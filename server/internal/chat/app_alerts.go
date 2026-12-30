package chat

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

const alertBlock = "orbit-alert"
const waitingSetup = "Waiting for a sample. Delivery will pause after capture."
const waitingSample = "Waiting for a signed event…"

type alertHook struct {
	HookTarget
	account  tasks.ServiceAccount
	settings appEndpoint
	sealed   []byte
	sample   string
}

func loadAlertHook(ctx context.Context, tx *sql.Tx, key id.ID) (alertHook, error) {
	var hook alertHook
	var raw string
	var conversation *id.ID
	err := tx.QueryRowContext(ctx, "SELECT w.workspace_id,w.conversation_id,w.created_by,w.name,i.settings,i.signing_key,i.service_account_id,COALESCE(i.sample,'') FROM app_sources w JOIN app_incoming i ON i.id=w.id LEFT JOIN chat_conversations c ON c.id=w.conversation_id LEFT JOIN chat_members m ON m.conversation_id=c.id AND m.user_id=w.created_by WHERE w.id=$1 AND w.revoked_at IS NULL AND i.enabled=1 AND (w.conversation_id IS NULL OR (c.archived_at IS NULL AND m.user_id IS NOT NULL))", key).Scan(&hook.WorkspaceID, &conversation, &hook.Sender.CreatedBy, &hook.Sender.Name, &raw, &hook.sealed, &hook.account.ID, &hook.sample)
	if errors.Is(err, sql.ErrNoRows) {
		return hook, ErrNotFound
	}
	if err != nil {
		return hook, err
	}
	if conversation != nil {
		hook.ConversationID = *conversation
	}
	hook.account.Name = hook.Sender.Name
	hook.Sender.WebhookID = key
	if err = appManager(ctx, tx, call{hook.WorkspaceID, hook.Sender.CreatedBy}); err != nil {
		return hook, err
	}
	return hook, json.Unmarshal([]byte(raw), &hook.settings)
}

func alertTaskInput(ctx context.Context, tx *sql.Tx, k call, e appEndpoint) (tasks.CreateTask, error) {
	input := tasks.CreateTask{Priority: "none"}
	err := tx.QueryRowContext(ctx, "SELECT project_id,id FROM task_statuses WHERE workspace_id=$1 AND id=$2 AND category<>'duplicate'", k.workspaceID, e.Status).Scan(&input.ProjectID, &input.StatusID)
	if errors.Is(err, sql.ErrNoRows) {
		return input, invalid("status_id")
	}
	if err != nil {
		return input, err
	}
	if _, err = access.RequireProject(ctx, tx, k.workspaceID, input.ProjectID, k.actorID); err != nil {
		return input, forbidden("This project is unavailable.")
	}
	if e.Assignee != "" {
		user, err := id.Parse(e.Assignee)
		if err != nil {
			return input, invalid("assignee_id")
		}
		if _, err = access.RequireProject(ctx, tx, k.workspaceID, input.ProjectID, user); err != nil {
			return input, invalid("assignee_id")
		}
		input.AssigneeIDs = []id.ID{user}
	}
	return input, nil
}

func mappedValue(payload map[string]any, path string) string {
	if path == "" {
		return ""
	}
	var v any = payload
	for _, part := range strings.Split(path, ".") {
		switch obj := v.(type) {
		case map[string]any:
			v = obj[part]
		case []any:
			n, err := strconv.Atoi(part)
			if err != nil || n < 0 || n >= len(obj) {
				return ""
			}
			v = obj[n]
		default:
			return ""
		}
	}
	switch value := v.(type) {
	case string:
		return strings.TrimSpace(value)
	case bool:
		return strconv.FormatBool(value)
	case json.Number:
		return value.String()
	}
	return ""
}

func matchesAlert(filter, event string) bool {
	if strings.TrimSpace(filter) == "" {
		return true
	}
	for _, item := range strings.Split(filter, ",") {
		if event != "" && strings.TrimSpace(item) == event {
			return true
		}
	}
	return false
}

// Only field names are retained during test capture. Raw error bodies can include secrets.
func sampleFields(payload map[string]any) string {
	fields := []string{}
	var visit func(map[string]any, string, int)
	visit = func(data map[string]any, prefix string, depth int) {
		if depth > 8 {
			return
		}
		for key, value := range data {
			if len(fields) >= 64 {
				return
			}
			path := prefix + key
			if len(path) > 120 || strings.ContainsAny(path, "\x00\r\n") {
				continue
			}
			switch child := value.(type) {
			case map[string]any:
				visit(child, path+".", depth+1)
			case []any:
				if len(child) > 0 {
					visit(map[string]any{"0": child[0]}, path+".", depth+1)
				}
			case string, json.Number, bool:
				fields = append(fields, path)
			}
		}
	}
	visit(payload, "", 0)
	slices.Sort(fields)
	return "Fields: " + strings.Join(fields, ", ")
}

func (h *routes) receiveApp(c *httpx.Ctx) error {
	key, err := pathID(c, "hook_id")
	if err != nil {
		return err
	}
	appKey, err := h.appKey()
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(c.R.Body, 65537))
	if err != nil {
		return httpx.Validation("payload")
	}
	if len(raw) > 65536 {
		return httpx.TooLarge()
	}
	var workspace id.ID
	var sealed []byte
	var settings string
	err = h.store.db.Pool().QueryRowContext(c.Context(), "SELECT w.workspace_id,i.signing_key,i.settings FROM app_incoming i JOIN app_sources w ON w.id=i.id WHERE i.id=$1 AND i.enabled=1 AND w.revoked_at IS NULL", key).Scan(&workspace, &sealed, &settings)
	if errors.Is(err, sql.ErrNoRows) {
		return problem(ErrNotFound)
	}
	if err != nil {
		return err
	}
	secret, err := decryptSigningSecret(appKey, sealed)
	if err != nil {
		return problem(err)
	}
	var config appEndpoint
	if err = json.Unmarshal([]byte(settings), &config); err != nil {
		return err
	}
	if !config.authenticates(c.R.Header, secret, raw) {
		return problem(forbidden("Invalid webhook credentials."))
	}
	var payload map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if !json.Valid(raw) || decoder.Decode(&payload) != nil || payload == nil {
		return httpx.Validation("payload")
	}
	digest := sha256.Sum256(raw)
	// Only a new alert message notifies. An occurrence update rewrites a known message and stays silent.
	var created *MessageRecord
	_, _, err = publish(c.Context(), h, workspace, key, func(ctx context.Context) (*Written[MessageRecord], error) {
		tx, err := h.store.db.WorkspaceTransaction(ctx, workspace.String())
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		hook, err := loadAlertHook(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		if !hmac.Equal(hook.sealed, sealed) || hook.WorkspaceID != workspace {
			return nil, ErrNotFound
		}
		now := timestamp.Now()
		receipt, err := tx.ExecContext(ctx, "INSERT INTO app_receipts(hook_id,delivery_id,received_at) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", key, hex.EncodeToString(digest[:]), now)
		if err != nil {
			return nil, err
		}
		if n, err := receipt.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return &Written[MessageRecord]{}, nil
		}
		if _, err = tx.ExecContext(ctx, "UPDATE app_incoming SET last_used_at=$1 WHERE id=$2", now, key); err != nil {
			return nil, err
		}
		if hook.sample == waitingSample || hook.sample == waitingSetup {
			enabled := int64(1)
			if hook.sample == waitingSetup {
				enabled = 0
			}
			if _, err = tx.ExecContext(ctx, "UPDATE app_incoming SET sample=$1,enabled=$3 WHERE id=$2", sampleFields(payload), key, enabled); err != nil {
				return nil, err
			}
			return &Written[MessageRecord]{}, tx.Commit()
		}
		e := hook.settings
		if e.FilterField == "" {
			e.FilterField = "event"
		}
		if !matchesAlert(e.Filter, mappedValue(payload, e.FilterField)) {
			return &Written[MessageRecord]{}, tx.Commit()
		}
		title, external, link := mappedValue(payload, e.Title), mappedValue(payload, e.External), mappedValue(payload, e.URL)
		if strings.Contains(e.Title, "{{") {
			title = renderAlert(payload, e.Title)
		}
		description := renderAlert(payload, e.Description)
		if len(description) > 16384 || strings.ContainsRune(description, 0) {
			return nil, invalid("description_template")
		}
		if e.External == "" {
			external = hex.EncodeToString(digest[:])
		}
		if title == "" || external == "" || len(external) > 255 || strings.ContainsAny(title+external+link, "\x00") {
			return nil, invalid("mapping")
		}
		title = cut(strings.NewReplacer("<", "‹", ">", "›", "\n", " ", "\r", " ").Replace(title), 500)
		if link != "" {
			u, err := url.Parse(link)
			if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" || len(link) > 2048 || strings.ContainsAny(link, "<>\\") {
				return nil, invalid("url_field")
			}
		}
		alert := id.New()
		res, err := tx.ExecContext(ctx, "INSERT INTO app_alerts(id,hook_id,external_id,title,source_url,state,created_at,description) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING", alert, key, external, title, link, e.Mode, now, description)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			// A new occurrence of a known issue updates its existing alert. Exact
			// retries were rejected above, before changing the occurrence count.
			var messageID, taskID *id.ID
			var state string
			var count int64
			if err = tx.QueryRowContext(ctx, "UPDATE app_alerts SET occurrences=occurrences+1,last_received_at=$1 WHERE hook_id=$2 AND external_id=$3 RETURNING message_id,task_id,state,occurrences,title,source_url", now, key, external).Scan(&messageID, &taskID, &state, &count, &title, &link); err != nil {
				return nil, err
			}
			if messageID != nil && state != "ignored" {
				original, err := h.store.loadMessage(ctx, tx, *messageID)
				if err != nil {
					return nil, err
				}
				if original != nil && !original.Deleted && original.Bot != nil && original.Bot.WebhookID == key {
					body, blocks := h.alertMessage(fmt.Sprintf("%s · %d occurrences", title, count), link, state, taskID)
					events, next, err := h.store.rewriteMessage(ctx, tx, original, body, blocks, nil)
					if err != nil {
						return nil, err
					}
					return finish(ctx, tx, events, *next)
				}
			}
			return &Written[MessageRecord]{}, tx.Commit()
		}
		var task *id.ID
		if e.Mode == "automatic" {
			task, err = h.createAlertTask(ctx, tx, hook, hook.Sender.CreatedBy, title, link, description, c.RequestID(), &hook.account)
			if err != nil {
				return nil, err
			}
		}
		if e.Channel == "" {
			if _, err = tx.ExecContext(ctx, "UPDATE app_alerts SET task_id=$1 WHERE id=$2", task, alert); err != nil {
				return nil, err
			}
			return &Written[MessageRecord]{}, tx.Commit()
		}
		body, blocks := h.alertMessage(title, link, e.Mode, task)
		bot := BotRecord{WebhookID: key, Name: hook.Sender.Name, Interactive: e.Mode == "review"}
		message, err := h.store.insertMessage(ctx, tx, newMessage{conversationID: hook.ConversationID, kind: KindMessage, authorID: hook.Sender.CreatedBy, body: body, bot: &bot, blocks: &blocks, now: now})
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE chat_conversations SET message_count=message_count+1,last_message_at=$1 WHERE id=$2", now, hook.ConversationID); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE app_alerts SET message_id=$1,task_id=$2 WHERE id=$3", message.ID, task, alert); err != nil {
			return nil, err
		}
		events := &events{counted: &hook.ConversationID}
		events.conversation(hook.ConversationID, MessageCreated{Message: *message})
		written, err := finish(ctx, tx, events, *message)
		if err == nil {
			created = &written.Value
		}
		return written, err
	})
	if err != nil {
		return problem(err)
	}
	if created != nil {
		PushChatMessage(h.store.db, created)
	}
	return c.OK(actionResult{OK: true})
}

func (h *routes) createAlertTask(ctx context.Context, tx *sql.Tx, hook alertHook, actor id.ID, title, link, description, request string, account *tasks.ServiceAccount) (*id.ID, error) {
	input, err := alertTaskInput(ctx, tx, call{hook.WorkspaceID, actor}, hook.settings)
	if err != nil {
		return nil, err
	}
	input.Title = title
	// Incoming values are plain text. Never resolve a sender's Markdown as member mentions.
	if description != "" {
		input.DescriptionJSON = []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": description}}}}
	}
	if link != "" {
		input.SourceURL = &link
	}
	task, err := tasks.NewStore(h.store.db).CreateAlertTask(ctx, tx, hook.WorkspaceID, actor, account, input, request, timestamp.Now())
	if err != nil {
		return nil, tasks.Problem(err)
	}
	return &task.ID, nil
}

func (h *routes) alertMessage(title, link, state string, task *id.ID) (string, []MessageBlock) {
	body := title
	buttons := []ButtonElement{}
	add := func(label, action string, url *string) {
		buttons = append(buttons, ButtonElement{Text: BlockText{TextPlain, label}, ActionID: &action, URL: url})
	}
	if state == "review" {
		add("Create ticket", "create", nil)
		buttons[0].Style = new(ButtonPrimary)
		add("Ignore", "ignore", nil)
	}
	if task != nil {
		body += " — Ticket created"
		target := strings.TrimRight(h.services.PublicOrigin, "/") + "/tasks/" + task.String()
		add("View task", "task", &target)
	} else if state == "ignored" {
		body += " — Ignored"
	}
	if link != "" {
		add("View source", "source", &link)
	}
	block := alertBlock
	blocks := []MessageBlock{{Value: SectionBlock{Text: &BlockText{TextPlain, body}}}}
	if len(buttons) > 0 {
		blocks = append(blocks, MessageBlock{Value: ActionsBlock{Elements: buttons, BlockID: &block}})
	}
	return body, blocks
}

func (h *routes) alertClick(c *httpx.Ctx, k call, messageID id.ID, action string) (bool, error) {
	var key id.ID
	err := h.store.db.Pool().QueryRowContext(c.Context(), "SELECT a.hook_id FROM app_alerts a JOIN chat_webhooks w ON w.id=a.hook_id WHERE a.message_id=$1 AND w.workspace_id=$2", messageID, k.workspaceID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	_, _, err = publish(c.Context(), h, k.workspaceID, k.actorID, func(ctx context.Context) (*Written[MessageRecord], error) {
		tx, err := h.store.db.WorkspaceTransaction(ctx, k.workspaceID.String())
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		a, msg, err := h.store.loadMessageAccess(ctx, tx, k.workspaceID, k.actorID, messageID)
		if err != nil {
			return nil, err
		}
		if _, err = a.requireMember(); err != nil {
			return nil, err
		}
		if err = a.requireOpen(); err != nil {
			return nil, err
		}
		if msg.Deleted || msg.Bot == nil || msg.Bot.WebhookID != key {
			return nil, ErrNotFound
		}
		hook, err := loadAlertHook(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		if _, err = alertTaskInput(ctx, tx, k, hook.settings); err != nil {
			return nil, err
		}
		var title, link, state, description string
		err = tx.QueryRowContext(ctx, "SELECT title,source_url,state,description FROM app_alerts WHERE message_id=$1 AND hook_id=$2", messageID, key).Scan(&title, &link, &state, &description)
		if err != nil {
			return nil, err
		}
		if state != "review" {
			return &Written[MessageRecord]{}, nil
		}
		var task *id.ID
		switch action {
		case "create":
			if _, err = alertTaskInput(ctx, tx, call{k.workspaceID, hook.Sender.CreatedBy}, hook.settings); err != nil {
				return nil, err
			}
			task, err = h.createAlertTask(ctx, tx, hook, k.actorID, title, link, description, c.RequestID(), nil)
			if err != nil {
				return nil, err
			}
			state = "created"
		case "ignore":
			state = "ignored"
		default:
			return nil, invalid("action_id")
		}
		if _, err = tx.ExecContext(ctx, "UPDATE app_alerts SET task_id=$1,state=$2,decided_by=$3 WHERE message_id=$4", task, state, k.actorID, messageID); err != nil {
			return nil, err
		}
		body, blocks := h.alertMessage(title, link, state, task)
		events, next, err := h.store.rewriteMessage(ctx, tx, msg, body, blocks, nil)
		if err != nil {
			return nil, err
		}
		return finish(ctx, tx, events, *next)
	})
	if err != nil {
		return true, problem(err)
	}
	return true, c.OK(actionResult{OK: true})
}

func (e appEndpoint) authenticates(headers http.Header, secret string, raw []byte) bool {
	switch e.Auth {
	case "bearer":
		return hmac.Equal([]byte(headers.Get("Authorization")), []byte("Bearer "+secret))
	case "header":
		return e.validAuth() && hmac.Equal([]byte(headers.Get(e.Header)), []byte(secret))
	case "", "hmac":
		signature := headers.Get("X-Owlee-Signature")
		if signature == "" {
			signature = headers.Get("X-Orbit-Signature")
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(raw)

		return hmac.Equal([]byte(signature), []byte("sha256="+hex.EncodeToString(mac.Sum(nil))))
	}
	return false
}

var placeholder = regexp.MustCompile(`\{\{ *([a-zA-Z0-9_.$-]+) *\}\}`)

func validTemplate(pattern string) bool {
	rest := placeholder.ReplaceAllString(pattern, "")
	return !strings.Contains(rest, "{{") && !strings.Contains(rest, "}}") && strings.Count(pattern, "{{") <= 32
}

// Interpolate fields once. A value from a sender is never evaluated as a template.
func renderAlert(payload map[string]any, pattern string) string {
	return strings.TrimSpace(placeholder.ReplaceAllStringFunc(pattern, func(key string) string {
		return mappedValue(payload, strings.TrimSpace(key[2:len(key)-2]))
	}))
}
