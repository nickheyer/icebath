package generate

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shaping"
	openaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/openai/config"
	openaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const codexNoAuth = "No Codex/ChatGPT OAuth credentials available. Sign in with your ChatGPT account under OpenAI in /providers."

// codexTypes reports whether media is an image MIME type the Codex edits endpoint accepts.
func codexTypes(media string) bool {
	switch media {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// codex resolves the ChatGPT OAuth route for Codex image requests.
func (s *Services) codex(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	var getenv func(string) string
	if cfg != nil {
		getenv = cfg.Getenv
	}
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if instance.Spec.Name != openaiprovider.Name {
				return provider.Route{}, false
			}
			if route, err := s.creds.Route(ctx, instance, "", nil); err == nil && route.Auth == provider.AuthOAuth {
				route.BaseURL = openaiprovider.CodexBase(route.BaseURL, getenv)
				return route, true
			}
		}
		return provider.Route{}, false
	}
	route, ok := s.creds.KindAuth(ctx, s.providers, cfg, openaiprovider.Name, provider.AuthOAuth)
	if !ok {
		return provider.Route{}, false
	}
	route.BaseURL = openaiprovider.CodexBase(route.BaseURL, getenv)
	return route, true
}

// codexFailure represents an HTTP error response from the Codex images endpoint.
type codexFailure struct {
	status int
	body   string
}

func (f *codexFailure) Error() string {
	return fmt.Sprintf("Codex images API returned HTTP %d: %s", f.status, summary([]byte(f.body)))
}

// drawCodex generates or edits an image via the Codex images API and caches the result locally.
func (s *Services) drawCodex(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	if prompt == "" {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	route, ok := s.codex(ctx, cfg)
	if !ok {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail(codexNoAuth, "auth_required")
	}
	list := codexList()
	model := strings.TrimSpace(request.Model)
	chosen := model == ""
	if chosen {
		model = generation.Default(ctx, cfg, list, nil)
	}
	call := generation.Call{Provider: openaiconfig.Name, Model: model, Prompt: prompt, Aspect: aspect}
	var sources [][]byte
	for _, source := range request.Sources(-1) {
		data, err := codexInput(ctx, job, source)
		if err != nil {
			return call.Fail("Invalid image input for Codex image editing: "+err.Error(), "invalid_image_input")
		}
		sources = append(sources, data)
	}
	started := time.Now()
	var reply map[string]any
	var body map[string]any
	var id string
	var notes []string
	used := 0
	for attempt := 0; ; attempt++ {
		known := generation.Known(cfg, openaiconfig.CodexAlias, generation.Model{ID: model})
		asked, note := quality(cfg, openaiconfig.Quality, known)
		notes = nil
		if note != "" {
			notes = append(notes, note)
		}
		sent, cut := shaping.Prompt(known, prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", known.Prompt))
		}
		body = map[string]any{"prompt": sent, "n": 1, "size": generation.Size(aspect, known.Sizes)}
		if model != "" {
			body["model"] = model
		}
		if asked != "" {
			body["quality"] = asked
		}
		shaping.Apply(known, body)
		picked := sources
		if most := known.References; most > 0 && len(picked) > most {
			notes = append(notes, fmt.Sprintf("%s supplied, this model accepts at most %d, so extra images were dropped", strs.Count(len(picked), "image"), most))
			picked = picked[:most]
		}
		var images []any
		for _, data := range picked {
			if most := shaping.LargestImage(cfg, openaiconfig.CodexAlias, model); most > 0 && int64(len(data)) > most {
				return call.Fail(fmt.Sprintf("Source image exceeds the %s limit accepted by the Codex images API.", strs.Size(float64(most))), "invalid_image_input")
			}
			images = append(images, map[string]any{"image_url": generation.DataURL(generation.Sniff(data), data)})
		}
		var status int
		var err error
		reply, id, status, err = postCodex(ctx, cfg.Getenv, route, body, images)
		if status == 401 && route.Keeper != nil && route.Keeper.Recover != nil {
			// Refresh OAuth credentials or rotate accounts on 401 and retry once.
			if renewed, ok := route.Keeper.Recover(ctx, &provider.APIError{Provider: route.Provider, Model: model, StatusCode: status, Message: err.Error()}); ok {
				route = renewed
				reply, id, _, err = postCodex(ctx, cfg.Getenv, route, body, images)
			}
		}
		if err == nil {
			used = len(images)
			break
		}
		var refused *codexFailure
		if errors.As(err, &refused) && attempt == 0 {
			refusal, field, ok := shaping.Read(refused.status, refused.body, body)
			switch {
			case ok && field == "model" && len(refusal.Accepted) > 0:
				generation.Taught(cfg, list, generation.Image, refusal.Accepted)
				if chosen {
					model, call.Model = refusal.Accepted[0], refusal.Accepted[0]
					continue
				}
			case ok && field == "model" && model == "":
				return call.Fail("The ChatGPT images endpoint requires a model and did not return an allowlist: "+refusal.Message+
					" Set Model (image_gen.openai.model) in /images.", "no_model_available")
			case ok && field == "model":
				generation.Refuse(cfg, openaiconfig.CodexAlias, model, "model", "")
			case ok && shaping.Teach(cfg, openaiconfig.CodexAlias, model, body, refusal, field):
				continue
			}
		}
		log.Debug().Err(err).Msg("Codex image generation failed")
		return call.Fail("OpenAI image generation via Codex auth failed: "+err.Error(), "api_error")
	}
	if made := generation.Text(reply, "model"); made != "" && model == "" {
		call.Model = made
	}
	b64 := ""
	if data := generation.List(reply, "data"); len(data) > 0 {
		b64 = generation.Text(data[0], "b64_json")
	}
	if b64 == "" {
		return call.Fail("The Codex images API response did not contain any image data", "empty_response")
	}
	raw, err := generation.Base64(b64)
	if err != nil {
		return call.Fail("Could not save image to cache: "+err.Error(), "io_error")
	}
	kind := generation.Sniff(raw)
	if kind == "" {
		return call.Fail("Codex images API returned invalid image data.", "invalid_response")
	}
	path, err := job.Save(generation.Image, raw, "openai_codex_"+strs.Filled(call.Model, "image"), shaping.Extension(kind))
	if err != nil {
		return call.Fail("Could not save image to cache: "+err.Error(), "io_error")
	}
	shaping.Worked(cfg, openaiconfig.CodexAlias, call.Model, generation.Image, time.Since(started))
	modality := "text"
	if used > 0 {
		modality = "image"
	}
	extra := map[string]any{"size": body["size"], "quality": strs.Nullable(text(body["quality"])), "input_image_count": used,
		"requested_size": body["size"], "pixel_size": pixels(raw), "reported_quality": reply["quality"], "reported_size": reply["size"],
		"imagegen_request_id": strs.Nullable(id)}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	return call.Made(path, modality, extra)
}

// codexInput loads and validates a source image for Codex editing, accepting only supported image MIME types.
func codexInput(ctx context.Context, job *generation.Job, source string) ([]byte, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, errors.New("empty image input")
	}
	data, _, err := job.Read(ctx, source)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("Image input is empty: " + source)
	}
	if !codexTypes(generation.Sniff(data)) {
		return nil, errors.New("image input must be PNG, JPEG, GIF, or WebP: " + source)
	}
	return data, nil
}

