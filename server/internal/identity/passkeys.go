package identity

// Adding passkeys in the account settings and signing in with one, in the browser and for the Orbit app.
// go-webauthn's protocol package does the cryptographic part, and this file adds the checks that webauthn-rs
// made in Orbit 0.5.1, in its order.

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
)

// passkeyService is the WebAuthn relying party (relying_party); nil when the public origin's host is not a domain
// name (browsers refuse passkeys for IP addresses).
type passkeyService struct {
	origin string // the origin the browser reports: scheme://host[:port]
	rpID   string
}

func newPasskeyService(publicOrigin string) *passkeyService {
	u, err := url.Parse(publicOrigin)
	if err != nil || u.Hostname() == "" || isIP(u.Hostname()) || u.Scheme == "" {
		return nil
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	return &passkeyService{origin: origin, rpID: strings.ToLower(u.Hostname())}
}

// passkeyTimeout is the ceremony timeout in the options (milliseconds).
const passkeyTimeout = 300000

// The algorithms start_passkey_registration offers, in order.
var passkeyAlgorithms = []string{"ES256", "ES384", "RS256"}

func newChallenge() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// userHandle is the passkey's user handle: the 16 bytes of the user's UUID.
func userHandle(userID id.ID) []byte {
	raw, _ := hexUUID(userID.String())
	return raw
}

func hexUUID(text string) ([]byte, bool) {
	clean := strings.ReplaceAll(text, "-", "")
	if len(clean) != 32 {
		return nil, false
	}
	out := make([]byte, 16)
	for i := 0; i < 16; i++ {
		hi, ok1 := hexNibble(clean[2*i])
		lo, ok2 := hexNibble(clean[2*i+1])
		if !ok1 || !ok2 {
			return nil, false
		}
		out[i] = hi<<4 | lo
	}
	return out, true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// credentialKey is how user_passkeys.credential_id stores a credential ID.
func credentialKey(credentialID []byte) string { return b64(credentialID) }

// PasskeyRecord is a passkey as the account's Security page lists it.
type PasskeyRecord struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	CreatedAt  timestamp.Millis  `json:"created_at"`
	LastUsedAt *timestamp.Millis `json:"last_used_at"`
}

// PasskeyChallenge is the browser options of a passkey ceremony and the token to finish it with.
type PasskeyChallenge struct {
	ChallengeToken string `json:"challenge_token"`
	Options        any    `json:"options"`
}

// Pending payloads (the Pending enum's variants).
type pendingPasskeyRegistration struct {
	Kind   string `json:"kind"`
	UserID id.ID  `json:"user_id"`
	State  struct {
		RS rsRegistrationState `json:"rs"`
	} `json:"state"`
}

type pendingPasskeyLogin struct {
	Kind  string `json:"kind"`
	State struct {
		AST rsAuthenticationState `json:"ast"`
	} `json:"state"`
}

// AppSignIn is a passkey sign-in the Orbit app started, from start to exchange.
type AppSignIn struct {
	// S256 of the verifier the app keeps; the exchange must bring the verifier.
	ClientChallenge string `json:"client_challenge"`
	// An allowlisted app URI: {redirect}?handoff=…
	Redirect string `json:"redirect"`
}

type pendingAppSignIn struct {
	Kind string    `json:"kind"`
	Flow AppSignIn `json:"flow"`
}

type pendingPasskeyHandoff struct {
	Kind      string    `json:"kind"`
	Flow      AppSignIn `json:"flow"`
	PasskeyID id.ID     `json:"passkey_id"`
	UserID    id.ID     `json:"user_id"`
	Passkey   rsPasskey `json:"passkey"`
}

// storedPasskey is StoredPasskey: a stored passkey with the user it belongs to.
type storedPasskey struct {
	ID      id.ID
	UserID  id.ID
	Passkey rsPasskey
}

func unavailable() *httpx.Error {
	return httpx.NewError(http.StatusConflict, "passkeys_unavailable", "Passkeys are not available",
		"Passkeys need Orbit to be opened at a domain name, not an IP address.")
}

func invalidPasskey() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_passkey", "Passkey not accepted",
		"The passkey could not be verified. Try again.")
}

