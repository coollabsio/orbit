package maildns

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

func TestDnsZoneWalksUpToTheZone(t *testing.T) {
	ctx := context.Background()
	dns := NewFakeDns()
	dns.SetNs("example.com", "ns2.example.net.", "NS1.example.net")
	dns.SetNs("com", "a.gtld-servers.net")
	want := func(name string) *Zone {
		return &Zone{Name: name, Hosts: []string{"ns1.example.net", "ns2.example.net"}}
	}
	same := func(a, b *Zone) bool {
		return (a == nil) == (b == nil) && (a == nil || a.Name == b.Name && slices.Equal(a.Hosts, b.Hosts))
	}
	// the zone's own hosts, sorted and lower case
	if got := DnsZone(ctx, dns, "example.com"); !same(got, want("example.com")) {
		t.Fatalf("example.com: %+v", got)
	}
	// a subdomain without its own NS records is in its parent's zone
	if got := DnsZone(ctx, dns, "mail.example.com"); !same(got, want("example.com")) {
		t.Fatalf("mail.example.com: %+v", got)
	}
	// never the top-level domain
	if got := DnsZone(ctx, dns, "other.com"); got != nil {
		t.Fatalf("other.com: %+v", got)
	}
	// a failed lookup gives nothing, not a guess from a parent
	dns.Fail("eu.example.com", ErrTimeout)
	if got := DnsZone(ctx, dns, "eu.example.com"); got != nil {
		t.Fatalf("eu.example.com: %+v", got)
	}
}

func TestTxtStringsAreAtMost255Bytes(t *testing.T) {
	value := "v=DKIM1; k=rsa; p=" + strings.Repeat("A", 392)
	parts := TxtStrings(value)
	if len(parts) != 2 || strings.Join(parts, "") != value {
		t.Fatalf("%q", parts)
	}
	for _, part := range parts {
		if len(part) > TxtStringMax {
			t.Fatalf("%d bytes", len(part))
		}
	}
	// a character is never split
	parts = TxtStrings(strings.Repeat("a", 254) + "é")
	if len(parts) != 2 || parts[1] != "é" {
		t.Fatalf("%q", parts)
	}
	if got := TxtStrings("short"); !slices.Equal(got, []string{"short"}) {
		t.Fatal(got)
	}
	if got := TxtStrings(""); !slices.Equal(got, []string{""}) {
		t.Fatal(got)
	}
}

func TestVersionTagsAndValues(t *testing.T) {
	for _, c := range []struct {
		record, version string
		want            bool
	}{
		{"v=spf1 mx -all", "v=spf1", true},
		{"V=SPF1", "v=spf1", true},
		{"v=spf10 mx", "v=spf1", false},
		{"v=DMARC1;p=reject", "v=DMARC1", true},
		{"  v=spf1", "v=spf1", true},
	} {
		if got := hasVersion(c.record, c.version); got != c.want {
			t.Errorf("hasVersion(%q, %q) = %v", c.record, c.version, got)
		}
	}
	if got, ok := tagValue("v=DMARC1; p = Reject ; rua=mailto:x@y", "p"); !ok || got != "Reject" {
		t.Errorf("%q %v", got, ok)
	}
	if got, ok := tagValue("v=DKIM1; k=rsa; p=AB CD", "p"); !ok || got != "ABCD" {
		t.Errorf("%q %v", got, ok)
	}
}

func TestStatusesOfLookups(t *testing.T) {
	check := func(name string, got, want mailstore.RecordStatus) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	check("verify ok", verifyStatus("t", []string{"orbit-verify=t"}, nil), mailstore.RecordOk)
	check("verify missing", verifyStatus("t", nil, ErrNotFound), mailstore.RecordMissing)
	check("verify timeout", verifyStatus("t", nil, ErrTimeout), mailstore.RecordUnknown)
	check("verify wrong", verifyStatus("t", []string{"orbit-verify=other"}, nil),
		mailstore.RecordWrong("orbit-verify=other"))
	check("two spf", spfStatus([]string{"v=spf1 a -all", "v=spf1 mx -all"}, nil),
		mailstore.RecordWrong("v=spf1 a -all | v=spf1 mx -all"))
	check("direct mx ok", mxStatus("mx.orbit.test.", config.MailModeDirect, nil, false,
		[]Mx{{10, "mx.orbit.test"}}, nil), mailstore.RecordOk)
	check("direct mx wrong", mxStatus("mx.orbit.test", config.MailModeDirect, nil, false,
		[]Mx{{5, "aspmx.l.google.com"}}, nil), mailstore.RecordWrong("5 aspmx.l.google.com"))
	check("relay mx", mxStatus("mx.orbit.test", config.MailModeRelay, nil, false,
		[]Mx{{5, "relay.example"}}, nil), mailstore.RecordOk)
	check("provider mx", mxStatus("", config.MailModeDirect, []string{"Inbound.Postmarkapp.com."}, true,
		[]Mx{{10, "inbound.postmarkapp.com"}}, nil), mailstore.RecordOk)
	policy := func(records ...string) (mailstore.RecordStatus, string) {
		status, p := dmarcStatus(records, nil)
		if p == nil {
			return status, ""
		}
		return status, *p
	}
	if status, p := policy("v=DMARC1; p=Quarantine"); status != mailstore.RecordOk || p != "quarantine" {
		t.Errorf("dmarc: %+v %q", status, p)
	}
	if status, _ := policy("v=DMARC1; p=maybe"); status != mailstore.RecordWrong("v=DMARC1; p=maybe") {
		t.Errorf("dmarc wrong: %+v", status)
	}
}

