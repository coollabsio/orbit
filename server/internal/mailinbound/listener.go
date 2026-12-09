// Package mailinbound is the SMTP listener on port 2525 (relay and PROXY v2 rules,
// connection limits, STARTTLS, one session per connection with this server's recipient lookup and intake)
// and the provider intake (the inbound webhooks of Resend, PostShiba and SES).
//
// Each server of a cluster runs its own listener; intake commits to the shared database, so any server can take
// any message. The listener caches nothing between sessions.
package mailinbound

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// authTimeout is how long the SPF, DKIM and DMARC checks of one message may take; then 451 4.4.3.
	authTimeout = 60 * time.Second
	// proxyTimeout is how long a proxy has to send its PROXY v2 header.
	proxyTimeout = 5 * time.Second
	// certPoll is how often the certificate files are checked for a change.
	certPoll = 60 * time.Second
	// TraceHeadroom is room for the Received and Authentication-Results headers Orbit adds to a message that is
	// at the size limit.
	TraceHeadroom uint64 = 16 * 1024
	// healthTest marks a health test recipient in the session's opaque recipient ids.
	healthTest = "health-test:"
	// bounce marks a bounce recipient (a sent recipient's bounce address) in the same ids.
	bounce = "bounce:"
)

var (
	// notARelay is 554 at connect for a peer that is not a relay (relay mode).
	notARelay          = smtp.Reply{Code: 554, Enhanced: "5.7.1", Text: "This server only accepts mail from its relay"}
	tooManyConnections = smtp.Reply{Code: 421, Enhanced: "4.7.0", Text: "Too many connections, try again later"}
)

// MailListenerStatus is what the health card shows about this server's listener.
type MailListenerStatus struct {
	running       atomic.Bool
	bridgePeers   atomic.Uint64
	loopbackPeers atomic.Uint64
	mu            sync.Mutex
	lastPeerIP    *netip.Addr
	localAddr     *netip.AddrPort
	tls           *smtp.TlsAcceptorHandle
}

// NewMailListenerStatus returns the status of a listener whose certificate is in tls (nil: none).
func NewMailListenerStatus(tls *smtp.TlsAcceptorHandle) *MailListenerStatus {
	return &MailListenerStatus{tls: tls}
}

// Running reports whether the listener accepts connections now.
func (s *MailListenerStatus) Running() bool { return s.running.Load() }

// Cert is the loaded certificate (the last good one after a failed reload).
func (s *MailListenerStatus) Cert() (smtp.CertInfo, bool) {
	if s.tls == nil {
		return smtp.CertInfo{}, false
	}
	return s.tls.Info()
}

// BridgePeers is the connections that came from a Docker bridge gateway (the client address was lost).
func (s *MailListenerStatus) BridgePeers() uint64 { return s.bridgePeers.Load() }

// LoopbackPeers is the connections from a loopback address that came without a PROXY v2 header (production
// only): a proxy on this host hides the client address.
func (s *MailListenerStatus) LoopbackPeers() uint64 { return s.loopbackPeers.Load() }

// LastPeerIP is the client address of the last connection (after PROXY v2).
func (s *MailListenerStatus) LastPeerIP() *netip.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPeerIP
}

// LocalAddr is the bound address while running.
func (s *MailListenerStatus) LocalAddr() *netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localAddr
}

func (s *MailListenerStatus) setRunning(address *netip.AddrPort) {
	s.mu.Lock()
	s.localAddr = address
	s.mu.Unlock()
	s.running.Store(address != nil)
}

type hiddenPeer int

const (
	notHidden hiddenPeer = iota
	// hiddenBridge is a Docker bridge gateway (docker-proxy).
	hiddenBridge
	// hiddenLoopback is a loopback address without PROXY v2: a proxy on this host.
	hiddenLoopback
)

// recordPeer records a client; it returns whether it is the first hidden peer of its kind (worth a warning).
func (s *MailListenerStatus) recordPeer(ip netip.Addr, hidden hiddenPeer) bool {
	s.mu.Lock()
	s.lastPeerIP = &ip
	s.mu.Unlock()
	switch hidden {
	case hiddenBridge:
		return s.bridgePeers.Add(1) == 1
	case hiddenLoopback:
		return s.loopbackPeers.Add(1) == 1
	}
	return false
}

