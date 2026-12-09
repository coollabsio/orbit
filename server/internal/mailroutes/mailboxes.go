package mailroutes

// Mailboxes: list, create, get, rename, delete, suspend and resume, members, aliases,
// Create a mailbox for each member (preview, then create), and the vacation reply.

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	const base = "/api/v1/workspaces/{workspace_id}/mail/mailboxes"
	addRoutes(
		route{pattern: "GET " + base, handler: (*handlers).listMailboxes},
		route{pattern: "POST " + base, handler: (*handlers).createMailbox},
		route{pattern: "POST " + base + "/bulk-personal", handler: (*handlers).createPersonalMailboxes},
		route{pattern: "POST " + base + "/bulk-personal/preview", handler: (*handlers).previewPersonalMailboxes},
		route{pattern: "GET " + base + "/{mailbox_id}", handler: (*handlers).getMailbox},
		route{pattern: "PATCH " + base + "/{mailbox_id}", handler: (*handlers).updateMailbox},
		route{pattern: "DELETE " + base + "/{mailbox_id}", handler: (*handlers).deleteMailbox},
		route{pattern: "GET " + base + "/{mailbox_id}/vacation", handler: (*handlers).getMailboxVacation},
		route{pattern: "PUT " + base + "/{mailbox_id}/vacation", handler: (*handlers).putMailboxVacation},
		route{pattern: "PUT " + base + "/{mailbox_id}/status", handler: (*handlers).setMailboxStatus},
		route{pattern: "POST " + base + "/{mailbox_id}/members", handler: (*handlers).addMailboxMember},
		route{pattern: "DELETE " + base + "/{mailbox_id}/members/{membership_id}",
			handler: (*handlers).removeMailboxMember},
		route{pattern: "POST " + base + "/{mailbox_id}/addresses", handler: (*handlers).addMailboxAlias},
		route{pattern: "PATCH " + base + "/{mailbox_id}/addresses/{address_id}",
			handler: (*handlers).updateMailboxAddress},
		route{pattern: "DELETE " + base + "/{mailbox_id}/addresses/{address_id}",
			handler: (*handlers).removeMailboxAddress},
	)
}

// mailboxAddress is MailboxAddress.
type mailboxAddress struct {
	ID         id.ID                 `json:"id"`
	DomainID   id.ID                 `json:"domain_id"`
	LocalPart  string                `json:"local_part"`
	Address    string                `json:"address"`
	Kind       mailstore.AddressKind `json:"kind"`
	SenderName *string               `json:"sender_name"`
}

// mailMailbox is MailMailbox: a mailbox with its addresses (primary first) and members.
type mailMailbox struct {
	ID                id.ID                   `json:"id"`
	Kind              mailstore.MailboxKind   `json:"kind"`
	Name              string                  `json:"name"`
	OwnerMembershipID *id.ID                  `json:"owner_membership_id"`
	Status            mailstore.MailboxStatus `json:"status"`
	Addresses         []mailboxAddress        `json:"addresses"`
	MemberIDs         []id.ID                 `json:"member_ids"`
	CreatedAt         timestamp.Millis        `json:"created_at"`
	UpdatedAt         timestamp.Millis        `json:"updated_at"`
}

func mailboxView(mailbox *mailstore.Mailbox) mailMailbox {
	addresses := []mailboxAddress{}
	for index := range mailbox.Addresses {
		address := &mailbox.Addresses[index]
		addresses = append(addresses, mailboxAddress{ID: address.ID, DomainID: address.DomainID,
			LocalPart: address.LocalPart, Address: address.Address(), Kind: address.Kind,
			SenderName: address.SenderName})
	}
	members := mailbox.MemberIDs
	if members == nil {
		members = []id.ID{}
	}
	return mailMailbox{ID: mailbox.ID, Kind: mailbox.Kind, Name: mailbox.Name,
		OwnerMembershipID: mailbox.OwnerMembershipID, Status: mailbox.Status, Addresses: addresses,
		MemberIDs: members, CreatedAt: mailbox.CreatedAt, UpdatedAt: mailbox.UpdatedAt}
}

