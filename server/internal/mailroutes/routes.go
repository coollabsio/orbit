// Package mailroutes is the mail API (mail_routes/): session-authenticated routes under
// /api/v1/workspaces/{workspace_id}/mail, the instance admin routes under /api/v1/admin/mail, the provider
// webhooks, and the mail content origin (/api/v1/mail/content, parts, image, /mail/f). Management routes need
// mail.manage (workspace owners and admins); an outsider of the workspace gets mail_not_found.
//
// One file for each group of routes. Each file adds its routes with
// addRoutes in an init function, so the files are independent; Register mounts them all.
package mailroutes

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mailcert"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailinbound"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

// State is MailState. The transport parts (D7b) are interfaces, set by the mount; nil means the part is not set.
type State struct {
	Auth     *session.Authenticator
	Mail     *mailstore.Store
	Instance *instance.Store
	Settings MailSettings
	// PublicOrigin is the app's public origin (empty: the request's own origin), without a trailing slash.
	PublicOrigin string
	// ContentOrigin is ORBIT_MAIL_CONTENT_ORIGIN: where mail content is served, when set (no trailing slash).
	ContentOrigin string
	// ImageProxy fetches the remote images of the view document (content.go); nil: a default imageproxy.New().
	ImageProxy ImageProxy
	// Listener is this server's SMTP listener, for the health card (admin.go); nil: a listener that never ran.
	Listener *mailinbound.MailListenerStatus
	// DNS does the health card's PTR lookups (admin.go); nil: the PTR status is unknown.
	DNS maildns.DnsLookup
	// Inbound is mail from providers' webhooks (inbound.go, events.go); nil: those routes answer 503.
	Inbound *mailinbound.ProviderIntake
	// Certificates is the listener's certificate from Admin → Mail (certificate.go); nil: its routes answer 404.
	Certificates *mailcert.MailCertificates
}

// MailSettings is what the setup page needs from the mail configuration.
type MailSettings struct {
	// Enabled is ORBIT_MAIL_ENABLED: this server runs the SMTP listener.
	Enabled bool
	Mode    config.MailMode
	// Hostname is the mail server's host name (settings.hostname); nil: none.
	Hostname *maildns.MailHostname
}

// route is one registered handler: a pattern ("GET /api/v1/…") and a method expression
// ((*handlers).listDomains).
type route struct {
	pattern      string
	handler      func(h *handlers, c *httpx.Ctx) error
	undocumented bool
}

var routeTable []route

// addRoutes adds routes of one file: pattern -> method of handlers. Call it from an init function.
func addRoutes(routes ...route) { routeTable = append(routeTable, routes...) }

type handlers struct {
	*State
}

// Register adds the mail routes (mail_router).
func Register(r *httpx.Router, state *State) {
	h := &handlers{State: state}
	for _, route := range routeTable {
		handler := func(c *httpx.Ctx) error { return route.handler(h, c) }
		if route.undocumented {
			r.HandleUndocumented(route.pattern, handler)
		} else {
			r.Handle(route.pattern, handler)
		}
	}
}

// ServesContent: with a content origin, only its host serves mail content (the view document, its parts and
// images): the app origin answers 404, so mail stays off the app's origin even if a URL is rewritten.
func (s *State) ServesContent(r *http.Request) bool {
	if s.ContentOrigin == "" {
		return true
	}
	host := s.ContentOrigin
	if _, rest, ok := strings.Cut(host, "://"); ok {
		host = rest
	}
	return strings.EqualFold(r.Host, host)
}

// ContentBase is the origin in mail content URLs (empty: root-relative URLs).
func (s *State) ContentBase() string {
	if s.ContentOrigin != "" {
		return s.ContentOrigin
	}
	return s.PublicOrigin
}

// call is one authenticated request: who calls, in which workspace.
type call struct {
	WorkspaceID id.ID
	ActorID     id.ID
	SessionID   id.ID
	RequestID   string
}

