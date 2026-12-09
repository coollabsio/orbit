package smtp

// Session tests over loopback TCP and real time (short limits, no fake clock).

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const testHost = "mx.orbit.test"

type fakeHandler struct {
	mu       sync.Mutex
	rcpts    []string
	messages []fakeMessage
}

type fakeMessage struct {
	envelope Envelope
	raw      []byte
	ctx      SessionContext
}

func (h *fakeHandler) Rcpt(_ context.Context, _ *SessionContext, rcpt string) RcptDecision {
	h.mu.Lock()
	h.rcpts = append(h.rcpts, rcpt)
	h.mu.Unlock()
	local, domain, _ := strings.Cut(rcpt, "@")
	switch {
	case local == "nobody" && domain == "orbit.test":
		return RejectRcpt(ReplyUserUnknown)
	case domain == "orbit.test":
		return AcceptRcpt(AcceptedRecipient{AddressID: "addr-" + rcpt, WorkspaceID: "ws-1", Rcpt: rcpt})
	}
	return RejectRcpt(ReplyRelayDenied)
}

func (h *fakeHandler) Data(_ context.Context, sc *SessionContext, env *Envelope, raw []byte) DataDecision {
	h.mu.Lock()
	h.messages = append(h.messages, fakeMessage{*env, raw, *sc})
	h.mu.Unlock()
	return DataAccepted
}

type testClient struct {
	t       *testing.T
	conn    net.Conn
	r       *bufio.Reader
	handler *fakeHandler
	cancel  context.CancelFunc
	done    chan error
}

func testLimits() SessionLimits {
	l := DefaultSessionLimits()
	l.GreetingDelay = 10 * time.Millisecond
	return l
}

func startSession(t *testing.T, limits SessionLimits, tls StartTls) *testClient {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	handler := &fakeHandler{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		sc := SessionContext{PeerIP: netip.MustParseAddr("192.0.2.10")}
		done <- RunSession(ctx, conn, sc, handler, &limits, testHost, tls)
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := &testClient{t: t, conn: conn, r: bufio.NewReader(conn), handler: handler, cancel: cancel, done: done}
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
	})
	return c
}

// reply reads one (possibly multi-line) reply and returns its lines without CRLF.
func (c *testClient) reply() []string {
	c.t.Helper()
	var lines []string
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			c.t.Fatalf("connection closed while waiting for a reply; got %q (%v)", lines, err)
		}
		line = strings.TrimSuffix(line, "\r\n")
		lines = append(lines, line)
		if len(line) < 4 || line[3] != '-' {
			return lines
		}
	}
}

func (c *testClient) line() string {
	c.t.Helper()
	lines := c.reply()
	return lines[len(lines)-1]
}

func (c *testClient) send(s string) {
	c.t.Helper()
	if _, err := io.WriteString(c.conn, s); err != nil {
		c.t.Fatal(err)
	}
}

func (c *testClient) cmd(line string) string {
	c.t.Helper()
	c.send(line + "\r\n")
	return c.line()
}

func (c *testClient) greet() {
	c.t.Helper()
	if l := c.line(); !strings.HasPrefix(l, "220 mx.orbit.test") {
		c.t.Fatalf("greeting %q", l)
	}
}

func (c *testClient) ehlo() []string {
	c.t.Helper()
	c.send("EHLO client.example\r\n")
	return c.reply()
}

// closed asserts that the server closed the connection and the session ended without error.
func (c *testClient) closed() *fakeHandler {
	c.t.Helper()
	rest, err := c.r.ReadString('\n')
	if err != io.EOF || rest != "" {
		c.t.Fatalf("expected the connection to close, got %q (%v)", rest, err)
	}
	if err := <-c.done; err != nil {
		c.t.Fatalf("session error: %v", err)
	}
	return c.handler
}

func (c *testClient) quit() *fakeHandler {
	c.t.Helper()
	if l := c.cmd("QUIT"); !strings.HasPrefix(l, "221 2.0.0") {
		c.t.Fatalf("QUIT: %q", l)
	}
	return c.closed()
}

func code(line string) string { return line[:min(9, len(line))] }

