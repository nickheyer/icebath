package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/tree"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	projectsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1/projectsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Implements the ProjectService RPCs and /projects command handler
type service struct {
	config   *config.Config
	projects *projects.Projects
	verbs    *Verbs
	// Short-lived cache of project folder existence checks
	folders folders
	// Session stores read by the project tree
	stores *sessions.Registry
	// Shared tree builds and the per-profile snapshots that keep session pages stable
	trees *tree.Trees
	// Answers of the requests that carried a request ID, so a request sent again gets the first answer instead of acting twice
	answered receipts
}

// Answers of the requests that carried a request ID, one set for each call that takes one
type receipts struct {
	create, addFolder, removeFolder, mainFolder, label, archive, drop, use, enter server.Receipts[*projectsv1.ChangeResponse]
	command                                                                       server.Receipts[*projectsv1.CommandResponse]
}

// Returns ctx without its cancellation when the request carries a request ID, so a request whose client went away finishes what it
// started and a repeat with the same ID gets its answer
func detached(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Joins the profile a request acts for and the objects it names into the scope its request ID is kept under
func scoped(profile string, named ...string) string {
	return strings.Join(append([]string{profile}, named...), "\x00")
}

// Cache TTL for directory existence checks during polling
const presence = 4 * time.Second

// Caches directory existence checks by path within the presence window
type folders struct {
	mu   sync.Mutex
	seen map[string]sighting
}

// Cached directory check result and timestamp
type sighting struct {
	there bool
	at    time.Time
}

// Reports whether path exists, using cached checks within the presence window
func (f *folders) there(path string) bool {
	now := time.Now()
	f.mu.Lock()
	seen, ok := f.seen[path]
	f.mu.Unlock()
	if ok && now.Sub(seen.at) < presence {
		return seen.there
	}
	there := fsx.IsDir(path)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string]sighting{}
	}
	f.seen[path] = sighting{there: there, at: now}
	return there
}

// Prunes expired directory sightings from the cache
func (f *folders) forget() {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	for path, seen := range f.seen {
		if now.Sub(seen.at) >= presence {
			delete(f.seen, path)
		}
	}
}

// Registers the ProjectService handler and returns the /projects verb runner
func Register(registry *server.Registry, cfg *config.Config, host *projects.Projects, stores *sessions.Registry) *Verbs {
	verbs := &Verbs{config: cfg, projects: host, sessions: stores}
	registry.Register(&service{config: cfg, projects: host, verbs: verbs, stores: stores, trees: tree.New()})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	projectsv1connect.RegisterProjectServiceHandler(services, s)
}

// Offers names what projects add to capability negotiation: Tree and Sessions page each project's sessions with a cursor and keep
// the sessions a client pinned.
func (s *service) Offers() server.Offers {
	return server.Offers{Features: []string{"project_sessions_paging"}}
}

