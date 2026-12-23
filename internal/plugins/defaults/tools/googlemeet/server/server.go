package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/words"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	googlemeetv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/googlemeet/v1/googlemeetv1connect"
)

type service struct {
	config *config.Config
	calls  *meet.Meet
	// The answers of the requests that carried a request ID, one set per RPC, so a request sent again gets the first answer
	joined  server.Receipts[*googlemeetv1.CallResponse]
	left    server.Receipts[*googlemeetv1.CallResponse]
	spoke   server.Receipts[*googlemeetv1.SaidResponse]
	opened  server.Receipts[*googlemeetv1.SignInResponse]
	checked server.Receipts[*googlemeetv1.SignInResponse]
	cleared server.Receipts[*googlemeetv1.SignInResponse]
	ran     server.Receipts[*googlemeetv1.CommandResponse]
}

func Register(registry *server.Registry, cfg *config.Config, calls *meet.Meet) {
	registry.Register(&service{config: cfg, calls: calls})
}

func (s *service) Mount(services *connect.Server) {
	googlemeetv1connect.RegisterMeetServiceHandler(services, s)
}

// Guards keeps signing the meeting bot in to the user: the sign-in it saves lets the bot join calls as the Google account, as
// ProviderService.StartSignIn and McpService.Login are kept. /meet signin run through Command is held in the words themselves.
func (s *service) Guards() map[string]string {
	return map[string]string{
		googlemeetv1connect.MeetServiceSignInProcedure: server.CanLower,
	}
}

// Converts a non-zero time.Time to a protobuf Timestamp, returning nil if zero.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Call converts a meet.Status to its protobuf representation, populating local transcript paths when here is true.
func Call(cfg *config.Config, st meet.Status, here bool) *googlemeetv1.Call {
	call := &googlemeetv1.Call{Id: st.ID, Url: st.URL, Mode: st.Mode, Name: st.Name, State: st.State,
		DurationSeconds: int64(st.Duration / time.Second), Headed: st.Headed, Summary: st.Summary, Deliver: st.Deliver, Session: st.Session,
		Kept: st.Kept, Asked: stamp(st.Asked), Joined: stamp(st.Joined), LastCaption: stamp(st.LastCaption), Ended: stamp(st.Ended),
		Pid: int32(st.PID), Server: st.Server, Lines: int32(st.Lines), Captioning: st.Captioning, Announced: st.Announced, Mic: st.Mic,
		SpeakReady: st.SpeakReady, Route: st.Route, Device: st.Device, Spoken: int32(st.Spoken), LastSpoke: stamp(st.LastSpoke),
		BargedIn: stamp(st.BargedIn), Reason: st.Reason, Error: st.Error, Resumed: int32(st.Resumed), SummaryOwed: st.SummaryOwed,
		SummarySaid: st.SummarySaid}
	if here && st.ID != "" {
		call.TranscriptPath = meet.TranscriptPath(cfg, st.ID)
	}
	return call
}

// Standing converts a meet.Standing to its protobuf representation.
func Standing(standing meet.Standing) *googlemeetv1.Standing {
	out := &googlemeetv1.Standing{SignedIn: standing.Signed, SignedAt: stamp(standing.SignedAt), Identity: standing.Identity,
		Signing: standing.Signing, Launches: standing.Launches, DeviceMissing: standing.DeviceMissing, Unserved: standing.Unserved,
		Driving: standing.Driving, FromChats: standing.FromChats, Peers: standing.Peers}
	for _, followed := range standing.Followed {
		out.Followed = append(out.Followed, &googlemeetv1.Followed{Peer: followed.Peer, Id: followed.ID, Url: followed.URL,
			Asked: stamp(followed.Asked), Tried: stamp(followed.Tried), Problem: followed.Problem})
	}
	return out
}

