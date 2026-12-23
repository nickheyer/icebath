package launch

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
)

// unset clears an environment variable for the test duration.
func unset(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// quiet clears both startup watchdog environment variables.
func quiet(t *testing.T) {
	t.Helper()
	unset(t, startupVariable)
	unset(t, startupTimeoutVariable)
}

// near fails if got differs from want by more than one second.
func near(t *testing.T, what string, got, want time.Time) {
	t.Helper()
	if d := got.Sub(want); d > time.Second || d < -time.Second {
		t.Fatalf("%s = %s, delta %s from %s", what, got, d, want)
	}
}

// finished waits for the watch's monitor goroutine to return.
func finished(t *testing.T, w *watch) {
	t.Helper()
	select {
	case <-w.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("monitor goroutine still running after disarm")
	}
}

// armed returns an armed Startup and its watch, disarming at test cleanup.
func armed(t *testing.T, timeout time.Duration) (*Startup, *watch) {
	t.Helper()
	s := NewStartup()
	if !s.Arm(timeout) {
		t.Fatal("Arm() returned false")
	}
	w := s.current()
	t.Cleanup(func() {
		s.Disarm()
		finished(t, w)
	})
	return s, w
}

// watching starts a monitor goroutine for w and disarms it at test cleanup.
func watching(t *testing.T, w *watch) *Startup {
	t.Helper()
	s := NewStartup()
	s.mu.Lock()
	s.held = w
	s.mu.Unlock()
	go s.run(w)
	t.Cleanup(func() {
		s.Disarm()
		finished(t, w)
	})
	return s
}

// deadlineOf returns the watch's current deadline.
func deadlineOf(w *watch) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deadline
}

// leaseOf returns the lease end time, phase name, and lease count.
func leaseOf(w *watch) (time.Time, string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.leaseUntil, w.phase, w.leases
}

// stageOf returns the watch's lifecycle stage.
func stageOf(w *watch) stage {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stage
}

