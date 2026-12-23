package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	llamacpppackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum wait for server health check after launch.
	startWait = 2 * time.Minute
	// Maximum wait for another process holding the startup lock.
	startLock = 3 * time.Minute
)

// Environment variables forwarded from the host to select GPU devices.
var deviceVariables = []string{"CUDA_VISIBLE_DEVICES", "HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "GGML_VK_VISIBLE_DEVICES",
	"ONEAPI_DEVICE_SELECTOR", "ZES_ENABLE_SYSMAN", "GPU_DEVICE_ORDINAL", "LD_LIBRARY_PATH"}

// Record stores metadata for the running managed server process.
type Record struct {
	PID     int       `json:"pid"`
	Start   int64     `json:"start_time"`
	Port    int       `json:"port"`
	Backend string    `json:"backend"`
	Version string    `json:"version"`
	Binary  string    `json:"binary"`
	Models  string    `json:"models"`
	Max     int       `json:"models_max"`
	Since   time.Time `json:"since"`
}

// Base returns the OpenAI-compatible API base URL.
func (r Record) Base() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", r.Port)
}

// Root returns the server root URL for management endpoints.
func (r Record) Root() string {
	return fmt.Sprintf("http://127.0.0.1:%d", r.Port)
}

// Live reports whether the recorded PID is still running with the expected start time.
func (r Record) Live() bool {
	if r.PID <= 0 || !terminal.Running(r.PID) {
		return false
	}
	start, ok := terminal.StartTime(r.PID)
	return !ok || r.Start == 0 || terminal.SameStart(r.Start, start)
}

func (e *Engine) recordPath() string {
	return filepath.Join(e.Dir(), "server.json")
}

// record reads server.json if present and valid.
func (e *Engine) record() (Record, bool) {
	data, err := os.ReadFile(e.recordPath())
	if err != nil {
		return Record{}, false
	}
	var r Record
	if json.Unmarshal(data, &r) != nil || r.PID <= 0 {
		return Record{}, false
	}
	return r, true
}

// Running returns the active server Record if the process is still alive.
func (e *Engine) Running() (Record, bool) {
	r, ok := e.record()
	if !ok || !r.Live() {
		return Record{}, false
	}
	return r, true
}

// forget deletes server.json if the recorded process is no longer alive.
func (e *Engine) forget() {
	if r, ok := e.record(); ok && !r.Live() {
		e.unrecord()
	}
}

// unrecord deletes server.json and wakes the watchers of the overview and the catalog, which both read the server's state.
func (e *Engine) unrecord() {
	_ = os.Remove(e.recordPath())
	e.shift()
	e.restock()
}

