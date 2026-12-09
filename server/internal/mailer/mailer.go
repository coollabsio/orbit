// Package mailer sends the outgoing email of the core account flows (invitations,
// registration links, password recovery, admin alerts). It goes through the SMTP server that the root user saves
// in Admin (or ORBIT_SMTP_*); without one, Orbit sends nothing. Messages are plain text, built as Orbit 0.5.1
// built them (lettre 0.11).
//
// Send API for other domains:
//
//	m := mailer.New(database, cfg.AppKey, cfg.HTTP.PublicOrigin, cfg.Instance.SMTP)
//	err := m.Send(ctx, mailer.Recovery(to, m.Link("/recovery?token="+token)))   // waits for the mail server
//	m.SendLater(mailer.Registration(to, url))                                     // background, logs a failure
//	ok, err := m.Enabled(ctx)                                                     // a mail server is saved
//	m, outbox := mailer.Recording(database, origin)                               // tests: keeps the messages
//
// Templates: Invitation, ImportFinished, ChatReport, AdminAlert, Registration, Recovery, AdminRecovery,
// EmailSetByAdmin, TwoFactorReset, EmailChange, EmailChanged, Test. ValidAddress is mail::valid_address.
package mailer

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/smtpclient"
)

// OutgoingEmail is one message.
type OutgoingEmail struct {
	To      string
	Subject string
	Body    string
}

// Errors of Send. Their texts are stored and matched by clients, so they stay as they are.
var (
	ErrNotConfigured = errors.New("no mail server is configured")
	ErrKey           = errors.New("the saved SMTP password cannot be decrypted with this server's app key")
	ErrUnavailable   = errors.New("the mail settings could not be read")
)

// AddressError is MailError::Address.
type AddressError struct{ Address string }

func (e *AddressError) Error() string { return "invalid email address: " + e.Address }

// SMTPError is MailError::Smtp.
type SMTPError struct{ Text string }

func (e *SMTPError) Error() string { return "the mail server refused the message: " + e.Text }

// Outbox holds the messages of a recording mailer.
type Outbox struct {
	mu       sync.Mutex
	messages []OutgoingEmail
}

// Messages returns a copy of the kept messages.
func (o *Outbox) Messages() []OutgoingEmail {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]OutgoingEmail(nil), o.messages...)
}

// Mailer sends the account mail.
type Mailer struct {
	database     *db.Database
	appKey       *config.AppKey
	publicOrigin string
	environment  *config.SMTPConfig
	outbox       *Outbox
}

// New returns a mailer. environment is ORBIT_SMTP_* (it replaces the saved server); nil uses the saved one.
func New(database *db.Database, appKey *config.AppKey, publicOrigin string, environment *config.SMTPConfig) *Mailer {
	return &Mailer{
		database:     database,
		appKey:       appKey,
		publicOrigin: strings.TrimRight(publicOrigin, "/"),
		environment:  environment,
	}
}

// Recording returns a mailer for tests: it keeps messages in the outbox instead of sending them, and counts as
// configured.
func Recording(database *db.Database, publicOrigin string) (*Mailer, *Outbox) {
	key := config.AppKey{}
	for i := range key {
		key[i] = 7
	}
	m := New(database, &key, publicOrigin, nil)
	m.outbox = &Outbox{}
	return m, m.outbox
}

// AppKey is the key secrets are encrypted with, also for saving the SMTP password.
func (m *Mailer) AppKey() *config.AppKey { return m.appKey }

// Link is an absolute link into the web app, for example /recovery?token=….
func (m *Mailer) Link(path string) string { return m.publicOrigin + path }

// Enabled reports whether a mail server is saved, so the email flows can be offered.
func (m *Mailer) Enabled(ctx context.Context) (bool, error) {
	if m.outbox != nil {
		return true, nil
	}
	settings, err := m.settings(ctx)
	if err != nil {
		return false, err
	}
	return settings != nil, nil
}

// Send sends email and waits for the mail server.
func (m *Mailer) Send(ctx context.Context, email OutgoingEmail) error {
	if m.outbox != nil {
		m.outbox.mu.Lock()
		m.outbox.messages = append(m.outbox.messages, email)
		m.outbox.mu.Unlock()
		return nil
	}
	settings, err := m.settings(ctx)
	if err != nil {
		return ErrUnavailable
	}
	if settings == nil {
		return ErrNotConfigured
	}
	if !ValidAddress(settings.fromAddress) {
		return &AddressError{Address: settings.fromAddress}
	}
	if !ValidAddress(email.To) {
		return &AddressError{Address: email.To}
	}
	password := ""
	if settings.plain != nil {
		password = *settings.plain
	} else if settings.username != nil && settings.password != nil {
		if m.appKey == nil {
			return ErrKey
		}
		key := [32]byte(*m.appKey)
		if password, err = secretbox.DecryptSecret(&key, settings.password); err != nil {
			return ErrKey
		}
	}
	fromName := "Orbit"
	if settings.fromName != nil {
		fromName = *settings.fromName
	}
	message := buildMessage(fromName, settings.fromAddress, email.To, email.Subject, email.Body, time.Now())
	if err := deliver(ctx, settings, password, email.To, message); err != nil {
		return &SMTPError{Text: err.Error()}
	}
	return nil
}

