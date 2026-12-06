package publicapi

// mail.go: mail (`mail:read`, `mail:write`), the token's creator's mailboxes, threads,
// drafts, sending, labels, contacts, signatures, snippets, settings and vacation replies, with the web app's
// access rules. Not for service-account tokens (404). Mail administration stays in the web app.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		m := ws + "/mail"
		h.handle(r, "GET "+m+"/mailboxes", h.mailboxes)
		h.handle(r, "GET "+m+"/mailboxes/{mailbox_id}/vacation", h.vacation)
		h.handle(r, "PUT "+m+"/mailboxes/{mailbox_id}/vacation", h.putVacation)
		h.handle(r, "GET "+m+"/threads", h.mailThreads)
		h.handle(r, "POST "+m+"/threads/bulk", h.updateMailThreads)
		h.handle(r, "GET "+m+"/threads/{thread_id}", h.mailThread)
		h.handle(r, "PATCH "+m+"/threads/{thread_id}", h.updateMailThread)
		h.handle(r, "GET "+m+"/search", h.searchMail)
		h.handle(r, "GET "+m+"/counts", h.mailCounts)
		h.handle(r, "GET "+m+"/attachments/{attachment_id}", h.mailAttachment)
		h.handle(r, "GET "+m+"/drafts", h.mailDrafts)
		h.handle(r, "POST "+m+"/drafts", h.createMailDraft)
		h.handle(r, "GET "+m+"/drafts/{draft_id}", h.mailDraft)
		h.handle(r, "PATCH "+m+"/drafts/{draft_id}", h.updateMailDraft)
		h.handle(r, "DELETE "+m+"/drafts/{draft_id}", h.deleteMailDraft)
		h.handle(r, "POST "+m+"/drafts/{draft_id}/check", h.checkMailDraft)
		h.handle(r, "POST "+m+"/drafts/{draft_id}/send", h.sendMailDraft)
		h.handle(r, "POST "+m+"/drafts/{draft_id}/files", h.uploadMailDraftFile)
		h.handle(r, "PATCH "+m+"/drafts/{draft_id}/files/{file_id}", h.updateMailDraftFile)
		h.handle(r, "DELETE "+m+"/drafts/{draft_id}/files/{file_id}", h.deleteMailDraftFile)
		h.handle(r, "GET "+m+"/outbound", h.mailOutbound)
		h.handle(r, "POST "+m+"/outbound/{outbound_id}/cancel", h.cancelMailOutbound)
		h.handle(r, "GET "+m+"/labels", h.mailLabels)
		h.handle(r, "POST "+m+"/labels", h.createMailLabel)
		h.handle(r, "PATCH "+m+"/labels/{label_id}", h.updateMailLabel)
		h.handle(r, "DELETE "+m+"/labels/{label_id}", h.deleteMailLabel)
		h.handle(r, "GET "+m+"/contacts", h.mailContacts)
		h.handle(r, "GET "+m+"/from-addresses", h.mailFromAddresses)
		h.handle(r, "GET "+m+"/signatures/{address_id}", h.mailSignature)
		h.handle(r, "PUT "+m+"/signatures/{address_id}", h.putMailSignature)
		h.handle(r, "DELETE "+m+"/signatures/{address_id}", h.deleteMailSignature)
		h.handle(r, "GET "+m+"/snippets", h.mailSnippets)
		h.handle(r, "POST "+m+"/snippets", h.createMailSnippet)
		h.handle(r, "PATCH "+m+"/snippets/{snippet_id}", h.updateMailSnippet)
		h.handle(r, "DELETE "+m+"/snippets/{snippet_id}", h.deleteMailSnippet)
		h.handle(r, "GET "+m+"/settings", h.mailSettings)
		h.handle(r, "PUT "+m+"/settings", h.putMailSettings)
	})
}

// folderParam is a MailFolder in a query string; another value does not parse (a 400).
type folderParam struct{ value mailstore.MailFolder }

func (f *folderParam) UnmarshalText(text []byte) error {
	quoted, err := json.Marshal(string(text))
	if err != nil {
		return err
	}
	return json.Unmarshal(quoted, &f.value)
}

