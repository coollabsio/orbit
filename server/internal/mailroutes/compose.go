package mailroutes

// What composing needs from the member (spec §7): the addresses to send from, signatures, personal snippets and
// the undo-send delay. Everything is the caller's own.

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	const mail = "/api/v1/workspaces/{workspace_id}/mail"
	addRoutes(
		route{pattern: "GET " + mail + "/contacts", handler: (*handlers).searchMailContacts},
		route{pattern: "DELETE " + mail + "/contacts/{address}", handler: (*handlers).deleteMailContact},
		route{pattern: "GET " + mail + "/from-addresses", handler: (*handlers).listFromAddresses},
		route{pattern: "GET " + mail + "/signatures/{address_id}", handler: (*handlers).getMailSignature},
		route{pattern: "PUT " + mail + "/signatures/{address_id}", handler: (*handlers).putMailSignature},
		route{pattern: "DELETE " + mail + "/signatures/{address_id}", handler: (*handlers).deleteMailSignature},
		route{pattern: "GET " + mail + "/snippets", handler: (*handlers).listMailSnippets},
		route{pattern: "POST " + mail + "/snippets", handler: (*handlers).createMailSnippet},
		route{pattern: "PATCH " + mail + "/snippets/{snippet_id}", handler: (*handlers).updateMailSnippet},
		route{pattern: "DELETE " + mail + "/snippets/{snippet_id}", handler: (*handlers).deleteMailSnippet},
		route{pattern: "GET " + mail + "/settings/me", handler: (*handlers).getMailSettings},
		route{pattern: "PUT " + mail + "/settings/me", handler: (*handlers).putMailSettings},
	)
}

type MailFromAddress struct {
	AddressID id.ID  `json:"address_id"`
	MailboxID id.ID  `json:"mailbox_id"`
	Address   string `json:"address"`
	// The sender name on mail from this address: its own, else the mailbox name.
	DisplayName   string  `json:"display_name"`
	SignatureHTML *string `json:"signature_html"`
	// ready or not_ready.
	Ready string `json:"ready"`
	// Why it is not_ready: domain_unverified, inbound_not_live, dkim_inactive, no_route or mailbox_suspended.
	NotReadyReason *string `json:"not_ready_reason"`
	// The largest message, in bytes as sent, the route of this address's domain takes; null without a route.
	MaxMessageBytes *int64 `json:"max_message_bytes"`
}

func fromView(address mailstore.FromAddress) MailFromAddress {
	view := MailFromAddress{AddressID: address.AddressID, MailboxID: address.MailboxID, Address: address.Address,
		DisplayName: address.DisplayName, SignatureHTML: address.SignatureHTML, Ready: "ready",
		MaxMessageBytes: address.MaxMessageBytes}
	if !address.Ready.IsReady() {
		reason := address.Ready.Reason.AsStr()
		view.Ready, view.NotReadyReason = "not_ready", &reason
	}
	return view
}

type fromAddressQuery struct {
	// A reply or a forward: only the addresses of this thread's mailbox.
	ThreadID *string `json:"thread_id"`
}

// composeMembership is the caller's membership in the workspace (mail_membership).
func (h *handlers) composeMembership(c *httpx.Ctx) (*call, id.ID, error) {
	call, err := h.enter(c)
	if err != nil {
		return nil, id.ID{}, err
	}
	membership, err := h.Mail.MailMembership(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return nil, id.ID{}, problem(err)
	}
	return call, membership, nil
}

// listFromAddresses: the addresses the caller can send as. For a new message, every one; with thread_id, only
// those of the thread's mailbox.
func (h *handlers) listFromAddresses(c *httpx.Ctx) error {
	var query fromAddressQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, membership, err := h.composeMembership(c)
	if err != nil {
		return err
	}
	var mailbox *id.ID
	if query.ThreadID != nil {
		thread, err := id.Parse(*query.ThreadID)
		if err != nil {
			return problem(mailstore.ErrNotFound)
		}
		found, err := h.Mail.ThreadMailbox(c.Context(), call.WorkspaceID, membership, thread)
		if err != nil {
			return problem(err)
		}
		mailbox = &found
	}
	addresses, err := h.Mail.FromAddresses(c.Context(), membership, call.WorkspaceID, mailbox)
	if err != nil {
		return problem(err)
	}
	views := make([]MailFromAddress, 0, len(addresses))
	for _, address := range addresses {
		views = append(views, fromView(address))
	}
	return c.OK(views)
}

