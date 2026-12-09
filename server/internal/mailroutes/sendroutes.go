package mailroutes

// Send routes (spec §5.5, §7). The root user's instance routes are
// under /api/v1/admin/mail/send-routes, a workspace's own under …/workspaces/{id}/mail/send-routes (owners and
// admins, while the instance switch allows them). A route's secrets are written, never read: the views show only
// which are set.

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/send-routes",
			handler: (*handlers).listWorkspaceMailSendRoutes},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/send-routes",
			handler: (*handlers).createWorkspaceMailSendRoute},
		route{pattern: "PATCH /api/v1/workspaces/{workspace_id}/mail/send-routes/{route_id}",
			handler: (*handlers).updateWorkspaceMailSendRoute},
		route{pattern: "DELETE /api/v1/workspaces/{workspace_id}/mail/send-routes/{route_id}",
			handler: (*handlers).deleteWorkspaceMailSendRoute},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/send-routes/{route_id}/test",
			handler: (*handlers).testWorkspaceMailSendRoute},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/providers/{provider_id}/send-route",
			handler: (*handlers).createWorkspaceMailProviderSendRoute},
		route{pattern: "GET /api/v1/admin/mail/send-routes", handler: (*handlers).listInstanceMailSendRoutes},
		route{pattern: "POST /api/v1/admin/mail/send-routes", handler: (*handlers).createInstanceMailSendRoute},
		route{pattern: "PATCH /api/v1/admin/mail/send-routes/{route_id}",
			handler: (*handlers).updateInstanceMailSendRoute},
		route{pattern: "DELETE /api/v1/admin/mail/send-routes/{route_id}",
			handler: (*handlers).deleteInstanceMailSendRoute},
		route{pattern: "POST /api/v1/admin/mail/send-routes/{route_id}/test",
			handler: (*handlers).testInstanceMailSendRoute},
		route{pattern: "PUT /api/v1/admin/mail/send-default", handler: (*handlers).setMailSendDefault},
		route{pattern: "POST /api/v1/admin/mail/providers/{provider_id}/send-route",
			handler: (*handlers).createInstanceMailProviderSendRoute},
	)
}

type mailSendRouteView struct {
	ID    id.ID  `json:"id"`
	Scope string `json:"scope"`
	// Kind is direct, smtp, postshiba, postmark, resend, mailgun, ses or cloudflare.
	Kind mailstore.SendRouteKind `json:"kind"`
	Name string                  `json:"name"`
	// ProviderID is the receiving provider this route was made from.
	ProviderID *id.ID `json:"provider_id"`
	// Settings is null for an instance route listed to a workspace.
	Settings *mailstore.RouteSettings `json:"settings"`
	// SecretsSet is the names of the secrets that are set (never their values).
	SecretsSet []string `json:"secrets_set"`
	// DomainCount is the domains that use it as their own route.
	DomainCount int64             `json:"domain_count"`
	LastSentAt  *timestamp.Millis `json:"last_sent_at"`
	LastError   *string           `json:"last_error"`
	// IsDefault: domains without a route of their own use this route.
	IsDefault bool             `json:"is_default"`
	CreatedAt timestamp.Millis `json:"created_at"`
	// EventsURL is where the provider posts events; null for kinds without events and for an instance route
	// listed to a workspace.
	EventsURL *string `json:"events_url"`
	// Generated is the secrets Orbit made for this route, shown once.
	Generated map[string]string `json:"generated"`
	// EventSecretFromProvider: a Cloudflare route made from a provider signs events with the provider's secret.
	EventSecretFromProvider bool `json:"event_secret_from_provider"`
}

type mailSendRouteList struct {
	Routes []mailSendRouteView `json:"routes"`
	// WorkspaceProvidersEnabled is the instance switch.
	WorkspaceProvidersEnabled bool `json:"workspace_providers_enabled"`
	// DirectAvailable: the mail host name is set and this is not Orbit Cloud.
	DirectAvailable bool   `json:"direct_available"`
	DefaultRouteID  *id.ID `json:"default_route_id"`
	// EventsBaseURL is the start of every route's events URL: {events_base_url}/{kind}/{route id}.
	EventsBaseURL string `json:"events_base_url"`
}

