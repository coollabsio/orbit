package push

// webpush.go: the Web Push protocol: message encryption (RFC 8291, aes128gcm of RFC 8188) and the
// VAPID Authorization header (RFC 8292). Pure functions; WebPushSender does the HTTP.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// MaxPayloadBytes is the largest notice that is sent. A push service must accept 4096 bytes of ciphertext, and
// rejects more.
const MaxPayloadBytes = 3000

const recordSize uint32 = 4096

var base64URL = base64.RawURLEncoding.Strict()

// Encrypt is the body of a push message for a browser's subscription keys: uaPublic is its p256dh key (an
// uncompressed P-256 point) and auth its 16-byte secret. sender is a key made for this message only and salt 16
// random bytes. ok is false when a key is not valid.
func Encrypt(uaPublic, auth, payload []byte, sender *ecdh.PrivateKey, salt [16]byte) ([]byte, bool) {
	receiver, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, false
	}
	senderPublic := sender.PublicKey().Bytes()
	shared, err := sender.ECDH(receiver)
	if err != nil {
		return nil, false
	}
	info := append([]byte("WebPush: info\x00"), uaPublic...)
	info = append(info, senderPublic...)
	input, err := hkdf.Key(sha256.New, shared, auth, string(info), 32)
	if err != nil {
		return nil, false
	}
	key, err := hkdf.Key(sha256.New, input, salt[:], "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, false
	}
	nonce, err := hkdf.Key(sha256.New, input, salt[:], "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, false
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, false
	}
	// One record: the payload and the delimiter of a last record.
	record := append(append([]byte{}, payload...), 2)
	sealed := gcm.Seal(nil, nonce, record, nil)

	body := append([]byte{}, salt[:]...)
	body = binary.BigEndian.AppendUint32(body, recordSize)
	body = append(body, byte(len(senderPublic)))
	body = append(body, senderPublic...)
	return append(body, sealed...), true
}

// VapidAuthorization is the Authorization header that tells a push service who sends: a token signed with the
// server's VAPID key, for the origin of the subscription's endpoint, valid until expires (seconds since the epoch;
// at most 24 hours from now). subject is a mailto: or https: contact.
func VapidAuthorization(key *ecdsa.PrivateKey, audience, subject string, expires int64) string {
	token := ES256JWT(key,
		map[string]any{"typ": "JWT", "alg": "ES256"},
		map[string]any{"aud": audience, "exp": expires, "sub": subject})
	return "vapid t=" + token + ", k=" + PublicKey(key)
}

// ES256JWT is a JSON Web Token with this header and these claims, signed with key (ES256). VAPID and the APNs
// provider token are both such tokens. Maps encode with sorted keys.
func ES256JWT(key *ecdsa.PrivateKey, header, claims map[string]any) string {
	headerJSON, _ := jsonx.Marshal(header)
	claimsJSON, _ := jsonx.Marshal(claims)
	signed := base64URL.EncodeToString(headerJSON) + "." + base64URL.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		panic("ecdsa sign: " + err.Error()) // only a broken random source fails
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signed + "." + base64URL.EncodeToString(signature)
}

// PublicKey is the VAPID public key as browsers take it (applicationServerKey): the uncompressed point, base64url.
func PublicKey(key *ecdsa.PrivateKey) string {
	public, err := key.PublicKey.Bytes()
	if err != nil {
		panic("p256 public key: " + err.Error())
	}
	return base64URL.EncodeToString(public)
}

// Decode reads base64url without padding, as browsers send subscription keys; ok is false when it is not.
func Decode(value string) ([]byte, bool) {
	// Go's decoder skips line breaks; the base64 crate refuses them.
	if strings.ContainsAny(value, "\r\n") {
		return nil, false
	}
	decoded, err := base64URL.DecodeString(strings.TrimRight(value, "="))
	if err != nil {
		return nil, false
	}
	return decoded, true
}
