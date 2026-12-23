package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

const (
	devtoolsFile          = "DevToolsActivePort"
	launchLog             = "icebath-chromium.log"
	minFirstLaunch        = 120 * time.Second
	unresponsiveWait      = 10 * time.Second
	launchPoll            = 100 * time.Millisecond
	logTailChars          = 1500
	sharedProfilesDirname = "browser-shared-profiles"
)

var (
	packagedFlags = []string{"--password-store=basic"}
	macFlags      = []string{"--use-mock-keychain"}
)

// throwawayName matches ephemeral profile directory names: digest, owner PID, optional start time, and namespace tag.
var throwawayName = lazyRegexp(`^[0-9a-f]{16}-(\d+)(?:-(\d+))?(-n[0-9a-f]{12})?$`)

// launched represents a Chromium process started or leased by this process.
type launched struct {
	key string
	pid int
	// Process start time, or nil if unavailable.
	start     *int64
	cdp       string
	http      string
	dir       string
	owned     bool
	ephemeral bool
	// Profile directory served by the browser.
	profile string
	// Record filename keying leases once bound by bindRecord; recordName generates it while empty.
	recordName string
	// True when leased from another PID namespace; PID is never signaled directly and liveness uses the endpoint.
	foreign bool
}

// launchOptions configures a Chromium launch; an empty exe uses the packaged Chromium binary.
type launchOptions struct {
	exe       string
	dir       string
	ephemeral bool
	headed    *bool
	extra     []string
	env       map[string]string
	timeout   time.Duration
	bypass    bool
	// Optional pre-launch preparation callback; returning a non-empty error aborts the launch.
	prepare func() string
	// Optional check of a fresh launch, run inside the same cross-process step before another process can attach; a non-empty
	// message stops that browser and becomes the launch's error.
	verify func(b *launched) string
	// True when running a copy of the user's real browser profile.
	userProfile bool
}

// child tracks a started Chromium process until its exit is reaped.
type child struct {
	cmd  *exec.Cmd
	done chan struct{}
	code int
}

func (p *child) poll() (int, bool) {
	select {
	case <-p.done:
		return p.code, true
	default:
		return 0, false
	}
}

func (p *child) wait(timeout time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// table is an insertion-ordered map of launched browsers by key.
type table struct {
	keys []string
	m    map[string]*launched
}

func (t *table) get(key string) *launched { return t.m[key] }

func (t *table) set(key string, b *launched) {
	if t.m == nil {
		t.m = map[string]*launched{}
	}
	if _, ok := t.m[key]; !ok {
		t.keys = append(t.keys, key)
	}
	t.m[key] = b
}

func (t *table) del(key string) {
	if _, ok := t.m[key]; !ok {
		return
	}
	delete(t.m, key)
	t.keys = slices.DeleteFunc(t.keys, func(k string) bool { return k == key })
}

func (t *table) values() []*launched {
	out := make([]*launched, 0, len(t.keys))
	for _, k := range t.keys {
		out = append(out, t.m[k])
	}
	return out
}

// launcher tracks active and starting Chromium instances and served profile configs.
type launcher struct {
	mu          sync.Mutex
	browsers    table
	procs       map[string]*child
	starting    table
	locks       map[string]*sync.Mutex
	autoinstall bool
	served      map[string]*config.Config
}

func newLauncher() launcher {
	return launcher{procs: map[string]*child{}, locks: map[string]*sync.Mutex{}, served: map[string]*config.Config{}}
}

// throwawayDir returns the ephemeral profile directory path for key.
func throwawayDir(cfg *config.Config, key string) string {
	sum := sha256.Sum256([]byte(cfg.Profile() + "\x00" + key))
	pid := os.Getpid()
	owner := strconv.Itoa(pid)
	if started := startOf(pid); started != nil {
		owner = fmt.Sprintf("%d-%d", pid, *started)
	}
	return filepath.Join(ephemeralRoot(profileDir(cfg)), hex.EncodeToString(sum[:])[:16]+"-"+owner+nsTag())
}

func ephemeralRoot(dir string) string { return filepath.Join(dir, "cache", "browser", "chromium") }
func recordsDir(dir string) string    { return filepath.Join(dir, "cache", "browser", "chromium-records") }

// launchTimeout returns given if positive, otherwise commandTimeout clamped to at least minFirstLaunch.
func launchTimeout(cfg *config.Config, given time.Duration) time.Duration {
	if given > 0 {
		return given
	}
	return max(commandTimeout(cfg), minFirstLaunch)
}

// showWindow reports whether to run headed, forcing headless on Linux/Android without a display server (e.g., Termux without Termux:X11).
func showWindow(cfg *config.Config, given *bool, env map[string]string) bool {
	want := headed(cfg)
	if given != nil {
		want = *given
	}
	if !want {
		return false
	}
	return env["DISPLAY"] != "" || env["WAYLAND_DISPLAY"] != "" || (runtime.GOOS != "linux" && runtime.GOOS != "android")
}

// chromiumArgv builds the Chromium launch argument list; bypass adds the sandbox bypass flags the host needs.
func chromiumArgv(cfg *config.Config, exe, dir string, packaged, windowed, bypass bool, extra []string) []string {
	argv := append([]string{exe, "--remote-debugging-port=0", "--user-data-dir=" + dir}, browser.QuietArgs()...)
	if packaged {
		argv = append(argv, packagedFlags...)
		if runtime.GOOS == "darwin" {
			argv = append(argv, macFlags...)
		}
	}
	if !windowed {
		argv = append(argv, "--headless=new")
	}
	configured := chromiumArgs(cfg)
	if bypass {
		for _, flag := range browser.BypassArgs {
			if !slices.Contains(configured, flag) {
				argv = append(argv, flag)
			}
		}
	}
	argv = append(argv, extra...)
	argv = append(argv, configured...)
	return append(browser.MergeFeatures(argv), "about:blank")
}

func newLaunched(key string, port int, path string, pid int, start *int64, dir string, owned, ephemeral bool, profile string) *launched {
	return &launched{key: key, pid: pid, start: start, cdp: fmt.Sprintf("ws://127.0.0.1:%d%s", port, path), http: fmt.Sprintf("http://127.0.0.1:%d", port),
		dir: dir, owned: owned, ephemeral: ephemeral, profile: profile}
}

// isPrivateDir reports whether path is an existing directory owned by this user and not writable by group or others (on Windows, any directory).
func isPrivateDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || ownedClosed(info)
}

