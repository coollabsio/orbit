package api

import "encoding/json"

// The records keep the fields the app shows or sends back; the server sends more, which decoding drops.

type UserStatus struct {
	Presence string  `json:"presence"`
	Emoji    *string `json:"emoji"`
	Text     *string `json:"text"`
}

type User struct {
	ID                string     `json:"id"`
	Email             string     `json:"email"`
	DisplayName       string     `json:"display_name"`
	InstallationAdmin bool       `json:"installation_admin"`
	HasPassword       bool       `json:"has_password"`
	AvatarURL         *string    `json:"avatar_url"`
	Status            UserStatus `json:"status"`
	Title             *string    `json:"title"`
	Pronouns          *string    `json:"pronouns"`
	Timezone          *string    `json:"timezone"`
	Bio               *string    `json:"bio"`
}

type AuthOptions struct {
	RegistrationOpen bool     `json:"registration_open"`
	PasskeysEnabled  bool     `json:"passkeys_enabled"`
	BillingEnabled   bool     `json:"billing_enabled"`
	MailEnabled      bool     `json:"mail_enabled"`
	Providers        []string `json:"providers"`
	Version          string   `json:"version"`
}

// loginAnswer is the answer of `/auth/login`: a session, or the token of a second step when 2FA is on.
type loginAnswer struct {
	User           User    `json:"user"`
	SessionToken   *string `json:"session_token"`
	TwoFactorToken string  `json:"two_factor_token"`
}

type Workspace struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Role        string   `json:"role"`
	Permissions []string `json:"permissions"`
	Version     int64    `json:"version"`
}

type Member struct {
	ID          string  `json:"id"`
	UserID      string  `json:"user_id"`
	Email       string  `json:"email"`
	DisplayName string  `json:"display_name"`
	AvatarURL   *string `json:"avatar_url"`
	Role        string  `json:"role"`
}

type Project struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Key     string `json:"key"`
	Color   string `json:"color"`
	Private bool   `json:"private"`
}

// StatusCategories are the categories of a task status (server/internal/tasks), in the order the task list
// groups them. The last three close a task.
var StatusCategories = []string{"started", "unstarted", "backlog", "completed", "cancelled", "duplicate"}

type Status struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
	Color     string `json:"color"`
	Category  string `json:"category"`
	Position  int    `json:"position"`
}

