package sessions

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// TestMain readies the process once, before any test runs: the administrator's folder of every test is a folder that does not exist and
// no package manager is named, so no test reads the settings of the computer that runs it; the variable that the test of a database file
// named by a variable reads is set; and the process logger writes to the log router. Nothing changes them after, so the tests that run
// beside each other read one environment and one logger, and no test sets a variable or a logger of its own
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "icebath-sessions-test-")
	if err != nil {
		panic(err)
	}
	for name, value := range map[string]string{config.ManagedDirEnv: filepath.Join(dir, "managed"), config.ManagedSystemEnv: "",
		saidVariable: saidValue} {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
	// The process logger keeps its level, its hooks and its fields, and writes through the router to the sink it wrote to before
	log.Logger = log.Logger.Output(logs)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// logs takes every line logged through the process logger while the tests run. Each line goes on to the sink of the process, as the
// process logger writes it, and to the capture of each test the line is about, so a test that reads what the store logged reads its own
// lines alone while other tests log beside it
var logs = &logRouter{captures: map[*logCapture]bool{}}

// logRouter hands each line written to it to the captures the line is about, and to the sink of the process
type logRouter struct {
	mu       sync.Mutex
	captures map[*logCapture]bool
}

// WriteLevel hands the line, which zerolog writes whole in one call, to every capture it is about at its level, and writes it to the sink
// of the process
func (r *logRouter) WriteLevel(level zerolog.Level, line []byte) (int, error) {
	r.route(level, line)
	return logx.Out.WriteLevel(level, line)
}

// Write hands the line to every capture it is about at the level the line names, and writes it to the sink of the process
func (r *logRouter) Write(line []byte) (int, error) {
	var named struct {
		Level string `json:"level"`
	}
	level := zerolog.NoLevel
	if json.Unmarshal(line, &named) == nil {
		if parsed, err := zerolog.ParseLevel(named.Level); err == nil {
			level = parsed
		}
	}
	r.route(level, line)
	return logx.Out.Write(line)
}

// route adds the line to every capture whose level it reaches and that it is about, by its path or session field
func (r *logRouter) route(level zerolog.Level, line []byte) {
	var about struct {
		Path    string `json:"path"`
		Session string `json:"session"`
	}
	if json.Unmarshal(line, &about) != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.captures {
		if level >= c.level && c.about(about.Path, about.Session) {
			c.add(line)
		}
	}
}

// logCapture is what one test reads of the log: the lines at its level or above about a database file in one of its folders, or about one
// of its sessions, in the order they were logged
type logCapture struct {
	level    zerolog.Level
	folders  []string
	sessions []string
	mu       sync.Mutex
	out      bytes.Buffer
}

// about reports whether a line about the database file at path, or about the session, is one this capture takes
func (c *logCapture) about(path, session string) bool {
	if session != "" && slices.Contains(c.sessions, session) {
		return true
	}
	if path == "" {
		return false
	}
	for _, folder := range c.folders {
		if path == folder || strings.HasPrefix(path, folder+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// add appends a line to what the test reads
func (c *logCapture) add(line []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.out.Write(line)
}

// String returns the lines captured so far
func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

// Reset drops the lines captured so far
func (c *logCapture) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.out.Reset()
}

// captureLog captures, until the test ends, the lines at level or above about a database file in the test's own folders, the folders
// t.TempDir makes for it, or about one of the sessions
func captureLog(t *testing.T, level zerolog.Level, sessions ...string) *logCapture {
	t.Helper()
	root := filepath.Dir(t.TempDir())
	c := &logCapture{level: level, folders: []string{root}, sessions: sessions}
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != root {
		c.folders = append(c.folders, resolved)
	}
	logs.mu.Lock()
	logs.captures[c] = true
	logs.mu.Unlock()
	t.Cleanup(func() {
		logs.mu.Lock()
		delete(logs.captures, c)
		logs.mu.Unlock()
	})
	return c
}

// openTestStore opens a store in the settings folder dir, in a process of its own, as the server. The administrator's folder is the one
// TestMain names
func openTestStore(t *testing.T, dir string) (*store, *running.Self) {
	t.Helper()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	host.Running(self)
	sqliteconfig.Register(cfg)
	Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	st, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		self.Close()
		cfg.Close()
	})
	return st.(*store), self
}

func TestExitedCreatorSessionCanBeReclaimedAndCleanedUp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	// Process 1 creates a session, owns it, then exits (simulating a server restart).
	first, firstSelf := openTestStore(t, dir)
	created, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "telegram", Surface: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Own(ctx, created.GetId()); err != nil {
		t.Fatal(err)
	}
	// Also create a second idle session to test cleanup after restart.
	oldHistory, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}

	// Process 2 starts after Process 1 has exited.
	second, _ := openTestStore(t, dir)

	// Reclaiming the chat-app session succeeds once Process 1 is gone.
	if err := second.Own(ctx, created.GetId()); err != nil {
		t.Fatalf("Own() after creator exited failed: %v", err)
	}

	// Cleanup dry-run and real prune both include and delete the exited process's idle session.
	filter := &sessionsv1.Filter{Ids: []string{oldHistory.GetId()}, IncludeEmpty: true}
	dry, err := second.Prune(ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.GetSessions()) != 1 {
		t.Fatalf("dry-run prune listed %d sessions, want 1", len(dry.GetSessions()))
	}
	realPrune, err := second.Prune(ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: false})
	if err != nil {
		t.Fatal(err)
	}
	if realPrune.GetDeleted() != 1 {
		t.Fatalf("real prune deleted %d sessions, want 1", realPrune.GetDeleted())
	}
}

