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

	"github.com/nickheyer/icebath/v2/internal/config"
	promptcacheconfig "github.com/nickheyer/icebath/v2/internal/promptcache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// An owner whose witness names the profile each session runs in
type profileOwner struct {
	*fakeOwner
	profiles map[string]string
}

func (o *profileOwner) Witness(session string) Witness {
	w := o.fakeOwner.Witness(session)
	w.Profile = o.profiles[session]
	return w
}

// The profile's folder made, with the cache folder its route store goes in, and its path
func profiled(t *testing.T, cfg *config.Config, profile string) string {
	t.Helper()
	dir := cfg.ProfileDir(profile)
	if err := os.MkdirAll(filepath.Join(dir, "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Every file under the folder with its size and time, to tell whether anything was written there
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

// A missed reply within the tier the clock held for the prefix, from the session, for the profile's store
func missIn(route provider.Route, profile, session string, now time.Time) Observation {
	return Observation{Route: route, Explicit: true, Write: prefix, Gap: time.Minute, Tier: 5 * time.Minute, Known: true, Session: session,
		Profile: profile, Now: now}
}

// What one profile's sessions taught the store is written in that profile's store alone and read only through it: another profile's store,
// the profile in use among them, holds no rule of it and has no file written
func TestAnObservationOfOneProfileStaysInItsStore(t *testing.T) {
	h, o := warming(t)
	alpha, beta := profiled(t, h.cfg, "alpha"), profiled(t, h.cfg, "beta")
	own := filepath.Join(h.cfg.ProfileDir("default"), "cache", routesFile)
	route, now := o.route, time.Now()
	betaBefore := filesUnder(t, beta)

	h.routes.Observe(missIn(route, "alpha", "s1", now))
	h.routes.Observe(missIn(route, "alpha", "s2", now))
	if _, err := os.Stat(filepath.Join(alpha, "cache", routesFile)); err != nil {
		t.Fatalf("alpha's store was not written: %v", err)
	}
	if after := filesUnder(t, beta); !slices.Equal(after, betaBefore) {
		t.Fatalf("an observation of alpha wrote in beta's folder: %v", after)
	}
	if _, err := os.Stat(own); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an observation of alpha wrote the store of the profile in use: %v", err)
	}
	if rule := h.routes.In("alpha").WarmingRule(route, true, 5*time.Minute, now); rule != RuleNoCache {
		t.Fatalf("alpha's store reads %q after two misses from two sessions", rule)
	}
	for name, store := range map[string]*Routes{"beta": h.routes.In("beta"), "the profile in use": h.routes} {
		if rule := store.WarmingRule(route, true, 5*time.Minute, now); rule != "" {
			t.Errorf("%s's store reads alpha's rule %q", name, rule)
		}
		if data := store.store(); len(data) != 0 {
			t.Errorf("%s's store holds %v", name, data)
		}
	}

	// A store of a profile, given an observation that names none, writes its own file
	h.routes.In("beta").Observe(missIn(route, "", "s3", now))
	if data := h.routes.In("beta").store(); data[KeyOf(route, true)].Attempts != 1 {
		t.Fatalf("beta's store holds %v", data)
	}
	if data := h.routes.In("alpha").store(); data[KeyOf(route, true)].Attempts != 2 {
		t.Fatalf("beta's observation changed alpha's store: %v", data)
	}
}

// A chat's replies teach the store of its session's profile, and its keep-alives obey the rule of that store alone: a route whose explicit
// cache never read back in beta keeps no keep-alive of a beta session, while a session of another profile arms one
func TestAChatLearnsAndReadsThroughItsSessionsProfile(t *testing.T) {
	h, o := warming(t)
	alpha := profiled(t, h.cfg, "alpha")
	profiled(t, h.cfg, "beta")
	own := filepath.Join(h.cfg.ProfileDir("default"), "cache", routesFile)
	h.owner = &profileOwner{fakeOwner: o, profiles: map[string]string{"sb": "beta", "sa": "alpha"}}
	alphaBefore := filesUnder(t, alpha)

	// Two writes of the same prefix a minute apart: the second is a miss within the 5m the first declared
	learner := h.Chat("sb")
	start := time.Now().Add(-2 * time.Minute)
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	learner.FoldReply(Fold{Usage: usage, Route: o.route, Sent: turnSent(o.route, start)})
	learner.FoldReply(Fold{Usage: usage, Route: o.route, Sent: turnSent(o.route, start.Add(time.Minute))})
	if data := h.routes.In("beta").store(); data[KeyOf(o.route, true)].Attempts != 1 {
		t.Fatalf("the beta session's miss reached beta's store as %v", data)
	}
	if after := filesUnder(t, alpha); !slices.Equal(after, alphaBefore) {
		t.Fatalf("a beta session wrote in alpha's folder: %v", after)
	}
	if _, err := os.Stat(own); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a beta session wrote the store of the profile in use: %v", err)
	}

	// A second session's miss in beta makes the rule, which a beta session's keep-alive obeys and an alpha session's never reads
	h.routes.In("beta").Observe(missIn(o.route, "", "other", time.Now()))
	sb := h.Chat("sb")
	armed(t, sb, o.route, time.Now(), Pace{})
	inactive(t, sb, "learned")
	sa := h.Chat("sa")
	armed(t, sa, o.route, time.Now(), Pace{})
	if held(sa) == nil {
		t.Fatalf("an alpha session armed no keep-alive: %+v", sa.Status())
	}
}

// A reply on a route that is on this computer by its address alone ends when its server unloads the model, and holds no estimated end
// when nobody knows when that is, as a route the caller marked local does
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
			t.Fatalf("a route at %s whose server's unload is unknown holds the estimated end %v", address, w)
		}
	}
	var remote clock
	live := liveOn(acme)
	remote.fold(Fold{Usage: provider.Usage{CacheWrite: 4096}, Route: acme, Sent: automaticAt(1_000, "")}, live, nil, at(1_020))
	if w := remote.window(live); w == nil || w.Estimated.IsZero() {
		t.Fatalf("a remote route holds no estimated end: %v", w)
	}
}

