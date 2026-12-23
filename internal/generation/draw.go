package generation

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Drawn is the outcome of Draw: the service result plus the request as it reached the service.
type Drawn struct {
	Result
	// Request carries the configured model, the creative controls the service declares, and the validated custom arguments.
	Request ImageRequest
}

// Draw runs one image request on the active image service the same way for the model tool and for clients: it fills the configured
// model, keeps only the creative controls the service declares, validates service-specific arguments from given against the service
// schema, and names the service on the result. Failures before dispatch come back as a failed Result with an error type.
func (r *Registry) Draw(ctx context.Context, job *Job, request ImageRequest, given map[string]any) Drawn {
	cfg := job.Config
	service, err := r.Active(cfg, Image)
	if err != nil {
		return Drawn{Result: Call{Provider: Chosen(cfg, Image), Prompt: request.Prompt, Aspect: request.Aspect}.Fail(err.Error(), ActiveErrorType(err)), Request: request}
	}
	model, err := service.ResolveModel(ctx, cfg, Image, request.Model, given)
	if err != nil {
		return Drawn{Result: Call{Provider: service.Name, Model: service.Model(cfg, Image), Prompt: request.Prompt, Aspect: request.Aspect}.Fail(err.Error(),
			"invalid_request"), Request: request}
	}
	request.Model = model
	takes := service.Images.Takes(cfg)
	request.Controls = nil
	for _, name := range Controls {
		if value, ok := given[name]; ok && slices.Contains(takes.Controls, name) {
			if request.Controls == nil {
				request.Controls = map[string]any{}
			}
			request.Controls[name] = value
		}
	}
	arguments := map[string]any{}
	for name := range takes.Properties() {
		if value, ok := given[name]; ok {
			arguments[name] = value
		}
	}
	if request.Arguments, err = takes.Checked(service.Title, arguments); err != nil {
		return Drawn{Result: Call{Provider: service.Name, Model: request.Model, Prompt: request.Prompt, Aspect: request.Aspect}.Fail(err.Error(),
			"invalid_request"), Request: request}
	}
	result := service.Images.Generate(ctx, job, request)
	if result.Provider == "" {
		result.Provider = service.Name
	}
	if result.Model == "" {
		result.Model = request.Model
	}
	return Drawn{Result: result, Request: request}
}

// Ready reports whether the active service for kind is configured and usable.
func (r *Registry) Ready(cfg *config.Config, kind Kind) bool {
	_, err := r.Active(cfg, kind)
	return err == nil
}
