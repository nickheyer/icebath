package hooks

import (
	"cmp"
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Pre-call snapshot TTL and maximum paths inspected per shell command.
const (
	kept      = time.Hour
	mostPaths = 32
)

// Maximum duration for cleanup triggered when a turn ends.
const runLimit = 10 * time.Minute

// drivePath matches a Windows path that starts with a drive letter, compiled on first use.
var drivePath = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z]:[\\/]`) })

// call identifies an in-flight tool call across pre- and post-call hooks.
type call struct{ owner, id string }

// before records paths referenced by a tool call before execution and which ones did not yet exist.
type before struct {
	taken  time.Time
	named  []string
	absent map[string]bool
	cwd    string
}

// kind classifies how a tool interacts with filesystem paths.
type kind int

const (
	none kind = iota
	writer
	shell
)

// points registers disk-cleanup hooks around tool calls and turn endings.
type points struct {
	cleanup *cleanup.Cleanup
	tools   *tools.Registry
	runs    *runner.Registry
	mu      sync.Mutex
	calls   map[call]before
	// Sessions that created a tracked test file during the current turn.
	tested map[string]bool
	// Cached path-interaction classification by tool name.
	kinds map[string]kind
}

func Register(registry *hooks.Registry, c *cleanup.Cleanup, catalog *tools.Registry, runs *runner.Registry) {
	registry.Register(&points{cleanup: c, tools: catalog, runs: runs, calls: map[call]before{}, tested: map[string]bool{}, kinds: map[string]kind{}})
}

func (p *points) Hooks(cfg *config.Config) []hooks.Hook {
	if !cfg.GetBool(diskcleanupconfig.Enabled) {
		return nil
	}
	on := func(point string, run func(ctx context.Context, event hooks.Event)) hooks.Hook {
		return hooks.Hook{Point: point, Name: "disk_cleanup[" + point + "]", Owner: "disk-cleanup",
			Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
				defer func() {
					if fault := recover(); fault != nil {
						log.Warn().Str("point", point).Interface("panic", fault).Msg("Disk cleanup failed to inspect a tool call, so created files were not tracked")
					}
				}()
				run(ctx, event)
				return nil, nil
			}}
	}
	return []hooks.Hook{
		on(hooks.PreToolCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.ToolCall); ok {
				p.before(ctx, cfg, e.Call)
			}
		}),
		on(hooks.PostToolCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.ToolDone); ok {
				p.after(ctx, cfg, e.Outcome.Call)
			}
		}),
		on(hooks.SessionEnd, func(_ context.Context, event hooks.Event) {
			if e, ok := event.(hooks.TurnEnded); ok {
				p.ended(cfg, e)
			}
		}),
	}
}

// Close flushes and closes the disk-cleanup audit logs.
func (p *points) Close() error {
	return p.cleanup.Close()
}

// kindOf returns whether the named tool writes declared paths or runs a shell command.
func (p *points) kindOf(name string) kind {
	p.mu.Lock()
	known, ok := p.kinds[name]
	p.mu.Unlock()
	if ok {
		return known
	}
	def, ok := p.tools.Def(name)
	if !ok {
		return none
	}
	found := none
	switch {
	case def.Paths != nil && def.Effect != tools.ReadOnly:
		found = writer
	case def.Runs == tools.RunsCommands:
		found = shell
	}
	p.mu.Lock()
	p.kinds[name] = found
	p.mu.Unlock()
	return found
}

// named resolves unique, cleaned absolute paths referenced by a file-writing tool or shell command.
func (p *points) named(cfg *config.Config, c hooks.Call, cwd string) []string {
	var raw []string
	switch p.kindOf(c.Tool) {
	case writer:
		def, _ := p.tools.Def(c.Tool)
		paths, writes := def.Paths(&tools.Env{Cwd: cwd, Config: cfg}, c.Args)
		if !writes {
			return nil
		}
		raw = paths
	case shell:
		def, _ := p.tools.Def(c.Tool)
		command := ""
		switch {
		case def.Shell != nil:
			if text, _, ok := def.Shell(&tools.Call{Name: c.Tool, Args: c.Args, SessionID: c.Session, Env: &tools.Env{Cwd: cwd, Config: cfg}}); ok {
				command = text
			}
		case def.Subject != "":
			command, _ = c.Args[def.Subject].(string)
		default:
			command, _ = c.Args["command"].(string)
		}
		words, err := strs.Shell(command)
		if err != nil {
			words = strings.Fields(command)
		}
		for _, word := range words {
			word = strings.Trim(word, `"'`)
			if strings.HasPrefix(word, "/") || strings.HasPrefix(word, "~") || drivePath().MatchString(word) {
				raw = append(raw, word)
			}
		}
	default:
		return nil
	}
	var out []string
	for _, path := range raw {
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
		if len(out) == mostPaths {
			break
		}
	}
	return out
}

