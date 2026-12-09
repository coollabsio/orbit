package mailsend

import (
	"bufio"
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
)

// scripted is the SMTP server's handler: it refuses the listed recipients and keeps every message.
type scripted struct {
	refuse      map[string]smtp.Reply
	connections atomic.Int64
	mu          sync.Mutex
	messages    []received
}

type received struct {
	envelope smtp.Envelope
	raw      []byte
}

func (s *scripted) Rcpt(_ context.Context, _ *smtp.SessionContext, rcpt string) smtp.RcptDecision {
	if reply, ok := s.refuse[rcpt]; ok {
		return smtp.RejectRcpt(reply)
	}
	return smtp.AcceptRcpt(smtp.AcceptedRecipient{AddressID: rcpt, WorkspaceID: "w", Rcpt: rcpt})
}

func (s *scripted) Data(_ context.Context, _ *smtp.SessionContext, envelope *smtp.Envelope, raw []byte) smtp.DataDecision {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, received{*envelope, slices.Clone(raw)})
	return smtp.DataAccepted
}

func (s *scripted) received() []received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

// listen is a listener on 127.0.0.1 that closes with the test.
func listen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func portOf(listener net.Listener) uint16 {
	return uint16(listener.Addr().(*net.TCPAddr).Port)
}

// startSMTP is a plain SMTP server (no STARTTLS) on 127.0.0.1; returns its port.
func startSMTP(t *testing.T, handler *scripted) uint16 {
	listener := listen(t)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handler.connections.Add(1)
			go func() {
				limits := smtp.DefaultSessionLimits()
				limits.GreetingDelay = 0
				peer := conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()
				_ = smtp.RunSession(context.Background(), conn, smtp.SessionContext{PeerIP: peer}, handler, &limits,
					"relay.test", nil)
			}()
		}
	}()
	return portOf(listener)
}

func smtpRoute(host string, port uint16, security mailstore.SmtpSecurity) *mailstore.SendRoute {
	return testRoute(mailstore.SendRouteKindSmtp, mailstore.RouteSettings{
		Host:            ptr(host),
		Port:            ptr(port),
		Security:        security,
		MaxMessageBytes: 25_000_000,
	})
}

var (
	refused = smtp.Reply{Code: 550, Enhanced: "5.1.1", Text: "No such user"}
	later   = smtp.Reply{Code: 451, Enhanced: "4.2.0", Text: "Mailbox busy, try later"}
	login   = &mailstore.RouteSecrets{Kind: "smtp", Username: "user", Password: "secret"}
)

func rcptsOf(envelope smtp.Envelope) []string {
	var out []string
	for _, r := range envelope.Recipients {
		out = append(out, r.Rcpt)
	}
	return out
}

