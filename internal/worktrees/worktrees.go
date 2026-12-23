// Package worktrees manages isolated git worktrees for sessions: the worktree a session starts in or makes later, which the session owns
// and the server settles when it ends and makes again when it is resumed, and creation, locking, archiving, restoration and cleanup.
package worktrees

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Hooks integrates external features with worktree lifecycle checks and cleanup.
type Hooks struct {
	// Returns a non-empty reason if the worktree must be kept, or empty if safe to remove
	Holds func(ctx context.Context, tree string) string
	// Releases feature state (such as language servers) rooted in tree before removal
	Release func(tree string)
	// Notifies the feature when a worktree is created or restored in repo
	Recorded func(ctx context.Context, repo string)
	// Reclaims feature state for removed checkouts after pruning
	Reclaim func(ctx context.Context)
	// Lists further repositories whose worktrees periodic upkeep keeps pruned for the profile, such as scheduled jobs' folders
	Repos func(ctx context.Context, cfg *config.Config) []string
}

type Registrant interface {
	Hooks() Hooks
}

type Registry struct {
	registrants []Registrant
	// Parent Worktrees host
	host *Worktrees
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Worktrees instance owning this registry.
func (r *Registry) Host() *Worktrees {
	return r.host
}

// Hooks returns a combined Hooks implementation invoking all registered hooks.
func (r *Registry) Hooks() Hooks {
	return Hooks{
		Holds: func(ctx context.Context, tree string) string {
			for _, registrant := range r.registrants {
				if holds := registrant.Hooks().Holds; holds != nil {
					if why := holds(ctx, tree); why != "" {
						return why
					}
				}
			}
			return ""
		},
		Release: func(tree string) {
			for _, registrant := range r.registrants {
				if release := registrant.Hooks().Release; release != nil {
					release(tree)
				}
			}
		},
		Recorded: func(ctx context.Context, repo string) {
			for _, registrant := range r.registrants {
				if recorded := registrant.Hooks().Recorded; recorded != nil {
					recorded(ctx, repo)
				}
			}
		},
		Reclaim: func(ctx context.Context) {
			for _, registrant := range r.registrants {
				if reclaim := registrant.Hooks().Reclaim; reclaim != nil {
					reclaim(ctx)
				}
			}
		},
		Repos: func(ctx context.Context, cfg *config.Config) []string {
			var repos []string
			for _, registrant := range r.registrants {
				if list := registrant.Hooks().Repos; list != nil {
					repos = append(repos, list(ctx, cfg)...)
				}
			}
			return repos
		},
	}
}

type Worktrees struct {
	Registry
	config *config.Config
	// Session store checked when determining active worktrees
	sessions *sessions.Sessions
	// Terminal used to build per-profile environments for remote git and gh calls
	terminal *terminal.Terminal
	// Short-lived cache of remote branch heads per repository
	origins origins
	// Short-lived cache of subagent pin git discovery (LivePins)
	memo pinCache
	// Throttle stamps of periodic worktree pruning
	upkeep upkeep
}

func New(cfg *config.Config, stores *sessions.Sessions, host *terminal.Terminal) *Worktrees {
	worktreesconfig.Register(cfg)
	w := &Worktrees{config: cfg, sessions: stores, terminal: host}
	w.Registry.host = w
	return w
}

// remote builds a non-interactive git environment for remote operations using the profile's child environment, or this process's
// environment for a host built without a terminal.
func (w *Worktrees) remote(ctx context.Context, cfg *config.Config) map[string]string {
	if w.terminal == nil {
		return git.Env(ctx, nil)
	}
	return git.Env(ctx, w.terminal.ChildEnv(cfg, nil))
}

// github builds a non-interactive environment for gh CLI calls with the profile's GitHub tokens.
func (w *Worktrees) github(cfg *config.Config) map[string]string {
	extra := map[string]string{"GH_PROMPT_DISABLED": "1"}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if value, ok := cfg.LookupEnv(name); ok {
			extra["_ICEBATH_FORCE_"+name] = value
		}
	}
	if w.terminal == nil {
		return extra
	}
	return w.terminal.ChildEnv(cfg, extra)
}

// Register adds a registrant, attaching nested registries to this Worktrees host.
func (w *Worktrees) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = w
	}
	w.Registry.Register(registrant)
}

// Settings stores profile configuration for worktree archiving and sweeping.
type Settings struct {
	// Archive and remove idle worktrees containing uncommitted or unpushed work
	ArchiveDirty bool
	// Maximum untracked file size in MB included in archives (0 disables limit)
	ArchiveMaxFileMB float64
	// Archive retention in days (0 keeps forever) and unexpanded display text
	ArchiveRetentionDays float64
	ArchiveRetention     string
	// Maximum total disk usage in GB across all worktrees (0 disables limit)
	MaxTotalGB float64
}

// Settings reads and normalizes worktree settings from cfg.
func (w *Worktrees) Settings(cfg *config.Config) Settings {
	days := cfg.GetDuration(worktreesconfig.ArchiveRetention).Hours() / 24
	retention := strs.Counted(days, "days")
	if text, ok := cfg.Written(worktreesconfig.ArchiveRetention).(string); ok && config.Referencing(text) {
		retention = strings.TrimSpace(text)
	}
	return Settings{
		ArchiveDirty:         cfg.GetBool(worktreesconfig.ArchiveDirty),
		ArchiveMaxFileMB:     float64(cfg.GetInt(worktreesconfig.ArchiveMaxFile)),
		ArchiveRetentionDays: days,
		ArchiveRetention:     retention,
		MaxTotalGB:           float64(cfg.GetInt(worktreesconfig.MaxTotal)),
	}
}

// Classic reports whether both archiving and disk limits are disabled.
func (s Settings) Classic() bool { return !s.ArchiveDirty && s.MaxTotalGB == 0 }

// profileDir returns the configuration directory for the active profile.
func profileDir(cfg *config.Config) string {
	return cfg.ProfileDir(cfg.Profile())
}
