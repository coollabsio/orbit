package mailroutes

// Mail providers (provider intake design §5). The root user's instance
// providers are under /api/v1/admin/mail/providers, a workspace's own under …/workspaces/{id}/mail/providers
// (owners and admins, while the instance switch allows them). Each provider comes with what to set up at the
// provider; secrets that Orbit makes are shown once, in the create response.

import (
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/providers",
			handler: (*handlers).listWorkspaceMailProviders},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/providers",
			handler: (*handlers).createWorkspaceMailProvider},
		route{pattern: "PATCH /api/v1/workspaces/{workspace_id}/mail/providers/{provider_id}",
			handler: (*handlers).updateWorkspaceMailProvider},
		route{pattern: "DELETE /api/v1/workspaces/{workspace_id}/mail/providers/{provider_id}",
			handler: (*handlers).deleteWorkspaceMailProvider},
		route{pattern: "GET /api/v1/admin/mail/providers", handler: (*handlers).listInstanceMailProviders},
		route{pattern: "POST /api/v1/admin/mail/providers", handler: (*handlers).createInstanceMailProvider},
		route{pattern: "PATCH /api/v1/admin/mail/providers/{provider_id}",
			handler: (*handlers).updateInstanceMailProvider},
		route{pattern: "DELETE /api/v1/admin/mail/providers/{provider_id}",
			handler: (*handlers).deleteInstanceMailProvider},
	)
}

// mailProviderSetup is what to set up at the provider.
type mailProviderSetup struct {
	// WebhookURL is the URL the provider sends mail to; Postmark's carries its credentials in the create response
	// only.
	WebhookURL string `json:"webhook_url"`
	// Steps is the steps at the provider, in order.
	Steps []string `json:"steps"`
	// WorkerScript is Cloudflare's Email Worker to paste.
	WorkerScript *string `json:"worker_script"`
}

type mailProviderView struct {
	ID       id.ID                      `json:"id"`
	Scope    string                     `json:"scope"`
	Kind     mailstore.ProviderKind     `json:"kind"`
	Name     string                     `json:"name"`
	Settings mailstore.ProviderSettings `json:"settings"`
	// SecretsSet is the names of the secrets that are set (never their values).
	SecretsSet     []string          `json:"secrets_set"`
	LastReceivedAt *timestamp.Millis `json:"last_received_at"`
	// LastError is the last failed delivery, cleared by the next good one.
	LastError *string `json:"last_error"`
	// DomainCount is the domains routed to it: of every workspace for the root user, of this workspace otherwise.
	DomainCount int64 `json:"domain_count"`
	// Setup is null for an instance provider listed to a workspace.
	Setup *mailProviderSetup `json:"setup"`
	// GeneratedSecrets is the secrets Orbit made (Cloudflare, Postmark), only in the response that made them.
	GeneratedSecrets map[string]string `json:"generated_secrets"`
	CreatedAt        timestamp.Millis  `json:"created_at"`
}

type mailProviderList struct {
	Providers []mailProviderView `json:"providers"`
	// WorkspaceProvidersEnabled: workspaces may add their own providers (the instance switch).
	WorkspaceProvidersEnabled bool `json:"workspace_providers_enabled"`
	// Listener is this server's SMTP listener: it receives mail for domains without an incoming provider.
	Listener mailListenerSummary `json:"listener"`
}

type mailListenerSummary struct {
	// Running: it accepts connections now.
	Running bool `json:"running"`
	// Hostname is the mail host name: the MX target of the domains.
	Hostname *string `json:"hostname"`
}

func (h *handlers) listenerSummary() mailListenerSummary {
	return mailListenerSummary{Running: h.Listener != nil && h.Listener.Running(), Hostname: h.hostnameOption()}
}

// mailProviderSecretsBody is the secrets a provider gives (PostShiba, Mailgun, Resend, SES); Orbit makes
// Cloudflare's and Postmark's.
type mailProviderSecretsBody struct {
	SigningKey      *string `json:"signing_key"`
	APIKey          *string `json:"api_key"`
	WebhookSecret   *string `json:"webhook_secret"`
	AccessKeyID     *string `json:"access_key_id"`
	SecretAccessKey *string `json:"secret_access_key"`
}

// providerSettingsBody is MailProviderSettings in a request body: every field is optional and unknown
// fields are ignored, so it is decoded on its own.
type providerSettingsBody struct{ mailstore.ProviderSettings }