// routeSettingsBody is RouteSettings in a request body: every field is optional and unknown fields are ignored, so it is
// decoded on its own (the strict body decoder would refuse unknown fields).
type routeSettingsBody struct{ mailstore.RouteSettings }

func (b *routeSettingsBody) UnmarshalJSON(data []byte) error {
	settings, err := mailstore.ParseRouteSettings(string(data))
	if err != nil {
		return err
	}
	b.RouteSettings = settings
	return nil
}

type createMailSendRouteBody struct {
	// ID is a new UUIDv7 the client made, so that it can show the events URL before the route exists.
	ID       *id.ID                  `json:"id"`
	Kind     mailstore.SendRouteKind `json:"kind"`
	Name     string                  `json:"name"`
	Secrets  map[string]string       `json:"secrets" default:""`
	Settings routeSettingsBody       `json:"settings" default:""`
}

type updateMailSendRouteBody struct {
	Name *string `json:"name"`
	// Secrets changes the named secrets; the ones left out keep their values.
	Secrets    *map[string]string `json:"secrets"`
	Settings   *routeSettingsBody `json:"settings"`
	ClearLogin bool               `json:"clear_login" default:""`
}

type createProviderSendRouteBody struct {
	Name     *string            `json:"name"`
	Secrets  map[string]string  `json:"secrets" default:""`
	Settings *routeSettingsBody `json:"settings"`
}

type testMailSendRouteBody struct {
	To string `json:"to"`
}

type mailSendRouteTest struct {
	Steps []mailstore.RouteStep `json:"steps"`
}

type setMailSendDefaultBody struct {
	RouteID *string `json:"route_id"`
}

// hostnameOption is settings.hostname.get(): nil when none is set.
func (h *handlers) hostnameOption() *string {
	if name := h.hostname(); name != "" {
		return &name
	}
	return nil
}

func (h *handlers) eventsBaseURL() string { return h.PublicOrigin + "/api/v1/mail/events" }

func (h *handlers) sendRouteView(route mailstore.SendRoute, own bool, defaultRoute *id.ID) mailSendRouteView {
	view := mailSendRouteView{ID: route.ID, Scope: "instance", Kind: route.Kind, Name: route.Name,
		SecretsSet: []string{}, IsDefault: defaultRoute != nil && *defaultRoute == route.ID,
		CreatedAt: route.CreatedAt}
	if route.WorkspaceID != nil {
		view.Scope = "workspace"
	}
	// an instance route listed to a workspace: its name and kind only
	if own {
		if route.Kind != mailstore.SendRouteKindDirect && route.Kind != mailstore.SendRouteKindSmtp {
			url := h.eventsBaseURL() + "/" + string(route.Kind) + "/" + route.ID.String()
			view.EventsURL = &url
		}
		view.EventSecretFromProvider = route.Kind == mailstore.SendRouteKindCloudflare && route.ProviderID != nil
		view.ProviderID = route.ProviderID
		settings := route.Settings
		view.Settings = &settings
		view.SecretsSet = append(view.SecretsSet, route.SecretsSet...)
		view.DomainCount = route.DomainCount
		view.LastSentAt, view.LastError = route.LastSentAt, route.LastError
	}
	return view
}

func randomHex(bytes int) string {
	buffer := make([]byte, bytes)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}

// generateMissing makes the event credentials the body left out: Postmark's webhook_user and webhook_password,
// Cloudflare's event_secret. Returns what it made (shown once).
func generateMissing(kind mailstore.SendRouteKind, given map[string]string) map[string]string {
	type wanted struct {
		name   string
		isUser bool
	}
	var wants []wanted
	switch kind {
	case mailstore.SendRouteKindPostmark:
		wants = []wanted{{"webhook_user", true}, {"webhook_password", false}}
	case mailstore.SendRouteKindCloudflare:
		wants = []wanted{{"event_secret", false}}
	}
	made := map[string]string{}
	for _, want := range wants {
		if value, ok := given[want.name]; ok && strings.TrimSpace(value) != "" {
			continue
		}
		value := randomHex(32)
		if want.isUser {
			value = "orbit-" + randomHex(6)
		}
		given[want.name] = value
		made[want.name] = value
	}
	return made
}