type mailThreadsQuery struct {
	MailboxID *id.ID       `json:"mailbox_id"`
	Folder    *folderParam `json:"folder"`
	LabelID   *id.ID       `json:"label_id"`
	Starred   bool         `json:"starred" default:""`
	Unread    bool         `json:"unread" default:""`
	Sent      bool         `json:"sent" default:""`
	Cursor    *string      `json:"cursor"`
	Limit     *uint64      `json:"limit"`
}

type mailSearchQuery struct {
	Q      string  `json:"q" default:""`
	Cursor *string `json:"cursor"`
	Limit  *uint64 `json:"limit"`
}

// usizeLimit is a usize limit as the store takes it.
func usizeLimit(limit *uint64) *int {
	if limit == nil {
		return nil
	}
	value := int(min(*limit, math.MaxInt))
	return &value
}

type updateMailThreadBody struct {
	Folder       *mailstore.MailFolder `json:"folder"`
	Restore      bool                  `json:"restore" default:""`
	Read         *bool                 `json:"read"`
	Starred      *bool                 `json:"starred"`
	AddLabels    []string              `json:"add_labels" default:""`
	RemoveLabels []string              `json:"remove_labels" default:""`
}

type updateMailThreadsBody struct {
	IDs          []string              `json:"ids"`
	Folder       *mailstore.MailFolder `json:"folder"`
	Restore      bool                  `json:"restore" default:""`
	Read         *bool                 `json:"read"`
	Starred      *bool                 `json:"starred"`
	AddLabels    []string              `json:"add_labels" default:""`
	RemoveLabels []string              `json:"remove_labels" default:""`
}

// mailIDs is ids: every value an id, else invalid.
func mailIDs(raw []string, invalid string) ([]id.ID, error) {
	parsed := make([]id.ID, 0, len(raw))
	for _, value := range raw {
		one, err := id.Parse(value)
		if err != nil {
			return nil, &tokenapi.InvalidError{Message: invalid}
		}
		parsed = append(parsed, one)
	}
	return parsed, nil
}

func (b updateMailThreadBody) change() (*mailstore.ThreadChange, error) {
	add, err := mailIDs(b.AddLabels, "add_labels must be label ids")
	if err != nil {
		return nil, err
	}
	remove, err := mailIDs(b.RemoveLabels, "remove_labels must be label ids")
	if err != nil {
		return nil, err
	}
	return &mailstore.ThreadChange{Folder: b.Folder, Restore: b.Restore, Read: b.Read, Starred: b.Starred,
		AddLabels: add, RemoveLabels: remove}, nil
}

type mailDraftsQuery struct {
	MailboxID *id.ID `json:"mailbox_id"`
}

type createMailDraftBody struct {
	Mode            mailstore.DraftMode `json:"mode"`
	ThreadID        *id.ID              `json:"thread_id"`
	ParentMessageID *id.ID              `json:"parent_message_id"`
	FromAddressID   *id.ID              `json:"from_address_id"`
	To              *[]string           `json:"to"`
	Cc              *[]string           `json:"cc"`
	Bcc             *[]string           `json:"bcc"`
	Subject         *string             `json:"subject"`
	BodyHTML        *string             `json:"body_html"`
}

type updateMailDraftBody struct {
	Version       int64                `json:"version"`
	FromAddressID *id.ID               `json:"from_address_id"`
	Mode          *mailstore.DraftMode `json:"mode"`
	To            *[]string            `json:"to"`
	Cc            *[]string            `json:"cc"`
	Bcc           *[]string            `json:"bcc"`
	Subject       *string              `json:"subject"`
	BodyHTML      *string              `json:"body_html"`
}

type sendMailDraftBody struct {
	ScheduledAt *string `json:"scheduled_at"`
}

type mailUploadQuery struct {
	Inline bool `json:"inline" default:""`
}

type updateMailDraftFileBody struct {
	AsLink bool `json:"as_link"`
}

type mailOutboundQuery struct {
	View      string `json:"view"`
	MailboxID *id.ID `json:"mailbox_id"`
}

