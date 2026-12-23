package worktrees

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Owned is a worktree a session owns: the one it started in, or one made for it later. The server settles it when the session ends,
// and makes it again at the same path when the session finds it removed.
type Owned struct {
	Tree
	// Conversation that owns the tree: the ID of the first session of its compression chain
	Session string
	// Started reports the tree the session started in
	Started bool
	// What the tree branched from when it was made, as git and the fetch told it
	From string
	// When the tree was made
	Made time.Time
	// What became of the tree the last time it was settled, nil before that and since it was made again
	Settled *Settled
}

// Present reports whether the tree's folder exists.
func (o Owned) Present() bool { return fsx.IsDir(o.Path) }

// Finished is one worktree Finish settled.
type Finished struct {
	Owned
	// "dirty" or "unpushed" for a tree the server's own rule kept because of its work, which a choice can still settle. Empty otherwise
	Pending string
}

// Reasons a session ends with that ask for no settlement of its worktrees.
const (
	// The server stops: the session keeps its trees for when it is resumed, and upkeep settles them once it rested for upkeepAge
	endedByStop = "shutdown"
	// The sessions host deletes sessions for this reason when it archives them: they still exist and keep their trees
	deletedByArchive = "archive"
)

// Guard refuses worktree work for a caller that is not on the server's computer, and for a hosted profile, whose tools act only through
// its own sandbox. The error carries the Connect code a client reads.
func Guard(ctx context.Context, cfg *config.Config) error {
	if !server.Local(ctx) {
		return connect.NewError(connect.CodePermissionDenied, "Git worktrees on the server's computer can only be used by a client on that "+
			"computer.")
	}
	if cfg != nil && tools.HostedProfile(cfg) {
		return connect.NewError(connect.CodePermissionDenied, "Git worktrees on the server's computer are not available for a hosted profile.")
	}
	return nil
}

// Wanted reports whether a new session gets its own worktree: what its create request asks, or, when the request leaves it open, the
// tools.worktrees.own_tree setting of cfg's profile with its references resolved.
func Wanted(cfg *config.Config, asked *bool) bool {
	if asked != nil {
		return *asked
	}
	return cfg.GetBool(worktreesconfig.Own)
}

// onThisComputer reports whether a session of cfg's profile working in dir runs its commands in dir on this computer, directly or in a
// sandbox that mounts it, so a worktree made here is the folder its commands see.
func (w *Worktrees) onThisComputer(cfg *config.Config, dir string) bool {
	if w.terminal == nil {
		return true
	}
	backend, err := w.terminal.Configured(cfg)
	if err != nil {
		return true
	}
	return !backend.Remote || backend.Mounts != nil && backend.Mounts(cfg, dir)
}

// Begin makes the worktree a new session in dir starts in: when asked says so, or, with asked nil, when cfg's profile turns
// tools.worktrees.own_tree on and dir is inside a git repository on this computer. It returns nil and no error when no tree is wanted
// or, for the setting alone, when none can be made here. A request that asks for a tree gets an error saying why there is none: the
// caller is not on the server's computer, the profile is hosted or runs its commands on another machine, or dir is in no git
// repository. Once a tree can be made, failing to make it is an error either way. The tree is named name, or a generated name when name
// is empty, and is held for this server process until Own gives it to the new session, or Abandon removes it when the session could not
// be created. Stale worktrees of the repository are pruned at the next upkeep.
func (w *Worktrees) Begin(ctx context.Context, cfg *config.Config, dir string, asked *bool, name string) (*Owned, error) {
	if !Wanted(cfg, asked) {
		return nil, nil
	}
	refuse := func(err error) (*Owned, error) {
		if asked != nil {
			return nil, err
		}
		log.Debug().Str("folder", dir).Err(err).Msg("A new session starts without its own worktree")
		return nil, nil
	}
	if err := Guard(ctx, cfg); err != nil {
		return refuse(err)
	}
	if !w.onThisComputer(cfg, dir) {
		return refuse(connect.NewError(connect.CodeFailedPrecondition, "This profile runs its commands on another machine, so a session "+
			"cannot start in a worktree on the server's computer."))
	}
	repo := git.Root(ctx, dir, nil)
	if repo == "" {
		return refuse(connect.NewError(connect.CodeFailedPrecondition, "The folder "+dir+" is not inside a git repository, so the session "+
			"cannot start in its own worktree."))
	}
	var lines []string
	made := w.create(ctx, cfg, repo, Request{Name: name, Started: true}, cfg.GetBool(worktreesconfig.Sync),
		func(line string) { lines = append(lines, line) })
	if made == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The session's worktree could not be made. "+Told(lines))
	}
	return made, nil
}

