package pushrelay

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

var testToken = strings.Repeat("ab", 32)

func newTestSealer(t *testing.T) *Sealer {
	t.Helper()
	root := make([]byte, 32)
	_, _ = rand.Read(root)
	s, err := NewSealer(root)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSealOpenRoundTripAndRejection(t *testing.T) {
	s := newTestSealer(t)
	want := Device{Token: testToken, Environment: Sandbox}
	blob, err := s.Seal(want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Open(blob); err != nil || got != want {
		t.Fatalf("Open = %+v, %v; want %+v", got, err, want)
	}
	if again, _ := s.Seal(want); again == blob {
		t.Error("two blobs of one device are equal: the nonce is not random")
	}

	raw, _ := base64.RawURLEncoding.DecodeString(blob)
	for _, i := range []int{0, len(raw) / 2, len(raw) - 1} {
		changed := append([]byte(nil), raw...)
		changed[i] ^= 1
		if _, err := s.Open(base64.RawURLEncoding.EncodeToString(changed)); err == nil {
			t.Errorf("blob with byte %d changed opened", i)
		}
	}
	if _, err := newTestSealer(t).Open(blob); err == nil {
		t.Error("blob opened with another seal key")
	}
	for _, bad := range []string{"", "not base64!", "AAAA"} {
		if _, err := s.Open(bad); err == nil {
			t.Errorf("Open(%q) succeeded", bad)
		}
	}
}

func TestDeviceKeyIsStablePerTokenAndDiffersPerEnvironment(t *testing.T) {
	srv, _, _ := newTestServer(t)
	h := srv.Handler()
	register := func(token string, env Environment) (device, key string) {
		t.Helper()
		rec := do(h, "/push/v1/devices", `{"token":"`+token+`","environment":"`+string(env)+`"}`)
		if rec.Code != 200 {
			t.Fatalf("register: %d %s", rec.Code, rec.Body)
		}
		var raw map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &raw)
		return raw["device"], raw["device_key"]
	}
	blobA, keyA := register(testToken, Production)
	blobB, keyB := register(strings.ToUpper(testToken), Production)
	_, keySandbox := register(testToken, Sandbox)
	_, keyOther := register(strings.Repeat("cd", 32), Production)

	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(keyA) {
		t.Fatalf("device_key = %q, want 64 lowercase hex", keyA)
	}
	if keyA != keyB {
		t.Error("device_key changed between registrations of one token")
	}
	if blobA == blobB {
		t.Error("two registrations gave the same blob")
	}
	if keyA == keySandbox {
		t.Error("device_key is the same in production and sandbox")
	}
	if keyA == keyOther {
		t.Error("two tokens have the same device_key")
	}
	if strings.Contains(keyA, testToken[:16]) || strings.Contains(blobA, testToken[:16]) {
		t.Error("device_key or blob shows the token")
	}
	if _, keyOtherRelay := registerWith(t, newTestSealer(t), testToken); keyOtherRelay == keyA {
		t.Error("device_key does not depend on the seal key")
	}
}

func registerWith(t *testing.T, sealer *Sealer, token string) (string, string) {
	t.Helper()
	c, _ := newTestAPNs(t)
	rec := do(NewServer(sealer, c, false, "").Handler(), "/push/v1/devices", `{"token":"`+token+`","environment":"production"}`)
	var raw map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	return raw["device"], raw["device_key"]
}

// fakeAPNs is an APNs stand-in over TLS that answers with the queued responses (200 when empty).
type fakeAPNs struct {
	mu        sync.Mutex
	responses []fakeResponse
	requests  []*http.Request
	bodies    [][]byte
}

type fakeResponse struct {
	status int
	reason string
}

func (f *fakeAPNs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, body)
	if len(f.responses) == 0 {
		return
	}
	resp := f.responses[0]
	f.responses = f.responses[1:]
	w.WriteHeader(resp.status)
	_ = json.NewEncoder(w).Encode(map[string]string{"reason": resp.reason})
}

func newTestAPNs(t *testing.T, responses ...fakeResponse) (*APNsClient, *fakeAPNs) {
	t.Helper()
	fake := &fakeAPNs{responses: responses}
	ts := httptest.NewUnstartedServer(fake)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := NewAPNsClient(key, "KEYID", "TEAMID", "io.coollabs.orbit")
	c.http = ts.Client()
	c.hosts = map[Environment]string{Production: ts.URL, Sandbox: ts.URL}
	return c, fake
}

