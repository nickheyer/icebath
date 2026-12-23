package extensionsdk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Terminal registers a command execution backend selectable in /sandbox.
// Requires the terminal kind grant:
//
//	grants:
//	  kinds: [terminal]
//	  net: [api.boxes.example]
//	needs: [BOXES_TOKEN]
//
// Example remote sandbox backend:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			call := func(ctx context.Context, method, path string, body, out any) error {
//				token, _, _ := host.Env(ctx, "BOXES_TOKEN")
//				data, _ := json.Marshal(body)
//				response, err := host.Fetch(ctx, extensionsdk.Request{Method: method, URL: "https://api.boxes.example" + path,
//					Headers: map[string]string{"Authorization": "Bearer " + token}, Body: data, Timeout: 10 * time.Minute})
//				if err != nil {
//					return err
//				}
//				if response.Status >= 300 {
//					return fmt.Errorf("Boxes returned %d: %s", response.Status, response.Body)
//				}
//				if out == nil {
//					return nil
//				}
//				return json.Unmarshal(response.Body, out)
//			}
//			_, err := host.Register(extensionsdk.Terminal{
//				Name: "boxes", Title: "Boxes", About: "A sandbox on your Boxes account", Where: "a Boxes sandbox (Linux)",
//				Remote: true, Container: true, Isolated: true, Home: "~/.icebath", Needs: []string{"BOXES_TOKEN"},
//				Create: func(ctx context.Context, spec extensionsdk.TerminalSpec) (*extensionsdk.TerminalMade, error) {
//					var box struct{ ID, Home string }
//					if err := call(ctx, "PUT", "/boxes/"+url.PathEscape(spec.Key), nil, &box); err != nil {
//						return nil, err
//					}
//					return &extensionsdk.TerminalMade{Environment: boxEnv{id: box.ID, call: call}, Home: box.Home}, nil
//				},
//			})
//			return err
//		})
//	}
//
//	type boxEnv struct {
//		id   string
//		call func(ctx context.Context, method, path string, body, out any) error
//	}
//
//	func (b boxEnv) Run(ctx context.Context, run extensionsdk.TerminalRun) (extensionsdk.TerminalProcess, error) {
//		var done struct {
//			Output string
//			Code   int
//		}
//		err := b.call(ctx, "POST", "/boxes/"+b.id+"/exec", map[string]any{"script": run.Script, "login": run.Login,
//			"stdin": string(run.Stdin), "env": run.Env, "timeout": run.Timeout.Seconds()}, &done)
//		if err != nil {
//			return nil, err
//		}
//		return extensionsdk.TerminalEnded([]byte(done.Output), done.Code), nil
//	}
//
//	func (b boxEnv) Cleanup(ctx context.Context, force bool) error {
//		return b.call(ctx, "DELETE", "/boxes/"+b.id, nil, nil)
//	}
//
//	func main() { extensionsdk.Main() }
type Terminal struct {
	Name      string
	Title     string
	About     string
	Where     string
	Remote    bool
	Container bool
	Isolated  bool
	// Folder inside the environment that receives the profile's skills, credential files, and media caches (such as "~/.icebath"), or
	// empty when the environment reads local files directly.
	Home string
	// PerProfile isolates each profile in its own subdirectory inside Home (keyed by profile name
	// and a hash of the host and profile path) on shared hosts that serve multiple profiles or machines.
	// Profile files sync only to that subdirectory, and everything under Home stays hidden from chats and tools.
	PerProfile bool
	Cwd        string
	Secrets    []string
	Needs      []string
	// Mount specifies the container path where the local session directory is mounted (empty if isolated).
	Mount    string
	Shared   bool
	Remaps   bool
	Image    string
	Heredoc  bool
	Sudo     bool
	Files    bool
	Streams  bool
	Recovers bool
	Idles    bool
	Wakes    bool
	Create   func(ctx context.Context, spec TerminalSpec) (*TerminalMade, error)
	Prepare  func(ctx context.Context, dir string, say func(line string)) error
	Readies  string
	Doctor   func(ctx context.Context, dir string, recent bool) ([]TerminalCheck, error)
	Switch   func(ctx context.Context) (*TerminalChange, error)
	Decide   func(ctx context.Context, change TerminalChange, approve bool) (string, error)
	Left     func(ctx context.Context) ([]TerminalLeftover, error)
	Remove   func(ctx context.Context, id string) error
	Sweep    func(ctx context.Context) error
	// Processes enables named long-lived processes with open stdin (such as stdio MCP servers) in
	// environments implementing TerminalStarter. The SDK tracks names, rejects duplicate starts,
	// supports attaching and stopping by name, and terminates all running processes on cleanup or idle.
	Processes bool
	// Lets a hosted profile run its commands in this backend's sandboxes. It needs Processes and Idles, and its environments never report
	// HostFiles.
	ServesHosted bool
	// Declares that background processes outlive Cleanup and stay reachable through the same environment, so icebath keeps collecting
	// their results after teardown.
	ProcessesOutlive bool
}

