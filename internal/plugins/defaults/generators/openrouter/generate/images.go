package generate

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	requestLimit = 300 * time.Second
	connectLimit = 20 * time.Second
	rowsLimit    = 10 * time.Second
	label        = "OpenRouter"
)

// preferences lists the exact ratios for each picture shape, best first. The first is asked for while no listing or refusal states the
// ratios a model takes.
var preferences = map[string][]string{
	"landscape": {"16:9", "3:2", "4:3", "5:4", "21:9", "2:1", "19.5:9", "20:9", "4:1", "8:1"},
	"portrait":  {"9:16", "2:3", "3:4", "4:5", "9:21", "1:2", "9:19.5", "9:20", "1:4", "1:8"},
	"square":    {"1:1"},
}

var extensions = map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/jpg": "jpg", "image/webp": "webp", "image/gif": "gif", "image/svg+xml": "svg"}

// imageList returns OpenRouter's image models for the route: every Image API model, then the model listing's models that state image
// output, each with every listed field.
func (s *Services) imageList(cfg *config.Config, route provider.Route) generation.Listing {
	return generation.Listing{Service: openrouterconfig.Name, Name: "image", Source: []string{route.BaseURL, route.APIKey},
		Read: func(ctx context.Context) ([]generation.Model, error) { return readImages(ctx, cfg, route) }}
}

// authorized returns the read headers with the route's key, when the route has a key.
func authorized(route provider.Route) map[string]string {
	if route.APIKey == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + route.APIKey}
}

