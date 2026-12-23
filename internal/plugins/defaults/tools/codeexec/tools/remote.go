package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	codeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/codeexec/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// cellPoll is the polling interval for remote cell result files.
const cellPoll = 500 * time.Millisecond

// remoteKey uniquely identifies a persistent remote sandbox kernel.
type remoteKey struct {
	owner, backend, env, tools string
}

// remoteKernel represents a detached Python kernel running inside a remote sandbox.
type remoteKernel struct {
	key   remoteKey
	run   sync.Mutex
	env   terminal.Environment
	dir   string
	pid   string
	token string
	reads reads
	// released is set when the owning session ends while attached, and stopped closes once to wake polling cells.
	released atomic.Bool
	stopOnce sync.Once
	stopped  chan struct{}
	// Protected by remotes.mu.
	used     time.Time
	idle     time.Duration
	count    int
	seq      int
	attached int
	pinned   bool
	order    uint64
}

func (k *remoteKernel) sh(command string, timeout time.Duration) (string, error) {
	out, err := inSandbox(context.Background(), k.env, command, timeout, nil)
	if err != nil {
		return "", err
	}
	return out.Output, nil
}

// alive reports whether the remote kernel process is still running.
func (k *remoteKernel) alive() bool {
	out, err := k.sh(fmt.Sprintf("kill -0 %s 2>/dev/null && echo ALIVE", strs.Quote(k.pid)), 15*time.Second)
	return err == nil && strings.Contains(out, "ALIVE")
}

// kill terminates the remote kernel process and deletes its temporary directory.
func (k *remoteKernel) kill() {
	if k.env == nil || (k.pid == "" && k.dir == "") {
		return
	}
	var steps [][2]string
	if k.pid != "" {
		pid := strs.Quote(k.pid)
		steps = append(steps, [2]string{fmt.Sprintf("pkill -TERM -P %s 2>/dev/null;kill %s 2>/dev/null;true", pid, pid), "remote kernel kill failed (transport?)"})
	}
	if k.dir != "" {
		steps = append(steps, [2]string{"rm -rf " + strs.Quote(k.dir), "remote kernel dir cleanup failed"})
	}
	for _, step := range steps {
		if _, err := k.sh(step[0], 15*time.Second); err != nil {
			log.Debug().Err(err).Msg(step[1])
		}
	}
}

// terminate kills the remote kernel process, deletes its directory, and clears its fields so later calls are no-ops. Caller must hold k.run.
func (k *remoteKernel) terminate() {
	k.kill()
	k.env, k.dir, k.pid, k.token = nil, "", "", ""
}

// signal marks the kernel released and closes stopped once so any waiting cell returns promptly.
func (k *remoteKernel) signal() {
	k.released.Store(true)
	k.stopOnce.Do(func() {
		if k.stopped != nil {
			close(k.stopped)
		}
	})
}

// remotes tracks active remote sandbox kernels.
type remotes struct {
	mu    sync.Mutex
	held  map[remoteKey]*remoteKernel
	order uint64
}

func (rs *remotes) shutdown(pick func(owner string) bool) {
	rs.mu.Lock()
	var idle []*remoteKernel
	for k, kernel := range rs.held {
		if pick == nil || pick(k.owner) {
			delete(rs.held, k)
			if kernel.attached == 0 {
				idle = append(idle, kernel)
			} else {
				kernel.signal()
			}
		}
	}
	rs.mu.Unlock()
	for _, kernel := range idle {
		kernel.run.Lock()
		kernel.terminate()
		kernel.run.Unlock()
	}
}

// discard removes kernel from held while callers holding kernel.run call kernel.terminate() directly.
func (rs *remotes) discard(kernel *remoteKernel) {
	rs.mu.Lock()
	if rs.held[kernel.key] == kernel {
		delete(rs.held, kernel.key)
	}
	rs.mu.Unlock()
}

// sandboxTemp returns the remote sandbox temp directory, defaulting to /tmp if unset or relative.
func sandboxTemp(env terminal.Environment) string {
	if dir := env.TempDir(); strings.HasPrefix(dir, "/") {
		return cmp.Or(strings.TrimRight(dir, "/"), "/")
	}
	return "/tmp"
}