// MailListener is the listener of one server, built when ORBIT_MAIL_ENABLED=true.
type MailListener struct {
	config   config.MailConfig
	hostname *maildns.MailHostname
	intake   *mailintake.MailIntake
	repo     *mailstore.Store
	// auth is set in direct mode only: relay mode trusts the relay's results.
	auth *mail.Authenticator
	// tls is empty until a certificate is loaded: then the listener offers no STARTTLS.
	tls *smtp.TlsAcceptorHandle
	// tlsFiles: the certificate comes from ORBIT_MAIL_TLS_CERT / ORBIT_MAIL_TLS_KEY, which a watcher polls.
	tlsFiles bool
	limiter  smtp.ConnLimiter
	limits   smtp.SessionLimits
	// gateways are Docker gateways besides 172.17.0.1 (this host's default routes).
	gateways []netip.Addr
	// warnLoopback counts loopback peers without PROXY v2 as hidden. Off in development.
	warnLoopback bool
	status       *MailListenerStatus
}

// NewMailListener loads the certificate files (when configured) and, in direct mode, the system or configured
// DNS resolver. cfg must be valid and enabled. warnLoopback: off in development.
func NewMailListener(cfg config.MailConfig, hostname *maildns.MailHostname, intake *mailintake.MailIntake,
	repo *mailstore.Store, warnLoopback bool) (*MailListener, error) {
	tls, tlsFiles := smtp.EmptyTls(), false
	if cfg.TLSCert != nil && cfg.TLSKey != nil {
		loaded, err := smtp.LoadTls(*cfg.TLSCert, *cfg.TLSKey)
		if err != nil {
			return nil, err
		}
		tls, tlsFiles = loaded, true
	}
	if cfg.Mode == config.MailModeDirect {
		if info, ok := tls.Info(); ok {
			if name := hostname.Get(); name != "" && !info.Covers(name) {
				slog.Warn("the mail TLS certificate does not cover the mail host name", "hostname", name,
					"names", info.Names)
			}
		}
	}
	var auth *mail.Authenticator
	if cfg.Mode == config.MailModeDirect {
		var err error
		if cfg.DNSResolver.IsValid() {
			auth, err = mail.AuthenticatorWithResolver(cfg.DNSResolver)
		} else {
			auth, err = mail.SystemAuthenticator()
		}
		if err != nil {
			return nil, err
		}
	}
	limits := smtp.DefaultSessionLimits()
	limits.MaxMessageBytes = cfg.MaxMessageBytes
	return &MailListener{
		config: cfg, hostname: hostname, intake: intake, repo: repo, auth: auth, tls: tls, tlsFiles: tlsFiles,
		limiter: smtp.DefaultConnLimiter(), limits: limits, gateways: defaultGateways(), warnLoopback: warnLoopback,
		status: NewMailListenerStatus(tls),
	}, nil
}

// Status is the listener's status for the health card.
func (l *MailListener) Status() *MailListenerStatus { return l.status }

// TlsHandle is the handle to load the certificate from Admin → Mail into; nil when the certificate files win.
func (l *MailListener) TlsHandle() *smtp.TlsAcceptorHandle {
	if l.tlsFiles {
		return nil
	}
	return l.tls
}

// SetAuthenticator replaces the direct mode checker (tests use fixed DNS answers).
func (l *MailListener) SetAuthenticator(authenticator *mail.Authenticator) {
	if l.config.Mode == config.MailModeDirect {
		l.auth = authenticator
	}
}

// Bind binds ORBIT_MAIL_SMTP_BIND:ORBIT_MAIL_SMTP_PORT.
func Bind(cfg config.MailConfig) (net.Listener, error) {
	return net.Listen(config.ListenNetwork(cfg.SMTPBind), netip.AddrPortFrom(cfg.SMTPBind, cfg.SMTPPort).String())
}

// Run serves until ctx ends: then it stops accepting, sends 421 4.3.2 to the open sessions and waits up to drain
// for them to end.
func (l *MailListener) Run(ctx context.Context, listener net.Listener, drain time.Duration) error {
	address, err := netip.ParseAddrPort(listener.Addr().String())
	if err != nil {
		return err
	}
	var watcher <-chan struct{}
	if l.tlsFiles {
		watcher = l.tls.SpawnWatcher(ctx, certPoll)
	}
	l.status.setRunning(&address)
	// The log shows the mode as Direct or Relay.
	mode := "Relay"
	if l.config.Mode == config.MailModeDirect {
		mode = "Direct"
	}
	slog.Info("mail listener started", "address", address.String(), "mode", mode)
	var sessions sync.WaitGroup
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			// Usually out of file descriptors; give the open sessions time to end.
			slog.Warn("mail listener accept failed", "error", err.Error())
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			l.connection(ctx, conn)
		}()
	}
	l.status.setRunning(nil)
	done := make(chan struct{})
	go func() {
		sessions.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(drain):
		slog.Warn("mail sessions did not end within the drain time")
	}
	if watcher != nil {
		<-watcher
	}
	return nil
}

