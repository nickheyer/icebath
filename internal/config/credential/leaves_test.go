package credential

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Secret and EnvKey classify credential paths and .env variable names, excluding address/user/id suffixes and index segments.
func TestSecretNames(t *testing.T) {
	declared := []string{"SAMPLE_KEY", "SAMPLE_SSH_HOST", "SAMPLE_SSH_USER", "SAMPLE_SSH_PORT", "SAMPLE_API_URL", "SAMPLE_PROJECT_ID"}
	for key, want := range map[string]bool{"api_key": true, "providers.x.accounts.a.api_key": true, "mcp.servers.s.headers.X-API-Key": true,
		"Authorization": true, "client_secret": true, "x.private_key": true, "SAMPLE_SECRET_ACCESS_KEY": true, "SAMPLE_API_KEY": true,
		"sample_api_key": true, "SAMPLE_KEY": true, "SUDO_PASSWORD": true, "SAMPLE_SSH_KEY": true, "SAMPLE_SSH_PORT": true, "x.token.0": true,
		"token_count": false, "secret_santa": false, "auth": false, "x.tokens.0": false, "SAMPLE_SSH_HOST": false, "SAMPLE_SSH_USER": false,
		"SAMPLE_API_URL": false, "SAMPLE_PROJECT_ID": false, "display.personality": false, "x.base_url": false, "0": false, "": false,
		"x.token_url": false} {
		if got := Secret(key, declared...); got != want {
			t.Errorf("Secret(%q) gave %t, not %t", key, got, want)
		}
	}
	for key, want := range map[string]bool{"SAMPLE_API_KEY": true, "sample_api_key": true, "SAMPLE_KEY": true, "sample_ssh_port": true,
		"SAMPLE_TOKEN": true, "CLIENT_SECRET": true, "a.b_token": false, "ICEBATH_TIMEZONE": false, "SAMPLE_ALLOWED_USERS": false} {
		if got := EnvKey(key, declared...); got != want {
			t.Errorf("EnvKey(%q) gave %t, not %t", key, got, want)
		}
	}
}

// Leaves finds nested credentials in sorted map order, identifies list items stably, and escapes literal dots in keys.
func TestLeavesOfADocument(t *testing.T) {
	doc := map[string]any{
		"api_key":   map[string]any{"nested": "x"},
		"auxiliary": map[string]any{"vision": map[string]any{"provider": "custom", "api_key": "k1"}},
		"custom_providers": []any{
			map[string]any{"name": "a", "api_key": "k2", "id": 3},
			map[string]any{"id": 7, "token": "k3"},
			map[string]any{"key": "z", "secret": "k4"},
			map[string]any{"api_key": "k5"},
			"plain",
		},
		"mcp": map[string]any{"servers": map[string]any{"s": map[string]any{
			"headers": map[string]any{"X-API-Key": "k6", "Accept": "json"},
			"env":     map[string]any{"TERMINAL_SSH_HOST": "h", "FOO_TOKEN": "k7"},
		}}},
		"providers": map[string]any{"lab.example": map[string]any{"api_key": "k8"}},
	}
	want := []Leaf{
		{Path: "auxiliary.vision.api_key", Where: []string{"auxiliary", "vision", "api_key"}, Value: "k1"},
		{Path: "custom_providers.0.api_key", Where: []string{"custom_providers", "[name=a]", "api_key"}, Value: "k2"},
		{Path: "custom_providers.1.token", Where: []string{"custom_providers", "[id=7]", "token"}, Value: "k3"},
		{Path: "custom_providers.2.key", Where: []string{"custom_providers", "[key=z]", "key"}, Value: "z"},
		{Path: "custom_providers.2.secret", Where: []string{"custom_providers", "[key=z]", "secret"}, Value: "k4"},
		{Path: "custom_providers.3.api_key", Where: []string{"custom_providers", "[*]", "api_key"}, Value: "k5"},
		{Path: "mcp.servers.s.env.FOO_TOKEN", Where: []string{"mcp", "servers", "s", "env", "FOO_TOKEN"}, Value: "k7"},
		{Path: "mcp.servers.s.headers.X-API-Key", Where: []string{"mcp", "servers", "s", "headers", "X-API-Key"}, Value: "k6"},
		{Path: `providers.lab\.example.api_key`, Where: []string{"providers", "lab.example", "api_key"}, Value: "k8"},
	}
	if got := Leaves(doc, nil, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("Leaves gave\n%#v\nnot\n%#v", got, want)
	}
}

