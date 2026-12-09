package mail

// DNS for the SPF, DKIM and DMARC checks. Every lookup first asks a fixed answer table (the
// StaticDns entries in tests, empty in production) and only then the network. The network resolver keeps the response
// codes hickory reports to mail-auth: NXDOMAIN and "no records" (NOERROR without an answer) are "not found" (DMARC's
// `np` tells them apart); every other failure, timeout or server error is a temporary error.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/idna"
)

// txtKind is the record kind a TXT answer was parsed as.
type txtKind uint8

const (
	txtSpf txtKind = iota + 1
	txtDomainKey
	txtDmarc
	txtAtps
)

// txtEntry is mail-auth's `Txt`: a parsed record of one kind, or the error its lookup or parse gave.
type txtEntry struct {
	kind  txtKind
	spf   *spfRecord
	key   *domainKey
	dmarc *dmarcRecord
	err   error
}

func parseTxt(kind txtKind, record []byte) txtEntry {
	entry := txtEntry{kind: kind}
	switch kind {
	case txtSpf:
		entry.spf, entry.err = parseSpf(record)
	case txtDomainKey:
		entry.key, entry.err = parseDomainKey(record)
	case txtDmarc:
		entry.dmarc, entry.err = parseDmarc(record)
	case txtAtps:
		entry.err = parseAtps(record)
	}
	return entry
}

type mxRecord struct {
	exchanges  []string
	preference uint16
}

// StaticDns holds DNS answers fixed in advance, for tests: no lookup leaves the process.
//
// TXT names that are not listed answer NXDOMAIN. A name with an A, AAAA or MX record answers "no records" for the
// other two types. A, AAAA and MX lookups of any other name fail as a temporary error (the resolver behind them has
// no name server), so preload every `a:` / `mx:` target an SPF record names.
type StaticDns struct {
	txt  map[string]txtEntry
	mx   map[string][]mxRecord
	ipv4 map[string][]netip.Addr
	ipv6 map[string][]netip.Addr
}

// NewStaticDns returns an empty answer table.
func NewStaticDns() *StaticDns {
	return &StaticDns{
		txt:  map[string]txtEntry{},
		mx:   map[string][]mxRecord{},
		ipv4: map[string][]netip.Addr{},
		ipv6: map[string][]netip.Addr{},
	}
}

// Txt adds a TXT record. `_dmarc.` names hold DMARC records, `._domainkey.` names DKIM keys, others SPF.
func (d *StaticDns) Txt(name, record string) *StaticDns {
	name = staticFqdn(name)
	kind := txtSpf
	if strings.HasPrefix(name, "_dmarc.") {
		kind = txtDmarc
	} else if strings.Contains(name, "._domainkey.") {
		kind = txtDomainKey
	}
	d.txt[name] = parseTxt(kind, []byte(record))
	return d
}

// TempError makes the TXT lookup of `name` fail as a resolver timeout does.
func (d *StaticDns) TempError(name string) *StaticDns {
	d.txt[staticFqdn(name)] = txtEntry{err: maErrDNSResolver}
	return d
}

// A adds an IPv4 address for name.
func (d *StaticDns) A(name string, ip netip.Addr) *StaticDns {
	key := staticFqdn(name)
	d.ipv4[key] = append(d.ipv4[key], ip)
	return d
}

// AAAA adds an IPv6 address for name.
func (d *StaticDns) AAAA(name string, ip netip.Addr) *StaticDns {
	key := staticFqdn(name)
	d.ipv6[key] = append(d.ipv6[key], ip)
	return d
}

// MX adds a mail exchanger for name.
func (d *StaticDns) MX(name string, preference uint16, exchange string) *StaticDns {
	key := staticFqdn(name)
	d.mx[key] = append(d.mx[key], mxRecord{exchanges: []string{staticFqdn(exchange)}, preference: preference})
	return d
}

func staticFqdn(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		b.WriteByte(lowerASCII(name[i]))
	}
	if !strings.HasSuffix(name, ".") {
		b.WriteByte('.')
	}
	return b.String()
}

// toFqdn is mail-auth's `ToFqdn`: lowercase with a trailing dot.
func toFqdn(name string) string {
	name = lowerString(name)
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	return name
}