func TestExpectedSpfAndRecords(t *testing.T) {
	direct := mailstore.SendRouteKindDirect
	relay := mailstore.SendRouteKindSmtp
	resend := mailstore.SendRouteKindResend
	include := " include:relay.example "
	whole := "v=spf1 ip4:192.0.2.1 -all"
	for _, c := range []struct {
		route    *mailstore.SendRouteKind
		hostname string
		spf      *string
		want     string
	}{
		{nil, "mx.orbit.test", nil, "v=spf1 mx ~all"},
		{&direct, "MX.Orbit.Test.", nil, "v=spf1 a:mx.orbit.test mx ~all"},
		{&resend, "", &include, "v=spf1 mx include:amazonses.com ~all"},
		{&relay, "", &include, "v=spf1 mx include:relay.example ~all"},
		{&relay, "", &whole, whole},
	} {
		if got := ExpectedSpf(c.route, c.hostname, c.spf); got != c.want {
			t.Errorf("ExpectedSpf = %q, want %q", got, c.want)
		}
	}
	domain := &mailstore.Domain{Name: "example.com", VerifyToken: "tok",
		Provider: &mailstore.DomainProvider{MxHosts: []string{"a.mx.test", "B.mx.test."}},
		Dkim:     &mailstore.DkimPublic{Selector: "o2026", PublicKey: "KEY"}}
	records := ExpectedRecords(domain, "mx.orbit.test")
	var got []string
	for _, r := range records {
		priority := ""
		if r.Priority != nil {
			priority = " " + string(rune('0'+*r.Priority/10))
		}
		got = append(got, string(r.Kind)+" "+r.RecordType+" "+r.Name+" "+r.Value+priority)
	}
	want := []string{
		"verify TXT _orbit-verify.example.com orbit-verify=tok",
		"mx MX example.com a.mx.test 1",
		"mx MX example.com b.mx.test 2",
		"dkim TXT o2026._domainkey.example.com v=DKIM1; k=rsa; p=KEY",
		"spf TXT example.com v=spf1 mx ~all",
		"dmarc TXT _dmarc.example.com v=DMARC1; p=none",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

func TestZoneAnswerWinsWhenItHasRecords(t *testing.T) {
	ctx := context.Background()
	resolver := NewFakeDns()
	resolver.SetNs("example.com", "ns1.example.net")
	resolver.SetA("ns1.example.net", netip.MustParseAddr("192.0.2.53"))
	resolver.SetTxt("_orbit-verify.example.com", "stale")
	zone := NewFakeDns()
	resolver.SetAuthoritative(zone)
	lookup := NewZoneLookup(ctx, resolver, "example.com")
	// The zone has nothing: the resolver's answer.
	if got, err := lookup.Txt(ctx, "_orbit-verify.example.com"); err != nil || !slices.Equal(got, []string{"stale"}) {
		t.Fatalf("%q %v", got, err)
	}
	// A record just published shows at the zone first.
	zone.SetTxt("_orbit-verify.example.com", "orbit-verify=fresh")
	if got, err := lookup.Txt(ctx, "_orbit-verify.example.com"); err != nil || !slices.Equal(got, []string{"orbit-verify=fresh"}) {
		t.Fatalf("%q %v", got, err)
	}
}

func TestPtrCheck(t *testing.T) {
	ctx := context.Background()
	dns := NewFakeDns()
	if got := CheckPtr(ctx, dns, ""); got.Status != PtrNoHostname {
		t.Fatal(got)
	}
	if got := CheckPtr(ctx, dns, "mx.orbit.test"); got.Status != PtrNoAddress {
		t.Fatal(got)
	}
	v4, v6 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")
	dns.SetA("mx.orbit.test", v4)
	dns.SetAAAA("mx.orbit.test", v6)
	dns.SetPtr(v4, "MX.orbit.test.")
	got := CheckPtr(ctx, dns, "mx.orbit.test")
	body, _ := jsonx.Marshal(got)
	want := `{"status":"mismatch","addresses":[{"ip":"192.0.2.1","names":["mx.orbit.test"],"matches":true},` +
		`{"ip":"2001:db8::1","names":[],"matches":false}]}`
	if string(body) != want {
		t.Fatalf("%s", body)
	}
	dns.SetPtr(v6, "mx.orbit.test")
	if got := CheckPtr(ctx, dns, "mx.orbit.test"); got.Status != PtrOk {
		t.Fatal(got)
	}
	dns.Fail(v6.String(), ErrTimeout)
	if got := CheckPtr(ctx, dns, "mx.orbit.test"); got.Status != PtrUnknown {
		t.Fatal(got)
	}
}

func TestATypedHostNameIsCheckedAndLowerCased(t *testing.T) {
	if got, ok := ParseHostname(" MX.Example.com. "); !ok || got != "mx.example.com" {
		t.Fatalf("%q %v", got, ok)
	}
	for _, bad := range []string{"", "localhost", "-mx.example.com", "mx_1.example.com", "mx..example.com",
		strings.Repeat("a", 64) + ".com"} {
		if _, ok := ParseHostname(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestTheVariableWinsAndTheOriginHostIsTheGreetingFallback(t *testing.T) {
	saved := NewMailHostname("", "https://orbit.example.com:8443/app")
	if saved.Greeting() != "orbit.example.com" || saved.Source() != HostnameSourceNone {
		t.Fatal(saved.Greeting(), saved.Source())
	}
	saved.SetSaved("mx.example.com")
	if saved.Get() != "mx.example.com" || saved.Source() != HostnameSourceSettings {
		t.Fatal(saved.Get(), saved.Source())
	}
	environment := NewMailHostname("mx.env.com", "")
	environment.SetSaved("mx.example.com")
	if environment.Get() != "mx.env.com" || environment.Source() != HostnameSourceEnvironment {
		t.Fatal(environment.Get(), environment.Source())
	}
}
