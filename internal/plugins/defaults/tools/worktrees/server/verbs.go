package server

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage is how /worktree is called.
const Usage = "[status | list | mine | new [<name>] | prune [--dry-run] [--trees-only] [--branches-only] [--older-than <days>] | " +
	"restore <name> [--path <folder>] | finish [keep|archive|discard] [<path>] [--yes] | recreate]"

// guide is what /worktree help answers.
const guide = "**/worktree** - git worktrees of the repository this session works in.\n" +
	"\n" +
	"  `/worktree`                       Worktrees of the repository with what pruning would do, and archives\n" +
	"  `/worktree list`                  The repository's worktrees as git lists them\n" +
	"  `/worktree mine`                  Worktrees this session owns and what became of them\n" +
	"  `/worktree new [<name>]`          Make a worktree on a new branch and move this session into it\n" +
	"  `/worktree prune [--dry-run]`     Remove worktrees and merged branches that hold no unsaved work\n" +
	"  `--trees-only`, `--branches-only`, `--older-than <days>`  Narrow what prune removes\n" +
	"  `/worktree restore <name>`        Bring back an archived worktree, at `--path <folder>` when given\n" +
	"  `/worktree finish [<choice>]`     Settle this session's worktrees now: keep, archive or discard\n" +
	"  `/worktree finish <choice> <path>`  Settle one of them\n" +
	"  `/worktree recreate`              Make this session's removed worktree again\n" +
	"\n" +
	"When a session ends, the server settles the worktrees it owns: one with uncommitted changes or unpushed commits stays, and a " +
	"clean one whose commits are pushed is removed. A removed worktree is made again where it was when the session is resumed. " +
	"Discarding throws work away, so finish discard asks for --yes."

// Verbs runs /worktree for the session a command was sent from, through the same work WorktreeService does.
type Verbs struct {
	service *service
}

// failed turns the error of a WorktreeService call into the sentence /worktree answers with.
func failed(err error) error {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return errors.New(refused.Message())
	}
	return err
}

// Run answers /worktree for call's session, its folder and its profile.
func (v *Verbs) Run(ctx context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	if err := worktrees.Guard(ctx, cfg); err != nil {
		return "", failed(err)
	}
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	parse := func(takes slash.Options) (slash.Given, error) {
		return slash.Parse("worktree", verb, Usage, takes, call.Argument, words)
	}
	session := func() error {
		if call.SessionID == "" {
			return slash.Wrong("worktree", Usage, "/worktree "+verb+" works on a session. Send it from one.")
		}
		return nil
	}
	switch verb {
	case "help", "-h", "--help", "?":
		return guide, nil
	case "", "status", "show":
		if _, err := parse(slash.Options{}); err != nil {
			return "", err
		}
		return v.status(ctx, cfg, call)
	case "list", "ls":
		if _, err := parse(slash.Options{}); err != nil {
			return "", err
		}
		return v.listed(ctx, call.Cwd)
	case "mine":
		if _, err := parse(slash.Options{}); err != nil {
			return "", err
		}
		if err := session(); err != nil {
			return "", err
		}
		return v.mine(ctx, cfg, call.SessionID)
	case "new", "add", "create":
		given, err := parse(slash.Options{})
		if err != nil {
			return "", err
		}
		if err := session(); err != nil {
			return "", err
		}
		return v.open(ctx, cfg, call.SessionID, given.Rest(0))
	case "prune", "gc", "clean":
		given, err := parse(slash.Options{Flags: "dry-run trees-only branches-only", Values: "older-than"})
		if err != nil {
			return "", err
		}
		return v.prune(ctx, cfg, call.Cwd, given)
	case "restore":
		given, err := parse(slash.Options{Values: "path"})
		if err != nil {
			return "", err
		}
		name, err := given.One("Give the name of one archived worktree. /worktree lists the archives.")
		if err != nil {
			return "", err
		}
		return v.restore(ctx, cfg, call.Cwd, name, given.Value("path"))
	case "finish":
		given, err := parse(slash.Options{Flags: "yes"})
		if err != nil {
			return "", err
		}
		if err := session(); err != nil {
			return "", err
		}
		return v.finish(ctx, cfg, call.SessionID, given)
	case "recreate":
		if _, err := parse(slash.Options{}); err != nil {
			return "", err
		}
		if err := session(); err != nil {
			return "", err
		}
		return v.recreate(ctx, cfg, call.SessionID)
	}
	return "", slash.Wrong("worktree", Usage, "Unknown /worktree command "+strs.Typed(verb)+". Run /worktree help for what it does.")
}

