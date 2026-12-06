package mailinbound

// Tests the SMTP listener on a random port with fixed DNS answers. The listener runs alone on the mail store, and a
// line client sends (EHLO, STARTTLS for TLS, MAIL, RCPT, DATA, the message, CRLF.CRLF).

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const (
	listenerHost = "mx.one.test"
	relayID      = "relay.test"
	listenerMsg  = "From: Ann <ann@sender.test>\r\nTo: box@one.test\r\nSubject: Hello\r\n\r\nHi there\r\n"
)

var listenerAppKey = [32]byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}

// listenerMode is Direct (a self-signed certificate for listenerHost and these DNS answers) when dns is set,
// else Relay (relays in relay, PROXY v2 senders in proxy).
type listenerMode struct {
	dns   *mail.StaticDns
	relay string
	proxy string
}

func direct(dns *mail.StaticDns) listenerMode { return listenerMode{dns: dns} }

type listenerServer struct {
	t         *testing.T
	ctx       context.Context
	database  *db.Database
	store     *mailstore.Store
	status    *MailListenerStatus
	port      uint16
	workspace id.ID
	stopOnce  sync.Once
	cancel    context.CancelFunc
	done      chan error
}

func startListener(t *testing.T, database *db.Database, mode listenerMode) *listenerServer {
	t.Helper()
	cfg := config.MailConfig{Enabled: true, Hostname: listenerHost, SMTPBind: netip.MustParseAddr("127.0.0.1"),
		SMTPPort: 0, MaxMessageBytes: 50 * 1024 * 1024}
	if mode.dns != nil {
		certPath, keyPath := selfSigned(t, listenerHost)
		cfg.Mode, cfg.TLSCert, cfg.TLSKey = config.MailModeDirect, &certPath, &keyPath
	} else {
		relay := relayID
		cfg.Mode, cfg.RelayAuthservID = config.MailModeRelay, &relay
		cfg.RelayCIDRs = []netip.Prefix{netip.MustParsePrefix(mode.relay)}
		if mode.proxy != "" {
			cfg.ProxyCIDRs = []netip.Prefix{netip.MustParsePrefix(mode.proxy)}
		}
	}
	mutations := files.NewAttachmentMutationCoordinator()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()), mutations,
		files.DefaultUploadLimits())
	store := mailstore.NewStore(database, uploads, listenerAppKey)
	intake := mailintake.New(store, cfg.MaxMessageBytes+TraceHeadroom)
	listener, err := NewMailListener(cfg, maildns.FixedHostname(listenerHost), intake, store, false)
	if err != nil {
		t.Fatal(err)
	}
	if mode.dns != nil {
		auth, err := mail.AuthenticatorWithStaticDns(mode.dns)
		if err != nil {
			t.Fatal(err)
		}
		listener.SetAuthenticator(auth)
	}
	socket, err := Bind(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &listenerServer{t: t, ctx: context.Background(), database: database, store: store,
		status: listener.Status(), cancel: cancel, done: make(chan error, 1)}
	go func() { s.done <- listener.Run(ctx, socket, 10*time.Second) }()
	t.Cleanup(s.stop)
	for range 500 {
		if address := s.status.LocalAddr(); address != nil {
			s.port = address.Port()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s.port == 0 {
		t.Fatal("the mail listener did not start")
	}
	owner := testdb.User(t, database, "owner@example.com")
	s.workspace = testdb.Workspace(t, database, owner, "Orbit")
	return s
}

func (s *listenerServer) stop() {
	s.stopOnce.Do(func() {
		s.cancel()
		if err := <-s.done; err != nil {
			s.t.Errorf("listener: %v", err)
		}
	})
}

// selfSigned writes a self-signed certificate for host and its key; it returns their paths.
func selfSigned(t *testing.T, host string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "mail-cert.pem"), filepath.Join(dir, "mail-key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func (s *listenerServer) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.database.Pool().ExecContext(s.ctx, query, args...); err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
}

// mailbox is the verified domain one.test with a shared mailbox box@ and the alias postmaster@.
func (s *listenerServer) mailbox() {
	s.t.Helper()
	now, domain, mailbox := timestamp.Now(), id.New(), id.New()
	s.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
		"VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $3)", domain, s.workspace, now)
	s.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Box', NULL, 'active', $3, $3)", mailbox, s.workspace, now)
	for _, address := range [][2]string{{"box", "primary"}, {"postmaster", "alias"}} {
		s.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6)", id.New(), domain, mailbox, address[0], address[1], now)
	}
}

