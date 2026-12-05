package mailroutes

// The listener's certificate in Admin → Mail (root only), and the
// public HTTP-01 challenge answer.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/mailcert"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "GET /api/v1/admin/mail/certificate", handler: (*handlers).getMailCertificate},
		route{pattern: "POST /api/v1/admin/mail/certificate", handler: (*handlers).startMailCertificate},
		route{pattern: "POST /api/v1/admin/mail/certificate/verify", handler: (*handlers).verifyMailCertificate},
		route{pattern: "DELETE /api/v1/admin/mail/certificate/order",
			handler: (*handlers).cancelMailCertificateOrder},
		route{pattern: "PUT /api/v1/admin/mail/hostname", handler: (*handlers).setMailHostname},
		route{pattern: "PUT /api/v1/admin/mail/certificate/dns-provider", handler: (*handlers).setMailDnsProvider},
		route{pattern: "DELETE /api/v1/admin/mail/certificate/dns-provider",
			handler: (*handlers).clearMailDnsProvider},
		route{pattern: "GET /.well-known/acme-challenge/{token}", handler: (*handlers).acmeHttpChallenge,
			undocumented: true},
	)
}

// mailCertificateMethod is MailCertificateMethod: http (HTTP-01) or dns (DNS-01).
type mailCertificateMethod mailstore.ChallengeMethod

func (m *mailCertificateMethod) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch method := mailstore.ChallengeMethod(value); method {
	case mailstore.ChallengeMethodHttp, mailstore.ChallengeMethodDns:
		*m = mailCertificateMethod(method)
		return nil
	}
	return errors.New("unknown variant")
}

// mailDnsProviderKind is MailDnsProviderKind: only cloudflare.
type mailDnsProviderKind string

func (k *mailDnsProviderKind) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value != string(mailstore.DnsProviderKindCloudflare) {
		return errors.New("unknown variant")
	}
	*k = mailDnsProviderKind(value)
	return nil
}

// mailCertificateActive is the certificate in use.
type mailCertificateActive struct {
	// Names is the DNS names, lower case.
	Names    []string         `json:"names"`
	NotAfter timestamp.Millis `json:"not_after"`
	// CoversHostname: one of Names matches the mail host name.
	CoversHostname bool `json:"covers_hostname"`
	// IssuedAt and Method are null for a certificate from files.
	IssuedAt *timestamp.Millis          `json:"issued_at"`
	Method   *mailstore.ChallengeMethod `json:"method"`
}

// mailCertificatePending is an order that waits for its challenge.
type mailCertificatePending struct {
	Method mailstore.ChallengeMethod `json:"method"`
	// DnsName and DnsValue are the TXT record to add (DNS-01).
	DnsName   *string          `json:"dns_name"`
	DnsValue  *string          `json:"dns_value"`
	StartedAt timestamp.Millis `json:"started_at"`
}

// mailCertificateDnsProvider is the DNS provider that publishes the DNS-01 TXT record by itself. Its API token is
// never sent back.
type mailCertificateDnsProvider struct {
	Kind   string `json:"kind"`
	ZoneID string `json:"zone_id"`
	// ZoneName is the zone's name from DNS; null when the lookup found none.
	ZoneName *string `json:"zone_name"`
}

// mailCertificate is the SMTP listener's certificate.
type mailCertificate struct {
	// Source is environment (ORBIT_MAIL_TLS_CERT / ORBIT_MAIL_TLS_KEY), orbit (from the ACME CA) or none.
	Source string `json:"source"`
	// Hostname is the name the certificate is for.
	Hostname *string                 `json:"hostname"`
	Active   *mailCertificateActive  `json:"active"`
	Pending  *mailCertificatePending `json:"pending"`
	// LastError is why the last request or renewal failed; cleared by the next success.
	LastError     *string           `json:"last_error"`
	LastAttemptAt *timestamp.Millis `json:"last_attempt_at"`
	// RenewAfter is when Orbit renews it; null unless Orbit got it.
	RenewAfter  *timestamp.Millis           `json:"renew_after"`
	DnsProvider *mailCertificateDnsProvider `json:"dns_provider"`
}