// shipLaunch writes an env file inside the sandbox and returns the command to source and run it.
func shipLaunch(ctx context.Context, call *tools.Call, env terminal.Environment, dir, name, launch, rpc, token string, extra ...[2]string) (string,
	error) {
	pairs := append([][2]string{{"ICEBATH_RPC_DIR", rpc}, {"ICEBATH_RPC_TOKEN", token}, {"PYTHONDONTWRITEBYTECODE", "1"}}, extra...)
	if zone := timezone(call.Env.Config); zone != "" {
		pairs = append(pairs, [2]string{"TZ", zone})
	}
	var lines strings.Builder
	for _, kv := range pairs {
		lines.WriteString(kv[0])
		lines.WriteByte('=')
		lines.WriteString(strs.Quote(kv[1]))
		lines.WriteByte('\n')
	}
	if err := ship(ctx, env, dir+"/"+name, lines.String(), false); err != nil {
		return "", err
	}
	return fmt.Sprintf("cd %s && ( set -a && . ./%s && set +a && %s )", strs.Quote(dir), name, launch), nil
}

// spawnRemote launches a detached Python kernel inside the sandbox and populates target on success, cleaning up on failure.
func (r *registrant) spawnRemote(ctx context.Context, call *tools.Call, env terminal.Environment, target *remoteKernel, set []string, idle time.Duration) bool {
	dir := sandboxTemp(env) + "/icebath_rkernel_" + strs.Random(6)
	ok := false
	err := func() error {
		if _, err := checked(ctx, env, private(dir, dir+"/cells", dir+"/rpc"), "remote kernel dir setup", 15*time.Second, nil); err != nil {
			return err
		}
		secret := strs.Token(32)
		if err := ship(ctx, env, dir+"/kernel_runner.py", remoteRunner(int(idle.Seconds())), false); err != nil {
			return err
		}
		if err := ship(ctx, env, dir+"/icebath_tools.py", module(set, true), false); err != nil {
			return err
		}
		launch, err := shipLaunch(ctx, call, env, dir, "kernel.env", "rm -f ./kernel.env && touch runner.log && chmod 600 runner.log && "+
			`{ nohup python3 kernel_runner.py > runner.log 2>&1 & echo "PID:$!"; }`, dir+"/rpc", secret,
			[2]string{"ICEBATH_KERNEL_DIR", dir}, [2]string{"PYTHONPATH", dir})
		if err != nil {
			return err
		}
		started, err := inSandbox(ctx, env, launch, 20*time.Second, nil)
		if err != nil {
			return err
		}
		pid := ""
		for _, line := range strings.Split(started.Output, "\n") {
			if found, matched := strings.CutPrefix(strings.TrimSpace(line), "PID:"); matched {
				pid = strings.TrimSpace(found)
				break
			}
		}
		if pid == "" || strings.IndexFunc(pid, func(r rune) bool { return !unicode.IsDigit(r) }) >= 0 {
			log.Warn().Msg("Remote kernel spawn did not return a PID: " + strings.TrimSpace(started.Output))
			return nil
		}
		probe := &remoteKernel{env: env, dir: dir, pid: pid}
		if probe.alive() {
			target.env, target.dir, target.pid, target.token = env, dir, pid, secret
			ok = true
		} else if text, err := probe.sh("cat "+strs.Quote(dir)+"/runner.log", 10*time.Second); err == nil {
			log.Warn().Msg("remote kernel died at spawn: " + strs.Head(text, 500))
		}
		return nil
	}()
	if err != nil {
		log.Warn().Err(err).Msg("remote kernel spawn failed")
	}
	if !ok {
		inSandbox(ctx, env, "rm -rf "+strs.Quote(dir), 15*time.Second, nil)
	}
	return ok
}

// acquireRemote reserves an existing or placeholder remote kernel for k under remotes.mu and evicts idle/LRU unpinned kernels.
func (r *registrant) acquireRemote(call *tools.Call, k remoteKey, reset bool) (*remoteKernel, bool) {
	cfg := call.Env.Config
	limit, idle := cfg.GetInt(codeconfig.MaxSessionKernels), cfg.GetDuration(codeconfig.KernelIdleTimeout)
	rs := &r.remotes
	rs.mu.Lock()
	var doomed []*remoteKernel
	now := time.Now()
	for other, held := range rs.held {
		if held.attached == 0 && now.Sub(held.used) > held.idle {
			doomed = append(doomed, held)
			delete(rs.held, other)
		}
	}
	kernel := rs.held[k]
	reseted := false
	if kernel != nil && reset {
		delete(rs.held, k)
		if kernel.attached == 0 {
			doomed = append(doomed, kernel)
		}
		kernel, reseted = nil, true
	}
	if kernel == nil {
		rs.order++
		kernel = &remoteKernel{key: k, pinned: call.Env.Delegated != nil, order: rs.order, stopped: make(chan struct{})}
		rs.held[k] = kernel
	}
	kernel.used, kernel.idle = now, idle
	kernel.attached++
	var unpinned, byAge []*remoteKernel
	for _, held := range rs.held {
		if !held.pinned {
			unpinned = append(unpinned, held)
			if held != kernel && held.attached == 0 {
				byAge = append(byAge, held)
			}
		}
	}
	if len(unpinned) > limit {
		slices.SortFunc(byAge, func(a, b *remoteKernel) int { return cmp.Or(a.used.Compare(b.used), cmp.Compare(a.order, b.order)) })
		for _, old := range byAge[:min(len(byAge), len(unpinned)-limit)] {
			doomed = append(doomed, old)
			delete(rs.held, old.key)
		}
	}
	rs.mu.Unlock()
	for _, old := range doomed {
		old.run.Lock()
		old.terminate()
		old.run.Unlock()
	}
	return kernel, reseted
}

