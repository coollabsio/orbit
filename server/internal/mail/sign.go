package mail

// DKIM signing of outgoing messages (spec §4.1, slice 2). The signature is `rsa-sha256` with `relaxed/relaxed`
// canonicalization. It follows mail-auth 0.13 (`DkimSigner`); the header
// is written byte for byte as mail-auth writes it (tag order, folding, `b=` wrapping).
//
// `Message-ID`, `Date`, `Return-Path` and `Bounces-To` are not signed, because a provider may rewrite them. `From` is
// listed twice (oversigning), so nobody can add a second `From` header after signing.

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strconv"
)

// SignedHeaders are the headers the signature covers, in `h=` order. `From` twice is deliberate.
var SignedHeaders = []string{
	"From",
	"From",
	"To",
	"Cc",
	"Subject",
	"Reply-To",
	"In-Reply-To",
	"References",
	"MIME-Version",
	"Content-Type",
}

// SigningKey is a domain's DKIM key: the `d=` domain, the `s=` selector and the unsealed PKCS#8 DER private key.
type SigningKey struct {
	Domain   string
	Selector string
	Pkcs8Der []byte
}

// String redacts the private key.
func (k SigningKey) String() string {
	return fmt.Sprintf("SigningKey { domain: %q, selector: %q, pkcs8_der: \"<redacted>\" }", k.Domain, k.Selector)
}

// GoString redacts the private key.
func (k SigningKey) GoString() string { return k.String() }

// SignError is a DKIM signing error.
type SignError struct{ msg string }

func (e *SignError) Error() string { return e.msg }

var (
	// ErrSignKey is returned when the private key is not an RSA key that the signer accepts.
	ErrSignKey = &SignError{msg: "the DKIM private key could not be loaded"}
	// ErrSign is returned when the message cannot be signed (it has none of the signed headers).
	ErrSign = &SignError{msg: "the message could not be signed"}
)

// SignMessage returns raw with a DKIM-Signature header in front of it.
func SignMessage(raw []byte, key SigningKey) ([]byte, error) {
	return signMessageAt(raw, key, unixNow())
}

// signMessageAt signs with the signature time now (`t=`), so tests can compare with mail-auth's output.
func signMessageAt(raw []byte, key SigningKey, now uint64) ([]byte, error) {
	private, err := loadSigningKey(key.Pkcs8Der)
	if err != nil {
		return nil, ErrSignKey
	}
	headers, signed, body := signingHeaders(raw, SignedHeaders)
	if len(signed) == 0 {
		return nil, ErrSign
	}
	bodyHash := sha256.Sum256(canonicalBody(body, canonRelaxed, 0))
	sig := dkimSignatureFields{domain: key.Domain, selector: key.Selector, h: signed, t: now, bh: bodyHash[:]}

	// The signed data: the canonical headers bottom-up, then the signature without b= (RFC 6376 §3.7).
	data := canonicalizeHeaders(headers, canonRelaxed, nil)
	data = sig.write(data, false)
	digest := sha256.Sum256(data)
	sig.b, err = rsa.SignPKCS1v15(nil, private, crypto.SHA256, digest[:])
	if err != nil {
		return nil, ErrSign
	}
	out := sig.write(nil, true)
	return append(out, raw...), nil
}

// loadSigningKey accepts what ring's `RsaKeyPair::from_pkcs8` accepts: a two-prime RSA key of 2048 to 4096 bits
// with e >= 65537, primes of half the modulus length and a multiple of 512 bits.
func loadSigningKey(der []byte) (*rsa.PrivateKey, error) {
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok || len(key.Primes) != 2 {
		return nil, errors.New("not a two-prime RSA key")
	}
	bits := key.N.BitLen()
	half := (bits + 1) / 2
	switch {
	case bits < 2048 || bits > 4096:
		return nil, errors.New("modulus size")
	case key.E < 65537 || key.E%2 == 0 || int64(key.E) >= 1<<33:
		return nil, errors.New("public exponent")
	case key.Primes[0].BitLen() != half || key.Primes[1].BitLen() != half || half%512 != 0:
		return nil, errors.New("prime size")
	case key.D.BitLen() <= half || key.D.Cmp(key.N) >= 0:
		return nil, errors.New("private exponent")
	}
	if new(big.Int).Mul(key.Primes[0], key.Primes[1]).Cmp(key.N) != 0 {
		return nil, errors.New("inconsistent key")
	}
	if err := key.Validate(); err != nil {
		return nil, err
	}
	key.Precompute()
	return key, nil
}

