package server

import (
	"cmp"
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// service implements KanbanService for clients and /kanban commands.
type service struct {
	config     *config.Config
	boards     *board.Boards
	dispatcher *dispatch.Dispatcher
	verbs      *Verbs
	// kept holds the answers of the requests that carried a request ID, so a request sent again gets the first answer instead of acting
	// twice.
	kept receipts
}

// receipts holds the answers of the requests that carried a request ID, one Receipts for each call that takes one.
type receipts struct {
	saveBoard, removeBoard                                         server.Receipts[*kanbanv1.BoardsResponse]
	exportBoard                                                    server.Receipts[*kanbanv1.ExportBoardResponse]
	importBoard                                                    server.Receipts[*kanbanv1.ImportBoardResponse]
	save, move, comment, assign, reclaim, setModel, attach, detach server.Receipts[*kanbanv1.TaskResponse]
	remove                                                         server.Receipts[*kanbanv1.RemoveResponse]
	claim                                                          server.Receipts[*kanbanv1.ClaimResponse]
	link, unlink                                                   server.Receipts[*kanbanv1.LinkResponse]
	specify, decompose                                             server.Receipts[*kanbanv1.PlanResponse]
	bulk                                                           server.Receipts[*kanbanv1.BulkResponse]
	swarm                                                          server.Receipts[*kanbanv1.SwarmResponse]
	post                                                           server.Receipts[*kanbanv1.BlackboardResponse]
	estimate                                                       server.Receipts[*kanbanv1.EstimateResponse]
	terminate                                                      server.Receipts[*kanbanv1.TerminateResponse]
	unsubscribe                                                    server.Receipts[*kanbanv1.SubscriptionsResponse]
	homeSubscribe, homeUnsubscribe                                 server.Receipts[*kanbanv1.HomeChannelsResponse]
	dispatch                                                       server.Receipts[*kanbanv1.DispatchResponse]
	gc                                                             server.Receipts[*kanbanv1.GcResponse]
	repair                                                         server.Receipts[*kanbanv1.RepairResponse]
	command                                                        server.Receipts[*kanbanv1.CommandResponse]
	heartbeat                                                      server.Receipts[*kanbanv1.TaskResponse]
}

// lasting returns ctx without its cancellation when the request carries request ID key, so a request whose client went away finishes
// what it started, the answer read after its write included, and a repeat with the same ID gets that answer.
func lasting(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// scoped joins the profile a request acts for and the board and objects it names into the scope its request ID is kept under.
func scoped(profile string, named ...string) string {
	return strings.Join(append([]string{profile}, named...), "\x00")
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

// Guards keeps to the user the calls that set the folders a task's work writes without asking, read or write files anywhere on the
// server's computer, rewrite the board database, change how the board plans work, or run board commands.
func (s *service) Guards() map[string]string {
	return map[string]string{
		kanbanv1connect.KanbanServiceSaveBoardProcedure:     server.CanLower,
		kanbanv1connect.KanbanServiceSaveProcedure:          server.CanLower,
		kanbanv1connect.KanbanServiceSwarmProcedure:         server.CanLower,
		kanbanv1connect.KanbanServiceSetWorkspaceProcedure:  server.CanLower,
		kanbanv1connect.KanbanServiceAttachProcedure:        server.CanLower,
		kanbanv1connect.KanbanServiceExportBoardProcedure:   server.CanLower,
		kanbanv1connect.KanbanServiceImportBoardProcedure:   server.CanLower,
		kanbanv1connect.KanbanServiceRepairProcedure:        server.CanLower,
		kanbanv1connect.KanbanServiceOrchestrationProcedure: server.CanLower,
		kanbanv1connect.KanbanServiceCommandProcedure:       server.CanLower,
	}
}

// Reads lists the calls that only read the board, which an agent process may make.
func (s *service) Reads() []string {
	return []string{kanbanv1connect.KanbanServiceBoardsProcedure, kanbanv1connect.KanbanServiceWatchBoardsProcedure,
		kanbanv1connect.KanbanServiceShowBoardProcedure,
		kanbanv1connect.KanbanServiceTasksProcedure, kanbanv1connect.KanbanServiceTaskProcedure, kanbanv1connect.KanbanServiceContextProcedure,
		kanbanv1connect.KanbanServiceLogProcedure, kanbanv1connect.KanbanServiceDownloadProcedure,
		kanbanv1connect.KanbanServiceBlackboardProcedure, kanbanv1connect.KanbanServiceRunsProcedure, kanbanv1connect.KanbanServiceRunProcedure,
		kanbanv1connect.KanbanServiceWorkersProcedure, kanbanv1connect.KanbanServiceInspectProcedure, kanbanv1connect.KanbanServiceStatsProcedure,
		kanbanv1connect.KanbanServiceAssigneesProcedure, kanbanv1connect.KanbanServiceDiagnosticsProcedure,
		kanbanv1connect.KanbanServiceWorkflowProcedure, kanbanv1connect.KanbanServiceSubscriptionsProcedure,
		kanbanv1connect.KanbanServiceHomeChannelsProcedure, kanbanv1connect.KanbanServiceEventsProcedure,
		kanbanv1connect.KanbanServiceWatchEventsProcedure, kanbanv1connect.KanbanServiceEventKindsProcedure}
}

// Close closes open board database stores during server shutdown.
func (s *service) Close() error {
	return s.boards.Close()
}

// invalid converts errors of the board and the verbs into Connect errors worded as sentences: AlreadyExists for a taken board slug,
// NotFound for a missing board, task, run, attachment or subscription, FailedPrecondition for a change the board refused, and
// InvalidArgument for the rest.
func invalid(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	code := connect.CodeInvalidArgument
	if _, ok := errors.AsType[*board.Exists](err); ok {
		code = connect.CodeAlreadyExists
	} else if _, ok := errors.AsType[*lost](err); ok {
		code = connect.CodeNotFound
	} else if errors.Is(err, board.ErrNoTask) || errors.Is(err, board.ErrNoBoard) || errors.Is(err, board.ErrNoAttachment) ||
		board.Missing(err) {
		code = connect.CodeNotFound
	} else if _, ok := errors.AsType[*board.Refusal](err); ok {
		code = connect.CodeFailedPrecondition
	}
	return connect.NewError(code, strs.Full(err.Error())).WithCause(err)
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// store opens the requested board store, or the current board if slug is empty.
func (s *service) store(slug string) (*board.Store, error) {
	store, err := s.verbs.storeFor(slug)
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
		response.Boards = append(response.Boards, s.boardOf(ctx, found, current, names, false))
	}
	return response, nil
}

// boardOf converts a board into its protobuf form, with its task counts (including archived tasks when archived is set).
func (s *service) boardOf(ctx context.Context, found board.Board, current string, names *board.Names, archived bool) *kanbanv1.Board {
	counts := s.verbs.counts(ctx, found, archived)
	out := &kanbanv1.Board{Slug: found.Slug, Name: found.Name, Description: found.Description, Workdir: found.Workdir,
		Current: found.Slug == current, Archived: found.Archived, Counts: tallied(counts), Total: int32(total(counts)),
		Project: found.Project, ProjectName: names.Name(found.Project), Writable: found.Writable, File: s.verbs.file(found.Slug)}
	if found.Created > 0 {
		out.Created = timestamppb.New(time.Unix(found.Created, 0))
	}
	return out
}

// tallied converts counts into their protobuf form.
func tallied(counts map[string]int) map[string]int32 {
	out := make(map[string]int32, len(counts))
	for key, n := range counts {
		out[key] = int32(n)
	}
	return out
}

// offered returns active projects available for board or task binding, or nil if projects are unavailable or unreadable.
func (s *service) offered(names *board.Names) []*kanbanv1.Project {
	kept, keeps, err := names.Open()
	if !keeps {
		return nil
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to load projects for the board")
		return nil
	}
	out := make([]*kanbanv1.Project, len(kept))
	for i, place := range kept {
		out[i] = &kanbanv1.Project{Id: place.ID, Slug: place.Slug, Name: place.Name}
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
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.saveBoard.Once(ctx, scoped(cfg.Profile(), request.GetSlug()), key, func() (*kanbanv1.BoardsResponse, error) {
		ctx := lasting(ctx, key)
		spec := board.BoardSpec{Name: request.Name, Description: request.Description, Workdir: request.Workdir, Project: request.Project}
		if request.Writable != nil {
			folders := request.GetWritable().GetFolders()
			spec.Writable = &folders
		}
		var said []string
		created := false
		if request.GetCreate() {
			made, err := s.verbs.boardMade(request.GetSlug(), spec, request.GetUse())
			if err != nil {
				return nil, invalid(err)
			}
			created = made.created
			if created {
				said = append(said, fmt.Sprintf("Created board %s.", made.board.Name))
			} else {
				said = append(said, fmt.Sprintf("Restored board %s.", made.board.Name))
			}
			// A restored board loses the binding of a project archived or deleted while the board was archived.
			if !created && made.before.Project != "" && made.board.Project == "" && request.Project == nil {
				said = append(said, fmt.Sprintf("Project %s was archived or deleted while the board was archived, so the project binding was "+
					"cleared.", s.boards.ProjectName(made.before.Project)))
			}
			if made.used {
				said = append(said, "Switched to this board.")
			}
		} else {
			saved, err := s.boards.Change(request.GetSlug(), spec)
			if err != nil {
				return nil, invalid(err)
			}
			said = append(said, fmt.Sprintf("Saved board %s.", saved.Name))
			if request.GetUse() {
				if err := s.boards.Use(saved.Slug); err != nil {
					return nil, invalid(err)
				}
				said = append(said, "Switched to this board.")
			}
		}
		response, err := s.listed(ctx, false, strings.Join(said, " "))
		if err != nil {
			return nil, err
		}
		response.Created, response.Restored = created, request.GetCreate() && !created
		return response, nil
	})
}

func (s *service) UseBoard(ctx context.Context, request *kanbanv1.UseBoardRequest) (*kanbanv1.BoardsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	used, err := s.verbs.boardUsed(request.GetSlug())
	if err != nil {
		return nil, invalid(err)
	}
	return s.listed(ctx, false, fmt.Sprintf("Switched to board %s.", used.Name))
}

func (s *service) RemoveBoard(ctx context.Context, request *kanbanv1.RemoveBoardRequest) (*kanbanv1.BoardsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.removeBoard.Once(ctx, scoped(cfg.Profile(), request.GetSlug()), key, func() (*kanbanv1.BoardsResponse, error) {
		ctx := lasting(ctx, key)
		slug, err := board.Slug(request.GetSlug())
		if err != nil {
			return nil, invalid(err)
		}
		found, _ := s.boards.Board(slug)
		folder, err := s.boards.Remove(slug, !request.GetDelete())
		if err != nil {
			return nil, invalid(err)
		}
		if folder == "" {
			return s.listed(ctx, false, fmt.Sprintf("Deleted board %s.", slug))
		}
		return s.listed(ctx, false, fmt.Sprintf("Archived board %s. Restore it with /kanban boards create %s.", cmp.Or(found.Name, slug),
			slug))
	})
}

// shown converts a board task into a protobuf Row: live reports a worker running it, open counts its parents not yet done, and lane is
// the lane of its open run.
func (s *service) shown(store *board.Store, names *board.Names, task board.Task, live bool, parents, children, open int,
	lane string) *kanbanv1.Row {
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
		Until: stamp(task.Until), Project: names.Name(task.Project), Writable: task.Writable, Moves: movesOf(task, open, live, lane),
		MaxRuntimeSeconds: int64(task.MaxRuntime / time.Second), MaxRetries: int32(task.MaxRetries), Goal: task.Goal,
		GoalTurns: int32(task.GoalTurns), Contract: task.Contract, Role: task.Role, Key: task.Key, Session: task.Session,
		ProjectId: task.Project, Heartbeat: stamp(task.Heartbeat), Run: task.Run, Lane: lane, WorkspaceKind: task.Workspace.Kind,
		WorkspacePath: task.Workspace.Path}
}

// row converts a Counted task into a protobuf Row, checking the lock file if the task is running.
func (s *service) row(store *board.Store, names *board.Names, task board.Counted) *kanbanv1.Row {
	return s.shown(store, names, task.Task, task.Status == board.Running && store.Alive(task.ID), task.Parents, task.Children, task.Open,
		task.Lane)
}

// movesOf converts the moves a task can take now into their protobuf form, marking that each one stops the worker running it.
func movesOf(task board.Task, open int, live bool, lane string) []*kanbanv1.Move {
	stops := task.Status == board.Running && live
	var out []*kanbanv1.Move
	for _, move := range board.Allowed(task, open, lane) {
		out = append(out, moveOf(move, stops))
	}
	return out
}

// moveOf converts a board move into its protobuf form.
func moveOf(move board.Move, stops bool) *kanbanv1.Move {
	out := &kanbanv1.Move{Verb: move.Verb, To: move.To, About: move.About, Asks: move.Asks, Reason: move.Reason, Until: move.Until,
		Stops: stops, ReasonRequired: move.Needs, Reviewer: move.Reviewer, Result: move.Result, Metadata: move.Metadata,
		DryRun: move.DryRun, Sources: slices.Clone(move.From)}
	for _, kind := range move.Kinds {
		out.Kinds = append(out.Kinds, &kanbanv1.Choice{Value: kind.Value, Title: kind.Title, About: kind.About})
	}
	return out
}

func (s *service) Tasks(ctx context.Context, request *kanbanv1.TasksRequest) (*kanbanv1.TasksResponse, error) {
	cfg, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	found, err := s.boards.Board(store.Slug())
	if err != nil {
		return nil, invalid(err)
	}
	assignee := strings.TrimSpace(request.GetAssignee())
	if request.GetMine() && assignee == "" {
		assignee = cfg.Profile()
	}
	filter, err := s.verbs.filterOf(board.Filter{Assignee: assignee, Status: request.GetStatus(), Tenant: request.GetTenant(),
		Session: request.GetSession(), Archived: request.GetArchived(), Sort: request.GetSort()}, request.GetProject())
	if err != nil {
		return nil, invalid(err)
	}
	tasks, err := store.Listed(ctx, filter)
	if err != nil {
		return nil, invalid(err)
	}
	names := s.boards.Names()
	response := &kanbanv1.TasksResponse{Board: store.Slug(), Name: found.Name, Assignees: s.boards.Profiles(),
		Stuck: s.dispatcher.Stuck(store.Slug()), Projects: s.offered(names), Project: found.Project,
		ProjectName: names.Name(found.Project)}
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
	if request.GetArchived() || strings.EqualFold(strings.TrimSpace(request.GetStatus()), board.Archived) {
		columns = append(slices.Clone(columns), board.Column{Key: board.Archived, Label: "Archived"})
	}
	for _, column := range columns {
		response.Columns = append(response.Columns, &kanbanv1.Column{Key: column.Key, Label: column.Label, Count: int32(counts[column.Key])})
	}
	// Collect deduplicated dispatcher wait reasons for ready tasks.
	response.Waits = s.dispatcher.Presences(slices.Sorted(maps.Keys(waiting)))
	return response, nil
}

// whole loads a task with its relations, comments, runs, attachments, diagnostics, and the moves it can take now.
func (s *service) whole(ctx context.Context, store *board.Store, id, message string) (*kanbanv1.TaskResponse, error) {
	task, err := store.Task(ctx, id)
	if err != nil {
		return nil, invalid(err)
	}
	around, err := store.Around(ctx, task, s.verbs.plans.Health())
	if err != nil {
		return nil, err
	}
	open := 0
	for _, parent := range around.Parents {
		if parent.Status != board.Done && parent.Status != board.Archived {
			open++
		}
	}
	lane := ""
	for _, run := range around.Runs {
		if run.ID == task.Run && run.Ended.IsZero() {
			lane = run.Lane
		}
	}
	names := s.boards.Names()
	shown := s.shown(store, names, task, around.Alive, len(around.Parents), len(around.Children), open, lane)
	limit, from := s.verbs.retryLimit(task)
	response := &kanbanv1.TaskResponse{Board: store.Slug(), Task: shown, Moves: shown.GetMoves(), Message: message,
		LatestSummary: latestSummary(around.Runs), Retries: int32(limit), RetriesFrom: from}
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
		response.Runs = append(response.Runs, runOf(run))
	}
	for _, file := range around.Attachments {
		response.Attachments = append(response.Attachments, attachmentOf(file))
	}
	for _, diagnosis := range around.Warnings {
		response.Warnings = append(response.Warnings, warningOf(diagnosis))
	}
	return response, nil
}

// runOf converts a board run into its protobuf form.
func runOf(run board.Run) *kanbanv1.Run {
	out := &kanbanv1.Run{Id: run.ID, Profile: run.Profile, Outcome: run.Outcome, Summary: run.Summary, Error: run.Error,
		Started: stamp(run.Started), Ended: stamp(run.Ended), Session: run.Session, Lane: run.Lane, Claim: run.Claim,
		Expires: stamp(run.Expires), Heartbeat: stamp(run.Heartbeat), Resumes: int32(run.Resumes), Turns: int32(run.Turns),
		MaxRuntimeSeconds: int64(run.MaxRuntime / time.Second), Task: run.Task, LeaseSeconds: int64(run.Lease / time.Second)}
	if len(run.Metadata) > 0 {
		out.Metadata = jsonOf(run.Metadata)
	}
	return out
}

// attachmentOf converts a board attachment into its protobuf form.
func attachmentOf(file board.Attachment) *kanbanv1.Attachment {
	return &kanbanv1.Attachment{Id: file.ID, Name: file.Name, ContentType: file.Type, Size: file.Size, By: file.By, Path: file.Path,
		At: stamp(file.At), Task: file.Task}
}

// warningOf converts a diagnosis into its protobuf form.
func warningOf(diagnosis board.Diagnosis) *kanbanv1.Warning {
	warning := &kanbanv1.Warning{Kind: diagnosis.Kind, Severity: diagnosis.Severity, Title: diagnosis.Title, Detail: diagnosis.Detail,
		First: stamp(diagnosis.First), Last: stamp(diagnosis.Last), Count: int32(diagnosis.Count), Run: diagnosis.Run}
	if len(diagnosis.Data) > 0 {
		warning.Data = jsonOf(diagnosis.Data)
	}
	for _, action := range diagnosis.Actions {
		warning.Actions = append(warning.Actions, &kanbanv1.Action{Label: action.Label, Command: action.Command, Kind: action.Kind,
			Suggested: action.Suggested, Slash: action.Slash, Workspace: action.Workspace})
	}
	return warning
}

func (s *service) Task(ctx context.Context, request *kanbanv1.TaskRequest) (*kanbanv1.TaskResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	outcome := strings.ToLower(strings.TrimSpace(request.GetOutcome()))
	if _, err := outcomesOf(nil, outcome, "Outcome"); err != nil {
		return nil, invalid(err)
	}
	response, err := s.whole(ctx, store, request.GetId(), "")
	if err != nil || outcome == "" {
		return response, err
	}
	response.Runs = slices.DeleteFunc(response.Runs, func(run *kanbanv1.Run) bool {
		if outcome == "running" {
			return run.GetEnded() != nil
		}
		return run.GetOutcome() != outcome
	})
	return response, nil
}

func (s *service) Save(ctx context.Context, request *kanbanv1.SaveRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.save.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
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
			return s.edit(ctx, store, cfg.Profile(), id, request, folders)
		}
		return s.create(ctx, store, cfg.Profile(), request, folders)
	})
}