type MailSignature struct {
	AddressID id.ID `json:"address_id"`
	// null when there is no signature.
	BodyHTML *string `json:"body_html"`
}

type putMailSignatureBody struct {
	// Sanitized on save; up to 20,000 bytes.
	BodyHTML string `json:"body_html"`
}

// signatureCall is the call, the address id of the path and the caller's membership.
func (h *handlers) signatureCall(c *httpx.Ctx) (*call, id.ID, id.ID, error) {
	call, err := h.enter(c)
	if err != nil {
		return nil, id.ID{}, id.ID{}, err
	}
	addressID, err := pathID(c, "address_id")
	if err != nil {
		return nil, id.ID{}, id.ID{}, err
	}
	membership, err := h.Mail.MailMembership(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return nil, id.ID{}, id.ID{}, problem(err)
	}
	return call, addressID, membership, nil
}

// getMailSignature: the caller's signature for an address they can send as.
func (h *handlers) getMailSignature(c *httpx.Ctx) error {
	call, addressID, membership, err := h.signatureCall(c)
	if err != nil {
		return err
	}
	body, err := h.Mail.Signature(c.Context(), membership, call.WorkspaceID, addressID)
	if err != nil {
		return problem(err)
	}
	return c.OK(MailSignature{AddressID: addressID, BodyHTML: body})
}

// putMailSignature sets the caller's signature for an address they can send as.
func (h *handlers) putMailSignature(c *httpx.Ctx) error {
	var body putMailSignatureBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, addressID, membership, err := h.signatureCall(c)
	if err != nil {
		return err
	}
	stored, err := h.Mail.PutSignature(c.Context(), membership, call.WorkspaceID, addressID, body.BodyHTML)
	if err != nil {
		return problem(err)
	}
	return c.OK(MailSignature{AddressID: addressID, BodyHTML: &stored})
}