type setMailDnsProviderBody struct {
	Provider mailDnsProviderKind `json:"provider"`
	// ZoneID is the zone's ID at Cloudflare.
	ZoneID string `json:"zone_id"`
	// APIToken is a Cloudflare API token with Zone → DNS → Edit for this zone.
	APIToken string `json:"api_token"`
}

type setMailHostnameBody struct {
	// Hostname is the mail server's host name; null removes it.
	Hostname *string `json:"hostname"`
}

type startMailCertificateBody struct {
	Method mailCertificateMethod `json:"method"`
}

// seconds is Unix seconds as a time (saturating).
func seconds(secs int64) timestamp.Millis {
	const limit = int64(^uint64(0)>>1) / 1000
	switch {
	case secs > limit:
		return timestamp.Millis(int64(^uint64(0) >> 1))
	case secs < -limit:
		return timestamp.Millis(-int64(^uint64(0)>>1) - 1)
	}
	return timestamp.Millis(secs * 1000)
}

func activeView(info smtp.CertInfo, hostname *string, issued *mailstore.IssuedCert) *mailCertificateActive {
	active := &mailCertificateActive{Names: info.Names, NotAfter: seconds(info.NotAfter),
		CoversHostname: hostname != nil && info.Covers(*hostname)}
	if active.Names == nil {
		active.Names = []string{}
	}
	if issued != nil {
		issuedAt, method := issued.IssuedAt, issued.Method
		active.IssuedAt, active.Method = &issuedAt, &method
	}
	return active
}

// certificates is the certificate service; its routes answer 404 (mail_not_found) without one.
func (h *handlers) certificates() (*mailcert.MailCertificates, error) {
	if h.Certificates == nil {
		return nil, problem(mailstore.ErrNotFound)
	}
	return h.Certificates, nil
}

func (h *handlers) certificateView(c *httpx.Ctx) error {
	certificates, err := h.certificates()
	if err != nil {
		return err
	}
	row, err := certificates.State(c.Context())
	if err != nil {
		return problem(err)
	}
	var hostname *string
	if name := certificates.Hostname(); name != "" {
		hostname = &name
	}
	source := certificates.Source(&row)
	view := mailCertificate{Hostname: hostname, LastError: row.LastError, LastAttemptAt: row.LastAttemptAt}
	switch source {
	case mailcert.SourceEnvironment:
		view.Source = "environment"
		if h.Listener != nil {
			if info, ok := h.Listener.Cert(); ok {
				view.Active = activeView(info, hostname, nil)
			}
		}
	default:
		view.Source = "none"
		if source == mailcert.SourceOrbit {
			view.Source = "orbit"
		}
		if row.Issued != nil {
			if info, err := smtp.PemCertInfo([]byte(row.Issued.CertPEM)); err == nil {
				view.Active = activeView(info, hostname, row.Issued)
			}
		}
	}
	if order := row.Pending; order != nil {
		pending := &mailCertificatePending{Method: order.Method, StartedAt: order.StartedAt}
		if order.Method == mailstore.ChallengeMethodDns {
			name, value := order.Name, order.Value
			pending.DnsName, pending.DnsValue = &name, &value
		}
		view.Pending = pending
	}
	if source == mailcert.SourceOrbit && row.Issued != nil {
		renew := seconds(mailcert.RenewAfter(row.Issued.NotBefore, row.Issued.NotAfter))
		view.RenewAfter = &renew
	}
	if provider := row.Dns; provider != nil {
		view.DnsProvider = &mailCertificateDnsProvider{Kind: string(provider.Kind), ZoneID: provider.ZoneID,
			ZoneName: provider.ZoneName}
	}
	return c.OK(view)
}

// refused is the problem of a refused certificate action.
func refused(err error) error {
	var certificateError *mailcert.CertificateError
	if !errors.As(err, &certificateError) || certificateError.Kind == mailcert.KindMail {
		if certificateError != nil {
			err = certificateError.Err
		}
		return problem(err)
	}
	status, code, detail := certificateError.Refusal()
	if certificateError.Kind == mailcert.KindDnsProviderRejected {
		return httpx.NewError(status, code, "DNS provider refused", "").WithDetail(detail)
	}
	return httpx.NewError(status, code, "Certificate request refused", detail)
}

