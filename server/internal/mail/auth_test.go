package mail

// Tests of the auth, dkim and sign code. Cases that need a signed fixture with
// a fixed key also run, with many more, in auth_golden_test.go.

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	allowedIP = netip.MustParseAddr("192.0.2.10")
	otherIP   = netip.MustParseAddr("198.51.100.7")
)

const (
	testSpf         = "v=spf1 ip4:192.0.2.10 -all"
	testDmarcReject = "v=DMARC1; p=reject"
)

func testMessage(body string) []byte {
	return []byte("From: Ann <ann@example.com>\r\nTo: support@orbit.test\r\nSubject: Hello\r\n" +
		"Date: Thu, 22 Oct 2026 10:00:00 +0000\r\nMessage-ID: <1@example.com>\r\n\r\n" + body + "\r\n")
}

func strptr(s string) *string { return &s }

func staticCheck(t *testing.T, dns *StaticDns, raw []byte, ip netip.Addr, mailFrom string) AuthOutcome {
	t.Helper()
	authenticator, err := AuthenticatorWithStaticDns(dns)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	outcome := authenticator.Check(ctx, raw, ip, "mail.example.com", mailFrom)
	if time.Since(start) > 5*time.Second {
		t.Fatal("the check must not wait on the network")
	}
	return outcome
}

func TestAuthSpfAndDmarc(t *testing.T) {
	tests := []struct {
		name     string
		dns      *StaticDns
		ip       netip.Addr
		mailFrom string
		spf      Verdict
		dmarc    DmarcVerdict
		temp     bool
	}{
		{"spf passes for an allowed ip", NewStaticDns().Txt("example.com", testSpf), allowedIP, "ann@example.com",
			VerdictPass, DmarcVerdictNone, false},
		{"spf fails for another ip", NewStaticDns().Txt("example.com", testSpf), otherIP, "ann@example.com",
			VerdictFail, DmarcVerdictNone, false},
		{"null sender checks the helo name", NewStaticDns().Txt("mail.example.com", testSpf), allowedIP, "",
			VerdictPass, DmarcVerdictNone, false},
		{"no spf record is none", NewStaticDns(), allowedIP, "ann@example.com", VerdictNone, DmarcVerdictNone, false},
		{"dmarc reject fails without aligned pass",
			NewStaticDns().Txt("example.com", testSpf).Txt("_dmarc.example.com", testDmarcReject), otherIP,
			"ann@example.com", VerdictFail, DmarcVerdictFail(DmarcPolicyReject), false},
		{"dmarc spf pass from another domain is not aligned",
			NewStaticDns().Txt("bounce.example.net", testSpf).Txt("_dmarc.example.com", "v=DMARC1; p=quarantine"),
			allowedIP, "b@bounce.example.net", VerdictPass, DmarcVerdictFail(DmarcPolicyQuarantine), false},
		{"dmarc passes on aligned spf",
			NewStaticDns().Txt("example.com", testSpf).Txt("_dmarc.example.com", testDmarcReject), allowedIP,
			"ann@example.com", VerdictPass, DmarcVerdictPass, false},
		{"dns timeout is a temporary error",
			NewStaticDns().TempError("example.com").Txt("_dmarc.example.com", testDmarcReject), allowedIP,
			"ann@example.com", VerdictTempError, DmarcVerdictTempError, true},
		{"dmarc lookup timeout is a temporary error",
			NewStaticDns().Txt("example.com", testSpf).TempError("_dmarc.example.com"), otherIP, "ann@example.com",
			VerdictFail, DmarcVerdictTempError, true},
		{"unlisted names fail fast without the network",
			NewStaticDns().Txt("example.com", "v=spf1 a:mx.unlisted.example -all"), allowedIP, "ann@example.com",
			VerdictTempError, DmarcVerdictNone, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outcome := staticCheck(t, test.dns, testMessage("hi"), test.ip, test.mailFrom)
			if outcome.Spf != test.spf || outcome.Dmarc != test.dmarc || outcome.TempError != test.temp {
				t.Fatalf("got spf=%s dmarc=%+v temp=%v", outcome.Spf, outcome.Dmarc, outcome.TempError)
			}
		})
	}
}

