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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Worktrees returns git checkouts modified by the session (or a subagent's subtree), resolving each subagent lane to its latest continuation,
// populating current branches/main repos, and excluding deleted paths or checkouts inside other profile directories.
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

// worked returns a callback for tool environments that records modified git checkouts under the root delegation session's worktree log.
// Relative dirs resolve against cwd. Returns nil when worktree tracking is disabled.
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
			log.Debug().Err(err).Str("session", top.sessionID()).Msg("Failed to record session checkouts")
			return
		}
		// Record worktrees under a.ctx so a turn cancellation right as the tool finishes does not drop the entry.
		a.worktrees.Note(a.ctx, store, top.sessionID(), lane, checkouts)
	}
}

// checkouts resolves unique git checkouts for dirs, filtering out paths or main repos belonging to other profiles.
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

// checkoutOf resolves the git checkout root containing dir (expanding relative paths from cwd), or empty if outside any valid checkout.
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

// rooted reports whether path is absolute, includes a drive volume, or starts with a separator.
func rooted(path string) bool {
	return filepath.IsAbs(path) || filepath.VolumeName(path) != "" || (path != "" && os.IsPathSeparator(path[0]))
}

// profileFence rejects symlinks and paths residing in other profiles' directories.
type profileFence struct {
	own    string
	others []string
}

// fences constructs deduplicated profileFence rules for profiles.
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
			// Check symlink targets that escape the profiles root directory.
			led := fsx.Fold(fsx.Resolved(filepath.Join(folder, entry.Name())))
			if led != f.own && !fsx.Within(led, f.others[0]) {
				f.others = append(f.others, led)
			}
		}
		fences = append(fences, f)
	}
	return fences
}

// admits reports whether path resides inside the allowed profile directory or outside all profile roots.
func (f profileFence) admits(path string) bool {
	path = fsx.Fold(fsx.Resolved(path))
	return fsx.Within(path, f.own) || !slices.ContainsFunc(f.others, func(other string) bool { return fsx.Within(path, other) })
}

// admitted reports whether every path satisfies every fence.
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

// treeTop walks subagent parents and compression continuations to find the root session ID and whether session is delegated.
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

// laned normalizes subagent IDs to their latest compression-chain tips and deduplicates repeated checkouts per lane,
// keeping the root session's first order and each subagent's most recent order.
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