// settings returns an isolated Launch and Config for testing.
func settings(t *testing.T) (*Launch, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_SERVER_MAX_STARTS", "")
	t.Setenv("ICEBATH_SERVER_START_WINDOW_S", "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	l := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return l, cfg
}

// TestTheVariableTurnsTheWatchdogOff verifies that only 0, false, no, and off (case-insensitive, trimmed) disable the watchdog.
func TestTheVariableTurnsTheWatchdogOff(t *testing.T) {
	for _, value := range []string{"0", "false", "no", "off", "FALSE", "Off", " off "} {
		t.Setenv(startupVariable, value)
		if !StartupDisabled() {
			t.Errorf("StartupDisabled() = false for %q, want true", value)
		}
	}
	for _, value := range []string{"", "1", "true", "yes", "later"} {
		t.Setenv(startupVariable, value)
		if StartupDisabled() {
			t.Errorf("StartupDisabled() = true for %q, want false", value)
		}
	}
	unset(t, startupVariable)
	if StartupDisabled() {
		t.Error("StartupDisabled() = true when unset, want false")
	}
}

// TestTheVariableSetsTheTimeout verifies StartupTimeout parsing, clamping, defaults, and saturation.
func TestTheVariableSetsTheTimeout(t *testing.T) {
	for _, c := range []struct {
		value string
		want  time.Duration
	}{
		{"", startupDefault},
		{"   ", startupDefault},
		{"120", 120 * time.Second},
		{" 120 ", 120 * time.Second},
		{"45.5", 45500 * time.Millisecond},
		{"1_000", 1000 * time.Second},
		{"6e1", time.Minute},
		{"5", startupLeast},
		{"1e-12", startupLeast},
		{"0", startupDefault},
		{"-1", startupDefault},
		{"-inf", startupDefault},
		{"soon", startupDefault},
		{"nan", startupDefault},
		{"0x10", startupDefault},
		{"0x1p4", startupDefault},
		{"inf", math.MaxInt64},
		{"1e400", math.MaxInt64},
	} {
		t.Setenv(startupTimeoutVariable, c.value)
		if got := StartupTimeout(); got != c.want {
			t.Errorf("StartupTimeout(%q) = %s, want %s", c.value, got, c.want)
		}
	}
	unset(t, startupTimeoutVariable)
	if got := StartupTimeout(); got != startupDefault {
		t.Errorf("StartupTimeout() when unset = %s, want %s", got, startupDefault)
	}
	if RestartExit != 75 || StartupStalled != "startup_watchdog" {
		t.Errorf("RestartExit=%d StartupStalled=%q, want 75 and startup_watchdog", RestartExit, StartupStalled)
	}
}

// TestArmStartsOneWatchUntilDisarm verifies that Arm is idempotent while armed and Disarm stops the monitor goroutine immediately.
func TestArmStartsOneWatchUntilDisarm(t *testing.T) {
	quiet(t)
	s := NewStartup()
	if !s.Arm(time.Minute) {
		t.Fatal("Arm() returned false")
	}
	first := s.current()
	if first == nil || !first.alive() || stageOf(first) != stageArmed {
		t.Fatal("armed watchdog missing active watch")
	}
	if !s.Arm(2*time.Minute) || s.current() != first || first.timeout != time.Minute {
		t.Fatal("second Arm() replaced active watch")
	}
	s.Disarm()
	finished(t, first)
	if stageOf(first) != stageDisarmed || s.current() != nil {
		t.Fatal("Disarm() left watch armed")
	}
	s.Disarm()
	if !s.Arm(time.Minute) {
		t.Fatal("Arm() after Disarm() returned false")
	}
	second := s.current()
	if second == first || !second.alive() {
		t.Fatal("second Arm() did not create a new watch")
	}
	s.Disarm()
	finished(t, second)
}

// TestArmTakesTheTimeoutItIsGiven verifies explicit timeouts have no floor while non-positive values fall back to StartupTimeout.
func TestArmTakesTheTimeoutItIsGiven(t *testing.T) {
	quiet(t)
	if _, w := armed(t, 20*time.Second); w.timeout != 20*time.Second {
		t.Errorf("explicit 20s timeout = %s, want 20s", w.timeout)
	}
	if _, w := armed(t, 0); w.timeout != startupDefault {
		t.Errorf("zero timeout without env = %s, want %s", w.timeout, startupDefault)
	}
	t.Setenv(startupTimeoutVariable, "120")
	if _, w := armed(t, 0); w.timeout != 120*time.Second {
		t.Errorf("zero timeout with env 120 = %s, want 120s", w.timeout)
	}
	t.Setenv(startupTimeoutVariable, "5")
	if _, w := armed(t, -time.Second); w.timeout != startupLeast {
		t.Errorf("negative timeout with env 5 = %s, want %s", w.timeout, startupLeast)
	}
}

// TestAWatchdogThatIsNotArmedDoesNothing verifies nil, disabled, and unarmed safety across all Startup methods.
func TestAWatchdogThatIsNotArmedDoesNothing(t *testing.T) {
	quiet(t)
	t.Setenv(startupVariable, "off")
	s := NewStartup()
	if s.Arm(time.Minute) || s.current() != nil {
		t.Fatal("watchdog armed while disabled by env")
	}
	s.Kick(time.Minute)
	s.Lease(time.Minute, "sessions_schema")
	s.Disarm()
	var none *Startup
	if none.Arm(time.Minute) {
		t.Fatal("nil Startup.Arm() returned true")
	}
	none.Kick(time.Minute)
	none.Lease(time.Minute, "sessions_schema")
	none.Logs(t.TempDir())
	none.Recording(func(int, string) {})
	none.Configure(nil)
	none.Disarm()
	if StartupOf(context.Background()) != nil {
		t.Fatal("StartupOf(Background()) != nil")
	}
}

// TestKickMovesTheDeadline verifies Kick deadline updates, negative clamping, and duration saturation.
func TestKickMovesTheDeadline(t *testing.T) {
	quiet(t)
	s, w := armed(t, time.Minute)
	s.Kick(time.Hour)
	near(t, "kicked deadline", deadlineOf(w), time.Now().Add(time.Minute+time.Hour))
	s.Kick(-time.Hour)
	near(t, "deadline after negative kick", deadlineOf(w), time.Now().Add(time.Minute))
	s.Kick(math.MaxInt64)
	if far := time.Now().Add(200 * 365 * 24 * time.Hour); !deadlineOf(w).After(far) {
		t.Fatalf("deadline after overflow kick = %s, want saturated future time", deadlineOf(w))
	}
}

// TestLeaseIsCappedAndNeverShortened verifies progress lease capping, non-shortening, and zero/negative handling.
func TestLeaseIsCappedAndNeverShortened(t *testing.T) {
	quiet(t)
	s, w := armed(t, time.Minute)
	s.Lease(math.MaxInt64, "sessions_repair")
	until, phase, leases := leaseOf(w)
	near(t, "capped lease end", until, time.Now().Add(leaseMost))
	if phase != "sessions_repair" || leases != 1 {
		t.Fatalf("first lease phase=%q count=%d, want sessions_repair and 1", phase, leases)
	}
	s.Lease(time.Second, "")
	if end, named, count := leaseOf(w); !end.Equal(until) || named != "sessions_repair" || count != 2 {
		t.Fatalf("shorter lease without phase: end=%s phase=%q count=%d", end, named, count)
	}
	s.Lease(0, "zero")
	s.Lease(-time.Minute, "negative")
	if end, named, count := leaseOf(w); !end.Equal(until) || named != "sessions_repair" || count != 2 {
		t.Fatalf("non-positive lease modified state: end=%s phase=%q count=%d", end, named, count)
	}
}

// TestALeaseKeepsAnExpiredWatchWaiting verifies active progress leases extend expired deadlines even without CPU progress.
func TestALeaseKeepsAnExpiredWatchWaiting(t *testing.T) {
	w := newWatch(time.Minute, RestartExit)
	now := w.at.Add(2 * time.Minute)
	w.leaseUntil, w.phase = now.Add(10*time.Minute), "sessions_schema"
	w.extensions = maxExtensions
	last := 4.0
	if got := w.expire(now, 4, &last); got != kept {
		t.Fatalf("expire() with active lease = %d, want kept", got)
	}
	if !deadlineOf(w).Equal(now.Add(10*time.Minute)) || last != 4 || w.extensions != maxExtensions {
		t.Fatalf("active lease left deadline=%s last=%v extensions=%d", deadlineOf(w), last, w.extensions)
	}
	w.leaseUntil = now.Add(time.Second)
	if got := w.expire(now, 9, &last); got != kept || !deadlineOf(w).Equal(now.Add(pollSlice)) || last != 9 {
		t.Fatalf("short lease expire() = %d deadline=%s", got, deadlineOf(w))
	}
	short := newWatch(100*time.Millisecond, RestartExit)
	at := short.at.Add(time.Second)
	short.leaseUntil = at.Add(50 * time.Millisecond)
	if got := short.expire(at, 0, &last); got != kept || !deadlineOf(short).Equal(at.Add(100*time.Millisecond)) {
		t.Fatalf("short timeout lease expire() = %d deadline=%s", got, deadlineOf(short))
	}
}

// TestAnEndedLeaseNoLongerProtects verifies expired leases without CPU progress trigger firing.
func TestAnEndedLeaseNoLongerProtects(t *testing.T) {
	for _, ended := range []time.Duration{-time.Second, 0} {
		w := newWatch(time.Minute, RestartExit)
		now := w.at.Add(2 * time.Minute)
		w.leaseUntil, w.phase = now.Add(ended), "short_phase"
		last := 3.0
		if got := w.expire(now, 3, &last); got != fired || stageOf(w) != stageFiring {
			t.Fatalf("ended lease (%s) expire() = %d, want fired", -ended, got)
		}
	}
}

// TestProcessorProgressEarnsThreeExtensions verifies CPU progress grants at most maxExtensions extensions before firing.
func TestProcessorProgressEarnsThreeExtensions(t *testing.T) {
	w := newWatch(time.Minute, RestartExit)
	now := w.at.Add(time.Minute)
	last, cpu := 2.0, 2.0
	for i := 1; i <= maxExtensions; i++ {
		cpu++
		if got := w.expire(now, cpu, &last); got != kept {
			t.Fatalf("expiry %d with CPU progress = %d, want kept", i, got)
		}
		if w.extensions != i || last != cpu || !deadlineOf(w).Equal(now.Add(time.Minute)) {
			t.Fatalf("extension %d: extensions=%d last=%v deadline=%s", i, w.extensions, last, deadlineOf(w))
		}
		now = now.Add(time.Minute)
	}
	cpu += 10
	if got := w.expire(now, cpu, &last); got != fired || w.extensions != maxExtensions {
		t.Fatalf("expiry after %d extensions = %d (extensions=%d), want fired", maxExtensions, got, w.extensions)
	}
}

// TestNoProcessorProgressFires verifies insufficient or unavailable CPU progress triggers firing.
func TestNoProcessorProgressFires(t *testing.T) {
	for _, c := range []struct{ last, cpu float64 }{{2, 2.5}, {2, 2}, {2, 1}, {-1, 10}, {2, -1}, {-1, -1}} {
		w := newWatch(time.Minute, RestartExit)
		last := c.last
		if got := w.expire(w.at.Add(2*time.Minute), c.cpu, &last); got != fired || w.extensions != 0 {
			t.Errorf("expire(%v -> %v) = %d (extensions=%d), want fired", c.last, c.cpu, got, w.extensions)
		}
	}
}

// TestADisarmBeforeTheFireWins verifies disarm/fire stage transitions are mutually exclusive.
func TestADisarmBeforeTheFireWins(t *testing.T) {
	w := newWatch(time.Minute, RestartExit)
	w.disarm()
	last := 0.0
	if got := w.expire(w.at.Add(2*time.Minute), 0, &last); got != gone || stageOf(w) != stageDisarmed {
		t.Fatalf("disarmed watch expire() = %d stage=%d, want gone", got, stageOf(w))
	}
	f := newWatch(time.Minute, RestartExit)
	if got := f.expire(f.at.Add(2*time.Minute), 0, &last); got != fired {
		t.Fatalf("armed watch expire() = %d, want fired", got)
	}
	f.disarm()
	f.disarm()
	if stageOf(f) != stageFiring {
		t.Fatalf("disarm after fire changed stage to %d", stageOf(f))
	}
}

// TestTheWatchWaitsOutALease verifies the monitor goroutine updates the deadline to the lease end instead of firing.
func TestTheWatchWaitsOutALease(t *testing.T) {
	w := newWatch(50*time.Millisecond, RestartExit)
	w.lease(time.Minute, "sessions_repair")
	watching(t, w)
	until, _, _ := leaseOf(w)
	limit := time.Now().Add(2 * time.Second)
	for !deadlineOf(w).Equal(until) {
		if time.Now().After(limit) {
			t.Fatalf("deadline = %s, want lease end %s", deadlineOf(w), until)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, live := w.left(time.Now()); !live || !w.alive() {
		t.Fatal("watch stopped waiting while lease is active")
	}
}

// TestTheWatchFollowsAKick verifies the monitor goroutine honors deadlines extended by Kick.
func TestTheWatchFollowsAKick(t *testing.T) {
	w := newWatch(50*time.Millisecond, RestartExit)
	w.kick(time.Minute)
	watching(t, w)
	time.Sleep(200 * time.Millisecond)
	if left, live := w.left(time.Now()); !live || !w.alive() || left < 30*time.Second {
		t.Fatal("watch did not stay alive after kick")
	}
}

// TestTheProcessContextEndsTheWatchdog verifies canceling the process context permanently disarms the watchdog.
func TestTheProcessContextEndsTheWatchdog(t *testing.T) {
	quiet(t)
	s := NewStartup()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = WithStartup(ctx, s)
	if StartupOf(ctx) != s {
		t.Fatal("StartupOf() did not return attached watchdog")
	}
	if !s.Arm(time.Minute) {
		t.Fatal("Arm() returned false")
	}
	w := s.current()
	cancel()
	finished(t, w)
	if s.current() != nil || s.Arm(time.Minute) {
		t.Fatal("watchdog re-armed after process context cancellation")
	}
}

// TestTheSettingsDecideTheWatchdog verifies Configure applies settings while respecting env overrides and preserving active leases.
func TestTheSettingsDecideTheWatchdog(t *testing.T) {
	quiet(t)
	_, cfg := settings(t)
	set := func(key string, value any) {
		t.Helper()
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		setting any
		want    time.Duration
	}{{120, 120 * time.Second}, {5, startupLeast}, {0, startupDefault}, {-30, startupDefault}} {
		set(launchconfig.StartupTimeout, c.setting)
		s, first := armed(t, time.Minute)
		s.Lease(10*time.Minute, "sessions_schema")
		s.Configure(cfg)
		w := s.current()
		if w == nil || w == first || w.timeout != c.want {
			t.Fatalf("Configure(%v) timeout=%v, want %s", c.setting, w, c.want)
		}
		finished(t, first)
		if until, phase, leases := leaseOf(w); phase != "sessions_schema" || leases != 1 || until.Before(time.Now().Add(9*time.Minute)) {
			t.Fatalf("inherited lease end=%s phase=%q count=%d", until, phase, leases)
		}
		near(t, "reconfigured deadline", deadlineOf(w), time.Now().Add(c.want))
		s.Disarm()
		finished(t, w)
	}

	set(launchconfig.StartupWatchdog, false)
	t.Setenv(startupVariable, "1")
	s, _ := armed(t, time.Minute)
	s.Configure(cfg)
	if s.current() == nil {
		t.Fatal("config disabled watchdog despite env override")
	}
	unset(t, startupVariable)
	s.Configure(cfg)
	if s.current() != nil || s.Arm(time.Minute) {
		t.Fatal("config did not permanently disable watchdog")
	}

	set(launchconfig.StartupWatchdog, true)
	t.Setenv(startupTimeoutVariable, "60")
	s, first := armed(t, 0)
	s.Configure(cfg)
	if s.current() != first || first.timeout != time.Minute {
		t.Fatal("config replaced watch despite timeout env override")
	}
	idle := NewStartup()
	idle.Configure(cfg)
	w := idle.current()
	if w == nil || w.timeout != time.Minute {
		t.Fatal("unarmed watchdog did not arm with env timeout")
	}
	idle.Disarm()
	finished(t, w)
	t.Setenv(startupVariable, "no")
	s.Configure(cfg)
	if s.current() != nil {
		t.Fatal("config left watchdog active despite disable env override")
	}
	finished(t, first)
}

// TestTheFireRecordDescribesTheWatch verifies JSON fire record formatting and field values.
func TestTheFireRecordDescribesTheWatch(t *testing.T) {
	w := newWatch(90*time.Second, 42)
	w.lease(time.Minute, "sessions_repair")
	w.lease(time.Minute, "")
	w.extensions = 2
	now := w.at.Add(1500*time.Millisecond + 400*time.Microsecond)
	line := string(w.record(now))
	if !strings.HasPrefix(line, `{"ts": "`+isoformat(now)+`", "tag": "startup_watchdog.fired", "pid": `) ||
		!strings.HasSuffix(line, `"last_lease_phase": "sessions_repair", "exit_code": 42}`+"\n") {
		t.Fatalf("fire record = %q", line)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"pid": float64(os.Getpid()), "timeout_s": 90.0, "elapsed_s": 1.5, "extensions": 2.0,
		"lease_count": 2.0, "last_lease_phase": "sessions_repair", "exit_code": 42.0} {
		if got[key] != want {
			t.Errorf("record[%s] = %v, want %v", key, got[key], want)
		}
	}
	bare := newWatch(time.Minute, RestartExit)
	var plain map[string]any
	if err := json.Unmarshal(bare.record(bare.at), &plain); err != nil {
		t.Fatal(err)
	}
	if phase, ok := plain["last_lease_phase"]; !ok || phase != nil || plain["exit_code"] != float64(RestartExit) ||
		plain["timeout_s"] != 60.0 || plain["lease_count"] != 0.0 {
		t.Fatalf("bare watch record = %v", plain)
	}
}

// TestTimesAreWrittenLikePython verifies UTC ISO formatting with optional microseconds.
func TestTimesAreWrittenLikePython(t *testing.T) {
	east := time.FixedZone("east", 3*60*60)
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 8, 12, 34, 56, 123456789, time.UTC), "2026-12-08T12:34:56.123456+00:00"},
		{time.Date(2026, 12, 8, 12, 34, 56, 0, time.UTC), "2026-12-08T12:34:56+00:00"},
		{time.Date(2026, 12, 8, 12, 34, 56, 999, time.UTC), "2026-12-08T12:34:56+00:00"},
		{time.Date(2026, 12, 8, 15, 34, 56, 5000, east), "2026-12-08T12:34:56.000005+00:00"},
	} {
		if got := isoformat(c.at); got != c.want {
			t.Errorf("isoformat(%s) = %q, want %q", c.at, got, c.want)
		}
	}
}

