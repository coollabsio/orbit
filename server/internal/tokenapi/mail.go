package tokenapi

// mail.go: mail (`mail:read`, `mail:write`) as the token's creator uses it in the web app,
// through the same mailstore calls, so mailbox membership, send-as rights, the send policy, quotas and the
// undo-send hold all apply as they do there. A mailbox, thread, draft or message the creator does not read is
// ErrNotAvailable, like a missing one. Service-account tokens get no mail.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailroutes"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// inlineMailTypes are the image types an inline draft file may have (by its bytes), as the web composer.
var inlineMailTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// attachmentTextBytes is the largest attachment whose text MailAttachmentInfo returns.
const attachmentTextBytes = 100_000

// MailError is TokenApiError::Mail: a mail refusal with its stable code (mail_refusal maps it).
type MailError struct{ Err *mailstore.Error }

func (e *MailError) Error() string { return e.Err.Error() }
func (e *MailError) Unwrap() error { return e.Err }

// mailErr is mail_error: a missing or foreign mail resource is ErrNotAvailable, and a failure of the server (a
// database, upload or crypto error) stays as it is (the 500); every other refusal keeps its stable code.
func mailErr(err error) error {
	var refusal *mailstore.Error
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &refusal):
		return err
	case refusal.Kind == mailstore.KindNotFound:
		return ErrNotAvailable
	case refusal.Kind == mailstore.KindCrypto:
		return err
	}
	return &MailError{Err: refusal}
}

// WithMail gives the API the server's mail store (with_mail).
func (api *TokenApi) WithMail(store *mailstore.Store) *TokenApi {
	api.mail = store
	return api
}

// MailUploadLimit is the largest draft file upload request, in bytes; 0 without mail.
func (api *TokenApi) MailUploadLimit() uint64 {
	if api.mail != nil && api.mail.Uploads() != nil {
		return api.mail.Uploads().Limits().MaxRequestBytes()
	}
	return 0
}

// MailboxView is a mailbox the token's creator reads (schema PublicMailbox).
type MailboxView struct {
	ID   id.ID                 `json:"id"`
	Name string                `json:"name"`
	Kind mailstore.MailboxKind `json:"kind"`
	// A suspended mailbox refuses new mail; its threads stay readable.
	Status         mailstore.MailboxStatus `json:"status"`
	PrimaryAddress *string                 `json:"primary_address"`
	// Unread threads in the inbox.
	Unread int64 `json:"unread"`
}

// MailLabelView is schema PublicMailLabel.
type MailLabelView struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
	// #rrggbb, lower case.
	Color     string           `json:"color"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

func mailLabelView(label mailstore.Label) MailLabelView {
	return MailLabelView{ID: label.ID, Name: label.Name, Color: label.Color, CreatedAt: label.CreatedAt,
		UpdatedAt: label.UpdatedAt}
}

// MailDraftFileView is schema PublicMailDraftFile.
type MailDraftFileView struct {
	ID          id.ID  `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	// Set for an image in the body: use it as <img src="cid:...">.
	ContentID *string `json:"content_id"`
	// Sent as a download link instead of an attachment.
	AsLink bool `json:"as_link"`
	// The received attachment that a forward copied this file from.
	SourceAttachmentID *id.ID `json:"source_attachment_id"`
}

func mailDraftFileView(file mailstore.DraftFile) MailDraftFileView {
	return MailDraftFileView{ID: file.ID, Filename: file.Filename, ContentType: file.ContentType, Size: file.Size,
		ContentID: file.ContentID, AsLink: file.AsLink, SourceAttachmentID: file.SourceAttachmentID}
}

