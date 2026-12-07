package config

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// The call settings from ORBIT_CALLS_* (InstanceConfig.Calls). Without them, the root user saves them in Admin.
const (
	callsEnabled          = "ORBIT_CALLS_ENABLED"
	callsP2PLimit         = "ORBIT_CALLS_P2P_LIMIT"
	callsTurn             = "ORBIT_CALLS_TURN"
	callsTurnURLs         = "ORBIT_CALLS_TURN_URLS"
	callsTurnSecret       = "ORBIT_CALLS_TURN_SECRET"
	callsPublicIP         = "ORBIT_CALLS_PUBLIC_IP"
	callsTurnPort         = "ORBIT_CALLS_TURN_PORT"
	callsTurnRelayPorts   = "ORBIT_CALLS_TURN_RELAY_PORTS"
	callsTurnAllowPrivate = "ORBIT_CALLS_TURN_ALLOW_PRIVATE"
	callsRoute            = "ORBIT_CALLS_ROUTE"
	callsMaxPeople        = "ORBIT_CALLS_MAX_PEOPLE"
	callsSfuPort          = "ORBIT_CALLS_SFU_PORT"
	callsSfu              = "ORBIT_CALLS_SFU"
)

var callsKeys = []string{callsEnabled, callsSfu, callsRoute, callsMaxPeople, callsSfuPort, callsP2PLimit, callsTurn,
	callsTurnURLs, callsTurnSecret, callsPublicIP, callsTurnPort, callsTurnRelayPorts, callsTurnAllowPrivate}

// TurnMode is where a call's media goes when a direct path between two devices fails.
type TurnMode string

const (
	// TurnBuiltin is Orbit's own TURN server.
	TurnBuiltin TurnMode = "builtin"
	// TurnExternal is a TURN server of the operator (coturn style shared secret).
	TurnExternal TurnMode = "external"
	// TurnOff: calls only work where the devices reach each other (a LAN).
	TurnOff TurnMode = "off"
)

// ParseTurnMode reads a lower-case mode.
func ParseTurnMode(value string) (TurnMode, bool) {
	switch mode := TurnMode(value); mode {
	case TurnBuiltin, TurnExternal, TurnOff:
		return mode, true
	}
	return "", false
}

// CallRoute is how the media of calls travels.
type CallRoute string

const (
	// RouteP2P: devices send to each other; a call past the peer-to-peer limit moves to the SFU.
	RouteP2P CallRoute = "p2p"
	// RouteRelay: every call goes through Orbit's SFU, so devices never see each other's IP addresses.
	RouteRelay CallRoute = "relay"
)

// ParseCallRoute reads a lower-case route.
func ParseCallRoute(value string) (CallRoute, bool) {
	switch route := CallRoute(value); route {
	case RouteP2P, RouteRelay:
		return route, true
	}
	return "", false
}

// CallsConfig is the call settings from ORBIT_CALLS_*. nil keeps the value saved in Admin (or the default, for
// the ones that only the environment sets: the public IP and the ports).
type CallsConfig struct {
	Enabled *bool
	// 2–6 devices in a peer-to-peer call.
	P2PLimit *uint8
	TurnMode *TurnMode
	// turn:, turns: or stun: URLs of an external TURN server; nil when not set.
	TurnURLs   []string
	TurnSecret *Secret
	// The address devices reach this server at; found from the default route when not set.
	PublicIP *netip.Addr
	TurnPort *uint16
	// The UDP ports of TURN relays, first and last.
	RelayPorts *[2]uint16
	// Let TURN relay to private, loopback and link-local addresses (for an instance on a LAN).
	AllowPrivate *bool
	Route        *CallRoute
	// 2–100 devices in a call through the SFU.
	MaxPeople *uint8
	// The UDP port of the SFU.
	SfuPort *uint16
	// false keeps every call peer to peer (no SFU, no UDP port), for a host that cannot open the port.
	Sfu *bool
}

