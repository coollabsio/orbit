package password

import (
	"strings"
	"testing"
)

// The hash of "password" that the dev seed of Orbit 0.5.1 wrote.
const rustSeedHash = "$argon2id$v=19$m=19456,t=2,p=1$WUH9bzy7j6QyIqQ+iO+WUA$E+J7gy74Md7ZnwnccCH7oMqGdoj/u2SDc5QLvOzKMpA"

func TestVerifiesAHashThatRustMade(t *testing.T) {
	s := NewService()
	got, err := s.Verify("password", rustSeedHash)
	if err != nil || !got.Valid || got.ReplacementHash != "" {
		t.Fatalf("Verify(rust hash) = %+v, %v", got, err)
	}
	if got, _ := s.Verify("Password", rustSeedHash); got.Valid {
		t.Fatal("a wrong password verified")
	}
}

func TestNewHashesUseTheRustFormatAndOtherParametersAreRehashed(t *testing.T) {
	s := NewService()
	hash, err := s.Hash("a long enough passphrase")
	if err != nil || !strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("Hash = %q, %v", hash, err)
	}
	cheap, _ := WithArgon2Params(8, 1, 1)
	got, err := cheap.Verify("a long enough passphrase", hash)
	if err != nil || !got.Valid || !strings.HasPrefix(got.ReplacementHash, "$argon2id$v=19$m=8,t=1,p=1$") {
		t.Fatalf("Verify with other params = %+v, %v", got, err)
	}
	if _, err := s.Verify("x", "not a hash"); err != ErrInvalidHash {
		t.Fatalf("Verify(garbage) error = %v", err)
	}
}

func TestValidateCountsGraphemesAndRejectsCommonPasswords(t *testing.T) {
	s := NewService()
	if err := s.Validate(strings.Repeat("👍🏽", 12)); err != nil {
		t.Fatalf("12 graphemes: %v", err)
	}
	if err := s.Validate(strings.Repeat("a", 11)); err != ErrInvalidLength {
		t.Fatalf("11 characters: %v", err)
	}
	if err := s.Validate("ADMINISTRATOR1"); err != ErrCommonPassword {
		t.Fatalf("common password: %v", err)
	}
}
