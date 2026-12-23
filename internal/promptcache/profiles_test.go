package promptcache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	promptcacheconfig "github.com/lotekrelay/icebath/v2/internal/promptcache/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// profileOwner wraps fakeOwner to supply per-session profile names in Witness.
type profileOwner struct {
	*fakeOwner
	profiles map[string]string
}

func (o *profileOwner) Witness(session string) Witness {
	w := o.fakeOwner.Witness(session)
	w.Profile = o.profiles[session]
	return w
}

// profiled creates the profile directory and cache subdirectory, returning the profile path.
func profiled(t *testing.T, cfg *config.Config, profile string) string {
	t.Helper()
	dir := cfg.ProfileDir(profile)
	if err := os.MkdirAll(filepath.Join(dir, "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// filesUnder returns sorted file paths with sizes and mtimes under dir.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s %d %d", path, info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// missIn constructs an Observation representing a cache miss within the expected 5m tier.
func missIn(route provider.Route, profile, session string, now time.Time) Observation {
	return Observation{Route: route, Explicit: true, Write: prefix, Gap: time.Minute, Tier: 5 * time.Minute, Known: true, Session: session,
		Profile: profile, Now: now}
}

// Verify route observations are isolated per profile directory and do not leak to other profiles or the active profile.
func TestAnObservationOfOneProfileStaysInItsStore(t *testing.T) {
	h, o := warming(t)
	alpha, beta := profiled(t, h.cfg, "alpha"), profiled(t, h.cfg, "beta")
	own := filepath.Join(h.cfg.ProfileDir("default"), "cache", routesFile)
	route, now := o.route, time.Now()
	betaBefore := filesUnder(t, beta)

	h.routes.Observe(missIn(route, "alpha", "s1", now))
	h.routes.Observe(missIn(route, "alpha", "s2", now))
	if _, err := os.Stat(filepath.Join(alpha, "cache", routesFile)); err != nil {
		t.Fatalf("alpha route store missing: %v", err)
	}
	if after := filesUnder(t, beta); !slices.Equal(after, betaBefore) {
		t.Fatalf("alpha observation modified beta directory: %v", after)
	}
	if _, err := os.Stat(own); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("alpha observation modified active profile store: %v", err)
	}
	if rule := h.routes.In("alpha").WarmingRule(route, true, 5*time.Minute, now); rule != RuleNoCache {
		t.Fatalf("alpha WarmingRule = %q, want %q", rule, RuleNoCache)
	}
	for name, store := range map[string]*Routes{"beta": h.routes.In("beta"), "the active profile": h.routes} {
		if rule := store.WarmingRule(route, true, 5*time.Minute, now); rule != "" {
			t.Errorf("%s store leaked alpha rule: %q", name, rule)
		}
		if data := store.store(); len(data) != 0 {
			t.Errorf("%s store unexpected data: %v", name, data)
		}
	}

	// Observations with empty Profile write to the store's own profile.
	h.routes.In("beta").Observe(missIn(route, "", "s3", now))
	if data := h.routes.In("beta").store(); data[KeyOf(route, true)].Attempts != 1 {
		t.Fatalf("beta store data = %v, want 1 attempt", data)
	}
	if data := h.routes.In("alpha").store(); data[KeyOf(route, true)].Attempts != 2 {
		t.Fatalf("beta observation modified alpha store: %v", data)
	}
}

// Verify Chat observations and keep-alive warming rules stay scoped to the session's profile.
func TestAChatLearnsAndReadsThroughItsSessionsProfile(t *testing.T) {
	h, o := warming(t)
	alpha := profiled(t, h.cfg, "alpha")
	profiled(t, h.cfg, "beta")
	own := filepath.Join(h.cfg.ProfileDir("default"), "cache", routesFile)
	h.owner = &profileOwner{fakeOwner: o, profiles: map[string]string{"sb": "beta", "sa": "alpha"}}
	alphaBefore := filesUnder(t, alpha)

	// Two writes 1m apart record a miss within the declared 5m tier.
	learner := h.Chat("sb")
	start := time.Now().Add(-2 * time.Minute)
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	learner.FoldReply(Fold{Usage: usage, Route: o.route, Sent: turnSent(o.route, start)})
	learner.FoldReply(Fold{Usage: usage, Route: o.route, Sent: turnSent(o.route, start.Add(time.Minute))})
	if data := h.routes.In("beta").store(); data[KeyOf(o.route, true)].Attempts != 1 {
		t.Fatalf("beta store data = %v, want 1 attempt", data)
	}
	if after := filesUnder(t, alpha); !slices.Equal(after, alphaBefore) {
		t.Fatalf("beta session modified alpha directory: %v", after)
	}
	if _, err := os.Stat(own); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("beta session modified active profile store: %v", err)
	}

	// A second session's miss establishes RuleNoCache for beta only.
	h.routes.In("beta").Observe(missIn(o.route, "", "other", time.Now()))
	sb := h.Chat("sb")
	armed(t, sb, o.route, time.Now(), Pace{})
	inactive(t, sb, "learned")
	sa := h.Chat("sa")
	armed(t, sa, o.route, time.Now(), Pace{})
	if held(sa) == nil {
		t.Fatalf("expected alpha session to arm keep-alive, got %+v", sa.Status())
	}
}

// Verify local/LAN routes use Evicts for expiry and omit Estimated when eviction time is unknown.
func TestARouteLocalByItsAddressEndsOnlyWithItsServer(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"http://localhost:8080/v1", "http://127.0.0.1:11434/v1", "http://192.168.1.20:8000/v1"} {
		local := routeAt(address)
		live := liveOn(local)
		var unloads clock
		unloads.fold(Fold{Usage: provider.Usage{CacheWrite: 4096}, Route: local, Sent: automaticAt(1_000, ""), Evicts: 10 * time.Minute}, live,
			nil, at(1_020))
		expectEnds(t, unloads.window(live), "30m", Declared, 1_620, 1_620)
		var never clock
		never.fold(Fold{Usage: provider.Usage{CacheWrite: 4096}, Route: local, Sent: automaticAt(1_000, "")}, live, nil, at(1_020))
		if w := never.window(live); w == nil || !w.Estimated.IsZero() {
			t.Fatalf("%s with zero eviction: expected zero Estimated, got %v", address, w)
		}
	}
	var remote clock
	live := liveOn(acme)
	remote.fold(Fold{Usage: provider.Usage{CacheWrite: 4096}, Route: acme, Sent: automaticAt(1_000, "")}, live, nil, at(1_020))
	if w := remote.window(live); w == nil || w.Estimated.IsZero() {
		t.Fatalf("remote route should have non-zero Estimated, got %v", w)
	}
}

