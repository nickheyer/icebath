package server

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	curatorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	curatorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/curator/v1/curatorv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum queued run events for slow streaming clients before dropping oldest events.
const backlog = 256

type service struct {
	config  *config.Config
	curator *Curator
	// The answers of the requests that carried a request ID, one set per RPC, so a request sent again gets the first answer
	halted   server.Receipts[*curatorv1.ChangeResponse]
	adopted  server.Receipts[*curatorv1.ChangeResponse]
	archived server.Receipts[*curatorv1.ChangeResponse]
	restored server.Receipts[*curatorv1.ChangeResponse]
	undone   server.Receipts[*curatorv1.ChangeResponse]
	pruned   server.Receipts[*curatorv1.PruneResponse]
	purged   server.Receipts[*curatorv1.PruneResponse]
	reverted server.Receipts[*curatorv1.ChangeResponse]
	rolled   server.Receipts[*curatorv1.ChangeResponse]
	taken    server.Receipts[*curatorv1.ChangeResponse]
	dropped  server.Receipts[*curatorv1.ChangeResponse]
	// mu guards runs and started: the runs Run requests with a request ID started, by profile and request ID, which a Run request sent
	// again with that ID follows, and their keys in the order they started, the oldest first
	mu      sync.Mutex
	runs    map[string]*tally
	started []string
}

// Register mounts the curator gRPC service and returns its Curator instance.
func Register(registry *server.Registry, cfg *config.Config, skillset *skills.Registry, runs *runner.Registry, stores *sessions.Registry,
	toolset *tools.Registry, providers *provider.Registry) *Curator {
	curator := &Curator{config: cfg, skills: skillset, runner: runs, sessions: stores, tools: toolset, providers: providers,
		going: map[string]*going{}}
	registry.Register(&service{config: cfg, curator: curator})
	return curator
}

func (s *service) Mount(services *connect.Server) {
	curatorv1connect.RegisterCuratorServiceHandler(services, s)
}

// Guards keeps to the user every procedure that changes a skill lock or can change a locked skill: an agent process never calls
// them, and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		curatorv1connect.CuratorServiceLockProcedure:            server.CanLock,
		curatorv1connect.CuratorServiceArchiveProcedure:         server.CanLock,
		curatorv1connect.CuratorServiceRestoreProcedure:         server.CanLock,
		curatorv1connect.CuratorServiceUndoProcedure:            server.CanLock,
		curatorv1connect.CuratorServicePruneProcedure:           server.CanLock,
		curatorv1connect.CuratorServicePurgeProcedure:           server.CanLock,
		curatorv1connect.CuratorServiceRevertProcedure:          server.CanLock,
		curatorv1connect.CuratorServiceRestoreSnapshotProcedure: server.CanLock,
		curatorv1connect.CuratorServiceRemoveSnapshotProcedure:  server.CanLock,
		curatorv1connect.CuratorServiceRunProcedure:             server.CanLock,
		curatorv1connect.CuratorServiceAdoptProcedure:           server.CanLock,
	}
}

// stamp converts at to a protobuf Timestamp, or nil if at is zero.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

func described(run Run) *curatorv1.Run {
	out := &curatorv1.Run{Id: run.ID, Started: stamp(run.Started), Ended: stamp(run.Ended), Preview: run.Preview, Stale: run.Stale,
		Revived: run.Revived, Archived: run.Archived, Deleted: run.Deleted, Created: run.Created, Changed: run.Changed, Words: run.Words,
		Failure: run.Failure, Undone: run.Undone, Summary: run.Summary(), Snapshot: run.Snapshot}
	for _, merge := range run.Merges {
		out.Merges = append(out.Merges, &curatorv1.Merge{From: merge.From, Into: merge.Into})
	}
	return out
}

