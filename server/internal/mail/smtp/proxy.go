package smtp

// The client address behind a TCP proxy: PROXY protocol v2 (binary only) and the Docker bridge check (spec §4.5).
//
// The listener calls ReadProxyV2 only for peers in ORBIT_MAIL_PROXY_CIDRS; it never guesses whether a header is
// present. Format: <https://www.haproxy.org/download/3.1/doc/proxy-protocol.txt> §2.2.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"time"
)

var proxySignature = []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A}

const (
	proxyCmdLocal = 0x0
	proxyCmdProxy = 0x1
	tlvCrc32c     = 0x03
)

// DockerDefaultGateway is the gateway of Docker's default bridge network (`docker0`).
var DockerDefaultGateway = netip.AddrFrom4([4]byte{172, 17, 0, 1})

// ProxyErrorKind is the variant of a ProxyError.
type ProxyErrorKind uint8

// The ProxyError variants.
const (
	ProxyTimeout ProxyErrorKind = iota
	ProxyIo
	ProxySignature
	ProxyVersion
	ProxyCommand
	ProxyFamily
	ProxyTruncated
	ProxyChecksum
)

// ProxyError is why a PROXY v2 header was refused. Value is the version, command or family byte; Err the I/O error.
type ProxyError struct {
	Kind  ProxyErrorKind
	Value uint8
	Err   error
}

func (e *ProxyError) Error() string {
	switch e.Kind {
	case ProxyTimeout:
		return "no PROXY v2 header before the timeout"
	case ProxyIo:
		return "connection error while reading the PROXY header: " + ioErrorText(e.Err)
	case ProxySignature:
		return "not a PROXY v2 header"
	case ProxyVersion:
		return fmt.Sprintf("unsupported PROXY protocol version %d", e.Value)
	case ProxyCommand:
		return fmt.Sprintf("unknown PROXY command %d", e.Value)
	case ProxyFamily:
		return fmt.Sprintf("unknown PROXY address family or protocol 0x%02x", e.Value)
	case ProxyTruncated:
		return "PROXY header shorter than its addresses or TLVs"
	}
	return "PROXY header CRC32C mismatch"
}

func (e *ProxyError) Unwrap() error { return e.Err }

// ioErrorText is the text that Orbit 0.5.1 gave for a short stream; other errors keep Go's text.
func ioErrorText(err error) string {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "early eof"
	}
	return err.Error()
}

// ReadProxyV2 reads exactly one PROXY v2 header (16 bytes plus its length) from r, waiting at most timeout for all
// of it when r has a read deadline (a net.Conn), and returns the client's address. LOCAL (a proxy health check),
// UNSPEC and UNIX sockets return the zero AddrPort (not IsValid): the caller keeps the socket's peer address. Bytes
// after the header stay in r.
func ReadProxyV2(r io.Reader, timeout time.Duration) (netip.AddrPort, error) {
	if d, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = d.SetReadDeadline(time.Now().Add(timeout))
		defer func() { _ = d.SetReadDeadline(time.Time{}) }()
	}
	addr, err := readProxyHeader(r)
	var pe *ProxyError
	if errors.As(err, &pe) && pe.Kind == ProxyIo && errors.Is(pe.Err, os.ErrDeadlineExceeded) {
		return netip.AddrPort{}, &ProxyError{Kind: ProxyTimeout}
	}
	return addr, err
}

