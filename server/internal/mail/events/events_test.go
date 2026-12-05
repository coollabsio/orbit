// Send route events (spec §5.5, §5.7): each provider's
// request is authenticated first, then read into events. The payloads follow each provider's
// documented examples.
package events_test

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail/events"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
)

// now is 2026-10-27T08:53:20Z.
const now = 1_793_091_200

func ms(v int64) *int64 { return &v }

func headers(pairs ...string) []events.Header {
	out := []events.Header{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, events.Header{Name: pairs[i], Value: pairs[i+1]})
	}
	return out
}

func mustParse(t *testing.T, kind events.EventKind, h []events.Header, body string, secret events.EventSecret) []events.ParsedEvent {
	t.Helper()
	list, err := events.VerifyAndParse(kind, h, []byte(body), secret, now)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func refused(t *testing.T, kind events.EventKind, h []events.Header, body string, secret events.EventSecret, want error) {
	t.Helper()
	_, err := events.VerifyAndParse(kind, h, []byte(body), secret, now)
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func equal(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Fatalf("got  %s\nwant %s", g, w)
	}
}

func bounced(hard bool, diagnostic string) events.ProviderEvent {
	return events.ProviderEvent{Kind: events.Bounced, Hard: hard, Diagnostic: s(diagnostic)}
}

// ---------------------------------------------------------------- PostShiba

const postshibaSecret = "postshiba-endpoint-secret"

// postshibaBounce is the bounce of the docs' example shape, with Orbit's correlation in unique_args.
var postshibaBounce = `[{"event":"bounce","email":"you@example.com","timestamp":` + strconv.Itoa(now-30) +
	`,"sg_event_id":"capsule-45","sg_message_id":"abc@capsule.test","smtp-id":"<abc@capsule.test>",` +
	`"response":"550 5.1.1 The email account that you tried to reach does not exist",` +
	`"reason":"550 5.1.1 The email account that you tried to reach does not exist","status":"5.1.1","type":"bounce",` +
	`"tenant_id":"default","from":"hello@mail.example.com","unique_args":{"orbit":"0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"},` +
	`"orbit":"0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"}]`

func postshibaHeaders(body string, timestamp int64, secret string) []events.Header {
	ts := strconv.FormatInt(timestamp, 10)
	return headers("X-Capsule-Timestamp", ts, "X-Capsule-Signature", "sha256="+hmacHex([]byte(secret), ts+"."+body))
}

func TestPostshibaValidSignatureParses(t *testing.T) {
	list := mustParse(t, events.Postshiba, postshibaHeaders(postshibaBounce, now, postshibaSecret), postshibaBounce, events.HmacSecret(postshibaSecret))
	equal(t, list, []events.ParsedEvent{{
		ProviderMessageID: s("abc@capsule.test"), Correlation: s("0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"),
		MessageID: s("abc@capsule.test"), Recipient: "you@example.com", AtMs: ms((now - 30) * 1000),
		Event: bounced(true, "550 5.1.1 The email account that you tried to reach does not exist"),
	}})
}

func TestPostshibaBadSignatureRejected(t *testing.T) {
	secret := events.HmacSecret(postshibaSecret)
	refused(t, events.Postshiba, postshibaHeaders(postshibaBounce, now, "another-secret"), postshibaBounce, secret, events.ErrUnauthorized)
	changed := strings.Replace(postshibaBounce, "you@example.com", "me@example.com", 1)
	refused(t, events.Postshiba, postshibaHeaders(postshibaBounce, now, postshibaSecret), changed, secret, events.ErrUnauthorized)
	refused(t, events.Postshiba, nil, postshibaBounce, secret, events.ErrUnauthorized)
}

func TestPostshibaBlockedComplaintAndOtherEvents(t *testing.T) {
	body := `[{"event":"bounce","type":"blocked","email":"a@example.com","timestamp":1793091200,"response":"554 Message rejected due to policy"},` +
		`{"event":"spamreport","email":"b@example.com","timestamp":1793091200},` +
		`{"event":"deferred","email":"c@example.com","timestamp":1793091200,"response":"451 4.2.0 Try later"},` +
		`{"event":"processed","email":"d@example.com","timestamp":1793091200},` +
		`{"event":"delivered","email":"e@example.com","timestamp":1793091200,"response":"250 2.0.0 OK"}]`
	list := mustParse(t, events.Postshiba, postshibaHeaders(body, now, postshibaSecret), body, events.HmacSecret(postshibaSecret))
	type kind struct {
		Recipient string
		Event     events.ProviderEvent
	}
	got := []kind{}
	for _, e := range list {
		got = append(got, kind{e.Recipient, e.Event})
	}
	equal(t, got, []kind{
		{"a@example.com", bounced(true, "5.7.1 554 Message rejected due to policy")},
		{"b@example.com", events.ProviderEvent{Kind: events.Complained}},
		{"c@example.com", events.ProviderEvent{Kind: events.Deferred, Diagnostic: s("451 4.2.0 Try later")}},
		{"e@example.com", events.ProviderEvent{Kind: events.Delivered}},
	})
}

func TestOldTimestampRejected(t *testing.T) {
	// PostShiba signs each attempt anew: 5 minutes
	old := int64(now - 6*60)
	refused(t, events.Postshiba, postshibaHeaders(postshibaBounce, old, postshibaSecret), postshibaBounce, events.HmacSecret(postshibaSecret), events.ErrReplay)
	refused(t, events.Mailgun, nil, mailgunBody(old, mailgunKey, mailgunFailed()), events.HmacSecret(mailgunKey), events.ErrReplay)
	body := resendBounced()
	refused(t, events.Resend, svixHeaders("msg_1", old, body, svixKey), body, events.HmacSecret(svixSecret()), events.ErrReplay)
	body = cloudflareBody
	refused(t, events.Cloudflare, cloudflareHeaders(body, old, cfSecret), body, events.HmacSecret(cfSecret), events.ErrReplay)
	// SNS keeps its signing time across retries: two hours
	_, err := events.VerifySnsEvents(signedSns(sesFields(sesBounce, "2026-10-27T05:00:00.000Z"), "Notification"), topic, signer().certPEM, now)
	if !errors.Is(err, events.ErrReplay) {
		t.Fatalf("error %v", err)
	}
}

// ---------------------------------------------------------------- Mailgun

const mailgunKey = "key-mailgun-webhook-signing"

// mailgunFailed is the docs' "Permanent Failed Event", with Orbit's user-variables.
func mailgunFailed() map[string]any {
	return map[string]any{
		"event": "failed", "id": "2kFItcrLQuKTdp-Ia2Xr7w", "timestamp": json.Number("1793091170.5923693"),
		"message": map[string]any{"attachments": []any{}, "headers": map[string]any{
			"message-id": "20260212174255.58bbb7ce85a423e5@mailgun.com", "from": "Sample Sender <sender@sample.mailgun.com>",
			"to": "badrecipient@sample.mailgun.com", "subject": "Sample webhook payload"}, "size": 384},
		"log-level": "error", "recipient": "badrecipient@sample.mailgun.com", "recipient-domain": "sample.mailgun.com",
		"reason": "bounce", "severity": "permanent",
		"delivery-status": map[string]any{"attempt-no": 1, "code": 550,
			"message": "5.5.0 Requested action not taken: mailbox unavailable (S2017062302).", "description": nil,
			"enhanced-code": "5.5.0", "bounce-type": "hard"},
		"user-variables": map[string]any{"orbit": "0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"},
	}
}

func mailgunBody(timestamp int64, key string, data map[string]any) string {
	const token = "a8ce0edb2dd8301dee6c2405235584e45aa91d1e9f979f3de0"
	ts := strconv.FormatInt(timestamp, 10)
	out, _ := json.Marshal(map[string]any{
		"signature":  map[string]any{"timestamp": ts, "token": token, "signature": hmacHex([]byte(key), ts+token)},
		"event-data": data,
	})
	return string(out)
}

func TestMailgunValidSignatureParses(t *testing.T) {
	secret := events.HmacSecret(mailgunKey)
	list := mustParse(t, events.Mailgun, nil, mailgunBody(now, mailgunKey, mailgunFailed()), secret)
	equal(t, list, []events.ParsedEvent{{
		ProviderMessageID: s("20260212174255.58bbb7ce85a423e5@mailgun.com"), Correlation: s("0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"),
		MessageID: s("20260212174255.58bbb7ce85a423e5@mailgun.com"), Recipient: "badrecipient@sample.mailgun.com",
		AtMs: ms(1_793_091_170_592), Event: bounced(true, "550 5.5.0 Requested action not taken: mailbox unavailable (S2017062302)."),
	}})
	// a temporary failure, with no user variables ([])
	data := mailgunFailed()
	data["severity"], data["user-variables"] = "temporary", []any{}
	list = mustParse(t, events.Mailgun, nil, mailgunBody(now, mailgunKey, data), secret)
	if list[0].Event.Kind != events.Deferred || list[0].Correlation != nil {
		t.Fatalf("event %+v", list[0])
	}
	// a complaint; an open is not an event Orbit uses
	for kind, expected := range map[string]int{"complained": 1, "opened": 0} {
		data := mailgunFailed()
		data["event"] = kind
		if list := mustParse(t, events.Mailgun, nil, mailgunBody(now, mailgunKey, data), secret); len(list) != expected {
			t.Fatalf("%s: %d events", kind, len(list))
		}
	}
}

func TestMailgunBadSignatureRejected(t *testing.T) {
	refused(t, events.Mailgun, nil, mailgunBody(now, "another-key", mailgunFailed()), events.HmacSecret(mailgunKey), events.ErrUnauthorized)
	// the signature covers only timestamp and token: no signature object, no event
	refused(t, events.Mailgun, nil, `{"event-data":{}}`, events.HmacSecret(mailgunKey), events.ErrUnauthorized)
}

// ---------------------------------------------------------------- Resend (Svix)

var svixKey = []byte("resend-svix-key-0123456789abcdef")

func svixSecret() string { return "whsec_" + b64(svixKey) }

func svixHeaders(id string, timestamp int64, body string, key []byte) []events.Header {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(timestamp, 10) + "." + body))
	return headers("svix-id", id, "svix-timestamp", strconv.FormatInt(timestamp, 10), "svix-signature", "v1,"+b64(mac.Sum(nil)))
}

