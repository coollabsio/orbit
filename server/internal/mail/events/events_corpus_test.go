package events_test

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	mrand "math/rand"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestGenerateCorpus rewrites testdata/events/cases.json and the test certificates (the keys are
// kept, so certificates stay the same). The cases.golden.json file stays as Orbit 0.5.1 made it.
func TestGenerateCorpus(t *testing.T) {
	if os.Getenv("ORBIT_EVENTS_GEN") == "" {
		t.Skip("set ORBIT_EVENTS_GEN=1 to rewrite the corpus inputs")
	}
	g := &corpus{t: t, keys: map[string]*rsa.PrivateKey{}, names: map[string]bool{}}
	g.certificates()
	g.cloudflareInbound()
	g.mailgunInbound()
	g.postmarkInbound()
	g.postshibaInbound()
	g.resendInbound()
	g.sesInbound()
	g.postshibaEvents()
	g.mailgunEvents()
	g.resendEvents()
	g.postmarkEvents()
	g.sesEvents()
	g.cloudflareEvents()
	g.misc()
	g.jsonValues()
	sort.Slice(g.cases, func(i, j int) bool { return g.cases[i].Name < g.cases[j].Name })
	text, err := json.MarshalIndent(g.cases, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "cases.json"), append(text, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d cases", len(g.cases))
}

type corpus struct {
	t     *testing.T
	cases []goldenCase
	names map[string]bool
	keys  map[string]*rsa.PrivateKey
	rng   *mrand.Rand
}

func (g *corpus) add(c goldenCase) {
	if g.names[c.Name] {
		g.t.Fatalf("duplicate case %s", c.Name)
	}
	g.names[c.Name] = true
	g.cases = append(g.cases, c)
}

func s(text string) *string { return &text }

func hmacHex(key []byte, message string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

// object writes a JSON object with its keys in the given order; values go through json.Marshal
// unless they are json.RawMessage.
func object(pairs ...any) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < len(pairs); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(pairs[i])
		b.Write(key)
		b.WriteByte(':')
		if raw, ok := pairs[i+1].(json.RawMessage); ok {
			b.Write(raw)
			continue
		}
		value, err := marshalNoEscape(pairs[i+1])
		if err != nil {
			panic(err)
		}
		b.Write(value)
	}
	b.WriteByte('}')
	return b.String()
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func raw(text string) json.RawMessage { return json.RawMessage(text) }

// mutations returns n seeded mutations of text: inserted, deleted, duplicated or replaced bytes.
func (g *corpus) mutations(text string, n int) []string {
	if g.rng == nil {
		g.rng = mrand.New(mrand.NewSource(1))
	}
	pieces := []string{"{", "}", "[", "]", ",", ":", "\"", "\\", " ", "\x00", "\xff", "é", "0", "1", "-", ".", "e", "E", "null", "\\ud800", "\\u00e9", "1e400", "18446744073709551616", "-0", "\t", "\n", "true", "\"x\":", "[[[[", "}}}"}
	out := []string{}
	for len(out) < n {
		b := []byte(text)
		steps := 1 + g.rng.Intn(3)
		for i := 0; i < steps && len(b) > 0; i++ {
			at := g.rng.Intn(len(b))
			switch g.rng.Intn(4) {
			case 0:
				p := pieces[g.rng.Intn(len(pieces))]
				b = append(b[:at], append([]byte(p), b[at:]...)...)
			case 1:
				end := at + 1 + g.rng.Intn(4)
				if end > len(b) {
					end = len(b)
				}
				b = append(b[:at], b[end:]...)
			case 2:
				end := at + 1 + g.rng.Intn(12)
				if end > len(b) {
					end = len(b)
				}
				b = append(b[:end], append(append([]byte{}, b[at:end]...), b[end:]...)...)
			case 3:
				b[at] = pieces[g.rng.Intn(len(pieces))][0]
			}
		}
		out = append(out, string(b))
	}
	return out
}

// ---------------------------------------------------------------------------------- certificates

func (g *corpus) key(name string, bits int) *rsa.PrivateKey {
	path := filepath.Join(corpusDir, name+"-key.pem")
	if text, err := os.ReadFile(path); err == nil {
		block, _ := pem.Decode(text)
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			g.t.Fatal(err)
		}
		g.keys[name] = key
		return key
	}
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		g.t.Fatal(err)
	}
	g.write(name+"-key.pem", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	g.keys[name] = key
	return key
}

func (g *corpus) write(name string, data []byte) {
	if err := os.WriteFile(filepath.Join(corpusDir, name), data, 0o644); err != nil {
		g.t.Fatal(err)
	}
}

func certTemplate() *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "sns.amazonaws.com"},
		DNSNames:     []string{"sns.amazonaws.com"},
		NotBefore:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func (g *corpus) certDER(public, private any) []byte {
	der, err := x509.CreateCertificate(rand.Reader, certTemplate(), certTemplate(), public, private)
	if err != nil {
		g.t.Fatal(err)
	}
	return der
}

func certPEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// certificates writes the SNS test certificates: RSA keys of several sizes, an EC key, and PEM
// variants that x509-parser reads (or refuses) its own way.
func (g *corpus) certificates() {
	ders := map[string][]byte{}
	for _, k := range []struct {
		name string
		bits int
	}{{"sns", 2048}, {"sns1024", 1024}, {"sns2044", 2044}, {"sns4096", 4096}} {
		key := g.key(k.name, k.bits)
		existing, err := os.ReadFile(filepath.Join(corpusDir, k.name+".pem"))
		if err == nil {
			block, _ := pem.Decode(existing)
			ders[k.name] = block.Bytes
			continue
		}
		ders[k.name] = g.certDER(&key.PublicKey, key)
		g.write(k.name+".pem", certPEM(ders[k.name]))
	}
	if _, err := os.Stat(filepath.Join(corpusDir, "ec.pem")); err != nil {
		ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			g.t.Fatal(err)
		}
		g.write("ec.pem", certPEM(g.certDER(&ec.PublicKey, ec)))
	}
	ecPEM, _ := os.ReadFile(filepath.Join(corpusDir, "ec.pem"))
	snsPEM := certPEM(ders["sns"])
	g.write("sns-junk.pem", append([]byte("Subject: an SNS certificate\nissuer: whoever\n\n"), snsPEM...))
	g.write("sns-crlf.pem", bytes.ReplaceAll(snsPEM, []byte("\n"), []byte("\r\n")))
	g.write("sns-label.pem", bytes.ReplaceAll(snsPEM, []byte("CERTIFICATE"), []byte("TRUSTED CERTIFICATE")))
	lines := strings.Split(strings.TrimSpace(string(snsPEM)), "\n")
	g.write("sns-noend.pem", []byte(strings.Join(lines[:len(lines)-1], "\n")+"\n"))
	g.write("sns-badheader.pem", []byte("-----BEGIN CERTIFICATE\n"+strings.Join(lines[1:], "\n")+"\n"))
	g.write("sns-trailing.pem", certPEM(append(append([]byte{}, ders["sns"]...), 0, 0, 5)))
	g.write("sns-two.pem", append(append([]byte{}, ecPEM...), snsPEM...))
	g.write("sns-second.pem", append(append([]byte{}, snsPEM...), ecPEM...))
	g.write("sns-utf8.pem", append([]byte("\xff\xfe junk\n"), snsPEM...))
	g.write("sns-procheader.pem", []byte(lines[0]+"\nProc-Type: 4,ENCRYPTED\n"+strings.Join(lines[1:], "\n")+"\n"))
	g.write("sns-onebigline.pem", []byte(lines[0]+"\n"+strings.Join(lines[1:len(lines)-1], "")+"\n"+lines[len(lines)-1]+"\n"))
	g.write("sns-spaces.pem", []byte(lines[0]+"\n"+strings.Join(lines[1:len(lines)-1], "  \t\n")+"\n"+lines[len(lines)-1]+"\n"))
	g.write("sns-innerspace.pem", []byte(lines[0]+"\n "+strings.Join(lines[1:], "\n")+"\n"))
	g.write("sns-endonly.pem", []byte(lines[0]+"\n"+strings.Join(lines[1:len(lines)-1], "\n")+"\n-----END \n"))
	g.write("empty.pem", nil)
}

func (g *corpus) sign(keyName, version, text string) string {
	key := g.keys[keyName]
	var sig []byte
	var err error
	if version == "1" {
		sum := sha1.Sum([]byte(text))
		sig, err = rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, sum[:])
	} else {
		sum := sha256.Sum256([]byte(text))
		sig, err = rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	}
	if err != nil {
		g.t.Fatal(err)
	}
	return b64(sig)
}

// ---------------------------------------------------------------------------------- inbound

const (
	inNow = 1_793_000_000
	inMax = 1024 * 1024
	inRaw = "Received-SPF: pass (provider) envelope-from=\"ann@sender.example\";\r\n" +
		"Received: from mx.sender.example by mx.provider.example;\r\n" +
		"From: Ann <ann@sender.example>\r\nTo: team@orbit.example\r\nSubject: Hi\r\n\r\nHello\r\n"
)

func (g *corpus) cloudflareInbound() {
	secret := []byte("cloudflare-signing-secret")
	sum := func(raw string) string { h := sha256.Sum256([]byte(raw)); return hex.EncodeToString(h[:]) }
	sign := func(ts, from, to, raw string, key []byte) string {
		return hmacHex(key, ts+"."+from+"."+to+"."+sum(raw))
	}
	type cf struct {
		name                              string
		ts, from, to, raw                 string
		signKey                           []byte
		max                               int
		sig                               *string // overrides the signature
		dropTS, dropSig, dropFrom, dropTo bool
		body                              *string // the body sent, when it differs from the signed raw
	}
	now := strconv.Itoa(inNow)
	cases := []cf{
		{name: "valid_bcc", ts: strconv.Itoa(inNow - 10), from: "ann%40sender.example", to: "bcc-only%40orbit.example", raw: inRaw},
		{name: "wrong_secret", ts: now, from: "ann%40sender.example", to: "team%40orbit.example", raw: inRaw, signKey: []byte("another-secret")},
		{name: "changed_body", ts: now, from: "ann%40sender.example", to: "team%40orbit.example", raw: inRaw, body: s(inRaw + "more")},
		{name: "missing_signature", ts: now, from: "a%40b", to: "c%40d", raw: inRaw, dropSig: true},
		{name: "missing_timestamp", ts: now, from: "a%40b", to: "c%40d", raw: inRaw, dropTS: true},
		{name: "missing_from", ts: now, from: "a%40b", to: "c%40d", raw: inRaw, dropFrom: true},
		{name: "missing_to", ts: now, from: "a%40b", to: "c%40d", raw: inRaw, dropTo: true},
		{name: "old_6min", ts: strconv.Itoa(inNow - 360), from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "future_6min", ts: strconv.Itoa(inNow + 360), from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "edge_300", ts: strconv.Itoa(inNow - 300), from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "edge_301", ts: strconv.Itoa(inNow - 301), from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "too_large", ts: now, from: "a%40b", to: "c%40d", raw: inRaw + strings.Repeat("x", 2000), max: 1000},
		{name: "too_large_unsigned", ts: now, from: "a%40b", to: "c%40d", raw: inRaw + strings.Repeat("x", 2000), max: 1000, signKey: []byte("x")},
		{name: "exact_max", ts: now, from: "a%40b", to: "c%40d", raw: "12345", max: 5},
		{name: "ts_spaces", ts: " " + now + " ", from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "ts_plus", ts: "+" + now, from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "ts_text", ts: "yesterday", from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "ts_empty", ts: "", from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "ts_float", ts: now + ".5", from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "ts_overflow", ts: "99999999999999999999", from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "ts_wrapping_min", ts: strconv.FormatInt(int64(inNow)-(1<<62)-(1<<62), 10), from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "ts_nbsp", ts: " " + now, from: "a%40b", to: "c%40d", raw: inRaw},
		{name: "to_latin1", ts: now, from: "a%40b", to: "caf%E9%40x", raw: inRaw},
		{name: "to_bad_escape", ts: now, from: "a%40b", to: "a%zz%40b", raw: inRaw},
		{name: "to_trailing_percent", ts: now, from: "a%40b", to: "a%40b%", raw: inRaw},
		{name: "to_plus_hex", ts: now, from: "a%40b", to: "a%+4b%40c", raw: inRaw},
		{name: "to_named", ts: now, from: "a%40b", to: "Box%20%3Cbox%40orbit.example%3E", raw: inRaw},
		{name: "to_commas", ts: now, from: "a%40b", to: "a%40b%2Cc%40d", raw: inRaw},
		{name: "to_empty", ts: now, from: "a%40b", to: "", raw: inRaw},
		{name: "to_spaces", ts: now, from: "a%40b", to: "%20%20", raw: inRaw},
		{name: "to_nbsp", ts: now, from: "a%40b", to: "%C2%A0box%40x%C2%A0", raw: inRaw},
		{name: "to_raw_unicode", ts: now, from: "a%40b", to: "josé@x", raw: inRaw},
		{name: "to_upper_hex", ts: now, from: "a%40b", to: "A%2a%2A%40X", raw: inRaw},
		{name: "from_null_sender", ts: now, from: "", to: "c%40d", raw: inRaw},
		{name: "from_brackets", ts: now, from: "%3C%3E", to: "c%40d", raw: inRaw},
		{name: "from_bad_escape", ts: now, from: "%G0", to: "c%40d", raw: inRaw},
		{name: "from_reversed_brackets", ts: now, from: "%3Ea%40b%3C", to: "c%40d", raw: inRaw},
		{name: "empty_body", ts: now, from: "a%40b", to: "c%40d", raw: ""},
		{name: "binary_body", ts: now, from: "a%40b", to: "c%40d", raw: "\x00\xff\xfe\r\n\x80"},
	}
	for _, c := range cases {
		key := secret
		if c.signKey != nil {
			key = c.signKey
		}
		sig := sign(c.ts, c.from, c.to, c.raw, key)
		if c.sig != nil {
			sig = *c.sig
		}
		body := c.raw
		if c.body != nil {
			body = *c.body
		}
		max := inMax
		if c.max != 0 {
			max = c.max
		}
		gc := goldenCase{Name: "inbound.cloudflare." + c.name, Op: "inbound.cloudflare", Now: inNow, Max: max,
			Body: b64([]byte(body)), Timestamp: s(c.ts), Signature: s(sig), From: s(c.from), To: s(c.to), SecretB64: b64(secret)}
		if c.dropTS {
			gc.Timestamp = nil
		}
		if c.dropSig {
			gc.Signature = nil
		}
		if c.dropFrom {
			gc.From = nil
		}
		if c.dropTo {
			gc.To = nil
		}
		g.add(gc)
	}
	// signature spellings
	ts, from, to := strconv.Itoa(inNow), "a%40b", "c%40d"
	good := sign(ts, from, to, inRaw, secret)
	plus := good
	for i := 0; i+1 < len(plus); i += 2 {
		if plus[i] == '0' {
			plus = plus[:i] + "+" + plus[i+1:]
			break
		}
	}
	for name, sig := range map[string]string{
		"sig_upper": strings.ToUpper(good), "sig_spaces": "  " + good + "\n", "sig_plus_hex": plus,
		"sig_odd": good[1:], "sig_short": good[:62], "sig_long": good + "00", "sig_nonhex": "zz" + good[2:],
		"sig_empty": "", "sig_sha256_prefix": "sha256=" + good, "sig_minus": "-" + good[1:],
	} {
		g.add(goldenCase{Name: "inbound.cloudflare." + name, Op: "inbound.cloudflare", Now: inNow, Max: inMax,
			Body: b64([]byte(inRaw)), Timestamp: s(ts), Signature: s(sig), From: s(from), To: s(to), SecretB64: b64(secret)})
	}
}