func TestLiveForeignCreatorRemainsIsolatedAndSparedFromCleanup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	first, _ := openTestStore(t, dir)
	created, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"})
	if err != nil {
		t.Fatal(err)
	}
	// Process 1 is still alive even without an active owner lock.
	second, _ := openTestStore(t, dir)

	if err := second.Own(ctx, created.GetId()); !errors.As(err, new(*sessions.Elsewhere)) {
		t.Fatalf("Own() while creator is still alive = %v, want *sessions.Elsewhere", err)
	}

	filter := &sessionsv1.Filter{Ids: []string{created.GetId()}, IncludeEmpty: true}
	dry, err := second.Prune(ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.GetSessions()) != 0 || dry.GetOwned() != 1 {
		t.Fatalf("dry-run prune listed %d sessions (owned=%d), want 0 listed and 1 spared", len(dry.GetSessions()), dry.GetOwned())
	}
	dryArch, err := second.Archive(ctx, filter, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(dryArch.GetSessions()) != 0 || dryArch.GetOwned() != 1 {
		t.Fatalf("dry-run archive listed %d sessions (owned=%d), want 0 listed and 1 spared", len(dryArch.GetSessions()), dryArch.GetOwned())
	}
}

// TestMintedSessionIDs checks that an id the store mints carries the local second its session started and the width that upstream uses
// at each mint site: DefaultHex for a created, branched or continued session and ImportHex for an imported session
func TestMintedSessionIDs(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	const layout = "20060102_150405"
	// minted fails unless the id is a local date and time to the second, an underscore and width lowercase hex digits that KnownID
	// accepts, and returns that date and time
	minted := func(id string, width int) time.Time {
		t.Helper()
		at, err := time.ParseInLocation(layout, id[:min(len(id), len(layout))], time.Local)
		if err != nil || len(id) != len(layout)+1+width || id[len(layout)] != '_' || strings.Trim(id[len(layout)+1:], "0123456789abcdef") != "" ||
			!sessions.KnownID(id) {
			t.Fatalf("the id %q is not a date and time with %d lowercase hex digits", id, width)
		}
		return at
	}
	// started fails unless the session id carries the second its session started. The store keeps a start in float seconds, which can
	// round a start just before a whole second up to that second
	started := func(session *sessionsv1.Session, width int) {
		t.Helper()
		at, start := minted(session.GetId(), width), session.GetCreated().AsTime()
		if !at.Equal(start.Truncate(time.Second)) && (start.Nanosecond() != 0 || !at.Equal(start.Add(-time.Second))) {
			t.Fatalf("the id %s does not carry the start %s", session.GetId(), start.Local())
		}
	}
	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	started(created, sessions.DefaultHex)
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.Local)
	dated, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Created: timestamppb.New(at)})
	if err != nil {
		t.Fatal(err)
	}
	started(dated, sessions.DefaultHex)
	if !strings.HasPrefix(dated.GetId(), "20260102_030405_") {
		t.Fatalf("a session created at %s has the id %s", at, dated.GetId())
	}
	branched, err := st.Branch(ctx, &sessionsv1.BranchRequest{Id: created.GetId(), Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	started(branched, sessions.DefaultHex)
	if err := st.Own(ctx, created.GetId()); err != nil {
		t.Fatal(err)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var revision int64
	err = db.QueryRowContext(ctx, `SELECT transcript_revision FROM sessions WHERE id = ?`, created.GetId()).Scan(&revision)
	done()
	if err != nil {
		t.Fatal(err)
	}
	// A continuation takes at least one message, the summary
	continued, err := st.Continue(ctx, created.GetId(), revision, &sessionsv1.Session{},
		[]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "summary", Summary: true}})
	if err != nil {
		t.Fatal(err)
	}
	started(continued, sessions.DefaultHex)
	before := time.Now().Truncate(time.Second)
	imported, err := st.Import(ctx, "default", []*sessionsv1.Transcript{{Session: &sessionsv1.Session{Source: "import"}}})
	if err != nil || len(imported.GetIds()) != 1 {
		t.Fatalf("the import stored %v: %v", imported.GetIds(), err)
	}
	if at := minted(imported.GetIds()[0], sessions.ImportHex); at.Before(before) || at.After(time.Now()) {
		t.Fatalf("the imported id %s does not carry the time of the import", imported.GetIds()[0])
	}
}
