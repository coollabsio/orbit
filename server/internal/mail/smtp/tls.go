package smtp

// The STARTTLS acceptor with a reloadable certificate (spec §4.5, direct mode).
//
// The certificate chain and key come from PEM files (ORBIT_MAIL_TLS_CERT / ORBIT_MAIL_TLS_KEY), whose modification
// times a watcher polls, or from PEM bytes that the server swaps in (a certificate from Admin → Mail). A pair that
// cannot be read or does not match keeps the last good configuration. A handle can start empty: then the listener
// offers no STARTTLS until a certificate is loaded. The configuration follows the rustls one of Orbit 0.5.1 (ring
// provider): TLS 1.2 and 1.3, ECDHE with AES-GCM or ChaCha20-Poly1305, X25519/P-256/P-384.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// CertExpiryWarning is how long before not_after Orbit starts to warn (spec §4.5).
const CertExpiryWarning = 7 * 24 * time.Hour

// TlsErrorKind is the variant of a TlsError.
type TlsErrorKind uint8

// The TlsError variants.
const (
	TlsRead TlsErrorKind = iota
	TlsPem
	TlsNoCertificate
	TlsNoKey
	TlsCertificate
	TlsNoFiles
	TlsRustls
)

// TlsError is why a certificate pair was refused. Origin names the file or "the stored certificate"; Err is the
// read, PEM or configuration error; Reason the certificate parse error.
type TlsError struct {
	Kind   TlsErrorKind
	Origin string
	Reason string
	Err    error
}

func (e *TlsError) Error() string {
	switch e.Kind {
	case TlsRead:
		return fmt.Sprintf("cannot read %s: %s", e.Origin, rustIoError(e.Err))
	case TlsPem:
		return fmt.Sprintf("cannot parse %s: %s", e.Origin, e.Err)
	case TlsNoCertificate:
		return "no certificate in " + e.Origin
	case TlsNoKey:
		return "no private key in " + e.Origin
	case TlsCertificate:
		return fmt.Sprintf("bad certificate in %s: %s", e.Origin, e.Reason)
	case TlsNoFiles:
		return "the certificate does not come from files"
	}
	return "TLS configuration refused: " + e.Err.Error()
}

func (e *TlsError) Unwrap() error { return e.Err }

// rustIoError formats an OS error as Orbit 0.5.1 did: `No such file or directory (os error 2)`.
func rustIoError(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		text := errno.Error()
		if text != "" {
			text = strings.ToUpper(text[:1]) + text[1:]
		}
		return fmt.Sprintf("%s (os error %d)", text, int(errno))
	}
	return err.Error()
}

// rustlsError is a rustls configuration error with rustls' text.
type rustlsError string

func (e rustlsError) Error() string { return string(e) }

const (
	errKeyMismatch = rustlsError("keys may not be consistent: KeyMismatch")
	errKeyType     = rustlsError("unexpected error: failed to parse private key as RSA, ECDSA, or EdDSA")
)

// CertInfo is what the loaded leaf certificate covers.
type CertInfo struct {
	// Names are the DNS names from the subject alternative names (the subject CN when there are none), lowercased.
	Names []string
	// NotBefore and NotAfter are Unix seconds.
	NotBefore int64
	NotAfter  int64
}

// Covers reports whether one of the names matches hostname; `*.example.com` matches exactly one label.
func (c CertInfo) Covers(hostname string) bool {
	host := asciiLower(strings.TrimRight(hostname, "."))
	for _, name := range c.Names {
		if parent, wild := strings.CutPrefix(name, "*."); wild {
			if label, rest, ok := strings.Cut(host, "."); ok && label != "" && rest == parent {
				return true
			}
		} else if name == host {
			return true
		}
	}
	return false
}

