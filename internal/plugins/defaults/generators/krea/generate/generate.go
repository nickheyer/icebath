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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	kreaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	pollFirst    = 2.0
	pollMost     = 5.0
	pollGrowth   = 1.3
	requestLimit = 30 * time.Second
	// imageWait and videoWait are how long a picture's job and a video's job are followed before the call gives up.
	imageWait = 180 * time.Second
	videoWait = 15 * time.Minute
	// Most bytes of local references inlined in all
	maxLocal = 3 << 20
)

var agent = provider.UserAgent("Icebath-Agent") + " (krea-image-gen)"

var (
	retried = map[int]bool{408: true, 409: true, 425: true, 429: true, 500: true, 502: true, 503: true, 504: true}
	ended   = strs.Set("completed", "failed", "cancelled")
)

type services struct{}

func Register(registry *generation.Registry) {
	kreaconfig.Enhancers = enhancerNames
	registry.Register(services{})
}

func key(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(kreaconfig.APIKey))
}

func (services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  kreaconfig.Name,
		Title: "Krea",
		Ready: func(cfg *config.Config) bool { return key(cfg) != "" },
		Setup: generation.Setup{Badge: "paid", Key: kreaconfig.APIKey, Prompt: "Krea API key", Link: kreaconfig.KeyLink},
		Images: &generation.Images{
			About:   "Stylized images and edits, needs a Krea API key",
			Section: kreaconfig.Key,
			Model:   kreaconfig.Model,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, err := generation.Listed(ctx, cfg, imageList(cfg), false)
				if err != nil {
					log.Warn().Err(err).Msg("Krea's image models could not be listed")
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
			About:   "Video models from text or an image, needs a Krea API key",
			Section: kreaconfig.VideoKey,
			Model:   kreaconfig.VideoModel,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, err := generation.Listed(ctx, cfg, videoList(cfg), false)
				if err != nil {
					log.Warn().Err(err).Msg("Krea's video models could not be listed")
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

// inline returns the sources in Krea's accepted form: URLs unchanged, and local files inlined within the byte budget.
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
	return map[string]string{"Authorization": "Bearer " + token, "User-Agent": agent}
}

// submitMessage gives a failed submit's error message, otherwise its message or detail, otherwise the full body.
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

// submitted posts the ask to the model's endpoint on Krea's API with submit.
func submitted(ctx context.Context, cfg *config.Config, token string, m generation.Model, ask shape.Ask) (any, map[string]any, *generation.Failure) {
	return submit(ctx, cfg, kreaconfig.BaseURL, token, m, ask)
}

// submit posts the ask to the model's endpoint on the base, shaped by its schema and by what earlier refusals taught. A refusal that
// teaches something changes the request the way it says, and the request is sent once more. The request goes out only when endpoint
// places the model id on the base origin, so the token never leaves that origin. It returns the reply, the request last sent and the
// failure, if any.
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
			log.Info().Str("endpoint", m.ID).Msg("A Krea request was refused, so it was corrected and sent again")
			reply, failure = generation.Post(ctx, cfg.Getenv, target, headers(token), body, requestLimit, requestLimit, "Krea", message)
		}
	}
	return reply, body, failure
}

// segmentChars lists the characters allowed in a plain path segment: the unreserved characters in RFC 3986
const segmentChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~"

// plain reports whether a path segment is a plain name: one or more characters from segmentChars, and neither . nor ..
func plain(segment string) bool {
	return segment != "" && segment != "." && segment != ".." && strings.Trim(segment, segmentChars) == ""
}

// endpoint returns the address for a model id on the base: the base address with the id appended to its path. The id is one or more
// plain segments between single slashes, with an optional slash at the start and at the end, so an id can never bring a user, a host, a
// port, a scheme, a query, a fragment, an escape, a control character or a step up the path into the address. It returns false for any
// other id, and for an address that httpx.SameBaseOrigin does not place on the base origin.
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

