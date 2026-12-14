package generate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/generation/shaping"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	videoCatalogLimit  = 10 * time.Second
	videoPollEvery     = 10 * time.Second
	videoPollFor       = 900 * time.Second
	videoRequestLimit  = 60 * time.Second
	videoResultMissing = "OpenRouter submit response did not contain a job id"
)

var videoEnded = strs.Set("completed", "failed", "cancelled", "canceled", "expired")

// videoList builds a generation.Listing for OpenRouter's video models.
func (s *Services) videoList(cfg *config.Config, route provider.Route) generation.Listing {
	return generation.Listing{Service: openrouterconfig.Name, Name: "video", Source: []string{route.BaseURL, route.APIKey},
		Read: func(ctx context.Context) ([]generation.Model, error) { return readVideos(ctx, cfg, route) }}
}

// readVideos fetches OpenRouter's /videos/models listing and parses capabilities and pricing.
func readVideos(ctx context.Context, cfg *config.Config, route provider.Route) ([]generation.Model, error) {
	reply, err := generation.Get(ctx, cfg.Getenv, route.BaseURL+"/videos/models", authorized(route), videoCatalogLimit)
	if err != nil {
		return nil, httpx.Said(err, route.BaseURL, route.Shown())
	}
	items := generation.List(reply, "data")
	if items == nil {
		return nil, listing.Unexpected(label, route.Shown()+"/videos/models", reply)
	}
	var rows []generation.Model
	for _, raw := range items {
		entry := generation.Object(raw)
		id := generation.Text(entry, "id")
		if id == "" {
			continue
		}
		row := generation.Model{ID: id, Title: generation.Text(entry, "name"), Strengths: generation.Text(entry, "description"), Kind: generation.Video,
			Price: price(entry["pricing_skus"])}
		shaping.Fill(entry, &row)
		row.Modalities = []string{"text"}
		row.Inputs = []string{"text"}
		if len(generation.List(entry, "supported_frame_images")) > 0 {
			row.Modalities = append(row.Modalities, "image")
			row.Inputs = append(row.Inputs, "image")
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 && len(items) > 0 {
		return nil, listing.Unexpected(label, route.Shown()+"/videos/models", reply)
	}
	return rows, nil
}

// stating reports whether a boolean feature such as generate_audio or seed is enabled for row.
func stating(row generation.Model, name string) bool {
	if _, refused := row.Refused[name]; refused {
		return false
	}
	if on, stated := row.Extra[name].(bool); stated {
		return on
	}
	return true
}

// price formats per-second pricing from pricing_skus, or returns empty for other billing models.
func price(skus any) string {
	var perSecond []float64
	for key, value := range generation.Object(skus) {
		amount, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(value)), 64)
		if err != nil {
			continue
		}
		switch {
		case strings.HasPrefix(key, "duration_seconds"):
			perSecond = append(perSecond, amount)
		case strings.HasPrefix(key, "cents_per_second_output"), strings.HasPrefix(key, "cents_per_video_output_second"):
			perSecond = append(perSecond, amount/100)
		}
	}
	if len(perSecond) == 0 {
		return ""
	}
	lo, hi := slices.Min(perSecond), slices.Max(perSecond)
	if lo == hi {
		return "$" + strconv.FormatFloat(lo, 'f', 2, 64) + "/s"
	}
	return "$" + strconv.FormatFloat(lo, 'f', 2, 64) + " to $" + strconv.FormatFloat(hi, 'f', 2, 64) + "/s"
}