// getMailCertificate is the listener's certificate: where it comes from, the pending order and the last result.
func (h *handlers) getMailCertificate(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	return h.certificateView(c)
}

// startMailCertificate gets a certificate for the mail host name from the ACME CA. http validates and issues in
// this request; dns answers with the TXT record to add, then call verify. A CA failure is in last_error.
func (h *handlers) startMailCertificate(c *httpx.Ctx) error {
	var body startMailCertificateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	certificates, err := h.certificates()
	if err != nil {
		return err
	}
	if err := certificates.Start(c.Context(), mailstore.ChallengeMethod(body.Method), &actorID,
		c.RequestID()); err != nil {
		return refused(err)
	}
	return h.certificateView(c)
}

// verifyMailCertificate checks the TXT record of the pending DNS order, then lets the CA validate it and stores
// the certificate.
func (h *handlers) verifyMailCertificate(c *httpx.Ctx) error {
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	certificates, err := h.certificates()
	if err != nil {
		return err
	}
	if err := certificates.VerifyDns(c.Context(), &actorID, c.RequestID()); err != nil {
		return refused(err)
	}
	return h.certificateView(c)
}

// setMailDnsProvider connects a Cloudflare API token, so the DNS method and the renewal create the TXT record by
// themselves. Orbit checks the token on the zone first.
func (h *handlers) setMailDnsProvider(c *httpx.Ctx) error {
	var body setMailDnsProviderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	certificates, err := h.certificates()
	if err != nil {
		return err
	}
	if err := certificates.SetDnsProvider(c.Context(), body.ZoneID, body.APIToken, &actorID,
		c.RequestID()); err != nil {
		return refused(err)
	}
	return h.certificateView(c)
}

// setMailHostname sets the mail server's host name (when ORBIT_MAIL_HOSTNAME is not set). A pending order for
// another name is dropped; with Cloudflare connected, Cloudflare must accept the new name's challenge record
// first.
func (h *handlers) setMailHostname(c *httpx.Ctx) error {
	var body setMailHostnameBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	certificates, err := h.certificates()
	if err != nil {
		return err
	}
	if _, err := certificates.SetHostname(c.Context(), body.Hostname, &actorID, c.RequestID()); err != nil {
		return refused(err)
	}
	return h.certificateView(c)
}

// clearMailDnsProvider removes the DNS provider and its token.
func (h *handlers) clearMailDnsProvider(c *httpx.Ctx) error {
	actorID, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	certificates, err := h.certificates()
	if err != nil {
		return err
	}
	if err := certificates.ClearDnsProvider(c.Context(), &actorID, c.RequestID()); err != nil {
		return refused(err)
	}
	return h.certificateView(c)
}

// cancelMailCertificateOrder cancels the pending order.
func (h *handlers) cancelMailCertificateOrder(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	certificates, err := h.certificates()
	if err != nil {
		return err
	}
	if err := certificates.Cancel(c.Context()); err != nil {
		return refused(err)
	}
	return h.certificateView(c)
}

// acmeHttpChallenge is the HTTP-01 answer for the pending order's token; 404 for any other token. Public, over
// plain HTTP.
func (h *handlers) acmeHttpChallenge(c *httpx.Ctx) error {
	if h.Certificates == nil {
		return c.Status(http.StatusNotFound)
	}
	keyAuthorization, err := h.Certificates.HttpChallenge(c.Context(), c.Path("token"))
	if err != nil {
		slog.Warn("ACME challenge lookup failed", "error", err)
		return c.Status(http.StatusServiceUnavailable)
	}
	if keyAuthorization == nil {
		return c.Status(http.StatusNotFound)
	}
	c.W.Header().Set("Content-Type", "text/plain; charset=utf-8")
	c.W.WriteHeader(http.StatusOK)
	_, err = c.W.Write([]byte(*keyAuthorization))
	return err
}