func (r *registrant) detachRemote(kernel *remoteKernel) {
	rs := &r.remotes
	rs.mu.Lock()
	kernel.attached--
	kernel.used = time.Now()
	orphaned := kernel.attached == 0 && rs.held[kernel.key] != kernel
	rs.mu.Unlock()
	if orphaned {
		kernel.run.Lock()
		kernel.terminate()
		kernel.run.Unlock()
	}
}

// remoteReply decodes a remote cell result JSON file.
type remoteReply struct {
	reply
	StderrClipped bool `json:"stderr_clipped"`
}

// cell writes a cell request file and polls for the result file.
func (k *remoteKernel) cell(ctx context.Context, rs *remotes, code string, timeout time.Duration) (string, remoteReply, error) {
	if k.released.Load() {
		return "released", remoteReply{}, nil
	}
	rs.mu.Lock()
	k.seq++
	seq := fmt.Sprintf("%06d", k.seq)
	rs.mu.Unlock()
	body, err := json.Marshal(map[string]string{"id": seq, "code": code})
	if err != nil {
		return "", remoteReply{}, err
	}
	if err := ship(ctx, k.env, k.dir+"/cells/cell_req_"+seq+".json", string(body), true); err != nil {
		return "", remoteReply{}, err
	}
	cells, name := strs.Quote(k.dir+"/cells"), strs.Quote("cell_res_"+seq+".json")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if k.released.Load() {
			return "released", remoteReply{}, nil
		}
		if out, err := k.sh(fmt.Sprintf("cat %s/%s 2>/dev/null", cells, name), 20*time.Second); err == nil && strings.TrimSpace(out) != "" {
			var got remoteReply
			status := "protocol-error"
			var raw any
			if json.Unmarshal([]byte(strings.TrimSpace(out)), &raw) == nil {
				if _, isObject := raw.(map[string]any); !isObject {
					return "", remoteReply{}, fmt.Errorf("kernel replied with %T instead of a JSON object", raw)
				}
				json.Unmarshal([]byte(strings.TrimSpace(out)), &got)
				status = cmp.Or(got.Status, "error")
			}
			if _, err := k.sh(fmt.Sprintf("rm -f %s/%s", cells, name), 10*time.Second); err != nil {
				log.Debug().Err(err).Msg("remote kernel: cell result cleanup failed")
			}
			return status, got, nil
		}
		select {
		case <-ctx.Done():
			return "interrupted", remoteReply{}, nil
		case <-k.stopped:
			return "released", remoteReply{}, nil
		case <-time.After(cellPoll):
		}
	}
	return "timeout", remoteReply{}, nil
}

// sessionEndedResult returns the execute_code result reported when a session closes while a remote cell is starting or running.
func sessionEndedResult(start time.Time, reused, reseted bool) *result {
	note := "Session ended. The remote session kernel was stopped."
	return &result{
		Status:   "error",
		ExitCode: -1,
		Error:    note,
		Duration: rounded(time.Since(start).Seconds()),
		Kernel:   &kernelInfo{Remote: true, Reused: reused, StateReset: reseted, Ended: true, StateLost: true, Note: note},
	}
}

