package generate

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/generation/shaping"
	deepinfraconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	videoPollEvery = 5 * time.Second
	videoPollFor   = 900 * time.Second
)

var videoEnded = strs.Set("completed", "succeeded", "failed", "error", "cancelled", "canceled")

// draw generates or edits images via DeepInfra's OpenAI-compatible images API, learning request constraints from refusals and retrying once.
func (s *services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	call := generation.Call{Provider: deepinfraconfig.Name, Prompt: prompt, Aspect: aspect}
	if prompt == "" {
		call.Prompt = ""
		return call.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	route, ok := s.route(ctx, cfg)
	if !ok {
		return generation.Call{Provider: deepinfraconfig.Name, Aspect: aspect}.Fail("DEEPINFRA_API_KEY is not set. Connect DeepInfra in /providers, or "+
			"select another image service with /images.", "auth_required")
	}
	list := s.list(cfg, route, generation.Image)
	model := strings.TrimSpace(request.Model)
	if model == "" {
		var err error
		if model, err = generation.Choose(ctx, cfg, deepinfraconfig.Model, list, shaping.Fits(cfg, deepinfraconfig.Name, generation.Image)); err != nil {
			return call.Fail(err.Error(), "no_model_available")
		}
	}
	call.Model = model
	row := s.row(ctx, cfg, route, generation.Image, model)
	sources := request.Sources(-1)
	if _, refused := row.Refused[shaping.Edits]; len(sources) > 0 && (refused || !shaping.Takes(row, "image")) {
		return call.Fail(fmt.Sprintf("DeepInfra model %s does not support image editing, so image_url and reference_image_urls are not accepted. "+
			"Select an editing model in /images.", model), "modality_unsupported")
	}
	var uploads []generation.Upload
	for _, source := range sources {
		data, name, err := job.Read(ctx, source)
		if err != nil {
			return call.Fail(fmt.Sprintf("Could not load source image for editing: %v", err), "io_error")
		}
		uploads = append(uploads, generation.Upload{Name: name, Data: data})
	}
	base := strings.TrimRight(strs.Filled(cfg.GetString(deepinfraconfig.BaseURL), route.BaseURL), "/")
	client := openAIClient(base, route, cfg.Getenv)
	started := time.Now()
	var reply, body map[string]any
	var notes []string
	used := uploads
	for attempt := 0; ; attempt++ {
		known := s.row(ctx, cfg, route, generation.Image, model)
		notes = nil
		sent, cut := shaping.Prompt(known, prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("prompt was truncated to the model's %d character limit", known.Prompt))
		}
		body = map[string]any{"model": model, "prompt": sent, "size": generation.Size(aspect, known.Sizes), "n": 1}
		shaping.Apply(known, body)
		used = uploads
		if most := known.References; most > 0 && len(used) > most {
			notes = append(notes, fmt.Sprintf("%s supplied, but this model accepts %d, so extras were dropped", strs.Count(len(used), "image"), most))
			used = used[:most]
		}
		var err error
		if len(used) > 0 {
			reply, err = client.Edit(ctx, body, used)
		} else {
			reply, err = client.Images(ctx, body)
		}
		if err == nil {
			break
		}
		refusal, field, refused := shaping.Refused(err, body)
		switch {
		case refused && field == "model" && len(used) > 0:
			generation.Refuse(cfg, deepinfraconfig.Name, model, shaping.Edits, "")
		case refused && field == "model":
			generation.Refuse(cfg, deepinfraconfig.Name, model, "model", "")
		case refused && attempt == 0 && shaping.Teach(cfg, deepinfraconfig.Name, model, body, refusal, field):
			continue
		}
		log.Debug().Err(err).Msg("DeepInfra image generation failed")
		return call.Fail(fmt.Sprintf("DeepInfra image generation failed: %v", err), "api_error")
	}
	data := generation.List(reply, "data")
	if len(data) == 0 {
		return call.Fail("DeepInfra did not return any image data", "empty_response")
	}
	path, failure := shaping.Picture(ctx, job, call, generation.Text(data[0], "b64_json"), generation.Text(data[0], "url"), "deepinfra_"+model,
		"DeepInfra", base)
	if failure != nil {
		return *failure
	}
	shaping.Worked(cfg, deepinfraconfig.Name, model, generation.Image, time.Since(started))
	extra := map[string]any{"size": strs.Nullable(text(body["size"]))}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	modality := "text"
	if len(used) > 0 {
		modality = "image"
	}
	return call.Made(path, modality, extra)
}

