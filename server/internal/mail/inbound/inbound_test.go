// Provider deliveries (provider intake design §2, §6):
// each provider's request is authenticated first, then the raw message, the envelope and the SPF
// source are read from it. The golden corpus (package events) covers the edge cases.
package inbound_test

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
)

const (
	now    = 1_793_000_000
	maxRaw = 1024 * 1024
	raw    = "Received-SPF: pass (provider) envelope-from=\"ann@sender.example\";\r\n" +
		"Received: from mx.sender.example by mx.provider.example;\r\n" +
		"From: Ann <ann@sender.example>\r\nTo: team@orbit.example\r\nSubject: Hi\r\n\r\nHello\r\n"
)

func s(text string) *string { return &text }

func hmacHex(key []byte, message string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func assertDelivery(t *testing.T, d inbound.Delivery, recipients ...string) {
	t.Helper()
	if string(d.Raw) != raw || d.MailFrom == nil || *d.MailFrom != "ann@sender.example" || !reflect.DeepEqual(d.Recipients, recipients) {
		t.Fatalf("delivery %+v", d)
	}
}

// ---------------------------------------------------------------- Cloudflare

var cfSecret = []byte("cloudflare-signing-secret")

func cloudflareEnvelope(body, to string, timestamp int64, secret []byte) inbound.CloudflareEnvelope {
	ts := strconv.FormatInt(timestamp, 10)
	from, to := "ann%40sender.example", strings.ReplaceAll(to, "@", "%40")
	sum := sha256.Sum256([]byte(body))
	sig := hmacHex(secret, ts+"."+from+"."+to+"."+hex.EncodeToString(sum[:]))
	return inbound.CloudflareEnvelope{Timestamp: s(ts), Signature: s(sig), From: s(from), To: s(to)}
}

func TestCloudflareDeliveryIsReadAfterItsSignature(t *testing.T) {
	// the envelope recipient need not be in the headers (Bcc)
	d, err := inbound.CloudflareVerifyAndParse(cloudflareEnvelope(raw, "bcc-only@orbit.example", now-10, cfSecret), []byte(raw), cfSecret, now, maxRaw)
	if err != nil {
		t.Fatal(err)
	}
	assertDelivery(t, d, "bcc-only@orbit.example")
	if d.Spf != inbound.SpfFromHeader(mail.SpfHeaderReceivedSpf) {
		t.Fatalf("spf %+v", d.Spf)
	}
}

func TestCloudflareRefusesWrongSecretChangedBodyOrEnvelopeAndOldRequest(t *testing.T) {
	wrong := cloudflareEnvelope(raw, "team@orbit.example", now, []byte("another-secret"))
	_, err := inbound.CloudflareVerifyAndParse(wrong, []byte(raw), cfSecret, now, maxRaw)
	wantErr(t, err, inbound.ErrUnauthorized)

	good := cloudflareEnvelope(raw, "team@orbit.example", now, cfSecret)
	_, err = inbound.CloudflareVerifyAndParse(good, []byte(raw+"more"), cfSecret, now, maxRaw)
	wantErr(t, err, inbound.ErrUnauthorized)
	other := good
	other.To = s("ceo%40orbit.example")
	_, err = inbound.CloudflareVerifyAndParse(other, []byte(raw), cfSecret, now, maxRaw)
	wantErr(t, err, inbound.ErrUnauthorized)
	missing := good
	missing.Signature = nil
	_, err = inbound.CloudflareVerifyAndParse(missing, []byte(raw), cfSecret, now, maxRaw)
	wantErr(t, err, inbound.ErrUnauthorized)

	old := cloudflareEnvelope(raw, "team@orbit.example", now-6*60, cfSecret)
	_, err = inbound.CloudflareVerifyAndParse(old, []byte(raw), cfSecret, now, maxRaw)
	wantErr(t, err, inbound.ErrReplay)
}

func TestCloudflareRefusesAMessageOverTheLimit(t *testing.T) {
	big := raw + strings.Repeat("x", 2000)
	_, err := inbound.CloudflareVerifyAndParse(cloudflareEnvelope(big, "team@orbit.example", now, cfSecret), []byte(big), cfSecret, now, 1000)
	wantErr(t, err, inbound.ErrTooLarge)
}

func TestCloudflareWorkerScriptSignsTheWayOrbitChecks(t *testing.T) {
	for _, part := range []string{"env.ORBIT_WEBHOOK_URL", "env.ORBIT_SIGNING_SECRET", "x-orbit-timestamp", "x-orbit-signature",
		"x-orbit-from", "x-orbit-to", "SHA-256", "setReject"} {
		if !strings.Contains(inbound.WorkerScript, part) {
			t.Errorf("script lacks %s", part)
		}
	}
	// the raw message goes as the body: no base64 or JSON copies of a 25 MiB message
	if strings.Contains(inbound.WorkerScript, "btoa") {
		t.Error("script uses btoa")
	}
}

// ---------------------------------------------------------------- Postmark

func postmarkBody(rawEmail *string) []byte {
	body := map[string]any{"From": "ann@sender.example", "OriginalRecipient": "bcc-only@orbit.example", "To": "team@orbit.example"}
	if rawEmail != nil {
		body["RawEmail"] = *rawEmail
	}
	text, _ := json.Marshal(body)
	return text
}

func basic(user, password string) string { return "Basic " + b64([]byte(user+":"+password)) }

func TestPostmarkDeliveryNeedsItsCredentials(t *testing.T) {
	body := postmarkBody(s(raw))
	d, err := inbound.PostmarkVerifyAndParse(s(basic("orbit-user", "pass-word")), body, "orbit-user", "pass-word", maxRaw)
	if err != nil {
		t.Fatal(err)
	}
	// Postmark gives no envelope sender; the header From is not one
	if string(d.Raw) != raw || !reflect.DeepEqual(d.Recipients, []string{"bcc-only@orbit.example"}) || d.MailFrom != nil ||
		d.Spf != inbound.SpfFromHeader(mail.SpfHeaderReceivedSpf) {
		t.Fatalf("delivery %+v", d)
	}
	for _, authorization := range []*string{nil, s(basic("orbit-user", "wrong")), s("Bearer x")} {
		_, err := inbound.PostmarkVerifyAndParse(authorization, body, "orbit-user", "pass-word", maxRaw)
		wantErr(t, err, inbound.ErrUnauthorized)
	}
}

func TestPostmarkWithoutRawEmailExplainsTheSetting(t *testing.T) {
	_, err := inbound.PostmarkVerifyAndParse(s(basic("u", "p")), postmarkBody(nil), "u", "p", maxRaw)
	wantErr(t, err, inbound.ErrMalformed("raw_email_missing"))
	if err.Error() != "the request is not a delivery: raw_email_missing" {
		t.Fatalf("text %q", err.Error())
	}
	_, err = inbound.PostmarkVerifyAndParse(s(basic("u", "p")), postmarkBody(s(raw+strings.Repeat("x", 2000))), "u", "p", 1000)
	wantErr(t, err, inbound.ErrTooLarge)
}

// ---------------------------------------------------------------- Mailgun

var mgKey = []byte("mailgun-webhook-signing-key")

func mailgunForm(timestamp int64, token string, key []byte, rawMessage string) []inbound.FormField {
	ts := strconv.FormatInt(timestamp, 10)
	form := []inbound.FormField{}
	for _, kv := range [][2]string{
		{"timestamp", ts}, {"token", token}, {"signature", hmacHex(key, ts+token)}, {"recipient", "bcc-only@orbit.example"},
		{"sender", "ann@sender.example"}, {"from", "Ann <ann@sender.example>"}, {"body-mime", rawMessage},
	} {
		form = append(form, inbound.FormField{Name: kv[0], Value: []byte(kv[1])})
	}
	return form
}

func TestMailgunFormKeeps8bitBytes(t *testing.T) {
	// a Latin-1 body: percent-encoded bytes that are not UTF-8 must come back as they were
	form := inbound.ParseUrlencoded([]byte("token=t+1&body-mime=caf%E9%0D%0A&empty="))
	want := []inbound.FormField{{Name: "token", Value: []byte("t 1")}, {Name: "body-mime", Value: []byte("caf\xe9\r\n")}, {Name: "empty", Value: []byte{}}}
	if !reflect.DeepEqual(form, want) {
		t.Fatalf("form %q", form)
	}
}

func TestMailgunDeliveryReturnsItsToken(t *testing.T) {
	d, token, err := inbound.MailgunVerifyAndParse(mailgunForm(now, "token-1", mgKey, raw), mgKey, now, maxRaw)
	if err != nil {
		t.Fatal(err)
	}
	assertDelivery(t, d, "bcc-only@orbit.example")
	if token != "token-1" {
		t.Fatalf("token %q", token)
	}
}

func TestMailgunRefusesWrongKeyOldTimestampAndBigMessage(t *testing.T) {
	_, _, err := inbound.MailgunVerifyAndParse(mailgunForm(now, "token-1", []byte("another-key"), raw), mgKey, now, maxRaw)
	wantErr(t, err, inbound.ErrUnauthorized)
	// Mailgun retries a 503 for 8 hours with the same signature: only older requests are refused
	if _, _, err := inbound.MailgunVerifyAndParse(mailgunForm(now-7*60*60, "token-1", mgKey, raw), mgKey, now, maxRaw); err != nil {
		t.Fatal(err)
	}
	_, _, err = inbound.MailgunVerifyAndParse(mailgunForm(now-10*60*60, "token-1", mgKey, raw), mgKey, now, maxRaw)
	wantErr(t, err, inbound.ErrReplay)
	_, _, err = inbound.MailgunVerifyAndParse(mailgunForm(now, "token-1", mgKey, raw+strings.Repeat("x", 2000)), mgKey, now, 1000)
	wantErr(t, err, inbound.ErrTooLarge)
}

// ---------------------------------------------------------------- Resend (Svix)

var svixKey = []byte("resend-svix-key-0123456789abcdef")

func svixSecret() string { return "whsec_" + b64(svixKey) }

func svixSignature(id string, timestamp int64, body string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(timestamp, 10) + "." + body))
	return "v1," + b64(mac.Sum(nil))
}

