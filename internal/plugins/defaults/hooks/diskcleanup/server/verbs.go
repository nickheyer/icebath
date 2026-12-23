package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Command is the /disk-cleanup slash command name.
const Command = "disk-cleanup"

// Usage is what /disk-cleanup takes after its name.
const Usage = "[@profile] [status | dry-run | run | deep | delete <path> | track <path> [category] | forget <path> | help]"

// Verbs handles the /disk-cleanup verbs for slash commands and RPCs.
type Verbs struct {
	config  *config.Config
	cleanup *cleanup.Cleanup
}

// From describes the caller: the target profile, whether verbs that change anything are refused, and the working folder relative
// paths are taken from.
type From struct {
	Profile string
	Limited bool
	Cwd     string
}

// guide is the /disk-cleanup help text.
const guide = "/disk-cleanup: remove temporary files\n" +
	"\n" +
	"  status                   Show category totals and the ten largest items\n" +
	"  dry-run                  Preview cleanup candidates\n" +
	"  run (or quick)           Clean eligible files without prompting\n" +
	"  deep                     Clean eligible files and list items needing confirmation\n" +
	"  delete <path>            Delete a tracked item, such as one that requires confirmation\n" +
	"  track <path> [category]  Track a path by hand\n" +
	"  forget <path>            Stop tracking a path without deleting it\n" +
	"\n" +
	"Categories: temp | test | research | download | chrome-profile | cron-output | other\n" +
	"\n" +
	"Start with @profile to act on another profile.\n" +
	"Cleanup tracks agent-created files in the profile folder, icebath- entries in the temporary folder, and configured cleanup folders. " +
	"It excludes files you have since changed, Git-tracked files and files managed by icebath features.\n" +
	"Agent-created test files are tracked as they are written and cleaned when the reply ends."

// verb defines one /disk-cleanup verb.
type verb struct {
	name    string
	aliases []string
	usage   string
	reads   bool
	run     func(c *call) (string, error)
}

// call stores parsed state for a single verb invocation.
type call struct {
	ctx  context.Context
	from From
	cfg  *config.Config
	slash.Given
}

// invalid marks an error about the request itself rather than about the state of the profile or the server's computer.
type invalid struct{ error }

// headings maps each disposition to the heading shown above its items, built on first use.
var headings = sync.OnceValue(func() map[string]string {
	return map[string]string{cleanup.Auto: "Due for next cleanup", cleanup.Ask: "Requires confirmation", cleanup.Keep: "Retained until due",
		cleanup.Drop: "Excluded, dropped on next run", cleanup.Gone: "Missing on disk"}
})

// categories maps each category to a description of its files, built on first use.
var categories = sync.OnceValue(func() map[string]string {
	return map[string]string{cleanup.Temp: "temporary files and caches", cleanup.Test: "test and scratch scripts",
		cleanup.Research: "saved research", cleanup.Download: "downloads", cleanup.Browser: "browser profiles",
		cleanup.CronOutput: "scheduled job output", cleanup.Other: "anything else"}
})

// triggers maps each run trigger to the words a status line shows for it, built on first use.
var triggers = sync.OnceValue(func() map[string]string {
	return map[string]string{cleanup.BySessionEnd: "after a reply", cleanup.BySchedule: "on schedule", cleanup.ByPerson: "on request"}
})

// verbs returns all supported /disk-cleanup verbs.
func (v *Verbs) verbs() []verb {
	return []verb{
		{name: "status", reads: true, usage: "status", run: v.status},
		{name: "dry-run", aliases: []string{"preview"}, reads: true, usage: "dry-run", run: v.dryRun},
		{name: "run", aliases: []string{"quick"}, usage: "run", run: v.run},
		{name: "deep", usage: "deep", run: v.deep},
		{name: "delete", usage: "delete <path>", run: v.delete},
		{name: "track", usage: "track <path> [category]", run: v.track},
		{name: "forget", usage: "forget <path>", run: v.forget},
		{name: "help", reads: true, usage: "help", run: func(*call) (string, error) { return guide, nil }},
	}
}