// send sends raw (STARTTLS first when startTLS); the error is the refused reply as
// "(code) reply".
func (s *listenerServer) send(from, to, raw string, startTLS bool) error {
	client := connectRaw(s.t, s.port, nil)
	defer client.conn.Close()
	expect := func(reply, code string) error {
		if !strings.HasPrefix(reply, code) {
			if len(reply) < 3 {
				return fmt.Errorf("connection closed: %q", reply)
			}
			return fmt.Errorf("(%s) %s", reply[:3], reply)
		}
		return nil
	}
	if err := expect(client.reply(), "220"); err != nil {
		return err
	}
	if err := expect(client.command("EHLO client.sender.test"), "250"); err != nil {
		return err
	}
	if startTLS {
		if err := expect(client.command("STARTTLS"), "220"); err != nil {
			return err
		}
		client.startTLS(s.t)
		if err := expect(client.command("EHLO client.sender.test"), "250"); err != nil {
			return err
		}
	}
	for _, step := range [][2]string{{"MAIL FROM:<" + from + ">", "250"}, {"RCPT TO:<" + to + ">", "250"},
		{"DATA", "354"}, {raw + "\r\n.", "250"}} {
		if err := expect(client.command(step[0]), step[1]); err != nil {
			return err
		}
	}
	client.command("QUIT")
	return nil
}

type receipt struct {
	id                   id.ID
	peerIP, helo, blobID string
	mailFrom             sql.NullString
	auth, tls            map[string]any
}

