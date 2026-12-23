package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	codeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/codeexec/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Staging directory prefix in profile scratch storage.
	stagingPrefix = "icebath_kernel_"
	// Max directory path length before falling back to /tmp for Unix socket paths.
	socketDirMax = 50
)

// key uniquely identifies a persistent session kernel.
type key struct {
	owner, mode, python, cwd, tools string
}

// authority binds RPC tool dispatch to the currently executing cell.
type authority struct {
	ctx    context.Context
	call   *tools.Call
	active atomic.Bool
	calls  atomic.Int64
	reads  *reads
}

func (a *authority) dispatch(r *registrant, name string, args json.RawMessage) string {
	if !a.active.Load() {
		return tools.ErrorResult(errors.New("No active execute_code cell: the cell for this kernel call has already finished."))
	}
	result, uses := r.invoke(a.ctx, a.call, name, args, a.calls.Add(1))
	a.reads.add(uses)
	return result
}

// invoke executes a tool call from a script and returns its result and data-use labels.
func (r *registrant) invoke(ctx context.Context, parent *tools.Call, name string, args json.RawMessage, n int64) (string, []string) {
	call := &tools.Call{Name: name, RawArgs: string(args), ToolCallID: fmt.Sprintf("%s_exec_%d", cmp.Or(parent.ToolCallID, "execute_code"), n),
		SessionID: parent.SessionID, Env: parent.Env}
	return r.registry.Invoke(ctx, call), call.DataUse
}

// reads tracks data-use labels accumulated across all cells in a persistent kernel.
type reads struct {
	mu  sync.Mutex
	use []string
}

func (r *reads) add(uses []string) {
	if len(uses) == 0 {
		return
	}
	r.mu.Lock()
	r.use = slices.Compact(slices.Sorted(slices.Values(slices.Concat(r.use, uses))))
	r.mu.Unlock()
}

// onto propagates accumulated data-use labels onto the parent execute_code call.
func (r *reads) onto(call *tools.Call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.use) > 0 {
		call.DataUse = slices.Compact(slices.Sorted(slices.Values(slices.Concat(call.DataUse, r.use))))
	}
}

// reply represents a single cell execution response from the Python kernel.
type reply struct {
	Status         string `json:"status"`
	Stdout         string `json:"stdout"`
	Stderr         string `json:"stderr"`
	StdoutClipped  bool   `json:"stdout_clipped"`
	Traceback      string `json:"traceback"`
	ExecutionCount int    `json:"execution_count"`
	Spill          string `json:"stdout_spill_path"`
	// Project modules edited on disk after the kernel imported them, and the directory the cell started in.
	Stale []string `json:"stale_modules"`
	Cwd   string   `json:"cwd"`
}

// bounded captures stream output up to a byte cap.
type bounded struct {
	mu    sync.Mutex
	data  []byte
	limit int
}

func (b *bounded) write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p[:min(max(0, b.limit-len(b.data)), len(p))]...)
}

func (b *bounded) drain() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := strings.ToValidUTF8(string(b.data), "�")
	b.data = nil
	return text
}

// localKernel manages a persistent local Python process and its RPC socket.
type localKernel struct {
	key key
	// Serializes cell execution.
	run sync.Mutex

	mu       sync.Mutex
	dir      string
	socket   string
	listener net.Listener
	stdin    *os.File

	proc atomic.Pointer[terminal.HostProc]
	// OS-level skill lock stamp active when this kernel process started, nil before startup
	stamp    atomic.Pointer[uint64]
	token    string
	sentinel string
	stop     chan struct{}
	stopped  sync.Once
	budget   *budget
	// Starting index in budget.log for the active cell.
	cellStart int
	count     int

	// Protected by registrant.kernels.mu.
	attached int
	pinned   bool
	used     time.Time
	idle     time.Duration

	replies   chan reply
	raw       bounded
	stderr    bounded
	authority atomic.Pointer[authority]
	reads     reads
}

func newKernel(k key) *localKernel {
	return &localKernel{key: k, stop: make(chan struct{}), budget: newBudget(nil, 0), replies: make(chan reply, 16), used: time.Now(),
		raw: bounded{limit: maxStdout}, stderr: bounded{limit: maxStderr}}
}