// MailDraftView is a draft of the token's creator (schema PublicMailDraft).
type MailDraftView struct {
	ID            id.ID `json:"id"`
	MailboxID     id.ID `json:"mailbox_id"`
	FromAddressID id.ID `json:"from_address_id"`
	// The thread a reply or forward belongs to; null for a new message.
	ThreadID        *id.ID `json:"thread_id"`
	ParentMessageID *id.ID `json:"parent_message_id"`
	// new, reply, reply_all, forward or forward_attached.
	Mode    string   `json:"mode"`
	To      []string `json:"to"`
	Cc      []string `json:"cc"`
	Bcc     []string `json:"bcc"`
	Subject string   `json:"subject"`
	// Sanitized HTML.
	BodyHTML string `json:"body_html"`
	// Send it back as `version` in the next change.
	Version   int64               `json:"version"`
	Files     []MailDraftFileView `json:"files"`
	CreatedAt timestamp.Millis    `json:"created_at"`
	UpdatedAt timestamp.Millis    `json:"updated_at"`
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func mailDraftView(draft mailstore.Draft) MailDraftView {
	view := MailDraftView{ID: draft.ID, MailboxID: draft.MailboxID, FromAddressID: draft.FromAddressID,
		ThreadID: draft.ThreadID, ParentMessageID: draft.ParentMessageID, Mode: draft.Mode.AsStr(),
		To: nonNil(draft.To), Cc: nonNil(draft.Cc), Bcc: nonNil(draft.Bcc), Subject: draft.Subject,
		BodyHTML: draft.BodyHTML, Version: draft.Version, Files: make([]MailDraftFileView, 0, len(draft.Files)),
		CreatedAt: draft.CreatedAt, UpdatedAt: draft.UpdatedAt}
	for _, file := range draft.Files {
		view.Files = append(view.Files, mailDraftFileView(file))
	}
	return view
}

// MailOutboundView is a sent message before and while it goes (schema PublicMailOutbound).
type MailOutboundView struct {
	ID id.ID `json:"id"`
	// held (in the undo time, scheduled, or over a send limit), cancelled, released or done.
	Status string `json:"status"`
	// When the message goes: the end of the undo time, or the scheduled time.
	ReleaseAt timestamp.Millis `json:"release_at"`
	Scheduled bool             `json:"scheduled"`
	// Why a held message waits beyond its time: rate_limit or paused.
	HoldReason *string `json:"hold_reason"`
}

func mailOutboundView(outbound mailstore.Outbound) MailOutboundView {
	return MailOutboundView{ID: outbound.ID, Status: outbound.Status, ReleaseAt: outbound.ReleaseAt,
		Scheduled: outbound.Scheduled, HoldReason: outbound.HoldReason}
}

// MailOutboundItemView is a row of the Scheduled or Outbox list (schema PublicMailOutboundItem).
type MailOutboundItemView struct {
	MailOutboundView
	MailboxID id.ID    `json:"mailbox_id"`
	DraftID   *id.ID   `json:"draft_id"`
	Subject   string   `json:"subject"`
	To        []string `json:"to"`
}

// MailSuppressedView is a recipient of a draft on the workspace's suppression list: a send skips it.
type MailSuppressedView struct {
	Address string `json:"address"`
	// hard_bounce, complaint or manual.
	Reason string           `json:"reason"`
	Since  timestamp.Millis `json:"since"`
}

// MailDraftCheck is schema PublicMailDraftCheck.
type MailDraftCheck struct {
	// The draft's recipients that a send skips. Empty: every recipient gets the message.
	Suppressed []MailSuppressedView `json:"suppressed"`
}

// MailSent is a sent draft: the held message, and the recipients the send skips (schema PublicMailSent).
type MailSent struct {
	Outbound   MailOutboundView     `json:"outbound"`
	Suppressed []MailSuppressedView `json:"suppressed"`
}

// MailFromAddressView is an address the token's creator can send as (schema PublicMailFromAddress).
type MailFromAddressView struct {
	AddressID id.ID  `json:"address_id"`
	MailboxID id.ID  `json:"mailbox_id"`
	Address   string `json:"address"`
	// The sender name on mail from this address: its own, else the mailbox name.
	DisplayName string `json:"display_name"`
	// The creator's signature for this address; null when none.
	SignatureHTML *string `json:"signature_html"`
	// ready or not_ready.
	Ready string `json:"ready"`
	// Why it is not_ready: domain_unverified, inbound_not_live, dkim_inactive, no_route or mailbox_suspended.
	NotReadyReason *string `json:"not_ready_reason"`
	// The largest message, in bytes as sent, that this address's route takes; null without a route.
	MaxMessageBytes *int64 `json:"max_message_bytes"`
}

func mailFromAddressView(address mailstore.FromAddress) MailFromAddressView {
	view := MailFromAddressView{AddressID: address.AddressID, MailboxID: address.MailboxID,
		Address: address.Address, DisplayName: address.DisplayName, SignatureHTML: address.SignatureHTML,
		Ready: "ready", MaxMessageBytes: address.MaxMessageBytes}
	if !address.Ready.IsReady() {
		reason := string(address.Ready.Reason)
		view.Ready, view.NotReadyReason = "not_ready", &reason
	}
	return view
}

// MailSignatureView is schema PublicMailSignature.
type MailSignatureView struct {
	AddressID id.ID `json:"address_id"`
	// Sanitized HTML; null when there is no signature.
	BodyHTML *string `json:"body_html"`
}

// MailSnippetView is schema PublicMailSnippet.
type MailSnippetView struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
	// Sanitized HTML.
	BodyHTML  string           `json:"body_html"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

func mailSnippetView(snippet mailstore.Snippet) MailSnippetView {
	return MailSnippetView{ID: snippet.ID, Name: snippet.Name, BodyHTML: snippet.BodyHTML,
		CreatedAt: snippet.CreatedAt, UpdatedAt: snippet.UpdatedAt}
}

// MailSettingsView is schema PublicMailSettings.
type MailSettingsView struct {
	// How long a sent message waits before it goes, so that it can be undone: 0, 5, 10, 20 or 30 seconds.
	UndoSendSeconds int64 `json:"undo_send_seconds"`
}

// MailContactView is schema PublicMailContact.
type MailContactView struct {
	Address string  `json:"address"`
	Name    *string `json:"name"`
	// member (of the workspace), contact (the creator wrote to them) or seen (a sender in the creator's
	// mailboxes).
	Kind mailstore.ContactKind `json:"kind"`
}

// MailVacationView is the vacation (out-of-office) reply of a mailbox (schema PublicMailVacation).
type MailVacationView struct {
	Enabled bool `json:"enabled"`
	// The first moment a reply is sent (inclusive); null is open.
	StartsAt *timestamp.Millis `json:"starts_at"`
	// The first moment no reply is sent (exclusive); null is open.
	EndsAt *timestamp.Millis `json:"ends_at"`
	// Empty: Re: and the subject of the message.
	Subject string `json:"subject"`
	// Sanitized HTML.
	BodyHTML string `json:"body_html"`
	// Reply only to people the mailbox's members wrote to.
	ContactsOnly bool `json:"contacts_only"`
	// The time zone that dates without an offset are read in.
	Timezone string `json:"timezone"`
}

func mailVacationView(vacation *mailstore.Vacation) MailVacationView {
	return MailVacationView{Enabled: vacation.Enabled, StartsAt: vacation.StartsAt, EndsAt: vacation.EndsAt,
		Subject: vacation.Subject, BodyHTML: vacation.BodyHTML, ContactsOnly: vacation.ContactsOnly,
		Timezone: vacation.Timezone}
}

// MailAttachment is a received attachment's bytes.
type MailAttachment struct {
	Filename string
	// ImageType is an allowed image type when the bytes are one; otherwise empty.
	ImageType string
	Bytes     []byte
}

// MailAttachmentInfo is a received attachment as an MCP client reads it.
type MailAttachmentInfo struct {
	ID          id.ID  `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int    `json:"size"`
	// The file as UTF-8 text, when it is text of at most 100,000 bytes.
	Text *string `json:"text,omitempty"`
}