type createMailLabelBody struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

type updateMailLabelBody struct {
	Name  *string `json:"name"`
	Color *string `json:"color"`
}

type mailContactsQuery struct {
	Q string `json:"q" default:""`
}

type mailFromAddressesQuery struct {
	ThreadID *id.ID `json:"thread_id"`
}

type putMailSignatureBody struct {
	BodyHTML string `json:"body_html"`
}

type createMailSnippetBody struct {
	Name     string `json:"name"`
	BodyHTML string `json:"body_html" default:""`
}

type updateMailSnippetBody struct {
	Name     *string `json:"name"`
	BodyHTML *string `json:"body_html"`
}

type putMailSettingsBody struct {
	UndoSendSeconds int64 `json:"undo_send_seconds"`
}

type putMailVacationBody struct {
	Enabled      bool    `json:"enabled"`
	StartsAt     *string `json:"starts_at"`
	EndsAt       *string `json:"ends_at"`
	Subject      string  `json:"subject" default:""`
	BodyHTML     string  `json:"body_html" default:""`
	ContactsOnly bool    `json:"contacts_only" default:""`
}

func same[T any](item T) T { return item }

func (h *routes) mailboxes(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	items, err := api.Mailboxes(c.Context())
	if err != nil {
		return err
	}
	return c.OK(list(items, nil, same[tokenapi.MailboxView]))
}

