package models

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Extra keys a listed row carries, for the API note.
const (
	// ExtraArchitecture is LM Studio's name for the model's architecture, ExtraFormat its file format, ExtraParameters its parameter
	// count as text, ExtraQuantization its quantization and ExtraSize its size on disk in bytes.
	ExtraArchitecture = "architecture"
	ExtraFormat       = "format"
	ExtraParameters   = "parameters"
	ExtraQuantization = "quantization"
	ExtraSize         = "size_bytes"
	// ExtraLoaded is true when LM Studio has the model loaded.
	ExtraLoaded = "loaded"
)

// listing reads LM Studio's own models listing.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

// Root strips trailing /api/v1, /api, or /v1 from an LM Studio server URL.
func Root(base string) string {
	root := strings.TrimRight(strings.TrimSpace(base), "/")
	for _, suffix := range []string{"/api/v1", "/api", "/v1"} {
		if strings.HasSuffix(root, suffix) {
			return strings.TrimRight(strings.TrimSuffix(root, suffix), "/")
		}
	}
	return root
}

// ProbeServer detects whether an unclaimed local endpoint speaks LM Studio's API.
func (listing) ProbeServer(ctx context.Context, cfg *config.Config, base, key string) (string, bool, bool) {
	status, _, _, err := models.ProbeGet(ctx, cfg, Root(base)+"/api/v1/models", models.Bearer(key), 2*time.Second, false)
	if err != nil {
		return "", false, models.ConnectTimeout(err)
	}
	if status == http.StatusOK {
		return "lm-studio", true, false
	}
	return "", false, false
}

// ListEndpoint lists models from an LM Studio endpoint using its native /api/v1/models response.
func (listing) ListEndpoint(ctx context.Context, cfg *config.Config, normalized string, headers map[string]string, serverKind string) ([]provider.Facts, bool, error) {
	if serverKind != "lm-studio" {
		return nil, false, nil
	}
	target := models.IPv4(Root(normalized)) + "/api/v1/models"
	status, body, ok, err := models.ProbeGet(ctx, cfg, target, headers, 10*time.Second, true)
	if err != nil {
		return nil, true, err
	}
	if !ok {
		return nil, true, &models.StatusError{Status: status, URL: target}
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, true, err
	}
	items, _ := payload["models"].([]any)
	return models.Rows(items, Read), true, nil
}

// List returns every model LM Studio has, with every fact its listing states: the loaded instance's window, the model's largest
// window, its abilities and its reasoning options.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != lmstudioconfig.Name {
		return nil, false
	}
	root := Root(route.BaseURL)
	if root == "" {
		return nil, false
	}
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	if token := strings.TrimSpace(route.APIKey); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	maps.Copy(headers, route.Headers)
	data, err := models.GetJSON(models.Routed(ctx, env.Config, route), env.Config, root+"/api/v1/models", 5*time.Second, headers)
	if err != nil {
		return nil, false
	}
	reply, _ := data.(map[string]any)
	items, ok := reply["models"].([]any)
	if !ok {
		log.Debug().Str("url", route.Address.Put(root)+"/api/v1/models").Msg("LM Studio's model list has no models array")
		return nil, false
	}
	return models.Rows(items, Read), true
}

// Read takes the facts that only LM Studio's listing states from one listed item.
func Read(item map[string]any, facts *provider.Facts) {
	facts.ID = cmp.Or(text(item["key"]), facts.ID)
	most := whole(item["max_context_length"])
	loaded := loadedWindow(item)
	facts.Window, facts.Largest = cmp.Or(loaded, most, facts.Window), 0
	if most > facts.Window {
		facts.Largest = most
	}
	extra := map[string]any{}
	for key, field := range map[string]string{ExtraArchitecture: "architecture", ExtraFormat: "format", ExtraParameters: "params_string"} {
		if value := text(item[field]); value != "" {
			extra[key] = value
		}
	}
	switch quantization := item["quantization"].(type) {
	case string:
		if strings.TrimSpace(quantization) != "" {
			extra[ExtraQuantization] = strings.TrimSpace(quantization)
		}
	case map[string]any:
		if name := text(quantization["name"]); name != "" {
			extra[ExtraQuantization] = name
		}
	}
	if size := whole(item["size_bytes"]); size > 0 {
		extra[ExtraSize] = size
	}
	if instances, ok := item["loaded_instances"].([]any); ok {
		extra[ExtraLoaded] = len(instances) > 0
	}
	if len(extra) > 0 {
		facts.Extra = extra
	}
	capabilities, _ := item["capabilities"].(map[string]any)
	reasoning, stated := capabilities["reasoning"].(map[string]any)
	if !stated {
		return
	}
	// LM Studio names reasoning off as off and a switch with no effort as on.
	facts.Reasoning = provider.Reasoning{Known: true}
	for _, option := range words(reasoning["allowed_options"]) {
		switch option {
		case "off":
			facts.Reasoning.Toggle = true
			option = "none"
		case "on":
			facts.Reasoning.Takes = true
			continue
		default:
			facts.Reasoning.Takes = true
		}
		if !slices.Contains(facts.Reasoning.Efforts, option) {
			facts.Reasoning.Efforts = append(facts.Reasoning.Efforts, option)
		}
	}
	if len(facts.Reasoning.Efforts) == 1 && facts.Reasoning.Efforts[0] == "none" {
		// A switch alone does not give an effort.
		facts.Reasoning.Efforts = nil
	}
	if lead := strings.ToLower(text(reasoning["default"])); lead != "" && lead != "on" && lead != "off" {
		facts.Reasoning.Default = lead
	}
	facts.Reasoning.Mandatory = facts.Reasoning.Takes && !facts.Reasoning.Toggle
}

// loadedWindow returns the model's first loaded instance window. It is 0 when no instance is loaded.
func loadedWindow(item map[string]any) int {
	instances, _ := item["loaded_instances"].([]any)
	for _, raw := range instances {
		instance, _ := raw.(map[string]any)
		settings, _ := instance["config"].(map[string]any)
		if n := whole(settings["context_length"]); n > 0 {
			return n
		}
	}
	return 0
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// words returns the non-empty lower case texts in a decoded list.
func words(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		if word := strings.ToLower(text(item)); word != "" {
			out = append(out, word)
		}
	}
	return out
}

// whole returns a positive whole number from a decoded JSON number, 0 otherwise.
func whole(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}
