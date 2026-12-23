package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/server"
	memoryv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	memory *memory.Memory

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	added, edited, removed, approved, rejected server.Receipts[*memoryv1.ChangeResponse]
	nodesEdited, nodesDeleted                  server.Receipts[*memoryv1.ChangeResponse]
	reset                                      server.Receipts[*memoryv1.ResetResponse]
	chosen                                     server.Receipts[*memoryv1.SetupResponse]
}

// scoped joins the profile a request acts for and the objects it names into the scope its request ID is kept under.
func scoped(profile string, named ...string) string {
	return strings.Join(append([]string{profile}, named...), "\x00")
}

func Register(srv *server.Server, cfg *config.Config, host *memory.Memory) {
	srv.Register(&service{config: cfg, memory: host})
}

func (s *service) Mount(services *connect.Server) {
	memoryv1connect.RegisterMemoryServiceHandler(services, s)
}

// Guards holds choosing the memory service to callers that may lower a protection, as writing the same settings through
// ConfigService.Set is: Setup saves the memory service and its keys, which decide where the agent's notes go, and can install the
// service's program.
func (s *service) Guards() map[string]string {
	return map[string]string{
		memoryv1connect.MemoryServiceSetupProcedure: server.CanLower,
	}
}

// answer formats a Store result into a ChangeResponse or a FailedPrecondition RPC error.
func answer(result memory.Result, done string) (*memoryv1.ChangeResponse, error) {
	switch {
	case result.OK() && result.Duplicate:
		return &memoryv1.ChangeResponse{Message: "That entry is already there."}, nil
	case result.OK():
		return &memoryv1.ChangeResponse{Message: done}, nil
	case result.Problem == memory.Unchanged:
		return &memoryv1.ChangeResponse{Message: "Nothing changed."}, nil
	}
	return nil, connect.NewError(connect.CodeFailedPrecondition, said(result))
}

// said returns a user-facing refusal message for a failed Store mutation.
func said(result memory.Result) string {
	switch result.Problem {
	case memory.Unreadable:
		return "The file could not be read, so nothing was saved. Verify it is readable plain text."
	case memory.Invalid:
		return "Enter entry text first."
	case memory.Flagged:
		return prompt.Refusal([]string{result.Detail}) + " Notes are injected into every prompt, so this entry was not saved."
	case memory.Full:
		return "That would put the file at " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) +
			" characters. Remove or shorten an entry first."
	case memory.Emptying:
		return "That would empty the file. Remove entries one at a time."
	}
	return "That entry changed since it was read, so nothing was saved. Refresh the file and try again."
}

// waits explains why a pending write could not be applied and remains queued.
func waits(result memory.Result) string {
	switch result.Problem {
	case memory.Full:
		return "Applying it would put the file at " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) +
			" characters. Make room first, then approve it again."
	case memory.Flagged, memory.Unreadable:
		return said(result) + " The change remains pending."
	}
	return "The entry has changed since this edit was proposed, so the edit is still pending. Drop it, or ask the agent again."
}

func target(name string) (string, error) {
	if name != memory.Notes && name != memory.User {
		return "", connect.NewError(connect.CodeInvalidArgument, "There is no memory file named "+name+".")
	}
	return name, nil
}

func (s *service) State(ctx context.Context, request *memoryv1.StateRequest) (*memoryv1.StateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store := s.memory.StoreOf(cfg)
	response := &memoryv1.StateResponse{Service: cfg.GetString(memoryconfig.Service), Approval: memoryconfig.Approval(cfg),
		Tool: s.memory.ToolOffered(cfg)}
	for _, name := range memory.Targets() {
		entries, used := store.Held(name)
		written := make([]*timestamppb.Timestamp, len(entries))
		for i, entry := range entries {
			at, ok := store.WrittenAt(name, entry)
			if !ok {
				at = time.Unix(0, 0)
			}
			written[i] = timestamppb.New(at)
		}
		response.Targets = append(response.Targets, &memoryv1.Target{Name: name, Path: store.Path(name), Entries: entries, Used: int64(used),
			Limit: int64(store.Limit(name)), Enabled: store.Enabled(name), Title: memory.Title(name), About: memory.About(name), Written: written})
	}
	staged, err := store.Pending().List()
	if err != nil {
		return nil, err
	}
	if request.GetLooked() {
		if err := store.Pending().Look(); err != nil {
			log.Debug().Err(err).Msg("memory: failed to record pending approval view timestamp")
		}
	}
	for _, write := range staged {
		out := &memoryv1.Staged{Id: write.ID, Target: write.Target, Origin: write.Origin, Created: timestamppb.New(write.Created)}
		for _, op := range write.Ops {
			before, after := op.Change()
			out.Changes = append(out.Changes, &memoryv1.Change{Before: before, After: after})
		}
		response.Pending = append(response.Pending, out)
	}
	for _, kind := range s.memory.Of(cfg) {
		lacks := ""
		if kind.Lacks != nil {
			lacks = kind.Lacks(cfg)
		}
		described := &memoryv1.Service{Name: kind.Name, Title: kind.Title, About: kind.About, Site: kind.Site, Lacks: lacks,
			Settings: kind.Settings, Program: kind.Program, Hint: memory.Hint(cfg, kind), Active: kind.Name == response.Service,
			Installed: s.memory.ProgramReady(kind), Fields: fields(cfg, kind)}
		for _, def := range kind.Tools {
			described.Tools = append(described.Tools, def.Name)
		}
		response.Services = append(response.Services, described)
	}
	for _, offer := range s.memory.Offers(ctx, cfg) {
		response.Offers = append(response.Offers, &memoryv1.Offer{Name: offer.Name, Title: offer.Title, Off: offer.Off, Install: offer.Install})
	}
	return response, nil
}

