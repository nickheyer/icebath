package server

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
)

// skinsPoll is how often WatchSkins rereads the styles folder while the filesystem cannot report changes reliably.
const skinsPoll = time.Second

// WatchSkins sends the profile's skin files at the start and again whenever their content tag changes.
func (s *service) WatchSkins(ctx context.Context, request *appv1.WatchSkinsRequest, stream appv1connect.AppServiceWatchSkinsServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	folder := stylesDir(cfg)
	// Watching the profile folder as well notices the styles folder being created after the stream starts.
	watch := fsx.NewWatch(folder, cfg.ProfileDir(cfg.Profile()))
	defer watch.Close()
	// The first round answers unless the client already holds this exact set; later rounds answer only a change.
	held, first := request.GetEtag(), true
	for {
		skins := skinsOf(cfg)
		tag := etag(skins)
		if tag != held || first && held == "" {
			if err := stream.Send(&appv1.SkinsResponse{Skins: skins, Etag: tag}); err != nil {
				return err
			}
		}
		held, first = tag, false
		var tick <-chan time.Time
		var timer *time.Timer
		if !watch.Trusted() {
			timer = time.NewTimer(skinsPoll)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}
