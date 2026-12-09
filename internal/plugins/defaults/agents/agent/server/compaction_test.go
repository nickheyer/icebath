package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The words after "held off" name why summarizing waits: a pause after a failure or after summaries that made little room, with the time
// left when the reason gives it, a stop after summaries that made none, the rest of a reply that spent its attempts, with their count when
// the reason gives it, and the summary engine for any other reason
func TestHeldOffSaysWhySummarizingWaits(t *testing.T) {
	for reason, want := range map[string]string{
		"cooldown:90":            " for " + strs.About(90*time.Second) + " after an attempt failed",
		"cooldown":               " after an attempt failed",
		"structural_backoff:600": " for " + strs.About(600*time.Second) + " because the last summaries made little room",
		"ineffective":            "because the last summaries made no room",
		"attempts_exhausted:3":   "for the rest of this reply after 3 attempts",
		"attempts_exhausted:1":   "for the rest of this reply after 1 attempt",
		"attempts_exhausted":     "for the rest of this reply",
		"lock:another":           "by the summary engine",
		"":                       "by the summary engine",
	} {
		if got := heldOff(reason); got != want {
			t.Errorf("heldOff(%q) = %q, want %q", reason, got, want)
		}
	}
}

// The first turn on a profile in this process collects the saved tool results that removed sessions pointed at and that no message names,
// from the folder of every profile, also a young one, and then removes the profile's results older than its sessions are kept that no
// message names. A result that only a row the model reads names, and one that a session on another profile names, stay. A later turn
// on the same profile sweeps nothing again (defect 7.12)
func TestSweepKeepsWhatAnyMessageNames(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	t.Cleanup(func() { host.Close() })
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	saved := func(profile, name string) string {
		return filepath.Join(cfg.ProfileDir(profile), filepath.FromSlash(tools.SpillDir), name)
	}
	write := func(profile, name string, at time.Time) {
		t.Helper()
		path := saved(profile, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	there := func(profile, name string) bool {
		_, err := os.Stat(saved(profile, name))
		return err == nil
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	create := func(profile string, message *sessionsv1.Message) string {
		t.Helper()
		session, err := store.Create(ctx, &sessionsv1.Session{Directory: dir, Profile: profile, Source: "testapp"})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Own(ctx, session.GetId()); err != nil {
			t.Fatal(err)
		}
		defer store.Disown(context.Background(), session.GetId())
		if err := store.Append(ctx, session.GetId(), message); err != nil {
			t.Fatal(err)
		}
		return session.GetId()
	}
	old, young := time.Now().Add(-120*24*time.Hour), time.Now()
	for _, name := range []string{"model.txt", "elsewhere.txt", "stale.txt"} {
		write("default", name, old)
	}
	write("default", "fresh.txt", young)
	write("work", "retired.txt", young)
	create("default", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "short", Sent: "full text in " + saved("default", "model.txt"),
		ModelOnly: true})
	create("work", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "see " + saved("default", "elsewhere.txt")})
	gone := create("work", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "see " + saved("work", "retired.txt")})
	if _, err := store.Delete(ctx, gone); err != nil {
		t.Fatal(err)
	}

	a := &Agent{ctx: ctx, config: cfg, sessions: &host.Registry}
	a.sweep(cfg.In("default"))
	a.working.Wait()
	for _, file := range []struct {
		profile, name string
		kept          bool
	}{
		{"default", "model.txt", true}, {"default", "elsewhere.txt", true}, {"default", "stale.txt", false}, {"default", "fresh.txt", true},
		{"work", "retired.txt", false},
	} {
		if there(file.profile, file.name) != file.kept {
			t.Fatalf("after the first turn %s of %s is there: %v, want %v", file.name, file.profile, !file.kept, file.kept)
		}
	}
	if retired, err := store.RetiredSpill(ctx); err != nil || len(retired) != 0 {
		t.Fatalf("the candidates left after the sweep are %v, %v", retired, err)
	}

	write("default", "later.txt", old)
	a.sweep(cfg.In("default"))
	a.working.Wait()
	if !there("default", "later.txt") {
		t.Fatal("a later turn on the profile swept the saved results again")
	}
}
