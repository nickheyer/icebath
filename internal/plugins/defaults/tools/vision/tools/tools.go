package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	visionconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/vision/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tool names registered by the vision package.
const (
	Image = "vision_analyze"
	Video = "video_analyze"
)

// Loaded is returned to the model when an image is attached natively to its context.
const Loaded = "Image loaded into your context, so you can see it natively now. Use your built-in vision to answer the user."

const (
	// maxPayload is the default maximum image data URL size sent to a route.
	maxPayload = 20 << 20
	// retryPayload is the fallback target size when a route rejects an oversized image without specifying a limit.
	retryPayload = 5 << 20
	// maxVideo is the default maximum video data URL size sent to a route.
	maxVideo = 50 << 20
	// margin scales stated payload limits slightly downward so encoded requests stay under the ceiling.
	margin = 0.95
	// remembered caps the number of per-session image load counters tracked in memory.
	remembered = 4096
)

// limits stores media size constraints learned from provider error responses (0 means unknown).
type limits struct {
	// Payload is the route's data URL limit, in bytes.
	Payload int `json:"payload,omitempty"`
	// Side is the route's image side limit, in pixels.
	Side int `json:"side,omitempty"`
}

// taught persists learned route limits per profile.
var taught = listing.Learned[limits]{File: "vision_limits.json"}