// days formats a day count as a duration.
func days(n float64) string { return strs.Rounded(time.Duration(n * float64(24*time.Hour))) }

// size formats megabytes, or "size not measured" when it was not.
func size(mb *int32) string {
	if mb == nil {
		return "size not measured"
	}
	return strs.Size(float64(*mb) * 1024 * 1024)
}

// words returns the words for a verdict or sweep decision code, and the code itself in sentence case for a code without any.
func words(code string) string {
	switch code {
	case "reap", "remove":
		return "Remove"
	case "reap-keep-branch", "remove-keep-branch":
		return "Remove but keep branch"
	case "reap-archive", "archive-remove":
		return "Archive and remove"
	case "keep":
		return "Keep"
	case "delete":
		return "Delete"
	case "skip-young":
		return "Skip as too new"
	case "skip-live-lock":
		return "Skip as locked"
	case "skip-live-process":
		return "Skip as in use"
	case "skip-kanban":
		return "Skip as a kanban tree"
	}
	return strs.Capital(strings.ReplaceAll(code, "-", " "))
}

// joined joins the non-empty parts of a listing line.
func joined(parts ...string) string {
	return "- " + strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " · ")
}

// status answers with the worktrees of the repository dir is in, what pruning would do with each, the worktrees outside .worktrees, the
// archives, and the worktree this session works in.
func (v *Verbs) status(ctx context.Context, cfg *config.Config, call *slash.Call) (string, error) {
	audit, err := v.service.Audit(ctx, &worktreesv1.AuditRequest{Directory: call.Cwd, Profile: cfg.Profile()})
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		return "This folder is in no git repository, so it has no worktrees.", nil
	}
	if err != nil {
		return "", failed(err)
	}
	var out []string
	trees, external := audit.GetTrees(), audit.GetExternal()
	if len(trees) == 0 && len(external) == 0 {
		out = append(out, "The repository "+audit.GetRepo()+" has no worktrees under .worktrees, so there is nothing to clean up.")
	}
	if len(trees) > 0 {
		var total, reapable int32
		for _, r := range trees {
			if r.SizeMb != nil {
				total += *r.SizeMb
				if strings.HasPrefix(r.GetVerdict(), "reap") {
					reapable += *r.SizeMb
				}
			}
		}
		sorted := slices.Clone(trees)
		slices.SortStableFunc(sorted, func(a, b *worktreesv1.TreeRecord) int { return int(b.GetSizeMb()) - int(a.GetSizeMb()) })
		out = append(out, "Worktrees of "+audit.GetRepo()+":")
		for _, r := range sorted {
			out = append(out, joined(r.GetName(), r.GetBranch(), days(r.GetAgeDays())+" old", size(r.SizeMb), words(r.GetVerdict()), r.GetReason()))
		}
		out = append(out, strs.Capital(strs.Count(len(trees), "worktree"))+" take "+size(&total)+". /worktree prune frees "+size(&reapable)+".")
	}
	if len(external) > 0 {
		out = append(out, "", strs.Capital(strs.Count(len(external), "worktree"))+" outside .worktrees, which prune leaves alone:")
		stale := false
		for _, e := range external {
			state := "present"
			if e.GetMissing() {
				state = "folder missing"
			} else if e.GetLocked() {
				state = "locked"
			}
			out = append(out, joined(e.GetPath(), e.GetBranch(), state))
			stale = stale || e.GetMissing() && !e.GetLocked()
		}
		if stale {
			out = append(out, "/worktree prune removes the git entries of the missing ones.")
		}
	}
	if archives := audit.GetArchives(); len(archives) > 0 {
		out = append(out, "", strs.Capital(strs.Count(len(archives), "archived worktree"))+". Bring one back with /worktree restore <name>:")
		for _, a := range archives {
			age := ""
			if a.GetCreated() != nil {
				age = "archived " + strs.When(a.GetCreated().AsTime())
			}
			why := a.GetReason()
			if n := len(a.GetSkipped()); n > 0 {
				why = strings.TrimPrefix(why+", ", ", ") + strs.Count(n, "large untracked file") + " not saved"
			}
			out = append(out, joined(a.GetName(), a.GetBranch(), age, why))
		}
	}
	deletable := 0
	for _, b := range audit.GetBranches() {
		if b.GetVerdict() == "delete" {
			deletable++
		}
	}
	if deletable > 0 {
		out = append(out, "", strs.Capital(strs.Count(deletable, "local branch"))+" already merged upstream would be deleted too.")
	}
	if call.SessionID != "" {
		if mine, err := v.service.Owned(ctx, &worktreesv1.OwnedRequest{SessionId: call.SessionID, Profile: cfg.Profile()}); err == nil {
			for _, t := range mine.GetTrees() {
				if t.GetPresent() && fsx.Inside(call.Cwd, t.GetTree().GetPath()) {
					out = append(out, "", "This session works in its worktree "+t.GetTree().GetPath()+" on "+t.GetTree().GetBranch()+".")
				}
			}
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n")), nil
}

// listed answers with the worktrees of the repository dir is in as git lists them.
func (v *Verbs) listed(ctx context.Context, dir string) (string, error) {
	response, err := v.service.List(ctx, &worktreesv1.ListRequest{Directory: dir})
	if err != nil {
		return "", failed(err)
	}
	if response.GetRepo() == "" {
		return "This folder is in no git repository, so it has no worktrees.", nil
	}
	lines := response.GetLines()
	if len(lines) == 0 {
		return "The worktrees of " + response.GetRepo() + " could not be listed.", nil
	}
	return strs.Capital(strs.Count(len(lines), "worktree")) + " of " + response.GetRepo() + ", as git lists them:\n- " + strings.Join(lines, "\n- "), nil
}

// described returns one line about a worktree a session owns.
func described(t *worktreesv1.OwnedTree) string {
	kind := "made for it later"
	if t.GetStarted() {
		kind = "the one it started in"
	}
	place := "removed, made again when the session is resumed"
	if t.GetPresent() {
		place = "present"
		switch t.GetState() {
		case "dirty":
			place = "present, with uncommitted changes"
		case "unpushed":
			place = "present, with unpushed commits"
		}
	}
	last := ""
	if said := t.GetSettled(); said != nil {
		last = "last settled " + strs.When(said.GetAt().AsTime()) + ": " + said.GetOutcome()
		if said.GetReason() != "" {
			last += ", " + said.GetReason()
		}
		if said.GetArchive() != "" {
			last += ", archive " + said.GetArchive()
		}
	}
	return joined(t.GetTree().GetPath(), "on "+t.GetTree().GetBranch(), kind, place, last)
}

// mine answers with the worktrees session owns.
func (v *Verbs) mine(ctx context.Context, cfg *config.Config, session string) (string, error) {
	response, err := v.service.Owned(ctx, &worktreesv1.OwnedRequest{SessionId: session, Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	if len(response.GetTrees()) == 0 {
		return "This session owns no worktree. /worktree new makes one and moves the session into it.", nil
	}
	out := []string{"Worktrees this session owns:"}
	for _, t := range response.GetTrees() {
		out = append(out, described(t))
	}
	return strings.Join(out, "\n"), nil
}

// open makes a worktree named name from session's folder and moves the session into it.
func (v *Verbs) open(ctx context.Context, cfg *config.Config, session, name string) (string, error) {
	response, err := v.service.Open(ctx, &worktreesv1.OpenRequest{SessionId: session, Name: name, Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	return strings.Join(append(response.GetLines(), "This session works in "+response.GetTree().GetPath()+" now, and the server "+
		"settles the worktree when the session ends."), "\n"), nil
}

// prune removes the worktrees and merged branches of dir's repository that hold no unsaved work, leaving the one dir is in alone.
func (v *Verbs) prune(ctx context.Context, cfg *config.Config, dir string, given slash.Given) (string, error) {
	dry, treesOnly, branchesOnly := given.Has("dry-run"), given.Has("trees-only"), given.Has("branches-only")
	if treesOnly && branchesOnly {
		return "", given.Wrong("--trees-only and --branches-only leave nothing to prune together. Give one of them.")
	}
	request := &worktreesv1.PruneRequest{Directory: dir, DryRun: dry, TreesOnly: treesOnly, BranchesOnly: branchesOnly, Sweep: true,
		Keep: worktrees.Checkout(dir), Profile: cfg.Profile()}
	if older := given.Value("older-than"); older != "" {
		n, err := strconv.ParseFloat(older, 64)
		if err != nil || n < 0 {
			return "", given.Wrong("--older-than takes a number of days, 0 or more, such as 7.")
		}
		request.OlderThan = &n
	}
	response, err := v.service.Prune(ctx, request)
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		return "This folder is in no git repository, so it has no worktrees.", nil
	}
	if err != nil {
		return "", failed(err)
	}
	var out []string
	if !branchesOnly {
		counts := map[string]int{}
		for _, d := range response.GetSweep() {
			counts[d.GetAction()]++
		}
		var parts []string
		for _, action := range slices.Sorted(maps.Keys(counts)) {
			parts = append(parts, words(action)+" "+strs.Number(float64(counts[action])))
		}
		if len(parts) > 0 {
			out = append(out, "Automatic cleanup: "+strings.Join(parts, ", ")+".")
			for _, d := range response.GetSweep() {
				out = append(out, joined(d.GetName(), "idle "+strs.Rounded(time.Duration(d.GetAgeHours()*float64(time.Hour))), words(d.GetAction()),
					d.GetReason()))
			}
		}
		if kept := response.GetPreserved(); len(kept) > 0 {
			out = append(out, "Kept "+strs.Count(len(kept), "worktree")+" with work in it:")
			for _, r := range kept {
				out = append(out, joined(r.GetName(), r.GetReason()))
			}
		}
	}
	actions := response.GetActions()
	switch {
	case len(actions) == 0:
		out = append(out, "Nothing to clean up: every worktree and branch has work in it or is in use.")
	case dry:
		out = append(out, "Planned, with nothing changed:")
	default:
		out = append(out, "Done:")
	}
	for _, line := range actions {
		out = append(out, "- "+line)
	}
	if dry && len(actions) > 0 {
		out = append(out, strs.Capital(strs.Count(len(actions), "step"))+" planned. Run /worktree prune without --dry-run to carry them out.")
	}
	return strings.Join(out, "\n"), nil
}

// restore brings back the archived worktree name of dir's repository, at path when it is given.
func (v *Verbs) restore(ctx context.Context, cfg *config.Config, dir, name, path string) (string, error) {
	restored, err := v.service.Restore(ctx, &worktreesv1.RestoreRequest{Directory: dir, Name: name, Path: path, Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	if restored.GetError() != "" {
		return "", errors.New(strs.Full(restored.GetError()))
	}
	out := []string{"Restored the archive " + restored.GetRef() + " to " + restored.GetPath() + "."}
	switch {
	case restored.GetDetached() && restored.GetBranch() != "":
		out = append(out, "Its HEAD is detached at commit "+strs.Head(restored.GetHead(), 12)+" because the branch "+restored.GetBranch()+
			" moved or is checked out elsewhere. Make a branch with git switch -c <name>.")
	case restored.GetDetached():
		out = append(out, "Its HEAD is detached at commit "+strs.Head(restored.GetHead(), 12)+". Make a branch with git switch -c <name>.")
	default:
		out = append(out, "Branch: "+restored.GetBranch())
	}
	for _, s := range restored.GetSkipped() {
		out = append(out, "Not saved because it was too large: "+s.GetPath()+", "+strs.Size(float64(s.GetBytes())))
	}
	return strings.Join(out, "\n"), nil
}

// finish settles session's worktrees now: all of them with the choice given, or the one at the path given.
func (v *Verbs) finish(ctx context.Context, cfg *config.Config, session string, given slash.Given) (string, error) {
	choice, path := "", ""
	switch len(given.Words) {
	case 0:
	case 1:
		choice = strings.ToLower(given.Words[0])
	case 2:
		choice, path = strings.ToLower(given.Words[0]), given.Words[1]
	default:
		return "", given.Wrong("Give at most a choice and one worktree path.")
	}
	if err := worktrees.Choice(choice); err != nil {
		return "", given.Wrong(err.Error())
	}
	if path != "" && choice == "" {
		return "", given.Wrong("Give the choice for the worktree first: keep, archive or discard.")
	}
	mine, err := v.service.Owned(ctx, &worktreesv1.OwnedRequest{SessionId: session, Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	var picked *worktreesv1.OwnedTree
	if path != "" {
		for _, t := range mine.GetTrees() {
			at := t.GetTree().GetPath()
			if fsx.Fold(fsx.Resolved(at)) == fsx.Fold(fsx.Resolved(path)) || filepath.Base(at) == path {
				picked = t
			}
		}
		if picked == nil {
			return "", given.Wrong(path + " is not a worktree of this session. /worktree mine lists them.")
		}
	}
	if choice == worktrees.ExitDiscard && !given.Has("yes") {
		var out []string
		for _, t := range mine.GetTrees() {
			if t.GetPresent() && (picked == nil || t == picked) {
				out = append(out, described(t))
			}
		}
		if len(out) == 0 {
			return "This session has no worktree to discard.", nil
		}
		return strings.Join(append([]string{"Discarding removes these worktrees with their uncommitted changes and their branches:"},
			append(out, "Run the same /worktree finish discard again with --yes to go ahead.")...), "\n"), nil
	}
	if picked != nil {
		response, err := v.service.Settle(ctx, &worktreesv1.SettleRequest{Tree: picked.GetTree(), Choice: choice, SessionId: session,
			Profile: cfg.Profile()})
		if err != nil {
			return "", failed(err)
		}
		return strings.Join(response.GetLines(), "\n"), nil
	}
	response, err := v.service.Finish(ctx, &worktreesv1.FinishRequest{SessionId: session, Choice: choice, Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	if len(response.GetTrees()) == 0 {
		return "This session owns no worktree.", nil
	}
	out := response.GetLines()
	var pending []string
	for _, done := range response.GetTrees() {
		if done.GetPending() {
			pending = append(pending, described(done.GetTree()))
		}
	}
	if len(pending) > 0 {
		out = append(out, "These worktrees stay because of their work. Settle them with /worktree finish archive or /worktree finish "+
			"discard --yes:")
		out = append(out, pending...)
	}
	if len(out) == 0 {
		out = append(out, "This session's worktrees are already settled.")
	}
	return strings.Join(out, "\n"), nil
}

// recreate makes session's removed worktree again.
func (v *Verbs) recreate(ctx context.Context, cfg *config.Config, session string) (string, error) {
	response, err := v.service.Recreate(ctx, &worktreesv1.RecreateRequest{SessionId: session, Profile: cfg.Profile()})
	if err != nil {
		return "", failed(err)
	}
	if response.GetPath() == "" {
		return "This session's folder exists, or is not a worktree icebath can make again, so nothing was made.", nil
	}
	return "Made this session's worktree again at " + response.GetPath() + ".", nil
}