// text formats a request field value as a string, or returns "" if nil.
func text(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

// videoBody builds a video request payload adjusted to the model's known constraints and learned refusal rules.
func videoBody(known generation.Model, model string, request generation.VideoRequest) map[string]any {
	body := map[string]any{"model": model, "prompt": request.Prompt}
	if aspect := strings.TrimSpace(request.Aspect); aspect != "" {
		body["aspect_ratio"] = strs.Filled(generation.Nearest(aspect, known.Aspects), aspect)
	}
	if request.Duration != nil && *request.Duration != 0 {
		seconds := *request.Duration
		if len(known.Durations) > 0 {
			seconds = nearestLength(seconds, known.Durations)
		}
		if known.MaxDuration > 0 {
			seconds = min(seconds, known.MaxDuration)
		}
		if known.MinDuration > 0 {
			seconds = max(seconds, known.MinDuration)
		}
		body["seconds"] = fmt.Sprint(seconds)
	}
	if resolution := strings.TrimSpace(request.Resolution); resolution != "" {
		body["size"] = strs.Filled(generation.Nearest(resolution, known.Resolutions), resolution)
	}
	if request.Negative != "" {
		body["negative_prompt"] = request.Negative
	}
	if request.Image != "" {
		body["image_url"] = request.Image
	}
	if request.Seed != nil {
		body["seed"] = *request.Seed
	}
	shaping.Apply(known, body)
	return body
}

// nearestLength returns the listed duration closest to asked, preferring shorter durations on a tie.
func nearestLength(asked int, listed []int) int {
	best := listed[0]
	for _, candidate := range listed[1:] {
		if d, b := abs(candidate-asked), abs(best-asked); d < b || d == b && candidate < best {
			best = candidate
		}
	}
	return best
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// makeVideo creates and polls a video job via the OpenAI-compatible videos API, saving the output locally or returning its URL on download failure.
func (s *services) makeVideo(ctx context.Context, job *generation.Job, request generation.VideoRequest) generation.Result {
	cfg := job.Config
	call := generation.Call{Provider: deepinfraconfig.Name}
	if strings.TrimSpace(request.Prompt) == "" {
		return call.Fail("prompt is required", "invalid_request")
	}
	route, ok := s.route(ctx, cfg)
	if !ok {
		return call.Fail("DEEPINFRA_API_KEY is not set", "missing_credentials")
	}
	list := s.list(cfg, route, generation.Video)
	model := strings.TrimSpace(request.Model)
	if model == "" {
		fits := shaping.Fits(cfg, deepinfraconfig.Name, generation.Video)
		if request.Image != "" {
			fits = func(row generation.Model) bool {
				return shaping.Fits(cfg, deepinfraconfig.Name, generation.Video)(row) && shaping.Takes(row, "image")
			}
		}
		var err error
		if model, err = generation.Choose(ctx, cfg, deepinfraconfig.VideoModel, list, fits); err != nil {
			return call.Fail(err.Error(), "no_model")
		}
	}
	call = generation.Call{Provider: deepinfraconfig.Name, Model: model, Prompt: request.Prompt, Aspect: request.Aspect}
	client := openAIClient(route.BaseURL, route, cfg.Getenv)
	started := time.Now()
	var video, body map[string]any
	var err error
	for attempt := 0; ; attempt++ {
		body = videoBody(s.row(ctx, cfg, route, generation.Video, model), model, request)
		if video, err = client.CreateVideo(ctx, body); err == nil {
			break
		}
		refusal, field, refused := shaping.Refused(err, body)
		if refused && field == "model" {
			generation.Refuse(cfg, deepinfraconfig.Name, model, "model", "")
		} else if refused && attempt == 0 && shaping.Teach(cfg, deepinfraconfig.Name, model, body, refusal, field) {
			continue
		}
		break
	}
	if err == nil {
		video, err = poll(ctx, job, client, video)
	}
	if err != nil {
		log.Debug().Err(err).Msg("deepinfra video generation failed")
		return call.Fail(fmt.Sprintf("deepinfra video generation failed: %v", err), "api_error")
	}
	call.Aspect = text(body["aspect_ratio"])
	if status := generation.Text(video, "status"); status != "completed" && status != "succeeded" {
		if failed := video["error"]; failed != nil && failed != "" {
			return call.Fail(describe(failed), "job_failed")
		}
		return call.Fail(fmt.Sprintf("video job ended with status='%s'", status), "job_failed")
	}
	delivery := ""
	for _, item := range generation.List(video, "data") {
		if u := generation.Text(item, "url"); u != "" {
			delivery = u
			break
		}
	}
	var path string
	if delivery != "" {
		path, err = job.Download(ctx, generation.Video, delivery, generation.Fetch{Prefix: deepinfraconfig.Name, Origin: route.BaseURL})
	} else {
		var raw []byte
		var safeID string
		safeID, err = validJobID(generation.Text(video, "id"))
		if err == nil {
			if raw, err = client.Content(ctx, safeID); err == nil {
				path, err = job.Save(generation.Video, raw, deepinfraconfig.Name, "mp4")
			}
		}
	}
	if err != nil {
		if delivery == "" {
			return call.Fail(fmt.Sprintf("deepinfra video job succeeded but no output could be retrieved: %v", err), "empty_response")
		}
		log.Debug().Msgf("Failed to cache DeepInfra video (%v), returning remote URL", err)
		path = delivery
	}
	modality := "text"
	if request.Image != "" {
		modality = "image"
	}
	shaping.Worked(cfg, deepinfraconfig.Name, model, generation.Video, time.Since(started))
	made := call.Made(path, modality, map[string]any{"resolution": strs.Nullable(text(body["size"]))})
	if seconds, err := strconv.Atoi(text(body["seconds"])); err == nil {
		made.Duration = seconds
	}
	return made
}

// openAIClient constructs a generation.OpenAI client preserving custom route headers and KeyForm formatting.
func openAIClient(base string, route provider.Route, env func(string) string) generation.OpenAI {
	headers := maps.Clone(route.Headers)
	if headers == nil {
		headers = map[string]string{}
	}
	if route.APIKey != "" {
		maps.Copy(headers, route.KeyForm().Headers(route.APIKey))
	}
	return generation.OpenAI{BaseURL: base, Headers: headers, Env: env}
}

// validJobID rejects empty or path-traversing upstream job IDs before constructing poll or download paths.
func validJobID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\?#%\r\n") {
		return "", fmt.Errorf("DeepInfra returned an invalid video job ID %q", id)
	}
	return id, nil
}

