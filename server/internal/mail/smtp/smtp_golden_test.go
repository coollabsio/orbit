package smtp

// Parity with golden files made by Orbit 0.5.1 (tag v0.5.1): the inputs in ../testdata/smtp/*.input.json were run
// through that server once (goldens checked in) and run through the Go code here. Do not regenerate the goldens
// from Go output.
//
// Inputs:
//
//	cd server/internal/mail/testdata/smtp && certs/gen.sh && python3 -I gen.py

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const goldenDir = "../testdata/smtp"

func TestMain(m *testing.M) {
	// The goldens used the real 1 s tarpit; the replies do not depend on it.
	tarpitDelay = 5 * time.Millisecond
	os.Exit(m.Run())
}

func readJSON(t *testing.T, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(goldenDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// normalize round-trips v through JSON with exact numbers, so Go values compare with decoded goldens.
func normalize(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func readGolden(t *testing.T, name string) []any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(goldenDir, name))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	if list, ok := out.([]any); ok {
		return list
	}
	return []any{out}
}

func latin1(s string) []byte {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xFF {
			panic("not latin-1")
		}
		b = append(b, byte(r))
	}
	return b
}

func toLatin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func compact(v any) string {
	data, _ := json.Marshal(v)
	if len(data) > 400 {
		return string(data[:400]) + "…"
	}
	return string(data)
}

// ---------------------------------------------------------------------------------------------------------------
// Parse

var reqKindNames = map[reqKind]string{
	reqEhlo: "ehlo", reqLhlo: "lhlo", reqHelo: "helo", reqMail: "mail", reqRcpt: "rcpt", reqBdat: "bdat",
	reqAuth: "auth", reqNoop: "noop", reqVrfy: "vrfy", reqExpn: "expn", reqHelp: "help", reqEtrn: "etrn",
	reqAtrn: "atrn", reqBurl: "burl", reqStartTls: "starttls", reqData: "data", reqRset: "rset", reqQuit: "quit",
}

var protoErrNames = map[protoErrKind]string{
	errNeedsMoreData: "NeedsMoreData", errUnknownCommand: "UnknownCommand",
	errInvalidSenderAddress: "InvalidSenderAddress", errInvalidRecipientAddress: "InvalidRecipientAddress",
	errSyntaxError: "SyntaxError", errInvalidParameter: "InvalidParameter",
	errUnsupportedParameter: "UnsupportedParameter",
}

func requestJSON(r request) map[string]any {
	kind := reqKindNames[r.kind]
	out := map[string]any{"kind": kind}
	switch r.kind {
	case reqEhlo, reqLhlo, reqHelo, reqNoop, reqVrfy, reqExpn, reqHelp, reqEtrn:
		out["value"] = r.value
	case reqMail:
		m := r.mail
		var mt any
		if m.mtrk != nil {
			mt = []any{m.mtrk.certifier, m.mtrk.timeout}
		}
		for k, v := range map[string]any{"address": m.address, "flags": m.flags, "size": m.size,
			"trans_id": m.transID, "by": m.by, "env_id": m.envID, "solicit": m.solicit, "mtrk": mt, "auth": m.auth,
			"hold_for": m.holdFor, "hold_until": m.holdUntil, "mt_priority": m.mtPriority} {
			out[k] = v
		}
	case reqRcpt:
		out["address"], out["orcpt"], out["rrvs"], out["flags"] = r.rcpt.address, r.rcpt.orcpt, r.rcpt.rrvs, r.rcpt.flags
	case reqBdat:
		out["chunk_size"], out["is_last"] = r.chunkSize, r.isLast
	case reqAuth:
		out["mechanism"], out["value"] = r.mechanism, r.value
	case reqAtrn:
		out["domains"] = r.domains
	case reqBurl:
		out["value"], out["is_last"] = r.value, r.isLast
	}
	return out
}

