package mailsend

import (
	"net/netip"
	"testing"

	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
)

func directRoute() *mailstore.SendRoute {
	return testRoute(mailstore.SendRouteKindDirect, mailstore.RouteSettings{MaxMessageBytes: 25_000_000})
}

func TestDirectNullMxBounces(t *testing.T) {
	dns := maildns.NewFakeDns()
	dns.SetMx("null.example", maildns.Mx{Preference: 0, Exchange: "."})
	to := []string{"a@null.example", "b@null.example"}
	got := deliver(t, directRoute(), noSecrets, testContext(dns, false), "bounce+t1@example.com", to)
	for _, address := range to {
		if !bouncedWith(got[address], "5.1.10") {
			t.Fatal(got)
		}
	}
}

func TestDirectRefusesPrivateMx(t *testing.T) {
	ip := netip.MustParseAddr
	dns := maildns.NewFakeDns()
	dns.SetMx("private.example", maildns.Mx{Preference: 10, Exchange: "mx.private.example"})
	dns.SetA("mx.private.example", ip("10.1.2.3"))
	dns.SetMx("loop.example", maildns.Mx{Preference: 10, Exchange: "mx.loop.example"})
	dns.SetA("mx.loop.example", ip("127.0.0.1"))
	dns.SetAAAA("mx.loop.example", ip("fe80::1"))
	// No MX: the A record of the domain is the mail server (and it is the cloud metadata address).
	dns.SetA("meta.example", ip("169.254.169.254"))
	// The server's own address.
	dns.SetA("out.orbit.test", ip("93.184.216.34"))
	dns.SetMx("self.example", maildns.Mx{Preference: 10, Exchange: "mx.self.example"})
	dns.SetA("mx.self.example", ip("93.184.216.34"))
	to := []string{"a@private.example", "b@loop.example", "c@meta.example", "d@self.example"}
	// MX hosts come from remote DNS: an instance route (allowPrivate) is refused the same.
	for _, allowPrivate := range []bool{false, true} {
		got := deliver(t, directRoute(), noSecrets, testContext(dns, allowPrivate), "bounce+t1@example.com", to)
		for _, address := range to {
			if !bouncedWith(got[address], "5.4.4") {
				t.Fatalf("allowPrivate %v: %v", allowPrivate, got)
			}
		}
	}
}

func TestDirectDomainWithoutAddressBouncesAndDNSFailureDefers(t *testing.T) {
	dns := maildns.NewFakeDns()
	dns.Fail("flaky.example", maildns.ErrTimeout)
	got := deliver(t, directRoute(), noSecrets, testContext(dns, false), "bounce+t1@example.com",
		[]string{"a@nowhere.example", "b@flaky.example"})
	if got["a@nowhere.example"].Kind != Bounced || got["b@flaky.example"].Kind != Deferred {
		t.Fatal(got)
	}
}

func TestDirectWithoutHostnameDefers(t *testing.T) {
	ctx := testContext(maildns.NewFakeDns(), false)
	ctx.Hostname = maildns.FixedHostname("")
	got := deliver(t, directRoute(), noSecrets, ctx, "bounce+t1@example.com", []string{"a@x.test"})
	if !deferredWith(got["a@x.test"], "No mail host name") {
		t.Fatal(got)
	}
}
