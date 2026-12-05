// Package events reads the bounce, complaint and delivery events of the send routes' providers (spec
// §5.5, §5.7): each request is authenticated first with the
// route's secret, then read into ParsedEvents. No I/O: the server passes the request's headers and
// body (and, for SES, the SNS certificate it fetched).
//
//	| Kind       | Authentication                                                        | Correlation              |
//	|------------|-----------------------------------------------------------------------|--------------------------|
//	| PostShiba  | X-Capsule-Signature = HMAC-SHA256 of {timestamp}.{body}               | unique_args.orbit        |
//	| Mailgun    | signature object: HMAC-SHA256 of timestamp + token                    | user-variables.orbit     |
//	| Resend     | Svix: svix-signature over {svix-id}.{svix-timestamp}.{body}           | tags.orbit, message_id   |
//	| Postmark   | HTTP basic auth with the credentials Orbit made (Postmark does not sign) | Metadata.orbit        |
//	| SES        | SNS signature, the route's topic only                                 | mail.messageId           |
//	| Cloudflare | Orbit's Worker: x-orbit-signature = HMAC of {x-orbit-timestamp}.{body} | messageId               |
//
// A signed timestamp must be within inbound.ReplayWindowSecs (5 minutes); SNS messages keep their
// signing time across retries and get inbound.SnsWindowSecs. An event type Orbit does not use
// (opens, `processed`, unsubscribes, …) gives no event, so the server answers 200.
package events

import (
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/mail/inbound"
	"github.com/coollabsio/orbit/server/internal/mail/internal/serdejson"
)

// ProviderEventKind names the variant of a ProviderEvent.
type ProviderEventKind uint8

const (
	// Delivered: the recipient's server accepted the message.
	Delivered ProviderEventKind = iota
	// Bounced: not delivered, final. Hard: the provider calls it permanent (a hard bounce);
	// otherwise it gave up after temporary failures. A policy refusal without a status code gets
	// `5.7.1` in front of its diagnostic (delivery not authorized), so the suppression rule does not
	// take it for a bad address.
	Bounced
	// Complained: the recipient marked the message as spam.
	Complained
	// Deferred: a temporary failure; the provider keeps trying.
	Deferred
)

// ProviderEvent is what a provider reports about one recipient. Hard is set for Bounced only;
// Diagnostic (the remote server's reply or the provider's reason) for Bounced and Deferred.
type ProviderEvent struct {
	Kind       ProviderEventKind
	Hard       bool
	Diagnostic *string
}

func bounced(hard bool, diagnostic *string) ProviderEvent {
	return ProviderEvent{Kind: Bounced, Hard: hard, Diagnostic: diagnostic}
}

func deferred(diagnostic *string) ProviderEvent {
	return ProviderEvent{Kind: Deferred, Diagnostic: diagnostic}
}

// ParsedEvent is one event, for one recipient.
type ParsedEvent struct {
	// ProviderMessageID is the provider's ID of the sent message, without <>.
	ProviderMessageID *string
	// Correlation is the value Orbit put on the message (`orbit` in the provider's metadata).
	Correlation *string
	// MessageID is the Message-ID header of the sent message, without <>, when the provider reports it.
	MessageID *string
	// Recipient is the recipient's address, as the provider reports it.
	Recipient string
	// AtMs is when it happened (milliseconds since 1970), when the provider says.
	AtMs  *int64
	Event ProviderEvent
}

// EventKind is a provider that reports events.
type EventKind uint8

// The providers, in the order of the stored provider names.
const (
	Postshiba EventKind = iota
	Mailgun
	Resend
	Postmark
	Ses
	Cloudflare
)

// ParseEventKind is EventKind's FromStr: the lowercase provider name.
func ParseEventKind(value string) (EventKind, bool) {
	switch value {
	case "postshiba":
		return Postshiba, true
	case "mailgun":
		return Mailgun, true
	case "resend":
		return Resend, true
	case "postmark":
		return Postmark, true
	case "ses":
		return Ses, true
	case "cloudflare":
		return Cloudflare, true
	}
	return 0, false
}

// EventSecret is the route's secret for its events: HmacSecret, BasicSecret or SnsSecret.
type EventSecret interface{ eventSecret() }

// HmacSecret is PostShiba's webhook secret, Mailgun's webhook signing key, Resend's `whsec_…`
// secret, or the Cloudflare Worker's event secret.
type HmacSecret string

