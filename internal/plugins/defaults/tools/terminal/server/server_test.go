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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	linesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lines/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shelf is a store with sessions on profiles, which a test moves the way the store moves a session to another profile. looked runs once,
// inside the next read, after the read found the profile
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

// move moves the session to the profile the way the store does: the files stay still from before the profile changes until they
// followed the session
func (s *shelf) move(host *sessions.Sessions, cfg *config.Config, id, profile string) {
	defer host.Moving()()
	s.mu.Lock()
	was := s.profiles[id]
	s.profiles[id] = profile
	s.mu.Unlock()
	host.Moved(cfg.In(was), cfg.In(profile), []string{id})
}

// shelved returns the line service over a store that has the session s1 on the profile default, with the host that declares the shell
// output files, and the settings for the profiles default and work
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

// waitsOnLock reports whether a goroutine is parked on the lock call that state names, such as sync.RWMutex.Lock, inside the function
// that frame names, such as (*Registry).Moving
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

// ran returns a finished line for the command
func ran(command string) *linesv1.Line {
	return &linesv1.Line{Time: timestamppb.Now(), Command: command, Output: command + " said this", Folder: "/work"}
}

// keptLines returns the commands in the shell output file for s1 on the profile, and nil when the profile has no such file
func keptLines(t *testing.T, cfg *config.Config, profile string) []string {
	t.Helper()
	path, ok := file(cfg.In(profile), "s1")
	if !ok {
		t.Fatal("the shell output file for s1 is refused")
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
			t.Fatalf("the shell output file has the line %q: %v", raw, err)
		}
		commands = append(commands, kept.Command)
	}
	return commands
}

// A line that started before its session moved to another profile and ended after the move is kept on the profile that has the session
// now, beside the lines that the move carried there, and the profile that the session left keeps no file for it
func TestKeepFollowsMovedSession(t *testing.T) {
	s, host, store, cfg := shelved(t)
	ctx := context.Background()
	// The window found the session on default when each line started
	started := cfg.In("default")
	if err := s.keep(ctx, started, "s1", ran("first")); err != nil {
		t.Fatal(err)
	}
	if got := keptLines(t, cfg, "default"); !slices.Equal(got, []string{"first"}) {
		t.Fatalf("the profile default keeps the lines %v, want first", got)
	}
	store.move(host, cfg, "s1", "work")
	if err := s.keep(ctx, started, "s1", ran("second")); err != nil {
		t.Fatal(err)
	}
	if got := keptLines(t, cfg, "work"); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("the profile work keeps the lines %v, want first and second", got)
	}
	if got := keptLines(t, cfg, "default"); got != nil {
		t.Fatalf("the profile that the session left keeps the lines %v", got)
	}
}

// A move that starts while a line is being kept waits until the line is written, and then carries the line with the session, so the line
// never stays behind on the profile that the session left
func TestMoveWaitsForKeep(t *testing.T) {
	s, host, store, cfg := shelved(t)
	moved := make(chan struct{})
	// The move starts while the line is being kept, right after the read found the session on default. The read goes on once the move
	// waits on the lock, or once the move is over when nothing holds it back, so the order is the same on every run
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
		t.Fatal("the line was kept without reading the profile that has the session")
	}
	<-moved
	if got := keptLines(t, cfg, "work"); !slices.Equal(got, []string{"during"}) {
		t.Fatalf("the profile work keeps the lines %v, want the line kept during the move", got)
	}
	if got := keptLines(t, cfg, "default"); got != nil {
		t.Fatalf("the line kept during the move stayed behind on default with %v", got)
	}
}

// masked masks the text the way the output of a command is masked whatever a profile says
func masked(text string) string {
	return redact.Text("", text, redact.Mode{Force: true})
}

// seen returns a window that masks with masked, and the texts it sent, in order
func seen() (*window, *[]string) {
	var sent []string
	return &window{scrub: masked, send: func(text string) { sent = append(sent, text) }}, &sent
}

