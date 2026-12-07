package smtp

// The request parser of smtp-proto 0.2.5, which the SMTP session
// uses for each complete command line. It keeps that parser's exact rules, quirks included (a CR is skipped almost
// anywhere, a ninth letter of a command word ends the word, a saturated SIZE restarts at the next digit), because
// they decide which reply a client gets. Function names follow smtp-proto.

import (
	"strings"
	"unicode/utf8"
)

type reqKind uint8

const (
	reqEhlo reqKind = iota
	reqLhlo
	reqHelo
	reqMail
	reqRcpt
	reqBdat
	reqAuth
	reqNoop
	reqVrfy
	reqExpn
	reqHelp
	reqEtrn
	reqAtrn
	reqBurl
	reqStartTls
	reqData
	reqRset
	reqQuit
)

// request is smtp-proto's Request. Only the fields of its kind are set.
type request struct {
	kind reqKind
	// host of EHLO/LHLO/HELO; value of NOOP/VRFY/EXPN/HELP; name of ETRN; uri of BURL; initial response of AUTH.
	value     string
	domains   []string
	chunkSize uint64
	isLast    bool
	mechanism uint64
	mail      mailFrom
	rcpt      rcptTo
}

type mailFrom struct {
	address    string
	flags      uint64
	size       uint64
	transID    *string
	by         int64
	envID      *string
	solicit    *string
	mtrk       *mtrk
	auth       *string
	holdFor    uint64
	holdUntil  uint64
	mtPriority int64
}

type mtrk struct {
	certifier string
	timeout   uint64
}

type rcptTo struct {
	address string
	orcpt   *string
	rrvs    int64
	flags   uint64
}

const (
	mailBody7bit       uint64 = 1 << 0
	mailBody8bitmime   uint64 = 1 << 1
	mailBodyBinarymime uint64 = 1 << 2
	mailRetFull        uint64 = 1 << 3
	mailRetHdrs        uint64 = 1 << 4
	mailSmtputf8       uint64 = 1 << 5
	mailRequiretls     uint64 = 1 << 6
	mailConperm        uint64 = 1 << 7
	mailByNotify       uint64 = 1 << 8
	mailByReturn       uint64 = 1 << 9
	mailByTrace        uint64 = 1 << 10

	rcptNotifySuccess     uint64 = 1 << 0
	rcptNotifyFailure     uint64 = 1 << 1
	rcptNotifyDelay       uint64 = 1 << 2
	rcptNotifyNever       uint64 = 1 << 3
	rcptConneg            uint64 = 1 << 4
	rcptRrvsReject        uint64 = 1 << 5
	rcptRrvsContinue      uint64 = 1 << 6
	maxAddressLen                = 256
	maxDomainLen                 = 255
	maxFutureRelease             = 999_999_999
	maxExactSizeDigits           = 19 // usize::MAX.ilog10()
	maxExactIntegerDigits        = 18 // i64::MAX.ilog10()
	sizeMax               uint64 = 1<<64 - 1
	intMax                int64  = 1<<63 - 1
)

type protoErrKind uint8

const (
	errNeedsMoreData protoErrKind = iota
	errUnknownCommand
	errInvalidSenderAddress
	errInvalidRecipientAddress
	errSyntaxError
	errInvalidParameter
	errUnsupportedParameter
)

// protoError is smtp-proto's Error; text is the syntax of SyntaxError or the param of the parameter errors.
type protoError struct {
	kind protoErrKind
	text string
}

func (e *protoError) Error() string { return e.text }

var errNeedMore = &protoError{kind: errNeedsMoreData}

func syntaxErr(s string) *protoError { return &protoError{kind: errSyntaxError, text: s} }
func invalidParam(s string) *protoError {
	return &protoError{kind: errInvalidParameter, text: s}
}

// token64 and token128 are smtp-proto's hashed tokens: the bytes of the word, little-endian.
func token64(s string) uint64 {
	var v uint64
	for i := 0; i < len(s); i++ {
		v |= uint64(s[i]) << (8 * i)
	}
	return v
}

type tok128 struct{ lo, hi uint64 }

func token128(s string) tok128 {
	var t tok128
	for i := 0; i < len(s); i++ {
		if i < 8 {
			t.lo |= uint64(s[i]) << (8 * i)
		} else {
			t.hi |= uint64(s[i]) << (8 * (i - 8))
		}
	}
	return t
}

var (
	tEHLO     = token64("EHLO")
	tHELO     = token64("HELO")
	tLHLO     = token64("LHLO")
	tMAIL     = token64("MAIL")
	tRCPT     = token64("RCPT")
	tDATA     = token64("DATA")
	tBDAT     = token64("BDAT")
	tRSET     = token64("RSET")
	tVRFY     = token64("VRFY")
	tEXPN     = token64("EXPN")
	tHELP     = token64("HELP")
	tNOOP     = token64("NOOP")
	tQUIT     = token64("QUIT")
	tETRN     = token64("ETRN")
	tATRN     = token64("ATRN")
	tBURL     = token64("BURL")
	tSTARTTLS = token64("STARTTLS")
	tAUTH     = token64("AUTH")
	tFROM     = token64("FROM")
	tTO       = token64("TO")
	tLAST     = token64("LAST")
	tN        = token64("N")
	tNT       = token64("NT")
	tC        = token64("C")
	tR        = token64("R")
	tRT       = token64("RT")
	tFULL     = token64("FULL")
	tHDRS     = token64("HDRS")
	tRFC822   = token64("RFC822")

	tBODY        = token128("BODY")
	t7BIT        = token128("7BIT")
	t8BITMIME    = token128("8BITMIME")
	tBINARYMIME  = token128("BINARYMIME")
	tSIZE        = token128("SIZE")
	tTRANSID     = token128("TRANSID")
	tBY          = token128("BY")
	tNOTIFY      = token128("NOTIFY")
	tORCPT       = token128("ORCPT")
	tRET         = token128("RET")
	tENVID       = token128("ENVID")
	tNEVER       = token128("NEVER")
	tSUCCESS     = token128("SUCCESS")
	tFAILURE     = token128("FAILURE")
	tDELAY       = token128("DELAY")
	tSOLICIT     = token128("SOLICIT")
	tMTRK        = token128("MTRK")
	tAUTH_       = token128("AUTH")
	tHOLDFOR     = token128("HOLDFOR")
	tHOLDUNTIL   = token128("HOLDUNTIL")
	tSMTPUTF8    = token128("SMTPUTF8")
	tCONPERM     = token128("CONPERM")
	tCONNEG      = token128("CONNEG")
	tMT_PRIORITY = token128("MT-PRIORITY")
	tRRVS        = token128("RRVS")
	tREQUIRETLS  = token128("REQUIRETLS")
)

