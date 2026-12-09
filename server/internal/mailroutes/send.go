package mailroutes

// Send, undo and the Scheduled and Outbox lists (spec §5.3, §7). Another member's
// draft or message is mail_not_found.

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/drafts/{draft_id}/send",
			handler: (*handlers).sendMailDraft},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/outbound/{outbound_id}/cancel",
			handler: (*handlers).cancelMailOutbound},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/outbound", handler: (*handlers).listMailOutbound},
	)
}

// MailOutbound is a sent message waiting, going or gone.
type MailOutbound struct {
	ID id.ID `json:"id"`
	// `held`, `cancelled`, `released` or `done`.
	Status string `json:"status"`
	// When the message goes (the end of the undo time, or the scheduled time).
	ReleaseAt timestamp.Millis `json:"release_at"`
	Scheduled bool             `json:"scheduled"`
	// Why a held message waits beyond its time: `rate_limit`.
	HoldReason *string `json:"hold_reason"`
}

func outboundView(outbound mailstore.Outbound) MailOutbound {
	return MailOutbound{ID: outbound.ID, Status: outbound.Status, ReleaseAt: outbound.ReleaseAt,
		Scheduled: outbound.Scheduled, HoldReason: outbound.HoldReason}
}

// MailOutboundItem is a row of the Scheduled and Outbox lists: MailOutbound's fields (flattened into the JSON), then its own.
type MailOutboundItem struct {
	MailOutbound
	MailboxID id.ID    `json:"mailbox_id"`
	DraftID   *id.ID   `json:"draft_id"`
	Subject   string   `json:"subject"`
	To        []string `json:"to"`
}

func itemView(item mailstore.OutboundItem) MailOutboundItem {
	return MailOutboundItem{MailOutbound: outboundView(item.Outbound), MailboxID: item.MailboxID,
		DraftID: item.DraftID, Subject: item.Subject, To: item.To}
}

type sendMailDraftBody struct {
	// Send at this time instead of after the undo time. Must be in the future.
	ScheduledAt *timestamp.Millis `json:"scheduled_at"`
}

type listMailOutboundQuery struct {
	// `scheduled` or `outbox`.
	View string `json:"view"`
	// Only the messages sent from this mailbox.
	MailboxID *string `json:"mailbox_id"`
}

// sendMembership is the caller's membership in the workspace.
func (h *handlers) sendMembership(c *httpx.Ctx, call *call) (id.ID, error) {
	membershipID, err := h.Mail.MailMembership(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return id.ID{}, problem(err)
	}
	return membershipID, nil
}

// sendNow is the database clock.
func (h *handlers) sendNow(c *httpx.Ctx) (timestamp.Millis, error) {
	now, err := jobs.NewJobStore(h.Mail.Database()).DatabaseNow(c.Context())
	if err != nil {
		return 0, problem(err)
	}
	return now, nil
}

// sendMailDraft sends a draft: it is held for the member's undo time (or until scheduled_at) and goes then. A
// second call returns the same message. A message over a send limit waits in the Outbox.
func (h *handlers) sendMailDraft(c *httpx.Ctx) error {
	var body sendMailDraftBody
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
	membershipID, err := h.sendMembership(c, call)
	if err != nil {
		return err
	}
	now, err := h.sendNow(c)
	if err != nil {
		return err
	}
	sent, err := h.Mail.SendDraft(c.Context(), membershipID, draftID, body.ScheduledAt, now)
	if err != nil {
		return problem(err)
	}
	return c.OK(outboundView(sent))
}

// cancelMailOutbound undoes a send or cancels a scheduled one before it goes, and returns the draft. A message
// that went already is a 409 already_sent.
func (h *handlers) cancelMailOutbound(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	outboundID, err := pathID(c, "outbound_id")
	if err != nil {
		return err
	}
	membershipID, err := h.sendMembership(c, call)
	if err != nil {
		return err
	}
	now, err := h.sendNow(c)
	if err != nil {
		return err
	}
	draft, err := h.Mail.CancelOutbound(c.Context(), membershipID, outboundID, now)
	if err != nil {
		return problem(err)
	}
	return c.OK(draftsView(draft))
}

// listMailOutbound is the caller's scheduled messages, or the Outbox (held for the undo time or a limit, and
// going).
func (h *handlers) listMailOutbound(c *httpx.Ctx) error {
	var query listMailOutboundQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	membershipID, err := h.sendMembership(c, call)
	if err != nil {
		return err
	}
	var view mailstore.OutboundView
	switch query.View {
	case "scheduled":
		view = mailstore.OutboundViewScheduled
	case "outbox":
		view = mailstore.OutboundViewOutbox
	default:
		return problem(mailstore.Invalid("view"))
	}
	var mailboxID *id.ID
	if query.MailboxID != nil {
		parsed, err := id.Parse(*query.MailboxID)
		if err != nil {
			return problem(mailstore.ErrNotFound)
		}
		mailboxID = &parsed
	}
	items, err := h.Mail.ListOutbound(c.Context(), membershipID, view, mailboxID)
	if err != nil {
		return problem(err)
	}
	views := make([]MailOutboundItem, 0, len(items))
	for _, item := range items {
		views = append(views, itemView(item))
	}
	return c.OK(views)
}
