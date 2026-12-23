package server

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Folder refusals: a listing names its workspace once.
const errBothPlaces = "A filter names either a folder or a workspace key, not both. Keep the one that says where the sessions are."

// workspaceOf returns the workspace of folder on this computer: the git checkout root that holds it, else the folder itself. A folder
// this computer does not have, such as one on the remote machine a profile's commands run on, is its own workspace.
func workspaceOf(ctx context.Context, folder string) string {
	folder = filepath.Clean(fsx.ExpandHome(strings.TrimSpace(folder)))
	return cmp.Or(git.Root(ctx, folder, nil), folder)
}

// treed orders listed as a tree and fills the tree fields of each session: a session follows its parent with a depth one more than the
// parent's, and a session whose parent is not listed starts a tree of its own. Trees come unarchived first, then pinned, then held by a
// live process, then newest activity first, and the sessions under one parent come newest activity first. Each session gets its
// parent's title, its source and its relation to the parent in words, and what this server is doing with it now.
func (s *service) treed(ctx context.Context, store sessions.Store, profile string, listed []*sessionsv1.Session) []*sessionsv1.Session {
	at := make(map[string]int, len(listed))
	for i, session := range listed {
		at[session.GetId()] = i
	}
	children := make([][]int, len(listed))
	var roots []int
	for i, session := range listed {
		if parent, ok := at[session.GetParentId()]; ok && parent != i {
			children[parent] = append(children[parent], i)
			continue
		}
		roots = append(roots, i)
	}
	slices.SortStableFunc(roots, func(a, b int) int {
		x, y := listed[a], listed[b]
		return cmp.Or(first(!x.GetArchived(), !y.GetArchived()), first(x.GetPinned(), y.GetPinned()),
			first(x.GetOwner().GetSince() != nil, y.GetOwner().GetSince() != nil), latest(x, y))
	})
	for _, under := range children {
		slices.SortStableFunc(under, func(a, b int) int { return latest(listed[a], listed[b]) })
	}
	ordered := make([]*sessionsv1.Session, 0, len(listed))
	seen := make([]bool, len(listed))
	var walk func(i int, depth int32)
	walk = func(i int, depth int32) {
		if seen[i] {
			return
		}
		seen[i] = true
		listed[i].Depth = depth
		ordered = append(ordered, listed[i])
		for _, child := range children[i] {
			walk(child, depth+1)
		}
	}
	for _, root := range roots {
		walk(root, 0)
	}
	// A cycle of parents leaves sessions no root reaches: each starts a tree of its own.
	for i := range listed {
		walk(i, 0)
	}
	s.related(ctx, store, ordered)
	lives := s.sessions.Lives(ctx, profile)
	for _, session := range ordered {
		if live, ok := lives[session.GetId()]; ok {
			session.Live = &sessionsv1.LiveState{Busy: live.Busy, Waiting: live.Waiting, WaitingOn: live.WaitingOn, Failed: live.Failed,
				Holder: live.Holder, Mine: live.Mine, Shared: live.Shared, Activity: live.Activity}
		}
	}
	return ordered
}

// related fills the parent title, source title and relation title of each session, reading the parents the listing left out in one
// store read. A parent that cannot be read leaves its title empty.
func (s *service) related(ctx context.Context, store sessions.Store, listed []*sessionsv1.Session) {
	titles := make(map[string]string, len(listed))
	for _, session := range listed {
		titles[session.GetId()] = session.GetTitle()
	}
	var missing []string
	for _, session := range listed {
		if parent := session.GetParentId(); parent != "" {
			if _, ok := titles[parent]; !ok && !slices.Contains(missing, parent) {
				missing = append(missing, parent)
			}
		}
	}
	if len(missing) > 0 {
		parents, err := store.Sessions(ctx, missing)
		if err != nil {
			log.Debug().Err(err).Msg("Session tree left out parent titles because the parents could not be read")
		}
		for _, parent := range parents {
			titles[parent.GetId()] = parent.GetTitle()
		}
	}
	for _, session := range listed {
		parent := strs.Line(safetext.CleanText(titles[session.GetParentId()]))
		if session.GetParentId() == "" {
			parent = ""
		}
		session.ParentTitle = parent
		session.SourceTitle = s.sourceTitle(session.GetSource())
		session.RelationTitle = relationTitle(session.GetRelation(), session.GetParentId() != "", parent)
	}
}

