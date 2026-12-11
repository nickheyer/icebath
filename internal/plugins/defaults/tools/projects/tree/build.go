// Package tree builds the project, repository, lane, and session tree that sidebars show, and pages each project's sessions.
package tree

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/projects"
	projectsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Home is the ID and label of the bucket holding sessions no project claims (no folder, a bare home folder, a deleted workspace).
const (
	Home      = "__no_project__"
	HomeLabel = "Home"
)

// Lane ID markers: a main checkout lane is <repo>::branch::<branch> and the task board lane is <repo>::kanban.
const (
	branchMarker = "::branch::"
	kanbanMarker = "::kanban"
)

// trunkBranch is the label of a main checkout lane whose branch was never recorded.
const trunkBranch = "main"

// trunks are branch names pinned to the top of a repository's lanes.
var trunks = map[string]bool{"main": true, "master": true, "trunk": true, "develop": true}

// siblingProbes bounds the resolver calls spent finding the repository of a deleted <repo>-<suffix> worktree.
const siblingProbes = 4

// Checkout is a folder's place in git: the main checkout of its repository and the checkout holding the folder.
type Checkout struct {
	Repo, Tree string
	// Main is true when the folder sits in the repository's main checkout.
	Main bool
}

// Input carries everything one tree build reads.
type Input struct {
	// Projects are the explicit, unarchived projects in list order.
	Projects []projects.Project
	// Sessions are the session rows to place, newest first.
	Sessions []*sessionsv1.Session
	// Found are discovered repositories shown as automatic projects even without sessions.
	Found []projects.Found
	// Resolve places a folder in git; nil places every folder by path alone.
	Resolve func(path string) (Checkout, bool)
	// Junk flags repository roots that never become automatic projects, and Plain flags non-git folders that stay unscoped.
	Junk, Plain func(path string) bool
	// Exists keeps deleted folders from becoming phantom automatic projects; nil keeps everything.
	Exists func(path string) bool
	// Previews is the number of newest sessions carried on each node.
	Previews int
	// Hydrate keeps session rows in lanes; without it lanes carry counts only.
	Hydrate bool
	// Only builds just the node with this ID, exactly as the full tree has it; other explicit projects are skipped.
	Only string
	// Collect receives every node's sessions in newest-first order when not nil.
	Collect map[string][]*sessionsv1.Session
}

// Tree is the result of one build.
type Tree struct {
	Nodes []*projectsv1.TreeNode
	// Scoped lists the IDs of every session placed in a project.
	Scoped []string
}

// placement is where one session lands: its repository and lane.
type placement struct {
	repo, repoLabel           string
	lane, laneLabel, lanePath string
	main, kanban, git         bool
}

// at returns a session's activity time in nanoseconds, falling back to its start time.
func at(s *sessionsv1.Session) int64 {
	if t := s.GetUpdated(); t != nil && !t.AsTime().IsZero() {
		return t.AsTime().UnixNano()
	}
	if t := s.GetCreated(); t != nil {
		return t.AsTime().UnixNano()
	}
	return 0
}

// newer orders sessions newest first, breaking time ties by descending ID so pages are deterministic.
func newer(a, b *sessionsv1.Session) int {
	if c := cmp.Compare(at(b), at(a)); c != 0 {
		return c
	}
	return cmp.Compare(b.GetId(), a.GetId())
}

// newest returns the latest activity time among sessions.
func newest(sessions []*sessionsv1.Session) int64 {
	var latest int64
	for _, s := range sessions {
		latest = max(latest, at(s))
	}
	return latest
}

// stamp converts nanoseconds into a timestamp, or nil for zero.
func stamp(nanos int64) *timestamppb.Timestamp {
	if nanos == 0 {
		return nil
	}
	return timestamppb.New(time.Unix(0, nanos))
}

func cwd(s *sessionsv1.Session) string    { return strings.TrimSpace(s.GetDirectory()) }
func branch(s *sessionsv1.Session) string { return strings.TrimSpace(s.GetGitBranch()) }
func root(s *sessionsv1.Session) string   { return strings.TrimSpace(s.GetGitRoot()) }

