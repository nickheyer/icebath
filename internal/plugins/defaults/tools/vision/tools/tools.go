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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	visionconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/vision/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Names of the tools, which their views in the window name too
const (
	Image = "vision_analyze"
	Video = "video_analyze"
)

// Loaded is the main model's message for an image loaded into its own context. The window shows the loaded picture with it.
const Loaded = "Image loaded into your context, so you can see it natively now. Use your built-in vision to answer the user."

const (
	// maxPayload is the largest image data URL sent to a route while no refusal stated the route's own limit.
	maxPayload = 20 << 20
	// retryPayload is the size an image is shrunk to after a route refused it as too large without stating its limit.
	retryPayload = 5 << 20
	// maxVideo is the largest video data URL sent to a route while no refusal stated the route's own limit.
	maxVideo = 50 << 20
	// margin is a shrunk image's target share of a stated limit, so the encoded request stays below the limit.
	margin = 0.95
	// Images remembered per session and image for the looks limit
	remembered = 4096
)

// limits is what a route's refusals taught about the images and videos its model accepts. A field is 0 while no refusal stated it.
type limits struct {
	// Payload is the route's data URL limit, in bytes.
	Payload int `json:"payload,omitempty"`
	// Side is the route's image side limit, in pixels.
	Side int `json:"side,omitempty"`
}

// taught saves the limits that refusals taught, per route, in the profile's cache folder.
var taught = listing.Learned[limits]{File: "vision_limits.json"}

// pixelCeiling finds an image side limit that a refusal states in pixels.
var pixelCeiling = regexp.MustCompile(`(?i)([0-9][0-9,]{1,6})\s*(?:px|pixels?)\b`)

// routeKey returns the storage key for a route's limits: its provider, model, address and account.
func routeKey(route provider.Route) string {
	return listing.Key(route.Provider, route.Model, route.BaseURL, route.Account)
}

// limitsOf returns the route's saved limits. ok is false when the route has no model, because only a model has saved limits.
func limitsOf(cfg *config.Config, route provider.Route) (limits, bool) {
	if route.Model == "" {
		return limits{}, false
	}
	return taught.Get(cfg, routeKey(route)), true
}

// learn saves the limits that the route's refusal states, and returns the route's limits. A limit that the refusal does not state is not
// changed.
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
	if m := pixelCeiling.FindStringSubmatch(refusal.Message); m != nil {
		if side, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil && side > 0 {
			stated.Side = side
		}
	}
	if stated != known {
		taught.Update(cfg, routeKey(route), func(saved *limits) { *saved = stated })
	}
	return stated
}

// taskRoute returns the first route for the helper task's calls. Its model is empty when the task has no route.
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

// sizeHints are the words in a provider error that say the image or payload was too large.
var sizeHints = []string{"too large", "payload", "413", "content_too_large", "request_too_large", "exceeds", "size limit"}

// rule explains a failed analysis to the model. The first rule with words that the error contains applies.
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
	// workers has a slot for each piece of processor-heavy image work, with the slot count from the setting
	mu      sync.Mutex
	workers chan struct{}
	// looks counts each image's loads in a session, oldest first
	looks []look
	// log records every analysis in the profile's logs folder while the debug log is on
	log *tools.Journal
	// guard has the tools with guards that refuse files a model must not read, such as credential stores
	guard *tools.Registry
	// terminal has the sessions' command environments, where the programs that draw an SVG run
	terminal *terminal.Terminal
}

type look struct {
	session, image string
	count          int
}