// owner returns the task or session scope for a tool call.
func owner(c hooks.Call) string {
	return cmp.Or(c.Task, c.Session, "default")
}

// before snapshots which referenced paths do not exist prior to tool execution.
func (p *points) before(ctx context.Context, cfg *config.Config, c hooks.Call) {
	if c.ID == "" {
		return
	}
	cwd := hooks.TurnOf(ctx).Cwd
	paths := p.named(cfg, c, cwd)
	if len(paths) == 0 {
		return
	}
	snap := before{taken: time.Now(), named: paths, absent: map[string]bool{}, cwd: cwd}
	for _, path := range paths {
		if !fsx.Lexists(path) {
			snap.absent[path] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, old := range p.calls {
		if time.Since(old.taken) > kept {
			delete(p.calls, key)
		}
	}
	p.calls[call{owner: owner(c), id: c.ID}] = snap
}

// after tracks newly created paths and refreshes mtimes on existing tracked paths.
func (p *points) after(ctx context.Context, cfg *config.Config, c hooks.Call) {
	key := call{owner: owner(c), id: c.ID}
	p.mu.Lock()
	snap, ok := p.calls[key]
	delete(p.calls, key)
	p.mu.Unlock()
	if !ok {
		return
	}
	for _, path := range snap.named {
		if !fsx.Lexists(path) {
			continue
		}
		if !snap.absent[path] {
			if _, err := p.cleanup.Refresh(ctx, cfg, path); err != nil {
				log.Debug().Err(err).Str("path", path).Msg("Disk cleanup failed to refresh tracked path")
			}
			continue
		}
		tracked, err := p.cleanup.Track(ctx, cfg, path, "", c.Tool, c.Session, snap.cwd)
		if err != nil {
			log.Debug().Err(err).Str("path", path).Msg("Disk cleanup failed to track path")
			continue
		}
		if tracked.Fresh && tracked.Entry.Category == cleanup.Test {
			p.mu.Lock()
			p.tested[cmp.Or(c.Session, "default")] = true
			p.mu.Unlock()
		}
	}
}

// ended runs background cleanup after a turn that created test files, if enabled.
func (p *points) ended(cfg *config.Config, e hooks.TurnEnded) {
	session := cmp.Or(e.Session, "default")
	p.mu.Lock()
	tested := p.tested[session]
	delete(p.tested, session)
	p.mu.Unlock()
	if !tested || !cfg.GetBool(diskcleanupconfig.SessionEnd) {
		return
	}
	if p.runs != nil && p.runs.Host() != nil && p.runs.Host().Held(cfg.Profile()) != "" {
		return
	}
	go func() {
		// Derive from the cleanup root context so shutdown cancels it, while profile stops cancel via sweep registration. The pass
		// writes its own lines in the audit log before it ends, so nothing is written here once whoever waits for it has moved on.
		ctx, cancel := context.WithTimeout(p.cleanup.Context(), runLimit)
		defer cancel()
		if _, err := p.cleanup.Run(ctx, cfg, cleanup.BySessionEnd); err != nil {
			log.Debug().Err(err).Msg("Disk cleanup failed after turn end")
		}
	}()
}