// resendBounced is the docs' email.bounced example.
func resendBounced() string {
	out, _ := json.Marshal(map[string]any{
		"type": "email.bounced", "created_at": "2026-10-27T08:52:12.126Z",
		"data": map[string]any{
			"broadcast_id": "8b146471-e88e-4322-86af-016cd36fd216", "created_at": "2026-10-27T08:52:11.894719+00:00",
			"email_id": "56761188-7520-42d8-8898-ff6fc54ce618", "message_id": "<0190d0c4.abc@one.test>",
			"from": "Acme <onboarding@resend.dev>", "to": []string{"delivered@resend.dev"}, "subject": "Sending this example",
			"bounce": map[string]any{
				"diagnosticCode": []string{"smtp; 550 5.1.1 user unknown"},
				"message":        "The recipient's email address is on the suppression list because it has a recent history of producing hard bounces.",
				"subType":        "General", "type": "Permanent",
			},
			"tags": map[string]any{"category": "confirm_email"},
		},
	})
	return string(out)
}

func TestResendValidSignatureParses(t *testing.T) {
	body, secret := resendBounced(), events.HmacSecret(svixSecret())
	list := mustParse(t, events.Resend, svixHeaders("msg_1", now, body, svixKey), body, secret)
	equal(t, list, []events.ParsedEvent{{
		ProviderMessageID: s("56761188-7520-42d8-8898-ff6fc54ce618"), MessageID: s("0190d0c4.abc@one.test"),
		Recipient: "delivered@resend.dev", AtMs: ms(1_793_091_132_126), Event: bounced(true, "550 5.1.1 user unknown"),
	}})
	// a complaint, a delay, and an event Orbit does not use
	for kind, expected := range map[string]*events.ProviderEvent{
		"email.complained":       {Kind: events.Complained},
		"email.delivery_delayed": {Kind: events.Deferred},
		"email.opened":           nil,
	} {
		body := strings.Replace(body, "email.bounced", kind, 1)
		list := mustParse(t, events.Resend, svixHeaders("msg_2", now, body, svixKey), body, secret)
		var got *events.ProviderEvent
		if len(list) > 0 {
			got = &list[0].Event
		}
		equal(t, got, expected)
	}
}