// answers is the read-only table in front of the resolver (fixed caches).
type answers struct {
	txt     map[string]txtEntry
	txtMiss *txtEntry
	mx      map[string][]mxRecord
	ipv4    map[string][]netip.Addr
	ipv6    map[string][]netip.Addr
}

func answersFromStatic(d *StaticDns, txtMiss *txtEntry) answers {
	a := answers{
		txt:     map[string]txtEntry{},
		txtMiss: txtMiss,
		mx:      map[string][]mxRecord{},
		ipv4:    map[string][]netip.Addr{},
		ipv6:    map[string][]netip.Addr{},
	}
	if d == nil {
		return a
	}
	for k, v := range d.txt {
		a.txt[k] = v
	}
	for k, v := range d.mx {
		a.mx[k] = slices.Clone(v)
	}
	for k, v := range d.ipv4 {
		a.ipv4[k] = slices.Clone(v)
	}
	for k, v := range d.ipv6 {
		a.ipv6[k] = slices.Clone(v)
	}
	// A host with any address or MX answers "no records" for the other types.
	for _, m := range []map[string][]netip.Addr{d.ipv4, d.ipv6} {
		for host := range m {
			a.ensureHost(host)
		}
	}
	for host := range d.mx {
		a.ensureHost(host)
	}
	return a
}

func (a *answers) ensureHost(host string) {
	if _, ok := a.mx[host]; !ok {
		a.mx[host] = []mxRecord{}
	}
	if _, ok := a.ipv4[host]; !ok {
		a.ipv4[host] = []netip.Addr{}
	}
	if _, ok := a.ipv6[host]; !ok {
		a.ipv6[host] = []netip.Addr{}
	}
}

// ---------------------------------------------------------------- lookups

func (a *Authenticator) lookupTxt(ctx context.Context, name string, kind txtKind) (txtEntry, error) {
	key := toFqdn(name)
	entry, ok := a.answers.txt[key]
	if !ok && a.answers.txtMiss != nil {
		entry, ok = *a.answers.txtMiss, true
	}
	if ok {
		if entry.err != nil {
			return entry, entry.err
		}
		if entry.kind != kind {
			return entry, maErrIo
		}
		return entry, nil
	}
	resources, err := a.resolver.query(ctx, key, dnsmessage.TypeTXT)
	if err != nil {
		return txtEntry{}, err
	}
	var result error = maErrDNSInvalidRecordType
	for _, resource := range resources {
		txt, ok := resource.Body.(*dnsmessage.TXTResource)
		if !ok {
			continue
		}
		entry := parseTxt(kind, []byte(strings.Join(txt.TXT, "")))
		if entry.err == nil {
			return entry, nil
		}
		result = entry.err
	}
	return txtEntry{}, result
}

func (a *Authenticator) lookupSpf(ctx context.Context, name string) (*spfRecord, error) {
	entry, err := a.lookupTxt(ctx, name, txtSpf)
	return entry.spf, err
}

func (a *Authenticator) lookupDomainKey(ctx context.Context, name string) (*domainKey, error) {
	entry, err := a.lookupTxt(ctx, name, txtDomainKey)
	return entry.key, err
}

func (a *Authenticator) lookupDmarc(ctx context.Context, name string) (*dmarcRecord, error) {
	entry, err := a.lookupTxt(ctx, name, txtDmarc)
	return entry.dmarc, err
}

func (a *Authenticator) lookupMx(ctx context.Context, name string) ([]mxRecord, error) {
	key := toFqdn(name)
	if records, ok := a.answers.mx[key]; ok {
		return records, nil
	}
	resources, err := a.resolver.query(ctx, key, dnsmessage.TypeMX)
	if err != nil {
		return nil, err
	}
	var records []mxRecord
	for _, resource := range resources {
		mx, ok := resource.Body.(*dnsmessage.MXResource)
		if !ok {
			continue
		}
		exchange := lowerString(mx.MX.String())
		if i := slices.IndexFunc(records, func(r mxRecord) bool { return r.preference == mx.Pref }); i >= 0 {
			records[i].exchanges = append(records[i].exchanges, exchange)
		} else {
			records = append(records, mxRecord{exchanges: []string{exchange}, preference: mx.Pref})
		}
	}
	slices.SortFunc(records, func(x, y mxRecord) int { return int(x.preference) - int(y.preference) })
	return records, nil
}

