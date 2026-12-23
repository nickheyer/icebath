package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	lex "github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// guardFloor is the minimum timeout allocated to pre-execution guards.
const guardFloor = 30 * time.Second

// scriptBytes caps the script size read through the backend for lifecycle checks.
const scriptBytes = approvals.ScriptBytes

// guard runs pre-execution checks (lifecycle, workdir, self-repo, locked skills) and returns a refusal JSON string or "". carried is the
// shell state text the command starts in (see carried), which every check reads as set before the line.
func (r *registrant) guard(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string, timeout time.Duration,
	carried string) string {
	limit := max(timeout, guardFloor)
	// The checks stop with the deadline: a script read through the backend is cancelled rather than left running after the refusal.
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	done := make(chan string, 1)
	go func() { done <- r.guards(ctx, call, lease, req, command, lex.ReadCarried(carried)) }()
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

func (r *registrant) guards(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string,
	carried *lex.Carried) string {
	cfg := call.Env.Config
	cwd := lease.Folder(req.workdir)
	// Only a command on this computer shares this process's process table, so only there does a kill of the server's own pid name it.
	local := !lease.Backend.Remote && !lease.Backend.Container
	// A hosted command runs in the agent's remote sandbox, which cannot reach this server, and the scan would read scripts it names.
	if _, hosted := terminal.Hosted(cfg); !hosted {
		if refusal := r.approvals.LifecycleIn(cfg, command, cwd, local, script(ctx, lease, cwd, local), carried); refusal != "" {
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
	// An isolated sandbox without exposed mounts cannot reach host files directly. Changes return only through file sync-back, which
	// leaves locked skills and skills records untouched on the host.
	box, local, exposed := sandboxExposure(cfg, lease)
	if !exposed {
		return ""
	}
	scope := r.skills.Scope(cfg, call.Env.Cwd)
	read := lockScript(ctx, lease, box, cwd, local)
	if refusal := detect.SelfRepoIn(cfg, r.host, box, call.SessionID, command, cwd, carried); refusal != "" {
		log.Warn().Str("command", strs.Head(command, 200)).Msg("Blocked self-repo git mutation")
		return failure(refusal, 1, "blocked")
	}
	if refusal := approvals.SkillLockIn(scope, box, command, cwd, carried, read); refusal != "" {
		log.Warn().Str("command", strs.Head(command, 200)).Msg("Blocked write to a locked skill")
		return failure("Blocked: "+refusal, 1, "blocked")
	}
	return ""
}

// sandboxExposure reports whether lease runs directly on the host, whether host-file guards apply, and the active sandbox mount map
// (nil for local host execution).
func sandboxExposure(cfg *config.Config, lease *terminal.Lease) (box *terminal.Exposure, local, exposed bool) {
	local = !lease.Backend.Remote && !lease.Backend.Container
	exposed = local || !lease.Backend.Isolated || lease.Backend.Exposed != nil && lease.Backend.Exposed(cfg)
	if !local && exposed {
		box = lease.Exposure()
	}
	return box, local, exposed
}

// typedLock returns a skill-lock checker for input typed into a background process in session, or nil when no skills are locked.
func (r *registrant) typedLock(ctx context.Context, cfg *config.Config, session, folder, cwd string, carried *lex.Carried) func(text string) string {
	scope := r.skills.Scope(cfg, folder)
	if !approvals.SkillLocked(scope) {
		return nil
	}
	return func(text string) string {
		if strings.TrimSpace(text) == "" {
			return ""
		}
		lease := r.host.Held(cfg, session, folder)
		if lease == nil {
			return approvals.SkillLock(scope, text, cwd, carried, func(path string) (string, bool) {
				script, ok, _ := approvals.ReadHostScript(cwd, path)
				return script, ok
			})
		}
		defer lease.Release()
		box, local, exposed := sandboxExposure(cfg, lease)
		if !exposed {
			return ""
		}
		read := lockScript(ctx, lease, box, cwd, local)
		return approvals.SkillLockIn(scope, box, text, cwd, carried, read)
	}
}

// exits forwards background command exits to the skill sealer so files modified after the tool call returned are restored.
type exits struct {
	seal *skills.Sealer
}

// Backends returns nil because exits only observes background command exits.
func (exits) Backends() []terminal.Backend { return nil }

// Exited re-verifies locked skills for the command's profile when the background command finishes.
func (e exits) Exited(cfg *config.Config, session, call string) {
	e.seal.Exited(cfg, session, call)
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

// script returns a bounded script reader for the lifecycle guard. Local regular files are read directly on the host, while remote or
// non-regular files are read through the backend (capped at scriptBytes+1 bytes without restoring carried shell state). Binary files
// return ok=false.
func script(ctx context.Context, lease *terminal.Lease, cwd string, local bool) func(path string) (string, bool) {
	return func(path string) (string, bool) {
		if local {
			if text, ok, read := approvals.ReadHostScript(cwd, path); read {
				return text, ok
			}
		}
		text, ok := "", false
		if reader, bare := lease.Env.(interface {
			Head(ctx context.Context, path, cwd string, limit int) (string, bool)
		}); bare {
			text, ok = reader.Head(ctx, path, cwd, scriptBytes+1)
		} else {
			res, err := lease.Env.Execute(ctx, fmt.Sprintf("head -c %d < %s", scriptBytes+1, strs.Quote(path)), terminal.Exec{Cwd: cwd})
			if err == nil && res != nil && res.Code == 0 {
				text, ok = res.Output, true
			}
		}
		if !ok || strings.Contains(text, "\x00") {
			return "", false
		}
		return text, true
	}
}

// carried loads the shell state text inherited by the command (exported variables, plus functions and aliases from a login snapshot) so
// guards and approval checks evaluate the exact pre-command state. Local background commands start in a fresh login shell and inherit no
// Local background commands start in a fresh login shell without carried state. If saved state exists but cannot be read completely,
// returns a refusal rather than checking blind.
func (r *registrant) carried(ctx context.Context, call *tools.Call, lease *terminal.Lease, background bool) (string, string) {
	if _, local := lease.Env.(terminal.Spawner); local && background {
		return "", ""
	}
	text, err := terminal.Carried(ctx, lease.Env, call.SessionID)
	if err != nil {
		return "", failure("The command did not run because "+err.Error()+", and security checks must inspect shell variables and functions "+
			"carried over from earlier commands. Try again, or start a new session if this keeps happening.", -1, "blocked")
	}
	return text, ""
}

// Maximum number of re-check rounds if carried shell state changes while guards or approval prompts run.
const resettles = 3

// settle re-reads carried shell state right before execution. If it changed while approvals or sudo prompts waited (for example when a
// background command exited and updated exports), guards and approval checks re-run against the updated state. Returns the final state,
// any new approval note, and a refusal if blocked.
func (r *registrant) settle(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command string, timeout time.Duration,
	background bool, carried string) (string, string, string) {
	note := ""
	for round := 0; ; round++ {
		now, refusal := r.carried(ctx, call, lease, background)
		switch {
		case refusal != "" || now == carried:
			return now, note, refusal
		case round == resettles:
			return now, note, failure("The command did not run because shell variables and functions from earlier commands kept changing during "+
				"checks. Wait for background commands to finish, then try again.", -1, "blocked")
		}
		carried = now
		if refusal := r.guard(ctx, call, lease, req, command, timeout, carried); refusal != "" {
			return carried, note, refusal
		}
		if refusal, note = r.approve(ctx, call, lease, req, command, lease.Folder(req.workdir), carried); refusal != "" {
			return carried, note, refusal
		}
	}
}

// lockScript returns a script reader for the skill lock. Local paths and mounted host paths (mapped via box after resolving symlinks)
// are read directly as regular files on the host so pipes or devices never block, while unmounted sandbox paths read via the backend.
func lockScript(ctx context.Context, lease *terminal.Lease, box *terminal.Exposure, cwd string, local bool) func(path string) (string, bool) {
	sandbox := script(ctx, lease, cwd, false)
	return func(path string) (string, bool) {
		if local {
			text, ok, _ := approvals.ReadHostScript(cwd, path)
			return text, ok
		}
		if box != nil {
			if host := box.Host(box.Resolved(path)); host != "" {
				text, ok, _ := approvals.ReadHostScript("", host)
				return text, ok
			}
		}
		return sandbox(path)
	}
}

// approve checks command approval policy and returns (refusalJSON, approvalNote). A bound backend such as the user's own computer is
// authorized on the client before the command reaches here, while operator deny rules still apply. carried is the shell state text the
// command starts in (see carried), which every rule reads as set before the line.
func (r *registrant) approve(ctx context.Context, call *tools.Call, lease *terminal.Lease, req request, command, cwd, carried string) (string,
	string) {
	if call.Env.Command == nil {
		return failure("Command not run: no approval system can check it in this session.", -1, "blocked"), ""
	}
	if lease.Backend.Bound {
		call.Prepared = nil
		floor := r.approvals.Preconfirmed(ctx, approvals.Context{Config: call.Env.Config, Carried: lex.ReadCarried(carried)}, command, cwd, true)
		if refusal := floor.Refusal; refusal != nil {
			return tools.JSON(result{ExitCode: ptr(-1), Error: &refusal.Message, Status: "blocked", UserSummary: refusal.Summary}), ""
		}
		return "", ""
	}
	isolated := lease.Backend.Isolated
	verdict, ok := r.prepared(ctx, call, preparedKey(command, req.workdir, isolated), command, cwd, isolated, lex.ReadCarried(carried))
	if !ok {
		verdict = call.Env.Command(ctx, command, cwd, isolated, carried)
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

// prepare pre-evaluates command approval before execution without running commands or mutating state. Because no backend lease is held
// yet, it evaluates the command in a fresh shell and prepared re-verifies against carried shell state before reusing the verdict.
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
	verdict := env.Command(ctx, command, r.startsIn(cfg, call.SessionID, env.Cwd, req.workdir), backend.Isolated, "")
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

// prepared consumes a cached pre-approval if still valid under current policy, floor rules, and carried shell state. Because the cached
// verdict was computed in a fresh shell, it is only reused if carried state does not raise new approval findings and floor rules still pass.
func (r *registrant) prepared(ctx context.Context, call *tools.Call, key, command, cwd string, isolated bool, carried *lex.Carried) (tools.Verdict,
	bool) {
	p := call.Prepared
	call.Prepared = nil
	if p == nil || p.Key != key {
		return tools.Verdict{}, false
	}
	v, cfg := p.Verdict, call.Env.Config
	mode := ""
	if call.Env != nil && call.Env.Mode != nil {
		mode = call.Env.Mode()
	} else {
		mode = r.approvals.EffectiveMode(cfg, call.SessionID)
	}
	switch {
	case v.Refusal != nil:
		if slices.Contains(floorOutcomes, v.Refusal.Outcome) {
			return tools.Verdict{}, false
		}
		return v, true
	case !isolated && !r.approvals.Covered(cfg, command, carried):
		return tools.Verdict{}, false
	case v.User:
	case v.Smart && mode == approvalsconfig.Smart:
	default:
		return tools.Verdict{}, false
	}
	floor := r.approvals.Preconfirmed(ctx, approvals.Context{Config: cfg, Carried: carried}, command, cwd, isolated)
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