// key returns or generates the persistent owner-only server API key.
func (e *Engine) key() (string, error) {
	path := filepath.Join(e.Dir(), "key")
	if data, err := os.ReadFile(path); err == nil {
		if key := strings.TrimSpace(string(data)); len(key) >= 16 {
			return key, nil
		}
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	key := base64.RawURLEncoding.EncodeToString(raw)
	if err := fsx.Write(path, []byte(key), 0o600); err != nil {
		return "", fmt.Errorf("Failed to save local model server key in %s: %w", path, err)
	}
	return key, nil
}

// KeyPath returns the path to the server API key file.
func (e *Engine) KeyPath() string {
	return filepath.Join(e.Dir(), "key")
}

// Pick describes an installed llama.cpp backend binary.
type Pick struct {
	Backend llamacpppackages.Backend
	// Package version, store entry directory, and binary path.
	Version, Entry, Binary string
}

// Failure records why and when a backend binary failed to start.
type Failure struct {
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
	Version string    `json:"version"`
}

func (e *Engine) failuresPath() string {
	return filepath.Join(e.Dir(), "backends.json")
}

var failing sync.Mutex

// Failures returns recorded startup failures keyed by backend name.
func (e *Engine) Failures() map[string]Failure {
	failing.Lock()
	defer failing.Unlock()
	out := map[string]Failure{}
	if data, err := os.ReadFile(e.failuresPath()); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// noteFailure records or clears a backend startup failure in backends.json.
func (e *Engine) noteFailure(backend, version, reason string) {
	failing.Lock()
	defer failing.Unlock()
	all := map[string]Failure{}
	if data, err := os.ReadFile(e.failuresPath()); err == nil {
		_ = json.Unmarshal(data, &all)
	}
	if reason == "" {
		if _, had := all[backend]; !had {
			return
		}
		delete(all, backend)
	} else {
		all[backend] = Failure{Reason: reason, At: time.Now(), Version: version}
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err == nil {
		err = fsx.Write(e.failuresPath(), data, 0o644)
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to save backend startup failure record")
		return
	}
	// The ladder and the engine a server starts on follow the failures, and the catalog judges fits by that engine's build.
	e.shift()
	e.restock()
}

// Retry clears any recorded startup failure for backend so it will be tried again.
func (e *Engine) Retry(backend string) {
	e.noteFailure(backend, "", "")
}

// Ladder evaluates configured backends for this machine, excluding any that failed at the installed version.
func (e *Engine) Ladder() []llamacpppackages.Step {
	steps := llamacpppackages.Ladder(e.config.GetString(llamacppconfig.Backend), llamacpppackages.ThisMachine())
	failures := e.Failures()
	for i, step := range steps {
		failed, ok := failures[step.Backend.Name]
		if !ok || step.Out {
			continue
		}
		if installed, err := e.packages.Installed(step.Backend.Package, true); err == nil && installed != nil && installed.Version != failed.Version {
			continue
		}
		steps[i].Out = true
		steps[i].Why = fmt.Sprintf("Failed to start on %s: %s", failed.At.Local().Format("Jan 2 at 15:04"), strs.Sentence(failed.Reason))
	}
	return steps
}

// installed returns the installed Pick for b if its binary exists on disk.
func (e *Engine) installed(b llamacpppackages.Backend) (Pick, bool) {
	found, err := e.packages.Installed(b.Package, true)
	if err != nil || found == nil || found.Binary == "" || !fsx.IsFile(found.Binary) {
		return Pick{}, false
	}
	return Pick{Backend: b, Version: found.Version, Entry: found.Path, Binary: found.Binary}, true
}

// Installed returns all installed llama.cpp backends in preference order.
func (e *Engine) Installed() []Pick {
	var out []Pick
	for _, b := range llamacpppackages.Backends() {
		if pick, ok := e.installed(b); ok {
			out = append(out, pick)
		}
	}
	return out
}

// Pick selects the highest-priority runnable installed backend.
func (e *Engine) Pick() (Pick, bool) {
	for _, step := range e.Ladder() {
		if step.Out {
			continue
		}
		if pick, ok := e.installed(step.Backend); ok {
			return pick, true
		}
	}
	return Pick{}, false
}

// startFailure signals a backend-specific startup error that triggers fallback to the next backend.
type startFailure struct{ reason string }

func (f *startFailure) Error() string { return f.reason }

// Start ensures the managed server is running and healthy, trying backends down the ladder under a cross-process lock.
func (e *Engine) Start(ctx context.Context, cfg *config.Config, tell func(string)) (Record, error) {
	if tell == nil {
		tell = func(string) {}
	}
	e.starting.Lock()
	defer e.starting.Unlock()
	if err := os.MkdirAll(e.Dir(), 0o700); err != nil {
		return Record{}, err
	}
	unlock, err := fsx.Lock(ctx, filepath.Join(e.Dir(), "start.lock"), startLock)
	if err != nil {
		return Record{}, fmt.Errorf("Timed out waiting for another process to start the local model server: %w", err)
	}
	defer unlock()
	if r, ok := e.Running(); ok {
		if e.healthy(ctx, r) {
			return r, nil
		}
		e.terminal.Terminate(cfg, r.PID, r.Start, true)
	}
	e.forget()
	if e.battery() == llamacppconfig.BatteryPause {
		return Record{}, errors.New(onBattery)
	}
	var reasons []string
	for _, step := range e.Ladder() {
		if step.Out {
			continue
		}
		pick, ok := e.installed(step.Backend)
		if !ok {
			continue
		}
		r, err := e.spawn(ctx, cfg, pick, tell)
		if err == nil {
			e.noteFailure(pick.Backend.Name, "", "")
			return r, nil
		}
		failed, ok := errors.AsType[*startFailure](err)
		if !ok {
			return Record{}, err
		}
		e.noteFailure(pick.Backend.Name, pick.Version, failed.reason)
		reasons = append(reasons, fmt.Sprintf("%s: %s", pick.Backend.Title, strs.Sentence(failed.reason)))
		tell(fmt.Sprintf("%s engine failed to start, trying next backend.", pick.Backend.Title))
	}
	if len(reasons) > 0 {
		return Record{}, fmt.Errorf("No installed llama.cpp engine could start. %s Choose another engine with /llamacpp engine <name>, "+
			"then run /llamacpp install.", strings.Join(reasons, " "))
	}
	return Record{}, errors.New("No llama.cpp engine is installed. Run /llamacpp install to install one.")
}

// freePort returns the configured port if available, or an ephemeral loopback port.
func (e *Engine) freePort() (int, error) {
	if l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(e.port()))); err == nil {
		l.Close()
		return e.port(), nil
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

var helps struct {
	mu   sync.Mutex
	held map[string]string
}

// helpOf caches and returns llama-server --help output for binary.
func helpOf(binary string) string {
	helps.mu.Lock()
	defer helps.mu.Unlock()
	if helps.held == nil {
		helps.held = map[string]string{}
	}
	if text, ok := helps.held[binary]; ok {
		return text
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--help")
	cmd.Dir = filepath.Dir(binary)
	cmd.Env = proc.Environ(llamacpppackages.Environment(filepath.Dir(binary), proc.Machine()))
	proc.HideWindow(cmd)
	out, _ := cmd.CombinedOutput()
	helps.held[binary] = string(out)
	return string(out)
}

// directIO returns direct-I/O flags supported by binary.
func directIO(binary string) []string {
	switch help := helpOf(binary); {
	case strings.Contains(help, "--load-mode"):
		return []string{"--load-mode", "dio"}
	case strings.Contains(help, "--direct-io"):
		return []string{"-dio"}
	}
	return nil
}

// specType matches draft-* speculative decoding types in --help output, compiled on first use.
var specType = lazyRegexp(`(?:^|[^-\w])(draft-[a-z0-9]+)`)

// specs parses supported --spec-type values from the active binary's --help output.
func (e *Engine) specs() map[string]bool {
	_, binary := e.serving()
	if binary == "" {
		return nil
	}
	help := helpOf(binary)
	at := strings.Index(help, "--spec-type")
	if at < 0 {
		return nil
	}
	section := help[at+len("--spec-type"):]
	if end := strings.Index(section, "\n-"); end >= 0 {
		section = section[:end]
	}
	out := map[string]bool{}
	for _, m := range specType().FindAllStringSubmatch(section, -1) {
		out[m[1]] = true
	}
	return out
}

// lazyReads reports whether the active binary supports --lazy-mode.
func (e *Engine) lazyReads() bool {
	_, binary := e.serving()
	return binary != "" && strings.Contains(helpOf(binary), "--lazy-mode")
}

// spawn launches llama-server detached, registers it, writes server.json, and waits for /health.
func (e *Engine) spawn(ctx context.Context, cfg *config.Config, pick Pick, tell func(string)) (Record, error) {
	port, err := e.freePort()
	if err != nil {
		return Record{}, fmt.Errorf("No free port available for local model server: %w", err)
	}
	if _, err := e.key(); err != nil {
		return Record{}, err
	}
	if err := os.MkdirAll(e.ModelsDir(), 0o755); err != nil {
		return Record{}, fmt.Errorf("Cannot create local models folder %s: %w", e.ModelsDir(), err)
	}
	build := buildOf(pick.Version)
	residents := e.admitted(build)
	presets, err := e.writePresets(build, residents, pick.Backend.Name)
	if err != nil {
		return Record{}, err
	}
	// Pass API key via file rather than CLI arguments so other local users cannot read it.
	args := []string{"--host", "127.0.0.1", "--port", strconv.Itoa(port), "--api-key-file", e.KeyPath(), "--models-max",
		strconv.Itoa(residents), "--models-autoload", "--metrics", "--slots", "--no-ui", "--jinja"}
	args = append(args, directIO(pick.Binary)...)
	// Use presets.ini exclusively so newly downloaded models are sized and unsupported models are excluded.
	args = append(args, "--models-preset", presets)
	out, err := logs.Capture(cfg, e.LogPath())
	if err != nil {
		return Record{}, err
	}
	fmt.Fprintf(out, "\n%s starting %s (%s engine, port %d)\n", time.Now().Format(logs.Stamp), filepath.Base(pick.Binary),
		pick.Backend.Title, port)
	cmd := exec.Command(pick.Binary, args...)
	cmd.Dir = filepath.Dir(pick.Binary)
	cmd.Env = proc.Environ(llamacpppackages.Environment(pick.Entry, proc.Machine(deviceVariables...)))
	cmd.Stdout, cmd.Stderr = out, out
	terminal.NewSession(cmd)
	err = cmd.Start()
	out.Close()
	if err != nil {
		return Record{}, &startFailure{reason: "Failed to start engine: " + err.Error()}
	}
	ended := make(chan struct{})
	go func() {
		cmd.Wait()
		close(ended)
	}()
	start, _ := terminal.StartTime(cmd.Process.Pid)
	r := Record{PID: cmd.Process.Pid, Start: start, Port: port, Backend: pick.Backend.Name, Version: pick.Version, Binary: pick.Binary,
		Models: e.ModelsDir(), Max: residents, Since: time.Now()}
	data, _ := json.MarshalIndent(r, "", "  ")
	if err := fsx.Write(e.recordPath(), data, 0o600); err != nil {
		e.terminal.Terminate(cfg, r.PID, r.Start, true)
		return Record{}, err
	}
	// Wake the local supervisor immediately after writing server.json.
	select {
	case e.spawned <- struct{}{}:
	default:
	}
	terminal.RegisterChild(cfg, r.PID, Purpose)
	log.Info().Int("pid", r.PID).Int("port", port).Str("backend", pick.Backend.Name).Msg("Local model server started")
	deadline := time.Now().Add(startWait)
	for {
		if e.healthy(ctx, r) {
			e.shift()
			e.restock()
			return r, nil
		}
		select {
		case <-ended:
			e.unrecord()
			return Record{}, &startFailure{reason: "Server exited during startup" + e.tail()}
		case <-ctx.Done():
			e.terminal.Terminate(cfg, r.PID, r.Start, true)
			e.unrecord()
			return Record{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			e.terminal.Terminate(cfg, r.PID, r.Start, true)
			e.unrecord()
			return Record{}, &startFailure{reason: "Server did not become healthy within two minutes" + e.tail()}
		}
	}
}

// tail returns the last six non-empty log lines formatted for error messages, or empty.
func (e *Engine) tail() string {
	data, err := os.ReadFile(e.LogPath())
	if err != nil {
		return ""
	}
	lines := splitLines(strings.TrimSpace(string(data)))
	lines = lines[max(0, len(lines)-6):]
	text := strings.Join(lines, " ")
	if text == "" {
		return ""
	}
	return ". Log tail: " + text
}

// Stop terminates the running managed server and removes server.json.
func (e *Engine) Stop(cfg *config.Config) bool {
	r, ok := e.record()
	if !ok {
		return false
	}
	running := r.Live()
	if running {
		e.terminal.Terminate(cfg, r.PID, r.Start, true)
	}
	e.mu.Lock()
	clear(e.loading)
	e.mu.Unlock()
	e.unrecord()
	if running {
		log.Info().Int("pid", r.PID).Msg("Local model server stopped")
	}
	return running
}

// healthy checks whether the server responds 200 OK to /health.
func (e *Engine) healthy(ctx context.Context, r Record) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Root()+"/health", nil)
	if err != nil {
		return false
	}
	response, err := local.Do(request)
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode == http.StatusOK
}

// buildOf extracts the numeric build number from a llama.cpp version string.
func buildOf(version string) int {
	number, _, _ := strings.Cut(version, "+")
	n, _ := strconv.Atoi(strings.TrimPrefix(number, "b"))
	return n
}

// splitLines splits text into lines with trailing CR/LF stripped.
func splitLines(text string) []string {
	return slices.Collect(func(yield func(string) bool) {
		for line := range strings.Lines(text) {
			if !yield(strings.TrimRight(line, "\r\n")) {
				return
			}
		}
	})
}

// said wraps err with trimmed command output when non-empty.
func said(err error, out []byte) error {
	text := strings.TrimSpace(strings.ToValidUTF8(string(out), "�"))
	if text == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, text)
}

// pinned returns the pinned package version for b.
func (e *Engine) pinned(b llamacpppackages.Backend) string {
	p, err := e.packages.Package(b.Package)
	if err != nil {
		return ""
	}
	return p.Pin.Version
}
