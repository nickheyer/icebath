package tools

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// DefaultPort is the debugging port for /browser connect, and DefaultURL is its local HTTP address.
	DefaultPort = 9222
	DefaultURL  = "http://127.0.0.1:9222"
	stderrLog   = "launch-stderr.log"
	stderrTail  = 2000
)

// debugCandidates returns installed Chromium binary paths that support remote debugging in launch order, resolving bare names on path.
func debugCandidates(path string) []string {
	var out []string
	which := func(name string) string { return packages.Which(name, path) }
	bases := []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")}
	for _, b := range products {
		switch runtime.GOOS {
		case "darwin":
			out = append(out, b.macApp)
		case "windows":
			for _, name := range b.winBins {
				out = append(out, which(name))
			}
			for _, base := range bases {
				if base == "" {
					continue
				}
				for _, parts := range b.winInstall {
					out = append(out, filepath.Join(append([]string{base}, parts...)...))
				}
			}
		default:
			for _, name := range b.linuxBins {
				out = append(out, which(name))
			}
			out = append(out, b.linuxPaths...)
		}
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		for _, b := range products {
			for _, base := range []string{"/mnt/c/Program Files", "/mnt/c/Program Files (x86)"} {
				for _, parts := range b.winInstall {
					out = append(out, filepath.Join(append([]string{base}, parts...)...))
				}
			}
		}
	}
	seen := map[string]bool{}
	var found []string
	for _, p := range out {
		if p == "" {
			continue
		}
		key := fold(p)
		if seen[key] || !fsx.IsFile(p) {
			continue
		}
		seen[key] = true
		found = append(found, p)
	}
	return found
}

// searchPath returns the PATH value from env, or "" if absent.
func searchPath(env map[string]string) string {
	key, _ := terminal.PathKey(env)
	return env[key]
}

// debugDir returns the profile directory for the debug browser, separate from the user's regular profile.
func debugDir(cfg *config.Config) string { return filepath.Join(profileDir(cfg), "chrome-debug") }

// Capture identifies a log file written by a browser process launched for a profile.
type Capture struct {
	Title, Path string
}

// Captures returns existing log files for the debug browser and per-session Lightpanda servers.
func Captures(cfg *config.Config) []Capture {
	if cfg.Profile() == "" {
		return nil
	}
	var out []Capture
	if path := filepath.Join(debugDir(cfg), stderrLog); fsx.IsFile(path) {
		out = append(out, Capture{Title: "Browser started for the agent", Path: path})
	}
	matched, _ := filepath.Glob(filepath.Join(profileDir(cfg), "cache", "browser-use", "lightpanda", "*.log"))
	for _, path := range matched {
		out = append(out, Capture{Title: "Lightpanda " + strings.TrimSuffix(filepath.Base(path), ".log"), Path: path})
	}
	return out
}

func debugArgs(cfg *config.Config, port int) []string {
	return append([]string{fmt.Sprintf("--remote-debugging-port=%d", port), "--user-data-dir=" + debugDir(cfg)}, browser.QuietArgs()...)
}

