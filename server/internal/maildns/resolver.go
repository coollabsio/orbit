package maildns

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/idna"
)

const (
	// lookupTimeout is the longest wait for one lookup, on top of the resolver's own timeouts.
	lookupTimeout = 15 * time.Second
	// authoritativeTimeout is the wait for one try of a lookup at a zone's own name servers: a firewall that
	// blocks port 53 to the internet makes these lookups time out, and the resolver's answer is used.
	authoritativeTimeout = 5 * time.Second
	// hickory's ResolverOpts defaults.
	defaultTimeout  = 5 * time.Second
	defaultAttempts = 2
	// ednsPayload is the UDP payload size advertised with EDNS; plainPayload the RFC 1035 limit without it.
	ednsPayload  = 1232
	plainPayload = 512
)

// HickoryDns is the lookups of the server (a hickory-style resolver), without a cache, so Check now sees a record
// that was just added. The resolver (the system's, or ORBIT_MAIL_DNS_RESOLVER) can still keep an old answer in
// its own cache, so the checks of a mail domain go through ZoneLookup, which also asks the domain's own name
// servers (AtServers). Each query goes over UDP, and over TCP when the answer is truncated.
type HickoryDns struct {
	servers  []string
	timeout  time.Duration
	attempts int
	// noEDNS sends plain queries (hickory's default unless resolv.conf has `options edns0`).
	noEDNS bool
	// setupErr fails each lookup when the resolver could not be set up.
	setupErr string
}

// NewHickoryDns is HickoryDns::new: resolver is ORBIT_MAIL_DNS_RESOLVER (config.Mail.DNSResolver); the zero
// value reads the system configuration. A resolver that cannot be set up fails each lookup instead of the server.
func NewHickoryDns(resolver netip.AddrPort) *HickoryDns {
	if resolver.IsValid() {
		return &HickoryDns{servers: []string{resolver.String()}, timeout: defaultTimeout,
			attempts: defaultAttempts, noEDNS: true}
	}
	dns, err := systemResolver()
	if err != nil {
		slog.Warn("the DNS resolver for mail domain checks could not be set up", "error", err.Error())
		return &HickoryDns{setupErr: err.Error()}
	}
	return dns
}

// AtServers sends the same lookups to servers (port 53), one try of 5 s each. nil without servers.
func (d *HickoryDns) AtServers(servers []netip.Addr) DnsLookup {
	if len(servers) == 0 {
		return nil
	}
	dns := &HickoryDns{timeout: authoritativeTimeout, attempts: 1, noEDNS: true}
	for _, server := range servers {
		dns.servers = append(dns.servers, netip.AddrPortFrom(server, 53).String())
	}
	return dns
}

func (d *HickoryDns) Txt(ctx context.Context, name string) ([]string, error) {
	resources, err := d.lookup(ctx, name, dnsmessage.TypeTXT)
	if err != nil {
		return nil, err
	}
	records := []string{}
	for _, resource := range resources {
		if txt, ok := resource.Body.(*dnsmessage.TXTResource); ok {
			var b strings.Builder
			for _, part := range txt.TXT {
				b.WriteString(strings.ToValidUTF8(part, "�"))
			}
			records = append(records, b.String())
		}
	}
	return records, nil
}

func (d *HickoryDns) Mx(ctx context.Context, name string) ([]Mx, error) {
	resources, err := d.lookup(ctx, name, dnsmessage.TypeMX)
	if err != nil {
		return nil, err
	}
	records := []Mx{}
	for _, resource := range resources {
		if mx, ok := resource.Body.(*dnsmessage.MXResource); ok {
			records = append(records, Mx{Preference: mx.Pref, Exchange: host(mx.MX.String())})
		}
	}
	return records, nil
}

func (d *HickoryDns) A(ctx context.Context, name string) ([]netip.Addr, error) {
	resources, err := d.lookup(ctx, name, dnsmessage.TypeA)
	if err != nil {
		return nil, err
	}
	addrs := []netip.Addr{}
	for _, resource := range resources {
		if a, ok := resource.Body.(*dnsmessage.AResource); ok {
			addrs = append(addrs, netip.AddrFrom4(a.A))
		}
	}
	return addrs, nil
}

func (d *HickoryDns) AAAA(ctx context.Context, name string) ([]netip.Addr, error) {
	resources, err := d.lookup(ctx, name, dnsmessage.TypeAAAA)
	if err != nil {
		return nil, err
	}
	addrs := []netip.Addr{}
	for _, resource := range resources {
		if aaaa, ok := resource.Body.(*dnsmessage.AAAAResource); ok {
			addrs = append(addrs, netip.AddrFrom16(aaaa.AAAA))
		}
	}
	return addrs, nil
}

