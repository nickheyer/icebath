package generate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shape"
	kreaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	pollFirst    = 2.0
	pollMost     = 5.0
	pollGrowth   = 1.3
	requestLimit = 30 * time.Second
	// imageWait and videoWait bound how long an image or video job is polled before timing out.
	imageWait = 180 * time.Second
	videoWait = 15 * time.Minute
	// maxLocal caps the total bytes of inlined local reference files.
	maxLocal = 3 << 20
)

// agent is the User-Agent header sent to Krea, made on first use.
var agent = sync.OnceValue(func() string { return provider.UserAgent("Icebath-Agent") + " (krea-image-gen)" })

// retried reports whether an HTTP status is worth retrying.
func retried(status int) bool {
	switch status {
	case 408, 409, 425, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

// ended reports whether a generation job status is final.
func ended(status string) bool {
	switch status {
	case "completed", "failed", "cancelled":
		return true
	}
	return false
}

// Services is the Krea image and video generation registrant.
type Services struct{}

// Register adds the Krea services to registry and returns them so the plugin can list enhancers in its settings.
func Register(registry *generation.Registry) Services {
	registry.Register(Services{})
	return Services{}
}

// Enhancers lists the Krea enhancers for kind ("image" or "video") as setting options.
func (Services) Enhancers(values *config.Config, kind string) []config.Option {
	return enhancerNames(values, kind)
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(kreaconfig.APIKey))
}

func (Services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  kreaconfig.Name,
		Title: "Krea",
		Ready: func(cfg *config.Config) bool { return key(cfg) != "" },
		Setup: generation.Setup{Badge: "paid", Key: kreaconfig.APIKey, Prompt: "Krea API key", Link: kreaconfig.KeyLink},
		Images: &generation.Images{
			About:   "Stylized images and edits using a Krea API key",
			Section: kreaconfig.Key,
			Model:   kreaconfig.Model,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, err := generation.Listed(ctx, cfg, imageList(cfg), false)
				if err != nil {
					log.Warn().Err(err).Msg("Failed to list Krea image models")
				}
				return withoutSchemas(rows)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, imageList(cfg), fromText(generation.Image))
			},
			Takes:    imageTakes,
			Generate: draw,
			Upscale:  upscaleImage,
		},
		Videos: &generation.Videos{
			About:   "Text-to-video and image-to-video using a Krea API key",
			Section: kreaconfig.VideoKey,
			Model:   kreaconfig.VideoModel,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, err := generation.Listed(ctx, cfg, videoList(cfg), false)
				if err != nil {
					log.Warn().Err(err).Msg("Failed to list Krea video models")
				}
				return withoutSchemas(rows)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, videoList(cfg), fromText(generation.Video))
			},
			Takes:    videoTakes,
			Generate: makeVideo,
		},
	}}
}

// inline converts image sources for Krea: URLs pass through unchanged, and local files are inlined as data URLs within maxLocal.
func inline(job *generation.Job, sources []string) ([]string, string, string) {
	out := make([]string, 0, len(sources))
	total := 0
	for _, source := range sources {
		if generation.Remote(source) {
			out = append(out, source)
			continue
		}
		if refusal := job.Unreadable(source); refusal != "" {
			return nil, refusal, "invalid_image_url"
		}
		data, err := job.Local(source)
		var refusal *generation.Refusal
		switch {
		case errors.As(err, &refusal):
			return nil, "Reference image not found: " + source, "invalid_image_url"
		case err != nil:
			return nil, fmt.Sprintf("Reference image unreadable: %s (%v)", source, err), "invalid_image_url"
		}
		if total += len(data); total > maxLocal {
			return nil, fmt.Sprintf("Local reference images total over %d MB. Resize them or pass public URLs", maxLocal>>20), "source_too_large"
		}
		out = append(out, generation.DataURL(strs.Filled(generation.TypeOf(source), "image/png"), data))
	}
	return out, "", ""
}

func headers(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "User-Agent": agent()}
}

