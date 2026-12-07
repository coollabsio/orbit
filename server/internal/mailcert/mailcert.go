// Package mailcert keeps the SMTP listener's certificate from Admin → Mail, an ACME
// (Let's Encrypt) certificate for the mail host name (maildns.MailHostname). HTTP-01 goes through the reverse proxy
// (/.well-known/acme-challenge/{token}, answered from the database, so any server of a cluster answers). DNS-01
// works without port 80: with a DNS provider (a Cloudflare API token), Orbit creates the TXT record, waits until
// DNS shows it and deletes it afterwards; without one, the admin adds the record and clicks Verify.
//
// ORBIT_MAIL_TLS_CERT / ORBIT_MAIL_TLS_KEY win: with them, nothing here runs. Otherwise each server loads the
// stored certificate into its listener and polls mail_certificate.version every 60 s (RunReloader), so a
// certificate that another server got reaches every listener. A daily job (RenewJob) renews it: with DNS-01 when
// a DNS provider is set, else with HTTP-01.
//
// No ACME or DNS call runs inside a database transaction. The ACME client is golang.org/x/crypto/acme: it signs
// with the account key and URL that Orbit 0.5.1 saved (AccountCredentials), so an upgraded server keeps its
// account, the pending order (its URL) and the certificate.
package mailcert

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// reloadPoll is how often each server checks for a new certificate.
	reloadPoll = 60 * time.Second
	// validationTimeout is how long the CA may take to validate a challenge, then to issue.
	validationTimeout = 60 * time.Second
	// answerWithin is below the 60 s HTTP request timeout.
	answerWithin       = 45 * time.Second
	pendingOrderKeepMs = 24 * 60 * 60 * 1000
	// dnsWait is how long Orbit waits for a TXT record it created to show in DNS, and dnsPoll how often it looks.
	dnsWait = 120 * time.Second
	dnsPoll = 5 * time.Second
	// providerOrderRunsMs is how long an order through the DNS provider can run on some server: the TXT wait,
	// then validation and issue.
	providerOrderRunsMs   = int64(dnsWait/time.Second+2*validationTimeout/time.Second+60) * 1000
	renewBeforeExpirySecs = 30 * 24 * 60 * 60
	// expiryAlertDays: the admins get an alert when the certificate expires in fewer days.
	expiryAlertDays = 14
	// RenewJob is the daily renewal job.
	RenewJob = "mail.certificate.renew"
)

// RenewAfter is when Orbit renews a certificate (Unix seconds): after 2/3 of its lifetime, or 30 days before it
// expires, whichever comes first, but not before half of its lifetime.
func RenewAfter(notBefore, notAfter int64) int64 {
	lifetime := max(notAfter-notBefore, 0)
	// Without the floor, a certificate of 45 days or less would be renewed on each daily run.
	return max(min(notBefore+lifetime*2/3, notAfter-renewBeforeExpirySecs), notBefore+lifetime/2)
}

// CertificateSource is where the listener's certificate comes from.
type CertificateSource int

const (
	// SourceEnvironment: ORBIT_MAIL_TLS_CERT / ORBIT_MAIL_TLS_KEY; Admin → Mail cannot change it.
	SourceEnvironment CertificateSource = iota
	// SourceOrbit: Admin → Mail got it.
	SourceOrbit
	SourceNone
)

// AlertKind is admin_alerts::AlertKind (its as_str).
type AlertKind string

const (
	AlertCertificateRenewalFailed AlertKind = "certificate_renewal_failed"
	AlertCertificateExpiring      AlertKind = "certificate_expiring"
	AlertDnsRecordLeft            AlertKind = "dns_record_left"
)

// AdminAlerts is admin_alerts::AdminAlerts as this package uses it (D1 owns it): Raise opens or updates the alert
// of kind, Resolve ends it. Both log their own errors.
type AdminAlerts interface {
	Raise(ctx context.Context, kind AlertKind, message string)
	Resolve(ctx context.Context, kind AlertKind)
}

