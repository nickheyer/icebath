package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// guardFloor is the minimum timeout allocated to pre-execution guards.
const guardFloor = 30 * time.Second

// scriptBytes caps the script size read through the backend for lifecycle checks.
const scriptBytes = 1024 * 1024

// guard runs pre-execution checks (lifecycle, workdir, self-repo, locked skills) and returns a refusal JSON string or "".
func (r *registrant) guard(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string, timeout time.Duration) string {
	limit := max(timeout, guardFloor)
	// The checks stop with the deadline: a script read through the backend is cancelled rather than left running after the refusal.
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	done := make(chan string, 1)
	go func() { done <- r.guards(ctx, call, lease, req, command) }()
	select {
	case refusal := <-done:
		return refusal
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return failure("The call was cancelled before its pre-execution checks finished, so the command was not run.", 130, "cancelled")
		}
		log.Warn().Msgf("[deadline] %q timed out after %.1fs, checks cancelled", "terminal.pre-exec-guard", limit.Seconds())
		return failure(fmt.Sprintf("Terminal pre-execution guard did not finish within %ds (process-identity probe wedged), so the command was "+
			"not run. Retry the call.", int(limit.Seconds())), -1, "error")
	}
}

func (r *registrant) guards(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string) string {
	cfg := call.Env.Config
	cwd := lease.Folder(req.workdir)
	// Only a command on this computer shares this process's process table, so only there does a kill of the server's own pid name it.
	local := !lease.Backend.Remote && !lease.Backend.Container
	// A hosted command runs in the agent's remote sandbox, which cannot reach this server, and the scan would read scripts it names.
	if _, hosted := terminal.Hosted(cfg); !hosted {
		if refusal := r.approvals.LifecycleIn(cfg, command, cwd, local, script(ctx, lease, cwd, local)); refusal != "" {
			return failure(refusal, 1, "error")
		}
	}
	if req.workdir != "" {
		if refusal := validateWorkdir(req.workdir); refusal != "" {
			log.Warn().Str("workdir", strs.Head(req.workdir, 200)).Str("command", strs.Head(command, 200)).Msg("Blocked dangerous workdir")
			return failure(refusal, -1, "blocked")
		}
		if refusal := missingWorkdir(lease, req.workdir); refusal != "" {
			return failure(refusal, 126, "error")
		}
	}
	exposed := local || !lease.Backend.Isolated || lease.Backend.Exposed != nil && lease.Backend.Exposed(cfg)
	if !exposed {
		return ""
	}
	hostCwd := cwd
	commands := []string{command}
	if !local {
		hostCwd = lease.HostPath(cwd)
		if translated := lease.HostCommand(command); translated != command {
			commands = append(commands, translated)
		}
	}
	scope := r.skills.Scope(cfg, call.Env.Cwd)
	for _, candidate := range commands {
		if refusal := detect.SelfRepo(cfg, r.host, call.SessionID, candidate, hostCwd); refusal != "" {
			log.Warn().Str("command", strs.Head(command, 200)).Msg("Blocked self-repo git mutation")
			return failure(refusal, 1, "blocked")
		}
		if refusal := approvals.SkillLock(scope, candidate, hostCwd); refusal != "" {
			log.Warn().Str("command", strs.Head(command, 200)).Msg("Blocked write to a locked skill")
			return failure("Blocked: "+refusal, 1, "blocked")
		}
	}
	return ""
}

// missingWorkdir refuses a working folder the model named that cannot be entered on this computer. It is never swapped for a parent,
// because a typo would then run a command like `rm -f ./*` one level up; only a folder the session inherited falls back. Sandboxes refuse
// it themselves when their command starts.
func missingWorkdir(lease *terminal.Lease, workdir string) string {
	checker, ok := lease.Env.(interface {
		Enterable(cwd string) (string, bool, bool)
	})
	if !ok {
		return ""
	}
	if _, moved, checked := checker.Enterable(workdir); !checked || !moved {
		return ""
	}
	return "workdir " + workdir + " does not exist or is not accessible, so the command did not run. Create it first or pass an existing " +
		"directory."
}

// script returns a reader of the scripts a command executes, for the lifecycle guard. A command on this computer reads the file directly;
// otherwise, or when the file is not a regular file here, the read goes through the backend, bounded at the source so an oversized file
// never crosses the connection (one byte over the budget is enough for the guard to fail closed). Binary content is no script, so it
// yields false.
func script(ctx context.Context, lease *terminal.Lease, cwd string, local bool) func(path string) (string, bool) {
	return func(path string) (string, bool) {
		if local {
			if text, ok, read := hostScript(cwd, path); read {
				return text, ok
			}
		}
		res, err := lease.Env.Execute(ctx, fmt.Sprintf("head -c %d < %s", scriptBytes+1, strs.Quote(path)), terminal.Exec{Cwd: cwd})
		if err != nil || res == nil || res.Code != 0 || strings.Contains(res.Output, "\x00") {
			return "", false
		}
		return res.Output, true
	}
}

// hostScript reads a script on this computer, relative paths resolved against cwd. read is false when path is not a regular file within
// the budget here, so the caller reads through the backend instead.
func hostScript(cwd, path string) (text string, ok, read bool) {
	file := fsx.ExpandHome(path)
	if !filepath.IsAbs(file) {
		file = filepath.Join(cwd, file)
	}
	f, info, err := sqlitex.OpenRegular(file)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	if info.Size() > scriptBytes {
		return "", false, false
	}
	data, err := io.ReadAll(io.LimitReader(f, scriptBytes+1))
	if err != nil || len(data) > scriptBytes {
		return "", false, false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", false, true
	}
	return strings.ToValidUTF8(string(data), "\ufffd"), true, true
}

