package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	lightpandaHint      = "Install Lightpanda from https://lightpanda.io/docs/run-locally/installation/one-liner and make sure `lightpanda` is on PATH"
	lightpandaCacheFlag = "--http-cache-dir"
	// lightpandaTelemetry disables Lightpanda usage telemetry.
	lightpandaTelemetry = "LIGHTPANDA_DISABLE_TELEMETRY"
	lightpandaReady     = 10 * time.Second
)

// lightpandaServer tracks a running lightpanda serve instance for a session.
type lightpandaServer struct {
	session string
	port    int
	proc    *child
	log     string
	start   *int64
}

func (s *lightpandaServer) cdp() string { return "http://127.0.0.1:" + strconv.Itoa(s.port) }

func (s *lightpandaServer) alive() bool {
	_, done := s.proc.poll()
	return !done
}

// lightpandas tracks active Lightpanda servers by session and caches --http-cache-dir support per binary.
type lightpandas struct {
	mu      sync.Mutex
	order   []string
	servers map[string]*lightpandaServer
	probed  map[string]bool
}

// findLightpanda locates the lightpanda binary on PATH or standard install directories; returns "" on Windows.
func (r *registrant) findLightpanda(cfg *config.Config) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	env := r.terminal.ChildEnv(cfg, nil)
	key, _ := terminal.PathKey(env)
	if found := packages.Which("lightpanda", env[key]); found != "" {
		return found
	}
	home, _ := os.UserHomeDir()
	for _, candidate := range []string{filepath.Join(home, ".lightpanda", "lightpanda"), filepath.Join(home, ".local", "bin", "lightpanda"),
		filepath.Join(profileDir(cfg), "bin", "lightpanda")} {
		if fsx.Executable(candidate) {
			return candidate
		}
	}
	return ""
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// lightpandaState returns or creates the Lightpanda cache and log directory for cfg.
func lightpandaState(cfg *config.Config) (string, error) {
	// Skip state persistence when no profile is active.
	if cfg.Profile() == "" {
		return "", errors.New("No active profile; Lightpanda records cannot be stored.")
	}
	path := filepath.Join(profileDir(cfg), "cache", "browser-use", "lightpanda")
	return path, os.MkdirAll(path, 0o700)
}

