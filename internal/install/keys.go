package install

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

// Key represents a release-signing public key.
type Key struct {
	// Added is when the key was introduced; Retired is the cutoff date after which signatures from it are rejected (zero while active).
	Added, Retired time.Time
	// PKIX PEM-encoded public key (ECDSA P-256 or Ed25519) as output by cosign public-key.
	PEM string
}

// Trusted release-signing public keys, built on first use. When rotating keys, add the new key and set Retired on the old one.
// Keep in sync with TRUSTED_KEYS in scripts/install.sh and $TrustedKeys in scripts/install.ps1 (prefer ECDSA P-256 for OpenSSL compatibility).
var trusted = sync.OnceValue(func() []Key {
	return []Key{
		{Added: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), PEM: `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEB0FbRI6v8AkU97VfEzjV9ZL0GzHO
Gu2U0jbZgXOTyoh08BHB7gOExFpQGHlt6LBF2fvVFASqJD/ROTqzFoXWAw==
-----END PUBLIC KEY-----
`},
	}
})

// Trusted returns the release-signing keys sorted oldest first, returning an error if any embedded key is invalid.
func Trusted() ([]Key, error) {
	keys := slices.Clone(trusted())
	for _, key := range keys {
		if _, err := parseKey(key.PEM); err != nil {
			return nil, fmt.Errorf("Invalid release signing key added %s: %v.", key.Added.Format(time.DateOnly),
				err)
		}
	}
	slices.SortStableFunc(keys, func(a, b Key) int { return a.Added.Compare(b.Added) })
	return keys, nil
}
