package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	linesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lines/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shelf is an in-memory session store supporting profile moves and a one-shot looked callback during Get.
type shelf struct {
	sessions.Store
	mu       sync.Mutex
	profiles map[string]string
	looked   func()
}

func (s *shelf) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": s} }

func (s *shelf) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	s.mu.Lock()
	profile, ok := s.profiles[id]
	looked := s.looked
	s.looked = nil
	s.mu.Unlock()
	if looked != nil {
		looked()
	}
	if !ok {
		return nil, sessions.ErrNotFound
	}
	return &sessionsv1.Session{Id: id, Profile: profile}, nil
}

// move updates the session's profile and notifies the sessions host under its move lock.
func (s *shelf) move(host *sessions.Sessions, cfg *config.Config, id, profile string) {
	defer host.Moving()()
	s.mu.Lock()
	was := s.profiles[id]
	s.profiles[id] = profile
	s.mu.Unlock()
	host.Moved(cfg.In(was), cfg.In(profile), []string{id})
}

// shelved creates a test service backed by a shelf store containing session s1 in the default profile.
func shelved(t *testing.T) (*service, *sessions.Sessions, *shelf, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	store := &shelf{profiles: map[string]string{"s1": "default"}}
	host.Register(store)
	host.Register(leaves{})
	for _, profile := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, sessions: &host.Registry}, host, store, cfg
}

// waitsOnLock reports whether any goroutine stack contains the given lock wait state inside the given function frame.
func waitsOnLock(state, frame string) bool {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, goroutine := range strings.Split(string(buf), "\n\n") {
		header, _, _ := strings.Cut(goroutine, "\n")
		if strings.Contains(header, "["+state) && strings.Contains(goroutine, frame) {
			return true
		}
	}
	return false
}

// ran builds a completed Line record for command.
func ran(command string) *linesv1.Line {
	return &linesv1.Line{Time: timestamppb.Now(), Command: command, Output: command + " output", Folder: "/work"}
}

// keptLines reads all persisted commands for s1 in profile, returning nil if no file exists.
func keptLines(t *testing.T, cfg *config.Config, profile string) []string {
	t.Helper()
	path, ok := file(cfg.In(profile), "s1")
	if !ok {
		t.Fatal("shell output path for s1 was rejected")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var commands []string
	for _, raw := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var kept entry
		if err := json.Unmarshal([]byte(raw), &kept); err != nil {
			t.Fatalf("invalid JSONL entry %q: %v", raw, err)
		}
		commands = append(commands, kept.Command)
	}
	return commands
}

// TestKeepFollowsMovedSession verifies that records persisted after a session moves to another profile land in the new profile.
func TestKeepFollowsMovedSession(t *testing.T) {
	s, host, store, cfg := shelved(t)
	ctx := context.Background()
	// Client started with the session in the default profile.
	started := cfg.In("default")
	if err := s.keep(ctx, started, "s1", ran("first")); err != nil {
		t.Fatal(err)
	}
	if got := keptLines(t, cfg, "default"); !slices.Equal(got, []string{"first"}) {
		t.Fatalf("default profile kept %v, want [first]", got)
	}
	store.move(host, cfg, "s1", "work")
	if err := s.keep(ctx, started, "s1", ran("second")); err != nil {
		t.Fatal(err)
	}
	if got := keptLines(t, cfg, "work"); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("work profile kept %v, want [first second]", got)
	}
	if got := keptLines(t, cfg, "default"); got != nil {
		t.Fatalf("previous profile still has lines %v", got)
	}
}

// TestMoveWaitsForKeep verifies that concurrent profile moves wait for in-flight keep writes so no output is orphaned.
func TestMoveWaitsForKeep(t *testing.T) {
	s, host, store, cfg := shelved(t)
	moved := make(chan struct{})
	// Trigger a concurrent move while keep holds the write lock; wait until the move blocks on the lock or completes.
	store.looked = func() {
		go func() {
			defer close(moved)
			store.move(host, cfg, "s1", "work")
		}()
		for !waitsOnLock("sync.RWMutex.Lock", "(*Registry).Moving") {
			select {
			case <-moved:
				return
			default:
			}
			runtime.Gosched()
		}
	}
	if err := s.keep(context.Background(), cfg.In("default"), "s1", ran("during")); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	unread := store.looked != nil
	store.mu.Unlock()
	if unread {
		t.Fatal("keep did not check the session's current profile")
	}
	<-moved
	if got := keptLines(t, cfg, "work"); !slices.Equal(got, []string{"during"}) {
		t.Fatalf("work profile kept %v, want [during]", got)
	}
	if got := keptLines(t, cfg, "default"); got != nil {
		t.Fatalf("line kept during move remained in default profile: %v", got)
	}
}

// masked applies forced secret redaction to text.
func masked(text string) string {
	return redact.Text("", text, redact.Mode{Force: true})
}

// seen returns a test window using forced redaction and a pointer to its emitted chunks.
func seen() (*window, *[]string) {
	var sent []string
	return &window{scrub: masked, send: func(text string) { sent = append(sent, text) }}, &sent
}