// cache probes and caches whether binary supports the --http-cache-dir flag.
func (l *lightpandas) cache(binary string) bool {
	l.mu.Lock()
	supported, known := l.probed[binary]
	l.mu.Unlock()
	if known {
		return supported
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := proc.Helper(ctx, nil, binary, "help").CombinedOutput()
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited || ctx.Err() != nil {
		log.Debug().Msgf("lightpanda http-cache probe failed (%v); assuming unsupported", err)
	}
	supported = ctx.Err() == nil && strings.Contains(string(out), lightpandaCacheFlag)
	l.mu.Lock()
	l.probed[binary] = supported
	l.mu.Unlock()
	return supported
}

// logLast returns the last non-empty line of the child log.
func logLast(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > 2000 {
		data = data[len(data)-2000:]
	}
	return strs.Last(strings.ToValidUTF8(string(data), "�"))
}

// end gracefully terminates p, killing it after five seconds.
func end(p *child) {
	if _, done := p.poll(); done {
		return
	}
	if err := ask(p.cmd.Process); err != nil {
		log.Debug().Err(err).Msg("lightpanda terminate failed")
		return
	}
	if !p.wait(5 * time.Second) {
		p.cmd.Process.Kill()
	}
}

// lightpandaRecord stores process metadata for orphan reaping.
type lightpandaRecord struct {
	PID     int     `json:"pid"`
	Port    int     `json:"port"`
	Owner   int     `json:"owner_pid"`
	Start   *int64  `json:"start_time"`
	Started float64 `json:"started_at"`
}

// launchLightpanda starts lightpanda serve on a free loopback port and waits until /json/version responds.
func (r *registrant) launchLightpanda(ctx context.Context, cfg *config.Config, session string, blockPrivate bool) (*lightpandaServer, string) {
	binary := r.findLightpanda(cfg)
	if binary == "" {
		if runtime.GOOS == "windows" {
			return nil, browserconfig.Engine + " is Lightpanda, which has no Windows build. Ask the user to set it to Chromium, or to run " +
				"icebath under WSL2."
		}
		return nil, browserconfig.Engine + " is Lightpanda, but no lightpanda binary was found on PATH, in ~/.lightpanda, or in ~/.local/bin. " +
			lightpandaHint + ", or ask the user to set " + browserconfig.Engine + " to Chromium."
	}
	port, err := freePort()
	if err != nil {
		return nil, err.Error()
	}
	state, err := lightpandaState(cfg)
	if err != nil {
		return nil, err.Error()
	}
	argv := []string{binary, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(port)}
	if r.lightpanda.cache(binary) {
		cache := filepath.Join(state, "http-cache")
		if err := os.MkdirAll(cache, 0o700); err != nil {
			return nil, err.Error()
		}
		argv = append(argv, lightpandaCacheFlag, cache)
	}
	if blockPrivate {
		argv = append(argv, "--block-private-networks")
	}
	logPath := filepath.Join(state, session+".log")
	logFile, err := logs.Capture(cfg, logPath)
	if err != nil {
		return nil, fmt.Sprintf("Failed to launch lightpanda serve (%s): %s", binary, err)
	}
	env := r.childEnv(ctx, cfg)
	env[lightpandaTelemetry] = "true"
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = proc.Environ(env)
	cmd.Stderr = logFile
	cmd.SysProcAttr = detached()
	err = cmd.Start()
	logFile.Close()
	if err != nil {
		return nil, fmt.Sprintf("Failed to launch lightpanda serve (%s): %s", binary, err)
	}
	p := &child{cmd: cmd, done: make(chan struct{})}
	go func() {
		cmd.Wait()
		p.code = proc.ExitCode(cmd.ProcessState)
		close(p.done)
	}()
	address := "http://127.0.0.1:" + strconv.Itoa(port)
	for deadline := time.Now().Add(lightpandaReady); ; time.Sleep(100 * time.Millisecond) {
		if ctx.Err() != nil {
			end(p)
			return nil, "The browser launch was canceled before Lightpanda responded."
		}
		if rc, done := p.poll(); done {
			msg := fmt.Sprintf("lightpanda serve exited with code %d before %s/json/version answered", rc, address)
			if tail := logLast(logPath); tail != "" {
				msg += ": " + tail
			}
			return nil, msg
		}
		if debugReady(ctx, address, 200*time.Millisecond) {
			break
		}
		if !time.Now().Before(deadline) {
			end(p)
			detail := ""
			if tail := logLast(logPath); tail != "" {
				detail = " (last stderr line: " + tail + ")"
			}
			return nil, fmt.Sprintf("lightpanda serve did not expose %s/json/version within %ds%s", address, int(lightpandaReady.Seconds()), detail)
		}
	}
	server := &lightpandaServer{session: session, port: port, proc: p, log: logPath, start: startOf(cmd.Process.Pid)}
	rec := lightpandaRecord{PID: cmd.Process.Pid, Port: port, Owner: os.Getpid(), Start: server.start, Started: float64(time.Now().UnixNano()) / 1e9}
	if err := writeState(filepath.Join(state, session+".json"), rec); err != nil {
		log.Debug().Err(err).Msg("could not write lightpanda record for " + session)
	}
	r.lightpanda.mu.Lock()
	if _, ok := r.lightpanda.servers[session]; !ok {
		r.lightpanda.order = append(r.lightpanda.order, session)
	}
	r.lightpanda.servers[session] = server
	r.lightpanda.mu.Unlock()
	log.Info().Msgf("Started lightpanda serve (pid %d, port %d) for session %s", cmd.Process.Pid, port, session)
	return server, ""
}

func (l *lightpandas) get(session string) *lightpandaServer {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.servers[session]
}

func (l *lightpandas) pop(session string) *lightpandaServer {
	l.mu.Lock()
	defer l.mu.Unlock()
	server := l.servers[session]
	if server != nil {
		delete(l.servers, session)
		l.order = slices.DeleteFunc(l.order, func(n string) bool { return n == session })
	}
	return server
}

// stopLightpanda terminates the session's Lightpanda server and removes its record.
func (r *registrant) stopLightpanda(cfg *config.Config, session string) {
	server := r.lightpanda.pop(session)
	if server != nil && server.alive() {
		var start int64
		if server.start != nil {
			start = *server.start
		}
		r.terminal.Terminate(cfg, server.proc.cmd.Process.Pid, start, false)
		if !server.proc.wait(5 * time.Second) {
			end(server.proc)
		}
	}
	if state, err := lightpandaState(cfg); err == nil {
		if err := os.Remove(filepath.Join(state, session+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Err(err).Msg("could not remove lightpanda record for " + session)
		}
	}
	if server != nil {
		log.Debug().Msg("Stopped lightpanda serve for session " + session)
	}
}

// stopAllLightpanda stops every Lightpanda server started by this process.
func (r *registrant) stopAllLightpanda() {
	r.lightpanda.mu.Lock()
	sessions := slices.Clone(r.lightpanda.order)
	r.lightpanda.mu.Unlock()
	for _, session := range sessions {
		r.stopLightpanda(r.config, session)
	}
}

// isLightpanda reports whether pid matches the recorded lightpanda serve process.
func isLightpanda(pid, port int, start *int64) bool {
	argv := terminal.Cmdline(pid)
	if len(argv) == 0 || !strings.Contains(strings.ToLower(filepath.Base(argv[0])), "lightpanda") || !slices.Contains(argv, "serve") ||
		!slices.Contains(argv, strconv.Itoa(port)) {
		return false
	}
	return start == nil || sameStart(startOf(pid), start)
}

// reapLightpanda terminates orphaned Lightpanda processes for cfg and returns the stopped count.
func (r *registrant) reapLightpanda(cfg *config.Config) int {
	state, err := lightpandaState(cfg)
	if err != nil {
		return 0
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		return 0
	}
	reaped := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path, session := filepath.Join(state, e.Name()), strings.TrimSuffix(e.Name(), ".json")
		var rec lightpandaRecord
		if !loadState(path, &rec) {
			continue
		}
		if rec.Owner == os.Getpid() {
			if r.lightpanda.get(session) != nil {
				continue
			}
		} else if rec.Owner > 0 && terminal.Running(rec.Owner) {
			continue
		}
		if rec.PID > 0 && isLightpanda(rec.PID, rec.Port, rec.Start) {
			var start int64
			if rec.Start != nil {
				start = *rec.Start
			}
			r.terminal.Terminate(cfg, rec.PID, start, false)
			reaped++
			log.Info().Msgf("Reaped orphaned lightpanda serve pid %d (session %s)", rec.PID, session)
		}
		os.Remove(path)
	}
	return reaped
}

// lightpandaOn reports whether Lightpanda is the active local engine for cfg.
func (r *registrant) lightpandaOn(cfg *config.Config) bool {
	if !lightpanda(cfg) {
		return false
	}
	shadow, _ := r.lightpandaShadow(cfg)
	return shadow == ""
}

// lightpandaShadow returns what takes precedence over the Lightpanda engine in the order browser sessions are created, phrased to follow
// "but", and the setting change that lets Lightpanda run. Both are empty when nothing does. It reads settings only.
func (r *registrant) lightpandaShadow(cfg *config.Config) (string, string) {
	chromium := browserconfig.Engine + " to Chromium"
	local := "Set " + browserconfig.CloudProvider + " to " + browserconfig.Local + " to use Lightpanda, or set " + chromium + "."
	switch {
	case r.overrideRaw(cfg) != "":
		return "the attached browser", "Detach it with /browser disconnect to use Lightpanda, or set " + chromium + "."
	case realProfile(cfg):
		return "the " + browserconfig.UseRealProfile + " setting", "Lightpanda cannot load the Chromium profile that " +
			browserconfig.UseRealProfile + " copies. Turn it off to use Lightpanda, or set " + chromium + "."
	}
	if cloud, err := r.browser.Cloud(cfg); err == nil && cloud != nil {
		return "the cloud browser " + cloud.Title, local
	}
	if r.browserUseByKey(cfg) {
		return "the Browser Use cloud browser chosen by its saved key", local
	}
	return "", ""
}

// Engine reports the standing of the Lightpanda engine for a profile.
type Engine struct {
	// Whether the Engine setting selects Lightpanda
	Selected bool
	// What takes precedence over Lightpanda, phrased to follow "but", and the change that lets Lightpanda run; empty when it runs
	Shadow, Unshadow string
	// Lightpanda binary found on this computer, empty when none is or another setting takes precedence
	Binary string
}

// Lightpanda reports whether the Lightpanda engine is selected, what takes precedence over it, and where its binary is.
func (b *Browser) Lightpanda(cfg *config.Config) Engine {
	if !lightpanda(cfg) {
		return Engine{}
	}
	out := Engine{Selected: true}
	if out.Shadow, out.Unshadow = b.r.lightpandaShadow(cfg); out.Shadow == "" {
		out.Binary = b.r.findLightpanda(cfg)
	}
	return out
}

// LightpandaMissing explains how to make the Lightpanda binary available on this computer.
func LightpandaMissing() string {
	if runtime.GOOS == "windows" {
		return "Lightpanda has no Windows build. Set " + browserconfig.Engine + " to Chromium, or run icebath under WSL2."
	}
	return lightpandaHint + " (or ~/.lightpanda, ~/.local/bin), or set " + browserconfig.Engine + " to Chromium."
}
