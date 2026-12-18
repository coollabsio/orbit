// Package config reads the server configuration from the ORBIT_* environment: the variables, their defaults and
// their checks.
package config

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

const maxSecretFileBytes = 64 * 1024

const (
	httpPortEnv               = "ORBIT_PORT"
	httpBindEnv               = "ORBIT_BIND"
	httpPublicOriginEnv       = "ORBIT_PUBLIC_ORIGIN"
	httpTrustedProxiesEnv     = "ORBIT_TRUSTED_PROXIES"
	httpShutdownDelayEnv      = "ORBIT_SHUTDOWN_DELAY_SECONDS"
	httpDevNativeRedirectsEnv = "ORBIT_DEV_NATIVE_REDIRECTS"
	environmentEnv            = "ORBIT_ENV"
	dataDatabaseEnv           = "ORBIT_DATABASE_PATH"
	dataDatabaseURLEnv        = "ORBIT_DATABASE_URL"
	dataMaxConnectionsEnv     = "ORBIT_DATABASE_MAX_CONNECTIONS"
	dataWriteLockEnv          = "ORBIT_WRITE_LOCK"
	dataAttachmentsEnv        = "ORBIT_ATTACHMENTS_PATH"
	dataBackupsEnv            = "ORBIT_BACKUPS_PATH"
	jobsConcurrencyEnv        = "ORBIT_JOBS_CONCURRENCY"
	uploadsMaxFileBytesEnv    = "ORBIT_UPLOAD_MAX_FILE_BYTES"
	uploadsMaxRequestBytesEnv = "ORBIT_UPLOAD_MAX_REQUEST_BYTES"
	metricsListenEnv          = "ORBIT_METRICS_LISTEN"
	updateCheckEnv            = "ORBIT_UPDATE_CHECK"
	rateLimitsEnvPrefix       = "ORBIT_RATE_LIMIT_"
	appKeyEnv                 = "ORBIT_APP_KEY"
	appKeyFileEnv             = "ORBIT_APP_KEY_FILE"
	mailEnabledEnv            = "ORBIT_MAIL_ENABLED"
	mailHostnameEnv           = "ORBIT_MAIL_HOSTNAME"
	mailSMTPBindEnv           = "ORBIT_MAIL_SMTP_BIND"
	mailSMTPPortEnv           = "ORBIT_MAIL_SMTP_PORT"
	mailModeEnv               = "ORBIT_MAIL_MODE"
	mailRelayCIDRsEnv         = "ORBIT_MAIL_RELAY_CIDRS"
	mailRelayAuthservIDEnv    = "ORBIT_MAIL_RELAY_AUTHSERV_ID"
	mailProxyCIDRsEnv         = "ORBIT_MAIL_PROXY_CIDRS"
	mailTLSCertEnv            = "ORBIT_MAIL_TLS_CERT"
	mailTLSKeyEnv             = "ORBIT_MAIL_TLS_KEY"
	mailMaxMessageBytesEnv    = "ORBIT_MAIL_MAX_MESSAGE_BYTES"
	mailDNSResolverEnv        = "ORBIT_MAIL_DNS_RESOLVER"
	mailContentOriginEnv      = "ORBIT_MAIL_CONTENT_ORIGIN"
	mailACMEDirectoryEnv      = "ORBIT_MAIL_ACME_DIRECTORY"
	mailACMERootCAEnv         = "ORBIT_MAIL_ACME_ROOT_CA"
	cloudEnv                  = "ORBIT_CLOUD"
	stripeSecretKeyEnv        = "ORBIT_STRIPE_SECRET_KEY"
	stripeSecretKeyFileEnv    = "ORBIT_STRIPE_SECRET_KEY_FILE"
	stripeWebhookSecretEnv    = "ORBIT_STRIPE_WEBHOOK_SECRET"
	stripeWebhookFileEnv      = "ORBIT_STRIPE_WEBHOOK_SECRET_FILE"
	stripePricesEnv           = "ORBIT_STRIPE_PRICES"
	trialDaysEnv              = "ORBIT_TRIAL_DAYS"
	trialTasksEnv             = "ORBIT_TRIAL_TASKS"
	trialPagesEnv             = "ORBIT_TRIAL_PAGES"
	trialMembersEnv           = "ORBIT_TRIAL_MEMBERS"
	pushRelayURLEnv           = "ORBIT_PUSH_RELAY_URL"
	fcmServiceAccountEnv      = "ORBIT_FCM_SERVICE_ACCOUNT"
	fcmServiceAccountFileEnv  = "ORBIT_FCM_SERVICE_ACCOUNT_FILE"

	// Let's Encrypt production.
	defaultACMEDirectory = "https://acme-v02.api.letsencrypt.org/directory"
	// The coollabs relay that holds the APNs key of the Orbit iOS app.
	defaultPushRelayURL = "https://push.orbit.so"
	StripeAPIBase       = "https://api.stripe.com"
)

// The default Docker bridge gateway: every container on the bridge seems to connect from it.
var dockerGateway = netip.MustParseAddr("172.17.0.1")

// Variables that scripts and tests use, not the server.
var ignoredEnvPrefixes = []string{"ORBIT_DEV_", "ORBIT_TEST_"}

