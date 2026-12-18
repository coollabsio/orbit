package api

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

// SignIn is the outcome of a sign-in step: a session (Token, which is empty in a browser, where the server sets
// its cookie), or the token of the second step when the account has two-factor authentication.
type SignIn struct {
	User           User
	Token          string
	TwoFactorToken string
}

// NeedsSecondFactor reports whether the sign-in waits for an authenticator code.
func (s SignIn) NeedsSecondFactor() bool { return s.TwoFactorToken != "" }

func signedIn(a loginAnswer, native bool) (SignIn, error) {
	if a.TwoFactorToken != "" {
		return SignIn{TwoFactorToken: a.TwoFactorToken}, nil
	}
	if a.SessionToken != nil {
		return SignIn{User: a.User, Token: *a.SessionToken}, nil
	}
	if native {
		return SignIn{}, errors.New("The server did not return a session token. Update the Orbit server.")
	}
	return SignIn{User: a.User}, nil
}

// ---- auth

func (c *Client) AuthOptions(ctx context.Context) (AuthOptions, error) {
	var out AuthOptions
	return out, c.get(ctx, "/api/v1/auth/options", nil, &out)
}

// Login signs in with a password. native is whether the app expects the token in the body (no cookie jar).
func (c *Client) Login(ctx context.Context, email, password string, native bool) (SignIn, error) {
	var out loginAnswer
	if err := c.post(ctx, "/api/v1/auth/login", map[string]string{"email": email, "password": password}, &out); err != nil {
		return SignIn{}, err
	}
	return signedIn(out, native)
}

// LoginSecondFactor finishes a sign-in with the authenticator's code, or a recovery code.
func (c *Client) LoginSecondFactor(ctx context.Context, twoFactorToken, code string, native bool) (SignIn, error) {
	var out loginAnswer
	if err := c.post(ctx, "/api/v1/auth/login/two-factor", map[string]string{"two_factor_token": twoFactorToken, "code": code}, &out); err != nil {
		return SignIn{}, err
	}
	return signedIn(out, native)
}

func (c *Client) Me(ctx context.Context) (User, error) {
	var out User
	return out, c.get(ctx, "/api/v1/auth/me", nil, &out)
}

func (c *Client) UpdateMe(ctx context.Context, change ProfileChange) (User, error) {
	var out User
	return out, c.patch(ctx, "/api/v1/auth/me", change, &out)
}

func (c *Client) Logout(ctx context.Context) error {
	return c.post(ctx, "/api/v1/auth/logout", nil, nil)
}

func (c *Client) Sessions(ctx context.Context) ([]Session, error) {
	var out []Session
	return out, c.get(ctx, "/api/v1/auth/sessions", nil, &out)
}

func (c *Client) RevokeSession(ctx context.Context, id string) error {
	return c.delete(ctx, "/api/v1/auth/sessions/"+url.PathEscape(id), nil)
}

// ---- workspaces

func (c *Client) Workspaces(ctx context.Context) ([]Workspace, error) {
	var out []Workspace
	return out, c.get(ctx, "/api/v1/workspaces", nil, &out)
}

func (c *Client) CreateWorkspace(ctx context.Context, name string) (Workspace, error) {
	var out Workspace
	return out, c.post(ctx, "/api/v1/workspaces", map[string]string{"name": name}, &out)
}

func (c *Client) Members(ctx context.Context, workspaceID string) ([]Member, error) {
	return all[Member](ctx, c, ws(workspaceID)+"/members", nil)
}

// ---- tasks

func (c *Client) Projects(ctx context.Context, workspaceID string) ([]Project, error) {
	return all[Project](ctx, c, ws(workspaceID)+"/projects", nil)
}

func (c *Client) Statuses(ctx context.Context, workspaceID, projectID string) ([]Status, error) {
	return all[Status](ctx, c, ws(workspaceID)+"/projects/"+url.PathEscape(projectID)+"/statuses", nil)
}

// TaskQuery narrows the task list. View is a server view (`mine`, `my_week`, `overdue`, …).
type TaskQuery struct {
	View      string
	ProjectID string
	Limit     int
}

// Tasks returns every task of the query (Limit 0), or its first page and whether there are more.
func (c *Client) Tasks(ctx context.Context, workspaceID string, q TaskQuery) ([]Task, bool, error) {
	query := url.Values{}
	if q.View != "" {
		query.Set("view", q.View)
	}
	if q.ProjectID != "" {
		query.Set("project_id", q.ProjectID)
	}
	if q.Limit > 0 {
		query.Set("limit", strconv.Itoa(q.Limit))
		var page pageOf[Task]
		err := c.get(ctx, ws(workspaceID)+"/tasks", query, &page)
		return page.Items, page.NextCursor != nil && *page.NextCursor != "", err
	}
	items, err := all[Task](ctx, c, ws(workspaceID)+"/tasks", query)
	return items, false, err
}

func (c *Client) Task(ctx context.Context, workspaceID, taskID string) (Task, error) {
	var out Task
	return out, c.get(ctx, ws(workspaceID)+"/tasks/"+url.PathEscape(taskID), nil, &out)
}

func (c *Client) CreateTask(ctx context.Context, workspaceID string, t NewTask) (Task, error) {
	var out Task
	return out, c.post(ctx, ws(workspaceID)+"/tasks", t, &out)
}

func (c *Client) UpdateTask(ctx context.Context, workspaceID, taskID string, change TaskChange) (Task, error) {
	var out Task
	return out, c.patch(ctx, ws(workspaceID)+"/tasks/"+url.PathEscape(taskID), change, &out)
}