// MailCertificates is the certificate service of one server. Shared by the admin routes, the challenge route,
// the renewal job and the reload loop.
type MailCertificates struct {
	mail            *mailstore.Store
	hostname        *maildns.MailHostname
	fromEnvironment bool
	directory       string
	http            *http.Client
	userAgent       string
	cloudflare      *Cloudflare
	dns             maildns.DnsLookup
	// tls is this server's listener, when it uses the stored certificate.
	tls *smtp.TlsAcceptorHandle
	// loaded is the version in tls (-1: none read yet).
	loaded atomic.Int64
	// busy: one certificate request at a time on this server.
	busy   sync.Mutex
	alerts AdminAlerts
}

// New is MailCertificates::new. tls is the listener's handle when this server runs the listener without
// certificate files (nil otherwise); version is the app version, for the User-Agent.
func New(mail *mailstore.Store, cfg *config.MailConfig, hostname *maildns.MailHostname, dns maildns.DnsLookup,
	tlsHandle *smtp.TlsAcceptorHandle, version string) (*MailCertificates, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.ACMERootCA != "" {
		pem, err := os.ReadFile(cfg.ACMERootCA)
		if err != nil {
			return nil, fmt.Errorf("ORBIT_MAIL_ACME_ROOT_CA %s: %w", cfg.ACMERootCA, err)
		}
		// reqwest adds the bundle to the built-in roots.
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ORBIT_MAIL_ACME_ROOT_CA %s: no certificate found", cfg.ACMERootCA)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: transport}
	userAgent := "orbit/" + version
	c := &MailCertificates{mail: mail, hostname: hostname, fromEnvironment: cfg.TLSCert != nil,
		directory: cfg.ACMEDirectory, http: client, userAgent: userAgent,
		cloudflare: newCloudflare(client, userAgent, cloudflareAPI), dns: dns, tls: tlsHandle}
	c.loaded.Store(-1)
	return c, nil
}

// WithAlerts tells the instance admins about a failed renewal, a certificate that soon expires and a TXT record
// that Orbit could not delete. Without it, no alert is raised.
func (c *MailCertificates) WithAlerts(alerts AdminAlerts) *MailCertificates {
	c.alerts = alerts
	return c
}

// WithCloudflareAPI sends the Cloudflare calls to base (tests).
func (c *MailCertificates) WithCloudflareAPI(base string) *MailCertificates {
	c.cloudflare = newCloudflare(c.http, c.userAgent, base)
	return c
}

// Hostname is the mail host name ("" for none).
func (c *MailCertificates) Hostname() string { return c.hostname.Get() }

// MailHostname is the shared host name of this server.
func (c *MailCertificates) MailHostname() *maildns.MailHostname { return c.hostname }

func (c *MailCertificates) Source(state *mailstore.CertificateState) CertificateSource {
	switch {
	case c.fromEnvironment:
		return SourceEnvironment
	case state.Issued != nil:
		return SourceOrbit
	default:
		return SourceNone
	}
}

func (c *MailCertificates) State(ctx context.Context) (mailstore.CertificateState, error) {
	return c.mail.CertificateState(ctx)
}

// HttpChallenge is the key authorization for a pending HTTP-01 token; nil when there is none.
func (c *MailCertificates) HttpChallenge(ctx context.Context, token string) (*string, error) {
	if c.fromEnvironment {
		return nil, nil
	}
	return c.mail.HttpChallenge(ctx, token)
}

// Start starts an order. HTTP-01 runs to the end; DNS-01 stores the TXT record to add and waits for VerifyDns
// (or, with a DNS provider, runs to the end). An ACME failure is kept in last_error, not returned. actorID nil is
// the daily renewal.
func (c *MailCertificates) Start(ctx context.Context, method mailstore.ChallengeMethod, actorID *id.ID,
	requestID string) error {
	hostname, err := c.checkAllowed()
	if err != nil {
		return err
	}
	if !c.busy.TryLock() {
		return ErrBusy
	}
	state, err := c.mail.CertificateState(ctx)
	if err == nil {
		err = refuseRunningProviderOrder(&state)
	}
	if err != nil {
		c.busy.Unlock()
		return mailErr(err)
	}
	return c.finish(ctx, func(ctx context.Context) error {
		defer c.busy.Unlock()
		outcome := c.runStart(ctx, method, hostname, actorID, requestID)
		// no actor: the daily renewal, which no admin watches
		if actorID == nil && outcome != nil {
			c.alert(ctx, AlertCertificateRenewalFailed,
				fmt.Sprintf("The renewal of the mail certificate for %s failed: %s", hostname, failureText(outcome)))
		}
		return c.record(ctx, outcome)
	})
}

// VerifyDns checks the TXT record of the pending DNS-01 order, then lets the CA validate it and stores the
// certificate. A missing record is refused before the CA is asked, so the authorization stays usable.
func (c *MailCertificates) VerifyDns(ctx context.Context, actorID *id.ID, requestID string) error {
	if _, err := c.checkAllowed(); err != nil {
		return err
	}
	if !c.busy.TryLock() {
		return ErrBusy
	}
	state, err := c.mail.CertificateState(ctx)
	if err != nil {
		c.busy.Unlock()
		return mailErr(err)
	}
	order := state.Pending
	if order == nil || order.Method != mailstore.ChallengeMethodDns {
		c.busy.Unlock()
		return ErrNoDnsOrder
	}
	records, err := maildns.NewZoneLookup(ctx, c.dns, order.Hostname).Txt(ctx, order.Name)
	if err != nil || !hasRecord(records, order.Value) {
		c.busy.Unlock()
		return ErrDnsRecordNotFound
	}
	return c.finish(ctx, func(ctx context.Context) error {
		defer c.busy.Unlock()
		outcome := func() error {
			client, err := c.account(ctx)
			if err != nil {
				return err
			}
			if err := readyChallenge(ctx, client, order.URL, challengeDns01); err != nil {
				return err
			}
			return c.complete(ctx, client, order.URL, order.Hostname, mailstore.ChallengeMethodDns, actorID,
				requestID)
		}()
		return c.record(ctx, outcome)
	})
}

// finish runs an ACME task, but answers before the HTTP request timeout: the task runs on (it is not cancelled
// with the request), and the admin page shows its pending order until it ends.
func (c *MailCertificates) finish(ctx context.Context, task func(context.Context) error) error {
	done := make(chan error, 1)
	background := context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("mail TLS certificate task failed", "error", fmt.Sprint(recovered))
				done <- nil
			}
		}()
		done <- task(background)
	}()
	timer := time.NewTimer(answerWithin)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return nil
	}
}