// creationOnly names the SaveRequest fields set that only describe a new task.
func creationOnly(request *kanbanv1.SaveRequest) []string {
	var named []string
	for _, field := range []struct {
		name string
		set  bool
	}{{"assignee", request.GetAssignee() != ""}, {"skills", len(request.GetSkills()) > 0}, {"effort", request.GetEffort() != ""},
		{"triage", request.GetTriage()}, {"parents", len(request.GetParents()) > 0}, {"session", request.GetSession() != ""},
		{"project", request.GetProject() != ""}, {"workspace", request.GetWorkspace() != ""}, {"branch", request.GetBranch() != ""},
		{"tenant", request.GetTenant() != ""}, {"key", request.GetKey() != ""}, {"max_runtime_seconds", request.GetMaxRuntimeSeconds() != 0},
		{"max_retries", request.GetMaxRetries() != 0}, {"model", request.GetModel() != ""}, {"provider", request.GetProvider() != ""},
		{"contract", request.GetContract() != ""}, {"goal", request.GetGoal()}, {"goal_turns", request.GetGoalTurns() != 0},
		{"blocked", request.GetBlocked()}, {"created_by", request.GetCreatedBy() != ""}, {"body_path", request.GetBodyPath() != ""}} {
		if field.set {
			named = append(named, field.name)
		}
	}
	return named
}

