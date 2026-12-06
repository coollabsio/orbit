package mail

// DKIM keys: RSA-2048 key generation and the DNS record text (spec §4.1, D5).

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"strconv"
)

const dkimKeyBits = 2048

// DkimKey is a new DKIM key pair. The private half is PKCS#8 DER (seal it before it is stored); the public half is
// the SubjectPublicKeyInfo DER that goes into the `p=` tag.
type DkimKey struct {
	PrivatePkcs8Der []byte
	PublicDer       []byte
}

// String redacts the private key.
func (k DkimKey) String() string {
	return fmt.Sprintf("DkimKey { private_pkcs8_der: \"<redacted>\", public_der: %d }", len(k.PublicDer))
}

// GoString redacts the private key.
func (k DkimKey) GoString() string { return k.String() }

// GenerateDkimKey generates an RSA-2048 key from the OS random source. It panics only if key generation fails.
func GenerateDkimKey() DkimKey {
	private, err := rsa.GenerateKey(rand.Reader, dkimKeyBits)
	if err != nil {
		panic("RSA key generation needs the OS random source: " + err.Error())
	}
	privateDer, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		panic("a generated RSA key encodes as PKCS#8: " + err.Error())
	}
	publicDer, err := x509.MarshalPKIXPublicKey(&private.PublicKey)
	if err != nil {
		panic("an RSA public key encodes as SPKI: " + err.Error())
	}
	return DkimKey{PrivatePkcs8Der: privateDer, PublicDer: publicDer}
}

// DkimTxt is the TXT record value for `{selector}._domainkey.{domain}` (RFC 6376 §3.6.1). It is longer than 255
// bytes, so the DNS record splits it into several strings.
func DkimTxt(publicDer []byte) string {
	return "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(publicDer)
}

// NewSelector is the selector for the n-th key made in year (from 0): `o2026a`, `o2026b`, …, `o2026z`, `o2026aa`.
func NewSelector(year int32, n uint32) string {
	var letters []byte
	rest := uint64(n) + 1
	for rest > 0 {
		rest--
		letters = append(letters, 'a'+byte(rest%26))
		rest /= 26
	}
	for i, j := 0, len(letters)-1; i < j; i, j = i+1, j-1 {
		letters[i], letters[j] = letters[j], letters[i]
	}
	return "o" + strconv.FormatInt(int64(year), 10) + string(letters)
}