const resendEvent = `{"type":"email.received","created_at":"2026-10-28T10:00:00.000Z","data":{"email_id":"56761188-7520-42d8-8898-ff6fc54ce618","from":"ann@sender.example","to":["team@orbit.example"],"bcc":[],"cc":[],"received_for":["bcc-only@orbit.example"],"subject":"Hi"}}`

func resendVerify(id string, timestamp int64, body string, key []byte) (inbound.ResendEvent, error) {
	return inbound.ResendVerifyWebhook(s(id), s(strconv.FormatInt(timestamp, 10)), s(svixSignature(id, timestamp, body, key)), []byte(body), svixSecret(), now)
}

func TestResendWebhookGivesTheEmailIDAndEnvelopeRecipients(t *testing.T) {
	signature := "v1,bm90LXRoaXMtb25l " + svixSignature("msg_1", now, resendEvent, svixKey)
	event, err := inbound.ResendVerifyWebhook(s("msg_1"), s(strconv.Itoa(now)), &signature, []byte(resendEvent), svixSecret(), now)
	if err != nil {
		t.Fatal(err)
	}
	if event.EmailID != "56761188-7520-42d8-8898-ff6fc54ce618" || !reflect.DeepEqual(event.Recipients, []string{"bcc-only@orbit.example"}) ||
		event.MailFrom == nil || *event.MailFrom != "ann@sender.example" {
		t.Fatalf("event %+v", event)
	}
}

