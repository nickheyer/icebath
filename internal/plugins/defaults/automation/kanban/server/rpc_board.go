package server

import (
	"context"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/server"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
)

func (s *service) ShowBoard(ctx context.Context, request *kanbanv1.ShowBoardRequest) (*kanbanv1.ShowBoardResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	found, counts, err := s.verbs.boardShown(ctx, strings.TrimSpace(request.GetSlug()))
	if err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.ShowBoardResponse{Board: s.boardOf(ctx, found, s.boards.Current(), s.boards.Names(), false), Counts: tallied(counts)}, nil
}

func (s *service) ExportBoard(ctx context.Context, request *kanbanv1.ExportBoardRequest) (*kanbanv1.ExportBoardResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.exportBoard.Once(ctx, scoped(cfg.Profile(), request.GetSlug()), key, func() (*kanbanv1.ExportBoardResponse, error) {
		ctx := lasting(ctx, key)
		to := ""
		if text := strings.TrimSpace(request.GetTo()); text != "" {
			var err error
			if to, err = absolute(text); err != nil {
				return nil, invalid(err)
			}
		}
		out, err := s.boards.Export(ctx, strings.TrimSpace(request.GetSlug()), to, !request.GetSkipAttachments(), request.GetLogs())
		if err != nil {
			return nil, invalid(err)
		}
		response := &kanbanv1.ExportBoardResponse{Board: out.Board, Archive: out.Archive, Size: out.Size, Counts: tallied(out.Counts),
			Message: exportText(out)}
		if request.GetContent() {
			if response.Content, err = os.ReadFile(out.Archive); err != nil {
				return nil, invalid(err)
			}
		}
		return response, nil
	})
}

func (s *service) ImportBoard(ctx context.Context, request *kanbanv1.ImportBoardRequest) (*kanbanv1.ImportBoardResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.importBoard.Once(ctx, scoped(cfg.Profile(), request.GetSlug()), key, func() (*kanbanv1.ImportBoardResponse, error) {
		ctx := lasting(ctx, key)
		path := ""
		if text := strings.TrimSpace(request.GetPath()); text != "" && len(request.GetContent()) == 0 {
			var err error
			if path, err = absolute(text); err != nil {
				return nil, invalid(err)
			}
		}
		in, err := s.verbs.imported(ctx, path, request.GetContent(), strings.TrimSpace(request.GetSlug()), request.GetUse())
		if err != nil {
			return nil, invalid(err)
		}
		return &kanbanv1.ImportBoardResponse{Board: in.Board, Requested: in.Asked, Renamed: in.Renamed, Name: in.Name, Folder: in.Folder,
			File: s.verbs.file(in.Board), Source: in.Source, Counts: tallied(in.Counts), Restored: int32(in.Restored),
			Parked: int32(in.Parked), Warnings: in.Warnings, Used: in.Used, Message: s.verbs.importText(in)}, nil
	})
}

func (s *service) InitBoard(ctx context.Context, request *kanbanv1.InitBoardRequest) (*kanbanv1.InitBoardResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	ready := s.verbs.initializedOf(store.Slug())
	return &kanbanv1.InitBoardResponse{File: ready.file, Profiles: ready.profiles, Dispatching: ready.dispatching,
		Interval: ready.interval, Waits: ready.waits, Message: initText(ready)}, nil
}

func (s *service) Workers(ctx context.Context, request *kanbanv1.WorkersRequest) (*kanbanv1.WorkersResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	found, err := s.verbs.working(ctx, store)
	if err != nil {
		return nil, invalid(err)
	}
	response := &kanbanv1.WorkersResponse{Checked: timestamppb.Now()}
	for _, worker := range found {
		response.Workers = append(response.Workers, &kanbanv1.Worker{Run: runOf(worker.run), Title: worker.task.Title,
			Status: worker.task.Status, Assignee: worker.task.Assignee, Live: worker.live})
	}
	return response, nil
}