// ExpiresSoon reports whether the certificate expires within CertExpiryWarning of now (Unix seconds), or already
// has.
func (c CertInfo) ExpiresSoon(now int64) bool {
	return c.NotAfter-now <= int64(CertExpiryWarning/time.Second)
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

type loadedCert struct {
	config *tls.Config
	info   CertInfo
}

type certFiles struct{ cert, key string }

// TlsAcceptorHandle is the TLS acceptor behind STARTTLS. Cheap to read on every handshake; Reload and Replace swap
// the configuration for new connections only.
type TlsAcceptorHandle struct {
	// files is nil when the certificate comes from Replace.
	files *certFiles
	// current is nil until a first certificate is loaded; never nil again after that.
	current atomic.Pointer[loadedCert]
}

// LoadTls reads the PEM certificate chain (leaf first) and private key.
func LoadTls(cert, key string) (*TlsAcceptorHandle, error) {
	loaded, err := readPair(cert, key)
	if err != nil {
		return nil, err
	}
	h := &TlsAcceptorHandle{files: &certFiles{cert: cert, key: key}}
	h.current.Store(loaded)
	return h, nil
}

// EmptyTls returns a handle without a certificate, for Replace.
func EmptyTls() *TlsAcceptorHandle { return &TlsAcceptorHandle{} }

// Reload reads the files again. On error the current configuration stays in use.
func (h *TlsAcceptorHandle) Reload() (CertInfo, error) {
	if h.files == nil {
		return CertInfo{}, &TlsError{Kind: TlsNoFiles}
	}
	loaded, err := readPair(h.files.cert, h.files.key)
	if err != nil {
		return CertInfo{}, err
	}
	h.current.Store(loaded)
	return loaded.info, nil
}

// Replace loads a PEM certificate chain (leaf first) and private key from memory. On error the current
// configuration stays in use.
func (h *TlsAcceptorHandle) Replace(certPEM, keyPEM []byte) (CertInfo, error) {
	loaded, err := parsePair(certPEM, keyPEM, "the stored certificate", "the stored key")
	if err != nil {
		return CertInfo{}, err
	}
	h.current.Store(loaded)
	return loaded.info, nil
}

// Info returns the loaded certificate; false before the first one.
func (h *TlsAcceptorHandle) Info() (CertInfo, bool) {
	if loaded := h.current.Load(); loaded != nil {
		return loaded.info, true
	}
	return CertInfo{}, false
}

// IsLoaded reports whether a certificate is loaded, so STARTTLS can be offered.
func (h *TlsAcceptorHandle) IsLoaded() bool { return h.current.Load() != nil }

// SpawnWatcher polls the files' modification times every `every` (the listener uses 60 s) and reloads when either
// changes. Failures are logged and the last good certificate stays; the watcher stops when ctx ends. The returned
// channel closes when it has stopped.
func (h *TlsAcceptorHandle) SpawnWatcher(ctx context.Context, every time.Duration) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if info, ok := h.Info(); ok {
			warnIfExpiring(info)
		}
		seen := h.mtimes()
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			mtimes := h.mtimes()
			changed := mtimes != seen
			// Remember the attempt either way: a broken file is retried once it changes again, not every poll.
			seen = mtimes
			if !changed {
				continue
			}
			info, err := h.Reload()
			if err != nil {
				slog.Warn("mail TLS certificate not reloaded, keeping the previous one", "error", err.Error())
				continue
			}
			slog.Info("mail TLS certificate reloaded", "names", info.Names, "not_after", info.NotAfter)
			warnIfExpiring(info)
		}
	}()
	return done
}

// fileTime is a modification time, or none when the file cannot be read.
type fileTime struct {
	nanos int64
	ok    bool
}

func (h *TlsAcceptorHandle) mtimes() [2]fileTime {
	var out [2]fileTime
	if h.files == nil {
		return out
	}
	for i, path := range []string{h.files.cert, h.files.key} {
		if st, err := os.Stat(path); err == nil {
			out[i] = fileTime{st.ModTime().UnixNano(), true}
		}
	}
	return out
}

// Accept runs the server handshake on conn (the StartTls implementation).
func (h *TlsAcceptorHandle) Accept(conn net.Conn) (net.Conn, TlsInfo, error) {
	loaded := h.current.Load()
	if loaded == nil {
		return nil, TlsInfo{}, errors.New("no TLS certificate loaded")
	}
	tc := tls.Server(conn, loaded.config)
	if err := tc.Handshake(); err != nil {
		return nil, TlsInfo{}, err
	}
	state := tc.ConnectionState()
	return tc, TlsInfo{Version: rustlsVersionName(state.Version), Cipher: rustlsSuiteName(state.CipherSuite)}, nil
}

// rustlsVersionName is the version text that Orbit 0.5.1 recorded.
func rustlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLSv1.3"
	case tls.VersionTLS12:
		return "TLSv1.2"
	}
	return fmt.Sprintf("Some(Unknown(%d))", v)
}

// rustlsSuiteName is the cipher suite name rustls prints: the IANA name, with `TLS13_` for the TLS 1.3 suites.
func rustlsSuiteName(id uint16) string {
	switch id {
	case tls.TLS_AES_128_GCM_SHA256:
		return "TLS13_AES_128_GCM_SHA256"
	case tls.TLS_AES_256_GCM_SHA384:
		return "TLS13_AES_256_GCM_SHA384"
	case tls.TLS_CHACHA20_POLY1305_SHA256:
		return "TLS13_CHACHA20_POLY1305_SHA256"
	}
	return tls.CipherSuiteName(id)
}

// tls12Suites are the TLS 1.2 suites of rustls' ring provider.
var tls12Suites = []uint16{
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
}

func warnIfExpiring(info CertInfo) {
	if info.ExpiresSoon(time.Now().Unix()) {
		slog.Warn("mail TLS certificate expires soon", "names", info.Names, "not_after", info.NotAfter)
	}
}

func readPair(certPath, keyPath string) (*loadedCert, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, &TlsError{Kind: TlsRead, Origin: certPath, Err: err}
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, &TlsError{Kind: TlsRead, Origin: keyPath, Err: err}
	}
	return parsePair(certPEM, keyPEM, certPath, keyPath)
}

