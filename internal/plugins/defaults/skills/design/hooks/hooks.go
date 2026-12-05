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

// How long each check may take, as the hooks of Impeccable and Hallmark give them
const (
	editLimit = 5 * time.Second
	stopLimit = 30 * time.Second
	lintLimit = 10 * time.Second
)

// The edit-time checks of the design packs: Impeccable's on each file the agent writes and before a reply ends, Hallmark's lint on each
// file it writes where its lint is on, their findings handed to the agent with the write's result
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
						log.Warn().Str("point", point).Interface("panic", fault).Msg("The checks of the design skills could not run")
						result, err = nil, nil
					}
				}()
				return run(ctx, event), nil
			}}
	}
	// What a session's edits ran is forgotten as it ends, also once both packs were switched off while it ran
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

// Context bounded below the time the hooks host gives a callback, so a check that runs long is cut short before the callback is
func bounded(ctx context.Context, cfg *config.Config) (context.Context, context.CancelFunc) {
	if limit := cfg.GetDuration(hooksconfig.CallbackTimeout); limit > 2*time.Second {
		return context.WithTimeout(ctx, limit-time.Second)
	}
	return context.WithCancel(ctx)
}

// Files a call that went well wrote and that are still there, as its tool says of itself and its result says it landed, made whole against
// the folder the session works in. And the name Claude Code's hooks give such a tool, Write for one that writes whole files and Edit for one
// that changes them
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

// After a write that went well: Impeccable's findings on each file it wrote and Hallmark's lint failures, each under its pack's name in the
// result when that is an object of JSON, otherwise after it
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

// What Claude Code's hook of an edit is told of the write of one file
func editEvent(o hooks.Outcome, cwd, tool, path string) *jsonx.Object {
	event := jsonx.NewObject("hook_event_name", "PostToolUse", "cwd", cwd, "tool_name", tool, "tool_input", jsonx.NewObject("file_path", path))
	if o.Session != "" {
		event.Set("session_id", o.Session)
	}
	return event
}

// Impeccable's findings on one file, empty for none or when its check could not run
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
		log.Debug().Err(err).Str("path", path).Msg("design skills: Impeccable's check of an edit failed")
		return ""
	}
	text := extra(answer)
	p.packs.Count(packs.ImpeccableEdit, outcome(text != ""))
	return text
}

// Hallmark's lint failures of one file, empty for none or when the lint could not run. Never installs Node, which the lint's install does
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
		log.Debug().Err(err).Str("path", path).Msg("design skills: Hallmark's lint did not run")
		return ""
	}
	answer, err := run(ctx, cmd, workdir(cwd, path), editEvent(o, cwd, tool, path))
	if err != nil {
		p.packs.Count(packs.HallmarkLint, packs.Failed)
		log.Debug().Err(err).Str("path", path).Msg("design skills: Hallmark's lint failed")
		return ""
	}
	text := extra(answer)
	p.packs.Count(packs.HallmarkLint, outcome(text != ""))
	return text
}

// Before a reply ends: Impeccable's deep pass over what the session changed, its findings keeping the turn going until they are dealt with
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
		log.Debug().Err(err).Msg("design skills: Impeccable's check before a reply ends failed")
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

// Counts a check that could not start as failed, unless the engine is not on this computer yet, which is no failure: the checks wait for it
func missing(err error, check string, p *packs.Packs) {
	var absent *engine.Error
	if errors.As(err, &absent) {
		return
	}
	p.Count(check, packs.Failed)
	log.Debug().Err(err).Str("check", check).Msg("design skills: a check of Impeccable did not start")
}

func outcome(found bool) string {
	if found {
		return packs.Found
	}
	return packs.Clean
}

// Folder a check runs in: the session's, otherwise that of the file
func workdir(cwd, path string) string {
	if cwd != "" {
		return cwd
	}
	return filepath.Dir(path)
}

// Runs a hook program in the folder with the event as JSON on its input, the answer it prints as an object of JSON. nil when it prints
// nothing. Its exit code is its own to give, as Claude Code's hooks take it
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

// The additionalContext of the answer of a Claude Code hook, empty when it has none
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

// The result with the findings under the key when it is an object of JSON, otherwise after it past a blank line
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