// readImages reads OpenRouter's Image API listing and its model listing. An Image API model is drawn there, and any other model through
// chat. A reply in an unknown shape is logged and gives an empty list.
func readImages(ctx context.Context, cfg *config.Config, route provider.Route) ([]generation.Model, error) {
	var rows []generation.Model
	seen := map[string]bool{}
	var failures []error
	for _, source := range []struct{ path, surface string }{{"/images/models", "images"}, {"/models", "chat"}} {
		reply, err := generation.Get(ctx, cfg.Getenv, route.BaseURL+source.path, authorized(route), rowsLimit)
		if err != nil {
			failures = append(failures, httpx.Said(err, route.BaseURL, route.Shown()))
			continue
		}
		items := generation.List(reply, "data")
		if items == nil {
			failures = append(failures, listing.Unexpected(label, route.Shown()+source.path, reply))
			continue
		}
		for _, raw := range items {
			item := generation.Object(raw)
			facts, ok := models.Listed(item)
			if !ok || seen[facts.ID] || source.surface == "chat" && !slices.Contains(facts.Outputs, "image") {
				continue
			}
			seen[facts.ID] = true
			row := shaping.Model(facts)
			row.Kind = generation.Image
			row.Title = cmp.Or(row.Title, generation.Text(item, "name"))
			row.Strengths = generation.Text(item, "description")
			shaping.Fill(item, &row)
			row.Extra["surface"] = source.surface
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil, cmp.Or(errors.Join(failures...), errors.New("OpenRouter does not list any image models"))
	}
	return rows, nil
}

// known returns the model's known facts: its listing row and the lessons from its refusals.
func known(ctx context.Context, cfg *config.Config, list generation.Listing, model string) generation.Model {
	rows, _ := generation.Listed(ctx, cfg, list, false)
	if row, ok := generation.FindModel(rows, model); ok {
		return row
	}
	return generation.Known(cfg, openrouterconfig.Name, generation.Model{ID: model})
}

// stated returns the values that the model's listing row or its refusals state for a request field, nil while none do.
func stated(row generation.Model, field string) []string {
	switch field {
	case "aspect_ratio":
		if len(row.Aspects) > 0 {
			return row.Aspects
		}
	case "resolution":
		if len(row.Resolutions) > 0 {
			return row.Resolutions
		}
	case "quality":
		if len(row.Qualities) > 0 {
			return row.Qualities
		}
	}
	return enumIn(row.Extra, field, 0)
}

// enumIn finds, anywhere in a listing row's fields, the values listed under a key that names the request field: a list, or an object's
// enum, values or options.
func enumIn(fields map[string]any, field string, depth int) []string {
	if depth > 3 {
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		if strings.Contains(strings.ToLower(key), field) {
			if texts := listing.Texts(value); len(texts) > 0 {
				return texts
			}
			object := generation.Object(value)
			for _, inner := range []string{"enum", "values", "options", "supported", "allowed"} {
				if texts := listing.Texts(object[inner]); len(texts) > 0 {
					return texts
				}
			}
		}
		if object := generation.Object(value); object != nil {
			if found := enumIn(object, field, depth+1); len(found) > 0 {
				return found
			}
		}
	}
	return nil
}

// supports reports whether the model's listing states that it takes a request field, and whether the listing states its fields at all.
func supports(row generation.Model, field string) (bool, bool) {
	listed, stated := row.Extra["supported_parameters"].([]any)
	if !stated {
		return false, false
	}
	return slices.Contains(listing.Texts(listed), field), true
}

// text returns a text setting, blank counting as unset.
func text(cfg *config.Config, key string) string {
	return strings.TrimSpace(cfg.GetString(key))
}

// whole returns a number setting, and false while it is empty and left to the model.
func whole(cfg *config.Config, key string) (int, bool) {
	return cfg.GetInt(key), cfg.Present(key)
}

// ratio returns the exact ratio to request: the forced setting when the model accepts it, otherwise the shape's best ratio that the model
// accepts. While the model's ratios are unstated, it is the shape's first ratio. Each change is noted.
func ratio(shape string, aspects []string, forced string, notes *[]string) string {
	if forced != "" {
		if len(aspects) == 0 || slices.Contains(aspects, forced) {
			return forced
		}
		*notes = append(*notes, fmt.Sprintf("requested aspect_ratio '%s' is unsupported by this model, so the '%s' mapping was used instead", forced, shape))
	}
	best := preferences[shape]
	if len(best) == 0 {
		best = preferences["square"]
	}
	if len(aspects) == 0 {
		return best[0]
	}
	for _, candidate := range best {
		if slices.Contains(aspects, candidate) {
			return candidate
		}
	}
	if slices.Contains(aspects, "auto") {
		return "auto"
	}
	return aspects[0]
}

// imagePayload returns an Image API request with every setting checked against the model's listed and learned facts, and notes about
// dropped settings. A field with unstated values is sent, and its refusal teaches the values.
func imagePayload(cfg *config.Config, row generation.Model, prompt, shape string, refs []string) (map[string]any, []string) {
	var notes []string
	sent, cut := shaping.Prompt(row, prompt)
	if cut {
		notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", row.Prompt))
	}
	payload := map[string]any{"model": row.ID, "prompt": sent}
	payload["aspect_ratio"] = ratio(shape, stated(row, "aspect_ratio"), text(cfg, openrouterconfig.AspectRatio), &notes)
	for _, knob := range []struct{ name, key string }{{"resolution", openrouterconfig.Resolution}, {"quality", openrouterconfig.Quality},
		{"background", openrouterconfig.Background}, {"output_format", openrouterconfig.OutputFormat}} {
		value := text(cfg, knob.key)
		if value == "" {
			continue
		}
		if takes, known := supports(row, knob.name); known && !takes {
			notes = append(notes, fmt.Sprintf("'%s' is not supported by this model, so it was dropped", knob.name))
			continue
		}
		if allowed := stated(row, knob.name); len(allowed) > 0 && !slices.Contains(allowed, value) {
			notes = append(notes, fmt.Sprintf("'%s=%s' is not valid for this model (accepts %s), so it was dropped", knob.name, value, strings.Join(allowed, ", ")))
			continue
		}
		payload[knob.name] = value
	}
	for _, knob := range []struct{ name, key string }{{"output_compression", openrouterconfig.OutputCompression}, {"seed", openrouterconfig.Seed}} {
		value, set := whole(cfg, knob.key)
		if !set {
			continue
		}
		if takes, known := supports(row, knob.name); known && !takes {
			notes = append(notes, fmt.Sprintf("'%s' is not supported by this model, so it was dropped", knob.name))
			continue
		}
		payload[knob.name] = value
	}
	if count := cfg.GetInt(openrouterconfig.Count); count > 1 {
		payload["n"] = count
	}
	if len(refs) > 0 {
		usable := refs
		if most := row.References; most > 0 && len(usable) > most {
			notes = append(notes, fmt.Sprintf("%s supplied but this model accepts %d, so the extras were dropped", strs.Count(len(refs), "reference image"), most))
			usable = usable[:most]
		}
		var parts []any
		for _, u := range usable {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
		}
		payload["input_references"] = parts
	}
	shaping.Apply(row, payload)
	return payload, notes
}

// rawBody returns a failed reply's whole body, so that a refusal's fields are read.
func rawBody(_ int, body []byte) string { return string(body) }

// issue is one thing a refusal refused: what it says, and the request field it is about.
type issue struct {
	refusal listing.Refusal
	field   string
}

// issues returns the refused parts of a request: each validation error issue, with its accepted values and its stated limit, otherwise
// the reply as one refusal. It is empty when the failure does not refuse the request's shape.
func issues(status int, raw string, sent map[string]any) []issue {
	if !shaping.Shaping(status) {
		return nil
	}
	var parsed any
	json.Unmarshal([]byte(raw), &parsed)
	object := generation.Object(generation.Object(parsed)["error"])
	var out []issue
	if message, _ := object["message"].(string); object["name"] == "ZodError" && message != "" {
		var listed []map[string]any
		if json.Unmarshal([]byte(message), &listed) == nil {
			for _, item := range listed {
				var path []string
				for _, part := range generation.List(item, "path") {
					path = append(path, fmt.Sprint(part))
				}
				said := generation.Text(item, "message")
				r := listing.Read(status, said)
				r.Field = strings.Join(path, ".")
				for _, key := range []string{"options", "values", "expected"} {
					if accepted := listing.Texts(item[key]); len(accepted) > 0 {
						r.Accepted = accepted
						break
					}
				}
				if most, ok := item["maximum"].(float64); ok {
					r.Ceiling, r.Unit = most, ""
					if generation.Text(item, "type") == "array" {
						r.Unit = "items"
					}
				}
				out = append(out, issue{refusal: r, field: shaping.Base(r.Field)})
			}
		}
	}
	if len(out) == 0 {
		if r, field, ok := shaping.Read(status, raw, sent); ok {
			out = append(out, issue{refusal: r, field: field})
		}
	}
	return out
}

// learn saves each issue's lessons about the model and reports whether a lesson is new. A refused model is marked as refused.
func learn(cfg *config.Config, model string, sent map[string]any, found []issue) bool {
	taught := false
	for _, one := range found {
		if one.field == "model" {
			generation.Refuse(cfg, openrouterconfig.Name, model, "model", "")
			continue
		}
		taught = shaping.Teach(cfg, openrouterconfig.Name, model, sent, one.refusal, one.field) || taught
	}
	return taught
}

// imageAPIMessage returns a failed Image API reply's error message, a validation error's issues, otherwise the full body.
func imageAPIMessage(status int, body []byte) string {
	fallback := strings.TrimSpace(fmt.Sprintf("%d %s", status, http.StatusText(status)))
	var parsed any
	if json.Unmarshal(body, &parsed) != nil {
		return strs.Filled(string(body), fallback)
	}
	node := generation.Object(parsed)["error"]
	if text, ok := node.(string); ok && strings.TrimSpace(text) != "" {
		return strings.TrimSpace(text)
	}
	object, ok := node.(map[string]any)
	if !ok {
		if parsed != nil {
			compact, _ := json.Marshal(parsed)
			return string(compact)
		}
		return fallback
	}
	message, _ := object["message"].(string)
	if object["name"] == "ZodError" && message != "" {
		var listed []map[string]any
		if json.Unmarshal([]byte(message), &listed) != nil {
			return message
		}
		var parts []string
		for _, item := range listed {
			var path []string
			for _, p := range generation.List(item, "path") {
				path = append(path, fmt.Sprint(p))
			}
			parts = append(parts, strs.Filled(strings.Join(path, "."), "request")+": "+strs.Filled(generation.Text(item, "message"), "invalid"))
		}
		return strs.Filled(strings.Join(parts, ". "), message)
	}
	if strings.TrimSpace(message) != "" {
		return strings.TrimSpace(message)
	}
	compact, _ := json.Marshal(object)
	return string(compact)
}

// extension returns a media type's file extension, the fallback for an unknown one.
func extension(kind, fallback string) string {
	base, _, _ := strings.Cut(kind, ";")
	if ext, ok := extensions[strings.ToLower(strings.TrimSpace(base))]; ok {
		return ext
	}
	return fallback
}

// slug returns a file name part for a model id.
func slug(model string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, model)
}

