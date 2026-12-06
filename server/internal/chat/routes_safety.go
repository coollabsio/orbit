package chat

// routes_safety.go: reports of chat messages and the caller's blocked people (App Store
// guideline 1.2).

import (
	"context"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		const ws = "/api/v1/workspaces/{workspace_id}"
		r.Handle("POST "+ws+"/chat/messages/{message_id}/report", h.reportMessage)
		r.Handle("GET "+ws+"/chat/reports", h.listReports)
		r.Handle("DELETE "+ws+"/chat/reports/{report_id}/message", h.deleteReportedMessage)
		r.Handle("GET /api/v1/chat/blocks", h.listBlocks)
		r.Handle("PUT /api/v1/chat/blocks/{user_id}", h.blockUser)
		r.Handle("DELETE /api/v1/chat/blocks/{user_id}", h.unblockUser)
	})
}

type reportBody struct {
	Reason ReportReason `json:"reason"`
	// At most 500 characters.
	Note string `json:"note" default:""`
}

// reportMessage reports a message that the caller can read and did not send. Workspace owners and admins get an
// inbox notification, and the installation admins an email when a mail server is set. Reporting a message again
// returns the first report.
func (h *routes) reportMessage(c *httpx.Ctx) error {
	var body reportBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	written, _, err := publish(c.Context(), h, k.workspaceID, k.actorID,
		func(ctx context.Context) (*Written[reportResult], error) {
			return h.store.ReportMessage(ctx, k.workspaceID, k.actorID, messageID, body.Reason, body.Note)
		})
	if err != nil {
		return problem(err)
	}
	if written.Value.Created {
		h.emailAdmins(c.Context(), &written.Value.Report)
	}
	return c.OK(written.Value.Report)
}

// emailAdmins: the email is a courtesy on top of the inbox; a failure is logged, the report stays.
func (h *routes) emailAdmins(ctx context.Context, report *ChatReportRecord) {
	m := h.services.Mailer
	if m == nil {
		return
	}
	enabled, err := m.Enabled(ctx)
	if err != nil {
		slog.Warn("mail settings for a chat report", "error", err.Error())
		return
	}
	if !enabled {
		return
	}
	mail, err := h.store.ReportMail(ctx, report.WorkspaceID)
	if err != nil {
		slog.Warn("recipients of a chat report email", "error", err.Error())
		return
	}
	url := m.Link("/settings/reports")
	for _, email := range mail.Emails {
		m.SendLater(mailer.ChatReport(email, mail.WorkspaceName, string(report.Reason), report.Body, url))
	}
}

// listReports is the workspace's reports, newest first (at most 200). Only workspace owners and admins.
func (h *routes) listReports(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	reports, err := h.store.ListReports(c.Context(), k.workspaceID, k.actorID)
	return read(c, reports, err)
}

// deleteReportedMessage deletes the reported message, also in a conversation that the caller cannot read. Only
// workspace owners and admins. A message that is gone already changes nothing.
func (h *routes) deleteReportedMessage(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	reportID, err := pathID(c, "report_id")
	if err != nil {
		return err
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.DeleteReportedMessage(ctx, k.workspaceID, k.actorID, reportID)
	})
}

// sessionUser is the caller's session, for the calls that belong to no workspace.
func (h *routes) sessionUser(c *httpx.Ctx) (id.ID, error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, err
	}
	return s.User.ID, nil
}

// listBlocks is the people the caller blocked, newest first. Chat hides their messages for the caller.
func (h *routes) listBlocks(c *httpx.Ctx) error {
	userID, err := h.sessionUser(c)
	if err != nil {
		return err
	}
	blocks, err := h.store.ListBlocks(c.Context(), userID)
	return read(c, blocks, err)
}

// blockUser blocks a person who shares a workspace with the caller: chat hides their messages for the caller, and
// they cannot open or write a DM with the caller. Blocking again changes nothing.
func (h *routes) blockUser(c *httpx.Ctx) error {
	userID, err := h.sessionUser(c)
	if err != nil {
		return err
	}
	targetID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	if err := h.store.BlockUser(c.Context(), userID, targetID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// unblockUser removes a block. Removing one that does not exist changes nothing.
func (h *routes) unblockUser(c *httpx.Ctx) error {
	userID, err := h.sessionUser(c)
	if err != nil {
		return err
	}
	targetID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	if err := h.store.UnblockUser(c.Context(), userID, targetID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}
