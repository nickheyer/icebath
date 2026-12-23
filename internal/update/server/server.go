package server

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/update"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
)

type service struct {
	config  *config.Config
	updater *update.Updater
	verbs   *Verbs
	// Answers to the requests that carried a request ID. Every call that takes one may restart this server, so the ledger holds the answers
	// on disk too, and applying holds the updates Apply started while they run.
	ledger    ledger
	applying  applying
	settled   server.Receipts[*updatev1.SettleResponse]
	commanded server.Receipts[*updatev1.CommandResponse]
	restarted server.Receipts[*updatev1.RestartResponse]
	rebooted  server.Receipts[*updatev1.RestartServerResponse]
}

// Register registers the UpdateService RPC handler and returns the /update command runner.
func Register(host *server.Server, cfg *config.Config, up *update.Updater) *Verbs {
	verbs := &Verbs{config: cfg, updater: up}
	answers := ledger{path: filepath.Join(cfg.Dir(), "updates", "requests.json")}
	host.Register(&service{config: cfg, updater: up, verbs: verbs, ledger: answers})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	updatev1connect.RegisterUpdateServiceHandler(services, s)
}

func (s *service) Status(context.Context, *updatev1.StatusRequest) (*updatev1.StatusResponse, error) {
	st := s.updater.Standing()
	response := &updatev1.StatusResponse{Build: build(st.Build), Install: installed(st), Channel: st.Channel, Chosen: st.Chosen,
		From: st.From, Route: st.Route, Refusal: st.Refusal, Going: st.Going, Owed: st.Owed, Failures: st.Failures,
		Interrupted: st.Interrupted, Checked: st.Checked, Keyed: install.Keyed(), Looking: st.Looking, Stale: st.Stale}
	if st.Offered {
		response.Offer = offer(st.Offer)
	}
	if st.Last != nil {
		response.Last = receipt(*st.Last)
	}
	return response, nil
}

func (s *service) Check(ctx context.Context, _ *updatev1.CheckRequest) (*updatev1.CheckResponse, error) {
	found, _ := s.updater.Check(ctx)
	return &updatev1.CheckResponse{Offer: offer(found)}, nil
}

func (s *service) Plan(ctx context.Context, request *updatev1.PlanRequest) (*updatev1.PlanResponse, error) {
	p, err := s.updater.Plan(ctx, options(ctx, request.GetOptions(), byClient))
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &updatev1.PlanResponse{Said: p.Said(), Refusal: p.Refusal, Moves: p.Moves, Back: p.Back, Version: p.Target.Version,
		Channel: p.Channel, Waits: p.Waits, Checked: p.Checked, Page: p.Target.Page, Ahead: int32(p.Ahead)}, nil
}

// confined refuses a request that changes the whole installation when the connection's ticket is profile-scoped or web-delegated.
func confined(ctx context.Context) error {
	if Confined(ctx) {
		return connect.NewError(connect.CodePermissionDenied, "This connection cannot modify the host installation. Connect directly as "+
			"this computer's account to update.")
	}
	return nil
}

func (s *service) Apply(ctx context.Context, request *updatev1.ApplyRequest, stream updatev1connect.UpdateServiceApplyServerStream) error {
	if err := confined(ctx); err != nil {
		return err
	}
	id := request.GetRequestId()
	if id == "" {
		return s.apply(ctx, request, stream.Send)
	}
	if len(id) > server.RequestIDMost {
		return connect.NewError(connect.CodeInvalidArgument, "A request ID is at most "+strconv.Itoa(server.RequestIDMost)+
			" bytes long. Send a shorter one.")
	}
	key := asker(ctx) + "\x00" + id
	// The server that took the settings folder over after the update restarted the one that ran it answers with the update's last event.
	if last, ok := kept[*updatev1.ApplyResponse](&s.ledger, key); ok {
		return stream.Send(last)
	}
	run, first := s.applying.hold(key)
	if !first {
		return run.follow(ctx, stream.Send)
	}
	// The update outlives the stream that started it, which gets its events while it stays open, and a stream sent again follows it.
	open := true
	err := s.apply(context.WithoutCancel(ctx), request, func(event *updatev1.ApplyResponse) error {
		run.add(event)
		if open && stream.Send(event) != nil {
			open = false
		}
		return nil
	})
	run.end(err)
	if err != nil {
		s.applying.drop(key, run)
		return err
	}
	if last := run.last(); last != nil {
		s.ledger.keep(key, last)
	}
	return nil
}

