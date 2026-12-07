package mailstore

// Send routes (spec §5.5, §6.3), the ways Orbit sends mail out. An instance route (no
// workspace) belongs to the root user and every workspace may pick it; a workspace route belongs to one
// workspace. Secrets are sealed with the app key (associated data mail-route:<id>) and never leave the store
// except to the sender.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	routeNameMaxChars = 80
	// defaultRouteMaxBytes is the size limit of an SMTP relay, PostShiba or Direct sending (spec §5.9), and
	// maxBytesCap the most a route of those kinds may be set to.
	defaultRouteMaxBytes int64 = 25_000_000
	maxBytesCap          int64 = 100_000_000
	resolveTimeout             = 5 * time.Second
)

// SendRouteKind is how a route sends: from Orbit itself, through an SMTP relay or through a provider's API.
type SendRouteKind string

const (
	SendRouteKindDirect     SendRouteKind = "direct"
	SendRouteKindSmtp       SendRouteKind = "smtp"
	SendRouteKindPostshiba  SendRouteKind = "postshiba"
	SendRouteKindPostmark   SendRouteKind = "postmark"
	SendRouteKindResend     SendRouteKind = "resend"
	SendRouteKindMailgun    SendRouteKind = "mailgun"
	SendRouteKindSes        SendRouteKind = "ses"
	SendRouteKindCloudflare SendRouteKind = "cloudflare"
)

// ParseSendRouteKind is FromStr for SendRouteKind.
func ParseSendRouteKind(value string) (SendRouteKind, bool) {
	switch kind := SendRouteKind(value); kind {
	case SendRouteKindDirect, SendRouteKindSmtp, SendRouteKindPostshiba, SendRouteKindPostmark,
		SendRouteKindResend, SendRouteKindMailgun, SendRouteKindSes, SendRouteKindCloudflare:
		return kind, true
	}
	return "", false
}

// UnmarshalJSON refuses an unknown kind.
func (k *SendRouteKind) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	kind, ok := ParseSendRouteKind(value)
	if !ok {
		return errors.New("unknown variant")
	}
	*k = kind
	return nil
}

// AsStr is the stored name.
func (k SendRouteKind) AsStr() string { return string(k) }

// SendRouteKindForProvider is the route kind of a provider that offers Also send through this provider.
func SendRouteKindForProvider(kind ProviderKind) SendRouteKind { return SendRouteKind(kind) }

// DefaultMaxBytes is the size limit of a sent message in bytes (encoded), by kind (spec §5.9).
func (k SendRouteKind) DefaultMaxBytes() int64 {
	switch k {
	case SendRouteKindPostmark:
		return 10_000_000
	case SendRouteKindMailgun:
		return 25_000_000
	case SendRouteKindCloudflare:
		return 26_214_400
	case SendRouteKindSes:
		return 40_000_000
	}
	return defaultRouteMaxBytes
}

// hasHost: kinds that connect to a host the route names.
func (k SendRouteKind) hasHost() bool { return k == SendRouteKindSmtp || k == SendRouteKindPostshiba }

// SecretNames is the names of the secrets of the kind.
func (k SendRouteKind) SecretNames() []string {
	switch k {
	case SendRouteKindSmtp:
		return []string{"username", "password"}
	case SendRouteKindMailgun:
		return []string{"api_key", "webhook_signing_key"}
	case SendRouteKindSes:
		return []string{"access_key_id", "secret_access_key"}
	case SendRouteKindCloudflare:
		return []string{"api_token", "event_secret"}
	case SendRouteKindPostmark:
		return []string{"server_token", "webhook_user", "webhook_password"}
	case SendRouteKindResend:
		return []string{"api_key", "webhook_secret"}
	case SendRouteKindPostshiba:
		return []string{"smtp_username", "smtp_password", "webhook_secret"}
	}
	return nil
}

// SmtpSecurity is how an SMTP relay connection is secured.
type SmtpSecurity string

const (
	// SmtpSecurityTls is TLS from the first byte (port 465).
	SmtpSecurityTls SmtpSecurity = "tls"
	// SmtpSecurityStarttls is STARTTLS, required (port 587). The default.
	SmtpSecurityStarttls SmtpSecurity = "starttls"
	// SmtpSecurityNone is no TLS: only a root route to a private address.
	SmtpSecurityNone SmtpSecurity = "none"
)

func (s *SmtpSecurity) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch SmtpSecurity(value) {
	case SmtpSecurityTls, SmtpSecurityStarttls, SmtpSecurityNone:
		*s = SmtpSecurity(value)
		return nil
	}
	return errors.New("unknown variant")
}

// RouteSettings is how to reach the route (every field is optional in JSON).
type RouteSettings struct {
	// Host and Port: SMTP relay and PostShiba, the server to connect to.
	Host *string `json:"host"`
	Port *uint16 `json:"port"`
	// Security: SMTP relay, how the connection is secured (default starttls).
	Security SmtpSecurity `json:"security"`
	// Region: Mailgun us (default), eu or au; SES the AWS region (required).
	Region *string `json:"region"`
	// BaseURL: Mailgun, instance routes only: another API base URL.
	BaseURL *string `json:"base_url"`
	// AccountID is Cloudflare's account ID.
	AccountID *string `json:"account_id"`
	// Stream is Postmark's message stream (default outbound).
	Stream *string `json:"stream"`
	// Spf is the SPF include (include:…, or a whole v=spf1 … record) the domain's SPF record shows.
	Spf *string `json:"spf"`
	// TopicArn: SES, the SNS topic the configuration set publishes events to.
	TopicArn *string `json:"topic_arn"`
	// MaxMessageBytes is the size limit of a sent message; 0 or absent: the default of the kind.
	MaxMessageBytes int64 `json:"max_message_bytes"`
}

// DefaultRouteSettings is the default RouteSettings.
func DefaultRouteSettings() RouteSettings { return RouteSettings{Security: SmtpSecurityStarttls} }

// ParseRouteSettings decodes settings JSON: unknown fields are ignored, and
// null is refused for the fields that are not optional.
func ParseRouteSettings(text string) (RouteSettings, error) {
	settings := DefaultRouteSettings()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &fields); err != nil {
		return RouteSettings{}, err
	}
	if fields == nil {
		return RouteSettings{}, errors.New("settings: null")
	}
	if raw, ok := fields["security"]; ok && string(raw) == "null" {
		return RouteSettings{}, errors.New("security: null")
	}
	if raw, ok := fields["max_message_bytes"]; ok && string(raw) == "null" {
		return RouteSettings{}, errors.New("max_message_bytes: null")
	}
	if err := json.Unmarshal([]byte(text), &settings); err != nil {
		return RouteSettings{}, err
	}
	return settings, nil
}

