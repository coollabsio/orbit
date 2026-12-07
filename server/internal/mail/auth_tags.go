package mail

// The tag=value parsing helpers of mail-auth 0.13.3, shared by the SPF, DKIM and DMARC record
// parsers. They keep mail-auth's quirks: the parsers in auth_spf.go, auth_dkim.go and auth_dmarc.go must accept and
// reject exactly what mail-auth does, because the verdicts depend on it.

import (
	"strings"
	"unicode/utf8"
)

// maErr is one variant of mail-auth's `Error` (DNS, DKIM and crypto errors flattened). Orbit only keeps verdicts, so
// the variants matter for how they map to results, not for their text.
type maErr int

const (
	maErrParse maErr = iota + 1
	maErrMissingParameters
	maErrNoHeadersFound
	maErrBase64
	maErrNotAligned
	maErrIo // a TXT answer of another record kind (mail-auth's "Invalid record type" I/O error)
	maErrCryptoFailed
	maErrCryptoIncompatible
	maErrCryptoLibrary
	maErrDNSResolver
	maErrDNSNXDomain // RecordNotFound(NXDomain)
	maErrDNSNoData   // RecordNotFound(any other response code)
	maErrDNSInvalidRecordType
	maErrDkimUnsupportedVersion
	maErrDkimUnsupportedAlgorithm
	maErrDkimUnsupportedCanonicalization
	maErrDkimUnsupportedKeyType
	maErrDkimFailedBodyHashMatch
	maErrDkimFailedAuidMatch
	maErrDkimRevokedPublicKey
	maErrDkimSignatureExpired
	maErrDkimSignatureLength
)

func (e maErr) Error() string {
	switch e {
	case maErrParse:
		return "Parse error"
	case maErrMissingParameters:
		return "Missing parameters"
	case maErrNoHeadersFound:
		return "No headers found"
	case maErrBase64:
		return "Base64 encode or decode error."
	case maErrNotAligned:
		return "Policy not aligned"
	case maErrIo:
		return "I/O error: Invalid record type"
	case maErrCryptoFailed:
		return "Signature verification failed"
	case maErrCryptoIncompatible:
		return "Incompatible algorithms used in signature and DKIM DNS record"
	case maErrCryptoLibrary:
		return "Cryptography layer error"
	case maErrDNSResolver:
		return "DNS resolution error"
	case maErrDNSNXDomain, maErrDNSNoData:
		return "DNS record not found"
	case maErrDNSInvalidRecordType:
		return "Invalid record"
	default:
		return "DKIM error"
	}
}

func (e maErr) isDkim() bool { return e >= maErrDkimUnsupportedVersion }

func (e maErr) isNotFound() bool { return e == maErrDNSNXDomain || e == maErrDNSNoData }

// errKind returns the maErr behind err (resolver errors of the network layer are maErrDNSResolver).
func errKind(err error) maErr {
	if kind, ok := err.(maErr); ok {
		return kind
	}
	return maErrDNSResolver
}

// tagKey packs up to eight lowercase letters like mail-auth's `key()` does (first letter in the lowest byte).
func tagKey(name string) uint64 {
	var key uint64
	for i := 0; i < len(name); i++ {
		key |= uint64(name[i]) << (8 * i)
	}
	return key
}

const tagPoison = ^uint64(0)

func isASCIISpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\x0c'
}

