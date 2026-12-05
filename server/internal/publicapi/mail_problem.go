package publicapi

// mail_problem.go: a mail refusal
// keeps the status, code and text of the web app's mail routes.

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailroutes"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// mailProblem maps a tokenapi mail error; ok is false for another error.
func mailProblem(err error) (error, bool) {
	var refusal *tokenapi.MailError
	if !errors.As(err, &refusal) {
		return nil, false
	}
	return mailRefusalProblem(refusal.Err), true
}

// mailRefusalProblem is mail_problem for one MailError. The title is the status's canonical reason.
func mailRefusalProblem(e *mailstore.Error) *httpx.Error {
	switch e.Kind {
	case mailstore.KindForbidden:
		return newProblem(http.StatusForbidden, e.Code, "Forbidden", mailroutes.Detail(e.Code))
	case mailstore.KindConflict:
		return newProblem(http.StatusConflict, e.Code, "Conflict", mailroutes.Detail(e.Code))
	case mailstore.KindUnprocessable:
		return newProblem(http.StatusUnprocessableEntity, e.Code, "Unprocessable Entity", mailroutes.Detail(e.Code))
	case mailstore.KindNotReady:
		return newProblem(http.StatusConflict, "send_not_ready", "Conflict",
			fmt.Sprintf("%s (reason: %s)", mailroutes.NotReadyDetail(e.Reason), e.Reason))
	case mailstore.KindInvalid:
		return validation(e.Field, "The value is invalid.")
	case mailstore.KindMessageTooLarge:
		return newProblem(http.StatusUnprocessableEntity, "message_too_large", "Unprocessable Entity",
			fmt.Sprintf("%s The message is %d bytes as sent; the send route takes %d.",
				mailroutes.Detail("message_too_large"), e.Size, e.Limit))
	case mailstore.KindDraftSending:
		return newProblem(http.StatusConflict, "draft_sending", "Conflict",
			fmt.Sprintf("This draft is being sent (outbound %s). Cancel the send to change it.", e.OutboundID))
	case mailstore.KindQuotaExceeded:
		return newProblem(http.StatusRequestEntityTooLarge, "storage_quota_exceeded", "Payload Too Large",
			"The workspace is over its storage quota.")
	case mailstore.KindRateLimited:
		return newProblem(http.StatusTooManyRequests, "rate_limited", "Too Many Requests",
			"Too many requests. Try again later.")
	case mailstore.KindNotFound:
		return notFound()
	}
	return newProblem(http.StatusInternalServerError, "internal_error", "Internal Server Error",
		"An unexpected error occurred.")
}