// SetDnsProvider stores a Cloudflare API token for automatic DNS-01, after Cloudflare answered for the zone with
// it.
func (c *MailCertificates) SetDnsProvider(ctx context.Context, zoneID, token string, actorID *id.ID,
	requestID string) error {
	hostname, err := c.checkAllowed()
	if err != nil {
		return err
	}
	zoneID, token = trim(zoneID), trim(token)
	if !IsCloudflareID(zoneID) {
		return dnsProviderRejected(
			"The zone ID has 32 characters (0–9, a–f). Cloudflare shows it on the zone's Overview page.")
	}
	if token == "" || len(token) > 200 || !isASCIIGraphic(token) {
		return dnsProviderRejected("The API token is not valid.")
	}
	if !c.busy.TryLock() {
		return ErrBusy
	}
	defer c.busy.Unlock()
	state, err := c.mail.CertificateState(ctx)
	if err != nil {
		return mailErr(err)
	}
	if err := refuseRunningProviderOrder(&state); err != nil {
		return err
	}
	if err := c.cloudflare.Check(ctx, token, zoneID, challengeName(hostname)); err != nil {
		return dnsProviderRejected(err.Error())
	}
	c.deleteLeftoverBeforeChange(ctx, &state)
	var zoneName *string
	if zone := maildns.NewZoneLookup(ctx, c.dns, hostname).Zone; zone != nil {
		zoneName = &zone.Name
	}
	return mailErr(c.mail.SetDnsProvider(ctx, &mailstore.DnsProvider{Kind: mailstore.DnsProviderKindCloudflare,
		ZoneID: zoneID, ZoneName: zoneName, Token: token}, actorID, requestID, timestamp.Now()))
}