func (d *HickoryDns) Ptr(ctx context.Context, ip netip.Addr) ([]string, error) {
	resources, err := d.lookup(ctx, reverseName(ip.Unmap()), dnsmessage.TypePTR)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, resource := range resources {
		if ptr, ok := resource.Body.(*dnsmessage.PTRResource); ok {
			names = append(names, host(ptr.PTR.String()))
		}
	}
	return names, nil
}

func (d *HickoryDns) Ns(ctx context.Context, name string) ([]string, error) {
	resources, err := d.lookup(ctx, name, dnsmessage.TypeNS)
	if err != nil {
		return nil, err
	}
	hosts := []string{}
	for _, resource := range resources {
		if ns, ok := resource.Body.(*dnsmessage.NSResource); ok {
			hosts = append(hosts, host(ns.NS.String()))
		}
	}
	return hosts, nil
}

// errTimedOut marks a failed exchange as a timeout.
var errTimedOut = errors.New("request timed out")

// lookup returns the answers of type qtype for name (made absolute), following CNAMEs, within lookupTimeout.
func (d *HickoryDns) lookup(ctx context.Context, name string, qtype dnsmessage.Type) ([]dnsmessage.Resource, error) {
	if d.setupErr != "" {
		return nil, &OtherError{Text: d.setupErr}
	}
	wire, err := absolute(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	for range 8 {
		msg, err := d.exchange(ctx, wire, qtype)
		if err != nil {
			return nil, err
		}
		var found []dnsmessage.Resource
		var cname *dnsmessage.Name
		for _, answer := range msg.Answers {
			if answer.Header.Class != dnsmessage.ClassINET {
				continue
			}
			if answer.Header.Type == qtype {
				found = append(found, answer)
			} else if c, ok := answer.Body.(*dnsmessage.CNAMEResource); ok && cname == nil {
				cname = &c.CNAME
			}
		}
		switch {
		case len(found) > 0:
			return found, nil
		case msg.RCode == dnsmessage.RCodeNameError:
			return nil, ErrNotFound
		case cname != nil:
			wire = *cname
		default:
			return nil, ErrNotFound
		}
	}
	return nil, &OtherError{Text: "too many CNAME records"}
}

// exchange asks each server in turn, attempts times, until one answers NOERROR or NXDOMAIN. Only timeouts:
// ErrTimeout.
func (d *HickoryDns) exchange(ctx context.Context, name dnsmessage.Name, qtype dnsmessage.Type) (*dnsmessage.Message, error) {
	question := dnsmessage.Question{Name: name, Type: qtype, Class: dnsmessage.ClassINET}
	var last error
	timedOut := true
	for range max(d.attempts, 1) {
		for _, server := range d.servers {
			if ctx.Err() != nil {
				return nil, ErrTimeout
			}
			msg, err := d.exchangeWith(ctx, server, question)
			if err != nil {
				last = err
				var netErr net.Error
				if !(errors.As(err, &netErr) && netErr.Timeout()) && !errors.Is(err, context.DeadlineExceeded) {
					timedOut = false
				}
				continue
			}
			if msg.RCode == dnsmessage.RCodeSuccess || msg.RCode == dnsmessage.RCodeNameError {
				return msg, nil
			}
			timedOut = false
			last = errors.New("the name server answered " + msg.RCode.String())
		}
	}
	if last == nil {
		return nil, &OtherError{Text: "no name servers"}
	}
	if timedOut {
		return nil, ErrTimeout
	}
	return nil, &OtherError{Text: last.Error()}
}

func (d *HickoryDns) exchangeWith(ctx context.Context, server string, question dnsmessage.Question) (*dnsmessage.Message, error) {
	var idBytes [2]byte
	_, _ = rand.Read(idBytes[:])
	id := binary.BigEndian.Uint16(idBytes[:])
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	builder.EnableCompression()
	if err := builder.StartQuestions(); err != nil {
		return nil, err
	}
	if err := builder.Question(question); err != nil {
		return nil, err
	}
	payload := plainPayload
	if !d.noEDNS {
		payload = ednsPayload
		if err := builder.StartAdditionals(); err != nil {
			return nil, err
		}
		var opt dnsmessage.ResourceHeader
		if err := opt.SetEDNS0(ednsPayload, dnsmessage.RCodeSuccess, false); err != nil {
			return nil, err
		}
		if err := builder.OPTResource(opt, dnsmessage.OPTResource{}); err != nil {
			return nil, err
		}
	}
	packet, err := builder.Finish()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	msg, err := exchangeUDP(ctx, server, packet, payload, id, question)
	if err == nil && msg.Truncated {
		msg, err = exchangeTCP(ctx, server, packet, id, question)
	}
	return msg, err
}

func exchangeUDP(ctx context.Context, server string, packet []byte, payload int, id uint16,
	question dnsmessage.Question) (*dnsmessage.Message, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(packet); err != nil {
		return nil, err
	}
	buf := make([]byte, payload)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		// Replies with another ID or question are ignored.
		if reply, ok := parseReply(buf[:n], id, question); ok {
			return reply, nil
		}
	}
}

