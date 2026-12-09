package mail

// Golden parity of the auth area (auth, sign and dkim on mail-auth 0.13). The goldens were made by Orbit 0.5.1
// (tag v0.5.1): the Go output must equal them, so do not regenerate them from Go output. The inputs come from
// testdata/auth/gen_cases.py.
//
// The signed fixtures carry real timestamps (one has an expired x=), so keep them rather than signing again.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

const authTestdata = "testdata/auth"

type authCase struct {
	Name        string            `json:"name"`
	Raw         *string           `json:"raw"`
	RawB64      *string           `json:"raw_b64"`
	Eml         string            `json:"eml"`
	Replace     [][2]string       `json:"replace"`
	Prepend     *string           `json:"prepend"`
	DNS         []json.RawMessage `json:"dns"`
	IP          string            `json:"ip"`
	Helo        *string           `json:"helo"`
	MailFrom    *string           `json:"mail_from"`
	Relayed     bool              `json:"relayed"`
	ProviderSpf *ProviderSpf      `json:"provider_spf"`
	Op          string            `json:"op"`
	ID          *string           `json:"id"`
	Outcome     *AuthOutcome      `json:"outcome"`
	Key         string            `json:"key"`
	KeyB64      *string           `json:"key_b64"`
	Domain      string            `json:"domain"`
	Selector    string            `json:"selector"`
	Year        int32             `json:"year"`
	N           uint32            `json:"n"`
}

func readAuthFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(authTestdata, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func authKeyPublic(t *testing.T, name string) string {
	return strings.TrimSpace(string(readAuthFile(t, filepath.Join("keys", name+".pub"))))
}

// expandKeys replaces the {key} placeholders as the golden generator did.
func expandKeys(t *testing.T, value string) string {
	for _, key := range []string{"rsa", "rsa_b", "ed25519"} {
		if placeholder := "{" + key + "}"; strings.Contains(value, placeholder) {
			value = strings.ReplaceAll(value, placeholder, authKeyPublic(t, key))
		}
	}
	if strings.Contains(value, "{rsa_pkcs1}") {
		der, _ := base64.StdEncoding.DecodeString(authKeyPublic(t, "rsa"))
		value = strings.ReplaceAll(value, "{rsa_pkcs1}", base64.StdEncoding.EncodeToString(der[24:]))
	}
	if strings.Contains(value, "{rsa_spaced}") {
		p := authKeyPublic(t, "rsa")
		var parts []string
		for len(p) > 40 {
			parts, p = append(parts, p[:40]), p[40:]
		}
		value = strings.ReplaceAll(value, "{rsa_spaced}", strings.Join(append(parts, p), " \t"))
	}
	return value
}

func (c *authCase) message(t *testing.T) []byte {
	var raw []byte
	switch {
	case c.Raw != nil:
		raw = []byte(*c.Raw)
	case c.RawB64 != nil:
		raw, _ = base64.StdEncoding.DecodeString(*c.RawB64)
	case c.Eml != "":
		raw = readAuthFile(t, c.Eml)
	}
	for _, pair := range c.Replace {
		raw = bytes.ReplaceAll(raw, []byte(expandKeys(t, pair[0])), []byte(expandKeys(t, pair[1])))
	}
	if c.Prepend != nil {
		raw = append([]byte(expandKeys(t, *c.Prepend)), raw...)
	}
	return raw
}

func (c *authCase) staticDNS(t *testing.T) *StaticDns {
	dns := NewStaticDns()
	for _, op := range c.DNS {
		var fields []any
		if err := json.Unmarshal(op, &fields); err != nil {
			t.Fatal(err)
		}
		s := func(i int) string { return fields[i].(string) }
		switch s(0) {
		case "txt":
			dns.Txt(s(1), expandKeys(t, s(2)))
		case "temp":
			dns.TempError(s(1))
		case "a":
			dns.A(s(1), netip.MustParseAddr(s(2)))
		case "aaaa":
			dns.AAAA(s(1), netip.MustParseAddr(s(2)))
		case "mx":
			dns.MX(s(1), uint16(fields[2].(float64)), s(3))
		default:
			t.Fatalf("dns op %v", fields)
		}
	}
	return dns
}

func (c *authCase) id() string {
	if c.ID != nil {
		return *c.ID
	}
	return "orbit.test"
}

func outcomeValue(outcome AuthOutcome) any {
	return map[string]any{"outcome": outcome, "results": AuthenticationResults("orbit.test", outcome)}
}

func runAuthCase(t *testing.T, kind string, c *authCase) any {
	switch kind {
	case "check":
		authenticator, err := AuthenticatorWithStaticDns(c.staticDNS(t))
		if err != nil {
			t.Fatal(err)
		}
		raw := c.message(t)
		helo := "mail.example.com"
		if c.Helo != nil {
			helo = *c.Helo
		}
		mailFrom := ""
		if c.MailFrom != nil {
			mailFrom = *c.MailFrom
		}
		if c.Relayed {
			return outcomeValue(authenticator.CheckRelayed(context.Background(), raw, mailFrom, helo, c.ProviderSpf))
		}
		return outcomeValue(authenticator.Check(context.Background(), raw, netip.MustParseAddr(c.IP), helo, mailFrom))
	case "header":
		raw := c.message(t)
		switch c.Op {
		case "strip":
			return map[string]any{"stripped_b64": base64.StdEncoding.EncodeToString(StripAuthResults(raw, c.id()))}
		case "trusted":
			if outcome := TrustedRelayResults(raw, c.id()); outcome != nil {
				return outcomeValue(*outcome)
			}
			return nil
		case "provider_received", "provider_ar":
			header := SpfHeaderReceivedSpf
			if c.Op == "provider_ar" {
				header = SpfHeaderAuthResults(c.id())
			}
			if spf := ProviderSpfOf(raw, header); spf != nil {
				return map[string]any{"verdict": spf.Verdict, "domain": spf.Domain}
			}
			return nil
		}
	case "results":
		return AuthenticationResults(c.id(), *c.Outcome)
	case "selector":
		return NewSelector(c.Year, c.N)
	}
	t.Fatalf("unknown case kind %q op %q", kind, c.Op)
	return nil
}

// signCase signs at the golden's t= so the bytes can be compared.
func signCase(t *testing.T, c *authCase, golden map[string]any) any {
	var der []byte
	if c.KeyB64 != nil {
		der, _ = base64.StdEncoding.DecodeString(*c.KeyB64)
	} else {
		der, _ = base64.StdEncoding.DecodeString(strings.TrimSpace(string(readAuthFile(t, filepath.Join("keys", c.Key+".pk8")))))
	}
	var now uint64
	if value, ok := golden["t"].(float64); ok {
		now = uint64(value)
	} else {
		now = unixNow()
	}
	signed, err := signMessageAt(c.message(t), SigningKey{Domain: c.Domain, Selector: c.Selector, Pkcs8Der: der}, now)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"signed_b64": base64.StdEncoding.EncodeToString(signed), "t": now}
}

