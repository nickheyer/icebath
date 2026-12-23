package server

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	batchconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type holdDriver struct{}

func (holdDriver) Sources() []runner.Source { return nil }

func (holdDriver) Drive(ctx context.Context, _ *runner.Run) (runner.Reply, error) {
	<-ctx.Done()
	return runner.Reply{Stopped: true}, nil
}

func (holdDriver) Note(context.Context, string, string) error { return nil }

func (holdDriver) Idle(string) bool { return true }

// Verify that Start watches batch state files and resumes an externally written Stopped/Resume record without calling wake.
func TestStartPicksUpExternalResumeRecord(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	batchconfig.Register(cfg, Choices)
	toolset := tools.New(cfg, nil)
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, nil)
	host.Notices(fsx.NewWatch, fsx.NewNameWatch)
	host.Serve()
	host.Register(holdDriver{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(Folder(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	dataset := filepath.Join(dir, "prompts.jsonl")
	if err := os.WriteFile(dataset, []byte("{\"prompt\":\"hello\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	batches := New(cfg, host, &toolset.Registry, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- batches.Start(ctx, host)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		host.Close()
		stores.Close()
		cfg.Close()
	})
	// Wait until Start has registered the batch state watch and entered its loop.
	deadline := time.Now().Add(5 * time.Second)
	for {
		batches.mu.Lock()
		ready := batches.ctx != nil
		batches.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Batches.Start did not initialize in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	host.Start(ctx)
	// Allow watchServices to complete its initial pass before the external write.
	time.Sleep(150 * time.Millisecond)
	batchDir := filepath.Join(Folder(cfg), "demo")
	if err := os.MkdirAll(batchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := &Record{
		Options: Options{Name: "demo", Dataset: dataset, Size: 1, Workers: 1, Restricted: true, Speed: "normal"},
		State:   Stopped,
		Resume:  true,
		Started: time.Now().Add(-time.Minute),
		Folder:  batchDir,
	}
	if err := writeRecord(record); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if got, err := batches.Record(cfg, "demo"); err == nil && got.State == Running {
			break
		}
		if time.Now().After(deadline) {
			got, err := batches.Record(cfg, "demo")
			t.Fatalf("external Stopped/Resume batch did not become Running: record=%+v err=%v", got, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if batches.pending() {
		t.Fatal("pending() = true while only a running batch exists, want false")
	}
}

// TestValidNameAgreesWithTheNamePattern verifies that validName accepts exactly the names ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ accepts.
func TestValidNameAgreesWithTheNamePattern(t *testing.T) {
	pattern := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	names := []string{"", "a", "Z9", ".", "_", "-", "a.", "a_", "a-", ".a", "run.v2_final-1", "a/b", "../x", "a b", "a\n", "é", "aé",
		strings.Repeat("a", 63), strings.Repeat("a", 64), strings.Repeat("a", 65), "a" + strings.Repeat(".", 63)}
	for c := range 256 {
		names = append(names, string([]byte{byte(c)}), "a"+string([]byte{byte(c)}))
	}
	for _, name := range names {
		if got, want := validName(name), pattern.MatchString(name); got != want {
			t.Errorf("validName(%q) = %v, want %v", name, got, want)
		}
	}
}
