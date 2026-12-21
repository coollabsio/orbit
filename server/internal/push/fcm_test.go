package push

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

func fcmConfig(t *testing.T, privateKey string) *config.FCMConfig {
	t.Helper()
	account, _ := json.Marshal(map[string]any{"type": "service_account", "project_id": "orbit-test",
		"client_email": "push@orbit-test.iam.gserviceaccount.com", "private_key": privateKey})
	return &config.FCMConfig{ServiceAccount: config.Secret(account)}
}

func rsaPEM(t *testing.T, bits int) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestFcmTokensAreBase64URLWithColonsOfASaneLength(t *testing.T) {
	token := "cX9" + strings.Repeat("a", 19) + ":APA91b" + strings.Repeat("Z-_9", 34)
	if got, ok := ParseFcmToken(" " + token + "\n"); !ok || got != token {
		t.Fatalf("%q %v", got, ok)
	}
	for _, bad := range []string{"short:token", strings.Repeat("a", 1025), strings.Repeat("a", 40) + "/../x", strings.Repeat("a", 40) + " x"} {
		if _, ok := ParseFcmToken(bad); ok {
			t.Errorf("%q taken", bad)
		}
	}
}

func TestTheFcmMessageShowsTheNoticeWithItsURLAsData(t *testing.T) {
	user := id.New()
	message := fcmMessage(Notice{Title: "Ada in #general", Body: "Hello", URL: "/chat/1?thread=2", Tag: "chat:1",
		Sound: "message"}, user)
	body, _ := jsonx.Marshal(message.Body("device-token"))
	// The keys are sorted.
	want := `{"message":{"android":{"notification":{"channel_id":"default","sound":"default","tag":"chat:1"},` +
		`"priority":"high","ttl":"86400s"},"data":{"url":"/chat/1?thread=2","user_id":"` + user.String() + `"},` +
		`"notification":{"body":"Hello","title":"Ada in #general"},"token":"device-token"}}`
	if string(body) != want {
		t.Fatalf("body\n got %s\nwant %s", body, want)
	}
	if _, ok := message.Message["token"]; ok {
		t.Fatal("Body changed the shared message")
	}
}

func TestFcmRefusalsRemoveOnlyDeadTokens(t *testing.T) {
	fcmError := func(status int, code string) []byte {
		body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": status, "status": code, "details": []any{
			map[string]any{"@type": "type.googleapis.com/google.firebase.fcm.v1.FcmError", "errorCode": code}}}})
		return body
	}
	badField := func(field string) []byte {
		body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": 400, "status": "INVALID_ARGUMENT", "details": []any{
			map[string]any{"@type": "type.googleapis.com/google.rpc.BadRequest",
				"fieldViolations": []any{map[string]any{"field": field, "description": "bad"}}}}}})
		return body
	}
	cases := []struct {
		status int
		body   []byte
		kind   SendKind
		reason string
	}{
		{404, fcmError(404, "UNREGISTERED"), Gone, ""},
		{400, fcmError(400, "INVALID_ARGUMENT"), Gone, ""},
		{403, fcmError(403, "SENDER_ID_MISMATCH"), Gone, ""},
		{400, badField("message.token"), Gone, ""},
		// A mistake in the message itself: the phones stay.
		{400, badField("message.android.ttl"), Failed, "FCM status 400 INVALID_ARGUMENT"},
		{401, fcmError(401, "UNAUTHENTICATED"), Busy, "FCM status 401 UNAUTHENTICATED"},
		{503, fcmError(503, "UNAVAILABLE"), Busy, "FCM status 503 UNAVAILABLE"},
		{429, fcmError(429, "QUOTA_EXCEEDED"), Busy, "FCM status 429 QUOTA_EXCEEDED"},
		{403, []byte("not json"), Failed, "FCM status 403 "},
	}
	for _, c := range cases {
		got := fcmRefusal(c.status, c.body)
		if got.Kind != c.kind || c.kind != Gone && got.Reason != c.reason {
			t.Errorf("%d %s: %v %q, want %v %q", c.status, c.body, got.Kind, got.Reason, c.kind, c.reason)
		}
	}
}

