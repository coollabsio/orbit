package mail

// DKIM verification as mail-auth 0.13.3 does it: the header scanner , `AuthenticatedMessage`,
// the signature and key record parsers, canonicalization and `verify_dkim`, with ring's RSA and Ed25519 key limits.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"hash"
	"math/big"
	"strings"
	"time"
)

type dkimAlgorithm uint8

const (
	dkimRsaSha256 dkimAlgorithm = iota
	dkimRsaSha1
	dkimEd25519Sha256
)

func (a dkimAlgorithm) isSha1() bool { return a == dkimRsaSha1 }

type dkimCanon uint8

const (
	canonRelaxed dkimCanon = iota
	canonSimple
)

// dkimSignature is a parsed DKIM-Signature field (mail-auth's `dkim::Signature`).
type dkimSignature struct {
	a           dkimAlgorithm
	d, s, i     string
	b, bh       []byte
	h           []string
	l, x, t     uint64
	atps        *string
	atpshSha1   bool
	atpshSha256 bool
	ch, cb      dkimCanon
}

var (
	dkimTagV     = tagKey("v")
	dkimTagA     = tagKey("a")
	dkimTagB     = tagKey("b")
	dkimTagBH    = tagKey("bh")
	dkimTagC     = tagKey("c")
	dkimTagD     = tagKey("d")
	dkimTagH     = tagKey("h")
	dkimTagI     = tagKey("i")
	dkimTagK     = tagKey("k")
	dkimTagL     = tagKey("l")
	dkimTagP     = tagKey("p")
	dkimTagR     = tagKey("r")
	dkimTagS     = tagKey("s")
	dkimTagT     = tagKey("t")
	dkimTagX     = tagKey("x")
	dkimTagZ     = tagKey("z")
	dkimTagAtps  = tagKey("atps")
	dkimTagAtpsh = tagKey("atpsh")
	dkimValSha1  = tagKey("sha1")
	dkimValS256  = tagKey("sha256")
	dkimValNone  = tagKey("none")
	tagValueY    = tagKey("y")
	tagValueN    = tagKey("n")
)

func parseDkimSignature(header []byte) (*dkimSignature, error) {
	sig := &dkimSignature{a: dkimRsaSha256, ch: canonSimple, cb: canonSimple}
	it := &tagIter{b: header}
	for {
		key, ok := it.key()
		if !ok {
			break
		}
		switch key {
		case dkimTagV:
			if v, _ := it.number(); v != 1 {
				return nil, maErrDkimUnsupportedVersion
			}
		case dkimTagA:
			a, err := dkimParseAlgorithm(it)
			if err != nil {
				return nil, err
			}
			sig.a = a
		case dkimTagB:
			b, ok := it.base64()
			if !ok {
				return nil, maErrBase64
			}
			sig.b = b
		case dkimTagBH:
			bh, ok := it.base64()
			if !ok {
				return nil, maErrBase64
			}
			sig.bh = bh
		case dkimTagC:
			ch, cb, err := dkimParseCanonicalization(it)
			if err != nil {
				return nil, err
			}
			sig.ch, sig.cb = ch, cb
		case dkimTagD:
			sig.d = it.text(true)
		case dkimTagH:
			sig.h = it.items()
		case dkimTagI:
			sig.i = it.textQP(true)
		case dkimTagL:
			sig.l, _ = it.number()
		case dkimTagS:
			sig.s = it.text(true)
		case dkimTagT:
			sig.t, _ = it.number()
		case dkimTagX:
			sig.x, _ = it.number()
		case dkimTagZ:
			it.skipThroughSemicolon()
		case dkimTagR:
			it.value()
		case dkimTagAtps:
			// A second atps= tag is not consumed: its value is read as the next tag name (mail-auth).
			if sig.atps == nil {
				atps := it.text(true)
				sig.atps = &atps
			}
		case dkimTagAtpsh:
			sig.atpshSha1, sig.atpshSha256 = false, false
			switch it.value() {
			case dkimValS256:
				sig.atpshSha256 = true
			case dkimValSha1:
				sig.atpshSha1 = true
			case dkimValNone:
			default:
				empty := ""
				sig.atps = &empty
			}
		default:
			it.skipThroughSemicolon()
		}
	}
	if sig.d == "" || sig.s == "" || len(sig.b) == 0 || len(sig.bh) == 0 || len(sig.h) == 0 {
		return nil, maErrMissingParameters
	}
	return sig, nil
}