func placed(repo, lane, label, path string, main, kanban, git bool) *placement {
	return &placement{repo: repo, repoLabel: cmp.Or(base(repo), repo), lane: lane, laneLabel: label, lanePath: path, main: main,
		kanban: kanban, git: git}
}

// trunk places a session on its repository's main checkout lane; an unrecorded branch folds into the trunk lane.
func trunk(repo, b string) *placement {
	b = cmp.Or(strings.TrimSpace(b), trunkBranch)
	return placed(repo, repo+branchMarker+b, b, repo, true, false, true)
}

// board places a session on the lane collecting its repository's task board worktrees.
func board(repo, dir string) *placement {
	return placed(repo, repo+kanbanMarker, "kanban", dir, false, true, true)
}

// builder holds the per-build caches of one tree build.
type builder struct {
	Input
	memo map[[3]string]*placement
}

// sibling finds the repository of a deleted <repo>-<suffix> worktree by trimming one -<segment> at a time off each ancestor's
// name, deepest first, within a bounded number of resolver calls.
func (b *builder) sibling(dir string) string {
	probes := 0
	path := strings.TrimRight(dir, `/\`)
	for path != "" && probes < siblingProbes {
		parts := strings.Split(base(path), "-")
		for i := len(parts) - 1; i > 0 && probes < siblingProbes; i-- {
			probes++
			if found, ok := b.Resolve(renamed(path, strings.Join(parts[:i], "-"))); ok && found.Repo != "" {
				return strings.TrimSpace(found.Repo)
			}
		}
		path = renamed(path, "")
	}
	return ""
}

// heuristic places a folder by its path alone, for folders git cannot place and sessions without a recorded root.
func heuristic(path string) *placement {
	name := base(path)
	if name == "" {
		return nil
	}
	if dir := kanbanOf(path); dir != "" {
		return board(renamed(dir, ""), dir)
	}
	if m := suffixed.FindStringSubmatch(name); m != nil {
		return placed(renamed(path, m[1]), path, m[2], path, false, false, true)
	}
	// Without any git knowledge the lane is the folder itself, which clients must never switch branches in.
	return placed(path, path+branchMarker+trunkBranch, name, path, true, false, false)
}

// place puts a folder on its repository and lane: a live git probe first, then the recorded root, then a deleted worktree's
// sibling repository, then the path alone.
func (b *builder) place(dir, br, recorded string) *placement {
	if b.Resolve != nil {
		if found, ok := b.Resolve(dir); ok && found.Repo != "" && found.Tree != "" {
			switch {
			case key(found.Tree) == key(found.Repo) || found.Main:
				return trunk(found.Repo, br)
			case kanbanOf(found.Tree) != "":
				return board(found.Repo, kanbanOf(found.Tree))
			}
			return placed(found.Repo, found.Tree, cmp.Or(base(found.Tree), found.Tree), found.Tree, false, false, true)
		}
	}
	if recorded != "" {
		if dir := kanbanOf(dir); dir != "" {
			return board(recorded, dir)
		}
		return trunk(recorded, br)
	}
	if b.Resolve != nil {
		if repo := b.sibling(dir); repo != "" {
			return trunk(repo, br)
		}
	}
	return heuristic(dir)
}

// placeSession places a session by its folder, else its recorded root; sessions with neither stay unplaced.
// Rows sharing a folder, branch, and recorded root place identically, so placements are memoized for the build.
func (b *builder) placeSession(s *sessionsv1.Session) *placement {
	memo := [3]string{cwd(s), branch(s), root(s)}
	if found, ok := b.memo[memo]; ok {
		return found
	}
	var found *placement
	if anchor := cmp.Or(memo[0], memo[2]); anchor != "" {
		found = b.place(anchor, memo[1], memo[2])
	}
	b.memo[memo] = found
	return found
}

// repoOf returns the main checkout a session belongs to, folding linked worktrees into their repository.
func (b *builder) repoOf(s *sessionsv1.Session) string {
	if dir := cwd(s); dir != "" && b.Resolve != nil {
		if found, ok := b.Resolve(dir); ok && found.Repo != "" {
			return found.Repo
		}
	}
	return root(s)
}

// laneOrder pins trunk lanes first and the task board lane last, ordering the rest by recency and then label.
func laneOrder(a, b *projectsv1.TreeLane, recency map[*projectsv1.TreeLane]int64) int {
	rank := func(l *projectsv1.TreeLane) (int, int) {
		first, last := 1, 0
		if l.GetMain() && trunks[strings.ToLower(l.GetLabel())] {
			first = 0
		}
		if l.GetKanban() {
			last = 1
		}
		return first, last
	}
	af, al := rank(a)
	bf, bl := rank(b)
	return cmp.Or(cmp.Compare(af, bf), cmp.Compare(al, bl), cmp.Compare(recency[b], recency[a]),
		cmp.Compare(strings.ToLower(a.GetLabel()), strings.ToLower(b.GetLabel())))
}

// labeled is a node whose basename label may collide with a sibling's.
type labeled interface {
	GetLabel() string
	GetPath() string
}

// disambiguate grows colliding basename labels into path-prefixed labels until they differ.
func disambiguate[T labeled](items []T, set func(T, string)) {
	buckets := map[string][]T{}
	var order []string
	for _, item := range items {
		if _, ok := buckets[item.GetLabel()]; !ok {
			order = append(order, item.GetLabel())
		}
		buckets[item.GetLabel()] = append(buckets[item.GetLabel()], item)
	}
	for _, label := range order {
		var pathed []T
		for _, item := range buckets[label] {
			if item.GetPath() != "" {
				pathed = append(pathed, item)
			}
		}
		if len(pathed) < 2 {
			continue
		}
		deepest := 0
		for _, item := range pathed {
			deepest = max(deepest, len(parents(item.GetPath())))
		}
		for depth := 1; depth <= deepest; depth++ {
			seen := map[string]bool{}
			for _, item := range pathed {
				up := parents(item.GetPath())
				prefix := strings.Join(up[max(0, len(up)-depth):], "/")
				name := cmp.Or(base(item.GetPath()), item.GetPath())
				if prefix != "" {
					name = prefix + "/" + name
				}
				set(item, name)
				seen[name] = true
			}
			if len(seen) == len(pathed) {
				break
			}
		}
	}
}

func setLane(l *projectsv1.TreeLane, label string) { l.Label = label }
func setRepo(r *projectsv1.TreeRepo, label string) { r.Label = label }
func setNode(n *projectsv1.TreeNode, label string) { n.Label = label }

// repos builds the repository and lane subtree for a set of sessions. With unplaced set (explicit projects), sessions without a
// folder or root keep a folderless lane so the project's drill-in never drops them.
func (b *builder) repos(sessions []*sessionsv1.Session, unplaced bool) []*projectsv1.TreeRepo {
	type laned struct {
		lane  *projectsv1.TreeLane
		where *placement
		rows  []*sessionsv1.Session
	}
	lanes := map[string]*laned{}
	var order []string
	var loose []*sessionsv1.Session
	for _, s := range sessions {
		where := b.placeSession(s)
		if where == nil {
			if unplaced {
				loose = append(loose, s)
			}
			continue
		}
		id := laneKey(where.lane)
		got, ok := lanes[id]
		if !ok {
			got = &laned{where: where, lane: &projectsv1.TreeLane{Id: where.lane, Label: where.laneLabel, Path: where.lanePath, Main: where.main,
				Kanban: where.kanban, Git: where.git}}
			lanes[id] = got
			order = append(order, id)
		}
		got.rows = append(got.rows, s)
	}
	byRepo := map[string]*projectsv1.TreeRepo{}
	var repos []*projectsv1.TreeRepo
	recency := map[*projectsv1.TreeLane]int64{}
	for _, id := range order {
		got := lanes[id]
		slices.SortStableFunc(got.rows, newer)
		got.lane.Count = int32(len(got.rows))
		recency[got.lane] = newest(got.rows)
		if b.Hydrate {
			got.lane.Sessions = got.rows
		}
		repoKey := key(got.where.repo)
		repo, ok := byRepo[repoKey]
		if !ok {
			repo = &projectsv1.TreeRepo{Id: got.where.repo, Label: got.where.repoLabel, Path: got.where.repo}
			byRepo[repoKey] = repo
			repos = append(repos, repo)
		}
		repo.Lanes = append(repo.Lanes, got.lane)
		repo.Count += int32(len(got.rows))
	}
	for _, repo := range repos {
		slices.SortStableFunc(repo.Lanes, func(x, y *projectsv1.TreeLane) int { return laneOrder(x, y, recency) })
		disambiguate(repo.Lanes, setLane)
	}
	disambiguate(repos, setRepo)
	if len(loose) > 0 {
		slices.SortStableFunc(loose, newer)
		repos = append(repos, homeRepo(loose, b.Hydrate))
	}
	return repos
}

// homeRepo is the folderless repository whose one lane carries sessions without a folder.
func homeRepo(rows []*sessionsv1.Session, hydrate bool) *projectsv1.TreeRepo {
	lane := &projectsv1.TreeLane{Id: Home, Label: HomeLabel, Count: int32(len(rows))}
	if hydrate {
		lane.Sessions = rows
	}
	return &projectsv1.TreeRepo{Id: Home, Label: HomeLabel, Lanes: []*projectsv1.TreeLane{lane}, Count: int32(len(rows))}
}

// seed adds every declared project folder as a repository, even without sessions, so an entered project never renders blank.
func (b *builder) seed(repos []*projectsv1.TreeRepo, folders []projects.Folder) []*projectsv1.TreeRepo {
	seen := map[string]bool{}
	for _, repo := range repos {
		for _, value := range []string{repo.GetId(), repo.GetPath()} {
			if value != "" {
				seen[key(value)] = true
			}
		}
	}
	seeded := slices.Clone(repos)
	for _, folder := range folders {
		raw := strings.TrimSpace(folder.Path)
		if raw == "" {
			continue
		}
		top := strings.TrimRight(raw, `/\`)
		if b.Resolve != nil {
			if found, ok := b.Resolve(raw); ok && found.Repo != "" {
				top = found.Repo
			}
		}
		k := key(top)
		if k == "" || seen[k] {
			continue
		}
		seeded = append(seeded, &projectsv1.TreeRepo{Id: top, Label: cmp.Or(base(top), top), Path: top})
		seen[k] = true
	}
	if len(seeded) != len(repos) {
		disambiguate(seeded, setRepo)
	}
	return seeded
}

// owner indexes project folders by comparison key, deepest folder winning and ties keeping the first project.
type owner struct {
	byPath map[string]ownership
}

type ownership struct {
	project *projects.Project
	depth   int
}

func index(list []projects.Project) owner {
	o := owner{byPath: map[string]ownership{}}
	for i := range list {
		for _, folder := range list[i].Folders {
			segs := identity(folder.Path)
			k := strings.Join(segs, "/")
			if len(segs) > 0 && len(segs) > o.byPath[k].depth {
				o.byPath[k] = ownership{project: &list[i], depth: len(segs)}
			}
		}
	}
	return o
}

// match returns the project owning target by its longest ancestor folder, and that folder's depth.
func (o owner) match(target string) ownership {
	segs := identity(target)
	for end := len(segs); end > 0; end-- {
		if hit, ok := o.byPath[strings.Join(segs[:end], "/")]; ok {
			return hit
		}
	}
	return ownership{depth: -1}
}

// projectOf finds the explicit project owning a session's folder or repository, the deeper folder winning and ties keeping the folder.
func (b *builder) projectOf(s *sessionsv1.Session, folders owner) *projects.Project {
	best := ownership{depth: -1}
	for _, target := range []string{cwd(s), b.repoOf(s)} {
		if target == "" {
			continue
		}
		if hit := folders.match(target); hit.depth > best.depth {
			best = hit
		}
	}
	return best.project
}

// node assembles a project node over the sessions it claims.
func (b *builder) node(id, label, path string, repos []*projectsv1.TreeRepo, count int32, active int64, rows []*sessionsv1.Session) *projectsv1.TreeNode {
	n := &projectsv1.TreeNode{Id: id, Label: label, Path: path, Count: count, Active: stamp(active), Repos: repos, Previews: b.previews(rows)}
	for _, s := range rows {
		usage := s.GetUsage()
		n.Tokens += usage.GetInput() + usage.GetOutput()
		if usage.GetBilled() {
			n.Cost += usage.GetActualCost()
		} else {
			n.Cost += usage.GetEstimatedCost()
		}
		if s.GetId() != "" {
			n.SessionIds = append(n.SessionIds, s.GetId())
		}
	}
	return n
}

// previews returns the newest sessions of a node, up to the build's preview count.
func (b *builder) previews(rows []*sessionsv1.Session) []*sessionsv1.Session {
	if b.Previews <= 0 || len(rows) == 0 {
		return nil
	}
	sorted := slices.SortedStableFunc(slices.Values(rows), newer)
	return sorted[:min(b.Previews, len(sorted))]
}

// collect records a node's sessions in newest-first order for paging.
func (b *builder) collect(id string, rows []*sessionsv1.Session) {
	if b.Collect != nil {
		b.Collect[id] = slices.SortedStableFunc(slices.Values(rows), newer)
	}
}

// bucket groups leftover sessions for one automatic project.
type bucket struct {
	root string
	rows []*sessionsv1.Session
}

// auto groups unowned sessions by automatic project root (their repository, else the folder of a non-git workspace); the rest go
// to the home bucket.
func (b *builder) auto(unowned []*sessionsv1.Session) ([]*bucket, []*sessionsv1.Session) {
	byRoot := map[string]*bucket{}
	var order []*bucket
	var homeless []*sessionsv1.Session
	for _, s := range unowned {
		top := b.repoOf(s)
		if top != "" {
			// A junk root or one gone from disk never becomes an automatic project, and is never reread as a folder project.
			if b.Junk(top) || !b.Exists(top) {
				top = ""
			}
		} else if dir := cwd(s); dir != "" && !b.Plain(dir) {
			// A path-only placement whose folder is gone would mint a project that can only be dismissed by hand.
			if where := b.placeSession(s); where != nil && b.Exists(where.repo) {
				top = where.repo
			}
		}
		k := ""
		if top != "" {
			k = key(top)
		}
		if k == "" {
			homeless = append(homeless, s)
			continue
		}
		got, ok := byRoot[k]
		if !ok {
			got = &bucket{root: top}
			byRoot[k] = got
			order = append(order, got)
		}
		got.rows = append(got.rows, s)
	}
	return order, homeless
}

// Build places sessions into the authoritative tree: the home bucket first when it holds anything, then explicit projects
// (always shown, even empty), automatic projects from leftover sessions, and discovered repositories without sessions.
func Build(in Input) Tree {
	b := &builder{Input: in, memo: map[[3]string]*placement{}}
	if in.Junk == nil {
		b.Junk = func(string) bool { return false }
	}
	if in.Plain == nil {
		b.Plain = func(string) bool { return false }
	}
	if in.Exists == nil {
		b.Exists = func(string) bool { return true }
	}
	active := map[string]bool{}
	for _, project := range in.Projects {
		active[project.ID] = true
	}
	folders := index(in.Projects)
	claimed := map[string][]*sessionsv1.Session{}
	var unowned, detached []*sessionsv1.Session
	for _, s := range in.Sessions {
		switch {
		case s.GetProjectDetached():
			detached = append(detached, s)
		case active[s.GetProjectId()]:
			claimed[s.GetProjectId()] = append(claimed[s.GetProjectId()], s)
		default:
			// No project, or one archived or deleted since: infer the owner from the session's folder.
			if found := b.projectOf(s, folders); found != nil {
				claimed[found.ID] = append(claimed[found.ID], s)
			} else {
				unowned = append(unowned, s)
			}
		}
	}
	var out Tree
	scope := func(rows []*sessionsv1.Session) {
		for _, s := range rows {
			if s.GetId() != "" {
				out.Scoped = append(out.Scoped, s.GetId())
			}
		}
	}
	for _, project := range in.Projects {
		rows := claimed[project.ID]
		scope(rows)
		if in.Only != "" && project.ID != in.Only {
			continue
		}
		repos := b.seed(b.repos(rows, true), project.Folders)
		b.collect(project.ID, rows)
		n := b.node(project.ID, cmp.Or(project.Name, project.ID), project.Main(), repos, int32(len(rows)), newest(rows), rows)
		n.Color, n.Icon = project.Color, project.Icon
		out.Nodes = append(out.Nodes, n)
	}
	// An explicit target never needs the automatic tiers, which cannot change an explicit project's node.
	if in.Only != "" && in.Only != Home && len(out.Nodes) > 0 {
		return out
	}
	buckets, homeless := b.auto(unowned)
	homeless = append(homeless, detached...)
	seen := map[string]bool{}
	var autos []*projectsv1.TreeNode
	for _, group := range buckets {
		k := key(group.root)
		repos := b.repos(group.rows, false)
		i := slices.IndexFunc(repos, func(r *projectsv1.TreeRepo) bool { return key(cmp.Or(r.GetId(), r.GetPath())) == k })
		if i < 0 {
			homeless = append(homeless, group.rows...)
			continue
		}
		seen[k] = true
		scope(group.rows)
		b.collect(group.root, group.rows)
		n := b.node(group.root, cmp.Or(base(group.root), group.root), group.root, repos, repos[i].GetCount(), newest(group.rows), group.rows)
		n.Auto = true
		autos = append(autos, n)
	}
	for _, found := range in.Found {
		raw := strings.TrimSpace(found.Root)
		if raw == "" {
			continue
		}
		top := raw
		if in.Resolve != nil {
			if got, ok := in.Resolve(raw); ok && got.Repo != "" {
				top = got.Repo
			}
		}
		k := key(top)
		if seen[k] || b.Junk(top) || folders.match(top).project != nil {
			continue
		}
		seen[k] = true
		label := cmp.Or(found.Label, base(top), top)
		var last int64
		if !found.Active.IsZero() {
			last = found.Active.UnixNano()
		}
		b.collect(top, nil)
		n := b.node(top, label, top, []*projectsv1.TreeRepo{{Id: top, Label: label, Path: top}}, int32(found.Sessions), last, nil)
		n.Auto = true
		autos = append(autos, n)
	}
	// Automatic labels are basenames and can collide; explicit projects keep the names their users chose.
	disambiguate(autos, setNode)
	out.Nodes = append(out.Nodes, autos...)
	if len(homeless) > 0 {
		slices.SortStableFunc(homeless, newer)
		scope(homeless)
		b.collect(Home, homeless)
		n := b.node(Home, HomeLabel, "", []*projectsv1.TreeRepo{homeRepo(homeless, b.Hydrate)}, int32(len(homeless)), newest(homeless), homeless)
		n.Home = true
		out.Nodes = slices.Insert(out.Nodes, 0, n)
	}
	if in.Only != "" {
		i := slices.IndexFunc(out.Nodes, func(n *projectsv1.TreeNode) bool { return n.GetId() == in.Only })
		if i < 0 {
			out.Nodes = nil
		} else {
			out.Nodes = out.Nodes[i : i+1]
		}
	}
	return out
}
