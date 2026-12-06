package httpx

// zz_d6rt.go: the rejection texts of a websocket route with an Id path parameter and a query, for the /events
// socket (internal/realtime). The texts are those that earlier Orbit servers sent, so clients see no change. Copied from chat/socket.go (the /live socket), which keeps its own copy.

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// PathIDRejection is the 400 text of a path segment that is not an Id ("Invalid URL: …").
func PathIDRejection(value string) string { return "Invalid URL: " + idParseError(value) }

// MethodNotGetRejection is the WebSocket upgrade rejection for a method other than GET (a HEAD request reaches
// the GET route): status 405, see WebSocketUpgradeStatus.
const MethodNotGetRejection = "Request method must be `GET`"

const methodNotGet = MethodNotGetRejection

// WebSocketUpgradeStatus is the status of a WebSocketUpgradeRejection text.
func WebSocketUpgradeStatus(rejection string) int {
	if rejection == MethodNotGetRejection {
		return http.StatusMethodNotAllowed
	}
	return http.StatusBadRequest
}

// WebSocketUpgradeRejection is the WebSocket upgrade rejection text, or "" for a WebSocket upgrade request.
func WebSocketUpgradeRejection(r *http.Request) string { return upgradeRejection(r) }

// FormDecode is form_urlencoded's decoding of a query name or value: + is a space, and a % that does not start
// an escape stays as it is.
func FormDecode(text string) string { return formDecode(text) }

// PlainText writes a text/plain answer, as a rejection.
func PlainText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

func isHex(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

// formDecode is form_urlencoded's decoding: + is a space, and a % that does not start an escape stays as it is.
func formDecode(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '+':
			out.WriteByte(' ')
		case c == '%' && i+2 < len(text) && isHex(text[i+1]) && isHex(text[i+2]):
			high, _ := strconv.ParseUint(text[i+1:i+3], 16, 8)
			out.WriteByte(byte(high))
			i += 2
		default:
			out.WriteByte(c)
		}
	}
	return strings.ToValidUTF8(out.String(), "\uFFFD")
}

// idParseError is the Id parse error text for a path segment that is not an Id.
func idParseError(value string) string {
	if !uuidShapeOK(value) {
		return "invalid UUID: " + uuidError(value)
	}
	if _, err := id.Parse(value); err != nil && !errors.Is(err, id.ErrNotCanonical) && !errors.Is(err, id.ErrNotVersion7) {
		return "invalid UUID: failed to parse a UUID"
	} else if err != nil {
		return err.Error()
	}
	return ""
}

// uuidShapeOK is whether value has a UUID form that earlier Orbit servers accepted: simple, hyphenated, braced
// or URN.
func uuidShapeOK(value string) bool {
	hyphenated := func(s string) bool {
		if len(s) != 36 {
			return false
		}
		for i := 0; i < 36; i++ {
			switch i {
			case 8, 13, 18, 23:
				if s[i] != '-' {
					return false
				}
			default:
				if !isHex(s[i]) {
					return false
				}
			}
		}
		return true
	}
	switch {
	case len(value) == 32:
		for i := 0; i < 32; i++ {
			if !isHex(value[i]) {
				return false
			}
		}
		return true
	case len(value) == 36:
		return hyphenated(value)
	case len(value) == 38 && value[0] == '{' && value[37] == '}':
		return hyphenated(value[1:37])
	case len(value) == 45 && strings.EqualFold(value[:9], "urn:uuid:"):
		return hyphenated(value[9:])
	}
	return false
}

// uuidError is the error text that earlier Orbit servers sent for a value that is not a UUID.
func uuidError(value string) string {
	requested, input := "any", value
	switch {
	case len(value) == 36:
		requested = "hyphenated"
	case len(value) == 38 && value[0] == '{' && value[37] == '}':
		requested, input = "hyphenated", value[1:37]
	case len(value) == 45 && strings.EqualFold(value[:9], "urn:uuid:"):
		requested, input = "hyphenated", value[9:]
	}
	if len(input) == 0 || len(input) > 45 {
		return fmt.Sprintf("invalid length: found %d", len(input))
	}
	if !utf8.ValidString(input) {
		return "non-UTF8 input"
	}
	format, start, end := requested, 0, len(input)
	switch {
	case requested == "any" && len(input) >= 2 && input[0] == '{' && input[len(input)-1] == '}':
		format, start, end = "braced", 1, len(input)-1
	case requested == "any" && len(input) >= 9 && strings.EqualFold(input[:9], "urn:uuid:"):
		format, start = "urn", 9
	}
	hyphens := 0
	var groups [4]int
	for index, character := range input[start:end] {
		switch {
		case character < 128 && isHex(byte(character)):
		case character == '-':
			if format == "any" {
				format = "hyphenated"
			}
			if hyphens < 4 {
				groups[hyphens] = index
			}
			hyphens++
		default:
			return fmt.Sprintf("invalid character: found `%c` at %d", character, index+start)
		}
	}
	if format == "any" {
		return fmt.Sprintf("invalid length: found %d", len(input))
	}
	if hyphens != 4 {
		return fmt.Sprintf("invalid group count: expected 5, found %d", hyphens+1)
	}
	starts := [5]int{0, 9, 14, 19, 24}
	expected := [5]int{8, 4, 4, 4, 12}
	for i := 0; i < 4; i++ {
		if groups[i] != starts[i+1]-1 {
			return fmt.Sprintf("invalid group length in group %d: expected %d, found %d", i, expected[i], groups[i]-starts[i])
		}
	}
	return fmt.Sprintf("invalid group length in group 4: expected 12, found %d", len(input)-starts[4])
}

// upgradeRejection is the WebSocket upgrade rejection text for a request that is not a WebSocket upgrade.
func upgradeRejection(r *http.Request) string {
	switch {
	case r.Method != http.MethodGet:
		return methodNotGet
	case !headerHasToken(r.Header, "Connection", "upgrade"):
		return "Connection header did not include 'upgrade'"
	case !headerHasToken(r.Header, "Upgrade", "websocket"):
		return "`Upgrade` header did not include 'websocket'"
	case r.Header.Get("Sec-WebSocket-Version") != "13":
		return "`Sec-WebSocket-Version` header did not include '13'"
	case r.Header.Get("Sec-WebSocket-Key") == "":
		return "`Sec-WebSocket-Key` header missing"
	}
	return ""
}

func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.Trim(part, " \t"), token) {
				return true
			}
		}
	}
	return false
}