// SetHostname saves the host name from Admin → Mail (nil or blank removes it) and returns the saved name ("" for
// none). With a DNS provider, the provider must accept the new name's challenge record first. A pending order for
// the old name is dropped.
func (c *MailCertificates) SetHostname(ctx context.Context, hostname *string, actorID *id.ID,
	requestID string) (string, error) {
	if c.hostname.Source() == maildns.HostnameSourceEnvironment {
		return "", ErrHostnameFromEnvironment
	}
	parsed := ""
	if hostname != nil && trim(*hostname) != "" {
		var ok bool
		if parsed, ok = maildns.ParseHostname(trim(*hostname)); !ok {
			return "", ErrHostnameInvalid
		}
	}
	if !c.busy.TryLock() {
		return "", ErrBusy
	}
	defer c.busy.Unlock()
	state, err := c.mail.CertificateState(ctx)
	if err != nil {
		return "", mailErr(err)
	}
	if err := refuseRunningProviderOrder(&state); err != nil {
		return "", err
	}
	if state.Dns != nil && parsed != "" {
		if err := c.cloudflare.Check(ctx, state.Dns.Token, state.Dns.ZoneID, challengeName(parsed)); err != nil {
			return "", dnsProviderRejected(fmt.Sprintf("%s Remove Cloudflare, or connect the zone of %s, first.",
				err.Error(), parsed))
		}
	}
	c.deleteLeftoverRecord(ctx, &state)
	var saved *string
	if parsed != "" {
		saved = &parsed
	}
	if err := c.mail.SetMailHostname(ctx, saved, actorID, requestID, timestamp.Now()); err != nil {
		return "", mailErr(err)
	}
	c.hostname.SetSaved(parsed)
	return parsed, nil
}

// ClearDnsProvider removes the DNS provider, after it deleted a TXT record that a stopped order left.
func (c *MailCertificates) ClearDnsProvider(ctx context.Context, actorID *id.ID, requestID string) error {
	if !c.busy.TryLock() {
		return ErrBusy
	}
	defer c.busy.Unlock()
	state, err := c.mail.CertificateState(ctx)
	if err != nil {
		return mailErr(err)
	}
	if err := refuseRunningProviderOrder(&state); err != nil {
		return err
	}
	c.deleteLeftoverBeforeChange(ctx, &state)
	return mailErr(c.mail.ClearDnsProvider(ctx, actorID, requestID, timestamp.Now()))
}

// Cancel drops the pending order.
func (c *MailCertificates) Cancel(ctx context.Context) error {
	if _, err := c.checkAllowed(); err != nil {
		return err
	}
	return mailErr(c.mail.EndPendingOrder(ctx, nil, timestamp.Now()))
}

// RenewIfDue is the renewal job: deletes a TXT record that a stopped order left, then renews when the stored
// certificate is due and no recent order is pending: with DNS-01 when a DNS provider is set, else with HTTP-01.
// The error is a database (MailError) error.
func (c *MailCertificates) RenewIfDue(ctx context.Context) error {
	hostname := c.hostname.Get()
	if hostname == "" || c.fromEnvironment {
		return nil
	}
	state, err := c.mail.CertificateState(ctx)
	if err != nil {
		return err
	}
	if state.Pending == nil && c.busy.TryLock() {
		c.deleteLeftoverRecord(ctx, &state)
		c.busy.Unlock()
	}
	issued := state.Issued
	if issued == nil {
		return nil
	}
	now := timestamp.Now()
	daysLeft := floorDiv(issued.NotAfter-int64(now)/1000, 24*60*60)
	if daysLeft < expiryAlertDays {
		when := fmt.Sprintf("expires in %d day(s)", daysLeft)
		if daysLeft < 0 {
			when = "has expired"
		}
		c.alert(ctx, AlertCertificateExpiring, fmt.Sprintf(
			"The mail certificate for %s %s, and Orbit could not renew it yet.", issued.Hostname, when))
	} else if c.alerts != nil {
		c.alerts.Resolve(ctx, AlertCertificateExpiring)
	}
	// A DNS order the admin started today may still be verified; an older one is abandoned.
	recentOrder := state.Pending != nil && int64(now)-int64(state.Pending.StartedAt) < pendingOrderKeepMs
	// A certificate for the name before a change in Admin → Mail is replaced at once.
	due := issued.Hostname != hostname || int64(now)/1000 >= RenewAfter(issued.NotBefore, issued.NotAfter)
	if recentOrder || !due {
		return nil
	}
	method := mailstore.ChallengeMethodHttp
	if state.Dns != nil {
		method = mailstore.ChallengeMethodDns
	}
	slog.Info("renewing the mail TLS certificate", "hostname", hostname, "method", string(method))
	err = c.Start(ctx, method, nil, "")
	var refused *CertificateError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &refused) && refused.Kind == KindMail:
		return refused.Err
	default:
		slog.Warn("mail TLS certificate not renewed", "error", err.Error())
		return nil
	}
}