// edit applies a SaveRequest naming a task: its title, details, priority, writable folders, and the result, summary and metadata of a
// done task.
func (s *service) edit(ctx context.Context, store *board.Store, profile, id string, request *kanbanv1.SaveRequest,
	folders []string) (*kanbanv1.TaskResponse, error) {
	if named := creationOnly(request); len(named) > 0 {
		return nil, invalid(misuse("These fields apply only when a task is created: %s. Change an existing task with Assign, SetModel, "+
			"SetWorkspace, Link, or Move.", strs.And(named)))
	}
	change := board.Edit{Title: request.Title, Body: request.Body, Result: request.Result, Summary: request.Summary,
		By: tools.AuthorOf(ctx), Guard: tools.GuardOf(ctx)}
	if request.Priority != nil {
		priority := int(request.GetPriority())
		change.Priority = &priority
	}
	if request.Writable != nil {
		change.Writable = &folders
	}
	if request.Metadata != nil {
		metadata, err := metadataOf(request.GetMetadata(), "Metadata")
		if err != nil {
			return nil, invalid(err)
		}
		change.Metadata = metadata
	}
	if _, err := store.Edit(ctx, id, change, profile); err != nil {
		return nil, invalid(err)
	}
	title := id
	if task, err := store.Task(ctx, id); err == nil {
		title = task.Title
	}
	return s.whole(ctx, store, id, fmt.Sprintf("Saved %s.", title))
}

