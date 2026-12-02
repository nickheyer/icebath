package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1/curatorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Events of a run a client that reads slowly may fall behind by before the oldest are dropped
const backlog = 256

type service struct {
	config  *config.Config
	curator *Curator
}

// Mounts the service of the curator, answering the curator it serves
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

// Time of the stamp, none for the zero time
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

// Refusal of a change the curator could not make, its words as a person reads them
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
		response.LastRun, response.NextRun = timestamppb.New(last), timestamppb.New(last.Add(cfg.GetDuration(curatorconfig.Every)))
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
	return response, nil
}

// Starts a run in the background and tells each step of it while the client listens; a client that goes away leaves the run going on to
// its end
func (s *service) Run(ctx context.Context, request *curatorv1.RunRequest, out curatorv1connect.CuratorServiceRunServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	events := make(chan Event, backlog)
	type outcome struct {
		run Run
		err error
	}
	finished := make(chan outcome, 1)
	emit := func(event Event) {
		select {
		case events <- event:
		default:
		}
	}
	// Whether the client went away: the end of a run it left is told to the person on the profile, as that of a run nobody watched
	var listening sync.Mutex
	gone := false
	heard := func(run Run, err error) bool {
		listening.Lock()
		defer listening.Unlock()
		if gone {
			return false
		}
		finished <- outcome{run, err}
		return true
	}
	if err := s.curator.Begin(cfg, request.GetPreview(), emit, heard); err != nil {
		return refused(err)
	}
	defer func() {
		listening.Lock()
		gone = true
		listening.Unlock()
	}()
	send := func(event Event) error {
		if event.Status != "" {
			return out.Send(&curatorv1.RunEvent{Kind: &curatorv1.RunEvent_Status{Status: event.Status}})
		}
		return out.Send(&curatorv1.RunEvent{Kind: &curatorv1.RunEvent_Line{Line: &curatorv1.Line{Text: event.Line, Tone: event.Tone}}})
	}
	for {
		select {
		case event := <-events:
			if err := send(event); err != nil {
				return err
			}
		case done := <-finished:
			// Every step was told before the run ended, so what is left of them goes ahead of its end
			for len(events) > 0 {
				if err := send(<-events); err != nil {
					return err
				}
			}
			if done.err != nil {
				problem := Event{Line: "The run could not be kept in Runs. " + strs.Sentence(done.err.Error()), Tone: curatorv1.Tone_TONE_WARN}
				if err := send(problem); err != nil {
					return err
				}
			}
			return out.Send(&curatorv1.RunEvent{Kind: &curatorv1.RunEvent_Done{Done: described(done.run)}})
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *service) Stop(ctx context.Context, request *curatorv1.StopRequest) (*curatorv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	message, err := s.curator.Halt(cfg)
	if err != nil {
		return nil, refused(err)
	}
	return &curatorv1.ChangeResponse{Message: message}, nil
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
		return &curatorv1.ChangeResponse{Message: "The curator waits until you resume it."}, nil
	}
	return &curatorv1.ChangeResponse{Message: "The curator runs on its own again."}, nil
}

// Changes one skill of the profile the request names, answering what became of it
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

func (s *service) Adopt(ctx context.Context, request *curatorv1.SkillRequest) (*curatorv1.ChangeResponse, error) {
	return s.skill(ctx, request.GetProfile(), func(cfg *config.Config) (string, error) {
		return s.curator.Adopt(ctx, cfg, request.GetName())
	})
}

func (s *service) Archive(ctx context.Context, request *curatorv1.SkillRequest) (*curatorv1.ChangeResponse, error) {
	return s.skill(ctx, request.GetProfile(), func(cfg *config.Config) (string, error) {
		return s.curator.Archive(ctx, cfg, request.GetName())
	})
}

func (s *service) Restore(ctx context.Context, request *curatorv1.SkillRequest) (*curatorv1.ChangeResponse, error) {
	return s.skill(ctx, request.GetProfile(), func(cfg *config.Config) (string, error) {
		return s.curator.Restore(ctx, cfg, request.GetName())
	})
}

func (s *service) Undo(ctx context.Context, request *curatorv1.UndoRequest) (*curatorv1.ChangeResponse, error) {
	return s.skill(ctx, request.GetProfile(), func(cfg *config.Config) (string, error) {
		return s.curator.Undo(ctx, cfg, request.GetId())
	})
}

func (s *service) Prune(ctx context.Context, request *curatorv1.PruneRequest) (*curatorv1.PruneResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	names, message, err := s.curator.Prune(ctx, cfg, int(request.GetDays()), request.GetDryRun())
	if err != nil {
		return nil, refused(err)
	}
	return &curatorv1.PruneResponse{Names: names, Message: message}, nil
}

func (s *service) Purge(ctx context.Context, request *curatorv1.PruneRequest) (*curatorv1.PruneResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	names, message, err := s.curator.Purge(ctx, cfg, int(request.GetDays()), request.GetDryRun())
	if err != nil {
		return nil, refused(err)
	}
	return &curatorv1.PruneResponse{Names: names, Message: message}, nil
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
	if err := s.curator.Revert(ctx, cfg, request.GetId()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The change could not be taken back. "+err.Error())
	}
	return &curatorv1.ChangeResponse{Message: "The change is taken back. What was there is kept as a change of its own, so this can be taken back too."}, nil
}