// Maps project errors to Connect error codes
func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	if _, ok := errors.AsType[*projects.Unknown](err); ok {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

// Converts a project into its protobuf representation
func shown(project projects.Project, boards []projects.Board, there func(path string) bool) *projectsv1.Project {
	out := &projectsv1.Project{Id: project.ID, Slug: project.Slug, Name: project.Name, Description: project.Description,
		Archived: project.Archived}
	if !project.Created.IsZero() {
		out.Created = timestamppb.New(project.Created)
	}
	for _, folder := range project.Folders {
		out.Folders = append(out.Folders, &projectsv1.Folder{Path: folder.Path, Label: folder.Label, Missing: !there(folder.Path)})
	}
	for _, board := range boards {
		if board.Project == project.ID {
			out.Boards = append(out.Boards, board.Slug)
		}
	}
	return out
}

// Builds a ListResponse for cfg, using there to check directory existence
func (s *service) listed(ctx context.Context, cfg *config.Config, archived bool, session string,
	there func(path string) bool) (*projectsv1.ListResponse, error) {
	kept, err := s.projects.List(archived)
	if err != nil {
		return nil, err
	}
	folder, err := s.verbs.folder(ctx, cfg, From{Session: session})
	if err != nil {
		return nil, err
	}
	response := &projectsv1.ListResponse{Folder: folder}
	if active, ok := s.projects.Active(cfg); ok {
		response.Active = active.ID
	}
	if here, ok := s.projects.Of(folder); ok {
		response.Here = here.ID
	}
	boards, err := s.projects.Hooks().Boards()
	if err != nil {
		log.Debug().Err(err).Msg("Failed to read task boards for project listing")
	}
	for _, board := range boards {
		response.Boards = append(response.Boards, &projectsv1.Board{Slug: board.Slug, Name: board.Name, Project: board.Project})
	}
	for _, project := range kept {
		response.Projects = append(response.Projects, shown(project, boards, there))
	}
	return response, nil
}

// Returns an updated ChangeResponse, retrying without session if the session was deleted. Every project change ends here, so the cached
// tree snapshots are dropped first and no later page is cut from the projects as they stood before the change.
func (s *service) changed(ctx context.Context, cfg *config.Config, archived bool, session, id, message,
	folder string) (*projectsv1.ChangeResponse, error) {
	s.trees.Forget()
	list, err := s.listed(ctx, cfg, archived, session, fsx.IsDir)
	if connect.CodeOf(err) == connect.CodeNotFound && session != "" {
		list, err = s.listed(ctx, cfg, archived, "", fsx.IsDir)
	}
	if err != nil {
		return nil, err
	}
	return &projectsv1.ChangeResponse{List: list, Project: id, Message: message, Folder: folder}, nil
}

// Resolves the target profile and verifies that session belongs to it
func (s *service) profile(ctx context.Context, name, session string) (*config.Config, error) {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	if err := s.known(ctx, cfg, session); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Verifies that session, when set, belongs to the profile of cfg
func (s *service) known(ctx context.Context, cfg *config.Config, session string) error {
	_, err := s.verbs.folder(ctx, cfg, From{Session: session})
	return failure(err)
}

// Looks up a project by ID, slug, or name
func (s *service) project(text string) (projects.Project, error) {
	project, err := s.projects.Get(text)
	return project, failure(err)
}

// Returns all projects visible to the requested profile
func (s *service) List(ctx context.Context, request *projectsv1.ListRequest) (*projectsv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	defer s.folders.forget()
	return s.listed(ctx, cfg, request.GetArchived(), request.GetSession(), s.folders.there)
}

func (s *service) Create(ctx context.Context, request *projectsv1.CreateRequest) (*projectsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.answered.create.Once(ctx, scoped(cfg.Profile(), request.GetSession()), id, func() (*projectsv1.ChangeResponse, error) {
		ctx := detached(ctx, id)
		if err := s.known(ctx, cfg, request.GetSession()); err != nil {
			return nil, err
		}
		made, err := s.projects.Create(ctx, projects.Spec{Name: request.GetName(), Slug: request.GetSlug(),
			Description: request.GetDescription(), Folders: request.GetFolders(), Board: request.GetBoard()})
		if made.ID == "" {
			return nil, failure(err)
		}
		var said []string
		if err != nil {
			bound, _ := s.verbs.board(request.GetBoard())
			said = append(said, fmt.Sprintf("Could not bind board %s. %s", bound.Slug, beyond(err)))
		}
		folder := ""
		if request.GetUse() {
			if err := s.projects.Use(cfg, made.ID); err != nil {
				said = append(said, unused(cfg.Profile(), err))
			} else {
				said = append(said, fmt.Sprintf("New sessions on the %s profile will start in this project.", cfg.Profile()))
			}
			if request.GetSession() != "" {
				entered, err := s.verbs.enter(ctx, cfg, request.GetSession(), made)
				var lines []string
				lines, folder = moved(entered, err)
				said = append(said, lines...)
			}
		}
		return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), made.ID, strings.Join(said, " "), folder)
	})
}

