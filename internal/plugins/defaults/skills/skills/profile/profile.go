package profile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum time allowed to seed bundled skills into a new profile
const seedTimeout = 60 * time.Second

// errSeedSlow is the cause that ends seeding a new profile once seedTimeout passes.
var errSeedSlow = errors.New("Copying built-in skills took longer than the time allowed.")

// Seeds bundled skills for profiles and summarizes installed skills.
type seeder struct {
	config   *config.Config
	registry *skills.Registry
	mu       sync.Mutex
	// Cached skill listings keyed by root skills directory
	summaries map[string]summed
}

func Register(registry *profile.Registry, cfg *config.Config, skillset *skills.Registry) {
	registry.Register(&seeder{config: cfg, registry: skillset})
}

// Skills reside inside the profile directory and are deleted with it.
func (*seeder) Delete(string) error {
	return nil
}

// Seeds bundled skills for the active profile if its config exists, skipping the sync when the profile's last sync that changed nothing
// still describes it. The sync waits on the skills locks under ctx, the process context, so a stopping process stops waiting.
func (s *seeder) Use(ctx context.Context, name string) error {
	cfg, err := s.config.Of(name)
	if err != nil {
		return err
	}
	return s.registry.Scope(cfg, "").Seed(ctx)
}

// Seeds bundled skills into a new profile (clones inherit skills from their source), for at most seedTimeout and never past ctx.
// Seeding errors are non-fatal warnings.
func (s *seeder) Seed(ctx context.Context, making profile.Making) ([]string, error) {
	if making.Source != "" {
		return nil, nil
	}
	cfg, err := s.config.Of(making.Profile)
	if err != nil {
		return nil, profile.Worded("Built-in skills were not copied: " + err.Error())
	}
	retry := fmt.Sprintf("icebath copies them the next time %s is used.", making.Profile)
	ctx, cancel := context.WithTimeoutCause(ctx, seedTimeout, errSeedSlow)
	defer cancel()
	synced, err := s.registry.Scope(cfg, "").Sync(ctx)
	switch {
	case errors.Is(context.Cause(ctx), errSeedSlow):
		return nil, profile.Worded("Copying built-in skills timed out after " + strs.Span(seedTimeout) + ". " + retry)
	case ctx.Err() != nil:
		return nil, profile.Worded("Copying built-in skills stopped before it finished. " + retry)
	case err != nil:
		return nil, profile.Worded("Copying built-in skills failed: " + strs.Sentence(err.Error()) + " " + retry)
	}
	said := []string{"Copied " + strs.Count(len(synced.Copied), "built-in skill") + "."}
	if synced.OptedOut {
		said = []string{"Only essential built-in skills were copied, because this profile opted out of the others. /skills opt-in --sync " +
			"copies the rest."}
	}
	// Per-skill sync failures are returned as warnings while other skills still copy.
	var problems []error
	for _, problem := range synced.Problems {
		problems = append(problems, profile.Worded(problem))
	}
	return said, errors.Join(problems...)
}

// Summarizes skills present in the profile directory as category/name or name.
func (s *seeder) Summarize(cfg *config.Config) profile.Summary {
	return profile.Summary{Skills: s.skillNames(s.registry.Scope(cfg, "").Dir())}
}

// Cached skill listing for a directory and the folders seen during the walk.
type summed struct {
	names   []string
	folders map[string]folderSeen
}

// Version stamp of a walked folder and a digest of the entries that decide its skill names, both read before its entries were acted on.
type folderSeen struct {
	version, listing string
}

// Maximum cached skill directory summaries before the cache resets
const summariesKept = 256

// Checks whether walking again would list the same skill names: every folder recorded in the cached walk is still a folder, and keeps its
// version or at least the folders and SKILL.md files in it. Bookkeeping files written beside skills change a folder's version without
// changing any name.
func (k *summed) current() bool {
	for folder, seen := range k.folders {
		info, err := os.Lstat(folder)
		if err != nil || !info.IsDir() {
			return false
		}
		if fsx.Version(folder) == seen.version {
			continue
		}
		entries, err := os.ReadDir(folder)
		if err != nil || namesMark(entries) != seen.listing {
			return false
		}
	}
	return len(k.folders) > 0
}

// Digests the entries of a folder that decide its skill names: folders not starting with a dot, and SKILL.md, each with its type.
func namesMark(entries []fs.DirEntry) string {
	var b []byte
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") || !entry.IsDir() && entry.Name() == "SKILL.md" {
			b = append(b, entry.Name()...)
			b = append(b, 0)
			b = strconv.AppendUint(b, uint64(entry.Type()), 10)
			b = append(b, 1)
		}
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// Lists skill names in dir, reusing the cached walk while it would list the same names.
func (s *seeder) skillNames(dir string) []string {
	s.mu.Lock()
	kept, known := s.summaries[dir]
	s.mu.Unlock()
	if known && kept.current() {
		return slices.Clone(kept.names)
	}
	found := &summed{folders: map[string]folderSeen{}}
	whole, settled := true, true
	// The top folder is read without following a link, so a linked skills directory lists nothing.
	if info, err := os.Lstat(dir); err != nil {
		whole = false
	} else if info.IsDir() {
		whole, settled = found.walk(dir, dir)
	}
	s.mu.Lock()
	switch {
	case !whole || !settled:
		// Skip caching incomplete walks or directories modified during the walk.
		delete(s.summaries, dir)
	default:
		if s.summaries == nil || len(s.summaries) >= summariesKept {
			s.summaries = map[string]summed{}
		}
		s.summaries[dir] = *found
	}
	s.mu.Unlock()
	return slices.Clone(found.names)
}

// Walks folder at inside the skills directory dir in name order without following links, skipping folders whose names start with a dot,
// and adds a name for each SKILL.md below dir: the folder name one level down, or the top folder and the skill folder deeper down. Each
// folder's version and listing are recorded before its entries are acted on, so concurrent changes invalidate the cache. Reports whether
// every folder could be read and whether every version is settled.
func (k *summed) walk(dir, at string) (bool, bool) {
	version, settled := fsx.Settled(at)
	entries, err := os.ReadDir(at)
	whole := version != "" && err == nil
	if version != "" {
		k.folders[at] = folderSeen{version: version, listing: namesMark(entries)}
	}
	for _, entry := range entries {
		switch {
		case entry.IsDir() && strings.HasPrefix(entry.Name(), "."):
		case entry.IsDir():
			below, still := k.walk(dir, filepath.Join(at, entry.Name()))
			whole, settled = whole && below, settled && still
		case entry.Name() == "SKILL.md":
			k.named(dir, at)
		}
	}
	return whole, settled
}

// Adds the skill name for the SKILL.md in folder, which lies inside the skills directory dir, leaving out one in dir itself.
func (k *summed) named(dir, folder string) {
	rel, err := filepath.Rel(dir, folder)
	if err != nil || rel == "." {
		return
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 1 {
		k.names = append(k.names, parts[0])
	} else {
		k.names = append(k.names, parts[0]+"/"+parts[len(parts)-1])
	}
}
