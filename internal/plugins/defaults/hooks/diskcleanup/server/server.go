package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	diskcleanupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1/diskcleanupv1connect"
)

// look is how often Watch reads the plan again while the operating system does not report changes to the files it watches.
const look = 5 * time.Second

type service struct {
	config  *config.Config
	cleanup *cleanup.Cleanup
	verbs   *Verbs
	// Answers of the requests that carried a request ID
	runs     server.Receipts[*diskcleanupv1.RunResponse]
	tracks   server.Receipts[*diskcleanupv1.TrackResponse]
	forgets  server.Receipts[*diskcleanupv1.ForgetResponse]
	deletes  server.Receipts[*diskcleanupv1.RunResponse]
	commands server.Receipts[*diskcleanupv1.CommandResponse]
}

// Register mounts the Connect DiskCleanupService and returns the shared slash command handler.
func Register(registry *server.Registry, cfg *config.Config, c *cleanup.Cleanup) *Verbs {
	verbs := &Verbs{config: cfg, cleanup: c}
	registry.Register(&service{config: cfg, cleanup: c, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	diskcleanupv1connect.RegisterDiskCleanupServiceHandler(services, s)
}

// code returns the Connect code an RPC answers with for an error from Verbs.
func code(err error) connect.Code {
	if _, ok := errors.AsType[invalid](err); ok {
		return connect.CodeInvalidArgument
	}
	return connect.CodeFailedPrecondition
}

// ran converts an internal cleanup.Run into its protobuf representation, with the sentence about it naming log.
func ran(run cleanup.Run, log string) *diskcleanupv1.Run {
	return &diskcleanupv1.Run{At: timestamppb.New(run.At), Why: run.Why, Deleted: int32(run.Deleted), Folders: int32(run.Folders), Freed: run.Freed,
		Kept: run.Kept, Errors: run.Errors, Said: summary(run, log)}
}

func (s *service) Status(ctx context.Context, request *diskcleanupv1.StatusRequest) (*diskcleanupv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	status, _, err := s.status(ctx, cfg)
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return status, nil
}

// status builds the status of cfg's profile, and returns with it the next moment the status changes with nothing else happening, zero
// when nothing waits.
func (s *service) status(ctx context.Context, cfg *config.Config) (*diskcleanupv1.StatusResponse, time.Time, error) {
	standing, err := s.verbs.Standing(ctx, cfg)
	if err != nil {
		return nil, time.Time{}, err
	}
	log := cleanup.LogPath(cfg)
	response := &diskcleanupv1.StatusResponse{Enabled: cfg.GetBool(diskcleanupconfig.Enabled), Freed: standing.Freed,
		Deleted: int32(standing.Deleted), DueNow: standing.DueNow, Size: standing.Total, AutoCount: int32(standing.AutoCount),
		AutoSize: standing.AutoSize, AskCount: int32(standing.AskCount), AskSize: standing.AskSize, Running: standing.Running,
		Said: standing.Said, Question: standing.Question, Record: cleanup.Path(cfg), Log: log}
	for _, t := range standing.Categories {
		response.Categories = append(response.Categories, &diskcleanupv1.Total{Category: t.Category, Count: int32(t.Count), Size: t.Size})
	}
	for _, item := range standing.Items {
		response.Items = append(response.Items, &diskcleanupv1.Item{Path: item.Path, Category: item.Category, Size: item.Size, Dir: item.Dir,
			Days: int32(item.Days), Due: item.Due, Why: item.Why, By: item.By, Shown: shown(item.Path), Heading: headings()[item.Due],
			Deletable: cleanup.Deletable(item.Due), Question: question(item), Note: note(item), About: about(item),
			Tracked: timestamppb.New(item.At), Session: item.Session})
	}
	if standing.Last != nil {
		response.Last = ran(*standing.Last, log)
	}
	if !standing.Next.IsZero() {
		response.Next = timestamppb.New(standing.Next)
	}
	return response, standing.Wake, nil
}

// Watch sends the status of the profile at once and again whenever it differs: its tracking record is written, a run starts or ends,
// one of its settings changes, a tracked path or the record changes on disk, or a tracked path grows a day older. It ends when the client
// closes the stream.
func (s *service) Watch(ctx context.Context, request *diskcleanupv1.StatusRequest, out diskcleanupv1connect.DiskCleanupServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	name := cfg.Profile()
	changes := make(chan struct{}, 1)
	tell := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	mine := func(profile string) {
		if profile == "" || profile == name {
			tell()
		}
	}
	defer s.cleanup.Listen(mine)()
	defer cfg.Fresh(mine)()
	defer cfg.Follow(tell)()
	files := fsx.NewWatch()
	defer files.Close()
	var last *diskcleanupv1.StatusResponse
	for {
		status, wake, err := s.status(ctx, cfg)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return server.Refuse(connect.CodeFailedPrecondition, err)
		}
		if !proto.Equal(status, last) {
			if err := out.Send(status); err != nil {
				return err
			}
			last = status
		}
		// The record and every tracked path still on disk are watched, so a change made outside icebath is seen at once.
		paths := []string{cleanup.Path(cfg)}
		for _, item := range status.GetItems() {
			if item.GetDue() != cleanup.Gone {
				paths = append(paths, item.GetPath())
			}
		}
		files.Set(paths...)
		var wait time.Duration
		if !wake.IsZero() {
			wait = max(time.Until(wake), time.Millisecond)
		}
		if !files.Trusted() && (wait == 0 || wait > look) {
			wait = look
		}
		var timer *time.Timer
		var due <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changes:
		case <-files.Changed():
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

func (s *service) Run(ctx context.Context, request *diskcleanupv1.RunRequest) (*diskcleanupv1.RunResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.runs.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*diskcleanupv1.RunResponse, error) {
		run, said, err := s.verbs.Sweep(ctx, cfg)
		if err != nil {
			return nil, server.Refuse(code(err), err)
		}
		return &diskcleanupv1.RunResponse{Run: ran(run, cleanup.LogPath(cfg)), Said: said}, nil
	})
}

func (s *service) Track(ctx context.Context, request *diskcleanupv1.TrackRequest) (*diskcleanupv1.TrackResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetCwd() + "\x00" + request.GetPath()
	return s.tracks.Once(ctx, scope, request.GetRequestId(), func() (*diskcleanupv1.TrackResponse, error) {
		tracked, said, err := s.verbs.Track(ctx, cfg, request.GetPath(), request.GetCategory(), request.GetCwd())
		if err != nil {
			return nil, server.Refuse(code(err), err)
		}
		return &diskcleanupv1.TrackResponse{Tracked: tracked.Fresh, Category: tracked.Entry.Category, Said: said, Why: tracked.Why,
			Already: !tracked.Fresh && tracked.Entry.Path != ""}, nil
	})
}

func (s *service) Forget(ctx context.Context, request *diskcleanupv1.ForgetRequest) (*diskcleanupv1.ForgetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetCwd() + "\x00" + request.GetPath()
	return s.forgets.Once(ctx, scope, request.GetRequestId(), func() (*diskcleanupv1.ForgetResponse, error) {
		removed, said, err := s.verbs.Forget(ctx, cfg, request.GetPath(), request.GetCwd())
		if err != nil {
			return nil, server.Refuse(code(err), err)
		}
		return &diskcleanupv1.ForgetResponse{Removed: int32(removed), Said: said}, nil
	})
}

func (s *service) Delete(ctx context.Context, request *diskcleanupv1.DeleteRequest) (*diskcleanupv1.RunResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetCwd() + "\x00" + request.GetPath()
	return s.deletes.Once(ctx, scope, request.GetRequestId(), func() (*diskcleanupv1.RunResponse, error) {
		run, said, err := s.verbs.Delete(ctx, cfg, request.GetPath(), request.GetCwd())
		if err != nil {
			return nil, server.Refuse(code(err), err)
		}
		return &diskcleanupv1.RunResponse{Run: ran(run, cleanup.LogPath(cfg)), Said: said}, nil
	})
}

// Command executes the words after /disk-cleanup for the selected profile.
func (s *service) Command(ctx context.Context, request *diskcleanupv1.CommandRequest) (*diskcleanupv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.commands.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*diskcleanupv1.CommandResponse, error) {
		said, err := slash.Answered(s.verbs.Run(ctx, From{Profile: cfg.Profile(), Cwd: request.GetCwd()}, request.GetLine()))
		if err != nil {
			return nil, server.Refuse(code(err), err)
		}
		return &diskcleanupv1.CommandResponse{Said: said}, nil
	})
}