// authMechanisms is smtp-proto's mechanism table: the hashed first 16 characters, the rest, and the flag.
var authMechanisms = []struct {
	head     tok128
	trailing string
	flag     uint64
}{
	{token128("9798-M-DSA-SHA1"), "", 1 << 7},
	{token128("9798-M-ECDSA-SHA"), "1", 1 << 8},
	{token128("9798-M-RSA-SHA1-"), "ENC", 1 << 9},
	{token128("9798-U-DSA-SHA1"), "", 1 << 10},
	{token128("9798-U-ECDSA-SHA"), "1", 1 << 11},
	{token128("9798-U-RSA-SHA1-"), "ENC", 1 << 12},
	{token128("ANONYMOUS"), "", 1 << 41},
	{token128("CRAM-MD5"), "", 1 << 37},
	{token128("DIGEST-MD5"), "", 1 << 38},
	{token128("EAP-AES128"), "", 1 << 13},
	{token128("EAP-AES128-PLUS"), "", 1 << 14},
	{token128("ECDH-X25519-CHAL"), "LENGE", 1 << 15},
	{token128("ECDSA-NIST256P-C"), "HALLENGE", 1 << 16},
	{token128("EXTERNAL"), "", 1 << 17},
	{token128("GS2-KRB5"), "", 1 << 18},
	{token128("GS2-KRB5-PLUS"), "", 1 << 19},
	{token128("GSS-SPNEGO"), "", 1 << 20},
	{token128("GSSAPI"), "", 1 << 21},
	{token128("KERBEROS-V4"), "", 1 << 22},
	{token128("KERBEROS-V5"), "", 1 << 23},
	{token128("LOGIN"), "", 1 << 39},
	{token128("NMAS-SAMBA-AUTH"), "", 1 << 24},
	{token128("NMAS-AUTHEN"), "", 1 << 25},
	{token128("NMAS-LOGIN"), "", 1 << 26},
	{token128("NTLM"), "", 1 << 27},
	{token128("OAUTH10A"), "", 1 << 28},
	{token128("OAUTHBEARER"), "", 1 << 4},
	{token128("OPENID20"), "", 1 << 29},
	{token128("OTP"), "", 1 << 30},
	{token128("PLAIN"), "", 1 << 40},
	{token128("SAML20"), "", 1 << 31},
	{token128("SCRAM-SHA-1"), "", 1 << 3},
	{token128("SCRAM-SHA-1-PLUS"), "", 1 << 2},
	{token128("SCRAM-SHA-256"), "", 1 << 1},
	{token128("SCRAM-SHA-256-PL"), "US", 1 << 0},
	{token128("SECURID"), "", 1 << 32},
	{token128("SKEY"), "", 1 << 33},
	{token128("SPNEGO"), "", 1 << 34},
	{token128("SPNEGO-PLUS"), "", 1 << 35},
	{token128("SXOVER-PLUS"), "", 1 << 36},
	{token128("XOAUTH"), "", 1 << 5},
	{token128("XOAUTH2"), "", 1 << 6},
}

var tokenUpper = func() (t [256]byte) {
	for i := range t {
		c := byte(i)
		switch {
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
			t[i] = c
		case c >= 'a' && c <= 'z':
			t[i] = c - 'a' + 'A'
		}
	}
	return
}()

var atext = func() (t [256]bool) {
	for i := range t {
		c := byte(i)
		t[i] = c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			strings.IndexByte("!#$%&'*+-/=?^_`{|}~", c) >= 0 || c >= 0x7f
	}
	return
}()

// isASCIIWhitespace is ASCII white space (no vertical tab).
func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\x0c' || c == '\r'
}

// parser is smtp-proto's Rfc5321Parser over one line: the bytes from pos on are the iterator's rest.
type parser struct {
	b    []byte
	pos  int
	stop byte
}

// zeroCopy is smtp-proto's MaybeZeroCopy: the text collected so far and where the uncollected bytes start.
type zeroCopy struct {
	start int
	data  string
}

func (p *parser) startZeroCopy() zeroCopy { return zeroCopy{start: p.pos} }

// extraBeforeCurrent is the bytes since the last flush, without the byte just read.
func (p *parser) extraBeforeCurrent(z *zeroCopy) []byte { return p.b[z.start : p.pos-1] }

func (p *parser) lenExcludingCurrent(z *zeroCopy) int {
	return len(z.data) + len(p.extraBeforeCurrent(z))
}

func (p *parser) firstExcludingCurrent(z *zeroCopy) (byte, bool) {
	if z.data != "" {
		return z.data[0], true
	}
	if extra := p.extraBeforeCurrent(z); len(extra) > 0 {
		return extra[0], true
	}
	return 0, false
}

