package config

// Instance settings from the environment: the mail server, the S3 bucket, the sign-in
// providers, open registration and automatic backups. A set variable replaces the value saved in Admin.

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	openRegistration  = "ORBIT_OPEN_REGISTRATION"
	automaticBackups  = "ORBIT_AUTOMATIC_BACKUPS"
	smtpHost          = "ORBIT_SMTP_HOST"
	smtpPort          = "ORBIT_SMTP_PORT"
	smtpSecurity      = "ORBIT_SMTP_SECURITY"
	smtpUsername      = "ORBIT_SMTP_USERNAME"
	smtpPassword      = "ORBIT_SMTP_PASSWORD"
	smtpFrom          = "ORBIT_SMTP_FROM"
	smtpFromName      = "ORBIT_SMTP_FROM_NAME"
	s3Endpoint        = "ORBIT_S3_ENDPOINT"
	s3Region          = "ORBIT_S3_REGION"
	s3Bucket          = "ORBIT_S3_BUCKET"
	s3Prefix          = "ORBIT_S3_PREFIX"
	s3AccessKeyID     = "ORBIT_S3_ACCESS_KEY_ID"
	s3SecretAccessKey = "ORBIT_S3_SECRET_ACCESS_KEY"
	s3PathStyle       = "ORBIT_S3_PATH_STYLE"
	s3Attachments     = "ORBIT_S3_ATTACHMENTS"
	s3Backups         = "ORBIT_S3_BACKUPS"
	s3KeepDeletedDays = "ORBIT_S3_KEEP_DELETED_DAYS"
	imageProxyFetches = "ORBIT_IMAGE_PROXY_FETCHES"
	googleClientID    = "ORBIT_GOOGLE_CLIENT_ID"
	googleSecret      = "ORBIT_GOOGLE_CLIENT_SECRET"
	githubClientID    = "ORBIT_GITHUB_CLIENT_ID"
	githubSecret      = "ORBIT_GITHUB_CLIENT_SECRET"
	oidcIssuer        = "ORBIT_OIDC_ISSUER"
	oidcClientID      = "ORBIT_OIDC_CLIENT_ID"
	oidcClientSecret  = "ORBIT_OIDC_CLIENT_SECRET"
	oidcDisplayName   = "ORBIT_OIDC_DISPLAY_NAME"
	oidcProvision     = "ORBIT_OIDC_PROVISION"
	frameOrigins      = "ORBIT_FRAME_ORIGINS"
	klipyAPIKey       = "ORBIT_KLIPY_API_KEY"
)

var (
	instanceSecrets = []string{smtpPassword, s3SecretAccessKey, googleSecret, githubSecret, oidcClientSecret,
		callsTurnSecret, klipyAPIKey}
	smtpKeys  = []string{smtpHost, smtpPort, smtpSecurity, smtpUsername, smtpPassword, smtpFrom, smtpFromName}
	s3Keys    = []string{s3Endpoint, s3Region, s3Bucket, s3Prefix, s3AccessKeyID, s3SecretAccessKey, s3PathStyle}
	otherKeys = []string{openRegistration, automaticBackups, s3Attachments, s3Backups, s3KeepDeletedDays,
		imageProxyFetches, googleClientID, googleSecret, githubClientID, githubSecret, oidcIssuer, oidcClientID,
		oidcClientSecret, oidcDisplayName, oidcProvision, frameOrigins, klipyAPIKey}
)

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// isInstanceKey reports whether instanceFromEnvironment reads the variable.
func isInstanceKey(key string) bool {
	if base, ok := strings.CutSuffix(key, "_FILE"); ok && contains(instanceSecrets, base) {
		key = base
	}
	return contains(smtpKeys, key) || contains(s3Keys, key) || contains(otherKeys, key) || contains(callsKeys, key)
}

type SMTPSecurity string

const (
	// TLS from the first byte (usually port 465).
	SMTPSecurityTLS SMTPSecurity = "tls"
	// Plain connection upgraded with STARTTLS (usually port 587).
	SMTPSecurityStartTLS SMTPSecurity = "starttls"
	// No encryption. Only for a mail relay on the same host or private network.
	SMTPSecurityNone SMTPSecurity = "none"
)

func (s SMTPSecurity) defaultPort() uint16 {
	switch s {
	case SMTPSecurityTLS:
		return 465
	case SMTPSecurityStartTLS:
		return 587
	}
	return 25
}

type BackupSchedule string