func rejected() *httpx.Error {
	return httpx.NewError(http.StatusUnauthorized, "invalid_passkey", "Authentication failed",
		"This passkey cannot sign in here. It may have been removed from your account.")
}

const (
	appStart = "/api/v1/auth/passkey/app/start"
	// appSignInPath is the web page that asks for the passkey and sends the browser back to the app.
	appSignInPath = "/login/app"
	// appSignInLifetimeMillis: opening the browser and choosing a passkey can take longer than five minutes.
	appSignInLifetimeMillis = 10 * 60 * 1000
)

// registerPasskeys adds the passkey routes.
func (h *routes) registerPasskeys(r *httpx.Router) {
	r.Handle("GET /api/v1/auth/passkeys", h.listPasskeys)
	r.Handle("POST /api/v1/auth/passkeys/register/start", h.startPasskeyRegistration)
	r.Handle("POST /api/v1/auth/passkeys/register/finish", h.finishPasskeyRegistration)
	r.Handle("DELETE /api/v1/auth/passkeys/{id}", h.deletePasskey)
	r.Handle("POST /api/v1/auth/passkey/login/start", h.startPasskeyLogin)
	r.Handle("POST /api/v1/auth/passkey/login/finish", h.finishPasskeyLogin)
	r.Handle("POST /api/v1/auth/passkey/app/start", h.startAppPasskeySignIn)
	r.Handle("POST /api/v1/auth/passkey/app/finish", h.finishAppPasskeySignIn)
}

