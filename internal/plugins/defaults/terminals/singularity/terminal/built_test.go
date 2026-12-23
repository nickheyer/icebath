//go:build !windows

package terminal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	singularityconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// stubBuild is an apptainer stand-in for "build [--fakeroot] <target> <source>": it writes half an image to target, records the source
// in $MARKS/source, tells the test so through $MARKS/started, waits for $MARKS/go, writes the rest and exits with $CODE.
const stubBuild = `#!/bin/sh
shift
[ "$1" = "--fakeroot" ] && shift
printf 'half' > "$1"
printf '%s' "$2" > "$MARKS/source"
: > "$MARKS/started"
while [ ! -e "$MARKS/go" ]; do sleep 0.01; done
printf ' whole' >> "$1"
exit "${CODE:-0}"
`

// building sets up a profile whose SIF cache is a folder of its own and an apptainer stand-in that exits with code, and returns the
// registrant, the profile, the stand-in, the cache and the folder of the stand-in's marks.
func building(t *testing.T, code string) (*registrant, *config.Config, apptainer, string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: terminalconfig.Key, Title: "Sandbox"}})
	singularityconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	cache, marks := filepath.Join(dir, "cache"), filepath.Join(dir, "marks")
	if err := cfg.Set(singularityconfig.CacheDir, cache); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(marks, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "apptainer")
	if err := os.WriteFile(exe, []byte(stubBuild), 0o700); err != nil {
		t.Fatal(err)
	}
	return &registrant{}, cfg, apptainer{exe: exe, env: map[string]string{"PATH": os.Getenv("PATH"), "MARKS": marks, "CODE": code}}, cache,
		marks
}

// waitFor waits for the stand-in to mark name, failing the test if it ends first.
func waitFor(t *testing.T, marks, name string, ended <-chan struct{}) {
	t.Helper()
	for !fsx.Exists(filepath.Join(marks, name)) {
		select {
		case <-ended:
			t.Fatalf("the build ended before it marked %s", name)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Verify an image being built is never at the path sandboxes start from until it is whole, so a sandbox starting meanwhile, here or
// in another icebath, builds or waits instead of starting from half an image, and that the finished image lands there whole.
func TestAnImageIsAtItsPathOnlyOnceWhole(t *testing.T) {
	r, cfg, app, cache, marks := building(t, "0")
	const image = "docker://registry.example/app:1"
	target := builtFrom(cache, image)
	got, ended := "", make(chan struct{})
	go func() {
		defer close(ended)
		got, _ = r.sif(context.Background(), cfg, image, image, app, func(string) {})
	}()
	waitFor(t, marks, "started", ended)
	if fsx.Exists(target) {
		data, _ := os.ReadFile(target)
		t.Errorf("while the image is built, %s already holds %q for a sandbox to start from", target, data)
	}
	if err := os.WriteFile(filepath.Join(marks, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-ended
	if data, err := os.ReadFile(target); got != target || err != nil || string(data) != "half whole" {
		t.Errorf("the built image is %q holding %q (%v), want %q holding the whole image", got, data, err, target)
	}
	if left, _ := filepath.Glob(filepath.Join(cache, buildPrefix+"*")); len(left) > 0 {
		t.Errorf("the build left %v in the cache", left)
	}
}

// Verify a build that fails partway leaves nothing at the image path, so a later sandbox does not start from the half image, and the
// sandbox falls back to pulling the image as it starts.
func TestAFailedBuildLeavesNoImage(t *testing.T) {
	r, cfg, app, cache, marks := building(t, "1")
	if err := os.WriteFile(filepath.Join(marks, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const image = "docker://registry.example/app:2"
	got, err := r.sif(context.Background(), cfg, image, image, app, func(string) {})
	if err != nil || got != image {
		t.Errorf("a failed build gave %q (%v), want the image to pull, %q", got, err, image)
	}
	if target := builtFrom(cache, image); fsx.Exists(target) {
		data, _ := os.ReadFile(target)
		t.Errorf("a failed build left %q at %s for later sandboxes to start from", data, target)
	}
	if left, _ := filepath.Glob(filepath.Join(cache, buildPrefix+"*")); len(left) > 0 {
		t.Errorf("the failed build left %v in the cache", left)
	}
}

// Verify the default sandbox image follows the same rule: never at its path half built, and nothing left there by a failed build. Its
// definition is a file of that build's own, never one at a fixed path that a build in another icebath writes over or removes.
func TestTheSandboxImageIsAtItsPathOnlyOnceWhole(t *testing.T) {
	r, cfg, app, cache, marks := building(t, "1")
	app.env["PATH"] = filepath.Dir(app.exe)
	got, ended := "", make(chan struct{})
	var err error
	go func() {
		defer close(ended)
		got, err = r.sandboxSIF(context.Background(), cfg, app, func(string) {})
	}()
	waitFor(t, marks, "started", ended)
	found, _ := filepath.Glob(filepath.Join(cache, "icebath-sandbox-*.sif"))
	if len(found) > 0 {
		t.Errorf("while the sandbox image is built, %v already stands at the path sandboxes start from", found)
	}
	source, _ := os.ReadFile(filepath.Join(marks, "source"))
	if folder := filepath.Dir(string(source)); filepath.Dir(folder) != cache || !strings.HasPrefix(filepath.Base(folder), buildPrefix) {
		t.Errorf("the sandbox image is built from %s, want a definition in a build folder of its own in %s", source, cache)
	}
	if err := os.WriteFile(filepath.Join(marks, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-ended
	if err == nil || got != "" {
		t.Errorf("a failed sandbox image build gave %q (%v), want an error", got, err)
	}
	if found, _ := filepath.Glob(filepath.Join(cache, "icebath-sandbox-*.sif")); len(found) > 0 {
		t.Errorf("a failed sandbox image build left %v", found)
	}
	if left, _ := filepath.Glob(filepath.Join(cache, buildPrefix+"*")); len(left) > 0 {
		t.Errorf("the failed sandbox image build left %v in the cache", left)
	}
}

// Verify a build removes the build folders that an icebath which ended partway through a build left long ago, and keeps a recent one,
// which a build in another icebath may still be using.
func TestABuildRemovesFoldersOfBuildsLongEnded(t *testing.T) {
	r, cfg, app, cache, marks := building(t, "0")
	if err := os.WriteFile(filepath.Join(marks, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old, recent := filepath.Join(cache, buildPrefix+"old"), filepath.Join(cache, buildPrefix+"recent")
	for _, folder := range []string{old, recent} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "app.sif"), []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-staleBuild - time.Hour)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	const image = "docker://registry.example/app:3"
	if got, err := r.sif(context.Background(), cfg, image, image, app, func(string) {}); err != nil || got != builtFrom(cache, image) {
		t.Fatalf("the build gave %q (%v), want the built image", got, err)
	}
	if fsx.Lexists(old) {
		t.Errorf("a build kept the folder of a build that ended %s ago", staleBuild+time.Hour)
	}
	if !fsx.Lexists(filepath.Join(recent, "app.sif")) {
		t.Errorf("a build removed the folder of a recent build")
	}
}