// dead reports whether a started kernel process has exited.
func (k *localKernel) dead() bool {
	p := k.proc.Load()
	if p == nil {
		return false
	}
	_, exited := p.Poll()
	return exited
}

// teardown terminates the kernel process tree, closes its socket, and removes its staging directory.
func (k *localKernel) teardown() {
	k.stopped.Do(func() { close(k.stop) })
	if p := k.proc.Load(); p != nil {
		if _, exited := p.Poll(); !exited {
			p.KillTree()
		}
		p.Release()
	}
	k.mu.Lock()
	ln, socket, dir, stdin := k.listener, k.socket, k.dir, k.stdin
	k.listener, k.stdin = nil, nil
	k.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	if socket != "" {
		os.Remove(socket)
	}
	if stdin != nil {
		stdin.Close()
	}
	if dir != "" {
		os.RemoveAll(dir)
	}
}

// socketDir returns a temporary directory short enough for Unix domain socket path limits.
func socketDir() string {
	if runtime.GOOS == "darwin" {
		return "/tmp"
	}
	if dir := os.TempDir(); len([]rune(dir)) <= socketDirMax || !fsx.IsDir("/tmp") {
		return dir
	}
	return "/tmp"
}

// bind creates the RPC listener on loopback TCP (Windows) or a 0600 Unix socket.
func (k *localKernel) bind() (string, error) {
	if windows {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
		k.mu.Lock()
		k.listener = ln
		k.mu.Unlock()
		addr := ln.Addr().(*net.TCPAddr)
		return fmt.Sprintf("tcp://%s:%d", addr.IP, addr.Port), nil
	}
	path := filepath.Join(socketDir(), "icebath_rpc_"+strs.Random(16)+".sock")
	k.mu.Lock()
	k.socket = path
	k.mu.Unlock()
	ln, err := net.Listen("unix", path)
	if err != nil {
		return "", err
	}
	k.mu.Lock()
	k.listener = ln
	k.mu.Unlock()
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// spawn writes the runner and tools module, binds RPC, and starts the local kernel process.
func (r *registrant) spawn(call *tools.Call, k *localKernel, python, cwd string, set []string, maxCalls int) error {
	cfg := call.Env.Config
	dir, err := os.MkdirTemp(terminal.Scratch(cfg.ProfileDir(cfg.Profile())), stagingPrefix)
	if err != nil {
		return err
	}
	k.mu.Lock()
	k.dir = dir
	k.mu.Unlock()
	k.token, k.sentinel = strs.Token(32), "@@ICEBATH-KERNEL-"+strs.Token(16)+"@@"
	endpoint, err := k.bind()
	if err != nil {
		return err
	}
	for name, source := range map[string]string{"icebath_tools.py": module(set, false), "icebath_kernel_runner.py": kernelSource} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600); err != nil {
			return err
		}
	}
	env := r.childEnv(call, endpoint, k.token, dir)
	env["ICEBATH_KERNEL_SENTINEL"], env["ICEBATH_KERNEL_SPILL_DIR"], env["ICEBATH_RPC_PERSISTENT"] = k.sentinel, dir, "1"
	cmd := exec.Command(python, filepath.Join(dir, "icebath_kernel_runner.py"))
	cmd.Dir = cmp.Or(cwd, dir)
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(stdinR, stdinW)
		return err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(stdinR, stdinW, stdoutR, stdoutW)
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	terminal.NewSession(cmd)
	proc.HideWindow(cmd)
	release := parentHandle(env, cmd)
	cmd.Env = proc.Environ(env)
	stamp := fence.Stamp()
	k.stamp.Store(&stamp)
	err = fence.Start(cmd)
	release()
	fsx.CloseAll(stdinR, stdoutW, stderrW)
	if err != nil {
		fsx.CloseAll(stdinW, stdoutR, stderrR)
		return err
	}
	p := terminal.Watch(cmd)
	p.Own(r.host.Supervisor)
	k.budget = newBudget(set, maxCalls)
	k.mu.Lock()
	k.stdin = stdinW
	ln := k.listener
	k.mu.Unlock()
	k.proc.Store(p)
	go k.serve(r, ln)
	go k.readStdout(stdoutR)
	go k.readStderr(stderrR)
	r.startReaper()
	return nil
}