func dkimParseCanonicalization(it *tagIter) (dkimCanon, dkimCanon, error) {
	ch, cb := canonSimple, canonSimple
	hasHeader := false
	var c *dkimCanon
	for {
		char, ok := it.next()
		if !ok || char == ';' {
			break
		}
		switch {
		case (char == 's' || char == 'S') && c == nil:
			if !it.matchBytes("imple") {
				return 0, 0, maErrDkimUnsupportedCanonicalization
			}
			v := canonSimple
			c = &v
		case (char == 'r' || char == 'R') && c == nil:
			if !it.matchBytes("elaxed") {
				return 0, 0, maErrDkimUnsupportedCanonicalization
			}
			v := canonRelaxed
			c = &v
		case char == '/' && c != nil:
			ch = *c
			c = nil
			hasHeader = true
		default:
			if !isASCIISpace(char) {
				return 0, 0, maErrDkimUnsupportedCanonicalization
			}
		}
	}
	if c != nil {
		if hasHeader {
			cb = *c
		} else {
			ch = *c
		}
	}
	return ch, cb, nil
}

func dkimParseAlgorithm(it *tagIter) (dkimAlgorithm, error) {
	ch, _ := it.nextSkipWhitespaces()
	switch ch {
	case 'r', 'R':
		if !it.matchBytes("sa-sha") {
			return 0, maErrDkimUnsupportedAlgorithm
		}
		algo := 0
		for {
			c, ok := it.next()
			if !ok || c == ';' {
				break
			}
			switch {
			case c == '1' && algo == 0:
				algo = 1
			case c == '2' && algo == 0:
				algo = 2
			case c == '5' && algo == 2:
				algo = 25
			case c == '6' && algo == 25:
				algo = 256
			default:
				if !isASCIISpace(c) {
					return 0, maErrDkimUnsupportedAlgorithm
				}
			}
		}
		switch algo {
		case 256:
			return dkimRsaSha256, nil
		case 1:
			return dkimRsaSha1, nil
		}
		return 0, maErrDkimUnsupportedAlgorithm
	case 'e', 'E':
		if it.matchBytes("d25519-sha256") && it.seekTagEnd() {
			return dkimEd25519Sha256, nil
		}
	}
	return 0, maErrDkimUnsupportedAlgorithm
}

// domainKey is a DKIM key record (`._domainkey.` TXT).
type domainKey struct {
	ed25519 bool
	pub     []byte
	flags   uint64
}

const (
	dkimFlagMatchDomain = 0x20
)

func parseDomainKey(record []byte) (*domainKey, error) {
	it := &tagIter{b: record}
	key := &domainKey{}
	var publicKey []byte
	hasKey := false
	for {
		tag, ok := it.key()
		if !ok {
			break
		}
		switch tag {
		case dkimTagV:
			if !it.matchBytes("DKIM1") || !it.seekTagEnd() {
				return nil, maErrDNSInvalidRecordType
			}
		case dkimTagH:
			key.flags |= it.flags(func(item []byte) uint64 {
				switch {
				case equalFoldBytes(item, []byte("sha256")):
					return 0x02
				case equalFoldBytes(item, []byte("sha1")):
					return 0x01
				}
				return 0
			})
		case dkimTagP:
			if b, ok := it.base64(); ok {
				publicKey, hasKey = b, true
			}
		case dkimTagS:
			key.flags |= it.flags(func(item []byte) uint64 {
				switch {
				case string(item) == "*":
					return 0x04
				case equalFoldBytes(item, []byte("email")):
					return 0x08
				}
				return 0
			})
		case dkimTagT:
			key.flags |= it.flags(func(item []byte) uint64 {
				switch {
				case equalFoldBytes(item, []byte("y")):
					return 0x10
				case equalFoldBytes(item, []byte("s")):
					return dkimFlagMatchDomain
				}
				return 0
			})
		case dkimTagK:
			if ch, ok := it.nextSkipWhitespaces(); ok {
				switch {
				case (ch == 'r' || ch == 'R') && it.matchBytes("sa") && it.seekTagEnd():
					key.ed25519 = false
				case (ch == 'e' || ch == 'E') && it.matchBytes("d25519") && it.seekTagEnd():
					key.ed25519 = true
				case ch == ';':
				default:
					return nil, maErrDkimUnsupportedKeyType
				}
			}
		default:
			it.skipThroughSemicolon()
		}
	}
	if !hasKey {
		return nil, maErrDNSInvalidRecordType
	}
	if len(publicKey) == 0 {
		return nil, maErrDkimRevokedPublicKey
	}
	key.pub = publicKey
	return key, nil
}