func (s *service) Change(ctx context.Context, request *projectsv1.ChangeRequest) (*projectsv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	project, err := s.project(request.GetProject())
	if err != nil {
		return nil, err
	}
	changed, err := s.projects.Update(ctx, project.ID, projects.Change{Name: request.Name, Description: request.Description})
	if err != nil {
		return nil, failure(err)
	}
	return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), changed.ID, "", "")
}

func (s *service) AddFolder(ctx context.Context, request *projectsv1.FolderRequest) (*projectsv1.ChangeResponse, error) {
	change := func(ctx context.Context, project projects.Project) (projects.Project, string, error) {
		changed, err := s.projects.AddFolder(ctx, project.ID, request.GetPath(), request.GetLabel(), request.GetMain())
		return changed, "", err
	}
	return s.foldered(ctx, request, &s.answered.addFolder, change)
}

func (s *service) RemoveFolder(ctx context.Context, request *projectsv1.FolderRequest) (*projectsv1.ChangeResponse, error) {
	change := func(ctx context.Context, project projects.Project) (projects.Project, string, error) {
		changed, err := s.projects.RemoveFolder(ctx, project.ID, request.GetPath())
		if err != nil || changed.Main() == project.Main() {
			return changed, "", err
		}
		return changed, fmt.Sprintf("Main folder is now %s.", fsx.Tilde(changed.Main())), nil
	}
	return s.foldered(ctx, request, &s.answered.removeFolder, change)
}

func (s *service) MainFolder(ctx context.Context, request *projectsv1.FolderRequest) (*projectsv1.ChangeResponse, error) {
	change := func(ctx context.Context, project projects.Project) (projects.Project, string, error) {
		changed, err := s.projects.SetMain(ctx, project.ID, request.GetPath())
		return changed, "", err
	}
	return s.foldered(ctx, request, &s.answered.mainFolder, change)
}

func (s *service) Label(ctx context.Context, request *projectsv1.FolderRequest) (*projectsv1.ChangeResponse, error) {
	change := func(ctx context.Context, project projects.Project) (projects.Project, string, error) {
		changed, err := s.projects.Label(ctx, project.ID, request.GetPath(), request.GetLabel())
		return changed, "", err
	}
	return s.foldered(ctx, request, &s.answered.label, change)
}

// Runs change on the project a FolderRequest names, once for the request ID in kept, and answers with the changed project, the message
// change returns and the profile's project list
func (s *service) foldered(ctx context.Context, request *projectsv1.FolderRequest, kept *server.Receipts[*projectsv1.ChangeResponse],
	change func(ctx context.Context, project projects.Project) (projects.Project, string, error)) (*projectsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return kept.Once(ctx, scoped(cfg.Profile(), request.GetProject(), request.GetPath()), id, func() (*projectsv1.ChangeResponse, error) {
		ctx := detached(ctx, id)
		if err := s.known(ctx, cfg, request.GetSession()); err != nil {
			return nil, err
		}
		project, err := s.project(request.GetProject())
		if err != nil {
			return nil, err
		}
		changed, message, err := change(ctx, project)
		if err != nil {
			return nil, failure(err)
		}
		return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), changed.ID, message, "")
	})
}

func (s *service) Archive(ctx context.Context, request *projectsv1.ArchiveRequest) (*projectsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.answered.archive.Once(ctx, scoped(cfg.Profile(), request.GetProject()), id, func() (*projectsv1.ChangeResponse, error) {
		ctx := detached(ctx, id)
		if err := s.known(ctx, cfg, request.GetSession()); err != nil {
			return nil, err
		}
		project, err := s.project(request.GetProject())
		if err != nil {
			return nil, err
		}
		done, err := s.projects.Archive(ctx, project.ID, !request.GetRestore())
		if done.Project.ID == "" {
			return nil, failure(err)
		}
		message := ""
		if !request.GetRestore() {
			message = strings.Join(archival(done, err), " ")
		}
		return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), done.Project.ID, message, "")
	})
}

