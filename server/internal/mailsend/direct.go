package mailsend

// Direct delivery: Orbit delivers to each recipient domain's MX hosts on port 25, with STARTTLS when offered.

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
)

const (
	smtpPort = 25
	// maxMxHosts is the MX hosts of one domain tried, best preference first.
	maxMxHosts = 5
	// maxConnections is the connections to one domain tried (over all its MX hosts).
	maxConnections = 6
)

type direct struct {
	hostname string
	resolver MxLookup
}

func newDirect(ctx *DeliveryContext) *direct {
	return &direct{hostname: asciiLower(strings.TrimRight(strings.TrimSpace(ctx.Hostname.Get()), ".")),
		resolver: ctx.Resolver}
}

type pendingRecipient struct {
	address string
	last    *RecipientOutcome
}

// domain delivers to the recipients of one domain.
func (d *direct) domain(ctx context.Context, own []netip.Addr, domain string, outgoing *Outgoing,
	recipients []string) []Result {
	answer, err := d.resolver.Mx(ctx, domain)
	var hosts []string
	implicit := false
	switch {
	case err != nil:
		return all(recipients, Defer(fmt.Sprintf("4.4.3 The MX lookup of %s failed: %s", domain, err)))
	case answer.Kind == NullMx:
		return all(recipients, Bounce(fmt.Sprintf("5.1.10 %s accepts no mail (null MX)", domain)))
	case answer.Kind == NoMx:
		hosts, implicit = []string{domain}, true
	default:
		records := slices.Clone(answer.Hosts)
		sort.SliceStable(records, func(i, j int) bool { return records[i].Preference < records[j].Preference })
		for _, record := range records {
			hosts = append(hosts, record.Exchange)
		}
		if len(hosts) == 0 {
			return all(recipients, Bounce(fmt.Sprintf("5.1.10 %s accepts no mail (null MX)", domain)))
		}
	}
	hello := helloName(d.hostname)
	// Final outcomes (accepted or bounced); the deferred recipients, with their last deferral, try the next
	// address or MX host, so an accepted one is never sent twice.
	var finished []Result
	pending := make([]pendingRecipient, len(recipients))
	for i, address := range recipients {
		pending[i] = pendingRecipient{address: address}
	}
	var temporary *string
	refused := false
	connections := 0
	for i, host := range hosts {
		if i == maxMxHosts || connections == maxConnections {
			break
		}
		host = asciiLower(strings.TrimRight(host, "."))
		if host == d.hostname {
			refused = true
			continue
		}
		addresses, err := d.resolver.Ips(ctx, host)
		if err != nil {
			text := fmt.Sprintf("4.4.3 The address lookup of %s failed: %s", host, err)
			temporary = &text
			continue
		}
		for _, ip := range addresses {
			// Remote DNS picks these addresses: only public ones, even for an instance route (spec §11), and never
			// this server's own.
			if slices.Contains(own, ip) || !addressAllowed(ip, false) {
				refused = true
				continue
			}
			if connections == maxConnections {
				break
			}
			connections++
			t := &target{ip: ip, port: smtpPort, tlsName: host, mode: tlsOpportunistic, hello: hello}
			addressList := make([]string, len(pending))
			for i, p := range pending {
				addressList[i] = p.address
			}
			outcomes, failure := transaction(ctx, t, outgoing, addressList)
			if failure != nil && failure.tlsFailed {
				// A broken TLS handshake: plain text, as an MTA does.
				t.mode = tlsPlain
				outcomes, failure = transaction(ctx, t, outgoing, addressList)
			}
			if failure != nil {
				text := failure.response
				temporary = &text
				continue
			}
			pending = pending[:0]
			for _, result := range outcomes {
				if result.Outcome.Kind == Deferred {
					outcome := result.Outcome
					pending = append(pending, pendingRecipient{address: result.Address, last: &outcome})
				} else {
					finished = append(finished, result)
				}
			}
			if len(pending) == 0 {
				return finished
			}
		}
	}
	var outcome RecipientOutcome
	switch {
	case temporary != nil:
		outcome = Defer(*temporary)
	case refused:
		outcome = Bounce(fmt.Sprintf("5.4.4 The mail servers of %s cannot be reached: their addresses are "+
			"private, reserved or this server's own", domain))
	case implicit:
		outcome = Bounce(fmt.Sprintf("5.1.2 %s has no mail server", domain))
	default:
		outcome = Bounce(fmt.Sprintf("5.4.4 The mail servers of %s have no address", domain))
	}
	for _, p := range pending {
		if p.last != nil {
			finished = append(finished, Result{p.address, *p.last})
		} else {
			finished = append(finished, Result{p.address, outcome})
		}
	}
	return finished
}

func (d *direct) Deliver(ctx context.Context, outgoing *Outgoing) []Result {
	if d.hostname == "" {
		return all(outgoing.Recipients, RouteError("No mail host name is set: direct sending needs it"))
	}
	// This server's own addresses: a domain whose MX is this server would loop.
	own, _ := d.resolver.Ips(ctx, d.hostname)
	type group struct {
		domain     string
		recipients []string
	}
	var domains []group
	for _, recipient := range outgoing.Recipients {
		domain := domainOf(recipient)
		found := false
		for i := range domains {
			if domains[i].domain == domain {
				domains[i].recipients = append(domains[i].recipients, recipient)
				found = true
				break
			}
		}
		if !found {
			domains = append(domains, group{domain, []string{recipient}})
		}
	}
	results := make([][]Result, len(domains))
	var wg sync.WaitGroup
	for i, g := range domains {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = d.domain(ctx, own, g.domain, outgoing, g.recipients)
		}()
	}
	wg.Wait()
	var out []Result
	for _, r := range results {
		out = append(out, r...)
	}
	return out
}