// parseAtps parses an ATPS record (RFC 6541); Orbit only needs to know that one exists.
func parseAtps(record []byte) error {
	it := &tagIter{b: record}
	hasVersion := false
	for {
		tag, ok := it.key()
		if !ok {
			break
		}
		switch tag {
		case dkimTagV:
			if !it.matchBytes("ATPS1") || !it.seekTagEnd() {
				return maErrDNSInvalidRecordType
			}
			hasVersion = true
		case dkimTagD:
			it.text(true)
		default:
			it.skipThroughSemicolon()
		}
	}
	if !hasVersion {
		return maErrDNSInvalidRecordType
	}
	return nil
}

// verify checks the signature over the canonical headers with ring's limits (RSA: PKCS#1 v1.5, 1024 to 8192
// bits, odd exponent of at most 33 bits; Ed25519 over the SHA-256 of the headers).
func (k *domainKey) verify(data, signature []byte, algorithm dkimAlgorithm) error {
	if k.ed25519 {
		if algorithm != dkimEd25519Sha256 {
			return maErrCryptoIncompatible
		}
		sum := sha256.Sum256(data)
		if len(k.pub) != ed25519.PublicKeySize || !ed25519.Verify(k.pub, sum[:], signature) {
			return maErrCryptoLibrary
		}
		return nil
	}
	if algorithm == dkimEd25519Sha256 {
		return maErrCryptoIncompatible
	}
	pkcs1 := stripRsaPrefix(k.pub)
	pub, err := x509.ParsePKCS1PublicKey(pkcs1)
	if err != nil || !ringAcceptsRsaKey(pub.N, pub.E, 1024, 8192, 3) {
		return maErrCryptoFailed
	}
	var hashed []byte
	var hashID crypto.Hash
	if algorithm.isSha1() {
		sum := sha1.Sum(data)
		hashed, hashID = sum[:], crypto.SHA1
	} else {
		sum := sha256.Sum256(data)
		hashed, hashID = sum[:], crypto.SHA256
	}
	if rsa.VerifyPKCS1v15(pub, hashID, hashed, signature) != nil {
		return maErrCryptoFailed
	}
	return nil
}

func ringAcceptsRsaKey(n *big.Int, e, minBits, maxBits, minE int) bool {
	bits := n.BitLen()
	return bits >= minBits && bits <= maxBits && n.Bit(0) == 1 && e >= minE && e&1 == 1 && int64(e) < 1<<33
}

// stripRsaPrefix turns a SubjectPublicKeyInfo into the RSAPublicKey inside it (mail-auth's `try_strip_rsa_prefix`);
// other input is returned unchanged.
func stripRsaPrefix(b []byte) []byte {
	if len(b) == 0 || b[0] != 0x30 {
		return b
	}
	_, rest, ok := derLength(b[1:])
	if !ok || len(rest) == 0 || rest[0] != 0x30 {
		return b
	}
	n, rest, ok := derLength(rest[1:])
	if !ok || len(rest) == 0 || rest[0] != 0x06 || n != 13 || len(rest) < 13 {
		return b
	}
	rest = rest[13:]
	if len(rest) == 0 || rest[0] != 0x03 {
		return b
	}
	_, rest, ok = derLength(rest[1:])
	if !ok || len(rest) < 1 {
		return b
	}
	return rest[1:]
}

