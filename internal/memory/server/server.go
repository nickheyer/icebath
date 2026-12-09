package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/server"
	memoryv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	memory *memory.Memory
}

func Register(srv *server.Server, cfg *config.Config, host *memory.Memory) {
	srv.Register(&service{config: cfg, memory: host})
}

func (s *service) Mount(services *connect.Server) {
	memoryv1connect.RegisterMemoryServiceHandler(services, s)
}

// What a change of the notes the user asked for came to: done says it went, a refusal says why in their words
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

// Why a change of the notes was refused, as the user reads it
func said(result memory.Result) string {
	switch result.Problem {
	case memory.Unreadable:
		return "The file could not be read, so nothing was saved. Check that it is plain text icebath may read."
	case memory.Invalid:
		return "Type the text of the entry first."
	case memory.Flagged:
		return prompt.Refusal([]string{result.Detail}) + " The notes go into every prompt, so it was not saved."
	case memory.Full:
		return "That would put the file at " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) +
			" characters. Remove or shorten an entry first."
	case memory.Emptying:
		return "That would empty the file. Remove the entries one at a time."
	}
	return "That entry changed since it was read, so nothing was saved. Look at the file again."
}

// Why a write waiting could not be applied, as the user reads it. It still waits
func waits(result memory.Result) string {
	switch result.Problem {
	case memory.Full:
		return "Applying it would put the file at " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) +
			" characters. Make room first, then approve it again."
	case memory.Flagged, memory.Unreadable:
		return said(result) + " The change still waits."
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
	store := memory.StoreOf(cfg)
	response := &memoryv1.StateResponse{Service: cfg.GetString(memoryconfig.Service), Approval: memoryconfig.Approval(cfg)}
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
			log.Debug().Err(err).Msg("memory: a look at the writes held for approval was not noted")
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
			Settings: kind.Settings, Program: kind.Program}
		for _, def := range kind.Tools {
			described.Tools = append(described.Tools, def.Name)
		}
		response.Services = append(response.Services, described)
	}
	return response, nil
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
	result, err := memory.StoreOf(cfg).Add(ctx, name, request.GetText())
	if err != nil {
		return nil, err
	}
	return answer(result, "Saved.")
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
	result, err := memory.StoreOf(cfg).Set(ctx, name, request.GetEntry(), request.GetText())
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(request.GetText()) == "" {
		return answer(result, "Removed.")
	}
	return answer(result, "Saved.")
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
	result, err := memory.StoreOf(cfg).Remove(ctx, name, request.GetEntry())
	if err != nil {
		return nil, err
	}
	return answer(result, "Removed.")
}

func (s *service) Approve(ctx context.Context, request *memoryv1.PendingRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	result, err := s.memory.Approve(ctx, cfg, request.GetId())
	switch {
	case errors.Is(err, memory.ErrNoStaged):
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	case errors.Is(err, memory.ErrOff):
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Writes to that file are off, so the change still waits. Turn them on first.")
	case err != nil:
		return nil, err
	case !result.OK():
		return nil, connect.NewError(connect.CodeFailedPrecondition, waits(result))
	}
	return &memoryv1.ChangeResponse{Message: "Applied."}, nil
}

func (s *service) Reject(ctx context.Context, request *memoryv1.PendingRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.memory.Reject(ctx, cfg, request.GetId()); errors.Is(err, memory.ErrNoStaged) {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	} else if err != nil {
		return nil, err
	}
	return &memoryv1.ChangeResponse{Message: "Dropped."}, nil
}

func (s *service) Journey(ctx context.Context, request *memoryv1.JourneyRequest) (*memoryv1.JourneyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	journey := s.memory.Journey(cfg)
	response := &memoryv1.JourneyResponse{Edges: int64(journey.Edges)}
	for _, category := range journey.Categories {
		response.Categories = append(response.Categories, &memoryv1.Category{Name: category.Name, Count: int64(category.Count)})
	}
	for _, node := range journey.Nodes {
		out := &memoryv1.Node{Id: node.ID, Kind: node.Kind, Name: node.Name, Detail: node.Detail, Category: node.Category, State: node.State,
			Uses: node.Uses, Pinned: node.Pinned, Related: node.Related, Path: node.Path}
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
	result, err := s.memory.EditNode(ctx, cfg, request.GetId(), request.GetText())
	if errors.Is(err, memory.ErrNoNode) {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return answer(result, "Saved.")
}

func (s *service) DeleteNode(ctx context.Context, request *memoryv1.NodeRequest) (*memoryv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	message, result, err := s.memory.DeleteNode(ctx, cfg, request.GetId())
	if errors.Is(err, memory.ErrNoNode) {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return answer(result, message)
}
