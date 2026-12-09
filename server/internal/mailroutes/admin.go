package mailroutes

// The Admin mail page (instance admins, spec §8.1): the switch that lets workspaces add mail
// domains, the health card (listener, certificate, client IP, PTR) and the test message; the send tiers and
// policies (spec §5.8). And a workspace's failed receipts with Retry and its send policy (owners and admins).

import (
	"math"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailinbound"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "GET /api/v1/admin/mail", handler: (*handlers).getMailAdmin},
		route{pattern: "PUT /api/v1/admin/mail", handler: (*handlers).setMailAdmin},
		route{pattern: "POST /api/v1/admin/mail/test-address", handler: (*handlers).createMailTestAddress},
		route{pattern: "GET /api/v1/admin/mail/test-address/{test_id}", handler: (*handlers).getMailTestAddress},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/receipts",
			handler: (*handlers).listFailedMailReceipts},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/receipts/{receipt_id}/retry",
			handler: (*handlers).retryMailReceipt},
		route{pattern: "GET /api/v1/admin/mail/send-tiers", handler: (*handlers).getMailSendTiers},
		route{pattern: "PUT /api/v1/admin/mail/send-tiers", handler: (*handlers).setMailSendTiers},
		route{pattern: "GET /api/v1/admin/mail/send-policies", handler: (*handlers).listMailSendPolicies},
		route{pattern: "GET /api/v1/admin/mail/send-policies/{workspace_id}",
			handler: (*handlers).getMailSendPolicyAdmin},
		route{pattern: "PUT /api/v1/admin/mail/send-policies/{workspace_id}", handler: (*handlers).setMailSendPolicy},
		route{pattern: "POST /api/v1/admin/mail/send-policies/{workspace_id}/resume",
			handler: (*handlers).resumeMailSending},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/send-policy", handler: (*handlers).getMailSendPolicy},
	)
}

// requireRoot is require_root: an authenticated instance admin (401 without a session, 403
// installation_admin_required for anyone else). Returns the user id.
func (h *handlers) requireRoot(c *httpx.Ctx) (id.ID, error) {
	sess, err := h.Auth.Require(c)
	if err != nil {
		return id.ID{}, err
	}
	admin, err := identity.NewStore(h.Mail.Database()).IsInstallationAdmin(c.Context(), sess.User.ID)
	if err != nil {
		return id.ID{}, problem(err)
	}
	if !admin {
		return id.ID{}, httpx.NewError(http.StatusForbidden, "installation_admin_required",
			"Installation administrator required", "Only an installation administrator may do this.")
	}
	return sess.User.ID, nil
}

// mailCertView is MailCertView: the certificate the listener offers for STARTTLS.
type mailCertView struct {
	Names          []string         `json:"names"`
	ExpiresAt      timestamp.Millis `json:"expires_at"`
	CoversHostname bool             `json:"covers_hostname"`
	ExpiresSoon    bool             `json:"expires_soon"`
}

// mailListenerView is MailListenerView: this server's SMTP listener.
type mailListenerView struct {
	Running       bool          `json:"running"`
	Address       *string       `json:"address"`
	LastPeerIP    *string       `json:"last_peer_ip"`
	BridgePeers   uint64        `json:"bridge_peers"`
	LoopbackPeers uint64        `json:"loopback_peers"`
	Cert          *mailCertView `json:"cert"`
}

type mailTestDomain struct {
	ID          id.ID  `json:"id"`
	Name        string `json:"name"`
	WorkspaceID id.ID  `json:"workspace_id"`
}

// mailAdmin is MailAdmin: the Admin mail page.
type mailAdmin struct {
	MailEnabled               bool              `json:"mail_enabled"`
	WorkspaceProvidersEnabled bool              `json:"workspace_providers_enabled"`
	Enabled                   bool              `json:"enabled"`
	Hostname                  *string           `json:"hostname"`
	HostnameSource            string            `json:"hostname_source"`
	Mode                      string            `json:"mode"`
	Listener                  mailListenerView  `json:"listener"`
	Ptr                       maildns.PtrStatus `json:"ptr"`
	DirectSending             bool              `json:"direct_sending"`
	TestDomains               []mailTestDomain  `json:"test_domains"`
}

type setMailAdminBody struct {
	MailEnabled               *bool `json:"mail_enabled"`
	WorkspaceProvidersEnabled *bool `json:"workspace_providers_enabled"`
}