// Run parses and executes the words after /disk-cleanup. Words that start with "@profile" act on that profile.
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
	}
	if named, rest := profile.Split(line); named != "" {
		if cfg, err = views.Profile(ctx, v.config, named); err != nil {
			return "", err
		}
		line = rest
	}
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) == 0 || slash.Helping(words[0].Text) {
		return guide, nil
	}
	name := strings.ToLower(words[0].Text)
	at := slices.IndexFunc(v.verbs(), func(found verb) bool { return found.name == name || slices.Contains(found.aliases, name) })
	if at < 0 {
		return "", slash.Wrong(Command, Usage, fmt.Sprintf("Unknown /disk-cleanup command %s. Run /disk-cleanup help for a list.",
			strs.Typed(words[0].Text)))
	}
	found := v.verbs()[at]
	if from.Limited && !found.reads {
		return "", errors.New("Read-only access here: /disk-cleanup " + found.name + " modifies tracked files and requires profile owner access.")
	}
	if slash.Asked(words[1:], 0) {
		return "/disk-cleanup " + found.usage, nil
	}
	given, err := slash.Parse(Command, found.name, found.usage, slash.Options{}, line, words[1:])
	if err != nil {
		return "", err
	}
	return found.run(&call{ctx: ctx, from: from, cfg: cfg, Given: given})
}

// path returns the required path argument.
func (c *call) path() (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Path is required.")
	}
	return c.Words[0], nil
}

// resolve returns path made absolute and clean with its links followed, as the tracking record holds paths: a leading ~ is the server's
// home folder and a relative path is taken from cwd. An empty path, and a relative path with no cwd, are refused.
func resolve(path, cwd string) (string, error) {
	if path = strings.TrimSpace(path); path == "" {
		return "", invalid{errors.New("Give the path to a tracked file or folder.")}
	}
	path = fsx.ExpandHome(path)
	if !filepath.IsAbs(path) {
		if cwd = strings.TrimSpace(cwd); cwd == "" {
			return "", invalid{fmt.Errorf("%s is a relative path. Give the full path on the server's computer, or a folder to "+
				"resolve it against.", path)}
		}
		path = filepath.Join(fsx.ExpandHome(cwd), path)
	}
	return fsx.Resolved(filepath.Clean(path)), nil
}

// off returns a notice prefix when disk cleanup tracking is disabled.
func off(cfg *config.Config) string {
	if cfg.GetBool(diskcleanupconfig.Enabled) {
		return ""
	}
	return "Disk cleanup is off for this profile, so new files are not tracked. Turn on Tracking in Disk cleanup settings."
}

// Standing is disk cleanup in one profile: the record's totals, the plan for every tracked path and the texts a client shows.
type Standing struct {
	cleanup.Status
	// Every tracked path with its disposition, grouped in the order of cleanup.Dues and in tracking order within a group.
	Items []cleanup.Item
	// Total bytes over every tracked path, as measured now.
	Total int64
	// Paths the next run deletes and the bytes it frees.
	AutoCount int
	AutoSize  int64
	// Paths that require confirmation, and their total size in bytes.
	AskCount int
	AskSize  int64
	// A cleanup run for the profile is in progress.
	Running bool
	// The status in sentences.
	Said string
	// Question to ask before Run, empty when nothing is due.
	Question string
	// Next moment the plan can change with nothing else happening: a tracked path grows a day older or a scheduled run falls due.
	// Zero when nothing waits.
	Wake time.Time
}

// Standing returns disk cleanup in cfg's profile.
func (v *Verbs) Standing(ctx context.Context, cfg *config.Config) (Standing, error) {
	status, err := v.cleanup.Status(cfg)
	if err != nil {
		return Standing{}, err
	}
	plan, err := v.cleanup.Plan(ctx, cfg)
	if err != nil {
		return Standing{}, err
	}
	s := Standing{Status: status, Running: v.cleanup.Busy(cfg.Profile()), Wake: plan.Older()}
	if !status.Next.IsZero() && (s.Wake.IsZero() || status.Next.Before(s.Wake)) {
		s.Wake = status.Next
	}
	for _, due := range cleanup.Dues {
		s.Items = append(s.Items, plan.Of(due)...)
	}
	for _, item := range s.Items {
		s.Total += item.Size
		switch item.Due {
		case cleanup.Auto:
			s.AutoCount++
			s.AutoSize += item.Size
		case cleanup.Ask:
			s.AskCount++
			s.AskSize += item.Size
		}
	}
	if s.AutoCount > 0 {
		s.Question = "Delete " + strs.Count(s.AutoCount, "due path") + ", freeing " + cleanup.Size(s.AutoSize) + "?"
	}
	s.Said = s.said(cfg)
	return s, nil
}