func TestAuthSpfFollowsPreloadedAAndMXRecords(t *testing.T) {
	dns := func() *StaticDns {
		return NewStaticDns().Txt("example.com", "v=spf1 mx a:out.example.com -all").
			MX("example.com", 10, "mx.example.com").A("mx.example.com", allowedIP).
			AAAA("out.example.com", netip.MustParseAddr("2001:db8::25")).
			A("out.example.com", netip.MustParseAddr("192.0.2.25"))
	}
	for _, ip := range []string{"192.0.2.10", "192.0.2.25", "2001:db8::25"} {
		if outcome := staticCheck(t, dns(), testMessage("hi"), netip.MustParseAddr(ip), "ann@example.com"); outcome.Spf != VerdictPass {
			t.Errorf("%s: spf=%s", ip, outcome.Spf)
		}
	}
}

func TestAuthNullSenderSpfDomain(t *testing.T) {
	outcome := staticCheck(t, NewStaticDns().Txt("mail.example.com", testSpf), testMessage("hi"), allowedIP, "")
	if outcome.SpfDomain == nil || *outcome.SpfDomain != "mail.example.com" {
		t.Fatalf("spf domain %v", outcome.SpfDomain)
	}
}

// testKey is one RSA key for the signing tests (generation is slow).
var testKey = sync.OnceValue(func() DkimKey { return GenerateDkimKey() })

