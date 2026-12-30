package config

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func calls(t *testing.T, env map[string]string) CallsConfig {
	t.Helper()
	config, err := FromEnvironment(production(env))
	if err != nil {
		t.Fatal(err)
	}
	return config.Instance.Calls
}

func TestCallsVariablesParseAndCheckRanges(t *testing.T) {
	config := calls(t, map[string]string{
		"ORBIT_CALLS_ENABLED":            "false",
		"ORBIT_CALLS_P2P_LIMIT":          "3",
		"ORBIT_CALLS_TURN":               "external",
		"ORBIT_CALLS_TURN_URLS":          "turn:a.example:3478, turns:b.example:443",
		"ORBIT_CALLS_TURN_SECRET":        "shared",
		"ORBIT_CALLS_PUBLIC_IP":          "203.0.113.7",
		"ORBIT_CALLS_TURN_PORT":          "3479",
		"ORBIT_CALLS_TURN_RELAY_PORTS":   "50000-50100",
		"ORBIT_CALLS_TURN_ALLOW_PRIVATE": "true",
	})
	if config.Enabled == nil || *config.Enabled || *config.P2PLimit != 3 || *config.TurnMode != TurnExternal {
		t.Fatalf("%+v", config)
	}
	if !slices.Equal(config.TurnURLs, []string{"turn:a.example:3478", "turns:b.example:443"}) {
		t.Fatal(config.TurnURLs)
	}
	if config.TurnSecret == nil || config.TurnSecret.Expose() != "shared" {
		t.Fatal("secret")
	}
	if *config.PublicIP != netip.MustParseAddr("203.0.113.7") || *config.TurnPort != 3479 ||
		*config.RelayPorts != [2]uint16{50000, 50100} || !*config.AllowPrivate {
		t.Fatalf("%+v", config)
	}
	if got := calls(t, nil); !reflect.DeepEqual(got, CallsConfig{}) {
		t.Fatalf("no variables: %+v", got)
	}
	for _, c := range [][2]string{
		{"ORBIT_CALLS_P2P_LIMIT", "1"},
		{"ORBIT_CALLS_P2P_LIMIT", "7"},
		{"ORBIT_CALLS_TURN", "coturn"},
		{"ORBIT_CALLS_PUBLIC_IP", "nope"},
		{"ORBIT_CALLS_TURN_PORT", "0"},
		{"ORBIT_CALLS_TURN_RELAY_PORTS", "50100-50000"},
		{"ORBIT_CALLS_TURN_RELAY_PORTS", "50000"},
	} {
		if key := invalidKey(t, production(map[string]string{c[0]: c[1]})); key != c[0] {
			t.Errorf("%s=%s: got %s", c[0], c[1], key)
		}
	}
	_, err := FromEnvironment(production(map[string]string{"ORBIT_CALLS_TURN": "external"}))
	if err == nil || !strings.HasSuffix(err.Error(),
		"ORBIT_CALLS_TURN_URLS: and ORBIT_CALLS_TURN_SECRET are required with ORBIT_CALLS_TURN=external") {
		t.Fatal(err)
	}
	if !isInstanceKey("ORBIT_CALLS_TURN_SECRET_FILE") || !isInstanceKey("ORBIT_CALLS_SFU") {
		t.Fatal("instance keys")
	}
}

func TestCallsSfuVariablesParseAndCheckRanges(t *testing.T) {
	config := calls(t, map[string]string{
		"ORBIT_CALLS_ROUTE":      "relay",
		"ORBIT_CALLS_MAX_PEOPLE": "50",
		"ORBIT_CALLS_SFU_PORT":   "3500",
		"ORBIT_CALLS_SFU":        "false",
	})
	if *config.Sfu || *config.Route != RouteRelay || *config.MaxPeople != 50 || *config.SfuPort != 3500 {
		t.Fatalf("%+v", config)
	}
	for _, c := range [][2]string{
		{"ORBIT_CALLS_ROUTE", "mesh"},
		{"ORBIT_CALLS_MAX_PEOPLE", "1"},
		{"ORBIT_CALLS_MAX_PEOPLE", "101"},
		{"ORBIT_CALLS_SFU_PORT", "0"},
	} {
		if key := invalidKey(t, production(map[string]string{c[0]: c[1]})); key != c[0] {
			t.Errorf("%s=%s: got %s", c[0], c[1], key)
		}
	}
}

func TestCallsRedactedLines(t *testing.T) {
	config, err := FromEnvironment(production(map[string]string{"ORBIT_CALLS_TURN": "external",
		"ORBIT_CALLS_TURN_URLS": "turn:a.example:3478", "ORBIT_CALLS_TURN_SECRET": "shared",
		"ORBIT_CALLS_TURN_RELAY_PORTS": "50000-50100"}))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Join(config.Instance.RedactedLines(), "\n")
	for _, want := range []string{"ORBIT_CALLS_TURN=external", "ORBIT_CALLS_TURN_URLS=turn:a.example:3478",
		"ORBIT_CALLS_TURN_SECRET=[REDACTED]", "ORBIT_CALLS_TURN_RELAY_PORTS=50000-50100"} {
		if !strings.Contains(lines, want) {
			t.Errorf("missing %s in\n%s", want, lines)
		}
	}
	if strings.Contains(lines, "shared") {
		t.Fatal("secret printed")
	}
	if !ValidIceURL("stun:a.example:3478") || ValidIceURL("turn:") || ValidIceURL("http://a") || ValidIceURL("turn:a b") {
		t.Fatal("ValidIceURL")
	}
}
