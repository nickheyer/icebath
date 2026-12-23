package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// TestShownHoldsNoPassword verifies that the text ConfigService hands a client to show (List and Get), which the settings screen and
// the command line's settings listing print, says a value as /settings does: an address without its password or fragment and with its
// query, the value of a parameter that names a credential masked, a list of addresses item by item, a command without the password of
// the address inside it, and a pattern as written. Value keeps the written text a client edits.
func TestShownHoldsNoPassword(t *testing.T) {
	const key = "pw-7731-secret"
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "net", Title: "Net", Settings: []config.Setting{
		{Key: "net.endpoint", Title: "Endpoint", Default: ""},
		{Key: "net.address", Title: "Address", Default: ""},
		{Key: "net.mirrors", Title: "Mirrors", Default: []string{}},
		{Key: "net.command", Title: "Command", Default: ""},
		{Key: "net.pattern", Title: "Pattern", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	written := "net:\n" +
		"  endpoint: https://svc.example.test/openai?api-version=2024-10-21&api-key=" + key + "\n" +
		"  address: https://person:" + key + "@svc.example.test/v1?token=" + key + "\n" +
		"  mirrors:\n    - https://svc.example.test/a\n    - http://person:" + key + "@mirror.example.test:8080/b#" + key + "\n" +
		"  command: 'curl http://person:" + key + "@svc.example.test/x'\n" +
		"  pattern: '^https://(www\\.)?svc\\.example\\.test/.*$'\n"
	if err := os.WriteFile(path, []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &service{config: cfg, providers: &provider.Registry{}}
	ctx := context.Background()
	listed, err := s.List(ctx, &configv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]*configv1.Setting{}
	for _, setting := range listed.GetSettings() {
		settings[setting.GetKey()] = setting
	}
	want := map[string]string{
		"net.endpoint": "https://svc.example.test/openai?api-version=2024-10-21&api-key=***",
		"net.address":  "https://svc.example.test/v1?token=***",
		"net.mirrors":  "https://svc.example.test/a, http://mirror.example.test:8080/b",
		"net.command":  "curl http://***:***@svc.example.test/x",
		"net.pattern":  `^https://(www\.)?svc\.example\.test/.*$`,
	}
	for name, shown := range want {
		setting := settings[name]
		if setting == nil {
			t.Fatalf("List has no %s", name)
		}
		if setting.GetShown() != shown || strings.Contains(setting.GetShown(), key) {
			t.Errorf("List %s Shown = %q, want %q", name, setting.GetShown(), shown)
		}
		got, err := s.Get(ctx, &configv1.GetRequest{Key: name})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetSetting().GetShown() != shown {
			t.Errorf("Get %s Shown = %q, want %q", name, got.GetSetting().GetShown(), shown)
		}
	}
	// The editor's value is the text as written, password and all, for the person who edits it.
	if value := settings["net.address"].GetValue(); !strings.Contains(value, key) {
		t.Errorf("net.address Value = %q, want the written text", value)
	}
}

// noApps lists no chat app.
type noApps struct{}

func (noApps) Apps(*config.Config, func(string, bool)) {}

// TestShownOfAFieldAndASkillValueHoldsNoPassword verifies the two other texts ConfigService says a value in: the shown of an entry
// field that follows a setting, which holds that setting's value as a person wrote it, and the value of a skill's setting that Show
// lists for config show. Each says an address without its password and with its query but the value of a parameter that names a
// credential.
func TestShownOfAFieldAndASkillValueHoldsNoPassword(t *testing.T) {
	const key = "pw-8812-secret"
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{
		{Key: "net", Title: "Net", Settings: []config.Setting{
			{Key: "net.address", Title: "Address", Default: ""},
			{Key: "net.routes", Title: "Routes", Default: map[string]any{}, Entry: &config.Entry{Noun: "route", Fields: []config.Setting{
				{Key: "address", Title: "Address", Default: "", Follows: "net.address", Empty: true},
			}}},
		}},
		{Key: skillsconfig.Key, Title: "Skills"},
		{Key: skillsconfig.Values, Parent: skillsconfig.Key, Title: "Skill options", Settings: []config.Setting{
			{Key: skillsconfig.Values + ".demo_endpoint", Title: "Endpoint", Default: "", Skill: "demo"},
		}},
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	address := "https://person:" + key + "@svc.example.test/v1?format=json&token=" + key
	const said = "https://svc.example.test/v1?format=json&token=***"
	if err := cfg.Set("net.address", address); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(skillsconfig.Values+".demo_endpoint", address); err != nil {
		t.Fatal(err)
	}
	s := &service{config: cfg, providers: &provider.Registry{}, apps: noApps{}}
	ctx := context.Background()
	got, err := s.Get(ctx, &configv1.GetRequest{Key: "net.routes"})
	if err != nil {
		t.Fatal(err)
	}
	fields := got.GetSetting().GetEntry().GetFields()
	if len(fields) != 1 || fields[0].GetShown() != said {
		t.Errorf("net.routes field shown = %v, want %q", fields, said)
	}
	shown, err := s.Show(ctx, &configv1.ShowRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var skill *configv1.Shown
	for _, one := range shown.GetSkills() {
		if one.GetOwner() == "demo" {
			skill = one
		}
	}
	if skill == nil || skill.GetValue() != said || !skill.GetSet() {
		t.Errorf("Show skill value = %v, want %q", skill, said)
	}
}
