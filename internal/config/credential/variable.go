package credential

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// VariablePrefix prefixes generated .env variable names for extracted config secrets.
const VariablePrefix = "ICEBATH_SECRET_"

// Variable returns the .env variable name for key, combining VariablePrefix, an uppercased alphanumeric slug, and an 8-hex-digit SHA-256 digest of key.
// The digest prevents collisions between keys that share the same uppercased slug (e.g. a.b_c and a_b.c).
func Variable(key string) string {
	sum := sha256.Sum256([]byte(key))
	digest := strings.ToUpper(hex.EncodeToString(sum[:4]))
	if readable := slug(key); readable != "" {
		return VariablePrefix + readable + "_" + digest
	}
	return VariablePrefix + digest
}

// slug uppercases text and collapses non-alphanumeric runs into single underscores, trimming leading and trailing underscores.
func slug(text string) string {
	var b strings.Builder
	gap := false
	for _, r := range strings.ToUpper(text) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			if gap && b.Len() > 0 {
				b.WriteByte('_')
			}
			gap = false
			b.WriteRune(r)
			continue
		}
		gap = true
	}
	return b.String()
}