// privateDir creates path with 0700 permissions if absent, returning "" if an existing directory is not private.
func privateDir(path string) string {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return ""
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return ""
	}
	if isPrivateDir(path) {
		return path
	}
	log.Debug().Msg("browser: not using " + path + " for launcher state: not a private directory owned by this user")
	return ""
}

// sharedRoot returns the shared launcher state directory across icebath processes for this user.
func sharedRoot() string {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, _ := os.UserHomeDir()
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "icebath", "locks", sharedProfilesDirname)
}

// profileDigest returns the SHA-256 hex digest of the resolved profile path.
func profileDigest(dir string) string {
	sum := sha256.Sum256([]byte(fsx.Resolved(dir)))
	return hex.EncodeToString(sum[:])
}

// readDevtools reads the DevTools port and WebSocket path from DevToolsActivePort.
func readDevtools(dir string) (int, string, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, devtoolsFile))
	if err != nil {
		return 0, "", false
	}
	lines := strings.SplitN(strings.TrimPrefix(string(raw), "\xef\xbb\xbf"), "\n", 3)
	for len(lines) < 2 {
		lines = append(lines, "")
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	path := strings.TrimSpace(lines[1])
	if err != nil || port <= 0 || !strings.HasPrefix(path, "/devtools/browser/") {
		return 0, "", false
	}
	return port, path, true
}

// logTail returns the trailing bytes of the Chromium launch log.
func logTail(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, launchLog))
	if err != nil {
		return ""
	}
	if len(raw) > logTailChars {
		raw = raw[len(raw)-logTailChars:]
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(raw), "�"))
}

// singletonOwner parses the hostname and PID from Chromium's SingletonLock symlink.
func singletonOwner(dir string) (string, int, bool) {
	target, err := os.Readlink(filepath.Join(dir, "SingletonLock"))
	if err != nil {
		return "", 0, false
	}
	host, pidText := "", target
	if i := strings.LastIndexByte(target, '-'); i >= 0 {
		host, pidText = target[:i], target[i+1:]
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		return "", 0, false
	}
	return host, pid, true
}