func derLength(b []byte) (int, []byte, bool) {
	if len(b) == 0 {
		return 0, nil, false
	}
	if b[0]&0x80 == 0 {
		return int(b[0]), b[1:], true
	}
	n := int(b[0] & 0x7f)
	if len(b) < n+1 {
		return 0, nil, false
	}
	length := 0
	for i := range n {
		length = length<<8 | int(b[1+i])
	}
	return length, b[n+1:], true
}

// ---------------------------------------------------------------- header scanning

type rawHeader struct{ name, value []byte }

type fieldScan struct {
	kind       int // 0 named, 1 unnamed, 2 end
	colon, end int
}

func scanField(msg []byte, startPos, from int) fieldScan {
	cur := from
	for cur <= len(msg) {
		rest := msg[cur:]
		offset := bytes.IndexAny(rest, ":\n")
		if offset < 0 {
			break
		}
		pos := cur + offset
		if msg[pos] == ':' {
			return scanValue(msg, pos)
		} else if offset > 0 && rest[offset-1] == '\r' || pos == startPos {
			return fieldScan{kind: 2, end: pos + 1}
		}
		if pos+1 < len(msg) && (msg[pos+1] == ' ' || msg[pos+1] == '\t') {
			cur = pos + 1
		} else {
			return fieldScan{kind: 1, end: pos + 1}
		}
	}
	return fieldScan{kind: 2, end: len(msg)}
}

func scanValue(msg []byte, colon int) fieldScan {
	cur := colon + 1
	for cur <= len(msg) {
		offset := bytes.IndexByte(msg[cur:], '\n')
		if offset < 0 {
			break
		}
		pos := cur + offset
		if pos+1 < len(msg) && (msg[pos+1] == ' ' || msg[pos+1] == '\t') {
			cur = pos + 1
		} else {
			return fieldScan{kind: 0, colon: colon, end: pos + 1}
		}
	}
	return fieldScan{kind: 2, end: len(msg)}
}

type headerClass uint8

const (
	headerOther headerClass = iota
	headerFrom
	headerDkimSignature
)

func isFieldToken(ch byte) bool { return isASCIIAlnum(ch) || ch == '-' }

func classifyName(name []byte) headerClass {
	for _, ch := range name {
		if !isFieldToken(ch) {
			return classifyFoldedName(name)
		}
	}
	switch {
	case len(name) == 4 && equalFoldBytes(name, []byte("from")):
		return headerFrom
	case len(name) == 14 && equalFoldBytes(name, []byte("dkim-signature")):
		return headerDkimSignature
	}
	return headerOther
}

func classifyFoldedName(name []byte) headerClass {
	tokenStart, tokenEnd := -1, -1
	var hash uint64
	shift := 0
	for pos, ch := range name {
		var token byte
		switch {
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
			continue
		case ch >= 'A' && ch <= 'Z':
			token = ch - 'A' + 'a'
		case ch >= 'a' && ch <= 'z' || ch == '-' || ch >= '0' && ch <= '9':
			token = ch
		default:
			hash = tagPoison
			continue
		}
		if shift < 64 {
			hash |= uint64(token) << shift
			shift += 8
			if tokenStart == -1 {
				tokenStart = pos
			}
		}
		tokenEnd = pos
	}
	var tail []byte
	if tokenStart >= 0 && tokenStart+8 <= tokenEnd+1 && tokenEnd+1 <= len(name) {
		tail = name[tokenStart+8 : tokenEnd+1]
	}
	switch {
	case hash == tagKey("from"):
		return headerFrom
	case hash == tagKey("dkim-sig") && equalFoldBytes(tail, []byte("nature")):
		return headerDkimSignature
	}
	return headerOther
}

// ---------------------------------------------------------------- the message

type dkimHeader struct {
	name, value []byte
	sig         *dkimSignature
}

type bodyHashKey struct {
	cb   dkimCanon
	sha1 bool
	l    uint64
}

// authMessage is mail-auth's `AuthenticatedMessage` with the parts Orbit uses.
type authMessage struct {
	headers    []rawHeader
	from       []string
	raw        []byte
	bodyOffset int
	dkim       []dkimHeader
	dkimErrors []maErr // DKIM parse errors (mail-auth reports them as neutral results)
	bodyHashes map[bodyHashKey][]byte
}

