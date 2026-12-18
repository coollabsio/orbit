package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAppKey = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="

func production(extra map[string]string) map[string]string {
	env := map[string]string{
		"ORBIT_ENV":             "production",
		"ORBIT_PUBLIC_ORIGIN":   "https://orbit.example",
		"ORBIT_APP_KEY":         testAppKey,
		"ORBIT_TRUSTED_PROXIES": "172.30.0.2/32",
	}
	for key, value := range extra {
		env[key] = value
	}
	return env
}

func invalidKey(t *testing.T, env map[string]string) string {
	t.Helper()
	_, err := FromEnvironment(env)
	var setting *InvalidSettingError
	if !errors.As(err, &setting) {
		t.Fatalf("expected an invalid setting, got %v", err)
	}
	return setting.Key
}

func TestProductionChecks(t *testing.T) {
	if _, err := FromEnvironment(production(nil)); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"ORBIT_TRUSTED_PROXIES": "invalid configuration setting ORBIT_TRUSTED_PROXIES: production mode requires at least one trusted proxy for the HTTPS boundary: set it to the reverse proxy addresses, for example 127.0.0.1/32 for a proxy on the same host",
		"ORBIT_APP_KEY":         "invalid configuration setting ORBIT_APP_KEY: is required: create it with `openssl rand -base64 32` and keep a copy outside the server, because saved secrets cannot be read without it",
		"ORBIT_ENV":             "invalid configuration setting ORBIT_ENV: must be explicitly set to development or production",
	} {
		env := production(nil)
		delete(env, key)
		if _, err := FromEnvironment(env); err == nil || err.Error() != want {
			t.Errorf("without %s: got %v\nwant %s", key, err, want)
		}
	}
	_, err := FromEnvironment(production(map[string]string{"ORBIT_PUBLIC_ORIGIN": "http://orbit.example"}))
	if err == nil || err.Error() != `invalid configuration setting ORBIT_PUBLIC_ORIGIN: production mode requires an https public origin, got "http://orbit.example"` {
		t.Fatal(err)
	}
}

func TestAppKeyIsCanonicalBase64Of32Bytes(t *testing.T) {
	config, err := FromEnvironment(production(map[string]string{"ORBIT_APP_KEY": " " + testAppKey + "\n"}))
	if err != nil || config.AppKey[0] != 1 {
		t.Fatalf("a trimmed key: %v", err)
	}
	for _, key := range []string{
		"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQ==",   // 31 bytes
		"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE",    // no padding
		"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQF=",   // non-zero trailing bits
		"AQEBAQEBAQEBAQEBAQEB\nAQEBAQEBAQEBAQEBAQEBAQE=", // Go's decoder skips newlines
		"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE-",   // URL-safe alphabet
	} {
		_, err := FromEnvironment(production(map[string]string{"ORBIT_APP_KEY": key}))
		if err == nil || err.Error() != "invalid configuration setting ORBIT_APP_KEY: must be base64 of 32 bytes (`openssl rand -base64 32`)" {
			t.Errorf("%q: %v", key, err)
		}
	}
	path := filepath.Join(t.TempDir(), "key")
	os.WriteFile(path, []byte(testAppKey+"\n"), 0o600)
	env := production(map[string]string{"ORBIT_APP_KEY_FILE": path})
	if _, err := FromEnvironment(env); err == nil || err.Error() != "both ORBIT_APP_KEY and ORBIT_APP_KEY_FILE are set" {
		t.Fatal(err)
	}
	delete(env, "ORBIT_APP_KEY")
	if _, err := FromEnvironment(env); err != nil {
		t.Fatal(err)
	}
}

// Values parse with the strict rules (a leading '+', exact booleans), not like Go's strconv.
func TestValuesParseLikeRust(t *testing.T) {
	config, err := FromEnvironment(production(map[string]string{"ORBIT_PORT": "+8443", "ORBIT_UPDATE_CHECK": "false"}))
	if err != nil || config.HTTP.Port != 8443 || !config.NoUpdateCheck {
		t.Fatalf("%v %+v", err, config.HTTP)
	}
	for key, value := range map[string]string{
		"ORBIT_PORT":         "65536",
		"ORBIT_UPDATE_CHECK": "1",
		"ORBIT_MAIL_ENABLED": "TRUE",
		"ORBIT_BIND":         "fe80::1%eth0",
		"ORBIT_WRITE_LOCK":   "Global",
	} {
		_, err := FromEnvironment(production(map[string]string{key: value}))
		if err == nil || err.Error() != "invalid value for "+key+": "+value {
			t.Errorf("%s=%s: %v", key, value, err)
		}
	}
}