// create adds the task a SaveRequest without an ID describes.
func (s *service) create(ctx context.Context, store *board.Store, profile string, request *kanbanv1.SaveRequest,
	folders []string) (*kanbanv1.TaskResponse, error) {
	var edits []string
	for _, field := range []struct {
		name string
		set  bool
	}{{"result", request.Result != nil}, {"summary", request.Summary != nil}, {"metadata", request.Metadata != nil}} {
		if field.set {
			edits = append(edits, field.name)
		}
	}
	switch {
	case len(edits) > 0:
		return nil, invalid(misuse("These fields apply only when a done task is edited: %s.", strs.And(edits)))
	case request.GetMaxRuntimeSeconds() < 0:
		return nil, invalid(misuse("max_runtime_seconds must be 0 (no limit) or more."))
	case request.GetMaxRetries() < 0:
		return nil, invalid(misuse("max_retries must be 0 (the Failure limit setting) or more."))
	case request.GetGoalTurns() < 0:
		return nil, invalid(misuse("goal_turns must be 0 (no limit) or more."))
	}
	effort, err := effortOf(request.GetEffort())
	if err != nil {
		return nil, invalid(err)
	}
	body := request.GetBody()
	if typed := strings.TrimSpace(request.GetBodyPath()); typed != "" {
		if request.Body != nil {
			return nil, invalid(misuse("Send the details in body, or the path of a file holding them in body_path, not both."))
		}
		path, err := absolute(typed)
		if err != nil {
			return nil, invalid(err)
		}
		if body, err = s.verbs.bodyOf(profile, path); err != nil {
			return nil, invalid(err)
		}
	}
	var workspace board.Workspace
	if text := strings.TrimSpace(request.GetWorkspace()); text != "" || request.GetBranch() != "" {
		var branch *string
		if named := strings.TrimSpace(request.GetBranch()); named != "" {
			branch = &named
		}
		if workspace, err = workspaceOf(text, "workspace", branch, absolute); err != nil {
			return nil, invalid(err)
		}
	}
	// "none" or "-" explicitly unlinks the task from any board project.
	project := strings.TrimSpace(request.GetProject())
	unlinked := board.NoProject(project)
	if unlinked {
		project = ""
	}
	made, notes, err := s.verbs.created(ctx, From{Profile: profile, Session: request.GetSession()}, store, board.Spec{
		Title: request.GetTitle(), Body: body, Assignee: nobody(request.GetAssignee()), Parents: request.GetParents(),
		Workspace: workspace, Tenant: request.GetTenant(), Priority: int(request.GetPriority()), Triage: request.GetTriage(),
		Key: request.GetKey(), MaxRuntime: time.Duration(request.GetMaxRuntimeSeconds()) * time.Second,
		MaxRetries: int(request.GetMaxRetries()), Skills: request.GetSkills(), Model: request.GetModel(), Provider: request.GetProvider(),
		Effort: effort, Goal: request.GetGoal(), GoalTurns: int(request.GetGoalTurns()), Contract: request.GetContract(),
		Blocked: request.GetBlocked(), Session: request.GetSession(), CreatedBy: cmp.Or(strings.TrimSpace(request.GetCreatedBy()), profile),
		Project: project, Unlinked: unlinked, Writable: folders, By: tools.AuthorOf(ctx), Guard: tools.GuardOf(ctx)})
	if err != nil {
		return nil, invalid(err)
	}
	said := fmt.Sprintf("Added %s.", made.Task.Title)
	if made.Existing {
		said = fmt.Sprintf("Kept %s, the task with idempotency key %s.", made.Task.Title, made.Task.Key)
	}
	return s.whole(ctx, store, made.Task.ID, strings.TrimSpace(strings.Join(append([]string{said}, notes...), "\n")))
}