// recordNames returns sorted record filenames for dir and pid across all PID namespaces.
func recordNames(records, dir string, pid int) []string {
	pattern := regexp.MustCompile(`^` + regexp.QuoteMeta(fmt.Sprintf("%s-%d", profileDigest(dir)[:16], pid)) + `(-n[0-9a-f]{12})?\.json$`)
	entries, _ := os.ReadDir(records)
	var names []string
	for _, e := range entries {
		if pattern.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names
}

// devtoolsProbe queries the local DevTools endpoint directly without proxies or redirects, made on first use.
var devtoolsProbe = sync.OnceValue(func() *http.Client {
	return &http.Client{Timeout: 2 * time.Second, Transport: browser.LocalDevTools,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
})

// devtoolsLive reports whether port responds on /json/version with a 2xx status and matching browser path, without following redirects.
func devtoolsLive(port int, path string) bool {
	resp, err := devtoolsProbe().Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false
	}
	var version struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	return json.Unmarshal(body, &version) == nil && strings.HasSuffix(version.WebSocketDebuggerURL, path)
}

// chromiumReady ensures a Chromium binary is available, auto-installing the pinned package once if permitted.
func (r *registrant) chromiumReady(ctx context.Context, cfg *config.Config) (bool, string) {
	if r.browser.Resolved(cfg) != "" {
		return true, ""
	}
	r.launcher.mu.Lock()
	tried := r.launcher.autoinstall
	r.launcher.autoinstall = true
	r.launcher.mu.Unlock()
	pinned := r.browser.Executable(cfg, true) != r.browser.Executable(cfg, false)
	if !tried && !browser.Docker() && !proc.Android() && !pinned && r.packages.LazyAllowed(cfg) {
		log.Info().Msg("browser: installing PM's pinned Chromium")
		if _, err := r.packages.Ensure(ctx, cfg, browser.Chromium, packages.Ensuring{}); err != nil {
			log.Warn().Msg("browser: Chromium auto-install failed: " + err.Error())
		} else if r.browser.Resolved(cfg) != "" {
			return true, ""
		}
	}
	return false, r.browser.MissingHint(cfg)
}

// waitForDevtools waits until Chromium writes DevToolsActivePort, exits, or times out.
func waitForDevtools(ctx context.Context, p *child, dir string, deadline time.Time) (int, string, string) {
	for {
		if port, path, found := readDevtools(dir); found {
			return port, path, ""
		}
		if rc, exited := p.poll(); exited {
			tail := logTail(dir)
			hint := ""
			if strings.Contains(strings.ToLower(tail), "sandbox") {
				hint = " Chromium's sandbox could not start. Adding --no-sandbox to " + browserconfig.ChromiumArgs + " lets it start without the sandbox."
			}
			msg := fmt.Sprintf("Chromium exited with code %d during startup.%s", rc, hint)
			if tail != "" {
				msg += "\n" + tail
			}
			return 0, "", msg
		}
		if !time.Now().Before(deadline) {
			return 0, "", "Chromium did not expose a DevTools endpoint in time."
		}
		select {
		case <-ctx.Done():
			return 0, "", "The browser launch was canceled before Chromium responded."
		case <-time.After(launchPoll):
		}
	}
}

// singletonPid returns the PID of the Chromium instance locking dir.
func singletonPid(dir string) (int, bool) {
	if _, pid, ok := singletonOwner(dir); ok {
		return pid, true
	}
	if runtime.GOOS == "windows" {
		return browser.Holder(dir)
	}
	return 0, false
}

// foreignHolder returns the SingletonLock PID if dir is locked by a browser in another host or PID namespace.
func foreignHolder(dir string) (int, bool) {
	host, pid, ok := singletonOwner(dir)
	if !ok {
		return 0, false
	}
	if terminal.Running(pid) && browser.NamesProfile(pid, dir) {
		return 0, false
	}
	hostname, _ := os.Hostname()
	if host != hostname || foreignRecorded(dir, pid) {
		return pid, true
	}
	return 0, false
}

// foreignRecorded reports whether a launch record from another PID namespace matches pid for dir.
func foreignRecorded(dir string, pid int) bool {
	state := sharedStateDir(dir)
	if state == "" {
		return false
	}
	_, path, found := readDevtools(dir)
	for _, name := range recordNames(state, dir, pid) {
		var rec record
		if !loadState(filepath.Join(state, name), &rec) || rec.PID != pid || sameNamespace(rec.NS) || !browser.SameProfile(rec.Dir, dir) {
			continue
		}
		if rec.Devtools == nil || found && *rec.Devtools == path {
			return true
		}
	}
	return false
}

// runningInstance returns the port, browser path, and PID of a live DevTools-enabled Chromium on dir.
func runningInstance(dir string) (int, string, int, bool) {
	pid, held := singletonPid(dir)
	port, path, found := readDevtools(dir)
	if !held || !found || !terminal.Running(pid) || !devtoolsLive(port, path) {
		return 0, "", 0, false
	}
	return port, path, pid, true
}

// removeTree deletes path recursively without following symlinks.
func removeTree(path string) {
	if info, err := os.Lstat(path); err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return
	}
	os.RemoveAll(path)
}