// mail is the mail store for scope, after the checks of the web app's mail routes: a personal token, and mail
// on for this Orbit server.
func (a *Authorized) mail(ctx context.Context, scope apitokens.Scope) (*mailstore.Store, error) {
	if err := a.content(scope); err != nil {
		return nil, err
	}
	store := a.api.mail
	if store == nil {
		return nil, ErrNotAvailable
	}
	enabled, err := instance.NewStore(store.Database()).MailEnabled(ctx)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, &MailError{Err: mailstore.Forbidden("mail_disabled")}
	}
	return store, nil
}

// mailMember is mail and the creator's workspace membership, which owns drafts, snippets and settings.
func (a *Authorized) mailMember(ctx context.Context, scope apitokens.Scope) (*mailstore.Store, id.ID, error) {
	store, err := a.mail(ctx, scope)
	if err != nil {
		return nil, id.ID{}, err
	}
	membership, err := store.MailMembership(ctx, a.principal.WorkspaceID, a.principal.ActorID)
	if err != nil {
		return nil, id.ID{}, mailErr(err)
	}
	return store, membership, nil
}

// Mailboxes are the mailboxes the creator is a member of, by name, with their unread inbox threads.
func (a *Authorized) Mailboxes(ctx context.Context) ([]MailboxView, error) {
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	overview, err := store.Overview(ctx, a.principal.WorkspaceID, a.principal.ActorID)
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailboxView, 0, len(overview.Mailboxes))
	for _, entry := range overview.Mailboxes {
		mailbox := entry.Mailbox
		view := MailboxView{ID: mailbox.ID, Name: mailbox.Name, Kind: mailbox.Kind, Status: mailbox.Status,
			Unread: entry.Unread}
		for _, address := range mailbox.Addresses {
			if address.Kind == mailstore.AddressKindPrimary {
				text := address.Address()
				view.PrimaryAddress = &text
				break
			}
		}
		views = append(views, view)
	}
	return views, nil
}