func (p *parser) dropExtra(z *zeroCopy) { z.start = p.pos }

func (p *parser) flushExcludingCurrent(z *zeroCopy) {
	extra := p.extraBeforeCurrent(z)
	p.dropExtra(z)
	if len(extra) > 0 {
		z.data += lossyUTF8(extra)
	}
}

// scanTo finds the first byte of the rest that match accepts, as split_at_index and preceding_byte do: it returns
// the byte (ok false at the end), moves past it, and gives the byte before it when one was skipped.
func (p *parser) scanTo(match func(byte) bool) (found byte, ok bool, prev byte, hasPrev bool) {
	rest := p.b[p.pos:]
	idx := -1
	for i, c := range rest {
		if match(c) {
			idx = i
			break
		}
	}
	if idx < 0 {
		if len(rest) >= 2 {
			prev, hasPrev = rest[len(rest)-2], true
		}
		p.pos = len(p.b)
		return 0, false, prev, hasPrev
	}
	if idx >= 1 {
		prev, hasPrev = rest[idx-1], true
	}
	p.pos += idx + 1
	return rest[idx], true, prev, hasPrev
}

func any4(a, b, c, d byte) func(byte) bool {
	return func(x byte) bool { return x == a || x == b || x == c || x == d }
}

func (p *parser) hashedValue() (uint64, error) {
	var value uint64
	shift := 0
	for p.pos < len(p.b) {
		ch := p.b[p.pos]
		p.pos++
		if token := tokenUpper[ch]; token != 0 && shift < 64 {
			value |= uint64(token) << shift
			shift += 8
		} else if ch != '\r' && (ch != ' ' || value != 0) {
			p.stop = ch
			return value, nil
		}
	}
	return 0, errNeedMore
}

func (p *parser) hashedValueLong() (tok128, error) {
	var t tok128
	shift := 0
	for p.pos < len(p.b) {
		ch := p.b[p.pos]
		p.pos++
		if token := tokenUpper[ch]; token != 0 && shift < 128 {
			if shift < 64 {
				t.lo |= uint64(token) << shift
			} else {
				t.hi |= uint64(token) << (shift - 64)
			}
			shift += 8
		} else if ch != '\r' && (ch != ' ' || t != (tok128{})) {
			p.stop = ch
			return t, nil
		}
	}
	return tok128{}, errNeedMore
}

// address returns the address and whether it is valid (false: none).
func (p *parser) address() (string, bool, error) {
	value := p.startZeroCopy()
	var lastCh byte
	inQuote := false
	atCount, lpLen := 0, 0
	valid := func(s string) bool {
		return len(s) == 0 || len(s) <= maxAddressLen && atCount == 1 && lpLen > 0
	}
	for {
		var ch byte
		var ok, hasPrev bool
		var prev byte
		if inQuote {
			ch, ok, prev, hasPrev = p.scanTo(any4('\n', '"', '\\', '\r'))
		} else {
			ch, ok, prev, hasPrev = p.scanTo(func(c byte) bool { return !atext[c] })
		}
		if hasPrev {
			lastCh = prev
		}
		if !ok {
			return "", false, errNeedMore
		}
		switch {
		case ch == '.' && !inQuote:
			if lastCh == '.' || lastCh == '@' || p.lenExcludingCurrent(&value) == 0 {
				p.stop = ch
				return "", false, nil
			}
		case ch == '@' && !inQuote:
			atCount++
			lpLen = p.lenExcludingCurrent(&value)
		case ch == '>' && !inQuote:
			p.stop = ch
			p.flushExcludingCurrent(&value)
			v := value.data
			switch n := len(v); {
			case n >= 1 && n <= maxAddressLen && atCount == 1 && lpLen > 0:
				return v, true, nil
			case n == 10 && atCount == 0 && strings.EqualFold(v, "postmaster"):
				return "", true, nil
			case n == 0:
				return "", true, nil
			default:
				return "", false, nil
			}
		case ch == '\r':
			p.flushExcludingCurrent(&value)
		case ch == ':' && !inQuote && p.firstIs(&value, '@'):
			// Remove the source route.
			value = p.startZeroCopy()
			atCount, lpLen = 0, 0
		case ch == ',' && !inQuote && p.firstIs(&value, '@'):
		case ch == ' ' && !inQuote:
			p.flushExcludingCurrent(&value)
			if value.data != "" {
				p.stop = ' '
				v := value.data
				if valid(v) {
					return v, true, nil
				}
				return "", false, nil
			}
		case ch == '\n':
			p.stop = '\n'
			p.flushExcludingCurrent(&value)
			v := value.data
			if valid(v) {
				return v, true, nil
			}
			return "", false, nil
		case ch == '"' && (!inQuote || lastCh != '\\'):
			inQuote = !inQuote
			p.flushExcludingCurrent(&value)
		case ch == '\\' && inQuote:
			if lastCh != '\\' {
				p.flushExcludingCurrent(&value)
			} else {
				// Escaped backslash.
				lastCh = 0
				continue
			}
		case inQuote:
		default:
			p.stop = ch
			return "", false, nil
		}
		lastCh = ch
	}
}

func (p *parser) firstIs(z *zeroCopy, c byte) bool {
	first, ok := p.firstExcludingCurrent(z)
	return ok && first == c
}

