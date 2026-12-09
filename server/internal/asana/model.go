// Package asana is the Asana import: asana/ (client, model, convert, scan, import) and its routes.
package asana

import "github.com/coollabsio/orbit/server/internal/platform/jsonx"

// Tolerant models of the Asana API objects the importer reads. Every field the importer does not need is
// ignored, and every optional one defaults, so a response with fields left out (compact objects, opt_fields the
// token cannot see) still decodes. Tasks are stored in asana_import_items.data_json in this shape (the JSON field names of Asana, nulls
// written out).

// Named is a compact object with a name (team, tag, section, project, enum option, user).
type Named struct {
	GID  string  `json:"gid"`
	Name *string `json:"name"`
}

// User is GET /users/me, and a task's assignee.
type User struct {
	GID   string  `json:"gid"`
	Name  *string `json:"name"`
	Email *string `json:"email"`
}

type Workspace struct {
	GID  string  `json:"gid"`
	Name *string `json:"name"`
}

type Project struct {
	GID      string  `json:"gid"`
	Name     *string `json:"name"`
	Archived bool    `json:"archived"`
	// Team: only organizations have teams.
	Team *Named `json:"team"`
}

type CustomField struct {
	Name *string `json:"name"`
	// DisplayValue is the value as Asana shows it, for every field type.
	DisplayValue *string `json:"display_value"`
	EnumValue    *Named  `json:"enum_value"`
}

// Membership is a task's place in one project.
type Membership struct {
	Project *Named `json:"project"`
	Section *Named `json:"section"`
}

// Task is a task as GET /projects/{gid}/tasks and GET /tasks/{gid}/subtasks list it with taskFields. Stored in
// asana_import_items.data_json until the task is filled.
type Task struct {
	GID          string        `json:"gid"`
	Name         *string       `json:"name"`
	Notes        *string       `json:"notes"`
	HTMLNotes    *string       `json:"html_notes"`
	Completed    bool          `json:"completed"`
	CompletedAt  *string       `json:"completed_at"`
	DueOn        *string       `json:"due_on"`
	DueAt        *string       `json:"due_at"`
	StartOn      *string       `json:"start_on"`
	StartAt      *string       `json:"start_at"`
	PermalinkURL *string       `json:"permalink_url"`
	Assignee     *User         `json:"assignee"`
	Tags         []Named       `json:"tags"`
	CustomFields []CustomField `json:"custom_fields"`
	Memberships  []Membership  `json:"memberships"`
	NumSubtasks  uint32        `json:"num_subtasks"`
	// Attachments are listed when the task is created (nil until then).
	Attachments *[]Attachment `json:"attachments,omitempty"`
}

// stored is the task as data_json stores it: empty lists as [].
func (t Task) stored() string {
	if t.Tags == nil {
		t.Tags = []Named{}
	}
	if t.CustomFields == nil {
		t.CustomFields = []CustomField{}
	}
	if t.Memberships == nil {
		t.Memberships = []Membership{}
	}
	if t.Attachments != nil && *t.Attachments == nil {
		t.Attachments = &[]Attachment{}
	}
	return marshal(t)
}

// taskFields is the opt_fields of task lists: everything Task reads.
const taskFields = "name,notes,html_notes,completed,completed_at,due_on,due_at," +
	"start_on,start_at,permalink_url,assignee.name,assignee.email,tags.name,custom_fields.name," +
	"custom_fields.display_value,custom_fields.enum_value.name,memberships.project.name," +
	"memberships.section.name,num_subtasks"

type Story struct {
	Kind            *string `json:"type"`
	ResourceSubtype *string `json:"resource_subtype"`
	Text            *string `json:"text"`
	HTMLText        *string `json:"html_text"`
	CreatedAt       *string `json:"created_at"`
	CreatedBy       *Named  `json:"created_by"`
}

// IsComment: a comment someone wrote (not a system story such as "assigned to …").
func (s Story) IsComment() bool {
	return (s.ResourceSubtype != nil && *s.ResourceSubtype == "comment_added") || (s.Kind != nil && *s.Kind == "comment")
}

const storyFields = "type,resource_subtype,text,html_text,created_at,created_by.name"

// TimeEntry is an entry of GET /tasks/{gid}/time_tracking_entries.
type TimeEntry struct {
	GID             string `json:"gid"`
	DurationMinutes *int64 `json:"duration_minutes"`
	// EnteredOn is the day the time is logged on, YYYY-MM-DD.
	EnteredOn *string `json:"entered_on"`
	// Assignee is the person the time is attributed to (newer entries); CreatedBy otherwise.
	Assignee    *User   `json:"assignee"`
	CreatedBy   *User   `json:"created_by"`
	CreatedAt   *string `json:"created_at"`
	Description *string `json:"description"`
	// BillableStatus is billable, nonBillable or notApplicable.
	BillableStatus *string `json:"billable_status"`
}

const timeEntryFields = "duration_minutes,entered_on,created_at,assignee.name," +
	"assignee.email,created_by.name,created_by.email,description,billable_status"

type Attachment struct {
	GID  string  `json:"gid"`
	Name *string `json:"name"`
	// ResourceSubtype is asana for files uploaded to Asana; dropbox, gdrive, onedrive, box, vimeo or external for
	// links.
	ResourceSubtype *string `json:"resource_subtype"`
	Size            *uint64 `json:"size"`
	ViewURL         *string `json:"view_url"`
	PermanentURL    *string `json:"permanent_url"`
	// DownloadURL is signed and short-lived: only read from GET /attachments/{gid} right before the download, never
	// stored (it is not serialized).
	DownloadURL *string `json:"download_url"`
}

// MarshalJSON leaves out DownloadURL.
func (a Attachment) MarshalJSON() ([]byte, error) {
	type stored struct {
		GID             string  `json:"gid"`
		Name            *string `json:"name"`
		ResourceSubtype *string `json:"resource_subtype"`
		Size            *uint64 `json:"size"`
		ViewURL         *string `json:"view_url"`
		PermanentURL    *string `json:"permanent_url"`
	}
	return jsonx.Marshal(stored{GID: a.GID, Name: a.Name, ResourceSubtype: a.ResourceSubtype, Size: a.Size,
		ViewURL: a.ViewURL, PermanentURL: a.PermanentURL})
}

func (a Attachment) IsHosted() bool { return a.ResourceSubtype != nil && *a.ResourceSubtype == "asana" }

const attachmentFields = "name,resource_subtype,size,view_url,permanent_url"
