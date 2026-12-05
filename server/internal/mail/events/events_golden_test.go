// Golden parity of the inbound and events packages with golden files made by Orbit 0.5.1 (tag v0.5.1). Do not
// regenerate cases.golden.json from Go output.
//
// Inputs:
//
//	ORBIT_EVENTS_GEN=1 go test ./server/internal/mail/events -run TestGenerateCorpus
package events_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/events"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
	"github.com/coollabsio/orbit/server/internal/mail/internal/serdejson"
)

const corpusDir = "../testdata/events"

// goldenCase is one input of cases.json; the fields each op reads are listed in run.
type goldenCase struct {
	Name          string      `json:"name"`
	Op            string      `json:"op"`
	Now           int64       `json:"now,omitempty"`
	Max           int         `json:"max,omitempty"`
	Body          string      `json:"body,omitempty"` // base64
	Headers       [][2]string `json:"headers,omitempty"`
	Timestamp     *string     `json:"timestamp,omitempty"`
	Signature     *string     `json:"signature,omitempty"`
	From          *string     `json:"from,omitempty"`
	To            *string     `json:"to,omitempty"`
	ID            *string     `json:"id,omitempty"`
	Authorization *string     `json:"authorization,omitempty"`
	Secret        string      `json:"secret,omitempty"`
	SecretB64     string      `json:"secret_b64,omitempty"`
	User          string      `json:"user,omitempty"`
	Password      string      `json:"password,omitempty"`
	Kind          string      `json:"kind,omitempty"`
	SecretKind    string      `json:"secret_kind,omitempty"`
	Topic         string      `json:"topic,omitempty"`
	Cert          string      `json:"cert,omitempty"` // a file in the corpus directory
	Text          string      `json:"text,omitempty"`
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func unb64(t *testing.T, text string) []byte {
	b, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		t.Fatalf("corpus base64: %v", err)
	}
	return b
}

func errOut(err error) any { return map[string]any{"err": err.Error()} }