// apply runs the update request asks for under ctx, giving send each line and status as it happens and then the question or the final
// receipt, and returns how it ended or the error of send for a question or a receipt. An update stops and starts servers, so a client
// nothing proves the user started runs one only after /confirm, held here inside the work of a request ID, so a request sent again after
// the update ran gets its answer without a second /confirm.
func (s *service) apply(ctx context.Context, request *updatev1.ApplyRequest, send func(*updatev1.ApplyResponse) error) error {
	if err := server.Demand(ctx, server.CanLower, ""); err != nil {
		return err
	}
	tell := func(p update.Progress) {
		if p.Line != "" {
			send(&updatev1.ApplyResponse{Event: &updatev1.ApplyResponse_Line{Line: p.Line}})
		}
		if p.Status != "" {
			send(&updatev1.ApplyResponse{Event: &updatev1.ApplyResponse_Status{Status: p.Status}})
		}
	}
	done, err := s.updater.Apply(ctx, options(ctx, request.GetOptions(), byClient), tell)
	if question, asked := errors.AsType[*update.Question](err); asked {
		return send(&updatev1.ApplyResponse{Event: &updatev1.ApplyResponse_Question{Question: question.Text}})
	}
	if done != nil {
		if sendErr := send(&updatev1.ApplyResponse{Event: &updatev1.ApplyResponse_Receipt{Receipt: receipt(*done)}}); sendErr != nil {
			return sendErr
		}
	}
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return nil
}

func (s *service) Channel(ctx context.Context, request *updatev1.ChannelRequest) (*updatev1.ChannelResponse, error) {
	if err := confined(ctx); err != nil {
		return nil, err
	}
	if err := server.Demand(ctx, server.CanLower, ""); err != nil {
		return nil, err
	}
	said, err := s.updater.SetChannel(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &updatev1.ChannelResponse{Said: said}, nil
}

func (s *service) Channels(ctx context.Context, _ *updatev1.ChannelsRequest) (*updatev1.ChannelsResponse, error) {
	listed, problem := s.updater.Channels(ctx)
	current := s.updater.Standing().Channel
	response := &updatev1.ChannelsResponse{Problem: problem}
	for _, c := range listed {
		response.Channels = append(response.Channels, &updatev1.Channel{Name: c.Name, Title: c.Title, About: c.About, Into: c.Into,
			Current: c.Name == current})
	}
	return response, nil
}

func (s *service) History(context.Context, *updatev1.HistoryRequest) (*updatev1.HistoryResponse, error) {
	response := &updatev1.HistoryResponse{}
	for _, r := range s.updater.History() {
		response.Receipts = append(response.Receipts, receipt(r))
	}
	return response, nil
}

func (s *service) Receipt(_ context.Context, request *updatev1.ReceiptRequest) (*updatev1.ReceiptResponse, error) {
	r, ok := s.updater.Receipt(request.GetId())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "Update "+request.GetId()+" not found.")
	}
	return &updatev1.ReceiptResponse{Receipt: receipt(r)}, nil
}

