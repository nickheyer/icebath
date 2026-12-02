package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Word of the slash command the verbs are typed after
const Command = "disk-cleanup"

// The words of /disk-cleanup as chats, the screen and the Connect service run them, answered in text a person reads
type Verbs struct {
	config  *config.Config
	cleanup *cleanup.Cleanup
}

// Who runs words of /disk-cleanup: the profile they act on, whether a chat app limits the person to some of its commands, who then runs
// only the verbs that read, and the folder the session works in, which a path typed without its folder is read from
type From struct {
	Profile string
	Limited bool
	Cwd     string
}

// What /disk-cleanup help answers, alpha's words
const guide = "/disk-cleanup — ephemeral-file cleanup\n" +
	"\n" +
	"Subcommands:\n" +
	"  status                     Per-category breakdown + top-10 largest\n" +
	"  dry-run                    Preview what run/deep would delete\n" +
	"  run (or quick)             Run safe cleanup now (no prompts)\n" +
	"  deep                       Run, then list items that need confirmation\n" +
	"  delete <path>              Delete one tracked item that needs confirmation\n" +
	"  track <path> [category]    Manually add a path to tracking\n" +
	"  forget <path>              Stop tracking a path (does not delete)\n" +
	"\n" +
	"Categories: temp | test | research | download | chrome-profile | cron-output | other\n" +
	"\n" +
	"Only what the agent made in the profile's folder, icebath- entries of the temporary folder and the folders set for disk cleanup is\n" +
	"tracked; never a file you changed since, a file a git repository tracks, or what a feature of icebath keeps.\n" +
	"Test files are tracked as the agent writes them and cleaned when its reply ends."

// A verb of /disk-cleanup: its names, what it takes, whether it only reads, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	reads   bool
	run     func(c *call) (string, error)
}

// One run of a verb
type call struct {
	ctx  context.Context
	from From
	cfg  *config.Config
	slash.Given
}

// Every verb of /disk-cleanup, in the order help lists them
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

// Runs the line for who typed it, help when it is empty; what it answered, or an error the person reads
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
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
		return fmt.Sprintf("Unknown subcommand: %s\n\n%s", words[0].Text, guide), nil
	}
	found := v.verbs()[at]
	if from.Limited && !found.reads {
		return "", errors.New("You may only read here: /disk-cleanup " + found.name + " changes what disk cleanup keeps or deletes, which the " +
			"owner of this profile does.")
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

// The path a verb was given, made whole against the session's folder
func (c *call) path() (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Name the path.")
	}
	path := fsx.ExpandHome(c.Words[0])
	if !filepath.IsAbs(path) && c.from.Cwd != "" {
		path = filepath.Join(c.from.Cwd, path)
	}
	return filepath.Clean(path), nil
}

// A word that says disk cleanup is off, in front of what a verb says, while it is
func (c *call) off() string {
	if c.cfg.GetBool(diskcleanupconfig.Enabled) {
		return ""
	}
	return "Disk cleanup is off for this profile, so it tracks nothing new. Turn on Track and clean up in the Disk cleanup settings.\n\n"
}

// The per-category breakdown and the ten largest, as alpha shows them, with what the cleanup freed and when it runs next
func (v *Verbs) status(c *call) (string, error) {
	s, err := v.cleanup.Status(c.cfg)
	if err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("%-20s %6s  %10s", "Category", "Files", "Size"), strings.Repeat("-", 40)}
	for _, t := range s.Categories {
		lines = append(lines, fmt.Sprintf("%-20s %6d  %10s", t.Category, t.Count, cleanup.Size(t.Size)))
	}
	if len(s.Categories) == 0 {
		lines = append(lines, "(nothing tracked yet)")
	}
	lines = append(lines, "", "Top 10 largest tracked files:")
	if len(s.Largest) == 0 {
		lines = append(lines, "  (none)")
	}
	for rank, e := range s.Largest {
		lines = append(lines, fmt.Sprintf("  %2d. %8s  [%s]  %s", rank+1, cleanup.Size(e.Size), e.Category, e.Path))
	}
	lines = append(lines, "", fmt.Sprintf("Freed so far: %s in %s.", cleanup.Size(s.Freed), strs.Count(s.Deleted, "deletion")))
	if s.Last != nil {
		lines = append(lines, fmt.Sprintf("Last run: %s (%s), %s.", s.Last.At.Local().Format(time.DateTime), s.Last.Why, summary(*s.Last)))
	}
	if !s.Next.IsZero() {
		lines = append(lines, "Next scheduled run: "+s.Next.Local().Format(time.DateTime)+".")
	}
	return c.off() + strings.Join(lines, "\n"), nil
}

