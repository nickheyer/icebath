package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func TestTrustAddsFoldersAndKeepsWhatTheListHolds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("WORK", "/srv/work")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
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
	text := "tools:\n  trusted_workspaces:\n    # where the work is\n    - ${WORK}\n    - /opt/code\nother:\n  kept: 1\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	// Written once as icebath writes it, so a write after it changes only what it writes
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	before := read()
	// Folders the list trusts already, one of them as its variable reads, add nothing
	if err := Trust(cfg, "/srv/work", " /opt/code ", ""); err != nil {
		t.Fatal(err)
	}
	if after := read(); after != before {
		t.Fatalf("trusting folders the list holds already wrote the file:\n%s\nrather than\n%s", after, before)
	}
	if err := Trust(cfg, "/home/me/new", "/home/me/new"); err != nil {
		t.Fatal(err)
	}
	var last string
	for line := range strings.SplitSeq(before, "\n") {
		if strings.HasSuffix(line, "- /opt/code") {
			last = line
		}
	}
	if last == "" {
		t.Fatalf("the file does not list /opt/code:\n%s", before)
	}
	want := strings.Replace(before, last+"\n", last+"\n"+strings.Replace(last, "/opt/code", "/home/me/new", 1)+"\n", 1)
	if after := read(); after != want {
		t.Fatalf("after trusting a new folder the file reads\n%s\nrather than\n%s", after, want)
	}
	folders, ok := TrustedFolders(cfg)
	if want := []string{"/srv/work", "/opt/code", "/home/me/new"}; !ok || !reflect.DeepEqual(folders, want) {
		t.Errorf("the trusted folders read %q, want %q", folders, want)
	}
}