// serve handles incoming RPC tool calls for the lifetime of the kernel.
func (k *localKernel) serve(r *registrant, ln net.Listener) {
	run := func(_ context.Context, name string, args json.RawMessage) string {
		a := k.authority.Load()
		if a == nil {
			return tools.ErrorResult(errors.New("No active execute_code cell: this kernel has no cell authority installed."))
		}
		return a.dispatch(r, name, args)
	}
	for !stopped(k.stop) {
		if !serveOne(context.Background(), ln, k.token, k.budget, k.stop, run) {
			return
		}
	}
}

// readSome reads up to n bytes from f, returning nil on EOF or error.
func readSome(f *os.File, n int) []byte {
	p := make([]byte, n)
	for {
		m, err := f.Read(p)
		if m > 0 {
			return p[:m]
		}
		if err != nil {
			return nil
		}
	}
}

// Frame limits for cell replies: the digits of a length field, and the largest reply body. A reply carries capped stdout, stderr
// and a traceback, so a frame past maxReply can only come from the cell's own output posing as one, and is read as plain output.
const (
	maxFrameDigits = 12
	maxReply       = 8 << 20
)

// readStdout demultiplexes sentinel-framed cell replies from raw stdout bytes. Memory stays bounded whatever the cell prints: a marker
// whose length field is not a number of bounded size, or that announces a body over maxReply, is treated as plain output.
func (k *localKernel) readStdout(f *os.File) {
	defer f.Close()
	marker := []byte("\n" + k.sentinel + " ")
	var buf []byte
	for {
		chunk := readSome(f, 4096)
		if chunk == nil {
			k.raw.write(buf)
			k.deliver(reply{Status: "kernel-eof"})
			return
		}
		buf = append(buf, chunk...)
		for {
			index := bytes.Index(buf, marker)
			if index < 0 {
				if len(buf) > len(marker) {
					k.raw.write(buf[:len(buf)-len(marker)])
					buf = slices.Clone(buf[len(buf)-len(marker):])
				}
				break
			}
			k.raw.write(buf[:index])
			rest := buf[index+len(marker):]
			newline := bytes.IndexByte(rest[:min(len(rest), maxFrameDigits+1)], '\n')
			if newline < 0 {
				if len(rest) <= maxFrameDigits {
					buf = slices.Clone(buf[index:])
					break
				}
				k.raw.write(marker)
				buf = slices.Clone(rest)
				continue
			}
			length, err := strconv.Atoi(strings.TrimSpace(string(rest[:newline])))
			if err != nil || length < 0 || length > maxReply {
				k.raw.write(marker)
				buf = slices.Clone(rest)
				continue
			}
			body := slices.Clone(rest[newline+1:])
			for len(body) < length {
				more := readSome(f, min(length-len(body), 1<<20))
				if more == nil {
					k.deliver(reply{Status: "kernel-eof"})
					return
				}
				body = append(body, more...)
			}
			var r reply
			if json.Unmarshal([]byte(strings.ToValidUTF8(string(body[:length]), "�")), &r) != nil || r.Status == "" {
				r = reply{Status: "protocol-error"}
			}
			if !k.deliver(r) {
				return
			}
			buf = slices.Clone(body[length:])
		}
	}
}

// deliver hands a reply to the waiting cell, reporting false once the kernel is torn down, so the reader never blocks on a reply no
// cell will take.
func (k *localKernel) deliver(r reply) bool {
	select {
	case k.replies <- r:
		return true
	case <-k.stop:
		return false
	}
}

func (k *localKernel) readStderr(f *os.File) {
	defer f.Close()
	for chunk := readSome(f, 4096); chunk != nil; chunk = readSome(f, 4096) {
		k.stderr.write(chunk)
	}
}

// kernels tracks active local Python kernels and runs the idle reaper.
type kernels struct {
	mu      sync.Mutex
	held    map[key]*localKernel
	reaping bool
}

// idle removes and returns unattached kernels that exceed their idle timeout (caller must lock ks.mu).
func (ks *kernels) idle(now time.Time) []*localKernel {
	var out []*localKernel
	for k, kernel := range ks.held {
		if kernel.attached == 0 && now.Sub(kernel.used) > kernel.idle {
			out = append(out, kernel)
			delete(ks.held, k)
		}
	}
	return out
}