func (s *service) Move(ctx context.Context, request *kanbanv1.MoveRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.move.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		task, err := store.Task(ctx, request.GetId())
		if err != nil {
			return nil, invalid(err)
		}
		moves := board.MovesOf(task)
		move, ok := board.Taking(moves, strings.TrimSpace(request.GetVerb()))
		if !ok {
			verbs := make([]string, len(moves))
			for i, move := range moves {
				verbs[i] = move.Verb
			}
			return nil, invalid(misuse("A %s task moves with %s, not %s.", task.Status, strs.Or(verbs), strs.Typed(request.GetVerb())))
		}
		if err := s.takes(ctx, store, task, move); err != nil {
			return nil, invalid(err)
		}
		take, err := taken(move, request)
		if err != nil {
			return nil, invalid(err)
		}
		said, note, err := s.verbs.move(ctx, From{Profile: cfg.Profile()}, store, task, move.Verb, take)
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, task.ID, s.verbs.moved(ctx, store, task, move.Verb, take, said, note))
	})
}

// takes refuses move when task cannot take it yet although its status has the move: promote and complete while a parent is neither done
// nor archived, and request-changes outside a review attempt. These are the moves Allowed holds back from the moves a task lists.
func (s *service) takes(ctx context.Context, store *board.Store, task board.Task, move board.Move) error {
	parents, err := store.Parents(ctx, task.ID)
	if err != nil {
		return err
	}
	var open []string
	for _, parent := range parents {
		if parent.Status != board.Done && parent.Status != board.Archived {
			open = append(open, parent.ID)
		}
	}
	lane := ""
	if task.Run != 0 {
		if run, err := store.Run(ctx, task.Run); err == nil && run.Ended.IsZero() {
			lane = run.Lane
		}
	}
	_, ok := board.Taking(board.Allowed(task, len(open), lane), move.Verb)
	switch {
	case ok:
		return nil
	case move.Verb == "request-changes":
		why := fmt.Sprintf("Task %s is not in a review attempt, so changes cannot be requested. Block it when it waits on something.", task.ID)
		return &declined{text: why, cause: &board.Refusal{Kind: board.RefusedState, Message: why}}
	case len(open) == 0:
		return nil
	}
	waits := "parent task " + open[0] + ", which is"
	if len(open) > 1 {
		waits = "parent tasks " + strs.And(open) + ", which are"
	}
	why := fmt.Sprintf("Task %s waits on %s not done, so it cannot %s yet. Complete the parents first, or unlink them.", task.ID, waits,
		move.Verb)
	return &declined{text: why, cause: &board.Refusal{Kind: board.RefusedParents, Message: why}}
}

