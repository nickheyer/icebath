package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/app/tips"
	"github.com/nickheyer/icebath/v2/internal/server"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Tips returns the startup tips the caller's client can act on and the example prompts of an empty message box, in the caller's
// language.
func (s *service) Tips(ctx context.Context, request *appv1.TipsRequest) (*appv1.TipsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return nil, err
	}
	spoken := lang.Of(ctx)
	response := &appv1.TipsResponse{}
	for _, tip := range tips.For(&s.slash.Registry, cfg, s.host.Caller(ctx, request.GetSurface())) {
		response.Tips = append(response.Tips, spoken.Copy(tip.Key, tip.Text))
	}
	for _, tip := range tips.Placeholders() {
		response.Placeholders = append(response.Placeholders, spoken.Copy(tip.Key, tip.Text))
	}
	return response, nil
}