// refused converts a curator error into a user-facing Connect error.
func refused(err error) error {
	if errors.Is(err, ErrNoRun) {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) State(ctx context.Context, request *curatorv1.StateRequest) (*curatorv1.StateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	paused, running, last, runs, history := s.curator.State(cfg)
	day := 24 * time.Hour
	response := &curatorv1.StateResponse{Enabled: cfg.GetBool(curatorconfig.Enabled), Paused: paused, Running: running, Runs: int64(runs),
		Consolidate: cfg.GetBool(curatorconfig.Consolidate), ArchiveAfter: int32(cfg.GetDuration(curatorconfig.ArchiveAfter) / day),
		ArchiveTtl: int32(cfg.GetDuration(curatorconfig.ArchiveTTL) / day), Logged: cfg.GetBool(skillsconfig.Ledger)}
	if !last.IsZero() {
		response.LastRun = timestamppb.New(last)
	}
	if next := s.curator.Next(cfg); !next.IsZero() {
		response.NextRun = timestamppb.New(next)
	}
	for _, run := range history {
		response.History = append(response.History, described(run))
	}
	found, err := s.curator.Skills(ctx, cfg)
	if err != nil {
		return nil, err
	}
	for _, skill := range found {
		response.Skills = append(response.Skills, &curatorv1.Skill{Name: skill.Name, Description: skill.Description, State: skill.State,
			Uses: skill.Uses, Views: skill.Views, Patches: skill.Patches, LastActive: stamp(skill.LastActive), Pinned: skill.Pinned,
			Locked: skill.Locked, Provenance: skill.Provenance, Eligible: skill.Eligible, Tended: skill.Tended, Needed: skill.Needed})
	}
	hold := s.curator.skills.Scope(cfg, "").LockHold()
	response.LockHold = &curatorv1.LockHold{Enforced: hold.Enforced, Text: hold.Text, Limits: hold.Limits, Why: hold.Why}
	return response, nil
}

// Run starts a curator run in the background and streams its progress events until it ends or the client goes away. The run goes on
// when the stream breaks, and a Run request sent again with the same request ID follows that run from its first event instead of starting
// another. A run whose stream is gone when it ends is told to the profile's user.
func (s *service) Run(ctx context.Context, request *curatorv1.RunRequest, out curatorv1connect.CuratorServiceRunServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	t, first, err := s.following(cfg.Profile(), request.GetRequestId())
	if err != nil {
		return err
	}
	// The stream counts as listening from before the run starts, so a run that ends at once is told on the stream and not to the user.
	leave := t.join()
	defer leave()
	if first {
		if err := s.curator.Begin(cfg, request.GetPreview(), t.add, t.end); err != nil {
			t.refuse(err)
			s.forget(cfg.Profile(), request.GetRequestId(), t)
			return refused(err)
		}
	}
	return listen(ctx, t, out)
}

// following returns the tally a Run request streams, and whether the request is the first with its request ID, which starts the run. A
// request with no request ID gets a tally of its own, and one with an ID longer than server.RequestIDMost is refused.
func (s *service) following(profile, id string) (*tally, bool, error) {
	if id == "" {
		return newTally(), true, nil
	}
	if len(id) > server.RequestIDMost {
		return nil, false, connect.NewError(connect.CodeInvalidArgument, "A request ID is at most "+strconv.Itoa(server.RequestIDMost)+
			" bytes long. Send a shorter one.")
	}
	key := profile + "\x00" + id
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.runs[key]; t != nil {
		return t, false, nil
	}
	if s.runs == nil {
		s.runs = map[string]*tally{}
	}
	t := newTally()
	s.runs[key] = t
	s.started = append(s.started, key)
	if over := len(s.started) - server.ReceiptsKept; over > 0 {
		for _, old := range s.started[:over] {
			delete(s.runs, old)
		}
		s.started = slices.Delete(s.started, 0, over)
	}
	return t, true, nil
}

// forget drops the tally of a run that could not start, so a Run request sent again with its request ID tries to start it again.
func (s *service) forget(profile, id string, t *tally) {
	if id == "" {
		return
	}
	key := profile + "\x00" + id
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[key] != t {
		return
	}
	delete(s.runs, key)
	if at := slices.Index(s.started, key); at >= 0 {
		s.started = slices.Delete(s.started, at, at+1)
	}
}

// listen sends t to out from the run's first event kept until the run ends, with the run's summary last, or until ctx ends.
func listen(ctx context.Context, t *tally, out curatorv1connect.CuratorServiceRunServerStream) error {
	send := func(event Event) error {
		if event.Status != "" {
			return out.Send(&curatorv1.RunEvent{Kind: &curatorv1.RunEvent_Status{Status: event.Status}})
		}
		return out.Send(&curatorv1.RunEvent{Kind: &curatorv1.RunEvent_Line{Line: &curatorv1.Line{Text: event.Line, Tone: event.Tone}}})
	}
	at := 0
	for {
		events, next, ended, moved := t.since(at)
		for _, event := range events {
			if err := send(event); err != nil {
				return err
			}
		}
		at = next
		if ended {
			run, unsaved, refusal := t.outcome()
			if refusal != nil {
				return refused(refusal)
			}
			if unsaved != nil {
				problem := Event{Line: "Failed to save run in Runs. " + strs.Sentence(unsaved.Error()), Tone: curatorv1.Tone_TONE_WARN}
				if err := send(problem); err != nil {
					return err
				}
			}
			return out.Send(&curatorv1.RunEvent{Kind: &curatorv1.RunEvent_Done{Done: described(run)}})
		}
		select {
		case <-moved:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// tally is what one curator run tells the streams that follow it: its events in order, the newest backlog of them kept, and once it
// ended, the run and why saving it failed, or why it could not start. A stream that joins late reads it from the first event kept.
type tally struct {
	mu sync.Mutex
	// events are the kept events, the first of them being the run's event number first
	events []Event
	first  int
	ended  bool
	run    Run
	// unsaved is why saving the run in the history failed, and refusal why the run could not start
	unsaved, refusal error
	// listening counts the streams that follow the run now
	listening int
	// moved is closed, and replaced, each time an event is kept or the run ends
	moved chan struct{}
}

func newTally() *tally {
	return &tally{moved: make(chan struct{})}
}

// join counts a stream as following the run until the returned func runs.
func (t *tally) join() func() {
	t.mu.Lock()
	t.listening++
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		t.listening--
		t.mu.Unlock()
	}
}

// add keeps an event of the run, dropping the oldest past backlog, and wakes the streams.
func (t *tally) add(event Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, event)
	if over := len(t.events) - backlog; over > 0 {
		t.events, t.first = slices.Clone(t.events[over:]), t.first+over
	}
	t.wake()
}

// end keeps how the run ended, wakes the streams, and reports whether a stream follows it to hear it, so a run nobody hears is told to
// the profile's user.
func (t *tally) end(run Run, unsaved error) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.run, t.unsaved, t.ended = run, unsaved, true
	t.wake()
	return t.listening > 0
}

// refuse keeps why the run could not start and wakes the streams.
func (t *tally) refuse(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refusal, t.ended = err, true
	t.wake()
}

// wake tells the streams that the tally moved. The caller holds mu.
func (t *tally) wake() {
	close(t.moved)
	t.moved = make(chan struct{})
}

// since returns the kept events from the run's event number at on, the number of the event after them, whether the run ended, and a
// channel closed once the tally moves again.
func (t *tally) since(at int) ([]Event, int, bool, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	at = max(at, t.first)
	return slices.Clone(t.events[at-t.first:]), t.first + len(t.events), t.ended, t.moved
}

// outcome returns the run as it ended, why saving it failed, and why it could not start.
func (t *tally) outcome() (Run, error, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.run, t.unsaved, t.refusal
}

func (s *service) Stop(ctx context.Context, request *curatorv1.StopRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.halted.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*curatorv1.ChangeResponse, error) {
		message, err := s.curator.Halt(cfg)
		if err != nil {
			return nil, refused(err)
		}
		return &curatorv1.ChangeResponse{Message: message}, nil
	})
}