func expect(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestHappyPath(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	ehlo := c.ehlo()
	expect(t, ehlo[0], "250-mx.orbit.test")
	for _, want := range []string{"250-PIPELINING", "250-8BITMIME", "250-SIZE 52428800"} {
		if !slices.Contains(ehlo, want) {
			t.Fatalf("EHLO %q lacks %q", ehlo, want)
		}
	}
	expect(t, ehlo[len(ehlo)-1], "250 ENHANCEDSTATUSCODES")
	for _, l := range ehlo {
		if strings.Contains(l, "STARTTLS") || strings.Contains(l, "AUTH") || strings.Contains(l, "CHUNKING") ||
			strings.Contains(l, "SMTPUTF8") {
			t.Fatalf("EHLO advertises %q", l)
		}
	}
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com> SIZE=100")), "250 2.1.0")
	expect(t, code(c.cmd("RCPT TO:<support@orbit.test>")), "250 2.1.5")
	if l := c.cmd("DATA"); !strings.HasPrefix(l, "354 ") {
		t.Fatal(l)
	}
	c.send("Subject: hi\r\n\r\n..leading dot\r\nbody\r\n.\r\n")
	expect(t, code(c.line()), "250 2.0.0")
	h := c.quit()
	if len(h.messages) != 1 {
		t.Fatalf("%d messages", len(h.messages))
	}
	m := h.messages[0]
	expect(t, string(m.raw), "Subject: hi\r\n\r\n.leading dot\r\nbody\r\n")
	expect(t, *m.envelope.MailFrom, "ann@example.com")
	if *m.envelope.DeclaredSize != 100 || len(m.envelope.Recipients) != 1 {
		t.Fatalf("envelope %+v", m.envelope)
	}
	expect(t, m.envelope.Recipients[0].Rcpt, "support@orbit.test")
	expect(t, *m.ctx.Helo, "client.example")
}

func TestPipelinedMailRcptRcptData(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	c.send("MAIL FROM:<ann@example.com>\r\nRCPT TO:<a@orbit.test>\r\nRCPT TO:<nobody@orbit.test>\r\n" +
		"RCPT TO:<b@orbit.test>\r\nDATA\r\n")
	for _, want := range []string{"250 2.1.0", "250 2.1.5", "550 5.1.1", "250 2.1.5"} {
		expect(t, code(c.line()), want)
	}
	if l := c.line(); !strings.HasPrefix(l, "354 ") {
		t.Fatal(l)
	}
	c.send("hello\r\n.\r\n")
	expect(t, code(c.line()), "250 2.0.0")
	h := c.quit()
	var rcpts []string
	for _, r := range h.messages[0].envelope.Recipients {
		rcpts = append(rcpts, r.Rcpt)
	}
	if !slices.Equal(rcpts, []string{"a@orbit.test", "b@orbit.test"}) {
		t.Fatal(rcpts)
	}
}

func TestMailBeforeEhloAndDataWithoutRcptAreRefused(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com>")), "503 5.5.1")
	expect(t, code(c.cmd("RCPT TO:<a@orbit.test>")), "503 5.5.1")
	expect(t, c.cmd("HELO client.example"), "250 mx.orbit.test")
	expect(t, code(c.cmd("RCPT TO:<a@orbit.test>")), "503 5.5.1")
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com>")), "250 2.1.0")
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com>")), "503 5.5.1")
	expect(t, code(c.cmd("DATA")), "503 5.5.1")
	expect(t, code(c.cmd("RSET")), "250 2.0.0")
	expect(t, code(c.cmd("NOOP")), "250 2.0.0")
	expect(t, code(c.cmd("AUTH PLAIN AGFubgBzZWNyZXQ=")), "502 5.5.1")
	expect(t, code(c.cmd("BDAT 10 LAST")), "502 5.5.1")
	expect(t, code(c.cmd("FOO bar")), "500 5.5.1")
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com> SMTPUTF8")), "555 5.5.4")
	c.quit()
}

func TestRcptPassesTheRawPathToTheHandler(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	c.cmd("MAIL FROM:<ann@example.com>")
	c.cmd(`RCPT TO:<"q"@orbit.test>`)
	c.cmd("RCPT TO:<@relay.example:a@orbit.test>")
	c.cmd("RCPT TO:<a%b@orbit.test>")
	h := c.quit()
	if !slices.Equal(h.rcpts, []string{`"q"@orbit.test`, "@relay.example:a@orbit.test", "a%b@orbit.test"}) {
		t.Fatal(h.rcpts)
	}
}

func dataSession(t *testing.T, limits SessionLimits) *testClient {
	c := startSession(t, limits, nil)
	c.greet()
	c.ehlo()
	c.cmd("MAIL FROM:<ann@example.com>")
	c.cmd("RCPT TO:<a@orbit.test>")
	c.cmd("DATA")
	return c
}

func TestSmuggling(t *testing.T) {
	for name, body := range map[string]string{
		"bare LF": "Subject: x\r\n\r\nline one\nline two\r\n.\r\n",
		"bare CR": "Subject: x\r\n\r\nbody\r.\r\nMAIL FROM:<eve@example.com>\r\n",
		"LF . LF": "Subject: x\r\n\r\nbody\n.\nMAIL FROM:<admin@orbit.test>\r\nRCPT TO:<a@orbit.test>\r\nDATA\r\nSubject: forged\r\n\r\n.\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := dataSession(t, testLimits())
			c.send(body)
			expect(t, code(c.line()), "550 5.6.0")
			h := c.closed()
			if len(h.messages) != 0 || len(h.rcpts) != 1 {
				t.Fatalf("%d messages, rcpts %q", len(h.messages), h.rcpts)
			}
		})
	}
}