const (
	BackupOff    BackupSchedule = "off"
	BackupHourly BackupSchedule = "hourly"
	BackupDaily  BackupSchedule = "daily"
)

// SMTPConfig is the mail server from ORBIT_SMTP_*.
type SMTPConfig struct {
	Host        string
	Port        uint16
	Security    SMTPSecurity
	Username    string
	Password    *Secret
	FromAddress string
	FromName    string
}

// S3Config is the bucket from ORBIT_S3_*.
type S3Config struct {
	Endpoint        string
	Region          string
	Bucket          string
	Prefix          string
	AccessKeyID     string
	SecretAccessKey Secret
	PathStyle       bool
}

// OAuthClientConfig is a sign-in provider's OAuth client from ORBIT_GOOGLE_* or ORBIT_GITHUB_*.
type OAuthClientConfig struct {
	ClientID     string
	ClientSecret Secret
}

// OIDCConfig is the OpenID Connect provider from ORBIT_OIDC_*.
type OIDCConfig struct {
	// Without a trailing /.
	Issuer      string
	Client      OAuthClientConfig
	DisplayName string
}

// FramePolicy is ORBIT_FRAME_ORIGINS: which https URLs a custom page may use.
type FramePolicy struct {
	// "any", "listed" or "off".
	Mode string
	// The listed origins; empty for the other modes.
	Origins []string
}

// InstanceConfig holds the instance settings that the environment sets. nil keeps the value saved in Admin.
type InstanceConfig struct {
	RegistrationOpen  *bool
	BackupSchedule    *BackupSchedule
	SMTP              *SMTPConfig
	S3                *S3Config
	AttachmentsInS3   *bool
	BackupsInS3       *bool
	S3KeepDeletedDays *uint32
	ImageProxyFetches *uint32
	Google            *OAuthClientConfig
	GitHub            *OAuthClientConfig
	OIDC              *OIDCConfig
	OIDCProvision     *bool
	FramePolicy       *FramePolicy
	Calls             CallsConfig
	// KlipyAPIKey is ORBIT_KLIPY_API_KEY: the KLIPY API key for GIFs and stickers in chat.
	KlipyAPIKey *Secret
}

func instanceFromEnvironment(env map[string]string) (InstanceConfig, error) {
	values := envValues(env)
	for _, key := range instanceSecrets {
		_, plain := env[key]
		_, file := env[key+"_FILE"]
		if plain && file {
			return InstanceConfig{}, &AmbiguousSecretError{Key: key}
		}
	}
	var config InstanceConfig
	var err error
	if config.S3, err = s3(values); err != nil {
		return config, err
	}
	if config.AttachmentsInS3, err = values.flag(s3Attachments); err != nil {
		return config, err
	}
	if config.BackupsInS3, err = values.flag(s3Backups); err != nil {
		return config, err
	}
	for _, option := range []struct {
		key string
		on  *bool
	}{{s3Attachments, config.AttachmentsInS3}, {s3Backups, config.BackupsInS3}} {
		if option.on != nil && *option.on && config.S3 == nil {
			return config, invalid(option.key,
				"needs the bucket in ORBIT_S3_ENDPOINT, ORBIT_S3_BUCKET, ORBIT_S3_ACCESS_KEY_ID and ORBIT_S3_SECRET_ACCESS_KEY")
		}
	}
	if config.RegistrationOpen, err = values.flag(openRegistration); err != nil {
		return config, err
	}
	if value, ok := values.policy(automaticBackups); ok {
		schedule := BackupSchedule(value)
		if schedule != BackupOff && schedule != BackupHourly && schedule != BackupDaily {
			return config, invalid(automaticBackups, "must be off, hourly or daily")
		}
		config.BackupSchedule = &schedule
	}
	if config.SMTP, err = smtp(values); err != nil {
		return config, err
	}
	if config.S3KeepDeletedDays, err = values.boundedNumber(s3KeepDeletedDays, 1, 365,
		"must be a number of days from 1 to 365"); err != nil {
		return config, err
	}
	if config.ImageProxyFetches, err = values.boundedNumber(imageProxyFetches, 1, 256,
		"must be a number from 1 to 256"); err != nil {
		return config, err
	}
	if config.Google, err = oauthClient(values, googleClientID, googleSecret); err != nil {
		return config, err
	}
	if config.GitHub, err = oauthClient(values, githubClientID, githubSecret); err != nil {
		return config, err
	}
	if config.OIDC, err = oidc(values); err != nil {
		return config, err
	}
	if config.OIDCProvision, err = values.flag(oidcProvision); err != nil {
		return config, err
	}
	if config.Calls, err = callsFromEnvironment(values); err != nil {
		return config, err
	}
	if value, ok := values.text(frameOrigins); ok {
		policy, bad, ok := framePolicyFromEnv(value, "")
		if !ok {
			return config, invalid(frameOrigins, fmt.Sprintf(
				"%s must be `any`, `off`, or an https origin without a path, query or wildcard", rustQuote(bad)))
		}
		config.FramePolicy = &policy
	}
	if config.KlipyAPIKey, err = klipyKey(values); err != nil {
		return config, err
	}
	if config.RegistrationOpen != nil && *config.RegistrationOpen && config.SMTP == nil && config.Google == nil &&
		config.GitHub == nil && config.OIDC == nil {
		return config, invalid(openRegistration,
			"needs a way to confirm the email of a new account: set ORBIT_SMTP_* or a sign-in provider")
	}
	return config, nil
}