func newTestServer(t *testing.T, responses ...fakeResponse) (*Server, *Sealer, *fakeAPNs) {
	t.Helper()
	c, fake := newTestAPNs(t, responses...)
	sealer := newTestSealer(t)
	return NewServer(sealer, c, false, ""), sealer, fake
}

func do(h http.Handler, path, body string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthz(t *testing.T) {
	srv, _, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Errorf("GET /healthz = %d %q", rec.Code, rec.Body)
	}
}

func TestPushSendsOrbitPayloadAndHeaders(t *testing.T) {
	srv, sealer, fake := newTestServer(t)
	c := srv.sender.(*APNsClient)
	now := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return now }
	h := srv.Handler()
	blob, _ := sealer.Seal(Device{Token: testToken, Environment: Production})
	thread := strings.Repeat("a", 63) + "é" // 65 bytes: the cut must not split é
	push := func(body string) {
		t.Helper()
		if rec := do(h, "/push/v1/push", body); rec.Code != 204 {
			t.Fatalf("status %d %s", rec.Code, rec.Body)
		}
	}
	push(`{"device":"` + blob + `","title":"New message","body":"hi","thread_id":"` + thread + `","url":"/w/acme/chat/1","user_id":"u1"}`)
	now = now.Add(39 * time.Minute)
	push(`{"device":"` + blob + `","title":"Only a title"}`)
	now = now.Add(2 * time.Minute)
	push(`{"device":"` + blob + `","title":"x"}`)

	r := fake.requests[0]
	if r.URL.Path != "/3/device/"+testToken {
		t.Errorf("path = %s", r.URL.Path)
	}
	for h, want := range map[string]string{
		"apns-topic": "io.coollabs.orbit", "apns-push-type": "alert", "apns-priority": "10",
		"apns-expiration": "1700086400", "apns-collapse-id": strings.Repeat("a", 63),
	} {
		if got := r.Header.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
	if got := fake.requests[1].Header.Get("apns-collapse-id"); got != "" {
		t.Errorf("apns-collapse-id without thread = %q", got)
	}
	want := []string{
		`{"aps":{"alert":{"body":"hi","title":"New message"},"sound":"default","thread-id":"` + thread + `"},"url":"/w/acme/chat/1","user_id":"u1"}`,
		`{"aps":{"alert":{"title":"Only a title"},"sound":"default"}}`,
	}
	for i, w := range want {
		var payload map[string]any
		_ = json.Unmarshal(fake.bodies[i], &payload)
		if got, _ := json.Marshal(payload); string(got) != w {
			t.Errorf("payload %d = %s\nwant        %s", i, got, w)
		}
	}

	auth := func(i int) string { return fake.requests[i].Header.Get("authorization") }
	if auth(0) != auth(1) {
		t.Error("provider token was not reused within 40 minutes")
	}
	if auth(1) == auth(2) {
		t.Error("provider token was not made again after 40 minutes")
	}
	verifyJWT(t, &c.key.PublicKey, strings.TrimPrefix(auth(0), "bearer "))
}

func TestPushSendsACallAsAVoipPushThatExpiresSoon(t *testing.T) {
	srv, sealer, fake := newTestServer(t)
	h := srv.Handler()
	blob, _ := sealer.Seal(Device{Token: testToken, Environment: Production})
	soon := time.Now().Add(30 * time.Second).Unix()
	call := `{"kind":"ring","call_id":"c1","title":"Dana"}`
	for _, body := range []string{
		`{"device":"` + blob + `","call":` + call + `,"expires_at":` + fmt.Sprint(soon) + `}`,
		// A day is too long for a ring: APNs keeps it for maxCallKeep at most.
		`{"device":"` + blob + `","call":` + call + `,"expires_at":` + fmt.Sprint(time.Now().Add(24*time.Hour).Unix()) + `}`,
	} {
		if rec := do(h, "/push/v1/push", body); rec.Code != 204 {
			t.Fatalf("status %d %s", rec.Code, rec.Body)
		}
	}
	r := fake.requests[0]
	if r.Header.Get("apns-topic") != "io.coollabs.orbit.voip" || r.Header.Get("apns-push-type") != "voip" ||
		r.Header.Get("apns-collapse-id") != "" || r.Header.Get("apns-expiration") != fmt.Sprint(soon) {
		t.Errorf("headers %v", r.Header)
	}
	if got := string(fake.bodies[0]); got != `{"aps":{},"orbit":`+call+`}` {
		t.Errorf("payload %s", got)
	}
	expiration, _ := strconv.ParseInt(fake.requests[1].Header.Get("apns-expiration"), 10, 64)
	if limit := time.Now().Add(maxCallKeep).Unix(); expiration > limit {
		t.Errorf("expiration %d after %d", expiration, limit)
	}
	// A call that is no object, or too large for a VoIP push, is refused.
	for _, bad := range []string{`"ring"`, `[1]`, `{"title":"` + strings.Repeat("a", voipMaxPayload) + `"}`} {
		if rec := do(h, "/push/v1/push", `{"device":"`+blob+`","call":`+bad+`}`); rec.Code != 400 {
			t.Errorf("call %.20s: %d", bad, rec.Code)
		}
	}
}

