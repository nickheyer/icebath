package sessions

import (
	"slices"
	"strings"
	"testing"
)

// Each key prefix ends with a colon, has no character that LIKE or GLOB reads as a wildcard, and is the start of no other key, so a
// pattern made from a prefix finds the keys that start with it and no others
func TestStateKeyPrefixesMatchExactly(t *testing.T) {
	t.Parallel()
	prefixes := []string{deferredPrefix, replacementPrefix, closePrefix, adoptedPrefix}
	for _, prefix := range prefixes {
		if !strings.HasSuffix(prefix, ":") || strings.ContainsAny(prefix, "_%*?[]") {
			t.Errorf("the prefix %q can match keys it does not start", prefix)
		}
		for _, other := range append(slices.Clone(prefixes), listRevisionKey) {
			if other != prefix && strings.HasPrefix(other, prefix) {
				t.Errorf("the prefix %q starts the key %q", prefix, other)
			}
		}
	}
	db := ledgerDB(t)
	for _, key := range append(slices.Clone(prefixes), listRevisionKey) {
		ledgerRun(t, db, `INSERT INTO state_meta (key, value) VALUES (?, '1'), (? || 'x', '1')`, key, key)
	}
	for _, prefix := range prefixes {
		for _, query := range []string{`SELECT key FROM state_meta WHERE key GLOB ? || '*' ORDER BY key`,
			`SELECT key FROM state_meta WHERE key LIKE ? || '%' ORDER BY key`} {
			rows, err := db.QueryContext(t.Context(), query, prefix)
			if err != nil {
				t.Fatal(err)
			}
			keys, err := collect(rows)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{prefix, prefix + "x"}; !slices.Equal(keys, want) {
				t.Errorf("%s with %q finds %v, want %v", query, prefix, keys, want)
			}
		}
	}
}