func TestAServiceAccountWithoutAnRSAKeyIsRefusedWithoutShowingIt(t *testing.T) {
	_, small := rsaPEM(t, 1024)
	for _, bad := range []*config.FCMConfig{
		fcmConfig(t, "-----BEGIN PRIVATE KEY-----\nc2VjcmV0\n-----END PRIVATE KEY-----"),
		{ServiceAccount: "secret-value"},
		fcmConfig(t, small),
	} {
		_, err := NewFcmClient(bad)
		if err == nil {
			t.Fatal("a bad service account was taken")
		}
		if strings.Contains(err.Error(), "c2VjcmV0") || strings.Contains(err.Error(), "secret-value") {
			t.Fatalf("the error shows the secret: %v", err)
		}
	}
	_, key := rsaPEM(t, 2048)
	var account map[string]any
	_ = json.Unmarshal([]byte(fcmConfig(t, key).ServiceAccount), &account)
	account["project_id"] = "../other"
	wrong, _ := json.Marshal(account)
	if _, err := NewFcmClient(&config.FCMConfig{ServiceAccount: config.Secret(wrong)}); err == nil {
		t.Fatal("a project id with a path was taken")
	}
	if _, err := NewFcmClient(fcmConfig(t, key)); err != nil {
		t.Fatal(err)
	}
}

// fakeGoogle is the token endpoint and FCM: it records each token request's form and each send's bearer and body.
type fakeGoogle struct {
	mu            sync.Mutex
	tokenRequests []string
	sends         []fakeSend
	// The answers to the sends, first to last; then 200.
	answers []fakeAnswer
}

type fakeSend struct {
	bearer string
	body   map[string]any
}

type fakeAnswer struct {
	status int
	body   string
}

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/token":
		g.tokenRequests = append(g.tokenRequests, string(body))
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-" + string(rune('0'+len(g.tokenRequests))),
			"expires_in": 3599, "token_type": "Bearer"})
	case "/v1/projects/orbit-test/messages:send":
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		g.sends = append(g.sends, fakeSend{r.Header.Get("authorization"), decoded})
		answer := fakeAnswer{200, `{"name":"projects/orbit-test/messages/1"}`}
		if len(g.answers) > 0 {
			answer, g.answers = g.answers[0], g.answers[1:]
		}
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	default:
		http.NotFound(w, r)
	}
}

func TestTheFcmClientSignsInWithTheServiceAccountKeepsTheTokenAndSends(t *testing.T) {
	google := &fakeGoogle{}
	server := httptest.NewServer(google)
	defer server.Close()
	key, keyPEM := rsaPEM(t, 2048)
	client, err := newFcmClient(fcmConfig(t, keyPEM), fcmEndpoints{token: server.URL + "/token", fcm: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	message := fcmMessage(Notice{Title: "Ada", Body: "Hello", URL: "/chat/1", Tag: "chat:1", Sound: "message"}, id.New())
	for _, token := range []string{"phone-1", "phone-2"} {
		if err := client.Send(ctx, FcmDevice{Token: token}, message); err != nil {
			t.Fatal(err)
		}
	}
	// One access token for both pushes, from a JWT signed with the key.
	if len(google.tokenRequests) != 1 {
		t.Fatalf("%d token requests", len(google.tokenRequests))
	}
	if !strings.HasPrefix(google.tokenRequests[0], "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion=") {
		t.Fatalf("form %s", google.tokenRequests[0])
	}
	form, _ := url.ParseQuery(google.tokenRequests[0])
	parts := strings.Split(form.Get("assertion"), ".")
	if string(mustDecode(t, parts[0])) != `{"alg":"RS256","typ":"JWT"}` {
		t.Fatalf("header %s", mustDecode(t, parts[0]))
	}
	var claims map[string]any
	_ = json.Unmarshal(mustDecode(t, parts[1]), &claims)
	if claims["iss"] != "push@orbit-test.iam.gserviceaccount.com" || claims["scope"] != fcmScope ||
		claims["aud"] != server.URL+"/token" || claims["exp"].(float64)-claims["iat"].(float64) != 3600 {
		t.Fatalf("claims %v", claims)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], mustDecode(t, parts[2])); err != nil {
		t.Fatal(err)
	}
	if len(google.sends) != 2 || google.sends[0].bearer != "Bearer access-1" ||
		google.sends[1].body["message"].(map[string]any)["token"] != "phone-2" {
		t.Fatalf("sends %v", google.sends)
	}

	// A dead token is gone; a refused access token is made again for the next push.
	google.answers = []fakeAnswer{
		{404, `{"error":{"code":404,"status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`},
		{401, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`},
	}
	if kind, _ := sendKind(client.Send(ctx, FcmDevice{Token: "dead"}, message)); kind != Gone {
		t.Fatalf("dead: %v", kind)
	}
	if kind, _ := sendKind(client.Send(ctx, FcmDevice{Token: "phone-1"}, message)); kind != Busy {
		t.Fatalf("401: %v", kind)
	}
	if err := client.Send(ctx, FcmDevice{Token: "phone-1"}, message); err != nil {
		t.Fatal(err)
	}
	if len(google.tokenRequests) != 2 || google.sends[len(google.sends)-1].bearer != "Bearer access-2" {
		t.Fatalf("token requests %d, last bearer %s", len(google.tokenRequests), google.sends[len(google.sends)-1].bearer)
	}
}
