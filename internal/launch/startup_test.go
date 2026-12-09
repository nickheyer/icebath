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

	"github.com/nickheyer/icebath/v2/internal/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
)

// unset removes the variable for the test and restores its value when the test ends
func unset(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// quiet removes both watchdog variables, so the environment that runs the tests never decides a result
func quiet(t *testing.T) {
	t.Helper()
	unset(t, startupVariable)
	unset(t, startupTimeoutVariable)
}

// near fails the test when got is more than a second away from want
func near(t *testing.T, what string, got, want time.Time) {
	t.Helper()
	if d := got.Sub(want); d > time.Second || d < -time.Second {
		t.Fatalf("%s is %s, which is %s away from %s", what, got, d, want)
	}
}

// finished waits for the watch's waiting goroutine to return
func finished(t *testing.T, w *watch) {
	t.Helper()
	select {
	case <-w.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("The waiting goroutine still runs after the watchdog disarmed.")
	}
}

// armed returns a new Startup armed with the timeout and its watch. The watchdog disarms when the test ends
func armed(t *testing.T, timeout time.Duration) (*Startup, *watch) {
	t.Helper()
	s := NewStartup()
	if !s.Arm(timeout) {
		t.Fatal("The watchdog did not arm.")
	}
	w := s.current()
	t.Cleanup(func() {
		s.Disarm()
		finished(t, w)
	})
	return s, w
}

// watching runs the watch on a waiting goroutine the way Arm does. The watchdog disarms when the test ends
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

// deadlineOf returns the watch's current deadline
func deadlineOf(w *watch) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deadline
}

// leaseOf returns the lease end, the last named phase and the lease count of the watch
func leaseOf(w *watch) (time.Time, string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.leaseUntil, w.phase, w.leases
}

// stageOf returns the watch's stage
func stageOf(w *watch) stage {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stage
}

// settings returns a launch over settings that belong to the test, in a folder that no administrator manages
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

// The variable turns the watchdog off only with 0, false, no or off, in any case and with spaces around the value. Every other value
// leaves the watchdog on, and so does a missing variable
func TestTheVariableTurnsTheWatchdogOff(t *testing.T) {
	for _, value := range []string{"0", "false", "no", "off", "FALSE", "Off", " off "} {
		t.Setenv(startupVariable, value)
		if !StartupDisabled() {
			t.Errorf("%q leaves the watchdog on.", value)
		}
	}
	for _, value := range []string{"", "1", "true", "yes", "later"} {
		t.Setenv(startupVariable, value)
		if StartupDisabled() {
			t.Errorf("%q turns the watchdog off.", value)
		}
	}
	unset(t, startupVariable)
	if StartupDisabled() {
		t.Error("A missing variable turns the watchdog off.")
	}
}

// The timeout variable counts seconds the way Python's float reads them. A missing, blank, unreadable, zero or negative value gives 5
// minutes, a value under 30 seconds gives 30 seconds, and an infinite value saturates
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
			t.Errorf("%q gives a timeout of %s, not %s.", c.value, got, c.want)
		}
	}
	unset(t, startupTimeoutVariable)
	if got := StartupTimeout(); got != startupDefault {
		t.Errorf("A missing variable gives a timeout of %s, not %s.", got, startupDefault)
	}
	if RestartExit != 75 || StartupStalled != "startup_watchdog" {
		t.Errorf("The watchdog exits with %d and reason %q, not 75 and startup_watchdog.", RestartExit, StartupStalled)
	}
}

// Arm starts one watch, a second Arm keeps that watch, and Disarm ends the waiting goroutine at once, well before its next deadline
// check. Disarm is idempotent, and an Arm after it starts a fresh watch
func TestArmStartsOneWatchUntilDisarm(t *testing.T) {
	quiet(t)
	s := NewStartup()
	if !s.Arm(time.Minute) {
		t.Fatal("The watchdog did not arm.")
	}
	first := s.current()
	if first == nil || !first.alive() || stageOf(first) != stageArmed {
		t.Fatal("The armed watchdog has no running watch.")
	}
	if !s.Arm(2*time.Minute) || s.current() != first || first.timeout != time.Minute {
		t.Fatal("A second Arm replaced the armed watch.")
	}
	s.Disarm()
	finished(t, first)
	if stageOf(first) != stageDisarmed || s.current() != nil {
		t.Fatal("Disarm left the watch armed.")
	}
	s.Disarm()
	if !s.Arm(time.Minute) {
		t.Fatal("The watchdog did not arm again after Disarm.")
	}
	second := s.current()
	if second == first || !second.alive() {
		t.Fatal("The second Arm did not start a fresh watch.")
	}
	s.Disarm()
	finished(t, second)
}