func TestResendEventsOfOtherTypesAreRecognizedWithoutTheirData(t *testing.T) {
	_, err := resendVerify("msg_2", now, `{"type":"domain.updated","data":{"id":"d_1"}}`, svixKey)
	wantErr(t, err, inbound.ErrMalformed("event_type"))
}

func TestResendWithoutEnvelopeRecipientsIsRefused(t *testing.T) {
	// the headers' To and Cc are not the envelope (Bcc, lists): no received_for, no delivery
	event := strings.Replace(resendEvent, `"received_for":["bcc-only@orbit.example"],`, "", 1)
	_, err := resendVerify("msg_1", now, event, svixKey)
	wantErr(t, err, inbound.ErrMalformed("no_envelope"))
}

func TestResendRefusesWrongSignatureAndOldTimestamp(t *testing.T) {
	_, err := resendVerify("msg_1", now, resendEvent, []byte("another-key"))
	wantErr(t, err, inbound.ErrUnauthorized)
	_, err = resendVerify("msg_1", now-6*60, resendEvent, svixKey)
	wantErr(t, err, inbound.ErrReplay)
}

// ---------------------------------------------------------------- Amazon SES (SNS)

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

func sesNotification() string {
	text, _ := json.Marshal(map[string]any{
		"notificationType": "Received",
		"mail":             map[string]any{"source": "ann@sender.example", "messageId": "o1"},
		"receipt": map[string]any{
			"recipients": []string{"bcc-only@orbit.example"}, "spfVerdict": map[string]any{"status": "PASS"},
			"action": map[string]any{"type": "S3", "bucketName": "orbit-mail", "objectKey": "inbound/o1"},
		},
	})
	return string(text)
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
	body := map[string]any{
		"Type": kind, "SignatureVersion": "2", "Signature": b64(signature),
		"SigningCertURL": "https://sns.us-east-1.amazonaws.com/SimpleNotificationService-abc.pem",
	}
	for _, f := range fields {
		body[f[0]] = f[1]
	}
	out, _ := json.Marshal(body)
	return out
}