// Variables of `orbit push-relay`. The server ignores them and warns, as older servers read ORBIT_APNS_*.
var pushRelayOnlyEnv = map[string]bool{
	"ORBIT_APNS_KEY": true, "ORBIT_APNS_KEY_FILE": true, "ORBIT_APNS_KEY_ID": true, "ORBIT_APNS_TEAM_ID": true,
	"ORBIT_APNS_TOPIC": true, "ORBIT_PUSH_RELAY_SEAL_KEY": true, "ORBIT_PUSH_RELAY_ADDR": true,
	"ORBIT_PUSH_RELAY_TRUST_PROXY": true, "ORBIT_PUSH_RELAY_CLIENT_IP_HEADER": true,
}

type Config struct {
	Environment EnvironmentMode
	HTTP        HTTPConfig
	Data        DataConfig
	Jobs        JobsConfig
	Uploads     UploadConfig
	Metrics     MetricsConfig
	RateLimits  RateLimitConfig
	Mail        MailConfig
	// The key for secrets saved in the database (ORBIT_APP_KEY). Validate refuses a configuration without it.
	AppKey *AppKey
	// Stripe billing for Orbit Cloud (ORBIT_CLOUD=true); nil on a self-hosted server.
	Billing *BillingConfig
	// The push relay that sends native iOS pushes (ORBIT_PUSH_RELAY_URL), without a trailing slash; empty when
	// it is off.
	PushRelayURL string
	// Variables of `orbit push-relay` that are set here, sorted; Warnings names them.
	IgnoredPushRelayEnv []string
	// Native Android pushes (ORBIT_FCM_SERVICE_ACCOUNT); nil when it is not set.
	FCM *FCMConfig
	// Instance settings from the environment: each one replaces the value saved in Admin.
	Instance InstanceConfig
	// ORBIT_UPDATE_CHECK=false.
	NoUpdateCheck bool
}

// Default is the configuration before the environment is applied.
func Default() Config {
	return Config{
		HTTP: HTTPConfig{
			Bind:         netip.MustParseAddr("127.0.0.1"),
			Port:         8080,
			PublicOrigin: "http://127.0.0.1:8080",
		},
		Data: DataConfig{
			Database:    "data/orbit.sqlite",
			WriteLock:   WriteLockWorkspace,
			Attachments: "data/attachments",
			Backups:     "backups",
		},
		PushRelayURL: defaultPushRelayURL,
		Jobs:         JobsConfig{Concurrency: 4},
		Uploads:      UploadConfig{MaxFileBytes: 25 * 1024 * 1024, MaxRequestBytes: 100 * 1024 * 1024},
		RateLimits: RateLimitConfig{
			AuthenticationPerMinute:            30,
			RecoveryPerMinute:                  10,
			InvitationPerMinute:                60,
			UploadPerMinute:                    120,
			GeneralPerMinute:                   600,
			WorkspaceMultiplier:                10,
			AccountEmailCooldownSeconds:        60,
			AccountEmailsPerDay:                5,
			InvitationEmailsPerWorkspacePerDay: 100,
			InvitationEmailsPerInviterPerDay:   50,
		},
		Mail: MailConfig{
			SMTPBind:        netip.MustParseAddr("0.0.0.0"),
			SMTPPort:        2525,
			Mode:            MailModeRelay,
			ACMEDirectory:   defaultACMEDirectory,
			MaxMessageBytes: 50 * 1024 * 1024,
		},
	}
}

type EnvironmentMode int

const (
	EnvironmentUnspecified EnvironmentMode = iota
	EnvironmentDevelopment
	EnvironmentProduction
)

func (m EnvironmentMode) String() string {
	switch m {
	case EnvironmentDevelopment:
		return "development"
	case EnvironmentProduction:
		return "production"
	default:
		return "unspecified"
	}
}

type HTTPConfig struct {
	Bind         netip.Addr
	Port         uint16
	PublicOrigin string
	// Reverse proxies whose forwarded headers the server trusts.
	TrustedProxies []netip.Prefix
	// How long the server still serves after a stop signal while /health/ready reports 503.
	ShutdownDelaySeconds uint64
	// Extra native sign-in redirect URIs (ORBIT_DEV_NATIVE_REDIRECTS), for Expo Go. Refused in production.
	DevNativeRedirects []string
}

func (h HTTPConfig) ListenAddr() netip.AddrPort { return netip.AddrPortFrom(h.Bind, h.Port) }

// ListenNetwork is the net.Listen network for a bind address. Go binds "0.0.0.0" on "tcp" dual-stack (as "[::]"), but
// Orbit binds exactly the address it is given: 0.0.0.0 takes IPv4 only. An IPv6 address keeps "tcp", so "::" stays
// dual-stack (Linux default).
func ListenNetwork(a netip.Addr) string {
	if a.Is4() {
		return "tcp4"
	}
	return "tcp"
}

// WriteLockMode is ORBIT_WRITE_LOCK: whether a workspace or job queue writer takes only its own lock, or the
// global lock.
type WriteLockMode int

const (
	WriteLockWorkspace WriteLockMode = iota
	WriteLockGlobal
)

type DataConfig struct {
	// The SQLite database; with DatabaseURL only the directory that holds app.key.
	Database string
	// A Postgres URL used instead of SQLite; "" for SQLite.
	DatabaseURL string
	// The size of each database pool; nil uses 5 for SQLite and 20 for Postgres.
	MaxConnections *uint32
	WriteLock      WriteLockMode
	Attachments    string
	Backups        string
}