func (g *corpus) mailgunInbound() {
	for i, body := range []string{
		"token=t+1&body-mime=caf%E9%0D%0A&empty=",
		"a=1&&b=2&", "=x", "k", "%", "%4", "%zz", "+%2B", "%+4", "a=b=c", "%FF=1", "%E2%82=1", "%F0%9F%98=1",
		"%ED%A0%80=1", "%C0%80=1", "%F4%90%80%80=1", "x%E2%82%ACy=1", "", "&&&", "a%3D=1", "%26=%26", "k=%e9%E9",
		"%F0%9F%98%80=%F0%9F%98%80", "\xff=\xfe", "a=%", "a=%%41", "a=%4%41", "%E0%80%80=1", "%F5=1", "%C2=1",
		"%E1%80=1&%F1%80%80=2", "dup=1&dup=2", "+=+", "%2B=%2b",
	} {
		g.add(goldenCase{Name: fmt.Sprintf("inbound.mailgun.parse.%02d", i), Op: "inbound.mailgun.parse", Body: b64([]byte(body))})
	}
	key := []byte("mailgun-webhook-signing-key")
	type field struct{ k, v string }
	encode := func(fields []field) string {
		parts := []string{}
		for _, f := range fields {
			parts = append(parts, url.QueryEscape(f.k)+"="+url.QueryEscape(f.v))
		}
		return strings.Join(parts, "&")
	}
	form := func(ts int64, token string, signKey []byte, rawMsg string, extra ...field) []field {
		tsText := strconv.FormatInt(ts, 10)
		fields := []field{
			{"timestamp", tsText}, {"token", token}, {"signature", hmacHex(signKey, tsText+token)},
			{"recipient", "bcc-only@orbit.example"}, {"sender", "ann@sender.example"},
			{"from", "Ann <ann@sender.example>"}, {"body-mime", rawMsg},
		}
		for _, e := range extra {
			replaced := false
			for i := range fields {
				if fields[i].k == e.k {
					fields[i].v, replaced = e.v, true
				}
			}
			if !replaced {
				fields = append(fields, e)
			}
		}
		return fields
	}
	without := func(fields []field, name string) []field {
		out := []field{}
		for _, f := range fields {
			if f.k != name {
				out = append(out, f)
			}
		}
		return out
	}
	add := func(name string, fields []field, max int) {
		g.add(goldenCase{Name: "inbound.mailgun." + name, Op: "inbound.mailgun", Now: inNow, Max: max,
			Body: b64([]byte(encode(fields))), SecretB64: b64(key)})
	}
	add("valid", form(inNow, "token-1", key, inRaw), inMax)
	add("wrong_key", form(inNow, "token-1", []byte("another-key"), inRaw), inMax)
	add("retried_7h", form(inNow-7*3600, "token-1", key, inRaw), inMax)
	add("old_10h", form(inNow-10*3600, "token-1", key, inRaw), inMax)
	add("edge_9h", form(inNow-9*3600, "token-1", key, inRaw), inMax)
	add("edge_9h_1s", form(inNow-9*3600-1, "token-1", key, inRaw), inMax)
	add("future_9h", form(inNow+9*3600+1, "token-1", key, inRaw), inMax)
	add("too_large", form(inNow, "token-1", key, inRaw+strings.Repeat("x", 2000)), 1000)
	add("no_body_mime", without(form(inNow, "t", key, inRaw), "body-mime"), inMax)
	add("no_recipient", without(form(inNow, "t", key, inRaw), "recipient"), inMax)
	add("no_token", without(form(inNow, "t", key, inRaw), "token"), inMax)
	add("no_signature", without(form(inNow, "t", key, inRaw), "signature"), inMax)
	add("no_timestamp", without(form(inNow, "t", key, inRaw), "timestamp"), inMax)
	add("recipients_list", form(inNow, "t", key, inRaw, field{"recipient", "a@x, Bob <b@y>,, ,c@z"}), inMax)
	add("recipient_empty", form(inNow, "t", key, inRaw, field{"recipient", " , "}), inMax)
	add("recipient_latin1", form(inNow, "t", key, inRaw, field{"recipient", "caf\xe9@x"}), inMax)
	add("sender_null", form(inNow, "t", key, inRaw, field{"sender", "<>"}), inMax)
	add("sender_named", form(inNow, "t", key, inRaw, field{"sender", " Ann <ANN@Sender.Example> "}), inMax)
	add("sender_latin1", form(inNow, "t", key, inRaw, field{"sender", "\xe9@x"}), inMax)
	add("body_latin1", form(inNow, "t", key, "caf\xe9\r\n"), inMax)
	add("body_empty", form(inNow, "t", key, ""), inMax)
	add("token_unicode", form(inNow, "ték€", key, inRaw), inMax)
	add("sig_upper", form(inNow, "t", key, inRaw, field{"signature", strings.ToUpper(hmacHex(key, strconv.Itoa(inNow)+"t"))}), inMax)
	add("ts_text", form(inNow, "t", key, inRaw, field{"timestamp", "now"}, field{"signature", hmacHex(key, "nowt")}), inMax)
	add("ts_spaces", form(inNow, "t", key, inRaw, field{"timestamp", " " + strconv.Itoa(inNow) + " "}, field{"signature", hmacHex(key, " "+strconv.Itoa(inNow)+" t")}), inMax)
	dup := form(inNow, "t", key, inRaw)
	dup = append([]field{{"token", "first"}}, dup...)
	add("duplicate_token_first_wins", dup, inMax)
	dupBody := append(form(inNow, "t", key, inRaw), field{"body-mime", "second"})
	add("duplicate_body_first_wins", dupBody, inMax)
	latinTS := append([]field{{"timestamp", "\xff"}}, form(inNow, "t", key, inRaw)...)
	add("timestamp_not_utf8_first", latinTS, inMax)
}

func basic(user, password string) string {
	return "Basic " + b64([]byte(user+":"+password))
}

