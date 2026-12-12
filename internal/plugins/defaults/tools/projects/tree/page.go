package tree

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	projectsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Paging bounds: the default and largest page, the profiles holding snapshots, and how long a snapshot serves later pages.
const (
	DefaultPage      = 25
	MostPage         = 200
	snapshotProfiles = 32
	snapshotFor      = 2 * time.Minute
	cursorVersion    = 1
)

// ErrCursor reports a malformed cursor, one from another version, or one for another project.
var ErrCursor = errors.New("The page cursor is not valid for this project. Load the project's sessions again from the first page.")

// Clamp bounds a requested page size to between one and MostPage.
func Clamp(page int) int {
	return max(1, min(MostPage, page))
}

// cursor is the keyset position after which the next page starts, plus the snapshot it was cut from.
type cursor struct {
	Version  int    `json:"v"`
	Project  string `json:"p"`
	At       int64  `json:"t"`
	Session  string `json:"id"`
	Snapshot string `json:"s"`
}

// encode returns the cursor for the page ending at row.
func encode(project string, row *sessionsv1.Session, snapshot string) string {
	data, _ := json.Marshal(cursor{Version: cursorVersion, Project: project, At: at(row), Session: row.GetId(), Snapshot: snapshot})
	return base64.RawURLEncoding.EncodeToString(data)
}

// decode parses a cursor and checks that it belongs to project.
func decode(raw, project string) (cursor, error) {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(raw), "="))
	if err != nil {
		return cursor{}, ErrCursor
	}
	var c cursor
	if json.Unmarshal(data, &c) != nil || c.Version != cursorVersion || c.Project != project || c.Session == "" {
		return cursor{}, ErrCursor
	}
	return c, nil
}

// after reports whether row sorts strictly after the cursor's anchor in newest-first order.
func (c cursor) after(row *sessionsv1.Session) bool {
	t := at(row)
	return t < c.At || t == c.At && row.GetId() < c.Session
}

// entry is one project of a snapshot: its full node, its ordered sessions, and the content hash its cursors carry.
type entry struct {
	node     *projectsv1.TreeNode
	ordered  []*sessionsv1.Session
	snapshot string
}

// snapshot is one cached build of a profile's projects. It follows the session store's change feed while cached: a change to a
// session one of its projects carries invalidates that project, and any other change invalidates the whole snapshot, since the
// session may have moved into a project, been restored, or been created older than a page anchor.
type snapshot struct {
	made      time.Time
	window    int
	truncated bool
	projects  map[string]entry
	// owners maps every session and conversation ID the snapshot carries to the project holding it
	owners map[string]string
	// changes is the store's change feed, subscribed before the build so changes made while it ran count too
	changes <-chan []string
	stop    func()
	// expiry drops the snapshot once it outlives snapshotFor, ending its change feed
	expiry *time.Timer
	stale  map[string]bool
	broad  bool
	// catalog is the digest of every project when the build started, so a project change made anywhere ends the snapshot
	catalog string
}

// watched starts a snapshot of src's profile by subscribing to its session changes and reading its projects; the caller builds it and
// either keeps it or calls close.
func watched(src Source, window int) *snapshot {
	changes, stop := src.Store.Subscribe()
	return &snapshot{window: window, projects: map[string]entry{}, owners: map[string]string{}, changes: changes, stop: stop,
		stale: map[string]bool{}, catalog: catalogOf(src)}
}