func verifyJWT(t *testing.T, pub *ecdsa.PublicKey, jwt string) {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt has %d parts", len(parts))
	}
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if string(header) != `{"alg":"ES256","kid":"KEYID"}` || string(claims) != `{"iat":1700000000,"iss":"TEAMID"}` {
		t.Errorf("jwt header %s claims %s", header, claims)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], r, s) {
		t.Error("jwt signature does not verify")
	}
}

func TestPushAnswers(t *testing.T) {
	tests := []struct {
		name     string
		apns     []fakeResponse
		status   int
		wantBody string
		requests int
	}{
		{"sent", nil, 204, "", 1},
		{"410 Unregistered", []fakeResponse{{410, "Unregistered"}}, 410, `{"error":"device_gone"}`, 1},
		{"400 BadDeviceToken", []fakeResponse{{400, "BadDeviceToken"}}, 410, `{"error":"device_gone"}`, 1},
		{"400 DeviceTokenNotForTopic", []fakeResponse{{400, "DeviceTokenNotForTopic"}}, 410, `{"error":"device_gone"}`, 1},
		{"400 Unregistered", []fakeResponse{{400, "Unregistered"}}, 410, `{"error":"device_gone"}`, 1},
		{"400 other", []fakeResponse{{400, "PayloadTooLarge"}}, 502, `{"error":"apns_error"}`, 1},
		{"403 other", []fakeResponse{{403, "InvalidProviderToken"}}, 502, `{"error":"apns_error"}`, 1},
		{"429", []fakeResponse{{429, "TooManyRequests"}}, 503, `{"error":"apns_busy"}`, 1},
		{"500", []fakeResponse{{500, "InternalServerError"}}, 503, `{"error":"apns_busy"}`, 1},
		{"503", []fakeResponse{{503, "ServiceUnavailable"}}, 503, `{"error":"apns_busy"}`, 1},
		{"403 expired, then sent", []fakeResponse{{403, "ExpiredProviderToken"}}, 204, "", 2},
		{"403 expired twice", []fakeResponse{{403, "ExpiredProviderToken"}, {403, "ExpiredProviderToken"}}, 502, `{"error":"apns_error"}`, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, sealer, fake := newTestServer(t, tt.apns...)
			blob, _ := sealer.Seal(Device{Token: testToken, Environment: Sandbox})
			rec := do(srv.Handler(), "/push/v1/push", `{"device":"`+blob+`","title":"Done","body":"b"}`)
			if rec.Code != tt.status || strings.TrimSpace(rec.Body.String()) != tt.wantBody {
				t.Errorf("got %d %s, want %d %s", rec.Code, rec.Body, tt.status, tt.wantBody)
			}
			if len(fake.requests) != tt.requests {
				t.Fatalf("%d APNs requests, want %d", len(fake.requests), tt.requests)
			}
			if tt.requests == 2 && fake.requests[0].Header.Get("authorization") == fake.requests[1].Header.Get("authorization") {
				t.Error("retry reused the expired provider token")
			}
		})
	}
}

func TestPushWhenAPNsDoesNotAnswer(t *testing.T) {
	srv, sealer, _ := newTestServer(t)
	srv.sender.(*APNsClient).hosts[Production] = "https://127.0.0.1:1"
	blob, _ := sealer.Seal(Device{Token: testToken, Environment: Production})
	rec := do(srv.Handler(), "/push/v1/push", `{"device":"`+blob+`","title":"x"}`)
	if rec.Code != 503 || strings.TrimSpace(rec.Body.String()) != `{"error":"apns_busy"}` {
		t.Errorf("got %d %s, want 503 apns_busy", rec.Code, rec.Body)
	}
}