// RouteSecrets is the secrets of one route (JSON tag "kind"). Kind "none": a route without secrets (direct, or a
// relay without login). Only the fields of Kind are set.
type RouteSecrets struct {
	Kind              string
	Username          string
	Password          string
	APIKey            string
	WebhookSigningKey string
	AccessKeyID       string
	SecretAccessKey   string
	APIToken          string
	EventSecret       string
	ServerToken       string
	WebhookUser       string
	WebhookPassword   string
	SMTPUsername      string
	SMTPPassword      string
	// WebhookSecret is Resend's and PostShiba's optional events secret.
	WebhookSecret *string
}

type secretField struct {
	name  string
	value *string
}

// required is every required secret of the kind as (name, pointer), in a fixed order.
func (s *RouteSecrets) required() []secretField {
	switch s.Kind {
	case "smtp":
		return []secretField{{"username", &s.Username}, {"password", &s.Password}}
	case "mailgun":
		return []secretField{{"api_key", &s.APIKey}, {"webhook_signing_key", &s.WebhookSigningKey}}
	case "ses":
		return []secretField{{"access_key_id", &s.AccessKeyID}, {"secret_access_key", &s.SecretAccessKey}}
	case "cloudflare":
		return []secretField{{"api_token", &s.APIToken}, {"event_secret", &s.EventSecret}}
	case "postmark":
		return []secretField{{"server_token", &s.ServerToken}, {"webhook_user", &s.WebhookUser},
			{"webhook_password", &s.WebhookPassword}}
	case "resend":
		return []secretField{{"api_key", &s.APIKey}}
	case "postshiba":
		return []secretField{{"smtp_username", &s.SMTPUsername}, {"smtp_password", &s.SMTPPassword}}
	}
	return nil
}

func (s *RouteSecrets) hasWebhookSecret() bool { return s.Kind == "resend" || s.Kind == "postshiba" }

// Fields is every secret as (name, value); an optional secret without a value is left out.
func (s RouteSecrets) Fields() [][2]string {
	fields := [][2]string{}
	for _, f := range s.required() {
		fields = append(fields, [2]string{f.name, *f.value})
	}
	if s.hasWebhookSecret() && s.WebhookSecret != nil {
		fields = append(fields, [2]string{"webhook_secret", *s.WebhookSecret})
	}
	return fields
}

func (s RouteSecrets) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteString(`{"kind":`)
	kind, _ := jsonx.Marshal(s.Kind)
	b.Write(kind)
	for _, f := range s.required() {
		value, _ := jsonx.Marshal(*f.value)
		b.WriteString(`,"` + f.name + `":`)
		b.Write(value)
	}
	if s.hasWebhookSecret() {
		value, _ := jsonx.Marshal(s.WebhookSecret)
		b.WriteString(`,"webhook_secret":`)
		b.Write(value)
	}
	b.WriteString("}")
	return []byte(b.String()), nil
}

func (s *RouteSecrets) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var kind string
	if err := json.Unmarshal(raw["kind"], &kind); err != nil {
		return errors.New("missing kind")
	}
	out := RouteSecrets{Kind: kind}
	switch kind {
	case "none", "smtp", "mailgun", "ses", "cloudflare", "postmark", "resend", "postshiba":
	default:
		return errors.New("unknown variant")
	}
	for _, f := range out.required() {
		value, ok := raw[f.name]
		if !ok {
			return errors.New("missing field " + f.name)
		}
		if err := json.Unmarshal(value, f.value); err != nil || string(value) == "null" {
			return errors.New("invalid field " + f.name)
		}
	}
	if out.hasWebhookSecret() {
		if value, ok := raw["webhook_secret"]; ok && string(value) != "null" {
			var secret string
			if err := json.Unmarshal(value, &secret); err != nil {
				return err
			}
			out.WebhookSecret = &secret
		}
	}
	*s = out
	return nil
}

// Fits reports whether the secrets belong to a route of kind.
func (s RouteSecrets) Fits(kind SendRouteKind) bool {
	if s.Kind == "none" {
		return kind == SendRouteKindDirect || kind == SendRouteKindSmtp
	}
	return s.Kind == string(kind)
}

// NamesSet is the names of the secrets that have a value (what the API shows instead of the values).
func (s RouteSecrets) NamesSet() []string {
	names := []string{}
	for _, f := range s.Fields() {
		if strings.TrimSpace(f[1]) != "" {
			names = append(names, f[0])
		}
	}
	return names
}

// complete reports whether every secret of the kind has a value.
func (s RouteSecrets) complete() bool {
	return s.Kind == "none" || len(s.NamesSet()) == len(s.Fields())
}

// RouteSecretsFromFields builds RouteSecrets: the secrets of kind from named values. false when a
// required value is missing, or a name is not one of the kind's. An SMTP relay without login (both empty) gives
// kind "none".
func RouteSecretsFromFields(kind SendRouteKind, given map[string]string) (RouteSecrets, bool) {
	names := kind.SecretNames()
	for name := range given {
		known := false
		for _, n := range names {
			known = known || n == name
		}
		if !known {
			return RouteSecrets{}, false
		}
	}
	get := func(name string) (string, bool) {
		value, ok := given[name]
		if !ok || strings.TrimSpace(value) == "" {
			return "", false
		}
		return value, true
	}
	optional := func(name string) *string {
		if value, ok := get(name); ok {
			return &value
		}
		return nil
	}
	secrets := RouteSecrets{Kind: string(kind)}
	switch kind {
	case SendRouteKindDirect:
		return RouteSecrets{Kind: "none"}, true
	case SendRouteKindSmtp:
		username, hasUser := get("username")
		password, hasPassword := get("password")
		switch {
		case hasUser && hasPassword:
			secrets.Username, secrets.Password = username, password
			return secrets, true
		case !hasUser && !hasPassword:
			return RouteSecrets{Kind: "none"}, true
		}
		return RouteSecrets{}, false
	case SendRouteKindResend, SendRouteKindPostshiba:
		secrets.WebhookSecret = optional("webhook_secret")
	}
	for _, f := range secrets.required() {
		value, ok := get(f.name)
		if !ok {
			return RouteSecrets{}, false
		}
		*f.value = value
	}
	return secrets, true
}