// BasicSecret is Postmark's: the basic auth credentials in the webhook URL.
type BasicSecret struct{ User, Password string }

// SnsSecret is SES's: the route's SNS topic, and the PEM certificate at the message's
// SigningCertURL (the server fetched it after SnsCertURL).
type SnsSecret struct {
	TopicArn string
	CertPem  []byte
}

func (HmacSecret) eventSecret()  {}
func (BasicSecret) eventSecret() {}
func (SnsSecret) eventSecret()   {}

// EventErrorKind names the variant of an EventError.
type EventErrorKind uint8

const (
	// Unauthorized: missing or wrong credentials or signature, or the wrong SNS topic.
	Unauthorized EventErrorKind = iota
	// Replay: a signed timestamp outside the window.
	Replay
	// Malformed: the request is not an event (EventError.What says why).
	Malformed
)

// EventError is a refused request. It is comparable, so errors.Is(err, ErrReplay) works.
type EventError struct {
	Kind EventErrorKind
	What string // Malformed only
}

// The errors without data.
var (
	ErrUnauthorized = EventError{Kind: Unauthorized}
	ErrReplay       = EventError{Kind: Replay}
)

// ErrMalformed is EventError::Malformed(what).
func ErrMalformed(what string) EventError { return EventError{Kind: Malformed, What: what} }

func (e EventError) Error() string {
	switch e.Kind {
	case Unauthorized:
		return "the request is not signed by the provider"
	case Replay:
		return "the request is too old"
	}
	return "the request is not an event: " + e.What
}

// fromInbound is `From<InboundError> for EventError`.
func fromInbound(err error) error {
	e, ok := err.(inbound.InboundError)
	if !ok {
		return err
	}
	switch e.Kind {
	case inbound.Unauthorized:
		return ErrUnauthorized
	case inbound.Replay:
		return ErrReplay
	case inbound.TooLarge:
		return ErrMalformed("too_large")
	}
	return ErrMalformed(e.What)
}

// SnsEvents is a verified SNS request: a subscription to confirm (Confirm, with SubscribeURL, an
// SNS URL the server fetches), or events.
type SnsEvents struct {
	Confirm      bool
	SubscribeURL string
	Events       []ParsedEvent
}

// Header is one request header, as received.
type Header struct{ Name, Value string }

// header is the value of the first header named name (ASCII case-insensitive).
func header(headers []Header, name string) *string {
	for i := range headers {
		if asciiEqualFold(headers[i].Name, name) {
			return &headers[i].Value
		}
	}
	return nil
}

// asciiEqualFold is str::eq_ignore_ascii_case.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// VerifyAndParse authenticates the request with secret, then reads its events. nowS: seconds since
// 1970. SES goes through VerifySnsEvents (a subscription confirmation gives no events here).
func VerifyAndParse(kind EventKind, headers []Header, body []byte, secret EventSecret, nowS int64) ([]ParsedEvent, error) {
	switch secret := secret.(type) {
	case HmacSecret:
		switch kind {
		case Postshiba:
			err := inbound.VerifyCapsule(header(headers, "x-capsule-timestamp"), header(headers, "x-capsule-signature"), body, string(secret), nowS)
			if err != nil {
				return nil, fromInbound(err)
			}
			return postshibaEvents(body)
		case Mailgun:
			return mailgunEvents(body, string(secret), nowS)
		case Resend:
			err := inbound.VerifySvix(header(headers, "svix-id"), header(headers, "svix-timestamp"), header(headers, "svix-signature"), body, string(secret), nowS)
			if err != nil {
				return nil, fromInbound(err)
			}
			return resendEvents(body)
		case Cloudflare:
			timestamp, signature := header(headers, "x-orbit-timestamp"), header(headers, "x-orbit-signature")
			if timestamp == nil || signature == nil {
				return nil, ErrUnauthorized
			}
			signed := append([]byte(strings.TrimSpace(*timestamp)+"."), body...)
			if err := inbound.VerifyHexHmac([]byte(secret), signed, *signature); err != nil {
				return nil, fromInbound(err)
			}
			if err := inbound.Fresh(*timestamp, nowS); err != nil {
				return nil, fromInbound(err)
			}
			return cloudflareEvents(body)
		}
	case BasicSecret:
		if kind == Postmark {
			if err := inbound.CheckAuth(header(headers, "authorization"), secret.User, secret.Password); err != nil {
				return nil, fromInbound(err)
			}
			return postmarkEvents(body)
		}
	case SnsSecret:
		if kind == Ses {
			events, err := VerifySnsEvents(body, secret.TopicArn, secret.CertPem, nowS)
			if err != nil {
				return nil, err
			}
			if events.Confirm {
				return []ParsedEvent{}, nil
			}
			return events.Events, nil
		}
	}
	return nil, ErrUnauthorized
}