// RenewHandler is RenewIfDue as the handler of the daily RenewJob (a maintenance kind): an error is retryable,
// with MailError's text.
func (c *MailCertificates) RenewHandler() jobs.Handler {
	return func(ctx context.Context, _ jobs.JobContext) error {
		if err := c.RenewIfDue(ctx); err != nil {
			return jobs.Retryable(mailErrorText(err))
		}
		return nil
	}
}

// ReloadIfChanged loads the stored certificate into this server's listener when its version changed. A
// certificate that does not load keeps the last good one.
func (c *MailCertificates) ReloadIfChanged(ctx context.Context) error {
	if c.tls == nil {
		return nil
	}
	version, err := c.mail.CertificateVersion(ctx)
	if err != nil {
		return err
	}
	if version == c.loaded.Load() {
		return nil
	}
	state, err := c.mail.CertificateState(ctx)
	if err != nil {
		return err
	}
	loaded := version
	if issued := state.Issued; issued != nil {
		info, err := c.tls.Replace([]byte(issued.CertPEM), []byte(issued.KeyPEM))
		if err != nil {
			slog.Warn("stored mail TLS certificate not loaded, keeping the previous one",
				"error", err.Error(), "version", issued.Version)
		} else {
			slog.Info("mail TLS certificate loaded", "names", info.Names, "not_after", info.NotAfter,
				"version", issued.Version)
		}
		loaded = issued.Version
	}
	// Also after a failure: the same broken version is not retried every poll.
	c.loaded.Store(loaded)
	return nil
}

// RunReloader reloads the mail host name and polls for a new certificate every 60 s until ctx ends. Errors are
// logged and retried on the next round. Start it as a background service.
func (c *MailCertificates) RunReloader(ctx context.Context) error {
	for {
		if err := c.hostname.Refresh(ctx, c.mail); err != nil {
			slog.Warn("mail host name not reloaded; retrying on the next round", "error", err.Error())
		}
		if err := c.ReloadIfChanged(ctx); err != nil {
			slog.Warn("mail TLS certificate check failed; retrying on the next round", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reloadPoll):
		}
	}
}

func (c *MailCertificates) checkAllowed() (string, error) {
	if c.fromEnvironment {
		return "", ErrFromEnvironment
	}
	hostname := c.hostname.Get()
	if hostname == "" {
		return "", ErrHostnameRequired
	}
	return hostname, nil
}

