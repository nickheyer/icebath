package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	acpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/acpagent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

func TestAProgramOfThePersonsChoiceIsAProvider(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	Register(&providers.Registry)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	spec, ok := providers.Spec("acp-agent")
	if !ok || spec.Name != acpconfig.Name || spec.Mode != provider.ModeACP {
		t.Fatalf("spec = %+v, ok = %v", spec, ok)
	}
	// Verify launch returns empty until Command is configured, then expands ~ and passes arguments.
	added, err := providers.Add(settings, acpconfig.Name, "agent-a", "Agent A", "")
	if err != nil {
		t.Fatal(err)
	}
	none := func(string) (string, bool) { return "", false }
	if command, args, err := added.Launch(none); err != nil || command != "" || len(args) != 0 {
		t.Errorf("unconfigured Launch() = (%q, %q, %v), want empty", command, args, err)
	}
	if err := added.Settings.Set(providerconfig.Command, " ~/bin/agent-a "); err != nil {
		t.Fatal(err)
	}
	if err := added.Settings.Set(providerconfig.Args, []string{"--acp", "--name", "my agent"}); err != nil {
		t.Fatal(err)
	}
	instance, ok := providers.Instance(settings, "agent-a")
	if !ok || instance.Label() != "Agent A" {
		t.Fatalf("instance = %+v, ok = %v", instance, ok)
	}
	command, args, err := instance.Launch(none)
	if err != nil || command != filepath.Join(dir, "bin", "agent-a") || strings.Join(args, "|") != "--acp|--name|my agent" {
		t.Errorf("Launch() = (%q, %q, %v)", command, args, err)
	}
}