// address is the test address the admin typed: one @, not at either end, no white space or control characters.
func address(to string) (string, error) {
	to = strings.TrimSpace(to)
	valid := len(to) <= 254 && strings.Count(to, "@") == 1 && !strings.HasPrefix(to, "@") &&
		!strings.HasSuffix(to, "@") && strings.IndexFunc(to, func(r rune) bool {
		return unicode.Is(unicode.White_Space, r) || unicode.IsControl(r)
	}) < 0
	if !valid {
		return "", problem(mailstore.Invalid("to"))
	}
	return to, nil
}

func (h *handlers) listSendRoutes(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID) error {
	ctx := c.Context()
	routes, err := h.Mail.ListRoutes(ctx, scope, actorID)
	if err != nil {
		return problem(err)
	}
	defaultRoute, err := h.Mail.DefaultSendRoute(ctx)
	if err != nil {
		return problem(err)
	}
	list := mailSendRouteList{Routes: []mailSendRouteView{}, DefaultRouteID: defaultRoute,
		EventsBaseURL: h.eventsBaseURL()}
	for _, route := range routes {
		own := scope.IsInstance() || route.WorkspaceID != nil
		list.Routes = append(list.Routes, h.sendRouteView(route, own, defaultRoute))
	}
	if list.WorkspaceProvidersEnabled, err = h.Instance.MailWorkspaceProvidersEnabled(ctx); err != nil {
		return problem(err)
	}
	list.DirectAvailable = !h.Mail.Cloud() && strings.TrimSpace(h.hostname()) != ""
	return c.OK(list)
}

func (h *handlers) createSendRoute(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID,
	body *createMailSendRouteBody) error {
	given := body.Secrets
	if given == nil {
		given = map[string]string{}
	}
	generated := generateMissing(body.Kind, given)
	secrets, ok := mailstore.RouteSecretsFromFields(body.Kind, given)
	if !ok {
		return problem(mailstore.Invalid("secrets"))
	}
	ctx := c.Context()
	route, err := h.Mail.CreateRoute(ctx, scope, actorID, mailstore.NewRoute{ID: body.ID, Kind: body.Kind,
		Name: body.Name, Secrets: secrets, Settings: body.Settings.RouteSettings}, h.hostnameOption(), c.RequestID())
	if err != nil {
		return problem(err)
	}
	defaultRoute, err := h.Mail.DefaultSendRoute(ctx)
	if err != nil {
		return problem(err)
	}
	created := h.sendRouteView(route, true, defaultRoute)
	if len(generated) > 0 {
		created.Generated = generated
	}
	return c.Created(created)
}

func (h *handlers) createSendRouteForProvider(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID,
	body *createProviderSendRouteBody) error {
	providerID, err := pathID(c, "provider_id")
	if err != nil {
		return err
	}
	input := mailstore.ProviderRouteInput{Name: body.Name, Secrets: body.Secrets}
	if body.Settings != nil {
		input.Settings = &body.Settings.RouteSettings
	}
	if input.Secrets == nil {
		input.Secrets = map[string]string{}
	}
	ctx := c.Context()
	route, err := h.Mail.CreateRouteForProvider(ctx, scope, actorID, providerID, input, h.hostnameOption(),
		c.RequestID())
	if err != nil {
		return problem(err)
	}
	defaultRoute, err := h.Mail.DefaultSendRoute(ctx)
	if err != nil {
		return problem(err)
	}
	return c.Created(h.sendRouteView(route, true, defaultRoute))
}

func (h *handlers) updateSendRoute(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID,
	body *updateMailSendRouteBody) error {
	routeID, err := pathID(c, "route_id")
	if err != nil {
		return err
	}
	change := mailstore.RouteChange{Name: body.Name, ClearLogin: body.ClearLogin}
	if body.Secrets != nil {
		change.Secrets = *body.Secrets
		if change.Secrets == nil {
			change.Secrets = map[string]string{}
		}
	}
	if body.Settings != nil {
		change.Settings = &body.Settings.RouteSettings
	}
	ctx := c.Context()
	changed, err := h.Mail.UpdateRoute(ctx, scope, actorID, routeID, change, h.hostnameOption(), c.RequestID())
	if err != nil {
		return problem(err)
	}
	defaultRoute, err := h.Mail.DefaultSendRoute(ctx)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.sendRouteView(changed, true, defaultRoute))
}