// parseAuthMessage returns nil when the message has no header field.
func parseAuthMessage(raw []byte) *authMessage {
	m := &authMessage{raw: raw, bodyHashes: map[bodyHashKey][]byte{}}
	startPos, pos := 0, 0
	for {
		scan := scanField(raw, startPos, pos)
		if scan.kind == 2 {
			pos = scan.end
			break
		}
		var name, value []byte
		class := headerOther
		if scan.kind == 0 {
			name, value = raw[startPos:scan.colon], raw[scan.colon+1:scan.end]
			class = classifyName(name)
		} else {
			name, value = raw[startPos:scan.end], nil
		}
		startPos, pos = scan.end, scan.end
		switch class {
		case headerFrom:
			for _, address := range parseFromAddresses(value) {
				m.from = append(m.from, lowerString(address))
			}
		case headerDkimSignature:
			m.parseDkim(name, value)
		}
		m.headers = append(m.headers, rawHeader{name: name, value: value})
	}
	if len(m.headers) == 0 {
		return nil
	}
	m.bodyOffset = len(raw)
	if pos < len(raw) {
		m.bodyOffset = pos
	}
	body := raw[m.bodyOffset:]
	for key := range m.bodyHashes {
		var h hash.Hash
		if key.sha1 {
			h = sha1.New()
		} else {
			h = sha256.New()
		}
		h.Write(canonicalBody(body, key.cb, key.l))
		m.bodyHashes[key] = h.Sum(nil)
	}
	return m
}

func (m *authMessage) parseDkim(name, value []byte) {
	sig, err := parseDkimSignature(value)
	switch {
	case err != nil:
		if kind := errKind(err); kind.isDkim() {
			m.dkimErrors = append(m.dkimErrors, kind)
		}
	case sig.l != 0:
		m.dkimErrors = append(m.dkimErrors, maErrDkimSignatureLength)
	default:
		m.bodyHashes[bodyHashKey{cb: sig.cb, sha1: sig.a.isSha1(), l: sig.l}] = nil
		m.dkim = append(m.dkim, dkimHeader{name: name, value: value, sig: sig})
	}
}

// firstFrom is the first From address (lowercase), or "".
func (m *authMessage) firstFrom() string {
	if len(m.from) == 0 {
		return ""
	}
	return m.from[0]
}

// signedHeaders picks the fields listed in h= from the bottom up, each name continuing above the field it last
// took, and appends the DKIM-Signature field itself.
func (m *authMessage) signedHeaders(h []string, dkimName, dkimValue []byte) []rawHeader {
	type slot struct {
		name []byte
		pos  int
	}
	var last []slot
	var out []rawHeader
	for _, item := range h {
		name := []byte(item)
		idx := -1
		for i := range last {
			if equalFoldBytes(last[i].name, name) {
				idx = i
				break
			}
		}
		if idx < 0 {
			last = append(last, slot{name: name})
			idx = len(last) - 1
		}
		next := len(m.headers)
		for revPos := last[idx].pos; revPos < len(m.headers); revPos++ {
			header := m.headers[len(m.headers)-1-revPos]
			if equalFoldBytes(name, header.name) {
				out = append(out, header)
				next = revPos + 1
				break
			}
		}
		last[idx].pos = next
	}
	return append(out, rawHeader{name: dkimName, value: dkimValue})
}

// ---------------------------------------------------------------- canonicalization

func canonicalizeHeaders(headers []rawHeader, canon dkimCanon, out []byte) []byte {
	for _, header := range headers {
		if canon == canonSimple {
			out = append(out, header.name...)
			out = append(out, ':')
			out = append(out, header.value...)
			continue
		}
		for _, ch := range header.name {
			if !isASCIISpace(ch) {
				out = append(out, lowerASCII(ch))
			}
		}
		out = append(out, ':')
		out = appendRelaxedValue(out, header.value)
	}
	return out
}