type envValues map[string]string

// text is trimmed; an empty value counts as not set.
func (v envValues) text(key string) (string, bool) {
	value, ok := v[key]
	value = strings.TrimSpace(value)
	return value, ok && value != ""
}

// policy is trimmed; an empty value stays set, so its parser rejects it instead of keeping the saved value.
func (v envValues) policy(key string) (string, bool) {
	value, ok := v[key]
	return strings.TrimSpace(value), ok
}

// secret is KEY, or the contents of the file in KEY_FILE.
func (v envValues) secret(key string) (string, bool, error) {
	fileKey := key + "_FILE"
	if path, ok := v.text(fileKey); ok {
		text, err := readSecretFile(fileKey, path)
		if err != nil {
			return "", false, err
		}
		text = strings.TrimSpace(text)
		return text, text != "", nil
	}
	value, ok := v.text(key)
	return value, ok, nil
}

func (v envValues) flag(key string) (*bool, error) {
	value, ok := v.policy(key)
	if !ok {
		return nil, nil
	}
	var on bool
	switch asciiLower(value) {
	case "true", "1":
		on = true
	case "false", "0":
		on = false
	default:
		return nil, invalid(key, "must be true or false")
	}
	return &on, nil
}

func (v envValues) boundedNumber(key string, min, max uint32, detail string) (*uint32, error) {
	value, ok := v.policy(key)
	if !ok {
		return nil, nil
	}
	number, ok := parseUint[uint32](value)
	if !ok || number < min || number > max {
		return nil, invalid(key, detail)
	}
	return &number, nil
}

func (v envValues) any(keys ...string) bool {
	for _, key := range keys {
		if _, ok := v[key]; ok {
			return true
		}
		if _, ok := v[key+"_FILE"]; ok {
			return true
		}
	}
	return false
}

func required(v envValues, key, group string) (string, error) {
	value, ok := v.text(key)
	if !ok {
		return "", invalid(key, fmt.Sprintf("is required with the other %s variables", group))
	}
	return value, nil
}

func smtp(v envValues) (*SMTPConfig, error) {
	if !v.any(smtpKeys...) {
		return nil, nil
	}
	host, err := required(v, smtpHost, "ORBIT_SMTP_*")
	if err != nil {
		return nil, err
	}
	if len(host) > 253 || strings.IndexFunc(host, isRustWhitespace) >= 0 {
		return nil, invalid(smtpHost, "must be the mail server's host name")
	}
	security := SMTPSecurityStartTLS
	if value, ok := v.text(smtpSecurity); ok {
		security = SMTPSecurity(value)
		if security != SMTPSecurityTLS && security != SMTPSecurityStartTLS && security != SMTPSecurityNone {
			return nil, invalid(smtpSecurity, "must be tls, starttls or none")
		}
	}
	port := security.defaultPort()
	if value, ok := v.text(smtpPort); ok {
		parsed, ok := parseUint[uint16](value)
		if !ok || parsed == 0 {
			return nil, invalid(smtpPort, "must be a port from 1 to 65535")
		}
		port = parsed
	}
	from, err := required(v, smtpFrom, "ORBIT_SMTP_*")
	if err != nil {
		return nil, err
	}
	if !validAddress(from) {
		return nil, invalid(smtpFrom, "must be one email address")
	}
	fromName, _ := v.text(smtpFromName)
	if utf8.RuneCountInString(fromName) > 120 {
		return nil, invalid(smtpFromName, "must be at most 120 characters")
	}
	username, _ := v.text(smtpUsername)
	password, set, err := v.secret(smtpPassword)
	if err != nil {
		return nil, err
	}
	config := &SMTPConfig{Host: host, Port: port, Security: security, Username: username, FromAddress: from,
		FromName: fromName}
	if set {
		secret := Secret(password)
		config.Password = &secret
	}
	return config, nil
}

