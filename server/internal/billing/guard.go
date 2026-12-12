package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// The read-only guard: in Orbit Cloud, a member's write to /api/v1/workspaces/{id}[/…] of a
// workspace without a subscription that grants access answers 402 workspace_read_only. Reads stay open, and so
// do the writes in allowedWrites. Co-editing sockets open read-only instead (CollabReadOnly). During the trial, a
// member's create in limitedCreates answers 402 trial_limit_reached once the workspace holds the limit; tasks
// and pages are counted by the repositories instead (hooks.EnsureTrialCapacity). Anyone else's write passes to
// the handler, which refuses it as on any workspace, so a stranger cannot tell a read-only or trial workspace
// from a paid one.

const workspacesPrefix = "/api/v1/workspaces/"

// ReadOnlyDetail is also the MCP and co-editing wording, so every surface says the same.
const ReadOnlyDetail = "This workspace is read-only because it has no active subscription. Its data stays " +
	"readable and exportable; the owner can subscribe in Settings → Billing."

type route struct{ method, pattern string }

// allowedWrites are the writes a read-only workspace still accepts: the method and the path after
// /api/v1/workspaces/{id}, with * for one segment.
var allowedWrites = []route{
	// Subscribing is how a workspace leaves read-only.
	{http.MethodPost, "billing/checkout"},
	{http.MethodPost, "billing/portal"},
	// Leaving: delete or restore the workspace, hand it over, remove members (also yourself).
	{http.MethodDelete, ""},
	{http.MethodPost, "restore"},
	{http.MethodPost, "transfer-ownership"},
	{http.MethodDelete, "members/*"},
	// Shrinking access: revoke invitations, stop an integration or an import.
	{http.MethodDelete, "invitations/*"},
	{http.MethodDelete, "projects/*/github"},
	{http.MethodPost, "imports/notion/*/cancel"},
	// Data portability: a workspace export, and API tokens that read everything through the API (revoking one
	// is a security action).
	{http.MethodPost, "exports"},
	{http.MethodPost, "api-tokens"},
	{http.MethodDelete, "api-tokens/*"},
	// Reads sent as POST, and the reader's own read markers and list preferences.
	{http.MethodPost, "tasks/query"},
	{http.MethodPost, "notifications/read-all"},
	{http.MethodPost, "notifications/*/read"},
	{http.MethodPost, "chat/read-all"},
	{http.MethodPost, "chat/read-restore"},
	{http.MethodPost, "chat/conversations/*/read"},
	{http.MethodPost, "chat/messages/*/unread"},
	{http.MethodPost, "chat/threads/*/read"},
	{http.MethodPost, "pages/*/visit"},
	{http.MethodPost, "drive/items/*/view"},
	{http.MethodPut, "view-preferences/*"},
}

// limitedCreates are the creates a trial workspace refuses at its limit.
var limitedCreates = []struct {
	route
	limit hooks.TrialLimit
}{{route{http.MethodPost, "invitations"}, hooks.TrialLimitMembers}}

type checkKind int

const (
	pass checkKind = iota
	// write: a write that a read-only workspace refuses.
	write
	// create: a write that a read-only workspace refuses and a trial one refuses at limit.
	create
	// collab: a co-editing socket, read-only for a read-only workspace.
	collab
)

type check struct {
	kind        checkKind
	workspaceID id.ID
	limit       hooks.TrialLimit
}

func classify(method, path string) check {
	rest, ok := strings.CutPrefix(path, workspacesPrefix)
	if !ok {
		return check{}
	}
	workspace, rest, _ := strings.Cut(rest, "/")
	// The router decodes %30… into the same id, so the guard has to see the decoded one.
	workspaceID, err := id.Parse(percentDecode(workspace))
	if err != nil {
		return check{}
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		if strings.HasSuffix(rest, "/collab") {
			return check{kind: collab, workspaceID: workspaceID}
		}
		return check{}
	}
	rest = strings.TrimRight(rest, "/")
	for _, limited := range limitedCreates {
		if limited.method == method && matchesPattern(limited.pattern, rest) {
			return check{kind: create, workspaceID: workspaceID, limit: limited.limit}
		}
	}
	for _, allowed := range allowedWrites {
		if allowed.method == method && matchesPattern(allowed.pattern, rest) {
			return check{}
		}
	}
	return check{kind: write, workspaceID: workspaceID}
}

// percentDecode is percent_decode_str(…).decode_utf8_lossy(): an invalid escape stays as it is.
func percentDecode(value string) string {
	if decoded, err := url.PathUnescape(value); err == nil {
		return strings.ToValidUTF8(decoded, "�")
	}
	return value
}

func matchesPattern(pattern, path string) bool {
	if pattern == "" || path == "" {
		return pattern == path
	}
	expected, segments := strings.Split(pattern, "/"), strings.Split(path, "/")
	if len(segments) != len(expected) {
		return false
	}
	for i, segment := range expected {
		if segment != "*" && segment != segments[i] {
			return false
		}
	}
	return true
}

type readOnlyKey struct{}

// CollabReadOnly reports whether the guard marked this co-editing socket request read-only (ReadOnlyWorkspace).
func CollabReadOnly(r *http.Request) bool {
	readOnly, _ := r.Context().Value(readOnlyKey{}).(bool)
	return readOnly
}