// poll checks video job status every five seconds until completion or the 15-minute timeout.
func poll(ctx context.Context, job *generation.Job, client generation.OpenAI, video map[string]any) (map[string]any, error) {
	var err error
	deadline := time.Now().Add(videoPollFor)
	for !videoEnded[generation.Text(video, "status")] {
		safeID, idErr := validJobID(generation.Text(video, "id"))
		if idErr != nil {
			return nil, idErr
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("video job %s did not reach a terminal status within %ds (last status=%s)", safeID,
				int(videoPollFor.Seconds()), generation.Text(video, "status"))
		}
		job.Report(-1, "Video is "+strs.Filled(strings.ReplaceAll(generation.Text(video, "status"), "_", " "), "queued")+" at DeepInfra")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(videoPollEvery):
		}
		if video, err = client.Video(ctx, safeID); err != nil {
			return nil, err
		}
	}
	return video, nil
}

// describe formats a job error value as text, placing code and message first.
func describe(failed any) string {
	object, ok := failed.(map[string]any)
	if !ok {
		return fmt.Sprint(failed)
	}
	var parts []string
	for _, key := range []string{"code", "message"} {
		if value, ok := object[key]; ok {
			parts = append(parts, fmt.Sprintf("%s=%v", key, value))
		}
	}
	for key, value := range object {
		if key != "code" && key != "message" {
			parts = append(parts, fmt.Sprintf("%s=%v", key, value))
		}
	}
	return strings.Join(parts, " ")
}