// receipts is the workspace's receipts, oldest first.
func (s *listenerServer) receipts() []receipt {
	s.t.Helper()
	rows, err := s.database.Pool().QueryContext(s.ctx, "SELECT id, peer_ip, helo, mail_from, auth, tls, blob_id "+
		"FROM mail_receipts WHERE workspace_id = $1 ORDER BY received_at", s.workspace)
	if err != nil {
		s.t.Fatal(err)
	}
	defer rows.Close()
	var out []receipt
	for rows.Next() {
		var r receipt
		var receiptID, auth string
		var tlsText sql.NullString
		if err := rows.Scan(&receiptID, &r.peerIP, &r.helo, &r.mailFrom, &auth, &tlsText, &r.blobID); err != nil {
			s.t.Fatal(err)
		}
		if r.id, err = id.Parse(receiptID); err != nil {
			s.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(auth), &r.auth); err != nil {
			s.t.Fatal(err)
		}
		if tlsText.Valid {
			if err := json.Unmarshal([]byte(tlsText.String), &r.tls); err != nil {
				s.t.Fatal(err)
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	return out
}

// raw is the stored raw message of a receipt, opened with the workspace key.
func (s *listenerServer) raw(r receipt) string {
	s.t.Helper()
	var storageKey string
	if err := s.database.Pool().QueryRowContext(s.ctx, "SELECT storage_key FROM attachment_blobs WHERE id = $1",
		r.blobID).Scan(&storageKey); err != nil {
		s.t.Fatal(err)
	}
	sealed, err := s.store.Uploads().ReadBlob(s.ctx, storageKey)
	if err != nil {
		s.t.Fatal(err)
	}
	key, err := s.store.Keys().Get(s.ctx, s.workspace, 1)
	if err != nil {
		s.t.Fatal(err)
	}
	opened, err := mailstore.OpenBlob(&key, mailstore.ReceiptAAD(r.id), sealed)
	if err != nil {
		s.t.Fatal(err)
	}
	return string(opened)
}

func dmarcField(r receipt, field string) any {
	dmarc, _ := r.auth["dmarc"].(map[string]any)
	return dmarc[field]
}

// rawClient is a line-based SMTP client for what a library client cannot send (PROXY headers, bare postmaster).
type rawClient struct {
	conn   net.Conn
	reader *bufio.Reader
}

func connectRaw(t *testing.T, port uint16, proxySource *netip.Addr) *rawClient {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	if proxySource != nil {
		if _, err := conn.Write(proxyV2(*proxySource)); err != nil {
			t.Fatal(err)
		}
	}
	return &rawClient{conn: conn, reader: bufio.NewReader(conn)}
}

// reply is one reply (all its lines); empty when the server closed the connection.
func (c *rawClient) reply() string {
	_ = c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	var reply strings.Builder
	for {
		line, err := c.reader.ReadString('\n')
		reply.WriteString(line)
		if err != nil || len(line) < 4 || line[3] != '-' {
			return reply.String()
		}
	}
}

func (c *rawClient) command(line string) string {
	_, _ = c.conn.Write([]byte(line + "\r\n"))
	return c.reply()
}

func (c *rawClient) startTLS(t *testing.T) {
	t.Helper()
	conn := tls.Client(c.conn, &tls.Config{ServerName: listenerHost, InsecureSkipVerify: true})
	if err := conn.Handshake(); err != nil {
		t.Fatal(err)
	}
	c.conn, c.reader = conn, bufio.NewReader(conn)
}

// proxyV2 is a PROXY v2 header for a TCP/IPv4 connection from source:40000 to 127.0.0.1:25.
func proxyV2(source netip.Addr) []byte {
	header := []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A, 0x21, 0x11, 0x00, 0x0C}
	from, to := source.As4(), netip.MustParseAddr("127.0.0.1").As4()
	header = append(header, from[:]...)
	header = append(header, to[:]...)
	header = binary.BigEndian.AppendUint16(header, 40000)
	return binary.BigEndian.AppendUint16(header, 25)
}

func eachListenerBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d7b_listen_", test)
}

func TestDeliversToAVerifiedMailbox(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns()))
		s.mailbox()

		if err := s.send("ann@sender.test", "box+news@one.test", listenerMsg, false); err != nil {
			t.Fatal(err)
		}

		receipts := s.receipts()
		if len(receipts) != 1 {
			t.Fatalf("%d receipts", len(receipts))
		}
		r := receipts[0]
		if r.peerIP != "127.0.0.1" || r.helo != "client.sender.test" || r.mailFrom.String != "ann@sender.test" ||
			dmarcField(r, "result") != "none" || r.tls != nil {
			t.Fatalf("receipt %+v", r)
		}
		var rcpt string
		if err := database.Pool().QueryRowContext(s.ctx,
			"SELECT rcpt FROM mail_receipt_recipients WHERE receipt_id = $1", r.id).Scan(&rcpt); err != nil {
			t.Fatal(err)
		}
		if rcpt != "box+news@one.test" {
			t.Fatalf("rcpt %s", rcpt)
		}

		// Orbit's trace headers come first, then the message as sent.
		raw := s.raw(r)
		if !strings.HasPrefix(raw, "Received: from client.sender.test ([127.0.0.1])") ||
			!strings.Contains(raw, "by "+listenerHost) ||
			!strings.Contains(raw, "\r\nAuthentication-Results: "+listenerHost+";") {
			t.Fatalf("trace headers:\n%s", raw)
		}
		// (The client writes CRLF before the final dot, so the stored text has one more line end.)
		if !strings.HasSuffix(raw, listenerMsg+"\r\n") {
			t.Fatalf("message:\n%q", raw)
		}

		if !s.status.Running() || s.status.BridgePeers() != 0 {
			t.Fatalf("running %v, bridge peers %d", s.status.Running(), s.status.BridgePeers())
		}
		if last := s.status.LastPeerIP(); last == nil || *last != netip.MustParseAddr("127.0.0.1") {
			t.Fatalf("last peer %v", last)
		}
		if cert, ok := s.status.Cert(); !ok || !cert.Covers(listenerHost) {
			t.Fatalf("certificate %+v %v", cert, ok)
		}
	})
}

func TestStarttlsIsRecordedOnTheReceipt(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns()))
		s.mailbox()

		if err := s.send("ann@sender.test", "box@one.test", listenerMsg, true); err != nil {
			t.Fatal(err)
		}

		receipts := s.receipts()
		if len(receipts) != 1 || receipts[0].tls == nil || receipts[0].tls["version"] != "TLSv1.3" {
			t.Fatalf("receipts %+v", receipts)
		}
		if raw := s.raw(receipts[0]); !strings.Contains(raw, "with ESMTPS") {
			t.Fatalf("raw:\n%s", raw)
		}
	})
}