func (s *service) Pause(ctx context.Context, request *curatorv1.PauseRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.curator.Pause(cfg, request.GetPaused()); err != nil {
		return nil, refused(err)
	}
	if request.GetPaused() {
		return &curatorv1.ChangeResponse{Message: "The curator is paused until resumed."}, nil
	}
	return &curatorv1.ChangeResponse{Message: "Automatic curator runs are enabled again."}, nil
}

// skill runs a single-skill action for the requested profile.
func (s *service) skill(ctx context.Context, profile string, change func(cfg *config.Config) (string, error)) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, err
	}
	message, err := change(cfg)
	if err != nil {
		return nil, refused(err)
	}
	return &curatorv1.ChangeResponse{Message: message}, nil
}

func (s *service) Pin(ctx context.Context, request *curatorv1.PinRequest) (*curatorv1.ChangeResponse, error) {
	return s.skill(ctx, request.GetProfile(), func(cfg *config.Config) (string, error) {
		return s.curator.Pin(ctx, cfg, request.GetName(), request.GetPinned())
	})
}

func (s *service) Lock(ctx context.Context, request *curatorv1.LockRequest) (*curatorv1.ChangeResponse, error) {
	return s.skill(ctx, request.GetProfile(), func(cfg *config.Config) (string, error) {
		return s.curator.Lock(ctx, cfg, request.GetName(), request.GetLocked())
	})
}

