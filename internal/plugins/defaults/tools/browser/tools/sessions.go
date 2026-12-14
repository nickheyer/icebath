package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Key suffix for local sidecar browser sessions handling private URLs alongside a cloud session.
	localSuffix = "::local"
	// Maximum teardown failures before forcefully dropping an idle session.
	maxCleanupFailures = 3
	// Maximum session creation retries when /browser connect updates the live endpoint mid-flight.
	staleRetries = 2
	// Interval between orphan process reap passes.
	orphanEvery = 300 * time.Second
)

// session represents an active browser session for a task.
type session struct {
	name string
	// Cloud provider session ID, or "" for local sessions.
	cloud string
	cdp   string
	// Feature flags such as local, lightpanda, real_profile, sandbox, cdp_override, and cloud features.
	features map[string]bool
	// Launcher key and whether this browser process is shared across keys.
	launcher string
	shared   bool
	expires  time.Time
	// True when this session fell back to local Chromium after a cloud failure.
	fallback        bool
	fallbackReason  string
	fallbackService string
	// Reason the user's real browser profile could not be used.
	realNote string
	key      string
	owner    string
	cfg      *config.Config
	// Backend specifier active when the session was created (cdp override, cloud provider, or local).
	backend string
}

// sessions tracks active browser sessions, last activity timestamps, owning configs, and cleanup failures.
type sessions struct {
	mu       sync.Mutex
	order    []string
	byKey    map[string]*session
	activity map[string]time.Time
	owners   map[string]*config.Config
	failures map[string]int
	done     bool
	janitor  bool
	stop     chan struct{}
}

func newSessions() sessions {
	return sessions{byKey: map[string]*session{}, activity: map[string]time.Time{}, owners: map[string]*config.Config{}, failures: map[string]int{}}
}

func (s *sessions) get(key string) *session { return s.byKey[key] }

func (s *sessions) set(key string, info *session) {
	if _, ok := s.byKey[key]; !ok {
		s.order = append(s.order, key)
	}
	s.byKey[key] = info
}

func (s *sessions) del(key string) {
	if _, ok := s.byKey[key]; ok {
		delete(s.byKey, key)
		s.order = slices.DeleteFunc(s.order, func(k string) bool { return k == key })
	}
}

// childEnv builds the subprocess environment for browsers with desktop display, loopback NO_PROXY, and a short TMPDIR.
func (r *registrant) childEnv(ctx context.Context, cfg *config.Config) map[string]string {
	return browserEnv(r.desktop.Env(ctx, cfg, r.terminal.ChildEnv(cfg, nil)))
}

// personalEnv builds the subprocess environment for user-launched /browser connect browsers on their own display.
func (r *registrant) personalEnv(cfg *config.Config) map[string]string {
	env := r.terminal.ChildEnv(cfg, nil)
	if real := env["ICEBATH_REAL_HOME"]; real != "" {
		env["HOME"] = real
	}
	return browserEnv(env)
}

// browserEnv configures NO_PROXY loopback exclusions and a short TMPDIR for Chromium Unix sockets.
func browserEnv(env map[string]string) map[string]string {
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		hosts := strings.Split(env[name], ",")
		for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
			if !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
		env[name] = strings.Trim(strings.Join(hosts, ","), ",")
	}
	env["TMPDIR"] = shortTemp()
	return env
}

// shortTemp returns a temporary directory short enough for Unix domain socket paths.
func shortTemp() string {
	if tmp := os.TempDir(); runtime.GOOS == "windows" || len(tmp) <= 64 {
		return tmp
	}
	return "/tmp"
}

// sharesScreen reports whether s is a local session sharing the Bot Desktop display.
func (r *registrant) sharesScreen(ctx context.Context, cfg *config.Config, s *session) bool {
	if s == nil || !s.features["local"] {
		return false
	}
	if published, _ := r.desktop.Published(ctx, cfg); published["DISPLAY"] != "" {
		return true
	}
	return r.desktop.HumanHolds(cfg)
}

const takenOver = "A human took over the agent desktop while this browser command ran, so its result was discarded. Tell the user what you " +
	"need, and retry once they release control."