func (c *MailCertificates) runStart(ctx context.Context, method mailstore.ChallengeMethod, hostname string,
	actorID *id.ID, requestID string) error {
	var provider *mailstore.DnsProvider
	if method == mailstore.ChallengeMethodDns {
		state, err := c.mail.CertificateState(ctx)
		if err != nil {
			return err
		}
		c.deleteLeftoverRecord(ctx, &state)
		provider = state.Dns
	}
	client, err := c.account(ctx)
	if err != nil {
		return err
	}
	order, err := client.AuthorizeOrder(ctx, dnsIdentifier(hostname))
	if err != nil {
		return acmeErr(err)
	}
	startedAt := timestamp.Now()
	kind := challengeHttp01
	if method == mailstore.ChallengeMethodDns {
		kind = challengeDns01
	}
	authorization, err := firstAuthorization(ctx, client, order)
	if err != nil {
		return err
	}
	// Valid: the CA still trusts an earlier validation of this host; no challenge.
	if authorization.Status != statusValid {
		challenge := findChallenge(authorization, kind)
		if challenge == nil {
			return acmeFailure(fmt.Sprintf("the CA offers no %s challenge", kind.debug))
		}
		pending := &mailstore.PendingOrder{Method: method, URL: order.URI, Hostname: hostname, StartedAt: startedAt}
		if method == mailstore.ChallengeMethodHttp {
			keyAuthorization, err := client.HTTP01ChallengeResponse(challenge.Token)
			if err != nil {
				return acmeErr(err)
			}
			pending.Token, pending.KeyAuthorization = challenge.Token, keyAuthorization
			// Stored first: the CA's request may reach any server.
			if err := c.mail.SetPendingOrder(ctx, pending); err != nil {
				return err
			}
			if err := readyChallenge(ctx, client, order.URI, challengeHttp01); err != nil {
				return err
			}
		} else {
			value, err := client.DNS01ChallengeRecord(challenge.Token)
			if err != nil {
				return acmeErr(err)
			}
			pending.Name, pending.Value = challengeName(hostname), value
			if err := c.mail.SetPendingOrder(ctx, pending); err != nil {
				return err
			}
			if provider == nil {
				return nil
			}
			return c.completeThroughProvider(ctx, client, order.URI, provider, pending.Name, pending.Value,
				hostname, actorID, requestID)
		}
	}
	return c.complete(ctx, client, order.URI, hostname, method, actorID, requestID)
}

// completeThroughProvider creates the TXT record at the provider, waits until DNS shows it, lets the CA validate
// it, and deletes the record again, also when a step failed.
func (c *MailCertificates) completeThroughProvider(ctx context.Context, client *acmeClient, orderURL string,
	provider *mailstore.DnsProvider, name, value, hostname string, actorID *id.ID, requestID string) error {
	recordID, err := c.cloudflare.CreateTxt(ctx, provider.Token, provider.ZoneID, name, value)
	if err != nil {
		return acmeFailure(err.Error())
	}
	if err := c.mail.SetDnsRecordID(ctx, &recordID); err != nil {
		_ = c.deleteRecord(ctx, provider, recordID)
		return err
	}
	outcome := func() error {
		if err := c.waitForTxt(ctx, hostname, name, value); err != nil {
			return err
		}
		if err := readyChallenge(ctx, client, orderURL, challengeDns01); err != nil {
			return err
		}
		return c.complete(ctx, client, orderURL, hostname, mailstore.ChallengeMethodDns, actorID, requestID)
	}()
	_ = c.deleteRecord(ctx, provider, recordID)
	return outcome
}

func (c *MailCertificates) waitForTxt(ctx context.Context, hostname, name, value string) error {
	lookup := maildns.NewZoneLookup(ctx, c.dns, hostname)
	deadline := time.Now().Add(dnsWait)
	for {
		if records, err := lookup.Txt(ctx, name); err == nil && hasRecord(records, value) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return acmeFailure(fmt.Sprintf("The TXT record %s did not show in DNS within %d seconds.", name,
				int(dnsWait/time.Second)))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dnsPoll):
		}
	}
}

// deleteLeftoverRecord deletes the TXT record that a stopped order left at the provider.
func (c *MailCertificates) deleteLeftoverRecord(ctx context.Context, state *mailstore.CertificateState) {
	if state.Dns != nil && state.DnsRecordID != nil {
		_ = c.deleteRecord(ctx, state.Dns, *state.DnsRecordID)
	}
}

// deleteLeftoverBeforeChange deletes a leftover TXT record with the stored token before the DNS provider changes.
// Orbit forgets the record with that token, so the admins get an alert for one it cannot delete, to delete it by
// hand.
func (c *MailCertificates) deleteLeftoverBeforeChange(ctx context.Context, state *mailstore.CertificateState) {
	if state.Dns == nil || state.DnsRecordID == nil {
		return
	}
	recordID := *state.DnsRecordID
	if err := c.deleteRecord(ctx, state.Dns, recordID); err != nil {
		zone := state.Dns.ZoneID
		if state.Dns.ZoneName != nil {
			zone = *state.Dns.ZoneName
		}
		c.alert(ctx, AlertDnsRecordLeft, fmt.Sprintf(
			"Orbit could not delete its _acme-challenge TXT record (ID %s) in the Cloudflare zone %s: %s "+
				"Delete it there by hand, then dismiss this alert.", recordID, zone, err.Error()))
	}
}

