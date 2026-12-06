// Package mailsend delivers sent mail (spec §5.5), one adapter for each route kind,
// and the mail.send job. An adapter takes a signed message with its envelope and gives an outcome for each
// recipient; it never retries (the send job does).
//
// Every adapter that connects to a host named by an admin or by remote DNS resolves the name itself, checks every
// address (addressAllowed) and connects to that checked address. The host name is used only for TLS (SNI and the
// certificate check), so a name that changes between the check and the connection (DNS rebinding) cannot reach
// another address.
package mailsend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// responseMaxChars is the most characters of a provider's or server's response kept in an outcome.
const responseMaxChars = 500

// Outgoing is one message to deliver: the signed bytes and the envelope.
type Outgoing struct {
	// Raw is the signed message, with the provider headers already prepended.
	Raw []byte
	// MailFrom is the envelope sender, which may be the provider's; "" for <>.
	MailFrom string
	// FromDomain is the domain of the From header (Mailgun sends for it); Unicode or A-labels.
	FromDomain string
	Recipients []string
	// Correlation is what the provider's events carry back (the provider headers hold it too).
	Correlation string
}

// OutcomeKind is the variant of RecipientOutcome.
type OutcomeKind int

const (
	Accepted OutcomeKind = iota
	// Deferred is a temporary failure: try again later.
	Deferred
	// Bounced is a permanent failure.
	Bounced
)

// RecipientOutcome is what became of one recipient. The kind of a failure is data set by the code that decides
// it, never read from a response's text: a remote server's text cannot make itself a route error or one of
// Orbit's own refusals.
type RecipientOutcome struct {
	Kind OutcomeKind
	// Accepted.
	ProviderMessageID *string
	// Deferred, Bounced.
	Response string
	// Deferred: the route is at fault (its credentials, settings, host or account), not the recipient.
	RouteError bool
	// Bounced: Orbit refused the message itself (bounce_kind = 'rejected'), not the address (hard).
	Rejected bool
}

// Accept is an accepted recipient.
func Accept(providerMessageID *string) RecipientOutcome {
	return RecipientOutcome{Kind: Accepted, ProviderMessageID: providerMessageID}
}

// Defer is a temporary failure of the next hop (a 4xx, a network error, a timeout).
func Defer(response string) RecipientOutcome {
	return RecipientOutcome{Kind: Deferred, Response: clip(response)}
}

// RouteError is a temporary failure that is the route's fault.
func RouteError(response string) RecipientOutcome {
	return RecipientOutcome{Kind: Deferred, Response: clip(response), RouteError: true}
}

// Bounce is a permanent refusal of the address.
func Bounce(response string) RecipientOutcome {
	return RecipientOutcome{Kind: Bounced, Response: clip(response)}
}

// Reject is a permanent refusal of the message by Orbit itself.
func Reject(response string) RecipientOutcome {
	return RecipientOutcome{Kind: Bounced, Response: clip(response), Rejected: true}
}

// Result is the outcome of one recipient.
type Result struct {
	Address string
	Outcome RecipientOutcome
}

// Delivery is a route's way of sending: one outcome for each recipient, in the order given.
type Delivery interface {
	Deliver(ctx context.Context, outgoing *Outgoing) []Result
}

// MxAnswerKind is the variant of MxAnswer.
type MxAnswerKind int

const (
	// MxHosts: preference and exchange.
	MxHosts MxAnswerKind = iota
	// NullMx (RFC 7505): the domain accepts no mail.
	NullMx
	// NoMx: no MX record, the domain's own A/AAAA records are its mail server (RFC 5321 §5.1).
	NoMx
)

// MxAnswer is the MX records of a domain.
type MxAnswer struct {
	Kind  MxAnswerKind
	Hosts []maildns.Mx
}

// MxLookup is the DNS lookups of delivery.
type MxLookup interface {
	Mx(ctx context.Context, domain string) (MxAnswer, error)
	// Ips returns the A and AAAA addresses of host; empty when it has none.
	Ips(ctx context.Context, host string) ([]netip.Addr, error)
}

// DnsMx is delivery over the mail DNS lookups (maildns.HickoryDns in the server, FakeDns in tests).
type DnsMx struct{ DNS maildns.DnsLookup }

func (d DnsMx) Mx(ctx context.Context, domain string) (MxAnswer, error) {
	records, err := d.DNS.Mx(ctx, domain)
	switch {
	case errors.Is(err, maildns.ErrNotFound):
		return MxAnswer{Kind: NoMx}, nil
	case err != nil:
		return MxAnswer{}, err
	case len(records) == 0:
		return MxAnswer{Kind: NoMx}, nil
	case len(records) == 1 && records[0].Exchange == "":
		return MxAnswer{Kind: NullMx}, nil
	}
	hosts := []maildns.Mx{}
	for _, record := range records {
		if record.Exchange != "" {
			hosts = append(hosts, record)
		}
	}
	return MxAnswer{Kind: MxHosts, Hosts: hosts}, nil
}