func (g *corpus) postmarkInbound() {
	auth := basic("orbit-user", "pass-word")
	for name, a := range map[string]*string{
		"valid": s(auth), "none": nil, "wrong": s(basic("orbit-user", "wrong")), "bearer": s("Bearer x"),
		"lowercase_scheme": s("basic " + b64([]byte("orbit-user:pass-word"))), "spaces": s("Basic   " + b64([]byte("orbit-user:pass-word")) + "  "),
		"no_padding":     s("Basic " + strings.TrimRight(b64([]byte("orbit-user:pass-word")), "=")),
		"newline_inside": s("Basic " + b64([]byte("orbit-user:pass-word"))[:8] + "\n" + b64([]byte("orbit-user:pass-word"))[8:]),
		"trailing_bits":  s("Basic " + b64([]byte("orbit-user:pass-wor"))[:len(b64([]byte("orbit-user:pass-wor")))-2] + "B="),
		"urlsafe":        s("Basic " + strings.NewReplacer("+", "-", "/", "_").Replace(b64([]byte("orbit-user:pass-word\xfb\xff")))),
		"empty":          s(""), "basic_only": s("Basic "), "tab_sep": s("Basic\t" + b64([]byte("orbit-user:pass-word"))),
		"prefix_extra":  s(basic("orbit-user", "pass-word") + "AAAA"),
		"colon_in_user": s(basic("orbit", "user:pass-word")),
	} {
		g.add(goldenCase{Name: "inbound.postmark.check_auth." + name, Op: "inbound.postmark.check_auth", Authorization: a, User: "orbit-user", Password: "pass-word"})
	}
	g.add(goldenCase{Name: "inbound.postmark.check_auth.user_with_colon", Op: "inbound.postmark.check_auth", Authorization: s(basic("or:bit", "pw")), User: "or:bit", Password: "pw"})
	g.add(goldenCase{Name: "inbound.postmark.check_auth.empty_credentials", Op: "inbound.postmark.check_auth", Authorization: s(basic("", "")), User: "", Password: ""})

	body := func(rawEmail any) string {
		pairs := []any{"From", "ann@sender.example", "OriginalRecipient", "bcc-only@orbit.example", "To", "team@orbit.example"}
		if rawEmail != nil {
			pairs = append(pairs, "RawEmail", rawEmail)
		}
		return object(pairs...)
	}
	add := func(name, b string, max int) {
		g.add(goldenCase{Name: "inbound.postmark." + name, Op: "inbound.postmark", Authorization: s(basic("u", "p")), User: "u", Password: "p", Max: max, Body: b64([]byte(b))})
	}
	add("valid", body(inRaw), inMax)
	g.add(goldenCase{Name: "inbound.postmark.unauthorized", Op: "inbound.postmark", Authorization: s(basic("u", "x")), User: "u", Password: "p", Max: inMax, Body: b64([]byte(body(inRaw)))})
	add("no_raw_email", body(nil), inMax)
	add("raw_email_empty", body(""), inMax)
	add("raw_email_null", body(raw("null")), inMax)
	add("raw_email_number", body(raw("12")), inMax)
	add("raw_email_object", body(raw(`{"a":1}`)), inMax)
	add("too_large_raw", body(inRaw+strings.Repeat("x", 2000)), 1000)
	add("too_large_body", body(inRaw+strings.Repeat("\\n", 1000)), 0)
	add("no_recipient", object("RawEmail", inRaw), inMax)
	add("recipient_null", object("RawEmail", inRaw, "OriginalRecipient", nil), inMax)
	add("recipient_empty", object("RawEmail", inRaw, "OriginalRecipient", " "), inMax)
	add("recipient_named", object("RawEmail", inRaw, "OriginalRecipient", "Team <team+x@orbit.example>"), inMax)
	add("duplicate_raw_email", `{"RawEmail":"a","RawEmail":"b","OriginalRecipient":"x@y"}`, inMax)
	add("duplicate_unknown", `{"RawEmail":"a","X":1,"X":2,"OriginalRecipient":"x@y"}`, inMax)
	add("lowercase_name", `{"rawemail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_invalid_utf8", "{\"X\":\"\xff\xfe\",\"RawEmail\":\"a\",\"OriginalRecipient\":\"x@y\"}", inMax)
	add("known_invalid_utf8", "{\"RawEmail\":\"\xff\",\"OriginalRecipient\":\"x@y\"}", inMax)
	add("unknown_lone_surrogate", `{"X":"\ud800","RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("known_lone_surrogate", `{"RawEmail":"\ud800","OriginalRecipient":"x@y"}`, inMax)
	add("known_low_surrogate", `{"RawEmail":"\udc00x","OriginalRecipient":"x@y"}`, inMax)
	add("surrogate_pair", `{"RawEmail":"😀 é \/ \b\f\t","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_bad_escape", `{"X":"\x","RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_short_unicode", `{"X":"\u12","RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_huge_number", `{"X":1e400,"Y":-1e999999999999,"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_bad_number", `{"X":01,"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_deep", `{"X":`+strings.Repeat("[", 300)+strings.Repeat("]", 300)+`,"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_deep_unbalanced", `{"X":`+strings.Repeat("[", 300)+strings.Repeat("]", 299)+`,"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_trailing_comma", `{"X":[1,],"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("unknown_object_value", `{"X":{"a":{"b":[true,false,null,"é"]}},"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("control_char", "{\"RawEmail\":\"a\x01\",\"OriginalRecipient\":\"x@y\"}", inMax)
	add("unknown_control_char", "{\"X\":\"a\x01\",\"RawEmail\":\"a\",\"OriginalRecipient\":\"x@y\"}", inMax)
	add("array_form", `["raw message","x@y"]`, inMax)
	add("array_form_short", `["raw message"]`, inMax)
	add("array_form_long", `["raw message","x@y",3]`, inMax)
	add("array_form_empty", `[]`, inMax)
	add("array_form_null", `[null,"x@y"]`, inMax)
	add("top_null", `null`, inMax)
	add("top_string", `"x"`, inMax)
	add("empty_object", `{}`, inMax)
	add("empty_body", ``, inMax)
	add("trailing_garbage", body(inRaw)+"x", inMax)
	add("trailing_whitespace", body(inRaw)+" \r\n\t", inMax)
	add("bom", "\xef\xbb\xbf"+body(inRaw), inMax)
	add("leading_whitespace", "\n "+body(inRaw), inMax)
	add("trailing_comma", `{"RawEmail":"a","OriginalRecipient":"x@y",}`, inMax)
	add("single_quotes", `{'RawEmail':'a'}`, inMax)
	add("key_escape", `{"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("key_lone_surrogate", `{"\udead":1,"RawEmail":"a","OriginalRecipient":"x@y"}`, inMax)
	add("key_invalid_utf8", "{\"\xff\":1,\"RawEmail\":\"a\",\"OriginalRecipient\":\"x@y\"}", inMax)
	add("nested_two_documents", body(inRaw)+body(inRaw), inMax)
	valid := body(inRaw)
	for i, m := range g.mutations(valid, 60) {
		add(fmt.Sprintf("mutated.%02d", i), m, inMax)
	}
}

func (g *corpus) postshibaInbound() {
	const secret = "inbox-secret"
	const base = `{"id":"GxTyVu","inbox_id":"PqRzMn","to":"box@example.com","envelope":{"mail_from":"Ann <ann@sender.example>","rcpt_to":"box+tag@example.com","plus_tag":"tag"},"authentication":{"spf":{"result":"softfail","domain":"sender.example"},"dkim":[]}}`
	add := func(name, body string, ts int64, signSecret string, now int64) {
		sig := "sha256=" + hmacHex([]byte(signSecret), strconv.FormatInt(ts, 10)+"."+body)
		g.add(goldenCase{Name: "inbound.postshiba." + name, Op: "inbound.postshiba", Now: now, Body: b64([]byte(body)),
			Timestamp: s(strconv.FormatInt(ts, 10)), Signature: s(sig), Secret: secret})
	}
	add("valid", base, 1000, secret, 1010)
	add("wrong_secret", base, 1000, "other", 1000)
	add("replay", base, 1000, secret, 1360)
	add("traversal_id", strings.Replace(base, `"id":"GxTyVu"`, `"id":"../../teams"`, 1), 1000, secret, 1000)
	add("no_envelope", `{"id":"GxTyVu","inbox_id":"PqRzMn","to":"box@example.com"}`, 1000, secret, 1000)
	add("envelope_null", `{"id":"a","inbox_id":"b","envelope":null}`, 1000, secret, 1000)
	add("rcpt_list", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":["x@y","Z <z@w>, v@u",""]}}`, 1000, secret, 1000)
	add("rcpt_null", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":null}}`, 1000, secret, 1000)
	add("rcpt_missing", `{"id":"a","inbox_id":"b","envelope":{}}`, 1000, secret, 1000)
	add("rcpt_number", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":5}}`, 1000, secret, 1000)
	add("rcpt_empty_list", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":[]}}`, 1000, secret, 1000)
	add("rcpt_list_with_number", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":["x@y",1]}}`, 1000, secret, 1000)
	add("rcpt_object", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":{"a":"x@y"}}}`, 1000, secret, 1000)
	add("rcpt_commas", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"a@x, b@y"}}`, 1000, secret, 1000)
	add("rcpt_lone_surrogate", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"\ud800@x"}}`, 1000, secret, 1000)
	add("rcpt_list_huge_number", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":[1e400]}}`, 1000, secret, 1000)
	add("envelope_array_form", `{"id":"a","inbox_id":"b","envelope":["m@f","r@t"]}`, 1000, secret, 1000)
	add("envelope_array_short", `{"id":"a","inbox_id":"b","envelope":["m@f"]}`, 1000, secret, 1000)
	add("envelope_dup_rcpt", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"a@x","rcpt_to":"b@x"}}`, 1000, secret, 1000)
	add("envelope_dup_unknown", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"a@x","x":1,"x":2}}`, 1000, secret, 1000)
	for _, result := range []string{"pass", "HardFail", " FAIL ", "softfail", "neutral", "none", "TempError", "permerror", "unknown", ""} {
		add("spf_"+strings.ToLower(strings.TrimSpace(result))+"_"+strconv.Itoa(len(result)),
			object("id", "a", "inbox_id", "b", "envelope", raw(`{"rcpt_to":"x@y"}`), "authentication", raw(object("spf", raw(object("result", result, "domain", "  d.example  "))))), 1000, secret, 1000)
	}
	add("spf_no_domain", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"x@y"},"authentication":{"spf":{"result":"pass"}}}`, 1000, secret, 1000)
	add("spf_domain_null", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"x@y"},"authentication":{"spf":{"result":"pass","domain":null}}}`, 1000, secret, 1000)
	add("spf_null", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"x@y"},"authentication":{"spf":null}}`, 1000, secret, 1000)
	add("spf_result_missing", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"x@y"},"authentication":{"spf":{"domain":"x"}}}`, 1000, secret, 1000)
	add("spf_result_number", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"x@y"},"authentication":{"spf":{"result":1}}}`, 1000, secret, 1000)
	add("authentication_null", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"x@y"},"authentication":null}`, 1000, secret, 1000)
	add("authentication_string", `{"id":"a","inbox_id":"b","envelope":{"rcpt_to":"x@y"},"authentication":"x"}`, 1000, secret, 1000)
	add("id_64", object("id", strings.Repeat("a", 64), "inbox_id", "b", "envelope", raw(`{"rcpt_to":"x@y"}`)), 1000, secret, 1000)
	add("id_65", object("id", strings.Repeat("a", 65), "inbox_id", "b", "envelope", raw(`{"rcpt_to":"x@y"}`)), 1000, secret, 1000)
	add("id_unicode", object("id", "abé", "inbox_id", "b", "envelope", raw(`{"rcpt_to":"x@y"}`)), 1000, secret, 1000)
	add("id_empty", object("id", "", "inbox_id", "b", "envelope", raw(`{"rcpt_to":"x@y"}`)), 1000, secret, 1000)
	add("id_number", `{"id":1,"inbox_id":"b","envelope":{"rcpt_to":"x@y"}}`, 1000, secret, 1000)
	add("inbox_missing", `{"id":"a","envelope":{"rcpt_to":"x@y"}}`, 1000, secret, 1000)
	add("mail_from_null", `{"id":"a","inbox_id":"b","envelope":{"mail_from":null,"rcpt_to":"x@y"}}`, 1000, secret, 1000)
	add("mail_from_brackets", `{"id":"a","inbox_id":"b","envelope":{"mail_from":"<>","rcpt_to":"x@y"}}`, 1000, secret, 1000)
	add("duplicate_id", `{"id":"a","id":"b","inbox_id":"b","envelope":{"rcpt_to":"x@y"}}`, 1000, secret, 1000)
	add("not_json", `id=a`, 1000, secret, 1000)
	add("array_form", `["a","b",{"rcpt_to":"x@y"},null]`, 1000, secret, 1000)
	// header spellings
	sig := hmacHex([]byte(secret), "1000."+base)
	for name, hc := range map[string]struct{ ts, sig, secret string }{
		"no_prefix":        {"1000", sig, secret},
		"prefix_spaces":    {"1000", "  sha256=" + sig + " ", secret},
		"prefix_upper":     {"1000", "SHA256=" + sig, secret},
		"ts_spaces":        {" 1000 ", "sha256=" + sig, secret},
		"secret_spaces":    {"1000", "sha256=" + sig, "  " + secret + "\n"},
		"double_prefix":    {"1000", "sha256=sha256=" + sig, secret},
		"sig_upper":        {"1000", "sha256=" + strings.ToUpper(sig), secret},
		"ts_text":          {"later", "sha256=" + hmacHex([]byte(secret), "later."+base), secret},
		"ts_leading_zeros": {"0001000", "sha256=" + hmacHex([]byte(secret), "0001000."+base), secret},
	} {
		g.add(goldenCase{Name: "inbound.postshiba.header_" + name, Op: "inbound.postshiba", Now: 1000, Body: b64([]byte(base)),
			Timestamp: s(hc.ts), Signature: s(hc.sig), Secret: hc.secret})
	}
	g.add(goldenCase{Name: "inbound.postshiba.missing_signature", Op: "inbound.postshiba", Now: 1000, Body: b64([]byte(base)), Timestamp: s("1000"), Secret: secret})
	g.add(goldenCase{Name: "inbound.postshiba.missing_timestamp", Op: "inbound.postshiba", Now: 1000, Body: b64([]byte(base)), Signature: s(sig), Secret: secret})
	g.add(goldenCase{Name: "inbound.postshiba.changed_body", Op: "inbound.postshiba", Now: 1000, Body: b64([]byte(strings.Replace(base, "box+tag@", "evil@", 1))), Timestamp: s("1000"), Signature: s(sig), Secret: secret})
	for i, m := range g.mutations(base, 50) {
		add(fmt.Sprintf("mutated.%02d", i), m, 1000, secret, 1000)
	}
}

func svixSignature(id string, ts int64, body string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(ts, 10) + "." + body))
	return "v1," + b64(mac.Sum(nil))
}

func (g *corpus) resendInbound() {
	key := []byte("resend-svix-key-0123456789abcdef")
	secret := "whsec_" + b64(key)
	const event = `{"type":"email.received","created_at":"2026-10-28T10:00:00.000Z","data":{"email_id":"56761188-7520-42d8-8898-ff6fc54ce618","from":"ann@sender.example","to":["team@orbit.example"],"bcc":[],"cc":[],"received_for":["bcc-only@orbit.example"],"subject":"Hi"}}`
	add := func(name, body, sig string, ts int64, sec string) {
		g.add(goldenCase{Name: "inbound.resend." + name, Op: "inbound.resend", Now: inNow, Body: b64([]byte(body)),
			ID: s("msg_1"), Timestamp: s(strconv.FormatInt(ts, 10)), Signature: s(sig), Secret: sec})
	}
	addSigned := func(name, body string) { add(name, body, svixSignature("msg_1", inNow, body, key), inNow, secret) }
	add("valid_two_signatures", event, "v1,bm90LXRoaXMtb25l "+svixSignature("msg_1", inNow, event, key), inNow, secret)
	addSigned("other_type", `{"type":"domain.updated","data":{"id":"d_1"}}`)
	addSigned("no_received_for", strings.Replace(event, `"received_for":["bcc-only@orbit.example"],`, "", 1))
	add("wrong_key", event, svixSignature("msg_1", inNow, event, []byte("another-key")), inNow, secret)
	add("old", event, svixSignature("msg_1", inNow-360, event, key), inNow-360, secret)
	add("secret_without_prefix", event, svixSignature("msg_1", inNow, event, key), inNow, b64(key))
	add("secret_spaces", event, svixSignature("msg_1", inNow, event, key), inNow, "  "+secret+"\n")
	add("secret_bad_base64", event, svixSignature("msg_1", inNow, event, key), inNow, "whsec_not base64!")
	add("secret_no_padding", event, svixSignature("msg_1", inNow, event, []byte("ab")), inNow, "whsec_YWI")
	sig := svixSignature("msg_1", inNow, event, key)
	for name, sg := range map[string]string{
		"sig_tab":       "v1,xxx\t" + sig,
		"sig_vtab":      "v1,xxx\v" + sig,
		"sig_formfeed":  "v1,xxx\f" + sig,
		"sig_nbsp":      "v1,xxx " + sig,
		"sig_v2":        strings.Replace(sig, "v1,", "v2,", 1),
		"sig_no_pad":    strings.TrimRight(sig, "="),
		"sig_upper_v":   strings.Replace(sig, "v1,", "V1,", 1),
		"sig_empty":     "",
		"sig_spaces":    "   ",
		"sig_truncated": sig[:len(sig)-4],
		"sig_newlines":  "\n" + sig + "\r\n",
	} {
		add(name, event, sg, inNow, secret)
	}
	addSigned("type_missing", `{"data":{"email_id":"x","received_for":["a@b"]}}`)
	addSigned("type_number", `{"type":1}`)
	addSigned("type_array_form", `["email.received"]`)
	addSigned("data_missing", `{"type":"email.received"}`)
	addSigned("data_null", `{"type":"email.received","data":null}`)
	addSigned("email_id_missing", `{"type":"email.received","data":{"received_for":["a@b"]}}`)
	addSigned("received_for_null", `{"type":"email.received","data":{"email_id":"x","received_for":null}}`)
	addSigned("received_for_string", `{"type":"email.received","data":{"email_id":"x","received_for":"a@b"}}`)
	addSigned("received_for_commas", `{"type":"email.received","data":{"email_id":"x","from":null,"received_for":["a@b, C <c@d>",""]}}`)
	addSigned("received_for_blank", `{"type":"email.received","data":{"email_id":"x","received_for":[" "]}}`)
	addSigned("duplicate_type", `{"type":"email.received","type":"x","data":{"email_id":"x","received_for":["a@b"]}}`)
	addSigned("duplicate_data", `{"type":"email.received","data":{},"data":{"email_id":"x","received_for":["a@b"]}}`)
	addSigned("data_array_form", `{"type":"email.received","data":["x","a@b",["r@s"]]}`)
	addSigned("from_named", `{"type":"email.received","data":{"email_id":"x","from":"Ann <a@b>","received_for":["r@s"]}}`)
	addSigned("bad_utf8_unknown", "{\"type\":\"email.received\",\"x\":\"\xff\",\"data\":{\"email_id\":\"x\",\"received_for\":[\"r@s\"]}}")
	g.add(goldenCase{Name: "inbound.resend.missing_id", Op: "inbound.resend", Now: inNow, Body: b64([]byte(event)), Timestamp: s(strconv.Itoa(inNow)), Signature: s(sig), Secret: secret})
	g.add(goldenCase{Name: "inbound.resend.other_id", Op: "inbound.resend", Now: inNow, Body: b64([]byte(event)), ID: s("msg_2"), Timestamp: s(strconv.Itoa(inNow)), Signature: s(sig), Secret: secret})
	for i, m := range g.mutations(event, 50) {
		addSigned(fmt.Sprintf("mutated.%02d", i), m)
	}
}

const snsCertURL = "https://sns.us-east-1.amazonaws.com/SimpleNotificationService-abc.pem"

// snsBody signs fields (name, value in signing order) and writes the SNS JSON body.
func (g *corpus) snsBody(fields [][2]string, kind, version, keyName string, extra ...any) string {
	var text strings.Builder
	for _, f := range fields {
		text.WriteString(f[0] + "\n" + f[1] + "\n")
	}
	pairs := []any{"Type", kind, "SignatureVersion", version, "Signature", g.sign(keyName, version, text.String()), "SigningCertURL", snsCertURL}
	for _, f := range fields {
		if f[0] == "Type" {
			continue
		}
		pairs = append(pairs, f[0], f[1])
	}
	pairs = append(pairs, extra...)
	return object(pairs...)
}

func (g *corpus) sesInbound() {
	const topic = "arn:aws:sns:us-east-1:123456789012:orbit"
	receipt := func(pairs ...any) string {
		base := map[string]any{
			"notificationType": "Received",
			"mail":             map[string]any{"source": "ann@sender.example", "messageId": "o1"},
			"receipt": map[string]any{
				"recipients": []string{"bcc-only@orbit.example"},
				"spfVerdict": map[string]any{"status": "PASS"},
				"action":     map[string]any{"type": "S3", "bucketName": "orbit-mail", "objectKey": "inbound/o1"},
			},
		}
		for i := 0; i < len(pairs); i += 2 {
			path := strings.Split(pairs[i].(string), ".")
			m := base
			for _, p := range path[:len(path)-1] {
				m = m[p].(map[string]any)
			}
			if pairs[i+1] == "<delete>" {
				delete(m, path[len(path)-1])
			} else {
				m[path[len(path)-1]] = pairs[i+1]
			}
		}
		text, _ := marshalNoEscape(base)
		return string(text)
	}
	notification := func(message, timestamp string) [][2]string {
		return [][2]string{{"Message", message}, {"MessageId", "m-1"}, {"Timestamp", timestamp}, {"TopicArn", topic}, {"Type", "Notification"}}
	}
	const ts = "2026-10-28T10:00:00.000Z"
	const sent = 1_793_181_600
	add := func(name, body, cert string, now int64) {
		g.add(goldenCase{Name: "inbound.ses." + name, Op: "inbound.ses", Body: b64([]byte(body)), Cert: cert, Now: now})
	}
	valid := g.snsBody(notification(receipt(), ts), "Notification", "2", "sns")
	add("valid", valid, "sns.pem", sent+60)
	add("fresh_1h", valid, "sns.pem", sent+3600)
	add("old_3h", valid, "sns.pem", sent+3*3600)
	add("edge_2h", valid, "sns.pem", sent+7200)
	add("edge_2h_1s", valid, "sns.pem", sent+7201)
	add("future_3h", valid, "sns.pem", sent-3*3600)
	add("changed_byte", strings.Replace(valid, "inbound/o1", "inbound/o2", 1), "sns.pem", sent)
	add("version1", g.snsBody(notification(receipt(), ts), "Notification", "1", "sns"), "sns.pem", sent)
	v1 := g.snsBody(notification(receipt(), ts), "Notification", "1", "sns")
	add("version1_claims_2", strings.Replace(v1, `"SignatureVersion":"1"`, `"SignatureVersion":"2"`, 1), "sns.pem", sent)
	add("version3", strings.Replace(valid, `"SignatureVersion":"2"`, `"SignatureVersion":"3"`, 1), "sns.pem", sent)
	add("version_number", strings.Replace(valid, `"SignatureVersion":"2"`, `"SignatureVersion":2`, 1), "sns.pem", sent)
	for _, cert := range []string{"sns1024.pem", "sns2044.pem", "sns4096.pem", "ec.pem", "sns-junk.pem", "sns-crlf.pem", "sns-label.pem",
		"sns-noend.pem", "sns-badheader.pem", "sns-trailing.pem", "sns-two.pem", "sns-second.pem", "sns-utf8.pem", "sns-procheader.pem",
		"sns-onebigline.pem", "sns-spaces.pem", "sns-innerspace.pem", "sns-endonly.pem", "empty.pem"} {
		keyName := "sns"
		switch cert {
		case "sns1024.pem", "sns2044.pem", "sns4096.pem":
			keyName = strings.TrimSuffix(cert, ".pem")
		}
		add("cert_"+strings.TrimSuffix(cert, ".pem"), g.snsBody(notification(receipt(), ts), "Notification", "2", keyName), cert, sent)
	}
	add("wrong_cert", g.snsBody(notification(receipt(), ts), "Notification", "2", "sns4096"), "sns.pem", sent)
	// a signature one byte short, and one equal to the modulus length but for another key
	short := strings.Replace(valid, `"Signature":"`, `"Signature":"AAAA`, 1)
	add("signature_prefixed", short, "sns.pem", sent)
	add("signature_bad_base64", strings.Replace(valid, `"Signature":"`, `"Signature":"*`, 1), "sns.pem", sent)
	add("signature_empty", g.replaceSignature(valid, ""), "sns.pem", sent)
	confirmation := [][2]string{
		{"Message", "You have chosen to subscribe"}, {"MessageId", "m-2"},
		{"SubscribeURL", "https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription&Token=t"},
		{"Timestamp", ts}, {"Token", "t"}, {"TopicArn", topic}, {"Type", "SubscriptionConfirmation"},
	}
	add("confirmation", g.snsBody(confirmation, "SubscriptionConfirmation", "2", "sns"), "sns.pem", sent)
	noURL := [][2]string{{"Message", "m"}, {"MessageId", "m-2"}, {"SubscribeURL", ""}, {"Timestamp", ts}, {"Token", ""}, {"TopicArn", topic}, {"Type", "SubscriptionConfirmation"}}
	body := g.snsBody(noURL, "SubscriptionConfirmation", "2", "sns")
	body = strings.Replace(strings.Replace(body, `,"SubscribeURL":""`, "", 1), `,"Token":""`, "", 1)
	add("confirmation_no_url", body, "sns.pem", sent)
	add("unsubscribe", g.snsBody([][2]string{{"Message", "m"}, {"MessageId", "m"}, {"Timestamp", ts}, {"TopicArn", topic}, {"Type", "UnsubscribeConfirmation"}}, "UnsubscribeConfirmation", "2", "sns"), "sns.pem", sent)
	withSubject := [][2]string{{"Message", receipt()}, {"MessageId", "m-1"}, {"Subject", "Amazon SES Email Receipt Notification"}, {"Timestamp", ts}, {"TopicArn", topic}, {"Type", "Notification"}}
	add("with_subject", g.snsBody(withSubject, "Notification", "2", "sns"), "sns.pem", sent)
	add("subject_unsigned", g.snsBody(notification(receipt(), ts), "Notification", "2", "sns", "Subject", "added"), "sns.pem", sent)
	add("subject_null", g.snsBody(notification(receipt(), ts), "Notification", "2", "sns", "Subject", nil), "sns.pem", sent)
	for name, r := range map[string]string{
		"not_received":       receipt("notificationType", "Bounce"),
		"not_s3":             receipt("receipt.action.type", "SNS"),
		"no_bucket":          receipt("receipt.action.bucketName", "<delete>"),
		"no_key":             receipt("receipt.action.objectKey", "<delete>"),
		"no_both":            receipt("receipt.action.bucketName", "<delete>", "receipt.action.objectKey", "<delete>"),
		"spf_fail":           receipt("receipt.spfVerdict", map[string]any{"status": "FAIL"}),
		"spf_processing":     receipt("receipt.spfVerdict", map[string]any{"status": "PROCESSING_FAILED"}),
		"spf_gray":           receipt("receipt.spfVerdict", map[string]any{"status": "GRAY"}),
		"spf_lower":          receipt("receipt.spfVerdict", map[string]any{"status": "pass"}),
		"spf_missing":        receipt("receipt.spfVerdict", "<delete>"),
		"spf_null":           receipt("receipt.spfVerdict", nil),
		"spf_no_status":      receipt("receipt.spfVerdict", map[string]any{}),
		"source_upper":       receipt("mail.source", "Ann <ANN@Sender.EXAMPLE>"),
		"source_null":        receipt("mail.source", nil),
		"source_missing":     receipt("mail.source", "<delete>"),
		"source_bounce":      receipt("mail.source", "<>"),
		"source_no_at":       receipt("mail.source", "postmaster"),
		"source_two_at":      receipt("mail.source", "a@b@C.d"),
		"recipients_odd":     receipt("receipt.recipients", []string{"a@b, c@d", "", "E <e@f>"}),
		"recipients_missing": receipt("receipt.recipients", "<delete>"),
		"recipients_null":    receipt("receipt.recipients", nil),
		"mail_missing":       receipt("mail", "<delete>"),
		"action_missing":     receipt("receipt.action", "<delete>"),
		"type_missing":       receipt("notificationType", "<delete>"),
	} {
		add("receipt_"+name, g.snsBody(notification(r, ts), "Notification", "2", "sns"), "sns.pem", sent)
	}
	add("message_not_json", g.snsBody(notification("not json", ts), "Notification", "2", "sns"), "sns.pem", sent)
	add("message_dup_field", g.snsBody(notification(`{"notificationType":"Received","notificationType":"Received","mail":{},"receipt":{"action":{"type":"S3","bucketName":"b","objectKey":"k"}}}`, ts), "Notification", "2", "sns"), "sns.pem", sent)
	for name, stamp := range map[string]string{
		"no_fraction": "2026-10-28T10:00:00Z", "yesterday": "yesterday", "bad_fraction": "2026-10-28T10:00:00,123Z",
		"month_13": "2026-13-28T10:00:00Z", "leap_second": "2026-10-28T10:00:60Z", "offset": "2026-10-28T10:00:00+00:00",
		"lowercase_z": "2026-10-28T10:00:00z", "space": "2026-10-28 10:00:00Z", "long_fraction": "2026-10-28T10:00:00.123456789Z",
		"dot_only": "2026-10-28T10:00:00.Z", "unicode_19": "2026-10-28T10:00:0éZ", "unicode_18": "2026-10-28T10:00:éZ",
		"year_0": "0000-01-01T00:00:00Z", "plus_digits": "2026-+1-28T10:00:00Z", "day_31_feb": "2026-02-31T10:00:00Z",
	} {
		add("timestamp_"+name, g.snsBody(notification(receipt(), stamp), "Notification", "2", "sns"), "sns.pem", sent)
	}
	add("envelope_missing_signature", strings.Replace(valid, `"Signature":`, `"Signatur":`, 1), "sns.pem", sent)
	add("envelope_dup_type", strings.Replace(valid, `{"Type":"Notification",`, `{"Type":"Notification","Type":"Notification",`, 1), "sns.pem", sent)
	add("envelope_unknown_fields", strings.Replace(valid, `{"Type"`, `{"UnsubscribeURL":"https://x","Extra":[1,{"a":null}],"Type"`, 1), "sns.pem", sent)
	for i, m := range g.mutations(valid, 40) {
		g.add(goldenCase{Name: fmt.Sprintf("inbound.ses.envelope.mutated.%02d", i), Op: "inbound.ses.envelope", Body: b64([]byte(m))})
	}
	g.add(goldenCase{Name: "inbound.ses.envelope.valid", Op: "inbound.ses.envelope", Body: b64([]byte(valid))})
	g.add(goldenCase{Name: "inbound.ses.envelope.confirmation", Op: "inbound.ses.envelope", Body: b64([]byte(body))})
	for i, u := range []string{
		snsCertURL, "https://sns.us-east-1.amazonaws.com.evil.example/x.pem", "http://sns.us-east-1.amazonaws.com/x.pem",
		"https://evil.example/sns.us-east-1.amazonaws.com/x.pem", "https://user@sns.us-east-1.amazonaws.com/x.pem",
		"https://sns.us-east-1.amazonaws.com:8443/x.pem", "https://sns.us-east-1.amazonaws.com/x.txt",
		"https://s3.us-east-1.amazonaws.com/x.pem", "https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription&Token=t",
		"https://sns.us-east-1.amazonaws.com", "https://sns.us-east-1.amazonaws.com?x=1", "https://sns.us-east-1.amazonaws.com#a",
		"https://sns..amazonaws.com/x.pem", "https://sns.amazonaws.com/x.pem", "https://SNS.us-east-1.amazonaws.com/x.pem",
		"https://sns.US-EAST-1.amazonaws.com/x.pem", "https://sns.us_east_1.amazonaws.com/x.pem", "https://sns.cn-north-1.amazonaws.com.cn/x.pem",
		"https://sns.us-east-1.amazonaws.com/x.pem?y", "https://sns.us-east-1.amazonaws.com/x.pem#y", "https://sns.us-east-1.amazonaws.com/.pem",
		"https://sns.us-east-1.amazonaws.com/a/b.pem", "HTTPS://sns.us-east-1.amazonaws.com/x.pem", "https://sns.a.b.amazonaws.com/x.pem",
		"https://sns.us-gov-west-1.amazonaws.com/x.PEM", "", "https://", "https://sns.é.amazonaws.com/x.pem",
		"https://sns.us-east-1.amazonaws.com\\@evil.example/x.pem", "https://sns.us-east-1.amazonaws.com/x.pem\n",
	} {
		g.add(goldenCase{Name: fmt.Sprintf("inbound.ses.url.%02d", i), Op: "inbound.ses.url", Text: u})
	}
}

func (g *corpus) replaceSignature(body, sig string) string {
	start := strings.Index(body, `"Signature":"`) + len(`"Signature":"`)
	end := start + strings.Index(body[start:], `"`)
	return body[:start] + sig + body[end:]
}

// ---------------------------------------------------------------------------------- events

const evNow = 1_793_091_200

func headersOf(pairs ...string) [][2]string {
	out := [][2]string{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, [2]string{pairs[i], pairs[i+1]})
	}
	return out
}

