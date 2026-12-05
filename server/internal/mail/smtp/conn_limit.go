package smtp

// Concurrent connection limits for the listener: per IP, per IPv6 /64 and global (spec §4.5). The counts live in
// this process, so in a cluster each server enforces them on its own, like the HTTP limits.

import (
	"encoding/binary"
	"net/netip"
	"sync"
)

// ConnLimiter counts open connections. Copies share the counts.
type ConnLimiter struct {
	perIP   int
	perV664 int
	global  int
	counts  *connCounts
}

type connCounts struct {
	mu    sync.Mutex
	total int
	byIP  map[netip.Addr]int
	// byV664 counts the upper 64 bits of native IPv6 addresses.
	byV664 map[uint64]int
}

// ConnPermit is one open connection. Release frees the slot; calling it again does nothing.
type ConnPermit struct {
	counts *connCounts
	ip     netip.Addr
	once   sync.Once
}

// DefaultConnLimiter allows 10 per IP, 20 per IPv6 /64, 500 in total.
func DefaultConnLimiter() ConnLimiter { return NewConnLimiter(10, 20, 500) }

// NewConnLimiter returns a limiter with the given limits.
func NewConnLimiter(perIP, perV664, global int) ConnLimiter {
	return ConnLimiter{perIP: perIP, perV664: perV664, global: global,
		counts: &connCounts{byIP: map[netip.Addr]int{}, byV664: map[uint64]int{}}}
}

// TryAcquire takes a slot for ip, or returns nil when one of the limits is reached. IPv4-mapped IPv6 addresses
// count as their IPv4 address.
func (l ConnLimiter) TryAcquire(ip netip.Addr) *ConnPermit {
	ip = canonical(ip)
	c := l.counts
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.total >= l.global || c.byIP[ip] >= l.perIP {
		return nil
	}
	net, isV6 := v664(ip)
	if isV6 && c.byV664[net] >= l.perV664 {
		return nil
	}
	c.total++
	c.byIP[ip]++
	if isV6 {
		c.byV664[net]++
	}
	return &ConnPermit{counts: c, ip: ip}
}

// Active returns the open connections now.
func (l ConnLimiter) Active() int {
	l.counts.mu.Lock()
	defer l.counts.mu.Unlock()
	return l.counts.total
}

// Release frees the slot.
func (p *ConnPermit) Release() {
	p.once.Do(func() {
		c := p.counts
		c.mu.Lock()
		defer c.mu.Unlock()
		c.total--
		release(c.byIP, p.ip)
		if net, isV6 := v664(p.ip); isV6 {
			release(c.byV664, net)
		}
	})
}

func release[K comparable](m map[K]int, key K) {
	if n, ok := m[key]; ok {
		if n <= 1 {
			delete(m, key)
		} else {
			m[key] = n - 1
		}
	}
}

func v664(ip netip.Addr) (uint64, bool) {
	if !ip.Is6() {
		return 0, false
	}
	b := ip.As16()
	return binary.BigEndian.Uint64(b[:8]), true
}