type JobsConfig struct{ Concurrency uint64 }

type UploadConfig struct {
	MaxFileBytes    uint64
	MaxRequestBytes uint64
}

type MetricsConfig struct {
	// Zero when not set.
	Listen netip.AddrPort
}

type MailMode int

const (
	MailModeRelay MailMode = iota
	MailModeDirect
)

func (m MailMode) String() string {
	if m == MailModeDirect {
		return "direct"
	}
	return "relay"
}

// MailConfig is ORBIT_MAIL_*: the SMTP listener that receives mail for verified domains.
type MailConfig struct {
	Enabled         bool
	Hostname        string
	SMTPBind        netip.Addr
	SMTPPort        uint16
	Mode            MailMode
	RelayCIDRs      []netip.Prefix
	RelayAuthservID *string
	ProxyCIDRs      []netip.Prefix
	TLSCert         *string
	TLSKey          *string
	ACMEDirectory   string
	ACMERootCA      string
	MaxMessageBytes uint64
	DNSResolver     netip.AddrPort
	ContentOrigin   *string
}

func (m *MailConfig) validate() error {
	if m.MaxMessageBytes < 1024*1024 {
		return invalid(mailMaxMessageBytesEnv, "must be at least 1048576 (1 MiB)")
	}
	if m.ContentOrigin != nil && !isHTTPOrigin(*m.ContentOrigin) {
		return invalid(mailContentOriginEnv, "must be an absolute http or https origin without a path or query")
	}
	for _, cidr := range m.RelayCIDRs {
		if cidr.Bits() == 0 || cidr.Contains(dockerGateway) {
			return invalid(mailRelayCIDRsEnv,
				"cannot contain the Docker gateway 172.17.0.1: every container would count as the relay")
		}
	}
	if m.TLSCert != nil && m.TLSKey == nil {
		return invalid(mailTLSKeyEnv, "is required with ORBIT_MAIL_TLS_CERT")
	}
	if m.TLSCert == nil && m.TLSKey != nil {
		return invalid(mailTLSCertEnv, "is required with ORBIT_MAIL_TLS_KEY")
	}
	if !strings.HasPrefix(m.ACMEDirectory, "https://") {
		return invalid(mailACMEDirectoryEnv, "must be an https URL")
	}
	if !m.Enabled || m.Mode != MailModeRelay {
		return nil
	}
	if len(m.RelayCIDRs) == 0 {
		return invalid(mailRelayCIDRsEnv, "is required in relay mode")
	}
	if m.RelayAuthservID == nil || *m.RelayAuthservID == "" {
		return invalid(mailRelayAuthservIDEnv, "is required in relay mode")
	}
	return nil
}

// RateLimitConfig is ORBIT_RATE_LIMIT_<FIELD>.
type RateLimitConfig struct {
	AuthenticationPerMinute            uint32
	RecoveryPerMinute                  uint32
	InvitationPerMinute                uint32
	UploadPerMinute                    uint32
	GeneralPerMinute                   uint32
	WorkspaceMultiplier                uint32
	AccountEmailCooldownSeconds        uint32
	AccountEmailsPerDay                uint32
	InvitationEmailsPerWorkspacePerDay uint32
	InvitationEmailsPerInviterPerDay   uint32
}

// setting is the field named name (the lowercase rest of its ORBIT_RATE_LIMIT_ variable).
func (r *RateLimitConfig) setting(name string) *uint32 {
	switch name {
	case "authentication_per_minute":
		return &r.AuthenticationPerMinute
	case "recovery_per_minute":
		return &r.RecoveryPerMinute
	case "invitation_per_minute":
		return &r.InvitationPerMinute
	case "upload_per_minute":
		return &r.UploadPerMinute
	case "general_per_minute":
		return &r.GeneralPerMinute
	case "workspace_multiplier":
		return &r.WorkspaceMultiplier
	case "account_email_cooldown_seconds":
		return &r.AccountEmailCooldownSeconds
	case "account_emails_per_day":
		return &r.AccountEmailsPerDay
	case "invitation_emails_per_workspace_per_day":
		return &r.InvitationEmailsPerWorkspacePerDay
	case "invitation_emails_per_inviter_per_day":
		return &r.InvitationEmailsPerInviterPerDay
	}
	return nil
}

func (r *RateLimitConfig) validate() error {
	perMinute := []uint32{r.AuthenticationPerMinute, r.RecoveryPerMinute, r.InvitationPerMinute,
		r.UploadPerMinute, r.GeneralPerMinute}
	for _, limit := range perMinute {
		if limit == 0 {
			return invalid("ORBIT_RATE_LIMIT_*", "all endpoint-class limits must be positive")
		}
	}
	for _, limit := range perMinute {
		if limit > 1_000_000 {
			return invalid("ORBIT_RATE_LIMIT_*", "endpoint-class limits cannot exceed 1000000 per minute")
		}
	}
	if r.WorkspaceMultiplier < 1 || r.WorkspaceMultiplier > 1_000 {
		return invalid("ORBIT_RATE_LIMIT_WORKSPACE_MULTIPLIER", "must be between 1 and 1000")
	}
	if r.AccountEmailCooldownSeconds > 86_400 {
		return invalid("ORBIT_RATE_LIMIT_ACCOUNT_EMAIL_COOLDOWN_SECONDS", "cannot exceed 86400 seconds")
	}
	for _, limit := range []uint32{r.AccountEmailsPerDay, r.InvitationEmailsPerWorkspacePerDay,
		r.InvitationEmailsPerInviterPerDay} {
		if limit < 1 || limit > 100_000 {
			return invalid("ORBIT_RATE_LIMIT_*", "daily email limits must be between 1 and 100000")
		}
	}
	return nil
}

