package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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
		t.Fatalf("the servers read %v", got)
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
			t.Fatalf("%s reads %v", path, got)
		}
	}
	if got := shielded(values, map[string]any{"PAT": long}, false); !reflect.DeepEqual(got, map[string]any{"PAT": hidden}) {
		t.Fatalf("the values read %v", got)
	}
	if got := partShielded(values, "PAT", long, false); got != hidden {
		t.Fatalf("one value reads %v", got)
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
	// The table as the listing answers it, and the passphrase of one of its entries as its own setting answers it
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
		t.Fatalf("the servers are listed as %s, one passphrase as %s and the other as %s", table, one, two)
	}
	var whole map[string]any
	if err := yaml.Unmarshal([]byte(table), &whole); err != nil {
		t.Fatal(err)
	}
	if got := config.Dig(whole, "two.passphrase"); got != "" {
		t.Fatalf("a passphrase that holds nothing is listed as %v", got)
	}
	// Written back as it is listed, the passphrase stays as it is kept
	set("net.servers", table)
	if got := passphrase("one"); got != long {
		t.Fatalf("written back as listed, the passphrase is %v", got)
	}
	// Renamed in the write, the entry keeps its passphrase
	whole["three"] = whole["one"]
	delete(whole, "one")
	renamed, err := encode(whole)
	if err != nil {
		t.Fatal(err)
	}
	set("net.servers", renamed)
	if got := passphrase("three"); got != long || cfg.Stored("net.servers.one") != nil {
		t.Fatalf("renamed, the passphrase is %v", got)
	}
	// Any other value is a new passphrase, kept in the profile's .env with the file referring to it, which the mask alone then leaves as it
	// is
	set("net.servers.three.passphrase", `"new"`)
	set("net.servers.three.passphrase", masked)
	variable := credential.Variable("net.servers.three.passphrase")
	if got := passphrase("three"); got != "${"+variable+"}" || cfg.Dotenv()[variable] != "new" {
		t.Fatalf("changed, the passphrase is %v and the .env holds %q", got, cfg.Dotenv()[variable])
	}
	// The mask is never kept as a passphrase, where none was kept before
	set("net.servers.four", "{command: run, passphrase: "+masked+"}")
	if got := passphrase("four"); got != nil || config.Dig(cfg.Stored("net.servers"), "four.command") != "run" {
		t.Fatalf("sent as the mask where none was kept, the passphrase is %v", got)
	}
}

