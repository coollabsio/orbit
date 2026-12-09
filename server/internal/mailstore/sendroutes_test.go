package mailstore

// Pure parts of send routes: the address classes, the secrets JSON, and the region check.

import (
	"encoding/json"
	"net/netip"
	"testing"
)

func TestClassifyIP(t *testing.T) {
	for _, c := range []struct {
		ip   string
		want HostClass
	}{
		{"203.0.113.9", HostClassPublic}, {"8.8.8.8", HostClassPublic}, {"2606:4700::1111", HostClassPublic},
		{"10.1.2.3", HostClassPrivate}, {"172.31.255.255", HostClassPrivate}, {"172.32.0.1", HostClassPublic},
		{"100.64.0.1", HostClassPrivate}, {"fc00::1", HostClassPrivate}, {"127.0.0.1", HostClassLoopback},
		{"169.254.169.254", HostClassLinkLocal}, {"fe80::1", HostClassLinkLocal}, {"0.0.0.0", HostClassUnusable},
		{"255.255.255.255", HostClassUnusable}, {"224.0.0.1", HostClassUnusable}, {"ff02::1", HostClassUnusable},
		{"::ffff:127.0.0.1", HostClassLoopback}, {"::10.0.0.5", HostClassUnusable},
		{"64:ff9b::a00:5", HostClassUnusable}, {"2002:a00:5::1", HostClassUnusable}, {"fec0::1", HostClassPrivate},
		{"192.0.0.8", HostClassUnusable}, {"198.18.0.1", HostClassUnusable}, {"198.19.255.1", HostClassUnusable},
		{"198.20.0.1", HostClassPublic},
	} {
		if got := ClassifyIP(netip.MustParseAddr(c.ip)); got != c.want {
			t.Errorf("%s: %d, want %d", c.ip, got, c.want)
		}
	}
}

// TestRouteSecretsJSONIsSerdes: the sealed JSON has the tag kind, then the variant's fields in order: the format
// of the rows that older servers sealed.
func TestRouteSecretsJSONIsSerdes(t *testing.T) {
	secret := "whsec"
	for _, c := range []struct {
		secrets RouteSecrets
		want    string
	}{
		{RouteSecrets{Kind: "none"}, `{"kind":"none"}`},
		{RouteSecrets{Kind: "smtp", Username: "u", Password: "p"}, `{"kind":"smtp","username":"u","password":"p"}`},
		{RouteSecrets{Kind: "resend", APIKey: "k"}, `{"kind":"resend","api_key":"k","webhook_secret":null}`},
		{RouteSecrets{Kind: "postshiba", SMTPUsername: "u", SMTPPassword: "p", WebhookSecret: &secret},
			`{"kind":"postshiba","smtp_username":"u","smtp_password":"p","webhook_secret":"whsec"}`},
	} {
		data, err := json.Marshal(c.secrets)
		if err != nil || string(data) != c.want {
			t.Fatalf("%+v: %s %v, want %s", c.secrets, data, err, c.want)
		}
		var back RouteSecrets
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatal(err)
		}
		if again, _ := json.Marshal(back); string(again) != c.want {
			t.Fatalf("round trip: %s", again)
		}
	}
	// the webhook secret is optional; a required field may not be missing
	var resend RouteSecrets
	if err := json.Unmarshal([]byte(`{"kind":"resend","api_key":"k"}`), &resend); err != nil ||
		resend.WebhookSecret != nil {
		t.Fatalf("resend without webhook secret: %+v %v", resend, err)
	}
	if err := json.Unmarshal([]byte(`{"kind":"smtp","username":"u"}`), &resend); err == nil {
		t.Fatal("smtp without password decoded")
	}
	provider, _ := json.Marshal(ProviderSecrets{Kind: ProviderKindPostmark, BasicUser: "u", BasicPassword: "p"})
	if string(provider) != `{"kind":"postmark","basic_user":"u","basic_password":"p"}` {
		t.Fatalf("provider secrets: %s", provider)
	}
}

func TestRouteSecretsFromFields(t *testing.T) {
	if secrets, ok := RouteSecretsFromFields(SendRouteKindSmtp, map[string]string{}); !ok || secrets.Kind != "none" {
		t.Fatalf("relay without login: %+v %v", secrets, ok)
	}
	if _, ok := RouteSecretsFromFields(SendRouteKindSmtp, map[string]string{"username": "u"}); ok {
		t.Fatal("username without password")
	}
	if _, ok := RouteSecretsFromFields(SendRouteKindSmtp, map[string]string{"api_key": "u"}); ok {
		t.Fatal("a name of another kind")
	}
	secrets, ok := RouteSecretsFromFields(SendRouteKindResend, map[string]string{"api_key": "k", "webhook_secret": " "})
	if !ok || secrets.WebhookSecret != nil || len(secrets.NamesSet()) != 1 || !secrets.complete() {
		t.Fatalf("resend: %+v %v", secrets, ok)
	}
}

func TestValidAwsRegion(t *testing.T) {
	for region, want := range map[string]bool{"us-east-1": true, "eu-west-1": true, "us-gov-west-1": true,
		"x@169.254.169.254/?": false, "us-east-1.evil.test": false, "us_east_1": false, "": false, "east-1": false,
		"us-east-": false, "us--1": false} {
		if got := validAwsRegion(region); got != want {
			t.Errorf("%q: %v", region, got)
		}
	}
}