func canonical(ip netip.Addr) netip.Addr { return ip.Unmap().WithZone("") }

func containsIP(cidrs []netip.Prefix, ip netip.Addr) bool {
	for _, cidr := range cidrs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func (l *MailListener) connection(ctx context.Context, conn net.Conn) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	peer, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil {
		conn.Close()
		return
	}
	ip := canonical(peer.Addr())
	fromProxy := containsIP(l.config.ProxyCIDRs, ip)
	if fromProxy {
		client, err := smtp.ReadProxyV2(conn, proxyTimeout)
		if err != nil {
			slog.Debug("mail connection without a valid PROXY v2 header", "peer", peer.String(), "error", err.Error())
			conn.Close()
			return
		}
		if client.IsValid() {
			ip = canonical(client.Addr())
		}
	}
	hidden := notHidden
	if smtp.IsDockerBridge(ip, l.gateways) {
		hidden = hiddenBridge
	} else if l.warnLoopback && !fromProxy && ip.IsLoopback() {
		hidden = hiddenLoopback
	}
	if l.status.recordPeer(ip, hidden) {
		if hidden == hiddenBridge {
			slog.Warn("mail client connected from a Docker bridge gateway: client addresses are lost; "+
				"turn on IPv6 on the Docker network or use network_mode: host", "ip", ip.String())
		} else {
			slog.Warn("mail client connected from a loopback address without PROXY v2: a proxy on this "+
				"host hides client addresses; send PROXY v2 and set ORBIT_MAIL_PROXY_CIDRS", "ip", ip.String())
		}
	}
	if l.config.Mode == config.MailModeRelay && !containsIP(l.config.RelayCIDRs, ip) {
		refuse(conn, notARelay)
		return
	}
	permit := l.limiter.TryAcquire(ip)
	if permit == nil {
		refuse(conn, tooManyConnections)
		return
	}
	defer permit.Release()
	sc := smtp.SessionContext{PeerIP: ip}
	hostname := l.hostname.Greeting()
	var tls smtp.StartTls
	if l.tls.IsLoaded() {
		tls = l.tls
	}
	if err := smtp.RunSession(ctx, conn, sc, l, &l.limits, hostname, tls); err != nil {
		slog.Debug("mail session ended with an error", "ip", ip.String(), "error", err.Error())
	}
}

// postmaster: RFC 5321 §4.5.1, bare postmaster must be accepted. It means the postmaster of the mail host:
// postmaster@<mail host name>, else postmaster@<its parent domain>.
func (l *MailListener) postmaster(ctx context.Context, now timestamp.Millis) (mailstore.RecipientLookup, error) {
	hostname := l.hostname.Greeting()
	lookup, err := l.repo.LookupRecipient(ctx, "postmaster@"+hostname, now)
	if err != nil {
		return lookup, err
	}
	if lookup.Kind == mailstore.RecipientNotLocal {
		if _, parent, ok := strings.Cut(hostname, "."); ok && strings.Contains(parent, ".") {
			return l.repo.LookupRecipient(ctx, "postmaster@"+parent, now)
		}
	}
	return lookup, nil
}

// authenticate is SPF, DKIM and DMARC: the relay's pinned header in relay mode, Orbit's checks in direct mode.
// nil is a DNS temporary error.
func (l *MailListener) authenticate(ctx context.Context, sc *smtp.SessionContext, envelope *smtp.Envelope,
	raw []byte) *mail.AuthOutcome {
	if l.auth == nil {
		relayID := ""
		if l.config.RelayAuthservID != nil {
			relayID = *l.config.RelayAuthservID
		}
		if outcome := mail.TrustedRelayResults(raw, relayID); outcome != nil {
			return outcome
		}
		slog.Warn("relayed message without the relay's Authentication-Results header", "relay_id", relayID)
		outcome := unchecked()
		return &outcome
	}
	helo, mailFrom := "", ""
	if sc.Helo != nil {
		helo = *sc.Helo
	}
	if envelope.MailFrom != nil {
		mailFrom = *envelope.MailFrom
	}
	checkCtx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	outcome := l.auth.Check(checkCtx, raw, sc.PeerIP, helo, mailFrom)
	if checkCtx.Err() != nil || outcome.TempError {
		return nil
	}
	return &outcome
}

