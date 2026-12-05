package mailbuild

const (
	scanMaxLineLen = 77
	qpMaxContent   = 75 // a quoted-printable line holds 75 bytes and the "=" of a soft break
)

// scanBase64Len is the base64 length estimate of mail-builder's scan (not the exact length).
func scanBase64Len(n int) int { return (n*4/3 + 3) &^ 3 }

// bodyScan is mail-builder's scan_encoding_type: the quoted-printable cost estimate of a part
// body and whether it needs an encoding at all. body is true for a text body (line breaks are
// kept), false for a text attachment (line breaks are escaped).
type bodyScan struct {
	qpLen, base64Len int
	needsEncoding    bool
	hasHigh          bool
	bareLineFeed     bool
	lineStart        int
}

func scanBody(input []byte, body bool) bodyScan {
	s := bodyScan{qpLen: len(input)/76 + len(input), base64Len: scanBase64Len(len(input))}
	for at, c := range input {
		switch {
		case c >= 127:
			s.hasHigh = true
			s.qpLen += 2
		case c == '\r' && bareCR(input, at):
			// Not in mail-builder 1.0.0, which writes the CR as it is in 7bit and quoted-printable. A quoted text
			// with CRLF lines becomes "\r<br>" in HTML, and strict servers (Gmail: 552 5.6.0) refuse a bare CR.
			s.qpLen += 2
			s.needsEncoding = true
		case c == 0:
			// Not in mail-builder 1.0.0. A NUL is not allowed in message data (RFC 5322 section 3.5).
			s.qpLen += 2
			s.needsEncoding = true
		case c == '=' || !body && c == '\r':
			s.qpLen += 2
		case c == '\n':
			if at+1-s.lineStart > scanMaxLineLen {
				s.needsEncoding = true
			}
			s.lineStart = at + 1
			afterCR := at >= 1 && input[at-1] == '\r'
			s.bareLineFeed = s.bareLineFeed || !afterCR
			if body {
				white := at - 1
				if afterCR {
					white = at - 2
				} else {
					s.qpLen++
				}
				if white >= 0 && (input[white] == ' ' || input[white] == '\t') {
					s.qpLen += 2
					s.needsEncoding = true
				}
			} else {
				s.qpLen += 2
				if !afterCR {
					s.needsEncoding = true
				}
			}
		}
	}
	s.needsEncoding = s.needsEncoding || s.hasHigh
	if n := len(input); n > 0 && (input[n-1] == ' ' || input[n-1] == '\t') {
		s.qpLen += 2
		s.needsEncoding = true
	}
	if len(input)-s.lineStart > scanMaxLineLen {
		s.needsEncoding = true
	}
	return s
}

func (s bodyScan) encoding() encoding {
	switch {
	case !s.needsEncoding:
		return encodingNone
	case s.qpLen < s.base64Len:
		return encodingQuotedPrintable
	default:
		return encodingBase64
	}
}

// writeEncodedBody writes the Content-Transfer-Encoding header, the blank line and the body of a
// text part in the cheapest encoding that is valid.
func writeEncodedBody(w *writer, input []byte, body bool) {
	scan := scanBody(input, body)
	switch scan.encoding() {
	case encodingBase64:
		w.str("Content-Transfer-Encoding: base64\r\n\r\n")
		writeBase64Wrapped(w, input)
	case encodingQuotedPrintable:
		w.str("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		if body {
			qpEncodeBody(w, input)
		} else {
			qpEncodeAttachment(w, input)
		}
	default:
		w.str("Content-Transfer-Encoding: 7bit\r\n\r\n")
		if !body || !scan.bareLineFeed {
			w.bytes(input)
			return
		}
		for i, c := range input {
			if c == '\n' && (i == 0 || input[i-1] != '\r') {
				w.byte('\r')
			}
			w.byte(c)
		}
	}
}

// CRLFLines returns b with every bare CR or bare LF turned into CRLF. SMTP message data must use CRLF
// (RFC 5321 section 2.3.8), and strict servers refuse the whole message otherwise. b itself is returned when it
// has no bare CR or LF.
func CRLFLines(b []byte) []byte {
	clean := true
	for i, c := range b {
		if c == '\r' && (i+1 == len(b) || b[i+1] != '\n') || c == '\n' && (i == 0 || b[i-1] != '\r') {
			clean = false
			break
		}
	}
	if clean {
		return b
	}
	out := make([]byte, 0, len(b)+len(b)/32)
	for i := 0; i < len(b); i++ {
		switch {
		case b[i] == '\r' && i+1 < len(b) && b[i+1] == '\n':
			out = append(out, '\r', '\n')
			i++
		case b[i] == '\r' || b[i] == '\n':
			out = append(out, '\r', '\n')
		default:
			out = append(out, b[i])
		}
	}
	return out
}