// references returns the references for OpenRouter: URLs directly, local files as data URLs, and the unreadable files in a separate list.
// A refused read fails.
func references(job *generation.Job, request generation.ImageRequest) (parts, unreadable []string, err error) {
	for _, ref := range strs.Unique(request.Sources(-1)) {
		if generation.Remote(ref) {
			parts = append(parts, ref)
			continue
		}
		if refusal := job.Unreadable(ref); refusal != "" {
			return nil, nil, &generation.Refusal{Text: refusal}
		}
		data, readErr := job.Local(ref)
		if readErr != nil {
			log.Debug().Msgf("could not read reference image %s: %v", ref, readErr)
			unreadable = append(unreadable, ref)
			continue
		}
		parts = append(parts, generation.DataURL(strs.Filled(generation.TypeOf(ref), "image/png"), data))
	}
	return parts, unreadable, nil
}

func requestHeaders(key string) map[string]string {
	headers := map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json"}
	for name, value := range provider.Attribution() {
		headers[name] = value
	}
	return headers
}

// surface returns the model's drawing endpoint: the forced setting, otherwise chat when the Image API refused the model, otherwise the
// Image API for a model in its listing, otherwise chat.
func surface(cfg *config.Config, row generation.Model) string {
	if forced := strings.ToLower(text(cfg, openrouterconfig.Surface)); forced == "images" || forced == "chat" {
		return forced
	}
	if learned, _ := generation.Learned(cfg, openrouterconfig.Name, row.ID).Extra["surface"].(string); learned != "" {
		return learned
	}
	if listed, _ := row.Extra["surface"].(string); listed != "" {
		return listed
	}
	return "chat"
}

