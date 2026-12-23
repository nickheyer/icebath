package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func TestServersDeclareTheFieldsOfEachServer(t *testing.T) {
	entry := ServerFields()
	keys := make([]string, len(entry))
	for i, field := range entry {
		keys[i] = field.Key
	}
	if !slices.Equal(keys, Keys(true)) {
		t.Fatalf("ServerFields returned %v, want %v", keys, Keys(true))
	}
	// Verify both built-in and custom server sections match the ServerFields schema.
	const prefix = Servers + ".mine"
	for _, added := range []bool{false, true} {
		for _, field := range Fields(prefix, added) {
			key, ok := strings.CutPrefix(field.Key, prefix+".")
			at := slices.IndexFunc(entry, func(declared config.Setting) bool { return declared.Key == key })
			if !ok || at < 0 {
				t.Fatalf("ServerFields is missing field %s", field.Key)
			}
			if config.Secretive(entry[at]) != config.Secretive(field) || entry[at].Kind() != field.Kind() {
				t.Fatalf("%s is declared as %+v by its section and as %+v by the table", key, field, entry[at])
			}
		}
	}
	if !slices.Equal(Keys(false), []string{Command, Env, Init, Disabled}) {
		t.Fatalf("Keys(false) = %v, want %v", Keys(false), []string{Command, Env, Init, Disabled})
	}
	// Only environment variable values should be marked secret.
	for _, field := range entry {
		if config.Secretive(field) != (field.Key == Env) {
			t.Fatalf("%s is declared secret: %v", field.Key, config.Secretive(field))
		}
	}
	// Custom server commands accept arbitrary command lines rather than a binary path.
	if at := slices.IndexFunc(entry, func(field config.Setting) bool { return field.Key == Command }); entry[at].Path != nil {
		t.Fatalf("custom command field should not have a Path constraint: %+v", entry[at].Path)
	}
}