// shutdown tears down kernels matching pick (or all kernels if pick is nil).
func (ks *kernels) shutdown(pick func(owner string) bool) {
	ks.mu.Lock()
	var doomed []*localKernel
	for k, kernel := range ks.held {
		if pick == nil || pick(k.owner) {
			doomed = append(doomed, kernel)
			delete(ks.held, k)
		}
	}
	ks.mu.Unlock()
	for _, kernel := range doomed {
		kernel.teardown()
	}
}

// discard removes kernel from ks.held and tears it down.
func (ks *kernels) discard(kernel *localKernel) {
	ks.mu.Lock()
	if ks.held[kernel.key] == kernel {
		delete(ks.held, kernel.key)
	}
	ks.mu.Unlock()
	kernel.teardown()
}

// acquire returns an existing or new kernel for k, evicting idle and LRU unpinned kernels past the cap.
func (r *registrant) acquire(call *tools.Call, k key, reset, pinned bool) (*localKernel, bool) {
	cfg := call.Env.Config
	limit, idle := cfg.GetInt(codeconfig.MaxSessionKernels), cfg.GetDuration(codeconfig.KernelIdleTimeout)
	ks := &r.kernels
	ks.mu.Lock()
	now := time.Now()
	expired := ks.idle(now)
	kernel := ks.held[k]
	// Replace kernels started before a skill lock change because they still carry the older OS lock stamp.
	stamp := kernel != nil && kernel.stamp.Load() != nil && *kernel.stamp.Load() != fence.Stamp()
	reseted := kernel != nil && (reset || stamp || kernel.dead())
	if reseted {
		delete(ks.held, k)
		if kernel.attached == 0 {
			expired = append(expired, kernel)
		}
		kernel = nil
	}
	if kernel == nil {
		kernel = newKernel(k)
		kernel.pinned = pinned
		ks.held[k] = kernel
	}
	kernel.used, kernel.idle = now, idle
	kernel.attached++
	unpinned := 0
	var byAge []*localKernel
	for other, held := range ks.held {
		if held.pinned {
			continue
		}
		unpinned++
		if other != k && held.attached == 0 {
			byAge = append(byAge, held)
		}
	}
	slices.SortStableFunc(byAge, func(a, b *localKernel) int { return a.used.Compare(b.used) })
	for _, old := range byAge[:min(len(byAge), max(0, unpinned-limit))] {
		expired = append(expired, old)
		delete(ks.held, old.key)
	}
	ks.mu.Unlock()
	for _, doomed := range expired {
		doomed.teardown()
	}
	return kernel, reseted
}

// detach releases a call's reference to kernel, tearing it down if it was already replaced.
func (r *registrant) detach(kernel *localKernel) {
	ks := &r.kernels
	ks.mu.Lock()
	kernel.attached--
	kernel.used = time.Now()
	orphaned := kernel.attached == 0 && ks.held[kernel.key] != kernel
	ks.mu.Unlock()
	if orphaned {
		kernel.teardown()
	}
}

// startReaper launches the background reaper goroutine if not already running.
func (r *registrant) startReaper() {
	ks := &r.kernels
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if ks.reaping {
		return
	}
	ks.reaping = true
	go r.reap()
}

// reap periodically stops idle kernels and touches active staging directories to prevent scratch cleanup.
func (r *registrant) reap() {
	ks := &r.kernels
	for {
		ks.mu.Lock()
		shortest := 30 * time.Minute
		for _, kernel := range ks.held {
			shortest = min(shortest, kernel.idle)
		}
		if len(ks.held) == 0 {
			ks.reaping = false
			ks.mu.Unlock()
			return
		}
		ks.mu.Unlock()
		select {
		case <-r.closed:
			return
		case <-time.After(min(5*time.Minute, max(30*time.Second, shortest/6))):
		}
		ks.mu.Lock()
		now := time.Now()
		expired := ks.idle(now)
		live := make([]*localKernel, 0, len(ks.held))
		for _, kernel := range ks.held {
			live = append(live, kernel)
		}
		ks.mu.Unlock()
		for _, doomed := range expired {
			doomed.teardown()
		}
		for _, kernel := range live {
			kernel.fresh(now)
		}
	}
}