// accessHint returns a hint for a model the account can't reach though its key is good, empty otherwise.
func accessHint(model string, status int, message string) string {
	low := strings.ToLower(message)
	gated := status == 402 || status == 403 || status == 404
	for _, marker := range []string{"no endpoints", "no allowed", "not a valid model", "data policy"} {
		gated = gated || strings.Contains(low, marker)
	}
	if !gated {
		return ""
	}
	return fmt.Sprintf("%s can't reach image model '%s' (%d): %s. Enable access to it in your %s account, or the user picks another OpenRouter "+
		"model with /images.", label, model, status, message, label)
}

// spent adds the cost and token count the reply reports.
func spent(extra map[string]any, reply any) {
	usage := generation.Object(generation.Object(reply)["usage"])
	if cost, ok := usage["cost"].(float64); ok {
		extra["cost_usd"] = cost
	}
	if total, ok := usage["total_tokens"].(float64); ok && total == float64(int64(total)) {
		extra["total_tokens"] = int64(total)
	}
}

// attempt is one request for a picture.
type attempt struct {
	model, prompt, shape string
	parts, unreadable    []string
	route                provider.Route
	list                 generation.Listing
}

// viaImages draws through images/generations. It reports whether the Image API does not have the model, so that chat is tried.
func (s *Services) viaImages(ctx context.Context, job *generation.Job, a attempt) (generation.Result, bool) {
	cfg := job.Config
	call := generation.Call{Provider: openrouterconfig.Name, Model: a.model, Prompt: a.prompt, Aspect: a.shape}
	limit := cfg.GetDuration(openrouterconfig.Timeout)
	var reply any
	var payload map[string]any
	var notes []string
	for try := 0; ; try++ {
		payload, notes = imagePayload(cfg, known(ctx, cfg, a.list, a.model), a.prompt, a.shape, a.parts)
		if len(a.unreadable) > 0 {
			notes = append([]string{"dropped " + strs.Count(len(a.unreadable), "unreadable reference image") + ": " + strings.Join(a.unreadable, ", ")}, notes...)
		}
		var failure *generation.Failure
		reply, failure = generation.Post(ctx, cfg.Getenv, a.route.BaseURL+"/images/generations", requestHeaders(a.route.APIKey), payload,
			min(connectLimit, limit), limit, label, rawBody)
		if failure == nil {
			break
		}
		if failure.Kind != "http" {
			failure = failure.Said(a.route.BaseURL, a.route.Shown())
			return call.Fail(failure.Error, failure.Type), false
		}
		said := imageAPIMessage(failure.Status, []byte(failure.Message))
		log.Error().Msgf("openrouter image API generation failed (%d) on %s: %s", failure.Status, a.model, said)
		switch failure.Status {
		case 401, 403:
			return call.Fail(fmt.Sprintf("%s rejected the API key (%d): %s", label, failure.Status, said), "auth_error"), false
		case 404:
			generation.Learn(cfg, openrouterconfig.Name, a.model, func(l *generation.Model) {
				if l.Extra == nil {
					l.Extra = map[string]any{}
				}
				l.Extra["surface"] = "chat"
			})
			return call.Fail(fmt.Sprintf("Model '%s' is not on the OpenRouter Image API: %s", a.model, said), "model_access"), true
		}
		if try == 0 && learn(cfg, a.model, payload, issues(failure.Status, failure.Message, payload)) {
			continue
		}
		if hint := accessHint(a.model, failure.Status, said); hint != "" {
			return call.Fail(hint, "model_access"), false
		}
		return call.Fail(fmt.Sprintf("%s image generation failed (%d): %s", label, failure.Status, said), "api_error"), false
	}
	route := a.route
	route.Model = a.model
	job.Record(route, generation.Object(reply)["usage"])
	entries := generation.List(reply, "data")
	if len(entries) == 0 {
		return call.Fail(fmt.Sprintf("%s did not return image data for '%s'.", label, a.model), "empty_response"), false
	}
	prefix := openrouterconfig.Name + "_" + slug(a.model)
	var saved []string
	for _, entry := range entries {
		var path string
		var err error
		switch {
		case generation.Text(entry, "b64_json") != "":
			path, err = job.Unpack(generation.Image, generation.Text(entry, "b64_json"), prefix, extension(generation.Text(entry, "media_type"), "png"))
		case generation.Text(entry, "url") != "":
			path, err = job.Download(ctx, generation.Image, generation.Text(entry, "url"), generation.Fetch{Prefix: prefix, Origin: a.route.BaseURL})
		}
		if err != nil {
			return call.Fail(fmt.Sprintf("Could not save generated image: %v", err), "io_error"), false
		}
		if path != "" {
			saved = append(saved, path)
		}
	}
	if len(saved) == 0 {
		return call.Fail(label+" response carried neither b64_json nor url.", "empty_response"), false
	}
	extra := map[string]any{"endpoint": "images/generations", "exact_aspect_ratio": payload["aspect_ratio"]}
	for _, key := range []string{"resolution", "quality", "background", "output_format", "seed"} {
		if value, ok := payload[key]; ok {
			extra[key] = value
		}
	}
	if n, ok := payload["n"]; ok {
		extra["count"] = n
	}
	if len(saved) > 1 {
		extra["additional_images"] = saved[1:]
	}
	modality := "text"
	if len(a.parts) > 0 {
		modality = "image"
		used, _ := payload["input_references"].([]any)
		extra["reference_images_used"] = len(used)
	}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	spent(extra, reply)
	return call.Made(saved[0], modality, extra), false
}

