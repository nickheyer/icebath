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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long what a call saw before it ran is kept for its end, and the most paths of one command looked at
const (
	kept      = time.Hour
	mostPaths = 32
)

// Longest a cleanup a reply's end starts may take
const runLimit = 10 * time.Minute

// drivePath matches a Windows path that starts with a drive letter
var drivePath = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// One call as its two hook points name it: whose it is, and its id
type call struct{ owner, id string }

// What a call named before it ran: every path, those not there yet, and the folder its session works in
type before struct {
	taken  time.Time
	named  []string
	absent map[string]bool
	cwd    string
}

// What a tool says it does with paths, as its definition says it of itself: nothing for one that writes none
type kind int

const (
	none kind = iota
	writer
	shell
)

// Disk cleanup's callbacks on the hook points: what tools that write files and shells name before and after each call, and the end of each
// reply that made test files
type points struct {
	cleanup *cleanup.Cleanup
	tools   *tools.Registry
	mu      sync.Mutex
	calls   map[call]before
	// Sessions whose reply now tracked a test file
	tested map[string]bool
	// What each tool name was found to do, by its name
	kinds map[string]kind
}

func Register(registry *hooks.Registry, c *cleanup.Cleanup, catalog *tools.Registry) {
	registry.Register(&points{cleanup: c, tools: catalog, calls: map[call]before{}, tested: map[string]bool{}, kinds: map[string]kind{}})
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
						log.Warn().Str("point", point).Interface("panic", fault).Msg("Disk cleanup could not look at a call, so what it made is not tracked")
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

// Closes the audit logs of disk cleanup, as icebath exits
func (p *points) Close() error {
	return p.cleanup.Close()
}

// What the tool of the name does with paths, as its definition says: writes the paths it names, or runs a command in its subject argument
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
	case def.Icon == tools.IconShell && def.Subject == "command":
		found = shell
	}
	p.mu.Lock()
	p.kinds[name] = found
	p.mu.Unlock()
	return found
}

// Paths the call names, made whole against the folder the session works in: those a tool that writes says it writes, those a command
// names whole, from the root, the home folder or a drive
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
		command, _ := c.Args[def.Subject].(string)
		words, err := strs.Shell(command)
		if err != nil {
			words = strings.Fields(command)
		}
		for _, word := range words {
			word = strings.Trim(word, `"'`)
			if strings.HasPrefix(word, "/") || strings.HasPrefix(word, "~") || drivePath.MatchString(word) {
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

// Whose a call is: its task, otherwise its session
func owner(c hooks.Call) string {
	return cmp.Or(c.Task, c.Session, "default")
}

// Notes which paths the call names are not there before it runs, so its end tells what it made. Never refuses the call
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

// Tracks what the call made, the paths it named that were not there before it and are now, each of a kind the cleanup tracks. Notes again
// those already tracked that it wrote, so their change counts as the agent's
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
				log.Debug().Err(err).Str("path", path).Msg("Disk cleanup could not note a tracked path again")
			}
			continue
		}
		entry, fresh, err := p.cleanup.Track(ctx, cfg, path, "", c.Tool, c.Session, snap.cwd)
		if err != nil {
			log.Debug().Err(err).Str("path", path).Msg("Disk cleanup could not track a path")
			continue
		}
		if fresh && entry.Category == cleanup.Test {
			p.mu.Lock()
			p.tested[cmp.Or(c.Session, "default")] = true
			p.mu.Unlock()
		}
	}
}

// Once a reply that made test files ends, cleans the profile in the background when the settings ask for it
func (p *points) ended(cfg *config.Config, e hooks.TurnEnded) {
	session := cmp.Or(e.Session, "default")
	p.mu.Lock()
	tested := p.tested[session]
	delete(p.tested, session)
	p.mu.Unlock()
	if !tested || !cfg.GetBool(diskcleanupconfig.SessionEnd) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), runLimit)
		defer cancel()
		run, err := p.cleanup.Run(ctx, cfg, cleanup.BySessionEnd)
		if err != nil {
			log.Debug().Err(err).Msg("Disk cleanup could not clean after a reply")
			return
		}
		if run.Deleted > 0 || run.Folders > 0 {
			p.cleanup.Log(cfg, "AUTO_QUICK (session_end): deleted="+strs.Number(float64(run.Deleted))+" dirs="+strs.Number(float64(run.Folders))+
				" freed="+cleanup.Size(run.Freed))
		}
	}()
}
