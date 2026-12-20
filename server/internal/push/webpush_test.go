package push

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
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