// AppKey is the 32-byte key that encrypts secrets saved in the database (base64 in ORBIT_APP_KEY).
type AppKey [32]byte

func (AppKey) String() string { return "[REDACTED]" }

// ParseAppKey decodes standard base64 with canonical padding of exactly 32 bytes, after trimming.
func ParseAppKey(value string) (AppKey, bool) {
	value = strings.TrimSpace(value)
	var key AppKey
	// Go's decoder skips \r and \n, but a key with a line break is not valid.
	if strings.ContainsAny(value, "\r\n") {
		return key, false
	}
	bytes, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(bytes) != len(key) {
		return key, false
	}
	copy(key[:], bytes)
	return key, true
}

// Secret is a string that fmt never prints.
type Secret string

func (Secret) String() string   { return "[REDACTED]" }
func (Secret) GoString() string { return "[REDACTED]" }
func (s Secret) Expose() string { return string(s) }

// FCMConfig is the JSON key of a Google service account of the Firebase project.
type FCMConfig struct{ ServiceAccount Secret }

// BillingConfig is Orbit Cloud billing: every workspace needs a Stripe subscription to write.
type BillingConfig struct {
	SecretKey     Secret
	WebhookSecret Secret
	// The plans offered, in ORBIT_STRIPE_PRICES order. Never empty, keys are unique.
	Plans []Plan
	// The Stripe API. Only tests change it.
	APIBase string
	Trial   TrialConfig
}

type Plan struct{ Key, PriceID string }

// TrialConfig is the trial of a workspace without a subscription (ORBIT_TRIAL_*).
type TrialConfig struct {
	Days    uint32
	Tasks   int64
	Pages   int64
	Members int64
}

func DefaultTrial() TrialConfig { return TrialConfig{Days: 7, Tasks: 50, Pages: 20, Members: 3} }

func (t TrialConfig) validate() error {
	switch {
	case t.Days > 365:
		return invalid(trialDaysEnv, "must be 0 to 365 days")
	case t.Tasks < 0:
		return invalid(trialTasksEnv, "must be 0 or more")
	case t.Pages < 0:
		return invalid(trialPagesEnv, "must be 0 or more")
	case t.Members < 1:
		return invalid(trialMembersEnv, "must be 1 or more (the owner counts)")
	}
	return nil
}

func (b *BillingConfig) validate() error {
	if len(b.Plans) == 0 {
		return invalid(stripePricesEnv, "must name at least one plan")
	}
	for index, plan := range b.Plans {
		if !validPlanKey(plan.Key) {
			return invalid(stripePricesEnv, fmt.Sprintf(
				"plan key %s must be 1 to 32 lowercase letters, digits or hyphens", rustQuote(plan.Key)))
		}
		if plan.PriceID == "" || strings.IndexFunc(plan.PriceID, isRustWhitespace) >= 0 {
			return invalid(stripePricesEnv, fmt.Sprintf("plan %s needs a Stripe price id", rustQuote(plan.Key)))
		}
		for _, other := range b.Plans[:index] {
			if other.Key == plan.Key {
				return invalid(stripePricesEnv, fmt.Sprintf("plan %s is listed twice", rustQuote(plan.Key)))
			}
		}
		for _, other := range b.Plans[:index] {
			if other.PriceID == plan.PriceID {
				return invalid(stripePricesEnv, fmt.Sprintf("price %s is listed twice", rustQuote(plan.PriceID)))
			}
		}
	}
	if b.SecretKey == "" {
		return invalid(stripeSecretKeyEnv, "must not be empty")
	}
	if b.WebhookSecret == "" {
		return invalid(stripeWebhookSecretEnv, "must not be empty")
	}
	return b.Trial.validate()
}

func validPlanKey(key string) bool {
	if len(key) < 1 || len(key) > 32 {
		return false
	}
	for _, b := range []byte(key) {
		if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-') {
			return false
		}
	}
	return true
}

type billingEnvironment struct {
	cloud                                           bool
	secretKey, webhookSecret, prices                *string
	trialDays, trialTasks, trialPages, trialMembers *string
}

