package mailsend

// The SMTP client side (one transaction for each delivery) and the relay adapter: an SMTP relay,
// PostShiba, Postmark and Resend.

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/mail"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/smtpclient"
)

const (
	// connectTimeout bounds the TCP connect, greeting and EHLO.
	connectTimeout = 60 * time.Second
	// commandTimeout bounds one command (RFC 5321 §4.5.3.2 gives 5 minutes for MAIL and RCPT).
	commandTimeout = 5 * time.Minute
	// dataTimeout bounds the message text and the final reply.
	dataTimeout = 15 * time.Minute
	// relayAddresses is how many addresses of one relay host are tried before giving up.
	relayAddresses = 3
	// quitTimeout is the wait for the answer to QUIT when a connection is given up or ends.
	quitTimeout = 10 * time.Second
)

// tlsMode is how a connection is secured.
type tlsMode int

const (
	// tlsWrapper is TLS from the first byte, certificate checked.
	tlsWrapper tlsMode = iota
	// tlsRequired is STARTTLS, certificate checked; no STARTTLS offered: no delivery.
	tlsRequired
	// tlsOpportunistic is STARTTLS when offered, certificate not checked (RFC 7435, as an MTA does to MX hosts).
	tlsOpportunistic
	tlsPlain
)

// target is one server to deliver to: the checked address, and the name for TLS.
type target struct {
	ip   netip.Addr
	port uint16
	// tlsName is the host name: TLS SNI and certificate check only, never resolved.
	tlsName    string
	mode       tlsMode
	hello      string
	login      *[2]string
	mechanisms []smtpclient.Mechanism
}

// connectFailure is why a connection gave no transaction (nothing was sent).
type connectFailure struct {
	response string
	// tlsFailed: the STARTTLS handshake failed, the connection may be tried again without TLS.
	tlsFailed bool
}

func stepText(err error) string { return err.Error() }

// stepOutcome is a failed step's outcome: a 5xx bounces, anything else defers.
func stepOutcome(err error) RecipientOutcome {
	if smtpclient.IsPermanent(err) {
		return Bounce(err.Error())
	}
	return Defer(err.Error())
}

func tlsConfig(name string, verify bool) *tls.Config {
	return &tls.Config{ServerName: name, InsecureSkipVerify: !verify} //nolint:gosec // opportunistic TLS to MX hosts
}

// transaction connects to t and runs one transaction for recipients. failure non-nil: nothing was sent.
func transaction(ctx context.Context, t *target, outgoing *Outgoing, recipients []string) ([]Result, *connectFailure) {
	address := net.JoinHostPort(t.ip.String(), strconv.Itoa(int(t.port)))
	display := netip.AddrPortFrom(t.ip, t.port).String()
	var wrapper *tls.Config
	if t.mode == tlsWrapper {
		wrapper = tlsConfig(t.tlsName, true)
	}
	conn, err := smtpclient.Connect(ctx, address, connectTimeout, t.hello, wrapper)
	if err != nil {
		return nil, &connectFailure{response: fmt.Sprintf("Connecting to %s: %s", display, stepText(err))}
	}
	conn.SetTimeout(commandTimeout)
	var starttls *bool
	switch t.mode {
	case tlsRequired:
		if !conn.CanStartTLS() {
			conn.Quit(quitTimeout)
			return nil, &connectFailure{response: "TLS required: the server does not offer STARTTLS"}
		}
		verify := true
		starttls = &verify
	case tlsOpportunistic:
		if conn.CanStartTLS() {
			verify := false
			starttls = &verify
		}
	}
	if starttls != nil {
		if err := conn.StartTLS(ctx, tlsConfig(t.tlsName, *starttls), t.hello); err != nil {
			conn.Quit(quitTimeout)
			return nil, &connectFailure{response: fmt.Sprintf("TLS with %s failed: %s", display, stepText(err)),
				tlsFailed: true}
		}
	}
	if t.login != nil {
		if !conn.IsEncrypted() && t.mode != tlsPlain {
			conn.Quit(quitTimeout)
			return nil, &connectFailure{response: "TLS required: the login is never sent without it"}
		}
		if err := conn.Auth(t.mechanisms, t.login[0], t.login[1]); err != nil {
			conn.Quit(quitTimeout)
			return nil, &connectFailure{response: "Login refused: " + stepText(err)}
		}
	}
	outcomes := send(conn, outgoing, recipients)
	conn.Quit(quitTimeout)
	return outcomes, nil
}