// fenced runs work under the Bot Desktop lease when s shares its display, aborting if a human takes control.
func (r *registrant) fenced(ctx context.Context, cfg *config.Config, s *session, work func() (any, error)) (any, map[string]any, error) {
	if !r.sharesScreen(ctx, cfg, s) {
		out, err := work()
		return out, nil, err
	}
	admitted, err := r.desktop.Admit(cfg)
	if err != nil {
		return nil, map[string]any{"success": false, "error": err.Error(), "code": "human_has_control"}, nil
	}
	out, err := work()
	if r.desktop.Epoch(cfg) != admitted {
		return nil, map[string]any{"success": false, "code": "human_has_control", "error": takenOver}, nil
	}
	return out, nil, err
}

// refusalJSON serializes a desktop fence refusal, ordering code before error after a mid-command takeover.
func refusalJSON(refusal map[string]any) string {
	if msg, _ := refusal["error"].(string); strings.HasPrefix(msg, "A human took over the agent desktop while this browser command ran") {
		return orderedJSON(refusal, "success", "code", "error")
	}
	return orderedJSON(refusal, "success", "error", "code")
}

// newSession creates a session with a random suffix under prefix.
func newSession(prefix, cdp string, features map[string]bool) *session {
	return &session{name: prefix + "_" + strs.Random(5), cdp: cdp, features: features}
}

func sidecar(key string) bool { return strings.HasSuffix(key, localSuffix) }

// ownerOf strips any ::local suffix and profile tag from a session key.
func ownerOf(key string) string {
	key = strings.TrimSuffix(key, localSuffix)
	if i := strings.LastIndex(key, "@"); i >= 0 {
		return key[:i]
	}
	return key
}

// sessionFor returns the primary active session for task, or nil if none exists.
func (r *registrant) sessionFor(task string) *session {
	task = cmp.Or(task, "default")
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	if s := r.sessions.get(task); s != nil {
		return s
	}
	for _, key := range r.sessions.order {
		if ownerOf(key) == task && !sidecar(key) {
			return r.sessions.byKey[key]
		}
	}
	return nil
}

// screenTarget returns the shared launcher key and options for the Bot Desktop profile when its display is active.
func (r *registrant) screenTarget(ctx context.Context, cfg *config.Config) (string, launchOptions, bool) {
	if published, _ := r.desktop.Published(ctx, cfg); published["DISPLAY"] == "" {
		return "", launchOptions{}, false
	}
	dir := botdesktop.ProfileDir(cfg)
	return "profile:" + dir, launchOptions{exe: r.desktop.Executable(cfg), dir: dir, extra: slices.Clone(botdesktop.SharedArgs)}, true
}

// launchTarget returns the launcher key, options, and sharing flag for a local Chromium launch.
func (r *registrant) launchTarget(ctx context.Context, cfg *config.Config, key string) (string, launchOptions, bool) {
	if target, opts, ok := r.screenTarget(ctx, cfg); ok {
		return target, opts, true
	}
	if dir := browser.ProfileDir(cfg); dir != "" {
		return "profile:" + dir, launchOptions{dir: dir}, true
	}
	return key, launchOptions{ephemeral: true}, false
}

// createChromium starts a local or sandbox Chromium session according to Bot Desktop placement.
func (r *registrant) createChromium(ctx context.Context, cfg *config.Config, key string) (*session, error) {
	where, err := r.desktop.Place(ctx, cfg)
	if err != nil {
		return nil, errors.New("The browser cannot run here: " + err.Error())
	}
	if where == botdesktop.Terminal {
		return r.createSandbox(ctx, cfg, key)
	}
	if headed(cfg) {
		r.desktop.Ready(ctx, cfg)
	}
	target, opts, shared := r.launchTarget(ctx, cfg, key)
	b, failure := r.launch(ctx, cfg, target, opts)
	if b == nil {
		return nil, errors.New(cmp.Or(failure, "the local browser could not be started"))
	}
	s := newSession("h", b.cdp, map[string]bool{"local": true})
	s.launcher, s.shared = target, shared
	log.Info().Msgf("Created local browser session %s for %s (Chromium pid %d)", s.name, key, b.pid)
	return s, nil
}

// createLightpanda starts a Lightpanda session, blocking private networks unless both browser and terminal are local.
func (r *registrant) createLightpanda(ctx context.Context, cfg *config.Config, key string) (*session, error) {
	s := newSession("lp", "", map[string]bool{"local": true, "lightpanda": true})
	server, failure := r.launchLightpanda(ctx, cfg, s.name, !r.localBackend(cfg))
	if failure != "" {
		return nil, errors.New(failure)
	}
	s.cdp = server.cdp()
	log.Info().Msgf("Created Lightpanda session %s (port %d) for %s", s.name, server.port, key)
	return s, nil
}

