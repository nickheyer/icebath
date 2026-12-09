// Package worktrees is the git worktrees sessions work in apart from the user's checkout: made under .worktrees of a repository on a
// branch of their own, locked for the process or the session using them, archived to a ref before an idle one holding work is removed,
// restored from that ref, and reclaimed along with the branches merged upstream. Features that work in trees add to their upkeep through
// hooks: why they still need a tree, what they let go of before one is removed, the repositories they keep and what they reclaim after
package worktrees

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	worktreesconfig "github.com/nickheyer/icebath/v2/internal/worktrees/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a feature that works in trees adds to their upkeep, each part left nil when it has none
type Hooks struct {
	// Why the feature still needs the tree, such as a scheduled job that runs in it. Empty when it doesn't
	Holds func(ctx context.Context, tree string) string
	// Lets go of what the feature keeps rooted in the tree, such as language servers, before the tree is removed
	Release func(tree string)
	// Hears of a repository a tree was made or restored in, such as to keep its trees pruned on a schedule
	Recorded func(ctx context.Context, repo string)
	// Reclaims what the feature keeps for checkouts that are gone, once trees were pruned
	Reclaim func(ctx context.Context)
}

type Registrant interface {
	Hooks() Hooks
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in
	host *Worktrees
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins make, archive and reclaim trees
func (r *Registry) Host() *Worktrees {
	return r.host
}

// Hooks of every registrant, run in turn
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
	}
}

type Worktrees struct {
	Registry
	config *config.Config
	// Store whose sessions say whether a tree is still worked in
	sessions *sessions.Sessions
	// Terminal whose environment of each profile the runs of git and gh that reach a remote start from
	terminal *terminal.Terminal
	// Origin's branches of each repository as the reads of the worktrees found them lately
	origins origins
	// The git discovery of the pins of running subagent records, kept a short while (LivePins)
	memo pinCache
}

func New(cfg *config.Config, stores *sessions.Sessions, host *terminal.Terminal) *Worktrees {
	worktreesconfig.Register(cfg)
	w := &Worktrees{config: cfg, sessions: stores, terminal: host}
	w.Registry.host = w
	return w
}

// Environment of the runs of git that reach a remote for the profile, such as a fetch: its own, its proxies and authorities among them,
// that never prompts or reads the user's config. The runs that stay in the repository take this machine's variables alone
func (w *Worktrees) remote(ctx context.Context, cfg *config.Config) map[string]string {
	return git.Env(ctx, w.terminal.ChildEnv(cfg, nil))
}

// Environment of the gh command asking GitHub for the profile: its own with its GitHub token, which gh signs in with
func (w *Worktrees) github(cfg *config.Config) map[string]string {
	extra := map[string]string{"GH_PROMPT_DISABLED": "1"}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if value, ok := cfg.LookupEnv(name); ok {
			extra["_ICEBATH_FORCE_"+name] = value
		}
	}
	return w.terminal.ChildEnv(cfg, extra)
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (w *Worktrees) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = w
	}
	w.Registry.Register(registrant)
}

// Settings of the profile the archive and the sweep follow
type Settings struct {
	// Idle trees holding work are archived and removed
	ArchiveDirty bool
	// Largest untracked file in MB an archive takes, any for zero
	ArchiveMaxFileMB float64
	// Days an archive is kept, for good for zero, and that length in words as a user is told it: as the settings write it when they name
	// a variable, so no log shows the variable's value
	ArchiveRetentionDays float64
	ArchiveRetention     string
	// GB every tree together may take, any for zero
	MaxTotalGB float64
}

// Settings of the profile, none below zero as their bounds keep them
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

// Whether the sweep acts as the pruner before archives: nothing is archived and no size is kept
func (s Settings) Classic() bool { return !s.ArchiveDirty && s.MaxTotalGB == 0 }

// Folder of the profile, where its record of trees, its cache of merge verdicts and its archives of untracked files are kept
func profileDir(cfg *config.Config) string {
	return cfg.ProfileDir(cfg.Profile())
}