// catalogOf returns a digest of every project, archived ones included, as src's projects host holds them now, or "" when they cannot be
// read. A project created, renamed, archived, restored or deleted, or a folder added, removed or made main, here or by another
// process, changes it.
func catalogOf(src Source) string {
	if src.Projects == nil {
		return ""
	}
	kept, err := src.Projects.List(true)
	if err != nil {
		return ""
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// add records one project entry and the sessions it carries.
func (s *snapshot) add(id string, e entry) {
	s.projects[id] = e
	for _, row := range e.ordered {
		s.owners[row.GetId()] = id
		if conversation := row.GetConversationId(); conversation != "" {
			s.owners[conversation] = id
		}
	}
}

// close ends the snapshot's change feed and its expiry timer.
func (s *snapshot) close() {
	if s.expiry != nil {
		s.expiry.Stop()
	}
	s.stop()
}

// settle takes the change batches waiting on the feed and marks what they invalidate. An empty batch is the store's broad
// invalidation.
func (s *snapshot) settle() {
	for {
		select {
		case batch := <-s.changes:
			if len(batch) == 0 {
				s.broad = true
			}
			for _, id := range batch {
				project, ok := s.owners[id]
				if !ok {
					s.broad = true
					break
				}
				s.stale[project] = true
			}
		default:
			return
		}
	}
}

// serves reports whether the snapshot still answers pages of project, given catalog, the digest of the projects as they stand now.
func (s *snapshot) serves(project, catalog string) bool {
	s.settle()
	return !s.broad && !s.stale[project] && time.Since(s.made) <= snapshotFor && s.catalog != "" && s.catalog == catalog
}

// profileSlot keeps a profile's latest tree snapshot and latest single-project snapshot.
type profileSlot struct {
	tree, project *snapshot
}

// digest hashes a project's ID, count, and ordered sessions, so an unchanged project keeps identical cursors across refreshes.
func digest(id string, node *projectsv1.TreeNode, ordered []*sessionsv1.Session) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d", id, node.GetCount())
	for _, row := range ordered {
		fmt.Fprintf(h, "\x00%s:%d", row.GetId(), at(row))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// keep stores a snapshot in the profile's slot, replacing the one it supersedes, arming its expiry, and evicting the least
// recently used profiles past the bound.
func (t *Trees) keep(profile string, snap *snapshot, whole bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.snapshots[profile]
	if s == nil {
		s = &profileSlot{}
		t.snapshots[profile] = s
	}
	t.touch(profile)
	held := &s.project
	if whole {
		held = &s.tree
	}
	if *held != nil {
		(*held).close()
	}
	*held = snap
	snap.expiry = time.AfterFunc(snapshotFor, func() { t.expire(profile, snap) })
	for len(t.order) > snapshotProfiles {
		t.drop(t.order[0])
	}
}

// drop closes and forgets every snapshot of profile; the caller holds t.mu.
func (t *Trees) drop(profile string) {
	if s := t.snapshots[profile]; s != nil {
		for _, snap := range []*snapshot{s.tree, s.project} {
			if snap != nil {
				snap.close()
			}
		}
	}
	delete(t.snapshots, profile)
	if i := slices.Index(t.order, profile); i >= 0 {
		t.order = slices.Delete(t.order, i, i+1)
	}
}

// expire drops snap from profile's slot when it is still held there, so an outlived snapshot stops following store changes.
func (t *Trees) expire(profile string, snap *snapshot) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.snapshots[profile]
	switch {
	case s == nil:
		return
	case s.tree == snap:
		s.tree = nil
	case s.project == snap:
		s.project = nil
	default:
		return
	}
	snap.stop()
	if s.tree == nil && s.project == nil {
		t.drop(profile)
	}
}

// touch moves profile to the most recently used end; the caller holds t.mu.
func (t *Trees) touch(profile string) {
	if i := slices.Index(t.order, profile); i >= 0 {
		t.order = slices.Delete(t.order, i, i+1)
	}
	t.order = append(t.order, profile)
}

// Forget drops every cached snapshot, so the next page of every profile is cut from a fresh build. Projects are shared by every
// profile, so a project change reaches them all.
func (t *Trees) Forget() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for profile := range t.snapshots {
		t.drop(profile)
	}
}

// lookup finds a live snapshot entry for project matching the cursor's snapshot. A snapshot a session change or a project change
// invalidated is skipped, and so is a truncated snapshot when the request reads a wider window than it did. catalog is the digest of the
// projects as they stand now.
func (t *Trees) lookup(profile, project, id string, window int, catalog string) (entry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.snapshots[profile]
	if s == nil {
		return entry{}, false
	}
	t.touch(profile)
	for _, snap := range []*snapshot{s.project, s.tree} {
		if snap == nil || !snap.serves(project, catalog) {
			continue
		}
		if snap.truncated && (window == 0 || snap.window > 0 && window > snap.window) {
			continue
		}
		if got, ok := snap.projects[project]; ok && got.snapshot == id {
			return got, true
		}
	}
	return entry{}, false
}

// Marks names the sessions to keep beside a page: the client's pins and the conversations running a turn now.
type Marks struct {
	Pinned, Running map[string]bool
}

// pinned reports whether a row is pinned on the server or by the client.
func (m Marks) pinned(row *sessionsv1.Session) bool {
	return row.GetPinned() || m.Pinned[row.GetId()] || m.Pinned[row.GetConversationId()]
}

// running reports whether a row's conversation is running a turn.
func (m Marks) running(row *sessionsv1.Session) bool {
	return row.GetTurnRunning() || m.Running[row.GetId()] || m.Running[row.GetConversationId()]
}

// slice cuts one page from a project's ordered sessions without changing the cached node. Lanes keep their counts; with lanes set
// they also carry the page's rows, otherwise the page rides in previews. The first page also carries the shelf of pinned and
// running sessions outside it.
func slice(e entry, page int, after *cursor, marks Marks, lanes bool) *projectsv1.TreeNode {
	eligible := e.ordered
	if after != nil {
		eligible = slices.DeleteFunc(slices.Clone(eligible), func(row *sessionsv1.Session) bool { return !after.after(row) })
	}
	rows := eligible[:min(page, len(eligible))]
	more := len(eligible) > page
	onPage := map[string]bool{}
	for _, row := range rows {
		onPage[row.GetId()] = true
	}
	var shelf []*sessionsv1.Session
	if after == nil {
		for _, row := range e.ordered {
			if !onPage[row.GetId()] && (marks.pinned(row) || marks.running(row)) {
				shelf = append(shelf, row)
			}
		}
	}
	full := e.node
	out := &projectsv1.TreeNode{Id: full.GetId(), Label: full.GetLabel(), Path: full.GetPath(), Color: full.GetColor(), Icon: full.GetIcon(),
		Auto: full.GetAuto(), Home: full.GetHome(), Count: full.GetCount(), Active: full.GetActive(), Tokens: full.GetTokens(),
		Cost: full.GetCost(), More: proto.Bool(more), Shelf: shelf}
	if more && len(rows) > 0 {
		out.Cursor = encode(full.GetId(), rows[len(rows)-1], e.snapshot)
	}
	for _, repo := range full.GetRepos() {
		copied := &projectsv1.TreeRepo{Id: repo.GetId(), Label: repo.GetLabel(), Path: repo.GetPath(), Count: repo.GetCount()}
		for _, lane := range repo.GetLanes() {
			kept := &projectsv1.TreeLane{Id: lane.GetId(), Label: lane.GetLabel(), Path: lane.GetPath(), Main: lane.GetMain(),
				Kanban: lane.GetKanban(), Git: lane.GetGit(), Count: lane.GetCount()}
			if lanes {
				for _, row := range lane.GetSessions() {
					if onPage[row.GetId()] {
						kept.Sessions = append(kept.Sessions, row)
					}
				}
			}
			copied.Lanes = append(copied.Lanes, kept)
		}
		out.Repos = append(out.Repos, copied)
	}
	if !lanes {
		out.Previews = rows
	}
	seen := map[string]bool{}
	for _, row := range slices.Concat(rows, shelf) {
		if id := row.GetId(); id != "" && !seen[id] {
			seen[id] = true
			out.SessionIds = append(out.SessionIds, id)
		}
	}
	return out
}

// Paged builds the whole tree with every lane filled, caches it as the profile's tree snapshot, and cuts each project to its
// newest page plus shelf and cursor. When the window cut the session list short, a project without more rows inside it leaves More
// unset, so clients page it to learn whether older sessions exist past the window.
func (t *Trees) Paged(ctx context.Context, src Source, page, window int, marks Marks) (Built, error) {
	page = Clamp(page)
	snap := watched(src, window)
	built, err := t.Build(ctx, src, Ask{Hydrate: true, Window: window, Discovered: true, Pinned: true, Collect: true})
	if err != nil {
		snap.close()
		return Built{}, err
	}
	snap.made, snap.truncated = time.Now(), built.Truncated
	for _, node := range built.Nodes {
		ordered := built.Collected[node.GetId()]
		snap.add(node.GetId(), entry{node: node, ordered: ordered, snapshot: digest(node.GetId(), node, ordered)})
	}
	t.keep(src.profileKey(), snap, true)
	out := Built{Active: built.Active, Truncated: built.Truncated}
	seen := map[string]bool{}
	for _, node := range built.Nodes {
		cut := slice(snap.projects[node.GetId()], page, nil, marks, false)
		if built.Truncated && !cut.GetMore() {
			cut.More, cut.Cursor = nil, ""
		}
		out.Nodes = append(out.Nodes, cut)
		for _, id := range cut.GetSessionIds() {
			if !seen[id] {
				seen[id] = true
				out.Scoped = append(out.Scoped, id)
			}
		}
	}
	return out, nil
}

// Page returns one cursor-paged project node with lanes filled. A cursor whose snapshot is still cached pages that snapshot;
// otherwise the project is rebuilt and the page still resumes strictly after the cursor's anchor session.
func (t *Trees) Page(ctx context.Context, src Source, project string, page int, raw string, window int, marks Marks) (*projectsv1.TreeNode,
	error) {
	page = Clamp(page)
	var after *cursor
	if raw != "" {
		parsed, err := decode(raw, project)
		if err != nil {
			return nil, err
		}
		after = &parsed
	}
	profile := src.profileKey()
	var found entry
	ok := false
	if after != nil {
		found, ok = t.lookup(profile, project, after.Snapshot, window, catalogOf(src))
	}
	if !ok {
		snap := watched(src, window)
		// Discovered repositories are projects of the tree too, so a drill-in into one finds it.
		built, err := t.Build(ctx, src, Ask{Hydrate: true, Window: window, Discovered: true, Pinned: true, Only: project, Collect: true})
		if err != nil || len(built.Nodes) == 0 {
			snap.close()
			return nil, err
		}
		node := built.Nodes[0]
		ordered := built.Collected[project]
		found = entry{node: node, ordered: ordered, snapshot: digest(project, node, ordered)}
		snap.made, snap.truncated = time.Now(), built.Truncated
		snap.add(project, found)
		t.keep(profile, snap, false)
	}
	return slice(found, page, after, marks, true), nil
}