func (a *Authorized) MailThreads(ctx context.Context, input mailstore.ThreadListInput) (mailstore.MailThreadPage,
	error) {
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return mailstore.MailThreadPage{}, err
	}
	page, err := store.ListThreads(ctx, a.principal.WorkspaceID, a.principal.ActorID, input)
	return page, mailErr(err)
}

// MailThread is a thread with its messages oldest first, as the web app's reading pane gets them.
func (a *Authorized) MailThread(ctx context.Context, threadID id.ID) (mailstore.MailThreadDetail, error) {
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return mailstore.MailThreadDetail{}, err
	}
	thread, err := store.GetThread(ctx, a.principal.WorkspaceID, a.principal.ActorID, threadID)
	return thread, mailErr(err)
}

func (a *Authorized) SearchMail(ctx context.Context, query string, cursor *string, limit *int) (
	mailstore.MailThreadPage, error) {
	if len(query) > 1_000 {
		return mailstore.MailThreadPage{}, invalid("q must be at most 1,000 bytes")
	}
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return mailstore.MailThreadPage{}, err
	}
	page, err := store.SearchThreads(ctx, a.principal.WorkspaceID, a.principal.ActorID, mailstore.ParseQuery(query),
		cursor, limit)
	return page, mailErr(err)
}

func (a *Authorized) MailCounts(ctx context.Context) (mailstore.MailCounts, error) {
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return mailstore.MailCounts{}, err
	}
	counts, err := store.Counts(ctx, a.principal.WorkspaceID, a.principal.ActorID)
	return counts, mailErr(err)
}

func (a *Authorized) UpdateMailThread(ctx context.Context, threadID id.ID, change *mailstore.ThreadChange) (
	mailstore.MailThreadSummary, error) {
	store, err := a.mail(ctx, apitokens.MailWrite)
	if err != nil {
		return mailstore.MailThreadSummary{}, err
	}
	thread, err := store.UpdateThread(ctx, a.principal.WorkspaceID, a.principal.ActorID, threadID, change)
	return thread, mailErr(err)
}

// UpdateMailThreads makes the same change for up to 100 threads; threads the creator does not read are left alone.
func (a *Authorized) UpdateMailThreads(ctx context.Context, threadIDs []id.ID, change *mailstore.ThreadChange) (
	[]mailstore.MailThreadSummary, error) {
	store, err := a.mail(ctx, apitokens.MailWrite)
	if err != nil {
		return nil, err
	}
	threads, err := store.UpdateThreads(ctx, a.principal.WorkspaceID, a.principal.ActorID, threadIDs, change)
	return threads, mailErr(err)
}

func (a *Authorized) MailAttachment(ctx context.Context, attachmentID id.ID) (*MailAttachment, error) {
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	content, err := store.AttachmentContent(ctx, a.principal.WorkspaceID, a.principal.ActorID, attachmentID, nil)
	if err != nil {
		return nil, mailErr(err)
	}
	filename := "attachment"
	if content.Part.Filename != nil {
		filename = *content.Part.Filename
	}
	imageType, _ := mail.SniffImage(content.Bytes)
	return &MailAttachment{Filename: filename, ImageType: imageType, Bytes: content.Bytes}, nil
}

// MailAttachmentInfo is MailAttachment for a client that reads JSON: the text of a small text file.
func (a *Authorized) MailAttachmentInfo(ctx context.Context, attachmentID id.ID) (MailAttachmentInfo, error) {
	attachment, err := a.MailAttachment(ctx, attachmentID)
	if err != nil {
		return MailAttachmentInfo{}, err
	}
	info := MailAttachmentInfo{ID: attachmentID, Filename: attachment.Filename,
		ContentType: "application/octet-stream", Size: len(attachment.Bytes)}
	if attachment.ImageType != "" {
		info.ContentType = attachment.ImageType
	} else if len(attachment.Bytes) <= attachmentTextBytes && utf8.Valid(attachment.Bytes) {
		text := string(attachment.Bytes)
		info.Text = &text
	}
	return info, nil
}

