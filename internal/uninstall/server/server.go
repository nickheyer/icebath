package server

import (
	"context"
	"errors"
	"os"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	uninstallv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/uninstall/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/uninstall/v1/uninstallv1connect"
)

type service struct {
	uninstall *uninstall.Uninstall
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

// asker identifies the requesting window and verifies remote local-process PIDs by start time.
func asker(ctx context.Context, pid, start int64) uninstall.Asker {
	asker := uninstall.Asker{Window: server.WindowID(ctx)}
	// The transport confines a profile-scoped ticket only through a single profile field, and this scope names a list, so the core
	// checks the normalized scope against the ticket's profile.
	if grant, ok := server.Granted(ctx); ok && grant.Scope != server.ScopeHost {
		asker.Profile = grant.Profile
	}
	if !server.Remote(ctx) {
		asker.Pid = os.Getpid()
		asker.Start, _ = terminal.StartTime(asker.Pid)
		return asker
	}
	if pid > 0 && start != 0 {
		if current, ok := terminal.StartTime(int(pid)); ok && current == start {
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

// Plan computes and caches an uninstall plan for the requesting window.
func (s *service) Plan(ctx context.Context, request *uninstallv1.PlanRequest) (*uninstallv1.PlanResponse, error) {
	plan, err := s.uninstall.Review(uninstall.Asking(ctx, asker(ctx, request.GetPid(), request.GetStart())), scope(request.GetScope()))
	if err != nil {
		return nil, refusal(err)
	}
	response := &uninstallv1.PlanResponse{Scope: scoped(plan.Scope), Computer: plan.Computer, Confirm: plan.Confirm, Here: !server.Remote(ctx),
		Profiles: plan.Profiles}
	for _, it := range plan.Items {
		response.Items = append(response.Items, &uninstallv1.Item{Title: it.Title, Where: it.Where, Profile: it.Profile, Runs: it.Runs,
			Goes: it.Goes, Kept: it.Kept, Program: it.Part&uninstall.Program != 0, Data: it.Part&uninstall.Data != 0})
	}
	return response, nil
}

func done(d uninstall.Done) *uninstallv1.Done {
	return &uninstallv1.Done{Title: d.Title, Where: d.Where, Profile: d.Profile, Outcome: string(d.Outcome), Why: d.Why}
}

// Run executes the reviewed uninstall and streams progress events until completion.
func (s *service) Run(ctx context.Context, request *uninstallv1.RunRequest, out uninstallv1connect.UninstallServiceRunServerStream) error {
	asking := asker(ctx, request.GetPid(), request.GetStart())
	var mu sync.Mutex
	send := func(event *uninstallv1.Event) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() == nil {
			out.Send(event)
		}
	}
	account, err := s.uninstall.Run(uninstall.Asking(ctx, asking), scope(request.GetScope()), request.GetConfirm(), func(step uninstall.Step) {
		if step.Done != nil {
			send(&uninstallv1.Event{Kind: &uninstallv1.Event_Done{Done: done(*step.Done)}})
			return
		}
		send(&uninstallv1.Event{Kind: &uninstallv1.Event_Step{Step: step.Doing}})
	})
	if err != nil {
		return refusal(err)
	}
	told := &uninstallv1.Account{Scope: scoped(account.Scope), Later: account.Later, Ends: account.Ends, Here: asking.Pid == os.Getpid(),
		Notes: account.Notes}
	for _, d := range account.Done {
		told.Done = append(told.Done, done(d))
	}
	send(&uninstallv1.Event{Kind: &uninstallv1.Event_Account{Account: told}})
	return nil
}
