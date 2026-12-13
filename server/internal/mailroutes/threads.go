package mailroutes

// Threads: the thread list, a thread, changes to one or many threads, the unread counts,
// search, and what the mail app needs at start (me).

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func init() {
	addRoutes(
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/threads", handler: (*handlers).listMailThreads},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/threads/bulk",
			handler: (*handlers).updateMailThreads},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/threads/{thread_id}",
			handler: (*handlers).getMailThread},
		route{pattern: "PATCH /api/v1/workspaces/{workspace_id}/mail/threads/{thread_id}",
			handler: (*handlers).updateMailThread},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/counts", handler: (*handlers).getMailCounts},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/search", handler: (*handlers).searchMail},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/me", handler: (*handlers).getMailMe},
	)
}

// folderQuery is a MailFolder in a query string: an unknown name is a 400, as for the other folder values.
type folderQuery struct{ value mailstore.MailFolder }

func (f *folderQuery) UnmarshalText(text []byte) error {
	return f.value.UnmarshalJSON([]byte(`"` + string(text) + `"`))
}

// limitQuery converts a usize limit: a value over every page size stays over it.
func limitQuery(limit *uint64) *int {
	if limit == nil {
		return nil
	}
	value := mailstore.ThreadPageMax + 1
	if *limit <= uint64(mailstore.ThreadPageMax) {
		value = int(*limit)
	}
	return &value
}

// mailThreadQuery is MailThreadQuery.
type mailThreadQuery struct {
	// One mailbox the caller reads; without it, every mailbox the caller reads.
	MailboxID *string `json:"mailbox_id"`
	// Without a folder: the inbox, or with label_id or starred every folder but spam and trash.
	Folder  *folderQuery `json:"folder"`
	LabelID *string      `json:"label_id"`
	// Only the caller's starred threads.
	Starred bool `json:"starred" default:""`
	// Only the threads the caller has not read.
	Unread bool `json:"unread" default:""`
	// Sent: threads with mail sent from the mailbox, newest sent first, in every folder but trash.
	Sent bool `json:"sent" default:""`
	// The cursor of the page before.
	Cursor *string `json:"cursor"`
	// 1–100; default 50.
	Limit *uint64 `json:"limit"`
}

// mailSearchQuery is MailSearchQuery.
type mailSearchQuery struct {
	Q      string  `json:"q" default:""`
	Cursor *string `json:"cursor"`
	Limit  *uint64 `json:"limit"`
	// Most relevant first (one page, no cursor) instead of newest first.
	Relevant bool `json:"relevant" default:""`
}

// updateMailThreadBody is UpdateMailThreadBody: a change to a thread; absent fields keep their value.
type updateMailThreadBody struct {
	Folder       *mailstore.MailFolder `json:"folder"`
	Restore      bool                  `json:"restore" default:""`
	Read         *bool                 `json:"read"`
	Starred      *bool                 `json:"starred"`
	AddLabels    []string              `json:"add_labels" default:""`
	RemoveLabels []string              `json:"remove_labels" default:""`
}

// updateMailThreadsBody is UpdateMailThreadsBody: the same change for many threads.
type updateMailThreadsBody struct {
	// 1–100 thread ids. Threads the caller does not read are left alone.
	IDs          []string              `json:"ids"`
	Folder       *mailstore.MailFolder `json:"folder"`
	Restore      bool                  `json:"restore" default:""`
	Read         *bool                 `json:"read"`
	Starred      *bool                 `json:"starred"`
	AddLabels    []string              `json:"add_labels" default:""`
	RemoveLabels []string              `json:"remove_labels" default:""`
}

// mailThreadList is MailThreadList.
type mailThreadList struct {
	// The changed threads, newest first.
	Items []mailstore.MailThreadSummary `json:"items"`
}

// mailMeMailbox is MailMeMailbox: a mailbox the caller reads.
type mailMeMailbox struct {
	ID   id.ID                 `json:"id"`
	Name string                `json:"name"`
	Kind mailstore.MailboxKind `json:"kind"`
	// A suspended mailbox refuses new mail; its threads stay readable.
	Status         mailstore.MailboxStatus `json:"status"`
	PrimaryAddress *string                 `json:"primary_address"`
	// Unread threads in the inbox.
	Unread int64 `json:"unread"`
}

// mailMe is MailMe: what the mail app needs at start.
type mailMe struct {
	// The mailboxes the caller is a member of, by name.
	Mailboxes []mailMeMailbox `json:"mailboxes"`
	Labels    []mailLabel     `json:"labels"`
	// The caller manages mail (domains, mailboxes, labels).
	CanManage bool `json:"can_manage"`
}

// ids is the ids of a body field; one that does not parse is a 422 on field.
func ids(values []string, field string) ([]id.ID, error) {
	out := make([]id.ID, 0, len(values))
	for _, value := range values {
		parsed, err := bodyID(value, field)
		if err != nil {
			return nil, err
		}
		out = append(out, parsed)
	}
	return out, nil
}