// lettreAddress approximates the address check of the SMTP client library: a
// local part and a domain (a name or an IP literal).
func lettreAddress(address string) bool {
	at := strings.LastIndexByte(address, '@')
	if at <= 0 || at == len(address)-1 {
		return false
	}
	if !isASCII(address) {
		return true
	}
	_, err := mail.ParseAddress("<" + address + ">")
	return err == nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// send runs MAIL, a RCPT for each recipient, then DATA to the accepted ones. A refused RCPT gives that recipient
// its outcome by the reply's class (4xx deferred, 5xx bounced); the others still get the message in the same
// transaction.
func send(conn *smtpclient.Client, outgoing *Outgoing, recipients []string) []Result {
	var parameters []string
	international := !isASCII(outgoing.MailFrom)
	for _, address := range recipients {
		if !isASCII(address) {
			international = true
		}
	}
	if international {
		if !conn.Supports("SMTPUTF8") {
			return all(recipients, Reject("5.6.7 The server does not take international addresses (no SMTPUTF8)"))
		}
		parameters = append(parameters, "SMTPUTF8")
	}
	if !isASCII(string(outgoing.Raw)) {
		if !conn.Supports("8BITMIME") {
			return all(recipients, Reject("5.6.3 The server does not take 8-bit messages"))
		}
		parameters = append(parameters, "BODY=8BITMIME")
	}
	if outgoing.MailFrom != "" && !lettreAddress(outgoing.MailFrom) {
		return all(recipients, Reject("5.1.7 The sender address is not valid"))
	}
	if err := conn.Mail(outgoing.MailFrom, parameters...); err != nil {
		return all(recipients, stepOutcome(err))
	}
	outcomes := make([]Result, 0, len(recipients))
	var accepted []string
	for index, recipient := range recipients {
		if !lettreAddress(recipient) {
			outcomes = append(outcomes, Result{recipient, Bounce("5.1.3 The address is not valid")})
			continue
		}
		err := conn.Rcpt(recipient)
		switch {
		case err == nil:
			accepted = append(accepted, recipient)
		case smtpclient.IsReply(err):
			outcomes = append(outcomes, Result{recipient, stepOutcome(err)})
		default:
			// The connection broke: nothing was sent to anyone.
			outcome := Defer(stepText(err))
			outcomes = append(outcomes, all(accepted, outcome)...)
			return append(outcomes, all(recipients[index:], outcome)...)
		}
	}
	if len(accepted) == 0 {
		return outcomes
	}
	// The client ends the text with CRLF . CRLF itself; a final CRLF of the message would add an empty line.
	text := outgoing.Raw
	if len(text) >= 2 && text[len(text)-2] == '\r' && text[len(text)-1] == '\n' {
		text = text[:len(text)-2]
	}
	outcome := Accept(nil)
	if err := conn.Data(text, dataTimeout); err != nil {
		outcome = stepOutcome(err)
	}
	return append(outcomes, all(accepted, outcome)...)
}

// helloName is the EHLO name: the mail host name, or the machine's name.
func helloName(hostname string) string {
	if strings.TrimSpace(hostname) == "" {
		return smtpclient.Hostname()
	}
	return hostname
}

// relay is the relay adapter: one host the route names (or the provider's), TLS as the route says.
type relay struct {
	host         string
	port         uint16
	mode         tlsMode
	login        *[2]string
	mechanisms   []smtpclient.Mechanism
	hello        string
	resolver     MxLookup
	allowPrivate bool
}

// newRelay: problem non-empty when the route lacks a setting it needs (every recipient is deferred).
func newRelay(kind mailstore.SendRouteKind, settings *mailstore.RouteSettings, secrets *mailstore.RouteSecrets,
	ctx *DeliveryContext) (*relay, string) {
	both := []smtpclient.Mechanism{smtpclient.Plain, smtpclient.Login}
	routeHost := func() (string, string) {
		if settings.Host == nil || strings.TrimSpace(*settings.Host) == "" {
			return "", "The route has no host."
		}
		return *settings.Host, ""
	}
	modeOf := func(security mailstore.SmtpSecurity) tlsMode {
		switch security {
		case mailstore.SmtpSecurityTls:
			return tlsWrapper
		case mailstore.SmtpSecurityNone:
			return tlsPlain
		}
		return tlsRequired
	}
	login := func(user, password string) *[2]string { return &[2]string{user, password} }
	r := &relay{mechanisms: both}
	var problem string
	switch {
	case kind == mailstore.SendRouteKindSmtp:
		r.host, problem = routeHost()
		r.mode = modeOf(settings.Security)
		if secrets.Kind == "smtp" {
			r.login = login(secrets.Username, secrets.Password)
		}
	case kind == mailstore.SendRouteKindPostshiba && secrets.Kind == "postshiba":
		r.host, problem = routeHost()
		// PostShiba is never plain.
		r.mode = tlsRequired
		if settings.Security == mailstore.SmtpSecurityTls {
			r.mode = tlsWrapper
		}
		r.login = login(secrets.SMTPUsername, secrets.SMTPPassword)
		r.mechanisms = []smtpclient.Mechanism{smtpclient.Plain}
	case kind == mailstore.SendRouteKindPostmark && secrets.Kind == "postmark":
		r.host, r.mode = "smtp.postmarkapp.com", tlsRequired
		r.login = login(secrets.ServerToken, secrets.ServerToken)
	case kind == mailstore.SendRouteKindResend && secrets.Kind == "resend":
		r.host, r.mode = "smtp.resend.com", tlsRequired
		r.login = login("resend", secrets.APIKey)
	default:
		return nil, "The route's secrets do not match its kind."
	}
	if problem != "" {
		return nil, problem
	}
	if (kind == mailstore.SendRouteKindSmtp || kind == mailstore.SendRouteKindPostshiba) && settings.Port != nil &&
		*settings.Port != 0 {
		r.port = *settings.Port
	} else {
		switch r.mode {
		case tlsWrapper:
			r.port = 465
		case tlsPlain:
			r.port = 25
		default:
			r.port = 587
		}
	}
	r.host = strings.TrimRight(strings.TrimLeft(strings.TrimSpace(r.host), "["), "]")
	r.hello = helloName(ctx.Hostname.Get())
	r.resolver = ctx.Resolver
	r.allowPrivate = ctx.allowPrivate
	return r, ""
}

// addresses is the addresses to connect to, checked; problem non-empty: why none may be used.
func (r *relay) addresses(ctx context.Context) ([]netip.Addr, string) {
	var addresses []netip.Addr
	if ip, err := netip.ParseAddr(r.host); err == nil {
		addresses = []netip.Addr{ip}
	} else {
		found, err := r.resolver.Ips(ctx, r.host)
		if err != nil {
			return nil, fmt.Sprintf("The DNS lookup of %s failed: %s", r.host, err)
		}
		addresses = found
	}
	if len(addresses) == 0 {
		return nil, r.host + " has no address"
	}
	if r.mode == tlsPlain {
		// Plain SMTP only inside a private network, and only for an instance route.
		if !(r.allowPrivate && mailstore.AllPrivate(addresses)) {
			return nil, fmt.Sprintf("Plain SMTP to %s refused: it is only allowed to a private address", r.host)
		}
		return addresses, ""
	}
	if r.allowPrivate {
		var usable []netip.Addr
		for _, ip := range addresses {
			if addressAllowed(ip, true) {
				usable = append(usable, ip)
			}
		}
		if len(usable) == 0 {
			return nil, r.host + " refused: it has no usable address"
		}
		return usable, ""
	}
	for _, ip := range addresses {
		if !addressAllowed(ip, false) {
			return nil, r.host + " refused: it resolves to a private or reserved address"
		}
	}
	return addresses, ""
}

func (r *relay) Deliver(ctx context.Context, outgoing *Outgoing) []Result {
	addresses, problem := r.addresses(ctx)
	if problem != "" {
		// The route's host: unresolvable, refused or without an address.
		return all(outgoing.Recipients, RouteError(problem))
	}
	last := ""
	for i, ip := range addresses {
		if i == relayAddresses {
			break
		}
		t := &target{ip: ip, port: r.port, tlsName: r.host, mode: r.mode, hello: r.hello, login: r.login,
			mechanisms: r.mechanisms}
		outcomes, failure := transaction(ctx, t, outgoing, outgoing.Recipients)
		if failure == nil {
			return outcomes
		}
		last = failure.response
	}
	return all(outgoing.Recipients, Defer(last))
}