func (p *parser) string_() (string, error) {
	inQuote := false
	value := p.startZeroCopy()
	var lastCh byte
	for {
		var ch, prev byte
		var ok, hasPrev bool
		if inQuote {
			ch, ok, prev, hasPrev = p.scanTo(any4('\n', '"', '\\', '\r'))
		} else {
			ch, ok, prev, hasPrev = p.scanTo(any4('\n', ' ', '"', '\r'))
		}
		if hasPrev {
			lastCh = prev
		}
		if !ok {
			return "", errNeedMore
		}
		switch {
		case ch == ' ' && !inQuote:
			p.flushExcludingCurrent(&value)
			if value.data != "" {
				p.stop = ' '
				return value.data, nil
			}
		case ch == '\n':
			p.flushExcludingCurrent(&value)
			p.stop = '\n'
			return value.data, nil
		case ch == '"' && (!inQuote || lastCh != '\\'):
			inQuote = !inQuote
			p.flushExcludingCurrent(&value)
		case ch == '\\' && inQuote:
			if lastCh != '\\' {
				p.flushExcludingCurrent(&value)
			} else {
				lastCh = 0
				continue
			}
		case ch == '\r':
			p.flushExcludingCurrent(&value)
		}
		lastCh = ch
	}
}

func (p *parser) text() (string, error) {
	value := p.startZeroCopy()
	for {
		ch, ok, _, _ := p.scanTo(func(c byte) bool { return c == '\n' || c == ' ' || c == '\r' })
		if !ok {
			return "", errNeedMore
		}
		p.flushExcludingCurrent(&value)
		if ch != '\r' {
			p.stop = ch
			return value.data, nil
		}
	}
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func (p *parser) xtext() (string, error) {
	value := p.startZeroCopy()
	for {
		ch, ok, _, _ := p.scanTo(any4('\n', ' ', '+', '\r'))
		if !ok {
			return "", errNeedMore
		}
		switch ch {
		case '\n', ' ':
			p.flushExcludingCurrent(&value)
			p.stop = ch
			return value.data, nil
		case '+':
			p.flushExcludingCurrent(&value)
			var hex1 byte
			haveHex1 := false
			for p.pos < len(p.b) {
				c := p.b[p.pos]
				p.pos++
				if digit, isHex := hexDigit(c); isHex {
					if haveHex1 {
						// char::from(u8): a Latin-1 code point.
						value.data += string(rune(hex1<<4 | digit))
						break
					}
					hex1, haveHex1 = digit, true
				} else if c == '\n' {
					p.stop = '\n'
					return value.data, nil
				} else {
					break
				}
			}
			p.dropExtra(&value)
		case '\r':
			p.flushExcludingCurrent(&value)
		}
	}
}

func (p *parser) seekChar(stop byte) (string, error) {
	value := p.startZeroCopy()
	for {
		ch, ok, _, _ := p.scanTo(any4('\n', ' ', '\r', stop))
		if !ok {
			return "", errNeedMore
		}
		switch {
		case ch == '\n':
			p.flushExcludingCurrent(&value)
			p.stop = '\n'
			return value.data, nil
		case ch == ' ':
			p.flushExcludingCurrent(&value)
			if value.data != "" {
				p.stop = ' '
				return value.data, nil
			}
		case ch == '\r':
			p.flushExcludingCurrent(&value)
		case ch == stop:
			p.flushExcludingCurrent(&value)
			p.stop = ch
			return value.data, nil
		}
	}
}

func (p *parser) seekLF() error {
	if p.stop == '\n' {
		return nil
	}
	for p.pos < len(p.b) {
		c := p.b[p.pos]
		p.pos++
		if c == '\n' {
			return nil
		}
	}
	return errNeedMore
}

func (p *parser) nextChar() (byte, error) {
	for p.pos < len(p.b) {
		c := p.b[p.pos]
		p.pos++
		if c != ' ' && c != '\r' {
			p.stop = c
			return c, nil
		}
	}
	return 0, errNeedMore
}

func satMulAdd(v uint64, d byte) uint64 {
	if v > (sizeMax-uint64(d))/10 {
		return sizeMax
	}
	return v*10 + uint64(d)
}

func (p *parser) size() (uint64, error) {
	var value uint64
	digits := 0
	for p.pos < len(p.b) {
		ch := p.b[p.pos]
		p.pos++
		if digit := ch - '0'; digit < 10 {
			if digits == maxExactSizeDigits {
				return p.sizeSaturating(value, digit)
			}
			value = value*10 + uint64(digit)
			digits++
		} else if ch != '\r' && (ch != ' ' || digits != 0) {
			p.stop = ch
			if digits != 0 {
				return value, nil
			}
			return sizeMax, nil
		}
	}
	return 0, errNeedMore
}

func (p *parser) sizeSaturating(value uint64, digit byte) (uint64, error) {
	value = satMulAdd(value, digit)
	for p.pos < len(p.b) {
		ch := p.b[p.pos]
		p.pos++
		switch {
		case ch >= '0' && ch <= '9':
			if value != sizeMax {
				value = satMulAdd(value, ch-'0')
			} else {
				value = uint64(ch - '0')
			}
		case ch == '\r':
		case ch == ' ':
			if value != sizeMax {
				p.stop = ' '
				return value, nil
			}
		default:
			p.stop = ch
			return value, nil
		}
	}
	return 0, errNeedMore
}

func satMulAddInt(v int64, d byte) int64 {
	if v > (intMax-int64(d))/10 {
		return intMax
	}
	return v*10 + int64(d)
}

func (p *parser) integer() (int64, error) {
	var value int64
	digits := 0
	multiplier := int64(1)
	for p.pos < len(p.b) {
		ch := p.b[p.pos]
		p.pos++
		if digit := ch - '0'; digit < 10 {
			if digits == maxExactIntegerDigits {
				return p.integerSaturating(value, digit, multiplier)
			}
			value = value*10 + int64(digit)
			digits++
		} else if digits == 0 && (ch == '-' || ch == '+') {
			if ch == '-' {
				multiplier = -1
			}
		} else if ch != '\r' && (ch != ' ' || digits != 0) {
			p.stop = ch
			if digits != 0 {
				return value * multiplier, nil
			}
			return intMax, nil
		}
	}
	return 0, errNeedMore
}

func (p *parser) integerSaturating(value int64, digit byte, multiplier int64) (int64, error) {
	value = satMulAddInt(value, digit)
	for p.pos < len(p.b) {
		ch := p.b[p.pos]
		p.pos++
		switch {
		case ch >= '0' && ch <= '9':
			if value != intMax {
				value = satMulAddInt(value, ch-'0')
			} else {
				value = int64(ch - '0')
			}
		case ch == ' ':
			if value != intMax {
				p.stop = ' '
				return value * multiplier, nil
			}
		case ch == '-' && value == intMax:
			multiplier = -1
		case ch == '+' && value == intMax:
		case ch == '\r':
		default:
			p.stop = ch
			if value != intMax {
				return value * multiplier, nil
			}
			return intMax, nil
		}
	}
	return 0, errNeedMore
}

func satU32(v uint32, d byte) uint32 {
	r := uint64(v)*10 + uint64(d)
	if r > 1<<32-1 {
		return 1<<32 - 1
	}
	return uint32(r)
}

func (p *parser) timestamp() (int64, error) {
	var dt [8]uint32
	zone := int64(1)
	pos := 0
	inSecfrac := false
	for p.pos < len(p.b) {
		ch := p.b[p.pos]
		p.pos++
		isDigit := ch >= '0' && ch <= '9'
		switch {
		case isDigit && inSecfrac:
		case isDigit && pos < 8:
			dt[pos] = satU32(dt[pos], ch-'0')
		case ch == '-' && (pos <= 1 || pos == 5):
			pos++
			inSecfrac = false
		case ch == '+' && pos == 5:
			zone = -1
			pos++
			inSecfrac = false
		case (ch == 'T' || ch == 't') && pos == 2:
			pos++
		case ch == ':' && (pos == 3 || pos == 4 || pos == 6):
			pos++
		case ch == '.' && pos == 5 && !inSecfrac:
			inSecfrac = true
		case (ch == 'Z' || ch == 'z') && pos == 5:
			pos = 8
		default:
			p.stop = ch
			if pos >= 7 && dt[1] >= 1 && dt[1] <= 12 && dt[2] >= 1 && dt[2] <= 31 && dt[3] <= 23 &&
				dt[4] <= 59 && dt[5] <= 60 && dt[6] <= 23 && dt[7] <= 59 {
				month := dt[1]
				const yearBase = 4800
				mAdj := month - 3
				var carry int64
				if mAdj > month {
					carry = 1
				}
				var adjust uint32
				if carry > 0 {
					adjust = 12
				}
				yAdj := int64(dt[0]) + yearBase - carry
				monthDays := ((mAdj+adjust)*62719 + 769) / 2048
				leapDays := yAdj/4 - yAdj/100 + yAdj/400
				return (yAdj*365+leapDays+int64(monthDays)+(int64(dt[2])-1)-2472632)*86400 +
					int64(dt[3])*3600 + int64(dt[4])*60 + int64(dt[5]) +
					(int64(dt[6])*3600+int64(dt[7])*60)*zone, nil
			}
			return intMax, nil
		}
	}
	return 0, errNeedMore
}

// unsupportedParam builds the UnsupportedParameter error of an unknown parameter key.
func (p *parser) unsupportedParam(key tok128) error {
	param := make([]byte, 0, 16)
	for i := 0; i < 16; i++ {
		var c byte
		if i < 8 {
			c = byte(key.lo >> (8 * i))
		} else {
			c = byte(key.hi >> (8 * (i - 8)))
		}
		if c != 0 {
			param = append(param, asciiUpper(c))
		}
	}
	if !isASCIIWhitespace(p.stop) {
		param = append(param, asciiUpper(p.stop))
		for p.pos < len(p.b) {
			c := p.b[p.pos]
			p.pos++
			if !isASCIIWhitespace(c) {
				param = append(param, asciiUpper(c))
			} else {
				p.stop = c
				break
			}
		}
	}
	if err := p.seekLF(); err != nil {
		return err
	}
	return &protoError{kind: errUnsupportedParameter, text: lossyUTF8(param)}
}

func asciiUpper(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - 32
	}
	return c
}

