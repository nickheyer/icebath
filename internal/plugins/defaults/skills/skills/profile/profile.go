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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest seeding the bundled skills of a new profile may take
const seedTimeout = 60 * time.Second

// Skills as profiles come and go: the bundled ones seeded into a new profile and into the profile in use, and those a profile has told for
// its listing
type seeder struct {
	config   *config.Config
	registry *skills.Registry
}

func Register(registry *profile.Registry, cfg *config.Config, skillset *skills.Registry) {
	registry.Register(seeder{config: cfg, registry: skillset})
}

// Skills live in the profile's folder, deleted with it
func (seeder) Delete(string) error {
	return nil
}

// Seeds the bundled skills of the profile now in use, found without making a folder for a name that has none
func (s seeder) Use(name string) error {
	cfg, err := s.config.Of(name)
	if err != nil {
		return err
	}
	return s.registry.Scope(cfg, "").Seed(context.Background())
}

// Seeds the bundled skills of a fresh profile, a clone having copied those of its source; a seeding that failed is a warning of the create,
// since the bundled skills are seeded again the next time the profile is used
func (s seeder) Seed(making profile.Making) ([]string, error) {
	if making.Source != "" {
		return nil, nil
	}
	cfg, err := s.config.Of(making.Profile)
	if err != nil {
		return nil, profile.Worded("The built-in skills were not copied. " + err.Error())
	}
	retry := fmt.Sprintf("icebath copies them the next time %s is used.", making.Profile)
	ctx, cancel := context.WithTimeout(context.Background(), seedTimeout)
	defer cancel()
	synced, err := s.registry.Scope(cfg, "").Sync(ctx)
	switch {
	case ctx.Err() != nil:
		return nil, profile.Worded("Copying the built-in skills took longer than " + strs.Span(seedTimeout) + ". " + retry)
	case err != nil:
		return nil, profile.Worded("Copying the built-in skills failed: " + strs.Sentence(err.Error()) + " " + retry)
	}
	said := []string{"Copied " + strs.Count(len(synced.Copied), "built-in skill") + "."}
	if synced.OptedOut {
		said = []string{"Only the essential built-in skills were copied. Copy built-in skills again, under Skills you changed in /skills, " +
			"copies the others."}
	}
	// What went wrong with single skills is a warning of the create, the rest copied all the same
	var problems []error
	for _, problem := range synced.Problems {
		problems = append(problems, profile.Worded(problem))
	}
	return said, errors.Join(problems...)
}

// Skills the profile's folder holds, by category and name, or name for one at the top
func (s seeder) Summarize(cfg *config.Config) profile.Summary {
	return profile.Summary{Skills: skillNames(s.registry.Scope(cfg, "").Dir())}
}

// What a skills folder was last found to hold: the names, every folder the walk went into with when it last changed, and when the walk
// began
type summed struct {
	names   []string
	folders map[string]time.Time
	walked  time.Time
}

// How long a folder has to have been left alone before a walk for the walk to be trusted, as a change within one tick of the clock of
// a coarse file system leaves the time of the folder as it was
const summarySettle = 2 * time.Second

// Most skills folders whose names are kept before they are all let go of
const summariesKept = 256

// Names found in the skills folders walked so far, by folder
var summaries = struct {
	sync.Mutex
	kept map[string]summed
}{}

// Whether the folder holds what the walk found: a skill comes or goes only by a change of the folder that holds it, which moves the
// time of that folder, and every folder that can hold one was walked. So while each folder walked is there, left alone since and was
// left alone a while before the walk, the names stand, at the cost of a look at each folder rather than a reading of each
func (k summed) current() bool {
	for folder, changed := range k.folders {
		info, err := os.Lstat(folder)
		if err != nil || !info.IsDir() || !info.ModTime().Equal(changed) || k.walked.Sub(changed) < summarySettle {
			return false
		}
	}
	return len(k.folders) > 0
}

// Skills under the folder, by category and name, or name for one at the top: walked again only once a folder walked before changed
func skillNames(dir string) []string {
	summaries.Lock()
	kept, known := summaries.kept[dir]
	summaries.Unlock()
	if known && kept.current() {
		return slices.Clone(kept.names)
	}
	found := summed{folders: map[string]time.Time{}, walked: time.Now()}
	whole := true
	filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			whole = false
			return nil
		}
		if entry.IsDir() && at != dir && strings.HasPrefix(entry.Name(), ".") {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			// The time of the folder is taken before it is read, so a change during the reading shows as a change after the walk
			info, err := entry.Info()
			if err != nil {
				whole = false
				return nil
			}
			found.folders[at] = info.ModTime()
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
	case !whole:
		// A walk that could not read all of the folder is made again the next time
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