// approve checks command approval policy and returns (refusalJSON, approvalNote). A bound backend such as the user's own computer is
// authorized on the client before the command reaches here, while operator deny rules still apply.
func (r *registrant) approve(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command, cwd string) (string, string) {
	if call.Env.Command == nil {
		return failure("Command not run: no approval system can check it in this session.", -1, "blocked"), ""
	}
	if lease.Backend.Bound {
		call.Prepared = nil
		floor := r.approvals.Preconfirmed(ctx, approvals.Context{Config: call.Env.Config}, command, cwd, true)
		if refusal := floor.Refusal; refusal != nil {
			return tools.JSON(result{ExitCode: ptr(-1), Error: &refusal.Message, Status: "blocked", UserSummary: refusal.Summary}), ""
		}
		return "", ""
	}
	isolated := lease.Backend.Isolated
	verdict, ok := r.prepared(ctx, call, preparedKey(command, req.workdir, isolated), command, cwd, isolated)
	if !ok {
		verdict = call.Env.Command(ctx, command, cwd, isolated)
	}
	if refusal := verdict.Refusal; refusal != nil {
		return tools.JSON(result{ExitCode: ptr(-1), Error: &refusal.Message, Status: "blocked", UserSummary: refusal.Summary}), ""
	}
	// Ignore user messages that arrived while waiting for approval so the approved command still runs.
	if verdict.User && call.Env.Yield != nil {
		call.Env.Yield()
	}
	return "", verdict.Note
}

// preparedKey builds the cache key for a pre-approved command without cwd, which is re-checked at execution.
func preparedKey(command, workdir string, isolated bool) string {
	return command + "\x00" + workdir + "\x00" + strconv.FormatBool(isolated)
}

// floorOutcomes lists refusal outcomes that must always be re-evaluated in the actual execution directory.
var floorOutcomes = []string{"hardline", "user_deny"}

// prepare pre-evaluates command approval before execution without running commands or mutating state.
func (r *registrant) prepare(ctx context.Context, call *tools.Call) (tools.Prepared, bool) {
	env := call.Env
	if env == nil || env.Config == nil || env.Command == nil {
		return tools.Prepared{}, false
	}
	args := call.Args
	if args == nil && json.Unmarshal([]byte(cmp.Or(call.RawArgs, "{}")), &args) != nil {
		return tools.Prepared{}, false
	}
	if raw := args[prompt.DeviceArgument]; raw != nil {
		device, ok := raw.(string)
		if !ok || device != "" && device != prompt.DeviceAgent {
			return tools.Prepared{}, false
		}
	}
	req, refusal := parse(args)
	if refusal != "" || req.timeout != nil && *req.timeout <= 0 || req.workdir != "" && validateWorkdir(req.workdir) != "" {
		return tools.Prepared{}, false
	}
	cfg := env.Config
	command := req.command
	if !req.background {
		if stripped := trailingAmp(cfg, command); stripped != "" {
			command = stripped
		} else if foregroundGuidance(command) != "" {
			return tools.Prepared{}, false
		}
	}
	backend, err := r.host.Configured(cfg)
	if err != nil {
		return tools.Prepared{}, false
	}
	verdict := env.Command(ctx, command, r.startsIn(cfg, call.SessionID, env.Cwd, req.workdir), backend.Isolated)
	if ctx.Err() != nil {
		return tools.Prepared{}, false
	}
	return tools.Prepared{Key: preparedKey(command, req.workdir, backend.Isolated), Verdict: verdict}, true
}

// startsIn resolves the initial working directory for a command before a backend lease is acquired.
func (r *registrant) startsIn(cfg *config.Config, session, dir, workdir string) string {
	folder := cmp.Or(r.host.Folder(cfg, session), dir)
	switch {
	case workdir == "":
		return folder
	case folder == "" || strings.HasPrefix(workdir, "/") || strings.HasPrefix(workdir, "~") || filepath.IsAbs(workdir):
		return workdir
	}
	return filepath.Join(folder, workdir)
}

// prepared consumes a cached pre-approval if still valid under current policy and hardline checks.
func (r *registrant) prepared(ctx context.Context, call *tools.Call, key, command, cwd string, isolated bool) (tools.Verdict, bool) {
	p := call.Prepared
	call.Prepared = nil
	if p == nil || p.Key != key {
		return tools.Verdict{}, false
	}
	v, cfg := p.Verdict, call.Env.Config
	switch {
	case v.Refusal != nil:
		if slices.Contains(floorOutcomes, v.Refusal.Outcome) {
			return tools.Verdict{}, false
		}
		return v, true
	case v.User:
	case v.Smart && r.approvals.EffectiveMode(cfg, call.SessionID) == approvalsconfig.Smart:
	default:
		return tools.Verdict{}, false
	}
	floor := r.approvals.Preconfirmed(ctx, approvals.Context{Config: cfg}, command, cwd, isolated)
	switch refusal := floor.Refusal; {
	case refusal == nil:
		return v, true
	case slices.Contains(floorOutcomes, refusal.Outcome):
		return floor, true
	case v.User:
		// Commands too complex to scan completely still respect explicit user approval, not smart approval.
		return v, true
	}
	return tools.Verdict{}, false
}