// MailDrafts are the creator's drafts, the most recently changed first.
func (a *Authorized) MailDrafts(ctx context.Context, mailboxID *id.ID) ([]MailDraftView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	drafts, err := store.ListDrafts(ctx, membership, mailboxID)
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailDraftView, 0, len(drafts))
	for _, draft := range drafts {
		views = append(views, mailDraftView(draft))
	}
	return views, nil
}

func (a *Authorized) MailDraft(ctx context.Context, draftID id.ID) (MailDraftView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return MailDraftView{}, err
	}
	draft, err := store.GetDraft(ctx, membership, draftID)
	if err != nil {
		return MailDraftView{}, mailErr(err)
	}
	return mailDraftView(draft), nil
}

// CreateMailDraft makes a new draft, or returns the creator's draft of the thread when there is one (created
// false; a different mode changes its mode).
func (a *Authorized) CreateMailDraft(ctx context.Context, draft mailstore.NewDraft) (MailDraftView, bool, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailDraftView{}, false, err
	}
	made, created, err := store.CreateDraft(ctx, membership, a.principal.WorkspaceID, draft)
	if err != nil {
		return MailDraftView{}, false, mailErr(err)
	}
	return mailDraftView(made), created, nil
}

func (a *Authorized) UpdateMailDraft(ctx context.Context, draftID id.ID, change mailstore.DraftChange) (
	MailDraftView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailDraftView{}, err
	}
	draft, err := store.UpdateDraft(ctx, membership, draftID, change)
	if err != nil {
		return MailDraftView{}, mailErr(err)
	}
	return mailDraftView(draft), nil
}

func (a *Authorized) DeleteMailDraft(ctx context.Context, draftID id.ID) error {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return err
	}
	return mailErr(store.DeleteDraft(ctx, membership, draftID))
}

// MailDraftUploads checks that draftID is the creator's before the upload's body is read, and returns the upload
// service to stage it with.
func (a *Authorized) MailDraftUploads(ctx context.Context, draftID id.ID) (*files.UploadService, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return nil, err
	}
	if err := store.AuthorizeDraftFile(ctx, membership, draftID); err != nil {
		return nil, mailErr(err)
	}
	return store.Uploads(), nil
}

// AddMailDraftFile adds a staged file to the creator's draft. An inline file must be a PNG, JPEG, GIF or WebP
// image; it gets a content_id for the body.
func (a *Authorized) AddMailDraftFile(ctx context.Context, draftID id.ID, upload *files.StagedUpload,
	inline bool) (MailDraftFileView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailDraftFileView{}, err
	}
	var contentID *string
	if inline {
		if !slices.Contains(inlineMailTypes, upload.DetectedMediaType) {
			return MailDraftFileView{}, &MailError{Err: mailstore.Unprocessable("inline_not_image")}
		}
		token := "img-" + id.New().String() + "@orbit"
		contentID = &token
	}
	file, err := store.AddDraftFile(ctx, membership, a.principal.WorkspaceID, draftID, upload, contentID)
	if err != nil {
		return MailDraftFileView{}, mailErr(err)
	}
	return mailDraftFileView(file), nil
}

// UploadMailDraftFile stages content and adds it to the creator's draft, as AddMailDraftFile; for clients that
// send the bytes inline (MCP).
func (a *Authorized) UploadMailDraftFile(ctx context.Context, draftID id.ID, fileName string, content []byte,
	inline bool) (MailDraftFileView, error) {
	uploads, err := a.MailDraftUploads(ctx, draftID)
	if err != nil {
		return MailDraftFileView{}, err
	}
	staged, err := uploads.Stage(ctx, a.principal.WorkspaceID, a.principal.ActorID, fileName,
		bytes.NewReader(content))
	if err != nil {
		return MailDraftFileView{}, UploadError(err)
	}
	file, err := a.AddMailDraftFile(ctx, draftID, staged, inline)
	if err != nil {
		_ = uploads.Discard(context.WithoutCancel(ctx), staged)
	}
	return file, err
}

func (a *Authorized) SetMailDraftFileLink(ctx context.Context, draftID, fileID id.ID, asLink bool) (
	MailDraftFileView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailDraftFileView{}, err
	}
	file, err := store.SetFileAsLink(ctx, membership, draftID, fileID, asLink)
	if err != nil {
		return MailDraftFileView{}, mailErr(err)
	}
	return mailDraftFileView(file), nil
}