func (g *corpus) event(name, kind string, headers [][2]string, body string, secretKind string, mutate func(*goldenCase)) {
	c := goldenCase{Name: "events." + kind + "." + name, Op: "events", Kind: kind, Headers: headers, Body: b64([]byte(body)), SecretKind: secretKind, Now: evNow}
	if mutate != nil {
		mutate(&c)
	}
	g.add(c)
}

func (g *corpus) postshibaEvents() {
	const secret = "postshiba-endpoint-secret"
	headers := func(body string, ts int64, sec string) [][2]string {
		return headersOf("X-Capsule-Timestamp", strconv.FormatInt(ts, 10), "X-Capsule-Signature", "sha256="+hmacHex([]byte(sec), strconv.FormatInt(ts, 10)+"."+body))
	}
	sec := func(c *goldenCase) { c.Secret = secret }
	add := func(name, body string) { g.event(name, "postshiba", headers(body, evNow, secret), body, "hmac", sec) }
	bounce := object("event", "bounce", "email", "you@example.com", "timestamp", evNow-30, "sg_event_id", "capsule-45",
		"sg_message_id", "abc@capsule.test", "smtp-id", "<abc@capsule.test>",
		"response", "550 5.1.1 The email account that you tried to reach does not exist",
		"reason", "550 5.1.1 The email account that you tried to reach does not exist", "status", "5.1.1", "type", "bounce",
		"tenant_id", "default", "from", "hello@mail.example.com", "unique_args", raw(`{"orbit":"0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"}`),
		"orbit", "0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f")
	list := "[" + bounce + "]"
	add("valid", list)
	g.event("wrong_secret", "postshiba", headers(list, evNow, "another-secret"), list, "hmac", sec)
	g.event("changed_body", "postshiba", headers(list, evNow, secret), strings.Replace(list, "you@example.com", "me@example.com", 1), "hmac", sec)
	g.event("no_headers", "postshiba", nil, list, "hmac", sec)
	g.event("old", "postshiba", headers(list, evNow-360, secret), list, "hmac", sec)
	g.event("header_case", "postshiba", headersOf("x-CAPSULE-timestamp", strconv.Itoa(evNow), "X-Capsule-SIGNATURE", "sha256="+hmacHex([]byte(secret), strconv.Itoa(evNow)+"."+list)), list, "hmac", sec)
	g.event("header_first_wins", "postshiba", append(headers(list, evNow, secret), headersOf("X-Capsule-Signature", "bad")...), list, "hmac", sec)
	g.event("header_bad_first", "postshiba", append(headersOf("X-Capsule-Signature", "bad"), headers(list, evNow, secret)...), list, "hmac", sec)
	g.event("header_unicode_fold", "postshiba", headersOf("X-Capſule-Timestamp", strconv.Itoa(evNow), "X-Capsule-Signature", "sha256="+hmacHex([]byte(secret), strconv.Itoa(evNow)+"."+list)), list, "hmac", sec)
	add("mixed", `[{"event":"bounce","type":"blocked","email":"a@example.com","timestamp":1793091200,"response":"554 Message rejected due to policy"},`+
		`{"event":"spamreport","email":"b@example.com","timestamp":1793091200},{"event":"deferred","email":"c@example.com","timestamp":1793091200,"response":"451 4.2.0 Try later"},`+
		`{"event":"processed","email":"d@example.com","timestamp":1793091200},{"event":"delivered","email":"e@example.com","timestamp":1793091200,"response":"250 2.0.0 OK"}]`)
	add("object_form", bounce)
	add("not_array", `"x"`)
	add("number", `5`)
	add("empty_array", `[]`)
	add("array_of_junk", `[1,"x",null,[],{}]`)
	add("not_json", `[{]`)
	add("duplicate_keys_last_wins", `[{"event":"bounce","event":"delivered","email":"a@b"}]`)
	for i, item := range []string{
		`{"event":"bounce","email":"a@b","response":"smtp; 550 x","status":"5.1.1"}`,
		`{"event":"bounce","email":"a@b","response":"550 5.1.1 x","status":"5.1.1"}`,
		`{"event":"bounce","email":"a@b","reason":"550 user unknown","status":"5.1.1"}`,
		`{"event":"bounce","email":"a@b","response":"","reason":"ignored","status":"5.1.1"}`,
		`{"event":"bounce","email":"a@b","response":null,"reason":"used","status":" 5.1.1 "}`,
		`{"event":"bounce","email":"a@b","status":"5.1.1"}`,
		`{"event":"bounce","email":"a@b","status":""}`,
		`{"event":"bounce","email":"a@b","response":"SMTP ; Mailbox full ","status":"4.2.2"}`,
		`{"event":"bounce","email":"a@b","response":"x-smtp; full"}`,
		`{"event":"bounce","type":"blocked","email":"a@b"}`,
		`{"event":"bounce","type":"blocked","email":"a@b","response":"550 5.7.1 blocked"}`,
		`{"event":"bounce","type":"blocked","email":"a@b","response":"blocked (5.7.26)"}`,
		`{"event":"bounce","type":"blocked","email":"a@b","response":"550 blocked 2024.1.1"}`,
		`{"event":"bounce","type":"blocked","email":"a@b","response":"550 5.7.1234 blocked"}`,
		`{"event":"bounce","type":"blocked","email":"a@b","response":"550 6.7.1 blocked"}`,
		`{"event":"bounce","type":"blocked","email":"a@b","response":"550 4.7.1 x"}`,
		`{"event":"dropped","email":"a@b","reason":"Bounced Address"}`,
		`{"event":"dropped","type":"blocked","email":"a@b"}`,
		`{"event":"deferred","email":"a@b"}`,
		`{"event":"spamreport","email":"a@b","response":"x"}`,
		`{"event":"open","email":"a@b"}`,
		`{"event":"delivered","email":"no-at-sign"}`,
		`{"event":"delivered","email":"Name <a@b>"}`,
		`{"event":"delivered","email":" <a@b> "}`,
		`{"event":"delivered","email":"a@b>x<"}`,
		`{"event":"delivered","email":1}`,
		`{"event":"delivered"}`,
		`{"event":1,"email":"a@b"}`,
		`{"email":"a@b"}`,
		`{"event":"delivered","email":"a@b","timestamp":1793091200.5}`,
		`{"event":"delivered","email":"a@b","timestamp":0}`,
		`{"event":"delivered","email":"a@b","timestamp":-5}`,
		`{"event":"delivered","email":"a@b","timestamp":"1793091200"}`,
		`{"event":"delivered","email":"a@b","timestamp":1e300}`,
		`{"event":"delivered","email":"a@b","timestamp":18446744073709551615}`,
		`{"event":"delivered","email":"a@b","timestamp":9223372036854775.807}`,
		`{"event":"delivered","email":"a@b","timestamp":0.0001}`,
		`{"event":"delivered","email":"a@b","timestamp":-0}`,
		`{"event":"delivered","email":"a@b","unique_args":{"orbit":42}}`,
		`{"event":"delivered","email":"a@b","unique_args":{"orbit":4.2e1}}`,
		`{"event":"delivered","email":"a@b","unique_args":{"orbit":-1}}`,
		`{"event":"delivered","email":"a@b","unique_args":{"orbit":"  "},"orbit":"top"}`,
		`{"event":"delivered","email":"a@b","unique_args":{"orbit":true},"orbit":" top "}`,
		`{"event":"delivered","email":"a@b","unique_args":[],"orbit":7}`,
		`{"event":"delivered","email":"a@b","unique_args":"x","orbit":null}`,
		`{"event":"delivered","email":"a@b","sg_message_id":"<<id>>","smtp-id":"  < x@y >  "}`,
		`{"event":"delivered","email":"a@b","sg_message_id":"<>","smtp-id":""}`,
		`{"event":"delivered","email":"a@b","sg_message_id":7}`,
	} {
		add(fmt.Sprintf("item_%02d", i), "["+item+"]")
	}
	for i, m := range g.mutations(list, 40) {
		add(fmt.Sprintf("mutated.%02d", i), m)
	}
}

