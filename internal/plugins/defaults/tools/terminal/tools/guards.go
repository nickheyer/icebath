package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// guardFloor is the minimum timeout allocated to pre-execution guards.
const guardFloor = 30 * time.Second

// scriptBytes caps the script size read through the backend for lifecycle checks.
const scriptBytes = 1024 * 1024

// guard runs pre-execution checks (lifecycle, workdir, self-repo, locked skills) and returns a refusal JSON string or "".
func (r *registrant) guard(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string, timeout time.Duration) string {
	limit := max(timeout, guardFloor)
	done := make(chan string, 1)
	go func() { done <- r.guards(ctx, call, lease, req, command) }()
	select {
	case refusal := <-done:
		return refusal
	case <-time.After(limit):
		log.Warn().Msgf("[deadline] %q timed out after %.1fs, worker abandoned", "terminal.pre-exec-guard", limit.Seconds())
		return failure(fmt.Sprintf("Terminal pre-execution guard did not finish within %ds (process-identity probe wedged), so the command was "+
			"not run. Retry the call.", int(limit.Seconds())), -1, "error")
	}
}

func (r *registrant) guards(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string) string {
	cfg := call.Env.Config
	cwd := lease.Folder(req.workdir)
	if refusal := r.approvals.Lifecycle(cfg, command, cwd, script(ctx, lease, cwd)); refusal != "" {
		return failure(refusal, 1, "error")
	}
	if req.workdir != "" {
		if refusal := validateWorkdir(req.workdir); refusal != "" {
			log.Warn().Str("workdir", strs.Head(req.workdir, 200)).Str("command", strs.Head(command, 200)).Msg("Blocked dangerous workdir")
			return failure(refusal, -1, "blocked")
		}
	}
	if lease.Backend.Remote || lease.Backend.Container {
		return ""
	}
	if refusal := detect.SelfRepo(cfg, r.host, call.SessionID, command, cwd); refusal != "" {
		log.Warn().Str("command", strs.Head(command, 200)).Msg("Blocked self-repo git mutation")
		return failure(refusal, 1, "blocked")
	}
	if refusal := approvals.SkillLock(r.skills.Scope(cfg, call.Env.Cwd), command, cwd); refusal != "" {
		log.Warn().Str("command", strs.Head(command, 200)).Msg("Blocked write to a locked skill")
		return failure("Blocked: "+refusal, 1, "blocked")
	}
	return ""
}

// script returns a reader that fetches script content via the backend, returning false on error or binary NUL bytes.
func script(ctx context.Context, lease *terminal.Lease, cwd string) func(path string) (string, bool) {
	return func(path string) (string, bool) {
		res, err := lease.Env.Execute(ctx, fmt.Sprintf("head -c %d < %s", scriptBytes+1, strs.Quote(path)), terminal.Exec{Cwd: cwd})
		if err != nil || res == nil || res.Code != 0 || strings.Contains(res.Output, "\x00") {
			return "", false
		}
		return res.Output, true
	}
}

// approve checks command approval policy and returns (refusalJSON, approvalNote).
func (r *registrant) approve(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command, cwd string) (string, string) {
	if call.Env.Command == nil {
		return failure("Command not run: no approval system can check it in this session.", -1, "blocked"), ""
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
	case v.Smart && approvals.Mode(cfg) == approvalsconfig.Smart:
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