// An explicit timeout has no floor, and a zero timeout takes the timeout that the variable sets, under the variable rule
func TestArmTakesTheTimeoutItIsGiven(t *testing.T) {
	quiet(t)
	if _, w := armed(t, 20*time.Second); w.timeout != 20*time.Second {
		t.Errorf("An explicit timeout of 20s gives %s.", w.timeout)
	}
	if _, w := armed(t, 0); w.timeout != startupDefault {
		t.Errorf("A zero timeout without the variable gives %s, not %s.", w.timeout, startupDefault)
	}
	t.Setenv(startupTimeoutVariable, "120")
	if _, w := armed(t, 0); w.timeout != 120*time.Second {
		t.Errorf("A zero timeout with the variable at 120 gives %s.", w.timeout)
	}
	t.Setenv(startupTimeoutVariable, "5")
	if _, w := armed(t, -time.Second); w.timeout != startupLeast {
		t.Errorf("A negative timeout with the variable at 5 gives %s, not %s.", w.timeout, startupLeast)
	}
}

// The variable keeps the watchdog from arming. Every method is safe on a Startup that is not armed and on a nil Startup, and a context
// without a watchdog gives nil
func TestAWatchdogThatIsNotArmedDoesNothing(t *testing.T) {
	quiet(t)
	t.Setenv(startupVariable, "off")
	s := NewStartup()
	if s.Arm(time.Minute) || s.current() != nil {
		t.Fatal("The watchdog armed while the variable turns it off.")
	}
	s.Kick(time.Minute)
	s.Lease(time.Minute, "sessions_schema")
	s.Disarm()
	var none *Startup
	if none.Arm(time.Minute) {
		t.Fatal("A nil watchdog armed.")
	}
	none.Kick(time.Minute)
	none.Lease(time.Minute, "sessions_schema")
	none.Logs(t.TempDir())
	none.Recording(func(int, string) {})
	none.Configure(nil)
	none.Disarm()
	if StartupOf(context.Background()) != nil {
		t.Fatal("A context without a watchdog gives a watchdog.")
	}
}

// Kick moves the deadline to now plus the timeout plus the extra. A negative extra counts as zero, and an extra too long for a duration
// saturates
func TestKickMovesTheDeadline(t *testing.T) {
	quiet(t)
	s, w := armed(t, time.Minute)
	s.Kick(time.Hour)
	near(t, "The kicked deadline", deadlineOf(w), time.Now().Add(time.Minute+time.Hour))
	s.Kick(-time.Hour)
	near(t, "The deadline after a negative kick", deadlineOf(w), time.Now().Add(time.Minute))
	s.Kick(math.MaxInt64)
	if far := time.Now().Add(200 * 365 * 24 * time.Hour); !deadlineOf(w).After(far) {
		t.Fatalf("The deadline after a kick past the duration range is %s.", deadlineOf(w))
	}
}

// A lease is capped at 15 minutes, a later and shorter lease never shortens it, an empty phase keeps the named phase, and a duration of
// zero or less is ignored
func TestLeaseIsCappedAndNeverShortened(t *testing.T) {
	quiet(t)
	s, w := armed(t, time.Minute)
	s.Lease(math.MaxInt64, "sessions_repair")
	until, phase, leases := leaseOf(w)
	near(t, "The capped lease end", until, time.Now().Add(leaseMost))
	if phase != "sessions_repair" || leases != 1 {
		t.Fatalf("The first lease left the phase %q and the count %d.", phase, leases)
	}
	s.Lease(time.Second, "")
	if end, named, count := leaseOf(w); !end.Equal(until) || named != "sessions_repair" || count != 2 {
		t.Fatalf("A shorter lease without a phase left the end %s, the phase %q and the count %d.", end, named, count)
	}
	s.Lease(0, "zero")
	s.Lease(-time.Minute, "negative")
	if end, named, count := leaseOf(w); !end.Equal(until) || named != "sessions_repair" || count != 2 {
		t.Fatalf("A lease of zero or less changed the lease to the end %s, the phase %q and the count %d.", end, named, count)
	}
}