func TestResendBadSignatureRejected(t *testing.T) {
	body, secret := resendBounced(), events.HmacSecret(svixSecret())
	refused(t, events.Resend, svixHeaders("msg_1", now, body, []byte("another-key")), body, secret, events.ErrUnauthorized)
	// signed for another message ID
	signed := svixHeaders("msg_1", now, body, svixKey)
	signed[0].Value = "msg_2"
	refused(t, events.Resend, signed, body, secret, events.ErrUnauthorized)
}

// ---------------------------------------------------------------- Postmark

func postmarkAuth(user, password string) []events.Header {
	return headers("Authorization", "Basic "+b64([]byte(user+":"+password)))
}

// postmarkBounce (the docs' bounce webhook example) and snsCertURL are shared with the corpus generator.

var postmarkSecret = events.BasicSecret{User: "orbit", Password: "s3cret-webhook"}

func TestPostmarkValidSignatureParses(t *testing.T) {
	auth := postmarkAuth("orbit", "s3cret-webhook")
	equal(t, mustParse(t, events.Postmark, auth, postmarkBounce, postmarkSecret), []events.ParsedEvent{{
		ProviderMessageID: s("883953f4-6105-42a2-a16a-77a8eac79483"), Correlation: s("0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"),
		Recipient: "john@example.com", AtMs: ms(1_572_971_634_907), Event: bounced(true, "Test bounce details"),
	}})
	// the spam complaint webhook
	complaint := strings.Replace(strings.Replace(postmarkBounce, `"RecordType": "Bounce"`, `"RecordType": "SpamComplaint"`, 1), `"TypeCode": 1`, `"TypeCode": 100001`, 1)
	if list := mustParse(t, events.Postmark, auth, complaint, postmarkSecret); list[0].Event.Kind != events.Complained {
		t.Fatalf("event %+v", list[0])
	}
	// an ISP block bounces, as a policy refusal; an auto reply changes nothing
	block := mustParse(t, events.Postmark, auth, strings.Replace(postmarkBounce, `"TypeCode": 1`, `"TypeCode": 100006`, 1), postmarkSecret)
	equal(t, block[0].Event, bounced(true, "5.7.1 Test bounce details"))
	if list := mustParse(t, events.Postmark, auth, strings.Replace(postmarkBounce, `"TypeCode": 1`, `"TypeCode": 64`, 1), postmarkSecret); len(list) != 0 {
		t.Fatalf("events %+v", list)
	}
}