// SendLater sends in the background and logs a failure. For flows whose answer must not depend on the email
// (recovery, registration), so the response neither waits for the mail server nor tells whether an account
// exists.
func (m *Mailer) SendLater(email OutgoingEmail) {
	go func() {
		if err := m.Send(context.Background(), email); err != nil {
			slog.Warn("email could not be sent", "error", err.Error())
		}
	}()
}

// ValidAddress reports whether value is one email address (no display name).
func ValidAddress(value string) bool {
	if len(value) > 320 || value == "" {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Name == "" && address.Address == value && !strings.ContainsAny(value, "<> ")
}

type smtpSettings struct {
	host     string
	port     uint16
	security string
	username *string
	password []byte
	// plain is the environment's password (it is sealed under the app key and opened again).
	plain       *string
	fromAddress string
	fromName    *string
}

// settings is InstanceSettingsRepository::get().smtp: the environment's server, else the saved one.
func (m *Mailer) settings(ctx context.Context) (*smtpSettings, error) {
	if env := m.environment; env != nil {
		s := &smtpSettings{host: env.Host, port: env.Port, security: string(env.Security), fromAddress: env.FromAddress}
		if env.Username != "" {
			s.username = &env.Username
		}
		if env.Password != nil {
			plain := env.Password.Expose()
			s.plain = &plain
		}
		if env.FromName != "" {
			s.fromName = &env.FromName
		}
		return s, nil
	}
	var host, security, from sql.NullString
	var port sql.NullInt64
	s := &smtpSettings{}
	err := m.database.Pool().QueryRowContext(ctx,
		"SELECT smtp_host, smtp_port, smtp_security, smtp_username, smtp_password, smtp_from_address, smtp_from_name "+
			"FROM instance_settings WHERE id = 1").
		Scan(&host, &port, &security, &s.username, &s.password, &from, &s.fromName)
	if err != nil {
		return nil, err
	}
	if !host.Valid || !port.Valid || !security.Valid || !from.Valid {
		return nil, nil
	}
	switch security.String {
	case "tls", "starttls", "none":
	default:
		return nil, nil
	}
	s.host, s.security, s.fromAddress = host.String, security.String, from.String
	s.port = 25
	if port.Int64 >= 0 && port.Int64 <= 65535 {
		s.port = uint16(port.Int64)
	}
	return s, nil
}

const sendTimeout = 20 * time.Second

// deliver is lettre's AsyncSmtpTransport (relay, starttls_relay or builder_dangerous) with a 20 s timeout.
func deliver(ctx context.Context, s *smtpSettings, password, to string, message []byte) error {
	address := net.JoinHostPort(s.host, strconv.Itoa(int(s.port)))
	tlsConfig := &tls.Config{ServerName: s.host}
	var wrapper *tls.Config
	if s.security == "tls" {
		wrapper = tlsConfig
	}
	hello := smtpclient.Hostname()
	client, err := smtpclient.Connect(ctx, address, sendTimeout, hello, wrapper)
	if err != nil {
		return err
	}
	defer client.Close()
	if s.security == "starttls" {
		if !client.CanStartTLS() {
			return &smtpclient.Error{Kind: smtpclient.KindClient, Message: "STARTTLS is not supported by this server"}
		}
		if err := client.StartTLS(ctx, tlsConfig, hello); err != nil {
			return err
		}
	}
	if s.username != nil {
		if err := client.Auth([]smtpclient.Mechanism{smtpclient.Plain, smtpclient.Login}, *s.username, password); err != nil {
			return err
		}
	}
	var parameters []string
	if !isASCII(s.fromAddress) || !isASCII(to) {
		if !client.Supports("SMTPUTF8") {
			return &smtpclient.Error{Kind: smtpclient.KindClient,
				Message: "Envelope contains non-ascii chars but server does not support SMTPUTF8"}
		}
		parameters = append(parameters, "SMTPUTF8")
	}
	if !isASCII(string(message)) {
		if !client.Supports("8BITMIME") {
			return &smtpclient.Error{Kind: smtpclient.KindClient,
				Message: "Message contains non-ascii chars but server does not support 8BITMIME"}
		}
		parameters = append(parameters, "BODY=8BITMIME")
	}
	if err := client.Mail(s.fromAddress, parameters...); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	if err := client.Data(message, sendTimeout); err != nil {
		return err
	}
	client.Quit(sendTimeout)
	return nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
