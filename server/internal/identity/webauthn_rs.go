package identity

// The JSON of webauthn-rs 0.6 (with danger-allow-state-serialisation) that Orbit 0.5.1 stored: the passkeys in
// user_passkeys.passkey and the ceremony states in auth_pending. Go reads and writes the same shapes, so stored
// passkeys and ceremony states of older servers keep working.
// Byte fields are base64url without padding.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
)

// rsBytes is a byte string as webauthn-rs writes it: base64url text. It also reads the forms webauthn-rs reads: a
// JSON array of numbers (PickFirst on COSE coordinates) and padded or standard base64 (Base64UrlSafeData).
type rsBytes []byte

func (b rsBytes) MarshalJSON() ([]byte, error) {
	return json.Marshal(base64.RawURLEncoding.EncodeToString(b))
}

func (b *rsBytes) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		var numbers []byte
		var raw []int
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		for _, n := range raw {
			if n < 0 || n > 255 {
				return errors.New("byte out of range")
			}
			numbers = append(numbers, byte(n))
		}
		*b = numbers
		return nil
	}
	decoded, err := decodeBase64(text)
	*b = decoded
	return err
}

// decodeBase64 accepts url-safe or standard base64, with or without padding.
func decodeBase64(text string) ([]byte, error) {
	text = strings.TrimRight(text, "=")
	if decoded, err := base64.RawURLEncoding.DecodeString(text); err == nil {
		return decoded, nil
	}
	return base64.RawStdEncoding.DecodeString(text)
}

// rsPasskey is webauthn_rs::prelude::Passkey.
type rsPasskey struct {
	Cred rsCredential `json:"cred"`
}

// rsCredential is webauthn-rs-core's CredentialV5, in field order. The parts this server only carries along stay
// raw, so a passkey read and written back keeps them as they were.
type rsCredential struct {
	CredID             rsBytes         `json:"cred_id"`
	Cred               rsCOSEKey       `json:"cred"`
	Counter            uint32          `json:"counter"`
	Transports         json.RawMessage `json:"transports"`
	UserVerified       bool            `json:"user_verified"`
	BackupEligible     bool            `json:"backup_eligible"`
	BackupState        bool            `json:"backup_state"`
	RegistrationPolicy json.RawMessage `json:"registration_policy"`
	Extensions         json.RawMessage `json:"extensions"`
	Attestation        json.RawMessage `json:"attestation"`
	AttestationFormat  json.RawMessage `json:"attestation_format"`
}

// rsCOSEKey is COSEKey: {"type_": "ES256", "key": {"EC_EC2": {...}}}.
type rsCOSEKey struct {
	Type string          `json:"type_"`
	Key  json.RawMessage `json:"key"`
}

type rsEC2 struct {
	Curve string  `json:"curve"`
	X     rsBytes `json:"x"`
	Y     rsBytes `json:"y"`
}

type rsOKP struct {
	Curve string  `json:"curve"`
	X     rsBytes `json:"x"`
}

type rsRSA struct {
	N rsBytes `json:"n"`
	E [3]byte `json:"e"`
}

// coseAlgorithms are the COSEAlgorithm names of webauthn-rs and their COSE numbers.
var coseAlgorithms = map[string]int64{"ES256": -7, "ES384": -35, "ES521": -36, "RS256": -257, "RS384": -258,
	"RS512": -259, "PS256": -37, "PS384": -38, "PS512": -39, "EDDSA": -8, "INSECURE_RS1": -65535,
	// aliases
	"ECDSA_SHA256": -7, "ECDSA_SHA384": -35, "ECDSA_SHA512": -36}

var ecCurves = map[string]int64{"SECP256R1": 1, "SECP384R1": 2, "SECP521R1": 3}

// coseBytes is the credential public key in COSE (CBOR), as the authenticator sent it at registration, for the
// signature check.
func (k rsCOSEKey) coseBytes() ([]byte, error) {
	alg, ok := coseAlgorithms[k.Type]
	if !ok {
		return nil, fmt.Errorf("unknown COSE algorithm %q", k.Type)
	}
	var variants map[string]json.RawMessage
	if err := json.Unmarshal(k.Key, &variants); err != nil || len(variants) != 1 {
		return nil, errors.New("COSE key type is not one variant")
	}
	for name, raw := range variants {
		switch name {
		case "EC_EC2":
			var ec rsEC2
			if err := json.Unmarshal(raw, &ec); err != nil {
				return nil, err
			}
			curve, ok := ecCurves[ec.Curve]
			if !ok {
				return nil, fmt.Errorf("unknown curve %q", ec.Curve)
			}
			return webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
				PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.EllipticKey), Algorithm: alg},
				Curve:         curve, XCoord: ec.X, YCoord: ec.Y})
		case "EC_OKP":
			var okp rsOKP
			if err := json.Unmarshal(raw, &okp); err != nil {
				return nil, err
			}
			if okp.Curve != "ED25519" {
				return nil, fmt.Errorf("unsupported curve %q", okp.Curve)
			}
			return webauthncbor.Marshal(webauthncose.OKPPublicKeyData{
				PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.OctetKey), Algorithm: alg},
				Curve:         6, XCoord: okp.X})
		case "RSA":
			var rsa rsRSA
			if err := json.Unmarshal(raw, &rsa); err != nil {
				return nil, err
			}
			return webauthncbor.Marshal(webauthncose.RSAPublicKeyData{
				PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.RSAKey), Algorithm: alg},
				Modulus:       rsa.N, Exponent: rsa.E[:]})
		}
		return nil, fmt.Errorf("unknown COSE key type %q", name)
	}
	return nil, errors.New("unreachable")
}

