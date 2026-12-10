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

// Extra metadata keys attached to listed LM Studio models.
const (
	// Model architecture, format, parameter string, quantization, and disk size.
	ExtraArchitecture = "architecture"
	ExtraFormat       = "format"
	ExtraParameters   = "parameters"
	ExtraQuantization = "quantization"
	ExtraSize         = "size_bytes"
	// True when at least one instance is currently loaded.
	ExtraLoaded = "loaded"
)

// listing implements models.Lister using LM Studio's /api/v1/models endpoint.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{lmstudioconfig.Name}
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

// ProbeServer detects whether an unclaimed local endpoint implements LM Studio's API.
func (listing) ProbeServer(ctx context.Context, cfg *config.Config, base string, headers map[string]string) (string, bool, bool) {
	status, _, _, err := models.ProbeGet(ctx, cfg, Root(base)+"/api/v1/models", headers, 2*time.Second, false)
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

// List returns all models reported by LM Studio with context limits and capabilities.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	root := Root(route.BaseURL)
	if root == "" {
		return nil, false
	}
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	maps.Copy(headers, route.ModelsKeyForm().Headers(route.APIKey))
	maps.Copy(headers, route.Headers)
	data, err := models.GetJSON(models.Routed(ctx, env.Config, route), env.Config, root+"/api/v1/models", 5*time.Second, headers)
	if err != nil {
		return nil, false
	}
	reply, _ := data.(map[string]any)
	items, ok := reply["models"].([]any)
	if !ok {
		log.Debug().Str("url", route.Address.Put(root)+"/api/v1/models").Msg("LM Studio response missing models array")
		return nil, false
	}
	return models.Rows(items, Read), true
}

// Read extracts model facts and metadata from a single LM Studio model item.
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
	// LM Studio uses "off" for toggle-off and "on" for toggle-on without effort levels.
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
		// Do not populate Efforts when only a toggle is present.
		facts.Reasoning.Efforts = nil
	}
	if lead := strings.ToLower(text(reasoning["default"])); lead != "" && lead != "on" && lead != "off" {
		facts.Reasoning.Default = lead
	}
	facts.Reasoning.Mandatory = facts.Reasoning.Takes && !facts.Reasoning.Toggle
}

// loadedWindow returns the first loaded instance's context_length, or 0 if none.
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

// words extracts normalized lowercase strings from a decoded JSON array.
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

// whole converts a positive JSON float64 to int, returning 0 otherwise.
func whole(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}