// videoTakes returns supported modalities, ratios, resolutions, durations, and flags for the active video model.
func (s *Services) videoTakes(cfg *config.Config) generation.VideoTakes {
	ctx, cancel := waiting()
	defer cancel()
	list := s.videoList(cfg, s.view(cfg))
	model := text(cfg, openrouterconfig.VideoModel)
	if model == "" {
		model = generation.Default(ctx, cfg, list, shaping.Fits(cfg, openrouterconfig.Name, generation.Video))
	}
	row := known(ctx, cfg, list, model)
	modalities := row.Modalities
	if len(modalities) == 0 {
		modalities = []string{"text", "image"}
	}
	return generation.VideoTakes{Modalities: modalities, Aspects: row.Aspects, Resolutions: row.Resolutions, MinDuration: row.MinDuration,
		MaxDuration: row.MaxDuration, Audio: stating(row, "generate_audio"), Seed: stating(row, "seed"), References: shaping.References(row)}
}

// height parses a resolution string such as 720p or 2K into its pixel height.
func height(value string) (float64, bool) {
	lower := strings.ToLower(strings.TrimSpace(value))
	scale := 1.0
	switch {
	case strings.HasSuffix(lower, "p"):
		lower = strings.TrimSuffix(lower, "p")
	case strings.HasSuffix(lower, "k"):
		lower, scale = strings.TrimSuffix(lower, "k"), 1000
	}
	n, err := strconv.ParseFloat(lower, 64)
	return n * scale, err == nil && n > 0
}

// nearest picks the closest supported resolution or aspect ratio to value.
func nearest(value string, supported []string, heights bool) string {
	if len(supported) == 0 || slices.Contains(supported, value) {
		return value
	}
	if !heights {
		return generation.Nearest(value, supported)
	}
	target, ok := height(value)
	best, bestScore := supported[0], math.Inf(1)
	for _, candidate := range supported {
		if h, known := height(candidate); ok && known && math.Abs(h-target) < bestScore {
			best, bestScore = candidate, math.Abs(h-target)
		}
	}
	return best
}

// nearestLength returns the closest supported duration to asked, preferring shorter durations on ties.
func nearestLength(asked int, supported []int) int {
	if len(supported) == 0 || slices.Contains(supported, asked) {
		return asked
	}
	best := supported[0]
	for _, candidate := range supported[1:] {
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

// videoPayload builds a video generation payload clamped to the model's supported options.
func videoPayload(row generation.Model, request generation.VideoRequest, image string, refs []string) (map[string]any, []string) {
	var notes []string
	prompt, cut := shaping.Prompt(row, request.Prompt)
	if cut {
		notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", row.Prompt))
	}
	payload := map[string]any{"model": row.ID, "prompt": prompt}
	if request.Aspect != "" {
		payload["aspect_ratio"] = nearest(request.Aspect, row.Aspects, false)
	}
	if request.Resolution != "" {
		payload["resolution"] = nearest(request.Resolution, row.Resolutions, true)
	}
	if request.Duration != nil && *request.Duration != 0 {
		seconds := nearestLength(*request.Duration, row.Durations)
		if row.MaxDuration > 0 {
			seconds = min(seconds, row.MaxDuration)
		}
		if row.MinDuration > 0 {
			seconds = max(seconds, row.MinDuration)
		}
		payload["duration"] = seconds
	}
	if image != "" {
		payload["frame_images"] = []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}, "frame_type": "first_frame"}}
	}
	if len(refs) > 0 {
		used := refs
		if most := row.References; most > 0 && len(used) > most {
			notes = append(notes, fmt.Sprintf("%s supplied but this model accepts %d, so the extras were dropped", strs.Count(len(refs), "reference image"), most))
			used = used[:most]
		}
		var parts []any
		for _, u := range used {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
		}
		payload["input_references"] = parts
	}
	if request.Audio != nil && stating(row, "generate_audio") {
		payload["generate_audio"] = *request.Audio
	}
	if request.Seed != nil && stating(row, "seed") {
		payload["seed"] = *request.Seed
	}
	shaping.Apply(row, payload)
	return payload, notes
}

