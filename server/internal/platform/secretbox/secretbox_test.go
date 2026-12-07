package secretbox

import (
	"bytes"
	"testing"
)

var key = &[32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}

func TestSealedBytesOpenOnlyWithTheirKeyAndAssociatedData(t *testing.T) {
	sealed, err := Seal(key, []byte("mail-raw:1"), []byte("\x00raw bytes\xff"))
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := Open(key, []byte("mail-raw:1"), sealed); err != nil || !bytes.Equal(plain, []byte("\x00raw bytes\xff")) {
		t.Fatalf("Open = %q, %v", plain, err)
	}
	if _, err := Open(key, []byte("mail-raw:2"), sealed); err == nil {
		t.Fatal("opened with other associated data")
	}
	if _, err := Open(key, []byte("mail-raw:1"), sealed[:len(sealed)-1]); err == nil {
		t.Fatal("opened truncated bytes")
	}
	other := &[32]byte{8}
	if _, err := Open(other, []byte("mail-raw:1"), sealed); err == nil {
		t.Fatal("opened with another key")
	}
}

func TestSecretsWithoutAssociatedDataDecrypt(t *testing.T) {
	encrypted, _ := EncryptSecret(key, "token")
	if got, err := DecryptSecret(key, encrypted); err != nil || got != "token" {
		t.Fatalf("DecryptSecret = %q, %v", got, err)
	}
	if len(encrypted) != 12+5+16 {
		t.Fatalf("layout nonce||ciphertext||tag: %d bytes", len(encrypted))
	}
}