// viaChat draws through a chat request that answers with a picture.
func (s *Services) viaChat(ctx context.Context, job *generation.Job, a attempt) generation.Result {
	cfg := job.Config
	call := generation.Call{Provider: openrouterconfig.Name, Model: a.model, Prompt: a.prompt, Aspect: a.shape}
	var reply any
	var notes []string
	var usable []string
	var imageConfig map[string]any
	for try := 0; ; try++ {
		row := known(ctx, cfg, a.list, a.model)
		notes = nil
		if len(a.unreadable) > 0 {
			notes = append(notes, "dropped "+strs.Count(len(a.unreadable), "unreadable reference image")+": "+strings.Join(a.unreadable, ", "))
		}
		usable = a.parts
		if most := row.References; most > 0 && len(usable) > most {
			notes = append(notes, fmt.Sprintf("%s supplied but this model accepts %d, so the extras were dropped", strs.Count(len(usable), "reference image"), most))
			usable = usable[:most]
		}
		prompt, cut := shaping.Prompt(row, a.prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", row.Prompt))
		}
		content := []any{map[string]any{"type": "text", "text": prompt}}
		for _, u := range usable {
			content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
		}
		imageConfig = map[string]any{"aspect_ratio": ratio(a.shape, stated(row, "aspect_ratio"), text(cfg, openrouterconfig.AspectRatio), &notes)}
		shaping.Apply(row, imageConfig)
		payload := map[string]any{"model": a.model, "modalities": []any{"image", "text"}, "messages": []any{map[string]any{"role": "user", "content": content}},
			"image_config": imageConfig}
		var failure *generation.Failure
		reply, failure = generation.Post(ctx, cfg.Getenv, a.route.BaseURL+"/chat/completions", requestHeaders(a.route.APIKey), payload,
			requestLimit, requestLimit, label, rawBody)
		if failure == nil {
			break
		}
		failure = failure.Said(a.route.BaseURL, a.route.Shown())
		if failure.Kind != "http" {
			return call.Fail(failure.Error, failure.Type)
		}
		said := generation.Message(failure.Status, []byte(failure.Message))
		log.Error().Msgf("openrouter image gen failed (%d) on %s: %s", failure.Status, a.model, said)
		sent := map[string]any{"model": a.model, "aspect_ratio": imageConfig["aspect_ratio"], "image_url": usable}
		if try == 0 && learn(cfg, a.model, sent, issues(failure.Status, failure.Message, sent)) {
			continue
		}
		if hint := accessHint(a.model, failure.Status, said); hint != "" {
			return call.Fail(hint, "model_access")
		}
		return call.Fail(fmt.Sprintf("%s image generation failed (%d): %s", label, failure.Status, said), "api_error")
	}
	route := a.route
	route.Model = a.model
	job.Record(route, generation.Object(reply)["usage"])
	var images []string
	for _, choice := range generation.List(reply, "choices") {
		for _, image := range generation.List(generation.Object(choice)["message"], "images") {
			if u := generation.Text(generation.Object(image)["image_url"], "url"); u != "" {
				images = append(images, u)
			}
		}
	}
	if len(images) == 0 {
		return call.Fail(fmt.Sprintf("%s did not return an image. Ensure the model '%s' supports image output.", label, a.model), "empty_response")
	}
	prefix := openrouterconfig.Name + "_" + slug(a.model)
	var path string
	var err error
	if first := images[0]; strings.HasPrefix(first, "data:") {
		header, b64, _ := strings.Cut(first, ",")
		if strings.TrimSpace(b64) == "" {
			return call.Fail(fmt.Sprintf("%s returned an empty image data URI for '%s'.", label, a.model), "empty_response")
		}
		kind, _, _ := strings.Cut(strings.TrimPrefix(header, "data:"), ";")
		path, err = job.Unpack(generation.Image, b64, prefix, extension(kind, "png"))
	} else {
		path, err = job.Download(ctx, generation.Image, first, generation.Fetch{Prefix: prefix, Origin: a.route.BaseURL})
	}
	if err != nil {
		return call.Fail(fmt.Sprintf("Could not save generated image: %v", err), "io_error")
	}
	extra := map[string]any{"endpoint": "chat/completions", "exact_aspect_ratio": imageConfig["aspect_ratio"]}
	modality := "text"
	if len(usable) > 0 {
		modality = "image"
		extra["reference_images_used"] = len(usable)
	}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	spent(extra, reply)
	return call.Made(path, modality, extra)
}

