package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	curatorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default number of change log entries returned when no limit is specified.
const changesLimit = 200

// Skill represents a profile skill and its curator metadata.
type Skill struct {
	Name, Description, State, Provenance string
	LastActive                           time.Time
	Uses, Views, Patches                 int64
	Pinned, Locked                       bool
	// Eligibility, curator management status, and whether external references prevent archiving or merging.
	Eligible, Tended, Needed bool
}

// Skills returns all skills in the profile with their usage records, with archived skills last.
func (c *Curator) Skills(ctx context.Context, cfg *config.Config) ([]Skill, error) {
	scope := c.scope(cfg)
	usage, err := scope.Usage()
	if err != nil {
		return nil, err
	}
	needed := c.needs(ctx, cfg, scope)
	fill := func(skill *Skill, record *skills.Record) {
		if record == nil {
			return
		}
		skill.State = cmp.Or(record.State, skill.State)
		skill.Uses, skill.Views, skill.Patches, skill.Pinned, skill.Locked = record.UseCount, record.ViewCount, record.PatchCount, record.Pinned,
			record.Locked
		skill.LastActive, _ = time.Parse(time.RFC3339Nano, record.Activity())
	}
	// Snapshot origins once across all skills in this pass.
	origins := scope.Origins()
	var out []Skill
	listed := map[string]bool{}
	for _, entry := range present(scope) {
		record := usage[entry.Name]
		provenance, _ := origins.Provenance(entry.Name)
		provenance = madeBy(provenance, record)
		eligible, _ := origins.Eligible(entry.Name, entry.Dir())
		bundled, _ := origins.Bundled(entry.Name)
		skill := Skill{Name: entry.Name, Description: entry.Description, State: skills.StateActive, Provenance: provenance, Eligible: eligible,
			Tended: eligible && (bundled || record.Managed()), Needed: needed.of(entry)}
		fill(&skill, record)
		out = append(out, skill)
		listed[skill.Name] = true
	}
	archived, err := origins.Archived()
	if err != nil {
		return nil, err
	}
	for _, name := range archived {
		if listed[name] {
			continue
		}
		skillName := skills.ArchivedName(scope.ArchiveDir(), name)
		record := cmp.Or(usage[skillName], usage[name])
		provenance, _ := origins.Provenance(skillName)
		provenance = madeBy(provenance, record)
		skill := Skill{Name: name, State: skills.StateArchived, Provenance: provenance, Eligible: true, Tended: record.Managed(),
			Needed: needed[strings.ToLower(skillName)] || needed[strings.ToLower(name)]}
		fill(&skill, record)
		skill.State = skills.StateArchived
		out = append(out, skill)
		listed[name] = true
	}
	return out, nil
}

// madeBy classifies agent-folder skills as agent (managed), learn (created by /learn), or local, preserving other provenances.
func madeBy(provenance string, record *skills.Record) string {
	switch {
	case provenance != "agent":
		return provenance
	case record.Managed():
		return "agent"
	case record != nil && record.CreatedBy == skills.ByLearn:
		return "learn"
	}
	return "local"
}

// changed formats the result of a user-initiated skill action.
func changed(message string, err error) (string, error) {
	if err != nil {
		return "", errors.New(strs.Sentence(err.Error()))
	}
	return message, nil
}

// found returns the folder path of a skill, an empty string if archived, or an error if missing.
func found(scope *skills.Scope, name string) (string, error) {
	for _, entry := range present(scope) {
		if entry.Name == name {
			return entry.Dir(), nil
		}
	}
	// An archived folder may carry a timestamp suffix after the name when an earlier copy took the plain one.
	if archived, err := scope.Archived(); err == nil && slices.ContainsFunc(archived, func(folder string) bool {
		stamp, stamped := strings.CutPrefix(folder, name+"-")
		return folder == name || stamped && len(stamp) == 14 && strings.Trim(stamp, "0123456789") == ""
	}) {
		return "", nil
	}
	return "", fmt.Errorf("No skill named %s exists.", name)
}

// manageable verifies that the skill exists and can be managed by the curator.
func manageable(scope *skills.Scope, name string) error {
	if _, err := found(scope, name); err != nil {
		return err
	}
	return scope.Unmanaged(name)
}

// Pin pins or unpins a skill so the curator leaves it untouched.
func (c *Curator) Pin(ctx context.Context, cfg *config.Config, name string, pinned bool) (string, error) {
	scope := c.scope(cfg)
	if err := manageable(scope, name); err != nil {
		return "", err
	}
	message := name + " is no longer pinned."
	if pinned {
		message = name + " is pinned. The curator will leave it untouched."
	}
	return changed(message, scope.SetPinned(skills.As(ctx, skills.ActorUser), name, pinned))
}

// Lock locks or unlocks a skill so the agent cannot modify it.
func (c *Curator) Lock(ctx context.Context, cfg *config.Config, name string, locked bool) (string, error) {
	scope := c.scope(cfg)
	if _, err := found(scope, name); err != nil {
		return "", err
	}
	if err := scope.SetLocked(skills.As(ctx, skills.ActorUser), name, locked); err != nil || !locked {
		return changed(name+" is unlocked. The agent can modify it again.", err)
	}
	// Reports the exact locked folders so re-locking after a move confirms which paths are protected.
	folders, err := scope.Held(name)
	if err != nil {
		return changed("", err)
	}
	if len(folders) == 0 {
		return name + " is locked, but its folder is missing, so nothing will load under that name. Lock it again once the folder returns. The agent " +
			"can no longer modify it.", nil
	}
	return name + " is locked in " + strings.Join(folders, ", ") + ". The agent can no longer modify it.", nil
}