func notificationFields(message string) [][2]string {
	return [][2]string{{"Message", message}, {"MessageId", "m-1"}, {"Timestamp", "2026-10-28T10:00:00.000Z"},
		{"TopicArn", "arn:aws:sns:us-east-1:123456789012:orbit"}, {"Type", "Notification"}}
}

func TestSesNotificationVerifiesAndNamesTheS3Object(t *testing.T) {
	message, err := inbound.ParseSns(signedSns(notificationFields(sesNotification()), "Notification"))
	if err != nil {
		t.Fatal(err)
	}
	if err := inbound.VerifySns(&message, signer().certPEM); err != nil {
		t.Fatal(err)
	}
	if message.Kind != inbound.Notification {
		t.Fatalf("not a notification: %+v", message)
	}
	want := inbound.SesReceipt{Bucket: "orbit-mail", Key: "inbound/o1", Recipients: []string{"bcc-only@orbit.example"},
		MailFrom: s("ann@sender.example"), Spf: mail.ProviderSpf{Verdict: mail.VerdictPass, Domain: "sender.example"}}
	if !reflect.DeepEqual(*message.Ses, want) {
		t.Fatalf("receipt %+v", *message.Ses)
	}
}

func TestSesNotificationsOlderThanTwoHoursAreRefused(t *testing.T) {
	message, err := inbound.ParseSns(signedSns(notificationFields(sesNotification()), "Notification"))
	if err != nil {
		t.Fatal(err)
	}
	// 2026-10-28T10:00:00Z is 1_793_181_600
	if err := inbound.SesFresh(&message, 1_793_181_600+60*60); err != nil {
		t.Fatal(err)
	}
	wantErr(t, inbound.SesFresh(&message, 1_793_181_600+3*60*60), inbound.ErrReplay)
	bad := notificationFields(sesNotification())
	bad[2][1] = "yesterday"
	message, err = inbound.ParseSns(signedSns(bad, "Notification"))
	if err != nil {
		t.Fatal(err)
	}
	wantErr(t, inbound.SesFresh(&message, 1_793_181_600), inbound.ErrReplay)
}