func TestPushRefusesBadRequests(t *testing.T) {
	srv, sealer, fake := newTestServer(t)
	h := srv.Handler()
	blob, _ := sealer.Seal(Device{Token: testToken, Environment: Production})
	foreign, _ := newTestSealer(t).Seal(Device{Token: testToken, Environment: Production})
	for name, body := range map[string]string{
		"no title":            `{"device":"` + blob + `","body":"x"}`,
		"blank title":         `{"device":"` + blob + `","title":"  "}`,
		"no fit without body": `{"device":"` + blob + `","title":"x","url":"` + strings.Repeat("u", 4100) + `"}`,
		"over 8 KiB":          `{"device":"` + blob + `","title":"x","body":"` + strings.Repeat("b", 9000) + `"}`,
		"not json":            `device=1`,
	} {
		rec := do(h, "/push/v1/push", body)
		if rec.Code != 400 || strings.TrimSpace(rec.Body.String()) != `{"error":"bad_request"}` {
			t.Errorf("%s: %d %s, want 400 bad_request", name, rec.Code, rec.Body)
		}
	}
	for name, body := range map[string]string{
		"blob of another seal key": `{"device":"` + foreign + `","title":"x"}`,
		"not a blob":               `{"device":"abc","title":"x"}`,
	} {
		rec := do(h, "/push/v1/push", body)
		if rec.Code != 410 || strings.TrimSpace(rec.Body.String()) != `{"error":"device_gone"}` {
			t.Errorf("%s: %d %s, want 410 device_gone", name, rec.Code, rec.Body)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("refused pushes reached APNs")
	}
}

func TestPushCutsTitleBodyAndPayload(t *testing.T) {
	srv, sealer, fake := newTestServer(t)
	h := srv.Handler()
	blob, _ := sealer.Seal(Device{Token: testToken, Environment: Production})

	rec := do(h, "/push/v1/push", `{"device":"`+blob+`","title":"`+strings.Repeat("é", 300)+`","body":"`+strings.Repeat("ü", 1500)+`"}`)
	if rec.Code != 204 {
		t.Fatalf("status %d", rec.Code)
	}
	// Each \u0001 is 6 bytes in JSON: 1000 of them make a payload over 4 KiB.
	rec = do(h, "/push/v1/push", `{"device":"`+blob+`","title":"`+strings.Repeat("t", 200)+`","body":"`+strings.Repeat(`\u0001`, 1000)+`","thread_id":"th","url":"/u","user_id":"u1"}`)
	if rec.Code != 204 {
		t.Fatalf("status %d", rec.Code)
	}

	var p struct {
		Aps struct{ Alert struct{ Title, Body string } }
	}
	_ = json.Unmarshal(fake.bodies[0], &p)
	if n := utf8.RuneCountInString(p.Aps.Alert.Title); n != maxTitleRunes {
		t.Errorf("title has %d runes, want %d", n, maxTitleRunes)
	}
	if n := utf8.RuneCountInString(p.Aps.Alert.Body); n != maxBodyRunes {
		t.Errorf("body has %d runes, want %d", n, maxBodyRunes)
	}

	big := fake.bodies[1]
	p.Aps.Alert.Title, p.Aps.Alert.Body = "", ""
	_ = json.Unmarshal(big, &p)
	if len(big) > 4096 || len(big) < 4000 || p.Aps.Alert.Body == "" || len(p.Aps.Alert.Title) != 200 {
		t.Errorf("payload is %d bytes with a %d-byte body and %d-byte title; want at most 4096, body cut only",
			len(big), len(p.Aps.Alert.Body), len(p.Aps.Alert.Title))
	}
}

func TestRegisterDevice(t *testing.T) {
	srv, sealer, _ := newTestServer(t)
	h := srv.Handler()
	tests := []struct {
		name, body string
		status     int
	}{
		{"upper case production", `{"token":"` + strings.ToUpper(testToken) + `","environment":"production"}`, 200},
		{"16 chars sandbox", `{"token":"` + strings.Repeat("0", 16) + `","environment":"sandbox"}`, 200},
		{"200 chars", `{"token":"` + strings.Repeat("0", 200) + `","environment":"sandbox"}`, 200},
		{"14 chars", `{"token":"` + strings.Repeat("0", 14) + `","environment":"sandbox"}`, 400},
		{"202 chars", `{"token":"` + strings.Repeat("0", 202) + `","environment":"sandbox"}`, 400},
		{"odd length", `{"token":"` + strings.Repeat("0", 65) + `","environment":"sandbox"}`, 400},
		{"not hex", `{"token":"` + strings.Repeat("zz", 32) + `","environment":"sandbox"}`, 400},
		{"bad environment", `{"token":"` + testToken + `","environment":"development"}`, 400},
		{"no environment", `{"token":"` + testToken + `"}`, 400},
		{"not json", `token=1`, 400},
		{"over 8 KiB", `{"token":"` + testToken + `","environment":"sandbox","x":"` + strings.Repeat("a", 9000) + `"}`, 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(h, "/push/v1/devices", tt.body)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tt.status, rec.Body)
			}
			if tt.status != 200 {
				if strings.TrimSpace(rec.Body.String()) != `{"error":"bad_request"}` {
					t.Errorf("body = %s", rec.Body)
				}
				return
			}
			var resp map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			d, err := sealer.Open(resp["device"])
			if err != nil || d.Token != strings.ToLower(d.Token) || !validToken(d.Token) {
				t.Errorf("returned device %+v, %v", d, err)
			}
		})
	}
}

