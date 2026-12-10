package profile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Maximum time allowed to seed bundled skills into a new profile
const seedTimeout = 60 * time.Second

// Seeds bundled skills for profiles and summarizes installed skills.
type seeder struct {
	config   *config.Config
	registry *skills.Registry
}

func Register(registry *profile.Registry, cfg *config.Config, skillset *skills.Registry) {
	registry.Register(seeder{config: cfg, registry: skillset})
}

// Skills reside inside the profile directory and are deleted with it.
func (seeder) Delete(string) error {
	return nil
}

// Seeds bundled skills for the active profile if its config exists.
func (s seeder) Use(name string) error {
	cfg, err := s.config.Of(name)
	if err != nil {
		return err
	}
	return s.registry.Scope(cfg, "").Seed(context.Background())
}

// Seeds bundled skills into a new profile (clones inherit skills from their source). Seeding errors are non-fatal warnings.
func (s seeder) Seed(making profile.Making) ([]string, error) {
	if making.Source != "" {
		return nil, nil
	}
	cfg, err := s.config.Of(making.Profile)
	if err != nil {
		return nil, profile.Worded("Built-in skills were not copied: " + err.Error())
	}
	retry := fmt.Sprintf("icebath copies them the next time %s is used.", making.Profile)
	ctx, cancel := context.WithTimeout(context.Background(), seedTimeout)
	defer cancel()
	synced, err := s.registry.Scope(cfg, "").Sync(ctx)
	switch {
	case ctx.Err() != nil:
		return nil, profile.Worded("Copying built-in skills timed out after " + strs.Span(seedTimeout) + ". " + retry)
	case err != nil:
		return nil, profile.Worded("Copying built-in skills failed: " + strs.Sentence(err.Error()) + " " + retry)
	}
	said := []string{"Copied " + strs.Count(len(synced.Copied), "built-in skill") + "."}
	if synced.OptedOut {
		said = []string{"Only essential built-in skills were copied. Use \"Copy built-in skills again\" under Skills you changed in /skills to restore the rest."}
	}
	// Per-skill sync failures are returned as warnings while other skills still copy.
	var problems []error
	for _, problem := range synced.Problems {
		problems = append(problems, profile.Worded(problem))
	}
	return said, errors.Join(problems...)
}

// Summarizes skills present in the profile directory as category/name or name.
func (s seeder) Summarize(cfg *config.Config) profile.Summary {
	return profile.Summary{Skills: skillNames(s.registry.Scope(cfg, "").Dir())}
}

// Cached skill listing for a directory and the directory versions seen during the walk.
type summed struct {
	names   []string
	folders map[string]string
}

// Maximum cached skill directory summaries before the cache resets
const summariesKept = 256

// Cached skill names keyed by root skills directory
var summaries = struct {
	sync.Mutex
	kept map[string]summed
}{}

// Checks whether every directory recorded in the cached walk still exists with the same filesystem version.
func (k summed) current() bool {
	for folder, version := range k.folders {
		info, err := os.Lstat(folder)
		if err != nil || !info.IsDir() || fsx.Version(folder) != version {
			return false
		}
	}
	return len(k.folders) > 0
}

// Lists skill names in dir, reusing the cached walk while directory versions match.
func skillNames(dir string) []string {
	summaries.Lock()
	kept, known := summaries.kept[dir]
	summaries.Unlock()
	if known && kept.current() {
		return slices.Clone(kept.names)
	}
	found := summed{folders: map[string]string{}}
	whole, settled := true, true
	filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			whole = false
			return nil
		}
		if entry.IsDir() && at != dir && strings.HasPrefix(entry.Name(), ".") {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			// Snapshot the directory version before walking its entries so concurrent changes invalidate the cache.
			version, still := fsx.Settled(at)
			if version == "" {
				whole = false
				return nil
			}
			found.folders[at], settled = version, settled && still
			return nil
		}
		if entry.Name() != "SKILL.md" {
			return nil
		}
		rel, err := filepath.Rel(dir, filepath.Dir(at))
		if err != nil || rel == "." {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 1 {
			found.names = append(found.names, parts[0])
		} else {
			found.names = append(found.names, parts[0]+"/"+parts[len(parts)-1])
		}
		return nil
	})
	summaries.Lock()
	switch {
	case !whole || !settled:
		// Skip caching incomplete walks or directories modified during the walk.
		delete(summaries.kept, dir)
	default:
		if summaries.kept == nil || len(summaries.kept) >= summariesKept {
			summaries.kept = map[string]summed{}
		}
		summaries.kept[dir] = found
	}
	summaries.Unlock()
	return slices.Clone(found.names)
}