// taken reads the fields of a MoveRequest that move takes, refusing a field it does not take, a missing required reason, an unknown
// block kind, a wake time in the past, and metadata that is not a JSON object.
func taken(move board.Move, request *kanbanv1.MoveRequest) (moving, error) {
	take := moving{reason: strings.TrimSpace(request.GetReason()), kind: strings.TrimSpace(request.GetKind()),
		result: strings.TrimSpace(request.GetResult()), reviewer: strings.TrimSpace(request.GetReviewer()), dry: request.GetDryRun()}
	metadata := strings.TrimSpace(request.GetMetadata())
	var refused []string
	for _, field := range []struct {
		name        string
		set, taking bool
	}{{"reason", take.reason != "", move.Asks}, {"until", request.GetUntil() != nil, move.Until}, {"kind", take.kind != "", len(move.Kinds) > 0},
		{"result", take.result != "", move.Result}, {"metadata", metadata != "", move.Metadata}, {"reviewer", take.reviewer != "", move.Reviewer},
		{"dry_run", take.dry, move.DryRun}} {
		if field.set && !field.taking {
			refused = append(refused, field.name)
		}
	}
	switch {
	case len(refused) > 0:
		return moving{}, misuse("The %s move does not take %s.", move.Verb, strs.And(refused))
	case move.Needs && take.reason == "":
		return moving{}, misuse("The %s move needs a reason (%s).", move.Verb, strings.ToLower(move.Reason))
	case take.kind != "" && !slices.ContainsFunc(move.Kinds, func(kind board.Choice) bool { return kind.Value == take.kind }):
		values := make([]string, len(move.Kinds))
		for i, kind := range move.Kinds {
			values[i] = kind.Value
		}
		return moving{}, misuse("Block kind must be %s, not %s.", strs.Or(values), strs.Typed(take.kind))
	}
	if request.GetUntil() != nil {
		if take.until = request.GetUntil().AsTime(); !take.until.After(time.Now()) {
			return moving{}, misuse("The wake time is in the past. Specify a future time.")
		}
	}
	if metadata != "" {
		parsed, err := metadataOf(metadata, "Metadata")
		if err != nil {
			return moving{}, err
		}
		take.metadata = parsed
	}
	return take, nil
}