func signedForTest(t *testing.T, raw []byte) []byte {
	t.Helper()
	signed, err := SignMessage(raw, SigningKey{Domain: "example.com", Selector: "s", Pkcs8Der: testKey().PrivatePkcs8Der})
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func verifyForTest(t *testing.T, raw []byte) Verdict {
	t.Helper()
	dns := NewStaticDns().Txt("s._domainkey.example.com", DkimTxt(testKey().PublicDer))
	return staticCheck(t, dns, raw, allowedIP, "ann@example.com").Dkim
}

func TestAuthDkimAndDmarc(t *testing.T) {
	raw := signedForTest(t, testMessage("hi"))
	record := DkimTxt(testKey().PublicDer)
	dns := func() *StaticDns {
		return NewStaticDns().Txt("example.com", testSpf).Txt("s._domainkey.example.com", record).
			Txt("_dmarc.example.com", testDmarcReject)
	}

	outcome := staticCheck(t, dns(), raw, otherIP, "ann@example.com")
	if outcome.Spf != VerdictFail || outcome.Dkim != VerdictPass || outcome.Dmarc != DmarcVerdictPass ||
		outcome.AlignedDomain == nil || *outcome.AlignedDomain != "example.com" {
		t.Fatalf("dkim passes and aligns dmarc: %+v", outcome)
	}

	changed := bytes.Replace(raw, []byte("\r\n\r\nhi"), []byte("\r\n\r\nho"), 1)
	outcome = staticCheck(t, dns(), changed, otherIP, "ann@example.com")
	if outcome.Dkim != VerdictFail || outcome.Dmarc != DmarcVerdictFail(DmarcPolicyReject) {
		t.Fatalf("dkim fails after a body change: %+v", outcome)
	}

	changed = bytes.Replace(raw, []byte("Subject: Hello"), []byte("Subject: Changed"), 1)
	if outcome = staticCheck(t, dns(), changed, otherIP, "ann@example.com"); outcome.Dkim != VerdictFail {
		t.Fatalf("dkim fails after a signed header change: %+v", outcome)
	}

	// A DNS timeout on SPF does not defer a message DMARC already passed through DKIM.
	tempDNS := NewStaticDns().TempError("example.com").Txt("s._domainkey.example.com", record).
		Txt("_dmarc.example.com", testDmarcReject)
	outcome = staticCheck(t, tempDNS, raw, allowedIP, "ann@example.com")
	if outcome.Spf != VerdictTempError || outcome.Dmarc != DmarcVerdictPass || outcome.TempError {
		t.Fatalf("spf temp error does not defer a dmarc pass: %+v", outcome)
	}
}

func TestAuthCheckRelayed(t *testing.T) {
	run := func(dns *StaticDns, raw []byte, spf *ProviderSpf) AuthOutcome {
		authenticator, err := AuthenticatorWithStaticDns(dns)
		if err != nil {
			t.Fatal(err)
		}
		return authenticator.CheckRelayed(context.Background(), raw, "ann@example.com", "mail.example.com", spf)
	}
	dmarc := func() *StaticDns { return NewStaticDns().Txt("_dmarc.example.com", testDmarcReject) }

	outcome := run(dmarc(), testMessage("hi"), &ProviderSpf{Verdict: VerdictPass, Domain: "example.com"})
	if outcome.Spf != VerdictPass || outcome.Dmarc != DmarcVerdictPass {
		t.Fatalf("provider spf pass aligns dmarc without dkim: %+v", outcome)
	}
	outcome = run(dmarc(), testMessage("hi"), nil)
	if outcome.Spf != VerdictNone || outcome.Dmarc != DmarcVerdictFail(DmarcPolicyReject) {
		t.Fatalf("provider spf none and no dkim fails dmarc: %+v", outcome)
	}
	raw := signedForTest(t, testMessage("hi"))
	changed := bytes.Replace(raw, []byte("\r\n\r\nhi"), []byte("\r\n\r\nho"), 1)
	outcome = run(dmarc().Txt("s._domainkey.example.com", DkimTxt(testKey().PublicDer)), changed, nil)
	if outcome.Dkim != VerdictFail {
		t.Fatalf("dkim still checked by orbit: %+v", outcome)
	}
}

func testOutcome() AuthOutcome {
	return NewAuthOutcome(VerdictPass, VerdictFail, DmarcVerdictFail(DmarcPolicyReject),
		strptr("example.com"), strptr("example.com"), strptr("example.com"))
}

func TestAuthenticationResultsValue(t *testing.T) {
	tests := []struct {
		name    string
		outcome AuthOutcome
		want    string
	}{
		{"rfc8601 value", testOutcome(), "orbit.example; spf=pass smtp.mailfrom=example.com; dkim=fail " +
			"header.d=example.com; dmarc=fail policy.dmarc=reject header.from=example.com"},
		{"without domains", NewAuthOutcome(VerdictNone, VerdictNone, DmarcVerdictNone, nil, nil, nil),
			"orbit.example; spf=none; dkim=none; dmarc=none"},
		{"drops unsafe domains", NewAuthOutcome(VerdictPass, VerdictSoftFail, DmarcVerdictTempError,
			strptr("bad domain"), strptr("x;y"), strptr("ok.example")),
			"orbit.example; spf=pass; dkim=fail; dmarc=temperror header.from=ok.example"},
	}
	for _, test := range tests {
		if got := AuthenticationResults("orbit.example", test.outcome); got != test.want {
			t.Errorf("%s:\n got  %s\n want %s", test.name, got, test.want)
		}
	}
}

func TestAuthOwnResultsReadBack(t *testing.T) {
	raw := "Authentication-Results: " + AuthenticationResults("relay.example", testOutcome()) + "\r\nSubject: hi\r\n\r\nbody\r\n"
	got := TrustedRelayResults([]byte(raw), "relay.example")
	if got == nil {
		t.Fatal("no outcome")
	}
	gotJSON, _ := json.Marshal(*got)
	wantJSON, _ := json.Marshal(testOutcome())
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestAuthStripAuthResults(t *testing.T) {
	raw := "Authentication-Results: orbit.example; spf=pass smtp.mailfrom=evil.example\r\n" +
		"Authentication-Results: mx.other.example; spf=fail\r\n" +
		"Authentication-Results: (comment) \"ORBIT.example\"; dkim=pass\r\n" +
		"From: Ann <ann@example.com>\r\n" +
		"Authentication-Results: orbit.example.evil; dmarc=pass\r\n" +
		"\r\nAuthentication-Results: orbit.example; body text\r\n"
	want := "Authentication-Results: mx.other.example; spf=fail\r\n" +
		"From: Ann <ann@example.com>\r\n" +
		"Authentication-Results: orbit.example.evil; dmarc=pass\r\n" +
		"\r\nAuthentication-Results: orbit.example; body text\r\n"
	if got := string(StripAuthResults([]byte(raw), "orbit.example")); got != want {
		t.Errorf("strip:\n%q\nwant\n%q", got, want)
	}
	bare := "Authentication-Results: orbit.example; spf=pass\nSubject: hi\n\nbody\n"
	if got := string(StripAuthResults([]byte(bare), "orbit.example")); got != "Subject: hi\n\nbody\n" {
		t.Errorf("bare LF: %q", got)
	}
}

func TestAuthTrustedRelayResults(t *testing.T) {
	gmail := "Authentication-Results: mx.google.com;\r\n       dkim=pass header.i=@example.com header.s=s1 header.b=abc;\r\n" +
		"       spf=pass (google.com: domain of ann@example.com designates 192.0.2.10 as permitted sender) " +
		"smtp.mailfrom=ann@example.com;\r\n       dmarc=pass (p=REJECT sp=REJECT dis=NONE) header.from=example.com\r\n" +
		"Authentication-Results: mx.google.com; spf=fail smtp.mailfrom=evil.example\r\n\r\nbody\r\n"
	outcome := TrustedRelayResults([]byte(gmail), "mx.google.com")
	if outcome == nil || outcome.Spf != VerdictPass || outcome.Dkim != VerdictPass || outcome.Dmarc != DmarcVerdictPass ||
		*outcome.SpfDomain != "example.com" || *outcome.DkimDomain != "example.com" || *outcome.FromDomain != "example.com" {
		t.Fatalf("topmost relay header: %+v", outcome)
	}

	temp := TrustedRelayResults([]byte("Authentication-Results: relay.example; spf=temperror; dkim=none; dmarc=temperror\r\n\r\nb\r\n"), "relay.example")
	if temp == nil || temp.Spf != VerdictTempError || temp.Dmarc != DmarcVerdictTempError || !temp.TempError {
		t.Fatalf("temporary error: %+v", temp)
	}

	none := TrustedRelayResults([]byte("Authentication-Results: relay.example; none\r\n\r\nb\r\n"), "relay.example")
	if none == nil || none.Spf != VerdictNone || none.Dkim != VerdictNone || none.Dmarc != DmarcVerdictNone {
		t.Fatalf("none: %+v", none)
	}
	if missing := TrustedRelayResults([]byte("Authentication-Results: other.example; spf=pass\r\n\r\nb\r\n"), "relay.example"); missing != nil {
		t.Fatalf("missing: %+v", missing)
	}

	comment := TrustedRelayResults([]byte("Authentication-Results: mx.google.com; dmarc=fail (p=QUARANTINE sp=NONE) header.from=example.com\r\n\r\nb\r\n"), "mx.google.com")
	if comment == nil || comment.Dmarc != DmarcVerdictFail(DmarcPolicyQuarantine) {
		t.Fatalf("gmail comment policy: %+v", comment)
	}
}

const providerReceived = "Received: from mx.provider.example by relay.provider.example; Thu, 22 Oct 2026 10:00:00 +0000\r\n"

func TestAuthProviderSpf(t *testing.T) {
	topmost := "Received-SPF: pass (provider: domain designates sender) client-ip=192.0.2.10; " +
		"envelope-from=\"ann@example.com\"; helo=mail.example.com;\r\nReceived-SPF: fail (forged)\r\n" +
		providerReceived + "Subject: x\r\n\r\nb\r\n"
	if spf := ProviderSpfOf([]byte(topmost), SpfHeaderReceivedSpf); spf == nil || *spf != (ProviderSpf{Verdict: VerdictPass, Domain: "example.com"}) {
		t.Fatalf("only the topmost Received-SPF counts: %+v", spf)
	}

	forged := providerReceived + "Received-SPF: pass envelope-from=ann@example.com\r\n\r\nb\r\n"
	if spf := ProviderSpfOf([]byte(forged), SpfHeaderReceivedSpf); spf != nil {
		t.Fatalf("a header below the provider's Received is the sender's: %+v", spf)
	}
	forgedAR := providerReceived + "Authentication-Results: mx.provider.example; spf=pass\r\n\r\nb\r\n"
	if spf := ProviderSpfOf([]byte(forgedAR), SpfHeaderAuthResults("mx.provider.example")); spf != nil {
		t.Fatalf("forged Authentication-Results: %+v", spf)
	}
	if spf := ProviderSpfOf([]byte("Received-SPF: pass envelope-from=ann@example.com\r\n\r\nb\r\n"), SpfHeaderReceivedSpf); spf != nil {
		t.Fatalf("no Received field: %+v", spf)
	}

	ar := "Authentication-Results: mx.provider.example; spf=pass smtp.mailfrom=ann@example.com\r\n" +
		"Authentication-Results: mx.provider.example; spf=fail\r\n" + providerReceived + "\r\nb\r\n"
	if spf := ProviderSpfOf([]byte(ar), SpfHeaderAuthResults("mx.provider.example")); spf == nil || *spf != (ProviderSpf{Verdict: VerdictPass, Domain: "example.com"}) {
		t.Fatalf("provider Authentication-Results: %+v", spf)
	}
	if spf := ProviderSpfOf(testMessage("hi"), SpfHeaderReceivedSpf); spf != nil {
		t.Fatalf("plain message: %+v", spf)
	}
}

// ---------------------------------------------------------------- dkim

func TestDkimSelectorsCountUpInLetters(t *testing.T) {
	tests := []struct {
		year int32
		n    uint32
		want string
	}{{2026, 0, "o2026a"}, {2026, 1, "o2026b"}, {2026, 25, "o2026z"}, {2026, 26, "o2026aa"}, {2027, 27, "o2027ab"},
		{2026, 701, "o2026zz"}, {2026, 702, "o2026aaa"}}
	for _, test := range tests {
		if got := NewSelector(test.year, test.n); got != test.want {
			t.Errorf("NewSelector(%d, %d) = %q, want %q", test.year, test.n, got, test.want)
		}
	}
}

func TestDkimTxtHasTheRecordShape(t *testing.T) {
	if got := DkimTxt([]byte{1, 2, 3}); got != "v=DKIM1; k=rsa; p=AQID" {
		t.Fatal(got)
	}
}

func TestDkimGeneratedKeySignsAndItsTxtRecordVerifies(t *testing.T) {
	key := testKey()
	if s := fmt.Sprintf("%v %+v %#v", key, key, key); !strings.Contains(s, "<redacted>") || strings.Contains(s, "PrivatePkcs8Der:") {
		t.Fatalf("not redacted: %s", s)
	}
	public, err := x509.ParsePKIXPublicKey(key.PublicDer)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.ParsePKCS8PrivateKey(key.PrivatePkcs8Der)
	if err != nil {
		t.Fatal(err)
	}
	if public.(*rsa.PublicKey).Size() != 256 || !private.(*rsa.PrivateKey).PublicKey.Equal(public) {
		t.Fatal("not a matching RSA-2048 pair")
	}
	if record := DkimTxt(key.PublicDer); !strings.HasPrefix(record, "v=DKIM1; k=rsa; p=MIIBIjAN") {
		t.Fatal(record)
	}
	raw := signedForTest(t, testMessage("hi"))
	dns := NewStaticDns().Txt("s._domainkey.example.com", DkimTxt(key.PublicDer))
	outcome := staticCheck(t, dns, raw, allowedIP, "ann@example.com")
	if outcome.Dkim != VerdictPass || outcome.DkimDomain == nil || *outcome.DkimDomain != "example.com" {
		t.Fatalf("%+v", outcome)
	}
}

// ---------------------------------------------------------------- sign

func composedForTest(subject, text string) *Composed {
	return &Composed{
		MessageID: "<m1@example.com>",
		Date:      1_794_000_000,
		From:      ComposedAddress{Name: "Ann", Address: "ann@example.com"},
		To:        []ComposedAddress{{Address: "bob@example.net"}},
		Subject:   subject,
		HTML:      "<p>" + text + "</p>",
		Text:      text,
	}
}

func signedComposed(t *testing.T, subject, text string) []byte {
	t.Helper()
	raw, err := BuildMessage(composedForTest(subject, text))
	if err != nil {
		t.Fatal(err)
	}
	return signedForTest(t, raw)
}

func replaceLine(raw []byte, prefix, replacement string) []byte {
	lines := strings.Split(string(raw), "\r\n")
	for i, line := range lines {
		if strings.HasPrefix(line, prefix) {
			lines[i] = replacement
		}
	}
	return []byte(strings.Join(lines, "\r\n"))
}

func TestSignMessage(t *testing.T) {
	raw := signedComposed(t, "Hello", "Hi there")
	if !bytes.HasPrefix(raw, []byte("DKIM-Signature: ")) {
		t.Fatalf("no signature: %q", raw[:40])
	}
	tests := []struct {
		name string
		raw  []byte
		want Verdict
	}{
		{"signature verifies", raw, VerdictPass},
		{"still verifies after Message-ID and Date change", replaceLine(replaceLine(raw, "Message-ID:",
			"Message-ID: <other@provider.test>"), "Date:", "Date: Fri, 23 Oct 2026 10:00:00 +0000"), VerdictPass},
		{"still verifies after a provider header is added", append([]byte("X-PM-KeepID: true\r\n"), raw...), VerdictPass},
		{"fails after a body change", []byte(strings.Replace(string(raw), "Hi there", "Hi thera", 1)), VerdictFail},
		{"non-ASCII message verifies", signedComposed(t, "Grüße aus Zürich ✓", "Héllo wörld, 你好 🙂"), VerdictPass},
	}
	for _, test := range tests {
		if got := verifyForTest(t, test.raw); got != test.want {
			t.Errorf("%s: %s, want %s", test.name, got, test.want)
		}
	}
}

func TestSignHTagListsFromTwiceAndNotMessageID(t *testing.T) {
	text := string(signedComposed(t, "Hello", "Hi there"))
	var header strings.Builder
	for i, line := range strings.Split(text, "\r\n") {
		if i > 0 && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			break
		}
		header.WriteString(strings.TrimSpace(line))
	}
	value := strings.ReplaceAll(strings.ToLower(header.String()), " ", "")
	var h []string
	for _, tag := range strings.Split(value, ";") {
		if names, ok := strings.CutPrefix(tag, "h="); ok {
			h = strings.Split(names, ":")
		}
	}
	from := 0
	for _, name := range h {
		if name == "from" {
			from++
		}
		if name == "message-id" || name == "date" {
			t.Errorf("signs %s: %v", name, h)
		}
	}
	if from != 2 || !strings.Contains(value, "c=relaxed/relaxed") || !strings.Contains(value, "a=rsa-sha256") {
		t.Errorf("header %s", value)
	}
}

func TestSignBadKeyIsAnErrorAndStringRedacts(t *testing.T) {
	bad := SigningKey{Domain: "example.com", Selector: "s", Pkcs8Der: []byte{1, 2, 3}}
	if _, err := SignMessage([]byte("From: a@b.c\r\n\r\nx\r\n"), bad); err != ErrSignKey || err.Error() != "the DKIM private key could not be loaded" {
		t.Fatalf("err = %v", err)
	}
	if s := fmt.Sprintf("%v %+v %#v", bad, bad, bad); !strings.Contains(s, "<redacted>") || strings.Contains(s, "[1 2 3]") {
		t.Fatalf("not redacted: %s", s)
	}
}