// Adopt marks a skill as agent-owned so the curator manages it.
func (c *Curator) Adopt(ctx context.Context, cfg *config.Config, name string) (string, error) {
	scope := c.scope(cfg)
	if err := manageable(scope, name); err != nil {
		return "", err
	}
	return changed(name+" is now agent-owned and managed by the curator.", scope.Adopt(skills.As(ctx, skills.ActorUser), name))
}

// Archive moves a skill to the archive.
func (c *Curator) Archive(ctx context.Context, cfg *config.Config, name string) (string, error) {
	_, err := c.scope(cfg).Archive(skills.As(ctx, skills.ActorUser), name)
	return changed(name+" is archived. Restore it here any time.", err)
}

// Restore restores a skill from the archive.
func (c *Curator) Restore(ctx context.Context, cfg *config.Config, name string) (string, error) {
	_, err := c.scope(cfg).Restore(skills.As(ctx, skills.ActorUser), name)
	return changed(name+" is restored.", err)
}

// Prune archives managed, unpinned, unreferenced skills unused for at least days (defaulting to the configured threshold).
func (c *Curator) Prune(ctx context.Context, cfg *config.Config, days int, dryRun bool) ([]string, string, error) {
	if days <= 0 {
		days = int(cfg.GetDuration(curatorconfig.ArchiveAfter) / (24 * time.Hour))
	}
	if days < 1 {
		return nil, "", errors.New("Specify at least one day.")
	}
	scope := c.scope(cfg)
	usage, err := scope.Usage()
	if err != nil {
		return nil, "", err
	}
	needed := c.needs(ctx, cfg, scope)
	type idle struct {
		name string
		gone time.Duration
	}
	var unused []idle
	origins := scope.Origins()
	for _, entry := range present(scope) {
		record := usage[entry.Name]
		if record == nil || record.Pinned || record.State == skills.StateArchived || needed.of(entry) {
			continue
		}
		if tended, _ := tends(origins, entry.Name, entry.Dir(), record); !tended {
			continue
		}
		if gone := time.Since(since(record)); gone >= time.Duration(days)*24*time.Hour {
			unused = append(unused, idle{entry.Name, gone})
		}
	}
	slices.SortFunc(unused, func(a, b idle) int { return cmp.Or(cmp.Compare(b.gone, a.gone), cmp.Compare(a.name, b.name)) })
	names := make([]string, len(unused))
	for i, f := range unused {
		names[i] = f.name
	}
	if len(names) == 0 {
		return nil, "No skills have been unused for " + strs.Count(days, "day") + ".", nil
	}
	if dryRun {
		return names, "", nil
	}
	ctx = skills.As(ctx, skills.ActorUser)
	var done, failed []string
	for _, name := range names {
		if _, err := scope.Archive(ctx, name); err != nil {
			failed = append(failed, name)
			continue
		}
		done = append(done, name)
	}
	message := "Archived " + strs.Count(len(done), "skill") + "."
	if len(failed) > 0 {
		message += " Failed: " + strs.And(failed) + "."
	}
	return done, message, nil
}

// expired returns archived skill names older than age, sorted alphabetically.
func expired(scope *skills.Scope, age time.Duration) ([]string, error) {
	archived, err := scope.Archived()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range archived {
		if info, err := os.Stat(filepath.Join(scope.ArchiveDir(), name)); err == nil && time.Since(info.ModTime()) >= age {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// Purge permanently deletes archived skills older than days (defaulting to the configured retention).
func (c *Curator) Purge(ctx context.Context, cfg *config.Config, days int, dryRun bool) ([]string, string, error) {
	if days <= 0 {
		days = int(cfg.GetDuration(curatorconfig.ArchiveTTL) / (24 * time.Hour))
	}
	if days < 1 {
		return nil, "", errors.New("Specify how many days to keep archived skills, or set " + curatorconfig.ArchiveTTL + ".")
	}
	scope := c.scope(cfg)
	names, err := expired(scope, time.Duration(days)*24*time.Hour)
	if err != nil {
		return nil, "", err
	}
	if len(names) == 0 {
		return nil, "No skills were archived more than " + strs.Count(days, "day") + " ago.", nil
	}
	if dryRun {
		usage, _ := scope.Usage()
		marked := make([]string, len(names))
		for i, name := range names {
			marked[i] = name
			skillName := skills.ArchivedName(scope.ArchiveDir(), name)
			if usage[skillName] != nil && usage[skillName].Locked || usage[name] != nil && usage[name].Locked {
				marked[i] = name + " (locked)"
			}
		}
		return marked, "", nil
	}
	ctx = skills.As(ctx, skills.ActorUser)
	var done, failed []string
	for _, name := range names {
		if scope.Purge(ctx, name) != nil {
			failed = append(failed, name)
			continue
		}
		done = append(done, name)
	}
	message := "Deleted " + strs.Count(len(done), "archived skill") + "."
	if cfg.GetBool(skillsconfig.Ledger) && len(done) > 0 {
		message += " Changes can still restore each one."
	}
	if len(failed) > 0 {
		message += " Failed: " + strs.And(failed) + "."
	}
	return done, message, nil
}

// Changes returns change log entries (all skills or a single skill), newest first, up to 200 by default.
func (c *Curator) Changes(cfg *config.Config, skill string, limit int) ([]skills.LogEntry, error) {
	if limit <= 0 {
		limit = changesLimit
	}
	return c.scope(cfg).Entries(skill, limit)
}

// Revert rolls back a single skill change, recording the rollback as a new change, and returns a sentence describing it.
func (c *Curator) Revert(ctx context.Context, cfg *config.Config, id string) (string, error) {
	rolled, err := c.scope(cfg).Rollback(skills.As(ctx, skills.ActorUser), id)
	if err != nil {
		return "", errors.New(strs.Sentence(err.Error()))
	}
	return rolled.Message(), nil
}
