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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Longest a start waits for the server to answer its health route
	startWait = 2 * time.Minute
	// Longest a start waits for another icebath starting the server
	startLock = 3 * time.Minute
)

// Variables of the computer the server takes beside its own: those that pick the graphics devices it may use
var deviceVariables = []string{"CUDA_VISIBLE_DEVICES", "HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "GGML_VK_VISIBLE_DEVICES",
	"ONEAPI_DEVICE_SELECTOR", "ZES_ENABLE_SYSMAN", "GPU_DEVICE_ORDINAL", "LD_LIBRARY_PATH"}

// The running server as every icebath of the settings folder finds it: its process, address, the engine it runs and since when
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

// Address the server's OpenAI style API answers at
func (r Record) Base() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", r.Port)
}

// Address of the server's own routes, such as its models and health
func (r Record) Root() string {
	return fmt.Sprintf("http://127.0.0.1:%d", r.Port)
}

// Whether the process recorded still runs as the one recorded, by its start time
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

// The server's record, live or not. false when there is none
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

// The server as it runs now, false when none runs
func (e *Engine) Running() (Record, bool) {
	r, ok := e.record()
	if !ok || !r.Live() {
		return Record{}, false
	}
	return r, true
}

// The record of a server that stopped, removed. Nothing for one that runs
func (e *Engine) forget() {
	if r, ok := e.record(); ok && !r.Live() {
		_ = os.Remove(e.recordPath())
	}
}

// Key every request to the server carries, made once and kept beside its record for the owner alone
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
		return "", fmt.Errorf("The local model server's key could not be saved in %s: %w", path, err)
	}
	return key, nil
}

// Path of the key the server is started with
func (e *Engine) KeyPath() string {
	return filepath.Join(e.Dir(), "key")
}

// One installed engine a start may take
type Pick struct {
	Backend llamacpppackages.Backend
	// Version of its package, its entry in the store and its server
	Version, Entry, Binary string
}

// A backend that did not start on this computer: why, when, and the version that failed
type Failure struct {
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
	Version string    `json:"version"`
}

func (e *Engine) failuresPath() string {
	return filepath.Join(e.Dir(), "backends.json")
}

var failing sync.Mutex

// Backends that did not start on this computer at the version installed, by name
func (e *Engine) Failures() map[string]Failure {
	failing.Lock()
	defer failing.Unlock()
	out := map[string]Failure{}
	if data, err := os.ReadFile(e.failuresPath()); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// Keeps that the backend did not start, or forgets it with no reason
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
		log.Warn().Err(err).Msg("A local model server start's outcome could not be saved")
	}
}

// Forgets that a backend did not start, so the next start tries it again
func (e *Engine) Retry(backend string) {
	e.noteFailure(backend, "", "")
}

// Backends this computer tries for the settings' choice, best first: one that did not start here at the version installed is out with why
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
		steps[i].Why = fmt.Sprintf("It did not start here on %s: %s", failed.At.Local().Format("Jan 2 at 15:04"), strs.Sentence(failed.Reason))
	}
	return steps
}

// Installed engine of a backend, false while it is not installed
func (e *Engine) installed(b llamacpppackages.Backend) (Pick, bool) {
	found, err := e.packages.Installed(b.Package, true)
	if err != nil || found == nil || found.Binary == "" || !fsx.IsFile(found.Binary) {
		return Pick{}, false
	}
	return Pick{Backend: b, Version: found.Version, Entry: found.Path, Binary: found.Binary}, true
}

// Every installed engine, in the order of the backends
func (e *Engine) Installed() []Pick {
	var out []Pick
	for _, b := range llamacpppackages.Backends {
		if pick, ok := e.installed(b); ok {
			out = append(out, pick)
		}
	}
	return out
}

// Engine a start takes: the first backend of the ladder that is not out and is installed. false when none is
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

// What a start that failed on its engine says, which moves the start to the next backend of the ladder
type startFailure struct{ reason string }

func (f *startFailure) Error() string { return f.reason }

// Starts the server unless it runs and answers, under the lock every icebath of the settings folder takes for it: on the best installed
// backend of the ladder, the next when one does not start, each failure kept so the ladder leaves it out until its engine changes. The
// server as it runs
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
		return Record{}, fmt.Errorf("Another icebath has been starting the local model server for too long: %w", err)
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
		return Record{}, errors.New("This computer runs on battery, and local models wait until it is plugged in, as On battery in /local says.")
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
		tell(fmt.Sprintf("The %s engine did not start. Trying the next one.", pick.Backend.Title))
	}
	if len(reasons) > 0 {
		return Record{}, fmt.Errorf("No installed engine of llama.cpp starts on this computer. %s Install another engine in /local.",
			strings.Join(reasons, " "))
	}
	return Record{}, errors.New("No engine of llama.cpp is installed to run local models. Install an engine in /local, which picks the right " +
		"build for this computer.")
}

// A port of this computer the server may listen on: the settings', otherwise the default, otherwise one the system hands out when that is
// taken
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

// helpOf returns what an engine's --help says, read once for each program in its own folder with its libraries first.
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

// directIO returns the flags that make the engine read models straight from the disk where its build accepts them.
func directIO(binary string) []string {
	switch help := helpOf(binary); {
	case strings.Contains(help, "--load-mode"):
		return []string{"--load-mode", "dio"}
	case strings.Contains(help, "--direct-io"):
		return []string{"-dio"}
	}
	return nil
}

// specType matches a speculative decoding type in the help of --spec-type.
var specType = regexp.MustCompile(`(?:^|[^-\w])(draft-[a-z0-9]+)`)

