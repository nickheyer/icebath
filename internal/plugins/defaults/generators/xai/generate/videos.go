package generate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/generation/shaping"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/config"
	xaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	pollFor    = 240 * time.Second
	pollEvery  = 5 * time.Second
	publicHint = "(such as the `image` or `public_url` from an earlier xAI result)"
	noVideoKey = "No xAI sign-in found. Sign in to xAI in /providers with SuperGrok or Premium+, or set XAI_API_KEY from https://console.x.ai/."
)

var ended = strs.Set("done", "failed", "error", "expired", "cancelled")

// length clamps asked duration to the model's supported durations and [MinDuration, most] bounds, returning nil if unset.
func length(asked *int, known generation.Model, most int) *int {
	if asked == nil || *asked <= 0 {
		return nil
	}
	seconds := *asked
	if len(known.Durations) > 0 {
		best := known.Durations[0]
		for _, candidate := range known.Durations[1:] {
			if d, b := abs(candidate-seconds), abs(best-seconds); d < b || d == b && candidate < best {
				best = candidate
			}
		}
		seconds = best
	}
	if most > 0 {
		seconds = min(seconds, most)
	}
	if known.MinDuration > 0 {
		seconds = max(seconds, known.MinDuration)
	}
	return &seconds
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// learnedLength returns a learned duration limit in seconds stored under key, or 0 if unset.
func learnedLength(cfg *config.Config, model, key string) int {
	most, _ := generation.Learned(cfg, xaiconfig.Name, model).Extra[key].(float64)
	return int(most)
}

// media converts a URL, data URI, or local file matching kind into an xAI-compatible media URL.
func (s *Services) media(job *generation.Job, source, kind, fallback string) (string, error) {
	ref := strings.TrimSpace(source)
	lower := strings.ToLower(ref)
	if ref == "" || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:"+kind+"/") {
		return ref, nil
	}
	if refusal := job.Unreadable(fsx.ExpandHome(ref)); refusal != "" {
		return "", &generation.Refusal{Text: refusal}
	}
	if !fileExists(ref) {
		return "", nil
	}
	mime := generation.TypeOf(filepath.Base(ref))
	if mime == "" {
		mime = fallback
	}
	if !strings.HasPrefix(mime, kind+"/") {
		return "", nil
	}
	data, err := job.Local(ref)
	if err != nil {
		return "", err
	}
	return generation.DataURL(mime, data), nil
}

// Generate creates a video from text, an image, or reference images via xAI.
func (s *Services) Generate(ctx context.Context, job *generation.Job, request generation.VideoRequest) generation.Result {
	return s.run(ctx, job.Config, "generation", request.Prompt, request.Model, request.Aspect, func(bearer web.Bearer) (generation.Result, error) {
		return s.generate(ctx, job, bearer, request)
	})
}

// Edit modifies an existing xAI-hosted video according to prompt.
func (s *Services) Edit(ctx context.Context, job *generation.Job, prompt, video string) generation.Result {
	return s.run(ctx, job.Config, "edit", prompt, "", generation.DefaultVideoAspect, func(bearer web.Bearer) (generation.Result, error) {
		return s.mutate(ctx, job, bearer, prompt, video, "edits", "edit", nil)
	})
}

// Extend extends an existing xAI-hosted video by the requested duration.
func (s *Services) Extend(ctx context.Context, job *generation.Job, prompt, video string, seconds *int) generation.Result {
	return s.run(ctx, job.Config, "extend", prompt, "", generation.DefaultVideoAspect, func(bearer web.Bearer) (generation.Result, error) {
		return s.mutate(ctx, job, bearer, prompt, video, "extensions", "extend", seconds)
	})
}

// run resolves xAI credentials and executes flow, converting returned errors into generation failures.
func (s *Services) run(ctx context.Context, cfg *config.Config, label, prompt, model, aspect string, flow func(bearer web.Bearer) (generation.Result, error)) generation.Result {
	bearer, ok := s.bearer(ctx, cfg)
	if !ok {
		return generation.Call{Provider: xaiconfig.Name, Prompt: prompt}.Fail(noVideoKey, "auth_required")
	}
	result, err := flow(bearer)
	if err != nil {
		log.Warn().Msgf("xAI video %s unexpected failure: %v", label, err)
		return generation.Call{Provider: xaiconfig.Name, Model: model, Prompt: prompt, Aspect: aspect}.
			Fail(fmt.Sprintf("xAI video %s failed: %v", label, err), "api_error")
	}
	return result
}