type createMailboxBody struct {
	Kind              mailstore.MailboxKind `json:"kind"`
	Name              string                `json:"name"`
	DomainID          string                `json:"domain_id"`
	LocalPart         string                `json:"local_part"`
	OwnerMembershipID *string               `json:"owner_membership_id"`
	MemberIDs         []string              `json:"member_ids" default:""`
}

type updateMailboxBody struct {
	Name string `json:"name"`
}

type mailboxStatusBody struct {
	Status mailstore.MailboxStatus `json:"status"`
}

type mailboxMemberBody struct {
	MembershipID string `json:"membership_id"`
}

type mailboxAliasBody struct {
	DomainID   string  `json:"domain_id"`
	LocalPart  string  `json:"local_part"`
	SenderName *string `json:"sender_name"`
}

type mailboxAddressBody struct {
	SenderName *string `json:"sender_name"`
}

type previewPersonalMailboxesBody struct {
	DomainID string                `json:"domain_id"`
	Pattern  mailstore.NamePattern `json:"pattern"`
}

// personalMailboxOverride is PersonalMailboxOverride: a nested struct, so its required fields are checked here
// (a missing one is a 400).
type personalMailboxOverride struct {
	MembershipID string
	LocalPart    string
}

func (o *personalMailboxOverride) UnmarshalJSON(data []byte) error {
	var raw struct {
		MembershipID *string `json:"membership_id"`
		LocalPart    *string `json:"local_part"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	if raw.MembershipID == nil || raw.LocalPart == nil {
		return errors.New("missing field")
	}
	o.MembershipID, o.LocalPart = *raw.MembershipID, *raw.LocalPart
	return nil
}

type createPersonalMailboxesBody struct {
	DomainID  string                    `json:"domain_id"`
	Pattern   mailstore.NamePattern     `json:"pattern"`
	Overrides []personalMailboxOverride `json:"overrides" default:""`
}

type personalMailboxesResult struct {
	Created   []mailMailbox        `json:"created"`
	Conflicts []mailstore.Proposal `json:"conflicts"`
}

// enterMailbox is Call::enter, then the mailbox id of the path.
func (h *handlers) enterMailbox(c *httpx.Ctx) (*call, id.ID, error) {
	call, err := h.enter(c)
	if err != nil {
		return nil, id.ID{}, err
	}
	mailboxID, err := pathID(c, "mailbox_id")
	if err != nil {
		return nil, id.ID{}, err
	}
	return call, mailboxID, nil
}

func okMailbox(c *httpx.Ctx, mailbox *mailstore.Mailbox, err error) error {
	if err != nil {
		return problem(err)
	}
	return c.OK(mailboxView(mailbox))
}

// listMailboxes: owners and admins get every mailbox of the workspace, other members their mailboxes.
func (h *handlers) listMailboxes(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	mailboxes, err := h.Mail.ListMailboxes(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	views := []mailMailbox{}
	for index := range mailboxes {
		views = append(views, mailboxView(&mailboxes[index]))
	}
	return c.OK(views)
}

// createMailbox creates a personal or shared mailbox with its primary address.
func (h *handlers) createMailbox(c *httpx.Ctx) error {
	var body createMailboxBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	domainID, err := bodyID(body.DomainID, "domain_id")
	if err != nil {
		return err
	}
	owner, err := optionalBodyID(body.OwnerMembershipID, "owner_membership_id")
	if err != nil {
		return err
	}
	members := []id.ID{}
	for _, member := range body.MemberIDs {
		parsed, err := bodyID(member, "member_ids")
		if err != nil {
			return err
		}
		members = append(members, parsed)
	}
	mailbox, err := h.Mail.CreateMailbox(c.Context(), call.WorkspaceID, call.ActorID, mailstore.NewMailbox{
		Kind: body.Kind, Name: body.Name, DomainID: domainID, LocalPart: body.LocalPart, OwnerMembershipID: owner,
		MemberIDs: members}, call.RequestID)
	if err != nil {
		return problem(err)
	}
	return c.Created(mailboxView(mailbox))
}

// getMailbox is a mailbox, for its members and for owners and admins.
func (h *handlers) getMailbox(c *httpx.Ctx) error {
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.GetMailbox(c.Context(), call.WorkspaceID, call.ActorID, mailboxID)
	return okMailbox(c, mailbox, err)
}

// updateMailbox renames a mailbox.
func (h *handlers) updateMailbox(c *httpx.Ctx) error {
	var body updateMailboxBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.UpdateMailbox(c.Context(), call.WorkspaceID, call.ActorID, mailboxID, body.Name,
		call.RequestID)
	return okMailbox(c, mailbox, err)
}

// deleteMailbox deletes a mailbox with its addresses and threads.
func (h *handlers) deleteMailbox(c *httpx.Ctx) error {
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteMailbox(c.Context(), call.WorkspaceID, call.ActorID, mailboxID,
		call.RequestID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// setMailboxStatus suspends a mailbox (its mail is refused) or resumes it.
func (h *handlers) setMailboxStatus(c *httpx.Ctx) error {
	var body mailboxStatusBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.SetMailboxStatus(c.Context(), call.WorkspaceID, call.ActorID, mailboxID, body.Status,
		call.RequestID)
	return okMailbox(c, mailbox, err)
}

// addMailboxMember adds a member to a shared mailbox.
func (h *handlers) addMailboxMember(c *httpx.Ctx) error {
	var body mailboxMemberBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	membershipID, err := bodyID(body.MembershipID, "membership_id")
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.AddMember(c.Context(), call.WorkspaceID, call.ActorID, mailboxID, membershipID,
		call.RequestID)
	return okMailbox(c, mailbox, err)
}

// removeMailboxMember removes a member from a shared mailbox.
func (h *handlers) removeMailboxMember(c *httpx.Ctx) error {
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	membershipID, err := pathID(c, "membership_id")
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.RemoveMember(c.Context(), call.WorkspaceID, call.ActorID, mailboxID, membershipID,
		call.RequestID)
	return okMailbox(c, mailbox, err)
}

// addMailboxAlias adds an alias on any domain of the workspace (201).
func (h *handlers) addMailboxAlias(c *httpx.Ctx) error {
	var body mailboxAliasBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	domainID, err := bodyID(body.DomainID, "domain_id")
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.AddAlias(c.Context(), call.WorkspaceID, call.ActorID, mailboxID, domainID, body.LocalPart,
		body.SenderName, call.RequestID)
	if err != nil {
		return problem(err)
	}
	return c.Created(mailboxView(mailbox))
}

// updateMailboxAddress sets the sender name of one address.
func (h *handlers) updateMailboxAddress(c *httpx.Ctx) error {
	var body mailboxAddressBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	addressID, err := pathID(c, "address_id")
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.SetAddressSenderName(c.Context(), call.WorkspaceID, call.ActorID, mailboxID, addressID,
		body.SenderName, call.RequestID)
	return okMailbox(c, mailbox, err)
}

// removeMailboxAddress removes an alias. The primary address stays.
func (h *handlers) removeMailboxAddress(c *httpx.Ctx) error {
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	addressID, err := pathID(c, "address_id")
	if err != nil {
		return err
	}
	mailbox, err := h.Mail.RemoveAddress(c.Context(), call.WorkspaceID, call.ActorID, mailboxID, addressID,
		call.RequestID)
	return okMailbox(c, mailbox, err)
}

// previewPersonalMailboxes is the personal mailboxes a pattern gives the members without one. Nothing is written.
func (h *handlers) previewPersonalMailboxes(c *httpx.Ctx) error {
	var body previewPersonalMailboxesBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	domainID, err := bodyID(body.DomainID, "domain_id")
	if err != nil {
		return err
	}
	proposals, err := h.Mail.PreviewBulkPersonal(c.Context(), call.WorkspaceID, call.ActorID, domainID, body.Pattern)
	if err != nil {
		return problem(err)
	}
	return c.OK(proposals)
}

// createPersonalMailboxes creates the proposals of the preview with the admin's edits. Conflicting ones are
// returned and not created.
func (h *handlers) createPersonalMailboxes(c *httpx.Ctx) error {
	var body createPersonalMailboxesBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	domainID, err := bodyID(body.DomainID, "domain_id")
	if err != nil {
		return err
	}
	overrides := []mailstore.MailboxOverride{}
	for _, entry := range body.Overrides {
		membershipID, err := bodyID(entry.MembershipID, "overrides")
		if err != nil {
			return err
		}
		overrides = append(overrides, mailstore.MailboxOverride{MembershipID: membershipID, LocalPart: entry.LocalPart})
	}
	result, err := h.Mail.BulkPersonal(c.Context(), call.WorkspaceID, call.ActorID, domainID, body.Pattern, overrides,
		call.RequestID)
	if err != nil {
		return problem(err)
	}
	created := []mailMailbox{}
	for index := range result.Created {
		created = append(created, mailboxView(&result.Created[index]))
	}
	conflicts := result.Conflicts
	if conflicts == nil {
		conflicts = []mailstore.Proposal{}
	}
	return c.OK(personalMailboxesResult{Created: created, Conflicts: conflicts})
}

// mailVacation is MailVacation.
type mailVacation struct {
	Enabled      bool              `json:"enabled"`
	StartsAt     *timestamp.Millis `json:"starts_at"`
	EndsAt       *timestamp.Millis `json:"ends_at"`
	Subject      string            `json:"subject"`
	BodyHTML     string            `json:"body_html"`
	ContactsOnly bool              `json:"contacts_only"`
	Timezone     string            `json:"timezone"`
}

func vacationView(vacation *mailstore.Vacation) mailVacation {
	return mailVacation{Enabled: vacation.Enabled, StartsAt: vacation.StartsAt, EndsAt: vacation.EndsAt,
		Subject: vacation.Subject, BodyHTML: vacation.BodyHTML, ContactsOnly: vacation.ContactsOnly,
		Timezone: vacation.Timezone}
}

type putMailVacationBody struct {
	Enabled      bool    `json:"enabled"`
	StartsAt     *string `json:"starts_at"`
	EndsAt       *string `json:"ends_at"`
	Subject      string  `json:"subject" default:""`
	BodyHTML     string  `json:"body_html" default:""`
	ContactsOnly bool    `json:"contacts_only" default:""`
}

// getMailboxVacation is the vacation reply of a mailbox: the owner of a personal mailbox, and the members of a
// shared one, read it.
func (h *handlers) getMailboxVacation(c *httpx.Ctx) error {
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	vacation, err := h.Mail.Vacation(c.Context(), call.WorkspaceID, call.ActorID, mailboxID)
	if err != nil {
		return problem(err)
	}
	return c.OK(vacationView(vacation))
}

// putMailboxVacation sets the vacation reply: the owner of a personal mailbox, or a member with mail.manage for a
// shared one.
func (h *handlers) putMailboxVacation(c *httpx.Ctx) error {
	var body putMailVacationBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, mailboxID, err := h.enterMailbox(c)
	if err != nil {
		return err
	}
	vacation, err := h.Mail.PutVacation(c.Context(), call.WorkspaceID, call.ActorID, mailboxID,
		mailstore.VacationChange{Enabled: body.Enabled, StartsAt: body.StartsAt, EndsAt: body.EndsAt,
			Subject: body.Subject, BodyHTML: body.BodyHTML, ContactsOnly: body.ContactsOnly}, timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(vacationView(vacation))
}