// TerminalSpec describes the parameters for creating or attaching to a TerminalEnvironment.
type TerminalSpec struct {
	Key        string
	Session    string
	Cwd        string
	HostCwd    string
	Folder     string
	Timeout    time.Duration
	Probe      bool
	CPU        float64
	Memory     int
	Disk       int
	Persistent bool
	Image      string
}

// TerminalMade describes a provisioned TerminalEnvironment and its paths/capabilities.
type TerminalMade struct {
	Environment   TerminalEnvironment
	Cwd           string
	Home          string
	Temp          string
	Persistent    bool
	SessionScoped bool
	HostFiles     bool
	Joined        bool
}

// TerminalEnvironment executes bash scripts and manages sandbox cleanup.
type TerminalEnvironment interface {
	Run(ctx context.Context, run TerminalRun) (TerminalProcess, error)
	Cleanup(ctx context.Context, force bool) error
}

// TerminalRun specifies the script, stdin, timeout, and environment variables for a command.
type TerminalRun struct {
	Script  string
	Login   bool
	Timeout time.Duration
	Stdin   []byte
	Env     map[string]string
}

// TerminalProcess streams combined stdout/stderr output from a running command.
type TerminalProcess interface {
	io.Reader
	Wait() int
	Kill(force bool) error
}

// TerminalFiles implements direct file transfers when Terminal.Files is true.
type TerminalFiles interface {
	Put(ctx context.Context, path string, data []byte, offset int64, mode fs.FileMode) error
	Get(ctx context.Context, path string, offset, limit int64) (data []byte, size int64, err error)
}

// TerminalStreamer provides a command prefix argv for interactive streaming when Terminal.Streams is true.
type TerminalStreamer interface {
	Prefix(ctx context.Context, user string, interactive bool) (argv []string, env map[string]string, err error)
}

// TerminalRecoverer detects deleted sandboxes from command output when Terminal.Recovers is true.
type TerminalRecoverer interface {
	Recover(ctx context.Context, output string) (bool, error)
}

// TerminalIdler suspends idle persistent sandboxes when Terminal.Idles is true.
type TerminalIdler interface {
	Idle(ctx context.Context) error
}

// TerminalWaker wakes suspended sandboxes before running a command when Terminal.Wakes is true.
type TerminalWaker interface {
	Wake(ctx context.Context) (recreated bool, err error)
}

// TerminalStarter starts named long-lived processes when Terminal.Processes is true.
type TerminalStarter interface {
	// Start runs argv in the environment with vars exported and returns the process and its standard input. Reading the process yields
	// standard output only, standard error going to the extension's own log, and Kill(true) stops the process and its process tree.
	Start(ctx context.Context, argv []string, vars map[string]string) (TerminalProcess, io.WriteCloser, error)
}

// TerminalCheck reports a single prerequisite check result from Terminal.Doctor.
type TerminalCheck struct {
	OK      bool
	Label   string
	State   string
	Detail  string
	Fix     string
	Setting string
}

// TerminalChange describes running sandboxes using an outdated default image.
type TerminalChange struct {
	Current   string
	Target    string
	Sandboxes []string
}

// TerminalLeftover describes a persistent sandbox or volume remaining after uninstall.
type TerminalLeftover struct {
	ID    string
	Title string
	Where string
	Runs  bool
	Kept  string
}

// TerminalEnded wraps completed command output and exit code as a TerminalProcess.
func TerminalEnded(output []byte, code int) TerminalProcess {
	return &ended{Reader: bytes.NewReader(output), code: code}
}

type ended struct {
	*bytes.Reader
	code int
}

func (e *ended) Wait() int       { return e.code }
func (e *ended) Kill(bool) error { return nil }

const (
	readMost          = 4 << 20
	maxBufferedOutput = 2 * readMost
	reapGrace         = 15 * time.Second
)

