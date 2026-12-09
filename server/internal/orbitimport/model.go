package orbitimport

// The JSON records of a workspace export archive (workspaceexport writes them; the layout is
// in its README). Unknown fields are ignored and missing ones default, so a newer or older minor variant of the
// format still reads. The lists that the model reads with `lenient` leave out a malformed entry (a missing required
// field, a null or a wrong type) instead of failing the whole record.

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// Format and Version are the archive format this server imports.
const (
	Format  = "orbit-workspace-export"
	Version = 1
)

type Manifest struct {
	Format        string                     `json:"format"`
	Version       uint64                     `json:"version"`
	Mode          workspaceexport.ExportMode `json:"mode"`
	WorkspaceID   string                     `json:"workspace_id"`
	WorkspaceName string                     `json:"workspace_name"`
	ExportedBy    ExportedBy                 `json:"exported_by"`
}

type ExportedBy struct {
	Email *string `json:"email"`
}

// Person is {"id", "name"} of a member, as every record names people.
type Person struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

// Display is the trimmed name, or "Unknown member".
func (p Person) Display() string {
	if p.Name != nil {
		if name := taskimport.TrimSpace(*p.Name); name != "" {
			return name
		}
	}
	return "Unknown member"
}

type Workspace struct {
	Members    []Member    `json:"members"`
	Teamspaces []Teamspace `json:"teamspaces"`
	Projects   []Project   `json:"projects"`
	// TaskFields is the task field gallery; archives written before task fields have none.
	TaskFields  lenientList[TaskField] `json:"task_fields"`
	CustomPages []CustomPage           `json:"custom_pages"`
}

// lenientList is a list whose malformed entries (or a value that is not a list) are left out
// instead of failing the whole record.
type lenientList[T any] []T

func (l *lenientList[T]) UnmarshalJSON(data []byte) error {
	*l = nil
	var items []json.RawMessage
	if json.Unmarshal(data, &items) != nil {
		return nil
	}
	for _, raw := range items {
		var item T
		if checked, ok := any(&item).(strictItem); ok {
			if !checked.decodeStrict(raw) {
				continue
			}
		} else if json.Unmarshal(raw, &item) != nil {
			continue
		}
		*l = append(*l, item)
	}
	return nil
}

// strictItem decodes one entry of a lenient list strictly, false when it is malformed.
type strictItem interface {
	decodeStrict(raw json.RawMessage) bool
}

// fieldsOf is raw as an object, false when it is not one.
func fieldsOf(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	return fields, true
}

// stringField is a String field: absent is fallback (required: refused), null or another type is refused.
func stringField(fields map[string]json.RawMessage, name string, required bool) (string, bool) {
	raw, ok := fields[name]
	if !ok {
		return "", !required
	}
	var value string
	if isNull(raw) || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

type TaskField struct {
	ID      string
	Name    string
	Kind    string
	Options lenientList[TaskFieldOption]
}

func (f *TaskField) decodeStrict(raw json.RawMessage) bool {
	fields, ok := fieldsOf(raw)
	if !ok {
		return false
	}
	var idOK, nameOK, kindOK bool
	f.ID, idOK = stringField(fields, "id", true)
	f.Name, nameOK = stringField(fields, "name", true)
	f.Kind, kindOK = stringField(fields, "kind", true)
	if options, present := fields["options"]; present {
		_ = f.Options.UnmarshalJSON(options)
	}
	return idOK && nameOK && kindOK
}

type TaskFieldOption struct {
	ID    string
	Name  string
	Color string
}

func (o *TaskFieldOption) decodeStrict(raw json.RawMessage) bool {
	fields, ok := fieldsOf(raw)
	if !ok {
		return false
	}
	var idOK, nameOK, colorOK bool
	o.ID, idOK = stringField(fields, "id", true)
	o.Name, nameOK = stringField(fields, "name", true)
	o.Color, colorOK = stringField(fields, "color", false)
	return idOK && nameOK && colorOK
}

// FieldValue is one of a task's field_values.
type FieldValue struct {
	FieldID string
	// Value is the JSON value as encoding/json decodes it into any, numbers as json.Number.
	Value any
}

func (v *FieldValue) decodeStrict(raw json.RawMessage) bool {
	fields, ok := fieldsOf(raw)
	if !ok {
		return false
	}
	var idOK bool
	v.FieldID, idOK = stringField(fields, "field_id", true)
	value, present := fields["value"]
	if !idOK || !present {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	return decoder.Decode(&v.Value) == nil
}

// CustomPage is a custom page of the sidebar. The fields are checked again before it is created.
type CustomPage struct {
	Slug       string  `json:"slug"`
	Name       string  `json:"name"`
	Icon       *string `json:"icon"`
	URL        string  `json:"url"`
	AdminsOnly bool    `json:"admins_only"`
}

type Member struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type Teamspace struct {
	ID   string  `json:"id"`
	Name string  `json:"name"`
	Icon *string `json:"icon"`
}

type Project struct {
	ID       string          `json:"id"`
	Key      string          `json:"key"`
	Name     string          `json:"name"`
	Color    string          `json:"color"`
	Deleted  bool            `json:"deleted"`
	Statuses []ProjectStatus `json:"statuses"`
	Labels   []Label         `json:"labels"`
	// Milestones and Cycles: archives written before milestones and cycles have neither.
	Milestones []Milestone `json:"milestones"`
	Cycles     []Cycle     `json:"cycles"`
	// Fields are the ids of the gallery fields the project shows, in its order.
	Fields lenientList[string] `json:"fields"`
}

type ProjectStatus struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Color       string `json:"color"`
	Category    string `json:"category"`
}

type Label struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

type Milestone struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	TargetAt    *string `json:"target_at"`
}