func (h *handlers) deleteSendRoute(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID) error {
	routeID, err := pathID(c, "route_id")
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteRoute(c.Context(), scope, actorID, routeID, c.RequestID()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

func (h *handlers) testSendRoute(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID,
	body *testMailSendRouteBody) error {
	routeID, err := pathID(c, "route_id")
	if err != nil {
		return err
	}
	to, err := address(body.To)
	if err != nil {
		return err
	}
	steps, err := h.Mail.CheckRoute(c.Context(), scope, actorID, routeID, to, h.hostnameOption())
	if err != nil {
		return problem(err)
	}
	return c.OK(mailSendRouteTest{Steps: steps})
}

// listInstanceMailSendRoutes is the instance send routes (root user).
func (h *handlers) listInstanceMailSendRoutes(c *httpx.Ctx) error {
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.listSendRoutes(c, mailstore.ProviderScopeInstance, actorID)
}

// createInstanceMailSendRoute adds an instance send route (root user).
func (h *handlers) createInstanceMailSendRoute(c *httpx.Ctx) error {
	body := createMailSendRouteBody{Settings: routeSettingsBody{mailstore.DefaultRouteSettings()}}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.createSendRoute(c, mailstore.ProviderScopeInstance, actorID, &body)
}

func (h *handlers) updateInstanceMailSendRoute(c *httpx.Ctx) error {
	var body updateMailSendRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.updateSendRoute(c, mailstore.ProviderScopeInstance, actorID, &body)
}

// deleteInstanceMailSendRoute removes an instance send route that no domain uses and that is not the default.
func (h *handlers) deleteInstanceMailSendRoute(c *httpx.Ctx) error {
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.deleteSendRoute(c, mailstore.ProviderScopeInstance, actorID)
}

// testInstanceMailSendRoute is Send test of an instance route: the result of each step.
func (h *handlers) testInstanceMailSendRoute(c *httpx.Ctx) error {
	var body testMailSendRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.testSendRoute(c, mailstore.ProviderScopeInstance, actorID, &body)
}

// setMailSendDefault sets the route that domains without one use (an instance route), or clears it.
func (h *handlers) setMailSendDefault(c *httpx.Ctx) error {
	var body setMailSendDefaultBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	var routeID *id.ID
	if body.RouteID != nil {
		parsed, err := bodyID(*body.RouteID, "route_id")
		if err != nil {
			return err
		}
		routeID = &parsed
	}
	if err := h.Mail.SetDefaultSendRoute(c.Context(), actorID, routeID, c.RequestID()); err != nil {
		return problem(err)
	}
	return h.listSendRoutes(c, mailstore.ProviderScopeInstance, actorID)
}

// createInstanceMailProviderSendRoute is Also send through this provider (instance provider, root user): a route
// with the provider's account, asking only for what is missing.
func (h *handlers) createInstanceMailProviderSendRoute(c *httpx.Ctx) error {
	var body createProviderSendRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.createSendRouteForProvider(c, mailstore.ProviderScopeInstance, actorID, &body)
}

// listWorkspaceMailSendRoutes is the routes a workspace can use for its domains: the instance routes (read-only)
// and its own. Owners and admins.
func (h *handlers) listWorkspaceMailSendRoutes(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.listSendRoutes(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID)
}

// createWorkspaceMailSendRoute adds a send route of the workspace.
func (h *handlers) createWorkspaceMailSendRoute(c *httpx.Ctx) error {
	body := createMailSendRouteBody{Settings: routeSettingsBody{mailstore.DefaultRouteSettings()}}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.createSendRoute(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID, &body)
}

func (h *handlers) updateWorkspaceMailSendRoute(c *httpx.Ctx) error {
	var body updateMailSendRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.updateSendRoute(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID, &body)
}

func (h *handlers) deleteWorkspaceMailSendRoute(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.deleteSendRoute(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID)
}

// testWorkspaceMailSendRoute is Send test of a workspace route: the result of each step.
func (h *handlers) testWorkspaceMailSendRoute(c *httpx.Ctx) error {
	var body testMailSendRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.testSendRoute(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID, &body)
}

// createWorkspaceMailProviderSendRoute is Also send through this provider (a provider of the workspace).
func (h *handlers) createWorkspaceMailProviderSendRoute(c *httpx.Ctx) error {
	var body createProviderSendRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.createSendRouteForProvider(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID, &body)
}