type Task struct {
	ID           string   `json:"id"`
	WorkspaceID  string   `json:"workspace_id"`
	ProjectID    string   `json:"project_id"`
	StatusID     string   `json:"status_id"`
	Number       int      `json:"number"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	Priority     string   `json:"priority"`
	AssigneeIDs  []string `json:"assignee_ids"`
	LabelIDs     []string `json:"label_ids"`
	DueAt        *string  `json:"due_at"`
	Version      int64    `json:"version"`
	CreatedAt    string   `json:"created_at"`
	UpdatedAt    string   `json:"updated_at"`
	ParentTaskID *string  `json:"parent_task_id"`
	SubIssues    int      `json:"sub_issue_count"`
	SubClosed    int      `json:"sub_issue_closed_count"`
	Blocked      bool     `json:"blocked"`
}

// Priorities in the order the web lists them.
var Priorities = []string{"urgent", "high", "medium", "low", "none"}

type NewTask struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	ProjectID   string   `json:"project_id"`
	StatusID    string   `json:"status_id"`
	Priority    string   `json:"priority,omitempty"`
	AssigneeIDs []string `json:"assignee_ids,omitempty"`
}

// TaskChange is a PATCH of a task: nil fields stay as they are.
type TaskChange struct {
	ExpectedVersion int64     `json:"expected_version"`
	Title           *string   `json:"title,omitempty"`
	Description     *string   `json:"description,omitempty"`
	StatusID        *string   `json:"status_id,omitempty"`
	Priority        *string   `json:"priority,omitempty"`
	AssigneeIDs     *[]string `json:"assignee_ids,omitempty"`
}

type Comment struct {
	ID        string `json:"id"`
	TaskID    string `json:"task_id"`
	AuthorID  string `json:"author_id"`
	Body      string `json:"body"`
	CanDelete bool   `json:"can_delete"`
	Version   int64  `json:"version"`
	CreatedAt string `json:"created_at"`
}

type Teamspace struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Icon     *string `json:"icon"`
	Position int     `json:"position"`
}

type PageSummary struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Icon        *string `json:"icon"`
	Kind        string  `json:"kind"`
	ParentID    *string `json:"parent_id"`
	TeamspaceID *string `json:"teamspace_id"`
	Private     bool    `json:"private"`
	Position    int     `json:"position"`
	UpdatedAt   string  `json:"updated_at"`
	Version     int64   `json:"version"`
}

type Page struct {
	PageSummary
	Content  []json.RawMessage `json:"content"`
	LockedAt *string           `json:"locked_at"`
}

type NewPage struct {
	Title       string  `json:"title"`
	ParentID    *string `json:"parent_id,omitempty"`
	TeamspaceID *string `json:"teamspace_id,omitempty"`
	Private     *bool   `json:"private,omitempty"`
}

type Conversation struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"`
	Name          string   `json:"name"`
	Topic         string   `json:"topic"`
	CategoryID    *string  `json:"category_id"`
	Position      int      `json:"position"`
	MemberIDs     []string `json:"member_ids"`
	SelfDM        bool     `json:"self_dm"`
	Archived      bool     `json:"archived"`
	LastMessageAt *string  `json:"last_message_at"`
}

type ChatCategory struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Position int    `json:"position"`
}

type ConversationState struct {
	ConversationID    string  `json:"conversation_id"`
	LastReadMessageID *string `json:"last_read_message_id"`
	UnreadCount       int     `json:"unread_count"`
	MentionCount      int     `json:"mention_count"`
	Favorite          bool    `json:"favorite"`
}

type Message struct {
	ID             string  `json:"id"`
	ConversationID string  `json:"conversation_id"`
	ThreadRootID   *string `json:"thread_root_id"`
	Kind           string  `json:"kind"`
	AuthorID       string  `json:"author_id"`
	Body           string  `json:"body"`
	CreatedAt      string  `json:"created_at"`
	EditedAt       *string `json:"edited_at"`
	Deleted        bool    `json:"deleted"`
	ReplyCount     int     `json:"reply_count"`
	Nonce          *string `json:"nonce"`
}

type MessagePage struct {
	Items  []Message `json:"items"`
	Before *string   `json:"before"`
	After  *string   `json:"after"`
}

type Notification struct {
	ID                 string  `json:"id"`
	Kind               string  `json:"kind"`
	ActorUserID        string  `json:"actor_user_id"`
	CreatedAt          string  `json:"created_at"`
	ReadAt             *string `json:"read_at"`
	TaskID             *string `json:"task_id"`
	PageID             *string `json:"page_id"`
	ChatConversationID *string `json:"chat_conversation_id"`
	ChatMessageID      *string `json:"chat_message_id"`
	TaskStatusName     *string `json:"task_status_name"`
}

type Session struct {
	ID             string `json:"id"`
	CreatedAt      string `json:"created_at"`
	LastActivityAt string `json:"last_activity_at"`
	Current        bool   `json:"current"`
}

type ProfileChange struct {
	DisplayName *string `json:"display_name,omitempty"`
	Title       *string `json:"title,omitempty"`
	Pronouns    *string `json:"pronouns,omitempty"`
	Bio         *string `json:"bio,omitempty"`
}

// RelayDevice is the push relay's answer for an APNs token: the server sends through the relay with it.
type RelayDevice struct {
	Device    string `json:"device"`
	DeviceKey string `json:"device_key"`
}

type PushDevice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}
