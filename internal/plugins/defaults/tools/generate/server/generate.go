package server

import (
	"cmp"
	"context"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// inlineDefault and inlineMost bound the data URL handed back by Generate.
	inlineDefault = 8_000_000
	inlineMost    = 16_000_000
	// inlineFetch bounds the download of a remote result.
	inlineFetch = 60 * time.Second
	// drawTool names client requests in the image debug log, matching the model tool they share a path with.
	drawTool = "image_generate"
)

// here reports whether the caller is a local process owned by this user on this host (server.Local).
// Password-authenticated clients and web front ends may connect remotely.
func here(ctx context.Context) bool {
	return server.Local(ctx)
}

// Generate runs one image request on the active image service, through the same dispatcher image_generate uses, and returns the result
// as a data URL: a remote client cannot read a server path, and hosted URLs are often unreadable to a renderer canvas. A request whose
// request ID an earlier one of the profile carried gets that one's answer without a second image.
func (s *service) Generate(ctx context.Context, request *generatev1.GenerateRequest) (*generatev1.GenerateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if tools.HostedProfile(cfg) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Media generation is not available for a hosted profile.")
	}
	return s.generated.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*generatev1.GenerateResponse, error) {
		return s.generate(ctx, cfg, request)
	})
}

// generate does what Generate is asked for cfg's profile. An image that began is made and read to the end when the caller leaves, so the
// answer a repeat of the request gets is the image the first one paid for.
func (s *service) generate(ctx context.Context, cfg *config.Config, request *generatev1.GenerateRequest) (*generatev1.GenerateResponse,
	error) {
	available := s.services.Ready(cfg, generation.Image)
	if request.GetProbe() {
		return &generatev1.GenerateResponse{Available: available}, nil
	}
	if !available {
		_, err := s.services.Active(cfg, generation.Image)
		text := "Image generation is unavailable: the selected image service is not set up. Finish its setup with /images."
		errorType := "no_provider_configured"
		if err != nil {
			text = err.Error()
			errorType = generation.ActiveErrorType(err)
		}
		return &generatev1.GenerateResponse{Error: text, ErrorType: errorType}, nil
	}
	prompt := strings.TrimSpace(request.GetPrompt())
	if prompt == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A prompt is required to generate an image.")
	}
	aspect := strings.ToLower(strings.TrimSpace(request.GetAspect()))
	if aspect == "" {
		aspect = "square"
	}
	limit := int64(inlineDefault)
	if asked := request.GetMaxBytes(); asked > 0 {
		limit = min(asked, inlineMost)
	}
	job := &generation.Job{Config: cfg}
	started := time.Now()
	kept := context.WithoutCancel(ctx)
	drawn := s.services.Draw(kept, job, generation.ImageRequest{Prompt: prompt, Aspect: aspect, Model: strings.TrimSpace(request.GetModel())},
		nil)
	result := drawn.Result
	s.journal.Record(cfg, generationconfig.ImageDebug, drawTool, map[string]any{"provider": result.Provider, "model": result.Model, "success": result.OK,
		"error": strs.Nullable(result.Error), "generation_time": time.Since(started).Seconds(), "client": true,
		"parameters": map[string]any{"prompt": prompt, "aspect_ratio": aspect, "modality": result.Modality, "arguments": drawn.Request.Arguments}})
	response := &generatev1.GenerateResponse{Available: true, Success: result.OK, Provider: result.Provider, Model: result.Model}
	if !result.OK {
		response.Error, response.ErrorType = cmp.Or(result.Error, "Image generation failed."), result.Type
		log.Error().Msg("Error generating image for a client: " + response.Error)
		return response, nil
	}
	if here(ctx) || generation.Remote(result.Media) || strings.HasPrefix(strings.ToLower(result.Media), "data:") {
		response.Image = result.Media
	}
	response.ImageData = inline(kept, job, cmp.Or(result.Copy, result.Media), limit)
	log.Info().Msgf("Generated image for a client via %s (%s) in %.1fs", result.Provider, result.Model, time.Since(started).Seconds())
	return response, nil
}

// inline reads a generated image from its local cache path or remote URL into a data URL, or returns "" when it is missing, larger than
// limit bytes, or unreadable, so the client falls back to the plain reference.
func inline(ctx context.Context, job *generation.Job, ref string, limit int64) string {
	var data []byte
	name, lower := ref, strings.ToLower(ref)
	switch {
	case strings.HasPrefix(lower, "data:"):
		decoded, _, err := generation.Inline(ref)
		if err != nil {
			return ""
		}
		data = decoded
	case generation.Remote(ref):
		fetched, err := job.Fetch(ctx, ref, inlineFetch, limit)
		if err != nil {
			log.Debug().Err(err).Str("image", ref).Msg("Generated image download for the client failed")
			return ""
		}
		data = fetched
		name, _, _ = strings.Cut(ref, "?")
	default:
		path := fsx.ExpandHome(ref)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
			return ""
		}
		if data, err = os.ReadFile(path); err != nil {
			log.Debug().Err(err).Str("image", path).Msg("Generated image read for the client failed")
			return ""
		}
	}
	mime := cmp.Or(generation.Sniff(data), generation.TypeOf(name))
	if !strings.HasPrefix(mime, "image/") {
		mime = "image/png"
	}
	url := generation.DataURL(mime, data)
	if int64(len(url)) > limit {
		return ""
	}
	return url
}