// A private key printed line by line never shows a line of its body: the window holds it from its BEGIN line to its END line and masks
// it whole, while the line before it goes out as soon as it ends and the line after it follows the masked key
func TestWindowHoldsAPrivateKeyToItsEnd(t *testing.T) {
	body := []string{"QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2",
		"d3h5ejAxMjM0NTY3ODlBQkNERUZHSElKS0xNTk9QUVJTVFVWV1hZWmFiY2RlZmdo", "aWprbG1ub3BxcnN0dXZ3eHl6MDEyMzQ1Njc4OQ=="}
	w, sent := seen()
	w.add("first line\n")
	if got := strings.Join(*sent, ""); got != "first line\n" {
		t.Fatalf("the window sent %q for the line before the key, want that line", got)
	}
	w.add("-----BEGIN OPENSSH PRIVATE KEY-----\n")
	for _, line := range body {
		w.add(line + "\n")
		for _, text := range *sent {
			if strings.Contains(text, line[:16]) {
				t.Fatalf("the window sent a line of the key's body before its END line came: %q", text)
			}
		}
	}
	w.add("-----END OPENSSH PRIVATE KEY-----\n")
	w.add("last line\n")
	w.settle(true)
	got := strings.Join(*sent, "")
	for _, line := range body {
		if strings.Contains(got, line[:16]) {
			t.Fatalf("the window showed a line of the key's body: %q", got)
		}
	}
	if !strings.HasPrefix(got, "first line\n") || !strings.HasSuffix(got, "last line\n") {
		t.Fatalf("the window sent %q, want the lines around the key as they came", got)
	}
}

// A key that two reads of the output split never shows its head: the window holds the start of a token that may be a key until the
// token ends, then masks it whole, and the text before the token goes out at once
func TestWindowNeverShowsTheHeadOfASplitKey(t *testing.T) {
	const token = "ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
	w, sent := seen()
	w.add("value " + token[:14])
	if got := strings.Join(*sent, ""); got != "value " {
		t.Fatalf("the window sent %q while the key was still arriving, want only the text before it", got)
	}
	w.add(token[14:] + "\n")
	w.settle(true)
	got := strings.Join(*sent, "")
	if strings.Contains(got, token[:14]) {
		t.Fatalf("the window showed the key: %q", got)
	}
	if want := masked("value " + token + "\n"); got != want {
		t.Fatalf("the window sent %q, want the line with its key masked, %q", got, want)
	}
}

// Plain output goes through whole and in order, each line as soon as it ends, and the window keeps only the end of what it sent, so the
// work for each piece stays small however long the output runs
func TestWindowSendsPlainOutputAsItComes(t *testing.T) {
	w, sent := seen()
	var all strings.Builder
	for i := range 3000 {
		line := "line " + strconv.Itoa(i) + " of the build output\n"
		all.WriteString(line)
		w.add(line)
		if n := len(*sent); n == 0 || (*sent)[n-1] != line {
			t.Fatalf("the window did not send the line %q as soon as it ended", line)
		}
		if len(w.text) > 2*sentKept {
			t.Fatalf("the window keeps %d bytes after %d lines, more than %d", len(w.text), i+1, 2*sentKept)
		}
	}
	w.settle(true)
	if got := strings.Join(*sent, ""); got != all.String() {
		t.Fatal("the window sent the plain output changed")
	}
}

// Output that may still become part of a secret is held at most heldMost bytes: past that the window masks and sends all it holds, so a
// long run without a break never waits for the end of the output
func TestWindowHoldsNoMoreThanItsLimit(t *testing.T) {
	w, sent := seen()
	piece := strings.Repeat("abcdefghijklmnopqrstuvwxyz", 40)
	var all strings.Builder
	for all.Len() <= heldMost {
		all.WriteString(piece)
		w.add(piece)
	}
	if got := strings.Join(*sent, ""); got != all.String() {
		t.Fatalf("the window sent %d of the %d bytes it was given once they passed its limit", len(got), all.Len())
	}
}

// Where two texts part is counted in whole characters, so a send that starts there never starts inside one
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

// A line that ends after its session was deleted is refused, and no profile gets a shell output file for the session
func TestKeepRefusesDeletedSession(t *testing.T) {
	s, _, store, cfg := shelved(t)
	store.mu.Lock()
	delete(store.profiles, "s1")
	store.mu.Unlock()
	if err := s.keep(context.Background(), cfg.In("default"), "s1", ran("late")); err == nil {
		t.Fatal("a line for a deleted session was kept")
	}
	for _, profile := range []string{"default", "work"} {
		if got := keptLines(t, cfg, profile); got != nil {
			t.Fatalf("the profile %s keeps the lines %v for a deleted session", profile, got)
		}
	}
}