// enter is Call::enter: the session (401), the workspace id (404 mail_not_found), then mail on for the
// installation (403 mail_disabled).
func (h *handlers) enter(c *httpx.Ctx) (*call, error) {
	sess, err := h.Auth.Require(c)
	if err != nil {
		return nil, err
	}
	workspaceID, err := id.Parse(c.Path("workspace_id"))
	if err != nil {
		return nil, problem(mailstore.ErrNotFound)
	}
	enabled, err := h.Instance.MailEnabled(c.Context())
	if err != nil {
		return nil, problem(err)
	}
	if !enabled {
		return nil, problem(mailstore.Forbidden("mail_disabled"))
	}
	return &call{WorkspaceID: workspaceID, ActorID: sess.User.ID, SessionID: sess.ID, RequestID: c.RequestID()}, nil
}

// pathID is Call::id: an id from the path. One that does not parse names nothing.
func pathID(c *httpx.Ctx, name string) (id.ID, error) {
	parsed, err := id.Parse(c.Path(name))
	if err != nil {
		return id.ID{}, problem(mailstore.ErrNotFound)
	}
	return parsed, nil
}

// bodyID is Call::body_id: an id from the body; one that does not parse is a 422 on field.
func bodyID(value, field string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, problem(mailstore.Invalid(field))
	}
	return parsed, nil
}

// detail is the text of a stable error code.
func detail(code string) string {
	if text, ok := details[code]; ok {
		return text
	}
	return "This action is not possible."
}

var details = map[string]string{
	"mail_forbidden":       "Only workspace owners and admins can manage mail.",
	"mail_disabled":        "Mail is off on this Orbit server. An instance admin can turn it on.",
	"domain_claimed":       "This domain, a parent domain or a subdomain of it belongs to another workspace.",
	"domain_exists":        "This workspace has this domain already.",
	"domain_has_mailboxes": "Remove the addresses on this domain first.",
	"address_taken":        "Another mailbox has this address already.",
	"address_primary":      "The primary address of a mailbox cannot be removed.",
	"mailbox_personal":     "A personal mailbox has only its owner as a member.",
	"member_has_mailbox":   "This member has a personal mailbox already.",
	"mailbox_owner_left": "The owner of this personal mailbox left the workspace. It stays suspended; delete it " +
		"when it is no longer needed.",
	"label_exists":        "A label with this name exists already.",
	"receipt_not_failed":  "Only a failed message, or one that has waited for over an hour, can be retried.",
	"domain_not_verified": "A test message needs a verified domain.",
	"workspace_providers_disabled": "This Orbit server does not let workspaces add their own mail providers. An " +
		"instance admin can turn it on.",
	"rotation_pending":     "A new DKIM key waits for its DNS record. Publish it, or wait for the check, first.",
	"route_is_default":     "Choose another default route, or clear it, first.",
	"route_in_use":         "Use another route on the domains that use this one first.",
	"direct_not_available": "Orbit Cloud does not send mail directly. Use an SMTP relay or an email API route.",
	"hostname_required":    "Sending directly needs the mail server's host name. Set it in Admin → Mail.",
	"private_host_refused": "This host is on a private network or is not a public address. A workspace route can " +
		"only use a public mail server.",
	"plain_smtp_refused": "A connection without TLS is only possible for an instance route to a host on a " +
		"private network.",
	"draft_conflict":              "The draft changed after it was read. Refresh and try again.",
	"draft_files_limit":           "A draft can have up to 50 files.",
	"suppression_exists":          "This address is on the suppression list already.",
	"suppression_invalid_address": "This is not a valid email address.",
	"sending_paused": "Sending is paused for this workspace because of bounces or complaints. The root user can " +
		"resume it.",
	"draft_sending":        "This message is waiting to be sent. Undo or cancel the send to change the draft.",
	"send_as_denied":       "You cannot send as this address.",
	"already_sent":         "This message has been sent already, so it cannot be undone.",
	"invalid_address":      "A recipient is not a valid email address.",
	"no_recipients":        "Add at least one recipient.",
	"too_many_recipients":  "This message has more recipients than the workspace may send to at once.",
	"message_too_large":    "This message is too large for the send route. Send big files as a link.",
	"provider_in_use":      "Route the domains that use this provider elsewhere first.",
	"recipient_not_failed": "Only a recipient that was not delivered can be retried.",
	"link_forwarded":       "A forwarded file cannot be sent as a link. Remove it or attach it.",
	"link_inline":          "An image in the message body cannot be sent as a link.",
	"link_origin_missing": "File links need a public address for this Orbit server (ORBIT_PUBLIC_ORIGIN or " +
		"ORBIT_MAIL_CONTENT_ORIGIN).",
	"inline_not_image": "Only a PNG, JPEG, GIF or WebP image can go in the message body.",
	"reserved_address": "This address is reserved for bounces. Choose another one.",
}