// providerPrefill is what a provider already knows of a route's secrets (Also send through this provider). Not
// the webhook secret of PostShiba or Resend: each of their webhook endpoints has its own secret.
func providerPrefill(secrets *ProviderSecrets) map[string]string {
	switch secrets.Kind {
	case ProviderKindMailgun:
		return map[string]string{"webhook_signing_key": secrets.SigningKey}
	case ProviderKindSes:
		return map[string]string{"access_key_id": secrets.AccessKeyID, "secret_access_key": secrets.SecretAccessKey}
	case ProviderKindCloudflare:
		return map[string]string{"event_secret": secrets.SigningSecret}
	case ProviderKindPostmark:
		return map[string]string{"webhook_user": secrets.BasicUser, "webhook_password": secrets.BasicPassword}
	case ProviderKindResend:
		return map[string]string{"api_key": secrets.APIKey}
	}
	return map[string]string{}
}

// SendRoute is a route without its secret values.
type SendRoute struct {
	ID          id.ID
	WorkspaceID *id.ID
	Kind        SendRouteKind
	Name        string
	ProviderID  *id.ID
	Settings    RouteSettings
	SecretsSet  []string
	LastSentAt  *timestamp.Millis
	LastError   *string
	// DomainCount is the domains (of every workspace) that use it as their own route.
	DomainCount int64
	CreatedAt   timestamp.Millis
}

// NewRoute is a route to make. ID is the id the client chose (so it could show the events URL before the route
// existed); nil makes one.
type NewRoute struct {
	ID         *id.ID
	Kind       SendRouteKind
	Name       string
	ProviderID *id.ID
	Secrets    RouteSecrets
	Settings   RouteSettings
}

// RouteChange is a change of a route. Secrets changes secrets by name: a non-empty value replaces the stored one,
// the others stay. ClearLogin removes the username and password of an smtp route (a relay without login).
type RouteChange struct {
	Name       *string
	Secrets    map[string]string
	Settings   *RouteSettings
	ClearLogin bool
}

// ProviderRouteInput is what the admin enters for a route made from a provider: only what the provider lacks.
type ProviderRouteInput struct {
	Name     *string
	Secrets  map[string]string
	Settings *RouteSettings
}

// RouteStepStatus is the result of one Send test step.
type RouteStepStatus string

const (
	RouteStepStatusOk      RouteStepStatus = "ok"
	RouteStepStatusFailed  RouteStepStatus = "failed"
	RouteStepStatusSkipped RouteStepStatus = "skipped"
)

// RouteStep is one step of Send test.
type RouteStep struct {
	Name   string          `json:"name"`
	Status RouteStepStatus `json:"status"`
	Detail *string         `json:"detail"`
}

// HostClass is what kind of address a host resolves to.
type HostClass int

const (
	HostClassPublic HostClass = iota
	// HostClassPrivate is RFC 1918, the shared range 100.64.0.0/10 and unique local IPv6 (fc00::/7).
	HostClassPrivate
	HostClassLoopback
	// HostClassLinkLocal includes the cloud metadata address 169.254.169.254.
	HostClassLinkLocal
	// HostClassUnusable is unspecified, broadcast, multicast and reserved addresses: never a mail server.
	HostClassUnusable
)

// ClassifyIP classifies one address (IPv4-mapped IPv6 addresses by their IPv4 address).
func ClassifyIP(ip netip.Addr) HostClass {
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	if ip.Is4() {
		o := ip.As4()
		a, b := o[0], o[1]
		switch {
		case a == 127:
			return HostClassLoopback
		case a == 169 && b == 254:
			return HostClassLinkLocal
		case o == [4]byte{} || o == [4]byte{255, 255, 255, 255} || (a >= 224 && a <= 239) || a == 0 || a >= 240 ||
			(a == 192 && b == 0 && o[2] == 0) || (a == 198 && (b == 18 || b == 19)):
			return HostClassUnusable
		case a == 10 || (a == 172 && b >= 16 && b <= 31) || (a == 192 && b == 168) || (a == 100 && b >= 64 && b < 128):
			return HostClassPrivate
		}
		return HostClassPublic
	}
	o := ip.As16()
	seg := func(i int) uint16 { return uint16(o[2*i])<<8 | uint16(o[2*i+1]) }
	first := seg(0)
	compatible := true
	for i := 0; i < 6; i++ {
		if seg(i) != 0 {
			compatible = false
		}
	}
	nat64 := first == 0x64 && seg(1) == 0xff9b && seg(2) == 0 && seg(3) == 0 && seg(4) == 0 && seg(5) == 0
	switch {
	case ip == netip.IPv6Loopback():
		return HostClassLoopback
	case ip == netip.IPv6Unspecified() || o[0] == 0xff || compatible || nat64 || first == 0x2002:
		// IPv4-compatible, NAT64 and 6to4 addresses wrap an IPv4 address of any kind
		return HostClassUnusable
	case first&0xffc0 == 0xfe80:
		return HostClassLinkLocal
	case first&0xffc0 == 0xfec0 || first&0xfe00 == 0xfc00:
		return HostClassPrivate
	}
	return HostClassPublic
}

// ResolveHost is the addresses of host (an IP literal, or looked up); false when it does not resolve.
func ResolveHost(ctx context.Context, host string, _ uint16) ([]netip.Addr, bool) {
	literal := strings.TrimRight(strings.TrimLeft(host, "["), "]")
	if ip, err := netip.ParseAddr(literal); err == nil && ip.Zone() == "" {
		return []netip.Addr{ip}, true
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	found, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(found) == 0 {
		return nil, false
	}
	return found, true
}

// AllPrivate reports whether the host is only reachable inside a private network: every address private or
// loopback.
func AllPrivate(addresses []netip.Addr) bool {
	for _, ip := range addresses {
		if c := ClassifyIP(ip); c != HostClassPrivate && c != HostClassLoopback {
			return false
		}
	}
	return true
}

// AllPublic reports whether every address is a public one.
func AllPublic(addresses []netip.Addr) bool {
	for _, ip := range addresses {
		if ClassifyIP(ip) != HostClassPublic {
			return false
		}
	}
	return true
}

const routeColumns = "r.id, r.workspace_id, r.kind, r.name, r.provider_id, r.secrets, " +
	"r.settings, r.last_sent_at, r.last_error, r.created_at, " +
	"(SELECT COUNT(*) FROM mail_domains d WHERE d.send_route_id = r.id) AS domain_count"

// RouteAAD is the associated data of a route's sealed secrets.
func RouteAAD(routeID id.ID) string { return "mail-route:" + routeID.String() }

func hasControl(value string) bool { return strings.IndexFunc(value, unicode.IsControl) >= 0 }

// cleanName trims, 1 to 80 characters, no control characters.
func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	count := utf8.RuneCountInString(name)
	if count == 0 || count > routeNameMaxChars || hasControl(name) {
		return "", Invalid("name")
	}
	return name, nil
}