func (s *service) Stats(ctx context.Context, request *kanbanv1.StatsRequest) (*kanbanv1.StatsResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	counted, err := store.Stats(ctx)
	if err != nil {
		return nil, invalid(err)
	}
	response := &kanbanv1.StatsResponse{ByStatus: tallied(counted.ByStatus), ByAssignee: map[string]*kanbanv1.Counts{},
		At: timestamppb.Now()}
	for who, counts := range counted.ByAssignee {
		response.ByAssignee[who] = &kanbanv1.Counts{Counts: tallied(counts)}
	}
	if counted.ByStatus[board.Ready] > 0 {
		response.OldestReadySeconds = int64(counted.OldestReady / time.Second)
	}
	return response, nil
}

func (s *service) Assignees(ctx context.Context, request *kanbanv1.AssigneesRequest) (*kanbanv1.AssigneesResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	found, err := store.Assignees(ctx)
	if err != nil {
		return nil, invalid(err)
	}
	response := &kanbanv1.AssigneesResponse{}
	for _, assignee := range found {
		response.Assignees = append(response.Assignees, &kanbanv1.Assignee{Name: assignee.Name, OnDisk: assignee.OnDisk,
			Counts: tallied(assignee.Counts)})
	}
	return response, nil
}

func (s *service) Diagnostics(ctx context.Context, request *kanbanv1.DiagnosticsRequest) (*kanbanv1.DiagnosticsResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	found, err := s.verbs.diagnosedOf(ctx, store, strings.TrimSpace(request.GetTask()), request.GetSeverity(), "Severity")
	if err != nil {
		return nil, invalid(err)
	}
	response := &kanbanv1.DiagnosticsResponse{Allowed: s.verbs.allowed(), Count: int32(found.count)}
	for _, id := range found.order {
		task := found.tasks[id]
		entry := &kanbanv1.TaskDiagnostics{Task: id, Title: task.Title, Status: task.Status, Assignee: task.Assignee}
		for _, diagnosis := range found.grouped[id] {
			entry.Warnings = append(entry.Warnings, warningOf(diagnosis))
		}
		response.Tasks = append(response.Tasks, entry)
	}
	return response, nil
}

func (s *service) Workflow(ctx context.Context, request *kanbanv1.WorkflowRequest) (*kanbanv1.WorkflowResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	response := &kanbanv1.WorkflowResponse{}
	for _, column := range board.Columns {
		response.Columns = append(response.Columns, &kanbanv1.Column{Key: column.Key, Label: column.Label})
	}
	for _, move := range board.Moves {
		response.Moves = append(response.Moves, moveOf(move, false))
	}
	return response, nil
}

func (s *service) Orchestration(ctx context.Context, request *kanbanv1.OrchestrationRequest) (*kanbanv1.OrchestrationResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	read, err := s.verbs.orchestratedOf(cfg.Profile(), orchestrating{planner: request.Planner, assignee: request.DefaultAssignee,
		decompose: request.AutoDecompose, promote: request.AutoPromote})
	if err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.OrchestrationResponse{Planner: read.planner, DefaultAssignee: read.assignee, AutoDecompose: read.decompose,
		AutoPromote: read.promote, ResolvedPlanner: read.resolvedPlanner, ResolvedDefaultAssignee: read.resolvedAssignee,
		ActiveProfile: read.active}, nil
}

// subscriptionOf converts a board subscription into its protobuf form.
func subscriptionOf(sub board.Subscription) *kanbanv1.Subscription {
	return &kanbanv1.Subscription{Task: sub.Task, App: sub.Place, Chat: sub.Chat, Thread: sub.Thread, Kind: sub.Kind, User: sub.Person,
		Scope: sub.Scope, Owner: sub.Profile, Mode: sub.Mode, Created: stamp(sub.Created), Seen: sub.Seen, Pinged: sub.Pinged,
		Failures: int32(sub.Failures)}
}

// followed lists the subscriptions of task id (of the board when id is empty) that from may see, with message.
func (s *service) followed(ctx context.Context, from From, store *board.Store, id, message string) (*kanbanv1.SubscriptionsResponse, error) {
	follows, err := s.verbs.subscriptionsOf(ctx, from, store, id)
	if err != nil {
		return nil, invalid(err)
	}
	response := &kanbanv1.SubscriptionsResponse{Message: message}
	for _, sub := range follows {
		response.Subscriptions = append(response.Subscriptions, subscriptionOf(sub))
	}
	return response, nil
}