// submitMessage extracts the error message from a failed submit response, falling back to message, detail, or the raw body.
func submitMessage(_ int, body []byte) string {
	var reply map[string]any
	if json.Unmarshal(body, &reply) != nil {
		return string(body)
	}
	if message := generation.Text(reply["error"], "message"); message != "" {
		return message
	}
	return strs.Filled(generation.Text(reply, "message"), generation.Text(reply, "detail"), string(body))
}

// base returns the address Krea requests go to: the configured host (a Krea-compatible proxy) or Krea's own API.
func base(cfg *config.Config) string {
	return strings.TrimRight(strs.Filled(strings.TrimSpace(cfg.GetString(kreaconfig.Host)), kreaconfig.BaseURL), "/")
}

// submitted posts ask to the model's Krea API endpoint via submit.
func submitted(ctx context.Context, cfg *config.Config, token string, m generation.Model, ask shape.Ask) (any, map[string]any, *generation.Failure) {
	return submit(ctx, cfg, base(cfg), token, m, ask)
}

// submit builds a schema-shaped request for the model endpoint on base, retries once if a 4xx error yields a learned schema fix, and
// validates the target origin before sending credentials.
func submit(ctx context.Context, cfg *config.Config, base, token string, m generation.Model, ask shape.Ask) (any, map[string]any, *generation.Failure) {
	target, ok := endpoint(base, m.ID)
	if !ok {
		return nil, nil, &generation.Failure{Kind: "request", Error: offPath(m, base, token), Type: "model_unavailable"}
	}
	in := shape.Read(m.Schema)
	body := in.Build(ask, m)
	var raw []byte
	message := func(status int, reply []byte) string {
		raw = reply
		return submitMessage(status, reply)
	}
	reply, failure := generation.Post(ctx, cfg.Getenv, target, headers(token), body, requestLimit, requestLimit, "Krea", message)
	if failure != nil && failure.Kind == "http" && failure.Status >= 400 && failure.Status < 500 && failure.Status != 401 && failure.Status != 403 &&
		failure.Status != 404 {
		if shape.Learn(cfg, kreaconfig.Name, m.ID, in, body, listing.Read(failure.Status, string(raw))) {
			known := generation.Known(cfg, kreaconfig.Name, m)
			body = in.Build(ask, known)
			log.Info().Str("endpoint", m.ID).Msg("Krea request rejected, retrying with updated request shape")
			reply, failure = generation.Post(ctx, cfg.Getenv, target, headers(token), body, requestLimit, requestLimit, "Krea", message)
		}
	}
	return reply, body, failure
}

// segmentChars lists the RFC 3986 unreserved characters allowed in a plain path segment.
const segmentChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~"

// plain reports whether a path segment is non-empty, contains only segmentChars, and is neither "." nor "..".
func plain(segment string) bool {
	return segment != "" && segment != "." && segment != ".." && strings.Trim(segment, segmentChars) == ""
}

// endpoint joins a validated model path onto base, rejecting non-plain segments, escapes, queries, fragments, or cross-origin URLs.
func endpoint(base, id string) (string, bool) {
	path := strings.TrimPrefix(id, "/")
	if path == "" {
		return "", false
	}
	for segment := range strings.SplitSeq(strings.TrimSuffix(path, "/"), "/") {
		if !plain(segment) {
			return "", false
		}
	}
	root, err := url.Parse(base)
	if err != nil || root.Scheme == "" || root.Host == "" {
		return "", false
	}
	at := url.URL{Scheme: root.Scheme, Host: root.Host, Path: strings.TrimRight(root.Path, "/") + "/" + path}
	out := at.String()
	if !httpx.SameBaseOrigin(base, out) {
		return "", false
	}
	return out, true
}

// offPath formats an error message for an invalid model endpoint ID, redacting any embedded API token.
func offPath(m generation.Model, base, token string) string {
	page := "/images"
	if m.Kind == generation.Video {
		page = "/videos"
	}
	return fmt.Sprintf("Invalid Krea endpoint %q on %s. Request blocked before sending credentials. "+
		"A valid endpoint path uses plain segments separated by single slashes. Select a listed Krea model with %s.", redact.Known(m.ID, token), base, page)
}