func TestWholeWritesKeepTheFile(t *testing.T) {
	dir := t.TempDir()
	managed := filepath.Join(dir, "managed")
	t.Setenv(config.ManagedDirEnv, managed)
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("NET_URL", "https://example.test/one")
	// The administrator gives one entry the profile's file does not hold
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
	// The table as the listing answers it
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
	// Listed as written: the reference stays a reference, and the variable's value is never shown
	if config.Dig(whole, "one.url") != "${NET_URL}" || config.Dig(whole, "two.passphrase") != masked || config.Dig(whole,
		"pinned.command") != "admin" {
		t.Fatalf("the servers are listed as %v", whole)
	}
	// Written back as it is listed, the file is as it was, byte for byte
	set(whole)
	if got := file(); got != text {
		t.Fatalf("written back as listed, the file reads\n%s", got)
	}
	// Renamed, the entry with a reference moves with it and the entry with a secret stays as it is
	whole = listed()
	whole["three"] = whole["one"]
	delete(whole, "one")
	set(whole)
	held := servers()
	if _, there := held["one"]; there || !reflect.DeepEqual(held["three"], referenced) || !reflect.DeepEqual(held["two"], secret) {
		t.Fatalf("renamed, the servers hold %v", held)
	}
	// Renamed, the entry with a secret moves with it and the entry with a reference stays as it is
	whole = listed()
	whole["four"] = whole["two"]
	delete(whole, "two")
	set(whole)
	held = servers()
	if _, there := held["two"]; there || !reflect.DeepEqual(held["four"], secret) || !reflect.DeepEqual(held["three"], referenced) {
		t.Fatalf("renamed again, the servers hold %v", held)
	}
	// One field changed changes that field alone
	before := file()
	whole = listed()
	whole["three"].(map[string]any)["command"] = "walk"
	set(whole)
	if got, want := file(), strings.Replace(before, "command: run", "command: walk", 1); got != want {
		t.Fatalf("one field changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// An entry the administrator gives is listed with the others and never copied into the profile's file
	if _, there := servers()["pinned"]; there || strings.Contains(file(), "admin") || config.Dig(listed(), "pinned.command") != "admin" {
		t.Fatalf("the entry the administrator gives is in the file:\n%s", file())
	}
}

// Settings of a service with a table of servers whose entries hold headers, a group of sign-in fields with a secret, and free text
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

// Writes the profile's settings file, then has it written once as icebath writes it, so a write after it changes only what it writes; the
// text as it is then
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
	// Every value is listed as it is written, each reference kept, a declared secret masked unless it is one reference
	address := settings["net.address"]
	if address.GetValue() != "https://${NET_HOST}/${NET_MISSING}" || address.GetShown() != "https://${NET_HOST}/${NET_MISSING}" {
		t.Fatalf("the address is listed as %s, said as %s", address.GetValue(), address.GetShown())
	}
	if wait := settings["net.wait"]; wait.GetValue() != "${NET_WAIT}" || wait.GetShown() != "${NET_WAIT}" {
		t.Fatalf("the wait is listed as %s, said as %s", wait.GetValue(), wait.GetShown())
	}
	var servers map[string]any
	if err := yaml.Unmarshal([]byte(settings["net.servers"].GetValue()), &servers); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"one": map[string]any{"command": "run --token ${NET_TOKEN}",
		"headers": map[string]any{"Authorization": "${NET_TOKEN}",
			"X-Key": masked}, "oauth": map[string]any{"client_id": "me", "client_secret": masked}}}
	if !reflect.DeepEqual(servers, want) {
		t.Fatalf("the servers are listed as %v", servers)
	}
	if secret := settings["net.servers.one.oauth.client_secret"]; secret == nil || secret.GetValue() != masked ||
		secret.GetEntryOf() != "net.servers" {
		t.Fatalf("the secret of the group is listed as %v", secret)
	}
	// A value that references a variable that is not set says which, and where it is looked for, never the value of one that is set
	if address.GetVariable() != "NET_MISSING" || !strings.Contains(address.GetHelp(), "NET_MISSING is not set") ||
		!strings.Contains(address.GetHelp(), ".env") || strings.Contains(address.GetHelp(), "NET_HOST") {
		t.Fatalf("the address says %q of its variables, help %q", address.GetVariable(), address.GetHelp())
	}
	if wait := settings["net.wait"]; wait.GetVariable() != "NET_WAIT" {
		t.Fatalf("the wait says %q of its variables", wait.GetVariable())
	}
	if command := settings["net.servers.one.command"]; command.GetVariable() != "" {
		t.Fatalf("a command whose variables are set says %q of them", command.GetVariable())
	}
	// Asked for one value, it is as written with what is not set said. Asked raw, it is as it is read
	value, err := s.Value(ctx, &configv1.ValueRequest{Key: "net.address"})
	if err != nil {
		t.Fatal(err)
	}
	if value.GetYaml() != "https://${NET_HOST}/${NET_MISSING}" || !strings.Contains(value.GetNote(), "NET_MISSING is not set") {
		t.Fatalf("the address reads %s, noted %q", value.GetYaml(), value.GetNote())
	}
	raw, err := s.Value(ctx, &configv1.ValueRequest{Key: "net.servers.one.headers.Authorization", Raw: true})
	if err != nil {
		t.Fatal(err)
	}
	if raw.GetYaml() != "a-token-never-shown" || raw.GetNote() != "" {
		t.Fatalf("asked raw, the header reads %s", raw.GetYaml())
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
	// The table sent back as listed changes nothing
	set("net.servers", listed())
	if got := reread(t, path); got != before {
		t.Fatalf("written back as listed, the file reads\n%s", got)
	}
	// Renamed in a write of the whole table, the server keeps its place, its comments, its secrets and its references
	whole := listed()
	whole["three"] = whole["one"]
	delete(whole, "one")
	set("net.servers", whole)
	if got, want := reread(t, path), strings.Replace(before, "    one:", "    three:", 1); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A header spelled again in a write of the headers keeps its place and its comment
	before = reread(t, path)
	headers, _ := config.Dig(listed(), "three.headers").(map[string]any)
	headers["authorization"] = headers["Authorization"]
	delete(headers, "Authorization")
	set("net.servers.three.headers", headers)
	if got, want := reread(t, path), strings.Replace(before, "        Authorization:", "        authorization:", 1); got != want {
		t.Fatalf("spelled again, the file reads\n%s\nrather than\n%s", got, want)
	}
	// One header spelled again by its own key keeps them too
	before = reread(t, path)
	set("net.servers.three.headers.x-key", masked)
	if got, want := reread(t, path), strings.Replace(before, "        X-Key:", "        x-key:", 1); got != want {
		t.Fatalf("spelled again by its key, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A reference typed for a field, and one typed for a secret, are kept as typed. The mask of a secret leaves it as it is
	before = reread(t, path)
	set("net.servers.two.command", "${NET_COMMAND}")
	set("net.servers.three.oauth.client_secret", "${NET_SECRET}")
	set("net.servers.three.headers", map[string]any{"authorization": masked, "x-key": masked})
	want := strings.Replace(strings.Replace(before, "command: go", "command: ${NET_COMMAND}", 1), "client_secret: shh",
		"client_secret: ${NET_SECRET}", 1)
	if got := reread(t, path); got != want {
		t.Fatalf("references typed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Listed again, a secret held by one reference shows the reference, and the variable's value nowhere
	if got := config.Dig(listed(), "three.oauth.client_secret"); got != "${NET_SECRET}" {
		t.Fatalf("a secret held by reference is listed as %v", got)
	}
}

func TestCheckSaysWhatStandsForNothing(t *testing.T) {
	s, cfg, path := listing(t)
	t.Setenv("NET_HOST", "example.test")
	filed(t, cfg, path,
		"net:\n  address: https://${NET_HOST}/${NET_NOWHERE}\n  servers:\n    one:\n      oauth:\n        client_secret: a-secret-of-length\n")
	lines, _ := s.inactive(cfg.Reading())
	said := strings.Join(lines, "\n")
	if !strings.Contains(said, "net.address with a reference that stands for nothing") || !strings.Contains(said, "NET_NOWHERE is not set") ||
		strings.Contains(said, "example.test") {
		t.Fatalf("the check says:\n%s", said)
	}
	// A value a diagnostic shows has its declared secrets masked
	_, servers, _ := cfg.Setting("net.servers")
	if shown := fmt.Sprint(shownValue(servers, cfg.Stored("net.servers"))); strings.Contains(shown, "a-secret-of-length") {
		t.Fatalf("a diagnostic shows %s", shown)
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
			t.Fatalf("%s is kept as %v rather than %s", key, got, typed)
		}
		// What the command says it saved is as written too, a secret masked unless it is one reference
		if strings.Contains(response.GetShown(), "shh") {
			t.Fatalf("%s is said as %s", key, response.GetShown())
		}
	}
	if got := reread(t, path); !strings.Contains(got, "client_secret: ${NET_SECRET}") || !strings.Contains(got, "wait: ${NET_WAIT}") {
		t.Fatalf("the file reads\n%s", got)
	}
}
