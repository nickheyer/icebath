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

	"github.com/nickheyer/icebath/v2/internal/browser"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// DefaultPort is the debugging port for the browser that /browser connect starts, and DefaultURL is the local address for that port
	DefaultPort = 9222
	DefaultURL  = "http://127.0.0.1:9222"
	stderrLog   = "launch-stderr.log"
	stderrTail  = 2000
)

// debugCandidates returns the path for every Chromium program on this machine that can start with a debugging port, in the order the
// launch tries them. A program listed by its bare name is looked up on path, the search path for the browser.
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

// searchPath returns the search path variable from the environment, or an empty string when the environment has no search path
func searchPath(env map[string]string) string {
	key, _ := terminal.PathKey(env)
	return env[key]
}

// debugDir returns the profile folder for the debug browser, apart from the user's everyday browser profile
func debugDir(cfg *config.Config) string { return filepath.Join(profileDir(cfg), "chrome-debug") }

// A file a program the browser tools start for a profile writes its output to, which outlives icebath
type Capture struct {
	Title, Path string
}

// Captures returns the output files that exist for the programs that the browser tools started for the profile: the debug browser for
// the agent and the lightpanda server for each session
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

// freeDebugPort returns the first port after preferred that both loopbacks can bind, trying up to attempts ports, and returns preferred + 1
// when no port in that range binds
func freeDebugPort(preferred, attempts int) int {
	for p := preferred + 1; p < preferred+1+attempts; p++ {
		if bindable("tcp4", "127.0.0.1", p) && bindable("tcp6", "::1", p) {
			return p
		}
	}
	return preferred + 1
}

// manualCommand returns a command that the user can run to start a debuggable browser found on path. It returns an empty string when path
// has no browser, except on macOS, where it returns the command that opens Google Chrome.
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

// One argument quoted the way a Windows program reads its command line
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

// One launch tried: the program, how it ended up, its exit code and what it last wrote
type attempt struct {
	binary, state string
	code          *int
	tail          string
}

// hint returns the reason the launch did not leave a debuggable browser, or an empty string when no attempt explains it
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
			return filepath.Base(a.binary) + " closed before its debugging port opened. It last printed: " + strings.TrimSpace(lines[len(lines)-1])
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

// launchDebug starts each Chromium program on this machine with the debugging port in the environment until one keeps running. It reports
// whether one did and returns every attempt.
func launchDebug(ctx context.Context, cfg *config.Config, env map[string]string, port int) (bool, []*attempt) {
	dir := debugDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Info().Msgf("browser debug launch: could not create %s: %s", dir, err)
		return false, nil
	}
	candidates := debugCandidates(searchPath(env))
	if len(candidates) == 0 {
		log.Info().Msgf("browser debug launch: no Chromium-family binary found (system=%s)", runtime.GOOS)
		return false, nil
	}
	logPath := filepath.Join(dir, stderrLog)
	var attempts []*attempt
	for _, candidate := range candidates {
		cmd, err := spawnDebug(cfg, env, candidate, port, logPath)
		if err != nil {
			attempts = append(attempts, &attempt{binary: candidate, state: "spawn-failed"})
			log.Info().Msgf("browser debug launch: failed to spawn %s: %s", candidate, err)
			continue
		}
		log.Info().Msgf("browser debug launch: spawned %s (pid=%d) with --remote-debugging-port=%d", candidate, cmd.Process.Pid, port)
		exited := make(chan struct{})
		var code int
		go func() {
			cmd.Wait()
			code = proc.ExitCode(cmd.ProcessState)
			close(exited)
		}()
		state := "starting"
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			if discoverLocal(ctx, port, 100*time.Millisecond) != "" {
				state = "ready"
				break
			}
			select {
			case <-exited:
				state = "exited"
			case <-time.After(100 * time.Millisecond):
			}
			if state == "exited" {
				break
			}
		}
		a := &attempt{binary: candidate, state: state}
		attempts = append(attempts, a)
		if state != "exited" {
			return true, attempts
		}
		<-exited
		a.code, a.tail = &code, readTail(logPath)
		tail := ""
		if a.tail != "" {
			tail = ". The end of its error output: " + a.tail
		}
		log.Warn().Msgf("browser debug launch: %s exited (code=%d) before port %d opened%s", candidate, code, port, tail)
	}
	return false, attempts
}

