package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
)

func TestDeclaredSecretsMasked(t *testing.T) {
	value := []config.Setting{{Title: "Value", Default: "", Secret: true}}
	values := config.Setting{Key: "net.values", Default: map[string]any{}, Entry: &config.Entry{Fields: value}}
	servers := config.Setting{Key: "net.servers", Default: map[string]any{}, Entry: &config.Entry{Fields: []config.Setting{
		{Key: "command", Default: ""},
		{Key: "passphrase", Default: "", Secret: true},
		{Key: "values", Default: map[string]any{}, Entry: &config.Entry{Fields: value}},
	}}}
	long := "a-credential-of-some-length"
	hidden := redact.Short(long)
	held := map[string]any{"one": map[string]any{"command": long, "passphrase": long, "token": long, "values": map[string]any{"PAT": long, "REF": "${PAT}"}}}
	want := map[string]any{"one": map[string]any{"command": long, "passphrase": hidden, "token": hidden, "values": map[string]any{"PAT": hidden, "REF": "${PAT}"}}}
	if got := shielded(servers, held, false); !reflect.DeepEqual(got, want) {
		t.Fatalf("servers masked = %v", got)
	}
	for path, part := range map[string]struct{ value, want any }{
		"one":            {held["one"], want["one"]},
		"one.command":    {long, long},
		"one.Passphrase": {long, hidden},
		"one.values":     {map[string]any{"PAT": long}, map[string]any{"PAT": hidden}},
		"one.values.PAT": {long, hidden},
		"one.other":      {long, long},
	} {
		if got := partShielded(servers, path, part.value, false); !reflect.DeepEqual(got, part.want) {
			t.Fatalf("%s masked = %v", path, got)
		}
	}
	if got := shielded(values, map[string]any{"PAT": long}, false); !reflect.DeepEqual(got, map[string]any{"PAT": hidden}) {
		t.Fatalf("values masked = %v", got)
	}
	if got := partShielded(values, "PAT", long, false); got != hidden {
		t.Fatalf("single value masked = %v", got)
	}
}