// failParam skips to the end of the line and returns InvalidParameter.
func (p *parser) failParam(name string) error {
	if err := p.seekLF(); err != nil {
		return err
	}
	return invalidParam(name)
}

func (p *parser) mailFromParameters(address string) (mailFrom, error) {
	params := mailFrom{address: address}
	for p.stop != '\n' {
		key, err := p.hashedValueLong()
		if err != nil {
			return params, err
		}
		ws := isASCIIWhitespace(p.stop)
		eq := p.stop == '='
		switch {
		case key == tSMTPUTF8 && ws:
			params.flags |= mailSmtputf8
		case key == tBODY && eq:
			v, err := p.hashedValueLong()
			if err != nil {
				return params, err
			}
			ws := isASCIIWhitespace(p.stop)
			switch {
			case v == t8BITMIME && ws:
				params.flags |= mailBody8bitmime
			case v == tBINARYMIME && ws:
				params.flags |= mailBodyBinarymime
			case v == t7BIT && ws:
				params.flags |= mailBody7bit
			default:
				return params, p.failParam("BODY")
			}
		case key == tSIZE && eq:
			size, err := p.size()
			if err != nil {
				return params, err
			}
			if size != sizeMax && isASCIIWhitespace(p.stop) {
				params.size = size
			} else {
				return params, p.failParam("SIZE")
			}
		case key == tBY && eq:
			t, err := p.integer()
			if err != nil {
				return params, err
			}
			if t == intMax || p.stop != ';' {
				return params, p.failParam("BY")
			}
			v, err := p.hashedValue()
			if err != nil {
				return params, err
			}
			ws := isASCIIWhitespace(p.stop)
			switch {
			case v == tN && ws:
				params.flags |= mailByNotify
			case v == tNT && ws:
				params.flags |= mailByNotify | mailByTrace
			case v == tR && ws:
				params.flags |= mailByReturn
			case v == tRT && ws:
				params.flags |= mailByReturn | mailByTrace
			default:
				return params, p.failParam("BY")
			}
			params.by = t
		case key == tHOLDUNTIL && eq:
			hold, err := p.timestamp()
			if err != nil {
				return params, err
			}
			if hold != intMax && hold >= 0 && isASCIIWhitespace(p.stop) {
				params.holdUntil = uint64(hold)
			} else {
				return params, p.failParam("HOLDUNTIL")
			}
		case key == tHOLDFOR && eq:
			hold, err := p.size()
			if err != nil {
				return params, err
			}
			if hold >= 1 && hold <= maxFutureRelease && isASCIIWhitespace(p.stop) {
				params.holdFor = hold
			} else {
				return params, p.failParam("HOLDFOR")
			}
		case key == tRET && eq:
			v, err := p.hashedValue()
			if err != nil {
				return params, err
			}
			ws := isASCIIWhitespace(p.stop)
			switch {
			case v == tFULL && ws:
				params.flags |= mailRetFull
			case v == tHDRS && ws:
				params.flags |= mailRetHdrs
			default:
				return params, p.failParam("RET")
			}
		case key == tENVID && eq:
			envID, err := p.xtext()
			if err != nil {
				return params, err
			}
			if isASCIIWhitespace(p.stop) && len(envID) >= 1 && len(envID) <= 100 {
				params.envID = &envID
			} else {
				return params, p.failParam("ENVID")
			}
		case key == tREQUIRETLS && ws:
			params.flags |= mailRequiretls
		case key == tSOLICIT && eq:
			solicit, err := p.text()
			if err != nil {
				return params, err
			}
			if solicit != "" && isASCIIWhitespace(p.stop) {
				params.solicit = &solicit
			} else {
				return params, p.failParam("SOLICIT")
			}
		case key == tTRANSID && eq:
			c, err := p.nextChar()
			if err != nil {
				return params, err
			}
			if c == '<' {
				transID, err := p.seekChar('>')
				if err != nil {
					return params, err
				}
				if p.stop == '>' && transID != "" {
					params.transID = &transID
					p.stop = ' '
					continue
				}
			}
			return params, p.failParam("TRANSID")
		case key == tMTRK && eq:
			certifier, err := p.seekChar(':')
			if err != nil {
				return params, err
			}
			var timeout uint64
			if p.stop == ':' {
				if timeout, err = p.size(); err != nil {
					return params, err
				}
			}
			if certifier != "" && isASCIIWhitespace(p.stop) && timeout != sizeMax {
				params.mtrk = &mtrk{certifier: certifier, timeout: timeout}
			} else {
				return params, p.failParam("MTRK")
			}
		case key == tAUTH_ && eq:
			mailbox, err := p.xtext()
			if err != nil {
				return params, err
			}
			if len(mailbox) >= 1 && len(mailbox) <= maxAddressLen && isASCIIWhitespace(p.stop) {
				params.auth = &mailbox
			} else {
				return params, p.failParam("AUTH")
			}
		case key == tMT_PRIORITY && eq:
			priority, err := p.integer()
			if err != nil {
				return params, err
			}
			if priority != intMax && isASCIIWhitespace(p.stop) {
				params.mtPriority = priority
			} else {
				return params, p.failParam("MT-PRIORITY")
			}
		case key == tCONPERM && ws:
			params.flags |= mailConperm
		case key == tok128{}:
			if !ws {
				if err := p.seekLF(); err != nil {
					return params, err
				}
				return params, syntaxErr("MAIL FROM:<reverse-path> [parameters]")
			}
		default:
			return params, p.unsupportedParam(key)
		}
	}
	return params, nil
}