func (b billingEnvironment) config() (*BillingConfig, error) {
	if !b.cloud {
		for _, set := range []struct {
			key   string
			value *string
		}{{stripeSecretKeyEnv, b.secretKey}, {stripeWebhookSecretEnv, b.webhookSecret},
			{stripePricesEnv, b.prices}, {trialDaysEnv, b.trialDays}, {trialTasksEnv, b.trialTasks},
			{trialPagesEnv, b.trialPages}, {trialMembersEnv, b.trialMembers}} {
			if set.value != nil {
				return nil, invalid(set.key, "is only used with ORBIT_CLOUD=true")
			}
		}
		return nil, nil
	}
	missing := func(key string) error { return invalid(key, "is required when ORBIT_CLOUD is true") }
	if b.secretKey == nil {
		return nil, missing(stripeSecretKeyEnv)
	}
	if b.webhookSecret == nil {
		return nil, missing(stripeWebhookSecretEnv)
	}
	if b.prices == nil {
		return nil, missing(stripePricesEnv)
	}
	var plans []Plan
	for _, entry := range strings.Split(*b.prices, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		key, priceID, ok := strings.Cut(entry, ":")
		if !ok {
			return nil, invalid(stripePricesEnv, fmt.Sprintf("%s must be plan:price_id", rustQuote(entry)))
		}
		plans = append(plans, Plan{Key: strings.TrimSpace(key), PriceID: strings.TrimSpace(priceID)})
	}
	defaults := DefaultTrial()
	var trial TrialConfig
	var err error
	if trial.Days, err = parseTrial(trialDaysEnv, b.trialDays, defaults.Days, parseUint[uint32]); err != nil {
		return nil, err
	}
	if trial.Tasks, err = parseTrial(trialTasksEnv, b.trialTasks, defaults.Tasks, parseInt64); err != nil {
		return nil, err
	}
	if trial.Pages, err = parseTrial(trialPagesEnv, b.trialPages, defaults.Pages, parseInt64); err != nil {
		return nil, err
	}
	if trial.Members, err = parseTrial(trialMembersEnv, b.trialMembers, defaults.Members, parseInt64); err != nil {
		return nil, err
	}
	return &BillingConfig{
		SecretKey:     Secret(strings.TrimSpace(*b.secretKey)),
		WebhookSecret: Secret(strings.TrimSpace(*b.webhookSecret)),
		Plans:         plans,
		APIBase:       StripeAPIBase,
		Trial:         trial,
	}, nil
}

func parseTrial[T any](key string, value *string, fallback T, parse func(string) (T, bool)) (T, error) {
	if value == nil {
		return fallback, nil
	}
	parsed, ok := parse(strings.TrimSpace(*value))
	if !ok {
		return parsed, invalid(key, fmt.Sprintf("%s must be a whole number", rustQuote(*value)))
	}
	return parsed, nil
}

// FromEnvironment reads the configuration from ORBIT_* variables and validates it.
func FromEnvironment(env map[string]string) (Config, error) {
	config := Default()
	if err := applyEnvironment(&config, env); err != nil {
		return Config{}, err
	}
	if _, set := env[httpPublicOriginEnv]; !set {
		config.HTTP.PublicOrigin = defaultPublicOrigin(config.HTTP.Bind, config.HTTP.Port)
	}
	if err := config.Validate(); err != nil {
		return Config{}, err
	}
	return config, nil
}

// Environ is the process environment as a map, for FromEnvironment.
func Environ() map[string]string {
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env[key] = value
		}
	}
	return env
}

// Warnings lists settings that are valid but unsafe on most networks. `orbit serve` logs each one.
func (c *Config) Warnings() []string {
	var warnings []string
	for _, proxy := range c.HTTP.TrustedProxies {
		if proxy.Bits() == 0 {
			warnings = append(warnings, fmt.Sprintf("%s contains %s, which trusts every address: anyone "+
				"who reaches the port directly can fake their IP address (and get around rate "+
				"limits) and HTTPS. List only the reverse proxy addresses.", httpTrustedProxiesEnv, proxy))
		}
	}
	if c.Metrics.Listen.IsValid() && !isLoopback(c.Metrics.Listen.Addr()) {
		warnings = append(warnings, fmt.Sprintf("%s=%s is not a loopback address: /metrics has no "+
			"authentication, so only the monitoring network may reach it.", metricsListenEnv, c.Metrics.Listen))
	}
	if len(c.IgnoredPushRelayEnv) > 0 {
		warnings = append(warnings, fmt.Sprintf("%s: the server ignores these variables. They belong to "+
			"`orbit push-relay`; for your own app build, run a relay and set %s.",
			strings.Join(c.IgnoredPushRelayEnv, ", "), pushRelayURLEnv))
	}
	return warnings
}