// fresh updates the staging directory timestamp so scratch pruning does not delete active kernel files.
func (k *localKernel) fresh(now time.Time) {
	k.mu.Lock()
	dir := k.dir
	k.mu.Unlock()
	if dir != "" {
		os.Chtimes(dir, now, now)
	}
}

// cellRun configures a single script execution.
type cellRun struct {
	python, cwd string
	// Directory the session expected the script to run in, set only when it no longer exists.
	missing  string
	set      []string
	timeout  time.Duration
	maxCalls int
	reset    bool
}

// local runs code in a persistent local kernel for the session.
func (r *registrant) local(ctx context.Context, call *tools.Call, code string, c cellRun) string {
	set := slices.Sorted(slices.Values(c.set))
	k := key{owner: owner(call), mode: mode(call.Env.Config), python: c.python, cwd: c.cwd, tools: strings.Join(set, "\x00")}
	start := time.Now()
	kernel, reseted := r.acquire(call, k, c.reset, call.Env.Delegated != nil)
	defer r.detach(kernel)
	reused := kernel.proc.Load() != nil
	a := &authority{ctx: ctx, call: call, reads: &kernel.reads}
	a.active.Store(true)
	kernel.run.Lock()
	defer kernel.run.Unlock()
	defer kernel.reads.onto(call)
	defer a.active.Store(false)
	out, err := r.cell(ctx, call, kernel, a, code, c, set, start, reused, reseted)
	if err == nil {
		return out
	}
	log.Error().Msg("session kernel failed: " + err.Error())
	r.kernels.discard(kernel)
	return failed(err.Error(), kernel.budget.count(), rounded(time.Since(start).Seconds()), "")
}

func (r *registrant) cell(ctx context.Context, call *tools.Call, kernel *localKernel, a *authority, code string, c cellRun, set []string,
	start time.Time, reused, reseted bool) (string, error) {
	if kernel.proc.Load() == nil {
		if err := r.spawn(call, kernel, c.python, c.cwd, set, c.maxCalls); err != nil {
			return "", err
		}
	}
	kernel.cellStart = kernel.budget.restart()
	kernel.raw.drain()
	kernel.stderr.drain()
	kernel.authority.Store(a)
	line, err := json.Marshal(map[string]string{"id": strs.Random(16), "code": code})
	if err != nil {
		return "", err
	}
	kernel.mu.Lock()
	stdin := kernel.stdin
	kernel.mu.Unlock()
	if stdin == nil {
		return "", errors.New("the kernel input pipe is closed")
	}
	if _, err := stdin.Write(append(line, '\n')); err != nil {
		return "", err
	}
	status, got := "success", reply{}
	timer := time.NewTimer(c.timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		status = "interrupted"
	case <-timer.C:
		status = "timeout"
	case got = <-kernel.replies:
		if got.Status == "kernel-eof" || got.Status == "protocol-error" {
			status = "error"
		}
	}
	return tools.JSON(r.settle(ctx, call, kernel, status, got, c, set, start, reused, reseted)), nil
}

