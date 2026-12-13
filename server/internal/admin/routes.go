package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/custompages"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/imagecompression"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/workspacestorage"
)

// Options are what the Admin routes need of the running server (WorkspaceState).
type Options struct {
	Auth   *session.Authenticator
	Mailer *mailer.Mailer
	Alerts *AdminAlerts
	// PublicOrigin is ORBIT_PUBLIC_ORIGIN, for recovery links and provider callback URLs.
	PublicOrigin string
	// Billing is Orbit Cloud (billing::enabled).
	Billing bool
	// Environment is the ORBIT_* instance settings.
	Environment *config.InstanceConfig
	// AppKey encrypts saved secrets; nil makes saving one a 503.
	AppKey *config.AppKey
	// Applied, Blobs: the storage the server uses and the files still waiting to move; nil without object storage.
	Applied *objectstorage.Applied
	Blobs   *files.TieredBlobStore
	// Compressor is "Compress images"; nil when this server cannot compress.
	Compressor *imagecompression.ImageCompressor
	// Backups is nil when the backup service is not available (503 backup_unavailable).
	Backups *backup.Service
	// UpdateCheck is nil when ORBIT_UPDATE_CHECK=false or on Orbit Cloud.
	UpdateCheck *UpdateCheck
	// Version is the version this server runs.
	Version string
	// Background is the server's lifetime, for work that outlives the request (image compression).
	Background context.Context
}

type routes struct {
	Options
	db          *db.Database
	identity    *identity.Store
	instance    *instance.Store
	settings    *SettingsStore
	accounts    *AccountStore
	customPages *custompages.Store
}

// Register adds the /api/v1/admin settings, users, alerts, update and backup routes.
func Register(r *httpx.Router, database *db.Database, options Options) {
	if options.Environment == nil {
		options.Environment = &config.InstanceConfig{}
	}
	if options.Background == nil {
		options.Background = context.Background()
	}
	h := &routes{Options: options, db: database, identity: identity.NewStore(database),
		instance: instance.NewStore(database), settings: NewSettingsStore(database, options.Billing, options.Environment),
		accounts:    NewAccountStore(database),
		customPages: custompages.NewStore(database, options.Environment.FramePolicy, options.PublicOrigin)}
	r.Handle("GET /api/v1/admin/settings", h.getSettings)
	r.Handle("PUT /api/v1/admin/settings/registration", h.setRegistration)
	r.Handle("PUT /api/v1/admin/settings/oidc-provision", h.setOIDCProvision)
	r.Handle("PUT /api/v1/admin/settings/custom-pages", h.setCustomPagePolicy)
	r.Handle("PUT /api/v1/admin/settings/smtp", h.saveSMTP)
	r.Handle("DELETE /api/v1/admin/settings/smtp", h.removeSMTP)
	r.Handle("POST /api/v1/admin/settings/smtp/test", h.sendTestEmail)
	r.Handle("PUT /api/v1/admin/settings/klipy", h.saveKlipy)
	r.Handle("DELETE /api/v1/admin/settings/klipy", h.removeKlipy)
	r.Handle("PUT /api/v1/admin/settings/s3", h.saveS3)
	r.Handle("DELETE /api/v1/admin/settings/s3", h.removeS3)
	r.Handle("PUT /api/v1/admin/settings/sign-in-providers/{provider}", h.saveSignInProvider)
	r.Handle("DELETE /api/v1/admin/settings/sign-in-providers/{provider}", h.removeSignInProvider)
	r.Handle("PUT /api/v1/admin/settings/storage", h.saveStorageOptions)
	r.Handle("PUT /api/v1/admin/settings/limits", h.saveLimits)
	r.Handle("GET /api/v1/admin/jobs/limits", h.getJobLimits)
	r.Handle("PUT /api/v1/admin/jobs/limits", h.saveJobLimits)
	r.Handle("POST /api/v1/admin/attachments/compress", h.startImageCompression)
	h.registerUsers(r)
	h.registerBackups(r)
}

// ---- shared checks ----------------------------------------------------------------------------------------

// requireAdmin is require_installation_admin: 403 installation_admin_required for anyone but an active admin.
func (h *routes) requireAdmin(ctx context.Context, userID id.ID) error {
	admin, err := h.identity.IsInstallationAdmin(ctx, userID)
	if err != nil {
		return httpx.Internal(err)
	}
	if !admin {
		return httpx.NewError(http.StatusForbidden, "installation_admin_required", "Installation administrator required",
			"Only an installation administrator may do this.")
	}
	return nil
}

// requireRoot is require_root: a session (401), then an installation admin (403).
func (h *routes) requireRoot(c *httpx.Ctx) (*session.Session, error) {
	s, err := h.Auth.Require(c)
	if err != nil {
		return nil, err
	}
	if err := h.requireAdmin(c.Context(), s.User.ID); err != nil {
		return nil, err
	}
	return s, nil
}

// withInstance gives err a fixed instance, which some routes name instead of the request path.
func withInstance(instance string, err error) error {
	var problem *httpx.Error
	if errors.As(err, &problem) {
		return problem.WithInstance(instance)
	}
	return err
}

func setByEnvironment(variables string) *httpx.Error {
	return httpx.NewError(http.StatusConflict, "set_by_environment", "Set by the environment",
		variables+" sets this on the server. Change the environment variable and restart Orbit.")
}

func emailNotConfigured() *httpx.Error {
	return httpx.NewError(http.StatusConflict, "email_not_configured", "Email not configured",
		"Save a mail server in Admin → Settings first.")
}

