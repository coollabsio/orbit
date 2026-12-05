package mailroutes

// Mail domains: list, add, get, remove, Check now, DKIM rotation, catch-all, receive
// route, send route, disable and enable, and the instance admin's move to another workspace.

import (
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/domains", handler: (*handlers).listMailDomains},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/domains", handler: (*handlers).createMailDomain},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}",
			handler: (*handlers).getMailDomain},
		route{pattern: "DELETE /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}",
			handler: (*handlers).deleteMailDomain},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}/check",
			handler: (*handlers).checkMailDomain},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}/dkim/rotate",
			handler: (*handlers).rotateMailDomainDkim},
		route{pattern: "PUT /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}/catch-all",
			handler: (*handlers).setMailDomainCatchAll},
		route{pattern: "PUT /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}/route",
			handler: (*handlers).setMailDomainRoute},
		route{pattern: "PUT /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}/send-route",
			handler: (*handlers).setMailDomainSendRoute},
		route{pattern: "PUT /api/v1/workspaces/{workspace_id}/mail/domains/{domain_id}/enabled",
			handler: (*handlers).setMailDomainEnabled},
		route{pattern: "PUT /api/v1/admin/mail/domains/{name}/workspace", handler: (*handlers).moveMailDomain},
	)
}

// mailDomain is MailDomain: a mail domain with the records to publish and the result of its last DNS check.
type mailDomain struct {
	ID                id.ID                  `json:"id"`
	Name              string                 `json:"name"`
	Status            mailstore.DomainStatus `json:"status"`
	VerifiedAt        *timestamp.Millis      `json:"verified_at"`
	LastVerifiedAt    *timestamp.Millis      `json:"last_verified_at"`
	SuspendedAt       *timestamp.Millis      `json:"suspended_at"`
	GraceEndsAt       *timestamp.Millis      `json:"grace_ends_at"`
	CheckedAt         *timestamp.Millis      `json:"checked_at"`
	CatchAllMailboxID *id.ID                 `json:"catch_all_mailbox_id"`
	AddressCount      int64                  `json:"address_count"`
	DmarcPolicy       *string                `json:"dmarc_policy"`
	DnsZone           *string                `json:"dns_zone"`
	Nameservers       []string               `json:"nameservers"`
	Records           []mailDnsRecord        `json:"records"`
	Provider          *mailDomainRoute       `json:"provider"`
	SendRoute         *mailDomainSendRoute   `json:"send_route"`
	OwnSendRouteID    *id.ID                 `json:"own_send_route_id"`
	DkimRotating      bool                   `json:"dkim_rotating"`
	CreatedAt         timestamp.Millis       `json:"created_at"`
}

type mailDomainRoute struct {
	ID       id.ID                  `json:"id"`
	Kind     mailstore.ProviderKind `json:"kind"`
	Name     string                 `json:"name"`
	Instance bool                   `json:"instance"`
}

type mailDomainSendRoute struct {
	ID   id.ID                   `json:"id"`
	Kind mailstore.SendRouteKind `json:"kind"`
}

type mailDnsRecord struct {
	Kind       maildns.RecordKind     `json:"kind"`
	RecordType string                 `json:"type"`
	Name       string                 `json:"name"`
	Value      string                 `json:"value"`
	TxtStrings []string               `json:"txt_strings"`
	Priority   *uint16                `json:"priority"`
	Status     mailstore.RecordStatus `json:"status"`
}

// hostname is settings.hostname.get(): "" when none is set.
func (h *handlers) hostname() string {
	if h.Settings.Hostname == nil {
		return ""
	}
	return h.Settings.Hostname.Get()
}