func (a *Authorized) DeleteMailDraftFile(ctx context.Context, draftID, fileID id.ID) error {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return err
	}
	return mailErr(store.RemoveDraftFile(ctx, membership, draftID, fileID))
}

// CheckMailDraft is the draft's recipients that a send would skip (the web app's check before a send).
func (a *Authorized) CheckMailDraft(ctx context.Context, draftID id.ID) (MailDraftCheck, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return MailDraftCheck{}, err
	}
	suppressed, err := a.suppressed(ctx, store, membership, draftID)
	return MailDraftCheck{Suppressed: suppressed}, err
}

func (a *Authorized) suppressed(ctx context.Context, store *mailstore.Store, membership, draftID id.ID) (
	[]MailSuppressedView, error) {
	found, err := store.DraftSuppressions(ctx, membership, a.principal.WorkspaceID, draftID)
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailSuppressedView, 0, len(found))
	for _, entry := range found {
		views = append(views, MailSuppressedView{Address: entry.Address, Reason: entry.Reason.AsStr(),
			Since: entry.CreatedAt})
	}
	return views, nil
}

// SendMailDraft sends the creator's draft as the web app does: the check, then the send, which holds the message
// for the creator's undo time (or until scheduledAt) under the workspace's send policy and limits. A second call
// returns the same message.
func (a *Authorized) SendMailDraft(ctx context.Context, draftID id.ID, scheduledAt *timestamp.Millis) (MailSent,
	error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailSent{}, err
	}
	suppressed, err := a.suppressed(ctx, store, membership, draftID)
	if err != nil {
		return MailSent{}, err
	}
	now, err := jobs.NewJobStore(store.Database()).DatabaseNow(ctx)
	if err != nil {
		return MailSent{}, err
	}
	outbound, err := store.SendDraft(ctx, membership, draftID, scheduledAt, now)
	if err != nil {
		return MailSent{}, mailErr(err)
	}
	return MailSent{Outbound: mailOutboundView(outbound), Suppressed: suppressed}, nil
}

// CancelMailOutbound undoes a send, or cancels a scheduled one, before it goes; the draft comes back.
func (a *Authorized) CancelMailOutbound(ctx context.Context, outboundID id.ID) (MailDraftView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailDraftView{}, err
	}
	now, err := jobs.NewJobStore(store.Database()).DatabaseNow(ctx)
	if err != nil {
		return MailDraftView{}, err
	}
	draft, err := store.CancelOutbound(ctx, membership, outboundID, now)
	if err != nil {
		return MailDraftView{}, mailErr(err)
	}
	return mailDraftView(draft), nil
}

// MailOutbound is the creator's scheduled messages (scheduled), or the Outbox (outbox): held for the undo time or
// a limit, and going.
func (a *Authorized) MailOutbound(ctx context.Context, view string, mailboxID *id.ID) ([]MailOutboundItemView,
	error) {
	var outboundView mailstore.OutboundView
	switch view {
	case "scheduled":
		outboundView = mailstore.OutboundViewScheduled
	case "outbox":
		outboundView = mailstore.OutboundViewOutbox
	default:
		return nil, invalid("view must be `scheduled` or `outbox`")
	}
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	items, err := store.ListOutbound(ctx, membership, outboundView, mailboxID)
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailOutboundItemView, 0, len(items))
	for _, item := range items {
		views = append(views, MailOutboundItemView{MailOutboundView: mailOutboundView(item.Outbound),
			MailboxID: item.MailboxID, DraftID: item.DraftID, Subject: item.Subject, To: nonNil(item.To)})
	}
	return views, nil
}

func (a *Authorized) MailLabels(ctx context.Context) ([]MailLabelView, error) {
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	labels, err := store.ListLabels(ctx, a.principal.WorkspaceID, a.principal.ActorID)
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailLabelView, 0, len(labels))
	for _, label := range labels {
		views = append(views, mailLabelView(label))
	}
	return views, nil
}

// CreateMailLabel: label changes need a creator who manages mail (an owner or admin), as in the web app.
func (a *Authorized) CreateMailLabel(ctx context.Context, name, color string) (MailLabelView, error) {
	store, err := a.mail(ctx, apitokens.MailWrite)
	if err != nil {
		return MailLabelView{}, err
	}
	label, err := store.CreateLabel(ctx, a.principal.WorkspaceID, a.principal.ActorID, name, color, a.requestID)
	if err != nil {
		return MailLabelView{}, mailErr(err)
	}
	return mailLabelView(*label), nil
}