// TestTheDumpKeepsTheRecordAndTheStacks verifies dump writing, appending, and rotation to startup-watchdog.log.1.
func TestTheDumpKeepsTheRecordAndTheStacks(t *testing.T) {
	logs := filepath.Join(t.TempDir(), "logs")
	path := filepath.Join(logs, dumpFile)
	w := newWatch(time.Minute, RestartExit)
	w.lease(time.Minute, "brief_phase")
	dump(logs, w.record(time.Now()))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	var record map[string]any
	if err := json.Unmarshal([]byte(first), &record); err != nil || record["tag"] != "startup_watchdog.fired" ||
		record["last_lease_phase"] != "brief_phase" {
		t.Fatalf("first dump line = %q", first)
	}
	if !strings.Contains(rest, "goroutine ") || !strings.Contains(rest, "TestTheDumpKeepsTheRecordAndTheStacks") {
		t.Fatal("dump missing goroutine stacks")
	}
	dump(logs, w.record(time.Now()))
	if again, err := os.ReadFile(path); err != nil || strings.Count(string(again), `"tag": "startup_watchdog.fired"`) != 2 {
		t.Fatal("second dump did not append")
	}
	if err := os.WriteFile(path, make([]byte, dumpMost+1), 0o600); err != nil {
		t.Fatal(err)
	}
	dump(logs, w.record(time.Now()))
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != dumpMost+1 {
		t.Fatal("oversized dump did not rotate to startup-watchdog.log.1")
	}
	if fresh, err := os.ReadFile(path); err != nil || !strings.HasPrefix(string(fresh), `{"ts": "`) {
		t.Fatal("rotated dump missing JSON header line")
	}
}