func TestUnknownAndIgnoredVariables(t *testing.T) {
	_, err := FromEnvironment(production(map[string]string{"ORBIT_DATABSE_PATH": "x", "ORBIT_DEV_HOST": "0.0.0.0",
		"ORBIT_TEST_POSTGRES_URL": "x", "ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE": "100"}))
	if err == nil || err.Error() != "unknown Orbit environment setting ORBIT_DATABSE_PATH" {
		t.Fatal(err)
	}
}

func TestDataSettings(t *testing.T) {
	if key := invalidKey(t, production(map[string]string{"ORBIT_DATABASE_MAX_CONNECTIONS": "0"})); key != "ORBIT_DATABASE_MAX_CONNECTIONS" {
		t.Fatal(key)
	}
	if key := invalidKey(t, production(map[string]string{"ORBIT_DATABASE_URL": "mysql://x"})); key != "ORBIT_DATABASE_URL" {
		t.Fatal(key)
	}
	config, err := FromEnvironment(production(map[string]string{"ORBIT_DATABASE_URL": ""}))
	if err != nil || config.Data.DatabaseURL != "" || config.Data.MaxConnections != nil {
		t.Fatalf("an empty URL means SQLite: %v", err)
	}
}

func TestDevelopmentBindsToLoopbackAndHasADefaultOrigin(t *testing.T) {
	env := map[string]string{"ORBIT_ENV": "development", "ORBIT_APP_KEY": testAppKey, "ORBIT_BIND": "::1", "ORBIT_PORT": "9000"}
	config, err := FromEnvironment(env)
	if err != nil || config.HTTP.PublicOrigin != "http://[::1]:9000" {
		t.Fatalf("%v %q", err, config.HTTP.PublicOrigin)
	}
	env["ORBIT_BIND"] = "::ffff:127.0.0.1"
	if key := invalidKey(t, env); key != "ORBIT_BIND" {
		t.Fatal(key)
	}
}

func TestWarnings(t *testing.T) {
	config, _ := FromEnvironment(production(map[string]string{"ORBIT_METRICS_LISTEN": "127.0.0.1:9090"}))
	if len(config.Warnings()) != 0 {
		t.Fatal(config.Warnings())
	}
	config, _ = FromEnvironment(production(map[string]string{"ORBIT_TRUSTED_PROXIES": "172.30.0.2/32,::/0",
		"ORBIT_METRICS_LISTEN": "0.0.0.0:9090"}))
	warnings := config.Warnings()
	if len(warnings) != 2 || !strings.HasPrefix(warnings[0], "ORBIT_TRUSTED_PROXIES contains ::/0") ||
		!strings.HasPrefix(warnings[1], "ORBIT_METRICS_LISTEN=0.0.0.0:9090") {
		t.Fatal(warnings)
	}
}

func TestThePushRelayIsOnByDefaultAndTakesOffOrAnHTTPURL(t *testing.T) {
	for value, want := range map[string]string{
		"":                             "https://push.orbit.so",
		"off":                          "",
		"https://relay.example/":       "https://relay.example",
		" http://127.0.0.1:8090/push ": "http://127.0.0.1:8090/push",
	} {
		env := production(nil)
		if value != "" {
			env["ORBIT_PUSH_RELAY_URL"] = value
		}
		config, err := FromEnvironment(env)
		if err != nil || config.PushRelayURL != want {
			t.Fatalf("%q: %v %q", value, err, config.PushRelayURL)
		}
	}
	for _, bad := range []string{"push.orbit.so", "ftp://relay.example", "https://relay.example/?a=1", "Off"} {
		if key := invalidKey(t, production(map[string]string{"ORBIT_PUSH_RELAY_URL": bad})); key != "ORBIT_PUSH_RELAY_URL" {
			t.Fatal(bad, key)
		}
	}
}

func TestTheServerIgnoresTheRelayVariablesAndWarns(t *testing.T) {
	config, err := FromEnvironment(production(map[string]string{"ORBIT_APNS_KEY": "not read",
		"ORBIT_APNS_KEY_FILE": "/missing", "ORBIT_APNS_TEAM_ID": "TEAM"}))
	if err != nil {
		t.Fatal(err)
	}
	warnings := config.Warnings()
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0],
		"ORBIT_APNS_KEY, ORBIT_APNS_KEY_FILE, ORBIT_APNS_TEAM_ID: the server ignores") ||
		!strings.Contains(warnings[0], "orbit push-relay") {
		t.Fatal(warnings)
	}
}

