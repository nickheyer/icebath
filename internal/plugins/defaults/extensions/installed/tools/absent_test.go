package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

func stocked(t *testing.T) (*extensions.Extensions, *config.Config, func(name, manifest string)) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	hk := hooks.New(cfg)
	tm := terminal.New(cfg, hk)
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	host.Register(extensions.Parts{Take: []extensions.Kind{
		{Noun: "tool", Spec: &protocolv1.Tool{}, Project: true},
		{Noun: "chat app", Spec: &protocolv1.ChatApp{}, Grant: "chats"},
	}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		tm.Close()
		cfg.Close()
	})
	install := func(name, manifest string) {
		folder := filepath.Join(extensions.Folder(cfg), name)
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, extensions.ManifestFile), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return host, cfg, install
}

// TestAbsentWhileAnExtensionWithCodeIsStopped verifies that stopped code extensions (and unreadable manifests) preserve unknown tool,
// toolset, and granted chat-app place names, whereas asset-only extensions or profiles with no extensions do not.
func TestAbsentWhileAnExtensionWithCodeIsStopped(t *testing.T) {
	host, cfg, install := stocked(t)
	shelf := &toolset{host: host, profiles: map[string]bool{}}
	if _, ok := any(shelf).(tools.Absentee); !ok {
		t.Fatal("toolset is no tools.Absentee, so the tools host never asks it which names are absent")
	}
	if _, ok := any(shelf).(tools.PlaceAbsentee); !ok {
		t.Fatal("toolset is no tools.PlaceAbsentee, so the tools host never asks it which places are absent")
	}

	if shelf.Absent(cfg, "sample_tool", true) || shelf.PlaceAbsent(cfg, "sample_chat") {
		t.Error("Absent or PlaceAbsent with no extension installed = true, want false")
	}
	if sets, unnamed := shelf.Asleep(cfg); len(sets) > 0 || unnamed {
		t.Errorf("Asleep with no extension installed = %v, %t, want nothing", sets, unnamed)
	}

	// An extension with no code brings no dynamic tools or chat apps.
	install("assets-a", "name: assets-a\ntitle: Assets A\nversion: 1.0.0\nskills: [skills]\n")
	if shelf.Absent(cfg, "sample_tool", true) || shelf.PlaceAbsent(cfg, "sample_chat") {
		t.Error("Absent or PlaceAbsent with only an asset extension = true, want false")
	}

	// A stopped code extension without chats grant preserves tools/toolsets, not chat places.
	install("tools-only", "name: tools-only\ntitle: Tools Only\nversion: 1.0.0\nruntime: program\nentry: [run-tools]\n")
	if !shelf.Absent(cfg, " sample_tool ", false) || !shelf.Absent(cfg, "sample-set", true) {
		t.Error("Absent with stopped code extension = false, want true")
	}
	if _, unnamed := shelf.Asleep(cfg); !unnamed {
		t.Error("Asleep with stopped code extension = false, want unnamed=true")
	}
	if shelf.PlaceAbsent(cfg, "sample_chat") {
		t.Error("PlaceAbsent with stopped code extension lacking chats grant = true, want false")
	}
	if shelf.Absent(cfg, "   ", true) || shelf.PlaceAbsent(cfg, "   ") {
		t.Error("blank name reported absent")
	}

	// Adding a stopped profile extension granted chats also preserves unknown chat-app places.
	install("sample-a", "name: sample-a\ntitle: Sample A\nversion: 1.0.0\nruntime: program\nentry: [run-sample]\ngrants:\n  kinds: [chats]\n")
	if !shelf.PlaceAbsent(cfg, "sample_chat") {
		t.Error("PlaceAbsent with stopped profile extension granted chats = false, want true")
	}
}