// makeVideo submits an OpenRouter video job, polls for completion, and downloads the output from the configured base URL.
func (s *Services) makeVideo(ctx context.Context, job *generation.Job, request generation.VideoRequest) generation.Result {
	cfg := job.Config
	prompt := strings.TrimSpace(request.Prompt)
	call := generation.Call{Provider: openrouterconfig.Name, Model: request.Model, Prompt: prompt, Aspect: request.Aspect}
	if prompt == "" {
		return call.Fail("prompt is required", "invalid_request")
	}
	route, ok := s.route(ctx, cfg)
	if !ok {
		return call.Fail("No OpenRouter credential: set OPENROUTER_API_KEY or connect OpenRouter in /providers", "missing_credentials")
	}
	image := strings.TrimSpace(request.Image)
	var refs []string
	for _, ref := range request.References {
		if ref = strings.TrimSpace(ref); ref != "" {
			refs = append(refs, ref)
		}
	}
	for _, input := range append([]string{image}, refs...) {
		lower := strings.ToLower(input)
		if input != "" && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "data:image/") {
			return call.Fail("image inputs must be public HTTPS URLs or data:image/ URLs (OpenRouter fetches them itself)", "invalid_request")
		}
	}
	list := s.videoList(cfg, route)
	model := strings.TrimSpace(request.Model)
	if model == "" {
		usable := shaping.Fits(cfg, openrouterconfig.Name, generation.Video)
		fits := usable
		if image != "" {
			fits = func(row generation.Model) bool { return usable(row) && shaping.Takes(row, "image") }
		}
		var err error
		if model, err = generation.Choose(ctx, cfg, openrouterconfig.VideoModel, list, fits); err != nil {
			return call.Fail(err.Error(), "no_model")
		}
	}
	call.Model = model
	request.Prompt = prompt
	started := time.Now()
	var payload map[string]any
	var notes []string
	var id, path, failure, kind string
	var reply map[string]any
	var err error
	for try := 0; ; try++ {
		payload, notes = videoPayload(known(ctx, cfg, list, model), request, image, refs)
		var refusal *videoRefusal
		id, reply, path, failure, kind, refusal, err = s.runVideo(ctx, job, route, payload)
		if refusal != nil && try == 0 && learn(cfg, model, payload, issues(refusal.status, refusal.body, payload)) {
			continue
		}
		break
	}
	if err != nil {
		log.Debug().Err(err).Msg("OpenRouter video generation failed")
		return call.Fail(fmt.Sprintf("OpenRouter video generation failed: %v", err), "api_error")
	}
	if failure != "" {
		return call.Fail(failure, kind)
	}
	shaping.Worked(cfg, openrouterconfig.Name, model, generation.Video, time.Since(started))
	extra := map[string]any{"job_id": id}
	if cost := generation.Object(reply["usage"])["cost"]; cost != nil {
		extra["cost"] = cost
	}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	modality := "text"
	if image != "" {
		modality = "image"
	}
	call.Aspect, _ = payload["aspect_ratio"].(string)
	made := call.Made(path, modality, extra)
	made.Duration, _ = payload["duration"].(int)
	return made
}

// videoRefusal records a rejected video submit HTTP status and response body.
type videoRefusal struct {
	status int
	body   string
}

// validJobID rejects empty or path-traversing upstream job IDs and returns a URL-path-escaped segment.
func validJobID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\?#%\r\n") {
		return "", fmt.Errorf("OpenRouter returned an invalid video job ID %q", id)
	}
	return url.PathEscape(id), nil
}