func (b *providerSettingsBody) UnmarshalJSON(data []byte) error {
	settings, err := mailstore.ParseProviderSettings(data)
	if err != nil {
		return err
	}
	b.ProviderSettings = settings
	return nil
}

type createMailProviderBody struct {
	Kind     mailstore.ProviderKind   `json:"kind"`
	Name     string                   `json:"name"`
	Secrets  *mailProviderSecretsBody `json:"secrets"`
	Settings *providerSettingsBody    `json:"settings"`
}

type updateMailProviderBody struct {
	Name *string `json:"name"`
	// Secrets replaces every secret of the provider.
	Secrets  *mailProviderSecretsBody `json:"secrets"`
	Settings *providerSettingsBody    `json:"settings"`
	// RegenerateSecrets: Cloudflare and Postmark, new secrets shown in this response only.
	RegenerateSecrets bool `json:"regenerate_secrets" default:""`
}

// providerSecrets is the secrets of kind from the body; nil when a value is missing.
func providerSecrets(kind mailstore.ProviderKind, body *mailProviderSecretsBody) *mailstore.ProviderSecrets {
	var missing bool
	value := func(v *string) string {
		if v == nil || strings.TrimSpace(*v) == "" {
			missing = true
			return ""
		}
		return *v
	}
	secrets := mailstore.ProviderSecrets{Kind: kind}
	switch kind {
	case mailstore.ProviderKindPostshiba, mailstore.ProviderKindResend:
		secrets.APIKey, secrets.WebhookSecret = value(body.APIKey), value(body.WebhookSecret)
	case mailstore.ProviderKindMailgun:
		secrets.SigningKey = value(body.SigningKey)
	case mailstore.ProviderKindSes:
		secrets.AccessKeyID, secrets.SecretAccessKey = value(body.AccessKeyID), value(body.SecretAccessKey)
	default:
		// made by Orbit
		return nil
	}
	if missing {
		return nil
	}
	return &secrets
}

func generatedSecrets(secrets *mailstore.ProviderSecrets) map[string]string {
	switch secrets.Kind {
	case mailstore.ProviderKindCloudflare:
		return map[string]string{"signing_secret": secrets.SigningSecret}
	case mailstore.ProviderKindPostmark:
		return map[string]string{"basic_user": secrets.BasicUser, "basic_password": secrets.BasicPassword}
	}
	return map[string]string{}
}

// webhookURL is the webhook URL, with Postmark's credentials when they are given.
func (h *handlers) webhookURL(provider *mailstore.MailProvider, postmark *mailstore.ProviderSecrets) string {
	path := "/api/v1/mail/inbound/" + string(provider.Kind) + "/" + provider.ID.String()
	if provider.Kind == mailstore.ProviderKindMailgun {
		path += "/mime"
	}
	if postmark != nil {
		if scheme, host, ok := strings.Cut(h.PublicOrigin, "://"); ok {
			return scheme + "://" + postmark.BasicUser + ":" + postmark.BasicPassword + "@" + host + path
		}
	}
	return h.PublicOrigin + path
}

