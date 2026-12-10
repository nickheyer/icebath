package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/server"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Watch streams raw value changes for the requested keys via Config.Follow notifications.
func (s *service) Watch(ctx context.Context, request *configv1.WatchRequest, stream configv1connect.ConfigServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	keys := request.GetKeys()
	read := func() map[string]*configv1.ValueChange {
		out := map[string]*configv1.ValueChange{}
		for _, key := range keys {
			answer, err := s.Value(ctx, &configv1.ValueRequest{Key: key, Profile: cfg.Profile(), Raw: true})
			if err != nil {
				continue
			}
			out[key] = &configv1.ValueChange{Key: key, Found: answer.GetFound(), Json: answer.GetJson()}
		}
		return out
	}
	changed := make(chan struct{}, 1)
	stop := cfg.Follow(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer stop()
	held := read()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
		fresh := read()
		var changes []*configv1.ValueChange
		for _, key := range keys {
			was, is := held[key], fresh[key]
			if is == nil || was != nil && was.GetFound() == is.GetFound() && was.GetJson() == is.GetJson() {
				continue
			}
			changes = append(changes, is)
		}
		held = fresh
		if len(changes) == 0 {
			continue
		}
		if err := stream.Send(&configv1.WatchResponse{Changes: changes}); err != nil {
			return err
		}
	}
}