func isASCIIAlnum(ch byte) bool {
	return ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

func lowerASCII(ch byte) byte {
	if ch >= 'A' && ch <= 'Z' {
		return ch + 32
	}
	return ch
}

// equalFoldASCII is an ASCII case-insensitive comparison.
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func hexValue(ch byte) int {
	switch {
	case ch >= '0' && ch <= '9':
		return int(ch - '0')
	case ch >= 'a' && ch <= 'f':
		return int(ch-'a') + 10
	case ch >= 'A' && ch <= 'F':
		return int(ch-'A') + 10
	}
	return -1
}

func isHexDigit(ch byte) bool { return hexValue(ch) >= 0 }

// lossyString is a lossy UTF-8 conversion (each invalid byte run becomes U+FFFD).
func lossyString(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

// lowerString is a full Unicode lower-casing (ASCII fast path, Unicode otherwise).
func lowerString(s string) string { return strings.ToLower(s) }

// tagIter is the byte iterator the mail-auth parsers advance (`slice::Iter<u8>`).
type tagIter struct{ b []byte }

func (t *tagIter) next() (byte, bool) {
	if len(t.b) == 0 {
		return 0, false
	}
	ch := t.b[0]
	t.b = t.b[1:]
	return ch, true
}

// key reads a tag name up to `=`. `;` starts over; any other non-letter poisons the key.
func (t *tagIter) key() (uint64, bool) {
	var key uint64
	shift := 0
	for {
		ch, ok := t.next()
		if !ok {
			return 0, false
		}
		switch {
		case ch >= 'a' && ch <= 'z' && shift < 64:
			key |= uint64(ch) << shift
			shift += 8
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
		case ch == '=':
			return key, true
		case ch >= 'A' && ch <= 'Z' && shift < 64:
			key |= uint64(ch-'A'+'a') << shift
			shift += 8
		case ch == ';':
			key = 0
		default:
			key = tagPoison
			shift = 64
		}
	}
}

func (t *tagIter) value() uint64 {
	var value uint64
	shift := 0
	for {
		ch, ok := t.next()
		if !ok {
			return value
		}
		switch {
		case (ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9') && shift < 64:
			value |= uint64(ch) << shift
			shift += 8
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
		case ch >= 'A' && ch <= 'Z' && shift < 64:
			value |= uint64(ch-'A'+'a') << shift
			shift += 8
		case ch == ';':
			return value
		default:
			value = tagPoison
			shift = 64
		}
	}
}

// matchBytes consumes `want` case-insensitively, skipping whitespace; on a mismatch the bytes read stay consumed.
func (t *tagIter) matchBytes(want string) bool {
	for i := 0; i < len(want); i++ {
		for {
			ch, ok := t.next()
			if !ok {
				return false
			}
			if isASCIISpace(ch) {
				continue
			}
			if lowerASCII(ch) != lowerASCII(want[i]) {
				return false
			}
			break
		}
	}
	return true
}

func splitTagValue(b []byte) ([]byte, []byte) {
	for i, ch := range b {
		if ch == ';' {
			return b[:i], b[i+1:]
		}
	}
	return b, nil
}

// text reads the value up to `;` without whitespace, lowercased when toLower.
func (t *tagIter) text(toLower bool) string {
	value, tail := splitTagValue(t.b)
	t.b = tail
	out := make([]byte, 0, len(value))
	hasHigh := false
	for _, ch := range value {
		switch {
		case isASCIISpace(ch):
		case toLower && ch >= 'A' && ch <= 'Z':
			out = append(out, ch+32)
		default:
			if ch >= 0x7f {
				hasHigh = true
			}
			out = append(out, ch)
		}
	}
	if toLower && hasHigh {
		return lowerString(lossyString(out))
	}
	return lossyString(out)
}

func isQPStop(ch byte) bool { return ch == '=' || ch == ';' || isASCIISpace(ch) }

// textQP reads a quoted-printable value (`=XX`) up to `;`, without whitespace.
func (t *tagIter) textQP(toLower bool) string {
	var tag []byte
	rest := t.b
outer:
	for {
		pos := -1
		for i, ch := range rest {
			if isQPStop(ch) {
				pos = i
				break
			}
		}
		if pos < 0 {
			tag = append(tag, rest...)
			rest = nil
			break
		}
		tag = append(tag, rest[:pos]...)
		ch := rest[pos]
		next := rest[pos+1:]
		if ch == ';' {
			rest = next
			break
		} else if ch == '=' {
			var hex1 byte
			for len(next) > 0 {
				c := next[0]
				next = next[1:]
				if isHexDigit(c) {
					if hex1 != 0 {
						tag = append(tag, byte(hexValue(hex1)<<4|hexValue(c)))
						break
					}
					hex1 = c
				} else if c == ';' {
					rest = next
					break outer
				} else if !isASCIISpace(c) {
					break
				}
			}
		}
		rest = next
	}
	t.b = rest
	if !toLower {
		return lossyString(tag)
	}
	return lowerString(lossyString(tag))
}

// skipThroughSemicolon is `headers_qp` and `ignore` for values Orbit does not use: both stop after the first `;`.
func (t *tagIter) skipThroughSemicolon() {
	_, t.b = splitTagValue(t.b)
}

// number reads digits up to `;`; any other non-space byte ends it with no value (that byte is consumed).
func (t *tagIter) number() (uint64, bool) {
	var num uint64
	hasDigits := false
	for {
		ch, ok := t.next()
		if !ok || ch == ';' {
			break
		}
		if ch >= '0' && ch <= '9' {
			num = satMulAdd(num, uint64(ch-'0'))
			hasDigits = true
		} else if !isASCIISpace(ch) {
			return 0, false
		}
	}
	return num, hasDigits
}

func satMulAdd(num, digit uint64) uint64 {
	if num > (^uint64(0)-digit)/10 {
		return ^uint64(0)
	}
	return num*10 + digit
}

// tagItem strips the whitespace of one `:`-separated item; ok is false for an empty item.
func tagItem(item []byte) ([]byte, bool) {
	out := make([]byte, 0, len(item))
	for _, ch := range item {
		if !isASCIISpace(ch) {
			out = append(out, ch)
		}
	}
	return out, len(out) > 0
}

// items reads a `:`-separated list up to `;`.
func (t *tagIter) items() []string {
	value, tail := splitTagValue(t.b)
	t.b = tail
	if len(value) == 0 {
		return nil
	}
	var items []string
	for _, raw := range splitBytes(value, ':') {
		if item, ok := tagItem(raw); ok {
			items = append(items, lossyString(item))
		}
	}
	return items
}

func (t *tagIter) flags(parse func([]byte) uint64) uint64 {
	value, tail := splitTagValue(t.b)
	t.b = tail
	var flags uint64
	for _, raw := range splitBytes(value, ':') {
		if item, ok := tagItem(raw); ok {
			flags |= parse(item)
		}
	}
	return flags
}

func splitBytes(b []byte, sep byte) [][]byte {
	var parts [][]byte
	start := 0
	for i, ch := range b {
		if ch == sep {
			parts = append(parts, b[start:i])
			start = i + 1
		}
	}
	return append(parts, b[start:])
}

// base64 decodes up to `;` like mail-parser's `base64_decode_slice`; an invalid byte skips the whole value.
func (t *tagIter) base64() ([]byte, bool) {
	var (
		chunk     uint32
		byteCount int
		buf       []byte
	)
	flush := func() {
		switch byteCount {
		case 2:
			buf = append(buf, byte(chunk>>4))
		case 3:
			buf = append(buf, byte(chunk>>10), byte(chunk>>2))
		}
		byteCount = 0
	}
	for i, ch := range t.b {
		if v := base64Value(ch); v >= 0 {
			chunk = chunk<<6 | uint32(v)
			byteCount = (byteCount + 1) & 3
			if byteCount == 0 {
				buf = append(buf, byte(chunk>>16), byte(chunk>>8), byte(chunk))
			}
			continue
		}
		switch ch {
		case '=':
			flush()
		case ' ', '\t', '\r', '\n':
		case ';':
			flush()
			t.b = t.b[i+1:]
			return buf, true
		default:
			t.skipThroughSemicolon()
			return nil, false
		}
	}
	flush()
	t.b = nil
	return buf, true
}

func base64Value(ch byte) int {
	switch {
	case ch >= 'A' && ch <= 'Z':
		return int(ch - 'A')
	case ch >= 'a' && ch <= 'z':
		return int(ch-'a') + 26
	case ch >= '0' && ch <= '9':
		return int(ch-'0') + 52
	case ch == '+':
		return 62
	case ch == '/':
		return 63
	}
	return -1
}

// seekTagEnd skips whitespace up to `;` (true) or the end (true); any other byte is false.
func (t *tagIter) seekTagEnd() bool {
	for {
		ch, ok := t.next()
		if !ok || ch == ';' {
			return true
		}
		if !isASCIISpace(ch) {
			return false
		}
	}
}

func (t *tagIter) nextSkipWhitespaces() (byte, bool) {
	for {
		ch, ok := t.next()
		if !ok {
			return 0, false
		}
		if !isASCIISpace(ch) {
			return ch, true
		}
	}
}

func equalFoldBytes(a, b []byte) bool { return equalFoldASCII(string(a), string(b)) }
