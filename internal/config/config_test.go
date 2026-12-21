package config_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func setup(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	// Point managed dir to an isolated empty temp directory with no package-manager lock.
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "theme", Global: true, Title: "Theme", Settings: []config.Setting{
		{Key: "theme.style", Title: "Style", Default: "dark"},
	}}})
	cfg.Register(config.Sections{{Key: "agent", Title: "Agent", Settings: []config.Setting{
		{Key: "agent.model", Title: "Model", Default: "", Env: []string{"ICEBATH_TEST_MODEL"}},
		{Key: "agent.max_turns", Title: "Max", Default: 0},
	}}})
	cfg.Register(config.Sections{{Key: "agent.approvals", Parent: "agent", Title: "Approvals", Settings: []config.Setting{
		{Key: "agent.approvals.mode", Title: "Mode", Default: "manual"},
	}}})
	value := []config.Setting{{Title: "Value", Default: ""}}
	cfg.Register(config.Sections{{Key: "net", Title: "Net", Settings: []config.Setting{
		{Key: "net.headers", Title: "Headers", Default: map[string]any{}, Entry: &config.Entry{Noun: "header", IgnoreCase: true, Fields: value}},
		{Key: "net.env", Title: "Variables", Default: map[string]any{}, Entry: &config.Entry{Noun: "variable", Fields: value}},
		{Key: "net.options", Title: "Options", Default: map[string]any{}},
		{Key: "net.servers", Title: "Servers", Default: map[string]any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
			{Key: "command", Title: "Command", Default: ""},
			{Key: "env", Title: "Variables", Default: map[string]any{}, Entry: &config.Entry{Noun: "variable", Fields: value}},
		}}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

func TestScopes(t *testing.T) {
	cfg, dir := setup(t)
	if err := cfg.Set("theme.style", "light"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("agent.max_turns", 5); err != nil {
		t.Fatal(err)
	}
	shared, _ := os.ReadFile(filepath.Join(dir, "config.yaml"))
	own, _ := os.ReadFile(filepath.Join(dir, "profiles", "default", "config.yaml"))
	if !strings.Contains(string(shared), "style: light") || strings.Contains(string(shared), "max_turns") {
		t.Fatalf("unexpected shared config:\n%s", shared)
	}
	if !strings.Contains(string(own), "max_turns: 5") || strings.Contains(string(own), "style") {
		t.Fatalf("unexpected profile config:\n%s", own)
	}
	if err := cfg.Use("work"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetInt("agent.max_turns"); got != 0 {
		t.Fatalf("work profile max_turns = %d, want 0", got)
	}
	if got := cfg.GetString("theme.style"); got != "light" {
		t.Fatalf("work profile theme.style = %q, want light", got)
	}
}

func TestEnvironmentDefaultsAndRemoval(t *testing.T) {
	cfg, _ := setup(t)
	if got := cfg.GetString("agent.approvals.mode"); got != "manual" {
		t.Fatalf("default mode = %q, want manual", got)
	}
	if err := cfg.Set("agent.model", "a"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_MODEL", "b")
	if got := cfg.GetString("agent.model"); got != "b" {
		t.Fatalf("env override model = %q, want b", got)
	}
	view := cfg.View("agent")
	if err := view.Remove(); err != nil {
		t.Fatal(err)
	}
	if view.Exists() {
		t.Fatal("agent view still exists after removal")
	}
}

func TestKeysFollowTheTree(t *testing.T) {
	for name, section := range map[string]config.Section{
		"dotted top":       {Key: "a.b"},
		"not under parent": {Key: "other.b", Parent: "agent"},
		"two names below":  {Key: "agent.b.c", Parent: "agent"},
		"unknown parent":   {Key: "nothing.b", Parent: "nothing"},
		"global child":     {Key: "agent.b", Parent: "agent", Global: true},
		"setting outside":  {Key: "agent.b", Parent: "agent", Settings: []config.Setting{{Key: "agent.c"}}},
		"twice":            {Key: "agent.approvals", Parent: "agent"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := setup(t)
			defer func() {
				if recover() == nil {
					t.Fatal("expected Register to panic")
				}
			}()
			cfg.Register(config.Sections{section})
		})
	}
}

type moving struct{}

// moving generates one dynamic subsection per stored entry under items.
func (moving) Sections(values *config.Config) []config.Section {
	var sections []config.Section
	for _, name := range values.View("items").Names() {
		sections = append(sections, config.Section{Key: "items." + name, Parent: "items", Title: name, Settings: []config.Setting{
			{Key: "items." + name + ".size", Title: "Size", Default: 3},
		}})
	}
	return sections
}

func TestSectionsThatComeAndGo(t *testing.T) {
	cfg, _ := setup(t)
	cfg.Register(config.Sections{{Key: "items", Title: "Items"}})
	cfg.Register(moving{})
	if _, _, ok := cfg.Setting("items.one.size"); ok {
		t.Fatal("unexpected setting for absent item")
	}
	if err := cfg.View("items").View("one").Set("name", "One"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetInt("items.one.size"); got != 3 {
		t.Fatalf("dynamic setting default = %d, want 3", got)
	}
	if _, ok := cfg.Section("items.one"); !ok {
		t.Fatal("missing dynamic section for items.one")
	}
}

// counted records how many times Sections is invoked and captures the Config passed in.
type counted struct {
	made   *int
	handed **config.Config
}

func (c counted) Sections(values *config.Config) []config.Section {
	*c.made++
	*c.handed = values
	return moving{}.Sections(values)
}

// Verifies that Reading() builds dynamic sections once and serves cached results consistently.
func TestReadingMakesSectionsOnce(t *testing.T) {
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "items", Title: "Items"}})
	made := 0
	var handed *config.Config
	cfg.Register(counted{made: &made, handed: &handed})
	for _, name := range []string{"one", "two", "three"} {
		if err := cfg.View("items").View(name).Set("size", 7); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Set("net.servers.one.command", "run"); err != nil {
		t.Fatal(err)
	}
	made = 0
	reading := cfg.Reading()
	for _, name := range []string{"one", "two", "three"} {
		key := "items." + name + ".size"
		if got := reading.GetInt(key); got != 7 {
			t.Fatalf("reading %s = %d, want 7", key, got)
		}
		if locked := reading.Lock(key); locked != nil {
			t.Fatalf("reading %s locked: %v", key, locked)
		}
		if _, setting, ok := reading.Setting(key); !ok || setting.Key != key {
			t.Fatalf("reading missed setting %s", key)
		}
	}
	if made != 1 {
		t.Fatalf("dynamic sections built %d times for one Reading()", made)
	}
	// Fixed checks ignore dynamic sections even inside a Reading().
	if reading.Fixed("items.one.size") {
		t.Fatal("dynamic setting reported as fixed")
	}
	if !reading.Fixed("agent.model") {
		t.Fatal("fixed setting not found through Reading()")
	}
	// Case-insensitive keys resolve through Reading().
	if got := reading.GetInt("ITEMS.Two.SIZE"); got != 7 {
		t.Fatalf("case-insensitive reading = %d, want 7", got)
	}
	// The Config passed to dynamic registrants sees dynamic sections once built.
	if got := handed.GetInt("items.three.size"); got != 7 {
		t.Fatalf("passed config read %d, want 7", got)
	}
	if got := handed.Reading().GetInt("items.one.size"); got != 7 {
		t.Fatalf("passed Reading() = %d, want 7", got)
	}
	// Nested Reading() on an unmodified Reading() reuses the existing dynamic sections.
	if got := reading.Reading().GetInt("items.two.size"); got != 7 {
		t.Fatalf("nested reading = %d, want 7", got)
	}
	// Reading.Sections matches cfg.Sections in registration order.
	var keys []string
	for _, section := range reading.Sections() {
		keys = append(keys, section.Key)
	}
	if made != 1 {
		t.Fatalf("dynamic sections built %d times across Reading() calls", made)
	}
	var want []string
	for _, section := range cfg.Sections() {
		want = append(want, section.Key)
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("reading sections = %v, want %v", keys, want)
	}
	// A fresh Reading() on the passed config initializes dynamic sections once lazily.
	made = 0
	making := handed.Reading()
	if making.GetInt("items.one.size") != 7 || making.GetInt("items.two.size") != 7 || made != 1 {
		t.Fatalf("handed.Reading() built dynamic sections %d times", made)
	}
	// Maps returned from Reading() are isolated deep copies.
	server, _ := reading.Get("net.servers.one").(map[string]any)
	if server["command"] != "run" {
		t.Fatalf("reading server = %v", server)
	}
	server["command"] = "changed"
	if got := reading.Get("net.servers.one.command"); got != "run" {
		t.Fatalf("reading cache mutated via map: got %v", got)
	}
	// Reading() stays isolated from external config and managed-pin writes until a write happens on reading itself.
	if err := cfg.Set("items.one.size", 9); err != nil {
		t.Fatal(err)
	}
	if got := reading.GetInt("items.one.size"); got != 7 {
		t.Fatalf("reading saw external write: %d", got)
	}
	managed := filepath.Join(dir, "managed")
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte("agent:\n  max_turns: 9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if reading.GetInt("agent.max_turns") != 0 || reading.Lock("agent.max_turns") != nil {
		t.Fatal("reading observed managed pin written after snapshot")
	}
	if cfg.GetInt("agent.max_turns") != 9 || cfg.GetInt("items.one.size") != 9 {
		t.Fatal("root config missed updated values")
	}
	// Writes through reading enforce current locks/pins and invalidate reading's snapshot for subsequent reads.
	if reading.Set("agent.max_turns", 3) == nil {
		t.Fatal("reading write bypassed newly written managed pin")
	}
	if got := reading.GetInt("agent.max_turns"); got != 9 {
		t.Fatalf("after failed write, max_turns = %d, want 9", got)
	}
	if err := reading.Set("items.two.size", 8); err != nil {
		t.Fatal(err)
	}
	if reading.GetInt("items.two.size") != 8 || reading.GetInt("items.one.size") != 9 {
		t.Fatal("reads after write through reading missed updated snapshot")
	}
	// Both nested Reading() and Sections() rebuild dynamic sections after a write on reading.
	before := made
	if got := reading.Reading().GetInt("items.two.size"); got != 8 || made != before+1 {
		t.Fatalf("reading.Reading() after write got=%d builds=%d", got, made-before)
	}
	before = made
	reading.Sections()
	if made != before+1 {
		t.Fatalf("reading.Sections() after write builds=%d, want 1", made-before)
	}
	// Saving an environment variable through reading invalidates cached env values.
	if got := reading.GetString("agent.model"); got != "" {
		t.Fatalf("initial model = %q", got)
	}
	if err := reading.SaveEnv("ICEBATH_TEST_MODEL", "saved"); err != nil {
		t.Fatal(err)
	}
	_, model, _ := reading.Setting("agent.model")
	if source, variable := reading.Source(model); reading.GetString("agent.model") != "saved" || source != config.FromEnvironment ||
		variable != "ICEBATH_TEST_MODEL" {
		t.Fatalf("after SaveEnv: model=%q source=%v var=%s", reading.GetString("agent.model"), source, variable)
	}
}

// things generates nested dynamic subsections for things -> accounts, mirroring provider registration.
type things struct{}

func (things) Sections(values *config.Config) []config.Section {
	var sections []config.Section
	all := values.View("things")
	for _, name := range all.Names() {
		thing := all.View(name)
		accounts := thing.View("accounts")
		sections = append(sections,
			config.Section{Key: thing.Prefix(), Parent: "things", Title: name, Settings: []config.Setting{
				{Key: thing.Key("kind"), Title: "Kind", Default: ""},
				{Key: thing.Key("account"), Title: "Account", Default: ""},
				{Key: thing.Key("headers"), Title: "Headers", Default: map[string]any{},
					Entry: &config.Entry{Noun: "header", IgnoreCase: true, Fields: []config.Setting{{Title: "Value", Default: ""}}}},
			}},
			config.Section{Key: accounts.Prefix(), Parent: thing.Prefix(), Title: "Accounts"})
		for _, account := range accounts.Names() {
			fields := accounts.View(account)
			sections = append(sections, config.Section{Key: fields.Prefix(), Parent: accounts.Prefix(), Title: account, Settings: []config.Setting{
				{Key: fields.Key("api_key"), Title: "API key", Default: "", Secret: true},
				{Key: fields.Key("priority"), Title: "Order", Default: 0},
			}})
		}
	}
	return sections
}

func TestThingsWrittenWhole(t *testing.T) {
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "things", Title: "Things"}})
	cfg.Register(things{})
	if err := cfg.View("things").Set("acme", map[string]any{"kind": "acme"}); err != nil {
		t.Fatal(err)
	}
	thing := cfg.View("things").View("acme").Within()
	kept, _ := thing.Stored("").(map[string]any)
	if kept["kind"] != "acme" {
		t.Fatalf("stored thing = %v", kept)
	}
	kept["accounts"] = map[string]any{"work": map[string]any{"api_key": "work-key"}}
	kept["account"] = "work"
	if err := thing.Replace(kept); err != nil {
		t.Fatal(err)
	}
	file, _ := os.ReadFile(filepath.Join(dir, "profiles", "default", "config.yaml"))
	if names := thing.View("accounts").Names(); len(names) != 1 || names[0] != "work" {
		t.Fatalf("accounts = %v, file:\n%s", names, file)
	}
	if got := cfg.GetString("things.acme.accounts.work.api_key"); got != "work-key" {
		t.Fatalf("account api_key = %q, file:\n%s", got, file)
	}
	if got := cfg.GetString("things.acme.account"); got != "work" {
		t.Fatalf("selected account = %q, file:\n%s", got, file)
	}
}

func TestProfilesAtOnce(t *testing.T) {
	cfg, dir := setup(t)
	if err := os.MkdirAll(filepath.Join(dir, "profiles", "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Register(config.Sections{{Key: "items", Title: "Items"}})
	cfg.Register(moving{})
	work := cfg.In("work")
	if err := work.Set("agent.max_turns", 7); err != nil {
		t.Fatal(err)
	}
	if err := work.View("items").View("two").Set("name", "Two"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetInt("agent.max_turns"); got != 0 {
		t.Fatalf("active profile max_turns = %d", got)
	}
	if got := work.GetInt("agent.max_turns"); got != 7 {
		t.Fatalf("work profile max_turns = %d", got)
	}
	if _, ok := cfg.Section("items.two"); ok {
		t.Fatal("active profile saw dynamic section from work profile")
	}
	if got := work.GetInt("items.two.size"); got != 3 {
		t.Fatalf("work items.two.size = %d", got)
	}
	if err := cfg.Use("work"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetInt("agent.max_turns"); got != 7 || cfg.In("default").GetInt("agent.max_turns") != 0 {
		t.Fatal("profile values mixed up after switching profile")
	}
}

// own returns the raw YAML text of the default profile's config.yaml.
func own(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "profiles", "default", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// handWrite writes raw YAML to the default profile's config.yaml.
func handWrite(t *testing.T, dir, text string) {
	t.Helper()
	path := filepath.Join(dir, "profiles", "default", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNamesKeepTheirCase(t *testing.T) {
	cfg, dir := setup(t)
	if err := cfg.Set("net.headers.X-Test", "a"); err != nil {
		t.Fatal(err)
	}
	headers, _ := cfg.Get("net.headers").(map[string]any)
	if headers["X-Test"] != "a" || !strings.Contains(own(t, dir), "X-Test: a") {
		t.Fatalf("headers = %v, file:\n%s", headers, own(t, dir))
	}
	// Headers match case-insensitively and updates recase the stored header key.
	if got := cfg.Get("net.headers.x-test"); got != "a" {
		t.Fatalf("x-test = %v", got)
	}
	if err := cfg.Set("net.headers.x-test", "b"); err != nil {
		t.Fatal(err)
	}
	headers, _ = cfg.Get("net.headers").(map[string]any)
	if len(headers) != 1 || headers["x-test"] != "b" || strings.Contains(own(t, dir), "X-Test") {
		t.Fatalf("headers after recase = %v, file:\n%s", headers, own(t, dir))
	}
	// Environment variable keys are case-sensitive.
	for name, value := range map[string]string{"http_proxy": "lower", "HTTP_PROXY": "upper", "GOFLAGS": "-mod=mod"} {
		if err := cfg.Set("net.env."+name, value); err != nil {
			t.Fatal(err)
		}
	}
	env, _ := cfg.Get("net.env").(map[string]any)
	if len(env) != 3 || env["http_proxy"] != "lower" || env["HTTP_PROXY"] != "upper" || env["GOFLAGS"] != "-mod=mod" {
		t.Fatalf("env = %v", env)
	}
	if cfg.Get("net.env.goflags") != nil || cfg.Get("net.env.http_proxy") != "lower" {
		t.Fatal("env lookup matched wrong case")
	}
	for _, line := range []string{"http_proxy: lower", "HTTP_PROXY: upper", "GOFLAGS: -mod=mod"} {
		if !strings.Contains(own(t, dir), line) {
			t.Fatalf("file missing %q:\n%s", line, own(t, dir))
		}
	}
	// Undeclared free-form maps preserve exact key casing.
	options := map[string]any{"usePlaceholders": true, "inlayHints": map[string]any{"parameterNames": "all"}}
	if err := cfg.Set("net.options", options); err != nil {
		t.Fatal(err)
	}
	got, _ := cfg.Get("net.options").(map[string]any)
	hints, _ := got["inlayHints"].(map[string]any)
	if got["usePlaceholders"] != true || hints["parameterNames"] != "all" || !strings.Contains(own(t, dir), "usePlaceholders: true") {
		t.Fatalf("options = %v, file:\n%s", got, own(t, dir))
	}
	// Declared entry fields match case-insensitively while entry names and nested env keys require exact case.
	if err := cfg.Set("net.servers.MyServer.COMMAND", "run"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("net.servers.MyServer.env.camelCase", "x"); err != nil {
		t.Fatal(err)
	}
	servers, _ := cfg.Get("net.servers").(map[string]any)
	server, _ := servers["MyServer"].(map[string]any)
	if server["command"] != "run" || cfg.Get("net.servers.myserver.command") != nil || cfg.Get("net.servers.MyServer.env.camelcase") != nil {
		t.Fatalf("servers = %v", servers)
	}
	if key := cfg.Key("NET.Servers.MyServer.Command"); key != "net.servers.MyServer.command" {
		t.Fatalf("canonical key = %q", key)
	}
}

func TestDeclaredKeysInAnyCase(t *testing.T) {
	cfg, dir := setup(t)
	handWrite(t, dir, "# My settings\nAgent:\n  # How long it runs\n  Max_Turns: 5\n  Mine:\n    CamelName: 1\nNet:\n  Headers:\n    X-Mine: v\n")
	if got := cfg.GetInt("agent.max_turns"); got != 5 {
		t.Fatalf("agent.max_turns = %d", got)
	}
	if got := cfg.GetInt("AGENT.Max_Turns"); got != 5 {
		t.Fatalf("AGENT.Max_Turns = %d", got)
	}
	if got := cfg.Get("net.headers.X-Mine"); got != "v" {
		t.Fatalf("net.headers.X-Mine = %v", got)
	}
	agent, _ := cfg.Stored("agent").(map[string]any)
	if agent["max_turns"] != 5 {
		t.Fatalf("stored agent = %v", agent)
	}
	if err := cfg.Set("agent.model", "m"); err != nil {
		t.Fatal(err)
	}
	text := own(t, dir)
	for _, line := range []string{"# My settings", "# How long it runs", "agent:", "max_turns: 5", "model: m", "Mine:", "CamelName: 1", "net:",
		"headers:", "X-Mine: v"} {
		if !strings.Contains(text, line) {
			t.Fatalf("file missing %q:\n%s", line, text)
		}
	}
	for _, gone := range []string{"Agent:", "Max_Turns", "Net:", "Headers:"} {
		if strings.Contains(text, gone) {
			t.Fatalf("file retained non-canonical key %q:\n%s", gone, text)
		}
	}
	if strings.Index(text, "max_turns") > strings.Index(text, "model") {
		t.Fatalf("key order changed:\n%s", text)
	}
}

func TestSpellingsMergeIntoOne(t *testing.T) {
	cfg, dir := setup(t)
	handWrite(t, dir, "Agent:\n  max_turns: 1\nagent:\n  max_turns: 2\n  model: kept\n")
	if got := cfg.GetInt("agent.max_turns"); got != 2 {
		t.Fatalf("canonical section key did not win: got %d", got)
	}
	if err := cfg.Set("agent.approvals.mode", "auto"); err != nil {
		t.Fatal(err)
	}
	text := own(t, dir)
	if strings.Count(text, "agent:") != 1 || strings.Contains(text, "Agent:") || !strings.Contains(text, "max_turns: 2") ||
		!strings.Contains(text, "model: kept") || !strings.Contains(text, "mode: auto") {
		t.Fatalf("unexpected merged file:\n%s", text)
	}
}

func TestCommentsOnlyFileKept(t *testing.T) {
	cfg, dir := setup(t)
	handWrite(t, dir, "# every setting at its default\n# agent:\n#   max_turns: 0\n")
	if err := cfg.Set("agent.max_turns", 3); err != nil {
		t.Fatal(err)
	}
	text := own(t, dir)
	if !strings.Contains(text, "# every setting at its default") || !strings.Contains(text, "max_turns: 3") || cfg.GetInt("agent.max_turns") != 3 {
		t.Fatalf("unexpected file:\n%s", text)
	}
}

func TestAdministratorPins(t *testing.T) {
	cfg, dir := setup(t)
	managed := filepath.Join(dir, "managed")
	pins := "Agent:\n  Max_Turns: 9\nnet:\n  env:\n    HTTP_PROXY: pinned\n  headers:\n    X-Pinned: p\n"
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte(pins), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetInt("agent.max_turns"); got != 9 {
		t.Fatalf("pinned max_turns = %d", got)
	}
	if cfg.Lock("agent.max_turns") == nil || cfg.Set("agent.max_turns", 3) == nil {
		t.Fatal("pinned key was not locked")
	}
	if cfg.Lock("net.env.HTTP_PROXY") == nil || cfg.Lock("net.env.http_proxy") != nil {
		t.Fatal("pinned env key lock check failed")
	}
	if err := cfg.Set("net.env.http_proxy", "mine"); err != nil {
		t.Fatal(err)
	}
	// Headers lock case-insensitively.
	if cfg.Set("net.headers.x-pinned", "mine") == nil {
		t.Fatal("pinned header was not locked case-insensitively")
	}
	if err := cfg.Set("net.headers.X-Other", "mine"); err != nil {
		t.Fatal(err)
	}
	env, _ := cfg.Get("net.env").(map[string]any)
	headers, _ := cfg.Get("net.headers").(map[string]any)
	if env["HTTP_PROXY"] != "pinned" || env["http_proxy"] != "mine" || len(headers) != 2 || headers["X-Pinned"] != "p" || headers["X-Other"] != "mine" {
		t.Fatalf("env=%v headers=%v", env, headers)
	}
	if keys := cfg.ManagedKeys(); !slices.Equal(keys, []string{"agent.max_turns", "net.env.HTTP_PROXY", "net.headers.X-Pinned"}) {
		t.Fatalf("ManagedKeys = %v", keys)
	}
}

func TestNamesThatCantBeKeys(t *testing.T) {
	cfg, _ := setup(t)
	for _, name := range []string{"", " ", "a.b"} {
		if config.KeyName(name) == nil {
			t.Fatalf("expected KeyName to reject %q", name)
		}
	}
	if config.KeyName("X-Test") != nil {
		t.Fatal("KeyName rejected valid key X-Test")
	}
	if cfg.Set("net.headers.", "x") == nil || cfg.Set("net..headers", "x") == nil {
		t.Fatal("expected error for key with empty segment")
	}
}

func TestGuardsGetTheKeyAsWritten(t *testing.T) {
	cfg, _ := setup(t)
	var handed []string
	cfg.Guard("net.env", config.Guard{Check: func(_ *config.Config, key string, _ any) error {
		handed = append(handed, key)
		return nil
	}})
	if err := cfg.Change("NET.Env.http_Proxy", "x"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Refused("net.ENV.GOFLAGS", "y"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(handed, []string{"net.env.http_Proxy", "net.env.GOFLAGS"}) {
		t.Fatalf("guard received %v", handed)
	}
}

func TestThingsAnswerInAnyCase(t *testing.T) {
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "things", Title: "Things"}})
	cfg.Register(things{})
	handWrite(t, dir, "things:\n  acme:\n    Kind: rocket\n    Headers:\n      X-Mine: v\n")
	if got := cfg.GetString("things.ACME.kind"); got != "rocket" {
		t.Fatalf("case-insensitive dynamic section lookup = %q", got)
	}
	thing, _ := cfg.Stored("things.acme").(map[string]any)
	if thing["kind"] != "rocket" {
		t.Fatalf("stored thing = %v", thing)
	}
	if got := cfg.Get("things.acme.headers.x-mine"); got != "v" {
		t.Fatalf("dynamic entry header = %v", got)
	}
	if err := cfg.Set("things.acme.account", "work"); err != nil {
		t.Fatal(err)
	}
	text := own(t, dir)
	if !strings.Contains(text, "kind: rocket") || !strings.Contains(text, "headers:") || !strings.Contains(text, "X-Mine: v") {
		t.Fatalf("unexpected file:\n%s", text)
	}
	// Writes scoped with Within are skipped after the enclosing table entry is removed.
	within := cfg.View("things").View("acme").Within()
	if err := cfg.View("things").View("acme").Remove(); err != nil {
		t.Fatal(err)
	}
	if err := within.Set("kind", "again"); err != nil {
		t.Fatal(err)
	}
	if cfg.View("things").View("acme").Exists() {
		t.Fatalf("Within write recreated removed entry:\n%s", own(t, dir))
	}
}

func TestOrderAsWritten(t *testing.T) {
	cfg, dir := setup(t)
	handWrite(t, dir, "net:\n  servers:\n    zeta:\n      command: z\n    Alpha:\n      command: a\n    mid:\n      command: m\n")
	if got := cfg.Order("net.servers"); !slices.Equal(got, []string{"zeta", "Alpha", "mid"}) {
		t.Fatalf("initial order = %v", got)
	}
	if err := cfg.Set("net.servers.beta.command", "b"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Order("NET.Servers"); !slices.Equal(got, []string{"zeta", "Alpha", "mid", "beta"}) {
		t.Fatalf("order after write = %v, file:\n%s", got, own(t, dir))
	}
}

func TestMergedNamesKept(t *testing.T) {
	cfg, dir := setup(t)
	// Ensure value of first key is not confused with the following key name.
	handWrite(t, dir, "net:\n  base: &base\n    first: second\n    second: kept\n  options:\n    <<: *base\n")
	if err := cfg.Set("net.options.extra", "x"); err != nil {
		t.Fatal(err)
	}
	options, _ := cfg.Get("net.options").(map[string]any)
	if options["first"] != "second" || options["second"] != "kept" || options["extra"] != "x" {
		t.Fatalf("options = %v, file:\n%s", options, own(t, dir))
	}
}

func TestAliasesOutliveTheirAnchors(t *testing.T) {
	for name, tc := range map[string]struct {
		file  string
		key   string
		value any
		reads map[string]any
	}{
		"removed": {"net:\n  options:\n    one: &shared\n      a: b\n    two: *shared\n", "net.options.one", nil,
			map[string]any{"net.options.one": nil, "net.options.two.a": "b"}},
		"dropped with the table above it": {"net:\n  options:\n    one:\n      deep: &shared\n        a: b\n    two: *shared\n", "net.options.one",
			map[string]any{"other": "c"}, map[string]any{"net.options.one.other": "c", "net.options.one.deep": nil, "net.options.two.a": "b"}},
		"text changed": {"net:\n  options:\n    one: &shared before\n    two: *shared\n", "net.options.one", "after",
			map[string]any{"net.options.one": "after", "net.options.two": "after"}},
		"merged table made text": {"net:\n  options:\n    one: &shared\n      a: b\n    two:\n      <<: *shared\n      c: d\n", "net.options.one", "text",
			map[string]any{"net.options.one": "text", "net.options.two.a": nil, "net.options.two.c": "d"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, dir := setup(t)
			handWrite(t, dir, tc.file)
			if err := cfg.Set(tc.key, tc.value); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Writable(tc.key); err != nil {
				t.Fatalf("file became invalid: %v\n%s", err, own(t, dir))
			}
			for key, want := range tc.reads {
				if got := cfg.Get(key); got != want {
					t.Fatalf("%s = %v, want %v, file:\n%s", key, got, want, own(t, dir))
				}
			}
		})
	}
}

func TestMergesWrittenAsTheyWere(t *testing.T) {
	cfg, dir := setup(t)
	handWrite(t, dir, "net:\n  base: &base\n    a: b\n  options:\n    <<: *base\n")
	if err := cfg.Set("agent.max_turns", 3); err != nil {
		t.Fatal(err)
	}
	options, _ := cfg.Get("net.options").(map[string]any)
	if text := own(t, dir); !strings.Contains(text, "    <<: *base\n") || options["a"] != "b" {
		t.Fatalf("options = %v, file:\n%s", options, text)
	}
}

func TestPartsOfTables(t *testing.T) {
	cfg, _ := setup(t)
	for key, want := range map[string]string{
		"net.env.HTTP_PROXY":         "net.env.HTTP_PROXY",
		"net.servers.one.Command":    "net.servers.one.command",
		"net.servers.one.env.TOKEN":  "net.servers.one.env.TOKEN",
		"net.servers.one":            "",
		"net.servers.one.other":      "",
		"net.servers.one.command.x":  "",
		"net.env.HTTP_PROXY.further": "",
		"net.options.any":            "",
	} {
		table, path, under := cfg.Under(key)
		if !under {
			t.Fatalf("%s not matched under any table", key)
		}
		part, ok := table.Part(path)
		if ok != (want != "") || part.Key != want {
			t.Fatalf("Part(%s) = %q (%v), want %q", key, part.Key, ok, want)
		}
	}
}

func TestNamesWithDots(t *testing.T) {
	cfg, dir := setup(t)
	// SetNamed writes keys containing dots as single segments instead of splitting on dots.
	if err := cfg.SetNamed("net.options", map[string]any{"limit": 3}, "acme", "model-4.1"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetNamed("net.options", "kept", "acme", "other"); err != nil {
		t.Fatal(err)
	}
	options, _ := cfg.Get("net.options").(map[string]any)
	acme, _ := options["acme"].(map[string]any)
	if entry, _ := acme["model-4.1"].(map[string]any); entry["limit"] != 3 || acme["other"] != "kept" || len(acme) != 2 {
		t.Fatalf("options = %v, file:\n%s", options, own(t, dir))
	}
	if err := cfg.SetNamed("net.options", nil, "acme", "model-4.1"); err != nil {
		t.Fatal(err)
	}
	acme, _ = cfg.Get("net.options.acme").(map[string]any)
	if len(acme) != 1 || acme["other"] != "kept" {
		t.Fatalf("after removal, acme = %v, file:\n%s", acme, own(t, dir))
	}
}

func TestTakenOutWithItsAliases(t *testing.T) {
	text := "# mine\nagent:\n    model: &kept-elsewhere secret\n    max_turns: 3\nother: *kept-elsewhere\nlist:\n    - *kept-elsewhere\n    - stays\n"
	got, err := config.Without([]byte(text), func(settings *yaml.Node) {
		agent := settings.Content[1]
		agent.Content = agent.Content[2:]
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# mine", "    max_turns: 3", "    - stays"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	for _, gone := range []string{"secret", "other", "kept-elsewhere"} {
		if strings.Contains(string(got), gone) {
			t.Fatalf("unexpected %q in:\n%s", gone, got)
		}
	}
	if err := config.Problem(got); err != nil {
		t.Fatalf("output failed Problem check: %v\n%s", err, got)
	}
}

type scopedCounted struct {
	prefix string
	made   *int
}

func (s scopedCounted) Prefixes() []string {
	return []string{s.prefix}
}

func (s scopedCounted) Sections(values *config.Config) []config.Section {
	*s.made++
	var sections []config.Section
	for _, name := range values.View(s.prefix).Names() {
		sections = append(sections, config.Section{
			Key:    s.prefix + "." + name,
			Parent: s.prefix,
			Title:  name,
			Settings: []config.Setting{
				{Key: s.prefix + "." + name + ".size", Title: "Size", Default: 3},
			},
		})
	}
	return sections
}

func TestScopedRegistrantAndSinglePassGet(t *testing.T) {
	cfg, _ := setup(t)
	cfg.Register(config.Sections{{Key: "items", Title: "Items"}, {Key: "other", Title: "Other"}})
	itemsCalls, otherCalls := 0, 0
	cfg.Register(scopedCounted{prefix: "items", made: &itemsCalls})
	cfg.Register(scopedCounted{prefix: "other", made: &otherCalls})

	if err := cfg.View("items").View("one").Set("size", 7); err != nil {
		t.Fatal(err)
	}
	if err := cfg.View("other").View("one").Set("size", 9); err != nil {
		t.Fatal(err)
	}
	itemsCalls, otherCalls = 0, 0

	// Fixed setting calls neither scoped dynamic registrant.
	_ = cfg.GetString("agent.model")
	if itemsCalls != 0 || otherCalls != 0 {
		t.Fatalf("fixed lookup called dynamic registrants: items=%d other=%d", itemsCalls, otherCalls)
	}

	// Unrelated unknown key calls neither scoped registrant.
	if got := cfg.Get("unknown.key"); got != nil || itemsCalls != 0 || otherCalls != 0 {
		t.Fatalf("unknown lookup: got=%v items=%d other=%d", got, itemsCalls, otherCalls)
	}

	// Single-pass Get on items calls items exactly once and other zero times.
	if got := cfg.GetInt("items.one.size"); got != 7 || itemsCalls != 1 || otherCalls != 0 {
		t.Fatalf("items.one.size: got=%d items=%d other=%d", got, itemsCalls, otherCalls)
	}

	// A case-insensitive Get on items calls items once and other zero times.
	itemsCalls, otherCalls = 0, 0
	if got := cfg.GetInt("ITEMS.ONE.SIZE"); got != 7 || itemsCalls != 1 || otherCalls != 0 {
		t.Fatalf("ITEMS.ONE.SIZE: got=%d items=%d other=%d", got, itemsCalls, otherCalls)
	}

	// Parent key lookup calls matching scoped registrant once and other zero times.
	itemsCalls, otherCalls = 0, 0
	_ = cfg.Get("items")
	if itemsCalls != 1 || otherCalls != 0 {
		t.Fatalf("parent items lookup: items=%d other=%d", itemsCalls, otherCalls)
	}

	// Full Reading() and Sections() still evaluate both registrants once each.
	itemsCalls, otherCalls = 0, 0
	reading := cfg.Reading()
	if got := reading.GetInt("items.one.size"); got != 7 {
		t.Fatalf("reading items.one.size=%d", got)
	}
	if got := reading.GetInt("other.one.size"); got != 9 {
		t.Fatalf("reading other.one.size=%d", got)
	}
	if itemsCalls != 1 || otherCalls != 1 {
		t.Fatalf("Reading() calls: items=%d other=%d", itemsCalls, otherCalls)
	}

	itemsCalls, otherCalls = 0, 0
	_ = cfg.Sections()
	if itemsCalls != 1 || otherCalls != 1 {
		t.Fatalf("Sections() calls: items=%d other=%d", itemsCalls, otherCalls)
	}
}

func TestWithoutRefusesTextItCannotRead(t *testing.T) {
	called := false
	take := func(*yaml.Node) { called = true }

	out, err := config.Without([]byte("providers:\n\tx: {api_key: plain}\n"), take)
	if out != nil {
		t.Fatalf("Without returned bytes on invalid YAML: %q", out)
	}
	if called {
		t.Fatal("Without invoked take on invalid YAML")
	}
	unparsed, ok := errors.AsType[*config.UnparsedError](err)
	if !ok {
		t.Fatalf("Without error = %v, want *config.UnparsedError", err)
	}
	if msg := unparsed.Error(); !strings.HasPrefix(msg, "The settings text is not valid YAML at line 2") || !strings.HasSuffix(msg, ".") {
		t.Fatalf("UnparsedError.Error() = %q", msg)
	}

	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "root list",
			raw:  "- api_key: plain\n",
			want: "config.yaml in profile work contains a list instead of named settings, so it cannot be exported without its keys. " +
				"Fix it under Settings files in /settings and export again.",
		},
		{
			name: "root scalar",
			raw:  "plain\n",
			want: "config.yaml in profile work contains plain text instead of named settings, so it cannot be exported without its keys. " +
				"Fix it under Settings files in /settings and export again.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called = false
			got, err := config.Without([]byte(tc.raw), take)
			if got != nil || called {
				t.Fatalf("Without(%q) = (%q, called=%v), want (nil, false)", tc.raw, got, called)
			}
			unparsed, ok := errors.AsType[*config.UnparsedError](err)
			if !ok {
				t.Fatalf("Without(%q) error = %v, want *config.UnparsedError", tc.raw, err)
			}
			if gotMsg := unparsed.Refusal("config.yaml in profile work", "it cannot be exported without its keys", "export again"); gotMsg != tc.want {
				t.Fatalf("Refusal() = %q, want %q", gotMsg, tc.want)
			}
		})
	}
}

func TestWithoutLeavesTextWithNoSettingsAlone(t *testing.T) {
	for _, raw := range [][]byte{
		nil,
		[]byte(""),
		[]byte("# only a comment\n"),
		[]byte("null\n"),
	} {
		got, err := config.Without(raw, func(*yaml.Node) { t.Fatal("take called on empty settings text") })
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("Without(%q) = (%q, %v), want unchanged with nil error", raw, got, err)
		}
	}
}

func TestWithoutRefusesTextAfterAnEmptyFirstDocument(t *testing.T) {
	multi := []byte("---\n---\nproviders: {x: {api_key: plain}}\n")
	got, err := config.Without(multi, func(*yaml.Node) { t.Fatal("take called on multi-document YAML") })
	if got != nil {
		t.Fatalf("Without(multi-doc) returned bytes %q, want nil", got)
	}
	unparsed, ok := errors.AsType[*config.UnparsedError](err)
	if !ok {
		t.Fatalf("Without(multi-doc) error = %v, want *config.UnparsedError", err)
	}
	refusal := unparsed.Refusal("config.yaml in profile work", "it cannot be exported without its keys", "export again")
	if !strings.Contains(refusal, "contains more than one YAML document") {
		t.Fatalf("Refusal() = %q, want multi-document wording", refusal)
	}

	single := []byte("---\n")
	got, err = config.Without(single, func(*yaml.Node) { t.Fatal("take called on empty single document") })
	if err != nil || !bytes.Equal(got, single) {
		t.Fatalf("Without(%q) = (%q, %v), want unchanged", single, got, err)
	}
}

func TestSetReplacesAliasKeyInProfileConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	profilePath := filepath.Join(dir, "profiles", "default", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, []byte("n: &n title\nui:\n  *n : old\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "ui", Title: "UI", Settings: []config.Setting{
		{Key: "ui.title", Title: "Title", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	if err := cfg.Set("ui.title", "new"); err != nil {
		t.Fatalf("Set(ui.title): %v", err)
	}
	written, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(written, &doc); err != nil {
		t.Fatalf("written config.yaml failed to parse: %v\n%s", err, written)
	}
	root := doc.Content[0]
	var uiNode *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "ui" {
			uiNode = root.Content[i+1]
			break
		}
	}
	if uiNode == nil || uiNode.Kind != yaml.MappingNode {
		t.Fatalf("missing ui mapping in:\n%s", written)
	}
	titleCount := 0
	titleVal := ""
	for i := 0; i+1 < len(uiNode.Content); i += 2 {
		if uiNode.Content[i].Value == "title" {
			titleCount++
			titleVal = uiNode.Content[i+1].Value
		}
	}
	if titleCount != 1 || titleVal != "new" {
		t.Fatalf("ui.title count=%d value=%q, want 1 and \"new\" in:\n%s", titleCount, titleVal, written)
	}
}

func TestListSettingNamesOfAcceptsUnknownItemsWithoutWarning(t *testing.T) {
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "demo", Title: "Demo", Settings: []config.Setting{
		{
			Key:     "demo.items",
			Title:   "Items",
			Default: []string{},
			NamesOf: func(*config.Config) []config.Option {
				return []config.Option{{Value: "installed", Title: "Installed Item"}}
			},
		},
	}}})
	var warnings []string
	cfg.Telling(func(text string) { warnings = append(warnings, text) })

	path := filepath.Join(dir, "profiles", "default", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("demo:\n  items:\n    - installed\n    - uninstalled-skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}

	got := cfg.GetStringSlice("demo.items")
	if !slices.Equal(got, []string{"installed", "uninstalled-skill"}) {
		t.Fatalf("demo.items = %q, want [installed uninstalled-skill]", got)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings for NamesOf list: %q", warnings)
	}
	_, setting, ok := cfg.Setting("demo.items")
	if !ok {
		t.Fatal("demo.items setting not found")
	}
	if _, set, whole := setting.Taken([]any{"installed", "uninstalled-skill"}); !set || !whole {
		t.Fatalf("Taken = (set=%v, whole=%v), want (true, true)", set, whole)
	}
	if _, err := setting.Check([]any{"installed", "uninstalled-skill"}); err != nil {
		t.Fatalf("Check rejected unknown NamesOf item: %v", err)
	}
}

func TestListSettingOptionsErrorNamesItemCapsAllowedAndSkipsToAList(t *testing.T) {
	cfg, dir := setup(t)
	many := make([]config.Option, 20)
	for i := range many {
		many[i] = config.Option{Value: fmt.Sprintf("opt-%02d", i)}
	}
	cfg.Register(config.Sections{{Key: "strict", Title: "Strict", Settings: []config.Setting{
		{Key: "strict.list", Title: "Chosen", Default: []string{}, Options: func() []config.Option { return many }},
		{Key: "strict.secret", Title: "Tokens", Default: []string{}, Secret: true, Options: config.Options(config.Option{Value: "ok"})},
	}}})

	var warnings []string
	cfg.Telling(func(text string) { warnings = append(warnings, text) })

	path := filepath.Join(dir, "profiles", "default", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("strict:\n  list:\n    - opt-00\n    - bogus-item\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	_ = cfg.GetStringSlice("strict.list")

	if len(warnings) != 1 {
		t.Fatalf("warnings = %q, want 1 warning", warnings)
	}
	warn := warnings[0]
	if strings.Contains(warn, "to a list") {
		t.Fatalf("warning misleadingly blamed list shape: %s", warn)
	}
	if !strings.Contains(warn, "has an invalid value for strict.list:") {
		t.Fatalf("warning missing clear prefix: %s", warn)
	}
	if !strings.Contains(warn, `Chosen contains unknown item "bogus-item".`) {
		t.Fatalf("warning did not name offending item: %s", warn)
	}
	if !strings.Contains(warn, "and 8 more.") || strings.Contains(warn, "opt-19") {
		t.Fatalf("warning did not cap allowed options: %s", warn)
	}

	// Secret list validation errors must not echo the invalid secret value.
	_, sec, ok := cfg.Setting("strict.secret")
	if !ok {
		t.Fatal("strict.secret setting not found")
	}
	if _, err := sec.Check([]any{"super-secret-value"}); err == nil || strings.Contains(err.Error(), "super-secret-value") {
		t.Fatalf("secret list error = %v, must fail without echoing secret", err)
	}

	// Wrong shape (scalar instead of list) still names the wrong value.
	warnings = nil
	if err := os.WriteFile(path, []byte("strict:\n  list: 123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	_ = cfg.GetStringSlice("strict.list")
	if len(warnings) != 1 || !strings.Contains(warnings[0], "sets strict.list to 123, which is invalid:") {
		t.Fatalf("wrong-shape warning = %q, want scalar shape warning", warnings)
	}
}

func TestKnownClientAndClientKinds(t *testing.T) {
	want := []string{config.ClientDesktop, config.ClientWebapp, config.ClientTUI, config.ClientMobile, config.ClientCLI}
	got := config.ClientKinds()
	if !slices.Equal(got, want) {
		t.Fatalf("ClientKinds() = %v, want %v", got, want)
	}
	// Mutating the returned slice does not affect subsequent calls.
	got[0] = "changed"
	if again := config.ClientKinds(); !slices.Equal(again, want) {
		t.Fatalf("ClientKinds() after mutation = %v, want %v", again, want)
	}
	for _, kind := range want {
		if !config.KnownClient(kind) {
			t.Fatalf("KnownClient(%q) = false, want true", kind)
		}
	}
	for _, bad := range []string{"", "TUI", "web", "browser", " tui "} {
		if config.KnownClient(bad) {
			t.Fatalf("KnownClient(%q) = true, want false", bad)
		}
	}
}

func TestEffectiveClientsAndAppliesToClient(t *testing.T) {
	cfg, _ := setup(t)
	cfg.Register(config.Sections{
		{
			Key:     "app",
			Global:  true,
			Title:   "App",
			Clients: []string{config.ClientTUI},
			Settings: []config.Setting{
				{Key: "app.vim", Title: "Vim", Default: false},
			},
		},
		{
			Key:    "app.window",
			Parent: "app",
			Title:  "Behavior",
			Settings: []config.Setting{
				{Key: "app.window.timeout", Title: "Timeout", Default: 5},
				{Key: "app.window.copy", Title: "Copy", Default: false, Clients: []string{config.ClientTUI}},
			},
		},
		{
			Key:     "pair",
			Title:   "Pair",
			Clients: []string{config.ClientTUI, config.ClientCLI},
			Settings: []config.Setting{
				{Key: "pair.both", Title: "Both", Default: ""},
				{Key: "pair.only_tui", Title: "Only", Default: "", Clients: []string{config.ClientTUI}},
			},
		},
	})

	appSec, appVim, ok := cfg.Setting("app.vim")
	if !ok {
		t.Fatal("missing app.vim")
	}
	got := config.EffectiveClients(appSec, appVim)
	if !slices.Equal(got, []string{config.ClientTUI}) {
		t.Fatalf("EffectiveClients(app.vim) = %v, want [tui]", got)
	}
	got[0] = "mutated"
	if again := config.EffectiveClients(appSec, appVim); !slices.Equal(again, []string{config.ClientTUI}) {
		t.Fatalf("EffectiveClients mutated source slice: %v", again)
	}

	// Section.Clients never cascades from parent section app to child section app.window.
	winSec, winTimeout, ok := cfg.Setting("app.window.timeout")
	if !ok {
		t.Fatal("missing app.window.timeout")
	}
	if clients := config.EffectiveClients(winSec, winTimeout); clients != nil {
		t.Fatalf("EffectiveClients(app.window.timeout) = %v, want nil", clients)
	}
	_, winCopy, ok := cfg.Setting("app.window.copy")
	if !ok {
		t.Fatal("missing app.window.copy")
	}
	if clients := config.EffectiveClients(winSec, winCopy); !slices.Equal(clients, []string{config.ClientTUI}) {
		t.Fatalf("EffectiveClients(app.window.copy) = %v, want [tui]", clients)
	}

	pairSec, pairBoth, ok := cfg.Setting("pair.both")
	if !ok {
		t.Fatal("missing pair.both")
	}
	if clients := config.EffectiveClients(pairSec, pairBoth); !slices.Equal(clients, []string{config.ClientTUI, config.ClientCLI}) {
		t.Fatalf("EffectiveClients(pair.both) = %v, want [tui cli]", clients)
	}
	_, pairOnly, ok := cfg.Setting("pair.only_tui")
	if !ok {
		t.Fatal("missing pair.only_tui")
	}
	if clients := config.EffectiveClients(pairSec, pairOnly); !slices.Equal(clients, []string{config.ClientTUI}) {
		t.Fatalf("EffectiveClients(pair.only_tui) = %v, want [tui]", clients)
	}

	if !config.AppliesToClient(nil, config.ClientWebapp) || !config.AppliesToClient(nil, "") {
		t.Fatal("universal clients must apply to every client")
	}
	if !config.AppliesToClient([]string{config.ClientTUI}, "") {
		t.Fatal("empty client filter must match client-restricted settings")
	}
	if !config.AppliesToClient([]string{config.ClientTUI, config.ClientCLI}, config.ClientCLI) {
		t.Fatal("matching client was rejected")
	}
	if config.AppliesToClient([]string{config.ClientTUI}, config.ClientWebapp) {
		t.Fatal("non-matching client was accepted")
	}
}

func TestEffectiveScopeAndEffectiveSectionScope(t *testing.T) {
	cfg, _ := setup(t)
	cfg.Register(config.Sections{
		{
			Key:    "appearance",
			Global: true,
			Title:  "Appearance",
			Scope:  config.ScopeClient,
			Settings: []config.Setting{
				{Key: "appearance.mode", Title: "Mode", Default: "auto"},
				{Key: "appearance.server_flag", Title: "Server flag", Default: false, Scope: config.ScopeGlobal},
			},
		},
		{
			Key:     "app",
			Global:  true,
			Title:   "App",
			Clients: []string{config.ClientTUI},
			Settings: []config.Setting{
				{Key: "app.vim", Title: "Vim", Default: false},
			},
		},
		{
			Key:    "app.window",
			Parent: "app",
			Title:  "Behavior",
			Settings: []config.Setting{
				{Key: "app.window.timeout", Title: "Timeout", Default: 5},
				{Key: "app.window.copy", Title: "Copy", Default: false, Clients: []string{config.ClientTUI}},
			},
		},
		{
			Key:   "display",
			Title: "Display",
			Scope: config.ScopeClient,
			Settings: []config.Setting{
				{Key: "display.density", Title: "Density", Default: "normal"},
				{Key: "display.interim", Title: "Interim", Default: true, Scope: config.ScopeProfile},
			},
		},
		{
			Key:   "working",
			Title: "Working",
			Settings: []config.Setting{
				{Key: "working.interim", Title: "Interim", Default: true},
				{Key: "working.bell", Title: "Bell", Default: false, Clients: []string{config.ClientTUI}},
			},
		},
	})

	for key, want := range map[string]config.Scope{
		"appearance.mode":        config.ScopeClient,
		"appearance.server_flag": config.ScopeGlobal,
		"app.vim":                config.ScopeClient,
		"app.window.timeout":     config.ScopeGlobal,
		"app.window.copy":        config.ScopeClient,
		"display.density":        config.ScopeClient,
		"display.interim":        config.ScopeProfile,
		"working.interim":        config.ScopeProfile,
		"working.bell":           config.ScopeClient,
		"theme.style":            config.ScopeGlobal,
		"agent.model":            config.ScopeProfile,
	} {
		sec, set, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("missing setting %s", key)
		}
		if got := cfg.EffectiveScope(sec, set); got != want {
			t.Fatalf("EffectiveScope(%s) = %v, want %v", key, got, want)
		}
	}

	for key, want := range map[string]config.Scope{
		"appearance": config.ScopeClient,
		"app":        config.ScopeClient,
		"app.window": config.ScopeGlobal,
		"display":    config.ScopeClient,
		"working":    config.ScopeProfile,
		"theme":      config.ScopeGlobal,
		"agent":      config.ScopeProfile,
	} {
		sec, ok := cfg.Section(key)
		if !ok {
			t.Fatalf("missing section %s", key)
		}
		if got := cfg.EffectiveSectionScope(sec); got != want {
			t.Fatalf("EffectiveSectionScope(%s) = %v, want %v", key, got, want)
		}
	}

	// Scope.String returns canonical names.
	if config.ScopeUnset.String() != "" || config.ScopeProfile.String() != "profile" ||
		config.ScopeGlobal.String() != "global" || config.ScopeClient.String() != "client" {
		t.Fatal("unexpected Scope.String() output")
	}

	// Nil receiver falls back to section.Global without panicking.
	var nilCfg *config.Config
	if got := nilCfg.EffectiveSectionScope(config.Section{Key: "g", Global: true}); got != config.ScopeGlobal {
		t.Fatalf("nil EffectiveSectionScope(global) = %v, want ScopeGlobal", got)
	}
	if got := nilCfg.EffectiveScope(config.Section{Key: "p"}, config.Setting{Key: "p.x"}); got != config.ScopeProfile {
		t.Fatalf("nil EffectiveScope(profile) = %v, want ScopeProfile", got)
	}
}

func TestEffectiveDomain(t *testing.T) {
	if got := config.EffectiveDomain(config.Section{}, config.Setting{}); got != nil {
		t.Fatalf("EffectiveDomain(empty) = %#v, want nil", got)
	}
	if got := (*config.Domain)(nil).Clone(); got != nil {
		t.Fatalf("nil Domain.Clone() = %#v, want nil", got)
	}

	secDomain := &config.Domain{
		Domain:   "providers",
		Service:  "icebath.provider.v1.ProviderService",
		RPCs:     []string{"List"},
		Resource: "vendor-a/work",
		Label:    "Providers",
	}
	sec := config.Section{Key: "providers.vendor-a", Domain: secDomain}

	// Setting without Domain inherits a deep copy from Section.Domain.
	inherited := config.EffectiveDomain(sec, config.Setting{Key: "providers.vendor-a.title"})
	if inherited == nil || inherited.Domain != "providers" || inherited.Resource != "vendor-a/work" ||
		!slices.Equal(inherited.RPCs, []string{"List"}) {
		t.Fatalf("inherited domain = %#v", inherited)
	}
	inherited.RPCs[0] = "Mutated"
	if secDomain.RPCs[0] != "List" {
		t.Fatal("mutating inherited Domain.RPCs altered source section domain")
	}

	// Setting with only its own Domain returns a cloned copy.
	setOnly := &config.Domain{Domain: "vault", Service: "icebath.vault.v1.VaultService", RPCs: []string{"List", "MoveKey"}, Label: "Vault"}
	gotOnly := config.EffectiveDomain(config.Section{Key: "vault"}, config.Setting{Key: "vault.key_storage", Domain: setOnly})
	if gotOnly == nil || gotOnly.Domain != "vault" || !slices.Equal(gotOnly.RPCs, []string{"List", "MoveKey"}) {
		t.Fatalf("setting-only domain = %#v", gotOnly)
	}
	gotOnly.RPCs[0] = "Changed"
	if setOnly.RPCs[0] != "List" {
		t.Fatal("mutating returned setting Domain.RPCs altered source")
	}

	// Same-domain setting inherits missing section Resource and Label while overriding RPCs.
	merged := config.EffectiveDomain(sec, config.Setting{
		Key: "providers.vendor-a.api_key",
		Domain: &config.Domain{
			Domain: "providers",
			RPCs:   []string{"List", "Connect"},
		},
	})
	if merged == nil || merged.Domain != "providers" || merged.Service != "icebath.provider.v1.ProviderService" ||
		merged.Resource != "vendor-a/work" || merged.Label != "Providers" ||
		!slices.Equal(merged.RPCs, []string{"List", "Connect"}) {
		t.Fatalf("merged domain = %#v", merged)
	}

	// Setting declaring a different Domain replaces Section.Domain completely without leaking section fields.
	replaced := config.EffectiveDomain(sec, config.Setting{
		Key: "providers.vendor-a.other",
		Domain: &config.Domain{
			Domain:  "models",
			Service: "icebath.provider.v1.ProviderService",
			RPCs:    []string{"Limits"},
			Label:   "Models",
		},
	})
	if replaced == nil || replaced.Domain != "models" || replaced.Resource != "" ||
		!slices.Equal(replaced.RPCs, []string{"Limits"}) || replaced.Label != "Models" {
		t.Fatalf("replaced domain = %#v", replaced)
	}
}

func TestClientAndScopeValidation(t *testing.T) {
	for name, sections := range map[string]config.Sections{
		"unknown section client": {
			{Key: "bad", Title: "Bad", Clients: []string{"unknown"}},
		},
		"duplicate section client": {
			{Key: "bad", Title: "Bad", Clients: []string{config.ClientTUI, config.ClientTUI}},
		},
		"unknown setting client": {
			{Key: "bad", Title: "Bad", Settings: []config.Setting{{Key: "bad.a", Title: "A", Default: "", Clients: []string{"other"}}}},
		},
		"duplicate setting client": {
			{Key: "bad", Title: "Bad", Settings: []config.Setting{{Key: "bad.a", Title: "A", Default: "", Clients: []string{config.ClientCLI, config.ClientCLI}}}},
		},
		"setting client outside section": {
			{Key: "bad", Title: "Bad", Clients: []string{config.ClientTUI}, Settings: []config.Setting{
				{Key: "bad.a", Title: "A", Default: "", Clients: []string{config.ClientWebapp}},
			}},
		},
		"entry field client outside setting": {
			{Key: "bad", Title: "Bad", Settings: []config.Setting{
				{Key: "bad.t", Title: "T", Default: map[string]any{}, Clients: []string{config.ClientTUI}, Entry: &config.Entry{
					Noun:   "item",
					Fields: []config.Setting{{Key: "x", Title: "X", Default: "", Clients: []string{config.ClientCLI}}},
				}},
			}},
		},
		"scope global on profile section": {
			{Key: "bad", Title: "Bad", Scope: config.ScopeGlobal},
		},
		"scope profile on global section": {
			{Key: "bad", Title: "Bad", Global: true, Scope: config.ScopeProfile},
		},
		"scope global on profile setting": {
			{Key: "bad", Title: "Bad", Settings: []config.Setting{{Key: "bad.a", Title: "A", Default: "", Scope: config.ScopeGlobal}}},
		},
		"scope profile on global setting": {
			{Key: "bad", Title: "Bad", Global: true, Settings: []config.Setting{{Key: "bad.a", Title: "A", Default: "", Scope: config.ScopeProfile}}},
		},
		"scope profile on child of global section": {
			{Key: "top", Title: "Top", Global: true},
			{Key: "top.child", Parent: "top", Title: "Child", Scope: config.ScopeProfile},
		},
		"invalid section scope": {
			{Key: "bad", Title: "Bad", Scope: config.Scope(99)},
		},
		"invalid setting scope": {
			{Key: "bad", Title: "Bad", Settings: []config.Setting{{Key: "bad.a", Title: "A", Default: "", Scope: config.Scope(-1)}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := setup(t)
			defer func() {
				if recover() == nil {
					t.Fatal("expected Register to panic")
				}
			}()
			cfg.Register(sections)
		})
	}

	// Valid combinations succeed without panicking.
	cfg, _ := setup(t)
	cfg.Register(config.Sections{
		{Key: "top", Title: "Top", Global: true, Scope: config.ScopeClient},
		{Key: "top.child", Parent: "top", Title: "Child", Settings: []config.Setting{
			{Key: "top.child.timeout", Title: "Timeout", Default: 1, Scope: config.ScopeGlobal},
		}},
		{Key: "local", Title: "Local", Scope: config.ScopeClient, Clients: []string{config.ClientTUI, config.ClientCLI}, Settings: []config.Setting{
			{Key: "local.tui_only", Title: "Only", Default: false, Clients: []string{config.ClientTUI}},
		}},
	})
}

func TestCheckFollowsShownWhenClientSuperset(t *testing.T) {
	t.Run("valid supersets", func(t *testing.T) {
		cfg, _ := setup(t)
		cfg.Register(config.Sections{
			{
				Key:   "valid",
				Title: "Valid",
				Settings: []config.Setting{
					{Key: "valid.all", Title: "All", Default: "on"},
					{Key: "valid.sub_tui", Title: "Sub", Default: "", Clients: []string{config.ClientTUI},
						ShownWhen: &config.When{Key: "valid.all", Is: []string{"on"}}},
					{Key: "valid.pair", Title: "Pair", Default: "on", Clients: []string{config.ClientTUI, config.ClientCLI}},
					{Key: "valid.sub_pair", Title: "Sub pair", Default: "", Clients: []string{config.ClientTUI},
						ShownWhen: &config.When{Key: "valid.pair", Is: []string{"on"}}},
				},
			},
		})
		if err := cfg.CheckFollows(); err != nil {
			t.Fatalf("CheckFollows() = %v, want nil", err)
		}
	})

	for name, settings := range map[string][]config.Setting{
		"universal depends on client-scoped": {
			{Key: "bad.ctrl", Title: "Ctrl", Default: "on", Clients: []string{config.ClientTUI}},
			{Key: "bad.dep", Title: "Dep", Default: "", ShownWhen: &config.When{Key: "bad.ctrl", Is: []string{"on"}}},
		},
		"disjoint client sets": {
			{Key: "bad.ctrl", Title: "Ctrl", Default: "on", Clients: []string{config.ClientTUI}},
			{Key: "bad.dep", Title: "Dep", Default: "", Clients: []string{config.ClientWebapp},
				ShownWhen: &config.When{Key: "bad.ctrl", Is: []string{"on"}}},
		},
		"partial overlap missing cli": {
			{Key: "bad.ctrl", Title: "Ctrl", Default: "on", Clients: []string{config.ClientTUI}},
			{Key: "bad.dep", Title: "Dep", Default: "", Clients: []string{config.ClientTUI, config.ClientCLI},
				ShownWhen: &config.When{Key: "bad.ctrl", Is: []string{"on"}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := setup(t)
			cfg.Register(config.Sections{{Key: "bad", Title: "Bad", Settings: settings}})
			if err := cfg.CheckFollows(); err == nil {
				t.Fatal("CheckFollows() = nil, want client superset error")
			}
		})
	}
}

func TestExampleAnnotatesClientScopedSettings(t *testing.T) {
	cfg, _ := setup(t)
	cfg.Register(config.Sections{
		{
			Key:     "ui",
			Global:  true,
			Title:   "UI",
			Clients: []string{config.ClientTUI},
			Settings: []config.Setting{
				{Key: "ui.vim", Title: "Vim mode", About: "Use modal editing.", Default: false},
			},
		},
		{
			Key:   "mixed",
			Title: "Mixed",
			Settings: []config.Setting{
				{Key: "mixed.all", Title: "Everywhere", About: "Applies everywhere.", Default: "ok"},
				{Key: "mixed.term", Title: "Terminal", About: "Terminal setting.", Default: true, Clients: []string{config.ClientTUI, config.ClientCLI}},
			},
		},
	})

	globalOut, err := cfg.Example(true)
	if err != nil {
		t.Fatalf("Example(true): %v", err)
	}
	if !strings.Contains(string(globalOut), "# Applies to: tui.\n") {
		t.Fatalf("global example missing tui annotation:\n%s", globalOut)
	}

	profileOut, err := cfg.Example(false)
	if err != nil {
		t.Fatalf("Example(false): %v", err)
	}
	profileText := string(profileOut)
	if !strings.Contains(profileText, "Language, time zone, and input preferences") {
		t.Fatalf("profile example missing updated general section About:\n%s", profileText)
	}
	if !strings.Contains(profileText, "# Applies to: tui, cli.\n") {
		t.Fatalf("profile example missing tui, cli annotation:\n%s", profileText)
	}
	if strings.Count(profileText, "# Applies to:") != 1 {
		t.Fatalf("universal settings unexpectedly received Applies to annotation:\n%s", profileText)
	}
}

func TestSplitPicksSeparatesKindFromParameter(t *testing.T) {
	for picks, want := range map[string][2]string{
		"":                           {"", ""},
		"   ":                        {"", ""},
		"model":                      {"model", ""},
		" model : vendor-a,vendor-b": {"model", "vendor-a,vendor-b"},
		"chat:app-a:room":            {"chat", "app-a:room"},
		":only-param":                {"", "only-param"},
	} {
		if kind, param := config.SplitPicks(picks); kind != want[0] || param != want[1] {
			t.Errorf("SplitPicks(%q) = %q, %q, want %q, %q", picks, kind, param, want[0], want[1])
		}
	}
}

func TestDeclaredListsOptionsBeforeNames(t *testing.T) {
	cfg, _ := setup(t)
	names := func(*config.Config) []config.Option {
		return []config.Option{{Value: "UTC", Title: "UTC", About: "UTC+00:00"}}
	}
	if listed, restricted := (config.Setting{Key: "demo.plain", Default: ""}).Declared(cfg); len(listed) != 0 || restricted {
		t.Fatalf("Declared(plain) = %+v, %v, want nothing and unrestricted", listed, restricted)
	}
	listed, restricted := config.Setting{Key: "demo.zone", Default: "", NamesOf: names}.Declared(cfg)
	if restricted || len(listed) != 1 || listed[0] != (config.PickerOption{Value: "UTC", Title: "UTC", About: "UTC+00:00"}) {
		t.Fatalf("Declared(names) = %+v, %v, want the one name and unrestricted", listed, restricted)
	}
	listed, restricted = config.Setting{Key: "demo.mode", Default: "dark", NamesOf: names, Options: config.Options(
		config.Option{Value: "auto", Title: "Auto", About: "Follow system"},
		config.Option{Value: "dark", Title: "Dark"},
	)}.Declared(cfg)
	if !restricted || len(listed) != 2 || listed[0].Value != "auto" || listed[0].About != "Follow system" || listed[1].Value != "dark" {
		t.Fatalf("Declared(options and names) = %+v, %v, want the two options and restricted", listed, restricted)
	}
}

// A number setting whose default has a fraction takes YAML's .nan and .inf neither when it is written nor when it is read back, as no
// text parses to them; only an Unlimited setting reads .inf as no limit, as it reads "infinity".
func TestNumbersThatAreNotFiniteAreNotTaken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	timeout := config.Setting{Key: "rate", Title: "Timeout", Default: 0.0, Empty: true, Least: config.Num(1), Counts: "seconds"}
	cfg.Register(config.Sections{{Key: "rate", Title: "Rate", Settings: []config.Setting{
		{Key: "rate.temperature", Title: "Temperature", Default: 0.3, Least: config.Num(0), Most: config.Num(2)},
		{Key: "rate.threshold", Title: "Threshold", Default: -1.0, Most: config.Num(0)},
		{Key: "rate.budget", Title: "Budget", Default: 0.0, Empty: true, Unlimited: true},
		{Key: "rate.turns", Title: "Turns", Default: 0, Empty: true, Unlimited: true},
		{Key: "rate.models", Title: "Models", Default: map[string]any{}, Entry: &config.Entry{Noun: "model", Fields: []config.Setting{
			func() config.Setting { field := timeout; field.Key = "timeout"; return field }(),
		}}},
	}}})
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("rate:\n  temperature: .nan\n  threshold: -.inf\n  budget: .inf\n  turns: .inf\n"+
		"  models:\n    fast:\n      timeout: .inf\n    slow:\n      timeout: .nan\n    sure:\n      timeout: 1.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		for _, key := range []string{"rate.temperature", "rate.threshold"} {
			_, setting, _ := cfg.Setting(key)
			if got, err := setting.Check(value); err == nil {
				t.Errorf("%s Check(%v) = %v, want an error", key, value, got)
			}
		}
		if got, err := timeout.Check(value); err == nil {
			t.Errorf("table field Check(%v) = %v, want an error", value, got)
		}
	}
	if got, want := cfg.Get("rate.temperature"), 0.3; got != want {
		t.Errorf("rate.temperature read from .nan = %v, want the default %v", got, want)
	}
	if got, want := cfg.Get("rate.threshold"), -1.0; got != want {
		t.Errorf("rate.threshold read from -.inf = %v, want the default %v", got, want)
	}
	if !cfg.Invalid(config.Setting{Key: "rate.temperature", Title: "Temperature", Default: 0.3, Least: config.Num(0), Most: config.Num(2)}) {
		t.Error("rate.temperature holding .nan is not reported invalid")
	}
	// Infinity on an Unlimited setting is no limit, the zero such a setting stores for it.
	_, budget, _ := cfg.Setting("rate.budget")
	if got, err := budget.Check(math.Inf(1)); err != nil || got != 0.0 {
		t.Errorf("rate.budget Check(+Inf) = %v, %v, want 0 and no error", got, err)
	}
	if got := cfg.Get("rate.budget"); got != 0.0 {
		t.Errorf("rate.budget read from .inf = %v, want 0", got)
	}
	if got := cfg.Get("rate.turns"); got != 0 {
		t.Errorf("rate.turns read from .inf = %v, want 0", got)
	}
	if said := budget.Say(cfg.Written("rate.budget")); said != "Unlimited" {
		t.Errorf("rate.budget holding .inf says %q, want Unlimited", said)
	}
	// A field of a table entry falls back to its default the same way, and a fraction stays.
	models, _ := cfg.Get("rate.models").(map[string]any)
	for name, want := range map[string]any{"fast": 0.0, "slow": 0.0, "sure": 1.5} {
		if got := config.Dig(models, name+".timeout"); got != want {
			t.Errorf("rate.models.%s.timeout = %v, want %v", name, got, want)
		}
	}
}

// A setting that Respells writes a value or list item that matches one of its names but for case as that name and any other as typed;
// a setting with names that does not keeps every value as typed.
func TestRespellsWritesANameAsListed(t *testing.T) {
	names := func() []config.Option { return []config.Option{{Value: "read_file"}, {Value: "Mixed_Case"}} }
	respelled := config.Setting{Key: "demo.off", Title: "Off", Default: []string{}, Names: names, Respells: true}
	kept := config.Setting{Key: "demo.kept", Title: "Kept", Default: []string{}, Names: names}
	one := config.Setting{Key: "demo.one", Title: "One", Default: "", Names: names, Respells: true}
	if got, err := respelled.Check([]any{"READ_FILE", " mixed_case ", "Read_File", "away_tool"}); err != nil ||
		!slices.Equal(got.([]string), []string{"read_file", "Mixed_Case", "away_tool"}) {
		t.Errorf("Respells list Check = %v, %v, want [read_file Mixed_Case away_tool]", got, err)
	}
	if got, err := kept.Check([]any{"READ_FILE", "away_tool"}); err != nil || !slices.Equal(got.([]string), []string{"READ_FILE", "away_tool"}) {
		t.Errorf("names list Check = %v, %v, want [READ_FILE away_tool]", got, err)
	}
	if got, err := one.Check("mixed_CASE"); err != nil || got != "Mixed_Case" {
		t.Errorf("Respells text Check = %v, %v, want Mixed_Case", got, err)
	}
	if got, err := one.Check("other"); err != nil || got != "other" {
		t.Errorf("Respells text Check(other) = %v, %v, want other", got, err)
	}
}

// An Unlimited duration reads YAML's .inf as no limit, as it reads "inf", -.inf and an Unlimited number's .inf, and not as its default;
// a duration that is not Unlimited takes neither .inf nor .nan.
func TestDurationsReadInfinityAsNoLimitOnlyWhenUnlimited(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "wait", Title: "Wait", Settings: []config.Setting{
		{Key: "wait.silence", Title: "Silence", Default: 10 * time.Minute, Empty: true, Unlimited: true, Min: config.Bound(time.Second)},
		{Key: "wait.idle", Title: "Idle", Default: 10 * time.Minute, Empty: true, Unlimited: true, Min: config.Bound(time.Second)},
		{Key: "wait.spoken", Title: "Spoken", Default: 10 * time.Minute, Empty: true, Unlimited: true, Min: config.Bound(time.Second)},
		{Key: "wait.grace", Title: "Grace", Default: 5 * time.Second},
		{Key: "wait.pause", Title: "Pause", Default: 5 * time.Second},
	}}})
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("wait:\n  silence: .inf\n  idle: -.inf\n  spoken: inf\n  grace: .inf\n  pause: .nan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"wait.silence", "wait.idle", "wait.spoken"} {
		if got := cfg.GetDuration(key); got != 0 {
			t.Errorf("%s = %v, want 0, no limit", key, got)
		}
		_, setting, _ := cfg.Setting(key)
		if cfg.Invalid(setting) {
			t.Errorf("%s is reported invalid", key)
		}
		if said := setting.Say(cfg.Written(key)); said != "Unlimited" {
			t.Errorf("%s says %q, want Unlimited", key, said)
		}
	}
	_, silence, _ := cfg.Setting("wait.silence")
	if got, err := silence.Check(math.Inf(1)); err != nil || got != 0 {
		t.Errorf("wait.silence Check(+Inf) = %v, %v, want 0 and no error", got, err)
	}
	for _, key := range []string{"wait.grace", "wait.pause"} {
		if got := cfg.GetDuration(key); got != 5*time.Second {
			t.Errorf("%s = %v, want the default 5s", key, got)
		}
		_, setting, _ := cfg.Setting(key)
		if !cfg.Invalid(setting) {
			t.Errorf("%s holding a number that is not finite is not reported invalid", key)
		}
		for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			if got, err := setting.Check(value); err == nil {
				t.Errorf("%s Check(%v) = %v, want an error", key, value, got)
			}
		}
	}
}