// fields describes kind's settings for a setup form, showing values only for settings that are not secret.
func fields(cfg *config.Config, kind memory.Kind) []*memoryv1.Field {
	var out []*memoryv1.Field
	for _, key := range kind.Settings {
		_, setting, ok := cfg.Setting(key)
		if !ok {
			continue
		}
		value := cfg.GetString(key)
		field := &memoryv1.Field{Key: key, Title: setting.Title, About: setting.About, Secret: setting.Secret,
			Set: strings.TrimSpace(value) != ""}
		if !setting.Secret {
			field.Value = value
		}
		out = append(out, field)
	}
	return out
}

func (s *service) Reset(ctx context.Context, request *memoryv1.ResetRequest) (*memoryv1.ResetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	targets, err := memory.ResetTargets(request.GetTarget())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return s.reset.Once(ctx, scoped(cfg.Profile(), request.GetTarget()), request.GetRequestId(), func() (*memoryv1.ResetResponse, error) {
		erased, err := s.memory.Reset(ctx, cfg, targets, request.GetPreview())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		response := &memoryv1.ResetResponse{Message: memory.ResetSaid(erased, request.GetPreview())}
		for _, file := range erased {
			response.Erased = append(response.Erased, &memoryv1.Erased{Target: file.Target, Title: memory.Title(file.Target), Path: file.Path,
				Bytes: file.Bytes, Entries: int64(file.Entries)})
		}
		return response, nil
	})
}