func (s *service) Subscribe(ctx context.Context, request *kanbanv1.SubscribeRequest) (*kanbanv1.SubscriptionsResponse, error) {
	cfg, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	from := From{Profile: cfg.Profile()}
	target := aim{app: request.GetApp(), chat: request.GetChat(), thread: request.GetThread(), kind: request.GetKind(),
		user: request.GetUser(), scope: request.GetScope(), session: request.GetSession(), owner: request.GetOwner()}
	said, err := s.verbs.subscribed(ctx, from, store, request.GetId(), target, request.GetMode())
	if err != nil {
		return nil, invalid(err)
	}
	return s.followed(ctx, from, store, request.GetId(), said)
}

func (s *service) Subscriptions(ctx context.Context, request *kanbanv1.SubscriptionsRequest) (*kanbanv1.SubscriptionsResponse, error) {
	cfg, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	return s.followed(ctx, From{Profile: cfg.Profile()}, store, strings.TrimSpace(request.GetId()), "")
}

func (s *service) Unsubscribe(ctx context.Context, request *kanbanv1.UnsubscribeRequest) (*kanbanv1.SubscriptionsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetBoard(), request.GetId())
	return s.kept.unsubscribe.Once(ctx, scope, key, func() (*kanbanv1.SubscriptionsResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		from := From{Profile: cfg.Profile()}
		target := aim{app: request.GetApp(), chat: request.GetChat(), thread: request.GetThread(), session: request.GetSession()}
		said, err := s.verbs.unsubscribed(ctx, from, store, request.GetId(), target)
		if err != nil {
			return nil, invalid(err)
		}
		return s.followed(ctx, from, store, request.GetId(), said)
	})
}

// channelsOf converts home channels into their protobuf form, marking those subs deliver to, with message.
func channelsOf(homes []gateway.Place, subs []board.Subscription, message string) *kanbanv1.HomeChannelsResponse {
	response := &kanbanv1.HomeChannelsResponse{Message: message}
	for _, home := range homes {
		name := home.Chat.Title
		if name == "" {
			name = "Home"
		}
		response.Channels = append(response.Channels, &kanbanv1.HomeChannel{App: home.App, AppTitle: home.AppTitle, Chat: home.Chat.ID,
			Thread: home.Chat.Thread, Name: name, Target: home.Target, Subscribed: notifies(subs, home)})
	}
	return response
}

func (s *service) HomeChannels(ctx context.Context, request *kanbanv1.HomeChannelsRequest) (*kanbanv1.HomeChannelsResponse, error) {
	cfg, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	homes, subs, err := s.verbs.homesOf(ctx, From{Profile: cfg.Profile()}, store, strings.TrimSpace(request.GetId()))
	if err != nil {
		return nil, invalid(err)
	}
	return channelsOf(homes, subs, ""), nil
}

func (s *service) HomeSubscribe(ctx context.Context, request *kanbanv1.HomeSubscribeRequest) (*kanbanv1.HomeChannelsResponse, error) {
	return s.homed(ctx, request, true, &s.kept.homeSubscribe)
}

func (s *service) HomeUnsubscribe(ctx context.Context, request *kanbanv1.HomeSubscribeRequest) (*kanbanv1.HomeChannelsResponse, error) {
	return s.homed(ctx, request, false, &s.kept.homeUnsubscribe)
}

// homed subscribes a task to a chat app's home channel when on is set, and removes that subscription otherwise, once for the request ID
// in kept.
func (s *service) homed(ctx context.Context, request *kanbanv1.HomeSubscribeRequest, on bool,
	kept *server.Receipts[*kanbanv1.HomeChannelsResponse]) (*kanbanv1.HomeChannelsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetBoard(), request.GetId(), request.GetApp())
	return kept.Once(ctx, scope, key, func() (*kanbanv1.HomeChannelsResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		from, id := From{Profile: cfg.Profile()}, strings.TrimSpace(request.GetId())
		_, said, err := s.verbs.homeSubscribed(ctx, from, store, id, request.GetApp(), on)
		if err != nil {
			return nil, invalid(err)
		}
		homes, subs, err := s.verbs.homesOf(ctx, from, store, id)
		if err != nil {
			return nil, invalid(err)
		}
		return channelsOf(homes, subs, said), nil
	})
}