// TestADumpThatCannotBeWrittenIsSkipped verifies uncreatable dump directories are ignored without failing.
func TestADumpThatCannotBeWrittenIsSkipped(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dump(filepath.Join(blocked, "logs"), newWatch(time.Minute, RestartExit).record(time.Now()))
	if _, err := os.Stat(filepath.Join(blocked, "logs")); err == nil {
		t.Fatal("dump created directory under regular file")
	}
}

// TestTheExitIsRecorded verifies mark records exit code and reason and recovers from panics or nil callbacks.
func TestTheExitIsRecorded(t *testing.T) {
	var code int
	var reason string
	mark(func(c int, r string) { code, reason = c, r }, RestartExit)
	if code != RestartExit || reason != StartupStalled {
		t.Fatalf("mark() recorded code=%d reason=%q", code, reason)
	}
	mark(func(int, string) { panic("record failed") }, RestartExit)
	mark(nil, RestartExit)
}

// TestTheEscortEndsOnceTheFireFinished verifies escort returns when w.done closes.
func TestTheEscortEndsOnceTheFireFinished(t *testing.T) {
	w := newWatch(time.Minute, RestartExit)
	returned := make(chan struct{})
	go func() {
		w.escort()
		close(returned)
	}()
	close(w.done)
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("escort did not return after w.done closed")
	}
}

