package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/app/tips"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Tips returns the tips catalog, only the tips that hold outside the terminal window when the request asks for chat tips, and the
// empty message box examples, translated into the caller's language where a language pack holds them.
func (s *service) Tips(ctx context.Context, request *appv1.TipsRequest) (*appv1.TipsResponse, error) {
	spoken := lang.Of(ctx)
	listed := tips.All()
	if request.GetChat() {
		listed = tips.Chat()
	}
	response := &appv1.TipsResponse{}
	for _, tip := range listed {
		response.Tips = append(response.Tips, spoken.Copy(tip.Key, tip.Text))
	}
	for _, tip := range tips.Placeholders() {
		response.Placeholders = append(response.Placeholders, spoken.Copy(tip.Key, tip.Text))
	}
	return response, nil
}