func (g *corpus) mailgunEvents() {
	const key = "key-mailgun-webhook-signing"
	const token = "a8ce0edb2dd8301dee6c2405235584e45aa91d1e9f979f3de0"
	failed := func(edits ...string) string {
		data := map[string]any{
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
		for i := 0; i < len(edits); i += 2 {
			path := strings.Split(edits[i], ".")
			m := data
			for _, p := range path[:len(path)-1] {
				m = m[p].(map[string]any)
			}
			if edits[i+1] == "<delete>" {
				delete(m, path[len(path)-1])
			} else {
				m[path[len(path)-1]] = json.RawMessage(edits[i+1])
			}
		}
		text, _ := marshalNoEscape(data)
		return string(text)
	}
	body := func(ts int64, signKey, data string) string {
		tsText := strconv.FormatInt(ts, 10)
		return object("signature", raw(object("timestamp", tsText, "token", token, "signature", hmacHex([]byte(signKey), tsText+token))), "event-data", raw(data))
	}
	sec := func(c *goldenCase) { c.Secret = key }
	add := func(name, b string) { g.event(name, "mailgun", nil, b, "hmac", sec) }
	add("valid", body(evNow, key, failed()))
	add("wrong_key", body(evNow, "another-key", failed()))
	add("old", body(evNow-360, key, failed()))
	add("future", body(evNow+301, key, failed()))
	add("edge", body(evNow-300, key, failed()))
	add("no_signature", `{"event-data":{}}`)
	add("no_event_data", object("signature", raw(object("timestamp", strconv.Itoa(evNow), "token", token, "signature", hmacHex([]byte(key), strconv.Itoa(evNow)+token)))))
	add("event_data_null", body(evNow, key, "null"))
	add("event_data_string", body(evNow, key, `"x"`))
	add("temporary_no_vars", body(evNow, key, failed("severity", `"temporary"`, "user-variables", `[]`)))
	for _, e := range []string{"complained", "opened", "delivered", "permanent_fail", "temporary_fail", "accepted", "unsubscribed"} {
		add("event_"+e, body(evNow, key, failed("event", `"`+e+`"`)))
	}
	add("permanent_fail_temporary_severity", body(evNow, key, failed("event", `"permanent_fail"`, "severity", `"temporary"`)))
	add("temporary_fail_permanent", body(evNow, key, failed("event", `"temporary_fail"`)))
	for _, r := range []string{"old", "espblock", "generic", "suppress-bounce", ""} {
		add("reason_"+r, body(evNow, key, failed("reason", `"`+r+`"`)))
	}
	add("espblock_with_enhanced", body(evNow, key, failed("reason", `"espblock"`, "delivery-status.message", `"blocked by policy"`, "delivery-status.enhanced-code", `"5.7.1"`)))
	add("espblock_no_status", body(evNow, key, failed("reason", `"espblock"`, "delivery-status", "<delete>")))
	for i, st := range []string{
		`{"code":0,"message":"x"}`, `{"code":"0","message":"x"}`, `{"code":"550","message":"550 already"}`, `{"code":550.0,"message":"x"}`,
		`{"code":5.5e2,"message":"x"}`, `{"code":-1,"message":"x"}`, `{"code":true,"message":"x"}`, `{"code":" 550 ","message":"x"}`,
		`{"code":550,"message":"","description":"smtp; desc"}`, `{"code":550,"message":"   ","description":"desc"}`,
		`{"code":550,"message":"smtp;","description":"desc"}`, `{"code":550,"message":null,"description":null}`,
		`{"code":550,"enhanced-code":"5.1.1"}`, `{"enhanced-code":"5.1.1","message":"has 5.1.1 inside"}`,
		`{"enhanced-code":"","message":"m"}`, `{"enhanced-code":5,"message":"m"}`, `{"code":550,"enhanced-code":"5.1.1","message":"550 5.1.1 x"}`,
		`{"code":421,"enhanced-code":"4.4.2","message":"timeout"}`, `[]`, `"text"`, `{"code":18446744073709551616}`,
		`{"code":1e21,"message":"m"}`, `{"code":0.1}`, `{"code":-0.0,"message":"m"}`, `{"code":100000000000000000000.0}`,
	} {
		add(fmt.Sprintf("status_%02d", i), body(evNow, key, failed("delivery-status", st)))
	}
	for i, uv := range []string{`{"orbit":12345678901234567890}`, `{"orbit":-12}`, `{"orbit":1.25}`, `{"orbit":" x "}`, `{"orbit":""}`,
		`{"orbit":null}`, `{"orbit":{}}`, `{"Orbit":"x"}`, `"orbit"`, `null`, `{"orbit":1e-7}`, `{"orbit":123456789012345680000}`} {
		add(fmt.Sprintf("user_variables_%02d", i), body(evNow, key, failed("user-variables", uv)))
	}
	for i, ts := range []string{`1793091170`, `"1793091170.5"`, `-1`, `0`, `1e10`, `null`, `1793091170.9999999`, `179309117.05923693`} {
		add(fmt.Sprintf("data_timestamp_%02d", i), body(evNow, key, failed("timestamp", ts)))
	}
	add("no_recipient", body(evNow, key, failed("recipient", "<delete>")))
	add("recipient_no_at", body(evNow, key, failed("recipient", `"nobody"`)))
	add("recipient_named", body(evNow, key, failed("recipient", `"Bad <bad@x.y>"`)))
	add("message_id_brackets", body(evNow, key, failed("message", `{"headers":{"message-id":"<id@x>"}}`)))
	add("message_missing", body(evNow, key, failed("message", "<delete>")))
	add("event_missing", body(evNow, key, failed("event", "<delete>")))
	// the signature object
	sig := func(ts any, tok any, signature any) string {
		return object("signature", raw(object("timestamp", ts, "token", tok, "signature", signature)), "event-data", raw(failed()))
	}
	nowText := strconv.Itoa(evNow)
	good := hmacHex([]byte(key), nowText+token)
	add("ts_number", sig(json.Number(nowText), token, good))
	add("ts_float_number", sig(json.Number(nowText+".0"), token, hmacHex([]byte(key), nowText+".0"+token)))
	add("ts_float_text", sig(nowText+".0", token, hmacHex([]byte(key), nowText+".0"+token)))
	add("ts_bool", sig(true, token, good))
	add("ts_null", sig(nil, token, good))
	add("ts_spaces", sig(" "+nowText+" ", token, hmacHex([]byte(key), " "+nowText+" "+token)))
	add("ts_exp_number", sig(json.Number("1.7930912e9"), token, hmacHex([]byte(key), "1793091200.0"+token)))
	add("ts_exp_number_text", sig(json.Number("1.7930912e9"), token, hmacHex([]byte(key), "1.7930912e9"+token)))
	add("ts_huge", sig(json.Number("1e400"), token, good))
	add("ts_negative", sig(json.Number("-5"), token, hmacHex([]byte(key), "-5"+token)))
	add("token_number", sig(nowText, 5, good))
	add("signature_upper", sig(nowText, token, strings.ToUpper(good)))
	add("signature_number", sig(nowText, token, 5))
	g.event("key_spaces", "mailgun", nil, body(evNow, key, failed()), "hmac", func(c *goldenCase) { c.Secret = "  " + key + "\t" })
	add("duplicate_signature", `{"signature":{},"signature":`+strings.TrimPrefix(body(evNow, key, failed()), `{"signature":`))
	add("duplicate_unknown", strings.Replace(body(evNow, key, failed()), `{"signature"`, `{"x":1,"x":2,"signature"`, 1))
	add("data_lone_surrogate", body(evNow, key, failed("recipient-domain", `"\udc00"`)))
	add("unknown_lone_surrogate", strings.Replace(body(evNow, key, failed()), `{"signature"`, `{"x":"\udc00","signature"`, 1))
	add("array_form", "["+object("timestamp", nowText, "token", token, "signature", good)+","+failed()+"]")
	add("signature_array_form", object("signature", raw(`["`+nowText+`","`+token+`","`+good+`"]`), "event-data", raw(failed())))
	add("data_duplicate_keys", body(evNow, key, `{"event":"failed","event":"delivered","recipient":"a@b"}`))
	for i, m := range g.mutations(body(evNow, key, failed()), 40) {
		add(fmt.Sprintf("mutated.%02d", i), m)
	}
}

func (g *corpus) resendEvents() {
	key := []byte("resend-svix-key-0123456789abcdef")
	secret := "whsec_" + b64(key)
	headers := func(id string, ts int64, body string, k []byte) [][2]string {
		return headersOf("svix-id", id, "svix-timestamp", strconv.FormatInt(ts, 10), "svix-signature", svixSignature(id, ts, body, k))
	}
	sec := func(c *goldenCase) { c.Secret = secret }
	add := func(name, body string) {
		g.event(name, "resend", headers("msg_1", evNow, body, key), body, "hmac", sec)
	}
	bounced := func(data ...any) string {
		pairs := []any{"broadcast_id", "8b146471-e88e-4322-86af-016cd36fd216", "created_at", "2026-10-27T08:52:11.894719+00:00",
			"email_id", "56761188-7520-42d8-8898-ff6fc54ce618", "message_id", "<0190d0c4.abc@one.test>", "from", "Acme <onboarding@resend.dev>",
			"to", []string{"delivered@resend.dev"}, "subject", "Sending this example",
			"bounce", raw(`{"diagnosticCode":["smtp; 550 5.1.1 user unknown"],"message":"The recipient's email address is on the suppression list because it has a recent history of producing hard bounces.","subType":"General","type":"Permanent"}`),
			"tags", raw(`{"category":"confirm_email"}`)}
		for i := 0; i < len(data); i += 2 {
			replaced := false
			for j := 0; j < len(pairs); j += 2 {
				if pairs[j] == data[i] {
					pairs[j+1], replaced = data[i+1], true
				}
			}
			if !replaced {
				pairs = append(pairs, data[i], data[i+1])
			}
		}
		return object(pairs...)
	}
	event := func(kind, created string, data string) string {
		return object("type", kind, "created_at", created, "data", raw(data))
	}
	valid := event("email.bounced", "2026-10-27T08:52:12.126Z", bounced())
	add("valid", valid)
	g.event("wrong_key", "resend", headers("msg_1", evNow, valid, []byte("another-key")), valid, "hmac", sec)
	other := headers("msg_1", evNow, valid, key)
	other[0][1] = "msg_2"
	g.event("other_id", "resend", other, valid, "hmac", sec)
	g.event("old", "resend", headers("msg_1", evNow-360, valid, key), valid, "hmac", sec)
	g.event("no_headers", "resend", nil, valid, "hmac", sec)
	g.event("header_case", "resend", headersOf("Svix-Id", "msg_1", "SVIX-TIMESTAMP", strconv.Itoa(evNow), "Svix-Signature", svixSignature("msg_1", evNow, valid, key)), valid, "hmac", sec)
	for _, kind := range []string{"email.complained", "email.delivery_delayed", "email.opened", "email.delivered", "email.suppressed", "email.failed", "email.sent", "email.received", ""} {
		add("type_"+kind, event(kind, "2026-10-27T08:52:12.126Z", bounced()))
	}
	add("failed_reason", event("email.failed", "2026-10-27T08:52:12.126Z", bounced("failed", raw(`{"reason":"smtp; reached the daily quota"}`))))
	add("failed_reason_number", event("email.failed", "2026-10-27T08:52:12.126Z", bounced("failed", raw(`{"reason":5}`))))
	for i, b := range []string{
		`{"diagnosticCode":"smtp; 550 single","type":"Permanent"}`, `{"diagnosticCode":[1,"","smtp;","SMTP; 552 second"],"type":"Permanent"}`,
		`{"diagnosticCode":[],"message":"fallback message","type":"Transient"}`, `{"diagnosticCode":null,"message":"  ","type":"Undetermined"}`,
		`{"diagnosticCode":{"a":"b"},"message":"m"}`, `{"type":"permanent"}`, `{}`, `null`, `"x"`, `[1]`,
	} {
		add(fmt.Sprintf("bounce_%02d", i), event("email.bounced", "2026-10-27T08:52:12.126Z", bounced("bounce", raw(b))))
	}
	add("suppressed_no_bounce", event("email.suppressed", "2026-10-27T08:52:12.126Z", object("email_id", "x", "to", []string{"a@b"})))
	for i, tags := range []string{
		`{"orbit":"corr-1"}`, `{"orbit":7}`, `{"orbit":" "}`, `[{"name":"orbit","value":"from-list"}]`,
		`[{"name":"x","value":"y"},{"name":"orbit","value":" spaced "}]`, `[{"name":"orbit"},{"name":"orbit","value":"second"}]`,
		`[{"name":"orbit","value":5},{"name":"orbit","value":"str"}]`, `[]`, `"orbit"`, `null`, `[["orbit","x"]]`,
	} {
		add(fmt.Sprintf("tags_%02d", i), event("email.delivered", "2026-10-27T08:52:12.126Z", bounced("tags", raw(tags))))
	}
	for i, to := range []any{
		"single@x.y", []string{"a@b", "Name <c@d>", "no-at", "", " e@f "}, []any{1, nil, "g@h"}, nil, 5, []string{}, "no-at",
	} {
		add(fmt.Sprintf("to_%02d", i), event("email.delivered", "2026-10-27T08:52:12.126Z", bounced("to", to)))
	}
	for i, created := range []string{
		"2026-10-27T08:52:12Z", "2026-10-27 08:52:12.5Z", "2026-10-27T08:52:12.1234567+01:00", "2026-10-27T08:52:12-0530",
		"2026-10-27T08:52:12+05", "2026-10-27T08:52:12+5:30", "2026-10-27T08:52:12z", "2026-10-27T08:52:12", "2026-10-27T08:52:12.Z",
		"2026-10-27T08:52:12+24:00", "2026-10-27T08:52:12+23:60", "2026-10-27T08:52:12+-1:00", "2026-10-27T08:52:12++1:00",
		" 2026-10-27T08:52:12Z ", "2026-10-27t08:52:12Z", "1969-12-31T23:59:59.999Z", "0001-01-01T00:00:00Z", "9999-12-31T23:59:60Z",
		"2026-10-27T08:52:12.000000000000000000001Z", "2026-02-30T00:00:00Z", "2026-10-27T08:52:12+0:30", "2026-10-27T08:52:12+1",
		"2026-10-27T08:52:12+", "2026-10-27T08:52:12+:", "2026-10-27T08:52:12+12:", "2026-10-27T08:52:1éZ", "2026-10-27T08:52:éZ",
		"2026-10-27T08:52:12.1é", "2026-10-27T08:52:12+é", "2026-10-27T08:52:12+1é", " 2026-10-27T08:52:12Z",
		"2026-10-27T08:52:12+00:00:00", "2026-10-27T08:52:12+0000", "2026-10-27T08:52:12-00:30", "2026-10-27T08:52:12+99",
	} {
		add(fmt.Sprintf("created_at_%02d", i), event("email.delivered", created, bounced()))
	}
	add("created_at_number", strings.Replace(event("email.delivered", "x", bounced()), `"created_at":"x"`, `"created_at":1793091200`, 1))
	add("data_missing", object("type", "email.delivered"))
	add("ids_missing", event("email.delivered", "2026-10-27T08:52:12Z", object("to", []string{"a@b"})))
	add("ids_brackets", event("email.delivered", "2026-10-27T08:52:12Z", object("to", []string{"a@b"}, "email_id", "<e>", "message_id", " <<m@x>> ")))
	add("lone_surrogate", strings.Replace(valid, `"subject":"Sending this example"`, `"subject":"\ud800"`, 1))
	add("not_json", `{"type":`)
	for i, m := range g.mutations(valid, 40) {
		add(fmt.Sprintf("mutated.%02d", i), m)
	}
}

const postmarkBounce = `{
  "RecordType": "Bounce",
  "MessageStream": "outbound",
  "ID": 4323372036854775807,
  "Type": "HardBounce",
  "TypeCode": 1,
  "Name": "Hard bounce",
  "Tag": "Test",
  "MessageID": "883953f4-6105-42a2-a16a-77a8eac79483",
  "Metadata": {"orbit": "0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"},
  "ServerID": 23,
  "Description": "The server was unable to deliver your message (ex: unknown user, mailbox not found).",
  "Details": "Test bounce details",
  "Email": "john@example.com",
  "From": "sender@example.com",
  "BouncedAt": "2019-11-05T16:33:54.9070259Z",
  "DumpAvailable": true,
  "Inactive": true,
  "CanActivate": true,
  "Subject": "Test subject",
  "Content": "Test content"
}`

func (g *corpus) postmarkEvents() {
	basicSecret := func(c *goldenCase) { c.User, c.Password = "orbit", "s3cret-webhook" }
	auth := headersOf("Authorization", basic("orbit", "s3cret-webhook"))
	add := func(name, body string) { g.event(name, "postmark", auth, body, "basic", basicSecret) }
	add("valid", postmarkBounce)
	for name, h := range map[string][][2]string{
		"wrong_password": headersOf("Authorization", basic("orbit", "guess")), "wrong_user": headersOf("Authorization", basic("other", "s3cret-webhook")),
		"no_header": nil, "lowercase_header": headersOf("authorization", basic("orbit", "s3cret-webhook")),
		"upper_header": headersOf("AUTHORIZATION", basic("orbit", "s3cret-webhook")),
	} {
		g.event(name, "postmark", h, postmarkBounce, "basic", basicSecret)
	}
	g.event("hmac_secret", "postmark", auth, postmarkBounce, "hmac", func(c *goldenCase) { c.Secret = "x" })
	replace := func(old, new string) string { return strings.Replace(postmarkBounce, old, new, 1) }
	add("spam_complaint", strings.Replace(replace(`"RecordType": "Bounce"`, `"RecordType": "SpamComplaint"`), `"TypeCode": 1`, `"TypeCode": 100001`, 1))
	for _, code := range []string{"1", "100000", "100002", "100006", "100009", "100001", "2", "256", "4096", "64", "16", "0", "-1", "1.0", `"1"`, "null",
		"18446744073709551615", "9223372036854775807", "1e0", "100006.0", "true"} {
		add("type_code_"+code, replace(`"TypeCode": 1`, `"TypeCode": `+code))
	}
	add("blocked_with_enhanced", strings.Replace(replace(`"TypeCode": 1`, `"TypeCode": 100006`), `"Test bounce details"`, `"smtp;550 5.7.1 Blocked"`, 1))
	add("blocked_no_details", strings.Replace(strings.Replace(replace(`"TypeCode": 1`, `"TypeCode": 100009`), `"Details": "Test bounce details",`, "", 1), `"Description": "The server was unable to deliver your message (ex: unknown user, mailbox not found).",`, "", 1))
	add("details_empty", replace(`"Details": "Test bounce details"`, `"Details": " "`))
	add("details_null", replace(`"Details": "Test bounce details"`, `"Details": null`))
	add("delivery", `{"RecordType":"Delivery","MessageID":"<m-1>","Recipient":"Jo <jo@x.y>","DeliveredAt":"2026-10-27T08:52:12-04:00","Metadata":{"orbit":17},"Details":"ok"}`)
	add("delivery_no_recipient", `{"RecordType":"Delivery","Email":"jo@x.y"}`)
	add("complaint_no_email", `{"RecordType":"SpamComplaint","Recipient":"jo@x.y"}`)
	add("open", `{"RecordType":"Open","Email":"jo@x.y"}`)
	add("record_type_missing", `{"Email":"jo@x.y","TypeCode":1}`)
	add("not_json", `RecordType=Bounce`)
	add("array", `[`+postmarkBounce+`]`)
	add("duplicate_record_type", `{"RecordType":"Open","RecordType":"Bounce","TypeCode":1,"Email":"a@b"}`)
	add("lone_surrogate", replace(`"Content": "Test content"`, `"Content": "\udfff"`))
	add("invalid_utf8", replace(`"Content": "Test content"`, "\"Content\": \"\xc3\x28\""))
	add("huge_number", replace(`"ServerID": 23`, `"ServerID": 1e400`))
	add("tiny_number", replace(`"ServerID": 23`, `"ServerID": 1e-400`))
	add("depth_127", replace(`"Content": "Test content"`, `"Content": `+strings.Repeat("[", 126)+strings.Repeat("]", 126)))
	add("depth_128", replace(`"Content": "Test content"`, `"Content": `+strings.Repeat("[", 127)+strings.Repeat("]", 127)))
	for i, orbit := range []string{`0.1`, `1.5`, `100.0`, `-0`, `-0.0`, `1e-7`, `1e20`, `1e15`, `1e16`, `123456789012345678901234567890`, `0.000001`, `0.00001`,
		`1.7976931348623157e308`, `5e-324`, `-1.5e-10`, `9007199254740993`, `0.30000000000000004`, `2.5e+3`, `1E2`, `-9223372036854775808`,
		`-9223372036854775809`, `18446744073709551615`, `18446744073709551616`, `123456789.123456789`, `1e-5`, `1e-6`, `12e-7`, `999999999999999.9`,
		`9999999999999999`, `0.1e1`, `100e-2`, `"str"`, `" padded "`, `""`, `true`, `null`, `[]`, `{"orbit":1}`} {
		add(fmt.Sprintf("orbit_%02d", i), replace(`{"orbit": "0190d0c4-7e9a-7b3c-9f12-1a2b3c4d5e6f"}`, `{"orbit": `+orbit+`}`))
	}
	for i, at := range []string{`"2019-11-05T16:33:54Z"`, `"2019-11-05T16:33:5éZ"`, `"2019-11-05T16:33:5é9Z"`, `null`, `5`, `"2019-11-05"`, `"2019-11-05T16:33:54.9070259+0100"`} {
		add(fmt.Sprintf("bounced_at_%02d", i), replace(`"BouncedAt": "2019-11-05T16:33:54.9070259Z"`, `"BouncedAt": `+at))
	}
	for i, m := range g.mutations(postmarkBounce, 50) {
		add(fmt.Sprintf("mutated.%02d", i), m)
	}
}

func (g *corpus) sesEvents() {
	const topic = "arn:aws:sns:us-east-1:123456789012:orbit-events"
	fields := func(message, ts string) [][2]string {
		return [][2]string{{"Message", message}, {"MessageId", "m-1"}, {"Timestamp", ts}, {"TopicArn", topic}, {"Type", "Notification"}}
	}
	const bounce = `{"notificationType":"Bounce","bounce":{"feedbackId":"0100015e6ac11a54-d4f7f2b3-3a1e-4f7c-a5d4-2e7c1e8e7a5c-000000","bounceType":"Permanent","bounceSubType":"General","bouncedRecipients":[{"emailAddress":"recipient@example.com","action":"failed","status":"5.1.1","diagnosticCode":"smtp; 550 5.1.1 user unknown"}],"timestamp":"2026-10-27T08:52:00.000Z","remoteMtaIp":"127.0.2.0","reportingMTA":"dsn; a8-70.smtp-out.amazonses.com"},"mail":{"timestamp":"2026-10-27T08:51:58.000Z","source":"john@example.com","sendingAccountId":"123456789012","messageId":"00000138111222aa-33322211-cccc-cccc-cccc-ddddaaaa0680-000000","destination":["recipient@example.com"],"commonHeaders":{"messageId":"<0190d0c4.abc@one.test>"}}}`
	const ts = "2026-10-27T08:52:01.000Z"
	valid := g.snsBody(fields(bounce, ts), "Notification", "2", "sns")
	verify := func(name, body, top, cert string, now int64) {
		g.add(goldenCase{Name: "events.verify_sns_events." + name, Op: "events.verify_sns_events", Body: b64([]byte(body)), Topic: top, Cert: cert, Now: now})
	}
	certURL := func(name, body, top string) {
		g.add(goldenCase{Name: "events.sns_cert_url." + name, Op: "events.sns_cert_url", Body: b64([]byte(body)), Topic: top})
	}
	viaEvents := func(name, body, top string) {
		g.event(name, "ses", nil, body, "sns", func(c *goldenCase) { c.Topic, c.Cert = top, "sns.pem" })
	}
	verify("valid", valid, topic, "sns.pem", evNow)
	certURL("valid", valid, topic)
	viaEvents("valid", valid, topic)
	g.event("hmac_secret", "ses", nil, valid, "hmac", func(c *goldenCase) { c.Secret = topic })
	verify("old", g.snsBody(fields(bounce, "2026-10-27T05:00:00.000Z"), "Notification", "2", "sns"), topic, "sns.pem", evNow)
	verify("changed", strings.Replace(valid, "recipient@example.com", "recipiunt@example.com", 1), topic, "sns.pem", evNow)
	verify("other_topic", valid, "arn:aws:sns:us-east-1:999999999999:attacker", "sns.pem", evNow)
	verify("empty_topic", valid, "  ", "sns.pem", evNow)
	verify("topic_spaces", valid, " "+topic+"\n", "sns.pem", evNow)
	verify("topic_prefix", valid, topic[:len(topic)-1], "sns.pem", evNow)
	certURL("other_topic", valid, "arn:aws:sns:us-east-1:999999999999:attacker")
	certURL("empty_topic", valid, "")
	certURL("topic_spaces", valid, "\t"+topic+" ")
	elsewhere := strings.Replace(valid, snsCertURL, "https://evil.example/cert.pem", 1)
	certURL("elsewhere", elsewhere, topic)
	verify("elsewhere", elsewhere, topic, "sns.pem", evNow)
	certURL("not_json", "x", topic)
	certURL("bad_signature", strings.Replace(valid, `"Signature":"`, `"Signature":"!`, 1), topic)
	certURL("other_type", g.snsBody([][2]string{{"Message", "m"}, {"MessageId", "m"}, {"Timestamp", ts}, {"TopicArn", topic}, {"Type", "Other"}}, "Other", "2", "sns"), topic)
	confirmation := func(url string) string {
		return g.snsBody([][2]string{{"Message", "You have chosen to subscribe"}, {"MessageId", "m-2"}, {"SubscribeURL", url},
			{"Timestamp", ts}, {"Token", "t"}, {"TopicArn", topic}, {"Type", "SubscriptionConfirmation"}}, "SubscriptionConfirmation", "2", "sns")
	}
	verify("confirmation", confirmation("https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription&Token=t"), topic, "sns.pem", evNow)
	verify("confirmation_bad_url", confirmation("https://evil.example/?Action=ConfirmSubscription"), topic, "sns.pem", evNow)
	verify("confirmation_empty_url", confirmation(""), topic, "sns.pem", evNow)
	viaEvents("confirmation", confirmation("https://sns.us-east-1.amazonaws.com/?Action=ConfirmSubscription&Token=t"), topic)
	verify("wrong_cert", valid, topic, "sns4096.pem", evNow)
	verify("timestamp_unicode_19", g.snsBody(fields(bounce, "2026-10-27T08:52:0éZ"), "Notification", "2", "sns"), topic, "sns.pem", evNow)
	verify("message_not_json", g.snsBody(fields("{", ts), "Notification", "2", "sns"), topic, "sns.pem", evNow)
	verify("message_lone_surrogate", g.snsBody(fields(`{"notificationType":"Bounce","x":"\ud800"}`, ts), "Notification", "2", "sns"), topic, "sns.pem", evNow)
	verify("version1", g.snsBody(fields(bounce, ts), "Notification", "1", "sns"), topic, "sns.pem", evNow)
	for i, message := range []string{
		`{"eventType":"Complaint","complaint":{"complainedRecipients":[{"emailAddress":"recipient@example.com"}],"timestamp":"2026-10-27T08:52:00.000Z","complaintFeedbackType":"abuse"},"mail":{"messageId":"00000138111222aa-33322211-cccc-cccc-cccc-ddddaaaa0680-000000"}}`,
		`{"notificationType":"Delivery","delivery":{"timestamp":"2026-10-27T08:52:00.5Z","recipients":["a@b","Name <c@d>","no-at",5,null],"smtpResponse":"250 ok"},"mail":{"messageId":"<id>","commonHeaders":{"messageId":"m@x"}}}`,
		`{"eventType":"DeliveryDelay","deliveryDelay":{"timestamp":"2026-10-27T08:52:00Z","delayedRecipients":[{"emailAddress":"a@b","status":"4.4.7","diagnosticCode":"smtp; 421 4.4.7 try later"},{"emailAddress":"c@d","status":"4.4.1"},{"emailAddress":"e@f","diagnosticCode":"timeout"},{"status":"4.4.1"}]},"mail":{"messageId":"m"}}`,
		`{"notificationType":"Bounce","bounce":{"bounceType":"Transient","bouncedRecipients":[{"emailAddress":"a@b","status":"5.1.1","diagnosticCode":"550 5.1.1 x"},{"emailAddress":"c@d","status":"5.1.1","diagnosticCode":"550 x"},{"emailAddress":"e@f"}],"timestamp":"2026-10-27T08:52:00+02:00"},"mail":{}}`,
		`{"notificationType":"Bounce","bounce":{"bounceType":"Undetermined","bouncedRecipients":"a@b"}}`,
		`{"notificationType":"Bounce","bounce":null}`,
		`{"notificationType":"Bounce"}`,
		`{"notificationType":"Received","receipt":{}}`,
		`{"notificationType":5,"eventType":"Complaint","complaint":{"complainedRecipients":[{"emailAddress":"a@b"}]}}`,
		`{"notificationType":"Complaint","eventType":"Bounce","complaint":{"complainedRecipients":[{"emailAddress":"a@b"}]},"bounce":{"bouncedRecipients":[{"emailAddress":"x@y"}]}}`,
		`{"eventType":"Send","mail":{"messageId":"m"}}`,
		`[]`, `null`, `"Bounce"`,
		`{"notificationType":"Complaint","complaint":{"complainedRecipients":[{"emailAddress":"a@b"},{"emailAddress":"a@b"}]},"mail":{"messageId":"  <x>  ","commonHeaders":{"messageId":"<>"}}}`,
		`{"notificationType":"Delivery","delivery":{"recipients":[]}}`,
		`{"notificationType":"Bounce","bounce":{"bounceType":"Permanent","bouncedRecipients":[{"emailAddress":"a@b","status":"","diagnosticCode":"smtp; x"}]}}`,
		`{"notificationType":"Bounce","bounce":{"bounceType":"Permanent","bouncedRecipients":[{"emailAddress":"a@b","status":5,"diagnosticCode":5}]}}`,
	} {
		verify(fmt.Sprintf("message_%02d", i), g.snsBody(fields(message, ts), "Notification", "2", "sns"), topic, "sns.pem", evNow)
	}
}

func (g *corpus) cloudflareEvents() {
	const secret = "cloudflare-event-secret"
	headers := func(body string, ts int64, sec string) [][2]string {
		return headersOf("x-orbit-timestamp", strconv.FormatInt(ts, 10), "x-orbit-signature", hmacHex([]byte(sec), strconv.FormatInt(ts, 10)+"."+body))
	}
	sec := func(c *goldenCase) { c.Secret = secret }
	add := func(name, body string) { g.event(name, "cloudflare", headers(body, evNow, secret), body, "hmac", sec) }
	const batch = `[{"type":"cf.email.sending.message.bounced","source":{"type":"email.sending","zoneId":"023e105f4ecef8ad9ca31a8372d0c353","domain":"send.example.com"},"payload":{"eventId":"0190d0c4-7ea1-7af2-8b88-c1d2e3f4a5b6","messageId":"0101018f7d0c4d9a-msg-bounced","sender":"receipts@send.example.com","recipient":"user@example.net","subject":"Your receipt","terminal":true,"delivery":{"status":"bounced","provider":"external_smtp","smtpStatusCode":"550","smtpEnhancedStatusCode":"5.1.1","smtpResponse":"550 5.1.1 User unknown"},"bounce":{"type":"hard","classification":"permanent_failure","reason":"550 5.1.1 User unknown"}},"metadata":{"accountId":"f9f79265f388666de8122cfb508d7776","eventSchemaVersion":1,"eventTimestamp":"2026-10-27T08:52:00.132Z"}},{"type":"cf.email.sending.message.complained","payload":{"messageId":"0101018f7d0c4d9a-msg-complained","recipient":"user2@example.net","complaint":{"type":"abuse"}},"metadata":{"eventTimestamp":"2026-10-27T08:52:00.132Z"}}]`
	add("valid", batch)
	g.event("wrong_secret", "cloudflare", headers(batch, evNow, "another-secret"), batch, "hmac", sec)
	g.event("rotated_secret", "cloudflare", headers(batch, evNow, secret), batch, "hmac", func(c *goldenCase) { c.Secret = "rotated-secret" })
	g.event("no_headers", "cloudflare", nil, batch, "hmac", sec)
	g.event("old", "cloudflare", headers(batch, evNow-360, secret), batch, "hmac", sec)
	g.event("only_timestamp", "cloudflare", headers(batch, evNow, secret)[:1], batch, "hmac", sec)
	g.event("ts_spaces", "cloudflare", headersOf("x-orbit-timestamp", " "+strconv.Itoa(evNow)+" ", "x-orbit-signature", hmacHex([]byte(secret), strconv.Itoa(evNow)+"."+batch)), batch, "hmac", sec)
	g.event("ts_spaces_signed_raw", "cloudflare", headersOf("x-orbit-timestamp", " "+strconv.Itoa(evNow), "x-orbit-signature", hmacHex([]byte(secret), " "+strconv.Itoa(evNow)+"."+batch)), batch, "hmac", sec)
	g.event("secret_spaces", "cloudflare", headers(batch, evNow, secret), batch, "hmac", func(c *goldenCase) { c.Secret = secret + " " })
	g.event("header_upper", "cloudflare", headersOf("X-Orbit-Timestamp", strconv.Itoa(evNow), "X-ORBIT-SIGNATURE", " "+hmacHex([]byte(secret), strconv.Itoa(evNow)+"."+batch)+" "), batch, "hmac", sec)
	item := func(kind, payload, metadata string) string {
		return `{"type":"` + kind + `","payload":` + payload + `,"metadata":` + metadata + `}`
	}
	meta := `{"eventTimestamp":"2026-10-27T08:52:00.132Z"}`
	for i, it := range []string{
		item("cf.email.sending.message.delivered", `{"messageId":"<m1>","recipient":"a@b"}`, meta),
		item("cf.email.sending.message.deferred", `{"recipient":"a@b","delivery":{"smtpResponse":"smtp; 451 4.7.1 greylisted"}}`, meta),
		item("cf.email.sending.message.deferred", `{"recipient":"a@b","delivery":{"smtpResponse":" "},"bounce":{"reason":"from bounce"}}`, meta),
		item("cf.email.sending.message.bounced", `{"recipient":"a@b","bounce":{"type":"soft","reason":"mailbox full"}}`, meta),
		item("cf.email.sending.message.bounced", `{"recipient":"a@b","bounce":{"type":"SOFT"}}`, meta),
		item("cf.email.sending.message.bounced", `{"recipient":"a@b"}`, meta),
		item("cf.email.sending.message.failed", `{"recipient":"a@b","failure":{"reason":"quota"},"delivery":{"smtpResponse":"ignored"}}`, meta),
		item("cf.email.sending.message.rejected", `{"recipient":"a@b","rejection":{"reason":"suppressed","detail":"on the list"}}`, meta),
		item("cf.email.sending.message.rejected", `{"recipient":"a@b","rejection":{"reason":"suppressed"}}`, meta),
		item("cf.email.sending.message.rejected", `{"recipient":"a@b","rejection":{"reason":"policy","detail":"550 5.7.1 nope"}}`, meta),
		item("cf.email.sending.message.rejected", `{"recipient":"a@b","rejection":{"reason":"spam"}}`, meta),
		item("cf.email.sending.message.rejected", `{"recipient":"a@b"}`, meta),
		item("cf.email.sending.message.complained", `{"recipient":"a@b"}`, `{}`),
		item("cf.email.sending.message.opened", `{"recipient":"a@b"}`, meta),
		item("cf.email.routing.message.delivered", `{"recipient":"a@b"}`, meta),
		item("cf.email.sending.", `{"recipient":"a@b"}`, meta),
		item("cf.email.sending.message.delivered", `{"recipient":"no-at"}`, meta),
		item("cf.email.sending.message.delivered", `null`, meta),
		item("cf.email.sending.message.delivered", `{"recipient":"a@b"}`, `{"eventTimestamp":"2026-10-27 08:52:00+01:00"}`),
		item("cf.email.sending.message.delivered", `{"recipient":"a@b"}`, `{"eventTimestamp":1793091200}`),
		item("cf.email.sending.message.delivered", `{"recipient":"a@b"}`, `"x"`),
		`{"payload":{"recipient":"a@b"}}`, `5`, `[{"type":"cf.email.sending.message.delivered","payload":{"recipient":"a@b"}}]`,
	} {
		add(fmt.Sprintf("item_%02d", i), "["+it+"]")
	}
	add("object_form", item("cf.email.sending.message.delivered", `{"recipient":"a@b"}`, meta))
	add("string_body", `"x"`)
	add("bool_body", `true`)
	add("not_json", `[`)
	for i, m := range g.mutations(batch, 40) {
		add(fmt.Sprintf("mutated.%02d", i), m)
	}
}

func (g *corpus) misc() {
	g.add(goldenCase{Name: "worker_script", Op: "worker_script"})
	for i, k := range []string{"postshiba", "mailgun", "resend", "postmark", "ses", "cloudflare", "Postshiba", "SES", "", " ses", "ses ", "amazon", "sendgrid"} {
		g.add(goldenCase{Name: fmt.Sprintf("events.kind.%02d", i), Op: "events.kind", Text: k})
	}
}

func (g *corpus) jsonValues() {
	docs := []string{
		`0`, `-0`, `1.0`, `1e2`, `1E+2`, `1e-7`, `123456789012345678901234567890`, `-9223372036854775808`, `-9223372036854775809`,
		`18446744073709551615`, `18446744073709551616`, `0.1`, `1.7976931348623157e308`, `1.8e308`, `-1.8e308`, `4.9e-324`, `5e-324`, `2e-324`,
		`1e-400`, `-1e-400`, `2.2250738585072014e-308`, `0.30000000000000004`, `1e15`, `1e16`, `123456789.123456789`, `1e-5`, `1e-6`,
		`0.000123`, `9007199254740993`, `-1.5e-10`, `1.0e+0`, `01`, `1.`, `.1`, `-`, `+1`, `1e`, `1e+`, `Infinity`, `NaN`, `-Infinity`,
		`1e2147483647`, `1e2147483648`, `0e2147483648`, `1e-2147483648`, `1e-2147483649`, `0.0e99999999999`, `123e-2147483648`,
		`1000000000000000000000000000000000000000e-30`, `0.000000000000000000000000000000000000001e30`, `1.00000000000000011102230246251565404236316680908203125`,
		`7.3177701707893310e+15`, `2.4703282292062327e-324`, `2.4703282292062328e-324`, `8.98846567431158e307`, `1.5e300`, `-0.0`, `-0e5`,
		`12345678901234567890123`, `0.1234567890123456789012345`, `1e21`, `1e22`, `1e23`, `9.999999999999999e22`, `100000000000000000000000.0`,
		`"\ud800"`, `"\udc00"`, `"😀"`, `"é"`, "\"\xff\"", "\"\xc0\x80\"", "\"\xed\xa0\x80\"", "\"a\x01\"", `"\x"`, `"\u12"`,
		`"😀"`, `"\ud83dA"`, `"\ud83d"`, `"\ud83d\\"`, `"\/\b\f\n\r\t\"\\"`, "\"  \"", "\"\x7f\"",
		`{"a":1,"a":2}`, `{"a":{"b":1},"a":[2]}`, ` { "a" : [ 1 , 2 ] } `, "\t\n\r[]", `[1,]`, `{"a":1,}`, `{"a" 1}`, `[1 2]`, `"a" "b"`,
		``, ` `, `nul`, `nulll`, `tru`, `[`, `]`, `{`, `{"a"}`, `{1:2}`, `[,1]`, `[[]]`, `{"":""}`, `{"\u0000":"\u0000"}`, "\xef\xbb\xbf{}",
		strings.Repeat("[", 127) + strings.Repeat("]", 127), strings.Repeat("[", 128) + strings.Repeat("]", 128),
		strings.Repeat(`{"a":`, 127) + `1` + strings.Repeat("}", 127), strings.Repeat(`{"a":`, 128) + `1` + strings.Repeat("}", 128),
		`[1e400]`, `{"a":1e400}`, `[true,false,null]`, `"\u0000"`, `"` + strings.Repeat("x", 1000) + `"`, "[1]\x00", `[1] `, " [1]",
	}
	for i, d := range docs {
		g.add(goldenCase{Name: fmt.Sprintf("json.value.%03d", i), Op: "json.value", Body: b64([]byte(d))})
	}
	base := `{"a":[1,-2,3.5e-3,"xé😀",{"b":null,"c":true}],"d":{"e":"f","e":18446744073709551616}}`
	for i, m := range g.mutations(base, 120) {
		g.add(goldenCase{Name: fmt.Sprintf("json.value.mutated.%03d", i), Op: "json.value", Body: b64([]byte(m))})
	}
}