// A current lease wins at the deadline, also with zero processor progress and with every processor extension spent: the deadline moves
// to the lease end, or one deadline check ahead when the lease ends sooner, and the next window starts at the current reading
func TestALeaseKeepsAnExpiredWatchWaiting(t *testing.T) {
	w := newWatch(time.Minute, RestartExit)
	now := w.at.Add(2 * time.Minute)
	w.leaseUntil, w.phase = now.Add(10*time.Minute), "sessions_schema"
	w.extensions = maxExtensions
	last := 4.0
	if got := w.expire(now, 4, &last); got != kept {
		t.Fatalf("A current lease gives the outcome %d, not kept.", got)
	}
	if !deadlineOf(w).Equal(now.Add(10*time.Minute)) || last != 4 || w.extensions != maxExtensions {
		t.Fatalf("A current lease left the deadline %s, the reading %v and %d extensions.", deadlineOf(w), last, w.extensions)
	}
	w.leaseUntil = now.Add(time.Second)
	if got := w.expire(now, 9, &last); got != kept || !deadlineOf(w).Equal(now.Add(pollSlice)) || last != 9 {
		t.Fatalf("A lease that ends within the next check gives %d and the deadline %s.", got, deadlineOf(w))
	}
	short := newWatch(100*time.Millisecond, RestartExit)
	at := short.at.Add(time.Second)
	short.leaseUntil = at.Add(50 * time.Millisecond)
	if got := short.expire(at, 0, &last); got != kept || !deadlineOf(short).Equal(at.Add(100*time.Millisecond)) {
		t.Fatalf("A lease on a watch with a short timeout gives %d and the deadline %s.", got, deadlineOf(short))
	}
}

// A lease that ended no longer protects the watch: with no processor progress the watch claims the fire transition
func TestAnEndedLeaseNoLongerProtects(t *testing.T) {
	for _, ended := range []time.Duration{-time.Second, 0} {
		w := newWatch(time.Minute, RestartExit)
		now := w.at.Add(2 * time.Minute)
		w.leaseUntil, w.phase = now.Add(ended), "short_phase"
		last := 3.0
		if got := w.expire(now, 3, &last); got != fired || stageOf(w) != stageFiring {
			t.Fatalf("A lease that ended %s before the check gives %d.", -ended, got)
		}
	}
}

// Processor progress of at least a second per window earns three extensions, one timeout each, and the fourth expiry fires even while the
// processor stays busy
func TestProcessorProgressEarnsThreeExtensions(t *testing.T) {
	w := newWatch(time.Minute, RestartExit)
	now := w.at.Add(time.Minute)
	last, cpu := 2.0, 2.0
	for i := 1; i <= maxExtensions; i++ {
		cpu++
		if got := w.expire(now, cpu, &last); got != kept {
			t.Fatalf("Expiry %d with a second of processor progress gives %d, not kept.", i, got)
		}
		if w.extensions != i || last != cpu || !deadlineOf(w).Equal(now.Add(time.Minute)) {
			t.Fatalf("Extension %d left %d extensions, the reading %v and the deadline %s.", i, w.extensions, last, deadlineOf(w))
		}
		now = now.Add(time.Minute)
	}
	cpu += 10
	if got := w.expire(now, cpu, &last); got != fired || w.extensions != maxExtensions {
		t.Fatalf("The expiry after %d extensions gives %d with %d extensions.", maxExtensions, got, w.extensions)
	}
}

// A window that adds less than a second of processor time counts as no progress, and so does a missing reading at either end of the
// window
func TestNoProcessorProgressFires(t *testing.T) {
	for _, c := range []struct{ last, cpu float64 }{{2, 2.5}, {2, 2}, {2, 1}, {-1, 10}, {2, -1}, {-1, -1}} {
		w := newWatch(time.Minute, RestartExit)
		last := c.last
		if got := w.expire(w.at.Add(2*time.Minute), c.cpu, &last); got != fired || w.extensions != 0 {
			t.Errorf("A window from %v to %v gives %d with %d extensions, not a fire.", c.last, c.cpu, got, w.extensions)
		}
	}
}