func (a *Authorized) UpdateMailLabel(ctx context.Context, labelID id.ID, name, color *string) (MailLabelView,
	error) {
	store, err := a.mail(ctx, apitokens.MailWrite)
	if err != nil {
		return MailLabelView{}, err
	}
	label, err := store.UpdateLabel(ctx, a.principal.WorkspaceID, a.principal.ActorID, labelID, name, color,
		a.requestID)
	if err != nil {
		return MailLabelView{}, mailErr(err)
	}
	return mailLabelView(*label), nil
}

func (a *Authorized) DeleteMailLabel(ctx context.Context, labelID id.ID) error {
	store, err := a.mail(ctx, apitokens.MailWrite)
	if err != nil {
		return err
	}
	return mailErr(store.DeleteLabel(ctx, a.principal.WorkspaceID, a.principal.ActorID, labelID, a.requestID))
}

// MailContacts are address suggestions (at most 8): members first, then the people the creator wrote to, then
// senders in the creator's mailboxes.
func (a *Authorized) MailContacts(ctx context.Context, query string) ([]MailContactView, error) {
	if len(query) > 320 {
		return nil, invalid("q must be at most 320 bytes")
	}
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	hits, err := store.SearchContacts(ctx, a.principal.WorkspaceID, membership, query, mailstore.ContactLimit,
		timestamp.Now())
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailContactView, 0, len(hits))
	for _, hit := range hits {
		views = append(views, MailContactView{Address: hit.Address, Name: hit.Name, Kind: hit.Kind})
	}
	return views, nil
}

// MailFromAddresses are the addresses the creator can send as; with threadID, only those of its mailbox.
func (a *Authorized) MailFromAddresses(ctx context.Context, threadID *id.ID) ([]MailFromAddressView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	var mailbox *id.ID
	if threadID != nil {
		found, err := store.ThreadMailbox(ctx, a.principal.WorkspaceID, membership, *threadID)
		if err != nil {
			return nil, mailErr(err)
		}
		mailbox = &found
	}
	addresses, err := store.FromAddresses(ctx, membership, a.principal.WorkspaceID, mailbox)
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailFromAddressView, 0, len(addresses))
	for _, address := range addresses {
		views = append(views, mailFromAddressView(address))
	}
	return views, nil
}

func (a *Authorized) MailSignature(ctx context.Context, addressID id.ID) (MailSignatureView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return MailSignatureView{}, err
	}
	body, err := store.Signature(ctx, membership, a.principal.WorkspaceID, addressID)
	if err != nil {
		return MailSignatureView{}, mailErr(err)
	}
	return MailSignatureView{AddressID: addressID, BodyHTML: body}, nil
}

func (a *Authorized) PutMailSignature(ctx context.Context, addressID id.ID, bodyHTML string) (MailSignatureView,
	error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailSignatureView{}, err
	}
	stored, err := store.PutSignature(ctx, membership, a.principal.WorkspaceID, addressID, bodyHTML)
	if err != nil {
		return MailSignatureView{}, mailErr(err)
	}
	return MailSignatureView{AddressID: addressID, BodyHTML: &stored}, nil
}

func (a *Authorized) DeleteMailSignature(ctx context.Context, addressID id.ID) error {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return err
	}
	return mailErr(store.DeleteSignature(ctx, membership, a.principal.WorkspaceID, addressID))
}

func (a *Authorized) MailSnippets(ctx context.Context) ([]MailSnippetView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return nil, err
	}
	snippets, err := store.ListSnippets(ctx, membership)
	if err != nil {
		return nil, mailErr(err)
	}
	views := make([]MailSnippetView, 0, len(snippets))
	for _, snippet := range snippets {
		views = append(views, mailSnippetView(snippet))
	}
	return views, nil
}

func (a *Authorized) CreateMailSnippet(ctx context.Context, name, bodyHTML string) (MailSnippetView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailSnippetView{}, err
	}
	snippet, err := store.CreateSnippet(ctx, membership, a.principal.WorkspaceID, name, bodyHTML)
	if err != nil {
		return MailSnippetView{}, mailErr(err)
	}
	return mailSnippetView(snippet), nil
}

