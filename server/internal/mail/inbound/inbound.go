// Package inbound reads mail that a provider received and delivers to Orbit over HTTPS (provider
// intake design §2): one file per provider. Each function first
// authenticates the request with the provider's secret, then reads the raw message, the envelope and
// where the SPF result is. No I/O: the server passes the request's bytes and header values.
package inbound

import (
	"crypto/hmac"
	"crypto/sha256"
	"net/netip"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail"
)

// ReplayWindowSecs is how far a signed timestamp may be from the server's clock.
const ReplayWindowSecs int64 = 5 * 60

// Delivery is one message from a provider.
type Delivery struct {
	Raw []byte
	// MailFrom is the envelope sender; nil for the null sender `<>`.
	MailFrom *string
	// Recipients are the envelope recipients (never the To/Cc headers, so Bcc works).
	Recipients []string
	// PeerIP is the sending server when the provider reports it; the zero Addr when it does not.
	PeerIP netip.Addr
	Helo   *string
	Spf    SpfSource
}

// SpfSourceKind names the variant of a SpfSource.
type SpfSourceKind uint8

const (
	// SpfNone: no SPF result.
	SpfNone SpfSourceKind = iota
	// SpfInHeader: in a header the provider adds to the message (SpfSource.Header).
	SpfInHeader
	// SpfGiven: in the provider's request (SpfSource.Given).
	SpfGiven
)

// SpfSource says where the provider's SPF result is. The Go
// mail.SpfHeader owns its authserv-id string.
type SpfSource struct {
	Kind   SpfSourceKind
	Header mail.SpfHeader
	Given  mail.ProviderSpf
}

// SpfFromHeader is SpfSource::Header.
func SpfFromHeader(header mail.SpfHeader) SpfSource {
	return SpfSource{Kind: SpfInHeader, Header: header}
}

// ErrorKind names the variant of an InboundError.
type ErrorKind uint8

const (
	// Unauthorized: missing or wrong credentials or signature.
	Unauthorized ErrorKind = iota
	// Replay: a signed timestamp outside ReplayWindowSecs.
	Replay
	// TooLarge: the message is over the size limit.
	TooLarge
	// Malformed: the request is not a delivery (InboundError.What says why).
	Malformed
)

// InboundError is a refused request. It is comparable, so errors.Is(err, ErrReplay) works.
type InboundError struct {
	Kind ErrorKind
	What string // Malformed only
}

// The errors without data.
var (
	ErrUnauthorized = InboundError{Kind: Unauthorized}
	ErrReplay       = InboundError{Kind: Replay}
	ErrTooLarge     = InboundError{Kind: TooLarge}
)

// ErrMalformed is InboundError::Malformed(what).
func ErrMalformed(what string) InboundError { return InboundError{Kind: Malformed, What: what} }

func (e InboundError) Error() string {
	switch e.Kind {
	case Unauthorized:
		return "the request is not signed by the provider"
	case Replay:
		return "the request is too old"
	case TooLarge:
		return "the message is over the size limit"
	}
	return "the request is not a delivery: " + e.What
}

// Fresh checks that timestamp (seconds) is within ReplayWindowSecs of now. Used by events too.
func Fresh(timestamp string, now int64) error {
	return freshWithin(timestamp, now, ReplayWindowSecs)
}

// freshWithin checks that timestamp (seconds) is within window seconds of now. The difference
// wraps (no overflow check).
func freshWithin(timestamp string, now, window int64) error {
	ts, err := strconv.ParseInt(strings.TrimSpace(timestamp), 10, 64)
	if err != nil {
		return ErrUnauthorized
	}
	if absWrapping(now-ts) > window {
		return ErrReplay
	}
	return nil
}

// absWrapping is i64::abs in a release build: the minimum stays negative.
func absWrapping(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// VerifyHexHmac checks a hex HMAC-SHA256 of message in constant time. Used by events too.
func VerifyHexHmac(key, message []byte, signature string) error {
	expected, ok := decodeHex(strings.TrimSpace(signature))
	if !ok {
		return ErrUnauthorized
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	if !hmac.Equal(mac.Sum(nil), expected) {
		return ErrUnauthorized
	}
	return nil
}

// hexByte is u8::from_str_radix(text, 16) for two bytes: an optional '+' then hex digits.
func hexByte(text string) (byte, bool) {
	if len(text) > 0 && text[0] == '+' {
		text = text[1:]
	}
	if text == "" {
		return 0, false
	}
	var value byte
	for i := 0; i < len(text); i++ {
		digit, ok := hexDigit(text[i])
		if !ok {
			return 0, false
		}
		value = value<<4 | digit
	}
	return value, true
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

func decodeHex(text string) ([]byte, bool) {
	if len(text)%2 != 0 {
		return nil, false
	}
	out := make([]byte, 0, len(text)/2)
	for i := 0; i < len(text); i += 2 {
		value, ok := hexByte(text[i : i+2])
		if !ok {
			return nil, false
		}
		out = append(out, value)
	}
	return out, true
}

// same is equal in constant time for equal lengths (the length itself is not secret).
func same(a, b []byte) bool {
	return len(a) == len(b) && hmac.Equal(a, b)
}

// address reads an address as sent (`a@b`, `<a@b>` or `Name <a@b>`); nil for the null sender and
// empty values.
func address(value *string) *string {
	if value == nil {
		return nil
	}
	text := strings.TrimSpace(*value)
	start, end := strings.LastIndexByte(text, '<'), strings.LastIndexByte(text, '>')
	if start >= 0 && end >= 0 && start < end {
		text = text[start+1 : end]
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	return &text
}

// recipients reads comma-separated envelope recipients, without empty items.
func recipients(values []string) []string {
	out := []string{}
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			if found := address(&item); found != nil {
				out = append(out, *found)
			}
		}
	}
	return out
}