func TestSMTPAllAccepted(t *testing.T) {
	handler := &scripted{}
	port := startSMTP(t, handler)
	to := []string{"bob@x.test", "carol@y.test"}
	got := deliver(t, smtpRoute("127.0.0.1", port, mailstore.SmtpSecurityNone), noSecrets,
		testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com", to)
	for _, outcome := range got {
		if !isAccepted(outcome) {
			t.Fatal(got)
		}
	}
	messages := handler.received()
	if len(messages) != 1 {
		t.Fatalf("%d messages", len(messages))
	}
	envelope := messages[0].envelope
	if envelope.MailFrom == nil || *envelope.MailFrom != "bounce+t1@example.com" {
		t.Fatalf("mail from %v", envelope.MailFrom)
	}
	if rcpts := rcptsOf(envelope); !slices.Equal(rcpts, to) {
		t.Fatal(rcpts)
	}
	if string(messages[0].raw) != testRaw {
		t.Fatalf("dot-stuffing round trips: %q", messages[0].raw)
	}
}

func TestSMTPOneRcpt550OthersDelivered(t *testing.T) {
	handler := &scripted{refuse: map[string]smtp.Reply{"nobody@x.test": refused}}
	port := startSMTP(t, handler)
	got := deliver(t, smtpRoute("127.0.0.1", port, mailstore.SmtpSecurityNone), noSecrets,
		testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com",
		[]string{"bob@x.test", "nobody@x.test", "carol@x.test"})
	if !isAccepted(got["bob@x.test"]) || !isAccepted(got["carol@x.test"]) {
		t.Fatal(got)
	}
	if !bouncedWith(got["nobody@x.test"], "550") {
		t.Fatal(got)
	}
	// The server refused the address: a hard bounce, whatever its text says.
	if got["nobody@x.test"].Rejected {
		t.Fatal(got)
	}
	messages := handler.received()
	if len(messages) != 1 {
		t.Fatalf("%d messages", len(messages))
	}
	if rcpts := rcptsOf(messages[0].envelope); !slices.Equal(rcpts, []string{"bob@x.test", "carol@x.test"}) {
		t.Fatal(rcpts)
	}
}

func TestSMTPOneRcpt451Deferred(t *testing.T) {
	handler := &scripted{refuse: map[string]smtp.Reply{"busy@x.test": later}}
	port := startSMTP(t, handler)
	got := deliver(t, smtpRoute("127.0.0.1", port, mailstore.SmtpSecurityNone), noSecrets,
		testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com", []string{"busy@x.test", "bob@x.test"})
	if !deferredWith(got["busy@x.test"], "451") || !isAccepted(got["bob@x.test"]) {
		t.Fatal(got)
	}
	if n := len(handler.received()); n != 1 {
		t.Fatalf("%d messages", n)
	}
}

func TestSMTPEveryRcptRefusedSendsNoData(t *testing.T) {
	handler := &scripted{refuse: map[string]smtp.Reply{"nobody@x.test": refused}}
	port := startSMTP(t, handler)
	got := deliver(t, smtpRoute("127.0.0.1", port, mailstore.SmtpSecurityNone), noSecrets,
		testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com", []string{"nobody@x.test"})
	if !bouncedWith(got["nobody@x.test"], "5.1.1") {
		t.Fatal(got)
	}
	if n := len(handler.received()); n != 0 {
		t.Fatalf("%d messages", n)
	}
}

func TestSMTPRequiresTLSWhenSet(t *testing.T) {
	handler := &scripted{}
	port := startSMTP(t, handler)
	got := deliver(t, smtpRoute("127.0.0.1", port, mailstore.SmtpSecurityStarttls), login,
		testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com", []string{"bob@x.test"})
	if !deferredWith(got["bob@x.test"], "TLS required") {
		t.Fatal(got)
	}
	if n := len(handler.received()); n != 0 {
		t.Fatalf("%d messages", n)
	}
}

func TestSMTPTLSWrapperNeverFallsBackToPlainText(t *testing.T) {
	handler := &scripted{}
	port := startSMTP(t, handler)
	got := deliver(t, smtpRoute("127.0.0.1", port, mailstore.SmtpSecurityTls), login,
		testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com", []string{"bob@x.test"})
	if got["bob@x.test"].Kind != Deferred {
		t.Fatal(got)
	}
	if n := len(handler.received()); n != 0 {
		t.Fatalf("%d messages", n)
	}
}

// startSilentSMTP is a server that answers the greeting and EHLO (no STARTTLS), then never answers anything
// (QUIT included), and keeps the connection open.
func startSilentSMTP(t *testing.T) uint16 {
	listener := listen(t)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go func() {
				_, _ = conn.Write([]byte("220 silent.test ESMTP\r\n"))
				lines := bufio.NewScanner(conn)
				for lines.Scan() {
					if strings.HasPrefix(strings.ToUpper(lines.Text()), "EHLO") {
						_, _ = conn.Write([]byte("250-silent.test\r\n250 8BITMIME\r\n"))
					}
				}
			}()
		}
	}()
	return portOf(listener)
}

func TestSMTPGivesUpOnAServerThatNeverAnswersQuit(t *testing.T) {
	port := startSilentSMTP(t)
	started := time.Now()
	got := deliver(t, smtpRoute("127.0.0.1", port, mailstore.SmtpSecurityStarttls), noSecrets,
		testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com", []string{"bob@x.test"})
	if !deferredWith(got["bob@x.test"], "TLS required") {
		t.Fatal(got)
	}
	if elapsed := time.Since(started); elapsed >= 15*time.Second {
		t.Fatal(elapsed)
	}
}

func TestSMTPPlainRouteRefusedOnPublicAddress(t *testing.T) {
	// A plain relay is only allowed to a private address, even for the root user.
	dns := maildns.NewFakeDns()
	dns.SetA("relay.example.com", netip.MustParseAddr("93.184.216.34"))
	got := deliver(t, smtpRoute("relay.example.com", 25, mailstore.SmtpSecurityNone), noSecrets,
		testContext(dns, true), "bounce+t1@example.com", []string{"bob@x.test"})
	if !deferredWith(got["bob@x.test"], "refused") {
		t.Fatal(got)
	}
}

// DNS rebinding: the host was public when the route was saved; now it resolves to a private address. A
// workspace route must not connect.
func TestWorkspaceRouteRefusesPrivateAddressAtSendTime(t *testing.T) {
	handler := &scripted{}
	port := startSMTP(t, handler)
	dns := maildns.NewFakeDns()
	dns.SetA("relay.example.com", netip.MustParseAddr("127.0.0.1"))
	to := []string{"bob@x.test"}
	for _, host := range []string{"relay.example.com", "127.0.0.1", "[::1]"} {
		for _, security := range []mailstore.SmtpSecurity{mailstore.SmtpSecurityStarttls, mailstore.SmtpSecurityTls,
			mailstore.SmtpSecurityNone} {
			got := deliver(t, smtpRoute(host, port, security), noSecrets, testContext(dns, false),
				"bounce+t1@example.com", to)
			if !deferredWith(got["bob@x.test"], "refused") {
				t.Fatalf("%s %s: %v", host, security, got)
			}
		}
	}
	// A mix of a public and a private address is refused too.
	dns.SetA("relay.example.com", netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.1"))
	got := deliver(t, smtpRoute("relay.example.com", port, mailstore.SmtpSecurityStarttls), noSecrets,
		testContext(dns, false), "bounce+t1@example.com", to)
	if !deferredWith(got["bob@x.test"], "refused") {
		t.Fatal(got)
	}
	if n := handler.connections.Load(); n != 0 {
		t.Fatalf("never connected: %d connections", n)
	}
}

func TestSMTPUnresolvableHostIsDeferred(t *testing.T) {
	got := deliver(t, smtpRoute("gone.example.com", 587, mailstore.SmtpSecurityStarttls), noSecrets,
		testContext(maildns.NewFakeDns(), false), "bounce+t1@example.com", []string{"bob@x.test"})
	if got["bob@x.test"].Kind != Deferred {
		t.Fatal(got)
	}
}