func (p *parser) rcptToParameters(address string) (rcptTo, error) {
	params := rcptTo{address: address}
	for p.stop != '\n' {
		key, err := p.hashedValueLong()
		if err != nil {
			return params, err
		}
		ws := isASCIIWhitespace(p.stop)
		switch {
		case key == tNOTIFY && p.stop == '=':
			for {
				v, err := p.hashedValueLong()
				if err != nil {
					return params, err
				}
				switch {
				case v == tNEVER && params.flags&(rcptNotifyNever|rcptNotifySuccess|rcptNotifyFailure|rcptNotifyDelay) == 0:
					params.flags |= rcptNotifyNever
				case v == tSUCCESS:
					params.flags |= rcptNotifySuccess
				case v == tFAILURE:
					params.flags |= rcptNotifyFailure
				case v == tDELAY:
					params.flags |= rcptNotifyDelay
				default:
					return params, p.failParam("NOTIFY")
				}
				if isASCIIWhitespace(p.stop) {
					break
				} else if p.stop != ',' {
					return params, p.failParam("NOTIFY")
				}
			}
		case key == tORCPT && p.stop == '=':
			v, err := p.hashedValue()
			if err != nil {
				return params, err
			}
			if v != tRFC822 || p.stop != ';' {
				return params, p.failParam("ORCPT")
			}
			addr, err := p.xtext()
			if err != nil {
				return params, err
			}
			if isASCIIWhitespace(p.stop) && len(addr) >= 1 && len(addr) <= maxAddressLen {
				params.orcpt = &addr
			} else {
				return params, p.failParam("ORCPT")
			}
		case key == tRRVS && p.stop == '=':
			t, err := p.timestamp()
			if err != nil {
				return params, err
			}
			if t != intMax && isASCIIWhitespace(p.stop) || p.stop == ';' {
				isReject := true
				if p.stop == ';' {
					v, err := p.hashedValue()
					if err != nil {
						return params, err
					}
					ws := isASCIIWhitespace(p.stop)
					switch {
					case v == tC && ws:
						isReject = false
					case v == tR && ws:
						isReject = true
					default:
						return params, p.failParam("RRVS")
					}
				}
				params.rrvs = t
				if isReject {
					params.flags |= rcptRrvsReject
				} else {
					params.flags |= rcptRrvsContinue
				}
			} else {
				return params, p.failParam("RRVS")
			}
		case key == tCONNEG && ws:
			params.flags |= rcptConneg
		case key == tok128{}:
			if !ws {
				if err := p.seekLF(); err != nil {
					return params, err
				}
				return params, syntaxErr("RCPT TO:<forward-path> [parameters]")
			}
		default:
			return params, p.unsupportedParam(key)
		}
	}
	return params, nil
}

