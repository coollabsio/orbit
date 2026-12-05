package smtp

// Tests of TLS with certificate reload, PROXY protocol v2, connection limits and
// the Docker bridge check.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// notAfter2030 is 2030-01-01T00:00:00Z.
const notAfter2030 = 1_893_456_000

type testCert struct {
	certPEM, keyPEM []byte
	cert            *x509.Certificate
}

func makeCert(t *testing.T, names []string, year int) testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "rcgen self signed cert"},
		NotBefore:    time.Date(1975, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC),
		DNSNames:     names,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCert{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
		cert:    cert,
	}
}

type certDir struct{ dir, cert, key string }

func newCertDir(t *testing.T, c testCert) certDir {
	dir := t.TempDir()
	d := certDir{dir: dir, cert: filepath.Join(dir, "cert.pem"), key: filepath.Join(dir, "key.pem")}
	d.write(t, c)
	return d
}

func (d certDir) write(t *testing.T, c testCert) {
	t.Helper()
	if err := os.WriteFile(d.cert, c.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.key, c.keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (d certDir) load(t *testing.T) *TlsAcceptorHandle {
	t.Helper()
	h, err := LoadTls(d.cert, d.key)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func readReply(t *testing.T, r *bufio.Reader) []string {
	t.Helper()
	var lines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("closed after %q: %v", lines, err)
		}
		line = strings.TrimRight(line, "\r\n")
		lines = append(lines, line)
		if len(line) < 4 || line[3] != '-' {
			return lines
		}
	}
}

func sendCmd(t *testing.T, w io.Writer, r *bufio.Reader, line string) []string {
	t.Helper()
	if _, err := io.WriteString(w, line+"\r\n"); err != nil {
		t.Fatal(err)
	}
	return readReply(t, r)
}

// deliverOverTls runs a session with h, upgrades with STARTTLS, sends one message and returns what the handler saw.
func deliverOverTls(t *testing.T, h *TlsAcceptorHandle, root *x509.Certificate, maxVersion uint16) fakeMessage {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	handler := &fakeHandler{}
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		limits := DefaultSessionLimits()
		limits.GreetingDelay = 10 * time.Millisecond
		sc := SessionContext{PeerIP: netip.MustParseAddr("192.0.2.7")}
		done <- RunSession(context.Background(), conn, sc, handler, &limits, testHost, h)
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	if l := readReply(t, r); !strings.HasPrefix(l[0], "220 mx.orbit.test") {
		t.Fatal(l)
	}
	if ehlo := sendCmd(t, conn, r, "EHLO client.example"); !slices.ContainsFunc(ehlo, func(l string) bool {
		return strings.HasSuffix(l, "STARTTLS")
	}) {
		t.Fatalf("no STARTTLS in %q", ehlo)
	}
	if l := sendCmd(t, conn, r, "STARTTLS"); !strings.HasPrefix(l[0], "220 2.0.0") {
		t.Fatal(l)
	}
	if r.Buffered() != 0 {
		t.Fatal("bytes after 220")
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	tc := tls.Client(conn, &tls.Config{RootCAs: roots, ServerName: testHost, MaxVersion: maxVersion})
	tr := bufio.NewReader(tc)
	if ehlo := sendCmd(t, tc, tr, "EHLO client.example"); slices.ContainsFunc(ehlo, func(l string) bool {
		return strings.Contains(l, "STARTTLS")
	}) {
		t.Fatal("STARTTLS advertised over TLS")
	}
	for _, step := range [][2]string{{"MAIL FROM:<ann@example.com>", "250"}, {"RCPT TO:<bob@orbit.test>", "250"},
		{"DATA", "354"}, {"Subject: hi\r\n\r\nover TLS\r\n.", "250 2.0.0"}, {"QUIT", "221"}} {
		if l := sendCmd(t, tc, tr, step[0]); !strings.HasPrefix(l[0], step[1]) {
			t.Fatalf("%s: %q", step[0], l)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(handler.messages) != 1 {
		t.Fatalf("%d messages", len(handler.messages))
	}
	return handler.messages[0]
}

func TestStartTlsHandshake(t *testing.T) {
	cert := makeCert(t, []string{testHost}, 2030)
	m := deliverOverTls(t, newCertDir(t, cert).load(t), cert.cert, 0)
	expect(t, string(m.raw), "Subject: hi\r\n\r\nover TLS\r\n")
	expect(t, m.ctx.Tls.Version, "TLSv1.3")
	if !strings.HasPrefix(m.ctx.Tls.Cipher, "TLS13_") {
		t.Fatal(m.ctx.Tls.Cipher)
	}
	expect(t, *m.ctx.Helo, "client.example")
}

func TestStartTlsAcceptsTls12(t *testing.T) {
	cert := makeCert(t, []string{testHost}, 2030)
	m := deliverOverTls(t, newCertDir(t, cert).load(t), cert.cert, tls.VersionTLS12)
	expect(t, m.ctx.Tls.Version, "TLSv1.2")
	if !strings.HasPrefix(m.ctx.Tls.Cipher, "TLS_ECDHE_") {
		t.Fatal(m.ctx.Tls.Cipher)
	}
}

func TestLoadReportsNamesAndNotAfter(t *testing.T) {
	h := newCertDir(t, makeCert(t, []string{testHost, "Mail.Orbit.Test"}, 2030)).load(t)
	info, _ := h.Info()
	if !slices.Equal(info.Names, []string{testHost, "mail.orbit.test"}) || info.NotAfter != notAfter2030 {
		t.Fatalf("%+v", info)
	}
}

func TestCertInfoCoversNamesAndWildcards(t *testing.T) {
	info := CertInfo{Names: []string{"*.orbit.test", "orbit.example"}}
	for host, want := range map[string]bool{"mx.orbit.test": true, "MX.Orbit.Test.": true, "orbit.example": true,
		"orbit.test": false, "a.mx.orbit.test": false, "mx.orbit.example": false} {
		if info.Covers(host) != want {
			t.Errorf("Covers(%q) != %v", host, want)
		}
	}
}

func TestCertInfoExpiryWarning(t *testing.T) {
	info := CertInfo{NotAfter: notAfter2030}
	const day = 24 * 60 * 60
	if info.ExpiresSoon(notAfter2030-8*day) || !info.ExpiresSoon(notAfter2030-6*day) ||
		!info.ExpiresSoon(notAfter2030+1) {
		t.Fatal("expiry window")
	}
}

func tlsKind(err error) (TlsErrorKind, bool) {
	var te *TlsError
	if errors.As(err, &te) {
		return te.Kind, true
	}
	return 0, false
}

func TestLoadRefusesMissingAndBrokenFiles(t *testing.T) {
	cert := makeCert(t, []string{testHost}, 2030)
	d := newCertDir(t, cert)
	if _, err := LoadTls(filepath.Join(d.dir, "nope.pem"), d.key); !isKind(err, TlsRead) {
		t.Fatal(err)
	}
	_ = os.WriteFile(d.cert, []byte("not a certificate"), 0o600)
	if _, err := LoadTls(d.cert, d.key); !isKind(err, TlsNoCertificate) {
		t.Fatal(err)
	}
	d.write(t, cert)
	_ = os.WriteFile(d.key, []byte("not a key"), 0o600)
	if _, err := LoadTls(d.cert, d.key); err == nil {
		t.Fatal("loaded a broken key")
	}
}

func isKind(err error, kind TlsErrorKind) bool {
	k, ok := tlsKind(err)
	return ok && k == kind
}

func TestReloadPicksUpANewCertificate(t *testing.T) {
	d := newCertDir(t, makeCert(t, []string{testHost}, 2030))
	h := d.load(t)
	d.write(t, makeCert(t, []string{"mx2.orbit.test"}, 2031))
	info, err := h.Reload()
	if err != nil || !slices.Equal(info.Names, []string{"mx2.orbit.test"}) {
		t.Fatal(info, err)
	}
	if now, _ := h.Info(); !slices.Equal(now.Names, info.Names) || now.NotAfter != info.NotAfter {
		t.Fatal(now)
	}
}

func TestReloadWithABrokenFileKeepsTheOldCertificate(t *testing.T) {
	cert := makeCert(t, []string{testHost}, 2030)
	d := newCertDir(t, cert)
	h := d.load(t)
	before, _ := h.Info()
	_ = os.WriteFile(d.cert, []byte("-----BEGIN CERTIFICATE-----\ngarbage\n-----END CERTIFICATE-----\n"), 0o600)
	if _, err := h.Reload(); err == nil {
		t.Fatal("reloaded garbage")
	}
	// A new certificate with the old key (a half-finished renewal) is refused too.
	_ = os.WriteFile(d.cert, makeCert(t, []string{"mx2.orbit.test"}, 2031).certPEM, 0o600)
	if _, err := h.Reload(); !isKind(err, TlsRustls) {
		t.Fatal(err)
	}
	if now, _ := h.Info(); !slices.Equal(now.Names, before.Names) {
		t.Fatal(now)
	}
	// Handshakes still use the old certificate.
	if m := deliverOverTls(t, h, cert.cert, 0); m.ctx.Tls == nil {
		t.Fatal("no TLS")
	}
}

func TestReplaceLoadsPemBytesAndKeepsTheLastGoodPair(t *testing.T) {
	h := EmptyTls()
	if _, ok := h.Info(); ok || h.IsLoaded() {
		t.Fatal("empty handle loaded")
	}
	first := makeCert(t, []string{testHost}, 2030)
	info, err := h.Replace(first.certPEM, first.keyPEM)
	if err != nil || !slices.Equal(info.Names, []string{testHost}) || !h.IsLoaded() {
		t.Fatal(info, err)
	}
	other := makeCert(t, []string{"mx2.orbit.test"}, 2031)
	if _, err := h.Replace([]byte("not a certificate"), other.keyPEM); !isKind(err, TlsNoCertificate) {
		t.Fatal(err)
	}
	if _, err := h.Replace(other.certPEM, first.keyPEM); !isKind(err, TlsRustls) {
		t.Fatal(err)
	}
	if now, _ := h.Info(); !slices.Equal(now.Names, []string{testHost}) {
		t.Fatal(now)
	}
	if _, err := h.Reload(); !isKind(err, TlsNoFiles) {
		t.Fatal(err)
	}
	if m := deliverOverTls(t, h, first.cert, 0); m.ctx.Tls == nil {
		t.Fatal("no TLS")
	}
}

func TestWatcherReloadsWhenTheFilesChange(t *testing.T) {
	d := newCertDir(t, makeCert(t, []string{testHost}, 2030))
	h := d.load(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := h.SpawnWatcher(ctx, 20*time.Millisecond)
	// Make sure the new files get a different mtime even on coarse clocks.
	time.Sleep(30 * time.Millisecond)
	d.write(t, makeCert(t, []string{"mx2.orbit.test"}, 2031))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if info, _ := h.Info(); slices.Equal(info.Names, []string{"mx2.orbit.test"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher did not reload")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A broken write is ignored; the renewed certificate stays.
	_ = os.WriteFile(d.cert, []byte("broken"), 0o600)
	time.Sleep(100 * time.Millisecond)
	if info, _ := h.Info(); !slices.Equal(info.Names, []string{"mx2.orbit.test"}) {
		t.Fatal(info)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not stop")
	}
}

// ---------------------------------------------------------------------------------------------------------------
// PROXY protocol v2

func proxyHeader(verCmd, fam byte, body []byte) []byte {
	out := append(slices.Clone(proxySignature), verCmd, fam)
	out = binary.BigEndian.AppendUint16(out, uint16(len(body)))
	return append(out, body...)
}

func v4Body() []byte {
	body := []byte{203, 0, 113, 9, 10, 0, 0, 2}
	body = binary.BigEndian.AppendUint16(body, 40000)
	return binary.BigEndian.AppendUint16(body, 25)
}

func parseProxy(data []byte) (netip.AddrPort, error, []byte) {
	r := bytes.NewReader(data)
	addr, err := ReadProxyV2(r, 3*time.Second)
	rest, _ := io.ReadAll(r)
	return addr, err, rest
}

func proxyKind(err error) ProxyErrorKind {
	var pe *ProxyError
	if errors.As(err, &pe) {
		return pe.Kind
	}
	return 255
}

func TestProxyV2(t *testing.T) {
	addr, err, rest := parseProxy(append(proxyHeader(0x21, 0x11, v4Body()), "EHLO x\r\n"...))
	if err != nil || addr.String() != "203.0.113.9:40000" || string(rest) != "EHLO x\r\n" {
		t.Fatal("tcp4", addr, err, rest)
	}

	v6 := append(netip.MustParseAddr("2001:db8::1").AsSlice(), netip.MustParseAddr("2001:db8::2").AsSlice()...)
	v6 = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(v6, 50000), 25)
	if addr, err, rest = parseProxy(proxyHeader(0x21, 0x21, v6)); err != nil || addr.String() != "[2001:db8::1]:50000" ||
		len(rest) != 0 {
		t.Fatal("tcp6", addr, err, rest)
	}

	// LOCAL (a health check) may still carry an address block; it is skipped.
	if addr, err, rest = parseProxy(append(proxyHeader(0x20, 0x11, v4Body()), "QUIT\r\n"...)); err != nil ||
		addr.IsValid() || string(rest) != "QUIT\r\n" {
		t.Fatal("local", addr, err, rest)
	}
	for _, h := range [][]byte{proxyHeader(0x21, 0x00, nil), proxyHeader(0x21, 0x31, make([]byte, 216))} {
		if addr, err, _ = parseProxy(h); err != nil || addr.IsValid() {
			t.Fatal("unspec/unix", addr, err)
		}
	}

	tlvs := append(v4Body(), 0x04, 0x00, 0x03, 1, 2, 3, 0xE0, 0x00, 0x00)
	if addr, err, _ = parseProxy(proxyHeader(0x21, 0x11, tlvs)); err != nil || addr.String() != "203.0.113.9:40000" {
		t.Fatal("tlvs", addr, err)
	}
}

func TestProxyV2ChecksCrc32c(t *testing.T) {
	if ^crc32cUpdate(^uint32(0), []byte("123456789")) != 0xE3069283 {
		t.Fatal("crc32c check value")
	}
	data := proxyHeader(0x21, 0x11, append(v4Body(), 0x03, 0x00, 0x04, 0, 0, 0, 0))
	at := len(data) - 4
	binary.BigEndian.PutUint32(data[at:], ^crc32cUpdate(^uint32(0), data))
	if addr, err, _ := parseProxy(data); err != nil || addr.String() != "203.0.113.9:40000" {
		t.Fatal(addr, err)
	}
	data[at] ^= 0xFF
	if _, err, _ := parseProxy(data); proxyKind(err) != ProxyChecksum {
		t.Fatal(err)
	}
}

func TestProxyV2RefusesGarbage(t *testing.T) {
	bad := proxyHeader(0x21, 0x11, v4Body())
	bad[5] = 0x01
	for _, data := range [][]byte{[]byte("EHLO client.example\r\n"),
		[]byte("PROXY TCP4 203.0.113.9 10.0.0.2 40000 25\r\n"), bad} {
		if _, err, _ := parseProxy(data); proxyKind(err) != ProxySignature {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		data []byte
		kind ProxyErrorKind
		val  uint8
	}{
		{proxyHeader(0x11, 0x11, v4Body()), ProxyVersion, 1},
		{proxyHeader(0x22, 0x11, v4Body()), ProxyCommand, 2},
		{proxyHeader(0x21, 0x41, v4Body()), ProxyFamily, 0x41},
		{proxyHeader(0x21, 0x13, v4Body()), ProxyFamily, 0x13},
		{proxyHeader(0x21, 0x11, []byte{1, 2, 3, 4}), ProxyTruncated, 0},
		{proxyHeader(0x21, 0x11, append(v4Body(), 0x04, 0x00, 0x09, 1)), ProxyTruncated, 0},
	} {
		_, err, _ := parseProxy(c.data)
		if pe := (*ProxyError)(nil); !errors.As(err, &pe) || pe.Kind != c.kind || pe.Value != c.val {
			t.Fatalf("%x: %v", c.data, err)
		}
	}
}

func TestProxyV2RefusesAPartialHeader(t *testing.T) {
	if _, err, _ := parseProxy(proxyHeader(0x21, 0x11, v4Body())[:20]); proxyKind(err) != ProxyIo {
		t.Fatal(err)
	}
}

func TestProxyV2TimesOut(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() { _, _ = client.Write(proxySignature[:6]) }()
	started := time.Now()
	if _, err := ReadProxyV2(server, 100*time.Millisecond); proxyKind(err) != ProxyTimeout {
		t.Fatal(err)
	}
	if time.Since(started) < 100*time.Millisecond {
		t.Fatal("timed out early")
	}
	// The stream is still usable by the caller (it will just be closed).
	go func() { _, _ = client.Write([]byte("x")) }()
	var buf [1]byte
	if _, err := io.ReadFull(server, buf[:]); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------------------------------------------
// Connection limits

func v4(last byte) netip.Addr { return netip.AddrFrom4([4]byte{198, 51, 100, last}) }

func TestLimiterPerIPAndRelease(t *testing.T) {
	l := DefaultConnLimiter()
	var permits []*ConnPermit
	for range 10 {
		permits = append(permits, l.TryAcquire(v4(1)))
	}
	if slices.Contains(permits, nil) || l.TryAcquire(v4(1)) != nil {
		t.Fatal("per-IP limit")
	}
	// Another address is not affected.
	other := l.TryAcquire(v4(2))
	if other == nil || l.Active() != 11 {
		t.Fatal(l.Active())
	}
	permits[9].Release()
	permits[9].Release() // twice frees once
	if l.Active() != 10 || l.TryAcquire(v4(1)) == nil {
		t.Fatal(l.Active())
	}
	other.Release()
}

func TestLimiterPerIPv6Slash64(t *testing.T) {
	l := DefaultConnLimiter()
	ip := func(n uint16) netip.Addr {
		var b [16]byte
		copy(b[:], []byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 1})
		binary.BigEndian.PutUint16(b[14:], n)
		return netip.AddrFrom16(b)
	}
	var permits []*ConnPermit
	for n := range uint16(20) {
		p := l.TryAcquire(ip(n))
		if p == nil {
			t.Fatal(n)
		}
		permits = append(permits, p)
	}
	// A fresh address in the same /64 is refused, one in the next /64 is not.
	if l.TryAcquire(ip(100)) != nil {
		t.Fatal("/64 limit")
	}
	next := l.TryAcquire(netip.MustParseAddr("2001:db8:0:2::1"))
	if next == nil {
		t.Fatal("next /64")
	}
	next.Release()
	// The per-address limit also applies inside a /64.
	for _, p := range permits {
		p.Release()
	}
	var held []*ConnPermit
	for range 10 {
		held = append(held, l.TryAcquire(ip(7)))
	}
	if slices.Contains(held, nil) || l.TryAcquire(ip(7)) != nil {
		t.Fatal("per-IP inside /64")
	}
	p := l.TryAcquire(ip(8))
	if p == nil {
		t.Fatal("other address in /64")
	}
	p.Release()
	for _, p := range held {
		p.Release()
	}
	if l.Active() != 0 {
		t.Fatal(l.Active())
	}
}

func TestLimiterGlobal(t *testing.T) {
	l := NewConnLimiter(10, 20, 3)
	var held []*ConnPermit
	for n := byte(1); n <= 3; n++ {
		held = append(held, l.TryAcquire(v4(n)))
	}
	if l.TryAcquire(v4(9)) != nil {
		t.Fatal("global limit")
	}
	for _, p := range held {
		p.Release()
	}
	if l.TryAcquire(v4(9)) == nil {
		t.Fatal("after release")
	}
}

func TestLimiterCountsIPv4MappedAsIPv4(t *testing.T) {
	l := DefaultConnLimiter()
	mapped := netip.AddrFrom16(v4(1).As16())
	for range 5 {
		if l.TryAcquire(v4(1)) == nil || l.TryAcquire(mapped) == nil {
			t.Fatal("acquire")
		}
	}
	if l.TryAcquire(mapped) != nil || l.TryAcquire(v4(1)) != nil {
		t.Fatal("mapped counts as IPv4")
	}
	// Mapped addresses are not one big IPv6 /64 either.
	if l.TryAcquire(netip.AddrFrom16(v4(2).As16())) == nil {
		t.Fatal("mapped /64")
	}
}

func TestPermitsMoveAcrossGoroutines(t *testing.T) {
	l := NewConnLimiter(1, 1, 1)
	p := l.TryAcquire(v4(1))
	done := make(chan struct{})
	go func() { p.Release(); close(done) }()
	<-done
	if l.Active() != 0 {
		t.Fatal(l.Active())
	}
}

// ---------------------------------------------------------------------------------------------------------------
// Docker bridge

func TestDockerBridgeGateways(t *testing.T) {
	a := netip.MustParseAddr
	compose := a("172.20.0.1")
	for _, c := range []struct {
		ip    string
		extra []netip.Addr
		want  bool
	}{
		{"172.17.0.1", nil, true}, {"::ffff:172.17.0.1", nil, true}, {"172.17.0.5", nil, false},
		{"203.0.113.9", nil, false}, {"172.20.0.1", []netip.Addr{compose}, true},
		{"::ffff:172.20.0.1", []netip.Addr{compose}, true}, {"172.20.0.1", nil, false},
	} {
		if IsDockerBridge(a(c.ip), c.extra) != c.want {
			t.Errorf("IsDockerBridge(%s, %v) != %v", c.ip, c.extra, c.want)
		}
	}
}