func appKeyMissing() *httpx.Error {
	return httpx.NewError(http.StatusServiceUnavailable, "app_key_missing", "App key missing",
		"The server has no app key to encrypt the secret with.")
}

// enabledMailer is the mailer when a mail server is saved.
func (h *routes) enabledMailer(ctx context.Context) *mailer.Mailer {
	if h.Mailer == nil {
		return nil
	}
	if on, err := h.Mailer.Enabled(ctx); err != nil || !on {
		return nil
	}
	return h.Mailer
}

func (h *routes) key() *[32]byte {
	if h.AppKey == nil {
		return nil
	}
	return (*[32]byte)(h.AppKey)
}

// ---- the settings view ------------------------------------------------------------------------------------

type smtpView struct {
	Host     string              `json:"host"`
	Port     uint16              `json:"port"`
	Security config.SMTPSecurity `json:"security"`
	Username *string             `json:"username"`
	// A password is saved. The password itself is never returned.
	PasswordSet bool    `json:"password_set"`
	FromAddress string  `json:"from_address"`
	FromName    *string `json:"from_name"`
}

// s3View is the saved bucket. The secret key is never returned.
type s3View struct {
	Endpoint    string `json:"endpoint"`
	Region      string `json:"region"`
	Bucket      string `json:"bucket"`
	Prefix      string `json:"prefix"`
	AccessKeyID string `json:"access_key_id"`
	PathStyle   bool   `json:"path_style"`
}

type storageView struct {
	S3                *s3View                             `json:"s3"`
	AttachmentsInS3   bool                                `json:"attachments_in_s3"`
	BackupsInS3       bool                                `json:"backups_in_s3"`
	BackupSchedule    config.BackupSchedule               `json:"backup_schedule"`
	S3KeepDeletedDays uint32                              `json:"s3_keep_deleted_days"`
	Checking          bool                                `json:"checking"`
	FilesToMove       uint64                              `json:"files_to_move"`
	MoveError         *string                             `json:"move_error"`
	ImageCompression  *imagecompression.CompressionStatus `json:"image_compression"`
}

type limitsView struct {
	MaxOwnedWorkspaces         *uint32 `json:"max_owned_workspaces"`
	WorkspaceStorageQuotaBytes *uint64 `json:"workspace_storage_quota_bytes"`
	ImageProxyFetches          uint32  `json:"image_proxy_fetches"`
	ChatMessageMaxChars        uint32  `json:"chat_message_max_chars"`
}

type mailView struct {
	MailEnabled bool `json:"mail_enabled"`
}

type signInProviderView struct {
	Provider    instance.Provider `json:"provider"`
	ClientID    string            `json:"client_id"`
	Issuer      *string           `json:"issuer"`
	DisplayName *string           `json:"display_name"`
	SecretSet   bool              `json:"secret_set"`
	CallbackURL string            `json:"callback_url"`
}

type environmentView struct {
	RegistrationOpen  bool                `json:"registration_open"`
	OIDCProvision     bool                `json:"oidc_provision"`
	FrameOrigins      bool                `json:"frame_origins"`
	SMTP              bool                `json:"smtp"`
	S3                bool                `json:"s3"`
	AttachmentsInS3   bool                `json:"attachments_in_s3"`
	BackupsInS3       bool                `json:"backups_in_s3"`
	BackupSchedule    bool                `json:"backup_schedule"`
	S3KeepDeletedDays bool                `json:"s3_keep_deleted_days"`
	ImageProxyFetches bool                `json:"image_proxy_fetches"`
	SignInProviders   []instance.Provider `json:"sign_in_providers"`
	// ORBIT_KLIPY_API_KEY.
	Klipy bool `json:"klipy"`
}

// klipyView is GIFs and stickers from KLIPY in chat. The key itself is never returned.
type klipyView struct {
	// A KLIPY API key is saved here or set by ORBIT_KLIPY_API_KEY: chat members can send GIFs and stickers.
	KeySet bool `json:"key_set"`
}

type settingsView struct {
	RegistrationOpen  bool                   `json:"registration_open"`
	OIDCProvision     bool                   `json:"oidc_provision"`
	RegistrationReady bool                   `json:"registration_ready"`
	SMTP              *smtpView              `json:"smtp"`
	Storage           storageView            `json:"storage"`
	Limits            limitsView             `json:"limits"`
	Mail              mailView               `json:"mail"`
	SignInProviders   []signInProviderView   `json:"sign_in_providers"`
	CustomPages       custompages.PolicyView `json:"custom_pages"`
	Klipy             klipyView              `json:"klipy"`
	Environment       environmentView        `json:"environment"`
}

func callbackURL(publicOrigin string, provider instance.Provider) string {
	return strings.TrimRight(publicOrigin, "/") + "/api/v1/auth/providers/" + string(provider) + "/callback"
}