// parsePushRelayURL is "" for off, else an http(s) URL with no query, without its trailing slash.
func parsePushRelayURL(key, value string) (string, error) {
	if value == "off" {
		return "", nil
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(value, " \t\r\n") {
		return "", invalid(key, "an http(s) URL such as https://push.orbit.so, or off")
	}
	return strings.TrimRight(value, "/"), nil
}

func (c *Config) Validate() error {
	if !isHTTPOrigin(c.HTTP.PublicOrigin) {
		return invalid(httpPublicOriginEnv, "must be an absolute http or https origin without a path or query")
	}
	switch c.Environment {
	case EnvironmentUnspecified:
		return invalid(environmentEnv, "must be explicitly set to development or production")
	case EnvironmentDevelopment:
		if !isLoopback(c.HTTP.Bind) {
			return invalid(httpBindEnv, "development mode must bind to a loopback address")
		}
		if len(c.HTTP.TrustedProxies) > 0 {
			return invalid(httpTrustedProxiesEnv, "development mode does not accept trusted proxies")
		}
	case EnvironmentProduction:
		if !strings.HasPrefix(c.HTTP.PublicOrigin, "https://") {
			return invalid(httpPublicOriginEnv, fmt.Sprintf(
				"production mode requires an https public origin, got %s", rustQuote(c.HTTP.PublicOrigin)))
		}
		if len(c.HTTP.DevNativeRedirects) > 0 {
			return invalid(httpDevNativeRedirectsEnv, "is for development only and cannot be set in production mode")
		}
		if len(c.HTTP.TrustedProxies) == 0 {
			return invalid(httpTrustedProxiesEnv, "production mode requires at least one trusted proxy for the HTTPS "+
				"boundary: set it to the reverse proxy addresses, for example "+
				"127.0.0.1/32 for a proxy on the same host")
		}
	}
	if url := c.Data.DatabaseURL; url != "" &&
		!(strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://")) {
		return invalid(dataDatabaseURLEnv, "must be a postgres:// or postgresql:// URL")
	}
	if n := c.Data.MaxConnections; n != nil && (*n < 1 || *n > 500) {
		return invalid(dataMaxConnectionsEnv, "must be between 1 and 500")
	}
	if c.AppKey == nil {
		return invalid(appKeyEnv, "is required: create it with `openssl rand -base64 32` and keep a copy "+
			"outside the server, because saved secrets cannot be read without it")
	}
	if c.Jobs.Concurrency == 0 {
		return invalid(jobsConcurrencyEnv, "must be positive")
	}
	if c.Uploads.MaxFileBytes == 0 {
		return invalid(uploadsMaxFileBytesEnv, "must be positive")
	}
	if c.Uploads.MaxRequestBytes < c.Uploads.MaxFileBytes {
		return invalid(uploadsMaxRequestBytesEnv, "must be at least ORBIT_UPLOAD_MAX_FILE_BYTES")
	}
	if c.HTTP.ShutdownDelaySeconds > 300 {
		return invalid(httpShutdownDelayEnv, "the delay cannot exceed 300 seconds")
	}
	if policy := c.Instance.FramePolicy; policy != nil {
		if own, ok := FrameOrigin(c.HTTP.PublicOrigin); ok {
			for _, origin := range policy.Origins {
				if origin == own {
					return invalid(frameOrigins, "cannot contain Orbit's own origin (ORBIT_PUBLIC_ORIGIN)")
				}
			}
		}
	}
	if err := c.RateLimits.validate(); err != nil {
		return err
	}
	if err := c.Mail.validate(); err != nil {
		return err
	}
	if c.Billing != nil {
		return c.Billing.validate()
	}
	return nil
}

// isHTTPOrigin is an absolute http(s) URI with an authority and no path or query, like http::Uri accepts it (a
// fragment is dropped).
func isHTTPOrigin(value string) bool {
	if strings.ContainsAny(value, " \t\r\n") {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return false
	}
	return (u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery
}

func applyEnvironment(config *Config, env map[string]string) error {
	for _, key := range []string{appKeyEnv, stripeSecretKeyEnv, stripeWebhookSecretEnv, fcmServiceAccountEnv} {
		_, plain := env[key]
		_, file := env[key+"_FILE"]
		if plain && file {
			return &AmbiguousSecretError{Key: key}
		}
	}
	var billing billingEnvironment

	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := env[key]
		valueCopy := value
		trimmed := strings.TrimSpace(value)
		var err error
		switch key {
		case environmentEnv:
			switch value {
			case "development":
				config.Environment = EnvironmentDevelopment
			case "production":
				config.Environment = EnvironmentProduction
			default:
				err = invalidEnvironment(key, value)
			}
		case httpPortEnv:
			config.HTTP.Port, err = parseEnv(key, value, parseUint[uint16])
		case httpBindEnv:
			config.HTTP.Bind, err = parseEnv(key, value, parseIP)
		case httpPublicOriginEnv:
			config.HTTP.PublicOrigin = value
		case httpTrustedProxiesEnv:
			config.HTTP.TrustedProxies, err = parseList(key, value, parsePrefix)
		case httpDevNativeRedirectsEnv:
			config.HTTP.DevNativeRedirects = splitList(value)
		case httpShutdownDelayEnv:
			config.HTTP.ShutdownDelaySeconds, err = parseEnv(key, value, parseUint[uint64])
		case dataDatabaseEnv:
			config.Data.Database = value
		case dataDatabaseURLEnv:
			config.Data.DatabaseURL = value
		case dataMaxConnectionsEnv:
			var connections uint32
			connections, err = parseEnv(key, value, parseUint[uint32])
			config.Data.MaxConnections = &connections
		case dataWriteLockEnv:
			switch value {
			case "workspace":
				config.Data.WriteLock = WriteLockWorkspace
			case "global":
				config.Data.WriteLock = WriteLockGlobal
			default:
				err = invalidEnvironment(key, value)
			}
		case dataAttachmentsEnv:
			config.Data.Attachments = value
		case dataBackupsEnv:
			config.Data.Backups = value
		case jobsConcurrencyEnv:
			config.Jobs.Concurrency, err = parseEnv(key, value, parseUint[uint64])
		case uploadsMaxFileBytesEnv:
			config.Uploads.MaxFileBytes, err = parseEnv(key, value, parseUint[uint64])
		case uploadsMaxRequestBytesEnv:
			config.Uploads.MaxRequestBytes, err = parseEnv(key, value, parseUint[uint64])
		case metricsListenEnv:
			config.Metrics.Listen, err = parseEnv(key, value, parseSocketAddr)
		case updateCheckEnv:
			var on bool
			on, err = parseEnv(key, value, parseBool)
			config.NoUpdateCheck = !on
		case mailEnabledEnv:
			config.Mail.Enabled, err = parseEnv(key, value, parseBool)
		case mailHostnameEnv:
			config.Mail.Hostname = asciiLower(trimmed)
		case mailSMTPBindEnv:
			config.Mail.SMTPBind, err = parseEnv(key, value, parseIP)
		case mailSMTPPortEnv:
			config.Mail.SMTPPort, err = parseEnv(key, value, parseUint[uint16])
		case mailModeEnv:
			switch value {
			case "relay":
				config.Mail.Mode = MailModeRelay
			case "direct":
				config.Mail.Mode = MailModeDirect
			default:
				err = invalidEnvironment(key, value)
			}
		case mailRelayCIDRsEnv:
			config.Mail.RelayCIDRs, err = parseList(key, value, parsePrefix)
		case mailRelayAuthservIDEnv:
			config.Mail.RelayAuthservID = &trimmed
		case mailProxyCIDRsEnv:
			config.Mail.ProxyCIDRs, err = parseList(key, value, parsePrefix)
		case mailTLSCertEnv:
			config.Mail.TLSCert = &valueCopy
		case mailTLSKeyEnv:
			config.Mail.TLSKey = &valueCopy
		case mailMaxMessageBytesEnv:
			config.Mail.MaxMessageBytes, err = parseEnv(key, value, parseUint[uint64])
		case mailDNSResolverEnv:
			config.Mail.DNSResolver, err = parseEnv(key, value, parseSocketAddr)
		case mailContentOriginEnv:
			config.Mail.ContentOrigin = &valueCopy
		case mailACMEDirectoryEnv:
			config.Mail.ACMEDirectory = trimmed
		case mailACMERootCAEnv:
			config.Mail.ACMERootCA = value
		case appKeyEnv:
			config.AppKey, err = parseAppKey(value)
		case appKeyFileEnv:
			var text string
			if text, err = readSecretFile(key, value); err == nil {
				config.AppKey, err = parseAppKey(text)
			}
		case cloudEnv:
			billing.cloud, err = parseEnv(key, value, parseBool)
		case stripeSecretKeyEnv:
			billing.secretKey = &valueCopy
		case stripeSecretKeyFileEnv:
			billing.secretKey, err = readSecretFilePtr(key, value)
		case stripeWebhookSecretEnv:
			billing.webhookSecret = &valueCopy
		case stripeWebhookFileEnv:
			billing.webhookSecret, err = readSecretFilePtr(key, value)
		case stripePricesEnv:
			billing.prices = &valueCopy
		case trialDaysEnv:
			billing.trialDays = &valueCopy
		case trialTasksEnv:
			billing.trialTasks = &valueCopy
		case trialPagesEnv:
			billing.trialPages = &valueCopy
		case trialMembersEnv:
			billing.trialMembers = &valueCopy
		case pushRelayURLEnv:
			config.PushRelayURL, err = parsePushRelayURL(key, trimmed)
		case fcmServiceAccountEnv:
			config.FCM = &FCMConfig{ServiceAccount: Secret(value)}
		case fcmServiceAccountFileEnv:
			var text string
			if text, err = readSecretFile(key, value); err == nil {
				config.FCM = &FCMConfig{ServiceAccount: Secret(text)}
			}
		default:
			if name, ok := strings.CutPrefix(key, rateLimitsEnvPrefix); ok {
				if setting := config.RateLimits.setting(asciiLower(name)); setting != nil {
					*setting, err = parseEnv(key, value, parseUint[uint32])
					break
				}
			}
			if isInstanceKey(key) {
				// Read below, as a group.
				break
			}
			if pushRelayOnlyEnv[key] {
				config.IgnoredPushRelayEnv = append(config.IgnoredPushRelayEnv, key)
				break
			}
			if strings.HasPrefix(key, "ORBIT_") && !hasAnyPrefix(key, ignoredEnvPrefixes) {
				err = &UnknownEnvironmentError{Key: key}
			}
		}
		if err != nil {
			return err
		}
	}
	var err error
	if config.Billing, err = billing.config(); err != nil {
		return err
	}
	if config.Instance, err = instanceFromEnvironment(env); err != nil {
		return err
	}
	if config.Billing != nil && config.Instance.RegistrationOpen != nil && *config.Instance.RegistrationOpen &&
		config.Instance.SMTP == nil {
		return invalid("ORBIT_OPEN_REGISTRATION", "Orbit Cloud needs ORBIT_SMTP_* to open registration")
	}
	return nil
}

func hasAnyPrefix(value string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

func parseEnv[T any](key, value string, parse func(string) (T, bool)) (T, error) {
	parsed, ok := parse(value)
	if !ok {
		return parsed, invalidEnvironment(key, value)
	}
	return parsed, nil
}

// splitList splits on commas, trims, and skips empty items.
func splitList(value string) []string {
	var items []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func parseList[T any](key, value string, parse func(string) (T, bool)) ([]T, error) {
	var items []T
	for _, item := range splitList(value) {
		parsed, err := parseEnv(key, item, parse)
		if err != nil {
			return nil, err
		}
		items = append(items, parsed)
	}
	return items, nil
}

func displayIP(address netip.Addr) string {
	if address.Is6() {
		return "[" + address.String() + "]"
	}
	return address.String()
}

func defaultPublicOrigin(bind netip.Addr, port uint16) string {
	return fmt.Sprintf("http://%s:%d", displayIP(bind), port)
}

func readSecretFile(key, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("failed to read secret for %s from %s: %w", key, path, unwrapPathError(err))
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to read secret for %s from %s: %w", key, path, unwrapPathError(err))
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("secret file for %s is not a regular file: %s", key, path)
	}
	tooLarge := fmt.Errorf("secret file for %s exceeds %d bytes: %s", key, maxSecretFileBytes, path)
	if info.Size() > maxSecretFileBytes {
		return "", tooLarge
	}
	bytes, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("failed to read secret for %s from %s: %w", key, path, unwrapPathError(err))
	}
	if len(bytes) > maxSecretFileBytes {
		return "", tooLarge
	}
	if !utf8.Valid(bytes) {
		return "", fmt.Errorf("secret file for %s is not valid UTF-8: %s", key, path)
	}
	return string(bytes), nil
}

func readSecretFilePtr(key, path string) (*string, error) {
	text, err := readSecretFile(key, path)
	if err != nil {
		return nil, err
	}
	return &text, nil
}

// unwrapPathError is the error without the path, with the OS error number: "No such file or directory (os error 2)".
func unwrapPathError(err error) error {
	if pathError, ok := err.(*os.PathError); ok {
		err = pathError.Err
	}
	if errno, ok := err.(syscall.Errno); ok {
		text := errno.Error()
		if text != "" {
			text = strings.ToUpper(text[:1]) + text[1:]
		}
		return fmt.Errorf("%s (os error %d)", text, int(errno))
	}
	return err
}

// parseAppKey does not repeat the value in its error: it is a secret.
func parseAppKey(value string) (*AppKey, error) {
	key, ok := ParseAppKey(value)
	if !ok {
		return nil, invalid(appKeyEnv, "must be base64 of 32 bytes (`openssl rand -base64 32`)")
	}
	return &key, nil
}

// RedactDatabaseURL is url with its password replaced, for logs and error messages.
func RedactDatabaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "[invalid database URL]"
	}
	if u.User != nil {
		if _, set := u.User.Password(); set {
			u.User = url.UserPassword(u.User.Username(), "REDACTED")
		}
	}
	return u.String()
}