// Told joins the failure lines worktree work said into one sentence for an error, or a general sentence when it said none.
func Told(lines []string) string {
	var parts []string
	for _, line := range lines {
		if text, failed := strings.CutPrefix(line, "✗ "); failed {
			parts = append(parts, strings.TrimSpace(text))
		} else if text := strings.TrimSpace(line); text != "" && len(parts) > 0 {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return "Git gave no reason."
	}
	joined := strings.Join(parts, " ")
	if !strings.HasSuffix(joined, ".") {
		joined += "."
	}
	return joined
}

// Own gives tree to the conversation session belongs to: the tree is locked for it, recorded as its own in cfg's profile, and settled
// when the session ends.
func (w *Worktrees) Own(cfg *config.Config, tree Owned, session *sessionsv1.Session) {
	tree.Session = cmp.Or(session.GetConversationId(), session.GetId())
	w.Retain(tree.Repo, tree.Path, tree.Session)
	w.own(cfg, tree)
}

// own records tree as owned by tree.Session in cfg's profile's record. A tree recorded before keeps when it was made, and loses what
// its last settlement said.
func (w *Worktrees) own(cfg *config.Config, tree Owned) {
	key := recordKey(tree.Path)
	err := w.edit(cfg, func(trees []entry) []entry {
		owned := entry{Path: tree.Path, Branch: tree.Branch, Repo: tree.Repo, Session: tree.Session, Started: tree.Started, From: tree.From,
			Made: cmp.Or(tree.Made, time.Now())}
		at := slices.IndexFunc(trees, func(known entry) bool { return recordKey(known.Path) == key })
		if at < 0 {
			return append(trees, owned)
		}
		owned.Made = cmp.Or(trees[at].Made, owned.Made)
		owned.Started = owned.Started || trees[at].Started
		owned.From = cmp.Or(owned.From, trees[at].From)
		trees[at] = owned
		return trees
	})
	if err != nil {
		log.Warn().Str("tree", tree.Path).Err(err).Msg("Could not record the session that owns a worktree")
	}
}

// Abandon removes tree, which Begin made for a session that was never created, and the branch it made while that still points where
// the tree started. A branch the tree continued on from an earlier worktree stays.
func (w *Worktrees) Abandon(tree Owned) {
	fresh := tree.Branch
	if tree.Base == "refs/heads/"+tree.Branch {
		fresh = ""
	}
	start := headOf(context.Background(), tree.Path, 10*time.Second)
	w.Hooks().Release(tree.Path)
	cleanupFailedAdd(tree.Repo, tree.Path, fresh, start)
}

// Of lists the worktrees conversation owns in cfg's profile, oldest first, removed ones included.
func (w *Worktrees) Of(cfg *config.Config, conversation string) []Owned {
	if conversation == "" {
		return nil
	}
	var out []Owned
	for _, known := range readRecord(cfg) {
		if known.Session == conversation {
			out = append(out, known.owned())
		}
	}
	return out
}

// Conversation returns the conversation session id belongs to in cfg's profile, the ID of the first session of its compression chain,
// together with the session. An unknown session is sessions.ErrNotFound.
func (w *Worktrees) Conversation(ctx context.Context, cfg *config.Config, id string) (string, *sessionsv1.Session, error) {
	if w.sessions == nil || id == "" {
		return "", nil, sessions.ErrNotFound
	}
	store, err := w.sessions.Of(cfg)
	if err != nil {
		return "", nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", nil, err
	}
	return cmp.Or(session.GetConversationId(), session.GetId()), session, nil
}

// Mark fills the worktree of each listed session whose folder lies in a worktree its conversation owns: where the tree is, what it
// branched from, and what became of it the last time it was settled. A session in no tree of its own is left without one.
func (w *Worktrees) Mark(listed ...*sessionsv1.Session) {
	if w == nil {
		return
	}
	read := map[string][]entry{}
	for _, session := range listed {
		if session == nil {
			continue
		}
		profile := session.GetProfile()
		trees, ok := read[profile]
		if !ok {
			cfg := w.config
			if profile != "" {
				cfg = w.config.In(profile)
			}
			trees = readRecord(cfg)
			read[profile] = trees
		}
		session.Worktree = runsIn(trees, session)
	}
}

// runsIn returns the worktree of trees that session's folder lies in and its conversation owns, the deepest when trees nest, as a
// client reads it, or nil.
func runsIn(trees []entry, session *sessionsv1.Session) *sessionsv1.Worktree {
	conversation := cmp.Or(session.GetConversationId(), session.GetId())
	var found *entry
	for i, known := range trees {
		if known.Session != conversation || !insideTree(session.GetDirectory(), known.Path) {
			continue
		}
		if found == nil || len(known.Path) > len(found.Path) {
			found = &trees[i]
		}
	}
	if found == nil {
		return nil
	}
	out := &sessionsv1.Worktree{Path: found.Path, Branch: found.Branch, Repo: found.Repo, Started: found.Started, Base: found.From,
		Present: fsx.IsDir(found.Path)}
	if said := found.Settled; said != nil {
		out.Outcome, out.Reason, out.Archive, out.Settled = said.Outcome, said.Reason, said.Archive, timestamppb.New(said.At)
	}
	return out
}

// busy reports why tree must stay whoever asks for it to go, empty when nothing holds it: a message for a session in it still waits for
// a reply (only when waiting is set, for the server's own rule), a process works in it, or a session of another conversation works in
// it, whose conversation is returned too so the tree can pass to it.
func (w *Worktrees) busy(ctx context.Context, tree Owned, waiting bool) (string, string) {
	if waiting && w.retained(ctx, tree.Path, true) {
		return "a message for a session in it still waits for a reply", ""
	}
	if StillInUse(tree.Path, 5*time.Second) {
		return "a process still works in it", ""
	}
	why, other := w.served(tree.Path, tree.Session)
	switch why {
	case servedSession:
		return "another session works in it", cmp.Or(other.GetConversationId(), other.GetId())
	case servedUnreadable:
		return "the session store could not be read", ""
	}
	return why, ""
}

// settleOwned settles tree with choice the way the end of its session does. The server's own rule and ExitDiscard first make sure
// nothing else holds the tree (busy): a tree another session works in stays and passes to that session's conversation.
func (w *Worktrees) settleOwned(ctx context.Context, cfg *config.Config, tree Owned, choice string, say func(string)) Owned {
	said, heir := Settled{}, ""
	if choice == "" || choice == ExitDiscard {
		if why, other := w.busy(ctx, tree, choice == ""); why != "" {
			say("⚠ Kept worktree " + tree.Path + ": " + why + ".")
			said, heir = kept(why), other
		}
	}
	if said.Outcome == "" {
		said = w.Settle(cfg, tree.Tree, choice, say)
	}
	return w.settled(cfg, tree, said, heir)
}

// settled records in cfg's profile what settling tree did, and hands a tree another session kept to heir's conversation, locked for it.
func (w *Worktrees) settled(cfg *config.Config, tree Owned, said Settled, heir string) Owned {
	key := recordKey(tree.Path)
	err := w.edit(cfg, func(trees []entry) []entry {
		if at := slices.IndexFunc(trees, func(known entry) bool { return recordKey(known.Path) == key }); at >= 0 {
			trees[at].Settled = &said
			if heir != "" {
				trees[at].Session = heir
			}
		}
		return trees
	})
	if err != nil {
		log.Warn().Str("tree", tree.Path).Err(err).Msg("Could not record what became of a worktree")
	}
	if heir != "" {
		w.Retain(tree.Repo, tree.Path, heir)
		tree.Session = heir
	}
	tree.Settled = &said
	return tree
}

// SettleTree settles tree now with choice the way the end of its session does (see settleOwned), and records what became of it when a
// session owns it in cfg's profile. conversation names the conversation asking, whose own sessions do not count as working in the tree;
// empty takes the conversation that owns the tree. A choice other than ExitKeep, ExitArchive and ExitDiscard is refused.
func (w *Worktrees) SettleTree(ctx context.Context, cfg *config.Config, tree Tree, choice, conversation string, say func(string)) (Settled,
	error) {
	if err := Choice(choice); err != nil {
		return Settled{}, err
	}
	owned := Owned{Tree: tree}
	key := recordKey(tree.Path)
	for _, known := range readRecord(cfg) {
		if recordKey(known.Path) == key {
			owned = known.owned()
			break
		}
	}
	if conversation != "" {
		owned.Session = conversation
	}
	// A tree given by its folder alone takes its repository and branch from git.
	if owned.Repo == "" && fsx.IsDir(owned.Path) {
		owned.Repo = Main(owned.Path)
	}
	if owned.Branch == "" && fsx.IsDir(owned.Path) {
		owned.Branch = Head(owned.Path)
	}
	return *w.settleOwned(ctx, cfg, owned, choice, say).Settled, nil
}

// Adopt gives tree to the conversation session belongs to when tree sits directly under its repository's .worktrees folder and no
// other conversation owns it, as a session moving into a tree does. It reports whether the session owns the tree now.
func (w *Worktrees) Adopt(cfg *config.Config, tree Tree, session *sessionsv1.Session) bool {
	if tree.Repo == "" || recordKey(filepath.Dir(tree.Path)) != recordKey(filepath.Join(tree.Repo, ".worktrees")) {
		return false
	}
	conversation := cmp.Or(session.GetConversationId(), session.GetId())
	key := recordKey(tree.Path)
	for _, known := range readRecord(cfg) {
		if recordKey(known.Path) == key && known.Session != "" && known.Session != conversation {
			w.Record(cfg, tree)
			return false
		}
	}
	w.Own(cfg, Owned{Tree: tree, Made: time.Now()}, session)
	return true
}

// Busy reports why tree must stay whoever asks for it to go: a process works in it, or a session of a conversation other than
// conversation does. Empty when nothing holds it.
func (w *Worktrees) Busy(ctx context.Context, tree Tree, conversation string) string {
	why, _ := w.busy(ctx, Owned{Tree: tree, Session: conversation}, false)
	return why
}

// handOver gives tree to heir's conversation, which a session that took the place of tree's session belongs to.
func (w *Worktrees) handOver(cfg *config.Config, tree Owned, heir string) {
	tree.Session = heir
	w.Retain(tree.Repo, tree.Path, heir)
	w.own(cfg, tree)
}

// letGo releases what session id keeps in its command environments, its shells and background jobs, so they no longer hold its
// worktrees while they are settled.
func (w *Worktrees) letGo(ctx context.Context, id string) {
	if w.terminal != nil && id != "" {
		w.terminal.Release(ctx, id)
	}
}

// Finish settles every worktree the conversation of session id owns in cfg's profile, newest first, as the end of the session does:
// choices maps a tree's path to its choice, choice applies to every tree without one, and a tree with neither follows the server's own
// rule (see ExitKeep). A tree with uncommitted changes or unpushed commits that no choice covers stays and is marked pending, so a client
// can still choose for it. The session's shells and background jobs are let go first, so they do not hold the trees. Every settlement is
// recorded with its tree, and what happened is said. A choice that is not one of ExitKeep, ExitArchive and ExitDiscard, and a path that
// is not one of the session's trees, are refused before anything is settled.
func (w *Worktrees) Finish(ctx context.Context, cfg *config.Config, id string, choices map[string]string, choice string,
	say func(string)) ([]Finished, error) {
	if err := Choice(choice); err != nil {
		return nil, err
	}
	conversation, _, err := w.Conversation(ctx, cfg, id)
	if err != nil {
		return nil, err
	}
	owned := w.Of(cfg, conversation)
	keyed := map[string]string{}
	for path, picked := range choices {
		if err := Choice(picked); err != nil {
			return nil, err
		}
		key := recordKey(path)
		if !slices.ContainsFunc(owned, func(tree Owned) bool { return recordKey(tree.Path) == key }) {
			return nil, errors.New(path + " is not a worktree of this session. List the session's worktrees with /worktree mine.")
		}
		keyed[key] = picked
	}
	if slices.ContainsFunc(owned, Owned.Present) {
		w.letGo(ctx, id)
	}
	return w.finish(ctx, cfg, owned, keyed, choice, say), nil
}

// finish settles the present trees of owned newest first, each with its choice in keyed (by record key) or with choice, and returns every
// tree of owned with what became of it.
func (w *Worktrees) finish(ctx context.Context, cfg *config.Config, owned []Owned, keyed map[string]string, choice string,
	say func(string)) []Finished {
	ordered := slices.Clone(owned)
	slices.SortStableFunc(ordered, func(a, b Owned) int { return b.Made.Compare(a.Made) })
	out := make([]Finished, 0, len(ordered))
	for _, tree := range ordered {
		if !tree.Present() {
			out = append(out, Finished{Owned: tree})
			continue
		}
		picked, chosen := keyed[recordKey(tree.Path)]
		if !chosen {
			picked = choice
		}
		done := Finished{Owned: w.settleOwned(ctx, cfg, tree, picked, say)}
		if picked == "" && done.Settled.Outcome == OutcomeKept {
			done.Pending = State(tree.Tree)
		}
		out = append(out, done)
	}
	return out
}

// Ended settles the worktrees the conversation of session id owns in cfg's profile once the session ended for reason, by the server's own
// rule (see ExitKeep), and returns what happened, one sentence a line. A tree the session replaced (the session that took its place)
// works in passes to that session instead. Nothing is settled when the session ended because the server stops: it keeps its trees for
// when it is resumed, and upkeep settles them once it has rested for a day.
func (w *Worktrees) Ended(ctx context.Context, cfg *config.Config, id, reason, replaced string) []string {
	if reason == endedByStop {
		return nil
	}
	conversation, _, err := w.Conversation(ctx, cfg, id)
	if err != nil {
		return nil
	}
	var owned []Owned
	for _, tree := range w.Of(cfg, conversation) {
		if tree.Present() {
			owned = append(owned, tree)
		}
	}
	if len(owned) == 0 {
		return nil
	}
	var lines []string
	say := func(line string) { lines = append(lines, line) }
	if heir, next, err := w.Conversation(ctx, cfg, replaced); err == nil && heir != conversation {
		var left []Owned
		for _, tree := range owned {
			if insideTree(next.GetDirectory(), tree.Path) {
				w.handOver(cfg, tree, heir)
				say("Worktree " + tree.Path + " stays for the session that took this one's place.")
				continue
			}
			left = append(left, tree)
		}
		owned = left
	}
	if len(owned) == 0 {
		return lines
	}
	w.letGo(ctx, id)
	w.finish(ctx, cfg, owned, nil, "", say)
	return lines
}

// Deleted settles by the server's own rule the worktrees the sessions ids owned in cfg's profile, which were deleted for reason, and
// returns what happened, one sentence a line. Archived sessions still exist and keep owning their trees. A deleted conversation owns
// nothing any more: a tree that stays is recorded for whichever session works in it next, and settled again by upkeep.
func (w *Worktrees) Deleted(ctx context.Context, cfg *config.Config, ids []string, reason string) []string {
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
		if reason == deletedByArchive {
			if conversation, _, err := w.Conversation(ctx, cfg, id); err == nil {
				gone[conversation] = true
			}
		}
	}
	var owned []Owned
	for _, known := range readRecord(cfg) {
		if known.Session != "" && gone[known.Session] && fsx.IsDir(known.Path) {
			owned = append(owned, known.owned())
		}
	}
	if len(owned) == 0 {
		return nil
	}
	var lines []string
	settled := w.finish(ctx, cfg, owned, nil, "", func(line string) { lines = append(lines, line) })
	if reason == deletedByArchive {
		return lines
	}
	ended := map[string]bool{}
	for _, tree := range settled {
		if gone[tree.Session] {
			ended[recordKey(tree.Path)] = true
		}
	}
	err := w.edit(cfg, func(trees []entry) []entry {
		for i := range trees {
			if ended[recordKey(trees[i].Path)] {
				trees[i].Session = ""
			}
		}
		return trees
	})
	if err != nil {
		log.Warn().Err(err).Msg("Could not record that deleted sessions no longer own their worktrees")
	}
	return lines
}