// cleanText trims, empty is none, at most 255 characters without control characters.
func cleanText(value *string, field string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(trimmed) > 255 || hasControl(trimmed) {
		return nil, Invalid(field)
	}
	return &trimmed, nil
}

// checkHost is the host checks of a route that connects by SMTP: what the scope may reach.
func checkHost(ctx context.Context, scope ProviderScope, host string, port uint16, security SmtpSecurity) error {
	root := scope.IsInstance()
	plain := security == SmtpSecurityNone
	if plain && !root {
		return Unprocessable("plain_smtp_refused")
	}
	if root && !plain {
		return nil
	}
	addresses, ok := ResolveHost(ctx, host, port)
	if !ok {
		return Invalid("host")
	}
	if plain {
		if AllPrivate(addresses) {
			return nil
		}
		return Unprocessable("plain_smtp_refused")
	}
	if AllPublic(addresses) {
		return nil
	}
	return Unprocessable("private_host_refused")
}

func lowerASCII(value *string) *string {
	if value == nil {
		return nil
	}
	lower := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, *value)
	return &lower
}

// cleanSettings is clean_settings: the defaults of the kind filled in, the checks of the scope made, and the
// fields the kind does not use cleared.
func cleanSettings(ctx context.Context, kind SendRouteKind, scope ProviderScope, settings RouteSettings,
	hostname *string) (RouteSettings, error) {
	clean := DefaultRouteSettings()
	spf, err := cleanText(settings.Spf, "spf")
	if err != nil {
		return RouteSettings{}, err
	}
	clean.Spf = spf
	if kind == SendRouteKindDirect && (hostname == nil || strings.TrimSpace(*hostname) == "") {
		return RouteSettings{}, Unprocessable("hostname_required")
	}
	limit := kind.DefaultMaxBytes()
	if kind == SendRouteKindDirect || kind == SendRouteKindSmtp || kind == SendRouteKindPostshiba {
		limit = maxBytesCap
	}
	switch value := settings.MaxMessageBytes; {
	case value == 0:
		clean.MaxMessageBytes = kind.DefaultMaxBytes()
	case value >= 1 && value <= limit:
		clean.MaxMessageBytes = value
	default:
		return RouteSettings{}, Invalid("max_message_bytes")
	}
	if kind.hasHost() {
		host, err := cleanText(settings.Host, "host")
		if err != nil {
			return RouteSettings{}, err
		}
		if host != nil {
			literal := strings.TrimRight(strings.TrimLeft(*host, "["), "]")
			if ip, err := netip.ParseAddr(literal); err == nil && ip.Zone() == "" {
				host = &literal
			} else {
				normalized, err := mail.NormalizeDomain(strings.TrimRight(*host, "."))
				if err != nil {
					return RouteSettings{}, Invalid("host")
				}
				host = &normalized
			}
		} else if kind == SendRouteKindSmtp {
			return RouteSettings{}, Invalid("host")
		}
		// only an SMTP relay may be plain
		if kind != SendRouteKindSmtp && settings.Security == SmtpSecurityNone {
			return RouteSettings{}, Unprocessable("plain_smtp_refused")
		}
		clean.Security = settings.Security
		var port uint16
		switch {
		case settings.Port != nil:
			port = *settings.Port
		case clean.Security == SmtpSecurityTls:
			port = 465
		case clean.Security == SmtpSecurityNone:
			port = 25
		default:
			port = 587
		}
		if port == 0 {
			return RouteSettings{}, Invalid("port")
		}
		if host != nil {
			if err := checkHost(ctx, scope, *host, port, clean.Security); err != nil {
				return RouteSettings{}, err
			}
		}
		clean.Host, clean.Port = host, &port
	}
	switch kind {
	case SendRouteKindMailgun:
		region, err := cleanText(settings.Region, "region")
		if err != nil {
			return RouteSettings{}, err
		}
		region = lowerASCII(region)
		if region == nil {
			us := "us"
			region = &us
		}
		if *region != "us" && *region != "eu" && *region != "au" {
			return RouteSettings{}, Invalid("region")
		}
		clean.Region = region
		if clean.BaseURL, err = cleanBaseURL(scope, settings.BaseURL); err != nil {
			return RouteSettings{}, err
		}
	case SendRouteKindSes:
		region, err := cleanText(settings.Region, "region")
		if err != nil {
			return RouteSettings{}, err
		}
		region = lowerASCII(region)
		if region == nil || !validAwsRegion(*region) {
			return RouteSettings{}, Invalid("region")
		}
		clean.Region = region
		if clean.TopicArn, err = cleanText(settings.TopicArn, "topic_arn"); err != nil {
			return RouteSettings{}, err
		}
		if clean.TopicArn != nil && !snsTopicArn(*clean.TopicArn) {
			return RouteSettings{}, Invalid("topic_arn")
		}
	case SendRouteKindCloudflare:
		accountID, err := cleanText(settings.AccountID, "account_id")
		if err != nil {
			return RouteSettings{}, err
		}
		accountID = lowerASCII(accountID)
		if accountID == nil || len(*accountID) != 32 || strings.Trim(*accountID, "0123456789abcdefABCDEF") != "" {
			return RouteSettings{}, Invalid("account_id")
		}
		clean.AccountID = accountID
	case SendRouteKindPostmark:
		stream, err := cleanText(settings.Stream, "stream")
		if err != nil {
			return RouteSettings{}, err
		}
		if stream == nil {
			outbound := "outbound"
			stream = &outbound
		}
		clean.Stream = stream
	}
	return clean, nil
}