func TestBareLFInCommand(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.send("EHLO client.example\n")
	expect(t, code(c.line()), "550 5.6.0")
	c.closed()
}

func TestStartTlsNotAdvertisedWithoutTls(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	if slices.ContainsFunc(c.ehlo(), func(l string) bool { return strings.Contains(l, "STARTTLS") }) {
		t.Fatal("STARTTLS advertised")
	}
	expect(t, code(c.cmd("STARTTLS")), "502 5.5.1")
	c.quit()
}

func TestStartTlsInjectionCloses(t *testing.T) {
	c := startSession(t, testLimits(), fakeTls{})
	c.greet()
	if !slices.Contains(c.ehlo(), "250-STARTTLS") {
		t.Fatal("STARTTLS not advertised")
	}
	c.send("STARTTLS\r\nMAIL FROM:<eve@example.com>\r\n")
	expect(t, code(c.line()), "554 5.5.1")
	if h := c.closed(); len(h.rcpts) != 0 {
		t.Fatal(h.rcpts)
	}
}

func TestStartTlsResetsTheSessionAndRequiresEhlo(t *testing.T) {
	c := startSession(t, testLimits(), fakeTls{})
	c.greet()
	c.ehlo()
	c.cmd("MAIL FROM:<ann@example.com>")
	expect(t, code(c.cmd("STARTTLS")), "220 2.0.0")
	// The transaction and the EHLO are gone.
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com>")), "503 5.5.1")
	if slices.ContainsFunc(c.ehlo(), func(l string) bool { return strings.Contains(l, "STARTTLS") }) {
		t.Fatal("STARTTLS advertised after the upgrade")
	}
	expect(t, code(c.cmd("STARTTLS")), "502 5.5.1")
	c.cmd("MAIL FROM:<ann@example.com>")
	c.cmd("RCPT TO:<a@orbit.test>")
	c.cmd("DATA")
	c.send("hi\r\n.\r\n")
	expect(t, code(c.line()), "250 2.0.0")
	h := c.quit()
	expect(t, h.messages[0].ctx.Tls.Version, "TLSv1.3")
}

func TestSizeDeclaredOverLimit(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com> SIZE=52428801")), "552 5.3.4")
	expect(t, code(c.cmd("RCPT TO:<a@orbit.test>")), "503 5.5.1")
	expect(t, code(c.cmd("MAIL FROM:<ann@example.com> SIZE=52428800")), "250 2.1.0")
	c.quit()
}

func TestSizeStreamOverLimit(t *testing.T) {
	limits := testLimits()
	limits.MaxMessageBytes = 1000
	c := startSession(t, limits, nil)
	c.greet()
	if !slices.Contains(c.ehlo(), "250-SIZE 1000") {
		t.Fatal("SIZE 1000 not advertised")
	}
	c.cmd("MAIL FROM:<ann@example.com>")
	c.cmd("RCPT TO:<a@orbit.test>")
	c.cmd("DATA")
	for range 50 {
		c.send(strings.Repeat("x", 98) + "\r\n")
	}
	c.send(".\r\n")
	expect(t, code(c.line()), "552 5.3.4")
	// The session goes on with a clean transaction.
	expect(t, code(c.cmd("RCPT TO:<a@orbit.test>")), "503 5.5.1")
	c.cmd("MAIL FROM:<ann@example.com>")
	c.cmd("RCPT TO:<a@orbit.test>")
	c.cmd("DATA")
	c.send("small\r\n.\r\n")
	expect(t, code(c.line()), "250 2.0.0")
	h := c.quit()
	if len(h.messages) != 1 || string(h.messages[0].raw) != "small\r\n" {
		t.Fatalf("messages %+v", h.messages)
	}
}

func TestDataLineOverLimit(t *testing.T) {
	c := dataSession(t, testLimits())
	c.send(strings.Repeat("y", 5000) + "\r\nmore\r\n.\r\n")
	expect(t, code(c.line()), "552 5.3.4")
	if h := c.quit(); len(h.messages) != 0 {
		t.Fatal("message stored")
	}
}