// createLocal starts a local session, trying the user's real profile first if permitted.
func (r *registrant) createLocal(ctx context.Context, cfg *config.Config, key string, allowReal bool) (*session, error) {
	note := ""
	if allowReal {
		cdp, failure := r.realProfileCDP(ctx, cfg)
		switch {
		case failure != "":
			log.Warn().Msgf("real-profile unavailable for %s; falling back to a fresh browser: %s", key, failure)
			note = fallbackNote(failure)
		case cdp != "":
			s := newSession("rp", cdp, map[string]bool{"local": true, "real_profile": true})
			s.launcher, s.shared = realProfileKey(cfg), true
			log.Info().Msgf("Created real-profile local session %s for %s", s.name, key)
			return s, nil
		}
	}
	var s *session
	var err error
	if lightpanda(cfg) {
		s, err = r.createLightpanda(ctx, cfg, key)
	} else {
		s, err = r.createChromium(ctx, cfg, key)
	}
	if err != nil {
		return nil, err
	}
	s.realNote = note
	return s, nil
}

// createCloud starts a cloud browser session, falling back to local Chromium if creation fails.
func (r *registrant) createCloud(ctx context.Context, cfg *config.Config, key string, p *browser.Provider) (*session, error) {
	opened, err := p.Create(ctx, cfg, key)
	if err == nil && (opened == nil || opened.CDP == "" || opened.ID == "") {
		if opened != nil && opened.ID != "" && p.Close != nil {
			r.quietly("Cloud browser close", func() { p.Close(ctx, cfg, opened.ID) })
		}
		err = fmt.Errorf("Cloud provider returned invalid session: %v", opened)
	}
	if err != nil {
		log.Warn().Msgf("Cloud provider %s failed (%s); falling back to local Chromium for %s", p.Title, err, key)
		local, localErr := r.createLocal(ctx, cfg, key, true)
		if localErr != nil {
			return nil, fmt.Errorf("Cloud provider %s failed (%s) and local fallback also failed (%s)", p.Title, err, localErr)
		}
		local.fallback, local.fallbackReason, local.fallbackService = true, err.Error(), p.Title
		return local, nil
	}
	s := &session{name: opened.Name, cloud: opened.ID, features: maps.Clone(opened.Features), expires: opened.Expires}
	if s.features == nil {
		s.features = map[string]bool{}
	}
	if opened.CDP != "" {
		s.cdp = resolveCDP(ctx, cfg.Getenv, opened.CDP, r.sayer(cfg))
	}
	return s, nil
}

// createFor selects and creates a session in priority order: attached override, forced local, cloud provider, or local.
func (r *registrant) createFor(ctx context.Context, cfg *config.Config, key string, forceLocal bool) (*session, error) {
	if override := r.override(ctx, cfg); override != "" && !forceLocal {
		log.Info().Msg("Created CDP browser session for " + key)
		return newSession("cdp", override, map[string]bool{"cdp_override": true}), nil
	}
	if forceLocal {
		return r.createLocal(ctx, cfg, key, false)
	}
	cloud, err := r.browser.Cloud(cfg)
	if err != nil {
		return nil, err
	}
	if cloud == nil {
		return r.createLocal(ctx, cfg, key, true)
	}
	return r.createCloud(ctx, cfg, key, cloud)
}

// backendOf returns the current backend identifier for key without network access.
func (r *registrant) backendOf(cfg *config.Config, key string) string {
	if sidecar(key) {
		return "local"
	}
	if raw := r.overrideRaw(cfg); raw != "" {
		return "cdp " + raw
	}
	if cloud, err := r.browser.Cloud(cfg); err == nil && cloud != nil {
		return "cloud " + cloud.Name
	}
	return "local"
}

// dead reports whether a local session's underlying process has exited or its endpoint changed.
func (r *registrant) dead(ctx context.Context, cfg *config.Config, s *session) bool {
	switch {
	case s.features["lightpanda"]:
		server := r.lightpanda.get(s.name)
		return server == nil || !server.alive()
	case s.features["sandbox"]:
		return !r.sandboxAlive(ctx, cfg, s)
	case s.launcher != "":
		b := r.lookup(cfg, s.launcher)
		return b == nil || b.cdp != s.cdp
	}
	return false
}