// sourceTitle says in English where a session with source came from, as the other texts of the session service do: the title of the chat
// platform or other source the server runs work from, the kind of client app, or one of the sources the server starts sessions from
// itself.
func (s *service) sourceTitle(source string) string {
	source = surface.Normalize(source)
	if source == "" {
		return ""
	}
	if title := s.sessions.SourceTitle(source); title != "" {
		return title
	}
	switch source {
	case surface.Cron:
		return "A scheduled job"
	case surface.Subagent:
		return "A subagent"
	case surface.Kanban:
		return "A task board"
	case surface.Local:
		return "An icebath client"
	}
	if kind := surface.Kind(source); kind != "" {
		return strs.Capital(surface.Said(kind))
	}
	return strs.Capital(source)
}

// relationTitle says in English how a session came from its parent, naming the parent when it has a title, or returns "" for a session
// with no parent relation.
func relationTitle(relation string, parented bool, parent string) string {
	if !parented {
		return ""
	}
	named := func(with, without string) string {
		if parent != "" {
			return with + " " + parent
		}
		return without
	}
	switch relation {
	case sessions.RelationContinuation:
		return named("Continues", "Continues an earlier session")
	case sessions.RelationBranch:
		return named("Clone of", "Clone of another session")
	case sessions.RelationSubagent:
		return named("Subagent for", "Subagent")
	case sessions.RelationFork:
		return named("Fork of", "Fork of another session")
	case sessions.RelationSpawned:
		return named("Spawned by", "Spawned by another session")
	}
	return ""
}

// archivedLeft reports whether the profile of filter holds archived sessions a listing with filter left out.
func archivedLeft(ctx context.Context, store sessions.Store, filter *sessionsv1.Filter) bool {
	if filter.GetIncludeArchived() || filter.GetOnlyArchived() {
		return false
	}
	probe := &sessionsv1.Filter{Profile: filter.GetProfile(), OnlyArchived: true, IncludeChildren: filter.GetIncludeChildren(),
		IncludeEmpty: filter.GetIncludeEmpty(), Limit: 1}
	count, err := store.Count(ctx, probe)
	return err == nil && count > 0
}

// placed returns filter with its folder read into the workspace key the store matches, or filter itself when it names no folder.
func placed(ctx context.Context, filter *sessionsv1.Filter) (*sessionsv1.Filter, error) {
	folder := strings.TrimSpace(filter.GetFolder())
	if folder == "" {
		return filter, nil
	}
	workspace := workspaceOf(ctx, folder)
	if key := strings.TrimSpace(filter.GetWorkspaceKey()); key != "" && filepath.Clean(key) != workspace {
		return nil, invalid(errBothPlaces)
	}
	out := proto.Clone(filter).(*sessionsv1.Filter)
	out.WorkspaceKey = workspace
	return out, nil
}

// invalid returns an InvalidArgument error that says text.
func invalid(text string) error {
	return connect.NewError(connect.CodeInvalidArgument, text)
}

// first orders a before b when only a holds.
func first(a, b bool) int {
	switch {
	case a && !b:
		return -1
	case b && !a:
		return 1
	}
	return 0
}

// latest orders the session with the newer activity first.
func latest(a, b *sessionsv1.Session) int {
	return activity(b).Compare(activity(a))
}

// activity returns when session was last used, else when it started.
func activity(session *sessionsv1.Session) time.Time {
	if at := session.GetUpdated(); at != nil {
		return at.AsTime()
	}
	return session.GetCreated().AsTime()
}