// remoteCell executes code in a persistent remote kernel, returning nil if no kernel could be started.
func (r *registrant) remoteCell(ctx context.Context, call *tools.Call, lease *terminal.Lease, code string, c cellRun, start time.Time) (*result,
	error) {
	set := slices.Sorted(slices.Values(c.set))
	k := remoteKey{owner: owner(call), backend: lease.Backend.Name, env: lease.Key, tools: strings.Join(set, "\x00")}
	kernel, reseted := r.acquireRemote(call, k, c.reset)
	defer r.detachRemote(kernel)
	kernel.run.Lock()
	defer kernel.run.Unlock()
	if kernel.released.Load() {
		return sessionEndedResult(start, false, reseted), nil
	}
	reused := kernel.pid != ""
	lost := false
	if reused && (kernel.env != lease.Env || !kernel.alive()) {
		kernel.terminate()
		reused, lost = false, true
	}
	if kernel.pid == "" {
		idle := call.Env.Config.GetDuration(codeconfig.KernelIdleTimeout)
		if !r.spawnRemote(ctx, call, lease.Env, kernel, set, idle) {
			r.remotes.discard(kernel)
			return nil, nil
		}
	}
	if kernel.released.Load() {
		return sessionEndedResult(start, reused, reseted), nil
	}
	rpc := strs.Quote(kernel.dir + "/rpc")
	kernel.sh(fmt.Sprintf("rm -f %s/req_* %s/res_*", rpc, rpc), 10*time.Second)
	b := newBudget(c.set, c.maxCalls)
	a := &authority{ctx: ctx, call: call, reads: &kernel.reads}
	a.active.Store(true)
	stop, done := make(chan struct{}), make(chan struct{})
	rpcEnv, rpcDir, rpcToken := kernel.env, kernel.dir+"/rpc", kernel.token
	go func() {
		defer close(done)
		poll(ctx, rpcEnv, rpcDir, rpcToken, b, stop, func(_ context.Context, name string, args json.RawMessage) string {
			return a.dispatch(r, name, args)
		})
	}()
	status, got, err := kernel.cell(ctx, &r.remotes, code, c.timeout)
	close(stop)
	a.active.Store(false)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	if err != nil {
		r.remotes.discard(kernel)
		kernel.terminate()
		return nil, err
	}
	kernel.reads.onto(call)
	cfg := call.Env.Config
	info := &kernelInfo{Remote: true, Reused: reused, StateReset: reseted}
	res := &result{Status: "error", ToolCallsMade: b.count(), Kernel: info, ToolErrors: b.failures(0)}
	output := got.Stdout
	if got.Stderr != "" || got.Traceback != "" {
		output = withStderr(output, got.Stderr+got.Traceback)
	}
	res.Output, res.stdout = r.truncate(ctx, cfg, call.Env, clean(cfg, output))
	res.Duration = rounded(time.Since(start).Seconds())
	switch status {
	case "released":
		info.Ended, info.StateLost, res.ExitCode = true, true, -1
		info.Note = "Session ended. The remote session kernel was stopped."
		res.Error = info.Note
		return res, nil
	case "timeout", "interrupted", "protocol-error", "no-result":
		r.remotes.discard(kernel)
		kernel.terminate()
		info.Ended, info.StateLost, res.ExitCode = true, true, -1
		info.Note = "Remote kernel protocol failure. Kernel killed, state lost."
		switch status {
		case "timeout":
			res.Status = "timeout"
			info.Note = "Cell timed out. The remote session kernel was killed and its state was lost. The next call starts a fresh kernel."
			message := fmt.Sprintf("Cell timed out after %ss. The remote session kernel was killed and its state was lost. The next call starts "+
				"fresh.", seconds(c.timeout))
			res.Error, res.Output = message, timedOut(res.Output, message)
		case "interrupted":
			info.Note = "Interrupted. The remote session kernel was killed and its state was lost."
			res.Error, res.Output = info.Note, interrupted(ctx, res.Output)
		}
		return res, nil
	case "exit":
		r.remotes.discard(kernel)
		kernel.terminate()
		info.Ended = true
	}
	r.remotes.mu.Lock()
	kernel.count = got.ExecutionCount
	r.remotes.mu.Unlock()
	info.ExecutionCount = got.ExecutionCount
	if status == "ok" || status == "exit" {
		res.Status = "success"
	} else {
		res.ExitCode = 1
	}
	if lost {
		info.StateLost = true
		info.Note = "The previous remote kernel was gone (transport drop, container restart, or idle self-exit). State from earlier calls was lost " +
			"and a fresh kernel was started."
	}
	res.Warning = joined(res.Warning, staleWarning(cfg, got.Stale))
	if trace := strings.TrimSpace(got.Traceback); status == "error" && trace != "" {
		lines := strings.Split(trace, "\n")
		res.Error = clean(cfg, lines[len(lines)-1])
		res.Hint = failureHint(clean(cfg, got.Traceback), set)
	}
	return res, nil
}

