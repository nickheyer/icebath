package server

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	checkpointsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage is how /checkpoints is called.
const Usage = "[@profile] [status | prune [--dry-run] [--keep-orphans] [--retention-days <days>] [--max-size-mb <MB>] | " +
	"prune orphans <hash>... | clear [--yes] | clear-legacy [--yes]]"

// guide is what /checkpoints help answers.
const guide = "**/checkpoints** - the file checkpoints /rollback restores, and the space they take.\n" +
	"\n" +
	"  `/checkpoints`                    How much space checkpoints take, and for which folders\n" +
	"  `/checkpoints prune`              Delete old checkpoints and fit the store to its size limit\n" +
	"  `--dry-run`                       Show what prune would delete, and delete nothing\n" +
	"  `--retention-days <days>`, `--max-size-mb <MB>`  Use these instead of the Checkpoints settings\n" +
	"  `--keep-orphans`                  Leave out the list of folders that are gone\n" +
	"  `/checkpoints prune orphans <hash>...`  Also delete the checkpoints of these folders that are gone\n" +
	"  `/checkpoints clear --yes`        Delete every checkpoint of the profile\n" +
	"  `/checkpoints clear-legacy --yes` Delete what the older checkpoint format left\n" +
	"\n" +
	"A folder looks gone when its project was deleted, and also while its drive, network share or VPN is disconnected, so prune never " +
	"deletes the checkpoints of a gone folder until you name it."

// Verbs runs the /checkpoints verbs that change the store, through the same work CheckpointService does.
type Verbs struct {
	service *service
}

// failed turns the error of a CheckpointService call into the sentence /checkpoints answers with.
func failed(err error) error {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return errors.New(refused.Message())
	}
	return err
}

// Run answers /checkpoints line for cfg's profile, except its status, which the caller answers.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	parse := func(takes slash.Options) (slash.Given, error) {
		return slash.Parse("checkpoints", verb, Usage, takes, line, words)
	}
	switch verb {
	case "help", "-h", "--help", "?":
		return guide, nil
	case "prune":
		given, err := parse(slash.Options{Flags: "dry-run keep-orphans", Values: "retention-days max-size-mb"})
		if err != nil {
			return "", err
		}
		return v.prune(ctx, cfg, given)
	case "clear":
		given, err := parse(slash.Options{Flags: "yes"})
		if err != nil {
			return "", err
		}
		return v.clear(ctx, cfg, given.Has("yes"))
	case "clear-legacy":
		given, err := parse(slash.Options{Flags: "yes"})
		if err != nil {
			return "", err
		}
		return v.clearLegacy(ctx, cfg, given.Has("yes"))
	}
	return "", slash.Wrong("checkpoints", Usage, "Unknown /checkpoints command "+strs.Typed(verb)+". Run /checkpoints help for what it does.")
}

// folder names the folder a project's checkpoints were saved for.
func folder(project *checkpointsv1.Project) string {
	if project.GetWorkdir() == "" {
		return "an unknown folder"
	}
	return project.GetWorkdir()
}

// described returns one line about a project and its checkpoints.
func described(project *checkpointsv1.Project) string {
	line := "- `" + project.GetHash() + "` " + folder(project) + ", " + strs.Count(int(project.GetCommits()), "checkpoint")
	if touched := project.GetTouched(); touched != nil {
		line += ", last saved " + strs.When(touched.AsTime())
	}
	return line
}

// number reads the value of option name as a whole number of 0 or more, or nil when the option was not given.
func number(given slash.Given, name, unit string) (*int32, error) {
	text := given.Value(name)
	if !given.Has(name) {
		return nil, nil
	}
	n, err := strconv.ParseInt(text, 10, 32)
	if err != nil || n < 0 {
		return nil, given.Wrong("--" + name + " takes a whole number of " + unit + ", 0 or more.")
	}
	value := int32(n)
	return &value, nil
}

