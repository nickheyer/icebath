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

	"github.com/nickheyer/icebath/v2/internal/config"
	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Changes answered when the request names no number
const changesLimit = 200

// A skill of the profile as the curator sees it
type Skill struct {
	Name, Description, State, Provenance string
	LastActive                           time.Time
	Uses, Views, Patches                 int64
	Pinned, Locked                       bool
	// The curator may manage it, tends it, and something else loads it by name so it never archives or merges it
	Eligible, Tended, Needed bool
}

// Every skill of the profile with its record, the archived ones last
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
	// The lock, the built in names, the skill folders and the archive are read once for every skill asked about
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
		record := usage[name]
		provenance, _ := origins.Provenance(name)
		provenance = madeBy(provenance, record)
		skill := Skill{Name: name, State: skills.StateArchived, Provenance: provenance, Eligible: true, Tended: record.Managed(),
			Needed: needed[strings.ToLower(name)]}
		fill(&skill, record)
		skill.State = skills.StateArchived
		out = append(out, skill)
		listed[name] = true
	}
	return out, nil
}

// Who made a skill of the profile's own folder, which the origins give as agent, as its record says: agent for one the agent wrote or the
// person adopted, learn for one made with /learn, local for another. A skill from anywhere else keeps where it comes from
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

// The message when the change of a skill the user made went through, otherwise why it did not
func changed(message string, err error) (string, error) {
	if err != nil {
		return "", errors.New(strs.Sentence(err.Error()))
	}
	return message, nil
}

// Folder of the skill of the name the profile has, none for one in its archive. An error saying so when it has none
func found(scope *skills.Scope, name string) (string, error) {
	for _, entry := range present(scope) {
		if entry.Name == name {
			return entry.Dir(), nil
		}
	}
	if archived, err := scope.Archived(); err == nil && slices.Contains(archived, name) {
		return "", nil
	}
	return "", fmt.Errorf("There is no skill named %s.", name)
}

// The skill of the name that the curator may manage. An error saying why it may not when it is not one
func manageable(scope *skills.Scope, name string) error {
	if _, err := found(scope, name); err != nil {
		return err
	}
	return scope.Unmanaged(name)
}

// Pins the skill, so the curator leaves it as it is, or unpins it
func (c *Curator) Pin(ctx context.Context, cfg *config.Config, name string, pinned bool) (string, error) {
	scope := c.scope(cfg)
	if err := manageable(scope, name); err != nil {
		return "", err
	}
	message := name + " is no longer pinned."
	if pinned {
		message = name + " is pinned. The curator leaves it as it is."
	}
	return changed(message, scope.SetPinned(skills.As(ctx, skills.ActorUser), name, pinned))
}

// Locks the skill, so the agent can't change it, or unlocks it
func (c *Curator) Lock(ctx context.Context, cfg *config.Config, name string, locked bool) (string, error) {
	scope := c.scope(cfg)
	if _, err := found(scope, name); err != nil {
		return "", err
	}
	message := name + " is unlocked. The agent may change it again."
	if locked {
		message = name + " is locked. The agent can no longer change it."
	}
	return changed(message, scope.SetLocked(skills.As(ctx, skills.ActorUser), name, locked))
}

// Makes the skill the agent's own, so the curator tends it
func (c *Curator) Adopt(ctx context.Context, cfg *config.Config, name string) (string, error) {
	scope := c.scope(cfg)
	if err := manageable(scope, name); err != nil {
		return "", err
	}
	return changed(name+" is now the agent's own, so the curator tends it.", scope.Adopt(skills.As(ctx, skills.ActorUser), name))
}

// Moves the skill to the archive
func (c *Curator) Archive(ctx context.Context, cfg *config.Config, name string) (string, error) {
	_, err := c.scope(cfg).Archive(skills.As(ctx, skills.ActorUser), name)
	return changed(name+" is archived. Restore it here any time.", err)
}

// Brings the skill back from the archive
func (c *Curator) Restore(ctx context.Context, cfg *config.Config, name string) (string, error) {
	_, err := c.scope(cfg).Restore(skills.As(ctx, skills.ActorUser), name)
	return changed(name+" is back.", err)
}

// Archives the skills the curator tends that nobody used for the days, neither pinned nor loaded by something else, longest idle first;
// days 0 takes what the settings say. A dry run only names them
func (c *Curator) Prune(ctx context.Context, cfg *config.Config, days int, dryRun bool) ([]string, string, error) {
	if days <= 0 {
		days = int(cfg.GetDuration(curatorconfig.ArchiveAfter) / (24 * time.Hour))
	}
	if days < 1 {
		return nil, "", errors.New("Name at least one day.")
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
		return nil, "No skill went unused for " + strs.Count(days, "day") + ".", nil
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
		message += " These stayed: " + strs.And(failed) + "."
	}
	return done, message, nil
}

// Archived skills of the scope put in the archive at least the length given ago, by name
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

// Deletes the archived skills older than the days for good. Days 0 takes what the settings say. A dry run only names them
func (c *Curator) Purge(ctx context.Context, cfg *config.Config, days int, dryRun bool) ([]string, string, error) {
	if days <= 0 {
		days = int(cfg.GetDuration(curatorconfig.ArchiveTTL) / (24 * time.Hour))
	}
	if days < 1 {
		return nil, "", errors.New("Name how many days an archived skill is kept, or set Delete in the options.")
	}
	scope := c.scope(cfg)
	names, err := expired(scope, time.Duration(days)*24*time.Hour)
	if err != nil {
		return nil, "", err
	}
	if len(names) == 0 {
		return nil, "No skill was archived more than " + strs.Count(days, "day") + " ago.", nil
	}
	if dryRun {
		return names, "", nil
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
		message += " Changes can still bring each one back."
	}
	if len(failed) > 0 {
		message += " These stayed: " + strs.And(failed) + "."
	}
	return done, message, nil
}

// Changes made to the skills, of one skill when named, newest first, the newest 200 when no limit is given
func (c *Curator) Changes(cfg *config.Config, skill string, limit int) ([]skills.LogEntry, error) {
	if limit <= 0 {
		limit = changesLimit
	}
	return c.scope(cfg).Entries(skill, limit)
}

// Takes one change to the skills back, what is there now kept as a change of its own
func (c *Curator) Revert(ctx context.Context, cfg *config.Config, id string) error {
	if err := c.scope(cfg).Rollback(skills.As(ctx, skills.ActorUser), id); err != nil {
		return errors.New(strs.Sentence(err.Error()))
	}
	return nil
}
