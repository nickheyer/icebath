package server

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	uninstallv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/uninstall/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/uninstall/v1/uninstallv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

type service struct {
	uninstall *uninstall.Uninstall
	// The uninstalls Run started for a request ID, which a Run stream sent again with the same ID follows
	runs running
}

func Register(host *server.Server, un *uninstall.Uninstall) {
	host.Register(&service{uninstall: un})
}

func (s *service) Mount(services *connect.Server) {
	uninstallv1connect.RegisterUninstallServiceHandler(services, s)
}

// refusal maps uninstall.Refused errors to connect.CodeFailedPrecondition.
func refusal(err error) error {
	if refused, ok := errors.AsType[uninstall.Refused](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, string(refused))
	}
	return err
}

// Caller identifies the client that asks for an uninstall: its window, the profile its ticket confines it to, and its process on the
// server's computer, which the uninstall leaves running and post-exit cleanup waits for. That process is the server's own for a client in
// the server's process, and the one the operating system recorded for the control channel connection that minted the ticket of a client
// on this computer. Only for any other client are the pid and start it sent taken, and only when a process of that ID started at that
// time runs here.
func Caller(ctx context.Context, pid, start int64) uninstall.Asker {
	asker := uninstall.Asker{Window: server.WindowID(ctx)}
	grant, ticketed := server.Granted(ctx)
	// The transport confines a profile-scoped ticket only through a single profile field, and this scope names a list, so the core
	// checks the normalized scope against the ticket's profile.
	if ticketed && grant.Scope != server.ScopeHost {
		asker.Profile = grant.Profile
	}
	switch {
	case server.Own(ctx):
		asker.Pid = os.Getpid()
		asker.Start, _ = proc.StartTime(asker.Pid)
	case ticketed && grant.PID > 0 && server.Local(ctx):
		if started, ok := proc.StartTime(grant.PID); ok {
			asker.Pid, asker.Start = grant.PID, started
		}
	case pid > 0 && start != 0:
		if current, ok := proc.StartTime(int(pid)); ok && current == start {
			asker.Pid, asker.Start = int(pid), start
		}
	}
	return asker
}

func scope(in *uninstallv1.Scope) uninstall.Scope {
	return uninstall.Scope{Mode: uninstall.Mode(in.GetMode()), Profiles: in.GetProfiles(), All: in.GetEveryProfile()}
}

func scoped(in uninstall.Scope) *uninstallv1.Scope {
	return &uninstallv1.Scope{Mode: string(in.Mode), Profiles: in.Profiles, EveryProfile: in.All}
}

// Plan computes and caches an uninstall plan for the requesting window, and says whether and as which process the server found the
// client on its computer.
func (s *service) Plan(ctx context.Context, request *uninstallv1.PlanRequest) (*uninstallv1.PlanResponse, error) {
	asking := Caller(ctx, request.GetPid(), request.GetStart())
	plan, err := s.uninstall.Review(uninstall.Asking(ctx, asking), scope(request.GetScope()))
	if err != nil {
		return nil, refusal(err)
	}
	response := &uninstallv1.PlanResponse{Scope: scoped(plan.Scope), Computer: plan.Computer, Confirm: plan.Confirm, Here: server.Own(ctx),
		Profiles: plan.Profiles, Local: server.Local(ctx) || asking.Pid > 0, Caller: int64(asking.Pid)}
	for _, it := range plan.Items {
		response.Items = append(response.Items, &uninstallv1.Item{Title: it.Title, Where: it.Where, Profile: it.Profile, Runs: it.Runs,
			Goes: it.Goes, Kept: it.Kept, Program: it.Part&uninstall.Program != 0, Data: it.Part&uninstall.Data != 0})
	}
	return response, nil
}

func done(d uninstall.Done) *uninstallv1.Done {
	return &uninstallv1.Done{Title: d.Title, Where: d.Where, Profile: d.Profile, Outcome: string(d.Outcome), Why: d.Why}
}

// Run executes the reviewed uninstall and streams progress events until completion. With a request ID the uninstall outlives the stream
// that started it, and a stream sent again with the same ID follows it from its first event instead of starting another.
func (s *service) Run(ctx context.Context, request *uninstallv1.RunRequest, out uninstallv1connect.UninstallServiceRunServerStream) error {
	asking := Caller(ctx, request.GetPid(), request.GetStart())
	id := request.GetRequestId()
	if id == "" {
		return s.run(ctx, asking, request, out.Send)
	}
	if len(id) > server.RequestIDMost {
		return connect.NewError(connect.CodeInvalidArgument, "A request ID is at most "+strconv.Itoa(server.RequestIDMost)+
			" bytes long. Send a shorter one.")
	}
	key := asking.Window + "\x00" + asking.Profile + "\x00" + id
	run, first := s.runs.hold(key)
	if !first {
		return run.follow(ctx, out.Send)
	}
	open := true
	err := s.run(context.WithoutCancel(ctx), asking, request, func(event *uninstallv1.Event) error {
		run.add(event)
		if open && out.Send(event) != nil {
			open = false
		}
		return nil
	})
	run.end(err)
	if err != nil {
		s.runs.drop(key, run)
	}
	return err
}

// run runs the uninstall request asks for under ctx for asking, giving send every step and item outcome and then the summary, one at a
// time and only while ctx lasts. An uninstall stops servers and removes what keeps them running, so a client nothing proves the user
// started runs one only after /confirm, held here inside the work of a request ID, so a stream sent again follows the first one's
// uninstall without a second /confirm.
func (s *service) run(ctx context.Context, asking uninstall.Asker, request *uninstallv1.RunRequest,
	send func(*uninstallv1.Event) error) error {
	if err := server.Demand(ctx, server.CanLower, ""); err != nil {
		return err
	}
	var mu sync.Mutex
	tell := func(event *uninstallv1.Event) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() == nil {
			send(event)
		}
	}
	account, err := s.uninstall.Run(uninstall.Asking(ctx, asking), scope(request.GetScope()), request.GetConfirm(), func(step uninstall.Step) {
		if step.Done != nil {
			tell(&uninstallv1.Event{Kind: &uninstallv1.Event_Done{Done: done(*step.Done)}})
			return
		}
		tell(&uninstallv1.Event{Kind: &uninstallv1.Event_Step{Step: step.Doing}})
	})
	if err != nil {
		return refusal(err)
	}
	told := &uninstallv1.Account{Scope: scoped(account.Scope), Later: account.Later, Ends: account.Ends, Here: asking.Pid == os.Getpid(),
		Notes: account.Notes}
	for _, d := range account.Done {
		told.Done = append(told.Done, done(d))
	}
	tell(&uninstallv1.Event{Kind: &uninstallv1.Event_Account{Account: told}})
	return nil
}