// TestTheFirePathFindsTheLogsFolder verifies homeLogs resolves ICEBATH_HOME/logs.
func TestTheFirePathFindsTheLogsFolder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(home.Variable, dir)
	if got := homeLogs(); got != filepath.Join(dir, "logs") {
		t.Fatalf("homeLogs() = %q, want %q", got, filepath.Join(dir, "logs"))
	}
}

// TestStartsWithinTheWindowCount verifies started counts timestamps within window and excludes older ones.
func TestStartsWithinTheWindowCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", startsFile)
	now := time.Unix(1_800_000_000, 0)
	for i := 1; i <= 7; i++ {
		count, err := started(path, 5, 2*time.Minute, now.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if count != i {
			t.Fatalf("start %d count = %d, want %d", i, count, i)
		}
	}
	if count, err := started(path, 5, 2*time.Minute, now.Add(time.Hour)); err != nil || count != 1 {
		t.Fatalf("isolated start count = %d, want 1", count)
	}
}

// TestTheLedgerStaysBounded verifies the ledger retains at most max(limit*4, startsKept) entries.
func TestTheLedgerStaysBounded(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	for _, c := range []struct{ limit, want int }{{5, startsKept}, {20, 80}} {
		path := filepath.Join(dir, strconv.Itoa(c.limit), startsFile)
		for i := range 90 {
			if _, err := started(path, c.limit, time.Minute, now.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		if len(lines) != c.want || lines[len(lines)-1] != strconv.FormatInt(now.Add(89*time.Second).Unix(), 10) {
			t.Fatalf("limit=%d retained %d lines ending %q", c.limit, len(lines), lines[len(lines)-1])
		}
	}
}

// TestTheLedgerSkipsWhatIsNotAStart verifies invalid lines, BOMs, and non-finite values are discarded from the ledger.
func TestTheLedgerSkipsWhatIsNotAStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), startsFile)
	now := time.Unix(1_800_000_000, 0)
	old := strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)
	recent := strconv.FormatInt(now.Add(-time.Second).Unix(), 10)
	text := string(rune(0xfeff)) + old + "\n\n soon \ninf\nNaN\n" + recent + "\r\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	count, err := started(path, 5, time.Minute, now)
	if err != nil || count != 2 {
		t.Fatalf("started() count = %d, want 2", count)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := old + "\n" + recent + "\n" + strconv.FormatInt(now.Unix(), 10) + "\n"; string(data) != want {
		t.Fatalf("ledger = %q, want %q", data, want)
	}
}

