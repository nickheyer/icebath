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

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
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

// Names of throwaway profiles: digest, owner pid, its start time and the namespace tag
var throwawayName = regexp.MustCompile(`^[0-9a-f]{16}-(\d+)(?:-(\d+))?(-n[0-9a-f]{12})?$`)

// A Chromium this process launched or attached to on a shared profile
type launched struct {
	key string
	pid int
	// Start time of the process, nil when it could not be read
	start     *int64
	cdp       string
	http      string
	dir       string
	owned     bool
	ephemeral bool
	// Profile folder that the browser serves
	profile string
	// Record file name that keys the holds once bindRecord finds the record. recordName builds the name while this is empty
	recordName string
	// Held from another PID namespace, so its pid is never signalled and its endpoint says whether it lives
	foreign bool
}

// launchOptions configures a launch: the program to start or attach, the profile folder and the launch settings. An empty program means
// the packaged Chromium.
type launchOptions struct {
	exe       string
	dir       string
	ephemeral bool
	headed    *bool
	extra     []string
	env       map[string]string
	timeout   time.Duration
	bypass    bool
	// Readies the profile before a launch, the failure it says ending it
	prepare func() string
	// The copy of the user's own profile, which keeps its browser sign in
	userProfile bool
}

// child is a Chromium started here. A goroutine reaps its exit.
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

// Ordered table of browsers by key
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

// launcher tracks the browsers that this process launched or leased by key, the starting browsers by pid, and the profiles that it served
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

// throwawayDir returns the throwaway profile folder for the key, under the profile and named by the key digest, the owner pid, its start
// time and the namespace tag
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

// How long a launch waits: the one given, otherwise the command timeout and never under the first launch minimum
func launchTimeout(cfg *config.Config, given time.Duration) time.Duration {
	if given > 0 {
		return given
	}
	return max(commandTimeout(cfg), minFirstLaunch)
}

// Headless unless the profile shows the window, and a Linux or Android machine without a display, such as Termux without Termux:X11,
// always headless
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

// chromiumArgv builds the launch argv from its inputs, the host sandbox facts and browser.chromium_args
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
	if bypass && browser.Bypass() {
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

// isPrivateDir reports whether the path is a real folder that this user owns and that group and other users cannot write. Windows checks
// only that the path is a folder.
func isPrivateDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || ownedClosed(info)
}

// The folder made 0700 when missing, empty when one that is there is not private to this user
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

// sharedRoot returns the root folder for the launcher state that every icebath on this machine keeps for this user's shared profiles
func sharedRoot() string {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, _ := os.UserHomeDir()
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "icebath", "locks", sharedProfilesDirname)
}

// One digest per profile folder however it is spelled
func profileDigest(dir string) string {
	sum := sha256.Sum256([]byte(fsx.Resolved(dir)))
	return hex.EncodeToString(sum[:])
}

// DevTools port and browser path once Chromium wrote both lines, false before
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

// Last characters of the launch log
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

// Host and pid Chromium wrote into the profile's SingletonLock link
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

// Record names of one profile's browser pid from any namespace, sorted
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