// once runs a single-skill action for the requested profile as skill does, and answers a request sent again with its request ID id as
// the first one was answered without running the action again. named is what the action acts on.
func (s *service) once(ctx context.Context, receipts *server.Receipts[*curatorv1.ChangeResponse], profile, named, id string,
	change func(ctx context.Context, cfg *config.Config) (string, error)) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, err
	}
	return receipts.Once(ctx, cfg.Profile()+"\x00"+named, id, func() (*curatorv1.ChangeResponse, error) {
		// The action goes on when its caller goes away, so the same request sent again reads its answer.
		message, err := change(context.WithoutCancel(ctx), cfg)
		if err != nil {
			return nil, refused(err)
		}
		return &curatorv1.ChangeResponse{Message: message}, nil
	})
}

func (s *service) Adopt(ctx context.Context, request *curatorv1.SkillRequest) (*curatorv1.ChangeResponse, error) {
	return s.once(ctx, &s.adopted, request.GetProfile(), request.GetName(), request.GetRequestId(),
		func(ctx context.Context, cfg *config.Config) (string, error) {
			return s.curator.Adopt(ctx, cfg, request.GetName())
		})
}

func (s *service) Archive(ctx context.Context, request *curatorv1.SkillRequest) (*curatorv1.ChangeResponse, error) {
	return s.once(ctx, &s.archived, request.GetProfile(), request.GetName(), request.GetRequestId(),
		func(ctx context.Context, cfg *config.Config) (string, error) {
			return s.curator.Archive(ctx, cfg, request.GetName())
		})
}

func (s *service) Restore(ctx context.Context, request *curatorv1.SkillRequest) (*curatorv1.ChangeResponse, error) {
	return s.once(ctx, &s.restored, request.GetProfile(), request.GetName(), request.GetRequestId(),
		func(ctx context.Context, cfg *config.Config) (string, error) {
			return s.curator.Restore(ctx, cfg, request.GetName())
		})
}

func (s *service) Undo(ctx context.Context, request *curatorv1.UndoRequest) (*curatorv1.ChangeResponse, error) {
	return s.once(ctx, &s.undone, request.GetProfile(), request.GetId(), request.GetRequestId(),
		func(ctx context.Context, cfg *config.Config) (string, error) {
			return s.curator.Undo(ctx, cfg, request.GetId())
		})
}

func (s *service) Prune(ctx context.Context, request *curatorv1.PruneRequest) (*curatorv1.PruneResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.pruned.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*curatorv1.PruneResponse, error) {
		names, message, err := s.curator.Prune(context.WithoutCancel(ctx), cfg, int(request.GetDays()), request.GetDryRun())
		if err != nil {
			return nil, refused(err)
		}
		return &curatorv1.PruneResponse{Names: names, Message: message}, nil
	})
}

func (s *service) Purge(ctx context.Context, request *curatorv1.PruneRequest) (*curatorv1.PruneResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.purged.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*curatorv1.PruneResponse, error) {
		names, message, err := s.curator.Purge(context.WithoutCancel(ctx), cfg, int(request.GetDays()), request.GetDryRun())
		if err != nil {
			return nil, refused(err)
		}
		return &curatorv1.PruneResponse{Names: names, Message: message}, nil
	})
}

func (s *service) Changes(ctx context.Context, request *curatorv1.ChangesRequest) (*curatorv1.ChangesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	entries, err := s.curator.Changes(cfg, request.GetSkill(), int(request.GetLimit()))
	if err != nil {
		return nil, err
	}
	response := &curatorv1.ChangesResponse{}
	for _, entry := range entries {
		change := &curatorv1.Change{Id: entry.ID, Actor: entry.Actor, Action: entry.Action, Skill: entry.Skill, Before: int32(len(entry.Before)),
			After: int32(len(entry.After))}
		if at, err := time.Parse(time.RFC3339Nano, entry.TS); err == nil {
			change.When = timestamppb.New(at)
		}
		if into, ok := entry.Evidence["absorbed_into"].(string); ok {
			change.Into = into
		}
		response.Changes = append(response.Changes, change)
	}
	return response, nil
}

func (s *service) Revert(ctx context.Context, request *curatorv1.RevertRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.reverted.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*curatorv1.ChangeResponse, error) {
		said, err := s.curator.Revert(context.WithoutCancel(ctx), cfg, request.GetId())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "Failed to revert change. "+err.Error())
		}
		return &curatorv1.ChangeResponse{Message: said}, nil
	})
}