func (a *Authenticator) lookupIP4(ctx context.Context, name string) ([]netip.Addr, error) {
	key := toFqdn(name)
	if addrs, ok := a.answers.ipv4[key]; ok {
		return addrs, nil
	}
	return a.resolver.addrs(ctx, key, dnsmessage.TypeA)
}

func (a *Authenticator) lookupIP6(ctx context.Context, name string) ([]netip.Addr, error) {
	key := toFqdn(name)
	if addrs, ok := a.answers.ipv6[key]; ok {
		return addrs, nil
	}
	return a.resolver.addrs(ctx, key, dnsmessage.TypeAAAA)
}

// lookupPtr returns the PTR names of ip, lowercase with their trailing dot.
func (a *Authenticator) lookupPtr(ctx context.Context, ip netip.Addr) ([]string, error) {
	resources, err := a.resolver.query(ctx, reverseName(ip), dnsmessage.TypePTR)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, resource := range resources {
		if ptr, ok := resource.Body.(*dnsmessage.PTRResource); ok && ptr.PTR.String() != "." {
			names = append(names, lowerString(ptr.PTR.String()))
		}
	}
	return names, nil
}

// exists is the SPF `exists:` lookup: a name with a table entry exists; otherwise A, then AAAA.
func (a *Authenticator) exists(ctx context.Context, name string) (bool, error) {
	key := toFqdn(name)
	if _, ok := a.answers.ipv4[key]; ok {
		return true, nil
	}
	if _, ok := a.answers.ipv6[key]; ok {
		return true, nil
	}
	addrs, err := a.resolver.addrs(ctx, key, dnsmessage.TypeA)
	if err == nil && len(addrs) > 0 {
		return true, nil
	}
	addrs, err = a.resolver.addrs(ctx, key, dnsmessage.TypeAAAA)
	switch {
	case err == nil:
		return len(addrs) > 0, nil
	case errKind(err).isNotFound():
		return false, nil
	}
	return false, err
}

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

// ---------------------------------------------------------------- the network resolver

// dnsResolver sends queries to recursive name servers (none for StaticDns: every query then fails at once).
type dnsResolver struct {
	servers  []string
	timeout  time.Duration
	attempts int
	// noEDNS sends plain queries with a 512-byte reply limit: hickory's System mode does unless resolv.conf has
	// `options edns0`.
	noEDNS bool
}

func (r *dnsResolver) addrs(ctx context.Context, name string, qtype dnsmessage.Type) ([]netip.Addr, error) {
	resources, err := r.query(ctx, name, qtype)
	if err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	for _, resource := range resources {
		switch body := resource.Body.(type) {
		case *dnsmessage.AResource:
			addrs = append(addrs, netip.AddrFrom4(body.A))
		case *dnsmessage.AAAAResource:
			addrs = append(addrs, netip.AddrFrom16(body.AAAA))
		}
	}
	return addrs, nil
}

// query returns the answers of type qtype for name (a lowercase FQDN), following CNAMEs.
func (r *dnsResolver) query(ctx context.Context, name string, qtype dnsmessage.Type) ([]dnsmessage.Resource, error) {
	if answers, err, ok := specialUseAnswer(name, qtype); ok {
		return answers, err
	}
	wire, ok := wireName(name)
	if !ok {
		return nil, maErrParse
	}
	if len(r.servers) == 0 {
		return nil, maErrDNSResolver
	}
	for range 8 {
		msg, err := r.exchange(ctx, wire, qtype)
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
			return nil, maErrDNSNXDomain
		case cname != nil:
			wire = *cname
		default:
			return nil, maErrDNSNoData
		}
	}
	return nil, maErrDNSResolver
}

// exchange asks each server in turn (UDP, then TCP when the answer is truncated) until one answers NOERROR or
// NXDOMAIN.
func (r *dnsResolver) exchange(ctx context.Context, name dnsmessage.Name, qtype dnsmessage.Type) (*dnsmessage.Message, error) {
	question := dnsmessage.Question{Name: name, Type: qtype, Class: dnsmessage.ClassINET}
	for range max(r.attempts, 1) {
		for _, server := range r.servers {
			if ctx.Err() != nil {
				return nil, maErrDNSResolver
			}
			msg, err := r.exchangeWith(ctx, server, question)
			if err != nil {
				continue
			}
			if msg.RCode == dnsmessage.RCodeSuccess || msg.RCode == dnsmessage.RCodeNameError {
				return msg, nil
			}
		}
	}
	return nil, maErrDNSResolver
}

