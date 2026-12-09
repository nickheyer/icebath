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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaimodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const codexNoAuth = "No Codex/ChatGPT OAuth credentials available. Sign in with your ChatGPT account under OpenAI in /providers."

// codexTypes lists the picture types the edits endpoint accepts as data URLs.
var codexTypes = strs.Set("image/png", "image/jpeg", "image/gif", "image/webp")

// codex returns the Codex sign-in route. It is false without a sign-in that has a token.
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

// codexFailure is a refused request to the Codex images endpoint: its status and its whole body.
type codexFailure struct {
	status int
	body   string
}

func (f *codexFailure) Error() string {
	return fmt.Sprintf("Codex images API returned HTTP %d: %s", f.status, summary([]byte(f.body)))
}

// drawCodex draws or edits through the Codex backend's native images endpoints and keeps the picture in the cache. With no model set
// the request goes without one, and the endpoint's refusal teaches the models it accepts.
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
			notes = append(notes, fmt.Sprintf("%s supplied but this model accepts %d, so the extras were dropped", strs.Count(len(picked), "image"), most))
			picked = picked[:most]
		}
		var images []any
		for _, data := range picked {
			if most := shaping.LargestImage(cfg, openaiconfig.CodexAlias, model); most > 0 && int64(len(data)) > most {
				return call.Fail(fmt.Sprintf("A source image is over the %s limit the Codex images API accepts.", strs.Size(float64(most))), "invalid_image_input")
			}
			images = append(images, map[string]any{"image_url": generation.DataURL(generation.Sniff(data), data)})
		}
		var status int
		var err error
		reply, id, status, err = postCodex(ctx, cfg.Getenv, route, body, images)
		if status == 401 && route.Keeper != nil && route.Keeper.Recover != nil {
			// A sign-in the backend refused is renewed, or the next account taken, and the call made once more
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
				return call.Fail("The ChatGPT images endpoint needs a model and did not list the models it accepts: "+refusal.Message+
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
		return call.Fail("The Codex images API returned data that is not a picture.", "invalid_response")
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

// codexInput returns the bytes of a source the edits endpoint takes: a URL fetched under the private address rules, a data URL decoded, a
// local file read. Only picture types that the endpoint accepts pass.
func codexInput(ctx context.Context, job *generation.Job, source string) ([]byte, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, errors.New("Blank image input")
	}
	data, _, err := job.Read(ctx, source)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("Image input is empty: " + source)
	}
	if !codexTypes[generation.Sniff(data)] {
		return nil, errors.New("Image input is not a PNG, JPEG, GIF or WebP picture: " + source)
	}
	return data, nil
}

// postCodex posts to images/edits when there are pictures, to images/generations otherwise, through the environment's proxy. It returns
// the reply, the backend's id for the request, and the status of a failed request. The client never follows a redirect, because the
// request carries the ChatGPT sign-in and the account headers, which belong only to the Codex address. A redirect answer fails with its
// status.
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
	identity := openaimodels.Headers(route.APIKey, base)
	for name, value := range identity {
		request.Header.Set(name, value)
	}
	for name, value := range route.Headers {
		request.Header.Set(name, value)
	}
	route.KeyForm().Set(request.Header, route.APIKey)
	// The official Codex service takes requests only with icebath's own identity, so it goes over any header that replaced it
	if provider.OfficialCodex(base) {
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
		return nil, "", response.StatusCode, fmt.Errorf("The Codex images API answered with a redirect, HTTP %d. icebath sends the "+
			"ChatGPT sign-in only to the Codex address and does not follow a redirect.", response.StatusCode)
	}
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, "", 0, err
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

// summary returns an error body's full message, otherwise the full body.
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

// pixels returns the width x height of a PNG, null for anything else.
func pixels(raw []byte) any {
	if len(raw) < 24 || string(raw[:8]) != "\x89PNG\r\n\x1a\n" || string(raw[12:16]) != "IHDR" {
		return nil
	}
	return fmt.Sprintf("%dx%d", binary.BigEndian.Uint32(raw[16:20]), binary.BigEndian.Uint32(raw[20:24]))
}
