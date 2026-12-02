package install

import (
	"fmt"
	"slices"
	"time"
)

// A public key the releases of icebath are signed with
type Key struct {
	// Day it was added, and the day after which a release signed by it alone is refused, zero while it is in use
	Added, Retired time.Time
	// The key as PKIX PEM, as cosign public-key prints it: ECDSA P-256 or Ed25519
	PEM string
}

// Keys this build trusts to have signed a release and the channel archive. The release pipeline signs with the owner's key, whose public
// half is added here; rotating it adds the new key and sets Retired of the old one. The install scripts check a release with the same
// list, written again in each: TRUSTED_KEYS of scripts/install.sh and $TrustedKeys of scripts/install.ps1, which only checks an Ed25519
// key where openssl is on PATH, so the key is best ECDSA P-256, the kind cosign makes
var trusted = []Key{
	{Added: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), PEM: `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEB0FbRI6v8AkU97VfEzjV9ZL0GzHO
Gu2U0jbZgXOTyoh08BHB7gOExFpQGHlt6LBF2fvVFASqJD/ROTqzFoXWAw==
-----END PUBLIC KEY-----
`},
}

// Keys this build trusts, the oldest first, which icebath.app publishes for a person to check a download with; an error names a key that
// does not read as one a release can be checked with
func Trusted() ([]Key, error) {
	keys := slices.Clone(trusted)
	for _, key := range keys {
		if _, err := parseKey(key.PEM); err != nil {
			return nil, fmt.Errorf("The key added %s does not read as a key releases are checked with: %v.", key.Added.Format(time.DateOnly),
				err)
		}
	}
	slices.SortStableFunc(keys, func(a, b Key) int { return a.Added.Compare(b.Added) })
	return keys, nil
}