// TestTheBackoffDoublesUpToFiveMinutes verifies exponential backoff progression and 5-minute cap.
func TestTheBackoffDoublesUpToFiveMinutes(t *testing.T) {
	for _, c := range []struct {
		count int
		want  time.Duration
	}{{6, 10 * time.Second}, {7, 20 * time.Second}, {8, 40 * time.Second}, {9, 80 * time.Second}, {10, 160 * time.Second},
		{11, stormCap}, {12, stormCap}, {1000, stormCap}} {
		if got := backoff(c.count, 5); got != c.want {
			t.Errorf("backoff(%d, 5) = %s, want %s", c.count, got, c.want)
		}
	}
}

// TestStormKicksTheWatchdogAndWaits verifies restart-loop detection kicks the watchdog, cancels cleanly with ctx, and respects zero limit.
func TestStormKicksTheWatchdogAndWaits(t *testing.T) {
	quiet(t)
	l, cfg := settings(t)
	if err := cfg.Set(launchconfig.RespawnStarts, 2); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.Dir(), "logs", startsFile)
	for range 2 {
		if _, err := started(path, 2, 2*time.Minute, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	s, w := armed(t, time.Minute)
	ctx, cancel := context.WithCancel(WithStartup(context.Background(), s))
	cancel()
	began := time.Now()
	l.Storm(ctx)
	if time.Since(began) > 2*time.Second {
		t.Fatal("Storm() continued waiting after context cancellation")
	}
	near(t, "kicked deadline", deadlineOf(w), time.Now().Add(time.Minute+10*time.Second))
	lines := func() int {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
	if got := lines(); got != 3 {
		t.Fatalf("ledger lines = %d, want 3", got)
	}
	if err := cfg.Set(launchconfig.RespawnStarts, 10); err != nil {
		t.Fatal(err)
	}
	began = time.Now()
	l.Storm(context.Background())
	if time.Since(began) > 2*time.Second || lines() != 4 {
		t.Fatal("start within limit waited or was not recorded")
	}
	if err := cfg.Set(launchconfig.RespawnStarts, 0); err != nil {
		t.Fatal(err)
	}
	l.Storm(context.Background())
	if got := lines(); got != 4 {
		t.Fatalf("zero limit modified ledger: got %d lines, want 4", got)
	}
}
