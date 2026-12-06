package identity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// rustPasskey is a passkey that Orbit 0.5.1 stored after a Chromium virtual authenticator registered it.
const rustPasskey = `{"cred":{"cred_id":"CSRM4WWk5expNl8ZZurzKGrsUxrxX91NATaxwle13sk","cred":{"type_":"ES256","key":{"EC_EC2":{"curve":"SECP256R1","x":"9bsB8GAlSyvp56nGYfw7J3_WKrIRktCFSnvuT8NZg6A","y":"-IgQaxd9aTBLHFDEuQuduCtJbWKHdsPt2vu_hmEgeI0"}}},"counter":4,"transports":null,"user_verified":true,"backup_eligible":false,"backup_state":false,"registration_policy":"required","extensions":{"cred_protect":"Ignored","hmac_create_secret":"NotRequested","appid":"NotRequested","cred_props":{"Unsigned":{"rk":true}}},"attestation":{"data":"None","metadata":"None"},"attestation_format":"none"}}`

// A passkey that Orbit 0.5.1 stored reads and writes back byte for byte, and its key survives the trip through COSE.
func TestRustPasskeyRoundTrips(t *testing.T) {
	var passkey rsPasskey
	if err := json.Unmarshal([]byte(rustPasskey), &passkey); err != nil {
		t.Fatal(err)
	}
	written, err := marshal(passkey)
	if err != nil || string(written) != rustPasskey {
		t.Fatalf("%s %v", written, err)
	}
	cose, err := passkey.Cred.Cred.coseBytes()
	if err != nil {
		t.Fatal(err)
	}
	back, err := rsCOSEKeyFrom(cose)
	if err != nil || back.Type != "ES256" || !bytes.Equal(back.Key, passkey.Cred.Cred.Key) {
		t.Fatalf("%s %s %v", back.Type, back.Key, err)
	}
}

// softAuthenticator is an ES256 platform authenticator with user verification.
type softAuthenticator struct {
	key     *ecdsa.PrivateKey
	credID  []byte
	rpID    string
	origin  string
	counter uint32
	userID  []byte
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (a *softAuthenticator) authData(attested bool) []byte {
	rpHash := sha256.Sum256([]byte(a.rpID))
	data := append([]byte{}, rpHash[:]...)
	flags := byte(0x01 | 0x04) // user present, user verified
	if attested {
		flags |= 0x40
	}
	data = append(data, flags)
	data = binary.BigEndian.AppendUint32(data, a.counter)
	if attested {
		data = append(data, make([]byte, 16)...) // AAGUID
		data = binary.BigEndian.AppendUint16(data, uint16(len(a.credID)))
		data = append(data, a.credID...)
		cose, _ := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
			PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.EllipticKey), Algorithm: -7},
			Curve:         1, XCoord: a.key.X.FillBytes(make([]byte, 32)), YCoord: a.key.Y.FillBytes(make([]byte, 32))})
		data = append(data, cose...)
	}
	return data
}

func (a *softAuthenticator) clientData(kind, challenge string) []byte {
	data, _ := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": a.origin, "crossOrigin": false})
	return data
}

func (a *softAuthenticator) create(challenge string) map[string]any {
	attestation, _ := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": a.authData(true)})
	return map[string]any{"id": b64url(a.credID), "rawId": b64url(a.credID), "type": "public-key",
		"clientExtensionResults": map[string]any{"credProps": map[string]any{"rk": true}},
		"response": map[string]any{"clientDataJSON": b64url(a.clientData("webauthn.create", challenge)),
			"attestationObject": b64url(attestation)}}
}

func (a *softAuthenticator) get(challenge string) map[string]any {
	auth := a.authData(false)
	client := a.clientData("webauthn.get", challenge)
	hash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, auth...), hash[:]...))
	signature, _ := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	return map[string]any{"id": b64url(a.credID), "rawId": b64url(a.credID), "type": "public-key",
		"clientExtensionResults": map[string]any{},
		"response": map[string]any{"clientDataJSON": b64url(client), "authenticatorData": b64url(auth),
			"signature": b64url(signature), "userHandle": b64url(a.userID)}}
}

func jsonText(v any) string { data, _ := json.Marshal(v); return string(data) }