// appendRelaxedValue joins the whitespace-separated words with one space; a run that is a single space is kept,
// other runs become a space only when they end in a space or tab.
func appendRelaxedValue(out, value []byte) []byte {
	rest := value
	first := true
	for {
		start := 0
		for start < len(rest) && isASCIISpace(rest[start]) {
			start++
		}
		if start == len(rest) {
			break
		}
		end := start
		for end < len(rest) && !isASCIISpace(rest[end]) {
			end++
		}
		spaces, token := rest[:start], rest[start:end]
		switch {
		case first:
			out = append(out, token...)
			first = false
		case len(spaces) == 1 && spaces[0] == ' ':
			out = append(out, rest[:end]...)
		default:
			if last := spaces[len(spaces)-1]; last == ' ' || last == '\t' {
				out = append(out, ' ')
			}
			out = append(out, token...)
		}
		rest = rest[end:]
	}
	if len(value) > 0 && value[len(value)-1] == '\n' {
		out = append(out, '\r', '\n')
	}
	return out
}

// canonicalBody is mail-auth's body canonicalization, including its handling of bare CR and LF. l > 0 limits the
// body to its first l bytes.
func canonicalBody(body []byte, canon dkimCanon, l uint64) []byte {
	if l != 0 && l < uint64(len(body)) {
		body = body[:l]
	}
	st := canonicalState{isEmpty: true}
	var out []byte
	if canon == canonRelaxed {
		out = st.writeRelaxed(body, out)
		if !st.isEmpty {
			out = append(out, '\r', '\n')
		}
	} else {
		out = st.writeSimple(body, out)
		out = append(out, '\r', '\n')
	}
	return out
}

type canonicalState struct {
	crlfSeq int
	lastCh  byte
	isEmpty bool
}

func appendCRLFs(out []byte, count int) []byte {
	for range count {
		out = append(out, '\r', '\n')
	}
	return out
}

func simpleRunEnd(chunk []byte) int {
	offset := 0
	for {
		pos := bytes.IndexAny(chunk[offset:], "\r\n")
		if pos < 0 {
			return len(chunk)
		}
		start := offset + pos
		if start+2 < len(chunk) && chunk[start] == '\r' && chunk[start+1] == '\n' &&
			chunk[start+2] != '\r' && chunk[start+2] != '\n' {
			offset = start + 2
			continue
		}
		return start
	}
}

func relaxedRunEnd(chunk []byte) int {
	offset := 0
	for {
		pos := -1
		for i := offset; i < len(chunk); i++ {
			if chunk[i] <= ' ' {
				pos = i
				break
			}
		}
		if pos < 0 {
			return len(chunk)
		}
		start := pos
		switch {
		case chunk[start] == ' ' && start != 0 && start+1 < len(chunk) && chunk[start+1] > ' ':
			offset = start + 2
		case chunk[start] == '\r' && start != 0 && start+2 < len(chunk) && chunk[start+1] == '\n' && chunk[start+2] > ' ':
			offset = start + 2
		case chunk[start] == '\t' || chunk[start] == '\n' || chunk[start] == '\r' || chunk[start] == ' ':
			return start
		default:
			offset = start + 1
		}
	}
}

func (s *canonicalState) flushBreaks(out []byte) []byte {
	if s.crlfSeq != 0 {
		out = appendCRLFs(out, s.crlfSeq)
		s.crlfSeq = 0
	}
	return out
}

func (s *canonicalState) writeSimple(chunk, out []byte) []byte {
	rest := chunk
	for len(rest) > 0 {
		end := simpleRunEnd(rest)
		run, tail := rest[:end], rest[end:]
		if len(run) > 0 {
			out = s.flushBreaks(out)
			out = append(out, run...)
			s.isEmpty = false
		}
		consumed, breaks := 0, s.crlfSeq
		for _, ch := range tail {
			if ch == '\n' {
				breaks++
			} else if ch != '\r' {
				break
			}
			consumed++
		}
		s.crlfSeq = breaks
		rest = tail[consumed:]
	}
	return out
}