func callsFromEnvironment(v envValues) (CallsConfig, error) {
	var config CallsConfig
	var err error
	port := func(key, text string) (uint16, error) {
		port, ok := parseUint[uint16](strings.TrimSpace(text))
		if !ok || port == 0 {
			return 0, invalid(key, "must be a port from 1 to 65535")
		}
		return port, nil
	}
	ranged := func(key string, min, max uint16, detail string) (*uint8, error) {
		value, ok := v.policy(key)
		if !ok {
			return nil, nil
		}
		number, ok := parseUint[uint16](value)
		if !ok || number < min || number > max {
			return nil, invalid(key, detail)
		}
		small := uint8(number)
		return &small, nil
	}
	if config.Enabled, err = v.flag(callsEnabled); err != nil {
		return config, err
	}
	if config.P2PLimit, err = ranged(callsP2PLimit, 2, 6, "must be a number from 2 to 6"); err != nil {
		return config, err
	}
	if value, ok := v.policy(callsTurn); ok {
		mode, ok := ParseTurnMode(asciiLower(value))
		if !ok {
			return config, invalid(callsTurn, "must be builtin, external or off")
		}
		config.TurnMode = &mode
	}
	if value, ok := v.text(callsTurnURLs); ok {
		var urls []string
		valid := true
		for _, url := range strings.Split(value, ",") {
			if url = strings.TrimSpace(url); url != "" {
				urls = append(urls, url)
				valid = valid && ValidIceURL(url)
			}
		}
		if len(urls) == 0 || !valid {
			return config, invalid(callsTurnURLs, "must be turn:, turns: or stun: URLs separated by commas")
		}
		config.TurnURLs = urls
	}
	secret, set, err := v.secret(callsTurnSecret)
	if err != nil {
		return config, err
	}
	if set {
		value := Secret(secret)
		config.TurnSecret = &value
	}
	if value, ok := v.policy(callsPublicIP); ok {
		ip, err := netip.ParseAddr(value)
		if err != nil || ip.Zone() != "" {
			return config, invalid(callsPublicIP, "must be an IPv4 or IPv6 address")
		}
		config.PublicIP = &ip
	}
	if value, ok := v.policy(callsTurnPort); ok {
		p, err := port(callsTurnPort, value)
		if err != nil {
			return config, err
		}
		config.TurnPort = &p
	}
	if value, ok := v.policy(callsTurnRelayPorts); ok {
		wrong := invalid(callsTurnRelayPorts, "must be a range such as 49160-49359")
		first, last, found := strings.Cut(value, "-")
		if !found {
			return config, wrong
		}
		a, errA := port(callsTurnRelayPorts, first)
		b, errB := port(callsTurnRelayPorts, last)
		if errA != nil || errB != nil || a > b {
			return config, wrong
		}
		config.RelayPorts = &[2]uint16{a, b}
	}
	if config.AllowPrivate, err = v.flag(callsTurnAllowPrivate); err != nil {
		return config, err
	}
	if value, ok := v.policy(callsRoute); ok {
		route, ok := ParseCallRoute(asciiLower(value))
		if !ok {
			return config, invalid(callsRoute, "must be p2p or relay")
		}
		config.Route = &route
	}
	if config.MaxPeople, err = ranged(callsMaxPeople, 2, 100, "must be a number from 2 to 100"); err != nil {
		return config, err
	}
	if value, ok := v.policy(callsSfuPort); ok {
		p, err := port(callsSfuPort, value)
		if err != nil {
			return config, err
		}
		config.SfuPort = &p
	}
	if config.Sfu, err = v.flag(callsSfu); err != nil {
		return config, err
	}
	if config.TurnMode != nil && *config.TurnMode == TurnExternal && (config.TurnURLs == nil || config.TurnSecret == nil) {
		return config, invalid(callsTurnURLs, "and ORBIT_CALLS_TURN_SECRET are required with ORBIT_CALLS_TURN=external")
	}
	return config, nil
}

// ValidIceURL is a turn:, turns: or stun: URL, as WebRTC takes it (turn:host:port?transport=udp).
func ValidIceURL(url string) bool {
	for _, scheme := range []string{"turn:", "turns:", "stun:"} {
		if rest, ok := strings.CutPrefix(url, scheme); ok {
			return rest != "" && !strings.ContainsFunc(rest, isUnicodeSpace)
		}
	}
	return false
}

// isUnicodeSpace is Rust's char::is_whitespace.
func isUnicodeSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// redactedLines adds the call variables to RedactedLines.
func (c CallsConfig) redactedLines(push func(key, value string)) {
	if c.Enabled != nil {
		push(callsEnabled, strconv.FormatBool(*c.Enabled))
	}
	if c.P2PLimit != nil {
		push(callsP2PLimit, strconv.Itoa(int(*c.P2PLimit)))
	}
	if c.TurnMode != nil {
		push(callsTurn, string(*c.TurnMode))
	}
	if c.TurnURLs != nil {
		push(callsTurnURLs, strings.Join(c.TurnURLs, ","))
	}
	if c.TurnSecret != nil {
		push(callsTurnSecret, "[REDACTED]")
	}
	if c.PublicIP != nil {
		push(callsPublicIP, c.PublicIP.String())
	}
	if c.TurnPort != nil {
		push(callsTurnPort, strconv.Itoa(int(*c.TurnPort)))
	}
	if c.RelayPorts != nil {
		push(callsTurnRelayPorts, strconv.Itoa(int(c.RelayPorts[0]))+"-"+strconv.Itoa(int(c.RelayPorts[1])))
	}
	if c.AllowPrivate != nil {
		push(callsTurnAllowPrivate, strconv.FormatBool(*c.AllowPrivate))
	}
	if c.Route != nil {
		push(callsRoute, string(*c.Route))
	}
	if c.MaxPeople != nil {
		push(callsMaxPeople, strconv.Itoa(int(*c.MaxPeople)))
	}
	if c.SfuPort != nil {
		push(callsSfuPort, strconv.Itoa(int(*c.SfuPort)))
	}
	if c.Sfu != nil {
		push(callsSfu, strconv.FormatBool(*c.Sfu))
	}
}

// UnmarshalJSON refuses a mode that is not builtin, external or off (a bad request body).
func (m *TurnMode) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	mode, ok := ParseTurnMode(text)
	if !ok {
		return fmt.Errorf("unknown variant `%s`, expected one of `builtin`, `external`, `off`", text)
	}
	*m = mode
	return nil
}

// UnmarshalJSON refuses a route that is not p2p or relay (a bad request body).
func (r *CallRoute) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	route, ok := ParseCallRoute(text)
	if !ok {
		return fmt.Errorf("unknown variant `%s`, expected `p2p` or `relay`", text)
	}
	*r = route
	return nil
}