// validAddress is a rough check; the server checks the address fully when it starts.
func validAddress(address string) bool {
	if len(address) > 320 || strings.IndexFunc(address, isRustWhitespace) >= 0 {
		return false
	}
	at := strings.LastIndexByte(address, '@')
	return at > 0 && at < len(address)-1
}

func s3(v envValues) (*S3Config, error) {
	if !v.any(s3Keys...) {
		return nil, nil
	}
	const group = "ORBIT_S3_*"
	endpoint, err := required(v, s3Endpoint, group)
	if err != nil {
		return nil, err
	}
	endpoint = strings.TrimRight(endpoint, "/")
	if !(strings.HasPrefix(endpoint, "https://") || strings.HasPrefix(endpoint, "http://")) || len(endpoint) > 2048 {
		return nil, invalid(s3Endpoint, "must be the http(s) URL of the S3 server")
	}
	bucket, err := required(v, s3Bucket, group)
	if err != nil {
		return nil, err
	}
	if len(bucket) < 3 || len(bucket) > 63 {
		return nil, invalid(s3Bucket, "must be a bucket name of 3 to 63 characters")
	}
	region, ok := v.text(s3Region)
	if !ok {
		region = "us-east-1"
	}
	if len(region) > 64 {
		return nil, invalid(s3Region, "must be at most 64 characters")
	}
	prefix, _ := v.text(s3Prefix)
	prefix = strings.Trim(prefix, "/")
	if !validS3Prefix(prefix) {
		return nil, invalid(s3Prefix, "may use letters, digits, '-', '_', '.' and '/' (at most 512)")
	}
	accessKeyID, err := required(v, s3AccessKeyID, group)
	if err != nil {
		return nil, err
	}
	secret, set, err := v.secret(s3SecretAccessKey)
	if err != nil {
		return nil, err
	}
	if !set {
		return nil, invalid(s3SecretAccessKey, "is required with the other ORBIT_S3_* variables")
	}
	pathStyle, err := v.flag(s3PathStyle)
	if err != nil {
		return nil, err
	}
	return &S3Config{Endpoint: endpoint, Region: region, Bucket: bucket, Prefix: prefix, AccessKeyID: accessKeyID,
		SecretAccessKey: Secret(secret), PathStyle: pathStyle != nil && *pathStyle}, nil
}

