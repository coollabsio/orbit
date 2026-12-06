package maildns

import (
	"context"
	"net/netip"
	"slices"
	"sync"
)

type recordType int

const (
	recordTxt recordType = iota
	recordMx
	recordA
	recordAaaa
	recordPtr
	recordNs
)

var recordTypes = [...]recordType{recordTxt, recordMx, recordA, recordAaaa, recordPtr, recordNs}

type fakeKey struct {
	kind recordType
	name string
}

// answer is one table entry: the records (strings, Mx or addresses), or fail.
type answer struct {
	strings []string
	mx      []Mx
	addrs   []netip.Addr
	fail    error
}

type fakeTable struct {
	mu            sync.Mutex
	answers       map[fakeKey]answer
	authoritative *FakeDns
}

// FakeDns answers from a table, for tests. A name that is not in the table is ErrNotFound. Copies share the
// table, so a test can change the records between checks. PTR records are kept under the address's text
// (192.0.2.1). SetAuthoritative gives the answers of the zones' own name servers; without it there are none.
type FakeDns struct{ table *fakeTable }

func NewFakeDns() FakeDns {
	return FakeDns{table: &fakeTable{answers: map[fakeKey]answer{}}}
}

func (f FakeDns) set(kind recordType, name string, a answer) {
	f.table.mu.Lock()
	defer f.table.mu.Unlock()
	f.table.answers[fakeKey{kind, host(name)}] = a
}

func (f FakeDns) get(kind recordType, name string) (answer, bool) {
	f.table.mu.Lock()
	defer f.table.mu.Unlock()
	a, ok := f.table.answers[fakeKey{kind, host(name)}]
	return a, ok
}

// SetTxt replaces the TXT records of name.
func (f FakeDns) SetTxt(name string, records ...string) {
	f.set(recordTxt, name, answer{strings: slices.Clone(records)})
}

// SetMx replaces the MX records of name.
func (f FakeDns) SetMx(name string, records ...Mx) {
	cleaned := make([]Mx, len(records))
	for i, record := range records {
		cleaned[i] = Mx{Preference: record.Preference, Exchange: host(record.Exchange)}
	}
	f.set(recordMx, name, answer{mx: cleaned})
}

// SetA replaces the A records of name.
func (f FakeDns) SetA(name string, records ...netip.Addr) {
	f.set(recordA, name, answer{addrs: slices.Clone(records)})
}

// SetAAAA replaces the AAAA records of name.
func (f FakeDns) SetAAAA(name string, records ...netip.Addr) {
	f.set(recordAaaa, name, answer{addrs: slices.Clone(records)})
}

// SetPtr replaces the PTR records of ip.
func (f FakeDns) SetPtr(ip netip.Addr, names ...string) {
	f.set(recordPtr, ip.String(), answer{strings: hosts(names)})
}

// SetNs replaces the NS records of name.
func (f FakeDns) SetNs(name string, nameServers ...string) {
	f.set(recordNs, name, answer{strings: hosts(nameServers)})
}

// Fail makes every lookup of name (or of the address name) fail with err (ErrTimeout, *OtherError, …).
func (f FakeDns) Fail(name string, err error) {
	for _, kind := range recordTypes {
		f.set(kind, name, answer{fail: err})
	}
}

// Remove removes every record of name.
func (f FakeDns) Remove(name string) {
	f.table.mu.Lock()
	defer f.table.mu.Unlock()
	for _, kind := range recordTypes {
		delete(f.table.answers, fakeKey{kind, host(name)})
	}
}

// SetAuthoritative makes AtServers answer from dns, whatever the servers.
func (f FakeDns) SetAuthoritative(dns FakeDns) {
	f.table.mu.Lock()
	defer f.table.mu.Unlock()
	f.table.authoritative = &dns
}

func (f FakeDns) AtServers([]netip.Addr) DnsLookup {
	f.table.mu.Lock()
	defer f.table.mu.Unlock()
	if f.table.authoritative == nil {
		return nil
	}
	return *f.table.authoritative
}

func (f FakeDns) lookup(kind recordType, name string) (answer, error) {
	a, ok := f.get(kind, name)
	if !ok {
		return answer{}, ErrNotFound
	}
	if a.fail != nil {
		return answer{}, a.fail
	}
	return a, nil
}

func (f FakeDns) Txt(_ context.Context, name string) ([]string, error) {
	a, err := f.lookup(recordTxt, name)
	return slices.Clone(a.strings), err
}

func (f FakeDns) Mx(_ context.Context, name string) ([]Mx, error) {
	a, err := f.lookup(recordMx, name)
	return slices.Clone(a.mx), err
}

func (f FakeDns) A(_ context.Context, name string) ([]netip.Addr, error) {
	a, err := f.lookup(recordA, name)
	return slices.Clone(a.addrs), err
}

func (f FakeDns) AAAA(_ context.Context, name string) ([]netip.Addr, error) {
	a, err := f.lookup(recordAaaa, name)
	return slices.Clone(a.addrs), err
}

func (f FakeDns) Ptr(_ context.Context, ip netip.Addr) ([]string, error) {
	a, err := f.lookup(recordPtr, ip.String())
	return slices.Clone(a.strings), err
}

func (f FakeDns) Ns(_ context.Context, name string) ([]string, error) {
	a, err := f.lookup(recordNs, name)
	return slices.Clone(a.strings), err
}

func hosts(names []string) []string {
	cleaned := make([]string, len(names))
	for i, name := range names {
		cleaned[i] = host(name)
	}
	return cleaned
}