// offPath returns the refusal for a model id that endpoint refuses. It quotes the id with the token masked, even inside the id.
func offPath(m generation.Model, base, token string) string {
	page := "/images"
	if m.Kind == generation.Video {
		page = "/videos"
	}
	return fmt.Sprintf("Krea has no endpoint %q on %s, so icebath refused it before any request and the Krea key went nowhere. A Krea "+
		"endpoint is a path of letters, digits, dashes, dots, underscores and tildes between single slashes, and the user picks a listed "+
		"Krea model with %s.", redact.Known(m.ID, token), base, page)
}

// refused returns the call's failure after a failed submit, worded for the model.
func refused(call generation.Call, failure *generation.Failure, kind generation.Kind) generation.Result {
	switch failure.Kind {
	case "http":
		log.Error().Msgf("Krea submit failed (%d): %s", failure.Status, failure.Message)
		if failure.Status == 404 {
			page := "/images"
			if kind == generation.Video {
				page = "/videos"
			}
			return call.Fail(fmt.Sprintf("Krea has no endpoint %s. The user picks a Krea model with %s.", call.Model, page), "model_unavailable")
		}
		return call.Fail(failure.Error, "api_error")
	case "timeout":
		return call.Fail("Krea submit timed out (30s)", "timeout")
	case "invalid_json":
		return call.Fail("Krea returned invalid JSON on submit: "+failure.Message, "invalid_response")
	}
	return call.Fail(failure.Error, failure.Type)
}

// outcome returns a finished job's output address, or the call's failure when the job failed, was cancelled or has no output.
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
	return fail("The Krea result did not contain a URL", "empty_response")
}

// address returns a result's first address: from its urls, otherwise its url.
func address(result map[string]any) string {
	for _, found := range [][]string{shape.Media(result["urls"]), shape.Media(result["url"])} {
		if len(found) > 0 {
			return found[0]
		}
	}
	return ""
}

// poll waits for the job on Krea's API to end with watch.
func poll(ctx context.Context, env httpx.Env, token, id string, limit time.Duration, fail func(text, kind string) generation.Result) (map[string]any, *generation.Result) {
	return watch(ctx, env, kreaconfig.BaseURL, token, id, limit, fail)
}

// watch waits for the job on the base to end, checking it less and less often through the environment's proxy, within the time limit.
// It returns the call's failure when the job can't be followed. A nil fail gives up quietly, for the enhance pass. A job id that is not
// one plain path segment is refused before any request, so the token goes only to the job address on the base origin.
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
		said := fmt.Sprintf("Krea answered with the job id %q, which is not one plain path segment, so icebath did not follow the job and the "+
			"Krea key went nowhere.", redact.Known(id, token))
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
			if !retried[status] || expired {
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
		if ended[generation.Text(job, "status")] || generation.Text(job, "completed_at") != "" {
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

// get reads a job with the token through the environment's proxy, and returns the status and the body.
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

// enhance runs a finished picture or video through Krea's enhancer for the kind by its first factor, and returns the new address, the
// enhancer and the factor. The address is empty when the pass fails.
func enhance(ctx context.Context, cfg *config.Config, token string, kind generation.Kind, media, prompt string, asked int) (string, string, int) {
	enhancer, ok := enhancerOf(ctx, cfg, kind)
	if !ok {
		log.Warn().Str("kind", string(kind)).Msg("Krea does not list an enhancer that fits, so the output keeps its own resolution")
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
	finished, _ := poll(ctx, cfg.Getenv, token, id, limit, nil)
	if status := generation.Text(finished, "status"); finished == nil || status == "failed" || status == "cancelled" {
		log.Warn().Msgf("Krea enhance job %s did not complete successfully", id)
		return "", "", 0
	}
	generation.Timed(cfg, kreaconfig.Name, enhancer.ID, time.Since(started))
	return address(generation.Object(finished["result"])), enhancer.ID, factor
}