func (h *handlers) adminView(c *httpx.Ctx) error {
	ctx := c.Context()
	mailEnabled, err := h.Instance.MailEnabled(ctx)
	if err != nil {
		return problem(err)
	}
	providersEnabled, err := h.Instance.MailWorkspaceProvidersEnabled(ctx)
	if err != nil {
		return problem(err)
	}
	domains, err := h.Mail.TestDomains(ctx)
	if err != nil {
		return problem(err)
	}
	directSending, err := h.Mail.HasDirectRoute(ctx)
	if err != nil {
		return problem(err)
	}
	var hostname *string
	source := "none"
	if h.Settings.Hostname != nil {
		if name := h.Settings.Hostname.Get(); name != "" {
			hostname = &name
		}
		switch h.Settings.Hostname.Source() {
		case maildns.HostnameSourceEnvironment:
			source = "environment"
		case maildns.HostnameSourceSettings:
			source = "settings"
		}
	}
	listener := h.Listener
	if listener == nil {
		listener = mailinbound.NewMailListenerStatus(nil)
	}
	view := mailListenerView{Running: listener.Running(), BridgePeers: listener.BridgePeers(),
		LoopbackPeers: listener.LoopbackPeers()}
	if address := listener.LocalAddr(); address != nil {
		text := address.String()
		view.Address = &text
	}
	if ip := listener.LastPeerIP(); ip != nil {
		text := ip.String()
		view.LastPeerIP = &text
	}
	if cert, ok := listener.Cert(); ok {
		// not_after.saturating_mul(1000)
		expiresAt := cert.NotAfter * 1000
		if cert.NotAfter > math.MaxInt64/1000 {
			expiresAt = math.MaxInt64
		} else if cert.NotAfter < math.MinInt64/1000 {
			expiresAt = math.MinInt64
		}
		names := cert.Names
		if names == nil {
			names = []string{}
		}
		view.Cert = &mailCertView{Names: names, ExpiresAt: timestamp.Millis(expiresAt),
			CoversHostname: hostname != nil && cert.Covers(*hostname),
			ExpiresSoon:    cert.ExpiresSoon(timestamp.Now().Int64() / 1000)}
	}
	ptr := maildns.PtrStatus{Status: maildns.PtrUnknown, Addresses: []maildns.PtrAddress{}}
	switch {
	case hostname == nil:
		ptr = maildns.PtrStatus{Status: maildns.PtrNoHostname, Addresses: []maildns.PtrAddress{}}
	case h.DNS != nil:
		ptr = maildns.CheckPtr(ctx, h.DNS, *hostname)
	}
	mode := "relay"
	if h.Settings.Mode == config.MailModeDirect {
		mode = "direct"
	}
	admin := mailAdmin{MailEnabled: mailEnabled, WorkspaceProvidersEnabled: providersEnabled,
		Enabled: h.Settings.Enabled, Hostname: hostname, HostnameSource: source, Mode: mode, Listener: view,
		Ptr: ptr, DirectSending: directSending, TestDomains: []mailTestDomain{}}
	for _, domain := range domains {
		admin.TestDomains = append(admin.TestDomains, mailTestDomain{ID: domain.ID, Name: domain.Name,
			WorkspaceID: domain.WorkspaceID})
	}
	return c.OK(admin)
}

// getMailAdmin is the Admin mail page: the switch, this server's mail settings and the health card.
func (h *handlers) getMailAdmin(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	return h.adminView(c)
}

// setMailAdmin turns Mail on or off for the installation, and whether workspaces may add their own providers
// (audit instance.mail_updated).
func (h *handlers) setMailAdmin(c *httpx.Ctx) error {
	var body setMailAdminBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if err := h.Instance.SetMailSwitches(c.Context(), actorID, body.MailEnabled, body.WorkspaceProvidersEnabled,
		c.RequestID(), timestamp.Now()); err != nil {
		return problem(err)
	}
	return h.adminView(c)
}

type createMailTestBody struct {
	DomainID string `json:"domain_id"`
}

type mailTestAddress struct {
	ID        id.ID            `json:"id"`
	Address   string           `json:"address"`
	ExpiresAt timestamp.Millis `json:"expires_at"`
}

type mailTlsView struct {
	Version string `json:"version"`
	Cipher  string `json:"cipher"`
}

// mailTestResult is MailTestResult: what the test message showed.
type mailTestResult struct {
	ID         id.ID                      `json:"id"`
	Address    string                     `json:"address"`
	Status     mailstore.HealthTestStatus `json:"status"`
	ExpiresAt  timestamp.Millis           `json:"expires_at"`
	ReceivedAt *timestamp.Millis          `json:"received_at"`
	PeerIP     *string                    `json:"peer_ip"`
	Helo       *string                    `json:"helo"`
	MailFrom   *string                    `json:"mail_from"`
	TLS        *mailTlsView               `json:"tls"`
	Auth       *mailstore.MailAuthSummary `json:"auth"`
}