// SnsCertURL is the SigningCertURL of an SNS request (not verified yet) of the route's topic, if it
// is an SNS certificate URL (inbound.CertUrlOk); the server fetches it, then calls
// VerifySnsEvents. A request of another topic is refused before anything is fetched.
func SnsCertURL(body []byte, topicArn string) (string, error) {
	envelope, err := inbound.ParseEnvelope(body)
	if err != nil {
		return "", fromInbound(err)
	}
	topic := strings.TrimSpace(topicArn)
	if topic == "" || envelope.TopicArn != topic {
		return "", ErrUnauthorized
	}
	if !inbound.CertUrlOk(envelope.Signed.CertURL) {
		return "", ErrUnauthorized
	}
	return envelope.Signed.CertURL, nil
}

// VerifySnsEvents checks an SNS request: the route's topic only (SNS signs every topic's messages,
// and Orbit confirms subscriptions by itself), the signature with certPem, the signing time; then
// reads the SES notification (notificationType, or eventType of a configuration set's event
// destination).
func VerifySnsEvents(body []byte, topicArn string, certPem []byte, nowS int64) (SnsEvents, error) {
	envelope, err := inbound.ParseEnvelope(body)
	if err != nil {
		return SnsEvents{}, fromInbound(err)
	}
	topic := strings.TrimSpace(topicArn)
	if topic == "" || envelope.TopicArn != topic {
		return SnsEvents{}, ErrUnauthorized
	}
	if !inbound.CertUrlOk(envelope.Signed.CertURL) {
		return SnsEvents{}, ErrUnauthorized
	}
	if err := inbound.VerifySigned(&envelope.Signed, certPem); err != nil {
		return SnsEvents{}, fromInbound(err)
	}
	if err := inbound.FreshSigned(&envelope.Signed, nowS); err != nil {
		return SnsEvents{}, fromInbound(err)
	}
	if envelope.Kind == "SubscriptionConfirmation" {
		if envelope.SubscribeURL == nil || !inbound.SnsUrlOk(*envelope.SubscribeURL) {
			return SnsEvents{}, ErrMalformed("subscribe_url")
		}
		return SnsEvents{Confirm: true, SubscribeURL: *envelope.SubscribeURL}, nil
	}
	events, err := sesEvents(envelope.Message)
	if err != nil {
		return SnsEvents{}, err
	}
	return SnsEvents{Events: events}, nil
}

// ---------------------------------------------------------------------------------- helpers

func some(text string) *string { return &text }

// bareID is value without <> and spaces; nil when empty.
func bareID(value *string) *string {
	if value == nil {
		return nil
	}
	text := strings.TrimRight(strings.TrimLeft(strings.TrimSpace(*value), "<"), ">")
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	return &text
}

// recipient is an address as reported (`a@b`, `<a@b>`, `Name <a@b>`); nil without an `@`.
func recipient(value *string) *string {
	if value == nil {
		return nil
	}
	text := strings.TrimSpace(*value)
	start, end := strings.LastIndexByte(text, '<'), strings.LastIndexByte(text, '>')
	if start >= 0 && end >= 0 && start < end {
		text = text[start+1 : end]
	}
	text = strings.TrimSpace(text)
	if !strings.Contains(text, "@") {
		return nil
	}
	return &text
}

// diagnostic is a diagnostic text: the address type (`smtp;`) dropped, trimmed; nil when empty.
func diagnostic(value *string) *string {
	if value == nil {
		return nil
	}
	text := strings.TrimSpace(*value)
	if kind, rest, ok := strings.Cut(text, ";"); ok && asciiEqualFold(strings.TrimSpace(kind), "smtp") {
		text = strings.TrimSpace(rest)
	}
	if text == "" {
		return nil
	}
	return &text
}

func isASCIIAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// hasEnhanced: text has an enhanced status code (RFC 3463, `5.1.1`).
func hasEnhanced(text string) bool {
	for _, token := range strings.FieldsFunc(text, unicode.IsSpace) {
		token = strings.TrimFunc(token, func(r rune) bool { return !isASCIIAlnum(r) })
		parts := strings.Split(token, ".")
		if len(parts) != 3 || (parts[0] != "2" && parts[0] != "4" && parts[0] != "5") {
			continue
		}
		ok := true
		for _, part := range parts[1:] {
			if len(part) < 1 || len(part) > 3 || strings.TrimLeft(part, "0123456789") != "" {
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// policy marks a policy refusal (a block, DMARC, spam): `5.7.1` in front unless it has a status code.
func policy(text *string) *string {
	switch {
	case text == nil:
		return some("5.7.1 The message was refused by policy")
	case hasEnhanced(*text):
		return text
	}
	return some("5.7.1 " + *text)
}

// withCode puts code and text together, code only when text does not start with it.
func withCode(code, text *string) *string {
	if code != nil {
		trimmed := strings.TrimSpace(*code)
		if trimmed != "" {
			if text == nil {
				return &trimmed
			}
			if !strings.HasPrefix(*text, trimmed) {
				return some(trimmed + " " + *text)
			}
		}
	}
	return text
}

// orbitValue is the `orbit` value of a metadata object (a string or a number).
func orbitValue(value *serdejson.Value) *string {
	orbit := value.Get("orbit")
	if orbit == nil {
		return nil
	}
	switch orbit.Kind {
	case serdejson.String:
		text := strings.TrimSpace(orbit.Str)
		if text == "" {
			return nil
		}
		return &text
	case serdejson.Number:
		return some(orbit.Num.String())
	}
	return nil
}

// text is the string at path, else nil.
func text(value *serdejson.Value, path ...string) *string {
	if s, ok := value.Path(path...).AsStr(); ok {
		return &s
	}
	return nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// digits reads value[from:to] when it is all ASCII digits.
func digits(value string, from, to int) (int64, bool) {
	var n int64
	for i := from; i < to; i++ {
		if !isDigit(value[i]) {
			return 0, false
		}
		n = n*10 + int64(value[i]-'0')
	}
	return n, true
}

// daysFromCivil is the number of days from 1970-01-01 (Howard Hinnant's days_from_civil).
func daysFromCivil(year, month, day int64) int64 {
	if month <= 2 {
		year--
	}
	era := year / 400
	if year%400 < 0 {
		era-- // div_euclid
	}
	yearOfEra := year - era*400
	dayOfYear := (153*((month+9)%12)+2)/5 + day - 1
	dayOfEra := yearOfEra*365 + yearOfEra/4 - yearOfEra/100 + dayOfYear
	return era*146_097 + dayOfEra - 719_468
}

// isoMillis reads the milliseconds of `YYYY-MM-DDTHH:MM:SS[.fff…](Z|±HH:MM)`.
func isoMillis(value *string) *int64 {
	if value == nil {
		return nil
	}
	v := strings.TrimSpace(*value)
	if len(v) < 20 || v[4] != '-' || v[7] != '-' {
		return nil
	}
	if (v[10] != 'T' && v[10] != ' ') || v[13] != ':' || v[16] != ':' {
		return nil
	}
	year, ok1 := digits(v, 0, 4)
	month, ok2 := digits(v, 5, 7)
	day, ok3 := digits(v, 8, 10)
	hour, ok4 := digits(v, 11, 13)
	minute, ok5 := digits(v, 14, 16)
	second, ok6 := digits(v, 17, 19)
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) {
		return nil
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 60 {
		return nil
	}
	rest := v[19:]
	var millis int64
	if fraction, ok := strings.CutPrefix(rest, "."); ok {
		n := 0
		for n < len(fraction) && isDigit(fraction[n]) {
			n++
		}
		if n == 0 {
			return nil
		}
		millis, _ = strconv.ParseInt((fraction[:n] + "000")[:3], 10, 64)
		rest = fraction[n:]
	}
	var offset int64
	if rest != "Z" && rest != "z" {
		if rest == "" {
			return nil
		}
		var sign int64
		switch rest[0] {
		case '+':
			sign = 1
		case '-':
			sign = -1
		default:
			return nil
		}
		zone := rest[1:]
		if len(zone) < 2 {
			return nil // Known quirk kept for compatibility: a zone shorter than 2 bytes gives nothing, even with a colon
		}
		hoursText, minutesText, ok := strings.Cut(zone, ":")
		if !ok {
			hoursText, minutesText = zone[:2], zone[2:]
		}
		hours, err1 := strconv.ParseInt(hoursText, 10, 64)
		minutes, err2 := strconv.ParseInt(minutesText, 10, 64)
		if err1 != nil || err2 != nil || hours > 23 || minutes > 59 {
			return nil
		}
		offset = sign * (hours*3_600 + minutes*60)
	}
	seconds := daysFromCivil(year, month, day)*86_400 + hour*3_600 + minute*60 + second - offset
	ms := seconds*1000 + millis
	return &ms
}

// epochMillis turns seconds since 1970 as a JSON number (an integer or a fraction) into
// milliseconds; the cast saturates like a cast to int64.
func epochMillis(value *serdejson.Value) *int64 {
	seconds, ok := value.AsF64()
	if !ok || math.IsInf(seconds, 0) || math.IsNaN(seconds) || !(seconds > 0) {
		return nil
	}
	ms := seconds * 1000
	out := int64(math.MaxInt64)
	if ms < math.MaxInt64 { // float64(MaxInt64) is 2^63
		out = int64(ms)
	}
	return &out
}

func parseJSON(body []byte) (*serdejson.Value, error) {
	value, err := serdejson.Parse(body)
	if err != nil {
		return nil, ErrMalformed("json")
	}
	return value, nil
}

// items is a JSON array's items, or the value itself when it is one object.
func items(value *serdejson.Value) ([]*serdejson.Value, error) {
	switch value.Kind {
	case serdejson.Array:
		return value.Arr, nil
	case serdejson.Object:
		return []*serdejson.Value{value}, nil
	}
	return nil, ErrMalformed("json")
}

func isString(value *string, want string) bool { return value != nil && *value == want }

func orEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// ---------------------------------------------------------------------------------- PostShiba

// postshibaEvents reads a JSON array of SendGrid-style events (one per request).
func postshibaEvents(body []byte) ([]ParsedEvent, error) {
	value, err := parseJSON(body)
	if err != nil {
		return nil, err
	}
	list, err := items(value)
	if err != nil {
		return nil, err
	}
	events := []ParsedEvent{}
	for _, item := range list {
		address := recipient(text(item, "email"))
		if address == nil {
			continue
		}
		reported := text(item, "response")
		if reported == nil {
			reported = text(item, "reason")
		}
		response := diagnostic(reported)
		status := text(item, "status")
		if status != nil && response != nil && strings.Contains(*response, *status) {
			status = nil
		}
		response = withCode(status, response)
		var event ProviderEvent
		switch orEmpty(text(item, "event")) {
		case "delivered":
			event = ProviderEvent{Kind: Delivered}
		case "deferred":
			event = deferred(response)
		case "bounce", "dropped":
			// `type`: `bounce` (a bad address) or `blocked` (the message was refused); `dropped`:
			// not sent, as for an address on PostShiba's suppression list
			if orEmpty(text(item, "event")) == "bounce" && isString(text(item, "type"), "blocked") {
				event = bounced(true, policy(response))
			} else {
				event = bounced(true, response)
			}
		case "spamreport":
			event = ProviderEvent{Kind: Complained}
		default:
			continue
		}
		correlation := orbitValue(item.Get("unique_args"))
		if correlation == nil {
			correlation = orbitValue(item)
		}
		events = append(events, ParsedEvent{
			ProviderMessageID: bareID(text(item, "sg_message_id")),
			Correlation:       correlation,
			MessageID:         bareID(text(item, "smtp-id")),
			Recipient:         *address,
			AtMs:              epochMillis(item.Get("timestamp")),
			Event:             event,
		})
	}
	return events, nil
}

// ---------------------------------------------------------------------------------- Mailgun

// mailgunEvents reads `{"signature": {timestamp, token, signature}, "event-data": {…}}`.
func mailgunEvents(body []byte, key string, nowS int64) ([]ParsedEvent, error) {
	var timestampValue, data *serdejson.Value
	var token, signature string
	d := serdejson.NewDecoder(body)
	err := d.Struct(
		serdejson.Field{Name: "signature", Decode: func(d *serdejson.Decoder) error {
			return d.Struct(
				serdejson.Field{Name: "timestamp", Decode: func(d *serdejson.Decoder) (err error) {
					timestampValue, err = d.Value()
					return err
				}},
				serdejson.Field{Name: "token", Decode: func(d *serdejson.Decoder) (err error) {
					token, err = d.String()
					return err
				}},
				serdejson.Field{Name: "signature", Decode: func(d *serdejson.Decoder) (err error) {
					signature, err = d.String()
					return err
				}},
			)
		}},
		serdejson.Field{Name: "event-data", Decode: func(d *serdejson.Decoder) (err error) {
			data, err = d.Value()
			return err
		}},
	)
	if err == nil {
		err = d.End()
	}
	if err != nil {
		return nil, ErrUnauthorized
	}
	var timestamp string
	switch timestampValue.Kind {
	case serdejson.String:
		timestamp = timestampValue.Str
	case serdejson.Number:
		timestamp = timestampValue.Num.String()
	default:
		return nil, ErrUnauthorized
	}
	if err := inbound.VerifyHexHmac([]byte(strings.TrimSpace(key)), []byte(timestamp+token), signature); err != nil {
		return nil, fromInbound(err)
	}
	sent, err := strconv.ParseInt(strings.TrimSpace(timestamp), 10, 64)
	if err != nil {
		return nil, ErrUnauthorized
	}
	// the wrapping absolute value of Orbit 0.5.1: MinInt64 stays negative
	if difference := nowS - sent; difference > inbound.ReplayWindowSecs || (difference < 0 && -difference > inbound.ReplayWindowSecs) {
		return nil, ErrReplay
	}
	address := recipient(text(data, "recipient"))
	if address == nil {
		return []ParsedEvent{}, nil
	}
	status := data.Get("delivery-status")
	var code *string
	if value := status.Get("code"); value != nil {
		switch value.Kind {
		case serdejson.Number:
			code = some(value.Num.String())
		case serdejson.String:
			code = some(value.Str)
		}
	}
	if code != nil && *code == "0" {
		code = nil
	}
	var message *string
	if status != nil {
		if m := text(status, "message"); m != nil && strings.TrimSpace(*m) != "" {
			message = diagnostic(m)
		}
		if message == nil {
			message = diagnostic(text(status, "description"))
		}
	}
	var enhanced *string
	if status != nil {
		enhanced = text(status, "enhanced-code")
	}
	if enhanced != nil && message != nil && strings.Contains(*message, *enhanced) {
		enhanced = nil
	}
	message = withCode(enhanced, message)
	response := withCode(code, message)
	var event ProviderEvent
	switch kind := orEmpty(text(data, "event")); kind {
	case "delivered":
		event = ProviderEvent{Kind: Delivered}
	case "complained":
		event = ProviderEvent{Kind: Complained}
	case "failed", "permanent_fail", "temporary_fail":
		permanent := isString(text(data, "severity"), "permanent") || kind == "permanent_fail"
		switch {
		case !permanent:
			event = deferred(response)
		case orEmpty(text(data, "reason")) == "old":
			// gave up after its retries: not a bad address
			event = bounced(false, response)
		case orEmpty(text(data, "reason")) == "espblock":
			event = bounced(true, policy(response))
		default:
			// `bounce`, `generic`, `suppress-*` (on Mailgun's own lists)
			event = bounced(true, response)
		}
	default:
		return []ParsedEvent{}, nil
	}
	messageID := bareID(text(data, "message", "headers", "message-id"))
	return []ParsedEvent{{
		ProviderMessageID: messageID,
		// `user-variables` is `[]` when the message had none
		Correlation: orbitValue(data.Get("user-variables")),
		MessageID:   messageID,
		Recipient:   *address,
		AtMs:        epochMillis(data.Get("timestamp")),
		Event:       event,
	}}, nil
}

// ---------------------------------------------------------------------------------- Resend

// resendEvents reads `{"type": "email.…", "created_at": …, "data": {email_id, message_id, to: […],
// bounce, tags}}`.
func resendEvents(body []byte) ([]ParsedEvent, error) {
	value, err := parseJSON(body)
	if err != nil {
		return nil, err
	}
	data := value.Get("data")
	bounce := data.Get("bounce")
	var reason *string
	if bounce != nil {
		if codes := bounce.Get("diagnosticCode"); codes != nil {
			switch codes.Kind {
			case serdejson.Array:
				for _, code := range codes.Arr {
					s, ok := code.AsStr()
					if !ok {
						continue
					}
					if reason = diagnostic(&s); reason != nil {
						break
					}
				}
			case serdejson.String:
				reason = diagnostic(&codes.Str)
			}
		}
		if reason == nil {
			reason = diagnostic(text(bounce, "message"))
		}
	}
	var event ProviderEvent
	switch orEmpty(text(value, "type")) {
	case "email.delivered":
		event = ProviderEvent{Kind: Delivered}
	case "email.complained":
		event = ProviderEvent{Kind: Complained}
	case "email.delivery_delayed":
		event = deferred(nil)
	case "email.bounced":
		event = bounced(isString(text(bounce, "type"), "Permanent"), reason)
	case "email.suppressed":
		// not sent: the address is on Resend's suppression list
		event = bounced(true, reason)
	case "email.failed":
		event = bounced(false, diagnostic(text(data, "failed", "reason")))
	default:
		return []ParsedEvent{}, nil
	}
	// `tags` is an object; a list of `{name, value}` is read too
	var correlation *string
	if tags := data.Get("tags"); tags != nil && tags.Kind == serdejson.Array {
		for _, tag := range tags.Arr {
			if isString(text(tag, "name"), "orbit") {
				if correlation = text(tag, "value"); correlation != nil {
					break
				}
			}
		}
	} else {
		correlation = orbitValue(tags)
	}
	atMs := isoMillis(text(value, "created_at"))
	var addresses []string
	if to := data.Get("to"); to != nil {
		switch to.Kind {
		case serdejson.Array:
			for _, item := range to.Arr {
				if s, ok := item.AsStr(); ok {
					if address := recipient(&s); address != nil {
						addresses = append(addresses, *address)
					}
				}
			}
		case serdejson.String:
			if address := recipient(&to.Str); address != nil {
				addresses = append(addresses, *address)
			}
		}
	}
	events := []ParsedEvent{}
	for _, address := range addresses {
		events = append(events, ParsedEvent{
			ProviderMessageID: bareID(text(data, "email_id")),
			Correlation:       correlation,
			MessageID:         bareID(text(data, "message_id")),
			Recipient:         address,
			AtMs:              atMs,
			Event:             event,
		})
	}
	return events, nil
}

// ---------------------------------------------------------------------------------- Postmark

// postmarkEvents reads one webhook: RecordType Bounce, SpamComplaint or Delivery.
func postmarkEvents(body []byte) ([]ParsedEvent, error) {
	value, err := parseJSON(body)
	if err != nil {
		return nil, err
	}
	details := diagnostic(text(value, "Details"))
	if details == nil {
		details = diagnostic(text(value, "Description"))
	}
	typeCode, hasTypeCode := value.Get("TypeCode").AsI64()
	var event ProviderEvent
	var address, at *string
	switch orEmpty(text(value, "RecordType")) {
	case "Delivery":
		event, address, at = ProviderEvent{Kind: Delivered}, text(value, "Recipient"), text(value, "DeliveredAt")
	case "SpamComplaint":
		event, address, at = ProviderEvent{Kind: Complained}, text(value, "Email"), text(value, "BouncedAt")
	case "Bounce":
		if !hasTypeCode {
			return []ParsedEvent{}, nil
		}
		switch typeCode {
		case 1, 100_000, 100_002:
			// HardBounce, BadEmailAddress, ManuallyDeactivated (Postmark will not send to it)
			event = bounced(true, details)
		case 100_006, 100_009:
			// Blocked (ISP block), DMARCPolicy
			event = bounced(true, policy(details))
		case 100_001:
			event = ProviderEvent{Kind: Complained}
		case 2:
			// Transient: delayed, Postmark keeps trying
			event = deferred(details)
		case 256, 4096:
			// DnsError, SoftBounce: not delivered, not a bad address
			event = bounced(false, details)
		default:
			// auto replies, unsubscribe requests, challenges, unknown: no change
			return []ParsedEvent{}, nil
		}
		address, at = text(value, "Email"), text(value, "BouncedAt")
	default:
		return []ParsedEvent{}, nil
	}
	recipientAddress := recipient(address)
	if recipientAddress == nil {
		return []ParsedEvent{}, nil
	}
	return []ParsedEvent{{
		ProviderMessageID: bareID(text(value, "MessageID")),
		Correlation:       orbitValue(value.Get("Metadata")),
		Recipient:         *recipientAddress,
		AtMs:              isoMillis(at),
		Event:             event,
	}}, nil
}

// ---------------------------------------------------------------------------------- SES

// sesEvents reads an SES notification (notificationType) or event (eventType): Bounce, Complaint,
// Delivery, DeliveryDelay.
func sesEvents(message string) ([]ParsedEvent, error) {
	value, err := serdejson.Parse([]byte(message))
	if err != nil {
		return nil, ErrMalformed("ses_notification")
	}
	kind := text(value, "notificationType")
	if kind == nil {
		kind = text(value, "eventType")
	}
	mailValue := value.Get("mail")
	providerMessageID := bareID(text(mailValue, "messageId"))
	messageID := bareID(text(mailValue, "commonHeaders", "messageId"))
	list := func(section, field string) []*serdejson.Value {
		if items := value.Path(section, field); items != nil && items.Kind == serdejson.Array {
			return items.Arr
		}
		return nil
	}
	at := func(section string) *int64 { return isoMillis(text(value, section, "timestamp")) }
	reported := func(item *serdejson.Value) *string {
		status, code := text(item, "status"), text(item, "diagnosticCode")
		if status != nil && code != nil && strings.Contains(*code, *status) {
			status = nil
		}
		return withCode(status, diagnostic(code))
	}
	events := []ParsedEvent{}
	push := func(address *string, atMs *int64, event ProviderEvent) {
		if address == nil {
			return
		}
		events = append(events, ParsedEvent{
			ProviderMessageID: providerMessageID,
			MessageID:         messageID,
			Recipient:         *address,
			AtMs:              atMs,
			Event:             event,
		})
	}
	switch orEmpty(kind) {
	case "Bounce":
		// Transient and Undetermined: SES stopped trying; not a bad address
		hard := isString(text(value, "bounce", "bounceType"), "Permanent")
		for _, item := range list("bounce", "bouncedRecipients") {
			push(recipient(text(item, "emailAddress")), at("bounce"), bounced(hard, reported(item)))
		}
	case "Complaint":
		for _, item := range list("complaint", "complainedRecipients") {
			push(recipient(text(item, "emailAddress")), at("complaint"), ProviderEvent{Kind: Complained})
		}
	case "Delivery":
		for _, item := range list("delivery", "recipients") {
			var address *string
			if s, ok := item.AsStr(); ok {
				address = recipient(&s)
			}
			push(address, at("delivery"), ProviderEvent{Kind: Delivered})
		}
	case "DeliveryDelay":
		for _, item := range list("deliveryDelay", "delayedRecipients") {
			push(recipient(text(item, "emailAddress")), at("deliveryDelay"), deferred(reported(item)))
		}
	}
	return events, nil
}

// ---------------------------------------------------------------------------------- Cloudflare

// cloudflareEvents reads a JSON array of queue message bodies (Orbit's Worker posts each batch), or
// one body.
func cloudflareEvents(body []byte) ([]ParsedEvent, error) {
	value, err := parseJSON(body)
	if err != nil {
		return nil, err
	}
	list, err := items(value)
	if err != nil {
		return nil, err
	}
	events := []ParsedEvent{}
	for _, item := range list {
		kind, ok := strings.CutPrefix(orEmpty(text(item, "type")), "cf.email.sending.")
		if !ok {
			continue
		}
		payload := item.Get("payload")
		address := recipient(text(payload, "recipient"))
		if address == nil {
			continue
		}
		response := diagnostic(text(payload, "delivery", "smtpResponse"))
		if response == nil {
			response = diagnostic(text(payload, "bounce", "reason"))
		}
		var event ProviderEvent
		switch kind {
		case "message.delivered":
			event = ProviderEvent{Kind: Delivered}
		case "message.deferred":
			event = deferred(response)
		case "message.bounced":
			// `bounce.type` `soft`: its retries ran out
			event = bounced(!isString(text(payload, "bounce", "type"), "soft"), response)
		case "message.failed":
			event = bounced(false, diagnostic(text(payload, "failure", "reason")))
		case "message.rejected":
			detail := diagnostic(text(payload, "rejection", "detail"))
			if detail == nil {
				detail = diagnostic(text(payload, "rejection", "reason"))
			}
			if isString(text(payload, "rejection", "reason"), "suppressed") {
				event = bounced(true, detail)
			} else {
				event = bounced(true, policy(detail))
			}
		case "message.complained":
			event = ProviderEvent{Kind: Complained}
		default:
			continue
		}
		events = append(events, ParsedEvent{
			ProviderMessageID: bareID(text(payload, "messageId")),
			Recipient:         *address,
			AtMs:              isoMillis(text(item, "metadata", "eventTimestamp")),
			Event:             event,
		})
	}
	return events, nil
}