func TestPostmarkBadSignatureRejected(t *testing.T) {
	for _, wrong := range [][]events.Header{postmarkAuth("orbit", "guess"), postmarkAuth("other", "s3cret-webhook"), nil} {
		refused(t, events.Postmark, wrong, postmarkBounce, postmarkSecret, events.ErrUnauthorized)
	}
}

// ---------------------------------------------------------------- Amazon SES (SNS)

const topic = "arn:aws:sns:us-east-1:123456789012:orbit-events"

type snsSigner struct {
	certPEM []byte
	key     *rsa.PrivateKey
}

// signer is an RSA certificate like SNS's and its key (made once: RSA key generation is slow).
var signer = sync.OnceValue(func() snsSigner {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "sns.amazonaws.com"}, DNSNames: []string{"sns.amazonaws.com"},
		NotBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	return snsSigner{certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key: key}
})

// sesBounce is the docs' bounce notification example.
const sesBounce = `{"notificationType":"Bounce","bounce":{"feedbackId":"0100015e6ac11a54-d4f7f2b3-3a1e-4f7c-a5d4-2e7c1e8e7a5c-000000","bounceType":"Permanent","bounceSubType":"General","bouncedRecipients":[{"emailAddress":"recipient@example.com","action":"failed","status":"5.1.1","diagnosticCode":"smtp; 550 5.1.1 user unknown"}],"timestamp":"2026-10-27T08:52:00.000Z","remoteMtaIp":"127.0.2.0","reportingMTA":"dsn; a8-70.smtp-out.amazonses.com"},"mail":{"timestamp":"2026-10-27T08:51:58.000Z","source":"john@example.com","sendingAccountId":"123456789012","messageId":"00000138111222aa-33322211-cccc-cccc-cccc-ddddaaaa0680-000000","destination":["recipient@example.com"],"commonHeaders":{"messageId":"<0190d0c4.abc@one.test>"}}}`

