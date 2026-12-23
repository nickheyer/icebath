package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// grouped registers a test section containing a table with grouped fields, a secret, and typed settings.
func grouped(t *testing.T) (*config.Config, string) {
	t.Helper()
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "kit", Title: "Kit", Settings: []config.Setting{
		{Key: "kit.servers", Title: "Servers", Default: map[string]any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: ""},
			{Key: "headers", Title: "Headers", Default: map[string]any{}, Entry: &config.Entry{Noun: "header", IgnoreCase: true,
				Fields: []config.Setting{
					{Title: "Value", Default: "", Secret: true},
				}}},
			{Key: "oauth.client_id", Title: "Client", Default: ""},
			{Key: "oauth.client_secret", Title: "Secret", Default: "", Secret: true},
			{Key: "oauth.port", Title: "Port", Default: 0},
		}}},
		{Key: "kit.wait", Title: "Wait", Default: 30 * time.Second},
		{Key: "kit.count", Title: "Count", Default: 1},
		{Key: "kit.on", Title: "On", Default: false},
		{Key: "kit.address", Title: "Address", Default: "", Starts: []string{"https://"}},
	}}})
	return cfg, dir
}

// written seeds a hand-written config file then writes a setting through cfg so subsequent edits stay localized.
func written(t *testing.T, cfg *config.Config, dir, text string) string {
	t.Helper()
	handWrite(t, dir, text+"agent:\n  max_turns: 5\n")
	if err := cfg.Set("agent.max_turns", 5); err != nil {
		t.Fatal(err)
	}
	return own(t, dir)
}

func TestWrittenKeepsReferences(t *testing.T) {
	cfg, dir := grouped(t)
	t.Setenv("KIT_TOKEN", "a-token-of-some-length")
	t.Setenv("KIT_WAIT", "5m")
	t.Setenv("KIT_COUNT", "7")
	handWrite(t, dir, "kit:\n  wait: ${KIT_WAIT}\n  count: ${KIT_COUNT}\n  servers:\n    one:\n      command: run ${KIT_TOKEN}\n"+
		"      headers:\n        Authorization: Bearer ${KIT_TOKEN}\n")
	// Effective reads resolve variable references.
	if got := cfg.Get("kit.servers.one.headers.Authorization"); got != "Bearer a-token-of-some-length" {
		t.Fatalf("effective header = %v", got)
	}
	if got := cfg.GetDuration("kit.wait"); got != 5*time.Minute {
		t.Fatalf("effective wait = %v", got)
	}
	if got := cfg.GetInt("kit.count"); got != 7 {
		t.Fatalf("effective count = %v", got)
	}
	// Written values preserve unexpanded references across all setting kinds.
	for key, want := range map[string]any{
		"kit.servers.one.headers.Authorization": "Bearer ${KIT_TOKEN}",
		"kit.servers.one.command":               "run ${KIT_TOKEN}",
		"kit.wait":                              "${KIT_WAIT}",
		"kit.count":                             "${KIT_COUNT}",
	} {
		if got := cfg.Written(key); got != want {
			t.Fatalf("written %s = %v, want %v", key, got, want)
		}
	}
	whole, _ := cfg.Written("kit.servers").(map[string]any)
	if got := config.Dig(whole, "one.headers.Authorization"); got != "Bearer ${KIT_TOKEN}" {
		t.Fatalf("written table = %v", whole)
	}
	// Batch readings keep effective and raw written values distinct.
	reading := cfg.Reading()
	if reading.Get("kit.servers.one.command") != "run a-token-of-some-length" ||
		reading.Written("kit.servers.one.command") != "run ${KIT_TOKEN}" {
		t.Fatalf("reading returned effective=%v written=%v", reading.Get("kit.servers.one.command"), reading.Written("kit.servers.one.command"))
	}
	// Say renders unexpanded variable references verbatim.
	_, wait, _ := cfg.Setting("kit.wait")
	if said := wait.Say(cfg.Written("kit.wait")); said != "${KIT_WAIT}" {
		t.Fatalf("wait.Say = %q", said)
	}
	// Masked redacts declared secrets unless the entire value is a single variable reference.
	_, servers, _ := cfg.Setting("kit.servers")
	listed := config.Masked(servers, map[string]any{"one": map[string]any{"headers": map[string]any{"A": "${KIT_TOKEN}",
		"B": "Bearer ${KIT_TOKEN}",
		"C": "plain"}, "oauth": map[string]any{"client_id": "me", "client_secret": "shh"}}})
	want := map[string]any{"one": map[string]any{"headers": map[string]any{"A": "${KIT_TOKEN}", "B": config.Hidden, "C": config.Hidden},
		"oauth": map[string]any{"client_id": "me", "client_secret": config.Hidden}}}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("masked servers = %v", listed)
	}
}