// What a run did, in alpha's words
func summary(run cleanup.Run) string {
	said := fmt.Sprintf("cleaned %d files + %d empty dirs, freed %s", run.Deleted, run.Folders, cleanup.Size(run.Freed))
	if len(run.Errors) > 0 {
		said += fmt.Sprintf("; %d error(s), see cleanup.log", len(run.Errors))
	}
	return said
}

// A header with the count and size of the items, then a line of each
func block(header string, items []cleanup.Item, indent string) []string {
	header = strings.NewReplacer("{n}", fmt.Sprint(len(items)), "{size}", cleanup.Size(cleanup.Bytes(items))).Replace(header)
	lines := []string{header}
	for _, item := range items {
		lines = append(lines, fmt.Sprintf("%s[%s] %s", indent, item.Category, item.Path))
	}
	return lines
}

// What run and deep would delete, nothing deleted
func (v *Verbs) dryRun(c *call) (string, error) {
	plan, err := v.cleanup.Plan(c.ctx, c.cfg)
	if err != nil {
		return "", err
	}
	auto, ask := plan.Of(cleanup.Auto), plan.Of(cleanup.Ask)
	lines := []string{"Dry-run preview (nothing deleted):"}
	lines = append(lines, block("  Auto-delete : {n} files ({size})", auto, "    ")...)
	lines = append(lines, block("  Needs prompt: {n} files ({size})", ask, "    ")...)
	if dropped := plan.Of(cleanup.Drop); len(dropped) > 0 {
		lines = append(lines, fmt.Sprintf("  Never deleted, dropped from tracking: %d", len(dropped)))
		for _, item := range dropped {
			lines = append(lines, "    "+item.Path+": "+item.Why)
		}
	}
	lines = append(lines, "", "  Total potential: "+cleanup.Size(cleanup.Bytes(auto)+cleanup.Bytes(ask)))
	return c.off() + strings.Join(lines, "\n"), nil
}

func (v *Verbs) run(c *call) (string, error) {
	run, err := v.cleanup.Run(c.ctx, c.cfg, cleanup.ByPerson)
	if err != nil {
		return "", err
	}
	return "[disk-cleanup] " + strs.Capital(summary(run)) + ".", nil
}

// Runs the cleanup, then lists what waits for a person to say so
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
		lines = append(lines, block("\n{n} item(s) need confirmation ({size}):", ask, "  ")...)
		lines = append(lines, "\nRun `/disk-cleanup delete <path>` to delete one, or `/disk-cleanup forget <path>` to skip it.")
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) delete(c *call) (string, error) {
	path, err := c.path()
	if err != nil {
		return "", err
	}
	run, err := v.cleanup.Delete(c.ctx, c.cfg, path)
	if err != nil {
		return "", err
	}
	switch {
	case run.Deleted > 0:
		return "Deleted " + path + ", freed " + cleanup.Size(run.Freed) + ".", nil
	case len(run.Errors) > 0:
		return "", errors.New("Could not delete " + path + ": " + strings.TrimPrefix(run.Errors[0], path+": ") + ".")
	case len(run.Kept) > 0:
		return "Not deleted, and no longer tracked: " + run.Kept[0], nil
	}
	return path + " is gone already, so it is no longer tracked.", nil
}

func (v *Verbs) track(c *call) (string, error) {
	path, err := c.path()
	if err != nil {
		return "", err
	}
	category := ""
	if len(c.Words) > 1 {
		if category = strings.ToLower(c.Words[1]); !slices.Contains(cleanup.Categories, category) {
			return fmt.Sprintf("Unknown category %q. Allowed: %s", category, strings.Join(cleanup.Categories, ", ")), nil
		}
	}
	entry, fresh, err := v.cleanup.Track(c.ctx, c.cfg, path, category, "manual", "", c.from.Cwd)
	if err != nil {
		return "", err
	}
	switch {
	case fresh:
		return fmt.Sprintf("Tracked %s as %q.", path, entry.Category), nil
	case entry.Path != "":
		return fmt.Sprintf("Already tracked: %s (%s).", path, entry.Category), nil
	}
	return "Not tracked (missing, outside the folders disk cleanup may clean in, or never disk cleanup's to delete): " + path +
		". /disk-cleanup status and cleanup.log say more.", nil
}

func (v *Verbs) forget(c *call) (string, error) {
	path, err := c.path()
	if err != nil {
		return "", err
	}
	n, err := v.cleanup.Forget(c.ctx, c.cfg, path)
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "Not found in tracking: " + path, nil
	}
	return fmt.Sprintf("Removed %s for %s.", strs.Count(n, "tracking entry"), path), nil
}