func TestPushRateLimitPerDevice(t *testing.T) {
	srv, sealer, _ := newTestServer(t)
	h := srv.Handler()
	// Two blobs of one token share one limit: the key is device_key, not the blob.
	a, _ := sealer.Seal(Device{Token: testToken, Environment: Production})
	b, _ := sealer.Seal(Device{Token: testToken, Environment: Production})
	other, _ := sealer.Seal(Device{Token: strings.Repeat("cd", 32), Environment: Production})
	for i := range 300 {
		blob := a
		if i%2 == 1 {
			blob = b
		}
		if rec := do(h, "/push/v1/push", `{"device":"`+blob+`","title":"x"}`); rec.Code != 204 {
			t.Fatalf("push %d: status %d", i, rec.Code)
		}
	}
	if rec := do(h, "/push/v1/push", `{"device":"`+a+`","title":"x"}`); rec.Code != 429 || strings.TrimSpace(rec.Body.String()) != `{"error":"rate_limited"}` {
		t.Errorf("push 301: %d %s, want 429 rate_limited", rec.Code, rec.Body)
	}
	if rec := do(h, "/push/v1/push", `{"device":"`+other+`","title":"x"}`); rec.Code != 204 {
		t.Errorf("other device: status %d, want 204", rec.Code)
	}
}

func TestRegisterRateLimitPerIP(t *testing.T) {
	body := `{"token":"` + testToken + `","environment":"production"}`
	t.Run("RemoteAddr, X-Forwarded-For ignored", func(t *testing.T) {
		srv, _, _ := newTestServer(t)
		h := srv.Handler()
		for i := range 30 {
			// A spoofed header must not give a fresh limit when the proxy is not trusted.
			if rec := do(h, "/push/v1/devices", body, "X-Forwarded-For", fmt.Sprintf("10.0.0.%d", i)); rec.Code != 200 {
				t.Fatalf("register %d: status %d", i, rec.Code)
			}
		}
		if rec := do(h, "/push/v1/devices", body, "X-Forwarded-For", "9.9.9.9"); rec.Code != 429 || strings.TrimSpace(rec.Body.String()) != `{"error":"rate_limited"}` {
			t.Errorf("register 31: %d %s, want 429 rate_limited", rec.Code, rec.Body)
		}
	})
	t.Run("trusted proxy uses last X-Forwarded-For entry", func(t *testing.T) {
		srv, _, _ := newTestServer(t)
		srv.trustProxy = true
		h := srv.Handler()
		for i := range 30 {
			if rec := do(h, "/push/v1/devices", body, "X-Forwarded-For", fmt.Sprintf("10.0.0.%d, 1.1.1.1", i)); rec.Code != 200 {
				t.Fatalf("register %d: status %d", i, rec.Code)
			}
		}
		if rec := do(h, "/push/v1/devices", body, "X-Forwarded-For", "1.1.1.1"); rec.Code != 429 {
			t.Errorf("same client: status %d, want 429", rec.Code)
		}
		if rec := do(h, "/push/v1/devices", body, "X-Forwarded-For", "2.2.2.2"); rec.Code != 200 {
			t.Errorf("other client: status %d, want 200", rec.Code)
		}
	})
	t.Run("client IP header wins over X-Forwarded-For", func(t *testing.T) {
		srv, _, _ := newTestServer(t)
		srv.trustProxy = true
		srv.ipHeader = "CF-Connecting-IP"
		h := srv.Handler()
		for i := range 30 {
			if rec := do(h, "/push/v1/devices", body, "CF-Connecting-IP", "2001:db8::1", "X-Forwarded-For", fmt.Sprintf("172.70.0.%d", i)); rec.Code != 200 {
				t.Fatalf("register %d: status %d", i, rec.Code)
			}
		}
		if rec := do(h, "/push/v1/devices", body, "CF-Connecting-IP", "2001:DB8:0::1", "X-Forwarded-For", "172.70.1.1"); rec.Code != 429 {
			t.Errorf("same client: status %d, want 429", rec.Code)
		}
		if rec := do(h, "/push/v1/devices", body, "CF-Connecting-IP", "2001:db8::2", "X-Forwarded-For", "172.70.0.0"); rec.Code != 200 {
			t.Errorf("other client on a used edge IP: status %d, want 200", rec.Code)
		}
		// A header that holds no IP falls back to the trusted X-Forwarded-For entry.
		for i := range 30 {
			if rec := do(h, "/push/v1/devices", body, "CF-Connecting-IP", "not-an-ip", "X-Forwarded-For", "3.3.3.3"); rec.Code != 200 {
				t.Fatalf("fallback register %d: status %d", i, rec.Code)
			}
		}
		if rec := do(h, "/push/v1/devices", body, "X-Forwarded-For", "3.3.3.3"); rec.Code != 429 {
			t.Errorf("fallback: status %d, want 429", rec.Code)
		}
	})
}