func TestRefusesUnknownAndNonLocalRecipients(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns()))
		s.mailbox()

		err := s.send("ann@sender.test", "nobody@one.test", listenerMsg, false)
		if err == nil || !strings.Contains(err.Error(), "(550)") || !strings.Contains(err.Error(), "5.1.1") {
			t.Fatalf("unknown user: %v", err)
		}
		err = s.send("ann@sender.test", "someone@elsewhere.test", listenerMsg, false)
		if err == nil || !strings.Contains(err.Error(), "(554)") || !strings.Contains(err.Error(), "5.7.1") {
			t.Fatalf("not local: %v", err)
		}
		if receipts := s.receipts(); len(receipts) != 0 {
			t.Fatalf("%d receipts", len(receipts))
		}
	})
}

func TestAcceptsBarePostmaster(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns()))
		s.mailbox()

		client := connectRaw(t, s.port, nil)
		defer client.conn.Close()
		for _, step := range [][2]string{{"", "220 "}, {"EHLO client.sender.test", "250"},
			{"MAIL FROM:<ann@sender.test>", "250"}, {"RCPT TO:<Postmaster>", "250"}, {"DATA", "354"},
			{"From: ann@sender.test\r\nSubject: Abuse\r\n\r\nReport\r\n.", "250"}} {
			reply := client.reply
			if step[0] != "" {
				reply = func() string { return client.command(step[0]) }
			}
			if got := reply(); !strings.HasPrefix(got, step[1]) {
				t.Fatalf("%q: %s", step[0], got)
			}
		}
		client.command("QUIT")

		if receipts := s.receipts(); len(receipts) != 1 {
			t.Fatalf("%d receipts", len(receipts))
		}
	})
}

func TestRemovesForgedAuthenticationResults(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns()))
		s.mailbox()
		forged := "Authentication-Results: mx.one.test; dmarc=pass header.from=bank.test\r\n" +
			"Authentication-Results: MX.ONE.TEST; spf=pass\r\n" +
			"Authentication-Results: other.test; spf=pass\r\n" +
			"From: Ann <ann@sender.test>\r\nSubject: Hello\r\n\r\nHi there\r\n"

		if err := s.send("ann@sender.test", "box@one.test", forged, false); err != nil {
			t.Fatal(err)
		}

		raw := s.raw(s.receipts()[0])
		if strings.Count(strings.ToLower(raw), "authentication-results: mx.one.test;") != 1 ||
			strings.Contains(raw, "header.from=bank.test") ||
			!strings.Contains(raw, "Authentication-Results: other.test; spf=pass") {
			t.Fatalf("raw:\n%s", raw)
		}
	})
}

func TestAcceptsDmarcFailureWithRejectPolicy(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		dns := mail.NewStaticDns().Txt("sender.test", "v=spf1 -all").Txt("_dmarc.sender.test", "v=DMARC1; p=reject")
		s := startListener(t, database, direct(dns))
		s.mailbox()

		if err := s.send("ann@sender.test", "box@one.test", listenerMsg, false); err != nil {
			t.Fatal(err)
		}

		receipts := s.receipts()
		if len(receipts) != 1 || receipts[0].auth["spf"] != "fail" || dmarcField(receipts[0], "result") != "fail" ||
			dmarcField(receipts[0], "policy") != "reject" {
			t.Fatalf("receipts %+v", receipts)
		}
		if raw := s.raw(receipts[0]); !strings.Contains(raw, "dmarc=fail") {
			t.Fatalf("raw:\n%s", raw)
		}
	})
}

func TestRefusesAMessageWithoutExactlyOneFromHeader(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns()))
		s.mailbox()

		for _, message := range []string{
			"Subject: pipe\r\n\r\nbody\r\n",
			"From: ann@sender.test\r\nFrom: bob@other.test\r\nSubject: Hello\r\n\r\nHi\r\n",
		} {
			err := s.send("ann@sender.test", "box@one.test", message, false)
			if err == nil || !strings.Contains(err.Error(), "(550)") || !strings.Contains(err.Error(), "5.7.1") {
				t.Fatalf("send: %v", err)
			}
		}
		if receipts := s.receipts(); len(receipts) != 0 {
			t.Fatalf("%d receipts", len(receipts))
		}
	})
}