// A disarm that lands after the deadline passed and before the watch claims the fire transition wins, and the watch stays disarmed. A
// fire that claimed the watch first keeps firing through a later disarm
func TestADisarmBeforeTheFireWins(t *testing.T) {
	w := newWatch(time.Minute, RestartExit)
	w.disarm()
	last := 0.0
	if got := w.expire(w.at.Add(2*time.Minute), 0, &last); got != gone || stageOf(w) != stageDisarmed {
		t.Fatalf("A disarmed watch gives %d at its deadline and the stage %d.", got, stageOf(w))
	}
	f := newWatch(time.Minute, RestartExit)
	if got := f.expire(f.at.Add(2*time.Minute), 0, &last); got != fired {
		t.Fatalf("An armed watch without progress gives %d, not fired.", got)
	}
	f.disarm()
	f.disarm()
	if stageOf(f) != stageFiring {
		t.Fatalf("A disarm after the fire claim moved the watch to the stage %d.", stageOf(f))
	}
}

// The waiting goroutine honours a lease past the deadline: it moves the deadline to the lease end and keeps waiting instead of firing
func TestTheWatchWaitsOutALease(t *testing.T) {
	w := newWatch(50*time.Millisecond, RestartExit)
	w.lease(time.Minute, "sessions_repair")
	watching(t, w)
	until, _, _ := leaseOf(w)
	limit := time.Now().Add(2 * time.Second)
	for !deadlineOf(w).Equal(until) {
		if time.Now().After(limit) {
			t.Fatalf("The waiting goroutine left the deadline at %s instead of the lease end %s.", deadlineOf(w), until)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, live := w.left(time.Now()); !live || !w.alive() {
		t.Fatal("The watch stopped waiting while its lease is current.")
	}
}

// The waiting goroutine follows a kick: a deadline that a kick moved past the first deadline keeps the watch waiting
func TestTheWatchFollowsAKick(t *testing.T) {
	w := newWatch(50*time.Millisecond, RestartExit)
	w.kick(time.Minute)
	watching(t, w)
	time.Sleep(200 * time.Millisecond)
	if left, live := w.left(time.Now()); !live || !w.alive() || left < 30*time.Second {
		t.Fatal("The watch did not keep waiting after the kick.")
	}
}

// The process context carries the watchdog. When the context ends, the watchdog disarms and never arms again
func TestTheProcessContextEndsTheWatchdog(t *testing.T) {
	quiet(t)
	s := NewStartup()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = WithStartup(ctx, s)
	if StartupOf(ctx) != s {
		t.Fatal("The context does not carry the watchdog.")
	}
	if !s.Arm(time.Minute) {
		t.Fatal("The watchdog did not arm.")
	}
	w := s.current()
	cancel()
	finished(t, w)
	if s.current() != nil || s.Arm(time.Minute) {
		t.Fatal("The watchdog armed again after the process context ended.")
	}
}

// The settings decide the watchdog when no variable does. The timeout setting arms a fresh watch under the variable rule, with the
// deadline counted from now and a current lease carried over. The switch turns the watchdog off for good. A variable wins over each
// setting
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
			t.Fatalf("The timeout setting %v did not arm a fresh watch with a timeout of %s.", c.setting, c.want)
		}
		finished(t, first)
		if until, phase, leases := leaseOf(w); phase != "sessions_schema" || leases != 1 || until.Before(time.Now().Add(9*time.Minute)) {
			t.Fatalf("The fresh watch has the lease end %s, the phase %q and the count %d.", until, phase, leases)
		}
		near(t, "The fresh deadline", deadlineOf(w), time.Now().Add(c.want))
		s.Disarm()
		finished(t, w)
	}

	set(launchconfig.StartupWatchdog, false)
	t.Setenv(startupVariable, "1")
	s, _ := armed(t, time.Minute)
	s.Configure(cfg)
	if s.current() == nil {
		t.Fatal("The switch turned the watchdog off while the variable turns it on.")
	}
	unset(t, startupVariable)
	s.Configure(cfg)
	if s.current() != nil || s.Arm(time.Minute) {
		t.Fatal("The switch did not turn the watchdog off for good.")
	}

	set(launchconfig.StartupWatchdog, true)
	t.Setenv(startupTimeoutVariable, "60")
	s, first := armed(t, 0)
	s.Configure(cfg)
	if s.current() != first || first.timeout != time.Minute {
		t.Fatal("The timeout setting replaced a watch while the variable sets the timeout.")
	}
	idle := NewStartup()
	idle.Configure(cfg)
	w := idle.current()
	if w == nil || w.timeout != time.Minute {
		t.Fatal("A watchdog that was not armed did not arm with the timeout that the variable sets.")
	}
	idle.Disarm()
	finished(t, w)
	t.Setenv(startupVariable, "no")
	s.Configure(cfg)
	if s.current() != nil {
		t.Fatal("The settings kept the watchdog on while the variable turns it off.")
	}
	finished(t, first)
}