// Rcpt is SessionHandler::rcpt.
func (l *MailListener) Rcpt(ctx context.Context, _ *smtp.SessionContext, rcpt string) smtp.RcptDecision {
	now := timestamp.Now()
	var lookup mailstore.RecipientLookup
	var err error
	if strings.EqualFold(rcpt, "postmaster") && isASCII(rcpt) {
		lookup, err = l.postmaster(ctx, now)
	} else {
		lookup, err = l.repo.LookupRecipient(ctx, rcpt, now)
	}
	accept := func(addressID, workspaceID string) smtp.RcptDecision {
		return smtp.AcceptRcpt(smtp.AcceptedRecipient{AddressID: addressID, WorkspaceID: workspaceID, Rcpt: rcpt})
	}
	if err != nil {
		slog.Warn("mail recipient lookup failed", "error", err.Error())
		return smtp.RejectRcpt(smtp.ReplyStorageTemporary)
	}
	switch lookup.Kind {
	case mailstore.RecipientAccept:
		return accept(lookup.AddressID.String(), lookup.WorkspaceID.String())
	case mailstore.RecipientHealthTest:
		return accept(healthTest+lookup.TestID.String(), "")
	case mailstore.RecipientBounce:
		return accept(bounce+lookup.RecipientID.String(), "")
	case mailstore.RecipientUnknownUser, mailstore.RecipientBadBounce:
		// A forged or expired bounce address is refused like an unknown user.
		return smtp.RejectRcpt(smtp.ReplyUserUnknown)
	case mailstore.RecipientNotLocal:
		return smtp.RejectRcpt(smtp.ReplyRelayDenied)
	case mailstore.RecipientDomainUnavailable:
		return smtp.RejectRcpt(smtp.ReplyDomainUnavailable)
	case mailstore.RecipientMailboxSuspended:
		return smtp.RejectRcpt(smtp.ReplyMailboxSuspended)
	default:
		return smtp.RejectRcpt(smtp.ReplyBadRecipient)
	}
}

// Data is SessionHandler::data.
func (l *MailListener) Data(ctx context.Context, sc *smtp.SessionContext, envelope *smtp.Envelope,
	raw []byte) smtp.DataDecision {
	hostname := l.hostname.Greeting()
	raw = mail.StripAuthResults(raw, hostname)
	if mail.FromFieldCount(raw) != 1 {
		return smtp.RejectData(smtp.ReplyBadFromHeader)
	}
	auth := l.authenticate(ctx, sc, envelope, raw)
	if auth == nil {
		return smtp.RejectData(smtp.ReplyDnsTemporary)
	}
	recipients := make([]mailintake.Recipient, 0, len(envelope.Recipients))
	for _, accepted := range envelope.Recipients {
		r, ok := recipient(accepted)
		if !ok {
			slog.Error("mail session returned a recipient the listener did not accept")
			return smtp.RejectData(smtp.ReplyStorageTemporary)
		}
		recipients = append(recipients, r)
	}
	message := []byte(traceHeaders(hostname, sc, auth, time.Now()))
	traceLen := len(message)
	message = append(message, raw...)
	helo := ""
	if sc.Helo != nil {
		helo = *sc.Helo
	}
	_, err := l.intake.Accept(ctx, mailintake.InboundMessage{
		Source: mailintake.Source{Kind: mailintake.SourceSmtp}, Raw: message, TraceLen: traceLen,
		MailFrom: envelope.MailFrom, Recipients: recipients, PeerIP: sc.PeerIP, Helo: helo, TLS: sc.Tls, Auth: *auth,
	})
	var temporary *mailintake.TemporaryError
	switch {
	case err == nil:
		return smtp.DataAccepted
	case errors.Is(err, mailintake.ErrQuotaExceeded):
		return smtp.RejectData(smtp.ReplyQuotaExceeded)
	case errors.Is(err, mailintake.ErrTooLarge):
		return smtp.RejectData(smtp.ReplyMessageTooBig)
	case errors.As(err, &temporary):
		slog.Warn("received mail could not be stored", "error", temporary.Text)
	}
	return smtp.RejectData(smtp.ReplyStorageTemporary)
}