// prepareDir initializes dir (recreating ephemeral dirs) and clears any stale DevToolsActivePort.
func prepareDir(dir string, ephemeral bool) error {
	if ephemeral {
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return err
		}
		removeTree(dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	os.Remove(filepath.Join(dir, devtoolsFile))
	return nil
}

// spawn starts argv detached with output redirected to a rotated launch log via logs.Capture.
func spawn(cfg *config.Config, argv []string, env map[string]string, dir string) (*child, error) {
	out, err := logs.Capture(cfg, filepath.Join(dir, launchLog))
	if err != nil {
		return nil, err
	}
	defer out.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = proc.Environ(env)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = detached()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &child{cmd: cmd, done: make(chan struct{})}
	go func() {
		cmd.Wait()
		p.code = proc.ExitCode(cmd.ProcessState)
		close(p.done)
	}()
	return p, nil
}

// attachRunning leases an already-running local Chromium on a shared profile while holding the profile lock.
func attachRunning(key, dir, profile string) (*launched, error) {
	port, path, pid, ok := runningInstance(dir)
	if !ok {
		return nil, nil
	}
	log.Info().Msgf("browser: attaching to the Chromium already running on %s (pid %d)", dir, pid)
	b := newLaunched(key, port, path, pid, startOf(pid), dir, false, false, profile)
	if records := stateDir(b); records != "" {
		bindRecord(records, b)
		if err := adoptRecord(b); err != nil {
			return nil, err
		}
		if err := writeHold(recordPath(b), b); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// bindRecord associates b with its matching launch record across namespaces, preferring the local namespace.
func bindRecord(records string, b *launched) {
	own := recordName(b)
	names := recordNames(records, b.dir, b.pid)
	slices.SortStableFunc(names, func(x, y string) int {
		switch {
		case x == own && y != own:
			return -1
		case y == own && x != own:
			return 1
		}
		return 0
	})
	for _, name := range names {
		var rec record
		if loadState(filepath.Join(records, name), &rec) && recordIs(rec, b) {
			b.recordName = name
			if b.foreign {
				b.start = rec.Start
			}
			return
		}
	}
}

// attachForeign leases a Chromium instance running in another environment if its DevTools endpoint responds.
func attachForeign(key, dir, profile string, pid int) (*launched, error) {
	port, path, found := readDevtools(dir)
	if !found || !devtoolsLive(port, path) {
		return nil, nil
	}
	log.Info().Msgf("browser: attaching to Chromium running in another environment on %s (foreign pid %d)", dir, pid)
	b := newLaunched(key, port, path, pid, nil, dir, false, false, profile)
	b.foreign = true
	if records := stateDir(b); records != "" {
		bindRecord(records, b)
		if err := writeHold(recordPath(b), b); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// liveLocalHolder returns the PID of a live Chromium process in this environment holding dir.
func liveLocalHolder(dir string) (int, bool) {
	pid, ok := singletonPid(dir)
	if ok && terminal.Running(pid) && browser.NamesProfile(pid, dir) {
		return pid, true
	}
	return 0, false
}

// attachLocal attaches to this environment's Chromium on dir, waiting briefly if it is temporarily unresponsive. Another process's
// browser sends no event when it answers again, so the wait retries with backoff until the deadline or the end of ctx.
func attachLocal(ctx context.Context, cfg *config.Config, key, dir string, timeout time.Duration) (*launched, string) {
	attached, err := attachRunning(key, dir, profileDir(cfg))
	if err != nil {
		return nil, err.Error()
	}
	pid, held := 0, false
	if attached == nil {
		pid, held = liveLocalHolder(dir)
	}
	if !held {
		return attached, ""
	}
	deadline := time.Now().Add(min(unresponsiveWait, launchTimeout(cfg, timeout)))
	delay := 250 * time.Millisecond
	for attached == nil {
		if now, ok := liveLocalHolder(dir); !ok || now != pid {
			break
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Sprintf("The browser profile %s is in use by Chromium pid %d, which is not responding on its DevTools endpoint (paused, "+
				"hung, or started without remote debugging). icebath will not start a second browser on it. Try again once it responds, or stop it.",
				dir, pid)
		}
		pause := time.NewTimer(min(delay, max(0, time.Until(deadline))))
		select {
		case <-ctx.Done():
			pause.Stop()
			return nil, fmt.Sprintf("The browser launch was cancelled while Chromium pid %d on %s was not responding.", pid, dir)
		case <-pause.C:
		}
		delay *= 2
		if attached, err = attachRunning(key, dir, profileDir(cfg)); err != nil {
			return nil, err.Error()
		}
	}
	return attached, ""
}

// startShared attaches to or launches a shared profile's Chromium under the cross-process records lock.
func (r *registrant) startShared(ctx context.Context, cfg *config.Config, key, exe, dir string, packaged bool, opts launchOptions) (*launched, string) {
	if state := sharedStateDir(dir); state != "" {
		_, unlock, err := recordsLock(state, true)
		if err != nil {
			return nil, err.Error()
		}
		defer unlock()
	}
	var attached *launched
	if pid, ok := foreignHolder(dir); ok {
		var err error
		if attached, err = attachForeign(key, dir, profileDir(cfg), pid); err != nil {
			return nil, err.Error()
		}
		if attached == nil {
			return nil, fmt.Sprintf("The browser profile %s is in use by a Chromium process in another environment (a container or the host) that "+
				"cannot be reached or verified, so icebath will not start a second browser on it. Stop that browser, or set %s to another "+
				"path for this environment. If no browser is running, delete %s.", dir, browserconfig.UserDataDir,
				filepath.Join(dir, "SingletonLock"))
		}
	} else {
		var refused string
		if attached, refused = attachLocal(ctx, cfg, key, dir, opts.timeout); refused != "" {
			return nil, refused
		}
	}
	if attached == nil {
		if opts.prepare != nil {
			if failure := opts.prepare(); failure != "" {
				return nil, failure
			}
		}
		b, failure := r.launchOwned(ctx, cfg, key, exe, dir, false, packaged, opts)
		if b != nil && opts.verify != nil {
			refused := opts.verify(b)
			// A check cut short by a cancelled call proved nothing, so the unverified browser is not left registered.
			if refused == "" && ctx.Err() != nil {
				refused = "The browser launch was cancelled before its startup check finished. Nothing was kept."
			}
			if refused != "" {
				r.discardFresh(cfg, key, b)
				return nil, refused
			}
		}
		return b, failure
	}
	r.launcher.mu.Lock()
	r.launcher.browsers.set(key, attached)
	r.launcher.mu.Unlock()
	return attached, ""
}

func (r *registrant) keyLock(key string) *sync.Mutex {
	r.launcher.mu.Lock()
	defer r.launcher.mu.Unlock()
	l, ok := r.launcher.locks[key]
	if !ok {
		l = &sync.Mutex{}
		r.launcher.locks[key] = l
	}
	return l
}

// launch starts or reuses the Chromium instance for key without killing shared running browsers.
func (r *registrant) launch(ctx context.Context, cfg *config.Config, key string, opts launchOptions) (*launched, string) {
	l := r.keyLock(key)
	l.Lock()
	defer l.Unlock()
	// A profile a plugin runs elsewhere starts no browser here: that backend writes the profile's browser settings.
	if refused := profile.RunsElsewhere(cfg); refused != "" {
		return nil, refused
	}
	if existing := r.lookup(cfg, key); existing != nil {
		return existing, ""
	}
	r.launcher.mu.Lock()
	r.launcher.served[cfg.Profile()] = cfg
	r.launcher.mu.Unlock()
	exe := opts.exe
	packaged := exe == ""
	if packaged {
		if ok, hint := r.chromiumReady(ctx, cfg); !ok {
			return nil, hint
		}
		exe = r.browser.Resolved(cfg)
	}
	dir := opts.dir
	if dir == "" {
		dir = throwawayDir(cfg, key)
	}
	if opts.ephemeral {
		return r.launchOwned(ctx, cfg, key, exe, dir, true, packaged, opts)
	}
	return r.startShared(ctx, cfg, key, exe, dir, packaged, opts)
}

// launchOwned spawns an owned Chromium process and writes its launch record before waiting for readiness.
func (r *registrant) launchOwned(ctx context.Context, cfg *config.Config, key, exe, dir string, ephemeral, packaged bool, opts launchOptions) (*launched, string) {
	env := opts.env
	if env == nil {
		env = r.childEnv(ctx, cfg)
	}
	if err := prepareDir(dir, ephemeral); err != nil {
		return nil, fmt.Sprintf("Could not create the browser profile directory %s: %s", dir, err)
	}
	if err := browser.Seed(dir, !opts.userProfile); err != nil {
		return nil, fmt.Sprintf("Could not write browser anti-telemetry preferences into %s: %s", dir, err)
	}
	argv := chromiumArgv(cfg, exe, dir, packaged, showWindow(cfg, opts.headed, env), opts.bypass && r.browser.Bypass(), opts.extra)
	p, err := spawn(cfg, argv, env, dir)
	if err != nil {
		return nil, fmt.Sprintf("Failed to launch Chromium (%s): %s", exe, err)
	}
	pid := p.cmd.Process.Pid
	start := startOf(pid)
	starting := newLaunched(key, 0, "", pid, start, dir, true, ephemeral, profileDir(cfg))
	r.launcher.mu.Lock()
	r.launcher.starting.set(strconv.Itoa(pid), starting)
	r.launcher.mu.Unlock()
	writeRecord(starting)
	port, path, failure := waitForDevtools(ctx, p, dir, time.Now().Add(launchTimeout(cfg, opts.timeout)))
	if failure != "" {
		r.abandon(cfg, p, starting)
		return nil, failure
	}
	b := newLaunched(key, port, path, pid, start, dir, true, ephemeral, profileDir(cfg))
	writeRecord(b)
	r.launcher.mu.Lock()
	r.launcher.starting.del(strconv.Itoa(pid))
	r.launcher.browsers.set(key, b)
	r.launcher.procs[key] = p
	r.launcher.mu.Unlock()
	log.Info().Msgf("browser: launched Chromium pid %d for %s (port %d)", pid, key, port)
	return b, ""
}

// discardFresh stops a launch its verify refused. It runs inside the profile's cross-process step, so nobody else holds the browser,
// and stopBrowser would take that step's lock a second time.
func (r *registrant) discardFresh(cfg *config.Config, key string, b *launched) {
	r.launcher.mu.Lock()
	p := r.launcher.procs[key]
	r.launcher.mu.Unlock()
	r.terminateBrowser(cfg, b.pid, b.start, p)
	r.launcher.mu.Lock()
	r.forget(key, b, true)
	r.launcher.mu.Unlock()
}

func (r *registrant) abandon(cfg *config.Config, p *child, starting *launched) {
	r.launcher.mu.Lock()
	r.launcher.starting.del(strconv.Itoa(p.cmd.Process.Pid))
	r.launcher.mu.Unlock()
	if _, exited := p.poll(); !exited {
		r.terminateBrowser(cfg, starting.pid, starting.start, p)
	}
	removeRecord(starting)
	if starting.ephemeral {
		removeTree(starting.dir)
	}
}

// alive reports whether b is still running (caller holds r.launcher.mu).
func (r *registrant) alive(b *launched) bool {
	if p := r.launcher.procs[b.key]; p != nil && b.owned {
		_, exited := p.poll()
		return !exited
	}
	if b.pid <= 0 || !terminal.Running(b.pid) {
		return false
	}
	return b.start == nil || sameStart(startOf(b.pid), b.start)
}

// lookup returns the live browser for key, pruning dead entries and their leases.
func (r *registrant) lookup(cfg *config.Config, key string) *launched {
	r.launcher.mu.Lock()
	b := r.launcher.browsers.get(key)
	if b == nil {
		r.launcher.mu.Unlock()
		return nil
	}
	if !b.foreign {
		defer r.launcher.mu.Unlock()
		if r.alive(b) {
			return b
		}
		log.Info().Msgf("browser: Chromium for %s (pid %d) is gone", key, b.pid)
		r.forget(key, b, true)
		return nil
	}
	r.launcher.mu.Unlock()
	if port, path, found := readDevtools(b.dir); found && b.cdp == fmt.Sprintf("ws://127.0.0.1:%d%s", port, path) && devtoolsLive(port, path) {
		return b
	}
	r.launcher.mu.Lock()
	defer r.launcher.mu.Unlock()
	if r.launcher.browsers.get(key) == b {
		log.Info().Msg("browser: foreign Chromium for " + key + " has exited")
		r.forget(key, b, true)
	}
	return nil
}

// heir returns another key in this process sharing the same Chromium instance (caller holds r.launcher.mu).
func (r *registrant) heir(b *launched) (string, bool) {
	if b.ephemeral {
		return "", false
	}
	for _, k := range r.launcher.browsers.keys {
		other := r.launcher.browsers.m[k]
		if other != b && !other.ephemeral && sameBrowser(other, b) {
			return k, true
		}
	}
	return "", false
}

// sameBrowser reports whether a and b refer to the same Chromium launch.
func sameBrowser(a, b *launched) bool {
	return a.foreign == b.foreign && a.pid == b.pid && sameStart(a.start, b.start) && recordName(a) == recordName(b) && browser.SameProfile(a.dir, b.dir) &&
		(!a.foreign || a.cdp == b.cdp)
}

// forget removes key's browser entry and releases its hold unless inherited by an heir (caller holds r.launcher.mu).
func (r *registrant) forget(key string, b *launched, dropRecord bool) {
	var p *child
	heir, inherited := r.heir(b)
	if r.launcher.browsers.get(key) == b {
		r.launcher.browsers.del(key)
		p = r.launcher.procs[key]
		delete(r.launcher.procs, key)
	}
	if p != nil && inherited {
		if _, ok := r.launcher.procs[heir]; !ok {
			r.launcher.procs[heir] = p
		}
	}
	if !b.ephemeral && !inherited {
		if path := recordPath(b); path != "" {
			dropHold(path)
		}
	}
	if b.owned && dropRecord {
		removeRecord(b)
		if b.ephemeral {
			removeTree(b.dir)
		}
	}
}

// terminateBrowser terminates the browser process tree and waits for exit.
func (r *registrant) terminateBrowser(cfg *config.Config, pid int, start *int64, p *child) {
	if pid <= 0 {
		return
	}
	var started int64
	if start != nil {
		started = *start
	}
	r.terminal.Terminate(cfg, pid, started, true)
	if p != nil && !p.wait(5*time.Second) {
		p.cmd.Process.Kill()
	}
}

// stopBrowser releases the browser for key; only the last holder across processes stops a shared browser.
func (r *registrant) stopBrowser(cfg *config.Config, key string) {
	l := r.keyLock(key)
	l.Lock()
	defer l.Unlock()
	r.launcher.mu.Lock()
	b := r.launcher.browsers.get(key)
	p := r.launcher.procs[key]
	r.launcher.mu.Unlock()
	if b == nil {
		return
	}
	path := ""
	if !b.ephemeral {
		path = recordPath(b)
	}
	if path == "" {
		if b.owned {
			r.terminateBrowser(cfg, b.pid, b.start, p)
		}
		r.launcher.mu.Lock()
		r.forget(key, b, true)
		r.launcher.mu.Unlock()
		return
	}
	_, unlock, err := recordsLock(filepath.Dir(path), true)
	if err != nil {
		log.Error().Msgf("browser: could not stop the Chromium for %s: %s", key, err)
		return
	}
	defer unlock()
	r.launcher.mu.Lock()
	_, inherited := r.heir(b)
	r.launcher.mu.Unlock()
	if !inherited && lastHolderOut(path, b) {
		r.terminateBrowser(cfg, b.pid, b.start, p)
		os.Remove(path)
	}
	r.launcher.mu.Lock()
	r.forget(key, b, false)
	r.launcher.mu.Unlock()
}

// lastHolderOut drops this process's lease and reports whether this process should terminate the browser.
func lastHolderOut(path string, b *launched) bool {
	dropHold(path)
	if b.foreign {
		return false
	}
	others := otherHolders(path, b.start)
	var rec record
	have := fsx.Lexists(path) && loadState(path, &rec) && recordIs(rec, b)
	elsewhere := have && !(rec.OwnerPID == os.Getpid() && sameNamespace(rec.NS)) && ownerAlive(rec)
	if heir := successor(others); heir != nil && have && !elsewhere {
		if err := handOver(path, rec, heir); err != nil {
			log.Debug().Msgf("browser: could not hand over %s: %s", path, err)
		}
	}
	if len(others) > 0 || elsewhere {
		return false
	}
	return b.owned || have
}

// stopAll stops every browser registered by this process.
func (r *registrant) stopAll() {
	r.launcher.mu.Lock()
	keys := slices.Clone(r.launcher.browsers.keys)
	r.launcher.mu.Unlock()
	for _, key := range keys {
		r.stopBrowser(r.config, key)
	}
}

// devtoolsID returns the DevTools browser path suffix from b.cdp, or nil if absent.
func devtoolsID(b *launched) *string {
	at := strings.Index(b.cdp, "/devtools/browser/")
	if at < 0 {
		return nil
	}
	id := b.cdp[at:]
	return &id
}

// recordIs reports whether rec describes launch b.
func recordIs(rec record, b *launched) bool {
	if rec.PID != b.pid || !browser.SameProfile(rec.Dir, b.dir) {
		return false
	}
	if b.foreign {
		id := devtoolsID(b)
		return !sameNamespace(rec.NS) && rec.Devtools != nil && id != nil && *rec.Devtools == *id
	}
	return sameStart(rec.Start, b.start)
}

// sharedStateDir returns the private state directory for a shared profile's records and leases.
func sharedStateDir(dir string) string {
	root := privateDir(sharedRoot())
	if root == "" {
		return ""
	}
	return privateDir(filepath.Join(root, profileDigest(dir)[:32]))
}

func stateDir(b *launched) string {
	if b.ephemeral {
		return privateDir(recordsDir(b.profile))
	}
	return sharedStateDir(b.dir)
}

func recordPath(b *launched) string {
	records := stateDir(b)
	if records == "" {
		return ""
	}
	return filepath.Join(records, recordName(b))
}

// recordName returns the bound or namespace-scoped record filename for b.
func recordName(b *launched) string {
	if b.recordName != "" {
		return b.recordName
	}
	return fmt.Sprintf("%s-%d%s.json", profileDigest(b.dir)[:16], b.pid, nsTag())
}

func writeRecord(b *launched) {
	me := os.Getpid()
	rec := record{OwnerPID: me, OwnerStart: startOf(me), PID: b.pid, Start: b.start, Dir: b.dir, Profile: b.profile, Ephemeral: b.ephemeral,
		NS: nsValue(), Devtools: devtoolsID(b)}
	if path := recordPath(b); path != "" {
		if err := writeState(path, rec); err != nil {
			log.Debug().Msgf("browser: could not write launch record for pid %d: %s", b.pid, err)
		}
	}
}

func removeRecord(b *launched) {
	if path := recordPath(b); path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Msgf("browser: could not remove launch record for pid %d: %s", b.pid, err)
		}
	}
}

// ownerAlive reports whether the record's owner process is alive or from another PID namespace.
func ownerAlive(rec record) bool {
	if !sameNamespace(rec.NS) {
		return true
	}
	return processAlive(rec.OwnerPID, rec.OwnerStart)
}

// insideThrowaway reports whether dir is strictly inside profile's ephemeral root.
func insideThrowaway(dir, profile string) bool {
	if profile == "" {
		return false
	}
	return fsx.Below(fsx.Resolved(dir), fsx.Resolved(ephemeralRoot(profile)))
}

// recordedBrowser reports whether rec's PID is still the recorded Chromium process, verified by start time and command line.
func recordedBrowser(rec record, profile string) bool {
	if rec.PID <= 0 || !terminal.Running(rec.PID) {
		return false
	}
	if rec.Ephemeral && !insideThrowaway(rec.Dir, profile) {
		log.Debug().Msgf("browser: ignoring launch record for pid %d: %s is not a launcher profile dir", rec.PID, rec.Dir)
		return false
	}
	if rec.Start == nil || !sameStart(startOf(rec.PID), rec.Start) {
		return false
	}
	if !browser.NamesProfile(rec.PID, rec.Dir) {
		log.Warn().Msgf("browser: refusing to reap pid %d: its command line does not name %s", rec.PID, rec.Dir)
		return false
	}
	return true
}

// tracked returns the active or starting browser in this namespace matching rec.
func (r *registrant) tracked(rec record) *launched {
	r.launcher.mu.Lock()
	defer r.launcher.mu.Unlock()
	for _, b := range append(r.launcher.browsers.values(), r.launcher.starting.values()...) {
		if !b.foreign && recordIs(rec, b) {
			return b
		}
	}
	return nil
}

// adoptRecord transfers record ownership to this process after the previous owner crashed.
func adoptRecord(b *launched) error {
	path := recordPath(b)
	if path == "" || !fsx.Lexists(path) {
		return nil
	}
	var rec record
	if !loadState(path, &rec) || !recordIs(rec, b) || ownerAlive(rec) {
		return nil
	}
	me := os.Getpid()
	rec.OwnerPID, rec.OwnerStart = me, startOf(me)
	return writeState(path, rec)
}

// reapRecord terminates an orphaned browser when its owner and all holders have exited (caller holds records lock).
func (r *registrant) reapRecord(path, profile string) bool {
	var rec record
	if !loadState(path, &rec) || !sameNamespace(rec.NS) {
		return false
	}
	if b := r.tracked(rec); b != nil {
		if err := adoptRecord(b); err != nil {
			log.Error().Msgf("browser: could not adopt launch record %s: %s", path, err)
		}
		return false
	}
	if rec.OwnerPID != os.Getpid() && ownerAlive(rec) {
		return false
	}
	if others := otherHolders(path, rec.Start); len(others) > 0 {
		if heir := successor(others); heir != nil {
			if err := handOver(path, rec, heir); err != nil {
				log.Debug().Msgf("browser: could not hand over %s: %s", path, err)
			}
		}
		return false
	}
	reaped := recordedBrowser(rec, profile)
	if reaped {
		r.terminateBrowser(r.config, rec.PID, rec.Start, nil)
		log.Info().Msgf("browser: reaped orphaned Chromium pid %d (%s)", rec.PID, rec.Dir)
	}
	if rec.Ephemeral && insideThrowaway(rec.Dir, profile) && (reaped || !browser.RunningOn(rec.Dir)) {
		removeTree(rec.Dir)
	}
	os.Remove(path)
	return reaped
}

// reapState reaps orphaned records in a launcher state directory.
func (r *registrant) reapState(records, profile string) int {
	if !fsx.Lexists(records) {
		return 0
	}
	if !isPrivateDir(records) {
		log.Debug().Msg("browser: not reaping from " + records + ": not a private directory owned by this user")
		return 0
	}
	locked, unlock, err := recordsLock(records, profile != "")
	if err != nil {
		log.Error().Msgf("browser: could not lock %s for reaping: %s", records, err)
		return 0
	}
	defer unlock()
	if !locked {
		log.Debug().Msg("browser: " + records + " is locked by another launch or stop, deferring reap to next pass")
		return 0
	}
	entries, _ := os.ReadDir(records)
	reaped := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") && r.reapRecord(filepath.Join(records, e.Name()), profile) {
			reaped++
		}
	}
	dropDeadHolds(records)
	return reaped
}

// reclaimThrowaway removes ephemeral profile directories after their owner processes exit.
func reclaimThrowaway(profile string) {
	root := ephemeralRoot(profile)
	if !fsx.Lexists(root) || !isPrivateDir(root) {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	name := throwawayName()
	for _, e := range entries {
		m := name.FindStringSubmatch(e.Name())
		if m == nil || m[3] != nsTag() {
			continue
		}
		owner, err := strconv.Atoi(m[1])
		if err == nil && owner == os.Getpid() {
			continue
		}
		var started *int64
		if m[2] != "" {
			if v, err := strconv.ParseInt(m[2], 10, 64); err == nil {
				started = &v
			}
		}
		if err == nil && processAlive(owner, started) {
			continue
		}
		entry := filepath.Join(root, e.Name())
		if browser.RunningOn(entry) {
			log.Debug().Msg("browser: keeping ephemeral profile " + entry + ": Chromium still running")
			continue
		}
		removeTree(entry)
		log.Info().Msg("browser: removed ephemeral profile " + entry + " from exited icebath process")
	}
}

// SharedState returns the cross-process state directory for shared profile locks and records.
func SharedState() string {
	return sharedRoot()
}

// Reap stops orphaned Chromium instances across served and shared profiles and reclaims their ephemeral directories.
func (b *Browser) Reap() int {
	return b.r.reapBrowsers(nil)
}

// reapBrowsers stops orphaned Chromium instances across served, extra, and shared profiles and returns the stopped count.
func (r *registrant) reapBrowsers(extra []*config.Config) int {
	reaped := 0
	if root := sharedRoot(); fsx.Lexists(root) && isPrivateDir(root) {
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			reaped += r.reapState(filepath.Join(root, e.Name()), "")
		}
	}
	r.launcher.mu.Lock()
	profiles := map[string]bool{profileDir(r.config): true}
	for _, cfg := range r.launcher.served {
		profiles[profileDir(cfg)] = true
	}
	r.launcher.mu.Unlock()
	for _, cfg := range extra {
		profiles[profileDir(cfg)] = true
	}
	for _, dir := range slices.Sorted(func(yield func(string) bool) {
		for dir := range profiles {
			if !yield(dir) {
				return
			}
		}
	}) {
		reaped += r.reapState(recordsDir(dir), dir)
		reclaimThrowaway(dir)
	}
	return reaped
}