func (d DnsMx) Ips(ctx context.Context, host string) ([]netip.Addr, error) {
	type answer struct {
		ips []netip.Addr
		err error
	}
	v6 := make(chan answer, 1)
	go func() {
		ips, err := d.DNS.AAAA(ctx, host)
		v6 <- answer{ips, err}
	}()
	v4ips, v4err := d.DNS.A(ctx, host)
	six := <-v6
	var addresses []netip.Addr
	var failure error
	for _, a := range []answer{{v4ips, v4err}, six} {
		switch {
		case a.err == nil:
			addresses = append(addresses, a.ips...)
		case errors.Is(a.err, maildns.ErrNotFound):
		default:
			failure = a.err
		}
	}
	// Half an answer is still an answer; nothing and a failure is a failure.
	if failure != nil && len(addresses) == 0 {
		return nil, failure
	}
	return addresses, nil
}

// DeliveryContext is what every adapter needs besides the route.
type DeliveryContext struct {
	// Hostname is the mail host name: the EHLO name, and the host whose addresses are this server's own.
	Hostname *maildns.MailHostname
	Resolver MxLookup
	// http is built with deliveryHTTPClient for allowPrivate, so the two always agree.
	http         *http.Client
	allowPrivate bool
	// adapter, in tests: the adapter of every route.
	adapter Delivery
}

// NewDeliveryContext: allowPrivate is whether the route may reach private addresses, true only for a route of
// the root user (an instance route): its relay host, and its own API base URL, may then be private. Direct
// sending never reaches a private address (the MX hosts come from remote DNS), whatever this says.
func NewDeliveryContext(hostname *maildns.MailHostname, resolver MxLookup, allowPrivate bool) *DeliveryContext {
	return &DeliveryContext{Hostname: hostname, Resolver: resolver, http: DeliveryHTTPClient(allowPrivate),
		allowPrivate: allowPrivate}
}

// WithAdapter sends every route through adapter (tests); the checks of AdapterFor still apply.
func (c *DeliveryContext) WithAdapter(adapter Delivery) *DeliveryContext {
	copy := *c
	copy.adapter = adapter
	return &copy
}

// AllowPrivate reports whether the context may reach private addresses.
func (c *DeliveryContext) AllowPrivate() bool { return c.allowPrivate }

// AdapterFor returns the adapter of route.
func AdapterFor(route *mailstore.SendRoute, secrets *mailstore.RouteSecrets, ctx *DeliveryContext) Delivery {
	maxBytes := route.Settings.MaxMessageBytes
	if maxBytes <= 0 {
		maxBytes = route.Kind.DefaultMaxBytes()
	}
	var inner Delivery
	switch {
	case ctx.adapter != nil:
		inner = ctx.adapter
	case secrets.Fits(route.Kind):
		switch route.Kind {
		case mailstore.SendRouteKindDirect:
			inner = newDirect(ctx)
		case mailstore.SendRouteKindSmtp, mailstore.SendRouteKindPostshiba, mailstore.SendRouteKindPostmark,
			mailstore.SendRouteKindResend:
			relay, problem := newRelay(route.Kind, &route.Settings, secrets, ctx)
			if problem != "" {
				inner = Refuse{problem}
			} else {
				inner = relay
			}
		default:
			api, problem := newAPI(route.Kind, &route.Settings, secrets, ctx)
			if problem != "" {
				inner = Refuse{problem}
			} else {
				inner = api
			}
		}
	default:
		inner = Refuse{"The route's secrets do not match its kind."}
	}
	return checked{maxBytes: maxBytes, inner: inner}
}

// checked holds the checks for every route before the adapter runs.
type checked struct {
	maxBytes int64
	inner    Delivery
}