// Errors.

// InvalidEnvironmentError is a value that does not parse.
type InvalidEnvironmentError struct{ Key, Value string }

func (e *InvalidEnvironmentError) Error() string {
	return fmt.Sprintf("invalid value for %s: %s", e.Key, e.Value)
}

// InvalidSettingError is a value that parses but is not allowed.
type InvalidSettingError struct{ Key, Detail string }

func (e *InvalidSettingError) Error() string {
	return fmt.Sprintf("invalid configuration setting %s: %s", e.Key, e.Detail)
}

type UnknownEnvironmentError struct{ Key string }

func (e *UnknownEnvironmentError) Error() string {
	return "unknown Orbit environment setting " + e.Key
}

type AmbiguousSecretError struct{ Key string }

func (e *AmbiguousSecretError) Error() string {
	return fmt.Sprintf("both %s and %s_FILE are set", e.Key, e.Key)
}

func invalid(key, detail string) error { return &InvalidSettingError{Key: key, Detail: detail} }

func invalidEnvironment(key, value string) error {
	return &InvalidEnvironmentError{Key: key, Value: value}
}

// Parsers with stricter rules than Go's strconv, so that values that older servers refused stay refused.

// parseUint parses an optional '+', then ASCII digits, no overflow.
func parseUint[T uint16 | uint32 | uint64](value string) (T, bool) {
	value = strings.TrimPrefix(value, "+")
	if value == "" || value[0] == '+' || value[0] == '-' {
		return 0, false
	}
	var bits int
	switch any(T(0)).(type) {
	case uint16:
		bits = 16
	case uint32:
		bits = 32
	default:
		bits = 64
	}
	parsed, err := strconv.ParseUint(value, 10, bits)
	return T(parsed), err == nil
}