func bindable(network, host string, port int) bool {
	lc := net.ListenConfig{Control: reuseAddr}
	ln, err := lc.Listen(context.Background(), network, net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// freeDebugPort returns the first port after preferred that binds on both IPv4 and IPv6 loopback, falling back to preferred + 1.
func freeDebugPort(preferred, attempts int) int {
	for p := preferred + 1; p < preferred+1+attempts; p++ {
		if bindable("tcp4", "127.0.0.1", p) && bindable("tcp6", "::1", p) {
			return p
		}
	}
	return preferred + 1
}

// manualCommand returns a command the user can run to start a debuggable browser on path, or "" if none is found (except macOS Chrome).
func manualCommand(cfg *config.Config, path string, port int) string {
	if candidates := debugCandidates(path); len(candidates) > 0 {
		argv := append([]string{candidates[0]}, debugArgs(cfg, port)...)
		if runtime.GOOS == "windows" {
			quoted := make([]string, len(argv))
			for i, a := range argv {
				quoted[i] = windowsArg(a)
			}
			return strings.Join(quoted, " ")
		}
		return strs.Quote(argv...)
	}
	if runtime.GOOS == "darwin" {
		return `open -a "Google Chrome" --args ` + strs.Quote(debugArgs(cfg, port)...)
	}
	return ""
}

// windowsArg quotes an argument according to Windows command-line parsing rules.
func windowsArg(a string) string {
	if a != "" && !strings.ContainsAny(a, " \t\n\v\"") {
		return a
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, c := range a {
		switch c {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes*2+1))
			b.WriteRune(c)
			slashes = 0
			continue
		default:
			b.WriteString(strings.Repeat(`\`, slashes))
			slashes = 0
			b.WriteRune(c)
			continue
		}
	}
	b.WriteString(strings.Repeat(`\`, slashes*2))
	b.WriteByte('"')
	return b.String()
}

// attempt records a browser launch attempt and any exit diagnostics.
type attempt struct {
	binary, state string
	code          *int
	tail          string
}

// hint returns a user-facing explanation for why launching a debuggable browser failed, or "".
func hint(attempts []*attempt) string {
	for _, a := range attempts {
		if a.state == "exited" && a.code != nil && *a.code == 0 {
			name := filepath.Base(a.binary)
			return name + " closed at once without opening its debugging port, most likely because a copy of it was already running. Close every " +
				name + " window, including any left running in the background, then connect again."
		}
	}
	for _, a := range attempts {
		if a.state == "exited" && a.tail != "" {
			lines := strings.Split(a.tail, "\n")
			return filepath.Base(a.binary) + " closed before its debugging port opened. Last output: " + strings.TrimSpace(lines[len(lines)-1])
		}
	}
	return ""
}

func readTail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > stderrTail {
		data = data[len(data)-stderrTail:]
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(data), "�"))
}

// launchDebug tries candidate Chromium binaries until one opens port or stays alive past the initial 2-second startup check.
func launchDebug(ctx context.Context, cfg *config.Config, env map[string]string, port int) (*terminal.HostProc, []*attempt) {
	dir := debugDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Info().Msgf("browser debug launch: could not create %s: %s", dir, err)
		return nil, nil
	}
	candidates := debugCandidates(searchPath(env))
	if len(candidates) == 0 {
		log.Info().Msgf("browser debug launch: no Chromium-family binary found (system=%s)", runtime.GOOS)
		return nil, nil
	}
	logPath := filepath.Join(dir, stderrLog)
	var attempts []*attempt
	for _, candidate := range candidates {
		hp, err := spawnDebug(cfg, env, candidate, port, logPath)
		if err != nil {
			attempts = append(attempts, &attempt{binary: candidate, state: "spawn-failed"})
			log.Info().Msgf("browser debug launch: failed to spawn %s: %s", candidate, err)
			continue
		}
		log.Info().Msgf("browser debug launch: spawned %s (pid=%d) with --remote-debugging-port=%d", candidate, hp.Pid(), port)
		state := "starting"
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			if discoverLocal(ctx, port, 100*time.Millisecond) != "" {
				state = "ready"
				break
			}
			select {
			case <-hp.Done():
				state = "exited"
			case <-ctx.Done():
				hp.KillTree()
				return nil, attempts
			case <-time.After(100 * time.Millisecond):
			}
			if state == "exited" {
				break
			}
		}
		a := &attempt{binary: candidate, state: state}
		attempts = append(attempts, a)
		if state != "exited" {
			return hp, attempts
		}
		code, _ := hp.Wait(0)
		a.code, a.tail = &code, readTail(logPath)
		tail := ""
		if a.tail != "" {
			tail = ". Last stderr output: " + a.tail
		}
		log.Warn().Msgf("browser debug launch: %s exited (code=%d) before port %d opened%s", candidate, code, port, tail)
	}
	return nil, attempts
}

// spawnDebug launches program detached under terminal.Watch with stderr redirected to a rotated log file via logs.Capture.
func spawnDebug(cfg *config.Config, env map[string]string, program string, port int, logPath string) (*terminal.HostProc, error) {
	f, err := logs.Capture(cfg, logPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cmd := exec.Command(program, debugArgs(cfg, port)...)
	cmd.Env = proc.Environ(env)
	cmd.Stderr = f
	cmd.SysProcAttr = debugDetached()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return terminal.Watch(cmd), nil
}

// defaultLocal reports whether u is the default local debugging discovery URL.
func defaultLocal(u *url.URL) bool {
	port := u.Port()
	if port == "" {
		port = "80"
	}
	host := strings.ToLower(u.Hostname())
	return (u.Scheme == "http" || u.Scheme == "ws") && (host == "127.0.0.1" || host == "localhost") && port == "9222" &&
		(u.Path == "" || u.Path == "/" || u.Path == "/json" || u.Path == "/json/version")
}

// httpReachable reports whether /json/version or /json returns a 2xx status, keeping Basic auth and Referer on the initial origin.
func httpReachable(ctx context.Context, env httpx.Env, u *url.URL, timeout time.Duration) bool {
	scheme := map[string]string{"ws": "http", "wss": "https"}[u.Scheme]
	if scheme == "" {
		scheme = u.Scheme
	}
	root := (&url.URL{Scheme: scheme, User: u.User, Host: u.Host}).String()
	client := &http.Client{Timeout: timeout, Transport: browser.DevToolsTransport(env), CheckRedirect: httpx.Redirect}
	for _, target := range []string{root + "/json/version", root + "/json"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true
		}
	}
	return false
}

// localDefault finds or starts the local debug browser and reports progress via say.
func (b *Browser) localDefault(ctx context.Context, cfg *config.Config, port int, say func(message, level string)) string {
	if found := discoverLocal(ctx, port, 2*time.Second); found != "" {
		say("Found a browser with remote debugging at "+found+".", "info")
		return found
	}
	launch := port
	if portInUse(port, 500*time.Millisecond) {
		launch = freeDebugPort(port, 10)
		say(fmt.Sprintf("Another program uses port %d, such as a code editor's debugger or a development server. Starting a browser with remote "+
			"debugging on port %d instead.", port, launch), "info")
	} else {
		say("No browser with remote debugging is running; starting a local browser.", "info")
	}
	env := b.r.personalEnv(cfg)
	spawned, attempts := launchDebug(ctx, cfg, env, launch)
	found := ""
	if spawned != nil {
		for deadline := time.Now().Add(10 * time.Second); found == "" && time.Now().Before(deadline); {
			if found = discoverLocal(ctx, launch, time.Second); found == "" {
				select {
				case <-ctx.Done():
					spawned.KillTree()
					return ""
				case <-spawned.Done():
					deadline = time.Time{}
				case <-time.After(500 * time.Millisecond):
				}
			}
		}
		if found == "" {
			spawned.KillTree()
		}
	}
	if found != "" {
		say(fmt.Sprintf("Started a browser with remote debugging on port %d.", launch), "info")
		return found
	}
	if h := hint(attempts); h != "" {
		say(h, "error")
	}
	var lines []string
	if command := manualCommand(cfg, searchPath(env), launch); command != "" {
		lines = []string{"Start a browser with remote debugging with this command, then connect again:", command}
	} else {
		lines = []string{"No Chrome, Edge, Brave or other Chromium browser was found on this computer.",
			fmt.Sprintf("Install a Chromium browser, start it with --remote-debugging-port=%d, then connect again.", launch)}
	}
	lines = append(lines, "The browser is not connected yet.")
	for _, line := range lines {
		say(line, "error")
	}
	return ""
}

// BadAddress is returned when /browser connect rejects an invalid browser address.
type BadAddress struct{ Message string }

func (e *BadAddress) Error() string { return e.Message }

// Masked redacts held secrets, credential shapes, query secrets, long path tokens, and userinfo passwords from text.
func Masked(cfg *config.Config, text string) string { return redactEndpoint(cfg, text) }

// Connect validates, discovers, or launches the browser at address and attaches the profile's browser tools.
func (b *Browser) Connect(ctx context.Context, cfg *config.Config, address string, say func(message, level string)) (bool, string, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		address = DefaultURL
	}
	target := address
	if !strings.Contains(address, "://") {
		target = "http://" + address
	}
	// Redact credentials from the address before including it in error messages.
	shown := redactEndpoint(cfg, address)
	u, err := url.Parse(target)
	if err != nil {
		return false, "", &BadAddress{"“" + shown + "” is not a valid address. Provide one such as " + DefaultURL + "."}
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return false, "", &BadAddress{"“" + shown + "” is not a browser address. It must start with http://, https://, ws:// or wss://."}
	}
	if u.Hostname() == "" {
		return false, "", &BadAddress{"“" + shown + "” is missing a host. Provide an address such as " + DefaultURL + "."}
	}
	port := 80
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port <= 0 || port > 65535 {
			return false, "", &BadAddress{"The port in “" + shown + "” must be a number from 1 to 65,535."}
		}
	} else if u.Scheme == "https" || u.Scheme == "wss" {
		port = 443
	}
	local := defaultLocal(u)
	if local {
		address, port = DefaultURL, DefaultPort
		u, _ = url.Parse(address)
	}
	switch {
	case (u.Scheme == "ws" || u.Scheme == "wss") && strings.HasPrefix(u.Path, "/devtools/browser/"):
		conn, err := httpx.Dialing(&net.Dialer{Timeout: 2 * time.Second})(ctx, "tcp", net.JoinHostPort(u.Hostname(), strconv.Itoa(port)))
		if err != nil {
			log.Debug().Str("address", shown).Err(err).Msg("browser connect: dial failed")
			return false, "", fmt.Errorf("Could not reach a browser at %s. Check the address, and check that remote debugging is enabled in "+
				"the browser.", shown)
		}
		conn.Close()
	case local:
		found := b.localDefault(ctx, cfg, port, say)
		if found == "" {
			return false, address, nil
		}
		address = found
		u, _ = url.Parse(found)
	case !httpReachable(ctx, cfg.Getenv, u, 2*time.Second):
		return false, "", errors.New("Could not reach a browser at " + shown + ". Check the address, and check that remote " +
			"debugging is enabled in the browser.")
	}
	normalized := u.String()
	if !strings.HasPrefix(u.Path, "/devtools/browser/") {
		bare := *u
		bare.Path, bare.RawPath, bare.RawQuery, bare.ForceQuery, bare.Fragment, bare.RawFragment = "", "", "", false, "", ""
		normalized = bare.String()
	}
	b.Attach(ctx, cfg, normalized, normalized)
	if err := cfg.Set(browserconfig.CDPURL, normalized); err != nil {
		return true, normalized, fmt.Errorf("The browser is connected until icebath stops, but its address was not saved for future "+
			"sessions: %w", err)
	}
	return true, normalized, nil
}

// Disconnect detaches the profile's browser tools, clears the saved address, and reports any overriding environment variable.
func (b *Browser) Disconnect(ctx context.Context, cfg *config.Config) (string, bool, error) {
	b.Attach(ctx, cfg, "", "")
	if err := cfg.Set(browserconfig.CDPURL, nil); err != nil {
		return "", false, err
	}
	if variable := b.Holder(cfg); variable != "" {
		return "Disconnected, but " + variable + " still sets a browser address that takes precedence while set.", true, nil
	}
	return "Disconnected. The agent will launch its own browser again.", false, nil
}

// Holder returns the environment variable overriding the browser address setting, or "".
func (b *Browser) Holder(cfg *config.Config) string {
	_, setting, ok := cfg.Setting(browserconfig.CDPURL)
	if !ok {
		return ""
	}
	if source, variable := cfg.Source(setting); source == config.FromEnvironment {
		return variable
	}
	return ""
}