func (h *routes) listPasskeys(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	records, err := h.store.ListPasskeys(c.Context(), s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(records)
}

func (h *routes) startPasskeyRegistration(c *httpx.Ctx) error {
	var body struct {
		Password *string `json:"password"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if h.passkeys == nil {
		return unavailable()
	}
	if err := h.confirmIdentity(c, s, body.Password); err != nil {
		return err
	}
	ctx := c.Context()
	existing, err := h.store.PasskeysOf(ctx, s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	challenge := newChallenge()
	pending := pendingPasskeyRegistration{Kind: KindPasskeyRegistration, UserID: s.User.ID}
	pending.State.RS = rsRegistrationState{Policy: "required", ExcludeCredentials: []rsBytes{}, Challenge: challenge,
		CredentialAlgorithms: passkeyAlgorithms, AuthenticatorAttachment: json.RawMessage("null"),
		Extensions: json.RawMessage(passkeyRegistrationExtensions), AllowSynchronisedAuthenticators: true}
	exclude := []map[string]any{}
	for _, p := range existing {
		pending.State.RS.ExcludeCredentials = append(pending.State.RS.ExcludeCredentials, p.Cred.CredID)
		exclude = append(exclude, map[string]any{"id": b64(p.Cred.CredID), "type": "public-key"})
	}
	params := []map[string]any{}
	for _, alg := range passkeyAlgorithms {
		params = append(params, map[string]any{"alg": coseAlgorithms[alg], "type": "public-key"})
	}
	// Ask for a discoverable credential: signing in starts without an email, so the passkey must name the account.
	// "preferred", not "required": Enpass hands a request with both this and user verification required to iCloud
	// Keychain. Password managers and phones make discoverable passkeys anyway; finishing refuses one that is not.
	// credProtect and uvm are left out (keep_standard_extensions).
	options := map[string]any{"publicKey": map[string]any{
		"attestation": "none",
		"authenticatorSelection": map[string]any{"requireResidentKey": false, "residentKey": "preferred",
			"userVerification": "required"},
		"challenge":          b64(challenge),
		"excludeCredentials": exclude,
		"extensions":         map[string]any{"credProps": true},
		"pubKeyCredParams":   params,
		"rp":                 map[string]any{"id": h.passkeys.rpID, "name": "Orbit"},
		"timeout":            passkeyTimeout,
		"user": map[string]any{"displayName": s.User.DisplayName, "id": b64(userHandle(s.User.ID)),
			"name": s.User.Email},
	}}
	token, err := h.pending.Insert(ctx, pending)
	if err != nil {
		return httpx.Internal(err)
	}
	if token == "" {
		return busy()
	}
	return c.OK(PasskeyChallenge{ChallengeToken: token, Options: options})
}

func (h *routes) finishPasskeyRegistration(c *httpx.Ctx) error {
	var body struct {
		ChallengeToken string          `json:"challenge_token"`
		Name           string          `json:"name"`
		Credential     json.RawMessage `json:"credential"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if h.passkeys == nil {
		return unavailable()
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || chars(name) > 64 {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_passkey_name", "Invalid name",
			"Give the passkey a name of 1 to 64 characters.")
	}
	ctx := c.Context()
	taken, err := h.pending.Take(ctx, body.ChallengeToken)
	if err != nil {
		return httpx.Internal(err)
	}
	var pending pendingPasskeyRegistration
	if !taken.Decode(KindPasskeyRegistration, &pending) || pending.UserID != s.User.ID {
		return invalidPasskey()
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(body.Credential)
	if err != nil {
		return invalidPasskey()
	}
	// The browser says whether the passkey can name the account (credProps). Without that it could never sign in.
	if props := parsed.ClientExtensionResults.CredProps; props != nil && props.RK != nil && !*props.RK {
		return httpx.NewError(http.StatusUnprocessableEntity, "passkey_not_discoverable", "Passkey cannot sign in",
			"This security key saved a passkey that cannot sign in without an email. Use a password manager, "+
				"your phone or your computer instead.")
	}
	passkey, ok := h.passkeys.finishRegistration(parsed, pending.State.RS)
	if !ok {
		return invalidPasskey()
	}
	record, err := h.store.SavePasskey(ctx, s.User.ID, name, passkey, c.RequestID(), timestamp.Now())
	if errors.Is(err, errPasskeyExists) {
		return httpx.NewError(http.StatusConflict, "passkey_exists", "Passkey already added",
			"This passkey is already added.")
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return c.Created(record)
}

// finishRegistration checks a registration: the checks of webauthn-rs,
// then the new passkey in its stored form.
func (p *passkeyService) finishRegistration(parsed *protocol.ParsedCredentialCreationData,
	state rsRegistrationState) (rsPasskey, bool) {
	params := make([]protocol.CredentialParameter, 0, len(state.CredentialAlgorithms))
	for _, alg := range state.CredentialAlgorithms {
		if n, ok := coseAlgorithms[alg]; ok {
			params = append(params, protocol.CredentialParameter{Type: protocol.PublicKeyCredentialType,
				Algorithm: webauthncose.COSEAlgorithmIdentifier(n)})
		}
	}
	required := state.Policy == "required"
	if _, err := parsed.Verify(b64(state.Challenge), p.rpID, []string{p.origin}, nil, nil,
		protocol.TopOriginImplicitVerificationMode, false, required, true, nil, params, protocol.AttestationPolicy{},
		protocol.SignaturePolicy{}); err != nil {
		return rsPasskey{}, false
	}
	object := parsed.Response.AttestationObject
	auth := object.AuthData
	key, err := rsCOSEKeyFrom(auth.AttData.CredentialPublicKey)
	if err != nil {
		return rsPasskey{}, false
	}
	allowed := false
	for _, alg := range state.CredentialAlgorithms {
		allowed = allowed || alg == key.Type
	}
	backupEligible, backupState := auth.Flags.HasBackupEligible(), auth.Flags.HasBackupState()
	if !allowed || !state.AllowSynchronisedAuthenticators && backupEligible || backupState && !backupEligible {
		return rsPasskey{}, false
	}
	for _, excluded := range state.ExcludeCredentials {
		if bytes.Equal(excluded, auth.AttData.CredentialID) {
			return rsPasskey{}, false
		}
	}
	format, attestation, ok := rsAttestation(object)
	if !ok {
		return rsPasskey{}, false
	}
	transports := json.RawMessage("null")
	if format == "packed" || format == "tpm" {
		if len(parsed.Response.Transports) > 0 {
			names := make([]string, 0, len(parsed.Response.Transports))
			for _, t := range parsed.Response.Transports {
				names = append(names, rsTransport(string(t)))
			}
			transports, _ = json.Marshal(names)
		}
	}
	policy, _ := json.Marshal(state.Policy)
	formatJSON, _ := json.Marshal(format)
	return rsPasskey{Cred: rsCredential{
		CredID:             auth.AttData.CredentialID,
		Cred:               key,
		Counter:            auth.Counter,
		Transports:         transports,
		UserVerified:       auth.Flags.HasUserVerified(),
		BackupEligible:     backupEligible,
		BackupState:        backupState,
		RegistrationPolicy: policy,
		Extensions:         registeredExtensions(auth, state, parsed.ClientExtensionResults),
		Attestation:        attestation,
		AttestationFormat:  formatJSON,
	}}, true
}

// rsTransport is the stored name of an authenticator transport (unknown names read as "unknown").
func rsTransport(name string) string {
	switch name {
	case "usb", "nfc", "ble", "internal", "hybrid", "test":
		return name
	}
	return "unknown"
}

// rsAttestation is the attestation format and ParsedAttestation (data and metadata) of a verified attestation
// object. webauthn-rs supports these formats; android-safetynet and unknown formats are refused.
func rsAttestation(object protocol.AttestationObject) (string, json.RawMessage, bool) {
	certificates := func() []string {
		chain, _ := object.AttStatement["x5c"].([]any)
		var out []string
		for _, c := range chain {
			if der, ok := c.([]byte); ok {
				out = append(out, b64(der))
			}
		}
		return out
	}
	aaguid := func() string {
		g := object.AuthData.AttData.AAGUID
		if len(g) != 16 {
			return "00000000-0000-0000-0000-000000000000"
		}
		h := hexString(g)
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	}
	encode := func(data any, metadata any) json.RawMessage {
		body, _ := json.Marshal(map[string]any{"data": data, "metadata": metadata})
		// The stored JSON has data, then metadata (json.Marshal sorts the same way).
		return body
	}
	switch object.Format {
	case "none":
		return "none", encode("None", "None"), true
	case "packed":
		metadata := map[string]any{"Packed": map[string]any{"aaguid": aaguid()}}
		if chain := certificates(); len(chain) > 0 {
			return "packed", encode(map[string]any{"Basic": chain}, metadata), true
		}
		return "packed", encode("Self_", metadata), true
	case "fido-u2f":
		return "fido-u2f", encode(map[string]any{"Basic": certificates()}, "None"), true
	case "tpm":
		return "tpm", encode(map[string]any{"AttCa": certificates()}, "None"), true
	case "apple":
		return "apple", encode(map[string]any{"AnonCa": certificates()}, "None"), true
	case "android-key":
		return "android-key", encode(map[string]any{"Basic": certificates()}, "None"), true
	}
	return "", nil, false
}

func hexString(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&15])
	}
	return string(out)
}

// registeredExtensions is the RegisteredExtensions of Credential::new.
func registeredExtensions(auth protocol.AuthenticatorData, state rsRegistrationState,
	client protocol.AuthenticationExtensionsClientOutputs) json.RawMessage {
	signed := map[string]any{}
	if len(auth.ExtData) > 0 {
		_ = webauthncbor.Unmarshal(auth.ExtData, &signed)
	}
	extension := func(value any, present, requested bool) any {
		switch {
		case present && requested:
			return map[string]any{"Set": value}
		case present:
			return map[string]any{"Unsolicited": value}
		case requested:
			return "Ignored"
		}
		return "NotRequested"
	}
	var credProtect any
	protectNames := map[uint64]string{1: "userVerificationOptional", 2: "userVerificationOptionalWithCredentialIDList",
		3: "userVerificationRequired"}
	protect, present := signed["credProtect"]
	if present {
		n, _ := protect.(uint64)
		credProtect, present = protectNames[n]
	}
	hmac, hmacPresent := signed["hmac-secret"].(bool)
	var credProps any = "NotRequested"
	switch {
	case client.CredProps != nil:
		props := map[string]any{"rk": nil}
		if client.CredProps.RK != nil {
			props["rk"] = *client.CredProps.RK
		}
		credProps = map[string]any{"Unsigned": props}
	case state.requested("credProps"):
		credProps = "Ignored"
	}
	type extensions struct {
		CredProtect      any `json:"cred_protect"`
		HmacCreateSecret any `json:"hmac_create_secret"`
		AppID            any `json:"appid"`
		CredProps        any `json:"cred_props"`
	}
	body, _ := json.Marshal(extensions{
		CredProtect:      extension(credProtect, present, state.requested("credentialProtectionPolicy")),
		HmacCreateSecret: extension(hmac, hmacPresent, state.requested("hmacCreateSecret")),
		AppID:            "NotRequested",
		CredProps:        credProps,
	})
	return body
}

func (h *routes) deletePasskey(c *httpx.Ctx) error {
	const instance = "/api/v1/auth/passkeys/{id}"
	s, err := h.authenticate(c)
	if err != nil {
		return httpx.AsError(err).WithInstance(instance)
	}
	notFound := httpx.NewError(http.StatusNotFound, "passkey_not_found", "Passkey not found",
		"The passkey does not exist.").WithInstance(instance)
	passkeyID, err := id.Parse(c.Path("id"))
	if err != nil {
		return notFound
	}
	removal, err := h.store.DeletePasskey(c.Context(), s.User.ID, passkeyID, c.RequestID(), timestamp.Now())
	switch {
	case err != nil:
		return httpx.Internal(err).WithInstance(instance)
	case removal == passkeyNotFound:
		return notFound
	case removal == passkeyLastSignInMethod:
		return lastSignInMethod().WithInstance(instance)
	}
	return c.NoContent()
}

func (h *routes) startPasskeyLogin(c *httpx.Ctx) error {
	if h.passkeys == nil {
		return unavailable()
	}
	challenge := newChallenge()
	var pending pendingPasskeyLogin
	pending.Kind = KindPasskeyLogin
	pending.State.AST = rsAuthenticationState{Credentials: []rsCredential{}, Policy: "required", Challenge: challenge}
	// The sign-in page asks with a button, not in the email field's autofill: no mediation.
	options := map[string]any{"publicKey": map[string]any{"allowCredentials": []any{}, "challenge": b64(challenge),
		"extensions": map[string]any{}, "rpId": h.passkeys.rpID, "timeout": passkeyTimeout,
		"userVerification": "required"}}
	token, err := h.pending.Insert(c.Context(), pending)
	if err != nil {
		return httpx.Internal(err)
	}
	if token == "" {
		return busy()
	}
	return c.OK(PasskeyChallenge{ChallengeToken: token, Options: options})
}

func (h *routes) finishPasskeyLogin(c *httpx.Ctx) error {
	var body struct {
		ChallengeToken string          `json:"challenge_token"`
		Credential     json.RawMessage `json:"credential"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	stored, err := h.verifiedPasskey(c, body.ChallengeToken, body.Credential)
	if err != nil {
		return err
	}
	return h.passkeySession(c, stored)
}

// verifiedPasskey is the stored passkey that signed the challenge, with its use counter moved on. It uses the
// challenge up.
func (h *routes) verifiedPasskey(c *httpx.Ctx, challengeToken string, credential json.RawMessage) (*storedPasskey, error) {
	if h.passkeys == nil {
		return nil, unavailable()
	}
	ctx := c.Context()
	taken, err := h.pending.Take(ctx, challengeToken)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	var pending pendingPasskeyLogin
	if !taken.Decode(KindPasskeyLogin, &pending) {
		return nil, rejected()
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(credential)
	if err != nil {
		return nil, rejected()
	}
	// identify_discoverable_authentication: the user handle must be a UUID.
	handle := parsed.Response.UserHandle
	if len(handle) != 16 {
		return nil, rejected()
	}
	stored, err := h.store.PasskeyByCredential(ctx, parsed.RawID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	if stored == nil || !bytes.Equal(userHandle(stored.UserID), handle) {
		h.recordPasskeyFailure(c, nil)
		return nil, rejected()
	}
	if !h.passkeys.finishAuthentication(parsed, pending.State.AST, &stored.Passkey.Cred) {
		userID := stored.UserID
		h.recordPasskeyFailure(c, &userID)
		return nil, rejected()
	}
	return stored, nil
}

// finishAuthentication is finish_discoverable_authentication (verify_credential_internal) and
// Passkey::update_credential: cred gets the new counter and backup state.
func (p *passkeyService) finishAuthentication(parsed *protocol.ParsedCredentialAssertionData,
	state rsAuthenticationState, cred *rsCredential) bool {
	if !bytes.Equal(parsed.RawID, cred.CredID) {
		return false
	}
	key, err := cred.Cred.coseBytes()
	if err != nil {
		return false
	}
	appID := ""
	if state.AppID != nil {
		appID = *state.AppID
	}
	// UserVerificationPolicy::Required, or Preferred for a credential registered with verification.
	verifyUser := state.Policy == "required" || state.Policy == "preferred" && cred.UserVerified
	if err := parsed.Verify(b64(state.Challenge), p.rpID, appID, []string{p.origin}, nil, nil,
		protocol.TopOriginImplicitVerificationMode, false, verifyUser, true, key, protocol.SignaturePolicy{}); err != nil {
		return false
	}
	auth := parsed.Response.AuthenticatorData
	eligible, backedUp := auth.Flags.HasBackupEligible(), auth.Flags.HasBackupState()
	if cred.BackupEligible != eligible && !(state.AllowBackupEligibleUpgrade && !cred.BackupEligible && eligible) {
		return false
	}
	if backedUp && !cred.BackupEligible {
		return false
	}
	if auth.Counter > 0 || cred.Counter > 0 {
		if auth.Counter <= cred.Counter {
			return false
		}
	}
	// update_credential
	if auth.Counter > cred.Counter {
		cred.Counter = auth.Counter
	}
	cred.BackupState = backedUp
	if eligible && !cred.BackupEligible {
		cred.BackupEligible = true
	}
	return true
}

func (h *routes) recordPasskeyFailure(c *httpx.Ctx, userID *id.ID) {
	// The sign-in is refused either way; a failed audit write only loses the record.
	_ = h.store.RecordSecurityEvent(c.Context(), userID, "authentication.login", audit.Failure, "authentication",
		userID, c.RequestID(), map[string]any{"method": "passkey"}, timestamp.Now())
}

// passkeySession is the session of a verified passkey: a cookie for browsers, session_token without Origin.
func (h *routes) passkeySession(c *httpx.Ctx, stored *storedPasskey) error {
	user, issued, err := h.store.CreatePasskeySessionAudited(c.Context(), stored, c.RequestID(), timestamp.Now())
	if errors.Is(err, ErrInvalidCredential) {
		// Suspended, or the passkey was removed meanwhile.
		return rejected()
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return h.signedIn(c, user, issued)
}

func appUnprocessable(code, detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, code, "Invalid passkey sign-in", detail).WithInstance(appStart)
}

// startAppPasskeySignIn starts a passkey sign-in for the Orbit app. A passkey belongs to the server's web origin,
// so the app opens the returned page in the system browser; the page ends at the app's redirect with a one-time
// handoff code, which the app trades with its verifier at /api/v1/auth/providers/exchange.
func (h *routes) startAppPasskeySignIn(c *httpx.Ctx) error {
	var body struct {
		CodeChallenge string `json:"code_challenge"`
		Redirect      string `json:"redirect"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if h.passkeys == nil {
		return unavailable().WithInstance(appStart)
	}
	if !isPKCEChallenge(body.CodeChallenge) {
		return appUnprocessable("invalid_code_challenge", "code_challenge must be the base64url SHA-256 of the code verifier.")
	}
	if !h.nativeRedirectAllowed(body.Redirect) {
		return appUnprocessable("invalid_redirect", "This redirect URI is not allowed.")
	}
	flow, err := h.pending.InsertFor(c.Context(), pendingAppSignIn{Kind: KindAppSignIn,
		Flow: AppSignIn{ClientChallenge: body.CodeChallenge, Redirect: body.Redirect}}, appSignInLifetimeMillis)
	if err != nil {
		return httpx.Internal(err).WithInstance(appStart)
	}
	if flow == "" {
		return busy().WithInstance(appStart)
	}
	// In the fragment, so the token stays out of server logs and Referer headers.
	return c.OK(map[string]string{"authorize_url": h.PublicOrigin + appSignInPath + "#flow=" + flow})
}

// finishAppPasskeySignIn is the sign-in page's answer to startAppPasskeySignIn. It checks the passkey and parks
// the result behind a one-time handoff code for the app. It makes no session and sets no cookie.
func (h *routes) finishAppPasskeySignIn(c *httpx.Ctx) error {
	const instance = "/api/v1/auth/passkey/app/finish"
	var body struct {
		Flow           string          `json:"flow"`
		ChallengeToken string          `json:"challenge_token"`
		Credential     json.RawMessage `json:"credential"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	// The passkey first: a wrong one leaves the flow open for another try.
	stored, err := h.verifiedPasskey(c, body.ChallengeToken, body.Credential)
	if err != nil {
		return httpx.AsError(err).WithInstance(instance)
	}
	ctx := c.Context()
	taken, err := h.pending.Take(ctx, body.Flow)
	if err != nil {
		return httpx.Internal(err).WithInstance(instance)
	}
	var app pendingAppSignIn
	if !taken.Decode(KindAppSignIn, &app) {
		return httpx.NewError(http.StatusBadRequest, "invalid_app_sign_in", "Sign-in expired",
			"This sign-in has expired or was already used. Go back to the Orbit app and start again.").WithInstance(instance)
	}
	handoff, err := h.pending.Insert(ctx, pendingPasskeyHandoff{Kind: KindPasskeyHandoff, Flow: app.Flow,
		PasskeyID: stored.ID, UserID: stored.UserID, Passkey: stored.Passkey})
	if err != nil {
		return httpx.Internal(err).WithInstance(instance)
	}
	if handoff == "" {
		return busy().WithInstance(instance)
	}
	separator := "?"
	if strings.Contains(app.Flow.Redirect, "?") {
		separator = "&"
	}
	return c.OK(map[string]string{"redirect_url": app.Flow.Redirect + separator + "handoff=" + formEncode(handoff)})
}

// formEncode is form_urlencoded::byte_serialize.
func formEncode(s string) string {
	var b strings.Builder
	const hexDigits = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '*' || c == '-' || c == '.' || c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}

// exchangePasskeyHandoff finishes the app's passkey sign-in at /api/v1/auth/providers/exchange: when taken is a
// passkey_handoff whose flow the verifier started, it answers like a passkey sign-in and returns handled=true.
// handled=false: not a passkey handoff of this client (the exchange answers invalid_handoff).
func (h *routes) exchangePasskeyHandoff(c *httpx.Ctx, taken *Taken, verifier string) (handled bool, err error) {
	var handoff pendingPasskeyHandoff
	if !taken.Decode(KindPasskeyHandoff, &handoff) || !startedBy(verifier, handoff.Flow.ClientChallenge) {
		return false, nil
	}
	return true, h.passkeySession(c, &storedPasskey{ID: handoff.PasskeyID, UserID: handoff.UserID, Passkey: handoff.Passkey})
}

// ---- store --------------------------------------------------------------------

var errPasskeyExists = errors.New("the credential is already registered")

type passkeyRemoval int

const (
	passkeyRemoved passkeyRemoval = iota
	passkeyNotFound
	passkeyLastSignInMethod
)

// ListPasskeys lists the account's passkeys, oldest first.
func (s *Store) ListPasskeys(ctx context.Context, userID id.ID) ([]PasskeyRecord, error) {
	rows, err := s.pool().QueryContext(ctx, "SELECT id, name, created_at, last_used_at FROM user_passkeys "+
		"WHERE user_id = $1 ORDER BY created_at, id", userID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []PasskeyRecord{}
	for rows.Next() {
		var r PasskeyRecord
		var lastUsed *int64
		if err := rows.Scan(&r.ID, &r.Name, &r.CreatedAt, &lastUsed); err != nil {
			return nil, err
		}
		if lastUsed != nil {
			at := timestamp.FromMillis(*lastUsed)
			r.LastUsedAt = &at
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// PasskeysOf is the credentials of an account, so the browser refuses a new passkey on the same device.
func (s *Store) PasskeysOf(ctx context.Context, userID id.ID) ([]rsPasskey, error) {
	rows, err := s.pool().QueryContext(ctx, "SELECT passkey FROM user_passkeys WHERE user_id = $1", userID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rsPasskey
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		var p rsPasskey
		if err := json.Unmarshal([]byte(text), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) SavePasskey(ctx context.Context, userID id.ID, name string, passkey rsPasskey, requestID string,
	now timestamp.Millis) (PasskeyRecord, error) {
	passkeyID := id.New()
	text, err := json.Marshal(passkey)
	if err != nil {
		return PasskeyRecord{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return PasskeyRecord{}, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "INSERT INTO user_passkeys (id, user_id, credential_id, name, passkey, created_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (credential_id) DO NOTHING",
		passkeyID.String(), userID.String(), credentialKey(passkey.Cred.CredID), name, string(text), now)
	if err != nil {
		return PasskeyRecord{}, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return PasskeyRecord{}, err
		}
		return PasskeyRecord{}, errPasskeyExists
	}
	if err := global(ctx, tx, &userID, "passkey.added", audit.Success, "passkey", &passkeyID, requestID, empty(), now); err != nil {
		return PasskeyRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return PasskeyRecord{}, err
	}
	return PasskeyRecord{ID: passkeyID.String(), Name: name, CreatedAt: now}, nil
}

// DeletePasskey deletes one of the user's passkeys, unless it is the account's last way to sign in.
func (s *Store) DeletePasskey(ctx context.Context, userID, passkeyID id.ID, requestID string,
	now timestamp.Millis) (passkeyRemoval, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM user_passkeys WHERE id = $1 AND user_id = $2",
		passkeyID.String(), userID.String())
	if err != nil {
		return 0, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return passkeyNotFound, err
	}
	methods, err := SignInMethods(ctx, tx, userID)
	if err != nil {
		return 0, err
	}
	if methods == 0 {
		return passkeyLastSignInMethod, nil
	}
	if err := global(ctx, tx, &userID, "passkey.removed", audit.Success, "passkey", &passkeyID, requestID, empty(), now); err != nil {
		return 0, err
	}
	return passkeyRemoved, tx.Commit()
}

// PasskeyByCredential is the stored passkey with this credential ID; nil when there is none.
func (s *Store) PasskeyByCredential(ctx context.Context, credentialID []byte) (*storedPasskey, error) {
	var passkeyID, userID id.ID
	var text string
	err := s.pool().QueryRowContext(ctx, "SELECT id, user_id, passkey FROM user_passkeys WHERE credential_id = $1",
		credentialKey(credentialID)).Scan(&passkeyID, &userID, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	stored := &storedPasskey{ID: passkeyID, UserID: userID}
	if err := json.Unmarshal([]byte(text), &stored.Passkey); err != nil {
		return nil, err
	}
	return stored, nil
}

// CreatePasskeySessionAudited signs in with a verified passkey: it stores the new counter and creates the
// session. ErrInvalidCredential for a suspended account or a passkey deleted meanwhile.
func (s *Store) CreatePasskeySessionAudited(ctx context.Context, passkey *storedPasskey, requestID string,
	now timestamp.Millis) (User, IssuedSession, error) {
	text, err := json.Marshal(passkey.Passkey)
	if err != nil {
		return User{}, IssuedSession{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return User{}, IssuedSession{}, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE user_passkeys SET passkey = $1, last_used_at = $2 WHERE id = $3 AND user_id = $4",
		string(text), now, passkey.ID.String(), passkey.UserID.String())
	if err != nil {
		return User{}, IssuedSession{}, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return User{}, IssuedSession{}, err
	}
	user := User{ID: passkey.UserID}
	err = tx.QueryRowContext(ctx, "SELECT email, display_name FROM users WHERE id = $1 AND suspended_at IS NULL",
		passkey.UserID.String()).Scan(&user.Email, &user.DisplayName)
	if errors.Is(err, sql.ErrNoRows) || err == nil && updated != 1 {
		return User{}, IssuedSession{}, ErrInvalidCredential
	}
	if err != nil {
		return User{}, IssuedSession{}, err
	}
	issued, err := insertSession(ctx, tx, user.ID, now)
	if err != nil {
		return User{}, IssuedSession{}, err
	}
	if err := global(ctx, tx, &user.ID, "authentication.login", audit.Success, "session", &issued.ID, requestID,
		map[string]any{"method": "passkey"}, now); err != nil {
		return User{}, IssuedSession{}, err
	}
	return user, issued, tx.Commit()
}
