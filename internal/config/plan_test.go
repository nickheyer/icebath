package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// The settings of setup with a table of things whose entries hold groups of fields, a secret among them, and settings of each kind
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

// Writes the file by hand, then has it written once as icebath writes it, so a write after it changes only what it writes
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
	// What is used reads every reference as the variable it names
	if got := cfg.Get("kit.servers.one.headers.Authorization"); got != "Bearer a-token-of-some-length" {
		t.Fatalf("read for use, the header is %v", got)
	}
	if got := cfg.GetDuration("kit.wait"); got != 5*time.Minute {
		t.Fatalf("read for use, the wait is %v", got)
	}
	if got := cfg.GetInt("kit.count"); got != 7 {
		t.Fatalf("read for use, the count is %v", got)
	}
	// What is shown keeps every reference as it is written, whatever the kind of the setting
	for key, want := range map[string]any{
		"kit.servers.one.headers.Authorization": "Bearer ${KIT_TOKEN}",
		"kit.servers.one.command":               "run ${KIT_TOKEN}",
		"kit.wait":                              "${KIT_WAIT}",
		"kit.count":                             "${KIT_COUNT}",
	} {
		if got := cfg.Written(key); got != want {
			t.Fatalf("as written, %s is %v rather than %v", key, got, want)
		}
	}
	whole, _ := cfg.Written("kit.servers").(map[string]any)
	if got := config.Dig(whole, "one.headers.Authorization"); got != "Bearer ${KIT_TOKEN}" {
		t.Fatalf("as written, the table holds %v", whole)
	}
	// So does a reading of many keys, which keeps what it read for use apart from what it read as written
	reading := cfg.Reading()
	if reading.Get("kit.servers.one.command") != "run a-token-of-some-length" ||
		reading.Written("kit.servers.one.command") != "run ${KIT_TOKEN}" {
		t.Fatalf("a reading reads %v and %v", reading.Get("kit.servers.one.command"), reading.Written("kit.servers.one.command"))
	}
	// Said in words, a reference is said as it is written
	_, wait, _ := cfg.Setting("kit.wait")
	if said := wait.Say(cfg.Written("kit.wait")); said != "${KIT_WAIT}" {
		t.Fatalf("the wait is said as %q", said)
	}
	// Listed, a declared secret is masked unless it is one reference to a variable, which shows no secret
	_, servers, _ := cfg.Setting("kit.servers")
	listed := config.Masked(servers, map[string]any{"one": map[string]any{"headers": map[string]any{"A": "${KIT_TOKEN}",
		"B": "Bearer ${KIT_TOKEN}",
		"C": "plain"}, "oauth": map[string]any{"client_id": "me", "client_secret": "shh"}}})
	want := map[string]any{"one": map[string]any{"headers": map[string]any{"A": "${KIT_TOKEN}", "B": config.Hidden, "C": config.Hidden},
		"oauth": map[string]any{"client_id": "me", "client_secret": config.Hidden}}}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("listed, the servers are %v", listed)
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
	for _, part := range []string{"KIT_MISSING", "KIT_OTHER", "are not set", ".env", "the environment icebath started in",
		"${bitwarden:item}"} {
		if !strings.Contains(note, part) {
			t.Fatalf("the note says %q, with no %q", note, part)
		}
	}
	if strings.Contains(note, "a-value-never-said") || strings.Contains(note, "KIT_SET") {
		t.Fatalf("the note names what is set: %q", note)
	}
	// What the setting's reader supplies itself is no reference that stands for nothing, and where it is given is said
	setting.Supplies = &config.Supply{Has: func(_ *config.Config, name string) bool { return name == "KIT_OTHER" },
		Where: "the kit's own values"}
	if note := cfg.Unset(setting, value); strings.Contains(note, "KIT_OTHER") || !strings.Contains(note, "the kit's own values") {
		t.Fatalf("with a supply, the note says %q", note)
	}
	if note := cfg.Unset(setting, map[string]any{"one": "${KIT_SET}"}); note != "" {
		t.Fatalf("a value that names a variable that is set says %q", note)
	}
}

