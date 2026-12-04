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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	lightpandaHint      = "Install Lightpanda from https://lightpanda.io/docs/run-locally/installation/one-liner and make sure `lightpanda` is on PATH"
	lightpandaCacheFlag = "--http-cache-dir"
	// Variable that stops Lightpanda sending its usage telemetry
	lightpandaTelemetry = "LIGHTPANDA_DISABLE_TELEMETRY"
	lightpandaReady     = 10 * time.Second
)

// One lightpanda serve of a browser session, its CDP discovery on a loopback port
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

// Servers this process started by session name, and whether a binary takes the HTTP cache flag
type lightpandas struct {
	mu      sync.Mutex
	order   []string
	servers map[string]*lightpandaServer
	probed  map[string]bool
}

// Lightpanda on the PATH the profile's commands get, which holds the standard folders, then where its installer puts it. Empty on Windows,
// where it has no build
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

// Folder of the session records and logs, made when missing
func lightpandaState(cfg *config.Config) (string, error) {
	// A process that never took a profile up, such as one whose saved profile is gone, keeps nothing: its folder would be the profiles'
	if cfg.Profile() == "" {
		return "", errors.New("No profile is in use, so no lightpanda records are kept.")
	}
	path := filepath.Join(profileDir(cfg), "cache", "browser-use", "lightpanda")
	return path, os.MkdirAll(path, 0o700)
}

// Whether lightpanda serve takes the HTTP cache flag, read once per binary from its help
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
		log.Debug().Msgf("lightpanda http-cache probe failed (%v), so the cache is taken to be unsupported", err)
	}
	supported = ctx.Err() == nil && strings.Contains(string(out), lightpandaCacheFlag)
	l.mu.Lock()
	l.probed[binary] = supported
	l.mu.Unlock()
	return supported
}

// Last line of the child's log that has something on it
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

// Ends a live child, killing it when it lingers five seconds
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

// Record of a lightpanda serve, by which a later process reaps one whose owner is gone
type lightpandaRecord struct {
	PID     int     `json:"pid"`
	Port    int     `json:"port"`
	Owner   int     `json:"owner_pid"`
	Start   *int64  `json:"start_time"`
	Started float64 `json:"started_at"`
}

// Starts lightpanda serve on a free loopback port, answering it once json/version does. Private networks blocked when asked
func (r *registrant) launchLightpanda(ctx context.Context, cfg *config.Config, session string, blockPrivate bool) (*lightpandaServer, string) {
	binary := r.findLightpanda(cfg)
	if binary == "" {
		if runtime.GOOS == "windows" {
			return nil, "The Engine in /browser is Lightpanda, which has no Windows build. Ask the user to set Engine to Chromium there, or to " +
				"run icebath under WSL2."
		}
		return nil, "The Engine in /browser is Lightpanda, but no lightpanda program was found on PATH, in ~/.lightpanda or in ~/.local/bin. " +
			lightpandaHint + ", or ask the user to set Engine to Chromium in /browser."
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
			return nil, "The browser launch was stopped before lightpanda answered."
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

// Stops the session's server by its tree, plainly when that fails, and drops its record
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

// Stops every server this process started
func (r *registrant) stopAllLightpanda() {
	r.lightpanda.mu.Lock()
	sessions := slices.Clone(r.lightpanda.order)
	r.lightpanda.mu.Unlock()
	for _, session := range sessions {
		r.stopLightpanda(r.config, session)
	}
}

// Whether the pid is verifiably the lightpanda serve recorded on that port with that start time
func isLightpanda(pid, port int, start *int64) bool {
	argv := terminal.Cmdline(pid)
	if len(argv) == 0 || !strings.Contains(strings.ToLower(filepath.Base(argv[0])), "lightpanda") || !slices.Contains(argv, "serve") ||
		!slices.Contains(argv, strconv.Itoa(port)) {
		return false
	}
	return start == nil || sameStart(startOf(pid), start)
}

// Kills the lightpanda serve processes of the profile whose owner is gone, never one of a live owner, and answers how many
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

// Whether Lightpanda is the engine in effect: chosen, and shadowed by no connected browser of yours, no copy of your own profile, which it
// cannot load, and no cloud browser
func (r *registrant) lightpandaOn(cfg *config.Config) bool {
	if !lightpanda(cfg) || r.overrideRaw(cfg) != "" || realProfile(cfg) {
		return false
	}
	if cloud, err := r.browser.Cloud(cfg); err == nil && cloud != nil {
		return false
	}
	return !r.browserUseByKey(cfg)
}
