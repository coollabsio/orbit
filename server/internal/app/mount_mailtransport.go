package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/imageproxy"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/mailcert"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailinbound"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailsend"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
)

// mailTransport is the mail transport of the server (D7b): the mail store, the host name,
// the listener and its status, DNS, certificates, provider intake and the image proxy. D7a's mount (the mail
// routes) takes its parts from MailTransport, so both mounts share one store and one of each service.
type mailTransport struct {
	Mail         *mailstore.Store
	Hostname     *maildns.MailHostname
	DNS          maildns.DnsLookup
	Status       *mailinbound.MailListenerStatus
	Certificates *mailcert.MailCertificates
	// ProviderIntake is nil when no DNS resolver could be set up: mail from providers is then off.
	ProviderIntake *mailinbound.ProviderIntake
	// ImageProxy is shared by mail and content images, so its limit on fetches at once is global.
	ImageProxy *imageproxy.ImageProxy

	listener *mailinbound.MailListener
	send     *mailsend.SendJobState
	dns      *maildns.DnsChecker
}

// transports holds, for each *Mount, the once-function that builds its mail transport.
var transports sync.Map

// MailTransport is the server's mail transport, made on the first call for m.
func MailTransport(m *Mount) (*mailTransport, error) {
	build, _ := transports.LoadOrStore(m, sync.OnceValues(func() (*mailTransport, error) {
		return buildMailTransport(m)
	}))
	return build.(func() (*mailTransport, error))()
}

func buildMailTransport(m *Mount) (*mailTransport, error) {
	ctx := context.Background()
	cfg := m.Config
	if cfg.AppKey == nil {
		return nil, errors.New("invalid configuration: ORBIT_APP_KEY is required")
	}
	linkOrigin := cfg.HTTP.PublicOrigin
	if cfg.Mail.ContentOrigin != nil && *cfg.Mail.ContentOrigin != "" {
		linkOrigin = *cfg.Mail.ContentOrigin
	}
	store := mailstore.NewStore(m.DB, m.Uploads, [32]byte(*cfg.AppKey)).WithCloud(cfg.Billing != nil).
		WithLinkOrigin(linkOrigin)
	t := &mailTransport{Mail: store, ImageProxy: imageproxy.New()}
	t.Hostname = maildns.NewMailHostname(cfg.Mail.Hostname, cfg.HTTP.PublicOrigin)
	if err := t.Hostname.Refresh(ctx, store); err != nil {
		slog.Warn("mail host name not loaded; retrying in the background", "error", err.Error())
	}
	if cfg.Mail.Enabled {
		intake := mailintake.New(store, cfg.Mail.MaxMessageBytes+mailinbound.TraceHeadroom)
		listener, err := mailinbound.NewMailListener(cfg.Mail, t.Hostname, intake, store,
			cfg.Environment != config.EnvironmentDevelopment)
		if err != nil {
			return nil, fmt.Errorf("invalid configuration: mail listener: %w", err)
		}
		t.listener = listener
		t.Status = listener.Status()
	} else {
		t.Status = mailinbound.NewMailListenerStatus(nil)
	}
	hickory := maildns.NewHickoryDns(cfg.Mail.DNSResolver)
	t.DNS = hickory
	certificates, err := mailcert.New(store, &cfg.Mail, t.Hostname, t.DNS, t.listenerTLS(), m.Backups.AppVersion())
	if err != nil {
		return nil, fmt.Errorf("invalid configuration: mail certificate: %w", err)
	}
	t.Certificates = certificates
	if err := certificates.ReloadIfChanged(ctx); err != nil {
		slog.Warn("stored mail TLS certificate not loaded; retrying in the background", "error", err.Error())
	}
	// Mail from providers' webhooks works without the listener: no port 25 on this server.
	var auth *mail.Authenticator
	if cfg.Mail.DNSResolver.IsValid() {
		auth, err = mail.AuthenticatorWithResolver(cfg.Mail.DNSResolver)
	} else {
		auth, err = mail.SystemAuthenticator()
	}
	if err != nil {
		slog.Warn("mail from providers is off: no DNS resolver", "error", err.Error())
	} else {
		t.ProviderIntake = mailinbound.NewProviderIntake(store, cfg.Mail.MaxMessageBytes, auth, t.Hostname)
	}
	t.dns = maildns.NewDnsChecker(store, t.DNS, t.Hostname, cfg.Mail.Mode)
	// One context for each allowPrivate (each has its own HTTP client): workspace routes and direct sending reach
	// public addresses only; an instance relay may be private.
	resolver := mailsend.DnsMx{DNS: hickory}
	t.send = &mailsend.SendJobState{
		Mail:             store,
		Delivery:         mailsend.NewDeliveryContext(t.Hostname, resolver, false),
		InstanceDelivery: mailsend.NewDeliveryContext(t.Hostname, resolver, true),
		Intake:           mailintake.New(store, cfg.Mail.MaxMessageBytes+mailinbound.TraceHeadroom),
		SendTimeout:      time.Duration(mailstore.SendTimeoutMs) * time.Millisecond,
	}
	return t, nil
}

func (t *mailTransport) listenerTLS() *smtp.TlsAcceptorHandle {
	if t.listener == nil {
		return nil
	}
	return t.listener.TlsHandle()
}

func init() {
	register(func(m *Mount) error {
		t, err := MailTransport(m)
		if err != nil {
			return err
		}
		if err := m.Job(mailstore.DnsCheckKind(), t.dns.Handler()); err != nil {
			return err
		}
		if err := m.Job(mailstore.MailSendKind(), func(ctx context.Context, job jobs.JobContext) error {
			outboundID, err := mailsend.SendJobOutbound(job.Job.Payload)
			if err != nil {
				return err
			}
			now, err := t.Mail.DatabaseNow(ctx)
			if err != nil {
				return jobs.Retryable(err.Error())
			}
			return mailsend.RunSendJob(ctx, t.send, outboundID, now)
		}); err != nil {
			return err
		}
		if err := m.Job(maintenanceKind(mailcert.RenewJob), t.Certificates.RenewHandler()); err != nil {
			return err
		}
		m.Service("mail certificate reload", t.Certificates.RunReloader)
		if t.listener != nil {
			// Bound before the server serves, so a taken port stops it.
			var bound net.Listener
			m.Startup(mailListenerBindStep, func(context.Context) error {
				listener, err := mailinbound.Bind(m.Config.Mail)
				if err != nil {
					return fmt.Errorf("failed to bind %s: %w",
						netip.AddrPortFrom(m.Config.Mail.SMTPBind, m.Config.Mail.SMTPPort), unwrapPath(err))
				}
				bound = listener
				return nil
			})
			m.Service("mail listener", func(ctx context.Context) error {
				return t.listener.Run(ctx, bound, backgroundDrain)
			})
		}
		return nil
	})
}