// draw draws from text or with references with the model the settings choose, otherwise the first model OpenRouter lists, at the
// model's listed endpoint.
func (s *Services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	shape := generation.Aspect(request.Aspect)
	route, ok := s.route(ctx, cfg)
	if !ok {
		return generation.Call{Provider: openrouterconfig.Name, Aspect: shape}.Fail(
			fmt.Sprintf("No %s credentials found. Connect %s in /providers or set OPENROUTER_API_KEY.", label, label), "missing_api_key")
	}
	list := s.imageList(cfg, route)
	model := strings.TrimSpace(request.Model)
	if model == "" {
		var err error
		if model, err = generation.Choose(ctx, cfg, openrouterconfig.Model, list, shaping.Fits(cfg, openrouterconfig.Name, generation.Image)); err != nil {
			return generation.Call{Provider: openrouterconfig.Name, Prompt: request.Prompt, Aspect: shape}.Fail(err.Error(), "no_model_available")
		}
	}
	parts, unreadable, err := references(job, request)
	call := generation.Call{Provider: openrouterconfig.Name, Model: model, Prompt: request.Prompt, Aspect: shape}
	if err != nil {
		return call.Fail("Could not load reference image: "+err.Error(), "io_error")
	}
	if len(unreadable) > 0 && len(parts) == 0 {
		return call.Fail("Could not read the "+strs.Count(len(unreadable), "reference image")+" requested for editing: "+strings.Join(unreadable, ", ")+
			". Refusing to silently fall back to text-to-image.", "io_error")
	}
	a := attempt{model: model, prompt: request.Prompt, shape: shape, parts: parts, unreadable: unreadable, route: route, list: list}
	started := time.Now()
	var result generation.Result
	if surface(cfg, known(ctx, cfg, list, model)) == "images" {
		var chat bool
		if result, chat = s.viaImages(ctx, job, a); chat {
			log.Info().Msgf("The OpenRouter Image API does not have %s, so it is drawn through chat", model)
			result = s.viaChat(ctx, job, a)
		}
	} else {
		result = s.viaChat(ctx, job, a)
	}
	if result.OK {
		shaping.Worked(cfg, openrouterconfig.Name, model, generation.Image, time.Since(started))
	}
	return result
}

// imageTakes returns the configured image model's takes: picture edits unless its listing states text-only input, and the reference
// count that its listing or a refusal stated.
func (s *Services) imageTakes(cfg *config.Config) generation.ImageTakes {
	ctx, cancel := waiting()
	defer cancel()
	row := s.chosenImage(ctx, cfg)
	return generation.ImageTakes{Edits: shaping.Takes(row, "image"), References: shaping.References(row)}
}

// chosenImage returns the known facts for the configured image model, otherwise for OpenRouter's first listed model.
func (s *Services) chosenImage(ctx context.Context, cfg *config.Config) generation.Model {
	list := s.imageList(cfg, s.view(cfg))
	model := text(cfg, openrouterconfig.Model)
	if model == "" {
		model = generation.Default(ctx, cfg, list, shaping.Fits(cfg, openrouterconfig.Name, generation.Image))
	}
	return known(ctx, cfg, list, model)
}

// Offers returns the configured image model's values for a request field, from OpenRouter's listing or refusals.
func (s *Services) Offers(cfg *config.Config, field string) []config.Option {
	ctx, cancel := waiting()
	defer cancel()
	return shaping.Options(stated(s.chosenImage(ctx, cfg), field))
}