// signingHeaders is mail-auth's `Signature::canonicalize`: the headers named in h (in message order), the `h=` list
// (those names bottom-up as the message spells them, then every name of h no header matched, in h order) and the
// body.
func signingHeaders(raw []byte, h []string) (headers []rawHeader, signed []string, body []byte) {
	found := make([]bool, len(h))
	startPos, pos := 0, 0
	for {
		scan := scanField(raw, startPos, pos)
		if scan.kind == 2 {
			pos = scan.end
			break
		}
		var name, value []byte
		if scan.kind == 0 {
			name, value = raw[startPos:scan.colon], raw[scan.colon+1:scan.end]
		} else {
			name = raw[startPos:scan.end]
		}
		startPos, pos = scan.end, scan.end
		for i, want := range h {
			if equalFoldBytes(name, []byte(want)) {
				headers = append(headers, rawHeader{name: name, value: value})
				found[i] = true
				signed = append(signed, string(name))
				break
			}
		}
	}
	if pos < len(raw) {
		body = raw[pos:]
	}
	for i, j := 0, len(signed)-1; i < j; i, j = i+1, j-1 {
		signed[i], signed[j] = signed[j], signed[i]
	}
	for i, j := 0, len(headers)-1; i < j; i, j = i+1, j-1 {
		headers[i], headers[j] = headers[j], headers[i]
	}
	for i, name := range h {
		if !found[i] {
			signed = append(signed, name)
		}
	}
	return headers, signed, body
}

// dkimSignatureFields are the tags Orbit's signatures carry: rsa-sha256, relaxed/relaxed, no i=, x=, l= or atps=.
type dkimSignatureFields struct {
	domain, selector string
	h                []string
	t                uint64
	bh, b            []byte
}

// maxHeaderLineLen is mail-auth's MAX_HEADER_LINE_LEN.
const maxHeaderLineLen = 76

// write is mail-auth's `Signature::write`. asHeader writes the field with folded lines and a final CRLF; otherwise
// it writes the relaxed form that is signed.
func (s *dkimSignatureFields) write(out []byte, asHeader bool) []byte {
	header, newLine := "dkim-signature:", " "
	if asHeader {
		header, newLine = "DKIM-Signature: ", "\r\n\t"
	}
	out = append(out, header...)
	out = append(out, "v=1; a=rsa-sha256; s="...)
	out = append(out, s.selector...)
	out = append(out, "; d="...)
	out = append(out, s.domain...)
	out = append(out, "; c=relaxed/relaxed;"...)
	out = append(out, newLine...)

	written := 1
	put := func(text string) {
		out = append(out, text...)
		written += len(text)
	}
	for i, name := range s.h {
		if written+len(name)+1 >= maxHeaderLineLen {
			out = append(out, newLine...)
			written = 1
		}
		if i > 0 {
			put(":")
		} else {
			put("h=")
		}
		put(name)
	}
	if s.t > 0 {
		value := strconv.FormatUint(s.t, 10)
		put(";")
		if written+len("t=")+len(value) >= maxHeaderLineLen {
			out = append(out, newLine...)
			written = 1
		} else {
			put(" ")
		}
		put("t=")
		put(value)
	}
	for _, tag := range []struct {
		name  string
		value []byte
	}{{"; bh=", s.bh}, {"; b=", s.b}} {
		put(tag.name)
		// write_wrapped: fill each line to maxHeaderLineLen bytes, at least one byte per line.
		rest := base64.StdEncoding.EncodeToString(tag.value)
		for rest != "" {
			take := min(max(maxHeaderLineLen-written, 1), len(rest))
			put(rest[:take])
			if written >= maxHeaderLineLen {
				out = append(out, newLine...)
				written = 1
			}
			rest = rest[take:]
		}
	}
	out = append(out, ';')
	if asHeader {
		out = append(out, '\r', '\n')
	}
	return out
}