func (s *canonicalState) writeRelaxed(chunk, out []byte) []byte {
	rest := chunk
	for len(rest) > 0 {
		end := relaxedRunEnd(rest)
		run, tail := rest[:end], rest[end:]
		if len(run) > 0 {
			out = s.flushBreaks(out)
			if s.lastCh == ' ' || s.lastCh == '\t' {
				out = append(out, ' ')
			}
			out = append(out, run...)
			s.isEmpty = false
			s.lastCh = run[len(run)-1]
		}
		consumed, lastCh, breaks, pending := 0, s.lastCh, s.crlfSeq, 0
		hasWsp := false
	scan:
		for _, ch := range tail {
			switch ch {
			case '\n':
				pending++
			case ' ', '\t':
				breaks += pending
				pending = 0
				hasWsp = true
			case '\r':
			default:
				break scan
			}
			consumed++
			lastCh = ch
		}
		if consumed != 0 {
			if hasWsp {
				out = appendCRLFs(out, breaks)
				s.crlfSeq = pending
				s.isEmpty = false
			} else {
				s.crlfSeq = breaks + pending
			}
			s.lastCh = lastCh
		}
		rest = tail[consumed:]
	}
	return out
}

// ---------------------------------------------------------------- b= stripping

type tagState uint8

const (
	tagStateSemicolon tagState = iota
	tagStateTag
	tagStateValue
	tagStateSignature
)

func stripTagSegment(segment []byte, terminated bool, state tagState, out []byte) (tagState, []byte) {
	if state != tagStateSemicolon {
		out = append(out, segment...)
		if terminated {
			return tagStateSemicolon, out
		}
		return state, out
	}
	tag := 0
	for tag < len(segment) && isASCIISpace(segment[tag]) {
		tag++
	}
	if tag >= len(segment) || segment[tag] != 'b' && segment[tag] != 'B' {
		out = append(out, segment...)
		if terminated || tag == len(segment) {
			return tagStateSemicolon, out
		}
		return tagStateValue, out
	}
	afterTag := segment[tag+1:]
	equals := 0
	for equals < len(afterTag) && isASCIISpace(afterTag[equals]) {
		equals++
	}
	if equals >= len(afterTag) || afterTag[equals] != '=' {
		out = append(out, segment...)
		switch {
		case terminated:
			return tagStateSemicolon, out
		case equals == len(afterTag):
			return tagStateTag, out
		}
		return tagStateValue, out
	}
	out = append(out, segment[:tag+equals+2]...)
	if terminated {
		return tagStateValue, append(out, ';')
	}
	return tagStateSignature, out
}

func stripTrailingByte(ch byte, discard bool, state *tagState, out []byte) []byte {
	if *state == tagStateSignature {
		if ch == ';' {
			out = append(out, ';')
			*state = tagStateSemicolon
		}
		return out
	}
	switch {
	case ch == '=' && *state == tagStateTag:
		out = append(out, ch)
		*state = tagStateSignature
	case (ch == 'b' || ch == 'B') && *state == tagStateSemicolon:
		out = append(out, ch)
		*state = tagStateTag
	case ch == ';':
		out = append(out, ch)
		*state = tagStateSemicolon
	case discard:
	default:
		out = append(out, ch)
		if !isASCIISpace(ch) {
			*state = tagStateValue
		}
	}
	return out
}

// stripSignature empties the b= value of a DKIM-Signature field value.
func stripSignature(value []byte) []byte {
	out := make([]byte, 0, len(value))
	if len(value) == 0 {
		return out
	}
	split := 0
	if len(value) > 1 {
		split = len(value) - 2
	}
	head, tail := value[:split], value[split:]
	state := tagStateSemicolon
	rest := head
	for {
		i := bytes.IndexByte(rest, ';')
		if i < 0 {
			state, out = stripTagSegment(rest, false, state, out)
			break
		}
		state, out = stripTagSegment(rest[:i+1], true, state, out)
		rest = rest[i+1:]
	}
	switch len(tail) {
	case 2:
		out = stripTrailingByte(tail[0], tail[0] == '\r', &state, out)
		out = stripTrailingByte(tail[1], tail[1] == '\n', &state, out)
	case 1:
		out = stripTrailingByte(tail[0], tail[0] == '\n', &state, out)
	}
	return out
}