func providerSteps(provider *mailstore.MailProvider) []string {
	region, bucket := "<region>", "<bucket>"
	if provider.Settings.Region != nil {
		region = *provider.Settings.Region
	}
	if provider.Settings.Bucket != nil {
		bucket = *provider.Settings.Bucket
	}
	switch provider.Kind {
	case mailstore.ProviderKindPostshiba:
		return []string{
			"In PostShiba, add the domain as a sending domain, then open Inbound → Inboxes and select Issue inbox on it.",
			"Under Where should mail land?, choose Root domain (or a subdomain, and add that subdomain to Orbit instead). Set Address to * so every address reaches Orbit.",
			"Set Webhook URL to the webhook URL and Webhook format to PostShiba JSON. Copy the inbox's signing secret, and an API key of a team admin (Orbit reads the raw message with it), into this provider.",
			"Publish the MX record that the inbox shows (inbound.postshiba.com) and select Check MX.",
			"In Orbit, route the domain to this provider.",
		}
	case mailstore.ProviderKindCloudflare:
		return []string{
			"In Cloudflare, open the domain, then Email → Email Routing, and turn it on. Cloudflare adds its MX records.",
			"In Workers & Pages, create a Worker, paste the script below and deploy it.",
			"In the Worker's settings, add the variable ORBIT_WEBHOOK_URL with the webhook URL, and the secret ORBIT_SIGNING_SECRET with the signing secret.",
			"In Email Routing → Routing rules, set the catch-all address to Send to a Worker, with this Worker.",
			"In Orbit, route the domain to this provider.",
		}
	case mailstore.ProviderKindPostmark:
		return []string{
			"In Postmark, open the server, then the Default Inbound Stream → Settings.",
			"Set the inbound webhook URL to the webhook URL with its credentials, and turn on Include raw email content in JSON payload.",
			"Add the domain as the inbound domain, and point its MX record to inbound.postmarkapp.com.",
			"In Orbit, route the domain to this provider.",
		}
	case mailstore.ProviderKindMailgun:
		return []string{
			"In Mailgun, add the domain and publish the MX records that Mailgun shows.",
			"Create a receiving route: match the recipient .*@<domain>, forward to the webhook URL (it ends in /mime), and stop.",
			"Copy the HTTP webhook signing key into this provider.",
			"In Orbit, route the domain to this provider.",
		}
	case mailstore.ProviderKindResend:
		return []string{
			"In Resend, add the domain, turn on receiving, and publish the MX record that Resend shows. Enter its host here as the MX host.",
			"Add a webhook with the webhook URL and the event email.received. Copy its signing secret (whsec_…) and an API key that can read received emails into this provider.",
			"Resend keeps its own copy of each message; Orbit cannot delete it.",
			"In Orbit, route the domain to this provider.",
		}
	case mailstore.ProviderKindSes:
		return []string{
			"In Amazon SES (" + region + "), verify the domain and point its MX record to inbound-smtp." + region + ".amazonaws.com.",
			"Create an SNS topic, enter its ARN here, and add an HTTPS subscription with the webhook URL. Orbit confirms it.",
			"Create a receipt rule for the domain with the action Deliver to S3 bucket " + bucket + " and this SNS topic.",
			"Create an IAM user for Orbit with s3:GetObject and s3:DeleteObject on " + bucket + ", and enter its keys here. Orbit deletes each message from the bucket once it has stored it.",
			"In Orbit, route the domain to this provider.",
		}
	}
	return []string{}
}

func (h *handlers) providerView(provider mailstore.MailProvider, own bool,
	generated *mailstore.ProviderSecrets) mailProviderView {
	var postmark *mailstore.ProviderSecrets
	if generated != nil && generated.Kind == mailstore.ProviderKindPostmark {
		postmark = generated
	}
	view := mailProviderView{ID: provider.ID, Scope: "instance", Kind: provider.Kind, Name: provider.Name,
		SecretsSet: append([]string{}, provider.SecretsSet...), DomainCount: provider.DomainCount,
		CreatedAt: provider.CreatedAt}
	if provider.WorkspaceID != nil {
		view.Scope = "workspace"
	}
	// an instance provider listed to a workspace: its name, kind and MX hosts only, not the instance's account
	// (region, bucket, topic) or its delivery status
	if own {
		view.Settings = provider.Settings
		view.LastReceivedAt, view.LastError = provider.LastReceivedAt, provider.LastError
		setup := &mailProviderSetup{WebhookURL: h.webhookURL(&provider, postmark), Steps: providerSteps(&provider)}
		if provider.Kind == mailstore.ProviderKindCloudflare {
			script := inbound.WorkerScript
			setup.WorkerScript = &script
		}
		view.Setup = setup
	} else {
		view.Settings = mailstore.ProviderSettings{MxHosts: provider.Settings.MxHosts}
	}
	if view.Settings.MxHosts == nil {
		view.Settings.MxHosts = []string{}
	}
	if generated != nil {
		view.GeneratedSecrets = generatedSecrets(generated)
	}
	return view
}

func (h *handlers) createProvider(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID,
	body *createMailProviderBody) error {
	input := mailstore.NewProvider{Kind: body.Kind, Name: body.Name,
		Settings: mailstore.ProviderSettings{MxHosts: []string{}}}
	if body.Secrets != nil {
		input.Secrets = providerSecrets(body.Kind, body.Secrets)
	}
	if body.Settings != nil {
		input.Settings = body.Settings.ProviderSettings
	}
	created, err := h.Mail.CreateProvider(c.Context(), scope, actorID, input, c.RequestID())
	if err != nil {
		return problem(err)
	}
	return c.Created(h.providerView(created.Provider, true, created.Generated))
}