// settingsView is settings_view: the whole Admin → Settings page.
func (h *routes) settingsView(c *httpx.Ctx) error {
	ctx := c.Context()
	settings, err := h.instance.Get(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	saved, err := objectstorage.LoadSaved(ctx, h.db, h.Environment)
	if err != nil {
		return httpx.Internal(err)
	}
	storage := saved.Installation
	limits, err := h.instance.Limits(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	mailEnabled, err := h.instance.MailEnabled(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	providers, err := h.instance.SignInProviders(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	klipyKey, err := h.instance.KlipyAPIKey(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	view := settingsView{
		Klipy:             klipyView{KeySet: klipyKey != nil},
		RegistrationOpen:  settings.RegistrationOpen,
		OIDCProvision:     settings.OIDCProvision,
		RegistrationReady: canConfirmSignUp(h.Billing, settings.SMTP != nil, len(providers) > 0),
		SignInProviders:   []signInProviderView{},
		Limits: limitsView{MaxOwnedWorkspaces: limits.MaxOwnedWorkspaces,
			WorkspaceStorageQuotaBytes: limits.WorkspaceStorageQuotaBytes,
			ImageProxyFetches:          limits.ImageProxyFetches, ChatMessageMaxChars: limits.ChatMessageMaxChars},
		Mail: mailView{MailEnabled: mailEnabled},
	}
	for _, p := range providers {
		item := signInProviderView{Provider: p.Provider, ClientID: p.ClientID, SecretSet: len(p.ClientSecret) > 0,
			CallbackURL: callbackURL(h.PublicOrigin, p.Provider)}
		if p.OIDC != nil {
			issuer, name := strings.TrimRight(p.OIDC.Issuer, "/"), p.OIDC.DisplayName
			item.Issuer, item.DisplayName = &issuer, &name
		}
		view.SignInProviders = append(view.SignInProviders, item)
	}
	env := h.Environment
	view.Environment = environmentView{
		RegistrationOpen: env.RegistrationOpen != nil, OIDCProvision: env.OIDCProvision != nil,
		FrameOrigins: env.FramePolicy != nil, SMTP: env.SMTP != nil, S3: env.S3 != nil,
		AttachmentsInS3: env.AttachmentsInS3 != nil, BackupsInS3: env.BackupsInS3 != nil,
		BackupSchedule: env.BackupSchedule != nil, S3KeepDeletedDays: env.S3KeepDeletedDays != nil,
		ImageProxyFetches: env.ImageProxyFetches != nil, SignInProviders: []instance.Provider{},
		Klipy: env.KlipyAPIKey != nil,
	}
	for _, p := range instance.EnvironmentOf(h.db).SignInProviders {
		view.Environment.SignInProviders = append(view.Environment.SignInProviders, p.Provider)
	}
	var moving files.BlobMoveStatus
	if h.Blobs != nil {
		status, known := h.Blobs.Status()
		view.Storage.Checking = !known
		moving = status
	}
	view.Storage.FilesToMove = uint64(max(moving.Remaining, 0))
	view.Storage.MoveError = moving.Error
	if s3 := storage.S3; s3 != nil {
		view.Storage.S3 = &s3View{Endpoint: s3.Endpoint, Region: s3.Region, Bucket: s3.Bucket, Prefix: s3.Prefix,
			AccessKeyID: s3.AccessKeyID, PathStyle: s3.PathStyle}
	}
	view.Storage.AttachmentsInS3, view.Storage.BackupsInS3 = storage.AttachmentsInS3, storage.BackupsInS3
	view.Storage.BackupSchedule, view.Storage.S3KeepDeletedDays = storage.BackupSchedule, storage.S3KeepDeletedDays
	if h.Compressor != nil {
		status := h.Compressor.Status()
		view.Storage.ImageCompression = &status
	}
	if view.CustomPages, err = h.customPages.AdminView(ctx); err != nil {
		return httpx.Internal(err)
	}
	if smtp := settings.SMTP; smtp != nil {
		view.SMTP = &smtpView{Host: smtp.Host, Port: smtp.Port, Security: smtp.Security, Username: smtp.Username,
			PasswordSet: smtp.Password != nil, FromAddress: smtp.FromAddress, FromName: smtp.FromName}
	}
	return c.OK(view)
}

func (h *routes) getSettings(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	return h.settingsView(c)
}

// ---- registration, OIDC provision, custom pages -----------------------------------------------------------

type registrationBody struct {
	Open bool `json:"open"`
}

// setRegistration opens or closes registration. Opening needs a saved mail server (409 email_not_configured).
func (h *routes) setRegistration(c *httpx.Ctx) error {
	var body registrationBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.RegistrationOpen != nil {
		return setByEnvironment("ORBIT_OPEN_REGISTRATION")
	}
	err = h.settings.SetRegistrationOpen(c.Context(), s.User.ID, body.Open, c.RequestID(), timestamp.Now())
	if errors.Is(err, ErrEmailNotConfigured) {
		return emailNotConfigured()
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

type oidcProvisionBody struct {
	On bool `json:"on"`
}

// setOIDCProvision turns on or off that a first OpenID Connect sign-in creates an account.
func (h *routes) setOIDCProvision(c *httpx.Ctx) error {
	var body oidcProvisionBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.OIDCProvision != nil {
		return setByEnvironment("ORBIT_OIDC_PROVISION")
	}
	err = h.settings.SetOIDCProvision(c.Context(), s.User.ID, body.On, c.RequestID(), timestamp.Now())
	if errors.Is(err, ErrOIDCNotConfigured) {
		return httpx.NewError(http.StatusConflict, "oidc_not_configured", "OpenID Connect is not set up",
			"Set the ORBIT_OIDC_* environment variables first.")
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// customPageMode is CustomPageMode: any, listed or off.
type customPageMode string

func (m *customPageMode) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"any"`, `"listed"`, `"off"`:
		*m = customPageMode(strings.Trim(string(data), `"`))
		return nil
	}
	return fmt.Errorf("unknown variant %s", data)
}

type customPagePolicyBody struct {
	Mode customPageMode `json:"mode"`
	// https origins without a path, for the listed mode. Kept in the other modes. Not Orbit's own origin.
	Origins []string `json:"origins" default:""`
}

// frameOriginList is orbit_platform::frame_origin_list: the origins as the browser writes them, without
// duplicates; false and the entry for one that is not an https origin or is Orbit's own.
func frameOriginList(entries []string, publicOrigin string) ([]string, string, bool) {
	own, hasOwn := config.FrameOrigin(publicOrigin)
	origins := []string{}
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		origin, ok := config.FrameOrigin(entry)
		if !ok || (hasOwn && origin == own) {
			return nil, entry, false
		}
		duplicate := false
		for _, seen := range origins {
			duplicate = duplicate || seen == origin
		}
		if !duplicate {
			origins = append(origins, origin)
		}
	}
	return origins, "", true
}

// rustDebug quotes s for an error text: \" \\ \n \r \t \0 escaped, other control characters as \u{hex}.
func rustDebug(s string) string {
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

// setCustomPagePolicy saves which URLs workspace admins may use for custom pages.
func (h *routes) setCustomPagePolicy(c *httpx.Ctx) error {
	var body customPagePolicyBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.FramePolicy != nil {
		return setByEnvironment("ORBIT_FRAME_ORIGINS")
	}
	origins, entry, ok := frameOriginList(body.Origins, h.PublicOrigin)
	if !ok {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_frame_origin", "Invalid origin",
			rustDebug(entry)+" is not allowed. Use https origins without a path, such as https://grafana.example.com, "+
				"and not Orbit's own address.")
	}
	if err := h.settings.SetCustomPagePolicy(c.Context(), s.User.ID, string(body.Mode), origins, c.RequestID(),
		timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// ---- mail server ------------------------------------------------------------------------------------------

// smtpSecurity is SmtpSecurity in a request: tls, starttls or none.
type smtpSecurity config.SMTPSecurity

func (s *smtpSecurity) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"tls"`, `"starttls"`, `"none"`:
		*s = smtpSecurity(strings.Trim(string(data), `"`))
		return nil
	}
	return fmt.Errorf("unknown variant %s", data)
}

type smtpBody struct {
	Host     string       `json:"host"`
	Port     uint16       `json:"port"`
	Security smtpSecurity `json:"security"`
	Username *string      `json:"username"`
	// Absent: keep the saved password. Empty: remove it. Otherwise: the new password.
	Password    *string `json:"password"`
	FromAddress string  `json:"from_address"`
	FromName    *string `json:"from_name"`
}

func invalidSMTP(field, detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, "invalid_smtp_settings", "Invalid mail settings",
		field+": "+detail)
}

func optionalText(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func (h *routes) saveSMTP(c *httpx.Ctx) error {
	var body smtpBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.SMTP != nil {
		return setByEnvironment("ORBIT_SMTP_*")
	}
	host := strings.TrimSpace(body.Host)
	if host == "" || len(host) > 253 || strings.IndexFunc(host, isWhitespace) >= 0 {
		return invalidSMTP("host", "enter the mail server's host name.")
	}
	if body.Port == 0 {
		return invalidSMTP("port", "enter a port from 1 to 65535.")
	}
	from := strings.TrimSpace(body.FromAddress)
	if !mailer.ValidAddress(from) {
		return invalidSMTP("from_address", "enter one email address.")
	}
	username, fromName := optionalText(body.Username), optionalText(body.FromName)
	if fromName != nil && utf8.RuneCountInString(*fromName) > 120 {
		return invalidSMTP("from_name", "use at most 120 characters.")
	}
	change := PasswordChange{Keep: body.Password == nil}
	if body.Password != nil {
		if *body.Password == "" {
			change.Clear = true
		} else {
			key := h.key()
			if key == nil {
				return httpx.NewError(http.StatusServiceUnavailable, "app_key_missing", "App key missing",
					"The server has no app key to encrypt the password with.")
			}
			if change.Set, err = secretbox.EncryptSecret(key, *body.Password); err != nil {
				return httpx.Internal(errors.New("could not encrypt the secret"))
			}
		}
	}
	smtp := instance.SMTPSettings{Host: host, Port: body.Port, Security: config.SMTPSecurity(body.Security),
		Username: username, FromAddress: from, FromName: fromName}
	if err := h.settings.SaveSMTP(c.Context(), s.User.ID, smtp, change, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// isWhitespace reports whether r has the Unicode White_Space property.
func isWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// removeSMTP removes the mail server. Registration closes with it. Orbit Cloud refuses (409 smtp_required).
func (h *routes) removeSMTP(c *httpx.Ctx) error {
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.SMTP != nil {
		return setByEnvironment("ORBIT_SMTP_*")
	}
	err = h.settings.ClearSMTP(c.Context(), s.User.ID, c.RequestID(), timestamp.Now())
	if errors.Is(err, ErrSMTPRequired) {
		return httpx.NewError(http.StatusConflict, "smtp_required", "Mail server required",
			"Orbit Cloud needs a mail server. Save a different one instead.")
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// ---- KLIPY ------------------------------------------------------------------------------------------------

type klipyBody struct {
	// The KLIPY API key (at most 200 bytes, no spaces). It is stored encrypted and never returned.
	APIKey string `json:"api_key"`
}

// saveKlipy saves the KLIPY API key that lets chat members send GIFs and stickers. 422 invalid_klipy_settings for
// an empty or too long key, 409 set_by_environment when ORBIT_KLIPY_API_KEY sets it.
func (h *routes) saveKlipy(c *httpx.Ctx) error {
	var body klipyBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.KlipyAPIKey != nil {
		return setByEnvironment("ORBIT_KLIPY_API_KEY")
	}
	apiKey := strings.TrimSpace(body.APIKey)
	if !config.ValidKlipyAPIKey(apiKey) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_klipy_settings", "Invalid KLIPY settings",
			"api_key: enter the KLIPY API key (at most 200 characters, no spaces).")
	}
	key := h.key()
	if key == nil {
		return appKeyMissing()
	}
	sealed, err := secretbox.EncryptSecret(key, apiKey)
	if err != nil {
		return httpx.Internal(errors.New("could not encrypt the secret"))
	}
	if err := h.settings.SaveKlipyAPIKey(c.Context(), s.User.ID, sealed, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// removeKlipy removes the saved KLIPY API key: chat members can no longer send GIFs and stickers. 409
// set_by_environment when ORBIT_KLIPY_API_KEY sets it.
func (h *routes) removeKlipy(c *httpx.Ctx) error {
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.KlipyAPIKey != nil {
		return setByEnvironment("ORBIT_KLIPY_API_KEY")
	}
	if err := h.settings.SaveKlipyAPIKey(c.Context(), s.User.ID, nil, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// emailFailed is the 502 of an email the mail server did not take; the SMTP server's own text stays in the log.
func emailFailed(err error) *httpx.Error {
	slog.Warn("email could not be sent", "error", err.Error())
	cause := err.Error()
	var smtpError *mailer.SMTPError
	var addressError *mailer.AddressError
	switch {
	case errors.As(err, &smtpError):
		cause = "the SMTP connection or delivery failed"
	case errors.As(err, &addressError):
		cause = "an email address is invalid"
	}
	return httpx.NewError(http.StatusBadGateway, "email_failed", "Email failed",
		"The email could not be sent: "+cause)
}

// sendTestEmail sends a test email to the root user's own address and waits for the mail server.
func (h *routes) sendTestEmail(c *httpx.Ctx) error {
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	m := h.enabledMailer(c.Context())
	if m == nil {
		return emailNotConfigured()
	}
	if err := m.Send(c.Context(), mailer.Test(s.User.Email)); err != nil {
		return emailFailed(err)
	}
	return c.NoContent()
}

// ---- storage ----------------------------------------------------------------------------------------------

func storageUnreachable(err error) *httpx.Error {
	slog.Warn("bucket check failed", "error", err.Error())
	summary := err.Error()
	var s3Error *files.S3Error
	if errors.As(err, &s3Error) {
		summary = s3Error.Summary()
	}
	return httpx.NewError(http.StatusBadGateway, "storage_unreachable", "Storage unreachable",
		"Orbit could not use the bucket: "+summary)
}

func storageInUse(detail string) *httpx.Error {
	return httpx.NewError(http.StatusConflict, "storage_in_use", "Storage in use", detail)
}

func invalidStorage(field, detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, "invalid_storage_settings", "Invalid storage settings",
		field+": "+detail)
}

// reloadStorage makes the running server, and the other servers of the database, use the saved storage settings.
func (h *routes) reloadStorage(c *httpx.Ctx) error {
	if h.Applied == nil {
		return nil
	}
	saved, err := objectstorage.LoadSaved(c.Context(), h.db, h.Environment)
	if err != nil {
		return httpx.Internal(err)
	}
	if err := h.Applied.ApplyAndKeep(&saved); err != nil {
		return httpx.Internal(err)
	}
	hooks.StorageChanged()
	return nil
}

// saveS3 saves the bucket after writing, reading and deleting a test object in it (502 storage_unreachable).
// Moving to another bucket or prefix needs the attachment files back on this server first.
func (h *routes) saveS3(c *httpx.Ctx) error {
	var body workspacestorage.S3Body
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.S3 != nil {
		return setByEnvironment("ORBIT_S3_*")
	}
	s3, err := workspacestorage.ValidatedS3(&body)
	if err != nil {
		return err
	}
	key := h.key()
	if key == nil {
		return appKeyMissing()
	}
	ctx := c.Context()
	saved, err := objectstorage.LoadSaved(ctx, h.db, h.Environment)
	if err != nil {
		return httpx.Internal(err)
	}
	installation := saved.Installation
	secret := ""
	if body.SecretAccessKey != nil {
		secret = *body.SecretAccessKey
	}
	if secret == "" {
		decrypted, err := "", errors.New("no saved secret")
		if installation.S3 != nil {
			decrypted, err = secretbox.DecryptSecret(key, installation.S3.SecretAccessKey)
		}
		if err != nil {
			return invalidStorage("secret_access_key", "enter the secret key.")
		}
		secret = decrypted
	}
	if s3.SecretAccessKey, err = secretbox.EncryptSecret(key, secret); err != nil {
		return httpx.Internal(errors.New("could not encrypt the secret"))
	}
	for _, workspace := range saved.Workspaces {
		if objectstorage.Overlap(&workspace.S3, &s3) {
			return invalidStorage("prefix", fmt.Sprintf("workspace %s keeps its files in this bucket under this "+
				"prefix, or a prefix inside or around it; use another bucket or prefix.", workspace.WorkspaceID))
		}
	}
	if old := installation.S3; old != nil &&
		(old.Endpoint != s3.Endpoint || old.Bucket != s3.Bucket || old.Prefix != s3.Prefix) {
		inUse := installation.AttachmentsInS3
		if !inUse {
			bucket, err := objectstorage.SavedBucket(old, h.AppKey, objectstorage.OwnerInstallation)
			if err != nil {
				return httpx.Internal(err)
			}
			if inUse, err = bucket.Any(ctx, "blobs/"); err != nil {
				return storageUnreachable(err)
			}
		}
		if inUse {
			return storageInUse("Attachment files are in the saved bucket. Turn off S3 for attachments and wait " +
				"until no files are left to move before you change the endpoint, bucket or prefix.")
		}
	}
	bucket, err := objectstorage.Bucket(&s3, secret, objectstorage.OwnerInstallation)
	if err != nil {
		return invalidStorage("endpoint", err.Error())
	}
	if err := bucket.Probe(ctx); err != nil {
		return storageUnreachable(err)
	}
	if err := h.settings.SaveS3(ctx, s.User.ID, &s3, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	if err := h.reloadStorage(c); err != nil {
		return err
	}
	return h.settingsView(c)
}

// removeS3 removes the bucket. Refused (409 storage_in_use) while attachments use it or files in it still wait to
// move back to this server.
func (h *routes) removeS3(c *httpx.Ctx) error {
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if h.Environment.S3 != nil {
		return setByEnvironment("ORBIT_S3_*")
	}
	ctx := c.Context()
	saved, err := objectstorage.LoadSaved(ctx, h.db, h.Environment)
	if err != nil {
		return httpx.Internal(err)
	}
	if s3 := saved.Installation.S3; s3 != nil {
		if saved.Installation.AttachmentsInS3 {
			return storageInUse("Attachments use the bucket. Turn off S3 for attachments first.")
		}
		bucket, err := objectstorage.SavedBucket(s3, h.AppKey, objectstorage.OwnerInstallation)
		if err != nil {
			return httpx.Internal(err)
		}
		filesLeft, err := bucket.Any(ctx, "blobs/")
		if err != nil {
			return storageUnreachable(err)
		}
		if filesLeft {
			return storageInUse("Attachment files are still moving back to this server. Try again when none are left.")
		}
	}
	if err := h.settings.ClearS3(ctx, s.User.ID, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	if err := h.reloadStorage(c); err != nil {
		return err
	}
	return h.settingsView(c)
}

// backupSchedule is BackupSchedule in a request: off, hourly or daily.
type backupSchedule config.BackupSchedule

func (b *backupSchedule) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"off"`, `"hourly"`, `"daily"`:
		*b = backupSchedule(strings.Trim(string(data), `"`))
		return nil
	}
	return fmt.Errorf("unknown variant %s", data)
}

type storageOptionsBody struct {
	AttachmentsInS3 bool           `json:"attachments_in_s3"`
	BackupsInS3     bool           `json:"backups_in_s3"`
	BackupSchedule  backupSchedule `json:"backup_schedule"`
	// Days (1–365) a deleted or replaced attachment file stays in S3. Omitted: unchanged.
	S3KeepDeletedDays *uint32 `json:"s3_keep_deleted_days"`
}

// saveStorageOptions saves where attachments and backups are stored, and how often Orbit backs up by itself.
func (h *routes) saveStorageOptions(c *httpx.Ctx) error {
	var body storageOptionsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	env := h.Environment
	changed := func(set *bool, wanted bool) bool { return set != nil && *set != wanted }
	schedule := config.BackupSchedule(body.BackupSchedule)
	switch {
	case changed(env.AttachmentsInS3, body.AttachmentsInS3):
		return setByEnvironment("ORBIT_S3_ATTACHMENTS")
	case changed(env.BackupsInS3, body.BackupsInS3):
		return setByEnvironment("ORBIT_S3_BACKUPS")
	case env.BackupSchedule != nil && *env.BackupSchedule != schedule:
		return setByEnvironment("ORBIT_AUTOMATIC_BACKUPS")
	case env.S3KeepDeletedDays != nil && body.S3KeepDeletedDays != nil && *env.S3KeepDeletedDays != *body.S3KeepDeletedDays:
		return setByEnvironment("ORBIT_S3_KEEP_DELETED_DAYS")
	}
	if days := body.S3KeepDeletedDays; days != nil && (*days < 1 || *days > 365) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_keep_deleted_days", "Invalid number of days",
			"Keep deleted files for 1 to 365 days.")
	}
	ctx := c.Context()
	if !body.AttachmentsInS3 && cluster.Of(h.db).Others() > 0 {
		saved, err := objectstorage.LoadSaved(ctx, h.db, h.Environment)
		if err != nil {
			return httpx.Internal(err)
		}
		if saved.Installation.AttachmentsInS3 {
			return httpx.NewError(http.StatusConflict, "storage_shared", "Other servers use this database",
				"Attachments stay in S3 while other servers use this database: each server has its own disk.")
		}
	}
	err = h.settings.SaveStorageOptions(ctx, s.User.ID, body.AttachmentsInS3, body.BackupsInS3, schedule,
		body.S3KeepDeletedDays, c.RequestID(), timestamp.Now())
	if errors.Is(err, ErrStorageNotConfigured) {
		return httpx.NewError(http.StatusConflict, "storage_not_configured", "Storage not configured",
			"Save a bucket first.")
	}
	if err != nil {
		return httpx.Internal(err)
	}
	if err := h.reloadStorage(c); err != nil {
		return err
	}
	return h.settingsView(c)
}

// startImageCompression starts making large stored images smaller in the background.
func (h *routes) startImageCompression(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	if h.Compressor == nil {
		return httpx.Internal(errors.New("image compressor not configured"))
	}
	h.Compressor.Start(h.Background)
	return h.settingsView(c)
}

// ---- sign-in providers ------------------------------------------------------------------------------------

const signInProviderInstance = "/api/v1/admin/settings/sign-in-providers/{provider}"

type signInProviderBody struct {
	ClientID string `json:"client_id"`
	// Absent or empty: keep the saved secret. Required the first time.
	ClientSecret *string `json:"client_secret"`
	// OpenID Connect only, and required there.
	Issuer *string `json:"issuer"`
	// OpenID Connect only: the name on the sign-in button, at most 50 characters.
	DisplayName *string `json:"display_name"`
}

func invalidSignInProvider(detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, "invalid_sign_in_provider", "Invalid sign-in provider", detail)
}

// provider is the path's provider (404 provider_not_found), when the environment does not set it (409).
func (h *routes) provider(c *httpx.Ctx) (instance.Provider, error) {
	provider, ok := instance.ParseProvider(c.Path("provider"))
	if !ok {
		return "", httpx.NewError(http.StatusNotFound, "provider_not_found", "Unknown provider",
			"Orbit can sign in with google, github or oidc.")
	}
	if instance.EnvironmentOf(h.db).SignInProvider(provider) != nil {
		variables := map[instance.Provider]string{instance.Google: "ORBIT_GOOGLE_CLIENT_ID",
			instance.GitHub: "ORBIT_GITHUB_CLIENT_ID", instance.OIDC: "ORBIT_OIDC_ISSUER"}[provider]
		return "", setByEnvironment(variables)
	}
	return provider, nil
}

// oidcIssuer is orbit_platform::oidc_issuer followed by url::Url::parse: the issuer as the url crate writes it.
func oidcIssuer(value string) (string, bool) {
	issuer, ok := config.OIDCIssuer(value)
	if !ok {
		return "", false
	}
	scheme, rest, _ := strings.Cut(issuer, "://")
	host, path, _ := strings.Cut(rest, "/")
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = host[:i+1] + strings.ToLower(host[i+1:])
	} else {
		host = strings.ToLower(host)
	}
	scheme = strings.ToLower(scheme)
	if (scheme == "https" && strings.HasSuffix(host, ":443")) || (scheme == "http" && strings.HasSuffix(host, ":80")) {
		host = host[:strings.LastIndexByte(host, ':')]
	}
	normalized := scheme + "://" + host + "/" + path
	return normalized, true
}

// saveSignInProvider saves the OAuth client of a sign-in provider; the secret is encrypted under the app key.
func (h *routes) saveSignInProvider(c *httpx.Ctx) error {
	var body signInProviderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	return withInstance(signInProviderInstance, h.saveSignInProviderChecked(c, &body))
}

func (h *routes) saveSignInProviderChecked(c *httpx.Ctx, body *signInProviderBody) error {
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	provider, err := h.provider(c)
	if err != nil {
		return err
	}
	clientID := strings.TrimSpace(body.ClientID)
	if clientID == "" || len(clientID) > 256 {
		return invalidSignInProvider("client_id: enter the client ID (at most 256 characters).")
	}
	var oidc *instance.OIDCSettings
	if provider == instance.OIDC {
		issuer, ok := "", false
		if body.Issuer != nil {
			issuer, ok = oidcIssuer(*body.Issuer)
		}
		if !ok {
			return invalidSignInProvider("issuer: enter the issuer URL (http or https, without query or fragment, " +
				"at most 255 characters).")
		}
		name := ""
		if body.DisplayName != nil {
			name = *body.DisplayName
		}
		displayName, ok := config.OIDCDisplayName(name)
		if !ok {
			return invalidSignInProvider("display_name: at most 50 characters.")
		}
		oidc = &instance.OIDCSettings{Issuer: issuer, DisplayName: displayName}
	} else if body.Issuer != nil || body.DisplayName != nil {
		return invalidSignInProvider("issuer and display_name are for OpenID Connect only.")
	}
	key := h.key()
	if key == nil {
		return appKeyMissing()
	}
	var sealed []byte
	if body.ClientSecret != nil {
		if secret := strings.TrimSpace(*body.ClientSecret); secret != "" {
			if len(secret) > 512 {
				return invalidSignInProvider("client_secret: at most 512 characters.")
			}
			if sealed, err = secretbox.EncryptSecret(key, secret); err != nil {
				return httpx.Internal(errors.New("could not encrypt the secret"))
			}
		}
	}
	err = h.settings.SaveSignInProvider(c.Context(), s.User.ID, provider, clientID, sealed, oidc, c.RequestID(),
		timestamp.Now())
	if errors.Is(err, ErrSecretRequired) {
		return invalidSignInProvider("client_secret: enter the client secret.")
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// removeSignInProvider stops offering a sign-in provider. Accounts keep their connections.
func (h *routes) removeSignInProvider(c *httpx.Ctx) error {
	return withInstance(signInProviderInstance, h.removeSignInProviderChecked(c))
}

func (h *routes) removeSignInProviderChecked(c *httpx.Ctx) error {
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	provider, err := h.provider(c)
	if err != nil {
		return err
	}
	if err := h.settings.RemoveSignInProvider(c.Context(), s.User.ID, provider, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// ---- limits -----------------------------------------------------------------------------------------------

type limitsBody struct {
	MaxOwnedWorkspaces         *uint32 `json:"max_owned_workspaces"`
	WorkspaceStorageQuotaBytes *uint64 `json:"workspace_storage_quota_bytes"`
	// 100–40000. Omitted: unchanged.
	ChatMessageMaxChars *uint32 `json:"chat_message_max_chars"`
	// 1–256. Omitted: unchanged.
	ImageProxyFetches *uint32 `json:"image_proxy_fetches"`
}

const (
	messageMaxCharsFloor   = 100
	messageMaxCharsCeiling = 40_000
)

// saveLimits saves the limits of a shared installation; null or 0 is unlimited.
func (h *routes) saveLimits(c *httpx.Ctx) error {
	var body limitsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	if set := instance.EnvironmentOf(h.db).ImageProxyFetches; set != nil && body.ImageProxyFetches != nil &&
		*set != *body.ImageProxyFetches {
		return setByEnvironment("ORBIT_IMAGE_PROXY_FETCHES")
	}
	if f := body.ImageProxyFetches; f != nil && (*f < 1 || *f > instance.ImageProxyMaxFetches) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_image_proxy_fetches",
			"Invalid number of image fetches", "Load 1 to 256 outside images at once.")
	}
	maxOwned, quota := body.MaxOwnedWorkspaces, body.WorkspaceStorageQuotaBytes
	if maxOwned != nil && *maxOwned == 0 {
		maxOwned = nil
	}
	if quota != nil && *quota == 0 {
		quota = nil
	}
	if (maxOwned != nil && *maxOwned > 1_000_000) || (quota != nil && *quota > 1<<63-1) ||
		(body.ChatMessageMaxChars != nil &&
			(*body.ChatMessageMaxChars < messageMaxCharsFloor || *body.ChatMessageMaxChars > messageMaxCharsCeiling)) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_limits", "Invalid limits",
			"Use at most 1000000 workspaces, a storage quota that fits in 63 bits and a chat message limit of "+
				"100–40000 characters.")
	}
	saved, err := h.instance.Limits(c.Context())
	if err != nil {
		return httpx.Internal(err)
	}
	limits := instance.Limits{MaxOwnedWorkspaces: maxOwned, WorkspaceStorageQuotaBytes: quota,
		ImageProxyFetches: saved.ImageProxyFetches, ChatMessageMaxChars: saved.ChatMessageMaxChars}
	if body.ImageProxyFetches != nil {
		limits.ImageProxyFetches = *body.ImageProxyFetches
	}
	if body.ChatMessageMaxChars != nil {
		limits.ChatMessageMaxChars = *body.ChatMessageMaxChars
	}
	if err := h.settings.SaveLimits(c.Context(), s.User.ID, limits, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return h.settingsView(c)
}

// ---- job limits -------------------------------------------------------------------------------------------

// maxJobLimit is the most jobs of one kind that a limit allows.
const maxJobLimit = 100

type jobLimitView struct {
	Kind                        string  `json:"kind"`
	Concurrency                 *uint32 `json:"concurrency"`
	WorkspaceConcurrency        *uint32 `json:"workspace_concurrency"`
	DefaultConcurrency          *uint32 `json:"default_concurrency"`
	DefaultWorkspaceConcurrency *uint32 `json:"default_workspace_concurrency"`
}

type jobLimitsView struct {
	Kinds []jobLimitView `json:"kinds"`
}

type jobLimitBody struct {
	Kind *string `json:"kind"`
	// 1 to 100, or null for no limit.
	Concurrency          *uint32 `json:"concurrency"`
	WorkspaceConcurrency *uint32 `json:"workspace_concurrency"`
}

type jobLimitsBody struct {
	// Kinds left out keep their limits.
	Kinds []jobLimitBody `json:"kinds"`
}

func (h *routes) jobLimitsView(c *httpx.Ctx) error {
	kinds, err := h.settings.JobLimits(c.Context())
	if err != nil {
		return httpx.Internal(err)
	}
	view := jobLimitsView{Kinds: []jobLimitView{}}
	for _, kind := range kinds {
		view.Kinds = append(view.Kinds, jobLimitView{Kind: kind.Kind, Concurrency: kind.Limits.Concurrency,
			WorkspaceConcurrency: kind.Limits.WorkspaceConcurrency, DefaultConcurrency: kind.Defaults.Concurrency,
			DefaultWorkspaceConcurrency: kind.Defaults.WorkspaceConcurrency})
	}
	return c.OK(view)
}

// getJobLimits is the background job limits of the kinds that customers start.
func (h *routes) getJobLimits(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	return h.jobLimitsView(c)
}

// saveJobLimits saves job limits. Every server uses them from its next job claim.
func (h *routes) saveJobLimits(c *httpx.Ctx) error {
	var body jobLimitsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	for _, item := range body.Kinds {
		if item.Kind == nil { // a missing field of the nested object
			return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
				"The request body is not valid for this endpoint.")
		}
	}
	s, err := h.requireRoot(c)
	if err != nil {
		return err
	}
	invalid := func(detail string) *httpx.Error {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_job_limits", "Invalid job limits", detail)
	}
	var changes []jobKindChange
	for _, item := range body.Kinds {
		var change *jobKindChange
		for _, kind := range adjustableJobKinds() {
			if kind.Name() == *item.Kind {
				change = &jobKindChange{kind: kind}
			}
		}
		if change == nil {
			return invalid(*item.Kind + ": this job kind has no adjustable limits.")
		}
		for _, value := range []*uint32{item.Concurrency, item.WorkspaceConcurrency} {
			if value != nil && (*value < 1 || *value > maxJobLimit) {
				return invalid(fmt.Sprintf("%s: enter a limit from 1 to %d, or no limit.", *item.Kind, maxJobLimit))
			}
		}
		change.limits.Concurrency, change.limits.WorkspaceConcurrency = item.Concurrency, item.WorkspaceConcurrency
		changes = append(changes, *change)
	}
	if err := h.settings.SaveJobLimits(c.Context(), s.User.ID, changes, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return h.jobLimitsView(c)
}
