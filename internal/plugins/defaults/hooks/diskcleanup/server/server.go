package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	diskcleanupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1/diskcleanupv1connect"
)

type service struct {
	config  *config.Config
	cleanup *cleanup.Cleanup
	verbs   *Verbs
}

// Mounts the disk cleanup service and gives the words of /disk-cleanup, which the slash commands run too
func Register(registry *server.Registry, cfg *config.Config, c *cleanup.Cleanup) *Verbs {
	verbs := &Verbs{config: cfg, cleanup: c}
	registry.Register(&service{config: cfg, cleanup: c, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	diskcleanupv1connect.RegisterDiskCleanupServiceHandler(services, s)
}

// A run as the service tells of it
func ran(run cleanup.Run) *diskcleanupv1.Run {
	return &diskcleanupv1.Run{At: timestamppb.New(run.At), Why: run.Why, Deleted: int32(run.Deleted), Folders: int32(run.Folders), Freed: run.Freed,
		Kept: run.Kept, Errors: run.Errors}
}

func (s *service) Status(ctx context.Context, request *diskcleanupv1.StatusRequest) (*diskcleanupv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	status, err := s.cleanup.Status(cfg)
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	plan, err := s.cleanup.Plan(ctx, cfg)
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	response := &diskcleanupv1.StatusResponse{Enabled: cfg.GetBool(diskcleanupconfig.Enabled), Freed: status.Freed, Deleted: int32(status.Deleted)}
	for _, t := range status.Categories {
		response.Categories = append(response.Categories, &diskcleanupv1.Total{Category: t.Category, Count: int32(t.Count), Size: t.Size})
	}
	for _, item := range plan.Items {
		response.Items = append(response.Items, &diskcleanupv1.Item{Path: item.Path, Category: item.Category, Size: item.Size, Dir: item.Dir,
			Days: int32(item.Days), Due: item.Due, Why: item.Why, By: item.By})
	}
	if status.Last != nil {
		response.Last = ran(*status.Last)
	}
	if !status.Next.IsZero() {
		response.Next = timestamppb.New(status.Next)
	}
	return response, nil
}

func (s *service) Run(ctx context.Context, request *diskcleanupv1.RunRequest) (*diskcleanupv1.RunResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	run, err := s.cleanup.Run(ctx, cfg, cleanup.ByPerson)
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &diskcleanupv1.RunResponse{Run: ran(run)}, nil
}

func (s *service) Track(ctx context.Context, request *diskcleanupv1.TrackRequest) (*diskcleanupv1.TrackResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	entry, fresh, err := s.cleanup.Track(ctx, cfg, request.GetPath(), request.GetCategory(), "manual", "", "")
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &diskcleanupv1.TrackResponse{Tracked: fresh, Category: entry.Category}, nil
}

func (s *service) Forget(ctx context.Context, request *diskcleanupv1.ForgetRequest) (*diskcleanupv1.ForgetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	removed, err := s.cleanup.Forget(ctx, cfg, request.GetPath())
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &diskcleanupv1.ForgetResponse{Removed: int32(removed)}, nil
}

func (s *service) Delete(ctx context.Context, request *diskcleanupv1.DeleteRequest) (*diskcleanupv1.RunResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	run, err := s.cleanup.Delete(ctx, cfg, request.GetPath())
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &diskcleanupv1.RunResponse{Run: ran(run)}, nil
}

// Runs words of /disk-cleanup typed on the screen, by the person at the window, who may run every verb
func (s *service) Command(ctx context.Context, request *diskcleanupv1.CommandRequest) (*diskcleanupv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := slash.Answered(s.verbs.Run(ctx, From{Profile: cfg.Profile()}, request.GetLine()))
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &diskcleanupv1.CommandResponse{Said: said}, nil
}