// reuse returns an active, valid session for key, or tears down an expired or switched session.
func (r *registrant) reuse(ctx context.Context, cfg *config.Config, key string) *session {
	r.sessions.mu.Lock()
	existing := r.sessions.get(key)
	r.sessions.mu.Unlock()
	if existing == nil {
		return nil
	}
	moved := existing.backend != r.backendOf(cfg, key)
	if !moved && (existing.expires.IsZero() || time.Now().Before(existing.expires)) && !r.dead(ctx, cfg, existing) {
		return existing
	}
	if moved {
		log.Info().Msg("Replacing browser session for " + key + " because the profile backend changed")
	} else {
		log.Info().Msg("Replacing expired or dead browser session for " + key)
	}
	r.cleanupOne(ctx, cfg, key)
	r.touch(cfg, key)
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	if replacement := r.sessions.get(key); replacement != nil && replacement != existing {
		return replacement
	}
	return nil
}

// info returns or creates the session for key, retrying if /browser connect changes the endpoint mid-flight.
func (r *registrant) info(ctx context.Context, cfg *config.Config, key string) (*session, error) {
	key = cmp.Or(key, "default")
	r.startJanitor(cfg)
	r.touch(cfg, key)
	if reused := r.reuse(ctx, cfg, key); reused != nil {
		return reused, nil
	}
	forceLocal := sidecar(key)
	var published *session
	for attempt := 0; attempt <= staleRetries; attempt++ {
		generation := r.live.generation(cfg.Profile())
		backend := r.backendOf(cfg, key)
		built, err := r.createFor(ctx, cfg, key, forceLocal)
		if err != nil {
			return nil, err
		}
		r.sessions.mu.Lock()
		winner := r.sessions.get(key)
		if winner == nil && (r.live.generation(cfg.Profile()) == generation || attempt == staleRetries) {
			built.key, built.owner, built.cfg, built.backend = key, ownerOf(key), cfg, backend
			r.sessions.set(key, built)
			published = built
		}
		r.sessions.mu.Unlock()
		if winner != nil {
			r.releaseBackend(ctx, cfg, built)
			return winner, nil
		}
		if published != nil {
			break
		}
		log.Info().Msg("Browser endpoint changed while creating session for " + key + "; recreating")
		r.releaseBackend(ctx, cfg, built)
	}
	if !published.features["local"] {
		r.ensureSupervisor(ctx, cfg, key)
	}
	return published, nil
}

// touch updates the last activity timestamp and owner config for key.
func (r *registrant) touch(cfg *config.Config, key string) {
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	r.sessions.activity[key] = time.Now()
	if _, ok := r.sessions.owners[key]; !ok {
		r.sessions.owners[key] = cfg
	}
}

// ownerCfg returns the config associated with key, falling back to any @profile suffix or cfg.
func (r *registrant) ownerCfg(cfg *config.Config, key string) *config.Config {
	r.sessions.mu.Lock()
	owner := r.sessions.owners[key]
	if owner == nil {
		if s := r.sessions.byKey[key]; s != nil {
			owner = s.cfg
		}
	}
	r.sessions.mu.Unlock()
	if owner != nil {
		return owner
	}
	trimmed := strings.TrimSuffix(key, localSuffix)
	if i := strings.LastIndex(trimmed, "@"); i >= 0 && r.config != nil {
		if resolved, err := r.config.Of(trimmed[i+1:]); err == nil {
			return resolved
		}
	}
	return cfg
}

func (r *registrant) forgetKey(key string, activity, record bool) {
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	if record {
		r.sessions.del(key)
	}
	if activity {
		delete(r.sessions.activity, key)
	}
	delete(r.sessions.owners, key)
	delete(r.sessions.failures, key)
}

// launcherInUse reports whether another active session shares launcher.
func (r *registrant) launcherInUse(launcher string, s *session) bool {
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	for _, other := range r.sessions.byKey {
		if other != s && other.launcher == launcher {
			return true
		}
	}
	return false
}

// releaseBackend closes or stops the browser backing s unless shared with another session.
func (r *registrant) releaseBackend(ctx context.Context, cfg *config.Config, s *session) {
	if s.cloud != "" {
		if cloud, err := r.browser.Cloud(cfg); err == nil && cloud != nil && cloud.Close != nil {
			r.quietly("Cloud browser close", func() { cloud.Close(ctx, cfg, s.cloud) })
		}
	}
	if s.features["lightpanda"] {
		r.stopLightpanda(cfg, s.name)
	}
	if s.launcher == "" || r.launcherInUse(s.launcher, s) {
		return
	}
	switch {
	case s.features["sandbox"]:
		r.stopSandbox(ctx, cfg, s)
	case !s.features["real_profile"]:
		r.stopBrowser(cfg, s.launcher)
	}
}