type terminals struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	made   int
	envs   map[string]*TerminalMade
	procs  map[string]*running
	// Named long-lived processes per environment, keyed by environment ID then process name.
	named map[string]map[string]*namedEntry
}

// namedEntry tracks a named long-lived process from initial claim through running state.
type namedEntry struct {
	id      string
	cancel  context.CancelFunc
	stopped bool
}

type settleState int

const (
	settleOK settleState = iota
	settleClosed
	settleStopped
)

// outputRing is a bounded circular byte buffer capped at maxBufferedOutput.
// It grows on demand and reuses its backing slice under backpressure without shifting data.
type outputRing struct {
	buf  []byte
	head int
	size int
}

func (b *outputRing) len() int  { return b.size }
func (b *outputRing) room() int { return maxBufferedOutput - b.size }

func (b *outputRing) reset() {
	b.buf = nil
	b.head = 0
	b.size = 0
}

func (b *outputRing) write(p []byte) int {
	take := min(len(p), maxBufferedOutput-b.size)
	if take <= 0 {
		return 0
	}
	need := b.size + take
	if need > len(b.buf) {
		next := max(len(b.buf)*2, 4<<10)
		if next < need {
			next = need
		}
		if next > maxBufferedOutput {
			next = maxBufferedOutput
		}
		grown := make([]byte, next)
		if b.size > 0 {
			first := min(b.size, len(b.buf)-b.head)
			copy(grown, b.buf[b.head:b.head+first])
			if b.size > first {
				copy(grown[first:], b.buf[:b.size-first])
			}
		}
		b.buf = grown
		b.head = 0
	}
	tail := (b.head + b.size) % len(b.buf)
	first := min(take, len(b.buf)-tail)
	copy(b.buf[tail:], p[:first])
	if take > first {
		copy(b.buf, p[first:take])
	}
	b.size += take
	return take
}

func (b *outputRing) read(limit int) []byte {
	n := min(b.size, limit)
	if n <= 0 {
		return nil
	}
	out := make([]byte, n)
	first := min(n, len(b.buf)-b.head)
	copy(out, b.buf[b.head:b.head+first])
	if n > first {
		copy(out[first:], b.buf[:n-first])
	}
	b.head = (b.head + n) % len(b.buf)
	b.size -= n
	if b.size == 0 {
		b.head = 0
	}
	return out
}

type running struct {
	process   TerminalProcess
	mu        sync.Mutex
	data      outputRing
	over      bool
	killed    bool
	failed    error
	nudge     chan struct{}
	space     chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	waitOnce  sync.Once
	exitCode  int
	reapTimer *time.Timer
	// ended is set once the process exited.
	ended atomic.Bool
	// stdin is the open stdin pipe for long-lived processes (unused for one-shot commands), guarded by writing.
	stdin   io.WriteCloser
	writing sync.Mutex
	shut    bool
}

func (r *running) wait() int {
	r.waitOnce.Do(func() {
		r.exitCode = r.process.Wait()
		r.ended.Store(true)
		// Close stdin once the process has exited.
		r.input(nil, true)
	})
	return r.exitCode
}

// input writes data to a long-lived process's stdin and closes it when done is true.
func (r *running) input(data []byte, done bool) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	switch {
	case r.stdin == nil:
		return errors.New("process stdin is not enabled")
	case r.shut:
		if len(data) == 0 && done {
			return nil
		}
		return errors.New("process stdin is closed")
	}
	if len(data) > 0 {
		if _, err := r.stdin.Write(data); err != nil {
			return err
		}
	}
	if done {
		r.shut = true
		return r.stdin.Close()
	}
	return nil
}

func (r *running) unblock() {
	r.closeOnce.Do(func() {
		close(r.closed)
	})
}

func (r *running) markKilled() {
	r.mu.Lock()
	r.killed = true
	r.mu.Unlock()
	select {
	case r.space <- struct{}{}:
	default:
	}
}

// keep holds process, with stdin its standard input or nil, and returns its id.
func (t *terminals) keep(process TerminalProcess, stdin io.WriteCloser) string {
	r := &running{process: process, nudge: make(chan struct{}, 1), space: make(chan struct{}, 1), closed: make(chan struct{}), stdin: stdin}
	t.mu.Lock()
	t.made++
	id := "process" + strconv.Itoa(t.made)
	t.procs[id] = r
	t.mu.Unlock()
	if runtime.GOOS != "wasip1" {
		go r.pump(t, id)
	}
	return id
}

