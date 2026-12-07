package inbound

import (
	"encoding/base64"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/internal/serdejson"
)

// Postmark inbound webhook with "Include raw email content in JSON payload" on (RawEmail). Postmark
// does not sign its requests: the webhook URL carries HTTP basic auth credentials that Orbit made.
// The envelope recipient is OriginalRecipient. Postmark retries until a 200 and stops on a 403.
// https://postmarkapp.com/developer/webhooks/inbound-webhook

// decodeStandardBase64 is base64's STANDARD engine: padding required and canonical, no line breaks
// (which encoding/base64 would skip).
func decodeStandardBase64(text string) ([]byte, bool) {
	if strings.ContainsAny(text, "\r\n") {
		return nil, false
	}
	out, err := base64.StdEncoding.Strict().DecodeString(text)
	return out, err == nil
}

// CheckAuth checks the Authorization header (`Basic …`) against the credentials, in constant time.
func CheckAuth(authorization *string, user, password string) error {
	if authorization == nil {
		return ErrUnauthorized
	}
	encoded, ok := strings.CutPrefix(*authorization, "Basic ")
	if !ok {
		return ErrUnauthorized
	}
	given, ok := decodeStandardBase64(strings.TrimSpace(encoded))
	if !ok || !same(given, []byte(user+":"+password)) {
		return ErrUnauthorized
	}
	return nil
}

// PostmarkVerifyAndParse checks the Authorization header (`Basic …`), then reads the message.
func PostmarkVerifyAndParse(authorization *string, body []byte, user, password string, maxRaw int) (Delivery, error) {
	if err := CheckAuth(authorization, user, password); err != nil {
		return Delivery{}, err
	}
	// JSON escapes can double a message's size
	if len(body) > maxRaw*2+1024*1024 {
		return Delivery{}, ErrTooLarge
	}
	var rawEmail, originalRecipient *string
	d := serdejson.NewDecoder(body)
	err := d.Struct(
		serdejson.Field{Name: "RawEmail", Default: true, Decode: func(d *serdejson.Decoder) (err error) {
			rawEmail, err = d.OptString()
			return err
		}},
		serdejson.Field{Name: "OriginalRecipient", Default: true, Decode: func(d *serdejson.Decoder) (err error) {
			originalRecipient, err = d.OptString()
			return err
		}},
	)
	if err == nil {
		err = d.End()
	}
	if err != nil {
		return Delivery{}, ErrMalformed("json")
	}
	if rawEmail == nil || *rawEmail == "" {
		return Delivery{}, ErrMalformed("raw_email_missing")
	}
	raw := []byte(*rawEmail)
	if len(raw) > maxRaw {
		return Delivery{}, ErrTooLarge
	}
	recipient := address(originalRecipient)
	if recipient == nil {
		return Delivery{}, ErrMalformed("original_recipient")
	}
	return Delivery{
		Raw: raw,
		// Postmark gives no envelope sender, and the header From is not one: SPF and DMARC must not
		// take the sender's own claim as the SPF domain
		Recipients: []string{*recipient},
		Spf:        SpfFromHeader(mail.SpfHeaderReceivedSpf),
	}, nil
}
