package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// service implements the ConnectRPC KanbanService for the UI and /kanban commands.
type service struct {
	config     *config.Config
	boards     *board.Boards
	dispatcher *dispatch.Dispatcher
	verbs      *Verbs
}

// Register mounts KanbanService on the server registry and returns the Verbs handler for slash commands and HTTP API routes.
func Register(registry *server.Registry, cfg *config.Config, boards *board.Boards, host *runner.Runner, dispatcher *dispatch.Dispatcher,
	plans *triage.Triage, helpers Helpers) *Verbs {
	verbs := &Verbs{config: cfg, boards: boards, host: host, dispatcher: dispatcher, plans: plans, helpers: helpers}
	registry.Register(&service{config: cfg, boards: boards, dispatcher: dispatcher, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	kanbanv1connect.RegisterKanbanServiceHandler(services, s)
}

// Guards keeps saving a board or a task, which sets the folders its work writes without asking, and running a board command to the
// user.
func (s *service) Guards() map[string]string {
	return map[string]string{
		kanbanv1connect.KanbanServiceSaveBoardProcedure: server.CanLower,
		kanbanv1connect.KanbanServiceSaveProcedure:      server.CanLower,
		kanbanv1connect.KanbanServiceCommandProcedure:   server.CanLower,
	}
}

// Close closes open board database stores during server shutdown.
func (s *service) Close() error {
	return s.boards.Close()
}

// invalid converts board errors and refusals into Connect InvalidArgument errors.
func invalid(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	if refusal, ok := errors.AsType[*board.Refusal](err); ok {
		return connect.NewError(connect.CodeInvalidArgument, strs.Full(refusal.Message))
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// store opens the requested board store, or the current board if slug is empty.
func (s *service) store(slug string) (*board.Store, error) {
	store, err := s.boards.Open(slug)
	if err != nil {
		return nil, invalid(err)
	}
	return store, nil
}

// listed builds a BoardsResponse with task counts and active projects.
func (s *service) listed(ctx context.Context, archived bool, message string) (*kanbanv1.BoardsResponse, error) {
	boards, err := s.boards.List(archived)
	if err != nil {
		return nil, err
	}
	current := s.boards.Current()
	names := s.boards.Names()
	response := &kanbanv1.BoardsResponse{Current: current, Message: message, Projects: s.offered(names)}
	for _, found := range boards {
		counts := s.verbs.counts(ctx, found, false)
		out := &kanbanv1.Board{Slug: found.Slug, Name: found.Name, Description: found.Description, Icon: found.Icon, Color: found.Color,
			Workdir: found.Workdir, Current: found.Slug == current, Archived: found.Archived, Counts: map[string]int32{},
			Total: int32(total(counts)), Project: found.Project, ProjectTitle: names.Title(found.Project), Writable: found.Writable}
		for status, n := range counts {
			out.Counts[status] = int32(n)
		}
		response.Boards = append(response.Boards, out)
	}
	return response, nil
}

// offered returns active projects available for board or task binding, or nil if projects are unavailable or unreadable.
func (s *service) offered(names *board.Names) []*kanbanv1.Project {
	kept, keeps, err := names.Open()
	if !keeps {
		return nil
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to load projects for Kanban screen")
		return nil
	}
	out := make([]*kanbanv1.Project, len(kept))
	for i, place := range kept {
		out[i] = &kanbanv1.Project{Id: place.ID, Slug: place.Slug, Title: place.Title()}
	}
	return out
}

func (s *service) Boards(ctx context.Context, request *kanbanv1.BoardsRequest) (*kanbanv1.BoardsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	return s.listed(ctx, request.GetArchived(), "")
}

func (s *service) SaveBoard(ctx context.Context, request *kanbanv1.SaveBoardRequest) (*kanbanv1.BoardsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	spec := board.BoardSpec{Name: request.Name, Description: request.Description, Icon: request.Icon, Color: request.Color,
		Workdir: request.Workdir, Project: request.Project}
	if request.Writable != nil {
		folders := request.GetWritable().GetFolders()
		spec.Writable = &folders
	}
	var saved, before board.Board
	var err error
	if request.GetCreate() {
		before, _ = s.boards.Board(request.GetSlug())
		saved, _, err = s.boards.Create(request.GetSlug(), spec)
	} else {
		saved, err = s.boards.Change(request.GetSlug(), spec)
	}
	if err != nil {
		return nil, invalid(err)
	}
	var said []string
	// Unbind a restored board if its previous project was archived or deleted while the board was archived.
	if before.Archived && before.Project != "" && saved.Project == "" && request.Project == nil {
		said = append(said, fmt.Sprintf("Project %s was archived or deleted while the board was archived, so the project binding was cleared.",
			s.boards.ProjectName(before.Project)))
	}
	if request.GetUse() {
		if err := s.boards.Use(saved.Slug); err != nil {
			return nil, invalid(err)
		}
		said = append(said, "Switched to this board.")
	}
	return s.listed(ctx, false, strings.Join(said, " "))
}

func (s *service) UseBoard(ctx context.Context, request *kanbanv1.UseBoardRequest) (*kanbanv1.BoardsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	slug, err := board.Slug(request.GetSlug())
	if err != nil {
		return nil, invalid(err)
	}
	if err := s.boards.Use(slug); err != nil {
		return nil, invalid(err)
	}
	return s.listed(ctx, false, "")
}

func (s *service) RemoveBoard(ctx context.Context, request *kanbanv1.RemoveBoardRequest) (*kanbanv1.BoardsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	slug, err := board.Slug(request.GetSlug())
	if err != nil {
		return nil, invalid(err)
	}
	folder, err := s.boards.Remove(slug, !request.GetDelete())
	if err != nil {
		return nil, invalid(err)
	}
	if folder == "" {
		return s.listed(ctx, false, "")
	}
	return s.listed(ctx, false, fmt.Sprintf("Restore with /kanban boards create %s.", slug))
}

// shown converts a board task and its link counts into a protobuf Row.
func (s *service) shown(store *board.Store, names *board.Names, task board.Task, live bool, parents, children int) *kanbanv1.Row {
	workspace := task.Workspace.Kind
	if task.Workspace.Path != "" {
		workspace += " @ " + task.Workspace.Path
	}
	return &kanbanv1.Row{Id: task.ID, Title: task.Title, Status: task.Status, Assignee: task.Assignee, Priority: int32(task.Priority),
		CreatedBy: task.CreatedBy, Created: stamp(task.Created), Started: stamp(task.Started), Completed: stamp(task.Completed),
		Skills: task.Skills, Model: task.Model, Provider: task.Provider, Effort: task.Effort, Result: task.Result, LastError: task.LastFailure,
		BlockKind: task.BlockKind, Tenant: task.Tenant, Failures: int32(task.Failures),
		Live: live, Here: s.dispatcher.Running(store.Slug(), task.ID),
		Parents: int32(parents), Children: int32(children), Body: task.Body, Workspace: workspace, Branch: task.Workspace.Branch,
		Until: stamp(task.Until), Project: names.Title(task.Project), Writable: task.Writable}
}

// row converts a Counted task into a protobuf Row, checking the lock file if the task is running.
func (s *service) row(store *board.Store, names *board.Names, task board.Counted) *kanbanv1.Row {
	return s.shown(store, names, task.Task, task.Status == board.Running && store.Alive(task.ID), task.Parents, task.Children)
}

func (s *service) Tasks(ctx context.Context, request *kanbanv1.TasksRequest) (*kanbanv1.TasksResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	found, err := s.boards.Board(store.Slug())
	if err != nil {
		return nil, invalid(err)
	}
	tasks, err := store.Listed(ctx, board.Filter{Assignee: request.GetAssignee(), Tenant: request.GetTenant(), Archived: request.GetArchived()})
	if err != nil {
		return nil, invalid(err)
	}
	names := s.boards.Names()
	response := &kanbanv1.TasksResponse{Board: store.Slug(), Name: found.Name, Assignees: s.boards.Profiles(),
		Stuck: s.dispatcher.Stuck(store.Slug()), Projects: s.offered(names), Project: found.Project,
		ProjectTitle: names.Title(found.Project)}
	counts, waiting := map[string]int{}, map[string]bool{}
	for _, task := range tasks {
		response.Tasks = append(response.Tasks, s.row(store, names, task))
		counts[task.Status]++
		// Track assignees (including empty for default assignee) of ready tasks to explain why they wait.
		if task.Status == board.Ready {
			waiting[task.Assignee] = true
		}
	}
	columns := board.Columns
	if request.GetArchived() {
		columns = append(slices.Clone(columns), board.Column{Key: board.Archived, Label: "Archived"})
	}
	for _, column := range columns {
		response.Columns = append(response.Columns, &kanbanv1.Column{Key: column.Key, Label: column.Label, Count: int32(counts[column.Key])})
	}
	// Collect deduplicated dispatcher wait reasons for ready tasks.
	response.Waits = s.dispatcher.Presences(slices.Sorted(maps.Keys(waiting)))
	return response, nil
}

// whole loads a task with its relations, comments, runs, attachments, diagnostics, and valid moves.
func (s *service) whole(ctx context.Context, store *board.Store, id, message string) (*kanbanv1.TaskResponse, error) {
	task, err := store.Task(ctx, id)
	if err != nil {
		return nil, invalid(err)
	}
	around, err := store.Around(ctx, task, s.verbs.plans.Health())
	if err != nil {
		return nil, err
	}
	names := s.boards.Names()
	response := &kanbanv1.TaskResponse{Board: store.Slug(), Task: s.shown(store, names, task, around.Alive, len(around.Parents),
		len(around.Children)), Message: message}
	for _, parent := range around.Parents {
		response.Parents = append(response.Parents, s.row(store, names, parent))
	}
	for _, child := range around.Children {
		response.Children = append(response.Children, s.row(store, names, child))
	}
	for _, comment := range around.Comments {
		response.Comments = append(response.Comments, &kanbanv1.Comment{Id: comment.ID, Author: comment.Author, Body: comment.Body,
			At: stamp(comment.At)})
	}
	for _, run := range around.Runs {
		response.Runs = append(response.Runs, &kanbanv1.Run{Id: run.ID, Profile: run.Profile, Outcome: run.Outcome, Summary: run.Summary,
			Error: run.Error, Started: stamp(run.Started), Ended: stamp(run.Ended), Session: run.Session, Lane: run.Lane})
	}
	for _, file := range around.Attachments {
		response.Attachments = append(response.Attachments, &kanbanv1.Attachment{Id: file.ID, Name: file.Name, ContentType: file.Type,
			Size: file.Size, By: file.By, Path: file.Path, At: stamp(file.At)})
	}
	for _, diagnosis := range around.Warnings {
		warning := &kanbanv1.Warning{Kind: diagnosis.Kind, Severity: diagnosis.Severity, Title: diagnosis.Title, Detail: diagnosis.Detail}
		for _, action := range diagnosis.Actions {
			warning.Actions = append(warning.Actions, &kanbanv1.Action{Label: action.Label, Command: action.Command, Kind: action.Kind,
				Suggested: action.Suggested})
		}
		response.Warnings = append(response.Warnings, warning)
	}
	// Hide promote and complete moves while any parent task remains open.
	open := slices.ContainsFunc(around.Parents, func(parent board.Counted) bool {
		return parent.Status != board.Done && parent.Status != board.Archived
	})
	for _, move := range board.MovesFrom(task.Status) {
		if open && (move.Verb == "promote" || move.Verb == "complete") {
			continue
		}
		response.Moves = append(response.Moves, &kanbanv1.Move{Verb: move.Verb, To: move.To, About: move.About, Asks: move.Asks})
	}
	return response, nil
}

func (s *service) Task(ctx context.Context, request *kanbanv1.TaskRequest) (*kanbanv1.TaskResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	return s.whole(ctx, store, request.GetId(), "")
}

func (s *service) Save(ctx context.Context, request *kanbanv1.SaveRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	var folders []string
	if request.Writable != nil {
		if folders, err = toolsconfig.JobFolders(request.GetWritable().GetFolders()); err != nil {
			return nil, invalid(err)
		}
	}
	if id := strings.TrimSpace(request.GetId()); id != "" {
		change := board.Edit{Title: request.Title, Body: request.Body}
		if request.Priority != nil {
			priority := int(request.GetPriority())
			change.Priority = &priority
		}
		if request.Writable != nil {
			change.Writable = &folders
		}
		if _, err := store.Edit(ctx, id, change, cfg.Profile()); err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, id, "")
	}
	effort, err := effortOf(request.GetEffort())
	if err != nil {
		return nil, invalid(err)
	}
	// "none" or "-" explicitly unlinks the task from any board project.
	project := strings.TrimSpace(request.GetProject())
	unlinked := board.NoProject(project)
	if unlinked {
		project = ""
	}
	created, err := store.Create(ctx, board.Spec{Title: request.GetTitle(), Body: request.GetBody(), Assignee: request.GetAssignee(),
		Parents: request.GetParents(), Priority: int(request.GetPriority()), Triage: request.GetTriage(), Skills: request.GetSkills(),
		Effort: effort, Session: request.GetSession(), CreatedBy: cfg.Profile(), Project: project, Unlinked: unlinked, Writable: folders})
	if err != nil {
		return nil, invalid(err)
	}
	// Subscribe the originating session and surface any ready-state wait reason.
	said := s.verbs.after(ctx, From{Profile: cfg.Profile(), Session: request.GetSession()}, store, created.Task)
	return s.whole(ctx, store, created.Task.ID, strings.Join(said, "\n"))
}

func (s *service) Move(ctx context.Context, request *kanbanv1.MoveRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	task, err := store.Task(ctx, request.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	moves := board.MovesFrom(task.Status)
	verbs := make([]string, len(moves))
	for i, move := range moves {
		verbs[i] = move.Verb
	}
	if !slices.Contains(verbs, request.GetVerb()) {
		return nil, invalid(fmt.Errorf("A %s task moves via %s, not %s.", task.Status, strs.Or(verbs), request.GetVerb()))
	}
	until := time.Time{}
	if request.GetUntil() != nil {
		if until = request.GetUntil().AsTime(); !until.After(time.Now()) {
			return nil, invalid(errors.New("The wake time is in the past; specify a future time."))
		}
	}
	said, err := s.verbs.move(ctx, From{Profile: cfg.Profile()}, store, task, request.GetVerb(), strings.TrimSpace(request.GetReason()),
		strings.TrimSpace(request.GetKind()), until)
	if err != nil {
		return nil, invalid(err)
	}
	return s.whole(ctx, store, task.ID, said)
}

func (s *service) Comment(ctx context.Context, request *kanbanv1.CommentRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	if _, err := store.Comment(ctx, request.GetId(), cfg.Profile(), tools.Author{}, "", request.GetText()); err != nil {
		return nil, invalid(err)
	}
	return s.whole(ctx, store, request.GetId(), "")
}

func (s *service) Assign(ctx context.Context, request *kanbanv1.AssignRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	id, profile := request.GetId(), strings.TrimSpace(request.GetAssignee())
	if request.GetReclaim() {
		task, err := store.Task(ctx, id)
		if err != nil {
			return nil, invalid(err)
		}
		if task.Status == board.Running {
			if _, err := store.Reclaim(ctx, id, "", cfg.Profile()); err != nil {
				return nil, invalid(err)
			}
		}
	}
	if _, err := store.Assign(ctx, id, profile, cfg.Profile(), ""); err != nil {
		return nil, invalid(err)
	}
	return s.whole(ctx, store, id, "")
}

func (s *service) Remove(ctx context.Context, request *kanbanv1.RemoveRequest) (*kanbanv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	if request.GetDelete() {
		if err := store.Delete(ctx, request.GetId(), cfg.Profile()); err != nil {
			return nil, invalid(err)
		}
		return &kanbanv1.RemoveResponse{}, nil
	}
	if _, err := store.Archive(ctx, request.GetId(), cfg.Profile()); err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.RemoveResponse{}, nil
}

func (s *service) Events(ctx context.Context, request *kanbanv1.EventsRequest) (*kanbanv1.EventsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	events, cursor, err := store.Events(ctx, board.EventQuery{Task: request.GetTask(), Assignee: request.GetAssignee(),
		Tenant: request.GetTenant(), Kinds: request.GetKinds(), After: request.GetAfter(), Limit: int(request.GetLimit())})
	if err != nil {
		return nil, invalid(err)
	}
	return eventsOf(events, cursor), nil
}

func (s *service) Command(ctx context.Context, request *kanbanv1.CommandRequest) (*kanbanv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.verbs.Run(ctx, From{Profile: cfg.Profile(), Session: request.GetSession()}, request.GetBoard(), request.GetWords())
	if err == nil {
		return &kanbanv1.CommandResponse{Ok: true, Output: said}, nil
	}
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return &kanbanv1.CommandResponse{Output: failure.Message()}, nil
	}
	return &kanbanv1.CommandResponse{Output: err.Error()}, nil
}
