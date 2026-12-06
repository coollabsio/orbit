// Package password hashes and checks user passwords : argon2id PHC strings with
// m=19456, t=2, p=1, a 32-byte output and a 16-byte salt, so hashes made by Orbit 0.5.1 verify here and the
// other way round.
package password

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"
	"golang.org/x/crypto/argon2"
	"golang.org/x/sync/semaphore"
)

const CommonPasswordDatasetVersion = "2026-09-04.v1"

//go:embed common-passwords-2026-09-04.v1.txt
var commonPasswords string

var (
	ErrInvalidLength  = errors.New("password must contain between 12 and 128 characters")
	ErrCommonPassword = errors.New("password is too common")
	ErrInvalidHash    = errors.New("stored password hash is invalid")
	ErrHashingFailed  = errors.New("password hashing failed")
)

const (
	saltBytes   = 16
	outputBytes = 32
	version13   = 0x13
)

// b64 is the PHC string's Base64: the standard alphabet without padding.
var b64 = base64.RawStdEncoding

type Verification struct {
	Valid bool
	// A new hash with the current parameters, when the stored one is valid but uses others.
	ReplacementHash string
}

// Params are argon2id's costs: memory in KiB, iterations, lanes.
type Params struct{ MemoryKiB, Time, Parallelism uint32 }

// DefaultParams is the argon2 crate's Params::default().
var DefaultParams = Params{MemoryKiB: 19 * 1024, Time: 2, Parallelism: 1}

type Service struct{ params Params }

// NewService is the service with DefaultParams (PasswordService::default).
func NewService() Service { return Service{params: DefaultParams} }

// WithArgon2Params checks the costs like the argon2 crate's Params::new.
func WithArgon2Params(memoryKiB, time, parallelism uint32) (Service, error) {
	if parallelism < 1 || parallelism > 0xFFFFFF || time < 1 || memoryKiB < 8*parallelism {
		return Service{}, ErrHashingFailed
	}
	return Service{params: Params{memoryKiB, time, parallelism}}, nil
}

func (s Service) Hash(password string) (string, error) {
	if err := s.Validate(password); err != nil {
		return "", err
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", ErrHashingFailed
	}
	p := s.params
	key := argon2.IDKey([]byte(password), salt, p.Time, p.MemoryKiB, uint8(p.Parallelism), outputBytes)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", p.MemoryKiB, p.Time, p.Parallelism,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// Validate checks the length in grapheme clusters (12 to 128) and the list of common passwords (ASCII case
// folding only).
func (s Service) Validate(password string) error {
	if n := uniseg.GraphemeClusterCount(password); n < 12 || n > 128 {
		return ErrInvalidLength
	}
	for _, common := range strings.Split(commonPasswords, "\n") {
		if common = strings.TrimSuffix(common, "\r"); common != "" && equalFoldASCII(password, common) {
			return ErrCommonPassword
		}
	}
	return nil
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// phc is a parsed argon2 PHC string.
type phc struct {
	algorithm string
	version   uint32
	params    Params
	salt      []byte
	hash      []byte
	// explicit is true when the string names the version and all of m, t and p; Verify rehashes otherwise.
	explicit bool
}

// parsePHC reads $<alg>[$v=<n>][$m=..,t=..,p=..]$<salt>$<hash>. Missing costs take the argon2 defaults, like
// the argon2 crate.
func parsePHC(encoded string) (phc, bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) < 4 || parts[0] != "" {
		return phc{}, false
	}
	h := phc{algorithm: parts[1], version: version13, params: DefaultParams}
	rest := parts[2:]
	hasVersion, named := false, map[string]bool{}
	if strings.HasPrefix(rest[0], "v=") {
		v, err := strconv.ParseUint(rest[0][2:], 10, 32)
		if err != nil {
			return phc{}, false
		}
		h.version = uint32(v)
		hasVersion = true
		rest = rest[1:]
	}
	if len(rest) == 3 {
		for _, pair := range strings.Split(rest[0], ",") {
			name, value, ok := strings.Cut(pair, "=")
			if !ok {
				return phc{}, false
			}
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return phc{}, false
			}
			named[name] = true
			switch name {
			case "m":
				h.params.MemoryKiB = uint32(n)
			case "t":
				h.params.Time = uint32(n)
			case "p":
				h.params.Parallelism = uint32(n)
			default:
				return phc{}, false
			}
		}
		rest = rest[1:]
	}
	if len(rest) != 2 {
		return phc{}, false
	}
	h.explicit = hasVersion && named["m"] && named["t"] && named["p"]
	var err error
	if h.salt, err = b64.DecodeString(rest[0]); err != nil || len(h.salt) < 8 {
		return phc{}, false
	}
	if h.hash, err = b64.DecodeString(rest[1]); err != nil || len(h.hash) < 4 {
		return phc{}, false
	}
	return h, true
}

// Verify checks password against a stored hash. Go's argon2 has argon2id and argon2i of version 0x13; another
// variant or version is reported as invalid (Orbit only ever wrote argon2id v19).
func (s Service) Verify(password, encodedHash string) (Verification, error) {
	h, ok := parsePHC(encodedHash)
	if !ok || h.params.Parallelism < 1 || h.params.Parallelism > 0xFFFFFF || h.params.Time < 1 {
		return Verification{}, ErrInvalidHash
	}
	var key []byte
	p := h.params
	switch {
	case h.version != version13:
		return Verification{}, nil
	case h.algorithm == "argon2id":
		key = argon2.IDKey([]byte(password), h.salt, p.Time, p.MemoryKiB, uint8(p.Parallelism), uint32(len(h.hash)))
	case h.algorithm == "argon2i":
		key = argon2.Key([]byte(password), h.salt, p.Time, p.MemoryKiB, uint8(p.Parallelism), uint32(len(h.hash)))
	case h.algorithm == "argon2d":
		return Verification{}, nil
	default:
		return Verification{}, ErrInvalidHash
	}
	if subtle.ConstantTimeCompare(key, h.hash) != 1 {
		return Verification{}, nil
	}
	result := Verification{Valid: true}
	if h.algorithm != "argon2id" || !h.explicit || h.params != s.params {
		replacement, err := s.Hash(password)
		if err != nil {
			return Verification{}, err
		}
		result.ReplacementHash = replacement
	}
	return result, nil
}

// Executor runs hashes and checks with at most maxParallelism at once (PasswordExecutor).
type Executor struct {
	service        Service
	permits        *semaphore.Weighted
	maxParallelism int
}

func NewExecutor(service Service, maxParallelism int) (*Executor, error) {
	if maxParallelism <= 0 {
		return nil, ErrHashingFailed
	}
	return &Executor{service: service, permits: semaphore.NewWeighted(int64(maxParallelism)),
		maxParallelism: maxParallelism}, nil
}

func (e *Executor) MaxParallelism() int { return e.maxParallelism }

func (e *Executor) Hash(ctx context.Context, password string) (string, error) {
	if err := e.permits.Acquire(ctx, 1); err != nil {
		return "", ErrHashingFailed
	}
	defer e.permits.Release(1)
	return e.service.Hash(password)
}

func (e *Executor) Verify(ctx context.Context, password, encodedHash string) (Verification, error) {
	if err := e.permits.Acquire(ctx, 1); err != nil {
		return Verification{}, ErrHashingFailed
	}
	defer e.permits.Release(1)
	return e.service.Verify(password, encodedHash)
}