func TestReferencesTypedAreKept(t *testing.T) {
	cfg, _ := grouped(t)
	for key, typed := range map[string]string{"kit.wait": "${KIT_WAIT}", "kit.count": "${KIT_COUNT}", "kit.on": "${KIT_ON}",
		"kit.address": "${KIT_ADDRESS}/mcp"} {
		_, setting, _ := cfg.Setting(key)
		checked, err := setting.Check(typed)
		if err != nil || checked != typed {
			t.Fatalf("%s takes %q as %v: %v", key, typed, checked, err)
		}
		if located, err := setting.Located(checked); err != nil || located != typed {
			t.Fatalf("%s locates %q as %v: %v", key, typed, located, err)
		}
	}
	// A path that holds a reference is kept as it is written, as what it names is known only once it is read
	folder := config.Setting{Title: "Folder", Default: "", Path: &config.Path{Kind: config.PathFolder, Exists: true}}
	if located, err := folder.Located("${workspaceFolder}/tools"); err != nil || located != "${workspaceFolder}/tools" {
		t.Fatalf("the folder is located as %v: %v", located, err)
	}
	// Text that holds no reference is still checked as the setting checks it
	_, count, _ := cfg.Setting("kit.count")
	if _, err := count.Check("many"); err == nil {
		t.Fatal("a number takes text that is no reference")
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
	// A pin reads the variables of the environment icebath started in and is judged by the one rule a file's value is: a number its text
	// spells is taken, as it is from a file, and one the setting can't take gives way to the default
	if got := cfg.Get("kit.count"); got != 9 {
		t.Fatalf("a pinned reference reads as %v", got)
	}
	if got := cfg.GetDuration("kit.wait"); got != 30*time.Second {
		t.Fatalf("a pinned reference the setting can't take reads as %v", got)
	}
	if got := cfg.Get("kit.address"); got != "https://example.test/mcp" {
		t.Fatalf("a pinned address reads as %v", got)
	}
	// As written, a pin is the text of the administrator's file, every reference kept
	if got := cfg.Written("kit.address"); got != "https://${KIT_HOST}/mcp" {
		t.Fatalf("a pinned address is written as %v", got)
	}
	if got := cfg.Written("kit.count"); got != "${KIT_COUNT}" {
		t.Fatalf("a pinned count is written as %v", got)
	}
	_, wait, _ := cfg.Setting("kit.wait")
	if got := cfg.Written("kit.wait"); !reflect.DeepEqual(got, wait.DefaultValue()) {
		t.Fatalf("a pin that gives way to the default is written as %v", got)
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
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// The name an entry has already is refused, and so is a name that can't be one part of a key
	if err := cfg.Rename("kit.servers.three", "two"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("renamed over another entry: %v", err)
	}
	if err := cfg.Rename("kit.servers.three", "a.b"); err == nil {
		t.Fatal("renamed to a name with a dot")
	}
	// An entry that is not there is no rename at all
	text := own(t, dir)
	if err := cfg.Rename("kit.servers.none", "four"); err != nil || own(t, dir) != text {
		t.Fatalf("renamed an entry that is not there: %v", err)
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
		t.Fatalf("spelled again, the file reads\n%s\nrather than\n%s", got, want)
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
	// What the administrator pins under the old name would stay under it, so the rename is refused
	err := cfg.Rename("kit.servers.one", "two")
	if _, locked := errors.AsType[*config.LockedError](err); !locked {
		t.Fatalf("renamed an entry the administrator pins keys under: %v", err)
	}
	if !strings.Contains(own(t, dir), "    one:") {
		t.Fatalf("refused, the file reads\n%s", own(t, dir))
	}
}

func TestRenameGoesThroughTheGuard(t *testing.T) {
	cfg, dir := grouped(t)
	written(t, cfg, dir, "kit:\n  servers:\n    one:\n      command: run\n")
	var asked []string
	cfg.Guard("kit.servers", config.Guard{Check: func(_ *config.Config, key string, value any) error {
		asked = append(asked, key)
		if strings.HasSuffix(key, ".refused") {
			return errors.New("not that name")
		}
		return nil
	}})
	if err := cfg.Rename("kit.servers.one", "refused"); err == nil || !strings.Contains(own(t, dir), "    one:") {
		t.Fatalf("the guard's refusal renamed it all the same: %v", err)
	}
	if err := cfg.Rename("kit.servers.one", "two"); err != nil || !strings.Contains(own(t, dir), "    two:") {
		t.Fatalf("the guard's consent renamed nothing: %v", err)
	}
	if want := []string{"kit.servers.refused", "kit.servers.two"}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("the guard checked %v, want %v", asked, want)
	}
	// An owner that renames for itself is handed the rename whole
	cfg.Guard("kit.servers", config.Guard{Rename: func(cfg *config.Config, key, to string) (bool, error) {
		return true, cfg.Move(key, to+"-own")
	}})
	if err := cfg.Rename("kit.servers.two", "three"); err != nil || !strings.Contains(own(t, dir), "    three-own:") {
		t.Fatalf("the owner's rename was not made: %v\n%s", err, own(t, dir))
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
	// Sent back as it is listed, nothing is written at all
	keep(cfg.Listed(servers))
	if got := own(t, dir); got != before {
		t.Fatalf("sent as listed, the file reads\n%s", got)
	}
	// One field of a group changed changes that line alone, every reference and secret of the rest as the file holds it
	listed, _ := cfg.Listed(servers).(map[string]any)
	listed["one"].(map[string]any)["oauth"].(map[string]any)["client_id"] = "you"
	keep(listed)
	if got, want := own(t, dir), strings.Replace(before, "client_id: me", "client_id: you", 1); got != want {
		t.Fatalf("one field changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Renamed in a write of the whole table, the entry keeps its place, its comments, its secrets and its references
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["three"] = listed["one"]
	delete(listed, "one")
	keep(listed)
	if got, want := own(t, dir), strings.Replace(before, "    one:", "    three:", 1); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Renamed with a field changed in the same write, it is renamed in place and then changed in that field alone
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["four"] = listed["three"]
	delete(listed, "three")
	listed["four"].(map[string]any)["command"] = "walk"
	keep(listed)
	want := strings.Replace(strings.Replace(before, "    three:", "    four:", 1), "command: run ${KIT_TOKEN}", "command: walk", 1)
	if got := own(t, dir); got != want {
		t.Fatalf("renamed and changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A header spelled again where names ignore case keeps its place and its comment-free neighbours, its secret as the file holds it
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	headers := listed["four"].(map[string]any)["headers"].(map[string]any)
	headers["x-secret"] = headers["X-Secret"]
	delete(headers, "X-Secret")
	keep(listed)
	if got, want := own(t, dir), strings.Replace(before, "X-Secret: plain-secret", "x-secret: plain-secret", 1); got != want {
		t.Fatalf("spelled again, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A reference typed for a field is kept as typed, and a secret typed again is kept as typed too
	before = own(t, dir)
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["two"].(map[string]any)["command"] = "${KIT_COMMAND}"
	listed["four"].(map[string]any)["oauth"].(map[string]any)["client_secret"] = "${KIT_SECRET}"
	keep(listed)
	want = strings.Replace(strings.Replace(before, "command: go", "command: ${KIT_COMMAND}", 1), "client_secret: shh",
		"client_secret: ${KIT_SECRET}", 1)
	if got := own(t, dir); got != want {
		t.Fatalf("references typed, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestGroupsOfFields(t *testing.T) {
	cfg, dir := grouped(t)
	_, servers, _ := cfg.Setting("kit.servers")
	// A field of a group is a field of the entry under the group's name, its key declared in any case
	field, ok := servers.EntryField("one.OAuth.Client_Secret")
	if !ok || field.Key != "kit.servers.one.oauth.client_secret" || !field.Secret {
		t.Fatalf("the field of the group is %+v, %v", field, ok)
	}
	if part, ok := servers.Part("one.oauth.port"); !ok || part.Key != "kit.servers.one.oauth.port" {
		t.Fatalf("the part of the group is %+v, %v", part, ok)
	}
	if _, ok := servers.EntryField("one.oauth"); ok {
		t.Fatal("a group is a field of its own")
	}
	if got := cfg.Key("kit.servers.one.OAUTH.CLIENT_ID"); got != "kit.servers.one.oauth.client_id" {
		t.Fatalf("the key is kept as %s", got)
	}
	// Written under the group's name as declared, and read back from there
	if err := cfg.Set("kit.servers.one.OAuth.Client_ID", "me"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(own(t, dir), "      oauth:\n        client_id: me\n") || cfg.Get("kit.servers.one.oauth.client_id") != "me" {
		t.Fatalf("the field of the group is kept as\n%s", own(t, dir))
	}
	part, group, declared := servers.Entry.Declared("OAUTH")
	if !declared || !group || part.Key != "oauth" || len(part.Entry.Fields) != 3 || !config.Secretive(part) {
		t.Fatalf("the group is declared as %+v", part)
	}
}

func TestListItemsKeepTheirComments(t *testing.T) {
	cfg, dir := grouped(t)
	before := written(t, cfg, dir, "other:\n  items:\n    # the first\n    - a\n    # the second\n    - b\n    - c\n")
	// An item taken out takes its comment with it, and the comments of the rest stay on their items
	if err := cfg.Set("other.items", []any{"b", "c"}); err != nil {
		t.Fatal(err)
	}
	if got, want := own(t, dir), strings.Replace(before, "    # the first\n    - a\n", "", 1); got != want {
		t.Fatalf("an item taken out, the file reads\n%s\nrather than\n%s", got, want)
	}
	// An item changed where it stands keeps its comment, and one added goes where it was sent
	before = own(t, dir)
	if err := cfg.Set("other.items", []any{"x", "c", "d"}); err != nil {
		t.Fatal(err)
	}
	if got, want := own(t, dir), strings.Replace(before, "    - b\n    - c\n", "    - x\n    - c\n    - d\n", 1); got != want {
		t.Fatalf("items changed and added, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestRenameAndChangeThroughAGuard(t *testing.T) {
	cfg, dir := grouped(t)
	before := written(t, cfg, dir, "kit:\n  servers:\n    # the first\n    one:\n      command: run\n    two:\n      command: go\n")
	// An owner that refuses a write inside an entry it does not hold, as one whose checks start from the entry does
	cfg.Guard("kit.servers", config.Guard{Check: func(cfg *config.Config, key string, _ any) error {
		rest, below := strings.CutPrefix(key, "kit.servers.")
		if name, _, inside := strings.Cut(rest, "."); below && inside && cfg.Stored("kit.servers."+name) == nil {
			return errors.New("there is no server " + name)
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
		t.Fatalf("renamed and changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A rename only read into the write that the owner refuses gives way to the write as it was sent
	cfg.Guard("kit.servers", config.Guard{Rename: func(*config.Config, string, string) (bool, error) {
		return true, errors.New("not that one")
	}})
	listed, _ = cfg.Listed(servers).(map[string]any)
	listed["four"] = listed["two"]
	delete(listed, "two")
	if err := cfg.Plan(servers, "", "kit.servers", listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	if held, _ := cfg.Stored("kit.servers").(map[string]any); held["two"] != nil || config.Dig(held, "four.command") != "go" {
		t.Fatalf("the rename refused, the servers hold %v", held)
	}
	// A rename asked for keeps the refusal
	if err := cfg.Rename("kit.servers.four", "five"); err == nil {
		t.Fatal("a refused rename was made")
	}
}