// settle builds the tool result for a completed cell and tears down the kernel if state is compromised.
func (r *registrant) settle(ctx context.Context, call *tools.Call, kernel *localKernel, status string, got reply, c cellRun, set []string,
	start time.Time, reused, reseted bool) result {
	cfg := call.Env.Config
	// Read the staging folder before a timeout tears the kernel down.
	kernel.mu.Lock()
	staging := kernel.dir
	kernel.mu.Unlock()
	if status == "timeout" || status == "interrupted" {
		r.kernels.discard(kernel)
	}
	kernel.count = cmp.Or(got.ExecutionCount, kernel.count+1)
	stderrRaw := kernel.stderr.drain()
	text, meta := r.truncate(ctx, cfg, call.Env, clean(cfg, got.Stdout+kernel.raw.drain()))
	cellStderr := clean(cfg, got.Stderr+stderrRaw)
	info := &kernelInfo{Mode: "session", Reused: reused, ExecutionCount: kernel.count, StateReset: reseted}
	res := result{Status: status, Output: text, ToolCallsMade: kernel.budget.count(), Duration: rounded(time.Since(start).Seconds()), Kernel: info,
		stdout: meta}
	if failures := kernel.budget.failures(kernel.cellStart); len(failures) > 0 {
		res.ToolErrors = failures
	}
	if got.Spill != "" && got.StdoutClipped {
		spilled := got.Spill
		if call.Env.Visible != nil {
			spilled = call.Env.Visible(spilled)
		}
		res.Spill = spilled
		res.Warning = fmt.Sprintf("Cell stdout exceeded the inline cap, so only its head is shown. FULL output saved to %s. Page it with read_file(path=\"%s\", "+
			"offset=...) instead of re-running. (Kernel state persists: printing a narrower slice next call is often cheaper.)", spilled, spilled)
	}
	res.Warning = joined(res.Warning, staleWarning(cfg, got.Stale))
	res.Fallback = cwdFallback(c.missing, got.Cwd, c.cwd, staging)
	switch {
	case status == "timeout":
		message := fmt.Sprintf("Cell timed out after %ss, so the session kernel was killed and its state was lost. The next execute_code call "+
			"starts a fresh kernel.", seconds(c.timeout))
		res.ExitCode, res.Error, res.Output = -1, message, timedOut(text, message)
	case status == "interrupted":
		res.ExitCode, res.Output, res.Error = -1, interrupted(ctx, text), "Interrupted, so the session kernel was killed and its state was lost."
	case got.Status == "error":
		trace := clean(cfg, got.Traceback)
		res.Status, res.ExitCode, res.Error = "error", 1, cmp.Or(trace, "Cell raised an exception.")
		if cellStderr != "" || trace != "" {
			res.Output = withStderr(text, cellStderr+trace)
		}
		res.Hint = failureHint(trace, set)
	case got.Status == "exit":
		r.kernels.discard(kernel)
		info.Ended = true
		if cellStderr != "" {
			res.Output = withStderr(text, cellStderr)
		}
	case status == "error":
		r.kernels.discard(kernel)
		res.ExitCode = -1
		res.Error = "The session kernel died while running the cell."
		if s := strings.TrimSpace(stderrRaw); s != "" {
			res.Error = "The session kernel died while running the cell: " + s
		}
	case cellStderr != "":
		res.Output = withStderr(text, cellStderr)
	}
	return res
}

// staleWarning tells the model which modules the kernel imported before they were edited on disk, or "" when none were. The names
// come from the cell process, so only dotted identifiers are kept, and they are redacted like the cell's output.
func staleWarning(cfg *config.Config, reported []string) string {
	var names []string
	for _, name := range reported {
		if len(name) <= 200 && dotted(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	shown := clean(cfg, strings.Join(names[:min(len(names), 8)], ", "))
	if len(names) > 8 {
		shown += fmt.Sprintf(" and %d more", len(names)-8)
	}
	return "Edited on disk after this kernel imported it: " + shown + ". If this cell used it without reloading, it ran the OLD code. Run " +
		"importlib.reload(<module>) (and re-import any names taken from it), or call again with reset=true to start from fresh imports."
}

// dotted reports whether name is a dotted sequence of Python identifiers.
func dotted(name string) bool {
	for part := range strings.SplitSeq(name, ".") {
		if part == "" {
			return false
		}
		for i, r := range part {
			if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
				return false
			}
		}
	}
	return name != ""
}

// joined joins two warnings with a space, skipping empty ones.
func joined(first, second string) string {
	switch {
	case first == "":
		return second
	case second == "":
		return first
	}
	return first + " " + second
}

// cwdFallback tells the model its script ran somewhere other than the directory the session expected, which no longer exists, naming
// the first known directory it ran in: the one the runner reported for this cell, else where the kernel started. It returns "" when
// the script ran where expected.
func cwdFallback(missing string, ranIn ...string) string {
	if missing == "" {
		return ""
	}
	used := ""
	for _, dir := range ranIn {
		if dir != "" {
			used = dir
			break
		}
	}
	if used == "" {
		return ""
	}
	return fmt.Sprintf("Working directory %s no longer exists or is not accessible; this script ran in %s instead, so relative paths resolved "+
		"there. Check where you are before anything destructive and use absolute paths, or `os.chdir()` to the intended directory in the "+
		"script.", missing, used)
}

// seconds formats a duration in seconds without trailing zeros.
func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64)
}