func TestSesSignatureBreaksOnOneChangedByte(t *testing.T) {
	body := strings.Replace(string(signedSns(notificationFields(sesNotification()), "Notification")), "inbound/o1", "inbound/o2", 1)
	message, err := inbound.ParseSns([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	wantErr(t, inbound.VerifySns(&message, signer().certPEM), inbound.ErrUnauthorized)
}

func TestSesSubscriptionConfirmationIsSignedToo(t *testing.T) {
	fields := [][2]string{
		{"Message", "You have chosen to subscribe"}, {"MessageId", "m-2"},
		{"SubscribeURL", "https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription&Token=t"},
		{"Timestamp", "2026-10-28T10:00:00.000Z"}, {"Token", "t"},
		{"TopicArn", "arn:aws:sns:us-east-1:123456789012:orbit"}, {"Type", "SubscriptionConfirmation"},
	}
	message, err := inbound.ParseSns(signedSns(fields, "SubscriptionConfirmation"))
	if err != nil {
		t.Fatal(err)
	}
	if err := inbound.VerifySns(&message, signer().certPEM); err != nil {
		t.Fatal(err)
	}
	if message.Kind != inbound.SubscriptionConfirmation || !inbound.SnsUrlOk(message.SubscribeURL) {
		t.Fatalf("not a confirmation: %+v", message)
	}
}

func TestOnlySnsCertificateURLsAreFetched(t *testing.T) {
	if !inbound.CertUrlOk("https://sns.us-east-1.amazonaws.com/SimpleNotificationService-abc.pem") {
		t.Fatal("the SNS URL is refused")
	}
	for _, url := range []string{
		"https://sns.us-east-1.amazonaws.com.evil.example/x.pem", "http://sns.us-east-1.amazonaws.com/x.pem",
		"https://evil.example/sns.us-east-1.amazonaws.com/x.pem", "https://user@sns.us-east-1.amazonaws.com/x.pem",
		"https://sns.us-east-1.amazonaws.com:8443/x.pem", "https://sns.us-east-1.amazonaws.com/x.txt",
		"https://s3.us-east-1.amazonaws.com/x.pem",
	} {
		if inbound.CertUrlOk(url) {
			t.Errorf("%s is accepted", url)
		}
	}
}

// ---------------------------------------------------------------- PostShiba

const postshibaSecret = "inbox-secret"

const postshibaBody = `{"id":"GxTyVu","inbox_id":"PqRzMn","to":"box@example.com","envelope":{"mail_from":"Ann <ann@sender.example>","rcpt_to":"box+tag@example.com","plus_tag":"tag"},"authentication":{"spf":{"result":"softfail","domain":"sender.example"},"dkim":[]}}`

func postshiba(body string, timestamp int64, secret string, at int64) (inbound.PostshibaEvent, error) {
	ts := strconv.FormatInt(timestamp, 10)
	signature := "sha256=" + hmacHex([]byte(secret), ts+"."+body)
	return inbound.PostshibaVerifyWebhook(&ts, &signature, []byte(body), postshibaSecret, at)
}

func TestPostshibaEventIsReadAfterItsSignature(t *testing.T) {
	event, err := postshiba(postshibaBody, 1_000, postshibaSecret, 1_010)
	if err != nil {
		t.Fatal(err)
	}
	// the envelope recipient, with its tag (not the `to` field)
	want := inbound.PostshibaEvent{MessageID: "GxTyVu", InboxID: "PqRzMn", Recipients: []string{"box+tag@example.com"},
		MailFrom: s("ann@sender.example"), Spf: &mail.ProviderSpf{Verdict: mail.VerdictSoftFail, Domain: "sender.example"}}
	if !reflect.DeepEqual(event, want) {
		t.Fatalf("event %+v", event)
	}
}

func TestPostshibaRefusesWrongSecretChangedBodyAndOldRequest(t *testing.T) {
	_, err := postshiba(postshibaBody, 1_000, "other", 1_000)
	wantErr(t, err, inbound.ErrUnauthorized)
	signature := hmacHex([]byte(postshibaSecret), "1000."+postshibaBody)
	changed := strings.Replace(postshibaBody, "box+tag@", "evil@", 1)
	_, err = inbound.PostshibaVerifyWebhook(s("1000"), &signature, []byte(changed), postshibaSecret, 1_000)
	wantErr(t, err, inbound.ErrUnauthorized)
	_, err = inbound.PostshibaVerifyWebhook(s("1000"), nil, []byte(postshibaBody), postshibaSecret, 1_000)
	wantErr(t, err, inbound.ErrUnauthorized)
	_, err = postshiba(postshibaBody, 1_000, postshibaSecret, 1_000+6*60)
	wantErr(t, err, inbound.ErrReplay)
}

func TestPostshibaRefusesIDsThatCouldLeaveTheAPIPathAndAMissingEnvelope(t *testing.T) {
	traversal := strings.Replace(postshibaBody, `"id":"GxTyVu"`, `"id":"../../teams"`, 1)
	_, err := postshiba(traversal, 1_000, postshibaSecret, 1_000)
	wantErr(t, err, inbound.ErrMalformed("id"))
	_, err = postshiba(`{"id":"GxTyVu","inbox_id":"PqRzMn","to":"box@example.com"}`, 1_000, postshibaSecret, 1_000)
	wantErr(t, err, inbound.ErrMalformed("no_envelope"))
}
