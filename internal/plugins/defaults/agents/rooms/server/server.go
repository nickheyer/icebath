package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// service exposes room operations over ConnectRPC to clients.
type service struct {
	config *config.Config
	store  *room.Store
	verbs  *Verbs
	// Answers of the Continue, Retry, Discard, Approve, Promote and Command requests that carried a request ID, so a request sent again
	// gets the first answer instead of acting twice
	continued server.Receipts[*roomsv1.ContinueResponse]
	retried   server.Receipts[*roomsv1.RetryResponse]
	discarded server.Receipts[*roomsv1.DiscardResponse]
	approved  server.Receipts[*roomsv1.ApproveResponse]
	promoted  server.Receipts[*roomsv1.PromoteResponse]
	commanded server.Receipts[*roomsv1.CommandResponse]
	// Answers of the Unshare requests that carried a request ID, so a request sent again gets the first answer instead of finding the
	// share gone once the peer synced
	unshared server.Receipts[*roomsv1.UnshareResponse]
}

// Register mounts the ConnectRPC rooms service and returns Verbs with its peer sync pump.
func Register(registry *server.Registry, cfg *config.Config, store *room.Store, runtime *turns.Runtime, host *runner.Runner,
	pe *peers.Peers) *Verbs {
	verbs := &Verbs{config: cfg, store: store, runtime: runtime, host: host, peers: pe}
	verbs.pump = &Pump{verbs: verbs, wake: make(chan struct{}, 1), syncing: map[target]bool{}, acks: map[target][]ack{},
		sending: map[target][]*sending{}}
	registry.Register(&service{config: cfg, store: store, verbs: verbs})
	return verbs
}

// Pump returns the sync pump for peer-shared rooms.
func (v *Verbs) Pump() *Pump {
	return v.pump
}

func (s *service) Mount(services *connect.Server) {
	roomsv1connect.RegisterRoomsServiceHandler(services, s)
}

// Guards keeps answering a room member's approval prompt to a caller that may answer prompts, as AgentService.Approve and Deny are kept:
// a client nothing shows the user started cannot approve the commands of the agents that may have started it. /rooms approve run through
// Command is held in the verb itself (server.Demand).
func (s *service) Guards() map[string]string {
	return map[string]string{
		roomsv1connect.RoomsServiceApproveProcedure: server.CanApprove,
	}
}

// Close closes the underlying room store when the server stops.
func (s *service) Close() error {
	return s.store.Close()
}

// codes maps room errors to Connect error codes; narrower errors must precede broader ones.
var codes = []struct {
	kind error
	code connect.Code
}{
	{room.ErrBusy, connect.CodeUnavailable},
	{room.ErrPaused, connect.CodeUnavailable},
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

// failure converts room errors into Connect errors while preserving the cause for localization. Other errors pass through unchanged.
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

// from resolves the caller profile from the explicit profile, request window, or active default.
func (s *service) from(ctx context.Context, profile string) (From, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return From{}, err
	}
	return From{Profile: cfg.Profile()}, nil
}

// whose names whose request a request ID belongs to and what it acts on: the profile the request acts for and the room it names.
func whose(profile, room string) string {
	return profile + "\x00" + strings.TrimSpace(room)
}

// glanced returns a room summary including disbanded rooms.
func (s *service) glanced(ctx context.Context, from From, id string) (*roomsv1.Room, error) {
	state, err := s.verbs.State(ctx, from, id, true)
	if err != nil {
		return nil, failure(err)
	}
	return toRoom(lang.Of(ctx), state, false), nil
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
	return toLimits(lang.Of(ctx), limits), nil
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
	said := lang.Of(ctx)
	response := &roomsv1.ListResponse{Rooms: make([]*roomsv1.Room, len(states)), More: more}
	for i, state := range states {
		response.Rooms[i] = toRoom(said, state, false)
	}
	return response, nil
}

func (s *service) State(ctx context.Context, request *roomsv1.StateRequest) (*roomsv1.StateResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id, err := s.verbs.identified(ctx, request.GetRoom())
	if err != nil {
		return nil, failure(err)
	}
	state, err := s.verbs.State(ctx, from, id, request.GetDisbanded())
	if err != nil {
		return nil, failure(err)
	}
	return s.stated(ctx, from, lang.Of(ctx), state)
}

// stated converts a room's full state and the settings in force for its next message into a StateResponse, with reasons in said's
// language. A copied room reads its settings from its log.
func (s *service) stated(ctx context.Context, from From, said *lang.Language, state State) (*roomsv1.StateResponse, error) {
	response := &roomsv1.StateResponse{Room: toRoom(said, state, true)}
	if state.Room.Live() {
		settings := state.Settings
		if state.Replica != nil {
			var err error
			if settings, err = s.verbs.Settings(ctx, from, state.Room.ID); err != nil {
				return nil, failure(err)
			}
		}
		response.Settings = toSettings(settings)
	}
	return response, nil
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
	return toLog(lang.Of(ctx), page), nil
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
	return &roomsv1.RenameResponse{Room: shown, Event: toEvent(lang.Of(ctx), event), Existed: replayed}, nil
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
	return toDisband(lang.Of(ctx), left, stopped), nil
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
	return &roomsv1.SendResponse{Event: toEvent(lang.Of(ctx), event), Existed: replayed}, nil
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
	staged, err := s.verbs.Uploads(ctx, from, request.GetRoom(), false)
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.UploadResponse{File: toFile(kept), Uploads: toUploads(staged)}, nil
}