func optional(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func spfOut(spf mail.ProviderSpf) any {
	return map[string]any{"verdict": string(spf.Verdict), "domain": spf.Domain}
}

func deliveryOut(d inbound.Delivery) any {
	var spf any
	switch d.Spf.Kind {
	case inbound.SpfInHeader:
		if d.Spf.Header.AuthResults {
			spf = map[string]any{"kind": "header", "header": "auth_results", "authserv_id": d.Spf.Header.AuthservID}
		} else {
			spf = map[string]any{"kind": "header", "header": "received_spf"}
		}
	case inbound.SpfGiven:
		spf = map[string]any{"kind": "given", "spf": spfOut(d.Spf.Given)}
	default:
		spf = map[string]any{"kind": "none"}
	}
	var peer any
	if d.PeerIP.IsValid() {
		peer = d.PeerIP.String()
	}
	return map[string]any{
		"raw": b64(d.Raw), "mail_from": optional(d.MailFrom), "recipients": d.Recipients,
		"peer_ip": peer, "helo": optional(d.Helo), "spf": spf,
	}
}

func eventOut(e events.ParsedEvent) any {
	kind := map[events.ProviderEventKind]string{
		events.Delivered: "delivered", events.Bounced: "bounced", events.Complained: "complained", events.Deferred: "deferred",
	}[e.Event.Kind]
	var at any
	if e.AtMs != nil {
		at = *e.AtMs
	}
	return map[string]any{
		"provider_message_id": optional(e.ProviderMessageID), "correlation": optional(e.Correlation),
		"message_id": optional(e.MessageID), "recipient": e.Recipient, "at_ms": at,
		"event": map[string]any{"kind": kind, "hard": e.Event.Hard, "diagnostic": optional(e.Event.Diagnostic)},
	}
}

func eventsOut(list []events.ParsedEvent) any {
	out := []any{}
	for _, e := range list {
		out = append(out, eventOut(e))
	}
	return out
}

func signedOut(s inbound.Signed) any {
	return map[string]any{
		"text": s.Text, "signature": b64(s.Signature), "version": s.Version, "cert_url": s.CertURL, "timestamp": s.Timestamp,
	}
}

func treeOut(v *serdejson.Value) any {
	switch v.Kind {
	case serdejson.Null:
		return []any{"null"}
	case serdejson.Bool:
		return []any{"bool", v.Bool}
	case serdejson.Number:
		f, _ := v.AsF64()
		var i any
		if n, ok := v.AsI64(); ok {
			i = n
		}
		kind := "i"
		if v.Num.IsU64() {
			kind = "u"
		} else if v.Num.IsF64() {
			kind = "f"
		}
		return []any{"num", kind, v.Num.String(), strconv.FormatUint(math.Float64bits(f), 10), i}
	case serdejson.String:
		return []any{"str", v.Str}
	case serdejson.Array:
		items := []any{}
		for _, item := range v.Arr {
			items = append(items, treeOut(item))
		}
		return []any{"arr", items}
	}
	obj := map[string]any{}
	for k, item := range v.Obj {
		obj[k] = treeOut(item)
	}
	return []any{"obj", obj}
}

func eventKindName(kind events.EventKind) string {
	return [...]string{"Postshiba", "Mailgun", "Resend", "Postmark", "Ses", "Cloudflare"}[kind]
}

// run is the Go side of the golden run.
func run(t *testing.T, c goldenCase) any {
	body := unb64(t, c.Body)
	cert := func() []byte {
		if c.Cert == "" {
			return nil
		}
		b, err := os.ReadFile(filepath.Join(corpusDir, c.Cert))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	switch c.Op {
	case "inbound.cloudflare":
		d, err := inbound.CloudflareVerifyAndParse(inbound.CloudflareEnvelope{
			Timestamp: c.Timestamp, Signature: c.Signature, From: c.From, To: c.To,
		}, body, unb64(t, c.SecretB64), c.Now, c.Max)
		if err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": deliveryOut(d)}
	case "inbound.mailgun.parse":
		out := []any{}
		for _, field := range inbound.ParseUrlencoded(body) {
			out = append(out, []any{field.Name, b64(field.Value)})
		}
		return map[string]any{"ok": out}
	case "inbound.mailgun":
		d, token, err := inbound.MailgunVerifyAndParse(inbound.ParseUrlencoded(body), unb64(t, c.SecretB64), c.Now, c.Max)
		if err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": map[string]any{"delivery": deliveryOut(d), "token": token}}
	case "inbound.postmark.check_auth":
		if err := inbound.CheckAuth(c.Authorization, c.User, c.Password); err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": nil}
	case "inbound.postmark":
		d, err := inbound.PostmarkVerifyAndParse(c.Authorization, body, c.User, c.Password, c.Max)
		if err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": deliveryOut(d)}
	case "inbound.postshiba":
		e, err := inbound.PostshibaVerifyWebhook(c.Timestamp, c.Signature, body, c.Secret, c.Now)
		if err != nil {
			return errOut(err)
		}
		var spf any
		if e.Spf != nil {
			spf = spfOut(*e.Spf)
		}
		return map[string]any{"ok": map[string]any{
			"message_id": e.MessageID, "inbox_id": e.InboxID, "recipients": e.Recipients,
			"mail_from": optional(e.MailFrom), "spf": spf,
		}}
	case "inbound.resend":
		e, err := inbound.ResendVerifyWebhook(c.ID, c.Timestamp, c.Signature, body, c.Secret, c.Now)
		if err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": map[string]any{"email_id": e.EmailID, "recipients": e.Recipients, "mail_from": optional(e.MailFrom)}}
	case "inbound.ses":
		m, err := inbound.ParseSns(body)
		if err != nil {
			return errOut(err)
		}
		parsed := map[string]any{"topic_arn": m.TopicArn, "signed": signedOut(m.Signed), "subscribe_url": nil, "ses": nil}
		if m.Kind == inbound.SubscriptionConfirmation {
			parsed["kind"], parsed["subscribe_url"] = "SubscriptionConfirmation", m.SubscribeURL
		} else {
			parsed["kind"] = "Notification"
			parsed["ses"] = map[string]any{
				"bucket": m.Ses.Bucket, "key": m.Ses.Key, "recipients": m.Ses.Recipients,
				"mail_from": optional(m.Ses.MailFrom), "spf": spfOut(m.Ses.Spf),
			}
		}
		result := map[string]any{"ok": parsed, "verify": map[string]any{"ok": nil}, "fresh": map[string]any{"ok": nil}}
		if err := inbound.VerifySns(&m, cert()); err != nil {
			result["verify"] = errOut(err)
		}
		if err := inbound.SesFresh(&m, c.Now); err != nil {
			result["fresh"] = errOut(err)
		}
		return result
	case "inbound.ses.envelope":
		e, err := inbound.ParseEnvelope(body)
		if err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": map[string]any{
			"kind": e.Kind, "message": e.Message, "subscribe_url": optional(e.SubscribeURL),
			"topic_arn": e.TopicArn, "signed": signedOut(e.Signed),
		}}
	case "inbound.ses.url":
		return map[string]any{"ok": map[string]any{"sns_url_ok": inbound.SnsUrlOk(c.Text), "cert_url_ok": inbound.CertUrlOk(c.Text)}}
	case "events":
		kind, ok := events.ParseEventKind(c.Kind)
		if !ok {
			t.Fatalf("corpus kind %q", c.Kind)
		}
		var secret events.EventSecret
		switch c.SecretKind {
		case "hmac":
			secret = events.HmacSecret(c.Secret)
		case "basic":
			secret = events.BasicSecret{User: c.User, Password: c.Password}
		case "sns":
			secret = events.SnsSecret{TopicArn: c.Topic, CertPem: cert()}
		}
		headers := []events.Header{}
		for _, h := range c.Headers {
			headers = append(headers, events.Header{Name: h[0], Value: h[1]})
		}
		list, err := events.VerifyAndParse(kind, headers, body, secret, c.Now)
		if err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": eventsOut(list)}
	case "events.sns_cert_url":
		url, err := events.SnsCertURL(body, c.Topic)
		if err != nil {
			return errOut(err)
		}
		return map[string]any{"ok": url}
	case "events.verify_sns_events":
		result, err := events.VerifySnsEvents(body, c.Topic, cert(), c.Now)
		if err != nil {
			return errOut(err)
		}
		if result.Confirm {
			return map[string]any{"ok": map[string]any{"confirm": result.SubscribeURL}}
		}
		return map[string]any{"ok": map[string]any{"events": eventsOut(result.Events)}}
	case "events.kind":
		kind, ok := events.ParseEventKind(c.Text)
		if !ok {
			return map[string]any{"err": "()"}
		}
		return map[string]any{"ok": eventKindName(kind)}
	case "json.value":
		v, err := serdejson.Parse(body)
		if err != nil {
			return map[string]any{"err": "json"}
		}
		return map[string]any{"ok": treeOut(v)}
	case "worker_script":
		return map[string]any{"ok": inbound.WorkerScript}
	}
	t.Fatalf("unknown op %q", c.Op)
	return nil
}