func TestInstanceGroups(t *testing.T) {
	for want, env := range map[string]map[string]string{
		"ORBIT_SMTP_FROM":            {"ORBIT_SMTP_HOST": "smtp.example.com"},
		"ORBIT_S3_SECRET_ACCESS_KEY": {"ORBIT_S3_ENDPOINT": "https://s3.example.com", "ORBIT_S3_BUCKET": "orbit-files", "ORBIT_S3_ACCESS_KEY_ID": "key"},
		"ORBIT_GITHUB_CLIENT_SECRET": {"ORBIT_GITHUB_CLIENT_ID": "id"},
		"ORBIT_S3_ATTACHMENTS":       {"ORBIT_S3_ATTACHMENTS": "true"},
		"ORBIT_OPEN_REGISTRATION":    {"ORBIT_OPEN_REGISTRATION": "true"},
		"ORBIT_AUTOMATIC_BACKUPS":    {"ORBIT_AUTOMATIC_BACKUPS": " "},
		"ORBIT_S3_KEEP_DELETED_DAYS": {"ORBIT_S3_KEEP_DELETED_DAYS": "366"},
		"ORBIT_OIDC_ISSUER":          {"ORBIT_OIDC_ISSUER": "https://idp.example/?realm=x", "ORBIT_OIDC_CLIENT_ID": "orbit", "ORBIT_OIDC_CLIENT_SECRET": "s"},
		"ORBIT_FRAME_ORIGINS":        {"ORBIT_FRAME_ORIGINS": "https://orbit.example"},
	} {
		if key := invalidKey(t, production(env)); key != want {
			t.Errorf("got %s, want %s", key, want)
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "password"), []byte("hunter2\n"), 0o600)
	config, err := FromEnvironment(production(map[string]string{"ORBIT_SMTP_HOST": "smtp.example.com",
		"ORBIT_SMTP_FROM": "orbit@example.com", "ORBIT_SMTP_PASSWORD_FILE": filepath.Join(dir, "password"),
		"ORBIT_OIDC_ISSUER": " https://idp.example/application/o/orbit/ ", "ORBIT_OIDC_CLIENT_ID": "orbit",
		"ORBIT_OIDC_CLIENT_SECRET": "secret", "ORBIT_FRAME_ORIGINS": "https://Grafana.example.com:443/, https://a.example:8443"}))
	if err != nil {
		t.Fatal(err)
	}
	smtp := config.Instance.SMTP
	if smtp.Port != 587 || smtp.Security != SMTPSecurityStartTLS || smtp.Password.Expose() != "hunter2" {
		t.Fatalf("%+v", smtp)
	}
	if oidc := config.Instance.OIDC; oidc.Issuer != "https://idp.example/application/o/orbit" || oidc.DisplayName != "SSO" {
		t.Fatalf("%+v", oidc)
	}
	if origins := strings.Join(config.Instance.FramePolicy.Origins, " "); origins != "https://grafana.example.com https://a.example:8443" {
		t.Fatal(origins)
	}
}

func TestKlipyKeyIsReadFromItsFileAndRedacted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "klipy")
	os.WriteFile(path, []byte("klipy-secret-key\n"), 0o600)
	config, err := FromEnvironment(production(map[string]string{"ORBIT_KLIPY_API_KEY_FILE": path}))
	if err != nil {
		t.Fatal(err)
	}
	if key := config.Instance.KlipyAPIKey; key == nil || key.Expose() != "klipy-secret-key" {
		t.Fatalf("%v", key)
	}
	lines := strings.Join(config.Instance.RedactedLines(), "\n")
	if !strings.Contains(lines, "ORBIT_KLIPY_API_KEY=[REDACTED]") || strings.Contains(lines, "klipy-secret-key") {
		t.Fatal(lines)
	}
	if key := invalidKey(t, production(map[string]string{"ORBIT_KLIPY_API_KEY": "a/b"})); key != "ORBIT_KLIPY_API_KEY" {
		t.Fatal(key)
	}
	_, err = FromEnvironment(production(map[string]string{"ORBIT_KLIPY_API_KEY": "key",
		"ORBIT_KLIPY_API_KEY_FILE": "/run/secrets/klipy"}))
	var ambiguous *AmbiguousSecretError
	if !errors.As(err, &ambiguous) {
		t.Fatalf("expected an ambiguous secret, got %v", err)
	}
	for key, want := range map[string]bool{"abc-123_XYZ": true, "": false, "a b": false, "a%2F": false, "a?b": false,
		"a#b": false, "é": false, strings.Repeat("a", 200): true, strings.Repeat("a", 201): false} {
		if got := ValidKlipyAPIKey(key); got != want {
			t.Errorf("ValidKlipyAPIKey(%q) = %v", key, got)
		}
	}
}