// TestWindowHoldsAPrivateKeyToItsEnd verifies that multi-line private keys are buffered until END and redacted in full.
func TestWindowHoldsAPrivateKeyToItsEnd(t *testing.T) {
	body := []string{"QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2",
		"d3h5ejAxMjM0NTY3ODlBQkNERUZHSElKS0xNTk9QUVJTVFVWV1hZWmFiY2RlZmdo", "aWprbG1ub3BxcnN0dXZ3eHl6MDEyMzQ1Njc4OQ=="}
	w, sent := seen()
	w.add("first line\n")
	if got := strings.Join(*sent, ""); got != "first line\n" {
		t.Fatalf("window sent %q before key, want %q", got, "first line\n")
	}
	w.add("-----BEGIN OPENSSH PRIVATE KEY-----\n")
	for _, line := range body {
		w.add(line + "\n")
		for _, text := range *sent {
			if strings.Contains(text, line[:16]) {
				t.Fatalf("window leaked key body before END: %q", text)
			}
		}
	}
	w.add("-----END OPENSSH PRIVATE KEY-----\n")
	w.add("last line\n")
	w.settle(true)
	got := strings.Join(*sent, "")
	for _, line := range body {
		if strings.Contains(got, line[:16]) {
			t.Fatalf("window leaked key body: %q", got)
		}
	}
	if !strings.HasPrefix(got, "first line\n") || !strings.HasSuffix(got, "last line\n") {
		t.Fatalf("window sent %q, want surrounding lines intact", got)
	}
}

// TestWindowNeverShowsTheHeadOfASplitKey verifies that split secret tokens are buffered until complete and redacted before sending.
func TestWindowNeverShowsTheHeadOfASplitKey(t *testing.T) {
	const token = "ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
	w, sent := seen()
	w.add("value " + token[:14])
	if got := strings.Join(*sent, ""); got != "value " {
		t.Fatalf("window sent %q while key was incomplete, want %q", got, "value ")
	}
	w.add(token[14:] + "\n")
	w.settle(true)
	got := strings.Join(*sent, "")
	if strings.Contains(got, token[:14]) {
		t.Fatalf("window leaked key prefix: %q", got)
	}
	if want := masked("value " + token + "\n"); got != want {
		t.Fatalf("window sent %q, want redacted %q", got, want)
	}
}

// TestWindowSendsPlainOutputAsItComes verifies that normal lines stream immediately and buffered history stays bounded.
func TestWindowSendsPlainOutputAsItComes(t *testing.T) {
	w, sent := seen()
	var all strings.Builder
	for i := range 3000 {
		line := "line " + strconv.Itoa(i) + " of the build output\n"
		all.WriteString(line)
		w.add(line)
		if n := len(*sent); n == 0 || (*sent)[n-1] != line {
			t.Fatalf("window did not emit line %q immediately", line)
		}
		if len(w.text) > 2*sentKept {
			t.Fatalf("window buffered %d bytes after %d lines, exceeding %d", len(w.text), i+1, 2*sentKept)
		}
	}
	w.settle(true)
	if got := strings.Join(*sent, ""); got != all.String() {
		t.Fatal("window altered plain output")
	}
}

// TestWindowHoldsNoMoreThanItsLimit verifies that buffered unredacted output flushes once it exceeds heldMost bytes.
func TestWindowHoldsNoMoreThanItsLimit(t *testing.T) {
	w, sent := seen()
	piece := strings.Repeat("abcdefghijklmnopqrstuvwxyz", 40)
	var all strings.Builder
	for all.Len() <= heldMost {
		all.WriteString(piece)
		w.add(piece)
	}
	if got := strings.Join(*sent, ""); got != all.String() {
		t.Fatalf("window sent %d of %d bytes after exceeding buffer limit", len(got), all.Len())
	}
}

// TestPartedStopsAtACharacter verifies that parted aligns common prefix lengths to UTF-8 rune boundaries.
func TestPartedStopsAtACharacter(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"abc", "abd", 2}, {"abc", "abc", 3}, {"abc", "ab", 2}, {"", "abc", 0}, {"añb", "añc", 3}, {"aé", "aè", 1}} {
		if got := parted(c.a, c.b); got != c.want {
			t.Errorf("parted(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestKeepRefusesDeletedSession verifies that keep rejects deleted sessions without creating output files.
func TestKeepRefusesDeletedSession(t *testing.T) {
	s, _, store, cfg := shelved(t)
	store.mu.Lock()
	delete(store.profiles, "s1")
	store.mu.Unlock()
	if err := s.keep(context.Background(), cfg.In("default"), "s1", ran("late")); err == nil {
		t.Fatal("keep accepted a line for a deleted session")
	}
	for _, profile := range []string{"default", "work"} {
		if got := keptLines(t, cfg, profile); got != nil {
			t.Fatalf("profile %s kept lines %v for a deleted session", profile, got)
		}
	}
}
