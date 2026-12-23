package transport

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
)

// shaped wraps a client to normalize request JSON schemas and repair malformed tool call arguments before sending.
type shaped struct {
	client provider.Client
}

func (s *shaped) Route() provider.Route {
	return s.client.Route()
}

func (s *shaped) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	return s.client.Stream(ctx, fitted(request, true), fn)
}

// Fitted returns a copy of request with tool/response schemas normalized via schema.FitTools/schema.Fitting
// and malformed tool call arguments repaired, or returns request unchanged if no edits are needed.
// A Format without a Schema is cleared.
func Fitted(request *provider.Request) *provider.Request {
	return fitted(request, false)
}

// fitted implements Fitted, logging repaired tool call arguments when warn is true.
func fitted(request *provider.Request, warn bool) *provider.Request {
	if request == nil {
		return nil
	}
	messages, repaired := repairedCalls(request.Messages, warn)
	tools, changed := schema.FitTools(request.Tools)
	if changed {
		log.Debug().Msg("Normalized unsupported values in tool schema before sending")
	}
	format := request.Format
	if format != nil {
		if format.Schema == nil {
			format, changed = nil, true
		} else if fitted, repaired := schema.Fitting(format.Schema); repaired {
			copied := *format
			copied.Schema = fitted
			format, changed = &copied, true
		}
	}
	if !changed && !repaired {
		return request
	}
	copied := *request
	copied.Tools, copied.Format, copied.Messages = tools, format, messages
	return &copied
}
