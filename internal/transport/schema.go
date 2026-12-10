package transport

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
)

// Client whose requests reach its wire with every JSON schema in them in a form every provider takes, as the tools host's schema rules fit
// them
type shaped struct {
	client provider.Client
}

func (s *shaped) Route() provider.Route {
	return s.client.Route()
}

func (s *shaped) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	return s.client.Stream(ctx, fitted(request, true), fn)
}

// Request whose JSON schemas, those of its tools and the one its reply must follow, are in a form every provider takes, as schema.FitTools
// and schema.Fit make them, and whose tool calls carry JSON arguments, those that were none repaired as RepairArguments repairs them: the
// request itself when they already were, otherwise a copy, the request given and its messages left as they were. A reply format of no
// schema asks for no shape, so it goes
func Fitted(request *provider.Request) *provider.Request {
	return fitted(request, false)
}

// fitted is Fitted, logging each repaired call's arguments when warn is set, as the request that is sent does
func fitted(request *provider.Request, warn bool) *provider.Request {
	if request == nil {
		return nil
	}
	messages, repaired := repairedCalls(request.Messages, warn)
	tools, changed := schema.FitTools(request.Tools)
	if changed {
		log.Debug().Msg("A tool's schema held values providers refuse, so it is sent repaired")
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