// remote runs code in a remote sandbox kernel, falling back to a one-off script if kernel startup fails.
func (r *registrant) remote(ctx context.Context, call *tools.Call, lease *terminal.Lease, code string, c cellRun) string {
	start := time.Now()
	env, backend := lease.Env, lease.Backend.Name
	check, err := inSandbox(ctx, env, "command -v python3 >/dev/null 2>&1 && echo OK", 15*time.Second, nil)
	if err != nil {
		return r.remoteFailure(err, start, 0)
	}
	if !strings.Contains(check.Output, "OK") {
		return failed(fmt.Sprintf("Python 3 is not available in the %s terminal environment. Install Python to use execute_code with remote backends.",
			backend), 0, 0, "")
	}
	res, err := r.remoteCell(ctx, call, lease, code, c, start)
	if err != nil {
		log.Warn().Err(err).Msg("remote session-kernel path failed, falling back to per-call")
	}
	if res != nil {
		return tools.JSON(res)
	}
	log.Info().Msgf("remote session kernel unavailable on %s, using per-call path", backend)
	return r.script(ctx, call, lease, code, c, start)
}

func (r *registrant) remoteFailure(err error, start time.Time, calls int) string {
	seconds := rounded(time.Since(start).Seconds())
	log.Error().Msgf("execute_code remote failed after %gs with %d tool calls: %v", seconds, calls, err)
	return failed(err.Error(), calls, seconds, "")
}

// script runs code as a standalone script inside the sandbox and cleans up afterward.
func (r *registrant) script(ctx context.Context, call *tools.Call, lease *terminal.Lease, code string, c cellRun, start time.Time) string {
	env, backend := lease.Env, lease.Backend.Name
	dir := sandboxTemp(env) + "/icebath_exec_" + strs.Random(6)
	b := newBudget(c.set, c.maxCalls)
	a := &authority{ctx: ctx, call: call, reads: &reads{}}
	a.active.Store(true)
	var res *terminal.Result
	err := func() error {
		stop := make(chan struct{})
		var done chan struct{}
		defer func() {
			close(stop)
			a.active.Store(false)
			if done != nil {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
			}
			if _, err := inSandbox(context.Background(), env, "rm -rf "+strs.Quote(dir), 15*time.Second, nil); err != nil {
				log.Debug().Msg("Failed to clean up remote sandbox " + dir)
			}
		}()
		if _, err := checked(ctx, env, private(dir, dir+"/rpc"), "remote sandbox setup", 10*time.Second, nil); err != nil {
			return err
		}
		secret := strs.Token(32)
		if err := ship(ctx, env, dir+"/icebath_tools.py", module(c.set, true), false); err != nil {
			return err
		}
		if err := ship(ctx, env, dir+"/script.py", code, false); err != nil {
			return err
		}
		done = make(chan struct{})
		go func() {
			defer close(done)
			poll(ctx, env, dir+"/rpc", secret, b, stop, func(_ context.Context, name string, args json.RawMessage) string {
				return a.dispatch(r, name, args)
			})
		}()
		launch, err := shipLaunch(ctx, call, env, dir, "sandbox.env", "exec python3 script.py", dir+"/rpc", secret)
		if err != nil {
			return err
		}
		log.Info().Msgf("Executing code on %s backend (task %s)...", backend, strs.Head(call.SessionID, 8))
		res, err = inSandbox(ctx, env, launch, time.Duration(math.Ceil(c.timeout.Seconds()))*time.Second, nil)
		return err
	}()
	if err != nil {
		return r.remoteFailure(err, start, b.count())
	}
	a.reads.onto(call)
	cfg := call.Env.Config
	status := "success"
	switch {
	case res.TimedOut || res.Code == 124:
		status = "timeout"
	case res.Interrupted || res.Code == 130 || ctx.Err() != nil:
		status = "interrupted"
	}
	out := &result{Status: status, ExitCode: res.Code, ToolCallsMade: b.count(), ToolErrors: b.failures(0)}
	out.Output, out.stdout = r.truncate(ctx, cfg, call.Env, clean(cfg, res.Output))
	out.Duration = rounded(time.Since(start).Seconds())
	switch {
	case status == "timeout":
		message := fmt.Sprintf("Script timed out after %ss and was killed.", seconds(c.timeout))
		out.Error, out.Output = message, timedOut(out.Output, message)
		log.Warn().
			Msgf("execute_code (remote) timed out after %gs (limit %ss) with %d tool calls", out.Duration, seconds(c.timeout), b.count())
	case status == "interrupted":
		out.Output = interrupted(ctx, out.Output)
	case res.Code != 0:
		out.Status, out.Error = "error", fmt.Sprintf("Script exited with code %d", res.Code)
	}
	return tools.JSON(out)
}
