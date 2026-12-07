package mailroutes

// The suppression list (managers) and Retry of a recipient that was not delivered (spec §5.7).

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/outbound/{outbound_id}/recipients/{recipient_id}/retry",
			handler: (*handlers).retryMailRecipient},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/suppressions",
			handler: (*handlers).listMailSuppressions},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/suppressions",
			handler: (*handlers).addMailSuppression},
		route{pattern: "DELETE /api/v1/workspaces/{workspace_id}/mail/suppressions/{address}",
			handler: (*handlers).deleteMailSuppression},
	)
}

// mailSuppression is MailSuppression.
type mailSuppression struct {
	// Lower case.
	Address string `json:"address"`
	// hard_bounce, complaint or manual.
	Reason string `json:"reason"`
	// The bounce's response or the complaint.
	Detail *string `json:"detail"`
	// The sent recipient that bounced.
	RecipientID *id.ID           `json:"recipient_id"`
	CreatedAt   timestamp.Millis `json:"created_at"`
}

func suppressionView(entry mailstore.Suppression) mailSuppression {
	return mailSuppression{Address: entry.Address, Reason: entry.Reason.AsStr(), Detail: entry.Detail,
		RecipientID: entry.RecipientID, CreatedAt: entry.CreatedAt}
}

type mailSuppressionPage struct {
	Items  []mailSuppression `json:"items"`
	Cursor *string           `json:"cursor"`
}

type listMailSuppressionsQuery struct {
	Q      *string `json:"q"`
	Cursor *string `json:"cursor"`
}

// listMailSuppressions is the workspace's suppression list, newest first (owners and admins).
func (h *handlers) listMailSuppressions(c *httpx.Ctx) error {
	var query listMailSuppressionsQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	page, err := h.Mail.ListSuppressions(c.Context(), call.WorkspaceID, call.ActorID, query.Q, query.Cursor)
	if err != nil {
		return problem(err)
	}
	view := mailSuppressionPage{Items: []mailSuppression{}, Cursor: page.Cursor}
	for _, entry := range page.Items {
		view.Items = append(view.Items, suppressionView(entry))
	}
	return c.OK(view)
}

type addMailSuppressionRequest struct {
	Address string  `json:"address"`
	Detail  *string `json:"detail"`
}

// addMailSuppression puts an address on the suppression list by hand (owners and admins); Orbit skips it when it
// sends. A 409 suppression_exists when it is on the list already.
func (h *handlers) addMailSuppression(c *httpx.Ctx) error {
	var body addMailSuppressionRequest
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	entry, err := h.Mail.AddManualSuppression(c.Context(), call.WorkspaceID, call.ActorID, body.Address, body.Detail,
		call.RequestID, now)
	if err != nil {
		return problem(err)
	}
	return c.Created(suppressionView(entry))
}

// deleteMailSuppression removes an address from the suppression list (owners and admins); mail to it goes again.
func (h *handlers) deleteMailSuppression(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	if err := h.Mail.RemoveSuppression(c.Context(), call.WorkspaceID, call.ActorID, c.Path("address"),
		call.RequestID, now); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// retryMailRecipient is Retry of a recipient that was not delivered (bounced or suppressed), by the message's
// author or a member of its mailbox: the address leaves the suppression list and the recipient is sent again.
func (h *handlers) retryMailRecipient(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	outboundID, err := pathID(c, "outbound_id")
	if err != nil {
		return err
	}
	recipientID, err := pathID(c, "recipient_id")
	if err != nil {
		return err
	}
	membership, err := h.Mail.MailMembership(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	status, err := h.Mail.RetryRecipient(c.Context(), call.WorkspaceID, membership, outboundID, recipientID,
		call.RequestID, now)
	if err != nil {
		return problem(err)
	}
	return c.OK(mailstore.NewMailOutboundRecipient(status))
}