func (s *service) Setup(ctx context.Context, request *memoryv1.SetupRequest) (*memoryv1.SetupResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.chosen.Once(ctx, scoped(cfg.Profile(), request.GetService()), key, func() (*memoryv1.SetupResponse, error) {
		// An install a request with a request ID started finishes when its caller leaves, so the request sent again gets its answer.
		ctx := ctx
		if key != "" {
			ctx = context.WithoutCancel(ctx)
		}
		chosen, err := s.memory.Choose(ctx, cfg, request.GetService(), request.GetValues())
		if errors.Is(err, memory.ErrNoService) {
			return nil, connect.NewError(connect.CodeNotFound, s.memory.Unknown(ctx, cfg, request.GetService()))
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &memoryv1.SetupResponse{Service: chosen.Kind.Name, Missing: chosen.Missing, Installed: chosen.Installed,
			Message: memory.ChosenSaid(chosen)}, nil
	})
}

func (s *service) Add(ctx context.Context, request *memoryv1.AddRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name, err := target(request.GetTarget())
	if err != nil {
		return nil, err
	}
	return s.added.Once(ctx, scoped(cfg.Profile(), name), request.GetRequestId(), func() (*memoryv1.ChangeResponse, error) {
		result, err := s.memory.StoreOf(cfg).Add(ctx, name, request.GetText())
		if err != nil {
			return nil, err
		}
		return answer(result, "Saved.")
	})
}

func (s *service) Edit(ctx context.Context, request *memoryv1.EditRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name, err := target(request.GetTarget())
	if err != nil {
		return nil, err
	}
	return s.edited.Once(ctx, scoped(cfg.Profile(), name), request.GetRequestId(), func() (*memoryv1.ChangeResponse, error) {
		result, err := s.memory.StoreOf(cfg).Set(ctx, name, request.GetEntry(), request.GetText())
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(request.GetText()) == "" {
			return answer(result, "Removed.")
		}
		return answer(result, "Saved.")
	})
}

func (s *service) Remove(ctx context.Context, request *memoryv1.RemoveRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name, err := target(request.GetTarget())
	if err != nil {
		return nil, err
	}
	return s.removed.Once(ctx, scoped(cfg.Profile(), name), request.GetRequestId(), func() (*memoryv1.ChangeResponse, error) {
		result, err := s.memory.StoreOf(cfg).Remove(ctx, name, request.GetEntry())
		if err != nil {
			return nil, err
		}
		return answer(result, "Removed.")
	})
}

func (s *service) Approve(ctx context.Context, request *memoryv1.PendingRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.approved.Once(ctx, scoped(cfg.Profile(), request.GetId()), request.GetRequestId(), func() (*memoryv1.ChangeResponse, error) {
		result, err := s.memory.Approve(ctx, cfg, request.GetId())
		switch {
		case errors.Is(err, memory.ErrNoStaged):
			return nil, connect.NewError(connect.CodeNotFound, err.Error())
		case errors.Is(err, memory.ErrOff):
			return nil, connect.NewError(connect.CodeFailedPrecondition, "Writes to that file are disabled, so the change remains pending. Enable them first.")
		case err != nil:
			return nil, err
		case !result.OK():
			return nil, connect.NewError(connect.CodeFailedPrecondition, waits(result))
		}
		return &memoryv1.ChangeResponse{Message: "Applied."}, nil
	})
}

func (s *service) Reject(ctx context.Context, request *memoryv1.PendingRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.rejected.Once(ctx, scoped(cfg.Profile(), request.GetId()), request.GetRequestId(), func() (*memoryv1.ChangeResponse, error) {
		if err := s.memory.Reject(ctx, cfg, request.GetId()); errors.Is(err, memory.ErrNoStaged) {
			return nil, connect.NewError(connect.CodeNotFound, err.Error())
		} else if err != nil {
			return nil, err
		}
		return &memoryv1.ChangeResponse{Message: "Dropped."}, nil
	})
}

func (s *service) Journey(ctx context.Context, request *memoryv1.JourneyRequest) (*memoryv1.JourneyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	journey, err := s.memory.Journey(cfg).Only(request.GetKind(), request.GetQuery())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	response := &memoryv1.JourneyResponse{Edges: int64(journey.Edges)}
	for _, kind := range memory.Happenings() {
		response.Happenings = append(response.Happenings, &memoryv1.Happening{Kind: kind, Title: memory.HappeningTitle(kind)})
	}
	for _, kind := range memory.NodeKinds() {
		response.NodeKinds = append(response.NodeKinds, &memoryv1.NodeKind{Kind: kind, Title: memory.NodeKindTitle(kind)})
	}
	for _, category := range journey.Categories {
		response.Categories = append(response.Categories, &memoryv1.Category{Name: category.Name, Count: int64(category.Count),
			Title: category.Title()})
	}
	for _, node := range journey.Nodes {
		out := &memoryv1.Node{Id: node.ID, Kind: node.Kind, Name: node.Name, Detail: node.Detail, Category: node.Category, State: node.State,
			Uses: node.Uses, Pinned: node.Pinned, Related: node.Related, Path: node.Path, KindTitle: node.KindTitle()}
		if !node.When.IsZero() {
			out.When = timestamppb.New(node.When)
		}
		response.Nodes = append(response.Nodes, out)
	}
	for _, event := range journey.Events {
		out := &memoryv1.JourneyEvent{Kind: event.Kind, Node: event.Node, Name: event.Name, What: event.What}
		if !event.At.IsZero() {
			out.At = timestamppb.New(event.At)
		}
		response.Events = append(response.Events, out)
	}
	return response, nil
}

func (s *service) Node(ctx context.Context, request *memoryv1.NodeRequest) (*memoryv1.NodeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	text, skill, err := s.memory.NodeText(cfg, request.GetId())
	if errors.Is(err, memory.ErrNoNode) {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	if err != nil {
		return nil, err
	}
	return &memoryv1.NodeResponse{Text: text, Skill: skill}, nil
}

func (s *service) EditNode(ctx context.Context, request *memoryv1.EditNodeRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.nodesEdited.Once(ctx, scoped(cfg.Profile(), request.GetId()), request.GetRequestId(), func() (*memoryv1.ChangeResponse, error) {
		result, err := s.memory.EditNode(ctx, cfg, request.GetId(), request.GetText())
		if errors.Is(err, memory.ErrNoNode) {
			return nil, connect.NewError(connect.CodeNotFound, err.Error())
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return answer(result, "Saved.")
	})
}

func (s *service) DeleteNode(ctx context.Context, request *memoryv1.DeleteNodeRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.nodesDeleted.Once(ctx, scoped(cfg.Profile(), request.GetId()), request.GetRequestId(), func() (*memoryv1.ChangeResponse, error) {
		message, result, err := s.memory.DeleteNode(ctx, cfg, request.GetId())
		if errors.Is(err, memory.ErrNoNode) {
			return nil, connect.NewError(connect.CodeNotFound, err.Error())
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return answer(result, message)
	})
}
