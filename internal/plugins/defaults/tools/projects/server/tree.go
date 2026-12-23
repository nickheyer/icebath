package server

import (
	"cmp"
	"context"
	"errors"
	"os"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/tree"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/server"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	projectsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
)

// Default session windows: an overview tree reads the newest 2000 sessions and a project drill-in the newest 5000.
const (
	overviewWindow = 2000
	drillWindow    = 5000
	defaultPreview = 3
)

// source resolves the profile and session store a tree request reads.
func (s *service) source(ctx context.Context, profile string) (tree.Source, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return tree.Source{}, err
	}
	store, err := s.stores.Of(cfg)
	if err != nil {
		return tree.Source{}, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return tree.Source{Config: cfg, Store: store, Projects: s.projects}, nil
}

// optional reads an optional count, falling back when unset.
func optional(value *int32, fallback int) int {
	if value == nil {
		return fallback
	}
	return int(*value)
}

// Tree builds the profile's project tree: counts and preview sessions per project, or with a page size, each project's first page
// of sessions, its shelf of pinned and running sessions, and a cursor for the next page.
func (s *service) Tree(ctx context.Context, request *projectsv1.TreeRequest) (*projectsv1.TreeResponse, error) {
	src, err := s.source(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	marks := tree.Marking(ctx, src.Store, src.Config.Profile(), request.GetPinned())
	var built tree.Built
	if request.Page != nil {
		built, err = s.trees.Paged(ctx, src, int(request.GetPage()), optional(request.Window, 0), marks)
	} else {
		built, err = s.trees.Build(ctx, src, tree.Ask{Previews: optional(request.Previews, defaultPreview),
			Window: optional(request.Window, overviewWindow), Discovered: true})
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to build the project tree: "+err.Error())
	}
	nodes, err := tree.Finish(ctx, src.Store, src.Config.Profile(), built.Nodes, marks)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to read session previews for the project tree: "+err.Error())
	}
	return &projectsv1.TreeResponse{Projects: nodes, Active: built.Active, Scoped: built.Scoped}, nil
}

// Sessions returns one project's node with every lane filled, from the same grouping as Tree, paged when a page size or cursor
// is given.
func (s *service) Sessions(ctx context.Context, request *projectsv1.SessionsRequest) (*projectsv1.SessionsResponse, error) {
	project := strings.TrimSpace(request.GetProject())
	if project == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify the project ID from the project tree.")
	}
	src, err := s.source(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	marks := tree.Marking(ctx, src.Store, src.Config.Profile(), request.GetPinned())
	var node *projectsv1.TreeNode
	if request.Page != nil || request.GetCursor() != "" {
		node, err = s.trees.Page(ctx, src, project, optional(request.Page, tree.DefaultPage), request.GetCursor(), optional(request.Window, 0),
			marks)
		if errors.Is(err, tree.ErrCursor) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
	} else {
		var built tree.Built
		// Discovered repositories are projects of the tree too, so a drill-in into one finds it.
		built, err = s.trees.Build(ctx, src, tree.Ask{Hydrate: true, Window: optional(request.Window, drillWindow), Discovered: true,
			Only: project})
		if len(built.Nodes) > 0 {
			node = built.Nodes[0]
		}
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to read the project's sessions: "+err.Error())
	}
	if node == nil {
		return &projectsv1.SessionsResponse{}, nil
	}
	nodes, err := tree.Finish(ctx, src.Store, src.Config.Profile(), []*projectsv1.TreeNode{node}, marks)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to read session previews for the project: "+err.Error())
	}
	return &projectsv1.SessionsResponse{Project: nodes[0]}, nil
}

// place resolves the folder a request names: the given folder, else the session's folder, the active project's main folder, the
// profile's terminal folder, and the server's working folder.
func (s *service) place(ctx context.Context, cfg *config.Config, folder, session string) (string, error) {
	if folder = strings.TrimSpace(folder); folder != "" {
		return fsx.Written(folder), nil
	}
	here, err := s.verbs.folder(ctx, cfg, From{Session: session})
	if err != nil {
		return "", failure(err)
	}
	if here = cmp.Or(here, s.projects.Folder(cfg)); here != "" {
		return here, nil
	}
	if written := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd)); written != "" && written != "." {
		return fsx.Written(written), nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", nil
	}
	return cwd, nil
}

// Locate reports the explicit project owning a folder, with the folder and its checked-out branch.
func (s *service) Locate(ctx context.Context, request *projectsv1.LocateRequest) (*projectsv1.LocateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	folder, err := s.place(ctx, cfg, request.GetFolder(), request.GetSession())
	if err != nil {
		return nil, err
	}
	response := &projectsv1.LocateResponse{Folder: folder}
	if folder == "" {
		return response, nil
	}
	if top := worktrees.Checkout(folder); top != "" {
		response.Branch = worktrees.Head(top)
	}
	if project, ok := s.projects.Of(folder); ok {
		boards, err := s.projects.Hooks().Boards()
		if err != nil {
			log.Debug().Err(err).Msg("Failed to read task boards for a project lookup")
		}
		response.Project = shown(project, boards, fsx.IsDir)
	}
	return response, nil
}