// runVideo submits a video generation job, polls until completion, and downloads the resulting video.
func (s *Services) runVideo(ctx context.Context, job *generation.Job, route provider.Route, payload map[string]any) (string, map[string]any, string, string,
	string, *videoRefusal, error) {
	headers := routeHeaders(route)
	body, err := json.Marshal(payload)
	if err != nil {
		return "", nil, "", "", "", nil, err
	}
	status, raw, err := request(ctx, job.Config.Getenv, http.MethodPost, route.BaseURL+"/videos", headers, body, videoRequestLimit)
	if err != nil {
		return "", nil, "", "", "", nil, httpx.Said(err, route.BaseURL, route.Shown())
	}
	if status >= 400 {
		detail := imageAPIMessage(status, raw)
		return "", nil, "", fmt.Sprintf("OpenRouter rejected the request (HTTP %d): %s", status, strs.Filled(detail, string(raw))), "api_error",
			&videoRefusal{status: status, body: string(raw)}, nil
	}
	var submitted map[string]any
	if err := json.Unmarshal(raw, &submitted); err != nil {
		return "", nil, "", "", "", nil, err
	}
	id := strings.TrimSpace(generation.Text(submitted, "id"))
	if id == "" {
		return "", nil, "", videoResultMissing, "api_error", nil, nil
	}
	safeID, err := validJobID(id)
	if err != nil {
		return "", nil, "", "", "", nil, err
	}
	deadline := time.Now().Add(videoPollFor)
	last := ""
	var reply map[string]any
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			said := fmt.Sprintf("video job %s did not finish within %ds", id, int(videoPollFor.Seconds()))
			if last != "" {
				said += " (last status=" + last + ")"
			}
			return "", nil, "", "", "", nil, errors.New(said)
		}
		status, raw, err := request(ctx, job.Config.Getenv, http.MethodGet, route.BaseURL+"/videos/"+safeID, headers, nil, max(time.Millisecond,
			min(videoRequestLimit, remaining)))
		if err != nil {
			return "", nil, "", "", "", nil, httpx.Said(err, route.BaseURL, route.Shown())
		}
		if status < 200 || status > 299 {
			return "", nil, "", "", "", nil, generation.Status(status, route.Address.Put(route.BaseURL+"/videos/"+safeID))
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			return "", nil, "", "", "", nil, err
		}
		last = strings.ToLower(generation.Text(reply, "status"))
		if videoEnded[last] {
			break
		}
		if last != "" {
			job.Report(-1, "OpenRouter video status: "+strings.ReplaceAll(last, "_", " "))
		}
		select {
		case <-ctx.Done():
			return "", nil, "", "", "", nil, ctx.Err()
		case <-time.After(min(videoPollEvery, max(0, time.Until(deadline)))):
		}
	}
	if last != "completed" {
		text := "video job ended with status='" + last + "'"
		if failed := reply["error"]; failed != nil && failed != "" {
			text = fmt.Sprint(failed)
			if object, ok := failed.(map[string]any); ok {
				compact, _ := json.Marshal(object)
				text = string(compact)
			}
		}
		return id, reply, "", text, "job_failed", nil, nil
	}
	path, err := job.Download(ctx, generation.Video, route.BaseURL+"/videos/"+safeID+"/content", generation.Fetch{Prefix: openrouterconfig.Name, Headers: headers, Strict: true,
		Origin: route.BaseURL})
	if err != nil {
		return "", nil, "", "", "", nil, err
	}
	return id, reply, path, "", "", nil, nil
}

// request sends an OpenRouter videos API request using httpx.Redirect to prevent credential or body leakage across origins.
func request(ctx context.Context, env httpx.Env, method, address string, headers map[string]string, body []byte, limit time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return 0, nil, err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	transport := httpx.Transport(env).Clone()
	transport.ResponseHeaderTimeout, transport.TLSHandshakeTimeout, transport.ForceAttemptHTTP2 = limit, limit, true
	defer transport.CloseIdleConnections()
	response, err := (&http.Client{Transport: transport, CheckRedirect: httpx.Redirect}).Do(req)
	if err != nil {
		if ctx.Err() == nil {
			return 0, nil, err
		}
		return 0, nil, fmt.Errorf("Read timed out after %s: %w", limit, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return response.StatusCode, nil, fmt.Errorf("OpenRouter returned a redirect (HTTP %d) that was not followed.",
			response.StatusCode)
	}
	raw, err := generation.Idle(response.Body, limit, cancel)
	return response.StatusCode, raw, err
}