func TestUnresolvedReferences(t *testing.T) {
	cfg, _ := grouped(t)
	t.Setenv("KIT_SET", "a-value-never-said")
	_, setting, _ := cfg.Setting("kit.servers")
	value := map[string]any{"one": map[string]any{"command": "${KIT_SET} ${KIT_MISSING}",
		"env": "${bitwarden:item} ${env:KIT_OTHER} ${KIT_MISSING}"}}
	got := cfg.Unresolved(setting, value)
	want := []config.Unresolved{{Reference: "${KIT_MISSING}", Name: "KIT_MISSING"}, {Reference: "${bitwarden:item}", Store: "bitwarden"},
		{Reference: "${env:KIT_OTHER}", Name: "KIT_OTHER"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unresolved: %v", got)
	}
	note := cfg.Unset(setting, value)
	for _, part := range []string{"KIT_MISSING", "KIT_OTHER", "are not set", ".env", "the launch environment",
		"${bitwarden:item}"} {
		if !strings.Contains(note, part) {
			t.Fatalf("note %q missing %q", note, part)
		}
	}
	if strings.Contains(note, "a-value-never-said") || strings.Contains(note, "KIT_SET") {
		t.Fatalf("note leaked resolved variable: %q", note)
	}
	// Variables supplied by the reader itself are not flagged as unset, and their source description is included.
	setting.Supplies = &config.Supply{Has: func(_ *config.Config, name string) bool { return name == "KIT_OTHER" },
		Where: "kit defaults"}
	if note := cfg.Unset(setting, value); strings.Contains(note, "KIT_OTHER") || !strings.Contains(note, "kit defaults") {
		t.Fatalf("unexpected note with Supply: %q", note)
	}
	if note := cfg.Unset(setting, map[string]any{"one": "${KIT_SET}"}); note != "" {
		t.Fatalf("expected empty note for set variable, got %q", note)
	}
}

func TestReferencesTypedAreKept(t *testing.T) {
	cfg, _ := grouped(t)
	for key, typed := range map[string]string{"kit.wait": "${KIT_WAIT}", "kit.count": "${KIT_COUNT}", "kit.on": "${KIT_ON}",
		"kit.address": "${KIT_ADDRESS}/mcp"} {
		_, setting, _ := cfg.Setting(key)
		checked, err := setting.Check(typed)
		if err != nil || checked != typed {
			t.Fatalf("%s Check(%q) = %v, %v", key, typed, checked, err)
		}
		if located, err := setting.Located(checked); err != nil || located != typed {
			t.Fatalf("%s Located(%q) = %v, %v", key, typed, located, err)
		}
	}
	// Paths containing variable references are kept unexpanded until read.
	folder := config.Setting{Title: "Folder", Default: "", Path: &config.Path{Kind: config.PathFolder, Exists: true}}
	if located, err := folder.Located("${workspaceFolder}/tools"); err != nil || located != "${workspaceFolder}/tools" {
		t.Fatalf("folder.Located = %v, %v", located, err)
	}
	// Plain text without references still undergoes normal type validation.
	_, count, _ := cfg.Setting("kit.count")
	if _, err := count.Check("many"); err == nil {
		t.Fatal("expected Check to reject non-numeric string")
	}
	// Text that holds no reference must start with a prefix the setting takes, and a number must lie within its bounds, while a
	// reference is kept for either.
	_, address, _ := cfg.Setting("kit.address")
	if _, err := address.Check("http://plain.example/mcp"); err == nil || err.Error() != "Address must start with https://." {
		t.Fatalf("address.Check(http) = %v, want the prefix refused", err)
	}
	tries := config.Setting{Key: "kit.tries", Title: "Tries", Default: 3, Least: config.Num(1)}
	if _, err := tries.Check(0); err == nil || err.Error() != "Tries takes at least 1." {
		t.Fatalf("tries.Check(0) = %v, want the bound refused", err)
	}
	if checked, err := tries.Check("${KIT_TRIES}"); err != nil || checked != "${KIT_TRIES}" {
		t.Fatalf("tries.Check(reference) = %v, %v, want the reference kept", checked, err)
	}
}

func TestPinnedReferences(t *testing.T) {
	cfg, dir := grouped(t)
	t.Setenv("KIT_COUNT", "9")
	t.Setenv("KIT_WAIT", "soon")
	t.Setenv("KIT_HOST", "example.test")
	managed := filepath.Join(dir, "managed")
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	text := "kit:\n  count: ${KIT_COUNT}\n  wait: ${KIT_WAIT}\n  address: https://${KIT_HOST}/mcp\n"
	if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	// Managed pins expand against the launch environment and fall back to defaults if invalid.
	if got := cfg.Get("kit.count"); got != 9 {
		t.Fatalf("pinned count = %v, want 9", got)
	}
	if got := cfg.GetDuration("kit.wait"); got != 30*time.Second {
		t.Fatalf("invalid pinned wait = %v, want 30s default", got)
	}
	if got := cfg.Get("kit.address"); got != "https://example.test/mcp" {
		t.Fatalf("pinned address = %v", got)
	}
	// Written returns the raw unexpanded managed pin text.
	if got := cfg.Written("kit.address"); got != "https://${KIT_HOST}/mcp" {
		t.Fatalf("written pinned address = %v", got)
	}
	if got := cfg.Written("kit.count"); got != "${KIT_COUNT}" {
		t.Fatalf("written pinned count = %v", got)
	}
	_, wait, _ := cfg.Setting("kit.wait")
	if got := cfg.Written("kit.wait"); !reflect.DeepEqual(got, wait.DefaultValue()) {
		t.Fatalf("written invalid pin = %v, want default", got)
	}
}

func TestRenameThroughTheSettings(t *testing.T) {
	cfg, dir := grouped(t)
	before := written(t, cfg, dir, "kit:\n  servers:\n    # the first\n    one: # runs here\n      command: run ${KIT_TOKEN}\n"+
		"      oauth:\n        client_secret: shh\n    # the second\n    two:\n      command: go\n")
	if err := cfg.Rename("kit.servers.one", "three"); err != nil {
		t.Fatal(err)
	}
	if got, want := own(t, dir), strings.Replace(before, "    one:", "    three:", 1); got != want || !strings.Contains(got, "# runs here") {
		t.Fatalf("after rename:\n%s\nwant:\n%s", got, want)
	}
	// Reject existing names and dotted names.
	if err := cfg.Rename("kit.servers.three", "two"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("expected collision error on rename, got %v", err)
	}
	if err := cfg.Rename("kit.servers.three", "a.b"); err == nil {
		t.Fatal("expected error renaming to dotted key segment")
	}
	// Renaming a missing entry is a no-op.
	text := own(t, dir)
	if err := cfg.Rename("kit.servers.none", "four"); err != nil || own(t, dir) != text {
		t.Fatalf("rename missing entry = %v", err)
	}
}

func TestRenameRespellsWhereNamesIgnoreCase(t *testing.T) {
	cfg, dir := grouped(t)
	before := written(t, cfg, dir,
		"kit:\n  servers:\n    one:\n      headers:\n        # who calls\n        Authorization: Bearer ${KIT_TOKEN}\n"+
			"        Accept: text/plain\n")
	if err := cfg.Rename("kit.servers.one.headers.Authorization", "authorization"); err != nil {
		t.Fatal(err)
	}
	if got, want := own(t, dir), strings.Replace(before, "        Authorization:", "        authorization:", 1); got != want {
		t.Fatalf("after recase:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenameRefusedWhereLocked(t *testing.T) {
	cfg, dir := grouped(t)
	written(t, cfg, dir, "kit:\n  servers:\n    one:\n      command: run\n")
	managed := filepath.Join(dir, "managed")
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, "config.yaml"),
		[]byte("kit:\n  servers:\n    one:\n      oauth:\n        client_id: admin\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	// Managed keys under the old entry name block renaming.
	err := cfg.Rename("kit.servers.one", "two")
	if _, locked := errors.AsType[*config.LockedError](err); !locked {
		t.Fatalf("expected LockedError renaming pinned entry, got %v", err)
	}
	if !strings.Contains(own(t, dir), "    one:") {
		t.Fatalf("file changed despite refusal:\n%s", own(t, dir))
	}
}

func TestRenameGoesThroughTheGuard(t *testing.T) {
	cfg, dir := grouped(t)
	written(t, cfg, dir, "kit:\n  servers:\n    one:\n      command: run\n")
	var asked []string
	cfg.Guard("kit.servers", config.Guard{Check: func(_ *config.Config, key string, value any) error {
		asked = append(asked, key)
		if strings.HasSuffix(key, ".refused") {
			return errors.New("rejected name")
		}
		return nil
	}})
	if err := cfg.Rename("kit.servers.one", "refused"); err == nil || !strings.Contains(own(t, dir), "    one:") {
		t.Fatalf("expected guard rejection, got %v", err)
	}
	if err := cfg.Rename("kit.servers.one", "two"); err != nil || !strings.Contains(own(t, dir), "    two:") {
		t.Fatalf("expected guard-approved rename, got %v", err)
	}
	if want := []string{"kit.servers.refused", "kit.servers.two"}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("guard checked %v, want %v", asked, want)
	}
	// Custom Guard.Rename handles the rename directly.
	cfg.Guard("kit.servers", config.Guard{Rename: func(cfg *config.Config, key, to string) (bool, error) {
		return true, cfg.Move(key, to+"-own")
	}})
	if err := cfg.Rename("kit.servers.two", "three"); err != nil || !strings.Contains(own(t, dir), "    three-own:") {
		t.Fatalf("custom Guard.Rename failed: %v\n%s", err, own(t, dir))
	}
}

func TestPlanWritesWhatChanged(t *testing.T) {
	cfg, dir := grouped(t)
	t.Setenv("KIT_TOKEN", "a-token-of-some-length")
	before := written(t, cfg, dir, "kit:\n  servers:\n    # the first\n    one:\n      command: run ${KIT_TOKEN}\n"+
		"      headers:\n        Authorization: Bearer ${KIT_TOKEN}\n        X-Secret: plain-secret\n      oauth:\n        client_id: me\n"+
		"        client_secret: shh\n    two:\n      command: go\n")
	_, servers, _ := cfg.Setting("kit.servers")
	keep := func(sent any) {
		t.Helper()
		if err := cfg.Plan(servers, "", "kit.servers", sent, sent, sent).Keep(); err != nil {
			t.Fatal(err)
		}
	}
	// Round-tripping unchanged Listed values writes nothing.
	keep(cfg.Listed(servers))
	if got := own(t, dir); got != before {
		t.Fatalf("unchanged write modified file:\n%s", got)
	}
	// Updating a single group field preserves surrounding references and secrets.
	listed, _ := cfg.Listed(servers).(map[string]any)
	listed["one"].(map[string]any)["oauth"].(map[string]any)["client_id"] = "you"
	keep(listed)
	if got, want := own(t, dir), strings.Replace(before, "client_id: me", "client_id: you", 1); got != want {
		t.Fatalf("after field update:\n%s\nwant:\n%s", got, want)
	}
	// Renaming a table entry preserves position, comments, secrets, and references.
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["three"] = listed["one"]
	delete(listed, "one")
	keep(listed)
	if got, want := own(t, dir), strings.Replace(before, "    one:", "    three:", 1); got != want {
		t.Fatalf("after rename:\n%s\nwant:\n%s", got, want)
	}
	// Renaming and modifying an entry in one plan renames first, then updates the field.
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["four"] = listed["three"]
	delete(listed, "three")
	listed["four"].(map[string]any)["command"] = "walk"
	keep(listed)
	want := strings.Replace(strings.Replace(before, "    three:", "    four:", 1), "command: run ${KIT_TOKEN}", "command: walk", 1)
	if got := own(t, dir); got != want {
		t.Fatalf("after rename and edit:\n%s\nwant:\n%s", got, want)
	}
	// Recasing a case-insensitive header keeps its position and stored secret.
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	headers := listed["four"].(map[string]any)["headers"].(map[string]any)
	headers["x-secret"] = headers["X-Secret"]
	delete(headers, "X-Secret")
	keep(listed)
	if got, want := own(t, dir), strings.Replace(before, "X-Secret: plain-secret", "x-secret: plain-secret", 1); got != want {
		t.Fatalf("after recase:\n%s\nwant:\n%s", got, want)
	}
	// Explicit variable references for fields and secrets are written verbatim.
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["two"].(map[string]any)["command"] = "${KIT_COMMAND}"
	listed["four"].(map[string]any)["oauth"].(map[string]any)["client_secret"] = "${KIT_SECRET}"
	keep(listed)
	want = strings.Replace(strings.Replace(before, "command: go", "command: ${KIT_COMMAND}", 1), "client_secret: shh",
		"client_secret: ${KIT_SECRET}", 1)
	if got := own(t, dir); got != want {
		t.Fatalf("after reference update:\n%s\nwant:\n%s", got, want)
	}
}

func TestGroupsOfFields(t *testing.T) {
	cfg, dir := grouped(t)
	_, servers, _ := cfg.Setting("kit.servers")
	// Group fields resolve case-insensitively to canonical field keys.
	field, ok := servers.EntryField("one.OAuth.Client_Secret")
	if !ok || field.Key != "kit.servers.one.oauth.client_secret" || !field.Secret {
		t.Fatalf("EntryField = %+v, %v", field, ok)
	}
	if part, ok := servers.Part("one.oauth.port"); !ok || part.Key != "kit.servers.one.oauth.port" {
		t.Fatalf("Part = %+v, %v", part, ok)
	}
	if _, ok := servers.EntryField("one.oauth"); ok {
		t.Fatal("expected EntryField to reject group prefix")
	}
	if got := cfg.Key("kit.servers.one.OAUTH.CLIENT_ID"); got != "kit.servers.one.oauth.client_id" {
		t.Fatalf("Key = %s", got)
	}
	// Group fields write under canonical group and field names.
	if err := cfg.Set("kit.servers.one.OAuth.Client_ID", "me"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(own(t, dir), "      oauth:\n        client_id: me\n") || cfg.Get("kit.servers.one.oauth.client_id") != "me" {
		t.Fatalf("unexpected group YAML:\n%s", own(t, dir))
	}
	part, group, declared := servers.Entry.Declared("OAUTH")
	if !declared || !group || part.Key != "oauth" || len(part.Entry.Fields) != 3 || !config.Secretive(part) {
		t.Fatalf("Declared group = %+v", part)
	}
}

func TestListItemsKeepTheirComments(t *testing.T) {
	cfg, dir := grouped(t)
	before := written(t, cfg, dir, "other:\n  items:\n    # the first\n    - a\n    # the second\n    - b\n    - c\n")
	// Removing a list item removes its comment while keeping comments on remaining items.
	if err := cfg.Set("other.items", []any{"b", "c"}); err != nil {
		t.Fatal(err)
	}
	if got, want := own(t, dir), strings.Replace(before, "    # the first\n    - a\n", "", 1); got != want {
		t.Fatalf("after item removal:\n%s\nwant:\n%s", got, want)
	}
	// Updating an item in place preserves its comment; appended items follow in order.
	before = own(t, dir)
	if err := cfg.Set("other.items", []any{"x", "c", "d"}); err != nil {
		t.Fatal(err)
	}
	if got, want := own(t, dir), strings.Replace(before, "    - b\n    - c\n", "    - x\n    - c\n    - d\n", 1); got != want {
		t.Fatalf("after item update and append:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenameAndChangeThroughAGuard(t *testing.T) {
	cfg, dir := grouped(t)
	before := written(t, cfg, dir, "kit:\n  servers:\n    # the first\n    one:\n      command: run\n    two:\n      command: go\n")
	// Guard rejecting writes inside non-existent entries.
	cfg.Guard("kit.servers", config.Guard{Check: func(cfg *config.Config, key string, _ any) error {
		rest, below := strings.CutPrefix(key, "kit.servers.")
		if name, _, inside := strings.Cut(rest, "."); below && inside && cfg.Stored("kit.servers."+name) == nil {
			return errors.New("unknown server " + name)
		}
		return nil
	}})
	_, servers, _ := cfg.Setting("kit.servers")
	listed, _ := cfg.Listed(servers).(map[string]any)
	listed["three"] = listed["one"]
	delete(listed, "one")
	listed["three"].(map[string]any)["command"] = "walk"
	if err := cfg.Plan(servers, "", "kit.servers", listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(strings.Replace(before, "    one:", "    three:", 1), "command: run", "command: walk", 1)
	if got := own(t, dir); got != want {
		t.Fatalf("after rename and edit:\n%s\nwant:\n%s", got, want)
	}
	// Inferred renames that fail Guard.Rename fall back to write + delete.
	cfg.Guard("kit.servers", config.Guard{Rename: func(*config.Config, string, string) (bool, error) {
		return true, errors.New("rejected")
	}})
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["four"] = listed["two"]
	delete(listed, "two")
	if err := cfg.Plan(servers, "", "kit.servers", listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	if held, _ := cfg.Stored("kit.servers").(map[string]any); held["two"] != nil || config.Dig(held, "four.command") != "go" {
		t.Fatalf("fallback servers = %v", held)
	}
	// Explicit Rename propagates Guard.Rename errors.
	if err := cfg.Rename("kit.servers.four", "five"); err == nil {
		t.Fatal("expected explicit Rename to propagate guard error")
	}
}
