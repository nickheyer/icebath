package hooks

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/engine"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Timeouts matching Impeccable and Hallmark hook limits.
const (
	editLimit = 5 * time.Second
	stopLimit = 30 * time.Second
	lintLimit = 10 * time.Second
)

// points registers edit-time and pre-verify hooks for Impeccable and Hallmark, attaching findings to tool results.
type points struct {
	packs *packs.Packs
	tools *tools.Registry
}

func Register(registry *hooks.Registry, p *packs.Packs, catalog *tools.Registry) {
	registry.Register(&points{packs: p, tools: catalog})
}

func (p *points) Hooks(cfg *config.Config) []hooks.Hook {
	impeccable := packs.On(cfg, packs.Impeccable) && !packs.HooksOff(cfg)
	hallmark := packs.On(cfg, packs.Hallmark)
	on := func(point string, run func(ctx context.Context, event hooks.Event) *hooks.Result) hooks.Hook {
		return hooks.Hook{Point: point, Name: "design_skills[" + point + "]", Owner: "design-skills",
			Run: func(ctx context.Context, event hooks.Event) (result *hooks.Result, err error) {
				defer func() {
					if fault := recover(); fault != nil {
						log.Warn().Str("point", point).Interface("panic", fault).Msg("design skills hook panicked")
						result, err = nil, nil
					}
				}()
				return run(ctx, event), nil
			}}
	}
	// Clear per-session launcher tracking when a session finishes.
	out := []hooks.Hook{on(hooks.SessionFinalize, func(_ context.Context, event hooks.Event) *hooks.Result {
		if e, ok := event.(hooks.Finalized); ok {
			p.packs.Forget(e.Session)
		}
		return nil
	})}
	if !impeccable && !hallmark {
		return out
	}
	out = append(out, on(hooks.TransformToolResult, func(ctx context.Context, event hooks.Event) *hooks.Result {
		if e, ok := event.(hooks.ToolResult); ok {
			return p.written(ctx, cfg, e.Outcome, impeccable, hallmark)
		}
		return nil
	}))
	if impeccable {
		out = append(out, on(hooks.PreVerify, func(ctx context.Context, event hooks.Event) *hooks.Result {
			if e, ok := event.(hooks.Verify); ok {
				return p.stop(ctx, cfg, e)
			}
			return nil
		}))
	}
	return out
}

// bounded creates a context bounded just below the hook callback timeout.
func bounded(ctx context.Context, cfg *config.Config) (context.Context, context.CancelFunc) {
	if limit := cfg.GetDuration(hooksconfig.CallbackTimeout); limit > 2*time.Second {
		return context.WithTimeout(ctx, limit-time.Second)
	}
	return context.WithCancel(ctx)
}