// devtoolsProbe asks the DevTools endpoint on this machine, never through a proxy. It never follows a redirect, because the transport has
// no proxy and a redirect off this machine would skip the profile proxy and could count another server's answer as a live browser.
var devtoolsProbe = &http.Client{Timeout: 2 * time.Second, Transport: browser.LocalDevTools,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// devtoolsLive reports whether the port answers /json/version with a 2xx status and the browser id from the DevToolsActivePort file. The
// probe never follows a redirect, so a redirect never counts as that answer.
func devtoolsLive(port int, path string) bool {
	resp, err := devtoolsProbe.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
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

// A Chromium is on disk, the package manager's pinned one installed once a process when none is and the profile allows it. Else what to do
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

// waitForDevtools returns the DevTools port and browser path once Chromium writes them. Otherwise it returns a failure that says why:
// Chromium exited, the deadline passed without an endpoint, or the call that launched Chromium ended.
func waitForDevtools(ctx context.Context, p *child, dir string, deadline time.Time) (int, string, string) {
	for {
		if port, path, found := readDevtools(dir); found {
			return port, path, ""
		}
		if rc, exited := p.poll(); exited {
			tail := logTail(dir)
			hint := ""
			if strings.Contains(strings.ToLower(tail), "sandbox") {
				hint = " Chromium's sandbox could not start. Adding --no-sandbox to Flags under Advanced in /browser lets it start without one."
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
			return 0, "", "The browser launch was stopped before Chromium answered."
		case <-time.After(launchPoll):
		}
	}
}

// singletonPid returns the pid for the Chromium that holds the folder: the SingletonLock owner, or on Windows the browser with a command
// line that refers to the folder.
func singletonPid(dir string) (int, bool) {
	if _, pid, ok := singletonOwner(dir); ok {
		return pid, true
	}
	if runtime.GOOS == "windows" {
		return browser.Holder(dir)
	}
	return 0, false
}

// foreignHolder returns the SingletonLock pid for a Chromium on the folder that runs where this process cannot verify it: on another
// machine or in another PID namespace.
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

// foreignRecorded reports whether a launch record from another PID namespace has the pid for the folder's current or starting browser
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

// runningInstance returns the port, browser path and pid for a live Chromium that serves DevTools on the folder
func runningInstance(dir string) (int, string, int, bool) {
	pid, held := singletonPid(dir)
	port, path, found := readDevtools(dir)
	if !held || !found || !terminal.Running(pid) || !devtoolsLive(port, path) {
		return 0, "", 0, false
	}
	return port, path, pid, true
}

// Removes a tree as rmtree ignoring errors, never following a link
func removeTree(path string) {
	if info, err := os.Lstat(path); err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return
	}
	os.RemoveAll(path)
}

// A fresh folder for a throwaway profile, the one there for a shared one, either without a stale DevToolsActivePort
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

// spawn starts argv detached and writes its output to the profile launch log. logs.Capture first rotates the output from the previous
// launch, like every log for a program that outlives icebath.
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

// The live Chromium already on a shared profile, leased. The profile's lock held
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

// bindRecord binds the browser to the launch record for this launch in any namespace, and tries the record from this namespace first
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

// The Chromium another environment runs on the folder, leased when its endpoint answers here, never adopted
func attachForeign(key, dir, profile string, pid int) (*launched, error) {
	port, path, found := readDevtools(dir)
	if !found || !devtoolsLive(port, path) {
		return nil, nil
	}
	log.Info().Msgf("browser: attaching to the Chromium another environment runs on %s (its pid %d there)", dir, pid)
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

// liveLocalHolder returns the pid for the live Chromium that this environment runs on the folder. It returns false when no Chromium holds
// the folder or the lock is stale.
func liveLocalHolder(dir string) (int, bool) {
	pid, ok := singletonPid(dir)
	if ok && terminal.Running(pid) && browser.NamesProfile(pid, dir) {
		return pid, true
	}
	return 0, false
}

// Attaches to this environment's Chromium on the folder, waiting out one that stopped answering before refusing it
func attachLocal(cfg *config.Config, key, dir string, timeout time.Duration) (*launched, string) {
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
				"hung, or started without remote debugging). Icebath will not start a second browser on it. Try again once it responds, or stop it.",
				dir, pid)
		}
		time.Sleep(min(delay, max(0, time.Until(deadline))))
		delay *= 2
		if attached, err = attachRunning(key, dir, profileDir(cfg)); err != nil {
			return nil, err.Error()
		}
	}
	return attached, ""
}

