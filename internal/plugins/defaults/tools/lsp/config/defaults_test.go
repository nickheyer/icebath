package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func TestServersDeclareTheFieldsOfEachServer(t *testing.T) {
	entry := ServerFields()
	keys := make([]string, len(entry))
	for i, field := range entry {
		keys[i] = field.Key
	}
	if !slices.Equal(keys, Keys(true)) {
		t.Fatalf("the servers table declares %v, a server a person added holds %v", keys, Keys(true))
	}
	// The section of every server, one icebath knows or one a person added, holds fields the table declares just so
	const prefix = Servers + ".mine"
	for _, added := range []bool{false, true} {
		for _, field := range Fields(prefix, "mine-ls", added) {
			key, ok := strings.CutPrefix(field.Key, prefix+".")
			at := slices.IndexFunc(entry, func(declared config.Setting) bool { return declared.Key == key })
			if !ok || at < 0 {
				t.Fatalf("the servers table declares no field %s", field.Key)
			}
			if config.Secretive(entry[at]) != config.Secretive(field) || entry[at].Kind() != field.Kind() {
				t.Fatalf("%s is declared as %+v by its section and as %+v by the table", key, field, entry[at])
			}
		}
	}
	if !slices.Equal(Keys(false), []string{Command, Env, Init, Disabled}) {
		t.Fatalf("a server icebath knows holds %v", Keys(false))
	}
	// The value of a variable is a secret, and nothing else of a server is
	for _, field := range entry {
		if config.Secretive(field) != (field.Key == Env) {
			t.Fatalf("%s is declared secret: %v", field.Key, config.Secretive(field))
		}
	}
	// A server a person added has a whole command line, which names no program to look for
	if at := slices.IndexFunc(entry, func(field config.Setting) bool { return field.Key == Command }); entry[at].Path != nil {
		t.Fatalf("the command of an entry is declared a path: %+v", entry[at].Path)
	}
}