// writeBase64Wrapped writes standard base64 in lines of 76 characters, each ended by CRLF.
func writeBase64Wrapped(w *writer, input []byte) {
	encoded := b64.EncodeToString(input)
	for len(encoded) > 0 {
		n := min(76, len(encoded))
		w.str(encoded[:n])
		w.str("\r\n")
		encoded = encoded[n:]
	}
}

func isWS(c byte) bool { return c == ' ' || c == '\t' }

// qpWritePlain writes bytes that need no escape, with a soft break before column 76.
func qpWritePlain(w *writer, run []byte, column int) int {
	for column+len(run) > qpMaxContent {
		head := satSub(qpMaxContent, column)
		w.bytes(run[:head])
		w.str("=\r\n")
		column = 0
		run = run[head:]
	}
	w.bytes(run)
	return column + len(run)
}

// qpWriteEscape writes one escaped byte, after a soft break when it does not fit.
func qpWriteEscape(w *writer, c byte, column int) int {
	if column+3 > qpMaxContent {
		w.str("=\r\n")
		w.escaped(c)
		return 3
	}
	w.escaped(c)
	return column + 3
}

func qpWriteEscapes(w *writer, run []byte, column int) int {
	for _, c := range run {
		column = qpWriteEscape(w, c, column)
	}
	return column
}

func qpWriteRunWithTrailingWS(w *writer, run []byte, column int) int {
	if n := len(run); n > 0 && isWS(run[n-1]) {
		return qpWriteEscape(w, run[n-1], qpWritePlain(w, run[:n-1], column))
	}
	return qpWritePlain(w, run, column)
}

func qpBodyEscape(c byte) bool { return c >= 127 || c == '=' || c == 0 }

// bareCR reports whether b[i] is a CR that is not the start of a CRLF line break.
func bareCR(b []byte, i int) bool { return b[i] == '\r' && (i+1 == len(b) || b[i+1] != '\n') }

// qpEncodeBody is quoted-printable for a text body: line breaks stay (as CRLF), whitespace before
// a line break is escaped.
func qpEncodeBody(w *writer, input []byte) {
	column := 0
	rest := input
	for {
		stop := 0
		for stop < len(rest) && !qpBodyEscape(rest[stop]) && rest[stop] != '\n' && !bareCR(rest, stop) {
			stop++
		}
		if stop == len(rest) {
			qpWriteRunWithTrailingWS(w, rest, column)
			return
		}
		run := rest[:stop]
		if rest[stop] == '\n' {
			if n := len(run); n > 0 && run[n-1] == '\r' {
				run = run[:n-1]
			}
			qpWriteRunWithTrailingWS(w, run, column)
			w.str("\r\n")
			column = 0
			rest = rest[stop+1:]
			continue
		}
		column = qpWritePlain(w, run, column)
		end := stop
		for end < len(rest) && (qpBodyEscape(rest[end]) || bareCR(rest, end)) {
			end++
		}
		column = qpWriteEscapes(w, rest[stop:end], column)
		rest = rest[end:]
	}
}

func qpAttachmentEscape(c byte) bool { return c >= 127 || c == '=' || c == 0 || c == '\n' || c == '\r' }

// qpEncodeAttachment is quoted-printable for a text attachment: line breaks are escaped.
func qpEncodeAttachment(w *writer, input []byte) {
	body := input
	var trailing byte
	if n := len(input); n > 0 && isWS(input[n-1]) {
		body, trailing = input[:n-1], input[n-1]
	}
	column := 0
	rest := body
	for len(rest) > 0 {
		stop := 0
		for stop < len(rest) && !qpAttachmentEscape(rest[stop]) {
			stop++
		}
		column = qpWritePlain(w, rest[:stop], column)
		end := stop
		for end < len(rest) && qpAttachmentEscape(rest[end]) {
			end++
		}
		column = qpWriteEscapes(w, rest[stop:end], column)
		rest = rest[end:]
	}
	if trailing != 0 {
		qpWriteEscape(w, trailing, column)
	}
}