// snsTopicArn: an SNS topic ARN of any AWS partition.
func snsTopicArn(arn string) bool {
	for _, prefix := range []string{"arn:aws:sns:", "arn:aws-cn:sns:", "arn:aws-us-gov:sns:"} {
		if strings.HasPrefix(arn, prefix) && len(arn) > len(prefix) {
			return true
		}
	}
	return false
}

// validAwsRegion: an AWS region such as us-east-1. It goes into a host name, so nothing else passes.
func validAwsRegion(region string) bool {
	parts := strings.Split(region, "-")
	if len(parts) < 3 {
		return false
	}
	all := func(part string, ok func(byte) bool) bool {
		for i := 0; i < len(part); i++ {
			if !ok(part[i]) {
				return false
			}
		}
		return true
	}
	lower := func(b byte) bool { return b >= 'a' && b <= 'z' }
	digit := func(b byte) bool { return b >= '0' && b <= '9' }
	first, middle, last := parts[0], parts[1:len(parts)-1], parts[len(parts)-1]
	if len(first) != 2 || !all(first, lower) || last == "" || !all(last, digit) {
		return false
	}
	for _, part := range middle {
		if part == "" || !all(part, lower) {
			return false
		}
	}
	return true
}

// cleanBaseURL: an API base URL, HTTPS, and only on a route of the root user (it makes the server call it).
func cleanBaseURL(scope ProviderScope, url *string) (*string, error) {
	cleaned, err := cleanText(url, "base_url")
	if err != nil || cleaned == nil {
		return nil, err
	}
	if !scope.IsInstance() || !strings.HasPrefix(*cleaned, "https://") {
		return nil, Invalid("base_url")
	}
	trimmed := strings.TrimRight(*cleaned, "/")
	return &trimmed, nil
}

func routeSettingsJSON(settings *RouteSettings) (string, error) {
	data, err := jsonx.Marshal(settings)
	if err != nil {
		return "", Invalid("settings")
	}
	return string(data), nil
}

func (s *Store) sealRouteSecrets(routeID id.ID, secrets *RouteSecrets) ([]byte, error) {
	plain, err := json.Marshal(secrets)
	if err != nil {
		return nil, ErrCrypto
	}
	sealed, err := secretbox.Seal(&s.appKey, []byte(RouteAAD(routeID)), plain)
	if err != nil {
		return nil, ErrCrypto
	}
	return sealed, nil
}

func (s *Store) openRouteSecrets(routeID id.ID, sealed []byte) (RouteSecrets, error) {
	plain, err := secretbox.Open(&s.appKey, []byte(RouteAAD(routeID)), sealed)
	if err != nil {
		return RouteSecrets{}, ErrCrypto
	}
	var secrets RouteSecrets
	if err := json.Unmarshal(plain, &secrets); err != nil {
		return RouteSecrets{}, ErrCrypto
	}
	return secrets, nil
}

func (s *Store) scanRoute(row interface{ Scan(...any) error }) (SendRoute, RouteSecrets, error) {
	var route SendRoute
	var rawID, kind, settings string
	var workspaceID, providerID sql.NullString
	var sealed []byte
	var lastSent sql.NullInt64
	var created int64
	if err := row.Scan(&rawID, &workspaceID, &kind, &route.Name, &providerID, &sealed, &settings,
		&lastSent, &route.LastError, &created, &route.DomainCount); err != nil {
		return SendRoute{}, RouteSecrets{}, err
	}
	var err error
	if route.ID, err = parseID(rawID); err != nil {
		return SendRoute{}, RouteSecrets{}, err
	}
	secrets, err := s.openRouteSecrets(route.ID, sealed)
	if err != nil {
		return SendRoute{}, RouteSecrets{}, err
	}
	if route.WorkspaceID, err = nullID(workspaceID); err != nil {
		return SendRoute{}, RouteSecrets{}, err
	}
	parsed, ok := ParseSendRouteKind(kind)
	if !ok {
		return SendRoute{}, RouteSecrets{}, Invalid("kind")
	}
	route.Kind = parsed
	if route.ProviderID, err = nullID(providerID); err != nil {
		return SendRoute{}, RouteSecrets{}, err
	}
	if route.Settings, err = ParseRouteSettings(settings); err != nil {
		return SendRoute{}, RouteSecrets{}, Invalid("settings")
	}
	route.SecretsSet = secrets.NamesSet()
	route.LastSentAt = millisPtr(lastSent)
	route.CreatedAt = timestamp.Millis(created)
	return route, secrets, nil
}

// nullID parses a nullable id column.
func nullID(value sql.NullString) (*id.ID, error) {
	if !value.Valid {
		return nil, nil
	}
	parsed, err := parseID(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// routeScope checks the caller for scope (owners and admins of the workspace; the instance scope is checked by
// the handler) and, for creating, the instance switch.
func routeScope(ctx context.Context, tx *sql.Tx, scope ProviderScope, actorID id.ID, creating bool) error {
	workspaceID := scope.Workspace()
	if workspaceID == nil {
		return nil
	}
	if _, err := manager(ctx, tx, *workspaceID, actorID); err != nil {
		return err
	}
	if creating {
		return requireWorkspaceProviders(ctx, tx)
	}
	return nil
}

// requireWorkspaceProviders is the instance switch: Forbidden("workspace_providers_disabled") when off.
func requireWorkspaceProviders(ctx context.Context, tx *sql.Tx) error {
	var enabled int64
	if err := tx.QueryRowContext(ctx,
		"SELECT mail_workspace_providers_enabled FROM instance_settings WHERE id = 1").Scan(&enabled); err != nil {
		return err
	}
	if enabled != 1 {
		return Forbidden("workspace_providers_disabled")
	}
	return nil
}

// authorizeRoute is the same check before any DNS lookup, so a caller who may not create a route cannot make the
// server resolve names.
func (s *Store) authorizeRoute(ctx context.Context, scope ProviderScope, actorID id.ID, creating bool) error {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := routeScope(ctx, tx, scope, actorID, creating); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) loadRouteInScope(ctx context.Context, tx *sql.Tx, scope ProviderScope,
	routeID id.ID) (SendRoute, RouteSecrets, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+routeColumns+" FROM mail_send_routes r "+
		"WHERE r.id = $1 AND r.workspace_id IS NOT DISTINCT FROM $2", routeID, scope.Workspace())
	route, secrets, err := s.scanRoute(row)
	if errors.Is(err, sql.ErrNoRows) {
		return SendRoute{}, RouteSecrets{}, ErrNotFound
	}
	return route, secrets, err
}

// scopeAudit is route_audit / provider_audit: a workspace's audit row, or a global one for the instance scope.
func scopeAudit(ctx context.Context, tx *sql.Tx, scope ProviderScope, actorID id.ID, action, resourceType string,
	resourceID id.ID, requestID string, metadata map[string]any, now timestamp.Millis) error {
	if workspaceID := scope.Workspace(); workspaceID != nil {
		return recordMailAudit(ctx, tx, *workspaceID, actorID, action, resourceType, resourceID, requestID,
			metadata, now)
	}
	return audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actorID, Action: action, Outcome: audit.Success,
		ResourceType: resourceType, ResourceID: &resourceID, RequestID: requestID, Metadata: metadata, Now: now})
}