// generate validates inputs, selects a compatible model, and submits a video generation job.
func (s *Services) generate(ctx context.Context, job *generation.Job, bearer web.Bearer, request generation.VideoRequest) (generation.Result, error) {
	prompt, image := strings.TrimSpace(request.Prompt), strings.TrimSpace(request.Image)
	fail := func(text, kind string) (generation.Result, error) {
		return generation.Call{Provider: xaiconfig.Name, Prompt: prompt}.Fail(text, kind), nil
	}
	var still map[string]any
	if image != "" {
		u, err := s.media(job, image, "image", "application/octet-stream")
		if err != nil {
			return generation.Result{}, err
		}
		if usable(u) {
			still = map[string]any{"url": u}
		}
	}
	var refs []any
	every := true
	for _, ref := range request.References {
		if ref = strings.TrimSpace(ref); ref == "" {
			continue
		}
		u, err := s.media(job, ref, "image", "application/octet-stream")
		if err != nil {
			return generation.Result{}, err
		}
		every = every && usable(u)
		refs = append(refs, map[string]any{"url": u})
	}
	switch {
	case image != "" && still == nil:
		return fail("image_url must be a public HTTPS URL or data URI "+publicHint, "invalid_image_url")
	case !every:
		return fail("reference_image_urls must be public HTTPS URLs or data URIs "+publicHint, "invalid_reference_image_urls")
	case prompt == "":
		return fail("prompt is required for xAI video generation", "missing_prompt")
	}
	modality, wanted := "text", []string{"text"}
	switch {
	case len(refs) > 0:
		modality, wanted = "reference", []string{"text", "image"}
	case still != nil:
		modality, wanted = "image", []string{"image"}
	}
	list := s.videoList(job.Config, bearer)
	model, _, note, err := pick(ctx, job.Config, list, xaiconfig.VideoModel, request.Model, wanted...)
	if err != nil {
		return fail(err.Error(), "no_model_available")
	}
	build := func(known generation.Model) (map[string]any, []string) {
		var notes []string
		if note != "" {
			notes = append(notes, note)
		}
		sent, cut := shaping.Prompt(known, prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", known.Prompt))
		}
		payload := map[string]any{"model": model, "prompt": sent}
		most := known.MaxDuration
		if len(refs) > 0 {
			most = cmp.Or(learnedLength(job.Config, model, referenceLength), most)
		}
		if seconds := length(request.Duration, known, most); seconds != nil {
			payload["duration"] = *seconds
		}
		if aspect := strings.TrimSpace(request.Aspect); aspect != "" {
			payload["aspect_ratio"] = strs.Filled(generation.Nearest(aspect, known.Aspects), aspect)
		}
		if resolution := strings.ToLower(strings.TrimSpace(request.Resolution)); resolution != "" {
			payload["resolution"] = strs.Filled(generation.Nearest(resolution, known.Resolutions), resolution)
		}
		if request.Seed != nil {
			payload["seed"] = *request.Seed
		}
		if still != nil {
			payload["image"] = still
		}
		if len(refs) > 0 {
			used := refs
			if most := known.References; most > 0 && len(used) > most {
				notes = append(notes, fmt.Sprintf("%s supplied but this model accepts %d, so the extras were dropped", strs.Count(len(used), "reference image"), most))
				used = used[:most]
			}
			payload["reference_images"] = used
		}
		return payload, notes
	}
	return s.submit(ctx, job, bearer, list, "generations", model, build, modality, "generate", referenceLength)
}