func parseJSON(line []byte) map[string]any {
	req, err := parseRequest(line)
	if err == nil {
		return requestJSON(req)
	}
	pe := err.(*protoError)
	out := map[string]any{"err": protoErrNames[pe.kind]}
	switch pe.kind {
	case errSyntaxError, errInvalidParameter, errUnsupportedParameter:
		out["text"] = pe.text
	}
	return out
}

func TestGoldenParse(t *testing.T) {
	var lines []string
	readJSON(t, "parse.input.json", &lines)
	golden := readGolden(t, "parse.golden.json")
	if len(golden) != len(lines) {
		t.Fatalf("%d goldens for %d lines", len(golden), len(lines))
	}
	diff := 0
	for i, line := range lines {
		got := normalize(t, parseJSON(latin1(line)))
		if !reflect.DeepEqual(got, golden[i]) {
			diff++
			t.Errorf("line %d %q:\n  go:   %s\n  rust: %s", i, line, compact(got), compact(golden[i]))
		}
	}
	t.Logf("parse: %d cases, %d identical, %d different", len(lines), len(lines)-diff, diff)
}

// ---------------------------------------------------------------------------------------------------------------
// Sessions

type eventLog struct {
	mu     sync.Mutex
	events []any
}

func (l *eventLog) add(e any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

// scriptConn is the scripted client of the golden runner: each step is one read; "@pause" and "@cancel" block the
// read until its deadline passes (after cancelling the session for "@cancel"); "@error" fails it.
type scriptConn struct {
	mu        sync.Mutex
	steps     []string
	pending   []byte
	log       *eventLog
	cancel    context.CancelFunc
	cancelled bool
	deadline  time.Time
	wake      chan struct{}
}

func (c *scriptConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if len(c.pending) > 0 {
			n := copy(p, c.pending)
			c.pending = c.pending[n:]
			return n, nil
		}
		if len(c.steps) == 0 {
			return 0, io.EOF
		}
		switch step := c.steps[0]; step {
		case "@error":
			c.steps = c.steps[1:]
			return 0, errors.New("scripted error")
		case "@pause", "@cancel":
			if step == "@cancel" && !c.cancelled {
				c.cancelled = true
				c.mu.Unlock()
				c.cancel()
				c.mu.Lock()
			}
			for {
				d := c.deadline
				if !d.IsZero() && !time.Now().Before(d) {
					c.steps = c.steps[1:]
					c.cancelled = false
					return 0, os.ErrDeadlineExceeded
				}
				var timer <-chan time.Time
				if !d.IsZero() {
					timer = time.After(time.Until(d))
				}
				c.mu.Unlock()
				select {
				case <-timer:
				case <-c.wake:
				}
				c.mu.Lock()
			}
		default:
			c.pending = latin1(step)
			c.steps = c.steps[1:]
		}
	}
}

func (c *scriptConn) Write(p []byte) (int, error) {
	c.log.add(map[string]any{"write": toLatin1(p)})
	return len(p), nil
}

func (c *scriptConn) CloseWrite() error {
	c.log.add(map[string]any{"shutdown": true})
	return nil
}