// prune deletes old checkpoints of cfg's profile and fits the store to its limit, and lists the folders that are gone, whose checkpoints
// go only once they are named after "orphans".
func (v *Verbs) prune(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	request := &checkpointsv1.PruneRequest{Profile: cfg.Profile(), DryRun: given.Has("dry-run")}
	var err error
	if request.RetentionDays, err = number(given, "retention-days", "days"); err != nil {
		return "", err
	}
	if request.MaxSizeMb, err = number(given, "max-size-mb", "megabytes"); err != nil {
		return "", err
	}
	if len(given.Words) > 0 {
		if strings.ToLower(given.Words[0]) != "orphans" || len(given.Words) == 1 {
			return "", given.Wrong("Name the folders that are gone as /checkpoints prune orphans <hash>..., with the hashes prune lists.")
		}
		confirmed, err := v.orphans(ctx, cfg, given, given.Words[1:])
		if err != nil {
			return "", err
		}
		request.Confirmed = confirmed
	}
	pruned, err := v.service.Prune(ctx, request)
	if err != nil {
		return "", failed(err)
	}
	limit := "no size limit"
	if pruned.GetMaxSizeMb() > 0 {
		limit = "a limit of " + strs.Size(float64(pruned.GetMaxSizeMb())*1024*1024)
	}
	age := "no age limit"
	if pruned.GetRetentionDays() > 0 {
		age = "checkpoints older than " + strs.Count(int(pruned.GetRetentionDays()), "day")
	}
	var out []string
	if request.GetDryRun() {
		out = append(out, "A prune with "+age+" and "+limit+" would delete, and nothing was deleted:")
	} else {
		out = append(out, "Pruned with "+age+" and "+limit+".")
	}
	for _, project := range pruned.GetDeleted() {
		out = append(out, described(project))
	}
	if request.GetDryRun() {
		if len(pruned.GetDeleted()) == 0 {
			out = append(out, "No project.")
		}
		if over := pruned.GetOver(); over > 0 {
			out = append(out, "The store is "+strs.Bytes(over)+" over its limit, so the oldest checkpoints of each project would go too, "+
				"keeping each project's newest.")
		}
		if freed := pruned.GetFreed(); freed > 0 {
			out = append(out, "Old archives would free "+strs.Bytes(freed)+".")
		}
	} else {
		out = append(out, "Checked "+strs.Count(int(pruned.GetScanned()), "project")+": "+strs.Number(float64(pruned.GetOrphans()))+
			" gone, "+strs.Number(float64(pruned.GetStale()))+" old, "+strs.Bytes(pruned.GetFreed())+" freed.")
		if pruned.GetErrors() > 0 {
			out = append(out, "⚠ "+strs.Capital(strs.Count(int(pruned.GetErrors()), "deletion"))+" failed. The icebath log says why.")
		}
	}
	if missing := pruned.GetMissing(); len(missing) > 0 {
		if given.Has("keep-orphans") {
			out = append(out, strs.Capital(strs.Count(len(missing), "folder"))+" that are gone kept their checkpoints.")
		} else {
			out = append(out, "", strs.Capital(strs.Count(len(missing), "folder"))+" with checkpoints are gone:")
			for _, project := range missing {
				out = append(out, described(project))
			}
			out = append(out, "A folder looks gone when its project was deleted, and also while its drive, network share or VPN is "+
				"disconnected. Delete their checkpoints with /checkpoints prune orphans <hash>..., which cannot be undone.")
		}
	}
	return strings.Join(out, "\n"), nil
}

// orphans resolves the hashes or unique hash prefixes words names to projects of cfg's profile whose folder is gone.
func (v *Verbs) orphans(ctx context.Context, cfg *config.Config, given slash.Given, words []string) ([]string, error) {
	status, err := v.service.Status(ctx, &checkpointsv1.StatusRequest{Profile: cfg.Profile()})
	if err != nil {
		return nil, failed(err)
	}
	var confirmed []string
	for _, word := range words {
		var found []string
		for _, project := range status.GetProjects() {
			if !project.GetExists() && strings.HasPrefix(project.GetHash(), word) {
				found = append(found, project.GetHash())
			}
		}
		switch {
		case len(found) == 0:
			return nil, given.Wrong(strs.Typed(word) + " names no folder that is gone. /checkpoints prune lists them with their hashes.")
		case len(found) > 1:
			return nil, given.Wrong(strs.Typed(word) + " names more than one folder that is gone. Give more of its hash.")
		}
		confirmed = append(confirmed, found[0])
	}
	return confirmed, nil
}

// clear deletes every checkpoint of cfg's profile when sure is set, and otherwise says what would go and how to go ahead.
func (v *Verbs) clear(ctx context.Context, cfg *config.Config, sure bool) (string, error) {
	status, err := v.service.Status(ctx, &checkpointsv1.StatusRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	if !status.GetExists() {
		return "There are no checkpoints to delete.", nil
	}
	if !sure {
		return "Every checkpoint of profile " + status.GetProfile() + " would go: " + strs.Bytes(status.GetTotalBytes()) + " for " +
			strs.Count(len(status.GetProjects()), "folder") + ". /rollback cannot restore any of them afterwards. Run /checkpoints clear " +
			"--yes to delete them.", nil
	}
	cleared, err := v.service.Clear(ctx, &checkpointsv1.ClearRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	return "Deleted every checkpoint and freed " + strs.Bytes(cleared.GetFreed()) + ".", nil
}

// clearLegacy deletes what the older checkpoint format left when sure is set, and otherwise says what would go and how to go ahead.
func (v *Verbs) clearLegacy(ctx context.Context, cfg *config.Config, sure bool) (string, error) {
	status, err := v.service.Status(ctx, &checkpointsv1.StatusRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	archives := status.GetArchives()
	if len(archives) == 0 {
		return "The older checkpoint format left nothing to delete.", nil
	}
	if !sure {
		var names []string
		for _, archive := range archives {
			names = append(names, archive.GetName())
		}
		return strs.Capital(strs.Count(len(archives), "archive")) + " of the older checkpoint format would go: " + strs.And(names) + ", " +
			strs.Bytes(status.GetLegacyBytes()) + ". Run /checkpoints clear-legacy --yes to delete them.", nil
	}
	cleared, err := v.service.ClearLegacy(ctx, &checkpointsv1.ClearLegacyRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	said := "Deleted " + strs.Count(int(cleared.GetDeleted()), "archive") + " and freed " + strs.Bytes(cleared.GetFreed()) + "."
	if cleared.GetErrors() > 0 {
		said += " " + strs.Capital(strs.Count(int(cleared.GetErrors()), "archive")) + " could not be deleted. The icebath log says why."
	}
	return said, nil
}