func (h *handlers) updateProvider(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID,
	body *updateMailProviderBody) error {
	providerID, err := pathID(c, "provider_id")
	if err != nil {
		return err
	}
	ctx := c.Context()
	// the caller's providers only: another scope's provider is not found (and its kind not used)
	listed, err := h.Mail.ListProviders(ctx, scope, actorID)
	if err != nil {
		return problem(err)
	}
	var kind mailstore.ProviderKind
	for _, provider := range listed {
		if provider.ID == providerID {
			kind = provider.Kind
		}
	}
	if kind == "" {
		return problem(mailstore.ErrNotFound)
	}
	change := mailstore.ProviderChange{Name: body.Name, Regenerate: body.RegenerateSecrets}
	if body.Secrets != nil {
		if change.Secrets = providerSecrets(kind, body.Secrets); change.Secrets == nil {
			return problem(mailstore.Invalid("secrets"))
		}
	}
	if body.Settings != nil {
		change.Settings = &body.Settings.ProviderSettings
	}
	changed, err := h.Mail.UpdateProvider(ctx, scope, actorID, providerID, change, c.RequestID())
	if err != nil {
		return problem(err)
	}
	return c.OK(h.providerView(changed.Provider, true, changed.Generated))
}

func (h *handlers) deleteProvider(c *httpx.Ctx, scope mailstore.ProviderScope, actorID id.ID) error {
	providerID, err := pathID(c, "provider_id")
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteProvider(c.Context(), scope, actorID, providerID, c.RequestID()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// listInstanceMailProviders is the instance providers (root user).
func (h *handlers) listInstanceMailProviders(c *httpx.Ctx) error {
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	ctx := c.Context()
	providers, err := h.Mail.ListProviders(ctx, mailstore.ProviderScopeInstance, actorID)
	if err != nil {
		return problem(err)
	}
	list := mailProviderList{Providers: []mailProviderView{}, Listener: h.listenerSummary()}
	if list.WorkspaceProvidersEnabled, err = h.Instance.MailWorkspaceProvidersEnabled(ctx); err != nil {
		return problem(err)
	}
	for _, provider := range providers {
		list.Providers = append(list.Providers, h.providerView(provider, true, nil))
	}
	return c.OK(list)
}

// createInstanceMailProvider adds an instance provider (root user). Cloudflare's and Postmark's secrets are made
// by Orbit and shown in this response only.
func (h *handlers) createInstanceMailProvider(c *httpx.Ctx) error {
	var body createMailProviderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.createProvider(c, mailstore.ProviderScopeInstance, actorID, &body)
}

func (h *handlers) updateInstanceMailProvider(c *httpx.Ctx) error {
	var body updateMailProviderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.updateProvider(c, mailstore.ProviderScopeInstance, actorID, &body)
}

// deleteInstanceMailProvider removes an instance provider that no domain uses.
func (h *handlers) deleteInstanceMailProvider(c *httpx.Ctx) error {
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	return h.deleteProvider(c, mailstore.ProviderScopeInstance, actorID)
}

// listWorkspaceMailProviders is the providers a workspace can route domains to: the instance providers
// (read-only) and its own. Owners and admins.
func (h *handlers) listWorkspaceMailProviders(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	ctx := c.Context()
	providers, err := h.Mail.ProvidersForWorkspace(ctx, call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	list := mailProviderList{Providers: []mailProviderView{}, Listener: h.listenerSummary()}
	if list.WorkspaceProvidersEnabled, err = h.Instance.MailWorkspaceProvidersEnabled(ctx); err != nil {
		return problem(err)
	}
	for _, provider := range providers {
		list.Providers = append(list.Providers, h.providerView(provider, provider.WorkspaceID != nil, nil))
	}
	return c.OK(list)
}

// createWorkspaceMailProvider adds a provider of the workspace, with its own provider account.
func (h *handlers) createWorkspaceMailProvider(c *httpx.Ctx) error {
	var body createMailProviderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.createProvider(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID, &body)
}

func (h *handlers) updateWorkspaceMailProvider(c *httpx.Ctx) error {
	var body updateMailProviderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.updateProvider(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID, &body)
}

func (h *handlers) deleteWorkspaceMailProvider(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	return h.deleteProvider(c, mailstore.ProviderScopeWorkspace(call.WorkspaceID), call.ActorID)
}