// usable reports whether address is an HTTP(S) URL or an image data URI.
func usable(address string) bool {
	lower := strings.ToLower(address)
	return address != "" && (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:image/"))
}

// mutate submits an xAI video edit or extension request for a public HTTPS MP4 URL.
func (s *Services) mutate(ctx context.Context, job *generation.Job, bearer web.Bearer, prompt, video, endpoint, operation string, seconds *int) (generation.Result, error) {
	prompt = strings.TrimSpace(prompt)
	ref := strings.TrimSpace(video)
	var input map[string]any
	if strings.HasPrefix(strings.ToLower(ref), "https://") {
		input = map[string]any{"url": ref}
	}
	call := generation.Call{Provider: xaiconfig.Name, Prompt: prompt}
	if prompt == "" {
		return call.Fail("prompt is required for xAI video edit/extend", "missing_prompt"), nil
	}
	if input == nil {
		return call.Fail("video_url must be a public HTTPS MP4 URL (the `video` or `public_url` from an earlier xAI result)", "missing_video"), nil
	}
	list := s.videoList(job.Config, bearer)
	model, _, note, err := pick(ctx, job.Config, list, xaiconfig.VideoModel, job.Config.GetString(xaiconfig.VideoModel), "video")
	if err != nil {
		return call.Fail(err.Error(), "no_model_available"), nil
	}
	build := func(known generation.Model) (map[string]any, []string) {
		var notes []string
		if note != "" {
			notes = append(notes, note)
		}
		sent, cut := shaping.Prompt(known, prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", known.Prompt))
		}
		payload := map[string]any{"model": model, "prompt": sent, "video": input}
		if endpoint == "extensions" {
			if extension := length(seconds, generation.Model{}, learnedLength(job.Config, model, extensionLength)); extension != nil {
				payload["duration"] = *extension
			}
		}
		return payload, notes
	}
	return s.submit(ctx, job, bearer, list, endpoint, model, build, operation, operation, extensionLength)
}

// submit posts an xAI video job, retries once on learned parameter constraints, and polls until completion.
func (s *Services) submit(ctx context.Context, job *generation.Job, bearer web.Bearer, list generation.Listing, endpoint, model string,
	build func(known generation.Model) (map[string]any, []string), modality, operation, limit string) (generation.Result, error) {
	cfg := job.Config
	call := generation.Call{Provider: xaiconfig.Name, Model: model}
	st := storageOf(cfg, xaiconfig.VideoKey)
	notice := st.once(cfg, "video_gen")
	started := time.Now()
	var payload map[string]any
	var notes []string
	var raw []byte
	for attempt := 0; ; attempt++ {
		rows, _ := generation.Listed(ctx, cfg, list, false)
		known, found := shaping.Find(rows, model)
		if !found {
			known = generation.Known(cfg, xaiconfig.Name, generation.Model{ID: model})
		}
		payload, notes = build(known)
		shaping.Apply(known, payload)
		call.Prompt, _ = payload["prompt"].(string)
		call.Aspect, _ = payload["aspect_ratio"].(string)
		if options := st.options("icebath-xai-video", "mp4"); options != nil {
			payload["storage_options"] = options
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return generation.Result{}, err
		}
		var status int
		status, raw, err = sendWithHeaders(ctx, cfg.Getenv, http.MethodPost, bearer.BaseURL+"/videos/"+endpoint, s.routeHeaders(cfg, bearer), body, 60*time.Second)
		if err == nil && status == 401 && bearer.OAuth && web.RenewBorrowed(ctx, s.providers, s.creds, cfg, xaiprovider.Name) == nil {
			if renewed, ok := s.bearer(ctx, cfg); ok {
				bearer = renewed
				status, raw, err = sendWithHeaders(ctx, cfg.Getenv, http.MethodPost, bearer.BaseURL+"/videos/"+endpoint, s.routeHeaders(cfg, bearer), body, 60*time.Second)
			}
		}
		if err != nil {
			return generation.Result{}, httpx.Said(err, bearer.BaseURL, bearer.Shown)
		}
		if status >= 200 && status <= 299 {
			break
		}
		refusal, field, refused := shaping.Read(status, string(raw), payload)
		_, extended := payload["video"]
		_, referenced := payload["reference_images"]
		switch {
		case refused && field == "model":
			generation.Refuse(cfg, xaiconfig.Name, model, "model", "")
		case refused && attempt == 0 && field == "duration" && (extended || referenced):
			if seconds, ok := refusal.Seconds(); ok && learnedLength(cfg, model, limit) != int(seconds) {
				generation.Learn(cfg, xaiconfig.Name, model, func(l *generation.Model) {
					if l.Extra == nil {
						l.Extra = map[string]any{}
					}
					l.Extra[limit] = seconds
				})
				continue
			}
		case refused && attempt == 0 && shaping.Teach(cfg, xaiconfig.Name, model, payload, refusal, field):
			continue
		}
		said := generation.Message(status, raw)
		return call.Fail(fmt.Sprintf("xAI submit failed (%d): %s", status, strs.Filled(said, generation.Status(status, bearer.Shown+"/videos/"+endpoint).Error())),
			"api_error"), nil
	}
	var submitted map[string]any
	if err := json.Unmarshal(raw, &submitted); err != nil {
		return generation.Result{}, err
	}
	id := strings.TrimSpace(fmt.Sprint(submitted["request_id"]))
	if submitted["request_id"] == nil || id == "" {
		return generation.Result{}, fmt.Errorf("xAI video response did not include request_id")
	}
	safeID, err := validVideoID(id)
	if err != nil {
		return generation.Result{}, err
	}
	var reply map[string]any
	state, finished := "queued", false
	for waited := time.Duration(0); waited < pollFor; waited += pollEvery {
		status, raw, err := sendWithHeaders(ctx, cfg.Getenv, http.MethodGet, bearer.BaseURL+"/videos/"+safeID, s.routeHeaders(cfg, bearer), nil, 30*time.Second)
		if err != nil {
			return generation.Result{}, httpx.Said(err, bearer.BaseURL, bearer.Shown)
		}
		if status < 200 || status > 299 {
			return generation.Result{}, generation.Status(status, bearer.Shown+"/videos/"+safeID)
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			return generation.Result{}, err
		}
		state = strings.ToLower(generation.Text(reply, "status"))
		if ended[state] {
			finished = true
			break
		}
		job.Report(-1, "xAI video status: "+strs.Filled(strings.ReplaceAll(state, "_", " "), "queued"))
		select {
		case <-ctx.Done():
			return generation.Result{}, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
	if !finished {
		return call.Fail(fmt.Sprintf("Timed out waiting for xAI video request after %ds", int(pollFor.Seconds())), "timeout"), nil
	}
	if made := generation.Text(reply, "model"); made != "" {
		call.Model = made
	}
	if state != "done" {
		message := generation.Text(generation.Object(reply)["error"], "message")
		if message == "" {
			message = generation.Text(reply, "message")
		}
		failed := generation.Call{Provider: xaiconfig.Name, Model: model, Prompt: call.Prompt}
		return failed.Fail(strs.Filled(message, fmt.Sprintf("xAI video request ended with status '%s'", state)), "xai_"+state), nil
	}
	video := generation.Object(reply["video"])
	output := generation.Object(video["file_output"])
	stored, temporary := generation.Text(output, "public_url"), generation.Text(video, "url")
	address := strs.Filled(stored, temporary)
	if address == "" {
		return call.Fail("xAI video request completed without a video URL", "empty_response"), nil
	}
	shaping.Worked(cfg, xaiconfig.Name, model, generation.Video, time.Since(started))
	extra := map[string]any{"request_id": submitted["request_id"], "operation": operation, "storage_enabled": st.enabled}
	if resolution, ok := payload["resolution"]; ok {
		extra["resolution"] = resolution
	}
	if notice != "" {
		extra["storage_notice"] = notice
	}
	if stored != "" {
		extra["public_url"] = stored
		if temporary != "" && temporary != stored {
			extra["temporary_url"] = temporary
		}
	}
	for _, key := range fileOutput {
		if value, ok := output[key]; ok {
			extra[key] = value
		}
	}
	if usage := reply["usage"]; usage != nil {
		extra["usage"] = usage
	}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	if call.Aspect == "" {
		call.Aspect = generation.DefaultVideoAspect
	}
	made := call.Made(address, modality, extra)
	if seconds, ok := payload["duration"].(int); ok {
		made.Duration = seconds
	}
	if d, ok := video["duration"].(float64); ok && d != 0 {
		made.Duration = int(d)
	}
	return made, nil
}

// validVideoID rejects empty or path-traversing xAI video request IDs and returns a URL-path-escaped segment.
func validVideoID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\?#%\r\n") {
		return "", fmt.Errorf("xAI returned an invalid video request_id %q", id)
	}
	return url.PathEscape(id), nil
}

// send executes an xAI videos API request without following redirects so credentials never leave the xAI host.
func send(ctx context.Context, env httpx.Env, method, address, key string, body []byte, limit time.Duration) (int, []byte, error) {
	return sendWithHeaders(ctx, env, method, address, headers(key), body, limit)
}

// sendWithHeaders executes an xAI videos API request with precomputed headers without following redirects.
func sendWithHeaders(ctx context.Context, env httpx.Env, method, address string, hdrs map[string]string, body []byte, limit time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return 0, nil, err
	}
	for name, value := range hdrs {
		request.Header.Set(name, value)
	}
	if method == http.MethodPost {
		request.Header.Set("x-idempotency-key", uuid.NewString())
	}
	transport := httpx.Transport(env).Clone()
	transport.ResponseHeaderTimeout, transport.TLSHandshakeTimeout = limit, limit
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return response.StatusCode, nil, fmt.Errorf("xAI returned a redirect (HTTP %d). Redirects are blocked to protect xAI credentials.", response.StatusCode)
	}
	raw, err := generation.Idle(response.Body, limit, cancel)
	return response.StatusCode, raw, err
}