// said is the status of s in sentences.
func (s Standing) said(cfg *config.Config) string {
	var parts []string
	if notice := off(cfg); notice != "" {
		parts = append(parts, notice)
	}
	if len(s.Items) == 0 {
		parts = append(parts, "Nothing is tracked.")
	} else {
		parts = append(parts, "Tracking "+strs.Count(len(s.Items), "path")+", "+cleanup.Size(s.Total)+" in all.")
		if s.AutoCount > 0 {
			parts = append(parts, "The next run deletes "+strs.Count(s.AutoCount, "path")+" and frees "+cleanup.Size(s.AutoSize)+".")
		} else {
			parts = append(parts, "Nothing is due now.")
		}
	}
	if s.AskCount > 0 {
		parts = append(parts, strs.Count(s.AskCount, "path")+" "+verbFor(s.AskCount, "requires", "require")+" confirmation, "+
			cleanup.Size(s.AskSize)+" in all. /disk-cleanup delete <path> deletes a path that waits.")
	}
	if s.DueNow {
		parts = append(parts, "A scheduled run is due now.")
	}
	if s.Running {
		parts = append(parts, "A cleanup run is in progress.")
	}
	return strings.Join(parts, " ")
}

// verbFor returns the singular form of a verb when n is 1, and the plural form otherwise.
func verbFor(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// shown returns path with the server's home folder written as ~.
func shown(path string) string {
	return fsx.Tilde(path)
}

// question is what to ask a person before deleting item, empty when Delete does not apply to it.
func question(item cleanup.Item) string {
	if !cleanup.Deletable(item.Due) {
		return ""
	}
	return "Delete " + shown(item.Path) + ", " + cleanup.Size(item.Size) + "?"
}

// note is the sentence about why item is never deleted or is missing on disk. It is empty when item is deletable.
func note(item cleanup.Item) string {
	switch item.Due {
	case cleanup.Drop:
		return "Never deleted: " + item.Why + ". The next run stops tracking it."
	case cleanup.Gone:
		return "Missing on disk. The next run stops tracking it."
	}
	return ""
}

// about is the size and age of item in words, such as "1.2 MB, 3 days old".
func about(item cleanup.Item) string {
	return cleanup.Size(item.Size) + ", " + strs.Count(item.Days, "day") + " old"
}

// summary is the sentence about a finished run, naming log as the file with the reasons of failed deletions.
func summary(run cleanup.Run, log string) string {
	if run.Deleted == 0 && run.Folders == 0 && len(run.Errors) == 0 {
		said := "Nothing was due, so nothing was deleted."
		if kept := len(run.Kept); kept > 0 {
			said += " " + strs.Count(kept, "protected path") + " left tracking."
		}
		return said
	}
	said := fmt.Sprintf("Deleted %s and %s, freed %s.", strs.Count(run.Deleted, "path"), strs.Count(run.Folders, "empty folder"),
		cleanup.Size(run.Freed))
	if failed := len(run.Errors); failed > 0 {
		said += " " + strs.Count(failed, "deletion") + " failed. " + log + " has the reasons."
	}
	return said
}

// Sweep runs a cleanup of cfg's profile and returns the run with a sentence about it.
func (v *Verbs) Sweep(ctx context.Context, cfg *config.Config) (cleanup.Run, string, error) {
	run, err := v.cleanup.Run(ctx, cfg, cleanup.ByPerson)
	if err != nil {
		return cleanup.Run{}, "", err
	}
	return run, summary(run, cleanup.LogPath(cfg)), nil
}

// Delete deletes the tracked path, taken from cwd when relative, and returns the run with a sentence about it.
func (v *Verbs) Delete(ctx context.Context, cfg *config.Config, path, cwd string) (cleanup.Run, string, error) {
	resolved, err := resolve(path, cwd)
	if err != nil {
		return cleanup.Run{}, "", err
	}
	run, err := v.cleanup.Delete(ctx, cfg, resolved)
	if err != nil {
		return cleanup.Run{}, "", err
	}
	switch {
	case run.Deleted > 0:
		return run, "Deleted " + shown(resolved) + ", freed " + cleanup.Size(run.Freed) + ".", nil
	case len(run.Errors) > 0:
		return run, "", errors.New("Could not delete " + resolved + ": " + strs.Sentence(strings.TrimPrefix(run.Errors[0], resolved+": ")) +
			" " + cleanup.LogPath(cfg) + " has the details.")
	case len(run.Kept) > 0:
		return run, "Not deleted, and no longer tracked: " + run.Kept[0], nil
	}
	return run, shown(resolved) + " no longer exists and was removed from tracking.", nil
}

// Track tracks the path, taken from cwd when relative, under category, or under the category its place and name suggest when
// category is empty. It returns what Track did with a sentence about it. An unknown category is refused.
func (v *Verbs) Track(ctx context.Context, cfg *config.Config, path, category, cwd string) (cleanup.Tracking, string, error) {
	resolved, err := resolve(path, cwd)
	if err != nil {
		return cleanup.Tracking{}, "", err
	}
	if category = strings.ToLower(strings.TrimSpace(category)); category != "" && !slices.Contains(cleanup.Categories, category) {
		return cleanup.Tracking{}, "", invalid{fmt.Errorf("Unknown category %s. Use one of %s.", strs.Typed(category),
			strs.Or(cleanup.Categories))}
	}
	tracked, err := v.cleanup.Track(ctx, cfg, resolved, category, cleanup.ByHand, "", fsx.ExpandHome(strings.TrimSpace(cwd)))
	if err != nil {
		return cleanup.Tracking{}, "", err
	}
	switch {
	case tracked.Fresh:
		return tracked, "Tracked " + shown(tracked.Entry.Path) + " as " + tracked.Entry.Category + ".", nil
	case tracked.Entry.Path != "":
		return tracked, "Already tracked: " + shown(tracked.Entry.Path) + ", as " + tracked.Entry.Category + ".", nil
	}
	return tracked, "Disk cleanup does not track " + shown(resolved) + ": " + tracked.Why + ".", nil
}

// Forget stops tracking the path, taken from cwd when relative, and returns how many entries went with a sentence about it.
func (v *Verbs) Forget(ctx context.Context, cfg *config.Config, path, cwd string) (int, string, error) {
	resolved, err := resolve(path, cwd)
	if err != nil {
		return 0, "", err
	}
	removed, err := v.cleanup.Forget(ctx, cfg, resolved)
	if err != nil {
		return 0, "", err
	}
	if removed == 0 {
		return 0, "Disk cleanup does not track " + shown(resolved) + ".", nil
	}
	return removed, "Disk cleanup no longer tracks " + shown(resolved) + ".", nil
}

// status formats category totals, the ten largest tracked files, and recent run details.
func (v *Verbs) status(c *call) (string, error) {
	s, err := v.cleanup.Status(c.cfg)
	if err != nil {
		return "", err
	}
	var lines []string
	if notice := off(c.cfg); notice != "" {
		lines = append(lines, notice, "")
	}
	lines = append(lines, fmt.Sprintf("%-20s %6s  %10s", "Category", "Files", "Size"), strings.Repeat("-", 40))
	for _, t := range s.Categories {
		lines = append(lines, fmt.Sprintf("%-20s %6d  %10s", t.Category, t.Count, cleanup.Size(t.Size)))
	}
	if len(s.Categories) == 0 {
		lines = append(lines, "Nothing is tracked yet.")
	}
	lines = append(lines, "", "Top 10 largest tracked files:")
	if len(s.Largest) == 0 {
		lines = append(lines, "  None.")
	}
	for rank, e := range s.Largest {
		lines = append(lines, fmt.Sprintf("  %2d. %8s  [%s]  %s", rank+1, cleanup.Size(e.Size), e.Category, e.Path))
	}
	lines = append(lines, "", fmt.Sprintf("Freed so far: %s in %s.", cleanup.Size(s.Freed), strs.Count(s.Deleted, "deletion")))
	if s.Last != nil {
		lines = append(lines, fmt.Sprintf("Last run: %s, %s. %s", s.Last.At.Local().Format(time.DateTime),
			cmp.Or(triggers()[s.Last.Why], s.Last.Why), summary(*s.Last, cleanup.LogPath(c.cfg))))
	}
	switch {
	case s.DueNow:
		lines = append(lines, "A scheduled run is due now.")
	case !s.Next.IsZero():
		lines = append(lines, "Next scheduled run: "+s.Next.Local().Format(time.DateTime)+".")
	}
	return strings.Join(lines, "\n"), nil
}

// block formats a titled list of cleanup items.
func block(header string, items []cleanup.Item, indent string) []string {
	header = strings.NewReplacer("{n}", fmt.Sprint(len(items)), "{size}", cleanup.Size(cleanup.Bytes(items))).Replace(header)
	lines := []string{header}
	for _, item := range items {
		lines = append(lines, fmt.Sprintf("%s[%s] %s", indent, item.Category, item.Path))
	}
	return lines
}

// dryRun previews files eligible for deletion without modifying disk.
func (v *Verbs) dryRun(c *call) (string, error) {
	plan, err := v.cleanup.Plan(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	auto, ask := plan.Of(cleanup.Auto), plan.Of(cleanup.Ask)
	var lines []string
	if notice := off(c.cfg); notice != "" {
		lines = append(lines, notice, "")
	}
	lines = append(lines, "Dry-run preview, nothing deleted:")
	lines = append(lines, block("  Auto-delete : {n} files, {size}", auto, "    ")...)
	lines = append(lines, block("  Needs prompt: {n} files, {size}", ask, "    ")...)
	if dropped := plan.Of(cleanup.Drop); len(dropped) > 0 {
		lines = append(lines, fmt.Sprintf("  Never deleted, dropped from tracking: %d", len(dropped)))
		for _, item := range dropped {
			lines = append(lines, "    "+item.Path+": "+item.Why)
		}
	}
	lines = append(lines, "", "  Total potential: "+cleanup.Size(cleanup.Bytes(auto)+cleanup.Bytes(ask)))
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) run(c *call) (string, error) {
	_, said, err := v.Sweep(c.ctx, c.cfg)
	return said, err
}

// deep runs automatic cleanup and lists items requiring manual confirmation.
func (v *Verbs) deep(c *call) (string, error) {
	said, err := v.run(c)
	if err != nil {
		return "", err
	}
	plan, err := v.cleanup.Plan(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	lines := []string{said}
	if ask := plan.Of(cleanup.Ask); len(ask) > 0 {
		lines = append(lines, block("\n{n} items need confirmation, {size}:", ask, "  ")...)
		lines = append(lines, "\nRun `/disk-cleanup delete <path>` to delete an item, or `/disk-cleanup forget <path>` to skip it.")
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) delete(c *call) (string, error) {
	path, err := c.path()
	if err != nil {
		return "", err
	}
	_, said, err := v.Delete(c.ctx, c.cfg, path, c.from.Cwd)
	return said, err
}

func (v *Verbs) track(c *call) (string, error) {
	path, err := c.path()
	if err != nil {
		return "", err
	}
	category := ""
	if len(c.Words) > 1 {
		category = c.Words[1]
	}
	_, said, err := v.Track(c.ctx, c.cfg, path, category, c.from.Cwd)
	return said, err
}

func (v *Verbs) forget(c *call) (string, error) {
	path, err := c.path()
	if err != nil {
		return "", err
	}
	_, said, err := v.Forget(c.ctx, c.cfg, path, c.from.Cwd)
	return said, err
}

// Values completes the category for /disk-cleanup track and the tracked path for /disk-cleanup delete and forget.
func (v *Verbs) Values(ctx context.Context, ask slash.Ask) []slash.Value {
	switch strings.ToLower(ask.Hole) {
	case "category":
		out := make([]slash.Value, len(cleanup.Categories))
		for i, category := range cleanup.Categories {
			out[i] = slash.Value{Text: category, About: categories()[category]}
		}
		return out
	case "path":
		cfg, words := ask.Config, ask.Words
		if len(words) > 0 && strings.HasPrefix(words[0], "@") {
			reached, err := views.Profile(ctx, v.config, strings.TrimPrefix(words[0], "@"))
			if err != nil {
				return nil
			}
			cfg, words = reached, words[1:]
		}
		if cfg == nil || len(words) == 0 || !slices.Contains([]string{"delete", "forget"}, strings.ToLower(words[0])) {
			return nil
		}
		record, err := v.cleanup.Load(cfg)
		if err != nil {
			return nil
		}
		out := make([]slash.Value, 0, len(record.Entries))
		for _, entry := range record.Entries {
			out = append(out, slash.Value{Text: strs.Quote(entry.Path), About: entry.Category + ", " + cleanup.Size(entry.Size)})
		}
		return out
	}
	return nil
}
