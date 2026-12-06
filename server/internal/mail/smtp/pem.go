package smtp

// The PEM reader of rustls-pki-types 1.15 (with its base64 decoder), which the TLS loader of Orbit 0.5.1
// used. Go's encoding/pem skips a broken block without a word; this reader reports it the way rustls does, so a
// broken certificate gets the same TlsError as before.

import (
	"bytes"
	"fmt"
	"strings"
)

type pemKind uint8

const (
	pemCertificate pemKind = iota
	pemPublicKey
	pemRsaPrivateKey
	pemPrivateKey
	pemEcPrivateKey
	pemCrl
	pemCsr
	pemEchConfigList
	pemUnknown
)

var pemLabels = map[string]pemKind{
	"CERTIFICATE":         pemCertificate,
	"PUBLIC KEY":          pemPublicKey,
	"RSA PRIVATE KEY":     pemRsaPrivateKey,
	"PRIVATE KEY":         pemPrivateKey,
	"EC PRIVATE KEY":      pemEcPrivateKey,
	"X509 CRL":            pemCrl,
	"CERTIFICATE REQUEST": pemCsr,
	"ECHCONFIG":           pemEchConfigList,
}

// maxPemSection is rustls' MAX_PEM_SECTION_SIZE.
const maxPemSection = 256 * 1024 * 1024

type pemErrKind uint8

const (
	pemMissingSectionEnd pemErrKind = iota
	pemIllegalSectionStart
	pemBase64Decode
	pemNoItemsFound
	pemSectionTooLarge
)

// pemError is rustls' pem::Error; bytes is the end marker or the line, text the base64 error.
type pemError struct {
	kind  pemErrKind
	bytes []byte
	text  string
}

func (e *pemError) Error() string {
	switch e.kind {
	case pemMissingSectionEnd:
		return "missing section end marker: " + debugBytes(e.bytes)
	case pemIllegalSectionStart:
		return "illegal section start: " + debugBytes(e.bytes)
	case pemBase64Decode:
		return "base64 decode error: " + e.text
	case pemNoItemsFound:
		return "no items found"
	}
	return "PEM section exceeds maximum allowed size of 10 MB"
}

// debugBytes formats bytes as the Debug text of a byte vector: `[45, 45, 45]`.
func debugBytes(b []byte) string {
	parts := make([]string, len(b))
	for i, c := range b {
		parts[i] = fmt.Sprint(c)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// pemReader is rustls' SliceIter over all sections.
type pemReader struct{ rest []byte }

// next returns the next known section; ok false at the end.
func (r *pemReader) next() (kind pemKind, der []byte, ok bool, err error) {
	var label []byte
	inSection := false
	var b64 []byte
	for {
		var line []byte
		haveLine := true
		if i := bytes.IndexAny(r.rest, "\n\r"); i >= 0 {
			line, r.rest = r.rest[:i], r.rest[i+1:]
		} else if len(r.rest) > 0 {
			line, r.rest = r.rest, nil
		} else {
			haveLine = false
		}
		if !haveLine {
			if inSection {
				return 0, nil, false, &pemError{kind: pemMissingSectionEnd, bytes: label}
			}
			return 0, nil, false, nil
		}

		if bytes.HasPrefix(line, []byte("-----BEGIN ")) {
			trailer, pos := 0, len(line)
		scan:
			for i := len(line) - 1; i >= 0; i-- {
				switch line[i] {
				case '-':
					trailer++
					pos = i
				case '\n', '\r', ' ':
				default:
					break scan
				}
			}
			if trailer != 5 {
				return 0, nil, false, &pemError{kind: pemIllegalSectionStart, bytes: bytes.Clone(line)}
			}
			label = bytes.Clone(line[11:pos])
			inSection = true
			continue
		}

		if inSection {
			if rest, isEnd := bytes.CutPrefix(line, []byte("-----END ")); isEnd {
				if rest, isEnd = bytes.CutPrefix(rest, label); isEnd && bytes.HasPrefix(rest, []byte("-----")) {
					known, isKnown := pemLabels[string(label)]
					if !isKnown {
						// An unhandled section: try the next one.
						inSection = false
						b64 = b64[:0]
						continue
					}
					der, err := decodePemBase64(b64)
					if err != nil {
						return 0, nil, false, &pemError{kind: pemBase64Decode, text: err.Error()}
					}
					return known, der, true, nil
				}
			}
			b64 = append(b64, line...)
			if len(b64) > maxPemSection {
				return 0, nil, false, &pemError{kind: pemSectionTooLarge}
			}
		}
	}
}

// b64Error carries the Debug text of rustls' base64 Error.
type b64Error string

func (e b64Error) Error() string { return string(e) }

const (
	b64Whitespace = 0xf0
	b64Pad        = 0xf1
	b64Invalid    = 0xf2
)

func b64CodePoint(b byte) byte {
	switch {
	case b >= 'A' && b <= 'Z':
		return b - 'A'
	case b >= 'a' && b <= 'z':
		return b - 'a' + 26
	case b >= '0' && b <= '9':
		return b - '0' + 52
	case b == '+':
		return 62
	case b == '/':
		return 63
	case b == '=':
		return b64Pad
	case b >= '\t' && b <= '\r', b == ' ':
		return b64Whitespace
	}
	return b64Invalid
}

// decodePemBase64 is rustls' lenient base64 decoder: whitespace is skipped and padding is optional.
func decodePemBase64(input []byte) ([]byte, error) {
	out := make([]byte, 0, (len(input)+3)/4*3)
	var buffer uint64
	used := 0
	const shiftInitial = (8 - 1) * 6
	shift := shiftInitial
	padMask := 0
	for _, b := range input {
		item, pad := uint64(0), 0
		switch cp := b64CodePoint(b); cp {
		case b64Whitespace:
			continue
		case b64Invalid:
			return nil, b64Error(fmt.Sprintf("InvalidCharacter(%d)", b))
		case b64Pad:
			pad = 1
		default:
			item = uint64(cp)
		}
		if used == 8 {
			if padMask != 0 {
				return nil, b64Error("PrematurePadding")
			}
			out = append(out, byte(buffer>>40), byte(buffer>>32), byte(buffer>>24), byte(buffer>>16),
				byte(buffer>>8), byte(buffer))
			buffer, used, padMask, shift = 0, 0, 0, shiftInitial
		}
		buffer |= item << shift
		shift -= 6
		padMask |= pad << used
		used++
	}
	if used > 4 {
		if padMask&0b1111 != 0 {
			return nil, b64Error("PrematurePadding")
		}
		out = append(out, byte(buffer>>40), byte(buffer>>32), byte(buffer>>24))
		buffer <<= 24
		padMask >>= 4
		used -= 4
	}
	switch {
	case used == 0 && padMask == 0:
	case used == 4 && padMask == 0:
		out = append(out, byte(buffer>>40), byte(buffer>>32), byte(buffer>>24))
	case used == 4 && padMask == 0b1000, used == 3 && padMask == 0:
		out = append(out, byte(buffer>>40), byte(buffer>>32))
	case used == 4 && padMask == 0b1100, used == 2 && padMask == 0:
		out = append(out, byte(buffer>>40))
	default:
		return nil, b64Error("InvalidTrailingPadding")
	}
	return out, nil
}