// specs returns the speculative decoding types the engine in use lists for --spec-type, such as draft-mtp. It is empty when no engine is
// installed or its build lists none.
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
	for _, m := range specType.FindAllStringSubmatch(section, -1) {
		out[m[1]] = true
	}
	return out
}

// lazyReads reports whether the engine in use reads tensors on demand, as its help lists --lazy-mode.
func (e *Engine) lazyReads() bool {
	_, binary := e.serving()
	return binary != "" && strings.Contains(helpOf(binary), "--lazy-mode")
}

// Starts the server on the engine, detached from icebath so it outlives this process for the other icebaths, its output in its log, its
// record kept and the ledger told of it, then waits for it to answer. A server that ends or does not answer is a start that failed on the
// engine, said with the end of its log
func (e *Engine) spawn(ctx context.Context, cfg *config.Config, pick Pick, tell func(string)) (Record, error) {
	port, err := e.freePort()
	if err != nil {
		return Record{}, fmt.Errorf("This computer has no free port for the local model server: %w", err)
	}
	if _, err := e.key(); err != nil {
		return Record{}, err
	}
	if err := os.MkdirAll(e.ModelsDir(), 0o755); err != nil {
		return Record{}, fmt.Errorf("The local models folder %s can't be created: %w", e.ModelsDir(), err)
	}
	build := buildOf(pick.Version)
	residents := e.admitted(build)
	presets, err := e.writePresets(build, residents, pick.Backend.Name)
	if err != nil {
		return Record{}, err
	}
	// The key is read from its file, never from the command line, which every user of the computer may read
	args := []string{"--host", "127.0.0.1", "--port", strconv.Itoa(port), "--api-key-file", e.KeyPath(), "--models-max",
		strconv.Itoa(residents), "--models-autoload", "--metrics", "--slots", "--no-ui", "--jinja"}
	args = append(args, directIO(pick.Binary)...)
	// The presets alone, which every reading of the models reads again, so a model downloaded later is served as planned and none the
	// plan refuses is served at all
	args = append(args, "--models-preset", presets)
	out, err := logs.Capture(cfg, e.LogPath())
	if err != nil {
		return Record{}, err
	}
	fmt.Fprintf(out, "\n%s starting %s on the %s engine, port %d\n", time.Now().Format(logs.Stamp), filepath.Base(pick.Binary),
		pick.Backend.Title, port)
	cmd := exec.Command(pick.Binary, args...)
	cmd.Dir = filepath.Dir(pick.Binary)
	cmd.Env = proc.Environ(llamacpppackages.Environment(pick.Entry, proc.Machine(deviceVariables...)))
	cmd.Stdout, cmd.Stderr = out, out
	terminal.NewSession(cmd)
	err = cmd.Start()
	out.Close()
	if err != nil {
		return Record{}, &startFailure{reason: "The engine could not run: " + err.Error()}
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
	// A supervisor in this process looks at the new record at once, even with no file watch
	select {
	case e.spawned <- struct{}{}:
	default:
	}
	terminal.RegisterChild(cfg, r.PID, Purpose)
	log.Info().Int("pid", r.PID).Int("port", port).Str("backend", pick.Backend.Name).Msg("The local model server started")
	deadline := time.Now().Add(startWait)
	for {
		if e.healthy(ctx, r) {
			return r, nil
		}
		select {
		case <-ended:
			_ = os.Remove(e.recordPath())
			return Record{}, &startFailure{reason: "It ended as it started" + e.tail()}
		case <-ctx.Done():
			e.terminal.Terminate(cfg, r.PID, r.Start, true)
			_ = os.Remove(e.recordPath())
			return Record{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			e.terminal.Terminate(cfg, r.PID, r.Start, true)
			_ = os.Remove(e.recordPath())
			return Record{}, &startFailure{reason: "It did not answer within two minutes" + e.tail()}
		}
	}
}

// tail gives the last six lines of the server's log in full, after a colon, for a failure message. The full log is at its path. It is
// empty when the log has nothing.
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
	return ", and its log ends with: " + text
}

// Stops the server, its models with it, and forgets its record. Whether one ran
func (e *Engine) Stop(cfg *config.Config) bool {
	r, ok := e.record()
	if !ok {
		return false
	}
	running := r.Live()
	if running {
		e.terminal.Terminate(cfg, r.PID, r.Start, true)
	}
	_ = os.Remove(e.recordPath())
	e.mu.Lock()
	clear(e.loading)
	e.mu.Unlock()
	if running {
		log.Info().Int("pid", r.PID).Msg("The local model server stopped")
	}
	return running
}

// The server answers its health route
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

// Build number of an engine's version, 0 when it names none
func buildOf(version string) int {
	number, _, _ := strings.Cut(version, "+")
	n, _ := strconv.Atoi(strings.TrimPrefix(number, "b"))
	return n
}

// Lines of a text, the ends of lines of every system taken off
func splitLines(text string) []string {
	return slices.Collect(func(yield func(string) bool) {
		for line := range strings.Lines(text) {
			if !yield(strings.TrimRight(line, "\r\n")) {
				return
			}
		}
	})
}

// said gives a program's failure with everything the program wrote.
func said(err error, out []byte) error {
	text := strings.TrimSpace(strings.ToValidUTF8(string(out), "�"))
	if text == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, text)
}

// Version of a package as its pin has it, for a backend that is not installed
func (e *Engine) pinned(b llamacpppackages.Backend) string {
	p, err := e.packages.Package(b.Package)
	if err != nil {
		return ""
	}
	return p.Pin.Version
}