// Attaches to or launches a shared profile's one Chromium as one step, under the profile's lock across processes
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
			return nil, fmt.Sprintf("The browser profile %s is in use by a Chromium in another environment (a container or the host) that this "+
				"process can neither reach nor verify, so Icebath will not start a second browser on it. Stop that browser, or set "+
				"Folder under Advanced in /browser to another folder for this environment. If no browser runs there any more, delete %s.", dir,
				filepath.Join(dir, "SingletonLock"))
		}
	} else {
		var refused string
		if attached, refused = attachLocal(cfg, key, dir, opts.timeout); refused != "" {
			return nil, refused
		}
	}
	if attached == nil {
		if opts.prepare != nil {
			if failure := opts.prepare(); failure != "" {
				return nil, failure
			}
		}
		return r.launchOwned(ctx, cfg, key, exe, dir, false, packaged, opts)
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

// launch starts or reuses the Chromium for the key. This process attaches to the live browser on a shared profile and never kills it.
func (r *registrant) launch(ctx context.Context, cfg *config.Config, key string, opts launchOptions) (*launched, string) {
	l := r.keyLock(key)
	l.Lock()
	defer l.Unlock()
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

// Spawns a Chromium this process owns, recorded before its readiness wait so a crash leaves it reapable
func (r *registrant) launchOwned(ctx context.Context, cfg *config.Config, key, exe, dir string, ephemeral, packaged bool, opts launchOptions) (*launched, string) {
	env := opts.env
	if env == nil {
		env = r.childEnv(ctx, cfg)
	}
	if err := prepareDir(dir, ephemeral); err != nil {
		return nil, fmt.Sprintf("Could not create the browser profile directory %s: %s", dir, err)
	}
	if err := browser.Seed(dir, !opts.userProfile); err != nil {
		return nil, fmt.Sprintf("Could not write the preferences that keep the browser from calling home into %s: %s", dir, err)
	}
	argv := chromiumArgv(cfg, exe, dir, packaged, showWindow(cfg, opts.headed, env), opts.bypass, opts.extra)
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

// Whether a browser still runs, as its child or by its pid and start time. The launcher lock held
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

// lookup returns the live browser for the key. It drops a dead browser together with the files and holds it left.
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
		log.Info().Msg("browser: the Chromium another environment ran for " + key + " is gone")
		r.forget(key, b, true)
	}
	return nil
}

// heir returns another key in this process on the same shared Chromium, which takes over the hold for that browser. The caller has the
// launcher lock.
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

// One launch by profile, pid, start time and record, a foreign one also by its endpoint
func sameBrowser(a, b *launched) bool {
	return a.foreign == b.foreign && a.pid == b.pid && sameStart(a.start, b.start) && recordName(a) == recordName(b) && browser.SameProfile(a.dir, b.dir) &&
		(!a.foreign || a.cdp == b.cdp)
}

// Drops the key's browser, its hold unless an heir takes it, and an owned one's record. The launcher lock held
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

// terminateBrowser stops the browser parent first and then the rest of its process tree, and waits for the browser to exit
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

// stopBrowser releases the browser for the key. Only the last holder across processes stops a shared browser.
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

// lastHolderOut drops the hold for this process and reports whether this process should stop the browser: no other live process has a
// hold on it, no live owner elsewhere has its launch record, and this process owns the browser or has its launch record.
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

// Stops every browser this process launched
func (r *registrant) stopAll() {
	r.launcher.mu.Lock()
	keys := slices.Clone(r.launcher.browsers.keys)
	r.launcher.mu.Unlock()
	for _, key := range keys {
		r.stopBrowser(r.config, key)
	}
}

// devtoolsID returns the DevTools browser path in the endpoint, which is new for each launch, or nil before the browser is up
func devtoolsID(b *launched) *string {
	at := strings.Index(b.cdp, "/devtools/browser/")
	if at < 0 {
		return nil
	}
	id := b.cdp[at:]
	return &id
}

// recordIs reports whether the record describes this launch: by start time here, or by the DevTools id from another namespace for a foreign
// browser.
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

// A shared profile's own private folder of launch records, holds and lock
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

// recordName returns the record file name that keys the holds for the browser: the bound name, otherwise the name for this namespace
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

// Whether the record's owner lives, or can't be proven gone since another PID namespace wrote it
func ownerAlive(rec record) bool {
	if !sameNamespace(rec.NS) {
		return true
	}
	return processAlive(rec.OwnerPID, rec.OwnerStart)
}

// Whether the folder is strictly inside the profile's throwaway root
func insideThrowaway(dir, profile string) bool {
	if profile == "" {
		return false
	}
	return fsx.Below(fsx.Resolved(dir), fsx.Resolved(ephemeralRoot(profile)))
}

// recordedBrowser reports whether a live pid is the recorded browser, proven by its start time together with its command line and never
// by the command line only.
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

// tracked returns the launched or starting browser in this namespace that the record describes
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

// adoptRecord takes over the launch record from a crashed owner for a browser that this process uses. Only the owner in the record changes.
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

// reapRecord reaps one record while the caller has the records lock. It stops a browser when its owner and every holder are gone.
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

// reapState reaps one launcher state folder. A shared profile with a taken lock waits for the next pass.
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
		log.Debug().Msg("browser: " + records + " is busy (a launch or stop holds it), so the next pass reaps it")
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

// reclaimThrowaway removes the throwaway folders in the profile with an owner that is gone. It keeps the folders for a live owner and the
// folders from another namespace.
func reclaimThrowaway(profile string) {
	root := ephemeralRoot(profile)
	if !fsx.Lexists(root) || !isPrivateDir(root) {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		m := throwawayName.FindStringSubmatch(e.Name())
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
			log.Debug().Msg("browser: keeping the throwaway profile " + entry + ": a Chromium still runs on it")
			continue
		}
		removeTree(entry)
		log.Info().Msg("browser: removed the throwaway profile " + entry + " of an Icebath process that is gone")
	}
}

// SharedState returns the folder for the launcher state of this user's shared profiles. Every icebath on this computer shares the folder,
// and the folder outlives them.
func SharedState() string {
	return sharedRoot()
}

// Reap stops each Chromium with an owner that is gone, in the profiles this icebath serves and in every shared profile, and reclaims their
// throwaway folders. It returns how many browsers it stopped.
func (b *Browser) Reap() int {
	return b.r.reapBrowsers(nil)
}

// reapBrowsers stops each Chromium with an owner that is gone in every profile served and in every shared profile, and reclaims their
// throwaway folders. extra adds profiles to the profiles served. It returns how many browsers it stopped.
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