// Leaves handles typed slices, typed maps, and raw byte slices without recursing into []byte.
func TestLeavesOfTypedValues(t *testing.T) {
	doc := map[string]any{"token": []string{"a", "b"}, "rows": []map[string]string{{"name": "n", "api_key": "k"}},
		"loose": map[any]any{"secret": "s", 1: "one"}, "blob": map[string]any{"api_key": []byte("raw")}}
	want := []Leaf{
		{Path: "blob.api_key", Where: []string{"blob", "api_key"}, Value: []byte("raw")},
		{Path: "loose.secret", Where: []string{"loose", "secret"}, Value: "s"},
		{Path: "rows.0.api_key", Where: []string{"rows", "[name=n]", "api_key"}, Value: "k"},
		{Path: "token.0", Where: []string{"token", "[*]"}, Value: "a"},
		{Path: "token.1", Where: []string{"token", "[*]"}, Value: "b"},
	}
	if got := Leaves(doc, nil, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("Leaves gave\n%#v\nnot\n%#v", got, want)
	}
}

// Leaves walks values relative to a key prefix and treats scalars as credentials when the prefix itself is a credential.
func TestLeavesBelowAKey(t *testing.T) {
	prefix := []string{"providers", "x", "accounts", "a", "api_key"}
	want := []Leaf{{Path: "providers.x.accounts.a.api_key", Where: prefix, Value: "sk-x"}}
	if got := Leaves("sk-x", prefix, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("Leaves for a credential key returned %#v", got)
	}
	if got := Leaves("v", []string{"display", "personality"}, nil); len(got) != 0 {
		t.Errorf("Leaves for a non-credential setting returned %#v", got)
	}
	if got := Leaves("sk-x", nil, nil); len(got) != 0 {
		t.Errorf("Leaves without a key prefix returned %#v", got)
	}
	got := Leaves(map[string]any{"username": "op", "password": "p"}, []string{"dashboard", "basic_auth"}, nil)
	want = []Leaf{{Path: "dashboard.basic_auth.password", Where: []string{"dashboard", "basic_auth", "password"}, Value: "p"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Leaves below a key returned %#v", got)
	}
}

// A custom secret predicate receives full path segments with list items identified by index and overrides default name matching.
func TestLeavesByADeclaredTest(t *testing.T) {
	var asked [][]string
	secret := func(path []string) bool {
		asked = append(asked, path)
		return slices.Equal(path, []string{"kit", "servers", "one", "session"}) || slices.Equal(path, []string{"kit", "servers", "list", "1"})
	}
	doc := map[string]any{"one": map[string]any{"session": "s", "api_key": "k"}, "list": []any{"a", "b"}}
	got := Leaves(doc, []string{"kit", "servers"}, secret)
	want := []Leaf{
		{Path: "kit.servers.list.1", Where: []string{"kit", "servers", "list", "[*]"}, Value: "b"},
		{Path: "kit.servers.one.session", Where: []string{"kit", "servers", "one", "session"}, Value: "s"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Leaves gave %#v", got)
	}
	if !slices.ContainsFunc(asked, func(path []string) bool { return slices.Equal(path, []string{"kit", "servers", "one", "api_key"}) }) {
		t.Errorf("Secret predicate was not called for every part: %q", asked)
	}
}

// Existing masks at the same stable list identity survive reordering or sibling deletion, while masks in new entries are rejected.
func TestAMaskHeldBesideAMovedEntryIsKept(t *testing.T) {
	held := func() any {
		return map[string]any{"custom_providers": []any{map[string]any{"name": "a", "api_key": live}, map[string]any{"name": "b", "api_key": "***"}}}
	}
	removed := map[string]any{"custom_providers": []any{map[string]any{"name": "b", "api_key": "***"}}}
	if err := Refuse(removed, held, nil, nil); err != nil {
		t.Errorf("Removing the entry beside an existing mask was refused: %v", err)
	}
	moved := map[string]any{"custom_providers": []any{map[string]any{"name": "b", "api_key": "***"}, map[string]any{"name": "a", "api_key": live}}}
	if err := Refuse(moved, held, nil, nil); err != nil {
		t.Errorf("Moving entries beside an existing mask was refused: %v", err)
	}
	added := map[string]any{"custom_providers": []any{map[string]any{"name": "b", "api_key": "***"},
		map[string]any{"name": "c", "api_key": "sk-pro...aaaa"}}}
	err := Refuse(added, held, nil, nil)
	if masked, ok := errors.AsType[*MaskError](err); !ok || !slices.Equal(masked.Paths, []string{"custom_providers.1.api_key"}) {
		t.Errorf("A new mask in a new entry gave %v", err)
	}
}

// A mask stored at one path does not permit masks at other paths.
func TestAMaskHeldElsewhereExemptsNothing(t *testing.T) {
	held := func() any {
		return map[string]any{"model": map[string]any{"api_key": live}, "auxiliary": map[string]any{"vision": map[string]any{"api_key": live}},
			"custom_providers": []any{map[string]any{"name": "a", "api_key": live}, map[string]any{"name": "b", "api_key": "***"}}}
	}
	for path, doc := range map[string]map[string]any{
		"model.api_key":              {"model": map[string]any{"api_key": "***"}},
		"auxiliary.vision.api_key":   {"auxiliary": map[string]any{"vision": map[string]any{"api_key": "***"}}},
		"custom_providers.0.api_key": {"custom_providers": []any{map[string]any{"name": "a", "api_key": "***"}}},
	} {
		err := Refuse(doc, held, nil, nil)
		if masked, ok := errors.AsType[*MaskError](err); !ok || !slices.Equal(masked.Paths, []string{path}) {
			t.Errorf("A mask at %s gave %v", path, err)
		}
	}
}

// Refuse invokes the stored-value callback only when the incoming value contains a suspect mask.
func TestWhatIsHeldIsReadOnlyForAMask(t *testing.T) {
	never := func() any {
		t.Fatalf("stored-value callback was called for a value without masks")
		return nil
	}
	for _, doc := range []any{map[string]any{"auxiliary": map[string]any{"vision": map[string]any{"api_key": "${AUXILIARY_VISION_API_KEY}"}}},
		map[string]any{"model": map[string]any{"api_key": live, "default": "b"}}, map[string]any{"display": map[string]any{"personality": "***"}}} {
		if err := Refuse(doc, never, nil, nil); err != nil {
			t.Errorf("%v was refused: %v", doc, err)
		}
	}
	read := 0
	held := func() any {
		read++
		return map[string]any{"model": map[string]any{"api_key": "sk-...", "default": "a"}}
	}
	if err := Refuse(map[string]any{"model": map[string]any{"api_key": "sk-...", "default": "b"}}, held, nil, nil); err != nil || read != 1 {
		t.Errorf("Write beside an existing mask returned %v after %d reads", err, read)
	}
	if err := Refuse(map[string]any{"model": map[string]any{"api_key": "sk-..."}}, nil, nil, nil); err == nil {
		t.Errorf("Mask with no stored value was accepted")
	}
}

// Password fields reject only redaction markers or masks of their stored value, allowing arbitrary mask-shaped literals.
func TestAPasswordLeafRefusesOnlyItsOwnMask(t *testing.T) {
	stored := "correct-horse-" + "battery9"
	held := func() any {
		return map[string]any{"dashboard": map[string]any{"basic_auth": map[string]any{"username": "op", "password": stored}}}
	}
	doc := func(password string) any {
		return map[string]any{"dashboard": map[string]any{"basic_auth": map[string]any{"username": "op", "password": password}}}
	}
	for _, mask := range []string{redact.Short(stored), "***", "[REDACTED]", Hidden} {
		err := Refuse(doc(mask), held, nil, nil)
		if masked, ok := errors.AsType[*MaskError](err); !ok || !slices.Equal(masked.Paths, []string{"dashboard.basic_auth.password"}) {
			t.Errorf("The password took %q: %v", mask, err)
		}
	}
	for _, password := range []string{"Hello...2026", "p...word", "wait" + ellipsis + "1234", "****"} {
		if err := Refuse(doc(password), held, nil, nil); err != nil {
			t.Errorf("The password %q was refused: %v", password, err)
		}
	}
	spaced := "my secret password 2026"
	kept := func() any { return map[string]any{"username": "op", "password": spaced} }
	for _, mask := range []string{redact.Short(spaced), redact.Ends(spaced)} {
		if err := Refuse(map[string]any{"username": "op", "password": mask}, kept, []string{"dashboard", "basic_auth"}, nil); err == nil {
			t.Errorf("The spaced password took its own mask %q in its table", mask)
		}
		alone := func() any { return spaced }
		if err := Refuse(mask, alone, []string{"dashboard", "basic_auth", "password"}, nil); err == nil {
			t.Errorf("The spaced password accepted its own mask %q when written directly", mask)
		}
	}
}

// Scalar credential writes reject all masks, while non-credential settings accept any value.
func TestAKeyWrittenAloneRefusesMasks(t *testing.T) {
	held := func() any { return live }
	for _, mask := range []string{"***", "*** ***", "sk-pro...WXYZ", "[REDACTED PRIVATE KEY]", "sk-pro...aaaa"} {
		err := Refuse(mask, held, []string{"mcp", "servers", "s", "headers", "X-API-Key"}, nil)
		if masked, ok := errors.AsType[*MaskError](err); !ok || !slices.Equal(masked.Paths, []string{"mcp.servers.s.headers.X-API-Key"}) {
			t.Errorf("The header took %q: %v", mask, err)
		}
	}
	if err := Refuse(live, held, []string{"model", "api_key"}, nil); err != nil {
		t.Errorf("A real key was refused: %v", err)
	}
	if err := Refuse("***", func() any { return "kawaii" }, []string{"display", "personality"}, nil); err != nil {
		t.Errorf("non-credential setting rejected ***: %v", err)
	}
}

// MaskError lists up to five keys individually and summarizes the remainder, using singular phrasing for a single key.
func TestMaskErrorNamesFiveKeys(t *testing.T) {
	doc := map[string]any{}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		doc[name] = map[string]any{"api_key": "***"}
	}
	err := Refuse(doc, func() any { return nil }, nil, nil)
	masked, ok := errors.AsType[*MaskError](err)
	if !ok || len(masked.Paths) != 7 {
		t.Fatalf("seven masks returned %v", err)
	}
	want := "a.api_key, b.api_key, c.api_key, d.api_key, e.api_key and 2 more contain masked copies of keys, not the actual keys, so " +
		"nothing was saved. Enter the real keys or ${NAME} variable references."
	if got := err.Error(); got != want {
		t.Errorf("seven masks error = %q, want %q", got, want)
	}
	five := &MaskError{Paths: []string{"a", "b", "c", "d", "e"}}
	if got, want := five.Error(), "a, b, c, d and e contain masked copies of keys, not the actual keys, so nothing was saved. Enter the "+
		"real keys or ${NAME} variable references."; got != want {
		t.Errorf("five masks error = %q, want %q", got, want)
	}
	one := &MaskError{Paths: []string{"model.api_key"}}
	if got, want := one.Error(), "model.api_key contains a masked copy of a key, not the actual key, so nothing was saved. Enter the real key "+
		"or a ${NAME} variable reference."; got != want {
		t.Errorf("one mask error = %q, want %q", got, want)
	}
}