// parseInt64 parses an optional sign, then ASCII digits.
func parseInt64(value string) (int64, bool) {
	parsed, err := strconv.ParseInt(value, 10, 64)
	return parsed, err == nil
}

// parseBool accepts exactly "true" or "false".
func parseBool(value string) (bool, bool) {
	switch value {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// parseIP parses an IP address without an IPv6 zone.
func parseIP(value string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(value)
	return addr, err == nil && addr.Zone() == ""
}

func parseSocketAddr(value string) (netip.AddrPort, bool) {
	addr, err := netip.ParseAddrPort(value)
	return addr, err == nil && addr.Addr().Zone() == ""
}

// parsePrefix is ipnet's IpNet FromStr: an address with a prefix length; host bits stay.
func parsePrefix(value string) (netip.Prefix, bool) {
	prefix, err := netip.ParsePrefix(value)
	return prefix, err == nil
}

// isLoopback reports whether addr is a loopback address. An IPv4-mapped IPv6 address is not loopback.
func isLoopback(addr netip.Addr) bool {
	if addr.Is4In6() {
		return false
	}
	return addr.IsLoopback()
}

// asciiLower lowercases the ASCII letters of s only.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func isRustWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// rustQuote puts s in double quotes and escapes quotes, backslashes and control characters (as \u{1b}), for the
// error texts that quote a value.
func rustQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