// CreateRoute makes a route. hostname is the mail host name, which direct needs.
func (s *Store) CreateRoute(ctx context.Context, scope ProviderScope, actorID id.ID, input NewRoute,
	hostname *string, requestID string) (SendRoute, error) {
	name, err := cleanName(input.Name)
	if err != nil {
		return SendRoute{}, err
	}
	if s.cloud && input.Kind == SendRouteKindDirect {
		return SendRoute{}, Unprocessable("direct_not_available")
	}
	if !input.Secrets.Fits(input.Kind) || !input.Secrets.complete() {
		return SendRoute{}, Invalid("secrets")
	}
	if err := s.authorizeRoute(ctx, scope, actorID, true); err != nil {
		return SendRoute{}, err
	}
	settings, err := cleanSettings(ctx, input.Kind, scope, input.Settings, hostname)
	if err != nil {
		return SendRoute{}, err
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return SendRoute{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return SendRoute{}, err
	}
	defer tx.Rollback()
	if err := routeScope(ctx, tx, scope, actorID, true); err != nil {
		return SendRoute{}, err
	}
	if input.ProviderID != nil {
		var kind sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT kind FROM mail_providers WHERE id = $1 "+
			"AND workspace_id IS NOT DISTINCT FROM $2", *input.ProviderID, scope.Workspace()).Scan(&kind)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SendRoute{}, err
		}
		providerKind, ok := ParseProviderKind(kind.String)
		if !kind.Valid || !ok || SendRouteKindForProvider(providerKind) != input.Kind {
			return SendRoute{}, Invalid("provider_id")
		}
	}
	routeID := id.New()
	if input.ID != nil {
		var taken db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM mail_send_routes WHERE id = $1)",
			*input.ID).Scan(&taken); err != nil {
			return SendRoute{}, err
		}
		if taken {
			return SendRoute{}, Invalid("id")
		}
		routeID = *input.ID
	}
	sealed, err := s.sealRouteSecrets(routeID, &input.Secrets)
	if err != nil {
		return SendRoute{}, err
	}
	settingsJSON, err := routeSettingsJSON(&settings)
	if err != nil {
		return SendRoute{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_send_routes (id, workspace_id, kind, name, provider_id, "+
		"secrets, settings, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)",
		routeID, scope.Workspace(), string(input.Kind), name, input.ProviderID, sealed, settingsJSON,
		int64(now)); err != nil {
		return SendRoute{}, err
	}
	if err := scopeAudit(ctx, tx, scope, actorID, "mail.send_route_created", "mail_send_route", routeID,
		requestID, map[string]any{"kind": string(input.Kind), "name": name}, now); err != nil {
		return SendRoute{}, err
	}
	route, _, err := s.loadRouteInScope(ctx, tx, scope, routeID)
	if err != nil {
		return SendRoute{}, err
	}
	return route, tx.Commit()
}

// CreateRouteForProvider is Also send through this provider: a route with the provider's account. The provider's
// own secrets fill what they can; input.Secrets supplies the rest (and may override).
func (s *Store) CreateRouteForProvider(ctx context.Context, scope ProviderScope, actorID, providerID id.ID,
	input ProviderRouteInput, hostname *string, requestID string) (SendRoute, error) {
	if err := s.authorizeRoute(ctx, scope, actorID, true); err != nil {
		return SendRoute{}, err
	}
	provider, providerSecrets, err := s.LoadProvider(ctx, providerID)
	if err != nil {
		return SendRoute{}, err
	}
	if provider == nil || !sameWorkspace(provider.WorkspaceID, scope.Workspace()) {
		return SendRoute{}, ErrNotFound
	}
	kind := SendRouteKindForProvider(provider.Kind)
	// A provider-made Cloudflare route signs with the provider's secret.
	if value, ok := input.Secrets["event_secret"]; kind == SendRouteKindCloudflare && ok &&
		strings.TrimSpace(value) != "" {
		return SendRoute{}, Invalid("secrets")
	}
	fields := providerPrefill(providerSecrets)
	for name, value := range input.Secrets {
		if strings.TrimSpace(value) != "" {
			fields[name] = value
		}
	}
	secrets, ok := RouteSecretsFromFields(kind, fields)
	if !ok || !secrets.complete() {
		return SendRoute{}, Invalid("secrets")
	}
	settings := DefaultRouteSettings()
	if input.Settings != nil {
		settings = *input.Settings
	}
	if settings.Region == nil {
		settings.Region = provider.Settings.Region
	}
	name := provider.Name
	if input.Name != nil {
		name = *input.Name
	}
	return s.CreateRoute(ctx, scope, actorID, NewRoute{Kind: kind, Name: name, ProviderID: &providerID,
		Secrets: secrets, Settings: settings}, hostname, requestID)
}

func sameWorkspace(a, b *id.ID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// UpdateRoute changes a route of scope.
func (s *Store) UpdateRoute(ctx context.Context, scope ProviderScope, actorID, routeID id.ID, change RouteChange,
	hostname *string, requestID string) (SendRoute, error) {
	if err := s.authorizeRoute(ctx, scope, actorID, false); err != nil {
		return SendRoute{}, err
	}
	route, routeSecrets, err := s.readRouteInScope(ctx, scope, routeID)
	if err != nil {
		return SendRoute{}, err
	}
	name := route.Name
	if change.Name != nil {
		if name, err = cleanName(*change.Name); err != nil {
			return SendRoute{}, err
		}
	}
	if change.ClearLogin && (route.Kind != SendRouteKindSmtp || change.Secrets != nil) {
		return SendRoute{}, Invalid("clear_login")
	}
	secrets := routeSecrets
	switch {
	case change.ClearLogin:
		secrets = RouteSecrets{Kind: "none"}
	case change.Secrets != nil:
		merged := map[string]string{}
		for _, f := range routeSecrets.Fields() {
			merged[f[0]] = f[1]
		}
		names := route.Kind.SecretNames()
		for name := range change.Secrets {
			known := false
			for _, n := range names {
				known = known || n == name
			}
			if !known {
				return SendRoute{}, Invalid("secrets")
			}
		}
		if value, ok := change.Secrets["event_secret"]; route.Kind == SendRouteKindCloudflare &&
			route.ProviderID != nil && ok && strings.TrimSpace(value) != "" {
			return SendRoute{}, Invalid("secrets")
		}
		for name, value := range change.Secrets {
			if strings.TrimSpace(value) != "" {
				merged[name] = value
			}
		}
		var ok bool
		if secrets, ok = RouteSecretsFromFields(route.Kind, merged); !ok || !secrets.complete() {
			return SendRoute{}, Invalid("secrets")
		}
	}
	settings := route.Settings
	if change.Settings != nil {
		if settings, err = cleanSettings(ctx, route.Kind, scope, *change.Settings, hostname); err != nil {
			return SendRoute{}, err
		}
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return SendRoute{}, err
	}
	settingsJSON, err := routeSettingsJSON(&settings)
	if err != nil {
		return SendRoute{}, err
	}
	sealed, err := s.sealRouteSecrets(routeID, &secrets)
	if err != nil {
		return SendRoute{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return SendRoute{}, err
	}
	defer tx.Rollback()
	if err := routeScope(ctx, tx, scope, actorID, false); err != nil {
		return SendRoute{}, err
	}
	// gone, or moved to another scope, since the first read
	if _, _, err := s.loadRouteInScope(ctx, tx, scope, routeID); err != nil {
		return SendRoute{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_send_routes SET name = $1, settings = $2, secrets = $3, "+
		"updated_at = $4 WHERE id = $5", name, settingsJSON, sealed, int64(now), routeID); err != nil {
		return SendRoute{}, err
	}
	if err := scopeAudit(ctx, tx, scope, actorID, "mail.send_route_updated", "mail_send_route", routeID,
		requestID, map[string]any{"name": name, "login_cleared": change.ClearLogin}, now); err != nil {
		return SendRoute{}, err
	}
	updated, _, err := s.loadRouteInScope(ctx, tx, scope, routeID)
	if err != nil {
		return SendRoute{}, err
	}
	return updated, tx.Commit()
}

// readRouteInScope is load_route_in_scope in its own read transaction.
func (s *Store) readRouteInScope(ctx context.Context, scope ProviderScope, routeID id.ID) (SendRoute,
	RouteSecrets, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return SendRoute{}, RouteSecrets{}, err
	}
	defer tx.Rollback()
	route, secrets, err := s.loadRouteInScope(ctx, tx, scope, routeID)
	if err != nil {
		return SendRoute{}, RouteSecrets{}, err
	}
	return route, secrets, tx.Commit()
}

// DeleteRoute refuses a route that a domain still uses (Conflict("route_in_use")) and the instance default
// (Conflict("route_is_default")): the root user clears or changes it first.
func (s *Store) DeleteRoute(ctx context.Context, scope ProviderScope, actorID, routeID id.ID,
	requestID string) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := routeScope(ctx, tx, scope, actorID, false); err != nil {
		return err
	}
	route, _, err := s.loadRouteInScope(ctx, tx, scope, routeID)
	if err != nil {
		return err
	}
	if route.DomainCount > 0 {
		return Conflict("route_in_use")
	}
	var current sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT mail_send_route_id FROM instance_settings WHERE id = 1").
		Scan(&current); err != nil {
		return err
	}
	if current.Valid && current.String == routeID.String() {
		return Conflict("route_is_default")
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_send_routes WHERE id = $1", routeID); err != nil {
		return err
	}
	if err := scopeAudit(ctx, tx, scope, actorID, "mail.send_route_deleted", "mail_send_route", routeID,
		requestID, map[string]any{"kind": string(route.Kind), "name": route.Name}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ListRoutes is the routes of scope by name. A workspace sees the instance routes too (WorkspaceID tells them
// apart).
func (s *Store) ListRoutes(ctx context.Context, scope ProviderScope, actorID id.ID) ([]SendRoute, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := routeScope(ctx, tx, scope, actorID, false); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+routeColumns+" FROM mail_send_routes r "+
		"WHERE r.workspace_id IS NOT DISTINCT FROM $1 OR ($1 IS NOT NULL AND r.workspace_id IS NULL) "+
		"ORDER BY r.workspace_id IS NULL, lower(r.name), r.id", scope.Workspace())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	routes := []SendRoute{}
	for rows.Next() {
		route, _, err := s.scanRoute(rows)
		if err != nil {
			return nil, err
		}
		routes = append(routes, route)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return routes, tx.Commit()
}

// GetRoute is one route of scope.
func (s *Store) GetRoute(ctx context.Context, scope ProviderScope, actorID, routeID id.ID) (SendRoute, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return SendRoute{}, err
	}
	defer tx.Rollback()
	if err := routeScope(ctx, tx, scope, actorID, false); err != nil {
		return SendRoute{}, err
	}
	route, _, err := s.loadRouteInScope(ctx, tx, scope, routeID)
	if err != nil {
		return SendRoute{}, err
	}
	return route, tx.Commit()
}

// LoadRoute is a route with its secrets, for the sender (no caller to check). nil: no such route.
func (s *Store) LoadRoute(ctx context.Context, routeID id.ID) (*SendRoute, *RouteSecrets, error) {
	row := s.database.Pool().QueryRowContext(ctx,
		"SELECT "+routeColumns+" FROM mail_send_routes r WHERE r.id = $1", routeID)
	route, secrets, err := s.scanRoute(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &route, &secrets, nil
}

// RouteForDomain is the route a domain sends through: its own, else the instance default. nil: none.
func (s *Store) RouteForDomain(ctx context.Context, domainID id.ID) (*SendRoute, *RouteSecrets, error) {
	row := s.database.Pool().QueryRowContext(ctx,
		"SELECT "+routeColumns+" FROM mail_domains d "+
			"JOIN mail_send_routes r ON r.id = COALESCE(d.send_route_id, "+
			"(SELECT s.mail_send_route_id FROM instance_settings s WHERE s.id = 1)) "+
			"WHERE d.id = $1", domainID)
	route, secrets, err := s.scanRoute(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &route, &secrets, nil
}

// RecordRouteResult records the last send: its time on success, its error (nil: success) otherwise.
func (s *Store) RecordRouteResult(ctx context.Context, routeID id.ID, now timestamp.Millis, failure *string) error {
	var err error
	if failure == nil {
		_, err = s.database.Pool().ExecContext(ctx,
			"UPDATE mail_send_routes SET last_sent_at = $1, last_error = NULL WHERE id = $2", int64(now), routeID)
	} else {
		_, err = s.database.Pool().ExecContext(ctx,
			"UPDATE mail_send_routes SET last_error = $1 WHERE id = $2", truncateChars(*failure, 500), routeID)
	}
	return err
}

// truncateChars is chars().take(n).
func truncateChars(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	return string([]rune(text)[:n])
}

// SetDomainSendRoute sets the route of a domain of the workspace, or the instance default with nil: an instance
// route or one of the workspace.
func (s *Store) SetDomainSendRoute(ctx context.Context, workspaceID, actorID, domainID id.ID, routeID *id.ID,
	requestID string) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	if routeID != nil {
		var found string
		err := tx.QueryRowContext(ctx, "SELECT id FROM mail_send_routes WHERE id = $1 "+
			"AND (workspace_id IS NULL OR workspace_id = $2)", *routeID, workspaceID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return Invalid("route_id")
		}
		if err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_domains SET send_route_id = $1, updated_at = $2 "+
		"WHERE id = $3 AND workspace_id = $4", routeID, int64(now), domainID, workspaceID)
	if err != nil {
		return err
	}
	if updated, err := result.RowsAffected(); err != nil {
		return err
	} else if updated == 0 {
		return ErrNotFound
	}
	if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.domain_updated", "mail_domain", domainID,
		requestID, map[string]any{"send_route_id": idText(routeID)}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// idText is id.map(|id| id.to_string()) for JSON: nil is null.
func idText(value *id.ID) *string {
	if value == nil {
		return nil
	}
	text := value.String()
	return &text
}

// DefaultSendRoute is the instance default route (the root user's choice); nil: none.
func (s *Store) DefaultSendRoute(ctx context.Context) (*id.ID, error) {
	var value sql.NullString
	if err := s.database.Pool().QueryRowContext(ctx,
		"SELECT mail_send_route_id FROM instance_settings WHERE id = 1").Scan(&value); err != nil {
		return nil, err
	}
	return nullID(value)
}

// SetDefaultSendRoute sets the instance default route (an instance route), or clears it. The handler checks that
// the caller is the root user.
func (s *Store) SetDefaultSendRoute(ctx context.Context, actorID id.ID, routeID *id.ID, requestID string) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if routeID != nil {
		var found string
		err := tx.QueryRowContext(ctx, "SELECT id FROM mail_send_routes WHERE id = $1 AND workspace_id IS NULL",
			*routeID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return Invalid("route_id")
		}
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE instance_settings SET mail_send_route_id = $1, updated_at = $2 WHERE id = 1",
		routeID, int64(now)); err != nil {
		return err
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actorID, Action: "mail.send_default_updated",
		Outcome: audit.Success, ResourceType: "mail_send_route", ResourceID: routeID, RequestID: requestID,
		Metadata: map[string]any{"route_id": idText(routeID)}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// CheckRoute is Send test: the checks that need no queue. Records a failure as the route's last error. to is the
// address the admin typed.
func (s *Store) CheckRoute(ctx context.Context, scope ProviderScope, actorID, routeID id.ID, to string,
	hostname *string) ([]RouteStep, error) {
	route, err := s.GetRoute(ctx, scope, actorID, routeID)
	if err != nil {
		return nil, err
	}
	_, secrets, err := s.LoadRoute(ctx, routeID)
	if err != nil {
		return nil, err
	}
	if secrets == nil {
		return nil, ErrNotFound
	}
	text := func(value string) *string { return &value }
	status := func(ok bool) RouteStepStatus {
		if ok {
			return RouteStepStatusOk
		}
		return RouteStepStatusFailed
	}
	secretsOK := secrets.complete()
	steps := []RouteStep{{Name: "secrets", Status: status(secretsOK)}}
	if !secretsOK {
		steps[0].Detail = text("A secret of the route is empty.")
	}
	var hostStep RouteStep
	switch {
	case route.Kind == SendRouteKindDirect:
		named := hostname != nil && strings.TrimSpace(*hostname) != ""
		hostStep = RouteStep{Name: "hostname", Status: status(named)}
		if !named {
			hostStep.Detail = text("ORBIT_MAIL_HOSTNAME is not set.")
		}
	case route.Settings.Host != nil && route.Settings.Port != nil:
		err := checkHost(ctx, scope, *route.Settings.Host, *route.Settings.Port, route.Settings.Security)
		var mailErr *Error
		switch {
		case err == nil:
			hostStep = RouteStep{Name: "host", Status: RouteStepStatusOk}
		case errors.As(err, &mailErr) && mailErr.Kind == KindUnprocessable:
			hostStep = RouteStep{Name: "host", Status: RouteStepStatusFailed, Detail: text(mailErr.Code)}
		default:
			hostStep = RouteStep{Name: "host", Status: RouteStepStatusFailed, Detail: text("The host does not resolve.")}
		}
	default:
		hostStep = RouteStep{Name: "host", Status: RouteStepStatusSkipped,
			Detail: text("The provider's own servers are used.")}
	}
	steps = append(steps, hostStep, RouteStep{Name: "delivery", Status: RouteStepStatusSkipped,
		Detail: text(fmt.Sprintf("No message is sent to %s yet: delivery arrives with the send queue.", to))})
	for _, step := range steps {
		if step.Status != RouteStepStatusFailed {
			continue
		}
		detail := "failed"
		if step.Detail != nil {
			detail = *step.Detail
		}
		failure := step.Name + ": " + detail
		if err := s.RecordRouteResult(ctx, routeID, timestamp.Now(), &failure); err != nil {
			return nil, err
		}
		break
	}
	return steps, nil
}