func exchangeTCP(ctx context.Context, server string, packet []byte, id uint16,
	question dnsmessage.Question) (*dnsmessage.Message, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	framed := binary.BigEndian.AppendUint16(nil, uint16(len(packet)))
	if _, err := conn.Write(append(framed, packet...)); err != nil {
		return nil, err
	}
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	body := make([]byte, binary.BigEndian.Uint16(size[:]))
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	msg, ok := parseReply(body, id, question)
	if !ok {
		return nil, errors.New("a reply that does not match the query")
	}
	return msg, nil
}

func parseReply(packet []byte, id uint16, question dnsmessage.Question) (*dnsmessage.Message, bool) {
	var msg dnsmessage.Message
	if err := msg.Unpack(packet); err != nil || !msg.Response || msg.ID != id {
		return nil, false
	}
	if len(msg.Questions) != 1 || msg.Questions[0].Type != question.Type ||
		!strings.EqualFold(msg.Questions[0].Name.String(), question.Name.String()) {
		return nil, false
	}
	return &msg, true
}

// absolute is name as an absolute name, so search domains are never appended. Like hickory's relaxed parsing,
// it keeps the `_` of `_dmarc` and `_orbit-verify`, and converts non-ASCII labels with IDNA.
func absolute(name string) (dnsmessage.Name, error) {
	name = strings.TrimRight(name, ".")
	if name == "" {
		return dnsmessage.NewName(".")
	}
	labels := strings.Split(name, ".")
	for i, label := range labels {
		if label == "" {
			return dnsmessage.Name{}, &OtherError{Text: "malformed label: empty"}
		}
		for _, ch := range label {
			if ch >= 0x80 {
				ascii, err := idna.Lookup.ToASCII(label)
				if err != nil {
					return dnsmessage.Name{}, &OtherError{Text: err.Error()}
				}
				labels[i] = ascii
				break
			}
		}
		if len(labels[i]) > 63 {
			return dnsmessage.Name{}, &OtherError{Text: "label exceeds maximum length 63"}
		}
	}
	wire, err := dnsmessage.NewName(strings.Join(labels, ".") + ".")
	if err != nil {
		return dnsmessage.Name{}, &OtherError{Text: err.Error()}
	}
	return wire, nil
}

// reverseName is the in-addr.arpa or ip6.arpa name of ip.
func reverseName(ip netip.Addr) string {
	var b strings.Builder
	if ip.Is4() {
		o := ip.As4()
		for i := 3; i >= 0; i-- {
			b.WriteString(strconv.Itoa(int(o[i])))
			b.WriteByte('.')
		}
		b.WriteString("in-addr.arpa.")
		return b.String()
	}
	o := ip.As16()
	for i := 15; i >= 0; i-- {
		b.WriteByte("0123456789abcdef"[o[i]&0x0f])
		b.WriteByte('.')
		b.WriteByte("0123456789abcdef"[o[i]>>4])
		b.WriteByte('.')
	}
	b.WriteString("ip6.arpa.")
	return b.String()
}

// systemResolver reads the name servers and the `timeout`, `attempts` and `edns0` options of /etc/resolv.conf.
func systemResolver() (*HickoryDns, error) {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil, err
	}
	resolver := &HickoryDns{timeout: defaultTimeout, attempts: defaultAttempts, noEDNS: true}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") || strings.HasPrefix(fields[0], ";") {
			continue
		}
		switch fields[0] {
		case "nameserver":
			addr, err := netip.ParseAddr(fields[1])
			if err != nil {
				continue
			}
			resolver.servers = append(resolver.servers, netip.AddrPortFrom(addr, 53).String())
		case "options":
			for _, option := range fields[1:] {
				if option == "edns0" {
					resolver.noEDNS = false
				} else if value, ok := strings.CutPrefix(option, "timeout:"); ok {
					if n, err := strconv.Atoi(value); err == nil && n > 0 {
						resolver.timeout = time.Duration(n) * time.Second
					}
				} else if value, ok := strings.CutPrefix(option, "attempts:"); ok {
					if n, err := strconv.Atoi(value); err == nil && n > 0 {
						resolver.attempts = n
					}
				}
			}
		}
	}
	if len(resolver.servers) == 0 {
		return nil, errors.New("no name servers in /etc/resolv.conf")
	}
	return resolver, nil
}

// host is name in lower case, without a trailing dot.
func host(name string) string {
	return asciiLower(strings.TrimRight(name, "."))
}