// Facts reports the project markers detected for a folder, as the session prompt's coding context sees them.
func (s *service) Facts(ctx context.Context, request *projectsv1.FactsRequest) (*projectsv1.FactsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	folder, err := s.place(ctx, cfg, request.GetFolder(), request.GetSession())
	if err != nil {
		return nil, err
	}
	top, _ := tools.ProjectRoot(folder)
	if folder == "" || top == "" {
		return &projectsv1.FactsResponse{}, nil
	}
	facts := tools.ProjectAt(top)
	return &projectsv1.FactsResponse{Found: true, Root: top, Manifests: facts.Manifests, Managers: facts.Managers, Verify: facts.Verify,
		ContextFiles: facts.ContextFiles}, nil
}

// policy converts a scan policy into its message.
func policy(d projects.Discovery) *projectsv1.Discovery {
	return &projectsv1.Discovery{Enabled: d.Enabled, Roots: d.Roots, Excluded: d.Skipped}
}

// foundRepos lists the profile's repositories: session-derived roots merged with the scan cache when scanning is enabled.
func (s *service) foundRepos(ctx context.Context, src tree.Source, enabled bool) ([]*projectsv1.Found, error) {
	junk, _ := s.projects.Junk()
	found, err := tree.Repos(ctx, src, enabled, tree.Resolver(), junk)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to list repositories: "+err.Error())
	}
	out := make([]*projectsv1.Found, 0, len(found))
	for _, repo := range found {
		row := &projectsv1.Found{Root: repo.Root, Label: repo.Label, Sessions: repo.Sessions}
		if !repo.Active.IsZero() {
			row.Active = timestamppb.New(repo.Active)
		}
		out = append(out, row)
	}
	return out, nil
}

// Repos lists repositories found on disk and in session history. With scan set and scanning enabled, the server first scans the
// policy roots on its own disk, so repositories without sessions appear for clients that cannot scan the server.
func (s *service) Repos(ctx context.Context, request *projectsv1.ReposRequest) (*projectsv1.ReposResponse, error) {
	src, err := s.source(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	d := projects.Policy(src.Config)
	if _, err := projects.Reconcile(src.Config, d); err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to update the repository scan cache: "+err.Error())
	}
	if request.GetScan() && d.Enabled {
		found, authoritative := projects.Scan(ctx, d)
		if len(found) > 0 || authoritative && len(d.Roots) > 0 {
			// A newer policy's request may have reconciled the cache while this scan ran; the cache is then its, and this write is refused.
			if err := projects.RecordFound(src.Config, d, found, authoritative, true); err != nil {
				log.Debug().Err(err).Msg("Repository scan results were not saved")
			}
		}
	}
	tree.Fill(ctx, src, tree.Resolver())
	repos, err := s.foundRepos(ctx, src, d.Enabled)
	if err != nil {
		return nil, err
	}
	return &projectsv1.ReposResponse{Repos: repos, Policy: policy(d)}, nil
}

// Record saves the repositories a client found on its own disk. The scan replaces the cache only when scanning is enabled and the
// client scanned with the profile's policy; with scanning disabled the cache is cleared.
func (s *service) Record(ctx context.Context, request *projectsv1.RecordRequest) (*projectsv1.RecordResponse, error) {
	src, err := s.source(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	d := projects.Policy(src.Config)
	accepted := d.Default()
	if asked := request.GetPolicy(); asked != nil {
		accepted = projects.Discovery{Enabled: asked.GetEnabled(), Roots: asked.GetRoots(), Skipped: asked.GetExcluded()}.Key() == d.Key()
	}
	accepted = accepted && d.Enabled
	var found []projects.Found
	for _, repo := range request.GetRepos() {
		if strings.TrimSpace(repo.GetRoot()) != "" {
			found = append(found, projects.Found{Root: repo.GetRoot(), Label: repo.GetLabel()})
		}
	}
	if _, err := projects.Reconcile(src.Config, d); err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to update the repository scan cache: "+err.Error())
	}
	switch {
	case accepted:
		err = projects.RecordFound(src.Config, d, found, true, false)
	case !d.Enabled:
		err = projects.ClearFound(src.Config, d)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Failed to save the scanned repositories: "+err.Error())
	}
	tree.Fill(ctx, src, tree.Resolver())
	repos, err := s.foundRepos(ctx, src, d.Enabled)
	if err != nil {
		return nil, err
	}
	return &projectsv1.RecordResponse{Repos: repos, Accepted: accepted, Policy: policy(d)}, nil
}