func (h *handlers) domainView(domain *mailstore.Domain) mailDomain {
	report := domain.Report
	records := []mailDnsRecord{}
	for _, record := range maildns.ExpectedRecords(domain, h.hostname()) {
		status := mailstore.RecordUnknown
		if report != nil {
			switch record.Kind {
			case maildns.RecordKindVerify:
				status = report.Verify
			case maildns.RecordKindMx:
				status = report.Mx
			case maildns.RecordKindDkim:
				status = report.Dkim
			case maildns.RecordKindSpf:
				status = report.Spf
			case maildns.RecordKindDmarc:
				status = report.Dmarc
			}
		}
		txt := record.RecordType == "TXT"
		txtStrings := []string{}
		if txt {
			txtStrings = maildns.TxtStrings(record.Value)
		}
		records = append(records, mailDnsRecord{Kind: record.Kind, RecordType: record.RecordType, Name: record.Name,
			Value: record.Value, TxtStrings: txtStrings, Priority: record.Priority, Status: status})
	}
	view := mailDomain{ID: domain.ID, Name: domain.Name, Status: domain.Status, VerifiedAt: domain.VerifiedAt,
		LastVerifiedAt: domain.LastVerifiedAt, SuspendedAt: domain.SuspendedAt, GraceEndsAt: domain.GraceEndsAt(),
		CheckedAt: domain.CheckedAt, CatchAllMailboxID: domain.CatchAllMailboxID, AddressCount: domain.AddressCount,
		Nameservers: []string{}, Records: records, OwnSendRouteID: domain.OwnSendRouteID,
		DkimRotating: domain.DkimRotating, CreatedAt: domain.CreatedAt}
	if report != nil {
		view.DmarcPolicy, view.DnsZone = report.DmarcPolicy, report.Zone
		if report.Nameservers != nil {
			view.Nameservers = report.Nameservers
		}
	}
	if domain.Provider != nil {
		view.Provider = &mailDomainRoute{ID: domain.Provider.ID, Kind: domain.Provider.Kind,
			Name: domain.Provider.Name, Instance: domain.Provider.Instance}
	}
	if domain.SendRoute != nil {
		view.SendRoute = &mailDomainSendRoute{ID: domain.SendRoute.ID, Kind: domain.SendRoute.Kind}
	}
	return view
}

type createMailDomainBody struct {
	Name       string  `json:"name"`
	ProviderID *string `json:"provider_id"`
}

type mailDomainRouteBody struct {
	ProviderID *string `json:"provider_id"`
}

type mailDomainSendRouteBody struct {
	RouteID *string `json:"route_id"`
}

type mailDomainCatchAllBody struct {
	MailboxID *string `json:"mailbox_id"`
}

type mailDomainEnabledBody struct {
	Enabled bool `json:"enabled"`
}

type moveMailDomainBody struct {
	WorkspaceID string `json:"workspace_id"`
}