func (s *service) Watch(ctx context.Context, request *updatev1.WatchRequest, stream updatev1connect.UpdateServiceWatchServerStream) error {
	// The stream follows the updater before it looks at what stands, so no event falls between the first message and the ones after it.
	events := s.updater.Follow(ctx)
	// The first message is what stands as the stream opens (Updater.Stands): the newer version the last check found, or for a mine stream
	// the notice of another process's update, and a "none" message when nothing stands. A client learns the state from opening the stream
	// alone, also when it opens it again after a break or on the server a move led to.
	if err := stream.Send(event(s.updater.Stands(request.GetMine()))); err != nil {
		return err
	}
	for e := range events {
		if request.GetMine() != (e.Kind == update.Heard) {
			continue
		}
		if err := stream.Send(event(e)); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) Settle(ctx context.Context, request *updatev1.SettleRequest) (*updatev1.SettleResponse, error) {
	if err := confined(ctx); err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return once(ctx, &s.ledger, &s.settled, asker(ctx), id, func() (*updatev1.SettleResponse, error) {
		// Finishing an update starts and stops servers, held as apply holds an update.
		if err := server.Demand(ctx, server.CanLower, ""); err != nil {
			return nil, err
		}
		response := &updatev1.SettleResponse{}
		said, err := s.updater.Recover()
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		response.Said = append(response.Said, said)
		left, err := s.updater.Settle(lasting(ctx, id))
		switch {
		case err != nil:
			response.Said = append(response.Said, err.Error())
		case len(left) == 0:
			response.Said = append(response.Said, "No pending post-update tasks remain.")
		}
		return response, nil
	})
}

func (s *service) Command(ctx context.Context, request *updatev1.CommandRequest) (*updatev1.CommandResponse, error) {
	id := request.GetRequestId()
	return once(ctx, &s.ledger, &s.commanded, asker(ctx), id, func() (*updatev1.CommandResponse, error) {
		said, err := s.verbs.Run(lasting(ctx, id), From{Profile: server.Window(ctx), By: byClient}, request.GetLine())
		// A refusal of the caller's standing (server.Demand) keeps its own code.
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			return nil, refused
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &updatev1.CommandResponse{Said: said}, nil
	})
}

// byClient is the trigger an update receipt records for a caller of UpdateService that names none.
const byClient = "client"

// options converts a proto Options message to update.Options, defaulting By to the given caller.
func options(ctx context.Context, o *updatev1.Options, by string) update.Options {
	if o.GetBy() != "" {
		by = o.GetBy()
	}
	return update.Options{Channel: o.GetChannel(), Branch: o.GetBranch(), Backup: o.GetBackup(), Yes: o.GetYes(), NoRestart: o.GetNoRestart(),
		SwitchBranch: o.GetSwitchBranch(), KeepStash: o.GetKeepStash(), Force: o.GetForce(), By: by, Profile: server.Window(ctx)}
}

func (s *service) Fleet(context.Context, *updatev1.FleetRequest) (*updatev1.FleetResponse, error) {
	members, disk, known := s.updater.Fleet()
	response := &updatev1.FleetResponse{}
	if known {
		response.Installed = build(disk)
	}
	for _, m := range members {
		response.Members = append(response.Members, member(m))
	}
	return response, nil
}

func (s *service) Restart(ctx context.Context, request *updatev1.RestartRequest) (*updatev1.RestartResponse, error) {
	if err := confined(ctx); err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return once(ctx, &s.ledger, &s.restarted, asker(ctx), id, func() (*updatev1.RestartResponse, error) {
		// Restarting servers is held as apply holds an update.
		if err := server.Demand(ctx, server.CanLower, ""); err != nil {
			return nil, err
		}
		said, err := s.updater.Restart(lasting(ctx, id), nil)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &updatev1.RestartResponse{Said: said}, nil
	})
}

func (s *service) RestartServer(ctx context.Context, request *updatev1.RestartServerRequest) (*updatev1.RestartServerResponse, error) {
	if err := confined(ctx); err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return once(ctx, &s.ledger, &s.rebooted, asker(ctx), id, func() (*updatev1.RestartServerResponse, error) {
		// Restarting this server, or calling off its restart, is held as apply holds an update.
		if err := server.Demand(ctx, server.CanLower, ""); err != nil {
			return nil, err
		}
		var said string
		var err error
		switch request.GetHow() {
		case updatev1.ServerRestart_SERVER_RESTART_CANCEL:
			said, err = s.updater.CancelRestart()
		default:
			said, err = s.updater.RestartServer(lasting(ctx, id), update.ServerRestart{By: "a client",
				Now: request.GetHow() == updatev1.ServerRestart_SERVER_RESTART_NOW})
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		response := &updatev1.RestartServerResponse{Said: said}
		if waiting, ok := s.updater.Waiting(); ok {
			response.Waiting, response.WaitsFor = true, waiting.For
		}
		return response, nil
	})
}

func member(m update.Member) *updatev1.Member {
	out := &updatev1.Member{Pid: int32(m.PID), Purpose: string(m.Purpose), Profile: m.Profile, Supervisor: m.Supervisor.Said(),
		Build: build(m.Build), State: m.State, Program: m.Program, Self: m.Self}
	if !m.Since.IsZero() {
		out.Since = timestamppb.New(m.Since)
	}
	return out
}

func build(b install.Build) *updatev1.Build {
	out := &updatev1.Build{Shown: b.Shown(), Version: b.Version, Commit: b.Commit, Modified: b.Modified, Os: b.OS,
		Arch: b.Arch, Go: b.Go, Epoch: int32(b.Epoch), Line: b.Line()}
	if !b.Time.IsZero() {
		out.Time = timestamppb.New(b.Time)
	}
	return out
}

func installed(st update.Standing) *updatev1.Install {
	return &updatev1.Install{Program: st.Install.Program, Method: string(st.Install.Method), Steward: st.Install.Steward,
		Checkout: st.Install.Checkout, Tree: st.Install.Tree, Id: st.ID}
}

func offer(o update.Offer) *updatev1.Offer {
	out := &updatev1.Offer{Failure: o.Failure, Channel: o.Channel, Version: o.Version, Tag: o.Tag, Commit: o.Target, Page: o.Page,
		Moves: o.Moves, Back: o.Back, Ahead: int32(o.Ahead), Waits: o.Waits, Updating: o.Updating, Said: o.Said(), Newer: o.Newer()}
	if !o.Checked.IsZero() {
		out.Checked = timestamppb.New(o.Checked)
	}
	if !o.Published.IsZero() {
		out.Published = timestamppb.New(o.Published)
	}
	return out
}

func receipt(r update.Receipt) *updatev1.Receipt {
	out := &updatev1.Receipt{Id: r.ID, By: r.By, Profile: r.Profile, Started: timestamppb.New(r.Started), Outcome: r.Outcome,
		Reason: r.Reason, Route: r.Route, Channel: r.Channel, From: build(r.From), Target: r.Target, Checked: r.Checked}
	if !r.Finished.IsZero() {
		out.Finished = timestamppb.New(r.Finished)
	}
	if !r.Completed.IsZero() {
		out.Completed = timestamppb.New(r.Completed)
	}
	if r.To != nil {
		out.To = build(*r.To)
	}
	if r.Backup != nil {
		out.BackupSnapshot, out.BackupArchive, out.BackupProblems = r.Backup.Snapshot, r.Backup.Archive, r.Backup.Problems
	}
	for _, step := range r.Steps {
		out.Steps = append(out.Steps, &updatev1.Step{Name: step.Name, Ok: step.OK, Detail: step.Detail, At: timestamppb.New(step.At)})
	}
	for _, f := range r.Followups {
		out.Followups = append(out.Followups, followup(f))
	}
	for _, f := range r.Actions {
		out.Actions = append(out.Actions, followup(f))
	}
	for _, p := range r.Processes {
		out.Processes = append(out.Processes, &updatev1.Process{Pid: int32(p.PID), Purpose: p.Purpose, Profile: p.Profile,
			Supervisor: p.Supervisor, Want: p.Want, Answer: p.Answer, Outcome: p.Outcome})
	}
	return out
}

func followup(f update.Followup) *updatev1.Followup {
	return &updatev1.Followup{Step: f.Step, Reason: f.Reason, Retry: f.Retry, At: timestamppb.New(f.At)}
}

func event(e update.Event) *updatev1.WatchResponse {
	out := &updatev1.WatchResponse{Kind: e.Kind, Text: e.Text, Version: e.Version, Update: e.Update}
	if !e.At.IsZero() {
		out.At = timestamppb.New(e.At)
	}
	if !e.Until.IsZero() {
		out.Until = timestamppb.New(e.Until)
	}
	return out
}