func (s *service) Comment(ctx context.Context, request *kanbanv1.CommentRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.comment.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		said, err := s.verbs.commented(ctx, store, cmp.Or(strings.TrimSpace(request.GetAuthor()), cfg.Profile()), request.GetId(),
			request.GetText(), int(request.GetMaxLen()))
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, request.GetId(), said)
	})
}

func (s *service) Assign(ctx context.Context, request *kanbanv1.AssignRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.assign.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		id, profile := request.GetId(), nobody(request.GetAssignee())
		var said string
		switch {
		case request.GetReclaim():
			said, err = s.verbs.reassigned(ctx, store, cfg.Profile(), id, profile, true, request.GetReason())
		case strings.TrimSpace(request.GetReason()) != "":
			err = misuse("A reason is recorded only when reclaim stops a running worker.")
		default:
			said, err = s.verbs.assigned(ctx, store, cfg.Profile(), id, profile)
		}
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, id, said)
	})
}

func (s *service) Remove(ctx context.Context, request *kanbanv1.RemoveRequest) (*kanbanv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.remove.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.RemoveResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		task, err := store.Task(ctx, request.GetId())
		if err != nil {
			return nil, invalid(err)
		}
		if request.GetDelete() {
			if err := store.Delete(ctx, task.ID, cfg.Profile()); err != nil {
				return nil, invalid(err)
			}
			return &kanbanv1.RemoveResponse{Message: fmt.Sprintf("Deleted task %s.", task.Title)}, nil
		}
		live := task.Status == board.Running && store.Alive(task.ID)
		if _, err := store.Archive(ctx, task.ID, cfg.Profile()); err != nil {
			return nil, invalid(err)
		}
		said := fmt.Sprintf("Archived task %s.", task.Title)
		if live {
			said += " Its worker was stopped."
		}
		return &kanbanv1.RemoveResponse{Message: said, Stopped: live}, nil
	})
}

