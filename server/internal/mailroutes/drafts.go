package mailroutes

// Drafts (spec §7): the caller's own unsent messages and their files. Another member's draft is mail_not_found.
// A change names the version it was made from; a stale one is a 409 draft_conflict that carries the current draft
// in conflict.current.

import (
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	const drafts = "/api/v1/workspaces/{workspace_id}/mail/drafts"
	addRoutes(
		route{pattern: "GET " + drafts, handler: (*handlers).listMailDrafts},
		route{pattern: "POST " + drafts, handler: (*handlers).createMailDraft},
		route{pattern: "GET " + drafts + "/{draft_id}", handler: (*handlers).getMailDraft},
		route{pattern: "PATCH " + drafts + "/{draft_id}", handler: (*handlers).updateMailDraft},
		route{pattern: "DELETE " + drafts + "/{draft_id}", handler: (*handlers).deleteMailDraft},
		// The body limit of multipart uploads is the upload request limit (the platform layer).
		route{pattern: "POST " + drafts + "/{draft_id}/files", handler: (*handlers).uploadMailDraftFile},
		route{pattern: "GET " + drafts + "/{draft_id}/files/{file_id}", handler: (*handlers).getMailDraftFile},
		route{pattern: "PATCH " + drafts + "/{draft_id}/files/{file_id}", handler: (*handlers).updateMailDraftFile},
		route{pattern: "DELETE " + drafts + "/{draft_id}/files/{file_id}", handler: (*handlers).deleteMailDraftFile},
		route{pattern: "POST " + drafts + "/{draft_id}/check", handler: (*handlers).checkMailDraft},
	)
}

type MailDraftFile struct {
	ID          id.ID   `json:"id"`
	Filename    string  `json:"filename"`
	ContentType string  `json:"content_type"`
	Size        int64   `json:"size"`
	ContentID   *string `json:"content_id"`
	// AsLink: sent as a download link instead of an attachment.
	AsLink bool `json:"as_link"`
	// SourceAttachmentID is the received attachment a forward copied this file from.
	SourceAttachmentID *id.ID `json:"source_attachment_id"`
}

func fileView(file mailstore.DraftFile) MailDraftFile {
	return MailDraftFile{ID: file.ID, Filename: file.Filename, ContentType: file.ContentType, Size: file.Size,
		ContentID: file.ContentID, AsLink: file.AsLink, SourceAttachmentID: file.SourceAttachmentID}
}

