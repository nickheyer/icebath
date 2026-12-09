package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
)

// service serves the rooms to the app screens. Each request runs one verb and answers with the proto message for that verb
type service struct {
	config *config.Config
	store  *room.Store
	verbs  *Verbs
}

// Register serves the rooms to the app screens and returns the verbs for /rooms and the HTTP API, with the sync pump for rooms shared
// with peers
func Register(registry *server.Registry, cfg *config.Config, store *room.Store, runtime *turns.Runtime, host *runner.Runner,
	pe *peers.Peers) *Verbs {
	verbs := &Verbs{config: cfg, store: store, runtime: runtime, host: host, peers: pe}
	verbs.pump = &Pump{verbs: verbs, wake: make(chan struct{}, 1), syncing: map[target]bool{}, acks: map[target][]ack{},
		sending: map[target][]*sending{}}
	registry.Register(&service{config: cfg, store: store, verbs: verbs})
	return verbs
}

// Pump returns the sync pump for rooms shared with peers, which runs while the server runs
func (v *Verbs) Pump() *Pump {
	return v.pump
}

func (s *service) Mount(services *connect.Server) {
	roomsv1connect.RegisterRoomsServiceHandler(services, s)
}

// Close closes the rooms file when the server stops
func (s *service) Close() error {
	return s.store.Close()
}

// codes maps each rooms store refusal, and the busy store error, to the Connect code for the answer. Each narrower refusal comes before
// its wider refusal, because failure takes the first match
var codes = []struct {
	kind error
	code connect.Code
}{
	{room.ErrBusy, connect.CodeUnavailable},
	{room.ErrClosed, connect.CodeUnavailable},
	{room.ErrProbe, connect.CodeUnavailable},
	{room.ErrOwner, connect.CodePermissionDenied},
	{room.ErrReauthorize, connect.CodePermissionDenied},
	{room.ErrGrant, connect.CodePermissionDenied},
	{room.ErrGap, connect.CodeAborted},
	{room.ErrRegression, connect.CodeFailedPrecondition},
	{room.ErrNoShare, connect.CodeNotFound},
	{room.ErrReplica, connect.CodeFailedPrecondition},
	{room.ErrNoFile, connect.CodeNotFound},
	{room.ErrFileTaken, connect.CodeAlreadyExists},
	{room.ErrQuota, connect.CodeResourceExhausted},
	{room.ErrDamaged, connect.CodeDataLoss},
	{room.ErrExpired, connect.CodeNotFound},
	{room.ErrNoRoom, connect.CodeNotFound},
	{room.ErrNoTask, connect.CodeNotFound},
	{room.ErrNoAsk, connect.CodeNotFound},
	{room.ErrRoomTaken, connect.CodeAlreadyExists},
	{room.ErrEventTaken, connect.CodeAlreadyExists},
	{room.ErrTaskTaken, connect.CodeAlreadyExists},
	{room.ErrFiles, connect.CodeAborted},
	{room.ErrMembersChanged, connect.CodeAborted},
	{room.ErrChanged, connect.CodeAborted},
	{room.ErrStaleTask, connect.CodeAborted},
	{room.ErrTransition, connect.CodeAborted},
	{room.ErrHeldGrants, connect.CodeAborted},
	{room.ErrMembersBusy, connect.CodeFailedPrecondition},
	{room.ErrMemberLead, connect.CodeFailedPrecondition},
	{room.ErrAuthority, connect.CodeFailedPrecondition},
	{room.ErrLeaseHeld, connect.CodeFailedPrecondition},
	{room.ErrStaleLease, connect.CodeFailedPrecondition},
	{room.ErrOwedFull, connect.CodeResourceExhausted},
	{room.ErrFull, connect.CodeResourceExhausted},
	{room.ErrMemberIdentity, connect.CodeInvalidArgument},
	{room.ErrMemberPeer, connect.CodeInvalidArgument},
	{room.ErrInvalid, connect.CodeInvalidArgument},
	{room.ErrFile, connect.CodeInvalidArgument},
}

// failure turns a rooms refusal into a Connect error with the code from codes and the refusal words. The refusal stays the cause, which
// the server reads to put the words in the request language. failure returns any other error unchanged
func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	for _, coded := range codes {
		if errors.Is(err, coded.kind) {
			return connect.NewError(coded.code, worded(err)).WithCause(err)
		}
	}
	return err
}

// from returns the caller for a request: the profile that the request sets, otherwise the profile for its window, otherwise the profile
// in use
func (s *service) from(ctx context.Context, profile string) (From, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return From{}, err
	}
	return From{Profile: cfg.Profile()}, nil
}

// glanced returns the room in list form with its work summary. A disbanded room is included
func (s *service) glanced(ctx context.Context, from From, id string) (*roomsv1.Room, error) {
	state, err := s.verbs.State(ctx, from, id, true)
	if err != nil {
		return nil, failure(err)
	}
	return toRoom(state, false), nil
}

func (s *service) Capabilities(ctx context.Context, request *roomsv1.CapabilitiesRequest) (*roomsv1.CapabilitiesResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	limits, err := s.verbs.Capabilities(ctx, from)
	if err != nil {
		return nil, failure(err)
	}
	return toLimits(limits), nil
}

func (s *service) List(ctx context.Context, request *roomsv1.ListRequest) (*roomsv1.ListResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	states, more, err := s.verbs.List(ctx, from, request.GetDisbanded(), int(request.GetLimit()), int(request.GetOffset()))
	if err != nil {
		return nil, failure(err)
	}
	response := &roomsv1.ListResponse{Rooms: make([]*roomsv1.Room, len(states)), More: more}
	for i, state := range states {
		response.Rooms[i] = toRoom(state, false)
	}
	return response, nil
}

