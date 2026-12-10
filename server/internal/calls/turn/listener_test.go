package turn_test

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	pionturn "github.com/pion/turn/v5"

	"github.com/coollabsio/orbit/server/internal/calls"
	"github.com/coollabsio/orbit/server/internal/calls/turn"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

var testSecret = [32]byte{3}

func loopback() netip.Addr { return netip.MustParseAddr("127.0.0.1") }

// freePorts is a range of n UDP ports on loopback that nothing uses now.
func freePorts(t *testing.T, n int) [2]uint16 {
	t.Helper()
	for range 50 {
		probe, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		first := probe.LocalAddr().(*net.UDPAddr).Port
		probe.Close()
		if first+n > 65535 {
			continue
		}
		var held []net.PacketConn
		ok := true
		for port := first; port < first+n; port++ {
			conn, err := net.ListenPacket("udp4", net.JoinHostPort("0.0.0.0", itoa(port)))
			if err != nil {
				ok = false
				break
			}
			held = append(held, conn)
		}
		for _, conn := range held {
			conn.Close()
		}
		if ok {
			return [2]uint16{uint16(first), uint16(first + n - 1)}
		}
	}
	t.Fatal("no free port range")
	return [2]uint16{}
}

func itoa(n int) string { return strconv.Itoa(n) }

