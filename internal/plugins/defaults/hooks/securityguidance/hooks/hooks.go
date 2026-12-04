package hooks

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long what a call's files held before it ran is kept for its end
const kept = time.Hour

// One call as its hook points name it: its session, and its id
type call struct{ session, id string }

// What a call's files held before it ran, by path: nil for one that was not there or could not be read
type before struct {
	taken time.Time
	files map[string]*string
	// The texts the call carries, by the path each is written to, for when the files can't be read after it
	texts map[string][]string
}

// Security guidance's callbacks on the hook points of tool calls that write files
type points struct {
	guidance *guidance.Guidance
	tools    *tools.Registry
	mu       sync.Mutex
	calls    map[call]before
}

func Register(registry *hooks.Registry, g *guidance.Guidance, catalog *tools.Registry) {
	registry.Register(&points{guidance: g, tools: catalog, calls: map[call]before{}})
}

func (p *points) Hooks(cfg *config.Config) []hooks.Hook {
	if !guidance.On(cfg) {
		return nil
	}
	on := func(point string, run func(ctx context.Context, event hooks.Event) *hooks.Result) hooks.Hook {
		return hooks.Hook{Point: point, Name: "security_guidance[" + point + "]", Owner: "security-guidance",
			Run: func(ctx context.Context, event hooks.Event) (result *hooks.Result, err error) {
				defer func() {
					if fault := recover(); fault != nil {
						log.Warn().Str("point", point).Interface("panic", fault).Msg("Security guidance could not look at a write")
						result, err = nil, nil
					}
				}()
				return run(ctx, event), nil
			}}
	}
	return []hooks.Hook{
		on(hooks.PreToolCall, func(ctx context.Context, event hooks.Event) *hooks.Result {
			if e, ok := event.(hooks.ToolCall); ok {
				return p.before(ctx, cfg, e.Call)
			}
			return nil
		}),
		on(hooks.TransformToolResult, func(_ context.Context, event hooks.Event) *hooks.Result {
			if e, ok := event.(hooks.ToolResult); ok {
				return p.after(cfg, e.Outcome)
			}
			return nil
		}),
		on(hooks.SessionFinalize, func(_ context.Context, event hooks.Event) *hooks.Result {
			if e, ok := event.(hooks.Finalized); ok {
				p.guidance.Forget(e.Session)
			}
			return nil
		}),
	}
}

// Whether the tool writes or edits files, as its definition says of itself, and the paths of this computer the call writes when it says
// which, made whole against the folder the session works in
func (p *points) writes(cfg *config.Config, c hooks.Call, cwd string) (bool, []string) {
	def, ok := p.tools.Def(c.Tool)
	if !ok || def.Effect == tools.ReadOnly {
		return false, nil
	}
	if def.Paths == nil {
		return def.Icon == tools.IconWrite || def.Icon == tools.IconEdit, nil
	}
	named, writes := def.Paths(&tools.Env{Cwd: cwd, Config: cfg}, c.Args)
	if !writes {
		return false, nil
	}
	var out []string
	for _, path := range named {
		if path = fsx.ExpandHome(strings.TrimSpace(path)); path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			if cwd == "" {
				continue
			}
			path = filepath.Join(cwd, path)
		}
		if path = filepath.Clean(path); !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return true, out
}