type Cycle struct {
	ID       string  `json:"id"`
	Number   int64   `json:"number"`
	Name     *string `json:"name"`
	StartsAt string  `json:"starts_at"`
	EndsAt   string  `json:"ends_at"`
}

// Task is tasks/<KEY>-<n>.json.
type Task struct {
	ID           string                  `json:"id"`
	Key          string                  `json:"key"`
	ProjectID    string                  `json:"project_id"`
	Status       TaskStatus              `json:"status"`
	Title        string                  `json:"title"`
	Description  string                  `json:"description"`
	Priority     string                  `json:"priority"`
	ParentTaskID *string                 `json:"parent_task_id"`
	Creator      *Person                 `json:"creator"`
	SourceURL    *string                 `json:"source_url"`
	DueStartAt   *string                 `json:"due_start_at"`
	DueAt        *string                 `json:"due_at"`
	CompletedAt  *string                 `json:"completed_at"`
	Milestone    *Named                  `json:"milestone"`
	Cycle        *Named                  `json:"cycle"`
	Estimate     *int64                  `json:"estimate"`
	CreatedAt    string                  `json:"created_at"`
	Deleted      bool                    `json:"deleted"`
	Assignees    []Person                `json:"assignees"`
	Labels       []Named                 `json:"labels"`
	Relations    []Relation              `json:"relations"`
	Attachments  []File                  `json:"attachments"`
	Comments     []Comment               `json:"comments"`
	TimeEntries  []TimeEntry             `json:"time_entries"`
	FieldValues  lenientList[FieldValue] `json:"field_values"`
}

