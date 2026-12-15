package push

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func mustDecode(t *testing.T, value string) []byte {
	t.Helper()
	decoded, ok := Decode(value)
	if !ok {
		t.Fatalf("decode %q", value)
	}
	return decoded
}

// The example of RFC 8291, appendix A.
func TestEncryptionMatchesTheExampleOfRFC8291(t *testing.T) {
	sender, err := ecdh.P256().NewPrivateKey(mustDecode(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	uaPublic := mustDecode(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	auth := mustDecode(t, "BTBZMqHH6r4Tts7J_aSIgg")
	var salt [16]byte
	copy(salt[:], mustDecode(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	body, ok := Encrypt(uaPublic, auth, []byte("When I grow up, I want to be a watermelon"), sender, salt)
	if !ok {
		t.Fatal("encrypt failed")
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmY" +
		"WAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexS" +
		"gSxsj_Qulcy4a-fN"
	if got := base64URL.EncodeToString(body); got != want {
		t.Fatalf("body:\n got %s\nwant %s", got, want)
	}
	if _, ok := Encrypt([]byte("not a point"), auth, []byte("x"), sender, salt); ok {
		t.Fatal("a key that is no point encrypted")
	}
}

// verifyES256 checks a compact JWT against key and returns its decoded header and claims.
func verifyES256(t *testing.T, token string, key *ecdsa.PublicKey) (header, claims map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", token)
	}
	signature := mustDecode(t, parts[2])
	if len(signature) != 64 {
		t.Fatalf("signature of %d bytes", len(signature))
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])
	if !ecdsa.Verify(key, digest[:], r, s) {
		t.Fatal("signature does not verify")
	}
	for i, target := range []*map[string]any{&header, &claims} {
		if err := json.Unmarshal(mustDecode(t, parts[i]), target); err != nil {
			t.Fatal(err)
		}
	}
	return header, claims
}

func TestTheVapidTokenIsSignedByTheKeyItNames(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	header := VapidAuthorization(key, "https://push.example", "mailto:a@b.example", 99)
	token, named, ok := strings.Cut(strings.TrimPrefix(header, "vapid t="), ", k=")
	if !ok || !strings.HasPrefix(header, "vapid t=") || named != PublicKey(key) {
		t.Fatalf("header %q", header)
	}
	if len(named) != 87 {
		t.Fatalf("public key %q: not an uncompressed point", named)
	}
	jwtHeader, claims := verifyES256(t, token, &key.PublicKey)
	if jwtHeader["alg"] != "ES256" || jwtHeader["typ"] != "JWT" ||
		claims["aud"] != "https://push.example" || claims["exp"] != 99.0 || claims["sub"] != "mailto:a@b.example" {
		t.Fatalf("header %v claims %v", jwtHeader, claims)
	}
	// The claims are signed with sorted keys.
	if got := string(mustDecode(t, strings.Split(token, ".")[1])); got != `{"aud":"https://push.example","exp":99,"sub":"mailto:a@b.example"}` {
		t.Fatalf("claims bytes %s", got)
	}
}

func TestDecodeIsStrictBase64URL(t *testing.T) {
	for _, bad := range []string{"BTBZMqHH6r4Tts7J_aSIgh", "BTBZ\nMqHH6r4Tts7J_aSIgg", "BTBZMqHH6r4Tts7J/aSIgg", "a"} {
		if _, ok := Decode(bad); ok {
			t.Errorf("%q decoded", bad)
		}
	}
	if got, ok := Decode("BTBZMqHH6r4Tts7J_aSIgg=="); !ok || len(got) != 16 {
		t.Errorf("padded: %v %v", got, ok)
	}
}

func TestOnlyThePushServicesOfBrowserVendorsAreEndpoints(t *testing.T) {
	for _, allowed := range []string{
		"https://fcm.googleapis.com/fcm/send/abc",
		"https://updates.push.services.mozilla.com/wpush/v2/abc",
		"https://db5p.notify.windows.com/w/?token=abc",
		"https://web.push.apple.com/abc",
		"https://jmt17.google.com/fcm/send/abc",
		"https://updates-autopush.stage.mozaws.net/wpush/v2/abc",
		"https://updates-autopush.dev.mozaws.net/wpush/v2/abc",
		// The url crate lowercases the host and drops the default port.
		"https://FCM.googleapis.com/fcm/send/abc",
		"https://fcm.googleapis.com:443/fcm/send/abc",
	} {
		if !AllowedEndpoint(allowed) {
			t.Errorf("refused %s", allowed)
		}
	}
	for _, refused := range []string{
		"http://fcm.googleapis.com/fcm/send/abc",
		"https://fcm.googleapis.com:8443/fcm/send/abc",
		"https://fcm.googleapis.com.evil.example/abc",
		"https://evilpush.apple.com/abc",
		"https://evil.jmt17.google.com/abc",
		"https://evil.updates-autopush.stage.mozaws.net/abc",
		"https://evil.mozaws.net/abc",
		"https://127.0.0.1/abc",
		"https://localhost/abc",
		"not a url",
	} {
		if AllowedEndpoint(refused) {
			t.Errorf("allowed %s", refused)
		}
	}
}

func TestALongTitleAndBodyAreCutToFitAPush(t *testing.T) {
	if short("héllo", 5) != "héllo" || short("héllo!", 5) != "héll…" {
		t.Fatalf("short: %q %q", short("héllo", 5), short("héllo!", 5))
	}
	notice := Notice{Title: strings.Repeat("t", 2000), Body: strings.Repeat("é", 2000), URL: "/activity",
		Tag: "inbox:1", Sound: "mention"}.clamped()
	if n := len([]rune(notice.Title)); n != titleChars {
		t.Fatalf("title of %d", n)
	}
	if n := len([]rune(notice.Body)); n != bodyChars || !strings.HasSuffix(notice.Body, "…") {
		t.Fatalf("body of %d", n)
	}
	if notice.clamped() != notice {
		t.Fatal("clamping again changed it")
	}
}

func TestAChatMessageNotifiesByTheMembersLevelAndWhatItIsToThem(t *testing.T) {
	base := chatAudience{notify: "mentions"}
	cases := []struct {
		name     string
		audience chatAudience
		kind     Kind
	}{
		{"plain", base, ""},
		{"all", chatAudience{notify: "all"}, ChannelMessages},
		{"mentioned", chatAudience{notify: "mentions", mentioned: true}, ChatMentions},
		{"dm", chatAudience{notify: "mentions", dm: true}, DirectMessages},
		// A reply in a thread: for its followers only, also in a channel set to "all".
		{"reply", chatAudience{notify: "all", threadOnly: true}, ""},
		{"reply followed", chatAudience{notify: "all", threadOnly: true, following: true}, ThreadReplies},
		{"reply mentioned", chatAudience{notify: "all", threadOnly: true, mentioned: true}, ChatMentions},
		// Muted wins over everything.
		{"muted dm", chatAudience{notify: "muted", dm: true}, ""},
		{"muted mention", chatAudience{notify: "muted", mentioned: true}, ""},
		{"muted followed", chatAudience{notify: "muted", threadOnly: true, following: true}, ""},
	}
	for _, c := range cases {
		kind, ok := chatKind(c.audience)
		if ok != (c.kind != "") || ok && kind != c.kind {
			t.Errorf("%s: %q %v, want %q", c.name, kind, ok, c.kind)
		}
	}
}

func TestApnsTokensAreHexOfASaneLength(t *testing.T) {
	if got, ok := ParseApnsToken(" " + strings.Repeat("AB", 32) + " "); !ok || got != strings.Repeat("ab", 32) {
		t.Fatalf("%q %v", got, ok)
	}
	for _, bad := range []string{"abc", strings.Repeat("a", 65), strings.Repeat("zz", 32), strings.Repeat("ab", 101)} {
		if _, ok := ParseApnsToken(bad); ok {
			t.Errorf("%q taken", bad)
		}
	}
}

func TestTheApnsPayloadShowsTheNoticeAndTheCollapseIDFits(t *testing.T) {
	notice := Notice{Title: "Ada in #general", Body: "Hello <b>", URL: "/chat/1", Tag: "chat:" + strings.Repeat("x", 62) + "é",
		Sound: "message"}
	user := id.New()
	message := apnsMessage(notice, user)
	want := `{"aps":{"alert":{"body":"Hello <b>","title":"Ada in #general"},"sound":"default","thread-id":"` + notice.Tag +
		`"},"url":"/chat/1","user_id":"` + user.String() + `"}`
	if string(message.Payload) != want {
		t.Fatalf("payload\n got %s\nwant %s", message.Payload, want)
	}
	// Cut at 64 bytes, without splitting a character.
	if message.CollapseID != "chat:"+strings.Repeat("x", 59) {
		t.Fatalf("collapse id %q", message.CollapseID)
	}
}

func p8(t *testing.T, key *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestTheProviderTokenNamesTheKeyAndTheTeamAndIsKept(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	client, err := NewApnsClient(&config.APNSConfig{Key: config.Secret(p8(t, key)), KeyID: "KEY1234567",
		TeamID: "TEAM123456", Topic: "io.coollabs.orbit"})
	if err != nil {
		t.Fatal(err)
	}
	token := client.credentials.currentToken()
	if client.credentials.currentToken() != token {
		t.Fatal("the token was not kept")
	}
	header, claims := verifyES256(t, token, &key.PublicKey)
	if len(header) != 2 || header["alg"] != "ES256" || header["kid"] != "KEY1234567" || claims["iss"] != "TEAM123456" {
		t.Fatalf("header %v claims %v", header, claims)
	}
	client.credentials.expired("another token")
	if client.credentials.currentToken() != token {
		t.Fatal("another token's expiry dropped this one")
	}
	client.credentials.expired(token)
	if client.credentials.token != "" {
		t.Fatal("an expired token was kept")
	}
	if _, err := NewApnsClient(&config.APNSConfig{Key: "not a key"}); err == nil {
		t.Fatal("a key that is no .p8 was taken")
	}
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(rsaKey)
	if _, err := NewApnsClient(&config.APNSConfig{Key: config.Secret(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}); err == nil {
		t.Fatal("an RSA key was taken for APNs")
	}
}