func (s *service) Withdraw(ctx context.Context, request *roomsv1.WithdrawRequest) (*roomsv1.WithdrawResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	gone, existed, err := s.verbs.Withdraw(ctx, from, request.GetRoom(), request.GetUpload())
	if err != nil {
		return nil, failure(err)
	}
	staged, err := s.verbs.Uploads(ctx, from, request.GetRoom(), false)
	if err != nil {
		return nil, failure(err)
	}
	response := &roomsv1.WithdrawResponse{Existed: existed, Uploads: toUploads(staged)}
	if existed {
		response.File = toFile(gone)
	}
	return response, nil
}

func (s *service) Files(ctx context.Context, request *roomsv1.FilesRequest) (*roomsv1.FilesResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	carried, cursor, more, err := s.verbs.Files(ctx, from, request.GetRoom(), request.GetBefore(), int(request.GetLimit()),
		request.GetDisbanded())
	if err != nil {
		return nil, failure(err)
	}
	return &roomsv1.FilesResponse{Files: toAttachments(carried), Cursor: cursor, More: more}, nil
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
	return &roomsv1.StopResponse{Event: toEvent(lang.Of(ctx), event), Stopped: int32(stopped), Existed: replayed}, nil
}

// Continue runs once per request ID, and to its end even when the caller stops waiting, so a request sent again reads its answer.
func (s *service) Continue(ctx context.Context, request *roomsv1.ContinueRequest) (*roomsv1.ContinueResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.continued.Once(ctx, whose(from.Profile, request.GetRoom()), request.GetRequestId(), func() (*roomsv1.ContinueResponse, error) {
		event, err := s.verbs.Continue(context.WithoutCancel(ctx), from, request.GetRoom(), request.GetDiscussion())
		if err != nil {
			return nil, failure(err)
		}
		return &roomsv1.ContinueResponse{Event: toEvent(lang.Of(ctx), event)}, nil
	})
}

// Retry runs once per request ID, and to its end even when the caller stops waiting, so a request sent again reads its answer.
func (s *service) Retry(ctx context.Context, request *roomsv1.RetryRequest) (*roomsv1.RetryResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.retried.Once(ctx, whose(from.Profile, request.GetRoom()), request.GetRequestId(), func() (*roomsv1.RetryResponse, error) {
		task, err := s.verbs.Retry(context.WithoutCancel(ctx), from, request.GetRoom(), request.GetTask(), request.GetGeneration(),
			request.GetCancels())
		if err != nil {
			return nil, failure(err)
		}
		// Preparation retries do not return a task.
		if task == nil {
			return &roomsv1.RetryResponse{}, nil
		}
		return &roomsv1.RetryResponse{Task: toTask(lang.Of(ctx), *task)}, nil
	})
}

// Discard runs once per request ID, and to its end even when the caller stops waiting, so a request sent again reads its answer.
func (s *service) Discard(ctx context.Context, request *roomsv1.DiscardRequest) (*roomsv1.DiscardResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.discarded.Once(ctx, whose(from.Profile, request.GetRoom()), request.GetRequestId(), func() (*roomsv1.DiscardResponse, error) {
		task, err := s.verbs.Discard(context.WithoutCancel(ctx), from, request.GetRoom(), request.GetTask(), request.GetGeneration(),
			request.GetCancels())
		if err != nil {
			return nil, failure(err)
		}
		return &roomsv1.DiscardResponse{Task: toTask(lang.Of(ctx), task)}, nil
	})
}

// Approve runs once per request ID, and to its end even when the caller stops waiting, so a request sent again reads its answer.
func (s *service) Approve(ctx context.Context, request *roomsv1.ApproveRequest) (*roomsv1.ApproveResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.approved.Once(ctx, whose(from.Profile, request.GetRoom()), request.GetRequestId(), func() (*roomsv1.ApproveResponse, error) {
		ask, err := s.verbs.Approve(context.WithoutCancel(ctx), from, request.GetRoom(), request.GetMember(), request.GetTask(),
			request.GetGeneration(), request.GetRequest(), request.GetChoice())
		if err != nil {
			return nil, failure(err)
		}
		return &roomsv1.ApproveResponse{Approval: toApproval(ask)}, nil
	})
}

// Command executes /rooms slash arguments and returns formatted output, embedding refusal messages instead of failing the RPC. A command
// runs once per request ID and to its end even when the caller stops waiting, so a request sent again gets the first output.
func (s *service) Command(ctx context.Context, request *roomsv1.CommandRequest) (*roomsv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	asked := whose(cfg.Profile(), request.GetSession())
	return s.commanded.Once(ctx, asked, request.GetRequestId(), func() (*roomsv1.CommandResponse, error) {
		said, ok, err := s.verbs.Run(context.WithoutCancel(ctx), From{Profile: cfg.Profile(), Session: request.GetSession()},
			request.GetWords())
		if refusal, refused := errors.AsType[*connect.Error](err); refused {
			// A refusal of the caller's standing (server.Demand) says its words without its code.
			return &roomsv1.CommandResponse{Output: refusal.Message()}, nil
		}
		if err != nil {
			return &roomsv1.CommandResponse{Output: worded(err)}, nil
		}
		return &roomsv1.CommandResponse{Ok: ok, Output: said}, nil
	})
}