// refused converts a submit failure into a user-facing generation.Result.
func refused(call generation.Call, failure *generation.Failure, kind generation.Kind) generation.Result {
	switch failure.Kind {
	case "http":
		log.Error().Msgf("Krea submit failed (%d): %s", failure.Status, failure.Message)
		if failure.Status == 404 {
			page := "/images"
			if kind == generation.Video {
				page = "/videos"
			}
			return call.Fail(fmt.Sprintf("Krea endpoint %s not found. Select a Krea model with %s.", call.Model, page), "model_unavailable")
		}
		return call.Fail(failure.Error, "api_error")
	case "timeout":
		return call.Fail("Krea submit timed out (30s)", "timeout")
	case "invalid_json":
		return call.Fail("Krea returned invalid JSON on submit: "+failure.Message, "invalid_response")
	}
	return call.Fail(failure.Error, failure.Type)
}

// outcome extracts the output URL from a finished job, or returns a failure if the job failed, was cancelled, or lacked output.
func outcome(finished map[string]any, id string, call generation.Call) (string, *generation.Result) {
	fail := func(text, kind string) (string, *generation.Result) {
		result := call.Fail(text, kind)
		return "", &result
	}
	result := generation.Object(finished["result"])
	switch generation.Text(finished, "status") {
	case "failed":
		detail := "unknown error"
		if reason := generation.Text(finished["error"], "message"); reason != "" {
			detail = reason
		} else if reason := result["error"]; reason != nil && reason != "" {
			detail = fmt.Sprint(reason)
		}
		return fail(fmt.Sprintf("Krea job %s failed: %s", id, detail), "api_error")
	case "cancelled":
		return fail(fmt.Sprintf("Krea job %s was cancelled", id), "cancelled")
	}
	if result == nil {
		return fail("Krea job completed but result was missing", "empty_response")
	}
	if u := address(result); u != "" {
		return u, nil
	}
	return fail("Krea result did not contain a URL", "empty_response")
}

// address returns the first media URL from a result's urls slice or url field.
func address(result map[string]any) string {
	for _, found := range [][]string{shape.Media(result["urls"]), shape.Media(result["url"])} {
		if len(found) > 0 {
			return found[0]
		}
	}
	return ""
}

// poll waits for a Krea job to finish via watch, on the same address the job was submitted to.
func poll(ctx context.Context, cfg *config.Config, token, id string, limit time.Duration, fail func(text, kind string) generation.Result) (map[string]any,
	*generation.Result) {
	return watch(ctx, cfg.Getenv, base(cfg), token, id, limit, fail)
}