// TimeEntry is time logged on a task.
type TimeEntry struct {
	ID        string  `json:"id"`
	User      *Person `json:"user"`
	Minutes   int64   `json:"minutes"`
	WorkedOn  string  `json:"worked_on"`
	Note      string  `json:"note"`
	Billable  bool    `json:"billable"`
	CreatedBy *Person `json:"created_by"`
	// CommentID is the source comment it was logged with (/spend).
	CommentID *string `json:"comment_id"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

type TaskStatus struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

type Named struct {
	ID string `json:"id"`
}

type Relation struct {
	Kind          string `json:"type"`
	TaskID        string `json:"task_id"`
	RelatedTaskID string `json:"related_task_id"`
}

// File is a task, comment, page or chat file. Path is the archive entry, nil when the file was missing from the
// source's storage.
type File struct {
	ID   string  `json:"id"`
	Name string  `json:"name"`
	Path *string `json:"path"`
}

type Comment struct {
	ID                   string  `json:"id"`
	ParentID             *string `json:"parent_id"`
	Author               *Person `json:"author"`
	AuthorServiceAccount *Person `json:"author_service_account"`
	Body                 string  `json:"body"`
	CreatedAt            string  `json:"created_at"`
	Attachments          []File  `json:"attachments"`
}

// Page is pages/.../<Page>.blocknote.json.
type Page struct {
	ID          string  `json:"id"`
	ParentID    *string `json:"parent_id"`
	TeamspaceID *string `json:"teamspace_id"`
	Title       string  `json:"title"`
	Icon        *string `json:"icon"`
	CoverURL    *string `json:"cover_url"`
	Position    int64   `json:"position"`
	CreatedAt   string  `json:"created_at"`
	// Content is the BlockNote blocks, decoded with numbers as json.Number so they encode back unchanged.
	Content []any  `json:"content"`
	Files   []File `json:"files"`
}

// PageComments is one entry of pages/comments.json.
type PageComments struct {
	PageID  string   `json:"page_id"`
	Threads []Thread `json:"threads"`
}

type Thread struct {
	ID         string        `json:"id"`
	Quote      *string       `json:"quote"`
	CreatedAt  string        `json:"created_at"`
	ResolvedAt *string       `json:"resolved_at"`
	Comments   []PageComment `json:"comments"`
}

type PageComment struct {
	ID        string  `json:"id"`
	Author    *Person `json:"author"`
	Body      string  `json:"body"`
	CreatedAt string  `json:"created_at"`
	Deleted   bool    `json:"deleted"`
}

// Conversation is chat/<conversation>.json.
type Conversation struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	Name     string    `json:"name"`
	Topic    *string   `json:"topic"`
	Members  []Person  `json:"members"`
	Messages []Message `json:"messages"`
}

type Message struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	Author      *Person    `json:"author"`
	BotName     *string    `json:"bot_name"`
	Body        string     `json:"body"`
	CreatedAt   string     `json:"created_at"`
	EditedAt    *string    `json:"edited_at"`
	Deleted     bool       `json:"deleted"`
	Pinned      bool       `json:"pinned"`
	ReplyToID   *string    `json:"reply_to_id"`
	ForwardOfID *string    `json:"forward_of_id"`
	Reactions   []Reaction `json:"reactions"`
	Files       []File     `json:"files"`
	Replies     []Message  `json:"replies"`
}

type Reaction struct {
	Emoji string   `json:"emoji"`
	Users []Person `json:"users"`
}

// decodeRecord parses an archive record. Numbers decode as json.Number, so a page's content encodes back with
// the same number text (1.0 stays apart from 1).
func decodeRecord(data []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if decoder.More() {
		return errTrailing
	}
	return nil
}

type trailingError struct{}

func (trailingError) Error() string { return "trailing characters" }

var errTrailing error = trailingError{}

// emailOf is the member's email, nil when it is empty (Some(email).filter(|email| !email.trim().is_empty())).
func emailOf(email string) *string {
	if strings.TrimFunc(email, taskimport.IsWhitespace) == "" {
		return nil
	}
	return &email
}

// DriveIndex is drive/drives.json.
type DriveIndex struct {
	Drives []Drive `json:"drives"`
}

type Drive struct {
	ID string `json:"id"`
	// Kind is personal or shared.
	Kind string `json:"kind"`
	// Name is null for a My Drive.
	Name      *string `json:"name"`
	ProjectID *string `json:"project_id"`
	// Owner is the member a My Drive belongs to.
	Owner   *Person       `json:"owner"`
	Members []DriveMember `json:"members"`
}

type DriveMember struct {
	User *Person `json:"user"`
	Role string  `json:"role"`
}

// DriveItem is one entry of drive/<drive-id>/items-<n>.json, parents before children.
type DriveItem struct {
	ID       string  `json:"id"`
	ParentID *string `json:"parent_id"`
	// Kind is folder or file.
	Kind      string  `json:"kind"`
	Name      string  `json:"name"`
	MediaType *string `json:"media_type"`
	CreatedBy *Person `json:"created_by"`
	UpdatedBy *Person `json:"updated_by"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
	// Path is the archive entry that holds the file; nil when it could not be read from storage.
	Path   *string      `json:"path"`
	Shares []DriveShare `json:"shares"`
}

type DriveShare struct {
	User     *Person `json:"user"`
	Role     string  `json:"role"`
	SharedBy *Person `json:"shared_by"`
}
