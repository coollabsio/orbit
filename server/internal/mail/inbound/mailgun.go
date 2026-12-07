package inbound

import (
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
)

// Mailgun route forward() to an Orbit URL that ends in `mime`: the form has the raw message in
// `body-mime`, the envelope in `recipient` and `sender`, and `timestamp`, `token` and `signature`
// (hex HMAC-SHA256 of timestamp and token, with the webhook signing key). Mailgun retries a failed
// POST for 8 hours with the same signature, so the timestamp may be up to RetryWindowSecs old; the
// server remembers the tokens of delivered requests to refuse a replay. Mailgun stops retrying on
// 406. The form is urlencoded or multipart; values stay bytes (a raw message need not be UTF-8).
// https://documentation.mailgun.com/docs/mailgun/user-manual/receive-forward-store/receive-http

// RetryWindowSecs is how old a Mailgun timestamp may be: its retries span 8 hours.
const RetryWindowSecs int64 = 9 * 60 * 60

// FormField is one name and value of a form, in order.
type FormField struct {
	Name  string
	Value []byte
}

// formBytes is the value of the first field named name.
func formBytes(form []FormField, name string) ([]byte, bool) {
	for _, field := range form {
		if field.Name == name {
			return field.Value, true
		}
	}
	return nil, false
}

// formField is the first field named name when it is UTF-8 (nil when it is not).
func formField(form []FormField, name string) *string {
	value, ok := formBytes(form, name)
	if !ok || !utf8.Valid(value) {
		return nil
	}
	text := string(value)
	return &text
}

// formDecode percent-decodes part to bytes; `+` is a space, and a `%` without two hex digits stays.
func formDecode(part []byte) []byte {
	out := make([]byte, 0, len(part))
	for index := 0; index < len(part); {
		b := part[index]
		if b == '%' && index+3 <= len(part) && utf8.Valid(part[index+1:index+3]) {
			if decoded, ok := hexByte(string(part[index+1 : index+3])); ok {
				out = append(out, decoded)
				index += 3
				continue
			}
		}
		if b == '+' {
			out = append(out, ' ')
		} else {
			out = append(out, b)
		}
		index++
	}
	return out
}

// ParseUrlencoded reads an application/x-www-form-urlencoded body, with the values as bytes. A
// name that is not UTF-8 is read lossily (String::from_utf8_lossy).
func ParseUrlencoded(body []byte) []FormField {
	out := []FormField{}
	for start := 0; start <= len(body); {
		end := start
		for end < len(body) && body[end] != '&' {
			end++
		}
		pair := body[start:end]
		start = end + 1
		if len(pair) == 0 {
			continue
		}
		key, value := pair, pair[len(pair):]
		for at, b := range pair {
			if b == '=' {
				key, value = pair[:at], pair[at+1:]
				break
			}
		}
		out = append(out, FormField{Name: lossyUTF8(formDecode(key)), Value: formDecode(value)})
	}
	return out
}

// lossyUTF8 is String::from_utf8_lossy: each maximal invalid subpart becomes one U+FFFD.
func lossyUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	out := make([]byte, 0, len(b)+8)
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r != utf8.RuneError || size > 1 {
			out = append(out, b[i:i+size]...)
			i += size
			continue
		}
		out = append(out, "�"...)
		i += invalidLength(b[i:])
	}
	return string(out)
}

// invalidLength is how many bytes a lossy UTF-8 conversion puts in one invalid sequence at the start of b
// (which does not start with a valid character).
func invalidLength(b []byte) int {
	at := func(i int) byte {
		if i < len(b) {
			return b[i]
		}
		return 0
	}
	cont := func(c byte) bool { return c >= 0x80 && c <= 0xBF }
	first := b[0]
	switch {
	case first >= 0xC2 && first <= 0xDF:
		return 1 // a valid 2-byte start whose next byte is not a continuation
	case first >= 0xE0 && first <= 0xEF:
		second := at(1)
		ok := (first == 0xE0 && second >= 0xA0 && second <= 0xBF) ||
			(first >= 0xE1 && first <= 0xEC && cont(second)) ||
			(first == 0xED && second >= 0x80 && second <= 0x9F) ||
			(first >= 0xEE && cont(second))
		if !ok {
			return 1
		}
		return 2 // the third byte is not a continuation
	case first >= 0xF0 && first <= 0xF4:
		second := at(1)
		ok := (first == 0xF0 && second >= 0x90 && second <= 0xBF) ||
			(first >= 0xF1 && first <= 0xF3 && cont(second)) ||
			(first == 0xF4 && second >= 0x80 && second <= 0x8F)
		if !ok {
			return 1
		}
		if !cont(at(2)) {
			return 2
		}
		return 3 // the fourth byte is not a continuation
	}
	return 1
}

// MailgunVerifyAndParse checks the signature and the timestamp (seconds), then reads the message.
// It returns the token too.
func MailgunVerifyAndParse(form []FormField, signingKey []byte, now int64, maxRaw int) (Delivery, string, error) {
	timestamp, token, signature := formField(form, "timestamp"), formField(form, "token"), formField(form, "signature")
	if timestamp == nil || token == nil || signature == nil {
		return Delivery{}, "", ErrUnauthorized
	}
	if err := VerifyHexHmac(signingKey, []byte(*timestamp+*token), *signature); err != nil {
		return Delivery{}, "", err
	}
	if err := freshWithin(*timestamp, now, RetryWindowSecs); err != nil {
		return Delivery{}, "", err
	}
	raw, ok := formBytes(form, "body-mime")
	if !ok {
		return Delivery{}, "", ErrMalformed("body_mime_missing")
	}
	if len(raw) > maxRaw {
		return Delivery{}, "", ErrTooLarge
	}
	recipient := ""
	if value := formField(form, "recipient"); value != nil {
		recipient = *value
	}
	envelope := recipients([]string{recipient})
	if len(envelope) == 0 {
		return Delivery{}, "", ErrMalformed("recipient")
	}
	return Delivery{
		Raw:        append([]byte(nil), raw...),
		MailFrom:   address(formField(form, "sender")),
		Recipients: envelope,
		Spf:        SpfFromHeader(mail.SpfHeaderReceivedSpf),
	}, *token, nil
}