func sesFields(message, timestamp string) [][2]string {
	return [][2]string{{"Message", message}, {"MessageId", "m-1"}, {"Timestamp", timestamp}, {"TopicArn", topic}, {"Type", "Notification"}}
}

func signedSns(fields [][2]string, kind string) []byte {
	var text strings.Builder
	for _, f := range fields {
		text.WriteString(f[0] + "\n" + f[1] + "\n")
	}
	sum := sha256.Sum256([]byte(text.String()))
	signature, err := rsa.SignPKCS1v15(rand.Reader, signer().key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	body := map[string]any{"Type": kind, "SignatureVersion": "2", "Signature": b64(signature), "SigningCertURL": snsCertURL}
	for _, f := range fields {
		body[f[0]] = f[1]
	}
	out, _ := json.Marshal(body)
	return out
}

func TestSesValidSignatureParses(t *testing.T) {
	body := signedSns(sesFields(sesBounce, "2026-10-27T08:52:01.000Z"), "Notification")
	if url, err := events.SnsCertURL(body, topic); err != nil || url != snsCertURL {
		t.Fatalf("cert URL %q, %v", url, err)
	}
	result, err := events.VerifySnsEvents(body, topic, signer().certPEM, now)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, result, events.SnsEvents{Events: []events.ParsedEvent{{
		ProviderMessageID: s("00000138111222aa-33322211-cccc-cccc-cccc-ddddaaaa0680-000000"), MessageID: s("0190d0c4.abc@one.test"),
		Recipient: "recipient@example.com", AtMs: ms(1_793_091_120_000), Event: bounced(true, "550 5.1.1 user unknown"),
	}}})
	// the same through the common entry point
	list, err := events.VerifyAndParse(events.Ses, nil, body, events.SnsSecret{TopicArn: topic, CertPem: signer().certPEM}, now)
	if err != nil || len(list) != 1 {
		t.Fatalf("%d events, %v", len(list), err)
	}
	// a complaint (configuration set event publishing names it eventType)
	complaint := `{"eventType":"Complaint","complaint":{"complainedRecipients":[{"emailAddress":"recipient@example.com"}],"timestamp":"2026-10-27T08:52:00.000Z","complaintFeedbackType":"abuse"},"mail":{"messageId":"00000138111222aa-33322211-cccc-cccc-cccc-ddddaaaa0680-000000"}}`
	result, err = events.VerifySnsEvents(signedSns(sesFields(complaint, "2026-10-27T08:52:01.000Z"), "Notification"), topic, signer().certPEM, now)
	if err != nil || result.Events[0].Event.Kind != events.Complained {
		t.Fatalf("%+v, %v", result, err)
	}
}

func TestSesSubscriptionConfirmationIsReturnedAfterTheSignature(t *testing.T) {
	const subscribe = "https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription&Token=t"
	body := signedSns([][2]string{{"Message", "You have chosen to subscribe"}, {"MessageId", "m-2"}, {"SubscribeURL", subscribe},
		{"Timestamp", "2026-10-27T08:52:01.000Z"}, {"Token", "t"}, {"TopicArn", topic}, {"Type", "SubscriptionConfirmation"}}, "SubscriptionConfirmation")
	result, err := events.VerifySnsEvents(body, topic, signer().certPEM, now)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, result, events.SnsEvents{Confirm: true, SubscribeURL: subscribe})
}

func TestSesBadSignatureRejected(t *testing.T) {
	body := string(signedSns(sesFields(sesBounce, "2026-10-27T08:52:01.000Z"), "Notification"))
	// one changed byte of the message
	changed := strings.Replace(body, "recipient@example.com", "recipiunt@example.com", 1)
	if _, err := events.VerifySnsEvents([]byte(changed), topic, signer().certPEM, now); !errors.Is(err, events.ErrUnauthorized) {
		t.Fatalf("changed: %v", err)
	}
	// another topic: SNS signs every topic's messages; its certificate is not even fetched
	const attacker = "arn:aws:sns:us-east-1:999999999999:attacker"
	if _, err := events.SnsCertURL([]byte(body), attacker); !errors.Is(err, events.ErrUnauthorized) {
		t.Fatalf("cert URL of another topic: %v", err)
	}
	if _, err := events.VerifySnsEvents([]byte(body), attacker, signer().certPEM, now); !errors.Is(err, events.ErrUnauthorized) {
		t.Fatalf("another topic: %v", err)
	}
	// a certificate that is not on an SNS host is not fetched
	elsewhere := strings.Replace(body, snsCertURL, "https://evil.example/cert.pem", 1)
	if _, err := events.SnsCertURL([]byte(elsewhere), topic); !errors.Is(err, events.ErrUnauthorized) {
		t.Fatalf("elsewhere: %v", err)
	}
}

