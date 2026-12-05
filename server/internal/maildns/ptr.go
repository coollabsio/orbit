package maildns

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// PtrState is the result of the reverse DNS check (snake_case in JSON).
type PtrState string

const (
	// PtrOk: every address of the hostname has a PTR record naming the hostname.
	PtrOk PtrState = "ok"
	// PtrMismatch: an address has no PTR record, or one that names another host.
	PtrMismatch PtrState = "mismatch"
	// PtrNoAddress: the hostname has no A or AAAA record.
	PtrNoAddress PtrState = "no_address"
	// PtrUnknown: a lookup failed or timed out; nothing is known.
	PtrUnknown PtrState = "unknown"
	// PtrNoHostname: no mail host name is set.
	PtrNoHostname PtrState = "no_hostname"
)

// PtrStatus is the reverse DNS of the mail hostname: receivers of directly sent mail expect the PTR of each
// address to name the hostname. Receiving does not need it.
type PtrStatus struct {
	Status PtrState `json:"status"`
	// Addresses is the A and AAAA addresses of the hostname with their PTR names.
	Addresses []PtrAddress `json:"addresses"`
}

type PtrAddress struct {
	IP string `json:"ip"`
	// Names is the PTR names (lower case, no trailing dot); empty when there is none.
	Names []string `json:"names"`
	// Matches: one of Names is the hostname.
	Matches bool `json:"matches"`
}

// ptrCheckTimeout is the longest wait for the whole PTR check, so the Admin mail page stays quick.
const ptrCheckTimeout = 5 * time.Second

// CheckPtr resolves the A and AAAA records of hostname ("" for none), then the PTR of each address; each must
// name hostname. Gives unknown after 5 s.
func CheckPtr(ctx context.Context, dns DnsLookup, hostname string) PtrStatus {
	if hostname == "" {
		return PtrStatus{Status: PtrNoHostname, Addresses: []PtrAddress{}}
	}
	ctx, cancel := context.WithTimeout(ctx, ptrCheckTimeout)
	defer cancel()
	done := make(chan PtrStatus, 1)
	go func() { done <- ptrReport(ctx, dns, host(hostname)) }()
	select {
	case status := <-done:
		return status
	case <-ctx.Done():
		return PtrStatus{Status: PtrUnknown, Addresses: []PtrAddress{}}
	}
}

func ptrReport(ctx context.Context, dns DnsLookup, hostname string) PtrStatus {
	var v4, v6 []netip.Addr
	var err4, err6 error
	var wg sync.WaitGroup
	wg.Go(func() { v4, err4 = dns.A(ctx, hostname) })
	wg.Go(func() { v6, err6 = dns.AAAA(ctx, hostname) })
	wg.Wait()
	unknown := false
	var ips []netip.Addr
	for _, result := range []struct {
		addrs []netip.Addr
		err   error
	}{{v4, err4}, {v6, err6}} {
		switch {
		case result.err == nil:
			ips = append(ips, result.addrs...)
		case !errors.Is(result.err, ErrNotFound):
			unknown = true
		}
	}
	names := make([][]string, len(ips))
	errs := make([]error, len(ips))
	for i, ip := range ips {
		wg.Go(func() { names[i], errs[i] = dns.Ptr(ctx, ip) })
	}
	wg.Wait()
	addresses := make([]PtrAddress, 0, len(ips))
	for i, ip := range ips {
		found := names[i]
		if errs[i] != nil {
			if !errors.Is(errs[i], ErrNotFound) {
				unknown = true
			}
			found = nil
		}
		if found == nil {
			found = []string{}
		}
		addresses = append(addresses, PtrAddress{IP: ip.String(), Names: found,
			Matches: slices.Contains(found, hostname)})
	}
	status := PtrMismatch
	switch {
	case unknown:
		status = PtrUnknown
	case len(addresses) == 0:
		status = PtrNoAddress
	case !slices.ContainsFunc(addresses, func(a PtrAddress) bool { return !a.Matches }):
		status = PtrOk
	}
	return PtrStatus{Status: status, Addresses: addresses}
}