func Register(registry *tools.Registry, host *terminal.Terminal) {
	registry.Register(&registrant{log: &tools.Journal{Name: "vision_tools"}, guard: registry, terminal: host})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name:    Image,
			Toolset: "vision",
			Title:   "Look",
			About:   "Look at an image from a file or a web address",
			Group:   "Vision",
			Icon:    tools.IconRead,
			Subject: "image_url",
			Schema: tools.Schema("Load an image into the conversation so you can see it. Call it any time the user references an image, then answer from what you see.",
				[]string{"image_url", "question"}, map[string]any{
					"image_url": tools.Property("string", "Image URL (http/https), local file path, or data: URL to load."),
					"question":  tools.Property("string", "Your question or request about the image."),
					"region": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 4, "maxItems": 4,
						"description": "Optional [x1, y1, x2, y2] crop in ORIGINAL-image pixel coordinates, applied before any downscaling, so the crop keeps full " +
							"resolution. Load the full image first, then re-call with a region to zoom into small text or fine detail."},
				}),
			Handler:  r.vision,
			Effect:   tools.ReadOnly,
			Parallel: true,
			// With no session to judge by, the tool is there as far as anyone can tell
			Check: func(env *tools.Env) bool {
				return env.Aux == nil || env.Aux.NativeImages(context.Background()) || env.Aux.Resolves(context.Background(), visionconfig.Task)
			},
			Lacks: func(*tools.Env) string {
				return "It needs a model that sees images, for the agent or for image analysis."
			},
			Search: tools.Listed,
			// The results draw a card of the image looked at and what was seen in it, so they are never cut
			Preview: tools.Preview{Whole: true},
			Summary: imageSummary,
		},
		{
			Name:    Video,
			Toolset: "video",
			Title:   "Watch",
			About:   "Watch a video from a file or a web address",
			Group:   "Vision",
			Icon:    tools.IconRead,
			Subject: "video_url",
			Schema: tools.Schema("Analyze a video from a URL or local file path using a multimodal AI model. Sends the video to a model that accepts video "+
				"for understanding. Use this for video files, and vision_analyze for images. Supports mp4, webm, mov, avi, mkv, mpeg formats. "+
				"Note: large videos (>20 MB) may be slow, and a video over the model's size limit is refused.",
				[]string{"video_url", "question"}, map[string]any{
					"video_url": tools.Property("string", "Video URL (http/https) or local file path to analyze."),
					"question":  tools.Property("string", "Your specific question about the video. The AI will describe what happens in the video and answer your question."),
				}),
			Handler: r.video,
			Check: func(env *tools.Env) bool {
				return env.Config.GetBool(visionconfig.Video) && (env.Aux == nil || env.Aux.Resolves(context.Background(), visionconfig.VideoTask))
			},
			Lacks: func(env *tools.Env) string {
				if !env.Config.GetBool(visionconfig.Video) {
					return "Watching videos is off."
				}
				return "It needs a model that watches videos."
			},
			// The results draw a card of the video watched and what was seen in it, so they are never cut
			Preview: tools.Preview{Whole: true},
		},
	}
}

// Line a pruned result of an image look is kept as: the start of the question asked and the size of what came back
func imageSummary(args map[string]any, content string, length, _ int) string {
	return "[vision_analyze] '" + strs.Head(tools.SummaryText(args, "question", ""), 50) + "' (" + strs.Thousands(length) + " chars)" +
		tools.SummaryFailure(content)
}

// work runs processor-heavy work in one of the slots the setting allows.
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