func (s *service) Dispatch(ctx context.Context, request *kanbanv1.DispatchRequest) (*kanbanv1.DispatchResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.dispatch.Once(ctx, scoped(cfg.Profile(), request.GetBoard()), key, func() (*kanbanv1.DispatchResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		dry := request.GetDryRun()
		result, stuck, err := s.verbs.dispatched(ctx, store.Slug(), dry, int(request.GetMax()), int(request.GetFailureLimit()))
		if err != nil {
			return nil, invalid(err)
		}
		response := &kanbanv1.DispatchResponse{Reclaimed: int32(result.Reclaimed), Promoted: int32(result.Promoted),
			Woke: int32(result.Woke), Reconciled: int32(result.Reconciled), Interrupted: int32(result.Interrupted),
			Crashed: int32(result.Crashed), TimedOut: int32(result.TimedOut), Stale: int32(result.Stale), GaveUp: int32(result.GaveUp),
			RateLimited: int32(result.RateLimited), CrashedTasks: result.Ended[board.OutcomeCrashed],
			TimedOutTasks: result.Ended[board.OutcomeTimedOut], StaleTasks: result.Ended[board.OutcomeStale],
			GaveUpTasks: result.Ended[board.OutcomeGaveUp], RateLimitedTasks: result.Ended[board.OutcomeRateLimited],
			Unassigned: result.Unassigned, Nonspawnable: result.Nonspawnable, Defaulted: result.Defaulted, Waited: result.Waited,
			Pressure: result.Pressure, Stuck: stuck, DryRun: dry, Message: s.verbs.dispatchText(result, stuck, dry)}
		if len(result.Defaulted) > 0 {
			response.Fallback = s.verbs.fallback()
		}
		for _, started := range result.Started {
			response.Started = append(response.Started, &kanbanv1.DispatchStart{Task: started.Task, Assignee: started.Assignee,
				Workspace: started.Workspace})
		}
		for _, capped := range result.Capped {
			response.Capped = append(response.Capped, &kanbanv1.DispatchCapped{Task: capped.Task, Assignee: capped.Assignee,
				Running: int32(capped.Running)})
		}
		for _, guarded := range result.Guarded {
			response.Guarded = append(response.Guarded, &kanbanv1.DispatchGuarded{Task: guarded.Task, Reason: guarded.Reason})
		}
		return response, nil
	})
}

func (s *service) Gc(ctx context.Context, request *kanbanv1.GcRequest) (*kanbanv1.GcResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.gc.Once(ctx, scoped(cfg.Profile(), request.GetBoard()), key, func() (*kanbanv1.GcResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		events, logs := keptDays, keptDays
		if request.EventDays != nil {
			events = int(request.GetEventDays())
		}
		if request.LogDays != nil {
			logs = int(request.GetLogDays())
		}
		swept, err := collected(ctx, store, events, logs)
		if err != nil {
			return nil, invalid(err)
		}
		return &kanbanv1.GcResponse{Workspaces: int32(swept.Workspaces), Events: int32(swept.Events), Logs: int32(swept.Logs),
			Message: gcText(swept)}, nil
	})
}

func (s *service) Repair(ctx context.Context, request *kanbanv1.RepairRequest) (*kanbanv1.RepairResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.repair.Once(ctx, scoped(cfg.Profile(), request.GetBoard()), key, func() (*kanbanv1.RepairResponse, error) {
		// A damaged database may not open, so the board is named without opening its store.
		slug, err := s.verbs.pick(strings.TrimSpace(request.GetBoard()))
		if err != nil {
			return nil, invalid(err)
		}
		report, err := s.boards.Repair(lasting(ctx, key), slug)
		if err != nil {
			return nil, invalid(err)
		}
		text, _ := repairText(report)
		return &kanbanv1.RepairResponse{Status: report.Status, File: report.File, Messages: report.Messages, After: report.After,
			Backup: report.Backup, Reindexed: report.Reindexed, Message: text}, nil
	})
}