// mechanism returns the AUTH mechanism flag (0 for an unknown one) and false when there is none.
func (p *parser) mechanism() (uint64, bool, error) {
	var trailing [8]byte
	pos := 0
	mech, err := p.hashedValueLong()
	if err != nil {
		return 0, false, err
	}
	if !isASCIIWhitespace(p.stop) {
		trailing[0] = p.stop
		pos++
		for p.pos < len(p.b) {
			c := p.b[p.pos]
			p.pos++
			if !isASCIIWhitespace(c) {
				if pos < len(trailing) {
					trailing[pos] = asciiUpper(c)
				}
				pos++
			} else {
				p.stop = c
				break
			}
		}
		if !isASCIIWhitespace(p.stop) {
			return 0, false, errNeedMore
		} else if pos > 8 {
			return 0, true, nil
		}
	}
	rest := string(trailing[:pos])
	for _, m := range authMechanisms {
		if m.head == mech && m.trailing == rest {
			return m.flag, true, nil
		}
	}
	if mech == (tok128{}) && pos == 0 {
		return 0, false, nil
	}
	return 0, true, nil
}

// parseRequest is smtp-proto's Request::parse over one complete line (LF included).
func parseRequest(line []byte) (request, error) {
	p := &parser{b: line}
	command, err := p.hashedValue()
	if err != nil {
		return request{}, err
	}
	if !isASCIIWhitespace(p.stop) {
		if err := p.seekLF(); err != nil {
			return request{}, err
		}
		return request{}, &protoError{kind: errUnknownCommand}
	}

	// pathStart checks `TO:<` / `FROM:<` (after the command word) as smtp-proto does.
	pathStart := func(word uint64) (bool, error) {
		if p.stop == '\n' {
			return false, nil
		}
		v, err := p.hashedValue()
		if err != nil || v != word {
			return false, err
		}
		if p.stop != ':' {
			c, err := p.nextChar()
			if err != nil || c != ':' {
				return false, err
			}
		}
		c, err := p.nextChar()
		return c == '<', err
	}
	// hostLike is EHLO/LHLO/HELO: one word of 1 to 255 bytes.
	hostLike := func(kind reqKind, syntax string) (request, error) {
		if p.stop != '\n' {
			host, err := p.text()
			if err != nil {
				return request{}, err
			}
			if err := p.seekLF(); err != nil {
				return request{}, err
			}
			if len(host) >= 1 && len(host) <= maxDomainLen {
				return request{kind: kind, value: host}, nil
			}
		}
		return request{}, syntaxErr(syntax)
	}
	// stringArg is NOOP/HELP: an optional string.
	stringArg := func(kind reqKind) (request, error) {
		if p.stop == '\n' {
			return request{kind: kind}, nil
		}
		value, err := p.string_()
		if err != nil {
			return request{}, err
		}
		if err := p.seekLF(); err != nil {
			return request{}, err
		}
		return request{kind: kind, value: value}, nil
	}
	// boundedString is VRFY/EXPN: a string of 1 to 256 bytes.
	boundedString := func(kind reqKind, syntax string) (request, error) {
		if p.stop != '\n' {
			value, err := p.string_()
			if err != nil {
				return request{}, err
			}
			if err := p.seekLF(); err != nil {
				return request{}, err
			}
			if len(value) >= 1 && len(value) <= maxAddressLen {
				return request{kind: kind, value: value}, nil
			}
		}
		return request{}, syntaxErr(syntax)
	}
	simple := func(kind reqKind) (request, error) {
		if err := p.seekLF(); err != nil {
			return request{}, err
		}
		return request{kind: kind}, nil
	}

	switch command {
	case tRCPT, tMAIL:
		isRcpt := command == tRCPT
		word, syntax := tFROM, "MAIL FROM:<reverse-path> [parameters]"
		if isRcpt {
			word, syntax = tTO, "RCPT TO:<forward-path> [parameters]"
		}
		ok, err := pathStart(word)
		if err != nil {
			return request{}, err
		}
		if ok {
			addr, valid, err := p.address()
			if err != nil {
				return request{}, err
			}
			if !valid {
				if err := p.seekLF(); err != nil {
					return request{}, err
				}
				if isRcpt {
					return request{}, &protoError{kind: errInvalidRecipientAddress}
				}
				return request{}, &protoError{kind: errInvalidSenderAddress}
			}
			if p.stop == '>' {
				if isRcpt {
					to, err := p.rcptToParameters(addr)
					if err != nil {
						return request{}, err
					}
					return request{kind: reqRcpt, rcpt: to}, nil
				}
				from, err := p.mailFromParameters(addr)
				if err != nil {
					return request{}, err
				}
				return request{kind: reqMail, mail: from}, nil
			}
		}
		if err := p.seekLF(); err != nil {
			return request{}, err
		}
		return request{}, syntaxErr(syntax)
	case tDATA:
		return simple(reqData)
	case tEHLO:
		return hostLike(reqEhlo, "EHLO domain")
	case tBDAT:
		if p.stop != '\n' {
			chunk, err := p.size()
			if err != nil {
				return request{}, err
			}
			if chunk != sizeMax && isASCIIWhitespace(p.stop) {
				if p.stop == '\n' {
					return request{kind: reqBdat, chunkSize: chunk}, nil
				}
				v, err := p.hashedValue()
				if err != nil {
					return request{}, err
				}
				if v == tLAST || v == 0 {
					if err := p.seekLF(); err != nil {
						return request{}, err
					}
					return request{kind: reqBdat, chunkSize: chunk, isLast: v == tLAST}, nil
				}
			}
		}
		if err := p.seekLF(); err != nil {
			return request{}, err
		}
		return request{}, syntaxErr("BDAT chunk-size [LAST]")
	case tAUTH:
		if p.stop != '\n' {
			mech, ok, err := p.mechanism()
			if err != nil {
				return request{}, err
			}
			if ok {
				initial := ""
				if p.stop != '\n' {
					for p.pos < len(p.b) && p.b[p.pos] == ' ' {
						p.pos++
					}
					if initial, err = p.text(); err != nil {
						return request{}, err
					}
				}
				if err := p.seekLF(); err != nil {
					return request{}, err
				}
				return request{kind: reqAuth, mechanism: mech, value: initial}, nil
			}
		}
		return request{}, syntaxErr("AUTH mechanism [initial-response]")
	case tEXPN:
		return boundedString(reqExpn, "EXPN string")
	case tNOOP:
		return stringArg(reqNoop)
	case tQUIT:
		return simple(reqQuit)
	case tLHLO:
		return hostLike(reqLhlo, "LHLO domain")
	case tRSET:
		return simple(reqRset)
	case tVRFY:
		return boundedString(reqVrfy, "VRFY string")
	case tHELP:
		return stringArg(reqHelp)
	case tSTARTTLS:
		return simple(reqStartTls)
	case tETRN:
		if p.stop != '\n' {
			name, err := p.string_()
			if err != nil {
				return request{}, err
			}
			if err := p.seekLF(); err != nil {
				return request{}, err
			}
			if name != "" {
				return request{kind: reqEtrn, value: name}, nil
			}
		}
		return request{}, syntaxErr("ETRN name")
	case tATRN:
		if p.stop != '\n' {
			var domains []string
			for {
				domain, err := p.seekChar(',')
				if err != nil {
					return request{}, err
				}
				if domain != "" {
					domains = append(domains, domain)
				}
				if p.stop != ',' {
					if err := p.seekLF(); err != nil {
						return request{}, err
					}
					if len(domains) > 0 {
						return request{kind: reqAtrn, domains: domains}, nil
					}
					break
				}
			}
		}
		return request{}, syntaxErr("ATRN domain[,domain]")
	case tBURL:
		if p.stop != '\n' {
			uri, err := p.text()
			if err != nil {
				return request{}, err
			}
			if uri != "" && isASCIIWhitespace(p.stop) {
				if p.stop == '\n' {
					return request{kind: reqBurl, value: uri}, nil
				}
				v, err := p.hashedValue()
				if err != nil {
					return request{}, err
				}
				if v == tLAST || v == 0 {
					if err := p.seekLF(); err != nil {
						return request{}, err
					}
					return request{kind: reqBurl, value: uri, isLast: v == tLAST}, nil
				}
			}
		}
		if err := p.seekLF(); err != nil {
			return request{}, err
		}
		return request{}, syntaxErr("BURL absolute-uri [LAST]")
	case tHELO:
		return hostLike(reqHelo, "HELO domain")
	default:
		if err := p.seekLF(); err != nil {
			return request{}, err
		}
		return request{}, &protoError{kind: errUnknownCommand}
	}
}