func TestListedSecretsKept(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "net", Title: "Net", Settings: []config.Setting{
		{Key: "net.servers", Title: "Servers", Default: map[string]any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: ""},
			{Key: "passphrase", Title: "Passphrase", Default: "", Secret: true},
		}}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	long := "a-credential-of-some-length"
	held := map[string]any{"one": map[string]any{"command": "run", "passphrase": long}, "two": map[string]any{"command": "go", "passphrase": ""}}
	if err := cfg.Set("net.servers", held); err != nil {
		t.Fatal(err)
	}
	s, ctx := &service{config: cfg, providers: &provider.Registry{}}, context.Background()
	// listed returns the YAML-encoded table setting and the listed passphrases for entries "one" and "two".
	listed := func() (table, one, two string) {
		response, err := s.List(ctx, &configv1.ListRequest{Entries: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, setting := range response.GetSettings() {
			switch setting.GetKey() {
			case "net.servers":
				table = setting.GetValue()
			case "net.servers.one.passphrase":
				one = setting.GetValue()
			case "net.servers.two.passphrase":
				two = setting.GetValue()
			}
		}
		return table, one, two
	}
	set := func(key, value string) {
		if _, err := s.Set(ctx, &configv1.SetRequest{Key: key, Value: value}); err != nil {
			t.Fatal(err)
		}
	}
	passphrase := func(name string) any { return config.Dig(cfg.Stored("net.servers"), name+".passphrase") }
	table, one, two := listed()
	if strings.Contains(table, long) || !strings.Contains(table, masked) || one != masked || two != "" {
		t.Fatalf("servers listed as %s; passphrases = %s, %s", table, one, two)
	}
	var whole map[string]any
	if err := yaml.Unmarshal([]byte(table), &whole); err != nil {
		t.Fatal(err)
	}
	if got := config.Dig(whole, "two.passphrase"); got != "" {
		t.Fatalf("empty passphrase listed as %v", got)
	}
	// Writing back the masked table preserves the existing secret.
	set("net.servers", table)
	if got := passphrase("one"); got != long {
		t.Fatalf("after write-back, passphrase = %v", got)
	}
	// Renaming the entry preserves its stored passphrase.
	whole["three"] = whole["one"]
	delete(whole, "one")
	renamed, err := encode(whole)
	if err != nil {
		t.Fatal(err)
	}
	set("net.servers", renamed)
	if got := passphrase("three"); got != long || cfg.Stored("net.servers.one") != nil {
		t.Fatalf("after rename, passphrase = %v", got)
	}
	// Setting a new literal moves it to .env and keeps a ${VAR} reference; writing the mask afterward is a no-op.
	set("net.servers.three.passphrase", `"new"`)
	set("net.servers.three.passphrase", masked)
	variable := credential.Variable("net.servers.three.passphrase")
	if got := passphrase("three"); got != "${"+variable+"}" || cfg.Dotenv()[variable] != "new" {
		t.Fatalf("after update, passphrase = %v, .env = %q", got, cfg.Dotenv()[variable])
	}
	// Writing a mask for a new entry does not store the placeholder.
	set("net.servers.four", "{command: run, passphrase: "+masked+"}")
	if got := passphrase("four"); got != nil || config.Dig(cfg.Stored("net.servers"), "four.command") != "run" {
		t.Fatalf("after masked create, passphrase = %v", got)
	}
}

func TestWholeWritesKeepTheFile(t *testing.T) {
	dir := t.TempDir()
	managed := filepath.Join(dir, "managed")
	t.Setenv(config.ManagedDirEnv, managed)
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("NET_URL", "https://example.test/one")
	// Add a managed entry absent from the profile config file.
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte("net:\n  servers:\n    pinned:\n      command: admin\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "net", Title: "Net", Settings: []config.Setting{
		{Key: "net.servers", Title: "Servers", Default: map[string]any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: ""},
			{Key: "url", Title: "Address", Default: ""},
			{Key: "passphrase", Title: "Passphrase", Default: "", Secret: true},
		}}},
	}}})
	long := "a-credential-of-some-length"
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	text := "net:\n  servers:\n    one:\n      command: run\n      url: ${NET_URL}\n    two:\n      command: go\n      passphrase: " + long +
		"\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	s, ctx := &service{config: cfg, providers: &provider.Registry{}}, context.Background()
	// listed returns the YAML-parsed net.servers table from List.
	listed := func() map[string]any {
		response, err := s.List(ctx, &configv1.ListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var whole map[string]any
		for _, setting := range response.GetSettings() {
			if setting.GetKey() == "net.servers" {
				if err := yaml.Unmarshal([]byte(setting.GetValue()), &whole); err != nil {
					t.Fatal(err)
				}
			}
		}
		return whole
	}
	set := func(whole map[string]any) {
		encoded, err := encode(whole)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers", Value: encoded}); err != nil {
			t.Fatal(err)
		}
	}
	file := func() string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	servers := func() map[string]any {
		held, _ := config.Dig(cfg.Held(false), "net.servers").(map[string]any)
		return held
	}
	referenced := map[string]any{"command": "run", "url": "${NET_URL}"}
	secret := map[string]any{"command": "go", "passphrase": long}
	whole := listed()
	// Listed output preserves references, masks literal secrets, and includes managed entries.
	if config.Dig(whole, "one.url") != "${NET_URL}" || config.Dig(whole, "two.passphrase") != masked || config.Dig(whole,
		"pinned.command") != "admin" {
		t.Fatalf("servers listed as %v", whole)
	}
	// Writing back the listed table leaves the file byte-for-byte identical.
	set(whole)
	if got := file(); got != text {
		t.Fatalf("after write-back, file =\n%s", got)
	}
	// Renaming the referenced entry preserves the literal-secret entry.
	whole = listed()
	whole["three"] = whole["one"]
	delete(whole, "one")
	set(whole)
	held := servers()
	if _, there := held["one"]; there || !reflect.DeepEqual(held["three"], referenced) || !reflect.DeepEqual(held["two"], secret) {
		t.Fatalf("after first rename, servers = %v", held)
	}
	// Renaming the secret entry preserves the referenced entry.
	whole = listed()
	whole["four"] = whole["two"]
	delete(whole, "two")
	set(whole)
	held = servers()
	if _, there := held["two"]; there || !reflect.DeepEqual(held["four"], secret) || !reflect.DeepEqual(held["three"], referenced) {
		t.Fatalf("after second rename, servers = %v", held)
	}
	// Updating a single field changes only that field in the file.
	before := file()
	whole = listed()
	whole["three"].(map[string]any)["command"] = "walk"
	set(whole)
	if got, want := file(), strings.Replace(before, "command: run", "command: walk", 1); got != want {
		t.Fatalf("after single-field edit, file =\n%s\nwant\n%s", got, want)
	}
	// Managed entries remain listed without being written into the profile config file.
	if _, there := servers()["pinned"]; there || strings.Contains(file(), "admin") || config.Dig(listed(), "pinned.command") != "admin" {
		t.Fatalf("managed entry leaked into profile file:\n%s", file())
	}
}