// landed resolves existing files written by a successful tool call and maps the tool icon to Claude Code's Write or Edit hook name.
func (p *points) landed(cfg *config.Config, o hooks.Outcome, cwd string) ([]string, string) {
	if o.Status != "" && o.Status != "ok" {
		return nil, ""
	}
	def, ok := p.tools.Def(o.Tool)
	if !ok || def.Effect == tools.ReadOnly || def.Paths == nil {
		return nil, ""
	}
	name := "Edit"
	if def.Icon == tools.IconWrite {
		name = "Write"
	}
	var out []string
	for _, path := range tools.Landed(def, &tools.Call{Name: o.Tool, Args: o.Args, Env: &tools.Env{Cwd: cwd, Config: cfg}}, o.Result) {
		if !filepath.IsAbs(path) {
			if cwd == "" {
				continue
			}
			path = filepath.Join(cwd, path)
		}
		if path = filepath.Clean(path); fsx.IsFile(path) && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out, name
}

// written runs Impeccable and Hallmark checks on written files and attaches any findings to the tool result.
func (p *points) written(ctx context.Context, cfg *config.Config, o hooks.Outcome, impeccable, hallmark bool) *hooks.Result {
	cwd := hooks.TurnOf(ctx).Cwd
	paths, tool := p.landed(cfg, o, cwd)
	if len(paths) == 0 {
		return nil
	}
	hallmark = hallmark && packs.LintOn(cfg, cwd)
	if !impeccable && !hallmark {
		return nil
	}
	ctx, cancel := bounded(ctx, cfg)
	defer cancel()
	result := o.Result
	changed := false
	if impeccable {
		var found []string
		for _, path := range paths {
			if text := p.edit(ctx, cfg, o, cwd, tool, path); text != "" {
				found = append(found, text)
			}
		}
		if len(found) > 0 {
			result, changed = findings(result, packs.Impeccable, strings.Join(found, "\n\n")), true
		}
	}
	if hallmark {
		var found []string
		for _, path := range paths {
			if text := p.lint(ctx, cfg, o, cwd, tool, path); text != "" {
				found = append(found, text)
			}
		}
		if len(found) > 0 {
			result, changed = findings(result, packs.Hallmark, strings.Join(found, "\n\n")), true
		}
	}
	if !changed {
		return nil
	}
	return &hooks.Result{Replace: &result}
}

// editEvent builds a Claude Code PostToolUse payload for a written file.
func editEvent(o hooks.Outcome, cwd, tool, path string) *jsonx.Object {
	event := jsonx.NewObject("hook_event_name", "PostToolUse", "cwd", cwd, "tool_name", tool, "tool_input", jsonx.NewObject("file_path", path))
	if o.Session != "" {
		event.Set("session_id", o.Session)
	}
	return event
}

// edit runs Impeccable's edit hook on path and returns any additionalContext.
func (p *points) edit(ctx context.Context, cfg *config.Config, o hooks.Outcome, cwd, tool, path string) string {
	launcher, ours := p.packs.Launcher(cfg, filepath.Dir(path))
	if launcher == "" {
		return ""
	}
	p.packs.Remember(o.Session, launcher, ours)
	ctx, cancel := context.WithTimeout(ctx, editLimit)
	defer cancel()
	cmd, err := p.packs.Check(ctx, cfg, launcher, ours)
	if err != nil {
		missing(err, packs.ImpeccableEdit, p.packs)
		return ""
	}
	answer, err := run(ctx, cmd, workdir(cwd, path), editEvent(o, cwd, tool, path))
	if err != nil {
		p.packs.Count(packs.ImpeccableEdit, packs.Failed)
		log.Debug().Err(err).Str("path", path).Msg("design skills: Impeccable edit check failed")
		return ""
	}
	text := extra(answer)
	p.packs.Count(packs.ImpeccableEdit, outcome(text != ""))
	return text
}

// lint runs Hallmark's lint hook on path without auto-installing Node.
func (p *points) lint(ctx context.Context, cfg *config.Config, o hooks.Outcome, cwd, tool, path string) string {
	if _, ok := p.packs.Node(); !ok {
		p.packs.Count(packs.HallmarkLint, packs.Failed)
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, lintLimit)
	defer cancel()
	cmd, err := p.packs.Hallmark(ctx, cfg, false, "lint-hook")
	if err != nil {
		p.packs.Count(packs.HallmarkLint, packs.Failed)
		log.Debug().Err(err).Str("path", path).Msg("design skills: Hallmark lint did not run")
		return ""
	}
	answer, err := run(ctx, cmd, workdir(cwd, path), editEvent(o, cwd, tool, path))
	if err != nil {
		p.packs.Count(packs.HallmarkLint, packs.Failed)
		log.Debug().Err(err).Str("path", path).Msg("design skills: Hallmark lint failed")
		return ""
	}
	text := extra(answer)
	p.packs.Count(packs.HallmarkLint, outcome(text != ""))
	return text
}

// stop runs Impeccable's pre-verify Stop hook on session changes.
func (p *points) stop(ctx context.Context, cfg *config.Config, v hooks.Verify) *hooks.Result {
	cwd := hooks.TurnOf(ctx).Cwd
	launcher, ours := p.packs.Remembered(v.Session)
	if launcher == "" {
		launcher, ours = p.packs.Launcher(cfg, cwd)
	}
	if launcher == "" {
		return nil
	}
	ctx, cancel := bounded(ctx, cfg)
	defer cancel()
	ctx, stopCancel := context.WithTimeout(ctx, stopLimit)
	defer stopCancel()
	cmd, err := p.packs.Check(ctx, cfg, launcher, ours)
	if err != nil {
		missing(err, packs.ImpeccableStop, p.packs)
		return nil
	}
	event := jsonx.NewObject("hook_event_name", "Stop", "cwd", cwd, "stop_hook_active", v.Attempt > 0)
	if v.Session != "" {
		event.Set("session_id", v.Session)
	}
	answer, err := run(ctx, cmd, cwd, event)
	if err != nil {
		p.packs.Count(packs.ImpeccableStop, packs.Failed)
		log.Debug().Err(err).Msg("design skills: Impeccable stop check failed")
		return nil
	}
	if answer == nil || answer.Len() == 0 {
		p.packs.Count(packs.ImpeccableStop, packs.Clean)
		return nil
	}
	if reason := jsonx.Text(answer.Value("reason")); jsonx.Text(answer.Value("decision")) == "block" && reason != "" {
		p.packs.Count(packs.ImpeccableStop, packs.Held)
		return &hooks.Result{Action: hooks.Block, Message: reason}
	}
	if text := extra(answer); text != "" {
		p.packs.Count(packs.ImpeccableStop, packs.Held)
		return &hooks.Result{Action: hooks.Continue, Message: text}
	}
	p.packs.Count(packs.ImpeccableStop, packs.Clean)
	return nil
}

// missing records a check failure unless the engine is simply not installed.
func missing(err error, check string, p *packs.Packs) {
	var absent *engine.Error
	if errors.As(err, &absent) {
		return
	}
	p.Count(check, packs.Failed)
	log.Debug().Err(err).Str("check", check).Msg("design skills: Impeccable check failed to start")
}

func outcome(found bool) string {
	if found {
		return packs.Found
	}
	return packs.Clean
}

// workdir returns cwd if non-empty, or the file's parent folder.
func workdir(cwd, path string) string {
	if cwd != "" {
		return cwd
	}
	return filepath.Dir(path)
}

// run executes a hook command with event JSON on stdin and parses its stdout JSON.
func run(ctx context.Context, cmd *exec.Cmd, dir string, event *jsonx.Object) (*jsonx.Object, error) {
	data, err := jsonx.Encode(event)
	if err != nil {
		return nil, err
	}
	var stdout bytes.Buffer
	cmd.Dir = dir
	cmd.Env = append(cmd.Env, "IMPECCABLE_HOOK_HARNESS=icebath")
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = &stdout
	cmd.Stderr = nil
	failed := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var exit *exec.ExitError
	if failed != nil && !errors.As(failed, &exit) {
		return nil, failed
	}
	out := bytes.TrimSpace(stdout.Bytes())
	if len(out) == 0 {
		return nil, nil
	}
	value, err := jsonx.Decode(out)
	if err != nil {
		return nil, err
	}
	answer, _ := value.(*jsonx.Object)
	return answer, nil
}

// extra extracts hookSpecificOutput.additionalContext from a hook response.
func extra(answer *jsonx.Object) string {
	if answer == nil {
		return ""
	}
	specific, ok := answer.Value("hookSpecificOutput").(*jsonx.Object)
	if !ok {
		return ""
	}
	text, _ := specific.Value("additionalContext").(string)
	return strings.TrimSpace(text)
}

// findings injects text under key when result is a JSON object, or appends it after a blank line.
func findings(result, key, text string) string {
	if value, err := jsonx.Decode([]byte(result)); err == nil {
		if object, ok := value.(*jsonx.Object); ok {
			object.Set(key, text)
			if out, err := jsonx.Encode(object); err == nil {
				return string(out)
			}
		}
	}
	return result + "\n\n" + text
}