// settleLeft settles by the server's own rule the trees of cfg's profile whose conversation ended or was deleted without its end settling
// them, as when the end ran while this server could not settle them. A session the server's stop ended is settled only once it has
// rested for upkeepAge hours without being resumed.
func (w *Worktrees) settleLeft(ctx context.Context, cfg *config.Config) {
	if w.sessions == nil {
		return
	}
	store, err := w.sessions.Of(cfg)
	if err != nil {
		return
	}
	var left, orphans []Owned
	for _, known := range readRecord(cfg) {
		if ctx.Err() != nil {
			return
		}
		if known.Session == "" || !fsx.IsDir(known.Path) {
			continue
		}
		tip, err := store.Tip(ctx, known.Session)
		if err != nil && !errors.Is(err, sessions.ErrNotFound) {
			continue
		}
		session, err := store.Get(ctx, cmp.Or(tip, known.Session))
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			orphans = append(orphans, known.owned())
			continue
		case err != nil, session.GetEnded() == nil:
			continue
		}
		ended := session.GetEnded().AsTime()
		if known.Settled != nil && !known.Settled.At.Before(ended) {
			continue
		}
		if session.GetEndReason() == endedByStop && time.Since(ended) < upkeepAge*time.Hour {
			continue
		}
		left = append(left, known.owned())
	}
	quietly := func(line string) { log.Debug().Msg("Worktree upkeep: " + line) }
	w.finish(ctx, cfg, left, nil, "", quietly)
	if len(orphans) > 0 {
		var ids []string
		for _, tree := range orphans {
			ids = append(ids, tree.Session)
		}
		for _, line := range w.Deleted(ctx, cfg, ids, "") {
			quietly(line)
		}
	}
}

// soon makes cfg's profile and repo due for upkeep, so the next upkeep run prunes stale worktrees in repo and maintains it, as a session
// starting in a new worktree of repo asks.
func (w *Worktrees) soon(cfg *config.Config, repo string) {
	w.upkeep.mu.Lock()
	defer w.upkeep.mu.Unlock()
	delete(w.upkeep.profiles, fsx.Resolved(profileDir(cfg)))
	delete(w.upkeep.repos, fsx.Fold(fsx.Resolved(repo)))
}
