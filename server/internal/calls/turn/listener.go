package turn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // coturn's REST credentials are HMAC-SHA1.
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	pionturn "github.com/pion/turn/v5"
)

// realm is the TURN realm of the built-in server.
const realm = "orbit"

// Options configure the built-in TURN server.
type Options struct {
	// The address devices reach this server at; relays report it, and never relay to it but on SfuPort.
	PublicIP netip.Addr
	// The UDP port of the TURN listener (0: any, for tests).
	Port uint16
	// The first and the last port of the relays.
	RelayPorts [2]uint16
	// Relays may reach private addresses and this server (an instance on a LAN).
	AllowPrivate bool
	// The port of this server's SFU, which relays may reach on PublicIP; 0 for none.
	SfuPort uint16
	// The built-in TURN secret (calls.BuiltinSecret).
	Secret [32]byte
}

// Listener is the running TURN server.
type Listener struct {
	conn   net.PacketConn
	server *pionturn.Server
}

// Listen binds UDP Port on every address of PublicIP's family and serves TURN on it until Close.
func Listen(o Options) (*Listener, error) {
	if !o.PublicIP.IsValid() {
		return nil, errors.New("no address for TURN relays: set ORBIT_CALLS_PUBLIC_IP")
	}
	if o.RelayPorts[0] == 0 || o.RelayPorts[1] < o.RelayPorts[0] {
		return nil, errors.New("TURN relay ports: no range")
	}
	public := o.PublicIP.Unmap()
	network := "udp6"
	if public.Is4() {
		network = "udp4"
	}
	conn, err := net.ListenPacket(network, ListenAddress(public, o.Port).String())
	if err != nil {
		return nil, err
	}
	server, err := pionturn.NewServer(pionturn.ServerConfig{
		Realm:       realm,
		AuthHandler: restAuth(o.Secret),
		PacketConnConfigs: []pionturn.PacketConnConfig{{
			PacketConn: conn,
			RelayAddressGenerator: &relays{
				public: public, first: o.RelayPorts[0], last: o.RelayPorts[1], allowPrivate: o.AllowPrivate,
				sfuPort: o.SfuPort, open: map[uint16]bool{},
			},
		}},
	})
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &Listener{conn: conn, server: server}, nil
}

// Addr is the address the listener is bound to.
func (l *Listener) Addr() net.Addr { return l.conn.LocalAddr() }

// Close stops the server and its relays.
func (l *Listener) Close() error { return l.server.Close() }

// password is the coturn REST password of username: base64(HMAC-SHA1(secret, username)) (calls.Password).
func password(secret []byte, username string) string {
	mac := hmac.New(sha1.New, secret)
	mac.Write([]byte(username))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// restAuth accepts the coturn REST credentials of secret ("{expiry}:{user}") until they expire.
func restAuth(secret [32]byte) pionturn.AuthHandler {
	return func(ra *pionturn.RequestAttributes) (string, []byte, bool) {
		expiryText, _, found := strings.Cut(ra.Username, ":")
		if !found {
			return "", nil, false
		}
		expiry, err := strconv.ParseUint(expiryText, 10, 64)
		if err != nil || expiry < uint64(time.Now().Unix()) {
			return "", nil, false
		}
		return ra.Username, pionturn.GenerateAuthKey(ra.Username, ra.Realm, password(secret[:], ra.Username)), true
	}
}

// relays makes relays in the configured port range, which drop traffic to and from private addresses.
type relays struct {
	public       netip.Addr
	first, last  uint16
	allowPrivate bool
	sfuPort      uint16

	mu sync.Mutex
	// The ports of the open relays.
	open map[uint16]bool
}

// reaches is whether a relay may send to and read from port of this server: the SFU's, or an open relay's.
func (r *relays) reaches(port uint16) bool {
	if r.sfuPort != 0 && port == r.sfuPort {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open[port]
}

func (r *relays) opened(port uint16) {
	r.mu.Lock()
	r.open[port] = true
	r.mu.Unlock()
}

func (r *relays) closed(port uint16) {
	r.mu.Lock()
	delete(r.open, port)
	r.mu.Unlock()
}

func (r *relays) Validate() error { return nil }

func (r *relays) AllocatePacketConn(conf pionturn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	if (conf.Network == "udp4") != r.public.Is4() {
		return nil, nil, errors.New("TURN relays: another address family")
	}
	unspecified := netip.IPv6Unspecified()
	if r.public.Is4() {
		unspecified = netip.IPv4Unspecified()
	}
	span := int64(r.last-r.first) + 1
	start, err := rand.Int(rand.Reader, big.NewInt(span))
	if err != nil {
		return nil, nil, err
	}
	// Every port of the range at most once, from a random place.
	for step := range span {
		port := r.first + uint16((start.Int64()+step)%span)
		conn, err := net.ListenPacket(conf.Network, netip.AddrPortFrom(unspecified, port).String())
		if err != nil {
			continue
		}
		relay := &net.UDPAddr{IP: r.public.AsSlice(), Port: int(port)}
		r.opened(port)
		return &publicOnly{PacketConn: conn, relays: r, port: port}, relay, nil
	}
	return nil, nil, errors.New("TURN relays: every port of the range is in use")
}

func (r *relays) AllocateListener(pionturn.AllocateListenerConfig) (net.Listener, net.Addr, error) {
	return nil, nil, errors.New("TURN relays: TCP is not served")
}

func (r *relays) AllocateConn(pionturn.AllocateConnConfig) (net.Conn, error) {
	return nil, errors.New("TURN relays: TCP is not served")
}

// publicOnly is a relay socket that neither sends to nor accepts from a private address or this server (but its
// SFU and its other relays).
type publicOnly struct {
	net.PacketConn
	relays *relays
	port   uint16
	once   sync.Once
}

func (p *publicOnly) refused(address net.Addr) bool {
	udp, ok := address.(*net.UDPAddr)
	if !ok {
		return true
	}
	return Refuses(udp.AddrPort(), p.relays.public, p.relays.reaches, p.relays.allowPrivate)
}

// Close closes the socket; its port is no longer an open relay's.
func (p *publicOnly) Close() error {
	p.once.Do(func() { p.relays.closed(p.port) })
	return p.PacketConn.Close()
}

func (p *publicOnly) ReadFrom(buf []byte) (int, net.Addr, error) {
	for {
		n, from, err := p.PacketConn.ReadFrom(buf)
		if err != nil || !p.refused(from) {
			return n, from, err
		}
	}
}

func (p *publicOnly) WriteTo(buf []byte, to net.Addr) (int, error) {
	if p.refused(to) {
		// Dropped, as a lost UDP packet would be.
		return len(buf), nil
	}
	return p.PacketConn.WriteTo(buf, to)
}