// What the file holds, nil when it is not there, can't be read or is larger than the guidance checks
func content(cfg *config.Config, path string) *string {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > int64(cfg.GetInt(securityguidanceconfig.MaxSize)) {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := string(data)
	return &text
}

// Texts the call carries by the path each is written to: in each object of its arguments, the strings of a key ending in path are the
// path, every other string is text written there, of a patch only its added lines. A call whose tool names its paths writes every text to
// each of them. A text a file already holds whole is what the call replaces, and is left out
func carried(args map[string]any, paths []string, files map[string]*string) map[string][]string {
	out := map[string][]string{}
	var walk func(value any)
	walk = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			path := ""
			keys := make([]string, 0, len(v))
			for key := range v {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if text, ok := v[key].(string); ok && strings.HasSuffix(strings.ToLower(key), "path") && path == "" {
					path = text
				}
			}
			for _, key := range keys {
				text, ok := v[key].(string)
				if !ok {
					walk(v[key])
					continue
				}
				if strings.HasSuffix(strings.ToLower(key), "path") || slices.Contains(paths, filepath.Clean(text)) {
					continue
				}
				targets := paths
				if len(targets) == 0 {
					targets = []string{path}
				}
				for _, target := range targets {
					if held := files[target]; held != nil && text != "" && strings.Contains(*held, text) {
						continue
					}
					out[target] = append(out[target], guidance.Added(text))
				}
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(args)
	return out
}

// Findings of the texts a call carries for each path, those the file held before it dropped, as they are not the call's
func (p *points) carriedFindings(cfg *config.Config, texts map[string][]string, files map[string]*string) map[string][]guidance.Finding {
	out := map[string][]guidance.Finding{}
	for path, list := range texts {
		held := map[string]bool{}
		if before := files[path]; before != nil {
			for _, f := range p.guidance.Scan(cfg, path, *before) {
				held[f.Name] = true
			}
		}
		for _, text := range list {
			for _, f := range p.guidance.Scan(cfg, path, text) {
				if !held[f.Name] && !slices.ContainsFunc(out[path], func(x guidance.Finding) bool { return x.Name == f.Name }) {
					out[path] = append(out[path], f)
				}
			}
		}
	}
	return out
}

// Before a write: what each file it writes holds now is kept for its end. In Refuse and Refuse once a write that brings a pattern in is
// refused with the guidance. Never fails the call by failing itself
func (p *points) before(ctx context.Context, cfg *config.Config, c hooks.Call) *hooks.Result {
	cwd := hooks.TurnOf(ctx).Cwd
	writer, paths := p.writes(cfg, c, cwd)
	if !writer {
		return nil
	}
	snap := before{taken: time.Now(), files: map[string]*string{}}
	for _, path := range paths {
		snap.files[path] = content(cfg, path)
	}
	snap.texts = carried(c.Args, paths, snap.files)
	p.mu.Lock()
	for key, old := range p.calls {
		if time.Since(old.taken) > kept {
			delete(p.calls, key)
		}
	}
	p.calls[call{session: c.Session, id: c.ID}] = snap
	p.mu.Unlock()
	mode := guidance.Mode(cfg)
	if mode == guidance.Warn {
		return nil
	}
	var refused []guidance.Finding
	for path, findings := range p.carriedFindings(cfg, snap.texts, snap.files) {
		if mode == guidance.First {
			findings = p.guidance.Fresh(c.Session, path, findings, false)
		}
		refused = append(refused, findings...)
	}
	if len(refused) == 0 {
		return nil
	}
	p.guidance.Count(refused, guidance.Refused)
	message := "security-guidance refused this write: " + guidance.Text(refused)
	if mode == guidance.First {
		message += "\n\nThis guidance is given once for each file and pattern in a session: once you weighed it, the same write goes through."
	} else {
		message += "\n\nTo let such writes through, choose Warn for Dangerous writes in the Security guidance settings, and unset " +
			"SECURITY_GUIDANCE_BLOCK."
	}
	return &hooks.Result{Action: hooks.Block, Message: message}
}

// After a write that went through, in Warn: the guidance on what it brought into each file, read from the file before and after it when
// this computer holds it, otherwise from the texts the call carried, each rule once per file in a session unless Warn every time is on
func (p *points) after(cfg *config.Config, o hooks.Outcome) *hooks.Result {
	key := call{session: o.Session, id: o.ID}
	p.mu.Lock()
	snap, ok := p.calls[key]
	delete(p.calls, key)
	p.mu.Unlock()
	if !ok || guidance.Mode(cfg) != guidance.Warn || o.Status != "ok" || tools.Failed(o.Result) {
		return nil
	}
	found := map[string][]guidance.Finding{}
	fallback := map[string][]string{}
	for path, was := range snap.files {
		now := content(cfg, path)
		if now == nil || was != nil && *was == *now {
			// The file can't be read here, or it reads as it did: the write went where this computer does not see it
			if texts, ok := snap.texts[path]; ok {
				fallback[path] = texts
			}
			continue
		}
		found[path] = p.guidance.Brought(cfg, path, strs.Deref(was), *now)
	}
	if len(snap.files) == 0 {
		fallback = snap.texts
	}
	for path, findings := range p.carriedFindings(cfg, fallback, snap.files) {
		found[path] = append(found[path], findings...)
	}
	repeat := cfg.GetBool(securityguidanceconfig.Repeat)
	var shown []guidance.Finding
	paths := make([]string, 0, len(found))
	for path := range found {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		for _, f := range p.guidance.Fresh(o.Session, path, found[path], repeat) {
			if !slices.ContainsFunc(shown, func(x guidance.Finding) bool { return x.Name == f.Name }) {
				shown = append(shown, f)
			}
		}
	}
	if len(shown) == 0 {
		return nil
	}
	p.guidance.Count(shown, guidance.Warned)
	text := o.Result + "\n\n" + guidance.Text(shown)
	return &hooks.Result{Replace: &text}
}