// pixelCeiling extracts pixel dimension limits from provider error messages, compiled on first use.
var pixelCeiling = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)([0-9][0-9,]{1,6})\s*(?:px|pixels?)\b`) })

// routeKey builds the cache key for a provider route.
func routeKey(route provider.Route) string {
	return listing.Key(route.Provider, route.Model, route.BaseURL, route.Account)
}

// limitsOf returns saved limits for route, or false if route has no model.
func limitsOf(cfg *config.Config, route provider.Route) (limits, bool) {
	if route.Model == "" {
		return limits{}, false
	}
	return taught.Get(cfg, routeKey(route)), true
}

// learn parses size limits from err and updates the cached limits for route.
func learn(cfg *config.Config, route provider.Route, err error) limits {
	known, ok := limitsOf(cfg, route)
	if !ok {
		return known
	}
	refusal := listing.Read(0, err.Error())
	stated := known
	if bytes, ok := refusal.Bytes(); ok && bytes > 0 {
		stated.Payload = int(bytes)
	}
	if m := pixelCeiling().FindStringSubmatch(refusal.Message); m != nil {
		if side, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil && side > 0 {
			stated.Side = side
		}
	}
	if stated != known {
		taught.Update(cfg, routeKey(route), func(saved *limits) { *saved = stated })
	}
	return stated
}

// taskRoute returns the primary route for an auxiliary task, or a zero Route if unconfigured.
func taskRoute(ctx context.Context, call *tools.Call, task string) provider.Route {
	if call.Env.Aux == nil {
		return provider.Route{}
	}
	route, err := call.Env.Aux.Route(ctx, task)
	if err != nil {
		return provider.Route{}
	}
	return route
}

// sizeHints matches provider error substrings indicating an oversized payload.
var sizeHints = []string{"too large", "payload", "413", "content_too_large", "request_too_large", "exceeds", "size limit"}

// rule maps matching provider error substrings to a model-facing explanation template.
type rule struct {
	hints    []string
	template string
}

var billing = rule{[]string{"402", "insufficient", "payment required", "credits", "billing"},
	"Insufficient credits or payment required. Please top up your API provider account and try again. Error: {e}"}

var imageRules = []rule{billing,
	{[]string{"does not support", "not support image", "content_policy", "multimodal", "unrecognized request argument", "image input"},
		"{model} does not support vision or our request was not accepted by the server. Error: {e}"},
	{[]string{"invalid_request", "image_url"},
		"The vision API rejected the image. This can happen when the image is in an unsupported format, corrupted, or still too large after auto-resize. Try a smaller JPEG/PNG and retry. Error: {e}"},
}

var videoRules = []rule{billing,
	{[]string{"does not support", "not support video", "content_policy", "multimodal", "unrecognized request argument", "video input", "video_url"},
		"{model} does not support video analysis or the request was rejected. Ensure the video task uses a model that accepts video input. Error: {e}"},
	{sizeHints, "The video is too large for the API. Try compressing or trimming the video. Error: {e}"},
}

type registrant struct {
	// workers bounds concurrent CPU-heavy image decode and resize operations.
	mu      sync.Mutex
	workers chan struct{}
	// loaded counts native image loads per session and image.
	loaded loads
	// log records debug analysis entries when tools.vision.debug is enabled.
	log *tools.Journal
	// guard enforces file read restrictions against sensitive files.
	guard *tools.Registry
	// terminal supplies session command environments for running SVG rasterizers.
	terminal *terminal.Terminal
}

func Register(registry *tools.Registry, host *terminal.Terminal) {
	registry.Register(&registrant{log: &tools.Journal{Name: "vision_tools"}, guard: registry, terminal: host})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name:     Image,
			Toolset:  "vision",
			Title:    "Look",
			About:    "Analyze or load an image from a file or URL",
			Group:    "Vision",
			Icon:     tools.IconRead,
			Subject:  "image_url",
			ViewKind: tools.ViewMediaImage,
			Schema: tools.Schema("Load an image into the conversation so you can see it. Call it any time the user references an image, then answer from what you see.",
				[]string{"image_url", "question"}, map[string]any{
					"image_url": tools.Property("string", "Image URL (http/https), local file path, or data: URL to load."),
					"question":  tools.Property("string", "Your question or request about the image."),
					"region": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 4, "maxItems": 4,
						"description": "Optional [x1, y1, x2, y2] crop in ORIGINAL-image pixel coordinates, applied before any downscaling, so the crop keeps full " +
							"resolution. Load the full image first, then re-call with a region to zoom into small text or fine detail."},
				}),
			// Loading an image natively needs no question.
			Guides:   []string{"question"},
			Handler:  r.vision,
			Returns:  lookReturns(),
			Effect:   tools.ReadOnly,
			Parallel: true,
			// A hosted profile reads its media only inside its own sandbox and only into memory.
			Sandboxed: true,
			// Assume availability when no auxiliary router is present (e.g. schema inspection).
			Check: func(env *tools.Env) bool {
				return env.Aux == nil || env.Aux.NativeImages(context.Background()) || env.Aux.Resolves(context.Background(), visionconfig.Task)
			},
			Lacks: func(*tools.Env) string {
				return "Requires a vision-capable main or auxiliary model."
			},
			Search: tools.Listed,
			// Preserve full output for UI card rendering.
			Preview: tools.Preview{Whole: true},
			Summary: imageSummary,
		},
		{
			Name:     Video,
			Toolset:  "video",
			Title:    "Watch",
			About:    "Analyze a video from a file or URL",
			Group:    "Vision",
			Icon:     tools.IconRead,
			Subject:  "video_url",
			ViewKind: tools.ViewMediaVideo,
			Schema: tools.Schema("Analyze a video from a URL or local file path using a multimodal AI model. Sends the video to a model that accepts video "+
				"for understanding. Use this for video files, and vision_analyze for images. Supports mp4, webm, mov, avi, mkv, mpeg formats. "+
				"Note: large videos (>20 MB) may be slow, and a video over the model's size limit is refused.",
				[]string{"video_url", "question"}, map[string]any{
					"video_url": tools.Property("string", "Video URL (http/https) or local file path to analyze."),
					"question":  tools.Property("string", "Your specific question about the video. The AI will describe what happens in the video and answer your question."),
				}),
			// Without a question the video is described in full.
			Guides:    []string{"question"},
			Handler:   r.video,
			Returns:   lookReturns(),
			Sandboxed: true,
			Check: func(env *tools.Env) bool {
				return env.Config.GetBool(visionconfig.Video) && (env.Aux == nil || env.Aux.Resolves(context.Background(), visionconfig.VideoTask))
			},
			Lacks: func(env *tools.Env) string {
				if !env.Config.GetBool(visionconfig.Video) {
					return "Video analysis is disabled."
				}
				return "Requires an auxiliary model that supports video."
			},
			// Preserve full output for UI card rendering.
			Preview: tools.Preview{Whole: true},
		},
	}
}

// imageSummary formats the one-line summary for a pruned vision_analyze result.
func imageSummary(args map[string]any, content string, length, _ int) string {
	return "[vision_analyze] '" + strs.Head(tools.SummaryText(args, "question", ""), 50) + "' (" + strs.Thousands(length) + " chars)" +
		tools.SummaryFailure(content)
}

// work executes CPU-heavy image work bounded by the configured concurrency semaphore.
func work[T any](r *registrant, call *tools.Call, run func() T) T {
	wanted := max(call.Env.Config.GetInt(auxiliary.Task{Name: visionconfig.Task}.Key(visionconfig.MaxConcurrency)), 1)
	r.mu.Lock()
	if cap(r.workers) != wanted {
		r.workers = make(chan struct{}, wanted)
	}
	slots := r.workers
	r.mu.Unlock()
	slots <- struct{}{}
	defer func() { <-slots }()
	return run()
}

func (r *registrant) vision(ctx context.Context, call *tools.Call) string {
	var args struct {
		ImageURL any `json:"image_url"`
		Question any `json:"question"`
		Region   any `json:"region"`
	}
	if err := json.Unmarshal([]byte(cmp.Or(call.RawArgs, "{}")), &args); err != nil {
		return tools.ErrorResult(err)
	}
	source, _ := args.ImageURL.(string)
	if call.Env.Aux != nil && call.Env.Aux.NativeImages(ctx) {
		return r.native(ctx, call, args.ImageURL, args.Question, args.Region)
	}
	prompt := "Fully describe and explain everything about this image, then answer the following question:\n\n" + text(args.Question)
	return r.analyze(ctx, call, "image", source, prompt, func() (string, string, error) {
		return r.describe(ctx, call, args.ImageURL, args.Region, prompt)
	})
}

// native attaches an image directly to the main model's context within the configured byte budget.
func (r *registrant) native(ctx context.Context, call *tools.Call, raw, question, region any) string {
	source, ok := raw.(string)
	if !ok || strings.TrimSpace(source) == "" {
		return failure("image_url is required")
	}
	key := imageKey(call, source)
	turn := attached(ctx, call)
	if region == nil && turn.keys[key] {
		return already()
	}
	limit := looks(call.Env)
	if limit > 0 {
		if refused := r.loaded.reserve(call.SessionID, key, limit); refused != "" {
			return refused
		}
	}
	loaded := false
	defer func() {
		if !loaded && limit > 0 {
			r.loaded.release(call.SessionID, key)
		}
	}()
	if ctx.Err() != nil {
		return failure("Interrupted")
	}
	data, mime, offset, cropped, err := r.prepare(ctx, call, source, region, true)
	if err == nil {
		call.Note("image_size_bytes", len(data))
	}
	if err != nil {
		var refused *prepError
		if errors.As(err, &refused) {
			return failure(refused.text)
		}
		return failure("Native vision failed: " + err.Error())
	}
	// The same pixels may ride the message under a name the handles do not give, so compare content too.
	if region == nil && turn.digests[sha256.Sum256(data)] {
		return already()
	}
	budget := min(max(call.Env.Config.GetInt(visionconfig.EmbedTargetBytes), 64<<10), 4<<20)
	var main provider.Route
	if call.Env.Aux != nil {
		main = call.Env.Aux.Main
	}
	known, _ := limitsOf(call.Env.Config, main)
	ceiling := cmp.Or(known.Payload, maxPayload)
	if known.Payload > 0 {
		budget = min(budget, int(float64(known.Payload)*margin))
	}
	side := embedSide
	if known.Side > 0 {
		side = min(side, known.Side)
	}
	result := work(r, call, func() resizedResult {
		out, kind, s, err := resize(data, mime, budget, side, true)
		return resizedResult{out, kind, s, err}
	})
	if result.err != nil {
		return failure("Native vision failed: " + result.err.Error())
	}
	if size(len(result.data), result.mime) > ceiling {
		return failure(tooLarge(size(len(result.data), result.mime), ceiling))
	}
	if limit <= 0 {
		r.loaded.reserve(call.SessionID, key, 0)
	}
	loaded = true
	call.Media = append(call.Media, &sessionsv1.Media{MimeType: result.mime, Data: result.data})
	call.Display = thumbnail(result.data)
	answer := Loaded
	if q := strings.TrimSpace(text(question)); q != "" {
		answer += "\n\nQuestion: " + q
	}
	if scaled := note(result.scale, offset, cropped); scaled != "" {
		answer += "\n\nNote: " + scaled
	}
	return answer
}

// prepare loads, normalizes, optionally validates, and crops an image.
func (r *registrant) prepare(ctx context.Context, call *tools.Call, source string, region any, check bool) ([]byte, string, image.Point, bool, error) {
	data, mime, err := r.resolve(ctx, call, source)
	if err != nil {
		return nil, "", image.Point{}, false, err
	}
	if data, mime, err = r.normalize(ctx, call, data, mime); err != nil {
		return nil, "", image.Point{}, false, err
	}
	if check {
		if err := work(r, call, func() error { return validate(data, mime) }); err != nil {
			return nil, "", image.Point{}, false, err
		}
	}
	if region == nil {
		return data, mime, image.Point{}, false, nil
	}
	cut, offset, err := crop(data, mime, region)
	if err != nil {
		return nil, "", image.Point{}, false, err
	}
	return cut, "image/png", offset, true, nil
}

// describe sends the prepared image to the vision auxiliary model and returns the analysis and scale note.
func (r *registrant) describe(ctx context.Context, call *tools.Call, raw, region any, prompt string) (string, string, error) {
	source, ok := raw.(string)
	if !ok {
		return "", "", &prepError{"image_url is required"}
	}
	data, mime, offset, cropped, err := r.prepare(ctx, call, source, region, false)
	if err != nil {
		return "", "", err
	}
	call.Note("image_size_bytes", len(data))
	call.Display = thumbnail(data)
	if call.Env.Aux == nil {
		return "", "", errors.New("no auxiliary model is configured for vision")
	}
	route := taskRoute(ctx, call, visionconfig.Task)
	known, _ := limitsOf(call.Env.Config, route)
	var scaled *scale
	shrink := func(budget, side int) error {
		var err error
		data, mime, scaled, err = work(r, call, func() resizedResult {
			out, kind, s, err := resize(data, mime, budget, side, false)
			return resizedResult{out, kind, s, err}
		}).unpack()
		return err
	}
	ceiling := cmp.Or(known.Payload, maxPayload)
	if over := size(len(data), mime) > ceiling; over || known.Side > 0 && oversized(data, mime, known.Side) {
		budget := int(float64(ceiling) * margin)
		if over && known.Payload == 0 {
			budget = retryPayload
		}
		if err := shrink(budget, known.Side); err != nil {
			return "", "", err
		}
		if size(len(data), mime) > ceiling {
			return "", "", errors.New(tooLarge(size(len(data), mime), ceiling))
		}
	}
	request := r.request(call, visionconfig.Task, prompt, &sessionsv1.Media{MimeType: mime, Data: data})
	analysis, err := call.Env.Aux.Complete(ctx, request)
	if err != nil {
		if !hinted(err, append(sizeHints, "image_url", "invalid_request")) {
			return "", "", err
		}
		stated := learn(call.Env.Config, route, err)
		budget := retryPayload
		if stated.Payload > 0 {
			budget = int(float64(stated.Payload) * margin)
		}
		if size(len(data), mime) <= budget && !(stated.Side > 0 && oversized(data, mime, stated.Side)) {
			return "", "", err
		}
		if err := shrink(budget, stated.Side); err != nil {
			return "", "", err
		}
		request.Messages = auxiliary.Prompt("", prompt, &sessionsv1.Media{MimeType: mime, Data: data})
		if analysis, err = call.Env.Aux.Complete(ctx, request); err != nil {
			return "", "", err
		}
	}
	if analysis == "" {
		if analysis, err = call.Env.Aux.Complete(ctx, request); err != nil {
			return "", "", err
		}
	}
	return analysis, note(scaled, offset, cropped), nil
}

// resizedResult holds the output of an image resize operation.
type resizedResult struct {
	data  []byte
	mime  string
	scale *scale
	err   error
}

func (r resizedResult) unpack() ([]byte, string, *scale, error) {
	return r.data, r.mime, r.scale, r.err
}

// request constructs an auxiliary completion request for image or video analysis.
func (r *registrant) request(call *tools.Call, task, prompt string, media *sessionsv1.Media) auxiliary.Request {
	temperature := auxiliary.VisionTemperature(call.Env.Config)
	return auxiliary.Request{Task: task, Messages: auxiliary.Prompt("", prompt, media), Temperature: &temperature}
}

func (r *registrant) video(ctx context.Context, call *tools.Call) string {
	var args struct {
		VideoURL any `json:"video_url"`
		Question any `json:"question"`
	}
	if err := json.Unmarshal([]byte(cmp.Or(call.RawArgs, "{}")), &args); err != nil {
		return tools.ErrorResult(err)
	}
	source := text(args.VideoURL)
	prompt := "Fully describe and explain everything happening in this video, including visual content, motion, audio cues, text overlays, and scene " +
		"transitions. Then answer the following question:\n\n" + text(args.Question)
	return r.analyze(ctx, call, "video", source, prompt, func() (string, string, error) {
		if _, ok := args.VideoURL.(string); !ok {
			return "", "", errors.New("Invalid video source. Provide an HTTP/HTTPS URL or a valid local file path.")
		}
		data, mime, err := r.materialize(ctx, call, source)
		if err != nil {
			return "", "", err
		}
		call.Note("video_size_bytes", len(data))
		if call.Env.Aux == nil {
			return "", "", errors.New("no auxiliary model is configured for vision")
		}
		route := taskRoute(ctx, call, visionconfig.VideoTask)
		known, _ := limitsOf(call.Env.Config, route)
		ceiling := cmp.Or(known.Payload, maxVideo)
		if payload := size(len(data), mime); payload > ceiling {
			return "", "", fmt.Errorf("Video too large for API: base64 payload is %.1f MB (limit %.0f MB). Compress or trim the video and retry.", megabytes(payload), megabytes(ceiling))
		}
		request := r.request(call, visionconfig.VideoTask, prompt, &sessionsv1.Media{MimeType: mime, Data: data})
		analysis, err := call.Env.Aux.Complete(ctx, request)
		if err != nil && hinted(err, sizeHints) {
			learn(call.Env.Config, route, err)
		}
		if err == nil && analysis == "" {
			analysis, err = call.Env.Aux.Complete(ctx, request)
		}
		return analysis, "", err
	})
}

// analyze runs a media analysis stage, logs debug telemetry, and formats the JSON response.
func (r *registrant) analyze(ctx context.Context, call *tools.Call, kind, source, prompt string, stage func() (string, string, error)) string {
	if ctx.Err() != nil {
		return failure("Interrupted")
	}
	model := r.model(call, kind)
	entry := map[string]any{"parameters": map[string]any{kind + "_url": source, "user_prompt": strs.Clip(prompt, 200), "model": model}, "success": false}
	analysis, scaled, err := stage()
	var body any
	if err != nil {
		// Clear any thumbnail generated before the failure.
		call.Display = ""
		message := fmt.Sprintf("Error analyzing %s: %s", kind, err)
		template := fmt.Sprintf("There was a problem with the request and the %s could not be analyzed. Error: {e}", kind)
		rules := imageRules
		if kind == "video" {
			rules = videoRules
		}
		for _, rule := range rules {
			if hinted(err, rule.hints) {
				template = rule.template
				break
			}
		}
		// Fall back to the resolved task model or a generic label when no explicit model is configured.
		named := model
		if named == "" {
			task := visionconfig.Task
			if kind == "video" {
				task = visionconfig.VideoTask
			}
			named = cmp.Or(taskRoute(ctx, call, task).Model, "The vision model")
		}
		entry["error"] = message
		body = struct {
			Success  bool   `json:"success"`
			Error    string `json:"error"`
			Analysis string `json:"analysis"`
		}{false, message, strings.ReplaceAll(strings.ReplaceAll(template, "{e}", err.Error()), "{model}", named)}
	} else {
		entry["success"], entry["analysis_length"] = true, len([]rune(analysis))
		if analysis == "" {
			analysis = fmt.Sprintf("There was a problem with the request and the %s could not be analyzed.", kind)
		}
		if scaled != "" {
			analysis = "[" + scaled + "] " + analysis
		}
		body = struct {
			Success   bool   `json:"success"`
			Analysis  string `json:"analysis"`
			ScaleNote string `json:"scale_note,omitempty"`
		}{true, analysis, scaled}
	}
	// A hosted profile's media never lands in this computer's debug logs.
	if !call.Env.Hosted() {
		r.log.Record(call.Env.Config, visionconfig.Debug, kind+"_analyze_tool", entry)
	}
	out, _ := json.MarshalIndent(body, "", "  ")
	return string(out)
}

// model returns the configured unexpanded model string (preserving ${NAME} placeholders), or "".
func (r *registrant) model(call *tools.Call, kind string) string {
	key := func(task string) string {
		return strings.TrimSpace(cast.ToString(call.Env.Config.Written(auxiliary.Task{Name: task}.Key(auxiliaryconfig.Model))))
	}
	if kind == "video" {
		return cmp.Or(key(visionconfig.VideoTask), key(visionconfig.Task))
	}
	return key(visionconfig.Task)
}

// imageKey returns a canonical identifier for an image source.
func imageKey(call *tools.Call, source string) string {
	source = strings.TrimSpace(source)
	switch {
	case strings.HasPrefix(source, "data:"):
		sum := sha256.Sum256([]byte(source))
		return "data:" + hex.EncodeToString(sum[:])[:32]
	case strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://"):
		if parsed, err := url.Parse(source); err == nil {
			parsed.Fragment = ""
			return "url:" + parsed.String()
		}
		return "url:" + source
	}
	if len(source) >= 7 && strings.EqualFold(source[:7], "file://") {
		source = source[7:]
	}
	path := home(source)
	if !filepath.IsAbs(path) {
		path = filepath.Join(call.Env.Cwd, path)
	}
	return "file:" + fsx.Resolved(path)
}

// thumbnail encodes an image thumbnail as a data URL for display, or "" on failure.
func thumbnail(data []byte) string {
	small, mime := tools.Thumbnail(data)
	if small == nil {
		return ""
	}
	return generation.DataURL(mime, small)
}

// lookReturns is the shape of a vision_analyze or video_analyze result when a vision model looked for the session's model. A model
// that sees images itself gets the image with a text note instead, which is not JSON.
func lookReturns() map[string]any {
	return tools.Returned("", []string{"success", "analysis"}, map[string]any{
		"success":    tools.Property("boolean", "True when the vision model answered."),
		"analysis":   tools.Property("string", "The vision model's answer, or why it could not answer."),
		"scale_note": tools.Property("string", "How the image was scaled or cut before it was looked at."),
		"error":      tools.Property("string", "Why the vision model could not answer."),
	})
}

// failure formats a JSON tool error response.
func failure(message string) string {
	out, _ := json.Marshal(struct {
		Error   string `json:"error"`
		Success bool   `json:"success"`
	}{message, false})
	return string(out)
}

func tooLarge(payload, ceiling int) string {
	return fmt.Sprintf("Image too large for vision API: base64 payload is %.1f MB (limit %.0f MB) even after resizing. Compress the image manually and retry.",
		megabytes(payload), megabytes(ceiling))
}

// oversized reports whether either image dimension exceeds side pixels.
func oversized(data []byte, mime string, side int) bool {
	w, h, known := dimensions(data, mime)
	return known && max(w, h) > side
}

func megabytes(n int) float64 { return float64(n) / (1 << 20) }

func hinted(err error, hints []string) bool {
	text := strings.ToLower(err.Error())
	for _, hint := range hints {
		if strings.Contains(text, hint) {
			return true
		}
	}
	return false
}

// text converts a tool argument to string, JSON-encoding non-string values.
func text(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	}
	out, _ := json.Marshal(value)
	return string(out)
}

// Groups registers the Vision tool group and its settings section.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Vision", Sections: []string{visionconfig.Key}, Order: 50}}
}