func TestRecipientCap452(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	c.cmd("MAIL FROM:<ann@example.com>")
	for i := range 100 {
		expect(t, code(c.cmd("RCPT TO:<u"+strconv.Itoa(i)+"@orbit.test>")), "250 2.1.5")
	}
	expect(t, code(c.cmd("RCPT TO:<u100@orbit.test>")), "452 4.5.3")
	c.cmd("DATA")
	c.send("hi\r\n.\r\n")
	expect(t, code(c.line()), "250 2.0.0")
	h := c.quit()
	if len(h.messages[0].envelope.Recipients) != 100 || len(h.rcpts) != 100 {
		t.Fatalf("%d recipients, %d lookups", len(h.messages[0].envelope.Recipients), len(h.rcpts))
	}
}

func TestFailedRcptTarpitThen421(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	c.cmd("MAIL FROM:<ann@example.com>")
	for range 10 {
		before := time.Now()
		expect(t, code(c.cmd("RCPT TO:<nobody@orbit.test>")), "550 5.1.1")
		if time.Since(before) < tarpitDelay {
			t.Fatal("refusal not delayed")
		}
	}
	// A good recipient is not slowed down (the tarpit is shortened in tests; see TestMain).
	expect(t, code(c.cmd("RCPT TO:<a@orbit.test>")), "250 2.1.5")
	expect(t, code(c.cmd("RCPT TO:<x@elsewhere.example>")), "421 4.7.0")
	c.closed()
}

func TestNullSenderOneRecipient(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	expect(t, code(c.cmd("MAIL FROM:<>")), "250 2.1.0")
	expect(t, code(c.cmd("RCPT TO:<a@orbit.test>")), "250 2.1.5")
	expect(t, code(c.cmd("RCPT TO:<b@orbit.test>")), "452 4.5.3")
	c.cmd("DATA")
	c.send("bounce\r\n.\r\n")
	expect(t, code(c.line()), "250 2.0.0")
	h := c.quit()
	if h.messages[0].envelope.MailFrom != nil || len(h.messages[0].envelope.Recipients) != 1 {
		t.Fatalf("envelope %+v", h.messages[0].envelope)
	}
}

func TestEarlyTalker(t *testing.T) {
	limits := testLimits()
	limits.GreetingDelay = 300 * time.Millisecond
	c := startSession(t, limits, nil)
	c.send("EHLO fast.example\r\n")
	if l := c.line(); !strings.HasPrefix(l, "554 ") {
		t.Fatal(l)
	}
	if h := c.closed(); len(h.rcpts) != 0 {
		t.Fatal(h.rcpts)
	}
}

func TestGreetingWaitsForTheDelay(t *testing.T) {
	before := time.Now()
	c := startSession(t, DefaultSessionLimits(), nil)
	c.greet()
	if time.Since(before) < time.Second {
		t.Fatal("greeting before the delay")
	}
	c.quit()
}

func TestLongCommand(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	expect(t, code(c.cmd("NOOP "+strings.Repeat("z", 600))), "500 5.5.2")
	// The rest of the long line was skipped; the session still works.
	expect(t, code(c.cmd("NOOP")), "250 2.0.0")
	// 512 bytes with CRLF is still allowed.
	expect(t, code(c.cmd("NOOP "+strings.Repeat("z", 512-2-5))), "250 2.0.0")
	c.quit()
}

func TestCommandTimeout(t *testing.T) {
	limits := testLimits()
	limits.CommandTimeout = 200 * time.Millisecond
	c := startSession(t, limits, nil)
	c.greet()
	before := time.Now()
	expect(t, code(c.line()), "421 4.4.2")
	if time.Since(before) < 150*time.Millisecond {
		t.Fatal("timed out early")
	}
	c.closed()
}

func TestSessionTimeout(t *testing.T) {
	limits := testLimits()
	limits.SessionTimeout = 400 * time.Millisecond
	c := startSession(t, limits, nil)
	start := time.Now()
	c.greet()
	expect(t, code(c.line()), "421 4.4.2")
	if waited := time.Since(start); waited < 350*time.Millisecond || waited > 2*time.Second {
		t.Fatalf("waited %v", waited)
	}
	c.closed()
}

func TestShutdownSends421(t *testing.T) {
	c := startSession(t, testLimits(), nil)
	c.greet()
	c.ehlo()
	c.cancel()
	expect(t, code(c.line()), "421 4.3.2")
	c.closed()
}

func TestReplyFormat(t *testing.T) {
	expect(t, ReplyStartData.String(), "354 End data with <CR><LF>.<CR><LF>")
	expect(t, string(ReplyUserUnknown.WriteTo(nil)), "550 5.1.1 No such recipient here\r\n")
}