// recipient maps a session recipient back to the ids Rcpt gave it.
func recipient(accepted smtp.AcceptedRecipient) (mailintake.Recipient, bool) {
	r := mailintake.Recipient{Rcpt: accepted.Rcpt}
	if rest, ok := strings.CutPrefix(accepted.AddressID, healthTest); ok {
		testID, err := id.Parse(rest)
		r.Kind, r.TestID = mailintake.RecipientHealthTest, testID
		return r, err == nil
	}
	if rest, ok := strings.CutPrefix(accepted.AddressID, bounce); ok {
		recipientID, err := id.Parse(rest)
		r.Kind, r.RecipientID = mailintake.RecipientBounce, recipientID
		return r, err == nil
	}
	workspaceID, err1 := id.Parse(accepted.WorkspaceID)
	addressID, err2 := id.Parse(accepted.AddressID)
	r.Kind, r.WorkspaceID, r.AddressID = mailintake.RecipientMailbox, workspaceID, addressID
	return r, err1 == nil && err2 == nil
}

// unchecked is no results: a relayed message without the relay's header.
func unchecked() mail.AuthOutcome {
	return mail.AuthOutcome{Spf: mail.VerdictNone, Dkim: mail.VerdictNone, Dmarc: mail.DmarcVerdictNone}
}

// traceHeaders is the Received (RFC 5321 §4.4) and Authentication-Results (RFC 8601) fields Orbit puts on top of
// the message, CRLF-terminated and folded.
func traceHeaders(hostname string, sc *smtp.SessionContext, auth *mail.AuthOutcome, now time.Time) string {
	helo := "unknown"
	if sc.Helo != nil && validHelo(*sc.Helo) {
		helo = *sc.Helo
	}
	ip := sc.PeerIP.String()
	if sc.PeerIP.Is6() {
		ip = "IPv6:" + ip
	}
	protocol := "ESMTP"
	if sc.Tls != nil {
		protocol = fmt.Sprintf("ESMTPS (%s %s)", safeText(sc.Tls.Version), safeText(sc.Tls.Cipher))
	}
	results := strings.ReplaceAll(mail.AuthenticationResults(hostname, *auth), "; ", ";\r\n\t")
	return fmt.Sprintf("Received: from %s ([%s])\r\n\tby %s (Orbit) with %s;\r\n\t%s\r\n"+
		"Authentication-Results: %s\r\n", helo, ip, hostname, protocol, rfc2822(now), results)
}

// rfc2822 is chrono's to_rfc2822 in UTC: "Thu, 3 Dec 2026 10:00:00 +0000" (the day without a leading zero).
func rfc2822(now time.Time) string {
	return now.UTC().Format("Mon, 2 Jan 2006 15:04:05 +0000")
}

func validHelo(helo string) bool {
	if helo == "" || len(helo) > 255 {
		return false
	}
	for i := 0; i < len(helo); i++ {
		b := helo[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte(".-_:[]", b) >= 0) {
			return false
		}
	}
	return true
}

func safeText(text string) string {
	return strings.Map(func(c rune) rune {
		if c < 128 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return c
		}
		return -1
	}, text)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// refuse writes reply and closes the connection.
func refuse(conn net.Conn, reply smtp.Reply) {
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = conn.Write([]byte(reply.String() + "\r\n"))
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
	conn.Close()
}

// defaultGateways is the gateways of this host's IPv4 default routes (/proc/net/route). Inside a container on a
// bridge network that is the bridge gateway. Empty when the table cannot be read.
func defaultGateways() []netip.Addr {
	table, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil
	}
	var gateways []netip.Addr
	for i, line := range strings.Split(string(table), "\n") {
		fields := strings.Fields(line)
		if i == 0 || len(fields) < 3 || fields[1] != "00000000" {
			continue
		}
		raw, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || raw == 0 {
			continue
		}
		// The address in network byte order, printed as a host-order number (little-endian hosts).
		gateways = append(gateways, netip.AddrFrom4([4]byte{byte(raw), byte(raw >> 8), byte(raw >> 16), byte(raw >> 24)}))
	}
	return gateways
}