// deleteMailSignature removes the caller's signature for an address.
func (h *handlers) deleteMailSignature(c *httpx.Ctx) error {
	call, addressID, membership, err := h.signatureCall(c)
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteSignature(c.Context(), membership, call.WorkspaceID, addressID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

type MailSnippet struct {
	ID        id.ID            `json:"id"`
	Name      string           `json:"name"`
	BodyHTML  string           `json:"body_html"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

func snippetView(snippet mailstore.Snippet) MailSnippet {
	return MailSnippet{ID: snippet.ID, Name: snippet.Name, BodyHTML: snippet.BodyHTML, CreatedAt: snippet.CreatedAt,
		UpdatedAt: snippet.UpdatedAt}
}

type createMailSnippetBody struct {
	// 1 to 80 characters.
	Name string `json:"name"`
	// Sanitized on save; up to 100,000 bytes.
	BodyHTML string `json:"body_html" default:""`
}

type updateMailSnippetBody struct {
	Name     *string `json:"name"`
	BodyHTML *string `json:"body_html"`
}

// listMailSnippets: the caller's snippets by name.
func (h *handlers) listMailSnippets(c *httpx.Ctx) error {
	_, membership, err := h.composeMembership(c)
	if err != nil {
		return err
	}
	snippets, err := h.Mail.ListSnippets(c.Context(), membership)
	if err != nil {
		return problem(err)
	}
	views := make([]MailSnippet, 0, len(snippets))
	for _, snippet := range snippets {
		views = append(views, snippetView(snippet))
	}
	return c.OK(views)
}

func (h *handlers) createMailSnippet(c *httpx.Ctx) error {
	var body createMailSnippetBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, membership, err := h.composeMembership(c)
	if err != nil {
		return err
	}
	snippet, err := h.Mail.CreateSnippet(c.Context(), membership, call.WorkspaceID, body.Name, body.BodyHTML)
	if err != nil {
		return problem(err)
	}
	return c.Created(snippetView(snippet))
}

// snippetCall is the snippet id of the path and the caller's membership.
func (h *handlers) snippetCall(c *httpx.Ctx) (id.ID, id.ID, error) {
	call, err := h.enter(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	snippetID, err := pathID(c, "snippet_id")
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	membership, err := h.Mail.MailMembership(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return id.ID{}, id.ID{}, problem(err)
	}
	return snippetID, membership, nil
}

// updateMailSnippet changes a snippet of the caller; absent fields keep their value.
func (h *handlers) updateMailSnippet(c *httpx.Ctx) error {
	var body updateMailSnippetBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	snippetID, membership, err := h.snippetCall(c)
	if err != nil {
		return err
	}
	snippet, err := h.Mail.UpdateSnippet(c.Context(), membership, snippetID, body.Name, body.BodyHTML)
	if err != nil {
		return problem(err)
	}
	return c.OK(snippetView(snippet))
}

func (h *handlers) deleteMailSnippet(c *httpx.Ctx) error {
	snippetID, membership, err := h.snippetCall(c)
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteSnippet(c.Context(), membership, snippetID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

type MailMemberSettings struct {
	// 0, 5, 10, 20 or 30; default 10.
	UndoSendSeconds int64 `json:"undo_send_seconds"`
}

type putMailSettingsBody struct {
	// 0, 5, 10, 20 or 30.
	UndoSendSeconds int64 `json:"undo_send_seconds"`
}

// getMailSettings: the caller's mail settings.
func (h *handlers) getMailSettings(c *httpx.Ctx) error {
	_, membership, err := h.composeMembership(c)
	if err != nil {
		return err
	}
	seconds, err := h.Mail.MemberSettings(c.Context(), membership)
	if err != nil {
		return problem(err)
	}
	return c.OK(MailMemberSettings{UndoSendSeconds: seconds})
}

// putMailSettings sets the caller's mail settings.
func (h *handlers) putMailSettings(c *httpx.Ctx) error {
	var body putMailSettingsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	_, membership, err := h.composeMembership(c)
	if err != nil {
		return err
	}
	seconds, err := h.Mail.PutMemberSettings(c.Context(), membership, body.UndoSendSeconds)
	if err != nil {
		return problem(err)
	}
	return c.OK(MailMemberSettings{UndoSendSeconds: seconds})
}

type contactQuery struct {
	// Part of a name or an address, any case. Empty: the members.
	Q *string `json:"q"`
}

type MailContact struct {
	Address string  `json:"address"`
	Name    *string `json:"name"`
	// member, contact or seen.
	Kind mailstore.ContactKind `json:"kind"`
}

// searchMailContacts: address suggestions for the composer (at most 8): workspace members first, then the people
// the caller wrote to by how often and how lately, then senders of mail in the caller's own mailboxes.
func (h *handlers) searchMailContacts(c *httpx.Ctx) error {
	var query contactQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, membership, err := h.composeMembership(c)
	if err != nil {
		return err
	}
	q := ""
	if query.Q != nil {
		q = *query.Q
	}
	hits, err := h.Mail.SearchContacts(c.Context(), call.WorkspaceID, membership, q, mailstore.ContactLimit,
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	contacts := make([]MailContact, 0, len(hits))
	for _, hit := range hits {
		contacts = append(contacts, MailContact{Address: hit.Address, Name: hit.Name, Kind: hit.Kind})
	}
	return c.OK(contacts)
}

// deleteMailContact removes an address from the caller's contacts and suggestions.
func (h *handlers) deleteMailContact(c *httpx.Ctx) error {
	call, membership, err := h.composeMembership(c)
	if err != nil {
		return err
	}
	if err := h.Mail.HideContact(c.Context(), call.WorkspaceID, membership, c.Path("address"),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}