// rsCOSEKeyFrom converts the authenticator's COSE key (webauthn-rs reads EC2 P-256/384/521,
// Ed25519 and RSA with a 3-byte exponent).
func rsCOSEKeyFrom(cose []byte) (rsCOSEKey, error) {
	parsed, err := webauthncose.ParsePublicKey(cose)
	if err != nil {
		return rsCOSEKey{}, err
	}
	name := func(alg int64) (string, error) {
		for _, n := range []string{"ES256", "ES384", "ES521", "RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "EDDSA", "INSECURE_RS1"} {
			if coseAlgorithms[n] == alg {
				return n, nil
			}
		}
		return "", fmt.Errorf("unknown COSE algorithm %d", alg)
	}
	variant := func(key string, v any) (json.RawMessage, error) {
		body, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]json.RawMessage{key: body})
	}
	switch k := parsed.(type) {
	case webauthncose.EC2PublicKeyData:
		alg, err := name(k.Algorithm)
		if err != nil {
			return rsCOSEKey{}, err
		}
		var curve string
		for n, v := range ecCurves {
			if v == k.Curve {
				curve = n
			}
		}
		if curve == "" {
			return rsCOSEKey{}, fmt.Errorf("unknown curve %d", k.Curve)
		}
		key, err := variant("EC_EC2", rsEC2{Curve: curve, X: k.XCoord, Y: k.YCoord})
		return rsCOSEKey{Type: alg, Key: key}, err
	case webauthncose.OKPPublicKeyData:
		alg, err := name(k.Algorithm)
		if err != nil || k.Curve != 6 {
			return rsCOSEKey{}, errors.New("unsupported OKP key")
		}
		key, err := variant("EC_OKP", rsOKP{Curve: "ED25519", X: k.XCoord})
		return rsCOSEKey{Type: alg, Key: key}, err
	case webauthncose.RSAPublicKeyData:
		alg, err := name(k.Algorithm)
		if err != nil || len(k.Exponent) != 3 {
			return rsCOSEKey{}, errors.New("unsupported RSA key")
		}
		e := [3]byte{k.Exponent[0], k.Exponent[1], k.Exponent[2]}
		key, err := variant("RSA", rsRSA{N: k.Modulus, E: e})
		return rsCOSEKey{Type: alg, Key: key}, err
	}
	return rsCOSEKey{}, errors.New("unsupported COSE key")
}

// MarshalJSON writes e as an array of three numbers, the stored form.
func (r rsRSA) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		N rsBytes `json:"n"`
		E [3]int  `json:"e"`
	}{r.N, [3]int{int(r.E[0]), int(r.E[1]), int(r.E[2])}})
}

func (r *rsRSA) UnmarshalJSON(data []byte) error {
	var v struct {
		N rsBytes `json:"n"`
		E [3]int  `json:"e"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	r.N = v.N
	for i, n := range v.E {
		if n < 0 || n > 255 {
			return errors.New("exponent byte out of range")
		}
		r.E[i] = byte(n)
	}
	return nil
}

// rsRegistrationState is RegistrationState inside PasskeyRegistration ({"rs": …}).
type rsRegistrationState struct {
	Policy                          string          `json:"policy"`
	ExcludeCredentials              []rsBytes       `json:"exclude_credentials"`
	Challenge                       rsBytes         `json:"challenge"`
	CredentialAlgorithms            []string        `json:"credential_algorithms"`
	RequireResidentKey              bool            `json:"require_resident_key"`
	AuthenticatorAttachment         json.RawMessage `json:"authenticator_attachment"`
	Extensions                      json.RawMessage `json:"extensions"`
	AllowSynchronisedAuthenticators bool            `json:"allow_synchronised_authenticators"`
}

// rsAuthenticationState is AuthenticationState inside DiscoverableAuthentication ({"ast": …}).
type rsAuthenticationState struct {
	Credentials                []rsCredential `json:"credentials"`
	Policy                     string         `json:"policy"`
	Challenge                  rsBytes        `json:"challenge"`
	AppID                      *string        `json:"appid"`
	AllowBackupEligibleUpgrade bool           `json:"allow_backup_eligible_upgrade"`
}

// passkeyRegistrationExtensions are the extensions webauthn-rs requests when it starts a passkey registration (the
// state keeps all of them; the options sent to the browser drop credProtect and uvm).
const passkeyRegistrationExtensions = `{"credentialProtectionPolicy":"userVerificationRequired","enforceCredentialProtectionPolicy":false,"uvm":true,"credProps":true}`

// requested reports whether the state's extensions asked for name.
func (s rsRegistrationState) requested(name string) bool {
	var extensions map[string]json.RawMessage
	_ = json.Unmarshal(s.Extensions, &extensions)
	value, ok := extensions[name]
	return ok && string(value) != "null"
}