// Maps meet errors to Connect status codes (NotFound for missing calls, FailedPrecondition otherwise).
func refused(err error) error {
	// A refusal that already carries its code, such as one of the caller's standing (server.Demand), keeps its own code and words.
	if _, coded := errors.AsType[*connect.Error](err); coded {
		return err
	}
	if _, missing := errors.AsType[*meet.Missing](err); missing {
		return server.Refuse(connect.CodeNotFound, err)
	}
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

func (s *service) Status(ctx context.Context, request *googlemeetv1.NodeRequest) (*googlemeetv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	told, err := s.calls.StatusAt(ctx, cfg, request.GetNode())
	if err != nil {
		return nil, refused(err)
	}
	response := &googlemeetv1.StatusResponse{Said: told.Said, Node: told.Node, Standing: Standing(s.calls.Standing(ctx, cfg))}
	if told.Found {
		response.Call = Call(cfg, told.Status, told.Node == "")
	}
	return response, nil
}

func (s *service) Join(ctx context.Context, request *googlemeetv1.JoinRequest) (*googlemeetv1.CallResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	joining := meet.Invite{URL: request.GetUrl(), Mode: request.GetMode(), Name: request.GetName(), Headed: request.Headed,
		Summary: request.Summary, Deliver: request.GetDeliver(), Session: request.GetSession()}
	switch text := request.GetDuration(); text {
	case "":
	case "none", "0":
		joining.Duration = -1
	default:
		length, ok := runner.Interval(text)
		if !ok {
			return nil, server.Refuse(connect.CodeInvalidArgument, errors.New(text+" is not a valid duration. Use a format such as 30m, 2h, or 90s."))
		}
		joining.Duration = length
	}
	return s.joined.Once(ctx, cfg.Profile()+"\x00"+request.GetNode(), request.GetRequestId(), func() (*googlemeetv1.CallResponse, error) {
		// The join goes on when its caller goes away, so the same request sent again reads the call it asked for instead of a second.
		told, err := s.calls.JoinAt(context.WithoutCancel(ctx), cfg, request.GetNode(), joining)
		if err != nil {
			return nil, refused(err)
		}
		return &googlemeetv1.CallResponse{Call: Call(cfg, told.Status, told.Node == ""), Said: told.Said, Node: told.Node}, nil
	})
}

func (s *service) Leave(ctx context.Context, request *googlemeetv1.LeaveRequest) (*googlemeetv1.CallResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.left.Once(ctx, cfg.Profile()+"\x00"+request.GetNode(), request.GetRequestId(), func() (*googlemeetv1.CallResponse, error) {
		// The bot leaves when its caller goes away, so the same request sent again reads its answer instead of finding no call.
		told, err := s.calls.LeaveAt(context.WithoutCancel(ctx), cfg, request.GetNode())
		if err != nil {
			return nil, refused(err)
		}
		return &googlemeetv1.CallResponse{Call: Call(cfg, told.Status, told.Node == ""), Said: told.Said, Node: told.Node}, nil
	})
}

func (s *service) Say(ctx context.Context, request *googlemeetv1.SayRequest) (*googlemeetv1.SaidResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.spoke.Once(ctx, cfg.Profile()+"\x00"+request.GetNode(), request.GetRequestId(), func() (*googlemeetv1.SaidResponse, error) {
		// The text is queued when its caller goes away, so the same request sent again reads its answer instead of queuing it twice.
		said, err := s.calls.SayAt(context.WithoutCancel(ctx), cfg, request.GetNode(), request.GetText())
		if err != nil {
			return nil, refused(err)
		}
		return &googlemeetv1.SaidResponse{Said: said}, nil
	})
}

func (s *service) Transcript(ctx context.Context, request *googlemeetv1.TranscriptRequest) (*googlemeetv1.TranscriptResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out, node, err := s.calls.TranscriptAt(ctx, cfg, request.GetNode(), request.GetId(), max(int(request.GetLast()), 0))
	if err != nil {
		return nil, refused(err)
	}
	return &googlemeetv1.TranscriptResponse{Id: out.ID, Lines: out.Lines, Total: int32(out.Total), Live: out.Live, Path: out.Path, Node: node},
		nil
}

func (s *service) Calls(ctx context.Context, request *googlemeetv1.NodeRequest) (*googlemeetv1.CallsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	calls, node, err := s.calls.CallsAt(ctx, cfg, request.GetNode())
	if err != nil {
		return nil, refused(err)
	}
	response := &googlemeetv1.CallsResponse{Node: node}
	for _, st := range calls {
		response.Calls = append(response.Calls, Call(cfg, st, node == ""))
	}
	return response, nil
}

func (s *service) SignIn(ctx context.Context, request *googlemeetv1.ProfileRequest) (*googlemeetv1.SignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.opened.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*googlemeetv1.SignInResponse, error) {
		// The browser opens when its caller goes away, so the same request sent again reads its answer instead of opening another page.
		ctx := context.WithoutCancel(ctx)
		if err := s.calls.SignIn(ctx, cfg); err != nil {
			return nil, refused(err)
		}
		signed, _ := meet.Signed(cfg)
		return &googlemeetv1.SignInResponse{SignedIn: signed, Said: meet.SigningSaid, Standing: Standing(s.calls.Standing(ctx, cfg))}, nil
	})
}

func (s *service) SignedIn(ctx context.Context, request *googlemeetv1.ProfileRequest) (*googlemeetv1.SignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.checked.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*googlemeetv1.SignInResponse, error) {
		ctx := context.WithoutCancel(ctx)
		signed, err := s.calls.SignedIn(ctx, cfg)
		if err != nil {
			return nil, refused(err)
		}
		return &googlemeetv1.SignInResponse{SignedIn: signed, Said: meet.SignedSaid(signed), Standing: Standing(s.calls.Standing(ctx, cfg))}, nil
	})
}

func (s *service) SignOut(ctx context.Context, request *googlemeetv1.ProfileRequest) (*googlemeetv1.SignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.cleared.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*googlemeetv1.SignInResponse, error) {
		if err := s.calls.SignOut(cfg); err != nil {
			return nil, refused(err)
		}
		return &googlemeetv1.SignInResponse{Said: meet.SignedOutSaid, Standing: Standing(s.calls.Standing(context.WithoutCancel(ctx), cfg))}, nil
	})
}

// Executes a /meet command invoked from the local app.
func (s *service) Command(ctx context.Context, request *googlemeetv1.CommandRequest) (*googlemeetv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.ran.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*googlemeetv1.CommandResponse, error) {
		// The command goes on when its caller goes away, so the same request sent again reads its answer instead of running twice.
		said, err := words.Run(context.WithoutCancel(ctx), s.calls, cfg, request.GetLine(), surface.Local, request.GetSession())
		if err != nil {
			return nil, refused(err)
		}
		return &googlemeetv1.CommandResponse{Said: said}, nil
	})
}