// Verify ErrHeld refunds the keep-alive reservation and stops warming with the owner-held reason.
func TestAHeldBackKeepAliveGivesItsReservationBack(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(answer{err: fmt.Errorf("turn stopped: %w", ErrHeld)})
	fire(c)
	c.mu.Lock()
	used, spent := c.budget.used, c.budget.spent
	c.mu.Unlock()
	if used != 0 || spent != 0 {
		t.Fatalf("held-back keep-alive left used=%d spent=%v, want 0/0", used, spent)
	}
	inactive(t, c, "suppressed by session owner")
}

// admittingOwner pauses Replay calls on a gate so tests can inspect Admitted(ctx).
type admittingOwner struct {
	*fakeOwner
	replays chan context.Context
	gate    chan struct{}
}

func (o *admittingOwner) Replay(ctx context.Context, session string, sent *provider.Sent, cap int) (*provider.Response, provider.Route, error) {
	o.replays <- ctx
	<-o.gate
	return o.fakeOwner.Replay(ctx, session, sent, cap)
}

// Verify Admitted(ctx) returns false once the keep-alive run is cancelled or the session context changes.
func TestAKeepAliveNoLongerAdmittedNeitherRenewsNorResends(t *testing.T) {
	if !Admitted(context.Background()) {
		t.Fatal("expected Admitted(context.Background()) to be true")
	}
	for _, c := range []struct {
		name string
		end  func(o *fakeOwner, chat *Chat)
	}{
		{"cancel", func(_ *fakeOwner, chat *Chat) { chat.Cancel("user sent a message") }},
		{"prompt change", func(o *fakeOwner, _ *Chat) {
			o.mu.Lock()
			o.generation++
			o.mu.Unlock()
		}},
	} {
		h, o := warming(t)
		owner := &admittingOwner{fakeOwner: o, replays: make(chan context.Context, 1), gate: make(chan struct{})}
		h.owner = owner
		chat := h.Chat("s1")
		armed(t, chat, o.route, time.Now(), Pace{})
		o.answer(hit())
		done := make(chan bool, 1)
		go func() { done <- fire(chat) }()
		ctx := arrives(t, "keep-alive replay", owner.replays)
		if !Admitted(ctx) {
			close(owner.gate)
			t.Fatalf("before %s: expected Admitted=true", c.name)
		}
		c.end(o, chat)
		admitted := Admitted(ctx)
		close(owner.gate)
		arrives(t, "keep-alive completion", done)
		if admitted {
			t.Errorf("after %s: expected Admitted=false", c.name)
		}
	}
}

// Verify per-session settings assigned via Use override profile defaults for keep-alive warming.
func TestEachChatDecidesOnItsOwnSessionsSettings(t *testing.T) {
	h, o := warming(t)
	session := func(on bool) *config.Config {
		return h.cfg.With(&config.Layer{Values: map[string]any{promptcacheconfig.KeepWarm: on}})
	}
	if err := h.cfg.Set(promptcacheconfig.KeepWarm, false); err != nil {
		t.Fatal(err)
	}
	on, off, plain := h.Chat("on"), h.Chat("off"), h.Chat("plain")
	on.Use(session(true))
	off.Use(session(false))
	armed(t, on, o.route, time.Now(), Pace{})
	armed(t, plain, o.route, time.Now(), Pace{})
	inactive(t, plain, keepWarmOff)
	o.answer(hit())
	if !fire(on) || o.sent() != 1 {
		t.Fatalf("override on: sent=%d status=%+v, want 1", o.sent(), on.Status())
	}

	if err := h.cfg.Set(promptcacheconfig.KeepWarm, true); err != nil {
		t.Fatal(err)
	}
	armed(t, off, o.route, time.Now(), Pace{})
	inactive(t, off, keepWarmOff)
	if fire(off) || o.sent() != 1 {
		t.Fatalf("override off: sent=%d, want 1", o.sent())
	}
	// Advance to turn 2 because turn 1 exhausted its budget while warming was disabled.
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	plain.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	plain.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	if held(plain) == nil {
		t.Fatalf("expected chat without overrides to inherit profile settings: %+v", plain.Status())
	}
}