// A keep-alive its owner held back before anything went out spent nothing: its reservation comes back, the run stops on the owner's
// reason in icebath's words, and nothing was counted as sent
func TestAHeldBackKeepAliveGivesItsReservationBack(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(answer{err: fmt.Errorf("the turn was stopped: %w", ErrHeld)})
	fire(c)
	c.mu.Lock()
	used, spent := c.budget.used, c.budget.spent
	c.mu.Unlock()
	if used != 0 || spent != 0 {
		t.Fatalf("a held back keep-alive left %d used and %v spent", used, spent)
	}
	inactive(t, c, "held back by the session's owner")
}

// An owner whose replays hand their context to the test and wait for its word before they answer, as a replay waits on a refused sign-in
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

// A keep-alive on the wire may renew its credential and go out again after a refused sign-in only while its run still admits it: never
// once the run was cancelled or the prompt it keeps warm changed
func TestAKeepAliveNoLongerAdmittedNeitherRenewsNorResends(t *testing.T) {
	if !Admitted(context.Background()) {
		t.Fatal("a context that sends no keep-alive is not admitted")
	}
	for _, c := range []struct {
		name string
		end  func(o *fakeOwner, chat *Chat)
	}{
		{"a cancel", func(_ *fakeOwner, chat *Chat) { chat.Cancel("the user sent a message") }},
		{"a new prompt", func(o *fakeOwner, _ *Chat) {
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
		ctx := arrives(t, "the keep-alive's replay", owner.replays)
		if !Admitted(ctx) {
			close(owner.gate)
			t.Fatalf("before %s the keep-alive on the wire is not admitted", c.name)
		}
		c.end(o, chat)
		admitted := Admitted(ctx)
		close(owner.gate)
		arrives(t, "the end of the keep-alive", done)
		if admitted {
			t.Errorf("after %s the keep-alive on the wire may still renew its sign-in and go out again", c.name)
		}
	}
}

// Each chat reads the settings of its own session once its owner gave them: a session with keep-alives on arms and sends one while the
// profile has them off, a session with them off arms none while the profile has them on, and a chat given none reads the profile's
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
		t.Fatalf("the session with keep-alives on sent %d while its profile has them off: %+v", o.sent(), on.Status())
	}

	if err := h.cfg.Set(promptcacheconfig.KeepWarm, true); err != nil {
		t.Fatal(err)
	}
	armed(t, off, o.route, time.Now(), Pace{})
	inactive(t, off, keepWarmOff)
	if fire(off) || o.sent() != 1 {
		t.Fatalf("the session with keep-alives off sent while its profile has them on: %d sent", o.sent())
	}
	// A new user message, as the first arm of this chat ended its turn's budget
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	plain.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	plain.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	if held(plain) == nil {
		t.Fatalf("a chat given no settings of its own did not read the profile's: %+v", plain.Status())
	}
}