// ---------------------------------------------------------------- verify_dkim

// dkimResultKind is mail-auth's `DkimResult` variant.
type dkimResultKind uint8

const (
	dkimPass dkimResultKind = iota
	dkimNeutral
	dkimFail
	dkimPermError
	dkimTempError
)

type dkimOutput struct {
	result dkimResultKind
	err    maErr
	sig    *dkimSignature
}

func dnsErrorOutput(err error, sig *dkimSignature) dkimOutput {
	kind := errKind(err)
	if kind == maErrDNSResolver {
		return dkimOutput{result: dkimTempError, err: kind, sig: sig}
	}
	return dkimOutput{result: dkimPermError, err: kind, sig: sig}
}

// verifyDkim checks every DKIM-Signature field: malformed ones first (neutral), then the others in message order.
func (a *Authenticator) verifyDkim(ctx context.Context, m *authMessage, now uint64) []dkimOutput {
	var outputs []dkimOutput
	for _, kind := range m.dkimErrors {
		outputs = append(outputs, dkimOutput{result: dkimNeutral, err: kind})
	}
	for _, header := range m.dkim {
		sig := header.sig
		if !(sig.x == 0 || sig.x > sig.t && sig.x > now) {
			outputs = append(outputs, dkimOutput{result: dkimNeutral, err: maErrDkimSignatureExpired, sig: sig})
			continue
		}
		bh := m.bodyHashes[bodyHashKey{cb: sig.cb, sha1: sig.a.isSha1(), l: sig.l}]
		if !bytes.Equal(bh, sig.bh) {
			outputs = append(outputs, dkimOutput{result: dkimNeutral, err: maErrDkimFailedBodyHashMatch, sig: sig})
			continue
		}
		key, err := a.lookupDomainKey(ctx, sig.s+"._domainkey."+sig.d+".")
		if err != nil {
			outputs = append(outputs, dnsErrorOutput(err, sig))
			continue
		}
		if !sig.validateAuid(key) {
			outputs = append(outputs, dkimOutput{result: dkimFail, err: maErrDkimFailedAuidMatch, sig: sig})
			continue
		}
		data := canonicalizeHeaders(m.signedHeaders(sig.h, header.name, stripSignature(header.value)), sig.ch, nil)
		if err := key.verify(data, sig.b, sig.a); err != nil {
			outputs = append(outputs, dkimOutput{result: dkimFail, err: errKind(err), sig: sig})
			continue
		}
		if sig.atps != nil && m.fromDomainIs(*sig.atps) {
			queryDomain := sig.d
			if sig.atpshSha256 {
				sum := sha256.Sum256([]byte(sig.d))
				queryDomain = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
			} else if sig.atpshSha1 {
				sum := sha1.Sum([]byte(sig.d))
				queryDomain = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
			}
			if _, err := a.lookupTxt(ctx, queryDomain+"._atps."+*sig.atps+".", txtAtps); err != nil {
				outputs = append(outputs, dnsErrorOutput(err, sig))
			} else {
				outputs = append(outputs, dkimOutput{result: dkimPass, sig: sig})
			}
			continue
		}
		outputs = append(outputs, dkimOutput{result: dkimPass, sig: sig})
	}
	return outputs
}

func (m *authMessage) fromDomainIs(domain string) bool {
	for _, from := range m.from {
		if at := strings.LastIndexByte(from, '@'); at >= 0 && from[at+1:] == domain {
			return true
		}
	}
	return false
}

func (s *dkimSignature) validateAuid(key *domainKey) bool {
	if s.i == "" {
		return true
	}
	auidDomain := ""
	if _, after, ok := strings.Cut(s.i, "@"); ok {
		auidDomain = after
	}
	if len(auidDomain) < len(s.d) {
		return false
	}
	parent, suffix := auidDomain[:len(auidDomain)-len(s.d)], auidDomain[len(auidDomain)-len(s.d):]
	if !equalFoldASCII(suffix, s.d) {
		return false
	}
	return parent == "" || key.flags&dkimFlagMatchDomain == 0 && strings.HasSuffix(parent, ".")
}

func unixNow() uint64 { return uint64(time.Now().Unix()) }