func (c checked) Deliver(ctx context.Context, outgoing *Outgoing) []Result {
	if int64(len(outgoing.Raw)) > c.maxBytes {
		return all(outgoing.Recipients, Reject(fmt.Sprintf("%s (%d bytes)", mailstore.RouteTooLarge, c.maxBytes)))
	}
	// A recipient goes into a command line, a form field or JSON: refuse anything that is not a plain address
	// before it reaches an adapter.
	var valid, invalid []string
	for _, address := range outgoing.Recipients {
		if plainAddress(address) {
			valid = append(valid, address)
		} else {
			invalid = append(invalid, address)
		}
	}
	var outcomes []Result
	if len(valid) > 0 {
		inner := *outgoing
		inner.Recipients = valid
		outcomes = append(outcomes, c.inner.Deliver(ctx, &inner)...)
	}
	for _, address := range invalid {
		outcomes = append(outcomes, Result{address, Bounce("5.1.3 The address is not valid")})
	}
	// In the order given (Vec::swap_remove keeps the rest in its own order).
	ordered := make([]Result, 0, len(outcomes))
	for _, address := range outgoing.Recipients {
		for i, result := range outcomes {
			if result.Address == address {
				ordered = append(ordered, result)
				outcomes[i] = outcomes[len(outcomes)-1]
				outcomes = outcomes[:len(outcomes)-1]
				break
			}
		}
	}
	return append(ordered, outcomes...)
}

// Refuse is an adapter that cannot send (a setting or secret is missing): every recipient is deferred, so the
// message goes out once the admin fixes the route.
type Refuse struct{ Problem string }

func (r Refuse) Deliver(_ context.Context, outgoing *Outgoing) []Result {
	return all(outgoing.Recipients, RouteError(r.Problem))
}

// all is the same outcome for each recipient.
func all(recipients []string, outcome RecipientOutcome) []Result {
	results := make([]Result, len(recipients))
	for i, address := range recipients {
		results[i] = Result{address, outcome}
	}
	return results
}

func plainAddress(address string) bool {
	at := strings.LastIndexByte(address, '@')
	if len(address) > 320 || at <= 0 || at == len(address)-1 {
		return false
	}
	for _, c := range address {
		if unicode.IsControl(c) || unicode.Is(unicode.White_Space, c) || c == '<' || c == '>' || c == '"' || c == ',' {
			return false
		}
	}
	return true
}

// domainOf is the domain of an address, lower case.
func domainOf(address string) string {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return ""
	}
	return asciiLower(strings.TrimRight(address[at+1:], "."))
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// addressAllowed reports whether delivery may connect to ip. Never to an unusable address; to a private,
// loopback or link-local one only when allowPrivate.
func addressAllowed(ip netip.Addr, allowPrivate bool) bool {
	switch mailstore.ClassifyIP(ip) {
	case mailstore.HostClassPublic:
		return files.IsPublicIP(ip) || allowPrivate
	case mailstore.HostClassUnusable:
		return false
	default:
		return allowPrivate
	}
}

// clip keeps the start of a response, on one line.
func clip(text string) string {
	var b strings.Builder
	n := 0
	for _, c := range text {
		if n == responseMaxChars {
			break
		}
		if unicode.IsControl(c) {
			c = ' '
		}
		b.WriteRune(c)
		n++
	}
	return strings.TrimFunc(b.String(), unicode.IsSpace)
}

// headerValue is a header value without line breaks or other control characters.
func headerValue(value string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, value)
}

// Header is one header name and value.
type Header struct{ Name, Value string }

// ProviderHeaders is the headers a provider needs, prepended to the signed message (they are not in the DKIM h=
// list): correlation for its events, and its tracking turned off.
func ProviderHeaders(kind mailstore.SendRouteKind, settings *mailstore.RouteSettings, correlation string) []Header {
	correlation = headerValue(correlation)
	switch kind {
	case mailstore.SendRouteKindPostmark:
		stream := "outbound"
		if settings.Stream != nil {
			stream = *settings.Stream
		}
		return []Header{{"X-PM-KeepID", "true"}, {"X-PM-TrackLinks", "None"},
			{"X-PM-Message-Stream", headerValue(stream)}, {"X-PM-Metadata-orbit", correlation}}
	case mailstore.SendRouteKindMailgun:
		variables, _ := jsonx.Marshal(map[string]string{"orbit": correlation})
		return []Header{{"X-Mailgun-Track", "no"}, {"X-Mailgun-Variables", string(variables)}}
	case mailstore.SendRouteKindResend:
		return []Header{{"Resend-Idempotency-Key", correlation}}
	case mailstore.SendRouteKindPostshiba:
		args, _ := jsonx.Marshal(map[string]map[string]string{"unique_args": {"orbit": correlation}})
		return []Header{{"X-SMTPAPI", string(args)}}
	}
	return nil
}

// WithProviderHeaders is raw with headers in front.
func WithProviderHeaders(headers []Header, raw []byte) []byte {
	out := make([]byte, 0, len(raw)+len(headers)*64)
	for _, h := range headers {
		out = append(out, h.Name...)
		out = append(out, ": "...)
		out = append(out, headerValue(h.Value)...)
		out = append(out, "\r\n"...)
	}
	return append(out, raw...)
}
