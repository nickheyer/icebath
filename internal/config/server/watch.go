package server

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Watch streams the raw value of every requested key once, as the watch starts, then the keys whose values changed, via Config.Follow
// notifications.
func (s *service) Watch(ctx context.Context, request *configv1.WatchRequest, stream configv1connect.ConfigServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	// A key the request names twice is watched once, in the order the request first names it, so no message carries it twice.
	var keys []string
	for _, key := range request.GetKeys() {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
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
	// The first message carries every key's value as the watch reads it when it starts, so a client follows from that value on and
	// misses no change made while the stream opened.
	first := &configv1.WatchResponse{}
	for _, key := range keys {
		if value := held[key]; value != nil {
			first.Changes = append(first.Changes, value)
		}
	}
	if err := stream.Send(first); err != nil {
		return err
	}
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