// postCodex sends a generation or edit request to the Codex images API without following redirects so credentials never leave the Codex host.
func postCodex(ctx context.Context, env httpx.Env, route provider.Route, body map[string]any, images []any) (map[string]any, string, int, error) {
	path := "images/generations"
	payload := body
	if len(images) > 0 {
		payload = make(map[string]any, len(body)+1)
		for key, value := range body {
			payload[key] = value
		}
		payload["images"], path = images, "images/edits"
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, "", 0, err
	}
	base := openaiprovider.CodexBase(route.BaseURL, env)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/"+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, "", 0, err
	}
	identity := openaiprovider.CodexHeaders(route.APIKey, base)
	for name, value := range identity {
		request.Header.Set(name, value)
	}
	for name, value := range route.Headers {
		request.Header.Set(name, value)
	}
	route.KeyForm().Set(request.Header, route.APIKey)
	// Enforce official Codex identity headers over any custom route overrides.
	if openaiprovider.IsCodexBackend(base) {
		for name, value := range identity {
			request.Header.Set(name, value)
		}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-codex-image-turn-id", uuid.NewString())
	transport := httpx.Transport(env).Clone()
	transport.DialContext = httpx.Dialing(&net.Dialer{Timeout: 30 * time.Second})
	transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout, transport.ForceAttemptHTTP2 = 30*time.Second, 300*time.Second, true
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 300 * time.Second, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, "", 0, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, "", response.StatusCode, fmt.Errorf("Codex images API returned a redirect (HTTP %d). Redirects are blocked to protect "+
			"ChatGPT credentials.", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, generation.MaxReply+1))
	if err != nil {
		return nil, "", 0, err
	}
	if len(raw) > generation.MaxReply {
		return nil, "", 0, &generation.TooLarge{Most: generation.MaxReply}
	}
	if response.StatusCode >= 400 {
		return nil, "", response.StatusCode, &codexFailure{status: response.StatusCode, body: string(raw)}
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, "", 0, err
	}
	if reply == nil {
		return nil, "", 0, errors.New("Codex images API returned a non-object body")
	}
	return reply, strings.Join(response.Header.Values("x-codex-imagegen-request-id"), ", "), 0, nil
}

// summary extracts error.message from a JSON error body, falling back to the raw body.
func summary(raw []byte) string {
	var reply struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &reply) == nil && strings.TrimSpace(reply.Error.Message) != "" {
		return strings.TrimSpace(reply.Error.Message)
	}
	return string(raw)
}

// pixels returns "WxH" for PNG data or nil otherwise.
func pixels(raw []byte) any {
	if len(raw) < 24 || string(raw[:8]) != "\x89PNG\r\n\x1a\n" || string(raw[12:16]) != "IHDR" {
		return nil
	}
	return fmt.Sprintf("%dx%d", binary.BigEndian.Uint32(raw[16:20]), binary.BigEndian.Uint32(raw[20:24]))
}
