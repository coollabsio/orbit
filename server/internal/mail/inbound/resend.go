package inbound

import (
	"crypto/hmac"
	"crypto/sha256"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail/internal/serdejson"
)

// Resend inbound: the email.received webhook (signed by Svix) names the message; the server then
// fetches it with the Receiving API (GET /emails/receiving/{id}, raw.download_url).
// https://resend.com/docs/webhooks/emails/received https://docs.svix.com/receiving/verifying-payloads/how-manual

// ResendEvent is a received message, before its raw bytes are fetched.
type ResendEvent struct {
	EmailID string
	// Recipients is received_for: the envelope recipients.
	Recipients []string
	MailFrom   *string
}

// ResendVerifyWebhook checks the Svix headers (svix-id, svix-timestamp, svix-signature) with the
// endpoint secret (`whsec_…`) (VerifySvix), then reads the event. Other event types are
// Malformed("event_type").
func ResendVerifyWebhook(id, timestamp, signature *string, body []byte, secret string, now int64) (ResendEvent, error) {
	if err := VerifySvix(id, timestamp, signature, body, secret, now); err != nil {
		return ResendEvent{}, err
	}
	// the type first: events of other types have other data
	var kind string
	d := serdejson.NewDecoder(body)
	err := d.Struct(serdejson.Field{Name: "type", Decode: func(d *serdejson.Decoder) (err error) {
		kind, err = d.String()
		return err
	}})
	if err == nil {
		err = d.End()
	}
	if err != nil {
		return ResendEvent{}, ErrMalformed("json")
	}
	if kind != "email.received" {
		return ResendEvent{}, ErrMalformed("event_type")
	}
	var emailID string
	var from *string
	var receivedFor []string
	d = serdejson.NewDecoder(body)
	err = d.Struct(serdejson.Field{Name: "data", Decode: func(d *serdejson.Decoder) error {
		return d.Struct(
			serdejson.Field{Name: "email_id", Decode: func(d *serdejson.Decoder) (err error) {
				emailID, err = d.String()
				return err
			}},
			serdejson.Field{Name: "from", Option: true, Decode: func(d *serdejson.Decoder) (err error) {
				from, err = d.OptString()
				return err
			}},
			serdejson.Field{Name: "received_for", Default: true, Decode: func(d *serdejson.Decoder) (err error) {
				receivedFor, err = d.Strings()
				return err
			}},
		)
	}})
	if err == nil {
		err = d.End()
	}
	if err != nil {
		return ResendEvent{}, ErrMalformed("json")
	}
	// the headers' To and Cc are not the envelope (a Bcc copy, a mailing list): without
	// received_for there is nothing to deliver to
	if len(receivedFor) == 0 {
		return ResendEvent{}, ErrMalformed("no_envelope")
	}
	return ResendEvent{
		EmailID:    emailID,
		Recipients: recipients(receivedFor),
		MailFrom:   address(from),
	}, nil
}

// asciiFields is str::split_ascii_whitespace (space, \t, \n, \f, \r; not \v).
func asciiFields(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r'
	})
}

// VerifySvix checks the Svix headers: svix-signature holds one or more `v1,<base64>` HMAC-SHA256
// values of `{svix-id}.{svix-timestamp}.{body}`, keyed with the base64 part of the secret
// (`whsec_…`); the timestamp must be within ReplayWindowSecs. Svix signs each attempt anew. Used
// by events too.
func VerifySvix(id, timestamp, signature *string, body []byte, secret string, now int64) error {
	if id == nil || timestamp == nil || signature == nil {
		return ErrUnauthorized
	}
	trimmed := strings.TrimSpace(secret)
	key, ok := decodeStandardBase64(strings.TrimPrefix(trimmed, "whsec_"))
	if !ok {
		return ErrUnauthorized
	}
	signed := append([]byte(*id+"."+*timestamp+"."), body...)
	mac := hmac.New(sha256.New, key)
	mac.Write(signed)
	expected := mac.Sum(nil)
	valid := false
	for _, entry := range asciiFields(*signature) {
		encoded, ok := strings.CutPrefix(entry, "v1,")
		if !ok {
			continue
		}
		given, ok := decodeStandardBase64(encoded)
		if ok && hmac.Equal(given, expected) {
			valid = true
			break
		}
	}
	if !valid {
		return ErrUnauthorized
	}
	return Fresh(*timestamp, now)
}