func (r *dnsResolver) exchangeWith(ctx context.Context, server string, question dnsmessage.Question) (*dnsmessage.Message, error) {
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
	if !r.noEDNS {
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
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	msg, err := exchangeUDP(ctx, server, packet, payload, id, question)
	if err == nil && msg.Truncated {
		msg, err = exchangeTCP(ctx, server, packet, id, question)
	}
	return msg, err
}

func exchangeUDP(ctx context.Context, server string, packet []byte, payload int, id uint16, question dnsmessage.Question) (*dnsmessage.Message, error) {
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
	// Like hickory, read into a buffer of the advertised size: a server that ignores it and sends a larger datagram
	// without the TC bit gets its reply cut, which then fails to decode.
	buf := make([]byte, payload)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		// Replies with another ID are ignored (spoofing screen); a reply with our ID must decode.
		if n < 2 || binary.BigEndian.Uint16(buf[:2]) != id {
			continue
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(buf[:n]); err != nil {
			return nil, err
		}
		if reply, ok := parseReply(buf[:n], id, question); ok {
			return reply, nil
		}
	}
}

const (
	// ednsPayload is the UDP payload size the client advertises with EDNS (hickory's default).
	ednsPayload = 1232
	// plainPayload is the UDP reply limit without EDNS (RFC 1035).
	plainPayload = 512
)

func exchangeTCP(ctx context.Context, server string, packet []byte, id uint16, question dnsmessage.Question) (*dnsmessage.Message, error) {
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
		return nil, errors.New("dns: mismatched reply")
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

// wireName converts a lookup name to its DNS form (IDNA for non-ASCII labels). It rejects what hickory's
// `Name::from_str_relaxed` rejects: empty labels, labels over 63 bytes, names over 255 bytes, spaces and control
// characters.
func wireName(name string) (dnsmessage.Name, bool) {
	if name != "." {
		trimmed := strings.TrimSuffix(name, ".")
		labels := strings.Split(trimmed, ".")
		for i, label := range labels {
			if label == "" {
				return dnsmessage.Name{}, false
			}
			for _, ch := range label {
				if ch <= ' ' || ch == 0x7f || ch >= 0x80 && ch <= 0x9f {
					return dnsmessage.Name{}, false
				}
			}
			if !isASCIIString(label) {
				ascii, err := idna.Lookup.ToASCII(label)
				if err != nil {
					return dnsmessage.Name{}, false
				}
				labels[i] = ascii
			}
			if len(labels[i]) > 63 {
				return dnsmessage.Name{}, false
			}
		}
		name = strings.Join(labels, ".") + "."
	}
	wire, err := dnsmessage.NewName(name)
	return wire, err == nil
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// specialUseAnswer applies the RFC 6761 names hickory answers itself: `localhost.` is the loopback address,
// `invalid.` and `onion.` do not exist. It runs after the answer table, so StaticDns entries still win.
func specialUseAnswer(name string, qtype dnsmessage.Type) ([]dnsmessage.Resource, error, bool) {
	switch {
	case inZone(name, "localhost.") || inZone(name, "127.in-addr.arpa.") ||
		name == "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.":
		header := dnsmessage.ResourceHeader{Type: qtype, Class: dnsmessage.ClassINET}
		switch qtype {
		case dnsmessage.TypeA:
			return []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}}}}, nil, true
		case dnsmessage.TypeAAAA:
			return []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AAAAResource{AAAA: netip.IPv6Loopback().As16()}}}, nil, true
		case dnsmessage.TypePTR:
			return []dnsmessage.Resource{{Header: header, Body: &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("localhost.")}}}, nil, true
		}
		return nil, maErrDNSNoData, true
	case inZone(name, "invalid.") || inZone(name, "onion."):
		return nil, maErrDNSNXDomain, true
	}
	return nil, nil, false
}

func inZone(name, zone string) bool {
	return name == zone || strings.HasSuffix(name, "."+zone)
}

// systemResolver reads the name servers, `timeout` and `attempts` of /etc/resolv.conf.
func systemResolver() (*dnsResolver, error) {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil, err
	}
	resolver := &dnsResolver{timeout: 5 * time.Second, attempts: 2, noEDNS: true}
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