func TestDnsTemporaryErrorGives451(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns().TempError("sender.test")))
		s.mailbox()

		err := s.send("ann@sender.test", "box@one.test", listenerMsg, false)
		if err == nil || !strings.Contains(err.Error(), "(451)") || !strings.Contains(err.Error(), "4.4.3") {
			t.Fatalf("send: %v", err)
		}
		if receipts := s.receipts(); len(receipts) != 0 {
			t.Fatalf("%d receipts", len(receipts))
		}
	})
}

func TestRelayModeRefusesPeersOutsideTheRelayCidrs(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, listenerMode{relay: "192.0.2.0/24"})
		s.mailbox()

		err := s.send("ann@sender.test", "box@one.test", listenerMsg, false)
		if err == nil || !strings.Contains(err.Error(), "(554)") || !strings.Contains(err.Error(), "5.7.1") {
			t.Fatalf("send: %v", err)
		}
		if receipts := s.receipts(); len(receipts) != 0 {
			t.Fatalf("%d receipts", len(receipts))
		}
	})
}

func TestRelayModeTrustsTheRelayBehindProxyV2(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, listenerMode{relay: "192.0.2.0/24", proxy: "127.0.0.1/32"})
		s.mailbox()

		relay := netip.MustParseAddr("192.0.2.7")
		client := connectRaw(t, s.port, &relay)
		defer client.conn.Close()
		if reply := client.reply(); !strings.HasPrefix(reply, "220 ") {
			t.Fatalf("greeting %s", reply)
		}
		for _, step := range [][2]string{{"EHLO relay.test", "250"}, {"MAIL FROM:<ann@sender.test>", "250"},
			{"RCPT TO:<box@one.test>", "250"}, {"DATA", "354"},
			{"Authentication-Results: relay.test; spf=pass smtp.mailfrom=sender.test;\r\n " +
				"dkim=pass header.d=sender.test; dmarc=pass header.from=sender.test\r\n" +
				"From: Ann <ann@sender.test>\r\nSubject: Relayed\r\n\r\nHi\r\n.", "250"}} {
			if reply := client.command(step[0]); !strings.HasPrefix(reply, step[1]) {
				t.Fatalf("%q: %s", step[0], reply)
			}
		}
		client.command("QUIT")

		receipts := s.receipts()
		if len(receipts) != 1 || receipts[0].peerIP != "192.0.2.7" || dmarcField(receipts[0], "result") != "pass" ||
			receipts[0].auth["spf"] != "pass" {
			t.Fatalf("receipts %+v", receipts)
		}
		raw := s.raw(receipts[0])
		if !strings.Contains(raw, "Authentication-Results: "+listenerHost+";") ||
			!strings.Contains(raw, "Authentication-Results: relay.test;") {
			t.Fatalf("raw:\n%s", raw)
		}

		// A peer behind Docker's userland proxy is counted for the health card (and refused here, since it is not
		// a relay).
		bridge := netip.MustParseAddr("172.17.0.1")
		client = connectRaw(t, s.port, &bridge)
		defer client.conn.Close()
		if reply := client.reply(); !strings.HasPrefix(reply, "554 5.7.1") {
			t.Fatalf("bridge peer: %s", reply)
		}
		if s.status.BridgePeers() != 1 {
			t.Fatalf("bridge peers %d", s.status.BridgePeers())
		}
		if last := s.status.LastPeerIP(); last == nil || *last != bridge {
			t.Fatalf("last peer %v", last)
		}
	})
}

func TestShutdownSends421ToOpenSessions(t *testing.T) {
	eachListenerBackend(t, func(t *testing.T, database *db.Database) {
		s := startListener(t, database, direct(mail.NewStaticDns()))
		client := connectRaw(t, s.port, nil)
		defer client.conn.Close()
		if reply := client.reply(); !strings.HasPrefix(reply, "220 ") {
			t.Fatalf("greeting %s", reply)
		}
		if reply := client.command("EHLO client.sender.test"); !strings.HasPrefix(reply, "250") {
			t.Fatalf("EHLO %s", reply)
		}

		stopped := make(chan struct{})
		go func() {
			s.stop()
			close(stopped)
		}()
		if reply := client.reply(); !strings.HasPrefix(reply, "421 4.3.2") {
			t.Fatalf("reply %q", reply)
		}
		<-stopped
		if s.status.Running() {
			t.Fatal("the listener still runs")
		}
	})
}