func optionalID(value *string, field string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := bodyID(*value, field)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// threadChange is the ThreadChange of a body.
func threadChange(folder *mailstore.MailFolder, restore bool, read, starred *bool, add, remove []string) (*mailstore.ThreadChange, error) {
	addLabels, err := ids(add, "add_labels")
	if err != nil {
		return nil, err
	}
	removeLabels, err := ids(remove, "remove_labels")
	if err != nil {
		return nil, err
	}
	return &mailstore.ThreadChange{Folder: folder, Restore: restore, Read: read, Starred: starred,
		AddLabels: addLabels, RemoveLabels: removeLabels}, nil
}

// listMailThreads is the threads of one mailbox or all the caller reads, newest first.
func (h *handlers) listMailThreads(c *httpx.Ctx) error {
	var query mailThreadQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	mailboxID, err := optionalID(query.MailboxID, "mailbox_id")
	if err != nil {
		return err
	}
	labelID, err := optionalID(query.LabelID, "label_id")
	if err != nil {
		return err
	}
	input := mailstore.ThreadListInput{MailboxID: mailboxID, LabelID: labelID, Starred: query.Starred,
		Unread: query.Unread, Sent: query.Sent, Cursor: query.Cursor, Limit: limitQuery(query.Limit)}
	if query.Folder != nil {
		input.Folder = &query.Folder.value
	}
	page, err := h.Mail.ListThreads(c.Context(), call.WorkspaceID, call.ActorID, input)
	if err != nil {
		return problem(err)
	}
	return c.OK(page)
}

// getMailThread is a thread with its messages, oldest first.
func (h *handlers) getMailThread(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	threadID, err := pathID(c, "thread_id")
	if err != nil {
		return err
	}
	detail, err := h.Mail.GetThread(c.Context(), call.WorkspaceID, call.ActorID, threadID)
	if err != nil {
		return problem(err)
	}
	return c.OK(detail)
}

// updateMailThread moves a thread, marks it read or unread, stars it, or changes its labels.
func (h *handlers) updateMailThread(c *httpx.Ctx) error {
	var body updateMailThreadBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	threadID, err := pathID(c, "thread_id")
	if err != nil {
		return err
	}
	change, err := threadChange(body.Folder, body.Restore, body.Read, body.Starred, body.AddLabels, body.RemoveLabels)
	if err != nil {
		return err
	}
	summary, err := h.Mail.UpdateThread(c.Context(), call.WorkspaceID, call.ActorID, threadID, change)
	if err != nil {
		return problem(err)
	}
	return c.OK(summary)
}

// updateMailThreads is the same change for up to 100 threads (selection with x).
func (h *handlers) updateMailThreads(c *httpx.Ctx) error {
	var body updateMailThreadsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	threadIDs, err := ids(body.IDs, "ids")
	if err != nil {
		return err
	}
	change, err := threadChange(body.Folder, body.Restore, body.Read, body.Starred, body.AddLabels, body.RemoveLabels)
	if err != nil {
		return err
	}
	items, err := h.Mail.UpdateThreads(c.Context(), call.WorkspaceID, call.ActorID, threadIDs, change)
	if err != nil {
		return problem(err)
	}
	return c.OK(mailThreadList{Items: items})
}

// getMailCounts is the unread threads in each folder of each mailbox the caller reads.
func (h *handlers) getMailCounts(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	counts, err := h.Mail.Counts(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	return c.OK(counts)
}

// searchMail is the threads of the mailboxes the caller reads that match q, newest first. Empty when q has
// nothing to look for.
func (h *handlers) searchMail(c *httpx.Ctx) error {
	var query mailSearchQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	var page mailstore.MailThreadPage
	if query.Relevant {
		page, err = h.Mail.SearchThreadsRelevant(c.Context(), call.WorkspaceID, call.ActorID,
			mailstore.ParseQuery(query.Q), limitQuery(query.Limit))
	} else {
		page, err = h.Mail.SearchThreads(c.Context(), call.WorkspaceID, call.ActorID, mailstore.ParseQuery(query.Q),
			query.Cursor, limitQuery(query.Limit))
	}
	if err != nil {
		return problem(err)
	}
	return c.OK(page)
}

// getMailMe is the caller's mailboxes with their unread counts, the labels, and whether the caller manages mail.
func (h *handlers) getMailMe(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	overview, err := h.Mail.Overview(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	me := mailMe{Mailboxes: []mailMeMailbox{}, Labels: []mailLabel{}, CanManage: overview.CanManage}
	for _, entry := range overview.Mailboxes {
		mailbox := entry.Mailbox
		view := mailMeMailbox{ID: mailbox.ID, Name: mailbox.Name, Kind: mailbox.Kind, Status: mailbox.Status,
			Unread: entry.Unread}
		for index := range mailbox.Addresses {
			if mailbox.Addresses[index].Kind == mailstore.AddressKindPrimary {
				address := mailbox.Addresses[index].Address()
				view.PrimaryAddress = &address
				break
			}
		}
		me.Mailboxes = append(me.Mailboxes, view)
	}
	for index := range overview.Labels {
		me.Labels = append(me.Labels, labelView(&overview.Labels[index]))
	}
	return c.OK(me)
}
