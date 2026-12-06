package inbound

import (
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/internal/serdejson"
)

// PostShiba inbound: an inbox's JSON webhook (signed with the inbox's webhook_secret) names the
// message; the server then fetches its raw MIME with the Inbound messages API
// (GET /api/v1/inboxes/{inbox_id}/inbound_messages/{id}, `raw`). The JSON webhook has no raw
// message, and PostShiba keeps `raw` only until the webhook succeeds, so the fetch happens while the
// webhook waits for its answer.
// https://www.postshiba.com/docs/webhooks/verify-webhooks-requests

// PostshibaEvent is a received message, before its raw bytes are fetched.
type PostshibaEvent struct {
	MessageID string
	InboxID   string
	// Recipients is envelope.rcpt_to: the envelope recipients.
	Recipients []string
	// MailFrom is envelope.mail_from.
	MailFrom *string
	// Spf is authentication.spf, which PostShiba measured on receipt.
	Spf *mail.ProviderSpf
}

// postshibaVerdict reads PostShiba's SPF result name.
func postshibaVerdict(result string) (mail.Verdict, bool) {
	switch asciiLower(strings.TrimSpace(result)) {
	case "pass":
		return mail.VerdictPass, true
	case "fail", "hardfail":
		return mail.VerdictFail, true
	case "softfail":
		return mail.VerdictSoftFail, true
	case "neutral":
		return mail.VerdictNeutral, true
	case "none":
		return mail.VerdictNone, true
	case "temperror":
		return mail.VerdictTempError, true
	case "permerror":
		return mail.VerdictPermError, true
	}
	return "", false
}

// asciiLower is str::to_ascii_lowercase.
func asciiLower(text string) string {
	out := []byte(text)
	for i, c := range out {
		if c >= 'A' && c <= 'Z' {
			out[i] = c + 'a' - 'A'
		}
	}
	return string(out)
}

// pathSafe: a PostShiba id goes into the API path, so letters, digits, `-` and `_` only.
func pathSafe(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type postshibaSpf struct {
	result string
	domain *string
}

type postshibaPayload struct {
	id, inboxID string
	hasEnvelope bool
	mailFrom    *string
	rcptTo      []string // nil: Recipients::None
	spf         *postshibaSpf
}

func decodePostshibaPayload(body []byte) (postshibaPayload, error) {
	var p postshibaPayload
	d := serdejson.NewDecoder(body)
	err := d.Struct(
		serdejson.Field{Name: "id", Decode: func(d *serdejson.Decoder) (err error) {
			p.id, err = d.String()
			return err
		}},
		serdejson.Field{Name: "inbox_id", Decode: func(d *serdejson.Decoder) (err error) {
			p.inboxID, err = d.String()
			return err
		}},
		serdejson.Field{Name: "envelope", Option: true, Decode: func(d *serdejson.Decoder) error {
			if null, err := d.Null(); null || err != nil {
				return err
			}
			p.hasEnvelope = true
			return d.Struct(
				serdejson.Field{Name: "mail_from", Option: true, Decode: func(d *serdejson.Decoder) (err error) {
					p.mailFrom, err = d.OptString()
					return err
				}},
				// `rcpt_to` is one address in PostShiba's docs; a list is read too (untagged enum)
				serdejson.Field{Name: "rcpt_to", Default: true, Decode: func(d *serdejson.Decoder) error {
					value, err := d.Value()
					if err != nil {
						return err
					}
					switch value.Kind {
					case serdejson.String:
						p.rcptTo = []string{value.Str}
					case serdejson.Array:
						p.rcptTo = []string{}
						for _, item := range value.Arr {
							if item.Kind != serdejson.String {
								return &serdejson.Error{Msg: "data did not match any variant"}
							}
							p.rcptTo = append(p.rcptTo, item.Str)
						}
					case serdejson.Null:
						p.rcptTo = nil
					default:
						return &serdejson.Error{Msg: "data did not match any variant"}
					}
					return nil
				}},
			)
		}},
		serdejson.Field{Name: "authentication", Option: true, Decode: func(d *serdejson.Decoder) error {
			if null, err := d.Null(); null || err != nil {
				return err
			}
			return d.Struct(serdejson.Field{Name: "spf", Option: true, Decode: func(d *serdejson.Decoder) error {
				if null, err := d.Null(); null || err != nil {
					return err
				}
				spf := &postshibaSpf{}
				p.spf = spf
				return d.Struct(
					serdejson.Field{Name: "result", Decode: func(d *serdejson.Decoder) (err error) {
						spf.result, err = d.String()
						return err
					}},
					serdejson.Field{Name: "domain", Default: true, Decode: func(d *serdejson.Decoder) (err error) {
						spf.domain, err = d.OptString()
						return err
					}},
				)
			}})
		}},
	)
	if err == nil {
		err = d.End()
	}
	return p, err
}

// PostshibaVerifyWebhook checks X-Capsule-Signature (`sha256=` and the hex HMAC-SHA256 of
// `{timestamp}.{body}`, keyed with the inbox's webhook secret) and X-Capsule-Timestamp, then reads
// the event. Each attempt, a retry too, is signed with a new timestamp.
func PostshibaVerifyWebhook(timestamp, signature *string, body []byte, secret string, now int64) (PostshibaEvent, error) {
	if err := VerifyCapsule(timestamp, signature, body, secret, now); err != nil {
		return PostshibaEvent{}, err
	}
	payload, err := decodePostshibaPayload(body)
	if err != nil {
		return PostshibaEvent{}, ErrMalformed("json")
	}
	if !pathSafe(payload.id) || !pathSafe(payload.inboxID) {
		return PostshibaEvent{}, ErrMalformed("id")
	}
	if !payload.hasEnvelope {
		return PostshibaEvent{}, ErrMalformed("no_envelope")
	}
	// the headers' To and Cc are not the envelope (a Bcc copy, a mailing list)
	envelope := recipients(payload.rcptTo)
	if len(envelope) == 0 {
		return PostshibaEvent{}, ErrMalformed("no_envelope")
	}
	var spf *mail.ProviderSpf
	if payload.spf != nil {
		if verdict, ok := postshibaVerdict(payload.spf.result); ok {
			domain := ""
			if payload.spf.domain != nil {
				domain = *payload.spf.domain
			}
			spf = &mail.ProviderSpf{Verdict: verdict, Domain: strings.TrimSpace(domain)}
		}
	}
	return PostshibaEvent{
		MessageID:  payload.id,
		InboxID:    payload.inboxID,
		Recipients: envelope,
		MailFrom:   address(payload.mailFrom),
		Spf:        spf,
	}, nil
}

// VerifyCapsule checks X-Capsule-Signature (`sha256=` and the hex HMAC-SHA256 of
// `{timestamp}.{body}`) and X-Capsule-Timestamp (within ReplayWindowSecs). Inbox webhooks and
// delivery event webhooks are signed the same way, each with its own secret. Used by events too.
func VerifyCapsule(timestamp, signature *string, body []byte, secret string, now int64) error {
	if timestamp == nil || signature == nil {
		return ErrUnauthorized
	}
	sig := strings.TrimSpace(*signature)
	sig = strings.TrimPrefix(sig, "sha256=")
	signed := append([]byte(strings.TrimSpace(*timestamp)+"."), body...)
	if err := VerifyHexHmac([]byte(strings.TrimSpace(secret)), signed, sig); err != nil {
		return err
	}
	return Fresh(*timestamp, now)
}