func (c *scriptConn) Close() error                     { return nil }
func (c *scriptConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *scriptConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *scriptConn) SetWriteDeadline(time.Time) error { return nil }
func (c *scriptConn) SetDeadline(d time.Time) error    { return c.SetReadDeadline(d) }
func (c *scriptConn) SetReadDeadline(d time.Time) error {
	c.mu.Lock()
	c.deadline = d
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

type goldenHandler struct{ log *eventLog }

func ctxJSON(sc *SessionContext) map[string]any {
	return map[string]any{"helo": sc.Helo, "tls": sc.Tls}
}

func (h goldenHandler) Rcpt(_ context.Context, sc *SessionContext, rcpt string) RcptDecision {
	h.log.add(map[string]any{"rcpt": rcpt, "ctx": ctxJSON(sc)})
	local, domain, ok := strings.Cut(rcpt, "@")
	switch {
	case ok && local == "nobody" && domain == "orbit.test":
		return RejectRcpt(ReplyUserUnknown)
	case ok && local == "full" && domain == "orbit.test":
		return RejectRcpt(ReplyQuotaExceeded)
	case ok && local == "off" && domain == "orbit.test":
		return RejectRcpt(ReplyMailboxSuspended)
	case ok && domain == "dns.test":
		return RejectRcpt(ReplyDnsTemporary)
	case ok && domain == "orbit.test":
		return AcceptRcpt(AcceptedRecipient{AddressID: "addr-" + rcpt, WorkspaceID: "ws-1", Rcpt: rcpt})
	}
	return RejectRcpt(ReplyRelayDenied)
}

func (h goldenHandler) Data(_ context.Context, sc *SessionContext, env *Envelope, raw []byte) DataDecision {
	recipients := []any{}
	for _, r := range env.Recipients {
		recipients = append(recipients, []any{r.AddressID, r.WorkspaceID, r.Rcpt})
	}
	h.log.add(map[string]any{"data": map[string]any{"mail_from": env.MailFrom, "recipients": recipients,
		"declared_size": env.DeclaredSize, "raw": toLatin1(raw), "ctx": ctxJSON(sc)}})
	switch text := lossyUTF8(raw); {
	case strings.Contains(text, "X-Reject: storage"):
		return RejectData(ReplyStorageTemporary)
	case strings.Contains(text, "X-Reject: quota"):
		return RejectData(ReplyQuotaExceeded)
	}
	return DataAccepted
}

type fakeTls struct{ fail bool }

func (f fakeTls) Accept(conn net.Conn) (net.Conn, TlsInfo, error) {
	if f.fail {
		return nil, TlsInfo{}, errors.New("handshake refused")
	}
	return conn, TlsInfo{Version: "TLSv1.3", Cipher: "TEST"}, nil
}

type sessionCase struct {
	Name   string            `json:"name"`
	Steps  []string          `json:"steps"`
	Limits map[string]uint64 `json:"limits"`
	Tls    string            `json:"tls"`
}

func caseLimits(l map[string]uint64) SessionLimits {
	get := func(key string, def uint64) uint64 {
		if v, ok := l[key]; ok {
			return v
		}
		return def
	}
	ms := func(key string, def uint64) time.Duration { return time.Duration(get(key, def)) * time.Millisecond }
	return SessionLimits{
		MaxMessageBytes: get("max_message_bytes", 52_428_800),
		MaxRecipients:   int(get("max_recipients", 100)),
		MaxFailedRcpt:   int(get("max_failed_rcpt", 10)),
		CommandTimeout:  ms("command_ms", 300),
		DataTimeout:     ms("data_ms", 400),
		SessionTimeout:  ms("session_ms", 60_000),
		GreetingDelay:   ms("greeting_ms", 30),
	}
}

func runGoldenCase(c sessionCase) map[string]any {
	log := &eventLog{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn := &scriptConn{steps: c.Steps, log: log, cancel: cancel, wake: make(chan struct{}, 1)}
	limits := caseLimits(c.Limits)
	var starttls StartTls
	if c.Tls != "" {
		starttls = fakeTls{fail: c.Tls == "fail"}
	}
	err := RunSession(ctx, conn, SessionContext{}, goldenHandler{log}, &limits, "mx.orbit.test", starttls)
	result := "ok"
	var se *SessionError
	if errors.As(err, &se) {
		result = "io"
		if se.Tls {
			result = "tls"
		}
	} else if err != nil {
		result = "unexpected: " + err.Error()
	}
	events := log.events
	if events == nil {
		events = []any{}
	}
	return map[string]any{"name": c.Name, "events": events, "result": result}
}

func TestGoldenSessions(t *testing.T) {
	var cases []sessionCase
	readJSON(t, "sessions.input.json", &cases)
	golden := readGolden(t, "sessions.golden.json")
	if len(golden) != len(cases) {
		t.Fatalf("%d goldens for %d cases", len(golden), len(cases))
	}
	results := make([]map[string]any, len(cases))
	var wg sync.WaitGroup
	for i, c := range cases {
		wg.Go(func() { results[i] = runGoldenCase(c) })
	}
	wg.Wait()
	diff := 0
	for i, c := range cases {
		got := normalize(t, results[i]).(map[string]any)
		want := golden[i].(map[string]any)
		if reflect.DeepEqual(got, want) {
			continue
		}
		diff++
		ge, we := got["events"].([]any), want["events"].([]any)
		at := 0
		for at < len(ge) && at < len(we) && reflect.DeepEqual(ge[at], we[at]) {
			at++
		}
		var g, w any
		if at < len(ge) {
			g = ge[at]
		}
		if at < len(we) {
			w = we[at]
		}
		t.Errorf("session %s: first difference at event %d (result go %v, rust %v)\n  go:   %s\n  rust: %s",
			c.Name, at, got["result"], want["result"], compact(g), compact(w))
	}
	t.Logf("sessions: %d cases, %d identical, %d different", len(cases), len(cases)-diff, diff)
}

// ---------------------------------------------------------------------------------------------------------------
// PROXY v2

var proxyKindNames = map[ProxyErrorKind]string{
	ProxyTimeout: "Timeout", ProxyIo: "Io", ProxySignature: "Signature", ProxyVersion: "Version",
	ProxyCommand: "Command", ProxyFamily: "Family", ProxyTruncated: "Truncated", ProxyChecksum: "Checksum",
}

func TestGoldenProxy(t *testing.T) {
	var cases []struct {
		Name string `json:"name"`
		Hex  string `json:"hex"`
	}
	readJSON(t, "proxy.input.json", &cases)
	golden := readGolden(t, "proxy.golden.json")
	diff := 0
	for i, c := range cases {
		data, _ := hex.DecodeString(c.Hex)
		r := bytes.NewReader(data)
		addr, err := ReadProxyV2(r, 3*time.Second)
		var result map[string]any
		switch {
		case err != nil:
			pe := err.(*ProxyError)
			result = map[string]any{"err": proxyKindNames[pe.Kind], "value": pe.Value, "text": pe.Error()}
		case addr.IsValid():
			result = map[string]any{"addr": addr.String()}
		default:
			result = map[string]any{"none": true}
		}
		rest, _ := io.ReadAll(r)
		got := normalize(t, map[string]any{"name": c.Name, "result": result, "rest": hex.EncodeToString(rest)})
		if !reflect.DeepEqual(got, golden[i]) {
			diff++
			t.Errorf("proxy %s:\n  go:   %s\n  rust: %s", c.Name, compact(got), compact(golden[i]))
		}
	}
	t.Logf("proxy: %d cases, %d identical, %d different", len(cases), len(cases)-diff, diff)
}

// ---------------------------------------------------------------------------------------------------------------
// TLS

var tlsKindNames = map[TlsErrorKind]string{
	TlsRead: "Read", TlsPem: "Pem", TlsNoCertificate: "NoCertificate", TlsNoKey: "NoKey",
	TlsCertificate: "Certificate", TlsNoFiles: "NoFiles", TlsRustls: "Rustls",
}

func tlsResult(info CertInfo, err error) map[string]any {
	if err != nil {
		var te *TlsError
		if !errors.As(err, &te) {
			return map[string]any{"err": "?", "text": err.Error()}
		}
		return map[string]any{"err": tlsKindNames[te.Kind], "text": te.Error()}
	}
	return map[string]any{"names": info.Names, "not_before": info.NotBefore, "not_after": info.NotAfter}
}

type tlsGolden struct {
	Pairs []struct {
		Cert, Key     string
		Replace, Load any
	}
	Infos []struct {
		Cert   string
		Info   any
		Covers []bool
		Error  any
	}
	Missing, Directory any
	NoFiles            any `json:"no_files"`
	Suites             []struct {
		ID   uint16
		Name string
	}
	Handshakes []struct {
		Cert  string
		Suite uint16
		Info  TlsInfo
	}
	NotLoaded string `json:"not_loaded"`
}

func loadTlsGolden(t *testing.T) (tlsGolden, []string) {
	var g tlsGolden
	readJSON(t, "tls.golden.json", &g)
	var input struct{ Hosts []string }
	readJSON(t, "tls.input.json", &input)
	return g, input.Hosts
}

func certPath(name string) string { return filepath.Join(goldenDir, "certs", name) }

func readCert(t *testing.T, name string) []byte {
	data, err := os.ReadFile(certPath(name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// tlsCompare compares one Go result with its golden, counting differences.
type tlsCompare struct {
	t                  *testing.T
	cases, diff, known int
}

// knownTextDiffs are cases whose error text differs on purpose: the certificate parse error comes from Go's
// crypto/x509, not from x509-parser. The error variant must still match.
var knownTextDiffs = map[string]bool{
	"replace broken_garbage.pem + p256.key.pem": true,
	"load broken_garbage.pem + p256.key.pem":    true,
	"pem_cert_info broken_garbage.pem":          true,
}

// checkoutCerts matches the absolute path of the certs folder in an error text. The golden holds the path of the
// checkout that wrote it, the Go result holds this checkout's path: both become "<certs>/".
var checkoutCerts = regexp.MustCompile(`/[^ "':]*/certs(/|$| |:)`)

func (c *tlsCompare) check(what string, got, want any) {
	c.cases++
	g := normalize(c.t, got)
	w := normalize(c.t, want)
	g = scrubCertsPath(g)
	w = scrubCertsPath(w)
	if knownTextDiffs[what] {
		gm, wm := g.(map[string]any), w.(map[string]any)
		if gm["err"] == wm["err"] && gm["text"] != wm["text"] {
			c.known++
			c.t.Logf("known difference, %s:\n  go:   %s\n  rust: %s", what, gm["text"], wm["text"])
			return
		}
	}
	if !reflect.DeepEqual(g, w) {
		c.diff++
		c.t.Errorf("%s:\n  go:   %s\n  rust: %s", what, compact(g), compact(w))
	}
}

func scrubCertsPath(v any) any {
	switch v := v.(type) {
	case string:
		return checkoutCerts.ReplaceAllString(v, "<certs>$1")
	case []any:
		for i := range v {
			v[i] = scrubCertsPath(v[i])
		}
	case map[string]any:
		for k := range v {
			v[k] = scrubCertsPath(v[k])
		}
	}
	return v
}

func TestGoldenTls(t *testing.T) {
	g, hosts := loadTlsGolden(t)
	c := &tlsCompare{t: t}
	for _, p := range g.Pairs {
		c.check(fmt.Sprintf("replace %s + %s", p.Cert, p.Key), tlsResult(EmptyTls().Replace(readCert(t, p.Cert), readCert(t, p.Key))), p.Replace)
		h, err := LoadTls(certPath(p.Cert), certPath(p.Key))
		var info CertInfo
		if err == nil {
			info, _ = h.Info()
		}
		// The paths in the golden texts are absolute.
		got := tlsResult(info, err)
		if text, ok := got["text"].(string); ok {
			abs, _ := filepath.Abs(filepath.Join(goldenDir, "certs"))
			got["text"] = strings.ReplaceAll(text, filepath.Join(goldenDir, "certs"), abs)
		}
		c.check(fmt.Sprintf("load %s + %s", p.Cert, p.Key), got, p.Load)
	}
	for _, in := range g.Infos {
		info, err := PemCertInfo(readCert(t, in.Cert))
		if in.Error != nil {
			c.check("pem_cert_info "+in.Cert, tlsResult(info, err), in.Error)
			continue
		}
		c.check("pem_cert_info "+in.Cert, tlsResult(info, err), in.Info)
		covers := make([]bool, len(hosts))
		for i, h := range hosts {
			covers[i] = info.Covers(h)
		}
		c.check("covers "+in.Cert, covers, in.Covers)
	}
	abs, _ := filepath.Abs(filepath.Join(goldenDir, "certs"))
	_, err := LoadTls(filepath.Join(abs, "nope.pem"), filepath.Join(abs, "p256.key.pem"))
	c.check("missing file", tlsResult(CertInfo{}, err), g.Missing)
	_, err = LoadTls(abs, filepath.Join(abs, "p256.key.pem"))
	c.check("directory", tlsResult(CertInfo{}, err), g.Directory)
	_, err = EmptyTls().Reload()
	c.check("no files", tlsResult(CertInfo{}, err), g.NoFiles)
	_, _, err = EmptyTls().Accept(nil)
	c.check("not loaded", err.Error(), g.NotLoaded)
	for _, s := range g.Suites {
		c.check(fmt.Sprintf("suite name %#04x", s.ID), rustlsSuiteName(s.ID), s.Name)
	}
	t.Logf("tls: %d cases, %d identical, %d different (%d known text differences)", c.cases,
		c.cases-c.diff-c.known, c.diff+c.known, c.known)
}

// opensslNames maps the IANA suite ids to OpenSSL's names, to force one suite from the client side.
var opensslNames = map[uint16]string{
	0x1301: "TLS_AES_128_GCM_SHA256", 0x1302: "TLS_AES_256_GCM_SHA384", 0x1303: "TLS_CHACHA20_POLY1305_SHA256",
	0xc02c: "ECDHE-ECDSA-AES256-GCM-SHA384", 0xc02b: "ECDHE-ECDSA-AES128-GCM-SHA256",
	0xcca9: "ECDHE-ECDSA-CHACHA20-POLY1305", 0xc030: "ECDHE-RSA-AES256-GCM-SHA384",
	0xc02f: "ECDHE-RSA-AES128-GCM-SHA256", 0xcca8: "ECDHE-RSA-CHACHA20-POLY1305",
}

// TestGoldenTlsHandshakes forces each suite with an OpenSSL client (Go's client cannot pick a TLS 1.3 suite) and
// compares the TlsInfo the Go acceptor records with the one rustls recorded.
func TestGoldenTlsHandshakes(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not installed")
	}
	g, _ := loadTlsGolden(t)
	c := &tlsCompare{t: t}
	keys := map[string]string{"leaf.pem": "p256.key.pem", "rsa_leaf.pem": "rsa2048.key.pem"}
	for _, hs := range g.Handshakes {
		h, err := LoadTls(certPath(hs.Cert), certPath(keys[hs.Cert]))
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"s_client", "-connect", ln.Addr().String(), "-servername", "mx.orbit.test",
			"-CAfile", certPath("ca.pem"), "-verify_return_error"}
		if name := opensslNames[hs.Suite]; hs.Suite>>8 == 0x13 {
			args = append(args, "-tls1_3", "-ciphersuites", name)
		} else {
			args = append(args, "-tls1_2", "-cipher", name)
		}
		cmd := exec.Command("openssl", args...)
		cmd.Stdin = strings.NewReader("")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		tc, info, err := h.Accept(conn)
		if err != nil {
			t.Errorf("handshake %s %#04x: %v", hs.Cert, hs.Suite, err)
		} else {
			_ = tc.Close()
		}
		_ = conn.Close()
		_ = cmd.Wait()
		_ = ln.Close()
		c.check(fmt.Sprintf("handshake %s %#04x", hs.Cert, hs.Suite), info, hs.Info)
	}
	t.Logf("tls handshakes: %d cases, %d identical, %d different", c.cases, c.cases-c.diff, c.diff)
}