func testResult(test mailstore.HealthTest) mailTestResult {
	view := mailTestResult{ID: test.ID, Address: test.Address, Status: test.Status, ExpiresAt: test.ExpiresAt,
		ReceivedAt: test.ReceivedAt}
	if result := test.Result; result != nil {
		peer, helo := result.PeerIP, result.Helo
		view.PeerIP, view.Helo, view.MailFrom = &peer, &helo, result.MailFrom
		if result.TLS != nil {
			view.TLS = &mailTlsView{Version: result.TLS.Version, Cipher: result.TLS.Cipher}
		}
		auth := mailstore.MailAuthSummaryFromOutcome(result.Auth)
		view.Auth = &auth
	}
	return view
}

// createMailTestAddress makes a one-time test address on a verified domain, valid for one hour. Mail to it is
// recorded for the health card and delivered to no mailbox.
func (h *handlers) createMailTestAddress(c *httpx.Ctx) error {
	var body createMailTestBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	domainID, err := id.Parse(body.DomainID)
	if err != nil {
		return problem(mailstore.Invalid("domain_id"))
	}
	test, err := h.Mail.CreateHealthTest(c.Context(), domainID)
	if err != nil {
		return problem(err)
	}
	return c.Created(mailTestAddress{ID: test.ID, Address: test.Address, ExpiresAt: test.ExpiresAt})
}

// getMailTestAddress is the test message's result: `waiting` until it arrives.
func (h *handlers) getMailTestAddress(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	testID, err := pathID(c, "test_id")
	if err != nil {
		return err
	}
	test, err := h.Mail.HealthTest(c.Context(), testID)
	if err != nil {
		return problem(err)
	}
	return c.OK(testResult(test))
}

// mailFailedReceipt is MailFailedReceipt: a received message that did not reach its mailboxes.
type mailFailedReceipt struct {
	ID         id.ID                    `json:"id"`
	Status     mailstore.ReceiptProblem `json:"status"`
	MailFrom   *string                  `json:"mail_from"`
	Size       int64                    `json:"size"`
	Error      *string                  `json:"error"`
	Attempts   int64                    `json:"attempts"`
	ReceivedAt timestamp.Millis         `json:"received_at"`
	UpdatedAt  timestamp.Millis         `json:"updated_at"`
}

type mailRejectedDelivery struct {
	ProviderName string                 `json:"provider_name"`
	MailFrom     *string                `json:"mail_from"`
	Recipient    string                 `json:"recipient"`
	Reason       mailstore.RejectReason `json:"reason"`
	ReceivedAt   timestamp.Millis       `json:"received_at"`
}

type mailFailedReceipts struct {
	Count    int64                  `json:"count"`
	Receipts []mailFailedReceipt    `json:"receipts"`
	Rejected []mailRejectedDelivery `json:"rejected"`
}

