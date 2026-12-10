package server

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Worktrees returns the git checkouts the session and its subagents worked in, from the record of the session at the top of its delegation
// tree: for a subagent's session only the rows of its own lane and of the subagents below it. A subagent's rows name the newest session of
// its compression chain. The branch of each checkout and the main checkout of its repository are read when asked. A folder that is gone,
// that is no checkout any more, or that lies in the folder of another profile, its repository's main checkout included, is left out
func (a *Agent) Worktrees(ctx context.Context, request *agentv1.WorktreesRequest) (*agentv1.WorktreesResponse, error) {
	session, err := a.inScope(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	response := &agentv1.WorktreesResponse{}
	if a.worktrees == nil {
		return response, nil
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	look := &lineageReader{ctx: ctx, store: store, ancestors: map[string]bool{}, rows: map[string]*sessionsv1.Session{},
		verdicts: map[string]bool{}}
	top, delegated, err := treeTop(look, session)
	if err != nil {
		return nil, err
	}
	if top == "" {
		return response, nil
	}
	rows, err := a.worktrees.TouchedBy(ctx, store, top)
	if err != nil {
		return nil, err
	}
	if delegated {
		lineage, err := store.Lineage(ctx, session.GetId())
		if err != nil {
			return nil, err
		}
		for _, id := range append(lineage, session.GetId()) {
			look.ancestors[id] = true
		}
		var own []worktrees.Touched
		for _, row := range rows {
			if row.Subagent == "" {
				continue
			}
			owned, err := look.owns(row.Subagent)
			if err != nil {
				return nil, err
			}
			if owned {
				own = append(own, row)
			}
		}
		rows = own
	}
	if rows, err = laned(ctx, store, rows); err != nil {
		return nil, err
	}
	fences := a.fences(session.GetProfile())
	for _, row := range rows {
		path := filepath.Clean(row.Path)
		if !filepath.IsAbs(path) || fsx.Fold(worktrees.Checkout(path)) != fsx.Fold(path) {
			continue
		}
		repo := worktrees.Main(path)
		if !admitted(fences, path, repo) {
			continue
		}
		response.Worktrees = append(response.Worktrees, &agentv1.SessionWorktree{Path: path, Branch: worktrees.Head(path), Repo: repo,
			SubagentId: row.Subagent, Goal: row.Goal})
	}
	return response, nil
}

// worked returns what records the folders the tool calls of the run's session worked in, for the env of those calls: the checkout of each
// folder goes on the record of the session at the top of the session's delegation tree, in the lane of the subagent the session runs, by
// its session and its task, or in the lane of the session's own agent. A relative folder is read from cwd, the session's folder. nil where
// no record is kept
func (a *Agent) worked(r *run, cwd string) func(dirs []string) {
	if a.worktrees == nil {
		return nil
	}
	return func(dirs []string) {
		top, lane, profiles := r, worktrees.Touched{}, []string{r.profileName()}
		if c := r.subagent(); c != nil {
			top = c.root()
			lane = worktrees.Touched{Subagent: r.sessionID(), Goal: c.goal}
			profiles = append(profiles, top.profileName())
		}
		checkouts := a.checkouts(cwd, dirs, profiles)
		if len(checkouts) == 0 {
			return
		}
		store, err := a.store()
		if err != nil {
			log.Debug().Err(err).Str("session", top.sessionID()).Msg("The checkouts a session worked in could not be recorded")
			return
		}
		// The record is kept after the call already ran, so a stop of the turn landing as the call ends does not lose it
		a.worktrees.Note(a.ctx, store, top.sessionID(), lane, checkouts)
	}
}

// Checkouts the folders lie in, in the order of the folders. A checkout that lies in the folder of a profile other than one of the
// profiles, or whose repository's main checkout does, is left out
func (a *Agent) checkouts(cwd string, dirs, profiles []string) []string {
	var found []string
	for _, dir := range dirs {
		if top := checkoutOf(cwd, dir); top != "" {
			found = append(found, top)
		}
	}
	if len(found) == 0 {
		return nil
	}
	fences := a.fences(profiles...)
	return slices.DeleteFunc(found, func(top string) bool { return !admitted(fences, top, worktrees.Main(top)) })
}

// Checkout the folder a tool reported lies in, as a whole clean path. Empty outside one, for a folder that is no readable path, and for a
// relative folder without a whole folder of the session to read it from
func checkoutOf(cwd, dir string) string {
	if strings.TrimSpace(dir) == "" || strings.ContainsRune(dir, 0) || !utf8.ValidString(dir) {
		return ""
	}
	dir = fsx.ExpandHome(dir)
	if !rooted(dir) {
		base := fsx.ExpandHome(cwd)
		if !filepath.IsAbs(base) {
			return ""
		}
		dir = filepath.Join(base, dir)
	}
	top := worktrees.Checkout(dir)
	if top == "" {
		return ""
	}
	if top = filepath.Clean(top); !filepath.IsAbs(top) {
		return ""
	}
	return top
}

// Whether the path names its place without a folder to read it from: a whole path, one from the root of a drive or of the file system,
// such as a drive path Git Bash writes on Windows, or one on a share
func rooted(path string) bool {
	return filepath.IsAbs(path) || filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0])
}