func TestRateLimiterRefills(t *testing.T) {
	l := newRateLimiter(2, time.Minute)
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	if !l.allow("k") || !l.allow("k") || l.allow("k") {
		t.Fatal("limit of 2 not enforced")
	}
	now = now.Add(30 * time.Second)
	if !l.allow("k") || l.allow("k") {
		t.Error("half a window should refill exactly one event")
	}
}

func TestLoadConfig(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	body := base64.StdEncoding.EncodeToString(der)
	oneLine := "-----BEGIN PRIVATE KEY-----\\n" + body + "\\n-----END PRIVATE KEY-----"
	env := map[string]string{
		"ORBIT_APNS_KEY":                    oneLine,
		"ORBIT_APNS_KEY_ID":                 "K",
		"ORBIT_APNS_TEAM_ID":                "T",
		"ORBIT_PUSH_RELAY_SEAL_KEY":         base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"ORBIT_PUSH_RELAY_CLIENT_IP_HEADER": " CF-Connecting-IP ",
		"ORBIT_PUSH_RELAY_TRUST_PROXY":      "1",
	}
	getenv := func(k string) string { return env[k] }
	cfg, err := LoadConfig(getenv)
	if err != nil || cfg.Addr != ":8080" || cfg.Topic != "io.coollabs.orbit" || cfg.APNsKey == nil ||
		cfg.ClientIPHeader != "CF-Connecting-IP" || !cfg.TrustProxy || len(cfg.SealKey) != 32 {
		t.Fatalf("LoadConfig = %+v, %v", cfg, err)
	}

	file := filepath.Join(t.TempDir(), "key.p8")
	_ = os.WriteFile(file, []byte("-----BEGIN PRIVATE KEY-----\n"+body+"\n-----END PRIVATE KEY-----\n"), 0o600)
	delete(env, "ORBIT_APNS_KEY")
	env["ORBIT_APNS_KEY_FILE"] = file
	env["ORBIT_APNS_TOPIC"] = "com.example.orbit"
	env["ORBIT_PUSH_RELAY_ADDR"] = "127.0.0.1:9000"
	if cfg, err := LoadConfig(getenv); err != nil || cfg.APNsKey == nil || cfg.Topic != "com.example.orbit" || cfg.Addr != "127.0.0.1:9000" {
		t.Fatalf("LoadConfig with key file = %+v, %v", cfg, err)
	}

	env["ORBIT_PUSH_RELAY_SEAL_KEY"] = base64.StdEncoding.EncodeToString(make([]byte, 16))
	env["ORBIT_APNS_KEY"] = "-----BEGIN PRIVATE KEY-----\nsecretmaterial\n-----END PRIVATE KEY-----"
	delete(env, "ORBIT_APNS_TEAM_ID")
	cfg, err = LoadConfig(getenv)
	for _, name := range []string{"ORBIT_PUSH_RELAY_SEAL_KEY", "ORBIT_APNS_KEY ", "ORBIT_APNS_TEAM_ID"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("err = %v, want it to name %s", err, name)
		}
	}
	if err != nil && strings.Contains(err.Error(), "secretmaterial") {
		t.Errorf("err shows the key: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9000" {
		t.Errorf("Addr = %q on a bad config, want it kept for the healthcheck", cfg.Addr)
	}
}