func (h *routes) mailThreads(c *httpx.Ctx, p *apitokens.Principal) error {
	var q mailThreadsQuery
	if err := h.query(c, p, apitokens.MailRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	input := mailstore.ThreadListInput{MailboxID: q.MailboxID, LabelID: q.LabelID, Starred: q.Starred,
		Unread: q.Unread, Sent: q.Sent, Cursor: q.Cursor, Limit: usizeLimit(q.Limit)}
	if q.Folder != nil {
		input.Folder = &q.Folder.value
	}
	page, err := api.MailThreads(c.Context(), input)
	if err != nil {
		return err
	}
	return c.OK(list(page.Items, page.Cursor, same[mailstore.MailThreadSummary]))
}

func (h *routes) mailThread(c *httpx.Ctx, p *apitokens.Principal) error {
	thread, err := pathID(c, "thread_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	detail, err := api.MailThread(c.Context(), thread)
	if err != nil {
		return err
	}
	return c.OK(detail)
}

func (h *routes) updateMailThread(c *httpx.Ctx, p *apitokens.Principal) error {
	thread, err := pathID(c, "thread_id")
	if err != nil {
		return err
	}
	var body updateMailThreadBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	change, err := body.change()
	if err != nil {
		return err
	}
	summary, err := api.UpdateMailThread(c.Context(), thread, change)
	if err != nil {
		return err
	}
	return c.OK(summary)
}

func (h *routes) updateMailThreads(c *httpx.Ctx, p *apitokens.Principal) error {
	var body updateMailThreadsBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	threads, err := mailIDs(body.IDs, "ids must be thread ids")
	if err != nil {
		return err
	}
	change, err := updateMailThreadBody{Folder: body.Folder, Restore: body.Restore, Read: body.Read,
		Starred: body.Starred, AddLabels: body.AddLabels, RemoveLabels: body.RemoveLabels}.change()
	if err != nil {
		return err
	}
	items, err := api.UpdateMailThreads(c.Context(), threads, change)
	if err != nil {
		return err
	}
	return c.OK(list(items, nil, same[mailstore.MailThreadSummary]))
}

func (h *routes) searchMail(c *httpx.Ctx, p *apitokens.Principal) error {
	var q mailSearchQuery
	if err := h.query(c, p, apitokens.MailRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := api.SearchMail(c.Context(), q.Q, q.Cursor, usizeLimit(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(list(page.Items, page.Cursor, same[mailstore.MailThreadSummary]))
}

func (h *routes) mailCounts(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	counts, err := api.MailCounts(c.Context())
	if err != nil {
		return err
	}
	return c.OK(counts)
}

// mailAttachment downloads a received attachment: an allowed image type by its bytes, else
// application/octet-stream, always as an attachment.
func (h *routes) mailAttachment(c *httpx.Ctx, p *apitokens.Principal) error {
	attachment, err := pathID(c, "attachment_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	file, err := api.MailAttachment(c.Context(), attachment)
	if err != nil {
		return err
	}
	contentType := file.ImageType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	header := c.W.Header()
	header.Set("Content-Type", contentType)
	header.Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"; filename*=%s",
		export.ASCIIFileName(file.Filename), export.RFC5987(file.Filename)))
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	c.W.WriteHeader(http.StatusOK)
	_, _ = c.W.Write(file.Bytes)
	return nil
}

func (h *routes) mailDrafts(c *httpx.Ctx, p *apitokens.Principal) error {
	var q mailDraftsQuery
	if err := h.query(c, p, apitokens.MailRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	drafts, err := api.MailDrafts(c.Context(), q.MailboxID)
	if err != nil {
		return err
	}
	return c.OK(list(drafts, nil, same[tokenapi.MailDraftView]))
}

// createMailDraft is 201 for a new draft, 200 for the creator's draft of the thread that was there.
func (h *routes) createMailDraft(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createMailDraftBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	draft, created, err := api.CreateMailDraft(c.Context(), mailstore.NewDraft{Mode: body.Mode,
		ThreadID: body.ThreadID, ParentMessageID: body.ParentMessageID, FromAddressID: body.FromAddressID,
		To: body.To, Cc: body.Cc, Bcc: body.Bcc, Subject: body.Subject, BodyHTML: body.BodyHTML})
	if err != nil {
		return err
	}
	if created {
		return c.Created(draft)
	}
	return c.OK(draft)
}

func (h *routes) mailDraft(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	draft, err := api.MailDraft(c.Context(), draftID)
	if err != nil {
		return err
	}
	return c.OK(draft)
}

func (h *routes) updateMailDraft(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	var body updateMailDraftBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	draft, err := api.UpdateMailDraft(c.Context(), draftID, mailstore.DraftChange{Version: body.Version,
		FromAddressID: body.FromAddressID, Mode: body.Mode, To: body.To, Cc: body.Cc, Bcc: body.Bcc,
		Subject: body.Subject, BodyHTML: body.BodyHTML})
	if err != nil {
		return err
	}
	return c.OK(draft)
}

func (h *routes) deleteMailDraft(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteMailDraft(c.Context(), draftID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) checkMailDraft(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	check, err := api.CheckMailDraft(c.Context(), draftID)
	if err != nil {
		return err
	}
	return c.OK(check)
}

// blank is a body of u8::is_ascii_whitespace bytes only.
func blank(raw []byte) bool {
	for _, b := range raw {
		if b != ' ' && b != '\t' && b != '\n' && b != '\x0c' && b != '\r' {
			return false
		}
	}
	return true
}

// sendMailDraft takes an optional body (read whatever its Content-Type): an empty one sends now.
func (h *routes) sendMailDraft(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(c.R.Body)
	if err != nil {
		return invalidInput()
	}
	var body sendMailDraftBody
	if blank(raw) {
		if !p.Allows(apitokens.MailWrite) {
			return problem(tokenapi.ErrMissingScope)
		}
	} else {
		c.R.Body = io.NopCloser(bytes.NewReader(raw))
		c.R.Header.Set("Content-Type", "application/json")
		if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
			return err
		}
	}
	var scheduledAt *timestamp.Millis
	if body.ScheduledAt != nil {
		millis, ok := taskimport.ParseInstantMillis(*body.ScheduledAt)
		if !ok {
			return &tokenapi.InvalidError{Message: "scheduled_at must be an RFC 3339 time"}
		}
		at := timestamp.Millis(millis)
		scheduledAt = &at
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	sent, err := api.SendMailDraft(c.Context(), draftID, scheduledAt)
	if err != nil {
		return err
	}
	return c.OK(sent)
}

// uploadMailDraftFile attaches one file (multipart, one `file` field) to a draft of the creator; the draft is
// checked before the body is read.
func (h *routes) uploadMailDraftFile(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	var q mailUploadQuery
	if err := h.query(c, p, apitokens.MailWrite, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	uploads, err := api.MailDraftUploads(c.Context(), draftID)
	if err != nil {
		return err
	}
	c.R.Body = http.MaxBytesReader(c.W, c.R.Body, int64(min(h.api.MailUploadLimit(), 1<<62)))
	workspaceID, actorID := api.Uploader()
	staged, err := attachments.StageSingleFile(c.Context(), uploads, c.R, workspaceID, actorID)
	if err != nil {
		return mailUploadFailure(err)
	}
	defer staged.Discard(c.Context())
	file, err := api.AddMailDraftFile(c.Context(), draftID, staged.Upload, q.Inline)
	if err != nil {
		return err
	}
	staged.Complete()
	return c.Created(file)
}

// mailUploadFailure is upload_failure.
func mailUploadFailure(err error) error {
	var (
		fileTooLarge    *files.FileTooLargeError
		requestTooLarge *files.RequestTooLargeError
		quota           *files.StorageQuotaExceededError
	)
	switch {
	case errors.Is(err, attachments.ErrUploadTooLarge), errors.As(err, &fileTooLarge),
		errors.As(err, &requestTooLarge):
		return newProblem(http.StatusRequestEntityTooLarge, "upload_too_large", "Upload too large",
			"The upload exceeds the configured size limit.")
	case errors.Is(err, attachments.ErrInvalidMultipart):
		return invalidRequest("The request must be multipart with exactly one file field named \"file\".")
	case errors.As(err, &quota):
		return mailRefusalProblem(mailstore.ErrQuotaExceeded)
	case errors.Is(err, files.ErrInvalidDisplayName):
		return invalidRequest("The file name is invalid.")
	}
	return internal(err)
}

func (h *routes) updateMailDraftFile(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	fileID, err := pathID(c, "file_id")
	if err != nil {
		return err
	}
	var body updateMailDraftFileBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	file, err := api.SetMailDraftFileLink(c.Context(), draftID, fileID, body.AsLink)
	if err != nil {
		return err
	}
	return c.OK(file)
}

func (h *routes) deleteMailDraftFile(c *httpx.Ctx, p *apitokens.Principal) error {
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	fileID, err := pathID(c, "file_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteMailDraftFile(c.Context(), draftID, fileID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) mailOutbound(c *httpx.Ctx, p *apitokens.Principal) error {
	var q mailOutboundQuery
	if err := h.query(c, p, apitokens.MailRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	items, err := api.MailOutbound(c.Context(), q.View, q.MailboxID)
	if err != nil {
		return err
	}
	return c.OK(list(items, nil, same[tokenapi.MailOutboundItemView]))
}

func (h *routes) cancelMailOutbound(c *httpx.Ctx, p *apitokens.Principal) error {
	outboundID, err := pathID(c, "outbound_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	draft, err := api.CancelMailOutbound(c.Context(), outboundID)
	if err != nil {
		return err
	}
	return c.OK(draft)
}

func (h *routes) mailLabels(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	labels, err := api.MailLabels(c.Context())
	if err != nil {
		return err
	}
	return c.OK(list(labels, nil, same[tokenapi.MailLabelView]))
}

func (h *routes) createMailLabel(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createMailLabelBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	label, err := api.CreateMailLabel(c.Context(), body.Name, body.Color)
	if err != nil {
		return err
	}
	return c.Created(label)
}

func (h *routes) updateMailLabel(c *httpx.Ctx, p *apitokens.Principal) error {
	labelID, err := pathID(c, "label_id")
	if err != nil {
		return err
	}
	var body updateMailLabelBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	label, err := api.UpdateMailLabel(c.Context(), labelID, body.Name, body.Color)
	if err != nil {
		return err
	}
	return c.OK(label)
}

func (h *routes) deleteMailLabel(c *httpx.Ctx, p *apitokens.Principal) error {
	labelID, err := pathID(c, "label_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteMailLabel(c.Context(), labelID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) mailContacts(c *httpx.Ctx, p *apitokens.Principal) error {
	var q mailContactsQuery
	if err := h.query(c, p, apitokens.MailRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	contacts, err := api.MailContacts(c.Context(), q.Q)
	if err != nil {
		return err
	}
	return c.OK(list(contacts, nil, same[tokenapi.MailContactView]))
}

func (h *routes) mailFromAddresses(c *httpx.Ctx, p *apitokens.Principal) error {
	var q mailFromAddressesQuery
	if err := h.query(c, p, apitokens.MailRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	addresses, err := api.MailFromAddresses(c.Context(), q.ThreadID)
	if err != nil {
		return err
	}
	return c.OK(list(addresses, nil, same[tokenapi.MailFromAddressView]))
}

func (h *routes) mailSignature(c *httpx.Ctx, p *apitokens.Principal) error {
	addressID, err := pathID(c, "address_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	signature, err := api.MailSignature(c.Context(), addressID)
	if err != nil {
		return err
	}
	return c.OK(signature)
}

func (h *routes) putMailSignature(c *httpx.Ctx, p *apitokens.Principal) error {
	addressID, err := pathID(c, "address_id")
	if err != nil {
		return err
	}
	var body putMailSignatureBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	signature, err := api.PutMailSignature(c.Context(), addressID, body.BodyHTML)
	if err != nil {
		return err
	}
	return c.OK(signature)
}

func (h *routes) deleteMailSignature(c *httpx.Ctx, p *apitokens.Principal) error {
	addressID, err := pathID(c, "address_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteMailSignature(c.Context(), addressID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) mailSnippets(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	snippets, err := api.MailSnippets(c.Context())
	if err != nil {
		return err
	}
	return c.OK(list(snippets, nil, same[tokenapi.MailSnippetView]))
}

func (h *routes) createMailSnippet(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createMailSnippetBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	snippet, err := api.CreateMailSnippet(c.Context(), body.Name, body.BodyHTML)
	if err != nil {
		return err
	}
	return c.Created(snippet)
}

func (h *routes) updateMailSnippet(c *httpx.Ctx, p *apitokens.Principal) error {
	snippetID, err := pathID(c, "snippet_id")
	if err != nil {
		return err
	}
	var body updateMailSnippetBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	snippet, err := api.UpdateMailSnippet(c.Context(), snippetID, body.Name, body.BodyHTML)
	if err != nil {
		return err
	}
	return c.OK(snippet)
}

func (h *routes) deleteMailSnippet(c *httpx.Ctx, p *apitokens.Principal) error {
	snippetID, err := pathID(c, "snippet_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteMailSnippet(c.Context(), snippetID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) mailSettings(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	settings, err := api.MailSettings(c.Context())
	if err != nil {
		return err
	}
	return c.OK(settings)
}

func (h *routes) putMailSettings(c *httpx.Ctx, p *apitokens.Principal) error {
	var body putMailSettingsBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	settings, err := api.PutMailSettings(c.Context(), body.UndoSendSeconds)
	if err != nil {
		return err
	}
	return c.OK(settings)
}

func (h *routes) vacation(c *httpx.Ctx, p *apitokens.Principal) error {
	mailboxID, err := pathID(c, "mailbox_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailRead, c.RequestID())
	if err != nil {
		return err
	}
	vacation, err := api.MailVacation(c.Context(), mailboxID)
	if err != nil {
		return err
	}
	return c.OK(vacation)
}

func (h *routes) putVacation(c *httpx.Ctx, p *apitokens.Principal) error {
	mailboxID, err := pathID(c, "mailbox_id")
	if err != nil {
		return err
	}
	var body putMailVacationBody
	if err := h.body(c, p, apitokens.MailWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.MailWrite, c.RequestID())
	if err != nil {
		return err
	}
	vacation, err := api.PutMailVacation(c.Context(), mailboxID, mailstore.VacationChange{Enabled: body.Enabled,
		StartsAt: body.StartsAt, EndsAt: body.EndsAt, Subject: body.Subject, BodyHTML: body.BodyHTML,
		ContactsOnly: body.ContactsOnly})
	if err != nil {
		return err
	}
	return c.OK(vacation)
}