// cleanupOne stops the supervisor and tears down the session for key.
func (r *registrant) cleanupOne(ctx context.Context, cfg *config.Config, key string) {
	r.supervisors.stop(key)
	r.sessions.mu.Lock()
	s := r.sessions.get(key)
	r.sessions.del(key)
	r.sessions.mu.Unlock()
	r.forgetKey(key, true, false)
	if s != nil {
		r.releaseBackend(ctx, cfg, s)
		log.Debug().Msg("Closed browser session " + key)
	}
}

// cleanupTask tears down all sessions belonging to task, including sidecar sessions.
func (r *registrant) cleanupTask(ctx context.Context, cfg *config.Config, task string) {
	task = cmp.Or(task, "default")
	var keys []string
	r.sessions.mu.Lock()
	if sidecar(task) {
		if r.sessions.get(task) != nil {
			keys = []string{task}
		}
	} else {
		for _, key := range r.sessions.order {
			if key == task || ownerOf(key) == task {
				keys = append(keys, key)
			}
		}
	}
	r.sessions.mu.Unlock()
	for _, key := range keys {
		r.cleanupOne(ctx, r.ownerCfg(cfg, key), key)
		r.exec.forget(key)
	}
	if len(keys) == 0 {
		r.supervisors.stop(task)
		r.forgetKey(task, true, false)
		r.exec.forget(task)
	}
}

// releaseSession tears down browser sessions owned by session across every profile holding state for it.
func (r *registrant) releaseSession(ctx context.Context, session string) {
	task := cmp.Or(session, "default")
	seen := map[string]*config.Config{}
	r.sessions.mu.Lock()
	for _, key := range r.sessions.order {
		if key != task && ownerOf(key) != task {
			continue
		}
		owner := r.sessions.owners[key]
		if owner == nil {
			if s := r.sessions.byKey[key]; s != nil {
				owner = s.cfg
			}
		}
		if owner == nil {
			trimmed := strings.TrimSuffix(key, localSuffix)
			if i := strings.LastIndex(trimmed, "@"); i >= 0 && r.config != nil {
				owner, _ = r.config.Of(trimmed[i+1:])
			}
		}
		if owner != nil {
			seen[owner.Profile()] = owner
		}
	}
	r.sessions.mu.Unlock()
	if len(seen) == 0 {
		r.cleanupTask(ctx, r.config, session)
		return
	}
	for _, cfg := range seen {
		r.cleanupTask(ctx, cfg, session)
	}
}

// cleanupProfile closes all sessions, supervisors, and browser_exec connections for cfg's profile.
func (r *registrant) cleanupProfile(ctx context.Context, cfg *config.Config) {
	var keys []string
	r.sessions.mu.Lock()
	for _, key := range r.sessions.order {
		if s := r.sessions.byKey[key]; s.cfg != nil && s.cfg.Profile() == cfg.Profile() {
			keys = append(keys, key)
		}
	}
	r.sessions.mu.Unlock()
	for _, key := range keys {
		r.cleanupOne(ctx, cfg, key)
	}
	r.supervisors.stopProfile(cfg.Profile())
	r.execs.close(cfg.Profile())
}

// cleanupAll closes all active sessions and stops all browsers launched by this process.
func (r *registrant) cleanupAll(ctx context.Context) {
	r.sessions.mu.Lock()
	keys := slices.Clone(r.sessions.order)
	r.sessions.mu.Unlock()
	for _, key := range keys {
		r.cleanupOne(ctx, r.ownerCfg(r.config, key), key)
	}
	r.supervisors.stopAll()
	r.execs.close("")
	r.stopAll()
	r.stopAllLightpanda()
}

// reapOrphans reaps exited processes' orphaned Chromium and Lightpanda instances across active profiles.
func (r *registrant) reapOrphans() int {
	r.sessions.mu.Lock()
	var profiles []*config.Config
	for _, cfg := range r.sessions.owners {
		profiles = append(profiles, cfg)
	}
	r.sessions.mu.Unlock()
	reaped := r.reapLightpanda(r.config)
	for _, cfg := range profiles {
		if cfg.Profile() != r.config.Profile() {
			reaped += r.reapLightpanda(cfg)
		}
	}
	reaped += r.reapBrowsers(profiles)
	if reaped > 0 {
		log.Info().Msg("Reaped " + strs.Count(reaped, "orphaned browser process") + " from earlier runs")
	}
	return reaped
}