// native loads an image into the main model's context, shrunk to the image budget for the session
func (r *registrant) native(ctx context.Context, call *tools.Call, raw, question, region any) string {
	source, ok := raw.(string)
	if !ok || strings.TrimSpace(source) == "" {
		return failure("image_url is required")
	}
	key := imageKey(call, source)
	limit := looks(call.Env)
	if limit > 0 {
		if refused := r.reserve(call.SessionID, key, limit); refused != "" {
			return refused
		}
	}
	loaded := false
	defer func() {
		if !loaded && limit > 0 {
			r.release(call.SessionID, key)
		}
	}()
	if ctx.Err() != nil {
		return failure("Interrupted")
	}
	data, mime, offset, cropped, err := r.prepare(ctx, call, source, region, true)
	if err != nil {
		var refused *prepError
		if errors.As(err, &refused) {
			return failure(refused.text)
		}
		return failure("Native vision failed: " + err.Error())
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
	result := work(r, call, func() resizedResult {
		out, kind, s, err := resize(data, mime, budget, known.Side, true)
		return resizedResult{out, kind, s, err}
	})
	if result.err != nil {
		return failure("Native vision failed: " + result.err.Error())
	}
	if size(len(result.data), result.mime) > ceiling {
		return failure(tooLarge(size(len(result.data), result.mime), ceiling))
	}
	if limit <= 0 {
		r.reserve(call.SessionID, key, 0)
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

// Image of the source made ready for a model: read, put in a format vision APIs read, checked whole when asked, and cut to the region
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

// Description of the image by the vision helper model, and the note on how it was scaled
func (r *registrant) describe(ctx context.Context, call *tools.Call, raw, region any, prompt string) (string, string, error) {
	source, ok := raw.(string)
	if !ok {
		return "", "", &prepError{"image_url is required"}
	}
	data, mime, offset, cropped, err := r.prepare(ctx, call, source, region, false)
	if err != nil {
		return "", "", err
	}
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

// resizedResult is a resize's image, or its error.
type resizedResult struct {
	data  []byte
	mime  string
	scale *scale
	err   error
}

func (r resizedResult) unpack() ([]byte, string, *scale, error) {
	return r.data, r.mime, r.scale, r.err
}

// request returns a helper task call about one image or video, with the vision temperature.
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

// analyze returns an image or video analysis in the model's format, with a failure explained from its error text.
func (r *registrant) analyze(ctx context.Context, call *tools.Call, kind, source, prompt string, stage func() (string, string, error)) string {
	if ctx.Err() != nil {
		return failure("Interrupted")
	}
	model := r.model(call, kind)
	entry := map[string]any{"parameters": map[string]any{kind + "_url": source, "user_prompt": strs.Clip(prompt, 200), "model": model}, "success": false}
	analysis, scaled, err := stage()
	var body any
	if err != nil {
		// A failure shows its reason alone, never the picture a stage made before it failed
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
		// When the settings do not set a model, the template's {model} is the task's first model, otherwise the vision model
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
	r.log.Record(call.Env.Config, visionconfig.Debug, kind+"_analyze_tool", entry)
	out, _ := json.MarshalIndent(body, "", "  ")
	return string(out)
}

// model returns the analysis model in its written form, every ${NAME} kept, or empty when icebath picks. The debug log and a failure show
// it, never a variable's value.
func (r *registrant) model(call *tools.Call, kind string) string {
	key := func(task string) string {
		return strings.TrimSpace(cast.ToString(call.Env.Config.Written(auxiliary.Task{Name: task}.Key(auxiliaryconfig.Model))))
	}
	if kind == "video" {
		return cmp.Or(key(visionconfig.VideoTask), key(visionconfig.Task))
	}
	return key(visionconfig.Task)
}

// looks returns the session's image load limit. Zero lets the session load images freely.
func looks(env *tools.Env) int {
	if env.Delegated != nil {
		return max(env.Config.GetInt(visionconfig.SubagentLooks), 0)
	}
	return max(env.Config.GetInt(visionconfig.MaxCallsPerImage), 0)
}

// reserve counts the image's load in the session, and refuses a load over the limit. A limit of 0 only counts.
func (r *registrant) reserve(session, key string, limit int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, seen := range r.looks {
		if seen.session != session || seen.image != key {
			continue
		}
		if limit > 0 && seen.count >= limit {
			return failure(fmt.Sprintf("vision_analyze refused: this image has already been loaded into context %s in this session (region crops from the same "+
				"file count too), and every native load re-sends the full image on each later API call. Answer from what you can already see, or ask the user. "+
				"(limit %d)", strs.Count(seen.count, "time"), limit))
		}
		r.looks[i].count++
		return ""
	}
	r.looks = append(r.looks, look{session: session, image: key, count: 1})
	if len(r.looks) > remembered {
		r.looks = r.looks[len(r.looks)-remembered:]
	}
	return ""
}

// Takes back a load counted for an image that did not load
func (r *registrant) release(session, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, seen := range r.looks {
		if seen.session == session && seen.image == key && seen.count > 0 {
			r.looks[i].count--
		}
	}
}

// imageKey returns a loaded image's identity: a data URL's hash, a URL without its fragment, otherwise the file's full path.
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

// thumbnail returns an image's thumbnail as a data URL that the window draws with the call's result. It is empty when the image is unreadable.
func thumbnail(data []byte) string {
	small, mime := tools.Thumbnail(data)
	if small == nil {
		return ""
	}
	return generation.DataURL(mime, small)
}

// failure returns the tool's failure in the model's format.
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

// oversized reports whether the image's longest side is over the side limit in pixels.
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

// text returns an argument's text: a string directly, and anything else as JSON.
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

// Groups returns the image and video tools' group, with the vision section as its options.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Vision", Sections: []string{visionconfig.Key}, Order: 50}}
}