func readProxyHeader(r io.Reader) (netip.AddrPort, error) {
	var fixed [16]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return netip.AddrPort{}, &ProxyError{Kind: ProxyIo, Err: err}
	}
	if !bytes.Equal(fixed[:12], proxySignature) {
		return netip.AddrPort{}, &ProxyError{Kind: ProxySignature}
	}
	if version := fixed[12] >> 4; version != 2 {
		return netip.AddrPort{}, &ProxyError{Kind: ProxyVersion, Value: version}
	}
	command := fixed[12] & 0x0F
	if command != proxyCmdLocal && command != proxyCmdProxy {
		return netip.AddrPort{}, &ProxyError{Kind: ProxyCommand, Value: command}
	}
	family := fixed[13]
	var addressLen int
	switch family {
	case 0x00:
		addressLen = 0
	case 0x11, 0x12:
		addressLen = 12
	case 0x21, 0x22:
		addressLen = 36
	case 0x31, 0x32:
		addressLen = 216
	default:
		return netip.AddrPort{}, &ProxyError{Kind: ProxyFamily, Value: family}
	}
	body := make([]byte, binary.BigEndian.Uint16(fixed[14:]))
	if _, err := io.ReadFull(r, body); err != nil {
		return netip.AddrPort{}, &ProxyError{Kind: ProxyIo, Err: err}
	}

	if command == proxyCmdLocal {
		// The spec says to skip the block of a LOCAL header without parsing it.
		return netip.AddrPort{}, nil
	}
	if len(body) < addressLen {
		return netip.AddrPort{}, &ProxyError{Kind: ProxyTruncated}
	}
	if err := checkTlvs(fixed[:], body, addressLen); err != nil {
		return netip.AddrPort{}, err
	}

	switch family {
	case 0x11:
		ip := netip.AddrFrom4([4]byte(body[:4]))
		return netip.AddrPortFrom(ip, binary.BigEndian.Uint16(body[8:])), nil
	case 0x21:
		ip := netip.AddrFrom16([16]byte(body[:16]))
		return netip.AddrPortFrom(ip, binary.BigEndian.Uint16(body[32:])), nil
	}
	// UNSPEC, UDP and UNIX: the spec's fallback is the real connection endpoints.
	return netip.AddrPort{}, nil
}

// checkTlvs walks the TLVs after the address block; a CRC32C TLV must match the whole header (spec §2.2.5).
func checkTlvs(fixed, body []byte, addressLen int) error {
	at := addressLen
	for at < len(body) {
		if at+3 > len(body) {
			return &ProxyError{Kind: ProxyTruncated}
		}
		kind := body[at]
		value := at + 3
		end := value + int(binary.BigEndian.Uint16(body[at+1:]))
		if end > len(body) {
			return &ProxyError{Kind: ProxyTruncated}
		}
		if kind == tlvCrc32c {
			if end-value != 4 {
				return &ProxyError{Kind: ProxyTruncated}
			}
			crc := crc32cUpdate(^uint32(0), fixed)
			crc = crc32cUpdate(crc, body[:value])
			crc = crc32cUpdate(crc, []byte{0, 0, 0, 0})
			crc = crc32cUpdate(crc, body[end:])
			if ^crc != binary.BigEndian.Uint32(body[value:end]) {
				return &ProxyError{Kind: ProxyChecksum}
			}
		}
		at = end
	}
	return nil
}

// crc32cUpdate is CRC-32C (Castagnoli, reflected polynomial 0x82F63B78), bitwise like the code of Orbit 0.5.1.
func crc32cUpdate(crc uint32, b []byte) uint32 {
	for _, c := range b {
		crc ^= uint32(c)
		for range 8 {
			crc = crc>>1 ^ 0x82F63B78&-(crc&1)
		}
	}
	return crc
}

// IsDockerBridge reports whether ip is a Docker bridge gateway: the default 172.17.0.1, or one of extraGateways
// (Compose network gateways the server found). Connections from such an address went through Docker's userland
// proxy, so the real client address is lost; the listener warns about it. IPv4-mapped IPv6 addresses compare as
// IPv4.
func IsDockerBridge(ip netip.Addr, extraGateways []netip.Addr) bool {
	ip = canonical(ip)
	if ip == DockerDefaultGateway {
		return true
	}
	for _, gw := range extraGateways {
		if canonical(gw) == ip {
			return true
		}
	}
	return false
}

// canonical is the canonical form of an address: an IPv4-mapped IPv6 address becomes IPv4 (zones are dropped).
func canonical(ip netip.Addr) netip.Addr { return ip.Unmap().WithZone("") }