// lossyUTF8 is a lossy UTF-8 conversion: each maximal invalid subsequence becomes one U+FFFD.
func lossyUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	cont := func(i int) bool { return i < len(b) && b[i]&0xC0 == 0x80 }
	at := func(i int) byte {
		if i < len(b) {
			return b[i]
		}
		return 0
	}
	i := 0
	for i < len(b) {
		start := i
		c := b[i]
		i++
		if c < 0x80 {
			sb.WriteByte(c)
			continue
		}
		bad := false
		switch {
		case c >= 0xC2 && c <= 0xDF:
			if !cont(i) {
				bad = true
				break
			}
			i++
		case c >= 0xE0 && c <= 0xEF:
			n := at(i)
			if !(c == 0xE0 && n >= 0xA0 && n <= 0xBF || c >= 0xE1 && c <= 0xEC && n >= 0x80 && n <= 0xBF ||
				c == 0xED && n >= 0x80 && n <= 0x9F || c >= 0xEE && n >= 0x80 && n <= 0xBF) {
				bad = true
				break
			}
			i++
			if !cont(i) {
				bad = true
				break
			}
			i++
		case c >= 0xF0 && c <= 0xF4:
			n := at(i)
			if !(c == 0xF0 && n >= 0x90 && n <= 0xBF || c >= 0xF1 && c <= 0xF3 && n >= 0x80 && n <= 0xBF ||
				c == 0xF4 && n >= 0x80 && n <= 0x8F) {
				bad = true
				break
			}
			i++
			if !cont(i) {
				bad = true
				break
			}
			i++
			if !cont(i) {
				bad = true
				break
			}
			i++
		default:
			bad = true
		}
		if bad {
			sb.WriteString("�")
		} else {
			sb.Write(b[start:i])
		}
	}
	return sb.String()
}