func (s *service) State(ctx context.Context, request *roomsv1.StateRequest) (*roomsv1.StateResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state, err := s.verbs.State(ctx, from, request.GetRoom(), request.GetDisbanded())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.StateResponse{Room: toRoom(state, true)}, nil
}

func (s *service) Log(ctx context.Context, request *roomsv1.LogRequest) (*roomsv1.LogResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	page, err := s.verbs.Log(ctx, from, request.GetRoom(), request.GetAfter(), int(request.GetLimit()), request.GetNewest(),
		request.GetDisbanded())
	if err != nil {
		return nil, failure(err)
	}
	return toLog(page), nil
}

func (s *service) Create(ctx context.Context, request *roomsv1.CreateRequest) (*roomsv1.CreateResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	made, fresh, err := s.verbs.Create(ctx, from, room.Spec{ID: request.GetId(), Name: request.GetName(),
		Members: fromMembers(request.GetMembers())})
	if err != nil {
		return nil, failure(err)
	}
	shown, err := s.glanced(ctx, from, made.ID)
	if err != nil {
		return nil, err
	}
	return &roomsv1.CreateResponse{Room: shown, Existed: !fresh}, nil
}

func (s *service) Rename(ctx context.Context, request *roomsv1.RenameRequest) (*roomsv1.RenameResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	renamed, event, replayed, err := s.verbs.Rename(ctx, from, request.GetRoom(), request.GetName(), request.GetId())
	if err != nil {
		return nil, failure(err)
	}
	shown, err := s.glanced(ctx, from, renamed.ID)
	if err != nil {
		return nil, err
	}
	return &roomsv1.RenameResponse{Room: shown, Event: toEvent(event), Existed: replayed}, nil
}

func (s *service) Disband(ctx context.Context, request *roomsv1.DisbandRequest) (*roomsv1.DisbandResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	left, stopped, err := s.verbs.Disband(ctx, from, request.GetRoom())
	if err != nil {
		return nil, failure(err)
	}
	return toDisband(left, stopped), nil
}

func (s *service) Send(ctx context.Context, request *roomsv1.SendRequest) (*roomsv1.SendResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	event, replayed, err := s.verbs.Send(ctx, from, request.GetRoom(), request.GetId(), request.GetThread(), request.GetName(),
		request.GetText(), fromFiles(request.GetFiles()))
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.SendResponse{Event: toEvent(event), Existed: replayed}, nil
}

func (s *service) Upload(ctx context.Context, request *roomsv1.UploadRequest) (*roomsv1.UploadResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	kept, err := s.verbs.Upload(ctx, from, room.Upload{Room: request.GetRoom(), ID: request.GetUpload(), Name: request.GetName(),
		Mime: request.GetMime(), Data: request.GetData()})
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.UploadResponse{File: toFile(kept)}, nil
}

func (s *service) Download(ctx context.Context, request *roomsv1.DownloadRequest) (*roomsv1.DownloadResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	kept, data, err := s.verbs.Download(ctx, from, request.GetRoom(), request.GetFile())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.DownloadResponse{File: toFile(kept), Data: data}, nil
}

func (s *service) Stop(ctx context.Context, request *roomsv1.StopRequest) (*roomsv1.StopResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	event, stopped, replayed, err := s.verbs.Stop(ctx, from, request.GetRoom(), request.GetId())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.StopResponse{Event: toEvent(event), Stopped: int32(stopped), Existed: replayed}, nil
}

func (s *service) Continue(ctx context.Context, request *roomsv1.ContinueRequest) (*roomsv1.ContinueResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	event, err := s.verbs.Continue(ctx, from, request.GetRoom(), request.GetDiscussion())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.ContinueResponse{Event: toEvent(event)}, nil
}

func (s *service) Retry(ctx context.Context, request *roomsv1.RetryRequest) (*roomsv1.RetryResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	task, err := s.verbs.Retry(ctx, from, request.GetRoom(), request.GetTask(), request.GetGeneration(), request.GetCancels())
	if err != nil {
		return nil, failure(err)
	}
	// A retried room preparation has no task, so the response has no task
	if task == nil {
		return &roomsv1.RetryResponse{}, nil
	}
	return &roomsv1.RetryResponse{Task: toTask(*task)}, nil
}

func (s *service) Discard(ctx context.Context, request *roomsv1.DiscardRequest) (*roomsv1.DiscardResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	task, err := s.verbs.Discard(ctx, from, request.GetRoom(), request.GetTask(), request.GetGeneration(), request.GetCancels())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.DiscardResponse{Task: toTask(task)}, nil
}

func (s *service) Approve(ctx context.Context, request *roomsv1.ApproveRequest) (*roomsv1.ApproveResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ask, err := s.verbs.Approve(ctx, from, request.GetRoom(), request.GetMember(), request.GetTask(), request.GetGeneration(),
		request.GetRequest(), request.GetChoice())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.ApproveResponse{Approval: toApproval(ask)}, nil
}

// Command runs the /rooms words from the screen and returns their output, or the reason they did not run. A refusal goes into the
// output and never fails the call
func (s *service) Command(ctx context.Context, request *roomsv1.CommandRequest) (*roomsv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, ok, err := s.verbs.Run(ctx, From{Profile: cfg.Profile(), Session: request.GetSession()}, request.GetWords())
	if err != nil {
		return &roomsv1.CommandResponse{Output: worded(err)}, nil
	}
	return &roomsv1.CommandResponse{Ok: ok, Output: said}, nil
}