// listing creates a test Config with nested table fields, secrets, durations, and URLs.
func listing(t *testing.T) (*service, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "net", Title: "Net", Settings: []config.Setting{
		{Key: "net.servers", Title: "Servers", Default: map[string]any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: ""},
			{Key: "headers", Title: "Headers", Default: map[string]any{}, Entry: &config.Entry{Noun: "header", IgnoreCase: true,
				Fields: []config.Setting{
					{Title: "Value", Default: "", Secret: true},
				}}},
			{Key: "oauth.client_id", Title: "Client", Default: ""},
			{Key: "oauth.client_secret", Title: "Secret", Default: "", Secret: true},
		}}},
		{Key: "net.address", Title: "Address", Default: ""},
		{Key: "net.wait", Title: "Wait", Default: 30 * time.Second},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, providers: &provider.Registry{}}, cfg, filepath.Join(cfg.ProfileDir("default"), "config.yaml")
}

// filed writes text to path and triggers an initial icebath config write to normalize YAML formatting.
func filed(t *testing.T, cfg *config.Config, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return reread(t, path)
}

func reread(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestListedAsWritten(t *testing.T) {
	s, cfg, path := listing(t)
	ctx := context.Background()
	t.Setenv("NET_TOKEN", "a-token-never-shown")
	t.Setenv("NET_HOST", "example.test")
	filed(t, cfg, path,
		"net:\n  address: https://${NET_HOST}/${NET_MISSING}\n  wait: ${NET_WAIT}\n  servers:\n    one:\n"+
			"      command: run --token ${NET_TOKEN}\n"+
			"      headers:\n        Authorization: ${NET_TOKEN}\n        X-Key: literal-secret\n"+
			"      oauth:\n        client_id: me\n        client_secret: shh\n")
	response, err := s.List(ctx, &configv1.ListRequest{Entries: true})
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]*configv1.Setting{}
	for _, setting := range response.GetSettings() {
		settings[setting.GetKey()] = setting
		if strings.Contains(setting.GetValue()+setting.GetShown()+setting.GetHelp(), "a-token-never-shown") ||
			strings.Contains(setting.GetValue()+setting.GetShown(), "example.test") {
			t.Fatalf("%s shows the value of a variable: %s / %s", setting.GetKey(), setting.GetValue(), setting.GetShown())
		}
	}
	// Listed values preserve variable references and mask non-reference declared secrets.
	address := settings["net.address"]
	if address.GetValue() != "https://${NET_HOST}/${NET_MISSING}" || address.GetShown() != "https://${NET_HOST}/${NET_MISSING}" {
		t.Fatalf("address Value = %s, Shown = %s", address.GetValue(), address.GetShown())
	}
	if wait := settings["net.wait"]; wait.GetValue() != "${NET_WAIT}" || wait.GetShown() != "${NET_WAIT}" {
		t.Fatalf("wait Value = %s, Shown = %s", wait.GetValue(), wait.GetShown())
	}
	var servers map[string]any
	if err := yaml.Unmarshal([]byte(settings["net.servers"].GetValue()), &servers); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"one": map[string]any{"command": "run --token ${NET_TOKEN}",
		"headers": map[string]any{"Authorization": "${NET_TOKEN}",
			"X-Key": masked}, "oauth": map[string]any{"client_id": "me", "client_secret": masked}}}
	if !reflect.DeepEqual(servers, want) {
		t.Fatalf("servers = %v", servers)
	}
	if secret := settings["net.servers.one.oauth.client_secret"]; secret == nil || secret.GetValue() != masked ||
		secret.GetEntryOf() != "net.servers" {
		t.Fatalf("group secret = %v", secret)
	}
	// Unresolved variable references report only the missing variable name and .env location.
	if address.GetVariable() != "NET_MISSING" || !strings.Contains(address.GetHelp(), "NET_MISSING is not set") ||
		!strings.Contains(address.GetHelp(), ".env") || strings.Contains(address.GetHelp(), "NET_HOST") {
		t.Fatalf("address Variable = %q, Help = %q", address.GetVariable(), address.GetHelp())
	}
	if wait := settings["net.wait"]; wait.GetVariable() != "NET_WAIT" {
		t.Fatalf("wait Variable = %q", wait.GetVariable())
	}
	if command := settings["net.servers.one.command"]; command.GetVariable() != "" {
		t.Fatalf("command with resolved variables reported Variable = %q", command.GetVariable())
	}
	// Value returns the written expression with missing variable notes, or the expanded value when Raw is true.
	value, err := s.Value(ctx, &configv1.ValueRequest{Key: "net.address"})
	if err != nil {
		t.Fatal(err)
	}
	if value.GetYaml() != "https://${NET_HOST}/${NET_MISSING}" || !strings.Contains(value.GetNote(), "NET_MISSING is not set") {
		t.Fatalf("address Yaml = %s, Note = %q", value.GetYaml(), value.GetNote())
	}
	raw, err := s.Value(ctx, &configv1.ValueRequest{Key: "net.servers.one.headers.Authorization", Raw: true})
	if err != nil {
		t.Fatal(err)
	}
	if raw.GetYaml() != "a-token-never-shown" || raw.GetNote() != "" {
		t.Fatalf("raw header = %s", raw.GetYaml())
	}
}