// The fire record is one JSON line with its keys in a fixed order and Python's separators. It contains the timeout, the elapsed time
// rounded to milliseconds, the extensions, the leases, the last named phase and the exit code, and a null phase when no lease named a
// phase
func TestTheFireRecordDescribesTheWatch(t *testing.T) {
	w := newWatch(90*time.Second, 42)
	w.lease(time.Minute, "sessions_repair")
	w.lease(time.Minute, "")
	w.extensions = 2
	now := w.at.Add(1500*time.Millisecond + 400*time.Microsecond)
	line := string(w.record(now))
	if !strings.HasPrefix(line, `{"ts": "`+isoformat(now)+`", "tag": "startup_watchdog.fired", "pid": `) ||
		!strings.HasSuffix(line, `"last_lease_phase": "sessions_repair", "exit_code": 42}`+"\n") {
		t.Fatalf("The fire record is %q.", line)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"pid": float64(os.Getpid()), "timeout_s": 90.0, "elapsed_s": 1.5, "extensions": 2.0,
		"lease_count": 2.0, "last_lease_phase": "sessions_repair", "exit_code": 42.0} {
		if got[key] != want {
			t.Errorf("The record has %s %v, not %v.", key, got[key], want)
		}
	}
	bare := newWatch(time.Minute, RestartExit)
	var plain map[string]any
	if err := json.Unmarshal(bare.record(bare.at), &plain); err != nil {
		t.Fatal(err)
	}
	if phase, ok := plain["last_lease_phase"]; !ok || phase != nil || plain["exit_code"] != float64(RestartExit) ||
		plain["timeout_s"] != 60.0 || plain["lease_count"] != 0.0 {
		t.Fatalf("A watch without leases records %v.", plain)
	}
}

// Times are written in UTC like Python's isoformat: microseconds only when they are not zero, and a +00:00 offset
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
			t.Errorf("%s is written %q, not %q.", c.at, got, c.want)
		}
	}
}

// The dump has the record as its first line and every goroutine stack after it, and a second fire appends. A dump file past its size
// limit moves to startup-watchdog.log.1 before the next fire appends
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
		t.Fatalf("The first dump line is %q.", first)
	}
	if !strings.Contains(rest, "goroutine ") || !strings.Contains(rest, "TestTheDumpKeepsTheRecordAndTheStacks") {
		t.Fatal("The dump does not have the goroutine stacks after the record.")
	}
	dump(logs, w.record(time.Now()))
	if again, err := os.ReadFile(path); err != nil || strings.Count(string(again), `"tag": "startup_watchdog.fired"`) != 2 {
		t.Fatal("A second fire did not append its record to the dump.")
	}
	if err := os.WriteFile(path, make([]byte, dumpMost+1), 0o600); err != nil {
		t.Fatal(err)
	}
	dump(logs, w.record(time.Now()))
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != dumpMost+1 {
		t.Fatal("The full dump file did not move to startup-watchdog.log.1.")
	}
	if fresh, err := os.ReadFile(path); err != nil || !strings.HasPrefix(string(fresh), `{"ts": "`) {
		t.Fatal("The dump after the move does not start with the record.")
	}
}