func (s *service) Events(ctx context.Context, request *kanbanv1.EventsRequest) (*kanbanv1.EventsResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	query := board.EventQuery{Task: request.GetTask(), Assignee: request.GetAssignee(), Tenant: request.GetTenant(),
		Kinds: request.GetKinds(), After: request.GetAfter(), Limit: int(request.GetLimit())}
	if _, err := board.KindsOf(query.Kinds); err != nil {
		return nil, invalid(err)
	}
	at, err := store.Resumes(ctx, query.After, request.GetHistory())
	if err != nil {
		return nil, invalid(err)
	}
	if query.After > 0 && !at.Whole {
		// The events after the cursor cannot all be read, so the client reads the board again and pages on from the newest event.
		return eventsOf(Batch{Cursor: at.Newest, History: at.History, Missed: true}), nil
	}
	events, cursor, err := store.Events(ctx, query)
	if err != nil {
		return nil, invalid(err)
	}
	if query.After == 0 {
		// The newest page ends at the newest event, and no event lies past the newest ID ever given out.
		cursor = max(cursor, at.Newest)
	}
	return eventsOf(Batch{Events: events, Cursor: cursor, History: at.History}), nil
}

func (s *service) Command(ctx context.Context, request *kanbanv1.CommandRequest) (*kanbanv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetBoard(), request.GetSession())
	return s.kept.command.Once(ctx, scope, key, func() (*kanbanv1.CommandResponse, error) {
		said, err := s.verbs.Run(lasting(ctx, key), From{Profile: cfg.Profile(), Session: request.GetSession()}, request.GetBoard(),
			request.GetWords())
		if err == nil {
			return &kanbanv1.CommandResponse{Ok: true, Output: said}, nil
		}
		if failure, ok := errors.AsType[*connect.Error](err); ok {
			return &kanbanv1.CommandResponse{Output: failure.Message()}, nil
		}
		return &kanbanv1.CommandResponse{Output: err.Error()}, nil
	})
}