func TestWritesKeepWhatIsWritten(t *testing.T) {
	s, cfg, path := listing(t)
	ctx := context.Background()
	t.Setenv("NET_TOKEN", "a-token-never-shown")
	before := filed(t, cfg, path, "net:\n  servers:\n    # the first\n    one:\n      command: run --token ${NET_TOKEN}\n      headers:\n"+
		"        # who calls\n        Authorization: Bearer ${NET_TOKEN}\n        X-Key: literal-secret\n"+
		"      oauth:\n        client_secret: shh\n"+
		"    # the second\n    two:\n      command: go\n")
	listed := func() map[string]any {
		response, err := s.Get(ctx, &configv1.GetRequest{Key: "net.servers"})
		if err != nil {
			t.Fatal(err)
		}
		var whole map[string]any
		if err := yaml.Unmarshal([]byte(response.GetSetting().GetValue()), &whole); err != nil {
			t.Fatal(err)
		}
		return whole
	}
	set := func(key string, value any) {
		t.Helper()
		encoded, err := encode(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Set(ctx, &configv1.SetRequest{Key: key, Value: encoded}); err != nil {
			t.Fatal(err)
		}
	}
	// Writing back the listed table leaves the file unchanged.
	set("net.servers", listed())
	if got := reread(t, path); got != before {
		t.Fatalf("after write-back, file =\n%s", got)
	}
	// Renaming an entry preserves its position, comments, secrets, and references.
	whole := listed()
	whole["three"] = whole["one"]
	delete(whole, "one")
	set("net.servers", whole)
	if got, want := reread(t, path), strings.Replace(before, "    one:", "    three:", 1); got != want {
		t.Fatalf("after rename, file =\n%s\nwant\n%s", got, want)
	}
	// Re-casing a header key preserves its position and comment.
	before = reread(t, path)
	headers, _ := config.Dig(listed(), "three.headers").(map[string]any)
	headers["authorization"] = headers["Authorization"]
	delete(headers, "Authorization")
	set("net.servers.three.headers", headers)
	if got, want := reread(t, path), strings.Replace(before, "        Authorization:", "        authorization:", 1); got != want {
		t.Fatalf("after re-casing header, file =\n%s\nwant\n%s", got, want)
	}
	// Re-casing a single header directly also preserves position and comments.
	before = reread(t, path)
	set("net.servers.three.headers.x-key", masked)
	if got, want := reread(t, path), strings.Replace(before, "        X-Key:", "        x-key:", 1); got != want {
		t.Fatalf("after single-key re-case, file =\n%s\nwant\n%s", got, want)
	}
	// Variable references are saved verbatim, and masked secrets remain unchanged.
	before = reread(t, path)
	set("net.servers.two.command", "${NET_COMMAND}")
	set("net.servers.three.oauth.client_secret", "${NET_SECRET}")
	set("net.servers.three.headers", map[string]any{"authorization": masked, "x-key": masked})
	want := strings.Replace(strings.Replace(before, "command: go", "command: ${NET_COMMAND}", 1), "client_secret: shh",
		"client_secret: ${NET_SECRET}", 1)
	if got := reread(t, path); got != want {
		t.Fatalf("after writing references, file =\n%s\nwant\n%s", got, want)
	}
	// Listing a reference-backed secret displays the reference rather than its value.
	if got := config.Dig(listed(), "three.oauth.client_secret"); got != "${NET_SECRET}" {
		t.Fatalf("reference-backed secret listed as %v", got)
	}
}

func TestCheckSaysWhatStandsForNothing(t *testing.T) {
	s, cfg, path := listing(t)
	t.Setenv("NET_HOST", "example.test")
	filed(t, cfg, path,
		"net:\n  address: https://${NET_HOST}/${NET_NOWHERE}\n  servers:\n    one:\n      oauth:\n        client_secret: a-secret-of-length\n")
	lines, _ := s.inactive(cfg.Reading())
	said := strings.Join(lines, "\n")
	if !strings.Contains(said, "net.address with an unresolved variable reference") || !strings.Contains(said, "NET_NOWHERE is not set") ||
		strings.Contains(said, "example.test") {
		t.Fatalf("inactive diagnostics:\n%s", said)
	}
	// Diagnostics redact declared secrets.
	_, servers, _ := cfg.Setting("net.servers")
	if shown := fmt.Sprint(shownValue(servers, cfg.Stored("net.servers"))); strings.Contains(shown, "a-secret-of-length") {
		t.Fatalf("diagnostic leaked secret: %s", shown)
	}
}

func TestPutKeepsReferencesTyped(t *testing.T) {
	s, cfg, path := listing(t)
	ctx := context.Background()
	filed(t, cfg, path, "net:\n  servers:\n    one:\n      command: run\n      oauth:\n        client_secret: shh\n")
	for key, typed := range map[string]string{"net.wait": "${NET_WAIT}", "net.servers.one.oauth.client_secret": "${NET_SECRET}",
		"net.servers.one.headers.Authorization": "Bearer ${NET_TOKEN}", "net.address": "https://${NET_HOST}/mcp"} {
		response, err := s.Put(ctx, &configv1.PutRequest{Key: key, Value: typed})
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if got := cfg.Stored(key); got != typed {
			t.Fatalf("%s stored as %v, want %s", key, got, typed)
		}
		// Shown output masks secrets unless they are standalone variable references.
		if strings.Contains(response.GetShown(), "shh") {
			t.Fatalf("%s Shown leaked secret: %s", key, response.GetShown())
		}
	}
	if got := reread(t, path); !strings.Contains(got, "client_secret: ${NET_SECRET}") || !strings.Contains(got, "wait: ${NET_WAIT}") {
		t.Fatalf("file =\n%s", got)
	}
}

func TestListAndGetPlaceSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{
		{
			Key:     "vault",
			Title:   "Vault",
			Clients: []string{config.ClientTUI, config.ClientWebapp},
			Scope:   config.ScopeClient,
			Domain: &config.Domain{Domain: "vault", Service: "icebath.vault.v1.VaultService", RPCs: []string{"List", "MoveKey"},
				Resource: "primary", Label: "Autofill vault"},
			Settings: []config.Setting{
				{Key: "vault.storage", Title: "Storage", Default: "file", Options: config.Options(
					config.Option{Value: "file", Title: "File"},
					config.Option{Value: "keychain", Title: "Keychain"},
				)},
			},
		},
		{
			Key:   "routes",
			Title: "Routes",
			Settings: []config.Setting{
				{
					Key:     "routes.items",
					Title:   "Items",
					Default: map[string]any{},
					Custom:  true,
					Domain:  &config.Domain{Domain: "routes", Service: "icebath.routes.v1.RouteService", RPCs: []string{"List", "Save"}, Label: "Routes"},
					Entry: &config.Entry{
						Noun: "route",
						Fields: []config.Setting{
							{Key: "model", Title: "Model", Default: "", Picks: "model:vendor-a", Clients: []string{config.ClientTUI}},
							{Key: "plain", Title: "Plain", Default: "", Picks: "unowned"},
							{Key: "steps", Title: "Steps", Default: map[string]any{}, Entry: &config.Entry{Noun: "step", Fields: []config.Setting{
								{Key: "tool", Title: "Tool", Default: "", Picks: "model"},
							}}},
						},
					},
				},
			},
		},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("routes.items", map[string]any{"fast": map[string]any{"model": "vendor-a/model-a", "plain": "x"}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := &service{config: cfg, providers: &provider.Registry{}, host: owning(config.Picker{Kind: "model", Local: true, Choices: nothing})}
	listed, err := s.List(ctx, &configv1.ListRequest{Bare: true, Entries: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	sections := map[string]*configv1.Section{}
	for _, section := range listed.GetSections() {
		sections[section.GetKey()] = section
	}
	// A section holding a setting that ConfigService.Set edits says so on its domain.
	if vault := sections["vault"]; vault == nil || !slices.Equal(vault.GetClients(), []string{config.ClientTUI, config.ClientWebapp}) ||
		vault.GetScope() != configv1.Scope_SCOPE_CLIENT || vault.GetDomain().GetDomain() != "vault" ||
		vault.GetDomain().GetResource() != "primary" || !vault.GetDomain().GetConfigWrite() {
		t.Fatalf("vault section = %+v", vault)
	}
	settings := map[string]*configv1.Setting{}
	for _, setting := range listed.GetSettings() {
		settings[setting.GetKey()] = setting
	}
	// A plain setting in a managed section points at the domain and stays editable through ConfigService.Set.
	if storage := settings["vault.storage"]; storage == nil || len(storage.GetOptions()) != 0 || storage.GetCustom() ||
		storage.GetDomain().GetDomain() != "vault" || !storage.GetDomain().GetConfigWrite() ||
		!slices.Equal(storage.GetClients(), []string{config.ClientTUI, config.ClientWebapp}) || storage.GetScope() != configv1.Scope_SCOPE_CLIENT {
		t.Fatalf("vault.storage = %+v", storage)
	}
	// A custom table belongs to its domain alone, and its fields stay plain settings that point at the same domain.
	table := settings["routes.items"]
	if table == nil || !table.GetCustom() || table.GetDomain().GetDomain() != "routes" || table.GetDomain().GetConfigWrite() {
		t.Fatalf("routes.items = %+v", table)
	}
	model := settings["routes.items.fast.model"]
	if model == nil || model.GetEntryOf() != "routes.items" || model.GetCustom() || model.GetDomain().GetDomain() != "routes" ||
		!model.GetDomain().GetConfigWrite() || !slices.Equal(model.GetClients(), []string{config.ClientTUI}) ||
		model.GetScope() != configv1.Scope_SCOPE_CLIENT {
		t.Fatalf("routes.items.fast.model = %+v", model)
	}
	// The owner of a picker kind decides how it is presented, and a kind nobody owns takes typed values from the server.
	if picker := model.GetPicker(); picker.GetKind() != "model" || picker.GetParam() != "vendor-a" || picker.GetAllowCustom() ||
		picker.GetSearchable() || picker.GetLocality() != configv1.PickerLocality_PICKER_LOCALITY_CLIENT_PREFERRED {
		t.Fatalf("routes.items.fast.model picker = %+v", picker)
	}
	if picker := settings["routes.items.fast.plain"].GetPicker(); picker.GetKind() != "unowned" || !picker.GetAllowCustom() ||
		!picker.GetSearchable() || picker.GetLocality() != configv1.PickerLocality_PICKER_LOCALITY_SERVER {
		t.Fatalf("routes.items.fast.plain picker = %+v", picker)
	}
	// Fields nested in a field take the same placement as the fields above them.
	if len(table.GetEntry().GetFields()) != 3 {
		t.Fatalf("routes.items fields = %+v", table.GetEntry().GetFields())
	}
	nested := table.GetEntry().GetFields()[2].GetEntry().GetFields()
	if len(nested) != 1 || nested[0].GetScope() != configv1.Scope_SCOPE_PROFILE || nested[0].GetDomain().GetDomain() != "routes" ||
		nested[0].GetPicker().GetKind() != "model" {
		t.Fatalf("nested field = %+v", nested)
	}
	// Get on an entry field answers what List answers for it.
	got, err := s.Get(ctx, &configv1.GetRequest{Key: "routes.items.fast.model"})
	if err != nil {
		t.Fatalf("Get(routes.items.fast.model): %v", err)
	}
	if field := got.GetSetting(); field.GetCustom() || field.GetDomain().GetDomain() != "routes" || !field.GetDomain().GetConfigWrite() ||
		!slices.Equal(field.GetClients(), []string{config.ClientTUI}) || field.GetScope() != configv1.Scope_SCOPE_CLIENT ||
		field.GetPicker().GetLocality() != configv1.PickerLocality_PICKER_LOCALITY_CLIENT_PREFERRED {
		t.Fatalf("Get(routes.items.fast.model) = %+v", field)
	}
}

func TestListClientFilteringAndShapeCacheRetention(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{
		{
			Key:     "app",
			Global:  true,
			Title:   "Keyboard",
			Into:    config.GeneralKey,
			Clients: []string{config.ClientTUI},
			Settings: []config.Setting{
				{Key: "app.vim", Title: "Vi keys", Default: false},
			},
		},
		{
			Key:    "app.window",
			Parent: "app",
			Area:   true,
			Title:  "App behavior",
			Settings: []config.Setting{
				{Key: "app.window.startup_wait", Title: "Startup wait", Default: 30 * time.Second, Scope: config.ScopeGlobal},
				{Key: "app.window.copy", Title: "Copy", Default: true, Clients: []string{config.ClientTUI}},
			},
		},
		{
			Key:   "tree",
			Title: "Tree",
		},
		{
			Key:    "tree.mid",
			Parent: "tree",
			Title:  "Mid",
		},
		{
			Key:    "tree.mid.leaf",
			Parent: "tree.mid",
			Title:  "Leaf",
			Settings: []config.Setting{
				{Key: "tree.mid.leaf.flag", Title: "Flag", Default: true},
			},
		},
		{
			Key:   "target",
			Title: "Target",
		},
		{
			Key:   "extra",
			Title: "Extra",
			Into:  "target",
			Settings: []config.Setting{
				{Key: "extra.opt", Title: "Opt", Default: "ok"},
			},
		},
		{
			Key:   "gated",
			Title: "Gated",
			Settings: []config.Setting{
				{Key: "gated.detail", Title: "Detail", Default: "", ShownWhen: &config.When{Key: "extra.opt", Is: []string{"shown"}}},
			},
		},
		{
			Key:     "cli_only",
			Title:   "CLI",
			Clients: []string{config.ClientCLI},
			Settings: []config.Setting{
				{Key: "cli_only.markup", Title: "Markup", Default: true},
			},
		},
		{
			Key:   "mixed_table",
			Title: "Mixed table",
			Settings: []config.Setting{
				{
					Key:     "mixed_table.entries",
					Title:   "Entries",
					Default: map[string]any{},
					Entry: &config.Entry{
						Noun: "entry",
						Fields: []config.Setting{
							{Key: "name", Title: "Name", Default: ""},
							{Key: "glyph", Title: "Glyph", Default: "", Clients: []string{config.ClientTUI}},
						},
					},
				},
			},
		},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("mixed_table.entries", map[string]any{"one": map[string]any{"name": "alpha", "glyph": "*"}}); err != nil {
		t.Fatal(err)
	}
	s, ctx := &service{config: cfg, providers: &provider.Registry{}}, context.Background()

	// Unknown client fails with CodeInvalidArgument.
	if _, err := s.List(ctx, &configv1.ListRequest{Client: "watch"}); err == nil || connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown client error = %v, want CodeInvalidArgument", err)
	}

	// Full listing populates the shape cache for all settings.
	fullResp, err := s.List(ctx, &configv1.ListRequest{Entries: true})
	if err != nil {
		t.Fatalf("full List: %v", err)
	}
	if len(fullResp.GetSettings()) == 0 {
		t.Fatal("full List returned zero settings")
	}
	s.shapes.mu.Lock()
	listingsBefore := s.shapes.listings
	hasVimBefore := s.shapes.kept["app.vim"] != nil
	hasCLIBefore := s.shapes.kept["cli_only.markup"] != nil
	s.shapes.mu.Unlock()
	if !hasVimBefore || !hasCLIBefore {
		t.Fatalf("full List did not cache TUI/CLI shapes: vim=%v cli=%v", hasVimBefore, hasCLIBefore)
	}

	// A client-filtered List keeps universal settings, prunes TUI and CLI sections, retains transitive Parent and Into targets, and skips sweep.
	webResp, err := s.List(ctx, &configv1.ListRequest{Client: config.ClientWebapp, Entries: true})
	if err != nil {
		t.Fatalf("webapp List: %v", err)
	}
	secSet := map[string]bool{}
	for _, sec := range webResp.GetSections() {
		secSet[sec.GetKey()] = true
	}
	// A section whose settings are for the client stays while they are hidden, as it does in a full listing.
	if listed := slices.ContainsFunc(webResp.GetSettings(), func(setting *configv1.Setting) bool {
		return setting.GetKey() == "gated.detail"
	}); listed {
		t.Error("webapp settings list gated.detail while extra.opt hides it")
	}
	for _, want := range []string{"app.window", "tree", "tree.mid", "tree.mid.leaf", "target", "extra", "mixed_table", "gated"} {
		if !secSet[want] {
			t.Errorf("webapp sections missing %q: %v", want, secSet)
		}
	}
	for _, unwanted := range []string{"app", "cli_only"} {
		if secSet[unwanted] {
			t.Errorf("webapp sections should prune %q: %v", unwanted, secSet)
		}
	}
	setSet := map[string]*configv1.Setting{}
	for _, st := range webResp.GetSettings() {
		setSet[st.GetKey()] = st
	}
	for _, want := range []string{"app.window.startup_wait", "tree.mid.leaf.flag", "extra.opt", "mixed_table.entries.one.name"} {
		if setSet[want] == nil {
			t.Errorf("webapp settings missing %q", want)
		}
	}
	for _, unwanted := range []string{"app.vim", "app.window.copy", "cli_only.markup", "mixed_table.entries.one.glyph"} {
		if setSet[unwanted] != nil {
			t.Errorf("webapp settings should exclude %q", unwanted)
		}
	}
	if tableMsg := setSet["mixed_table.entries"]; tableMsg == nil || len(tableMsg.GetEntry().GetFields()) != 1 ||
		tableMsg.GetEntry().GetFields()[0].GetKey() != "name" {
		t.Fatalf("webapp table entry fields = %+v, want only name", tableMsg.GetEntry().GetFields())
	}

	// Shape cache generation and TUI/CLI cached shapes remain untouched after client-filtered List.
	s.shapes.mu.Lock()
	listingsAfter := s.shapes.listings
	hasVimAfter := s.shapes.kept["app.vim"] != nil
	hasCLIAfter := s.shapes.kept["cli_only.markup"] != nil
	s.shapes.mu.Unlock()
	if listingsAfter != listingsBefore || !hasVimAfter || !hasCLIAfter {
		t.Fatalf("filtered List mutated shape cache: listings %d->%d, vim=%v, cli=%v",
			listingsBefore, listingsAfter, hasVimAfter, hasCLIAfter)
	}
}
