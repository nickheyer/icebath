package worktrees

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// registryName is the per-profile list of repositories icebath made worktrees in. Periodic upkeep sweeps them, so trees made for a
// session, by /worktree, by WorktreeService or for subagent isolation in any repository are pruned, and one profile never visits
// another's.
const registryName = "worktree_repos.json"

// UpkeepEvery is how often upkeep looks for a profile's repositories, and how long a pruned repository rests before any profile
// prunes it again.
const UpkeepEvery = 6 * time.Hour

// upkeepAge is the idle age in hours after which upkeep considers a worktree stale.
const upkeepAge = 24

// registry is the stored list of recorded repositories.
type registry struct {
	Version int      `json:"version"`
	Repos   []string `json:"repos"`
}

// registryPath returns the profile's repository registry path.
func registryPath(cfg *config.Config) string {
	return filepath.Join(profileDir(cfg), registryName)
}

// repoExists reports whether repo still holds a git checkout.
func repoExists(repo string) bool {
	return fsx.Exists(filepath.Join(repo, ".git"))
}

// readRegistry decodes stored repositories, keeping only non-empty paths.
func readRegistry(data []byte) []string {
	var file registry
	if len(data) == 0 || json.Unmarshal(data, &file) != nil {
		return nil
	}
	return slices.DeleteFunc(file.Repos, func(repo string) bool { return repo == "" })
}

// Registered lists the profile's recorded repositories that still exist. It only reads, and never creates the registry.
func Registered(cfg *config.Config) []string {
	data, err := os.ReadFile(registryPath(cfg))
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(readRegistry(data), func(repo string) bool { return !repoExists(repo) })
}

// Remember records repo as one icebath made worktrees in for cfg's profile, dropping recorded repositories gone from disk.
// Failures are logged and never interrupt the worktree work that called it.
func (w *Worktrees) Remember(cfg *config.Config, repo string) {
	if repo == "" || cfg == nil {
		return
	}
	repo = fsx.Resolved(repo)
	path := registryPath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Debug().Err(err).Str("repo", repo).Msg("Failed to record the worktree repository")
		return
	}
	err := fsx.Update(path, 0o644, func(old []byte) ([]byte, error) {
		current := readRegistry(old)
		var kept []string
		for _, known := range current {
			if repoExists(known) && !slices.Contains(kept, known) {
				kept = append(kept, known)
			}
		}
		if slices.Contains(kept, repo) && slices.Equal(kept, current) {
			return old, nil
		}
		if !slices.Contains(kept, repo) {
			kept = append(kept, repo)
		}
		return json.MarshalIndent(registry{Version: 1, Repos: kept}, "", "  ")
	})
	if err != nil {
		log.Debug().Err(err).Str("repo", repo).Msg("Failed to record the worktree repository")
	}
}

// upkeep throttles periodic pruning: discovery once per profile per interval, and each repository pruned once per interval
// whichever profile reaches it first, since profiles mostly share repositories and every prune ends in a size probe.
type upkeep struct {
	mu       sync.Mutex
	profiles map[string]time.Time
	repos    map[string]time.Time
}

// due reports whether key last ran at least UpkeepEvery ago in stamps, stamping it when it is due.
func due(stamps map[string]time.Time, key string, now time.Time) bool {
	if last, ok := stamps[key]; ok && now.Sub(last) < UpkeepEvery {
		return false
	}
	stamps[key] = now
	return true
}

// Repos lists the repositories whose worktrees upkeep keeps pruned for cfg's profile: every recorded repository and every one
// a feature contributes, limited to those that have a .worktrees folder.
func (w *Worktrees) Repos(ctx context.Context, cfg *config.Config) []string {
	found := append(Registered(cfg), w.Hooks().Repos(ctx, cfg)...)
	var out []string
	seen := map[string]bool{}
	for _, repo := range found {
		key := fsx.Fold(fsx.Resolved(repo))
		if repo == "" || seen[key] || !fsx.IsDir(filepath.Join(repo, ".worktrees")) {
			continue
		}
		seen[key] = true
		out = append(out, repo)
	}
	slices.Sort(out)
	return out
}

// Upkeep prunes stale worktrees in cfg's profile's repositories when the profile's interval has passed, skipping repositories
// another profile pruned within the interval, and keeps the pack files of each pruned repository in shape. Idle dirty or unpushed trees
// are archived before removal and live trees are left alone. It then settles the trees of sessions that ended without their end settling
// them (settleLeft). Failures are logged; upkeep is hygiene and never fails its caller.
func (w *Worktrees) Upkeep(ctx context.Context, cfg *config.Config) {
	now := time.Now()
	w.upkeep.mu.Lock()
	if w.upkeep.profiles == nil {
		w.upkeep.profiles, w.upkeep.repos = map[string]time.Time{}, map[string]time.Time{}
	}
	ready := due(w.upkeep.profiles, fsx.Resolved(profileDir(cfg)), now)
	w.upkeep.mu.Unlock()
	if !ready {
		return
	}
	var claimed []string
	repos := w.Repos(ctx, cfg)
	w.upkeep.mu.Lock()
	for _, repo := range repos {
		if due(w.upkeep.repos, fsx.Fold(fsx.Resolved(repo)), now) {
			claimed = append(claimed, repo)
		}
	}
	w.upkeep.mu.Unlock()
	for _, repo := range claimed {
		if ctx.Err() != nil {
			return
		}
		if err := w.PruneStale(ctx, cfg, repo, upkeepAge); err != nil {
			log.Debug().Err(err).Str("repo", repo).Msg("Worktree upkeep failed")
		}
		git.Maintain(ctx, repo, nil)
	}
	w.settleLeft(ctx, cfg)
}
