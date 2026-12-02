package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	acpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/acpagent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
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
	if !ok || spec.Name != acpconfig.Name || spec.Mode != provider.ModeACP || spec.AuthType != provider.AuthTypeExternalProcess {
		t.Fatalf("the kind is %+v, %v", spec, ok)
	}
	// A provider of the kind runs nothing until the person says what, then the program and the arguments they gave
	added, err := providers.Add(settings, acpconfig.Name, "gemini", "Gemini CLI", "")
	if err != nil {
		t.Fatal(err)
	}
	none := func(string) (string, bool) { return "", false }
	if command, args, err := added.Launch(none); err != nil || command != "" || len(args) != 0 {
		t.Errorf("a provider nobody gave a program runs %q %q, %v", command, args, err)
	}
	if err := added.Settings.Set(providerconfig.Command, " ~/bin/gemini "); err != nil {
		t.Fatal(err)
	}
	if err := added.Settings.Set(providerconfig.Args, []string{"--experimental-acp", "--name", "my agent"}); err != nil {
		t.Fatal(err)
	}
	instance, ok := providers.Instance(settings, "gemini")
	if !ok || instance.Label() != "Gemini CLI" {
		t.Fatalf("the provider is %+v, %v", instance, ok)
	}
	command, args, err := instance.Launch(none)
	if err != nil || command != filepath.Join(dir, "bin", "gemini") || strings.Join(args, "|") != "--experimental-acp|--name|my agent" {
		t.Errorf("the provider runs %q %q, %v", command, args, err)
	}
}