// cleanupIdle closes an inactive session, dropping it forcibly after maxCleanupFailures.
func (r *registrant) cleanupIdle(ctx context.Context, key string, elapsed time.Duration) {
	owner := r.ownerCfg(r.config, key)
	log.Info().Msgf("Cleaning up inactive session %s (inactive for %ds)", key, int(elapsed.Seconds()))
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("%v", p)
			}
		}()
		r.cleanupOne(ctx, owner, key)
		r.forgetKey(key, true, false)
		return nil
	}()
	if err == nil {
		return
	}
	r.sessions.mu.Lock()
	r.sessions.failures[key]++
	failures := r.sessions.failures[key]
	r.sessions.mu.Unlock()
	if failures < maxCleanupFailures {
		log.Warn().Msgf("Error cleaning up inactive session %s (attempt %d/%d): %s", key, failures, maxCleanupFailures, err)
		return
	}
	log.Error().Msgf("Browser cleanup failed %d times for %s; forcing removal: %s", failures, key, err)
	r.supervisors.stop(key)
	r.sessions.mu.Lock()
	s := r.sessions.get(key)
	r.sessions.mu.Unlock()
	r.forgetKey(key, true, true)
	if s != nil {
		r.releaseBackend(ctx, owner, s)
	}
}

// cleanupInactive closes sessions exceeding their profile's inactivity timeout unless a human controls the shared screen.
func (r *registrant) cleanupInactive(ctx context.Context) {
	now := time.Now()
	r.sessions.mu.Lock()
	activity := maps.Clone(r.sessions.activity)
	r.sessions.mu.Unlock()
	for key, last := range activity {
		owner := r.ownerCfg(r.config, key)
		elapsed := now.Sub(last)
		if elapsed <= inactivity(owner) {
			continue
		}
		r.sessions.mu.Lock()
		s := r.sessions.get(key)
		r.sessions.mu.Unlock()
		if r.sharesScreen(ctx, owner, s) && r.desktop.HumanHolds(owner) {
			r.touch(owner, key)
			continue
		}
		r.cleanupIdle(ctx, key, elapsed)
	}
}

// startJanitor starts the background idle-session and orphan cleanup loop once.
func (r *registrant) startJanitor(cfg *config.Config) {
	r.sessions.mu.Lock()
	defer r.sessions.mu.Unlock()
	if r.sessions.janitor {
		return
	}
	r.sessions.janitor = true
	r.sessions.stop = make(chan struct{})
	stop := r.sessions.stop
	log.Info().Msgf("Started browser inactivity janitor (timeout: %ds)", int(inactivity(cfg).Seconds()))
	go func() {
		ctx := context.Background()
		lastReap := time.Time{}
		for {
			if time.Since(lastReap) >= orphanEvery {
				lastReap = time.Now()
				r.quietly("Orphan reap", func() { r.reapOrphans() })
			}
			r.quietly("Inactive browser cleanup", func() { r.cleanupInactive(ctx) })
			select {
			case <-stop:
				return
			case <-time.After(30 * time.Second):
			}
		}
	}()
}

// quietly runs work and logs any panic without interrupting teardown.
func (r *registrant) quietly(label string, work func()) {
	defer func() {
		if p := recover(); p != nil {
			log.Debug().Msgf("%s failed: %v", label, p)
		}
	}()
	work()
}

// emergency closes all active sessions and reaps orphans on icebath shutdown.
func (r *registrant) emergency(ctx context.Context) {
	r.sessions.mu.Lock()
	if r.sessions.done {
		r.sessions.mu.Unlock()
		return
	}
	r.sessions.done = true
	n := len(r.sessions.byKey)
	if r.sessions.janitor {
		close(r.sessions.stop)
		r.sessions.janitor = false
	}
	r.sessions.mu.Unlock()
	if n > 0 {
		log.Info().Msg("Emergency cleanup: closing " + strs.Count(n, "active session") + "...")
	}
	r.quietly("Browser cleanup on exit", func() { r.cleanupAll(ctx) })
	r.sessions.mu.Lock()
	r.sessions.order, r.sessions.byKey, r.sessions.activity, r.sessions.owners, r.sessions.failures = nil, map[string]*session{},
		map[string]time.Time{}, map[string]*config.Config{}, map[string]int{}
	r.sessions.mu.Unlock()
	r.quietly("Orphan reap on exit", func() { r.reapOrphans() })
}