// notReadyDetail is not_ready_detail; the code is the reason's own text (not_ready_code).
func notReadyDetail(reason mailstore.NotReadyReason) string {
	switch reason {
	case mailstore.NotReadyDomainUnverified:
		return "The domain is not verified yet."
	case mailstore.NotReadyInboundNotLive:
		return "The domain's MX record is not set up yet, so replies could not arrive."
	case mailstore.NotReadyDkimInactive:
		return "The domain's DKIM record is not published yet."
	case mailstore.NotReadyNoRoute:
		return "The domain has no send route."
	case mailstore.NotReadyMailboxSuspended:
		return "The mailbox is suspended."
	}
	return ""
}

// problem maps a store error to its problem (mail_routes::problem). An error that is not a *mailstore.Error (a
// database or upload error: MailError::Unavailable, ::Upload) is the 500.
func problem(err error) error {
	var httpErr *httpx.Error
	if errors.As(err, &httpErr) {
		return httpErr
	}
	var mailErr *mailstore.Error
	if !errors.As(err, &mailErr) {
		slog.Error("mail request", "error", err)
		return httpx.Internal(err)
	}
	switch mailErr.Kind {
	case mailstore.KindNotFound:
		return httpx.NewError(http.StatusNotFound, "mail_not_found", "Not found", "This mail resource is not available.")
	case mailstore.KindForbidden:
		return httpx.NewError(http.StatusForbidden, mailErr.Code, "Action forbidden", detail(mailErr.Code))
	case mailstore.KindConflict:
		return httpx.NewError(http.StatusConflict, mailErr.Code, "Conflict", detail(mailErr.Code))
	case mailstore.KindNotReady:
		return httpx.NewError(http.StatusConflict, "send_not_ready", "Conflict", notReadyDetail(mailErr.Reason)).
			WithReason(string(mailErr.Reason))
	case mailstore.KindInvalid:
		return httpx.Validation(mailErr.Field)
	case mailstore.KindUnprocessable:
		return httpx.NewError(http.StatusUnprocessableEntity, mailErr.Code, "Unprocessable", detail(mailErr.Code))
	case mailstore.KindMessageTooLarge:
		return httpx.NewError(http.StatusUnprocessableEntity, "message_too_large", "Unprocessable",
			detail("message_too_large")).WithSizes(mailErr.Limit, mailErr.Size)
	case mailstore.KindDraftSending:
		return httpx.NewError(http.StatusConflict, "draft_sending", "Conflict",
			"This reply is being sent. Undo the send to edit it.").WithOutboundID(mailErr.OutboundID.String())
	case mailstore.KindQuotaExceeded:
		return httpx.NewError(http.StatusRequestEntityTooLarge, "storage_quota_exceeded", "Storage quota exceeded",
			"The workspace is over its storage quota.")
	case mailstore.KindRateLimited:
		return httpx.NewError(http.StatusTooManyRequests, "rate_limited", "Too many requests",
			"Too many downloads. Try again later.")
	}
	slog.Error("mail request", "error", err)
	return httpx.Internal(err)
}