type MailDraft struct {
	ID              id.ID               `json:"id"`
	MailboxID       id.ID               `json:"mailbox_id"`
	FromAddressID   id.ID               `json:"from_address_id"`
	ThreadID        *id.ID              `json:"thread_id"`
	ParentMessageID *id.ID              `json:"parent_message_id"`
	Mode            mailstore.DraftMode `json:"mode"`
	To              []string            `json:"to"`
	Cc              []string            `json:"cc"`
	Bcc             []string            `json:"bcc"`
	Subject         string              `json:"subject"`
	BodyHTML        string              `json:"body_html"`
	// Version: send it back in the next change.
	Version   int64            `json:"version"`
	Files     []MailDraftFile  `json:"files"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

// draftsView is drafts::view.
func draftsView(draft mailstore.Draft) MailDraft {
	files := make([]MailDraftFile, 0, len(draft.Files))
	for _, file := range draft.Files {
		files = append(files, fileView(file))
	}
	return MailDraft{ID: draft.ID, MailboxID: draft.MailboxID, FromAddressID: draft.FromAddressID,
		ThreadID: draft.ThreadID, ParentMessageID: draft.ParentMessageID, Mode: draft.Mode,
		To: draftsNonNil(draft.To), Cc: draftsNonNil(draft.Cc), Bcc: draftsNonNil(draft.Bcc), Subject: draft.Subject,
		BodyHTML: draft.BodyHTML, Version: draft.Version, Files: files, CreatedAt: draft.CreatedAt,
		UpdatedAt: draft.UpdatedAt}
}

func draftsNonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

type listMailDraftsQuery struct {
	// Only the drafts of this mailbox.
	MailboxID *string `json:"mailbox_id"`
}

type createMailDraftBody struct {
	// new (needs from_address_id), or reply, reply_all, forward, forward_attached (need thread_id).
	Mode     mailstore.DraftMode `json:"mode"`
	ThreadID *string             `json:"thread_id"`
	// The message answered; the newest of the thread when absent.
	ParentMessageID *string `json:"parent_message_id"`
	// Must be an address the caller can send as. A reply defaults to the address that received the message.
	FromAddressID *string   `json:"from_address_id"`
	To            *[]string `json:"to"`
	Cc            *[]string `json:"cc"`
	Bcc           *[]string `json:"bcc"`
	Subject       *string   `json:"subject"`
	// Sanitized on save.
	BodyHTML *string `json:"body_html"`
}

type updateMailDraftBody struct {
	// The version the change was made from.
	Version       int64   `json:"version"`
	FromAddressID *string `json:"from_address_id"`
	// Between reply, reply_all, forward and forward_attached of a thread draft.
	Mode    *mailstore.DraftMode `json:"mode"`
	To      *[]string            `json:"to"`
	Cc      *[]string            `json:"cc"`
	Bcc     *[]string            `json:"bcc"`
	Subject *string              `json:"subject"`
	// Sanitized on save.
	BodyHTML *string `json:"body_html"`
}

type updateMailDraftFileBody struct {
	AsLink bool `json:"as_link"`
}

// draftsBodyID is Option<String> mapped through Call::body_id.
func draftsBodyID(value *string, field string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := bodyID(*value, field)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// draftsMembership is the caller's membership in the workspace (mail_membership).
func (h *handlers) draftsMembership(c *httpx.Ctx, call *call) (id.ID, error) {
	membership, err := h.Mail.MailMembership(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return id.ID{}, problem(err)
	}
	return membership, nil
}

// listMailDrafts: the caller's drafts, the most recently changed first.
func (h *handlers) listMailDrafts(c *httpx.Ctx) error {
	var query listMailDraftsQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return err
	}
	mailbox, err := draftsBodyID(query.MailboxID, "mailbox_id")
	if err != nil {
		return err
	}
	drafts, err := h.Mail.ListDrafts(c.Context(), membership, mailbox)
	if err != nil {
		return problem(err)
	}
	views := make([]MailDraft, 0, len(drafts))
	for _, draft := range drafts {
		views = append(views, draftsView(draft))
	}
	return c.OK(views)
}

// createMailDraft starts a draft. A member has one draft for each thread: when there is one, it is returned (and
// a different mode changes its mode) with status 200; a new one is 201.
func (h *handlers) createMailDraft(c *httpx.Ctx) error {
	var body createMailDraftBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return err
	}
	thread, err := draftsBodyID(body.ThreadID, "thread_id")
	if err != nil {
		return err
	}
	parent, err := draftsBodyID(body.ParentMessageID, "parent_message_id")
	if err != nil {
		return err
	}
	from, err := draftsBodyID(body.FromAddressID, "from_address_id")
	if err != nil {
		return err
	}
	draft, created, err := h.Mail.CreateDraft(c.Context(), membership, call.WorkspaceID, mailstore.NewDraft{
		Mode: body.Mode, ThreadID: thread, ParentMessageID: parent, FromAddressID: from, To: body.To, Cc: body.Cc,
		Bcc: body.Bcc, Subject: body.Subject, BodyHTML: body.BodyHTML})
	if errors.Is(err, mailstore.Conflict("draft_conflict")) {
		// Another request made the thread's draft first: say so, with that draft.
		conflict := problem(err).(*httpx.Error)
		if thread == nil {
			return conflict
		}
		current, err := h.Mail.ThreadDraft(c.Context(), membership, *thread)
		if err != nil {
			return problem(err)
		}
		if current == nil {
			return conflict
		}
		return conflict.WithCurrent(draftsView(*current))
	}
	if err != nil {
		return problem(err)
	}
	if created {
		return c.Created(draftsView(draft))
	}
	return c.OK(draftsView(draft))
}

func (h *handlers) getMailDraft(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return err
	}
	draft, err := h.Mail.GetDraft(c.Context(), membership, draftID)
	if err != nil {
		return problem(err)
	}
	return c.OK(draftsView(draft))
}

// updateMailDraft changes a draft; absent fields keep their value. A stale version is a 409 with the current
// draft in conflict.current.
func (h *handlers) updateMailDraft(c *httpx.Ctx) error {
	var body updateMailDraftBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return err
	}
	from, err := draftsBodyID(body.FromAddressID, "from_address_id")
	if err != nil {
		return err
	}
	draft, err := h.Mail.UpdateDraft(c.Context(), membership, draftID, mailstore.DraftChange{Version: body.Version,
		FromAddressID: from, Mode: body.Mode, To: body.To, Cc: body.Cc, Bcc: body.Bcc, Subject: body.Subject,
		BodyHTML: body.BodyHTML})
	if errors.Is(err, mailstore.Conflict("draft_conflict")) {
		conflict := problem(err).(*httpx.Error)
		current, err := h.Mail.GetDraft(c.Context(), membership, draftID)
		if err != nil {
			return problem(err)
		}
		return conflict.WithCurrent(draftsView(current))
	}
	if err != nil {
		return problem(err)
	}
	return c.OK(draftsView(draft))
}

func (h *handlers) deleteMailDraft(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteDraft(c.Context(), membership, draftID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

type uploadMailDraftFileQuery struct {
	// Put the image in the message body: the file gets a content_id to use as <img src="cid:...">. Only a PNG,
	// JPEG, GIF or WebP image (by its bytes) can.
	Inline *bool `json:"inline"`
}

// inlineTypes are the image types an inline file may have (by the bytes, not the name).
var inlineTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// uploadMailDraftFile attaches one file (multipart, one `file` field) to a draft of the caller, up to the upload
// size limit. With inline=true the file must be an image; it gets a content_id.
func (h *handlers) uploadMailDraftFile(c *httpx.Ctx) error {
	var query uploadMailDraftFileQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return err
	}
	// Authorize before the body is read.
	if err := h.Mail.AuthorizeDraftFile(c.Context(), membership, draftID); err != nil {
		return problem(err)
	}
	staged, err := attachments.StageSingleFile(c.Context(), h.Mail.Uploads(), c.R, call.WorkspaceID, call.ActorID)
	if err != nil {
		return draftStageProblem(err)
	}
	defer staged.Discard(c.Context())
	upload := staged.Upload
	var contentID *string
	if query.Inline != nil && *query.Inline {
		if !slices.Contains(inlineTypes, upload.DetectedMediaType) {
			return problem(mailstore.Unprocessable("inline_not_image"))
		}
		// No user text: a random token.
		token := "img-" + id.New().String() + "@orbit"
		contentID = &token
	}
	file, err := h.Mail.AddDraftFile(c.Context(), membership, call.WorkspaceID, draftID, upload, contentID)
	if err != nil {
		return problem(err)
	}
	staged.Complete()
	return c.Created(fileView(file))
}

func draftUploadTooLarge() *httpx.Error {
	return httpx.NewError(http.StatusRequestEntityTooLarge, "upload_too_large", "Upload too large",
		"The upload exceeds the configured size limit.")
}

func draftInvalidMultipart() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
		"The request must contain exactly one file field named \"file\".")
}

// draftStageProblem maps a failed stage_single_file of the draft upload (StageFailure and upload_problem).
func draftStageProblem(err error) error {
	var fileTooLarge *files.FileTooLargeError
	var requestTooLarge *files.RequestTooLargeError
	var quota *files.StorageQuotaExceededError
	switch {
	case errors.Is(err, attachments.ErrUploadTooLarge), errors.As(err, &fileTooLarge),
		errors.As(err, &requestTooLarge):
		return draftUploadTooLarge()
	case errors.Is(err, attachments.ErrInvalidMultipart):
		return draftInvalidMultipart()
	case errors.As(err, &quota):
		return attachments.StorageQuotaExceeded()
	case errors.Is(err, files.ErrInvalidDisplayName):
		return problem(mailstore.Invalid("file"))
	}
	return problem(err)
}

// updateMailDraftFile sends a file as a download link instead of an attachment, or back.
func (h *handlers) updateMailDraftFile(c *httpx.Ctx) error {
	var body updateMailDraftFileBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	_, draftID, fileID, membership, err := h.draftFileCall(c)
	if err != nil {
		return err
	}
	file, err := h.Mail.SetFileAsLink(c.Context(), membership, draftID, fileID, body.AsLink)
	if err != nil {
		return problem(err)
	}
	return c.OK(fileView(file))
}

// draftFileCall is the call, the draft and file ids of the path, and the caller's membership.
func (h *handlers) draftFileCall(c *httpx.Ctx) (*call, id.ID, id.ID, id.ID, error) {
	call, err := h.enter(c)
	if err != nil {
		return nil, id.ID{}, id.ID{}, id.ID{}, err
	}
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return nil, id.ID{}, id.ID{}, id.ID{}, err
	}
	fileID, err := pathID(c, "file_id")
	if err != nil {
		return nil, id.ID{}, id.ID{}, id.ID{}, err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return nil, id.ID{}, id.ID{}, id.ID{}, err
	}
	return call, draftID, fileID, membership, nil
}

func (h *handlers) deleteMailDraftFile(c *httpx.Ctx) error {
	_, draftID, fileID, membership, err := h.draftFileCall(c)
	if err != nil {
		return err
	}
	if err := h.Mail.RemoveDraftFile(c.Context(), membership, draftID, fileID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// getMailDraftFile is the bytes of an uploaded file of the caller's draft, for the editor preview. An inline
// image is served with its image type; any other file as a download. A file a forward copied from the received
// message is mail_not_found: its bytes are part of the sealed message, and it is not the author's upload.
func (h *handlers) getMailDraftFile(c *httpx.Ctx) error {
	_, draftID, fileID, membership, err := h.draftFileCall(c)
	if err != nil {
		return err
	}
	file, reader, err := h.Mail.OpenDraftFile(c.Context(), membership, draftID, fileID)
	if err != nil {
		return problem(err)
	}
	defer reader.Close()
	header := c.W.Header()
	// The type was sniffed from the bytes at upload; only an inline image is shown as an image.
	inlineImage := file.ContentID != nil && slices.Contains(inlineTypes, file.ContentType)
	if inlineImage {
		if draftsValidHeader(file.ContentType) {
			header.Set("Content-Type", file.ContentType)
		} else {
			// No type: keep net/http from sniffing one.
			header["Content-Type"] = nil
		}
	} else {
		header.Set("Content-Type", "application/octet-stream")
		if value := disposition("attachment", file.Filename); draftsValidHeader(value) {
			header.Set("Content-Disposition", value)
		}
	}
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	c.W.WriteHeader(http.StatusOK)
	_, _ = io.Copy(c.W, reader)
	return nil
}

// draftsValidHeader is HeaderValue::from_str: no control character but tab.
func draftsValidHeader(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

type MailSuppressedRecipient struct {
	Address string `json:"address"`
	// hard_bounce, complaint or manual.
	Reason string           `json:"reason"`
	Since  timestamp.Millis `json:"since"`
}

type MailDraftCheck struct {
	// The recipients of this draft that are on the workspace's suppression list.
	Suppressed []MailSuppressedRecipient `json:"suppressed"`
}

// checkMailDraft: which recipients of the caller's draft are suppressed (a send to them is skipped), before the
// send. It tells nothing of the rest of the suppression list.
func (h *handlers) checkMailDraft(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	draftID, err := pathID(c, "draft_id")
	if err != nil {
		return err
	}
	membership, err := h.draftsMembership(c, call)
	if err != nil {
		return err
	}
	found, err := h.Mail.DraftSuppressions(c.Context(), membership, call.WorkspaceID, draftID)
	if err != nil {
		return problem(err)
	}
	check := MailDraftCheck{Suppressed: []MailSuppressedRecipient{}}
	for _, entry := range found {
		check.Suppressed = append(check.Suppressed, MailSuppressedRecipient{Address: entry.Address,
			Reason: string(entry.Reason), Since: entry.CreatedAt})
	}
	return c.OK(check)
}