// kill kills process id. On WASM, where no reader drains a killed process, a forced kill forgets the process once it had time to end.
func (t *terminals) kill(id string, r *running, force bool) error {
	r.markKilled()
	err := r.process.Kill(force)
	if runtime.GOOS == "wasip1" && force {
		r.mu.Lock()
		if r.reapTimer == nil {
			r.reapTimer = time.AfterFunc(reapGrace, func() {
				r.wait()
				t.forget(id)
			})
		}
		r.mu.Unlock()
	}
	return err
}

// runs reports whether process id is held and has not exited. The caller holds t.mu.
func (t *terminals) runs(id string) bool {
	r, ok := t.procs[id]
	return ok && !r.ended.Load()
}

// claim reserves name in open environment env for a process about to start.
// It returns a nil entry without error when a process with that name is already starting or running.
func (t *terminals) claim(env, name string) (*namedEntry, context.Context, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.envs[env]; !ok {
		return nil, nil, wire.Unknown("environment %s is not open", env)
	}
	if cur, ok := t.named[env][name]; ok && (cur.id == "" || t.runs(cur.id)) {
		return nil, nil, nil
	}
	if t.named[env] == nil {
		t.named[env] = map[string]*namedEntry{}
	}
	startCtx, cancel := context.WithCancel(t.ctx)
	entry := &namedEntry{cancel: cancel}
	t.named[env][name] = entry
	return entry, startCtx, nil
}

// settle records id on entry when the claim is still active, or frees name when id is empty because Start failed.
// It reports settleStopped if TerminalStop arrived mid-start, or settleClosed if the environment closed meanwhile.
func (t *terminals) settle(env, name string, entry *namedEntry, id string) settleState {
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry.cancel != nil {
		entry.cancel()
		entry.cancel = nil
	}
	if entry.stopped {
		return settleStopped
	}
	names, ok := t.named[env]
	if !ok || names[name] != entry {
		return settleClosed
	}
	if id == "" {
		delete(names, name)
	} else {
		entry.id = id
	}
	return settleOK
}

// live returns the running process ID for name in env, or "" if it is not running.
func (t *terminals) live(env, name string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur := t.named[env][name]; cur != nil && cur.id != "" && t.runs(cur.id) {
		return cur.id
	}
	return ""
}

// unname frees name in env and returns its process when running, or active=true if an in-flight start was marked stopped.
func (t *terminals) unname(env, name string) (id string, r *running, active bool) {
	t.mu.Lock()
	cur, ok := t.named[env][name]
	if !ok {
		t.mu.Unlock()
		return "", nil, false
	}
	delete(t.named[env], name)
	if cur.id == "" {
		cur.stopped = true
		cancel := cur.cancel
		cur.cancel = nil
		t.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return "", nil, true
	}
	if !t.runs(cur.id) {
		t.mu.Unlock()
		return "", nil, false
	}
	id, r = cur.id, t.procs[cur.id]
	t.mu.Unlock()
	return id, r, true
}

// pump reads process output into the bounded ring buffer capped at maxBufferedOutput.
// While running, reads wait when the buffer is full so output stays in the process pipe without dropping data.
// Once killed, reads drain until EOF so the process can exit cleanly.
func (r *running) pump(t *terminals, id string) {
	buffer := make([]byte, 64<<10)
	for {
		r.mu.Lock()
		killed, room := r.killed, r.data.room()
		r.mu.Unlock()
		if room <= 0 && !killed {
			select {
			case <-r.space:
				continue
			case <-r.closed:
				return
			}
		}
		into := buffer
		if !killed {
			into = buffer[:min(len(buffer), room)]
		}
		n, err := r.process.Read(into)
		r.mu.Lock()
		if n > 0 {
			r.data.write(into[:n])
		}
		if err != nil {
			r.over = true
			if !errors.Is(err, io.EOF) {
				r.failed = err
			}
		}
		r.mu.Unlock()
		select {
		case r.nudge <- struct{}{}:
		default:
		}
		if err != nil {
			r.wait()
			r.mu.Lock()
			r.reapTimer = time.AfterFunc(reapGrace, func() {
				t.forget(id)
			})
			r.mu.Unlock()
			return
		}
	}
}