func parsePair(certPEM, keyPEM []byte, certOrigin, keyOrigin string) (*loadedCert, error) {
	var chain [][]byte
	certs := pemReader{rest: certPEM}
	for {
		kind, der, ok, err := certs.next()
		if err != nil {
			return nil, &TlsError{Kind: TlsPem, Origin: certOrigin, Err: err}
		}
		if !ok {
			break
		}
		if kind == pemCertificate {
			chain = append(chain, der)
		}
	}
	if len(chain) == 0 {
		return nil, &TlsError{Kind: TlsNoCertificate, Origin: certOrigin}
	}
	leaf, info, reason := certInfo(chain[0])
	if reason != "" {
		return nil, &TlsError{Kind: TlsCertificate, Origin: certOrigin, Reason: reason}
	}

	keyKind, keyDER, err := firstKey(keyPEM)
	if err != nil {
		var pe *pemError
		if errors.As(err, &pe) && pe.kind == pemNoItemsFound {
			return nil, &TlsError{Kind: TlsNoKey, Origin: keyOrigin}
		}
		return nil, &TlsError{Kind: TlsPem, Origin: keyOrigin, Err: err}
	}
	key, err := parseSigningKey(keyKind, keyDER)
	if err != nil {
		return nil, &TlsError{Kind: TlsRustls, Err: err}
	}
	// rustls checks that the key belongs to the leaf certificate.
	spki, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil || !bytes.Equal(spki, leaf.RawSubjectPublicKeyInfo) {
		return nil, &TlsError{Kind: TlsRustls, Err: errKeyMismatch}
	}

	config := &tls.Config{
		Certificates:     []tls.Certificate{{Certificate: chain, PrivateKey: key, Leaf: leaf}},
		MinVersion:       tls.VersionTLS12,
		MaxVersion:       tls.VersionTLS13,
		CipherSuites:     tls12Suites,
		CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384},
	}
	return &loadedCert{config: config, info: info}, nil
}

// firstKey is rustls' PrivateKeyDer::from_pem_slice: the first private key section.
func firstKey(keyPEM []byte) (pemKind, []byte, error) {
	keys := pemReader{rest: keyPEM}
	for {
		kind, der, ok, err := keys.next()
		if err != nil {
			return 0, nil, err
		}
		if !ok {
			return 0, nil, &pemError{kind: pemNoItemsFound}
		}
		if kind == pemRsaPrivateKey || kind == pemPrivateKey || kind == pemEcPrivateKey {
			return kind, der, nil
		}
	}
}

// parseSigningKey accepts the keys rustls' ring provider signs with: RSA of 2048 to 8192 bits (PKCS#1 or PKCS#8),
// ECDSA P-256 or P-384 (SEC1 or PKCS#8) and Ed25519 (PKCS#8).
func parseSigningKey(kind pemKind, der []byte) (crypto.Signer, error) {
	var key any
	var err error
	switch kind {
	case pemRsaPrivateKey:
		key, err = x509.ParsePKCS1PrivateKey(der)
	case pemEcPrivateKey:
		key, err = x509.ParseECPrivateKey(der)
	default:
		key, err = x509.ParsePKCS8PrivateKey(der)
	}
	if err != nil {
		return nil, errKeyType
	}
	switch k := key.(type) {
	case *rsa.PrivateKey:
		if bits := k.N.BitLen(); bits >= 2048 && bits <= 8192 {
			return k, nil
		}
	case *ecdsa.PrivateKey:
		if k.Curve == elliptic.P256() || k.Curve == elliptic.P384() {
			return k, nil
		}
	case ed25519.PrivateKey:
		return k, nil
	}
	return nil, errKeyType
}

// PemCertInfo returns what the leaf (first) certificate of a PEM chain covers.
func PemCertInfo(certPEM []byte) (CertInfo, error) {
	const origin = "the certificate"
	r := pemReader{rest: certPEM}
	for {
		kind, der, ok, err := r.next()
		if err != nil {
			return CertInfo{}, &TlsError{Kind: TlsPem, Origin: origin, Err: err}
		}
		if !ok {
			return CertInfo{}, &TlsError{Kind: TlsNoCertificate, Origin: origin}
		}
		if kind != pemCertificate {
			continue
		}
		_, info, reason := certInfo(der)
		if reason != "" {
			return CertInfo{}, &TlsError{Kind: TlsCertificate, Origin: origin, Reason: reason}
		}
		return info, nil
	}
}

var oidCommonName = asn1.ObjectIdentifier{2, 5, 4, 3}

// certInfo parses a leaf certificate; reason is the parse error.
func certInfo(der []byte) (*x509.Certificate, CertInfo, string) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, CertInfo{}, err.Error()
	}
	var names []string
	for _, name := range cert.DNSNames {
		names = append(names, asciiLower(name))
	}
	if len(names) == 0 {
		for _, attr := range cert.Subject.Names {
			if s, ok := attr.Value.(string); ok && attr.Type.Equal(oidCommonName) {
				names = append(names, asciiLower(s))
			}
		}
	}
	if names == nil {
		names = []string{}
	}
	return cert, CertInfo{Names: names, NotBefore: cert.NotBefore.Unix(), NotAfter: cert.NotAfter.Unix()}, ""
}