func listen(t *testing.T, options turn.Options) *turn.Listener {
	t.Helper()
	if options.PublicIP == (netip.Addr{}) {
		options.PublicIP = loopback()
	}
	if options.RelayPorts == ([2]uint16{}) {
		options.RelayPorts = freePorts(t, 8)
	}
	options.Secret = testSecret
	listener, err := turn.Listen(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// client is a TURN client of listener on loopback with these credentials.
func client(t *testing.T, listener *turn.Listener, username, password string) *pionturn.Client {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := "127.0.0.1:" + itoa(listener.Addr().(*net.UDPAddr).Port)
	c, err := pionturn.NewClient(&pionturn.ClientConfig{
		STUNServerAddr: server, TURNServerAddr: server, Conn: conn, Username: username, Password: password,
		Realm: "orbit", RTO: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); conn.Close() })
	return c
}

func credentials(t *testing.T, nowUnix, ttl uint64) (string, string) {
	t.Helper()
	return calls.TurnCredentials(testSecret[:], id.New(), nowUnix, ttl)
}

func now() uint64 { return uint64(time.Now().Unix()) }

func TestTurnAcceptsOrbitCredentials(t *testing.T) {
	listener := listen(t, turn.Options{AllowPrivate: true})
	username, password := credentials(t, now(), 60)
	relay, err := client(t, listener, username, password).Allocate()
	if err != nil {
		t.Fatalf("Orbit's credentials: %v", err)
	}
	relay.Close()
	// coturn's REST format, as any TURN REST client makes it.
	username, password, err = pionturn.GenerateLongTermTURNRESTCredentials(string(testSecret[:]), "someone", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	relay, err = client(t, listener, username, password).Allocate()
	if err != nil {
		t.Fatalf("REST credentials: %v", err)
	}
	relay.Close()
}

func TestTurnRefusesExpiredAndForeignUsernames(t *testing.T) {
	listener := listen(t, turn.Options{AllowPrivate: true})
	expired, expiredPassword := credentials(t, now()-120, 60)
	good, _ := credentials(t, now(), 60)
	other := [32]byte{4}
	foreign, foreignPassword := calls.TurnCredentials(other[:], id.New(), now(), 60)
	for name, pair := range map[string][2]string{
		"expired":        {expired, expiredPassword},
		"wrong password": {good, "nope"},
		"other secret":   {foreign, foreignPassword},
		"no expiry":      {"nobody", "nope"},
		"bare expiry":    {"99999999999", "nope"},
	} {
		if relay, err := client(t, listener, pair[0], pair[1]).Allocate(); err == nil {
			relay.Close()
			t.Errorf("%s: allocated", name)
		}
	}
}

// received is what conn gets within wait; nil when nothing came.
func received(conn net.PacketConn, wait time.Duration) ([]byte, net.Addr) {
	buf := make([]byte, 1500)
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	n, from, err := conn.ReadFrom(buf)
	if err != nil {
		return nil, nil
	}
	return buf[:n], from
}

func TestRelayRefusesPrivatePeers(t *testing.T) {
	sfu, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sfu.Close()
	peer, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	sfuPort := uint16(sfu.LocalAddr().(*net.UDPAddr).Port)
	listener := listen(t, turn.Options{SfuPort: sfuPort})
	username, password := credentials(t, now(), 60)
	relay, err := client(t, listener, username, password).Allocate()
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	// The SFU port of this server's own address passes, both ways.
	if _, err := relay.WriteTo([]byte("to sfu"), sfu.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	got, from := received(sfu, 2*time.Second)
	if string(got) != "to sfu" {
		t.Fatalf("the SFU got %q", got)
	}
	if _, err := sfu.WriteTo([]byte("from sfu"), from); err != nil {
		t.Fatal(err)
	}
	if got, _ := received(relay, 2*time.Second); string(got) != "from sfu" {
		t.Fatalf("the relay read %q from the SFU", got)
	}
	// Another port of a private address does not, either way.
	if _, err := relay.WriteTo([]byte("to peer"), peer.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if got, _ := received(peer, 300*time.Millisecond); got != nil {
		t.Fatalf("a private peer got %q", got)
	}
	if _, err := peer.WriteTo([]byte("from peer"), from); err != nil {
		t.Fatal(err)
	}
	if got, _ := received(relay, 300*time.Millisecond); got != nil {
		t.Fatalf("the relay read %q from a private peer", got)
	}
	// 10.0.0.1 is dropped as a lost packet would be: the relay stays usable.
	if _, err := relay.WriteTo([]byte("to lan"), &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 9}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.WriteTo([]byte("again"), sfu.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if got, _ := received(sfu, 2*time.Second); string(got) != "again" {
		t.Fatalf("the SFU got %q after the dropped packet", got)
	}
}

func TestRelayPortsStayInRange(t *testing.T) {
	ports := freePorts(t, 3)
	listener := listen(t, turn.Options{AllowPrivate: true, RelayPorts: ports})
	seen := map[int]bool{}
	for range 3 {
		username, password := credentials(t, now(), 60)
		relay, err := client(t, listener, username, password).Allocate()
		if err != nil {
			t.Fatal(err)
		}
		defer relay.Close()
		port := relay.LocalAddr().(*net.UDPAddr).Port
		if port < int(ports[0]) || port > int(ports[1]) || seen[port] {
			t.Fatalf("relay port %d, range %v, seen %v", port, ports, seen)
		}
		seen[port] = true
	}
	// Every port of the range is taken.
	username, password := credentials(t, now(), 60)
	if relay, err := client(t, listener, username, password).Allocate(); err == nil {
		relay.Close()
		t.Fatal("allocated past the range")
	}
}

func TestListenRefusesATakenPort(t *testing.T) {
	taken, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	_, err = turn.Listen(turn.Options{PublicIP: loopback(), Port: uint16(taken.LocalAddr().(*net.UDPAddr).Port),
		RelayPorts: [2]uint16{50000, 50010}, Secret: testSecret})
	if err == nil || errors.Is(err, net.ErrClosed) {
		t.Fatalf("listen on a taken port: %v", err)
	}
}

// receives is whether conn reads want within 2 s (an earlier packet, such as one that came before a permission, may
// come first).
func receives(conn net.PacketConn, want string) bool {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := received(conn, time.Until(deadline)); string(got) == want {
			return true
		}
	}
	return false
}

func TestRelaysReachEachOtherButNotAClosedRelay(t *testing.T) {
	listener := listen(t, turn.Options{})
	allocate := func() net.PacketConn {
		username, password := credentials(t, now(), 60)
		relay, err := client(t, listener, username, password).Allocate()
		if err != nil {
			t.Fatal(err)
		}
		return relay
	}
	a, b := allocate(), allocate()
	defer a.Close()
	// Each relay lets the other's address in (a permission), then they talk relay to relay, both ways.
	if _, err := b.WriteTo([]byte("hello a"), a.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteTo([]byte("hello b"), b.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if !receives(b, "hello b") {
		t.Fatal("b read nothing from a")
	}
	if _, err := b.WriteTo([]byte("again a"), a.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if !receives(a, "again a") {
		t.Fatal("a read nothing from b")
	}
	// Once b's relay is gone, its port is this server's like any other.
	port := b.LocalAddr().(*net.UDPAddr).Port
	b.Close()
	var other net.PacketConn
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, err := net.ListenPacket("udp4", "127.0.0.1:"+itoa(port))
		if err == nil {
			other = conn
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("b's port stays taken: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer other.Close()
	if _, err := a.WriteTo([]byte("to a closed relay"), other.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if got, _ := received(other, 300*time.Millisecond); got != nil {
		t.Fatalf("a service on a closed relay's port got %q", got)
	}
}
