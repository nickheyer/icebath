package credential

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Start of every variable Variable names, so a variable icebath made to keep the key of a setting is known as its own
const VariablePrefix = "ICEBATH_SECRET_"

// Name of the variable of the .env that keeps the key written to a setting out of the settings file: VariablePrefix, the key in capitals
// with every run of characters other than letters and digits made one underscore, and the first eight hex digits of the SHA-256 of the key
// exactly as given, in capitals. The digits keep two keys apart whose capitals read alike, such as a.b_c and a_b.c, or My_Task and
// my_task, so no two keys ever share a variable
func Variable(key string) string {
	sum := sha256.Sum256([]byte(key))
	digest := strings.ToUpper(hex.EncodeToString(sum[:4]))
	if readable := slug(key); readable != "" {
		return VariablePrefix + readable + "_" + digest
	}
	return VariablePrefix + digest
}

// The text in capitals with every run of characters other than the letters A to Z and the digits made one underscore, and no underscore
// at either end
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