func (a *Authorized) UpdateMailSnippet(ctx context.Context, snippetID id.ID, name, bodyHTML *string) (
	MailSnippetView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailSnippetView{}, err
	}
	snippet, err := store.UpdateSnippet(ctx, membership, snippetID, name, bodyHTML)
	if err != nil {
		return MailSnippetView{}, mailErr(err)
	}
	return mailSnippetView(snippet), nil
}

func (a *Authorized) DeleteMailSnippet(ctx context.Context, snippetID id.ID) error {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return err
	}
	return mailErr(store.DeleteSnippet(ctx, membership, snippetID))
}

func (a *Authorized) MailSettings(ctx context.Context) (MailSettingsView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailRead)
	if err != nil {
		return MailSettingsView{}, err
	}
	seconds, err := store.MemberSettings(ctx, membership)
	if err != nil {
		return MailSettingsView{}, mailErr(err)
	}
	return MailSettingsView{UndoSendSeconds: seconds}, nil
}

func (a *Authorized) PutMailSettings(ctx context.Context, undoSendSeconds int64) (MailSettingsView, error) {
	store, membership, err := a.mailMember(ctx, apitokens.MailWrite)
	if err != nil {
		return MailSettingsView{}, err
	}
	seconds, err := store.PutMemberSettings(ctx, membership, undoSendSeconds)
	if err != nil {
		return MailSettingsView{}, mailErr(err)
	}
	return MailSettingsView{UndoSendSeconds: seconds}, nil
}

// MailVacation: the owner of a personal mailbox and the members of a shared one read its vacation reply.
func (a *Authorized) MailVacation(ctx context.Context, mailboxID id.ID) (MailVacationView, error) {
	store, err := a.mail(ctx, apitokens.MailRead)
	if err != nil {
		return MailVacationView{}, err
	}
	vacation, err := store.Vacation(ctx, a.principal.WorkspaceID, a.principal.ActorID, mailboxID)
	if err != nil {
		return MailVacationView{}, mailErr(err)
	}
	return mailVacationView(vacation), nil
}

// PutMailVacation: the owner of a personal mailbox, or a member who manages mail for a shared one.
func (a *Authorized) PutMailVacation(ctx context.Context, mailboxID id.ID, change mailstore.VacationChange) (
	MailVacationView, error) {
	store, err := a.mail(ctx, apitokens.MailWrite)
	if err != nil {
		return MailVacationView{}, err
	}
	vacation, err := store.PutVacation(ctx, a.principal.WorkspaceID, a.principal.ActorID, mailboxID, change,
		timestamp.Now())
	if err != nil {
		return MailVacationView{}, mailErr(err)
	}
	return mailVacationView(vacation), nil
}

// MailRefusal is mail_refusal: what a mail refusal tells the client, its HTTP status, a stable code and a
// sentence, the same as the web app's mail routes.
func MailRefusal(e *mailstore.Error) (int, string, string) {
	switch e.Kind {
	case mailstore.KindForbidden:
		return 403, e.Code, mailroutes.Detail(e.Code)
	case mailstore.KindConflict:
		return 409, e.Code, mailroutes.Detail(e.Code)
	case mailstore.KindUnprocessable:
		return 422, e.Code, mailroutes.Detail(e.Code)
	case mailstore.KindNotReady:
		return 409, "send_not_ready", fmt.Sprintf("%s (reason: %s)", mailroutes.NotReadyDetail(e.Reason), e.Reason)
	case mailstore.KindInvalid:
		return 400, "invalid_request", "The value of `" + e.Field + "` is invalid."
	case mailstore.KindMessageTooLarge:
		return 422, "message_too_large", fmt.Sprintf("%s The message is %d bytes as sent; the send route takes %d.",
			mailroutes.Detail("message_too_large"), e.Size, e.Limit)
	case mailstore.KindDraftSending:
		return 409, "draft_sending",
			fmt.Sprintf("This draft is being sent (outbound %s). Cancel the send to change it.", e.OutboundID)
	case mailstore.KindQuotaExceeded:
		return 413, "storage_quota_exceeded", "The workspace is over its storage quota."
	case mailstore.KindRateLimited:
		return 429, "rate_limited", "Too many requests. Try again later."
	case mailstore.KindNotFound:
		return 404, "not_found", "The resource does not exist or this token cannot use it."
	}
	return 500, "internal_error", "An unexpected error occurred."
}