// The app sign-in flow: register, sign in, a replayed counter is refused, and the app's sign-in ends
// at /api/v1/auth/providers/exchange with the verifier that started it.
func TestPasskeyCeremonies(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		userID := passwordUser(t, database, "ada@example.com")
		router := server(database)
		b := &browser{t: t, router: router}
		b.call("POST", "/api/v1/auth/login", login)
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		credID := make([]byte, 32)
		_, _ = rand.Read(credID)
		auth := &softAuthenticator{key: key, credID: credID, rpID: "orbit.example", origin: "https://orbit.example",
			counter: 1, userID: userHandle(userID)}

		status, started, _ := b.call("POST", "/api/v1/auth/passkeys/register/start", `{"password":"password"}`)
		if status != http.StatusOK {
			t.Fatalf("register start: %d %v", status, started)
		}
		challenge := started["options"].(map[string]any)["publicKey"].(map[string]any)["challenge"].(string)
		status, finished, _ := b.call("POST", "/api/v1/auth/passkeys/register/finish", jsonText(map[string]any{
			"challenge_token": started["challenge_token"], "name": "Laptop", "credential": auth.create(challenge)}))
		if status != http.StatusCreated {
			t.Fatalf("register finish: %d %v", status, finished)
		}

		signIn := func(counter uint32) (int, map[string]any) {
			auth.counter = counter
			fresh := &browser{t: t, router: router}
			_, start, _ := fresh.call("POST", "/api/v1/auth/passkey/login/start", "")
			challenge := start["options"].(map[string]any)["publicKey"].(map[string]any)["challenge"].(string)
			status, body, _ := fresh.call("POST", "/api/v1/auth/passkey/login/finish", jsonText(map[string]any{
				"challenge_token": start["challenge_token"], "credential": auth.get(challenge)}))
			return status, body
		}
		if status, body := signIn(2); status != http.StatusOK {
			t.Fatalf("sign in: %d %v", status, body)
		}
		if status, body := signIn(2); status == http.StatusOK {
			t.Fatalf("a replayed counter signed in: %v", body)
		}

		// The app: start with a challenge, the web page proves the passkey, the app trades the handoff.
		app := &browser{t: t, router: router, bearer: "none"}
		status, appStart, _ := app.call("POST", "/api/v1/auth/passkey/app/start",
			`{"code_challenge":"`+testChallenge+`","redirect":"`+AppRedirect+`"}`)
		if status != http.StatusOK {
			t.Fatalf("app start: %d %v", status, appStart)
		}
		_, flow, _ := strings.Cut(appStart["authorize_url"].(string), "#flow=")
		page := &browser{t: t, router: router}
		_, start, _ := page.call("POST", "/api/v1/auth/passkey/login/start", "")
		auth.counter = 3
		challenge = start["options"].(map[string]any)["publicKey"].(map[string]any)["challenge"].(string)
		status, finish, _ := page.call("POST", "/api/v1/auth/passkey/app/finish", jsonText(map[string]any{
			"flow": flow, "challenge_token": start["challenge_token"], "credential": auth.get(challenge)}))
		if status != http.StatusOK || page.cookie != "" {
			t.Fatalf("app finish: %d %v (cookie %q)", status, finish, page.cookie)
		}
		redirect, _ := url.Parse(finish["redirect_url"].(string))
		handoff := redirect.Query().Get("handoff")
		if status, body := exchangeHandoff(app, handoff, "wrong-verifier-xxxxxxxxxxxxxxxxxxxxxxxxxxxxx"); status != http.StatusBadRequest {
			t.Fatalf("another verifier: %d %v", status, body)
		}
		// The wrong verifier used the handoff up; a new one signs in.
		_, start, _ = page.call("POST", "/api/v1/auth/passkey/login/start", "")
		_, appStart, _ = app.call("POST", "/api/v1/auth/passkey/app/start",
			`{"code_challenge":"`+testChallenge+`","redirect":"`+AppRedirect+`"}`)
		_, flow, _ = strings.Cut(appStart["authorize_url"].(string), "#flow=")
		auth.counter = 4
		challenge = start["options"].(map[string]any)["publicKey"].(map[string]any)["challenge"].(string)
		_, finish, _ = page.call("POST", "/api/v1/auth/passkey/app/finish", jsonText(map[string]any{
			"flow": flow, "challenge_token": start["challenge_token"], "credential": auth.get(challenge)}))
		redirect, _ = url.Parse(finish["redirect_url"].(string))
		status, body := exchangeHandoff(app, redirect.Query().Get("handoff"), testVerifier)
		if status != http.StatusOK || body["session_token"] == nil || body["user"].(map[string]any)["id"] != userID.String() {
			t.Fatalf("app exchange: %d %v", status, body)
		}
	})
}
