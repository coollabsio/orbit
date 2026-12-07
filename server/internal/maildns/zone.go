package maildns

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// Zone is a DNS zone and its NS hosts (lower case, no trailing dot, sorted, without duplicates).
type Zone struct {
	Name  string
	Hosts []string
}

// DnsZone is the DNS zone that holds domain: the first of domain and its parents that has NS records
// (mail.example.com usually has none; example.com has). Stops before the last label, so a top-level domain is
// never taken. nil when nothing was found or a lookup failed.
func DnsZone(ctx context.Context, dns DnsLookup, domain string) *Zone {
	name := strings.TrimRight(domain, ".")
	for strings.Contains(name, ".") {
		hosts, err := dns.Ns(ctx, name)
		switch {
		case err == nil && len(hosts) > 0:
			slices.Sort(hosts)
			return &Zone{Name: asciiLower(name), Hosts: slices.Compact(hosts)}
		case err != nil && !errors.Is(err, ErrNotFound):
			return nil
		}
		_, name, _ = strings.Cut(name, ".")
	}
	return nil
}

// ZoneLookup is lookups of names in one DNS zone. Each lookup goes to the resolver and, at the same time, to the
// zone's own name servers; the zone's answer wins when it has records. Else the resolver's answer is used: a
// zone's server does not follow a CNAME out of its zone, and a firewall can block port 53 to the internet.
type ZoneLookup struct {
	resolver      DnsLookup
	authoritative DnsLookup
	// Zone is the zone and its NS hosts, as DnsZone found them; nil when none.
	Zone *Zone
}

// NewZoneLookup finds the zone of name and the addresses of its name servers through dns.
func NewZoneLookup(ctx context.Context, dns DnsLookup, name string) *ZoneLookup {
	lookup := &ZoneLookup{resolver: dns, Zone: DnsZone(ctx, dns, name)}
	if lookup.Zone != nil {
		if servers := nameServerAddresses(ctx, dns, lookup.Zone.Hosts); len(servers) > 0 {
			lookup.authoritative = dns.AtServers(servers)
		}
	}
	return lookup
}

func (z *ZoneLookup) Txt(ctx context.Context, name string) ([]string, error) {
	return combine(ctx, z, func(ctx context.Context, dns DnsLookup) ([]string, error) { return dns.Txt(ctx, name) })
}

func (z *ZoneLookup) Mx(ctx context.Context, name string) ([]Mx, error) {
	return combine(ctx, z, func(ctx context.Context, dns DnsLookup) ([]Mx, error) { return dns.Mx(ctx, name) })
}

// combine is the zone's answer when it has records, else the resolver's. Both lookups run at once.
func combine[T any](ctx context.Context, z *ZoneLookup,
	lookup func(context.Context, DnsLookup) ([]T, error)) ([]T, error) {
	if z.authoritative == nil {
		return lookup(ctx, z.resolver)
	}
	var zoneRecords []T
	var zoneErr error
	var wg sync.WaitGroup
	wg.Go(func() { zoneRecords, zoneErr = lookup(ctx, z.authoritative) })
	records, err := lookup(ctx, z.resolver)
	wg.Wait()
	if zoneErr == nil && len(zoneRecords) > 0 {
		return zoneRecords, nil
	}
	return records, err
}

// nameServerAddresses is the IPv4 and IPv6 addresses of hosts, sorted and without duplicates; a host whose lookup
// fails adds none.
func nameServerAddresses(ctx context.Context, dns DnsLookup, hosts []string) []netip.Addr {
	found := make([][]netip.Addr, 2*len(hosts))
	var wg sync.WaitGroup
	for i, name := range hosts {
		wg.Go(func() { found[2*i], _ = dns.A(ctx, name) })
		wg.Go(func() { found[2*i+1], _ = dns.AAAA(ctx, name) })
	}
	wg.Wait()
	var addresses []netip.Addr
	for _, addrs := range found {
		addresses = append(addresses, addrs...)
	}
	// Compare puts every IPv4 address before every IPv6 one.
	slices.SortFunc(addresses, netip.Addr.Compare)
	return slices.Compact(addresses)
}

// Inspect looks up every record of domain and compares it with what Orbit expects. hostname "" is none.
func Inspect(ctx context.Context, dns DnsLookup, domain *mailstore.Domain, hostname string,
	mode config.MailMode) mailstore.DnsReport {
	lookup := NewZoneLookup(ctx, dns, domain.Name)
	var (
		verify, spf, dmarc, dkim           []string
		mx                                 []Mx
		verifyErr, mxErr, spfErr, dmarcErr error
		dkimErr                            error
		wg                                 sync.WaitGroup
	)
	wg.Go(func() { verify, verifyErr = lookup.Txt(ctx, "_orbit-verify."+domain.Name) })
	wg.Go(func() { mx, mxErr = lookup.Mx(ctx, domain.Name) })
	wg.Go(func() { spf, spfErr = lookup.Txt(ctx, domain.Name) })
	wg.Go(func() { dmarc, dmarcErr = lookup.Txt(ctx, "_dmarc."+domain.Name) })
	if domain.Dkim != nil {
		wg.Go(func() { dkim, dkimErr = lookup.Txt(ctx, domain.Dkim.Selector+"._domainkey."+domain.Name) })
	}
	wg.Wait()
	report := mailstore.DnsReport{Nameservers: []string{}}
	if lookup.Zone != nil {
		zone := lookup.Zone.Name
		report.Zone = &zone
		report.Nameservers = lookup.Zone.Hosts
	}
	report.Dmarc, report.DmarcPolicy = dmarcStatus(dmarc, dmarcErr)
	report.Verify = verifyStatus(domain.VerifyToken, verify, verifyErr)
	var providerHosts []string
	if domain.Provider != nil {
		providerHosts = domain.Provider.MxHosts
	}
	report.Mx = mxStatus(hostname, mode, providerHosts, domain.Provider != nil, mx, mxErr)
	report.Dkim = mailstore.RecordMissing
	if domain.Dkim != nil {
		report.Dkim = dkimStatus(domain.Dkim.PublicKey, dkim, dkimErr)
	}
	report.Spf = spfStatus(spf, spfErr)
	return report
}