// authNormalizeJSON round-trips a value through JSON so Go values compare with decoded goldens.
func authNormalizeJSON(t *testing.T, value any) any {
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAuthGolden(t *testing.T) {
	entries, err := os.ReadDir(authTestdata)
	if err != nil {
		t.Fatal(err)
	}
	total, identical := 0, 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".golden.json") || name == "signed.json" {
			continue
		}
		var input struct {
			Kind  string     `json:"kind"`
			Cases []authCase `json:"cases"`
		}
		if err := json.Unmarshal(readAuthFile(t, name), &input); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var golden map[string]any
		if err := json.Unmarshal(readAuthFile(t, strings.TrimSuffix(name, ".json")+".golden.json"), &golden); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var mismatches []string
		for i := range input.Cases {
			c := &input.Cases[i]
			want := golden[c.Name]
			var got any
			if input.Kind == "sign" {
				wantMap, _ := want.(map[string]any)
				got = signCase(t, c, wantMap)
			} else {
				got = runAuthCase(t, input.Kind, c)
			}
			got = authNormalizeJSON(t, got)
			total++
			if reflect.DeepEqual(got, want) {
				identical++
				continue
			}
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			mismatches = append(mismatches, c.Name+"\n  go:   "+string(gotJSON)+"\n  rust: "+string(wantJSON))
		}
		sort.Strings(mismatches)
		for _, m := range mismatches {
			t.Errorf("%s: %s", name, m)
		}
	}
	t.Logf("auth golden: %d cases, %d identical, %d different", total, identical, total-identical)
}