func validS3Prefix(prefix string) bool {
	if len(prefix) > 512 {
		return false
	}
	for _, c := range []byte(prefix) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_./", c) >= 0) {
			return false
		}
	}
	for _, part := range strings.Split(prefix, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// klipyAPIKeyMaxBytes is the most bytes of a KLIPY API key, the same limit as a key saved in Admin.
const klipyAPIKeyMaxBytes = 200

// klipyKey is ORBIT_KLIPY_API_KEY(_FILE). A key goes into the path of KLIPY's URLs, so it has no whitespace and no /.
func klipyKey(v envValues) (*Secret, error) {
	key, set, err := v.secret(klipyAPIKey)
	if err != nil || !set {
		return nil, err
	}
	if !ValidKlipyAPIKey(key) {
		return nil, invalid(klipyAPIKey, "must be at most 200 bytes without spaces, `/`, `?` or `#`")
	}
	secret := Secret(key)
	return &secret, nil
}

// ValidKlipyAPIKey reports whether key fits in a URL path segment: 1 to 200 bytes of visible ASCII other than /, ?,
// # and %.
func ValidKlipyAPIKey(key string) bool {
	if len(key) == 0 || len(key) > klipyAPIKeyMaxBytes {
		return false
	}
	for i := 0; i < len(key); i++ {
		b := key[i]
		if b <= ' ' || b > '~' || b == '/' || b == '?' || b == '#' || b == '%' {
			return false
		}
	}
	return true
}

func oauthClient(v envValues, idKey, secretKey string) (*OAuthClientConfig, error) {
	if !v.any(idKey, secretKey) {
		return nil, nil
	}
	clientID, ok := v.text(idKey)
	if !ok {
		return nil, invalid(idKey, "is required with "+secretKey)
	}
	if len(clientID) > 256 {
		return nil, invalid(idKey, "must be at most 256 characters")
	}
	secret, set, err := v.secret(secretKey)
	if err != nil {
		return nil, err
	}
	if !set {
		return nil, invalid(secretKey, "is required with "+idKey)
	}
	if len(secret) > 512 {
		return nil, invalid(secretKey, "must be at most 512 characters")
	}
	return &OAuthClientConfig{ClientID: clientID, ClientSecret: Secret(secret)}, nil
}

// OIDCIssuer is the issuer without a trailing /, or false when it is not an http(s) URL without query or fragment
// of at most 255 characters.
func OIDCIssuer(value string) (string, bool) {
	issuer := strings.TrimRight(strings.TrimSpace(value), "/")
	u, err := url.Parse(issuer)
	valid := err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.RawQuery == "" &&
		!u.ForceQuery && !strings.Contains(issuer, "#")
	return issuer, valid && len(issuer) <= 255
}

// OIDCDisplayName is the name on the sign-in button: "SSO" when empty, false when longer than 50 characters.
func OIDCDisplayName(value string) (string, bool) {
	name := strings.TrimSpace(value)
	if name == "" {
		name = "SSO"
	}
	return name, utf8.RuneCountInString(name) <= 50
}

func oidc(v envValues) (*OIDCConfig, error) {
	if !v.any(oidcIssuer, oidcClientID, oidcClientSecret, oidcDisplayName) {
		return nil, nil
	}
	rawIssuer, err := required(v, oidcIssuer, "ORBIT_OIDC_*")
	if err != nil {
		return nil, err
	}
	issuer, ok := OIDCIssuer(rawIssuer)
	if !ok {
		return nil, invalid(oidcIssuer, "must be an http(s) issuer URL without query or fragment, at most 255 characters")
	}
	client, err := oauthClient(v, oidcClientID, oidcClientSecret)
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, invalid(oidcClientID, "is required with ORBIT_OIDC_ISSUER")
	}
	name, _ := v.text(oidcDisplayName)
	displayName, ok := OIDCDisplayName(name)
	if !ok {
		return nil, invalid(oidcDisplayName, "must be at most 50 characters")
	}
	return &OIDCConfig{Issuer: issuer, Client: *client, DisplayName: displayName}, nil
}

// framePolicyFromEnv parses `any`, `off`, or a comma-separated list of origins; on failure it returns the bad entry.
func framePolicyFromEnv(value, publicOrigin string) (FramePolicy, string, bool) {
	switch strings.TrimSpace(value) {
	case "any":
		return FramePolicy{Mode: "any"}, "", true
	case "off":
		return FramePolicy{Mode: "off"}, "", true
	}
	own, hasOwn := FrameOrigin(publicOrigin)
	var origins []string
	for _, entry := range strings.Split(strings.TrimSpace(value), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		origin, ok := FrameOrigin(entry)
		if !ok || (hasOwn && origin == own) {
			return FramePolicy{}, entry, false
		}
		if !contains(origins, origin) {
			origins = append(origins, origin)
		}
	}
	return FramePolicy{Mode: "listed", Origins: origins}, "", true
}

// FrameOrigin is value as the browser writes the origin (https://host, with a port only when it is not 443), or
// false when it is not an https origin without a path, query, credentials or wildcard.
func FrameOrigin(value string) (string, bool) {
	value = asciiLower(strings.TrimRight(strings.TrimSpace(value), "/"))
	if strings.ContainsAny(value, "@* ;,'") {
		return "", false
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" ||
		u.ForceQuery {
		return "", false
	}
	host := u.Host
	if !uriAuthority(host) {
		return "", false
	}
	port := u.Port()
	host = strings.TrimSuffix(strings.TrimSuffix(host, ":"+port), ":")
	if host == "" {
		return "", false
	}
	if number, err := strconv.ParseUint(port, 10, 16); err == nil && number != 443 {
		return fmt.Sprintf("https://%s:%d", host, number), true
	}
	return "https://" + host, true
}

// uriAuthority reports whether host is a valid URI authority: only URI characters, and a '%' only inside an IPv6
// literal. Go's url.Parse is more lenient ('"', '{').
func uriAuthority(host string) bool {
	for i := 0; i < len(host); i++ {
		b := host[i]
		switch {
		case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9':
		case strings.IndexByte("!$&()+-.:=[]_~", b) >= 0:
		case b == '%' && strings.HasPrefix(host, "["):
		default:
			return false
		}
	}
	return true
}
