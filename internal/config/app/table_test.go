package app

import (
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
)

func TestFieldsOfGroups(t *testing.T) {
	entry := map[string]any{"command": "run", "OAuth": map[string]any{"Client_ID": "me", "client_secret": config.Hidden}}
	for key, want := range map[string]any{"command": "run", "oauth.client_id": "me", "OAUTH.CLIENT_SECRET": config.Hidden, "oauth.port": nil,
		"missing.field": nil} {
		if got := heldAt(entry, key); got != want {
			t.Fatalf("%s has %v rather than %v", key, got, want)
		}
	}
	// putAt writes a group field into a copy of its group, and removes a group that the change leaves empty
	put := putAt(entry, "OAuth.port", 8080)
	if !reflect.DeepEqual(put["OAuth"], map[string]any{"Client_ID": "me", "client_secret": config.Hidden, "port": 8080}) {
		t.Fatalf("the entry has %v after the put", put)
	}
	if _, changed := entry["OAuth"].(map[string]any)["port"]; changed {
		t.Fatal("putting a field changed the entry it was put into")
	}
	taken := putAt(putAt(map[string]any{"command": "run", "tools": map[string]any{"include": []any{"a"}}}, "tools.include", nil), "x", nil)
	if !reflect.DeepEqual(taken, map[string]any{"command": "run"}) {
		t.Fatalf("the entry has %v after the removal", taken)
	}
	// A secret kept inside a group is found where the fields declare it
	fields := []*configv1.Setting{{Key: "command", Kind: configv1.Kind_KIND_TEXT}, {Key: "oauth.client_secret",
		Kind: configv1.Kind_KIND_TEXT, Secret: true}}
	if !entryMasks(fields, entry) || entryMasks(fields, map[string]any{"oauth": map[string]any{"client_secret": ""}}) {
		t.Fatal("the group secret is not found where the fields declare it")
	}
}

func TestSecretsHeldByReference(t *testing.T) {
	secret := &configv1.Setting{Title: "Value", Kind: configv1.Kind_KIND_TEXT, Secret: true}
	for value, want := range map[any]string{"${GITHUB_TOKEN}": "${GITHUB_TOKEN}", config.Hidden: config.Hidden, "": ""} {
		if got := fieldWords(secret, value); got != want {
			t.Fatalf("a secret with %v is shown as %q", value, got)
		}
	}
}

func TestReferencesTyped(t *testing.T) {
	number := &configv1.Setting{Title: "Count", Kind: configv1.Kind_KIND_NUMBER, Least: "1"}
	length := &configv1.Setting{Title: "Wait", Kind: configv1.Kind_KIND_DURATION, Unit: "s"}
	address := &configv1.Setting{Title: "Address", Kind: configv1.Kind_KIND_TEXT, Starts: []string{"https://"}}
	for _, tc := range []struct {
		setting *configv1.Setting
		typed   string
		ok      bool
	}{
		{number, "${COUNT}", true}, {number, "0", false}, {number, "many", false}, {length, "${WAIT}", true}, {length, "soon", false},
		{address, "${ADDRESS}/mcp", true}, {address, "ftp://x", false},
	} {
		if problem := check(tc.setting, tc.typed, ""); (problem == "") != tc.ok {
			t.Fatalf("%s typed %q is refused with %q", tc.setting.GetTitle(), tc.typed, problem)
		}
	}
}