// ---------------------------------------------------------------- Cloudflare (Worker)

const cfSecret = "cloudflare-event-secret"

// cloudflareBody is a batch the Worker posts: the docs' message.bounced example.
const cloudflareBody = `[{"type":"cf.email.sending.message.bounced","source":{"type":"email.sending","zoneId":"023e105f4ecef8ad9ca31a8372d0c353","domain":"send.example.com"},"payload":{"eventId":"0190d0c4-7ea1-7af2-8b88-c1d2e3f4a5b6","messageId":"0101018f7d0c4d9a-msg-bounced","sender":"receipts@send.example.com","recipient":"user@example.net","subject":"Your receipt","terminal":true,"delivery":{"status":"bounced","provider":"external_smtp","smtpStatusCode":"550","smtpEnhancedStatusCode":"5.1.1","smtpResponse":"550 5.1.1 User unknown"},"bounce":{"type":"hard","classification":"permanent_failure","reason":"550 5.1.1 User unknown"}},"metadata":{"accountId":"f9f79265f388666de8122cfb508d7776","eventSchemaVersion":1,"eventTimestamp":"2026-10-27T08:52:00.132Z"}},{"type":"cf.email.sending.message.complained","payload":{"messageId":"0101018f7d0c4d9a-msg-complained","recipient":"user2@example.net","complaint":{"type":"abuse"}},"metadata":{"eventTimestamp":"2026-10-27T08:52:00.132Z"}}]`

func cloudflareHeaders(body string, timestamp int64, secret string) []events.Header {
	ts := strconv.FormatInt(timestamp, 10)
	return headers("x-orbit-timestamp", ts, "x-orbit-signature", hmacHex([]byte(secret), ts+"."+body))
}

func TestCloudflareValidSignatureParses(t *testing.T) {
	list := mustParse(t, events.Cloudflare, cloudflareHeaders(cloudflareBody, now, cfSecret), cloudflareBody, events.HmacSecret(cfSecret))
	equal(t, list[0], events.ParsedEvent{
		ProviderMessageID: s("0101018f7d0c4d9a-msg-bounced"), Recipient: "user@example.net",
		AtMs: ms(1_793_091_120_132), Event: bounced(true, "550 5.1.1 User unknown"),
	})
	if list[1].Event.Kind != events.Complained || list[1].Recipient != "user2@example.net" {
		t.Fatalf("event %+v", list[1])
	}
}

func TestCloudflareBadSignatureRejected(t *testing.T) {
	for _, c := range []struct {
		headers []events.Header
		secret  string
	}{
		{cloudflareHeaders(cloudflareBody, now, "another-secret"), cfSecret},
		{cloudflareHeaders(cloudflareBody, now, cfSecret), "rotated-secret"},
		{nil, cfSecret},
	} {
		refused(t, events.Cloudflare, c.headers, cloudflareBody, events.HmacSecret(c.secret), events.ErrUnauthorized)
	}
}

func TestCloudflareWorkerScriptPostsSignedEventBatches(t *testing.T) {
	for _, part := range []string{"async queue(batch, env)", "env.ORBIT_EVENTS_URL", "env.ORBIT_EVENT_SECRET || env.ORBIT_SIGNING_SECRET",
		"batch.messages.map((message) => message.body)", `timestamp + "." + body`, "x-orbit-timestamp", "x-orbit-signature", "if (!response.ok) throw"} {
		if !strings.Contains(inbound.WorkerScript, part) {
			t.Errorf("script lacks %s", part)
		}
	}
}

func TestASecretOfAnotherKindIsRefused(t *testing.T) {
	refused(t, events.Postshiba, postshibaHeaders(postshibaBounce, now, postshibaSecret), postshibaBounce, postmarkSecret, events.ErrUnauthorized)
}