func (s *service) Delete(ctx context.Context, request *projectsv1.DeleteRequest) (*projectsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.answered.drop.Once(ctx, scoped(cfg.Profile(), request.GetProject()), id, func() (*projectsv1.ChangeResponse, error) {
		ctx := detached(ctx, id)
		if err := s.known(ctx, cfg, request.GetSession()); err != nil {
			return nil, err
		}
		project, err := s.project(request.GetProject())
		if err != nil {
			return nil, err
		}
		message := ""
		if err := s.projects.Delete(ctx, project.ID); err != nil {
			if !s.verbs.deleted(project.ID) {
				return nil, failure(err)
			}
			message = strs.Full(reason(err))
		}
		return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), project.ID, message, "")
	})
}

func (s *service) Use(ctx context.Context, request *projectsv1.UseRequest) (*projectsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetProject(), request.GetSession())
	return s.answered.use.Once(ctx, scope, id, func() (*projectsv1.ChangeResponse, error) {
		ctx := detached(ctx, id)
		if err := s.known(ctx, cfg, request.GetSession()); err != nil {
			return nil, err
		}
		var project projects.Project
		if strings.TrimSpace(request.GetProject()) != "" {
			var err error
			if project, err = s.project(request.GetProject()); err != nil {
				return nil, err
			}
		}
		if err := s.projects.Use(cfg, project.ID); err != nil {
			return nil, failure(err)
		}
		var said []string
		folder := ""
		if project.ID != "" {
			if missing := gone(project); missing != "" {
				said = append(said, missing)
			}
			if request.GetSession() != "" {
				entered, err := s.verbs.enter(ctx, cfg, request.GetSession(), project)
				var lines []string
				lines, folder = moved(entered, err)
				said = append(said, lines...)
			}
		}
		return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), project.ID, strings.Join(said, " "), folder)
	})
}

func (s *service) Enter(ctx context.Context, request *projectsv1.EnterRequest) (*projectsv1.ChangeResponse, error) {
	if strings.TrimSpace(request.GetSession()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Provide the session to move into the project.")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetProject(), request.GetSession())
	return s.answered.enter.Once(ctx, scope, id, func() (*projectsv1.ChangeResponse, error) {
		ctx := detached(ctx, id)
		if err := s.known(ctx, cfg, request.GetSession()); err != nil {
			return nil, err
		}
		project, err := s.project(request.GetProject())
		if err != nil {
			return nil, err
		}
		entered, err := s.verbs.enter(ctx, cfg, request.GetSession(), project)
		if err != nil {
			return nil, failure(err)
		}
		lines, folder := moved(entered, err)
		return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), project.ID, strings.Join(lines, " "), folder)
	})
}

func (s *service) Bind(ctx context.Context, request *projectsv1.BindRequest) (*projectsv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	var project projects.Project
	if strings.TrimSpace(request.GetProject()) != "" {
		if project, err = s.project(request.GetProject()); err != nil {
			return nil, err
		}
	}
	before, _ := s.verbs.board(request.GetBoard())
	if err := s.projects.Bind(ctx, request.GetBoard(), project.ID); err != nil {
		return nil, failure(err)
	}
	message := ""
	if project.ID != "" && before.Project != "" && before.Project != project.ID {
		message = fmt.Sprintf("Moved from %s.", s.verbs.title(before.Project))
	}
	return s.changed(ctx, cfg, request.GetArchived(), request.GetSession(), cmp.Or(project.ID, before.Project), message, "")
}

func (s *service) Command(ctx context.Context, request *projectsv1.CommandRequest) (*projectsv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.answered.command.Once(ctx, scoped(cfg.Profile(), request.GetSession()), id, func() (*projectsv1.CommandResponse, error) {
		ctx := detached(ctx, id)
		if err := s.known(ctx, cfg, request.GetSession()); err != nil {
			return nil, err
		}
		answer, err := s.verbs.Run(ctx, From{Profile: cfg.Profile(), Session: request.GetSession()}, request.GetWords())
		if err != nil {
			return &projectsv1.CommandResponse{Output: reason(err)}, nil
		}
		return &projectsv1.CommandResponse{Output: answer.Text, Ok: true, Folder: answer.Folder}, nil
	})
}