// Folders a path a session of one profile names may not lie in, links followed and names folded as this system compares them: the folder
// the profiles are kept in and each place an entry of that folder leads to outside it, the profile's own folder excepted
type profileFence struct {
	own    string
	others []string
}

// Fences of the profiles, each profile once, the one in use for an empty name
func (a *Agent) fences(profiles ...string) []profileFence {
	var fences []profileFence
	seen := map[string]bool{}
	for _, profile := range profiles {
		name := a.config.In(profile).Profile()
		if seen[name] {
			continue
		}
		seen[name] = true
		own := a.config.ProfileDir(name)
		folder := filepath.Dir(own)
		f := profileFence{own: fsx.Fold(fsx.Resolved(own)), others: []string{fsx.Fold(fsx.Resolved(folder))}}
		entries, _ := os.ReadDir(folder)
		for _, entry := range entries {
			// An entry that is a link may lead anywhere, an entry that is a folder lies in the folder of the profiles already
			led := fsx.Fold(fsx.Resolved(filepath.Join(folder, entry.Name())))
			if led != f.own && !fsx.Within(led, f.others[0]) {
				f.others = append(f.others, led)
			}
		}
		fences = append(fences, f)
	}
	return fences
}

// Whether the path, links followed, lies in the profile's own folder or outside every folder of the fence
func (f profileFence) admits(path string) bool {
	path = fsx.Fold(fsx.Resolved(path))
	return fsx.Within(path, f.own) || !slices.ContainsFunc(f.others, func(other string) bool { return fsx.Within(path, other) })
}

// Whether every fence admits every one of the paths
func admitted(fences []profileFence, paths ...string) bool {
	for _, f := range fences {
		for _, path := range paths {
			if !f.admits(path) {
				return false
			}
		}
	}
	return true
}

// Session at the top of the delegation tree of the stored session, found over the starts of subagents and the continuations compression
// made, and whether the session is a subagent's. Empty when a session on the way is gone or the way comes back to a session it passed
func treeTop(look *lineageReader, session *sessionsv1.Session) (string, bool, error) {
	delegated := false
	seen := map[string]bool{}
	for current := session; current != nil; {
		id := current.GetId()
		if seen[id] {
			return "", false, nil
		}
		seen[id] = true
		hop := current.GetRelation() == sessions.RelationSubagent && current.GetParentId() != ""
		if !hop {
			continued, err := look.continues(current)
			if err != nil {
				return "", false, err
			}
			if !continued {
				return id, delegated, nil
			}
		}
		delegated = delegated || hop
		parent, err := look.get(current.GetParentId())
		if err != nil {
			return "", false, err
		}
		current = parent
	}
	return "", false, nil
}

// Rows with each subagent lane named by the newest session of the subagent's compression chain, so the rows a subagent kept before and
// after a compression are one lane, and a checkout that lane names twice kept once at its later place, as a lane's last row is where it
// works now. The rows of the session's own agent keep their places
func laned(ctx context.Context, store sessions.Store, rows []worktrees.Touched) ([]worktrees.Touched, error) {
	tips := map[string]string{}
	for i, row := range rows {
		if row.Subagent == "" {
			continue
		}
		tip, ok := tips[row.Subagent]
		if !ok {
			found, err := store.Tip(ctx, row.Subagent)
			if err != nil {
				return nil, err
			}
			tip = cmp.Or(found, row.Subagent)
			tips[row.Subagent] = tip
		}
		rows[i].Subagent = tip
	}
	type key struct{ path, lane string }
	at := map[key]int{}
	kept := make([]worktrees.Touched, 0, len(rows))
	gone := map[int]bool{}
	for _, row := range rows {
		k := key{fsx.Fold(row.Path), row.Subagent}
		if i, ok := at[k]; ok {
			if row.Subagent == "" {
				continue
			}
			gone[i] = true
		}
		at[k] = len(kept)
		kept = append(kept, row)
	}
	out := kept[:0]
	for i, row := range kept {
		if !gone[i] {
			out = append(out, row)
		}
	}
	return out, nil
}