func (r *running) read(ctx context.Context, wait time.Duration) (*protocolv1.TerminalOutput, error) {
	if runtime.GOOS == "wasip1" {
		// WASM modules serve one call at a time, so read immediately without waiting.
		buffer := make([]byte, readMost)
		n, err := r.process.Read(buffer)
		out := &protocolv1.TerminalOutput{Data: buffer[:n]}
		switch {
		case errors.Is(err, io.EOF):
			out.Exited, out.Code = true, int32(r.wait())
		case err != nil:
			return nil, err
		}
		return out, nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		r.mu.Lock()
		if r.data.len() > 0 || r.over {
			out := &protocolv1.TerminalOutput{Data: r.data.read(readMost)}
			rest := r.data.len()
			belowCap := rest < maxBufferedOutput
			over, failed := r.over, r.failed
			if over && rest == 0 {
				r.data.reset()
			}
			r.mu.Unlock()
			if belowCap {
				select {
				case r.space <- struct{}{}:
				default:
				}
			}
			if over && rest == 0 {
				if failed != nil {
					out.Data = append(out.Data, []byte("\n[command read error: "+failed.Error()+"]")...)
				}
				out.Exited, out.Code = true, int32(r.wait())
			}
			return out, nil
		}
		r.mu.Unlock()
		select {
		case <-r.nudge:
		case <-timer.C:
			return &protocolv1.TerminalOutput{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

type readying struct {
	*io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
	code   int
}

func (r *readying) Wait() int {
	<-r.done
	return r.code
}

func (r *readying) Kill(bool) error {
	r.cancel()
	return nil
}

func (t Terminal) bind() (*binding, error) {
	name, err := named("terminal backend", "a name", strings.ToLower(t.Name))
	if err != nil {
		return nil, err
	}
	switch {
	case t.Create == nil:
		return nil, fmt.Errorf("terminal backend %s is missing a Create function", name)
	case t.Prepare != nil && strings.TrimSpace(t.Readies) == "":
		return nil, fmt.Errorf("terminal backend %s sets Prepare without a Readies description", name)
	case (t.Switch == nil) != (t.Decide == nil):
		return nil, fmt.Errorf("terminal backend %s must provide both Switch and Decide, or neither", name)
	case (t.Left == nil) != (t.Remove == nil):
		return nil, fmt.Errorf("terminal backend %s must provide both Left and Remove, or neither", name)
	case t.ServesHosted && (!t.Processes || !t.Idles):
		return nil, fmt.Errorf("terminal backend %s sets ServesHosted, which also requires Processes and Idles", name)
	case t.PerProfile && strings.TrimSpace(t.Home) == "":
		return nil, fmt.Errorf("terminal backend %s sets PerProfile, which requires Home to be set", name)
	}
	spec := &protocolv1.TerminalBackend{Name: name, Title: t.Title, About: t.About, Where: t.Where, Remote: t.Remote, Container: t.Container,
		Isolated: t.Isolated, Home: strings.TrimSpace(t.Home), PerProfile: t.PerProfile, Cwd: strings.TrimSpace(t.Cwd),
		Secrets: variables(t.Secrets), Needs: variables(t.Needs), Mount: strings.TrimSpace(t.Mount), Shared: t.Shared, Remaps: t.Remaps,
		Readies: strings.TrimSpace(t.Readies), Image: strings.TrimSpace(t.Image), Streams: t.Streams, Doctor: t.Doctor != nil,
		Switches: t.Switch != nil, Recovers: t.Recovers, Idles: t.Idles, Wakes: t.Wakes, Leftovers: t.Left != nil, Sweeps: t.Sweep != nil,
		Files: t.Files, Heredoc: t.Heredoc, Sudo: t.Sudo, Processes: t.Processes, ServesHosted: t.ServesHosted,
		ProcessesOutlive: t.ProcessesOutlive}
	if t.Prepare == nil {
		spec.Readies = ""
	}
	held := &terminals{envs: map[string]*TerminalMade{}, procs: map[string]*running{}, named: map[string]map[string]*namedEntry{}}
	held.ctx, held.cancel = context.WithCancel(context.Background())
	return &binding{noun: "terminal backend", key: name, spec: spec, release: held.release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			return t.serve(ctx, held, name, request)
		}}, nil
}

func (t *terminals) release() {
	t.mu.Lock()
	envs, procs := t.envs, t.procs
	t.envs, t.procs, t.named = map[string]*TerminalMade{}, map[string]*running{}, map[string]map[string]*namedEntry{}
	t.mu.Unlock()
	for _, r := range procs {
		r.unblock()
		r.mu.Lock()
		if r.reapTimer != nil {
			r.reapTimer.Stop()
		}
		r.mu.Unlock()
		r.process.Kill(true)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, made := range envs {
		made.Environment.Cleanup(ctx, false)
	}
	t.cancel()
}

func (t *terminals) env(id string) (*TerminalMade, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if made, ok := t.envs[id]; ok {
		return made, nil
	}
	return nil, wire.Unknown("environment %s is not open", id)
}

// take closes environment id and returns it along with any running named processes.
// In-flight starts are cancelled so they are stopped if they still return a process.
func (t *terminals) take(id string) (*TerminalMade, map[string]*running, error) {
	t.mu.Lock()
	made, ok := t.envs[id]
	if !ok {
		t.mu.Unlock()
		return nil, nil, wire.Unknown("environment %s is not open", id)
	}
	delete(t.envs, id)
	left := map[string]*running{}
	var cancels []context.CancelFunc
	for _, entry := range t.named[id] {
		if entry.id == "" {
			if entry.cancel != nil {
				cancels = append(cancels, entry.cancel)
				entry.cancel = nil
			}
			continue
		}
		if t.runs(entry.id) {
			left[entry.id] = t.procs[entry.id]
		}
	}
	delete(t.named, id)
	t.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return made, left, nil
}

// stop force-kills all named long-lived processes belonging to a closing environment.
func (t *terminals) stop(left map[string]*running) {
	for id, r := range left {
		t.kill(id, r, true)
	}
}

func (t *terminals) proc(id string) (*running, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.procs[id]; ok {
		return r, nil
	}
	return nil, wire.Unknown("process %s is not running", id)
}

func (t *terminals) forget(id string) {
	t.mu.Lock()
	r := t.procs[id]
	delete(t.procs, id)
	t.mu.Unlock()
	if r != nil {
		r.unblock()
		r.mu.Lock()
		if r.reapTimer != nil {
			r.reapTimer.Stop()
		}
		r.data.reset()
		r.mu.Unlock()
	}
}

func (t Terminal) serve(ctx context.Context, held *terminals, name string, request proto.Message) (proto.Message, error) {
	switch asked := request.(type) {
	case *protocolv1.TerminalCreate:
		made, err := t.Create(ctx, TerminalSpec{Key: asked.GetKey(), Session: asked.GetSession(), Cwd: asked.GetCwd(), HostCwd: asked.GetHostCwd(),
			Folder: asked.GetFolder(), Timeout: asked.GetTimeout().AsDuration(), Probe: asked.GetProbe(), CPU: asked.GetCpu(),
			Memory: int(asked.GetMemory()), Disk: int(asked.GetDisk()), Persistent: asked.GetPersistent(), Image: asked.GetImage()})
		if err != nil {
			return nil, err
		}
		if made == nil || made.Environment == nil {
			return nil, fmt.Errorf("terminal backend %s returned a nil environment", name)
		}
		if missing := t.missingCaps(made.Environment); missing != "" {
			made.Environment.Cleanup(ctx, true)
			return nil, fmt.Errorf("terminal backend %s declares %s, but its environment does not implement it", name, missing)
		}
		if t.ServesHosted && made.HostFiles {
			made.Environment.Cleanup(ctx, true)
			return nil, fmt.Errorf("terminal backend %s serves hosted profiles, so its environments cannot report HostFiles", name)
		}
		held.mu.Lock()
		held.made++
		id := "environment" + strconv.Itoa(held.made)
		held.envs[id] = made
		held.mu.Unlock()
		return &protocolv1.TerminalCreated{Environment: id, Cwd: made.Cwd, Home: made.Home, Temp: made.Temp, Persistent: made.Persistent,
			SessionScoped: made.SessionScoped, HostFiles: made.HostFiles, Joined: made.Joined}, nil
	case *protocolv1.TerminalRun:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		process, err := made.Environment.Run(held.ctx, TerminalRun{Script: asked.GetScript(), Login: asked.GetLogin(),
			Timeout: asked.GetTimeout().AsDuration(), Stdin: asked.GetStdin(), Env: asked.GetEnv()})
		if err != nil {
			return nil, err
		}
		if process == nil {
			return nil, fmt.Errorf("terminal backend %s returned a nil process", name)
		}
		return &protocolv1.TerminalProcess{Process: held.keep(process, nil)}, nil
	case *protocolv1.TerminalStart:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		starter, ok := made.Environment.(TerminalStarter)
		if !t.Processes || !ok {
			break
		}
		if len(asked.GetArgv()) == 0 {
			return nil, fmt.Errorf("terminal backend %s cannot start process %s without a command", name, asked.GetName())
		}
		env, called := asked.GetEnvironment(), asked.GetName()
		entry, startCtx, err := held.claim(env, called)
		if err != nil {
			return nil, err
		}
		// An empty process ID signals that a process with that name is already starting or running.
		if entry == nil {
			return &protocolv1.TerminalProcess{}, nil
		}
		started, stdin, err := starter.Start(startCtx, asked.GetArgv(), asked.GetVars())
		if err == nil && started == nil {
			err = fmt.Errorf("terminal backend %s returned a nil process", name)
		}
		if err != nil {
			if stdin != nil {
				stdin.Close()
			}
			held.settle(env, called, entry, "")
			return nil, err
		}
		id := held.keep(started, stdin)
		switch held.settle(env, called, entry, id) {
		case settleStopped:
			if r, _ := held.proc(id); r != nil {
				held.kill(id, r, true)
			}
			return nil, fmt.Errorf("process %s was stopped before startup completed", called)
		case settleClosed:
			if r, _ := held.proc(id); r != nil {
				held.kill(id, r, true)
			}
			return nil, wire.Unknown("environment %s is not open", env)
		}
		return &protocolv1.TerminalProcess{Process: id}, nil
	case *protocolv1.TerminalAttach:
		if _, err := held.env(asked.GetEnvironment()); err != nil {
			return nil, err
		}
		if !t.Processes {
			break
		}
		return &protocolv1.TerminalProcess{Process: held.live(asked.GetEnvironment(), asked.GetName())}, nil
	case *protocolv1.TerminalStop:
		if _, err := held.env(asked.GetEnvironment()); err != nil {
			return nil, err
		}
		if !t.Processes {
			break
		}
		id, r, active := held.unname(asked.GetEnvironment(), asked.GetName())
		if !active {
			return &protocolv1.TerminalStopped{}, nil
		}
		if r == nil {
			return &protocolv1.TerminalStopped{Running: true}, nil
		}
		return &protocolv1.TerminalStopped{Running: true}, held.kill(id, r, true)
	case *protocolv1.TerminalWrite:
		r, err := held.proc(asked.GetProcess())
		if err != nil {
			return nil, err
		}
		return nil, r.input(asked.GetData(), asked.GetClose())
	case *protocolv1.TerminalRead:
		r, err := held.proc(asked.GetProcess())
		if err != nil {
			return nil, err
		}
		out, err := r.read(ctx, asked.GetWait().AsDuration())
		if out != nil && out.GetExited() {
			held.forget(asked.GetProcess())
		}
		return out, err
	case *protocolv1.TerminalKill:
		id := asked.GetProcess()
		r, err := held.proc(id)
		if err != nil {
			return nil, err
		}
		return nil, held.kill(id, r, asked.GetForce())
	case *protocolv1.TerminalCleanup:
		made, left, err := held.take(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		held.stop(left)
		return nil, made.Environment.Cleanup(ctx, asked.GetForce())
	case *protocolv1.TerminalPut:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		files, ok := made.Environment.(TerminalFiles)
		if !ok {
			break
		}
		return nil, files.Put(ctx, asked.GetPath(), asked.GetData(), asked.GetOffset(), fs.FileMode(asked.GetMode()).Perm())
	case *protocolv1.TerminalGet:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		files, ok := made.Environment.(TerminalFiles)
		if !ok {
			break
		}
		data, size, err := files.Get(ctx, asked.GetPath(), asked.GetOffset(), asked.GetLimit())
		if err != nil {
			return nil, err
		}
		return &protocolv1.TerminalBytes{Data: data, Size: size, End: asked.GetOffset()+int64(len(data)) >= size}, nil
	case *protocolv1.TerminalPrefix:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		streamer, ok := made.Environment.(TerminalStreamer)
		if !ok {
			break
		}
		argv, env, err := streamer.Prefix(ctx, asked.GetUser(), asked.GetInteractive())
		if err != nil {
			return nil, err
		}
		return &protocolv1.TerminalArgv{Argv: argv, Env: env}, nil
	case *protocolv1.TerminalRecover:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		recoverer, ok := made.Environment.(TerminalRecoverer)
		if !ok {
			return &protocolv1.Ready{}, nil
		}
		recovered, err := recoverer.Recover(ctx, asked.GetOutput())
		return &protocolv1.Ready{Ok: recovered}, err
	case *protocolv1.TerminalIdle:
		made, left, err := held.take(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		held.stop(left)
		if idler, ok := made.Environment.(TerminalIdler); ok {
			return nil, idler.Idle(ctx)
		}
		return nil, made.Environment.Cleanup(ctx, false)
	case *protocolv1.TerminalWake:
		made, err := held.env(asked.GetEnvironment())
		if err != nil {
			return nil, err
		}
		waker, ok := made.Environment.(TerminalWaker)
		if !ok {
			return &protocolv1.TerminalWoke{}, nil
		}
		recreated, err := waker.Wake(ctx)
		return &protocolv1.TerminalWoke{Recreated: recreated}, err
	case *protocolv1.TerminalPrepare:
		if t.Prepare == nil {
			break
		}
		lines, writer := io.Pipe()
		run, cancel := context.WithCancel(held.ctx)
		r := &readying{PipeReader: lines, cancel: cancel, done: make(chan struct{})}
		go func() {
			defer close(r.done)
			defer cancel()
			err := t.Prepare(run, asked.GetDir(), func(line string) { fmt.Fprintln(writer, line) })
			if err != nil {
				r.code = 1
				fmt.Fprintln(writer, err.Error())
			}
			writer.Close()
		}()
		return &protocolv1.TerminalProcess{Process: held.keep(r, nil)}, nil
	case *protocolv1.TerminalDoctor:
		if t.Doctor == nil {
			break
		}
		checks, err := t.Doctor(ctx, asked.GetDir(), asked.GetRecent())
		out := &protocolv1.TerminalChecks{}
		for _, c := range checks {
			out.Checks = append(out.Checks, &protocolv1.TerminalCheck{Ok: c.OK, Label: c.Label, State: c.State, Detail: c.Detail, Fix: c.Fix,
				Setting: c.Setting})
		}
		if err != nil {
			out.Problem = err.Error()
		}
		return out, nil
	case *protocolv1.TerminalSwitch:
		if t.Switch == nil {
			return &protocolv1.TerminalSwitched{}, nil
		}
		change, err := t.Switch(ctx)
		if err != nil || change == nil {
			return &protocolv1.TerminalSwitched{}, err
		}
		return &protocolv1.TerminalSwitched{Current: change.Current, Target: change.Target, Sandboxes: change.Sandboxes}, nil
	case *protocolv1.TerminalDecide:
		if t.Decide == nil {
			break
		}
		change := asked.GetChange()
		image, err := t.Decide(ctx, TerminalChange{Current: change.GetCurrent(), Target: change.GetTarget(), Sandboxes: change.GetSandboxes()},
			asked.GetApprove())
		return &protocolv1.Text{Text: image}, err
	case *protocolv1.TerminalLeft:
		if t.Left == nil {
			return &protocolv1.TerminalLeftovers{}, nil
		}
		left, err := t.Left(ctx)
		if err != nil {
			return nil, err
		}
		out := &protocolv1.TerminalLeftovers{}
		for _, one := range left {
			out.Leftovers = append(out.Leftovers, &protocolv1.TerminalLeftover{Id: one.ID, Title: one.Title, Where: one.Where, Runs: one.Runs,
				Kept: one.Kept})
		}
		return out, nil
	case *protocolv1.TerminalRemove:
		if t.Remove == nil {
			break
		}
		return nil, t.Remove(ctx, asked.GetId())
	case *protocolv1.TerminalSweep:
		if t.Sweep == nil {
			return nil, nil
		}
		return nil, t.Sweep(ctx)
	}
	return nil, unserved("terminal backend", name, request)
}

func (t Terminal) missingCaps(environment TerminalEnvironment) string {
	var missing []string
	if _, ok := environment.(TerminalFiles); t.Files && !ok {
		missing = append(missing, "TerminalFiles")
	}
	if _, ok := environment.(TerminalStreamer); t.Streams && !ok {
		missing = append(missing, "TerminalStreamer")
	}
	if _, ok := environment.(TerminalRecoverer); t.Recovers && !ok {
		missing = append(missing, "TerminalRecoverer")
	}
	if _, ok := environment.(TerminalIdler); t.Idles && !ok {
		missing = append(missing, "TerminalIdler")
	}
	if _, ok := environment.(TerminalWaker); t.Wakes && !ok {
		missing = append(missing, "TerminalWaker")
	}
	if _, ok := environment.(TerminalStarter); t.Processes && !ok {
		missing = append(missing, "TerminalStarter")
	}
	return strings.Join(missing, ", ")
}