// watch polls a Krea job on base with exponential backoff until completion or timeout. If fail is nil, errors log a warning and return nil.
// Invalid job IDs are rejected before sending credentials.
func watch(ctx context.Context, env httpx.Env, base, token, id string, limit time.Duration, fail func(text, kind string) generation.Result) (map[string]any, *generation.Result) {
	deadline := time.Now().Add(limit)
	interval := pollFirst
	last := ""
	quit := func(text, kind, warning string) (map[string]any, *generation.Result) {
		if fail == nil {
			log.Warn().Msg(warning)
			return nil, nil
		}
		result := fail(text, kind)
		return nil, &result
	}
	target, ok := endpoint(base, "/jobs/"+id)
	if !plain(id) || !ok {
		said := fmt.Sprintf("Krea returned an invalid job ID %q. Polling was skipped before sending credentials.", redact.Known(id, token))
		return quit(said, "invalid_response", said)
	}
	for {
		select {
		case <-ctx.Done():
			return quit("Krea poll stopped: "+ctx.Err().Error(), "interrupted", "Krea enhance poll stopped")
		case <-time.After(time.Duration(interval * float64(time.Second))):
		}
		interval = min(interval*pollGrowth, pollMost)
		expired := !time.Now().Before(deadline)
		status, raw, err := get(ctx, env, target, token)
		switch {
		case err != nil:
			if fail != nil {
				log.Warn().Msgf("Krea poll transient error for job %s: %s", id, err)
			}
			if expired {
				return quit(fmt.Sprintf("Krea poll timed out for job %s: %s", id, err), "timeout", fmt.Sprintf("Krea enhance poll gave up for job %s: %s", id, err))
			}
			continue
		case status >= 400:
			if fail != nil {
				log.Error().Msgf("Krea poll failed (%d) for job %s", status, id)
			}
			if !retried(status) || expired {
				return quit(fmt.Sprintf("Krea poll failed (%d) for job %s", status, id), "api_error", fmt.Sprintf("Krea enhance poll failed (%d) for job %s", status, id))
			}
			continue
		}
		var job map[string]any
		if err := json.Unmarshal(raw, &job); err != nil || job == nil {
			if expired {
				return quit(fmt.Sprintf("Krea poll returned invalid JSON: %v", err), "invalid_response", fmt.Sprintf("Krea enhance poll gave up for job %s: %v", id, err))
			}
			continue
		}
		if state := generation.Text(job, "status"); state != "" {
			last = state
		}
		if ended(generation.Text(job, "status")) || generation.Text(job, "completed_at") != "" {
			return job, nil
		}
		if expired {
			said := fmt.Sprintf("Krea job %s did not complete within %ds", id, int(limit.Seconds()))
			if last != "" {
				said += " (last status: " + last + ")"
			}
			return quit(said, "timeout", fmt.Sprintf("Krea enhance job %s did not finish in %ds", id, int(limit.Seconds())))
		}
	}
}

// get fetches a Krea job status using the bearer token and returns the HTTP status code and response body.
func get(ctx context.Context, env httpx.Env, address, token string) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, nil, err
	}
	for name, value := range headers(token) {
		request.Header.Set(name, value)
	}
	response, err := httpx.Client(env, requestLimit).Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	return response.StatusCode, raw, err
}

// enhance runs a finished image or video through Krea's upscaler and returns the new URL, enhancer ID, and scale factor (or empty strings on failure).
func enhance(ctx context.Context, cfg *config.Config, token string, kind generation.Kind, media, prompt string, asked int) (string, string, int) {
	enhancer, ok := enhancerOf(ctx, cfg, kind)
	if !ok {
		log.Warn().Str("kind", string(kind)).Msg("No matching Krea enhancer listed, keeping original resolution")
		return "", "", 0
	}
	in := shape.Read(enhancer.Schema)
	ask := shape.Ask{Prompt: prompt}
	if kind == generation.Video {
		ask.Video = media
	} else {
		ask.Images = []string{media}
	}
	factor := asked
	if factors := in.Factors(shape.FactorCap(in, enhancer)); factor == 0 && len(factors) > 0 {
		factor = factors[0]
	}
	if factor > 0 {
		ask.Factor = &factor
	}
	started := time.Now()
	reply, _, failure := submitted(ctx, cfg, token, enhancer, ask)
	if failure != nil {
		log.Warn().Msg("Krea enhance submit failed: " + failure.Error)
		return "", "", 0
	}
	id := generation.Text(reply, "job_id")
	if id == "" {
		log.Warn().Msg("Krea enhance submit response missing job_id")
		return "", "", 0
	}
	limit := imageWait
	if kind == generation.Video {
		limit = videoWait
	}
	finished, _ := poll(ctx, cfg, token, id, limit, nil)
	if status := generation.Text(finished, "status"); finished == nil || status == "failed" || status == "cancelled" {
		log.Warn().Msgf("Krea enhance job %s did not complete successfully", id)
		return "", "", 0
	}
	generation.Timed(cfg, kreaconfig.Name, enhancer.ID, time.Since(started))
	return address(generation.Object(finished["result"])), enhancer.ID, factor
}