func (c *MailCertificates) alert(ctx context.Context, kind AlertKind, message string) {
	if c.alerts != nil {
		c.alerts.Raise(ctx, kind, message)
	}
}

// deleteRecord deletes a TXT record at the provider. A failure is logged and the ID kept, so the next run or the
// daily job tries again.
func (c *MailCertificates) deleteRecord(ctx context.Context, provider *mailstore.DnsProvider, recordID string) error {
	if err := c.cloudflare.Delete(ctx, provider.Token, provider.ZoneID, recordID); err != nil {
		slog.Warn("DNS-01 TXT record not deleted; trying again later", "error", err.Error())
		return err
	}
	if err := c.mail.ForgetDnsRecordID(ctx, recordID); err != nil {
		slog.Warn("deleted DNS-01 TXT record not forgotten; deleting it again later", "error", err.Error())
	}
	return nil
}

// complete waits for the order to be ready, finalizes it with a new key, and stores and loads the certificate.
func (c *MailCertificates) complete(ctx context.Context, client *acmeClient, orderURL, hostname string,
	method mailstore.ChallengeMethod, actorID *id.ID, requestID string) error {
	status, err := pollReady(ctx, client, orderURL)
	if err != nil {
		return err
	}
	if status != statusReady {
		return acmeFailure(validationProblem(ctx, client, orderURL))
	}
	certPEM, keyPEM, err := finalize(ctx, client, orderURL)
	if err != nil {
		return err
	}
	info, err := smtp.PemCertInfo([]byte(certPEM))
	if err != nil {
		return acmeFailure("the CA sent a bad certificate: " + err.Error())
	}
	version, err := c.mail.StoreCertificate(ctx, &mailstore.NewCert{CertPEM: certPEM, KeyPEM: keyPEM,
		Hostname: hostname, NotBefore: info.NotBefore, NotAfter: info.NotAfter, Method: method},
		actorID, requestID, timestamp.Now())
	if err != nil {
		return err
	}
	slog.Info("mail TLS certificate issued", "hostname", hostname, "version", version, "not_after", info.NotAfter)
	if c.alerts != nil {
		c.alerts.Resolve(ctx, AlertCertificateRenewalFailed)
		c.alerts.Resolve(ctx, AlertCertificateExpiring)
	}
	if err := c.ReloadIfChanged(ctx); err != nil {
		slog.Warn("new mail TLS certificate stored but not loaded yet", "error", err.Error())
	}
	return nil
}

// record keeps an ACME failure in last_error (and drops the pending order); a database error is returned.
func (c *MailCertificates) record(ctx context.Context, outcome error) error {
	if outcome == nil {
		return nil
	}
	var failure *acmeFailureError
	if !errors.As(outcome, &failure) {
		return mailErr(outcome)
	}
	slog.Warn("mail TLS certificate request failed", "error", failure.text)
	text := failure.text
	return mailErr(c.mail.EndPendingOrder(ctx, &text, timestamp.Now()))
}

// refuseRunningProviderOrder: an order through the DNS provider that started a moment ago may still run on
// another server: its TXT record is not a leftover, and the order must not be replaced.
func refuseRunningProviderOrder(state *mailstore.CertificateState) error {
	if state.Dns != nil && state.Pending != nil && state.Pending.Method == mailstore.ChallengeMethodDns &&
		int64(timestamp.Now())-int64(state.Pending.StartedAt) < providerOrderRunsMs {
		return ErrBusy
	}
	return nil
}

func challengeName(hostname string) string { return "_acme-challenge." + hostname }

func hasRecord(records []string, value string) bool {
	for _, record := range records {
		if trim(record) == value {
			return true
		}
	}
	return false
}

// trim trims Unicode white space.
func trim(value string) string {
	return strings.TrimFunc(value, func(r rune) bool { return isRustWhitespace(r) })
}

func isASCIIGraphic(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