// A dump into a folder that cannot be made is skipped without stopping the caller
func TestADumpThatCannotBeWrittenIsSkipped(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dump(filepath.Join(blocked, "logs"), newWatch(time.Minute, RestartExit).record(time.Now()))
	if _, err := os.Stat(filepath.Join(blocked, "logs")); err == nil {
		t.Fatal("A dump made a folder below a file.")
	}
}

// The exit record gets the exit code and the reason, and a record that panics or is missing never stops the exit
func TestTheExitIsRecorded(t *testing.T) {
	var code int
	var reason string
	mark(func(c int, r string) { code, reason = c, r }, RestartExit)
	if code != RestartExit || reason != StartupStalled {
		t.Fatalf("The exit record got the code %d and the reason %q.", code, reason)
	}
	mark(func(int, string) { panic("the record broke") }, RestartExit)
	mark(nil, RestartExit)
}

// The escort ends without exiting once the fire path finished its forensics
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
		t.Fatal("The escort kept waiting after the fire path finished.")
	}
}

// Before main.go sets the logs folder, the fire path finds the logs folder in the icebath folder that ICEBATH_HOME sets
func TestTheFirePathFindsTheLogsFolder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(home.Variable, dir)
	if got := homeLogs(); got != filepath.Join(dir, "logs") {
		t.Fatalf("The fire path found the logs folder %q.", got)
	}
}

// Starts within the window count up to the limit and past it, and a start long after the others counts alone
func TestStartsWithinTheWindowCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", startsFile)
	now := time.Unix(1_800_000_000, 0)
	for i := 1; i <= 7; i++ {
		count, err := started(path, 5, 2*time.Minute, now.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if count != i {
			t.Fatalf("Start %d counts %d starts within the window.", i, count)
		}
	}
	if count, err := started(path, 5, 2*time.Minute, now.Add(time.Hour)); err != nil || count != 1 {
		t.Fatalf("A start an hour later counts %d starts within the window.", count)
	}
}

// The ledger keeps the latest forty start times, or four times the limit when that is more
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
			t.Fatalf("With a limit of %d the ledger keeps %d lines that end with %q.", c.limit, len(lines), lines[len(lines)-1])
		}
	}
}

// A byte order mark, blank lines, text and numbers that are not finite are skipped and dropped from the ledger, and starts older than the
// window do not count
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
		t.Fatalf("The start counts %d starts within the window.", count)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := old + "\n" + recent + "\n" + strconv.FormatInt(now.Unix(), 10) + "\n"; string(data) != want {
		t.Fatalf("The ledger is %q, not %q.", data, want)
	}
}

// The backoff starts at 10 seconds for the first start past the limit, doubles with each further start and stops at 5 minutes
func TestTheBackoffDoublesUpToFiveMinutes(t *testing.T) {
	for _, c := range []struct {
		count int
		want  time.Duration
	}{{6, 10 * time.Second}, {7, 20 * time.Second}, {8, 40 * time.Second}, {9, 80 * time.Second}, {10, 160 * time.Second},
		{11, stormCap}, {12, stormCap}, {1000, stormCap}} {
		if got := backoff(c.count, 5); got != c.want {
			t.Errorf("Start %d with a limit of 5 waits %s, not %s.", c.count, got, c.want)
		}
	}
}

// A start past the limit kicks the startup watchdog by the backoff and waits, and the wait ends early with the context. A start within
// the limit does not wait, and a limit of zero turns the check off and leaves the ledger alone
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
		t.Fatal("The backoff kept waiting after the context ended.")
	}
	near(t, "The kicked deadline", deadlineOf(w), time.Now().Add(time.Minute+10*time.Second))
	lines := func() int {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
	if got := lines(); got != 3 {
		t.Fatalf("The ledger has %d starts, not 3.", got)
	}
	if err := cfg.Set(launchconfig.RespawnStarts, 10); err != nil {
		t.Fatal(err)
	}
	began = time.Now()
	l.Storm(context.Background())
	if time.Since(began) > 2*time.Second || lines() != 4 {
		t.Fatal("A start within the limit waited or was not counted.")
	}
	if err := cfg.Set(launchconfig.RespawnStarts, 0); err != nil {
		t.Fatal(err)
	}
	l.Storm(context.Background())
	if got := lines(); got != 4 {
		t.Fatalf("A limit of zero wrote to the ledger, which has %d starts.", got)
	}
}