// spawnDebug starts one program detached in the environment, which personalEnv builds from the user's own environment. The program output
// is dropped and its errors go to the launch log. logs.Capture first rotates the errors from the previous launch, like every log for a
// program that outlives icebath.
func spawnDebug(cfg *config.Config, env map[string]string, program string, port int, logPath string) (*exec.Cmd, error) {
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
	return cmd, nil
}

// Whether the address is the local default, found over discovery, never a concrete websocket
func defaultLocal(u *url.URL) bool {
	port := u.Port()
	if port == "" {
		port = "80"
	}
	host := strings.ToLower(u.Hostname())
	return (u.Scheme == "http" || u.Scheme == "ws") && (host == "127.0.0.1" || host == "localhost") && port == "9222" &&
		(u.Path == "" || u.Path == "/" || u.Path == "/json" || u.Path == "/json/version")
}

// httpReachable reports whether /json/version or /json on the host answers with a 2xx status, asked in the environment, such as the
// profile environment. The probe sends the address user info as Basic credentials and follows redirects with httpx.Redirect, like the
// /json/version discovery after it: the user info, the Referer and every credential header stay on the first origin.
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

// Finds or launches the default local debug browser, telling each step. Empty when none answers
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
		say("No browser with remote debugging is running, so icebath is starting one.", "info")
	}
	env := b.r.personalEnv(cfg)
	launched, attempts := launchDebug(ctx, cfg, env, launch)
	found := ""
	if launched {
		for deadline := time.Now().Add(10 * time.Second); found == "" && time.Now().Before(deadline); {
			if found = discoverLocal(ctx, launch, time.Second); found == "" {
				select {
				case <-ctx.Done():
					return ""
				case <-time.After(500 * time.Millisecond):
				}
			}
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

// BadAddress is the error for an address that /browser connect refuses. The user fixes the address and connects again.
type BadAddress struct{ Message string }

func (e *BadAddress) Error() string { return e.Message }

// Masked returns an endpoint text that is safe to show a user, a log or a tool result: redactEndpoint takes out the values held for the
// profile and the credential shapes its redaction masks, then each credential query parameter, each path segment of 32 characters or more
// other than a DevTools target id, and the password in the user info
func Masked(cfg *config.Config, text string) string { return redactEndpoint(cfg, text) }

// Checks, reaches or launches the browser at the address and attaches the profile's browser tools to it, telling each step. Whether they
// are attached and the endpoint, or the one tried when no browser answered
func (b *Browser) Connect(ctx context.Context, cfg *config.Config, address string, say func(message, level string)) (bool, string, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		address = DefaultURL
	}
	target := address
	if !strings.Contains(address, "://") {
		target = "http://" + address
	}
	// A refusal repeats the address with its credentials masked, because a cloud browser may take its key in the address
	shown := redactEndpoint(cfg, address)
	u, err := url.Parse(target)
	if err != nil {
		return false, "", &BadAddress{"“" + shown + "” is not an address. Give one such as " + DefaultURL + "."}
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return false, "", &BadAddress{"“" + shown + "” is not a browser address. It must start with http://, https://, ws:// or wss://."}
	}
	if u.Hostname() == "" {
		return false, "", &BadAddress{"“" + shown + "” has no host. Give an address such as " + DefaultURL + "."}
	}
	port := 80
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port <= 0 || port > 65535 {
			return false, "", &BadAddress{"The port in “" + shown + "” is not a number from 1 to 65,535."}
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
		return true, normalized, fmt.Errorf("The browser is connected until icebath stops, but its address was not saved for later "+
			"sessions. %w", err)
	}
	return true, normalized, nil
}

// Disconnect detaches the profile's browser tools from their browser and forgets the address, and returns a note about the result. It also
// reports whether an environment variable still sets a browser address, because that address wins over the settings.
func (b *Browser) Disconnect(ctx context.Context, cfg *config.Config) (string, bool, error) {
	b.Attach(ctx, cfg, "", "")
	if err := cfg.Set(browserconfig.CDPURL, nil); err != nil {
		return "", false, err
	}
	if variable := b.Holder(cfg); variable != "" {
		return "Disconnected, but " + variable + " still sets a browser, which the agent uses while it is set.", true, nil
	}
	return "Disconnected. The agent opens its own browser again.", false, nil
}

// Holder returns the environment variable that sets the browser address over the settings, or an empty string when no variable does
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