// TrashTask moves the task to the trash, as the web's Delete.
func (c *Client) TrashTask(ctx context.Context, workspaceID string, t Task) error {
	return c.delete(ctx, ws(workspaceID)+"/tasks/"+url.PathEscape(t.ID), url.Values{"expected_version": {strconv.FormatInt(t.Version, 10)}})
}

func (c *Client) Comments(ctx context.Context, workspaceID, taskID string) ([]Comment, error) {
	return all[Comment](ctx, c, ws(workspaceID)+"/tasks/"+url.PathEscape(taskID)+"/comments", nil)
}

func (c *Client) AddComment(ctx context.Context, workspaceID, taskID, body string) (Comment, error) {
	var out Comment
	return out, c.post(ctx, ws(workspaceID)+"/tasks/"+url.PathEscape(taskID)+"/comments", map[string]any{"body": body, "mentioned_user_ids": []string{}}, &out)
}

// ---- docs

func (c *Client) Teamspaces(ctx context.Context, workspaceID string) ([]Teamspace, error) {
	var out pageOf[Teamspace]
	return out.Items, c.get(ctx, ws(workspaceID)+"/teamspaces", nil, &out)
}

func (c *Client) Pages(ctx context.Context, workspaceID string) ([]PageSummary, error) {
	var out pageOf[PageSummary]
	return out.Items, c.get(ctx, ws(workspaceID)+"/pages", nil, &out)
}

func (c *Client) Page(ctx context.Context, workspaceID, pageID string) (Page, error) {
	var out Page
	return out, c.get(ctx, ws(workspaceID)+"/pages/"+url.PathEscape(pageID), nil, &out)
}

func (c *Client) CreatePage(ctx context.Context, workspaceID string, p NewPage) (Page, error) {
	var out Page
	return out, c.post(ctx, ws(workspaceID)+"/pages", p, &out)
}

func (c *Client) RenamePage(ctx context.Context, workspaceID string, p PageSummary, title string) (Page, error) {
	var out Page
	return out, c.patch(ctx, ws(workspaceID)+"/pages/"+url.PathEscape(p.ID), map[string]any{"expected_version": p.Version, "title": title}, &out)
}

// ---- chat

func (c *Client) Conversations(ctx context.Context, workspaceID string) ([]Conversation, error) {
	var out []Conversation
	return out, c.get(ctx, ws(workspaceID)+"/chat/conversations", nil, &out)
}

func (c *Client) ChatCategories(ctx context.Context, workspaceID string) ([]ChatCategory, error) {
	var out []ChatCategory
	return out, c.get(ctx, ws(workspaceID)+"/chat/categories", nil, &out)
}

func (c *Client) ChatStates(ctx context.Context, workspaceID string) ([]ConversationState, error) {
	var out []ConversationState
	return out, c.get(ctx, ws(workspaceID)+"/chat/states", nil, &out)
}

// Messages returns the newest page of a conversation (before == ""), or the page before a message. Items are
// oldest first.
func (c *Client) Messages(ctx context.Context, workspaceID, conversationID, before string) (MessagePage, error) {
	q := url.Values{"limit": {"50"}}
	if before != "" {
		q.Set("before", before)
	}
	var out MessagePage
	return out, c.get(ctx, ws(workspaceID)+"/chat/conversations/"+url.PathEscape(conversationID)+"/messages", q, &out)
}

// SendMessage posts markdown. nonce makes a retry of the same send safe: the server keeps one message per nonce.
func (c *Client) SendMessage(ctx context.Context, workspaceID, conversationID, body, nonce string) (Message, error) {
	var out struct {
		Result Message `json:"result"`
	}
	err := c.post(ctx, ws(workspaceID)+"/chat/conversations/"+url.PathEscape(conversationID)+"/messages", map[string]string{"body": body, "nonce": nonce}, &out)
	return out.Result, err
}

func (c *Client) MarkConversationRead(ctx context.Context, workspaceID, conversationID string) error {
	return c.post(ctx, ws(workspaceID)+"/chat/conversations/"+url.PathEscape(conversationID)+"/read", nil, nil)
}

// ---- activity

func (c *Client) Notifications(ctx context.Context, workspaceID string, unread bool) ([]Notification, error) {
	q := url.Values{"limit": {"100"}}
	if unread {
		q.Set("unread", "true")
	}
	var out pageOf[Notification]
	return out.Items, c.get(ctx, ws(workspaceID)+"/notifications", q, &out)
}

func (c *Client) MarkNotificationRead(ctx context.Context, workspaceID, id string) error {
	return c.post(ctx, ws(workspaceID)+"/notifications/"+url.PathEscape(id)+"/read", nil, nil)
}

func (c *Client) MarkAllNotificationsRead(ctx context.Context, workspaceID string) error {
	return c.post(ctx, ws(workspaceID)+"/notifications/read-all", nil, nil)
}

// ---- push

// PushNotConfigured reports whether the server has no push service for the platform (no relay or no FCM account).
func PushNotConfigured(err error) bool { return IsCode(err, "push_not_configured") }

func (c *Client) RegisterAPNs(ctx context.Context, d RelayDevice, label string) (PushDevice, error) {
	var out PushDevice
	return out, c.post(ctx, "/api/v1/push/apns", map[string]string{"device": d.Device, "device_key": d.DeviceKey, "label": label}, &out)
}

func (c *Client) RegisterFCM(ctx context.Context, token, label string) (PushDevice, error) {
	var out PushDevice
	return out, c.post(ctx, "/api/v1/push/fcm", map[string]string{"token": token, "label": label}, &out)
}