// normalize turns a value into what encoding/json gives back with UseNumber, so Go and golden
// outputs compare exactly (i64 included).
func normalize(t *testing.T, v any) any {
	text, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return decodeNumbers(t, text)
}

func decodeNumbers(t *testing.T, text []byte) any {
	d := json.NewDecoder(bytes.NewReader(text))
	d.UseNumber()
	var out any
	if err := d.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func loadCorpus(t *testing.T) ([]goldenCase, map[string]any) {
	text, err := os.ReadFile(filepath.Join(corpusDir, "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(text, &cases); err != nil {
		t.Fatal(err)
	}
	goldenText, err := os.ReadFile(filepath.Join(corpusDir, "cases.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	golden, _ := decodeNumbers(t, goldenText).(map[string]any)
	return cases, golden
}

// TestGolden runs every corpus case through the Go port and compares it with the golden output. A
// panic in Orbit 0.5.1 is a known difference (Go returns an error instead) and is only counted.
func TestGolden(t *testing.T) {
	cases, golden := loadCorpus(t)
	type tally struct{ total, same, panics int }
	byGroup := map[string]*tally{}
	var mismatches []string
	for _, c := range cases {
		group := c.Op
		if c.Kind != "" {
			group += "." + c.Kind
		}
		if byGroup[group] == nil {
			byGroup[group] = &tally{}
		}
		g := byGroup[group]
		g.total++
		want, ok := golden[c.Name]
		if !ok {
			t.Fatalf("no golden output for %s (regenerate)", c.Name)
		}
		got := normalize(t, run(t, c))
		if reflect.DeepEqual(got, want) {
			g.same++
			continue
		}
		if containsPanic(want) {
			g.panics++
			continue
		}
		gotText, _ := json.Marshal(got)
		wantText, _ := json.Marshal(want)
		mismatches = append(mismatches, fmt.Sprintf("%s:\n  go:   %s\n  rust: %s", c.Name, gotText, wantText))
	}
	groups := make([]string, 0, len(byGroup))
	for g := range byGroup {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		t.Logf("%-32s %4d cases, %4d identical, %d Rust panics", g, byGroup[g].total, byGroup[g].same, byGroup[g].panics)
	}
	for _, m := range mismatches {
		t.Error(m)
	}
}

func containsPanic(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if v["panic"] == true {
			return true
		}
		for _, item := range v {
			if containsPanic(item) {
				return true
			}
		}
	}
	return false
}