// optionalBodyID is an optional id from the body; one that does not parse is a 422 on field.
func optionalBodyID(value *string, field string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := bodyID(*value, field)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// enterDomain is Call::enter, then the domain id of the path.
func (h *handlers) enterDomain(c *httpx.Ctx) (*call, id.ID, error) {
	call, err := h.enter(c)
	if err != nil {
		return nil, id.ID{}, err
	}
	domainID, err := pathID(c, "domain_id")
	if err != nil {
		return nil, id.ID{}, err
	}
	return call, domainID, nil
}

func (h *handlers) listMailDomains(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	domains, err := h.Mail.ListDomains(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	views := []mailDomain{}
	for index := range domains {
		views = append(views, h.domainView(&domains[index]))
	}
	return c.OK(views)
}

func (h *handlers) createMailDomain(c *httpx.Ctx) error {
	var body createMailDomainBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	providerID, err := optionalBodyID(body.ProviderID, "provider_id")
	if err != nil {
		return err
	}
	ctx := c.Context()
	// Checked before the domain exists: a refused route must not leave a domain behind.
	if providerID != nil {
		usable, err := h.Mail.ProvidersForWorkspace(ctx, call.WorkspaceID, call.ActorID)
		if err != nil {
			return problem(err)
		}
		found := false
		for _, provider := range usable {
			if provider.ID == *providerID {
				found = true
				break
			}
		}
		if !found {
			return problem(mailstore.Invalid("provider_id"))
		}
	}
	domain, err := h.Mail.CreateDomain(ctx, call.WorkspaceID, call.ActorID, body.Name, call.RequestID)
	if err != nil {
		return problem(err)
	}
	if providerID != nil {
		if err := h.Mail.SetDomainRoute(ctx, call.WorkspaceID, call.ActorID, domain.ID, providerID,
			call.RequestID); err != nil {
			return problem(err)
		}
		if domain, err = h.Mail.GetDomain(ctx, call.WorkspaceID, call.ActorID, domain.ID); err != nil {
			return problem(err)
		}
	}
	return c.Created(h.domainView(domain))
}

func (h *handlers) getMailDomain(c *httpx.Ctx) error {
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	domain, err := h.Mail.GetDomain(c.Context(), call.WorkspaceID, call.ActorID, domainID)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.domainView(domain))
}

// deleteMailDomain removes a domain that has no addresses. Mail it received stays in its mailboxes.
func (h *handlers) deleteMailDomain(c *httpx.Ctx) error {
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteDomain(c.Context(), call.WorkspaceID, call.ActorID, domainID, call.RequestID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// checkMailDomain is Check now: queues a DNS check of the domain (202). A waiting check is not queued twice.
func (h *handlers) checkMailDomain(c *httpx.Ctx) error {
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	if _, err := h.Mail.RequestDnsCheck(c.Context(), call.WorkspaceID, call.ActorID, domainID); err != nil {
		return problem(err)
	}
	return c.Status(http.StatusAccepted)
}

// rotateMailDomainDkim starts a DKIM key rotation and returns the domain with its record to publish. 409
// rotation_pending while an earlier key still waits for its record.
func (h *handlers) rotateMailDomainDkim(c *httpx.Ctx) error {
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	ctx := c.Context()
	now, err := h.Mail.DatabaseNow(ctx)
	if err != nil {
		return problem(err)
	}
	if _, err := h.Mail.RotateDkim(ctx, call.WorkspaceID, call.ActorID, domainID, call.RequestID, now); err != nil {
		return problem(err)
	}
	domain, err := h.Mail.GetDomain(ctx, call.WorkspaceID, call.ActorID, domainID)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.domainView(domain))
}

func (h *handlers) setMailDomainCatchAll(c *httpx.Ctx) error {
	var body mailDomainCatchAllBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	mailboxID, err := optionalBodyID(body.MailboxID, "mailbox_id")
	if err != nil {
		return err
	}
	domain, err := h.Mail.SetCatchAll(c.Context(), call.WorkspaceID, call.ActorID, domainID, mailboxID,
		call.RequestID)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.domainView(domain))
}

// setMailDomainRoute is where the domain's mail arrives: a provider (its MX hosts become the expected MX), or this
// server's SMTP listener with null.
func (h *handlers) setMailDomainRoute(c *httpx.Ctx) error {
	var body mailDomainRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	providerID, err := optionalBodyID(body.ProviderID, "provider_id")
	if err != nil {
		return err
	}
	ctx := c.Context()
	if err := h.Mail.SetDomainRoute(ctx, call.WorkspaceID, call.ActorID, domainID, providerID,
		call.RequestID); err != nil {
		return problem(err)
	}
	domain, err := h.Mail.GetDomain(ctx, call.WorkspaceID, call.ActorID, domainID)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.domainView(domain))
}

// setMailDomainSendRoute is the send route of the domain: an instance route or one of the workspace, or null for
// the instance default.
func (h *handlers) setMailDomainSendRoute(c *httpx.Ctx) error {
	var body mailDomainSendRouteBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	routeID, err := optionalBodyID(body.RouteID, "route_id")
	if err != nil {
		return err
	}
	ctx := c.Context()
	if err := h.Mail.SetDomainSendRoute(ctx, call.WorkspaceID, call.ActorID, domainID, routeID,
		call.RequestID); err != nil {
		return problem(err)
	}
	domain, err := h.Mail.GetDomain(ctx, call.WorkspaceID, call.ActorID, domainID)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.domainView(domain))
}

// setMailDomainEnabled disables the domain (all its mail is refused) or enables it again.
func (h *handlers) setMailDomainEnabled(c *httpx.Ctx) error {
	var body mailDomainEnabledBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, domainID, err := h.enterDomain(c)
	if err != nil {
		return err
	}
	domain, err := h.Mail.SetDomainEnabled(c.Context(), call.WorkspaceID, call.ActorID, domainID, body.Enabled,
		call.RequestID)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.domainView(domain))
}

// moveMailDomain moves a domain to another workspace. Instance admins only, and only for a domain without
// addresses: its mailboxes stay in the old workspace. The catch-all is cleared.
func (h *handlers) moveMailDomain(c *httpx.Ctx) error {
	var body moveMailDomainBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	workspaceID, err := id.Parse(body.WorkspaceID)
	if err != nil {
		return problem(mailstore.Invalid("workspace_id"))
	}
	if _, err := h.Mail.MoveDomain(c.Context(), c.Path("name"), workspaceID, actorID, c.RequestID()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}