// Guard is the guard middleware (guard::layer). Orbit Cloud only: a self-hosted router never has it.
func (b *Billing) Guard(auth *session.Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b.guard(auth, next, w, r)
		})
	}
}

type refusal struct {
	code, title, detail string
}

func (b *Billing) guard(auth *session.Authenticator, next http.Handler, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c := classify(r.Method, guardPath(r))
	if c.kind == pass {
		next.ServeHTTP(w, r)
		return
	}
	trial := b.config.Trial
	workspaceAccess, err := workspaceAccess(ctx, b.db, c.workspaceID, trial)
	if err != nil {
		slog.Warn("workspace access lookup failed", "error", err)
		guardProblem(w, r, http.StatusServiceUnavailable, unavailable)
		return
	}
	var refused refusal
	switch {
	case workspaceAccess == Full, (c.kind == write || c.kind == collab) && workspaceAccess == Trial:
		next.ServeHTTP(w, r)
		return
	case c.kind == collab:
		// The socket route authenticates the caller itself; a stranger gets its 401/404.
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, readOnlyKey{}, true)))
		return
	case workspaceAccess == ReadOnly:
		refused = refusal{"workspace_read_only", "Workspace is read-only", ReadOnlyDetail}
	default: // a create on a trial workspace
		// Guests do not count as members, so a guest invitation passes the members limit.
		if c.limit == hooks.TrialLimitMembers {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				guardProblem(w, r, http.StatusBadRequest, refusal{"invalid_request", "Invalid request",
					"The request body is not valid for this endpoint."})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if invitesAGuest(body) {
				next.ServeHTTP(w, r)
				return
			}
		}
		// Counted before the handler runs, so concurrent creates can pass the limit by a few: a trial limit, not a
		// security boundary.
		used, err := trialUsage(ctx, b.db.Pool(), c.workspaceID, c.limit, timestamp.Now())
		if err != nil {
			slog.Warn("trial usage lookup failed", "error", err)
			guardProblem(w, r, http.StatusServiceUnavailable, unavailable)
			return
		}
		allowed := limitOf(c.limit, trial)
		if used < allowed {
			next.ServeHTTP(w, r)
			return
		}
		reached := hooks.TrialLimitReached{Limit: c.limit, Allowed: allowed}
		refused = refusal{"trial_limit_reached", "Trial limit reached", reached.Detail()}
	}
	member, err := b.callerIsMember(auth, c.workspaceID, r)
	switch {
	case err != nil:
		slog.Warn("workspace membership lookup failed", "error", err)
		guardProblem(w, r, http.StatusServiceUnavailable, unavailable)
	case member:
		guardProblem(w, r, http.StatusPaymentRequired, refused)
	default:
		next.ServeHTTP(w, r)
	}
}

// guardPath is request.uri().path(): the path as sent.
func guardPath(r *http.Request) string {
	if path, _, _ := strings.Cut(r.RequestURI, "?"); strings.HasPrefix(path, "/") {
		return path
	}
	return r.URL.EscapedPath()
}

// invitesAGuest: the invitation body asks for the guest role.
func invitesAGuest(body []byte) bool {
	var value map[string]any
	if json.Unmarshal(body, &value) != nil {
		return false
	}
	role, _ := value["role"].(string)
	return role == "guest"
}

// callerIsMember is whether the request carries the session of a member of the workspace, as the handlers decide
// it (session cookie, then membership of a live workspace). Guests count: they write in chat. Workspace routes
// take no API tokens.
func (b *Billing) callerIsMember(auth *session.Authenticator, workspaceID id.ID, r *http.Request) (bool, error) {
	s := auth.Request(r)
	if s == nil {
		return false, nil
	}
	actor, err := access.ChatActor(r.Context(), b.db.Pool(), workspaceID, s.User.ID)
	return actor != nil, err
}

var unavailable = refusal{"service_unavailable", "Service unavailable",
	"The workspace's subscription could not be checked. Try again in a moment."}

func guardProblem(w http.ResponseWriter, r *http.Request, status int, message refusal) {
	httpx.WriteProblem(w, httpx.NewProblem(status, message.code, message.title, message.detail, guardPath(r),
		httpx.InfoOf(r).RequestID))
}

// billingMethods are the methods of each billing route path.
var billingMethods = map[string][]string{
	"/api/v1/workspaces/{workspace_id}/billing":          {http.MethodGet, http.MethodHead},
	"/api/v1/workspaces/{workspace_id}/billing/checkout": {http.MethodPost},
	"/api/v1/workspaces/{workspace_id}/billing/portal":   {http.MethodPost},
	"/api/v1/billing/trial":                              {http.MethodGet, http.MethodHead},
	webhookPath:                                          {http.MethodPost},
}

// billingPaths finds the billing route path of a request.
var billingPaths = func() *http.ServeMux {
	mux := http.NewServeMux()
	for path := range billingMethods {
		mux.Handle(path, http.NotFoundHandler())
	}
	return mux
}()

// MethodNotAllowed answers another method on a billing path with a 405 without a body (the router sets Allow),
// not the problem+json 405 of the other routes. The guard wraps it, as the guard runs before the routing.
func MethodNotAllowed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := billingPaths.Handler(r); pattern != "" && !slices.Contains(billingMethods[pattern], r.Method) {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}