// listFailedMailReceipts is Failed messages: received messages that did not reach their mailboxes, newest first.
func (h *handlers) listFailedMailReceipts(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	list, err := h.Mail.FailedReceipts(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	view := mailFailedReceipts{Count: list.Count, Receipts: []mailFailedReceipt{}, Rejected: []mailRejectedDelivery{}}
	for _, receipt := range list.Receipts {
		view.Receipts = append(view.Receipts, mailFailedReceipt{ID: receipt.ID, Status: receipt.Problem,
			MailFrom: receipt.MailFrom, Size: receipt.Size, Error: receipt.Error, Attempts: receipt.Attempts,
			ReceivedAt: receipt.ReceivedAt, UpdatedAt: receipt.UpdatedAt})
	}
	for _, rejected := range list.Rejected {
		view.Rejected = append(view.Rejected, mailRejectedDelivery{ProviderName: rejected.ProviderName,
			MailFrom: rejected.MailFrom, Recipient: rejected.Recipient, Reason: rejected.Reason,
			ReceivedAt: rejected.ReceivedAt})
	}
	return c.OK(view)
}

// retryMailReceipt is Retry: it ingests a failed or stuck message again.
func (h *handlers) retryMailReceipt(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	receiptID, err := pathID(c, "receipt_id")
	if err != nil {
		return err
	}
	if err := h.Mail.RetryReceipt(c.Context(), call.WorkspaceID, call.ActorID, receiptID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// mailSendPolicy is MailSendPolicy: a workspace's send policy (spec §5.8).
type mailSendPolicy struct {
	WorkspaceID      id.ID              `json:"workspace_id"`
	WorkspaceName    string             `json:"workspace_name"`
	Tier             mailstore.SendTier `json:"tier"`
	Limits           *mailstore.Limits  `json:"limits"`
	UseHour          int64              `json:"use_hour"`
	UseDay           int64              `json:"use_day"`
	Recipients7d     int64              `json:"recipients_7d"`
	HardBounceRate7d jsonx.Float        `json:"hard_bounce_rate_7d"`
	ComplaintRate7d  jsonx.Float        `json:"complaint_rate_7d"`
	PausedAt         *timestamp.Millis  `json:"paused_at"`
	PauseReason      *string            `json:"pause_reason"`
	FirstReleaseAt   *timestamp.Millis  `json:"first_release_at"`
	SharedDomains    int64              `json:"shared_domains"`
}

type mailSendPolicyList struct {
	Items []mailSendPolicy `json:"items"`
}

type setMailSendPolicyBody struct {
	Tier         mailstore.SendTier `json:"tier"`
	CustomLimits *mailstore.Limits  `json:"custom_limits"`
}

func policyView(policy mailstore.SendPolicyView) mailSendPolicy {
	return mailSendPolicy{WorkspaceID: policy.WorkspaceID, WorkspaceName: policy.WorkspaceName, Tier: policy.Tier,
		Limits: policy.Limits, UseHour: policy.UseHour, UseDay: policy.UseDay, Recipients7d: policy.Recipients7d,
		HardBounceRate7d: jsonx.Float(policy.HardBounceRate7d), ComplaintRate7d: jsonx.Float(policy.ComplaintRate7d),
		PausedAt: policy.PausedAt, PauseReason: policy.PauseReason, FirstReleaseAt: policy.FirstReleaseAt,
		SharedDomains: policy.SharedDomains}
}

// pathWorkspace is path_workspace: the workspace id of an admin route; one that does not parse names nothing.
func pathWorkspace(c *httpx.Ctx) (id.ID, error) { return pathID(c, "workspace_id") }

// listMailSendPolicies is every workspace's send tier, use and rates, paused ones first (instance admins).
func (h *handlers) listMailSendPolicies(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	items, err := h.Mail.ListSendPolicies(c.Context(), now)
	if err != nil {
		return problem(err)
	}
	list := mailSendPolicyList{Items: []mailSendPolicy{}}
	for _, item := range items {
		list.Items = append(list.Items, policyView(item))
	}
	return c.OK(list)
}

// getMailSendPolicyAdmin is one workspace's send policy (instance admins).
func (h *handlers) getMailSendPolicyAdmin(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	workspaceID, err := pathWorkspace(c)
	if err != nil {
		return err
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	view, err := h.Mail.SendPolicy(c.Context(), workspaceID, now)
	if err != nil {
		return problem(err)
	}
	return c.OK(policyView(view))
}

// setMailSendPolicy sets a workspace's tier and, for `custom`, its numbers (instance admins).
func (h *handlers) setMailSendPolicy(c *httpx.Ctx) error {
	var body setMailSendPolicyBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	workspaceID, err := pathWorkspace(c)
	if err != nil {
		return err
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	view, err := h.Mail.SetSendPolicy(c.Context(), workspaceID, actorID, body.Tier, body.CustomLimits,
		c.RequestID(), now)
	if err != nil {
		return problem(err)
	}
	return c.OK(policyView(view))
}

// getMailSendTiers is the tier defaults of the instance (instance admins).
func (h *handlers) getMailSendTiers(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	tiers, err := h.Mail.SendTiers(c.Context())
	if err != nil {
		return problem(err)
	}
	return c.OK(tiers)
}

// setMailSendTiers sets the numbers of the `new` and `standard` tiers (instance admins; audit
// instance.mail_send_tiers_updated).
func (h *handlers) setMailSendTiers(c *httpx.Ctx) error {
	var body mailstore.TierLimits
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	tiers, err := h.Mail.SetSendTiers(c.Context(), actorID, body, c.RequestID())
	if err != nil {
		return problem(err)
	}
	return c.OK(tiers)
}

// resumeMailSending resumes the sending of a paused workspace (instance admins). Its held messages go at the next
// sweep.
func (h *handlers) resumeMailSending(c *httpx.Ctx) error {
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	workspaceID, err := pathWorkspace(c)
	if err != nil {
		return err
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	view, err := h.Mail.ResumeSending(c.Context(), workspaceID, actorID, c.RequestID(), now)
	if err != nil {
		return problem(err)
	}
	return c.OK(policyView(view))
}

// getMailSendPolicy is the workspace's send policy, use and rates, for the banner and the limits card (owners and
// admins; read only).
func (h *handlers) getMailSendPolicy(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	now, err := h.Mail.DatabaseNow(c.Context())
	if err != nil {
		return problem(err)
	}
	view, err := h.Mail.WorkspaceSendPolicy(c.Context(), call.WorkspaceID, call.ActorID, now)
	if err != nil {
		return problem(err)
	}
	return c.OK(policyView(view))
}
