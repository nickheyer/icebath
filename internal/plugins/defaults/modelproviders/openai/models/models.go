package models

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Facts.Extra keys that a Codex listing row fills. Each has the same-named listing field, unchanged, except FromCLI.
const (
	ExtraDescription      = "description"
	ExtraSupportedInAPI   = "supported_in_api"
	ExtraApplyPatchTool   = "apply_patch_tool_type"
	ExtraShellType        = "shell_type"
	ExtraToolMode         = "tool_mode"
	ExtraWebSearchTool    = "web_search_tool_type"
	ExtraTruncationPolicy = "truncation_policy"
	ExtraDefaultVerbosity = "default_verbosity"
	ExtraSupportVerbosity = "support_verbosity"
	ExtraReasoningSummary = "default_reasoning_summary"
	ExtraReasoningLevels  = "supported_reasoning_levels"
	ExtraUpgrade          = "upgrade"
	ExtraAccessPrograms   = "available_access_programs"
	ExtraAvailability     = "availability_nux"
	ExtraServiceTiers     = "service_tiers"
	ExtraSpeedTiers       = "additional_speed_tiers"
	ExtraTools            = "experimental_supported_tools"
	ExtraSearchTool       = "supports_search_tool"
	ExtraImageDetail      = "supports_image_detail_original"
	ExtraEffortUpdates    = "supports_reasoning_effort_updates"
	FromCLI               = "from_codex_cli"
)

var copied = []string{ExtraDescription, ExtraSupportedInAPI, ExtraApplyPatchTool, ExtraShellType, ExtraToolMode, ExtraWebSearchTool,
	ExtraTruncationPolicy, ExtraDefaultVerbosity, ExtraSupportVerbosity, ExtraReasoningSummary, ExtraReasoningLevels, ExtraUpgrade,
	ExtraAccessPrograms, ExtraAvailability, ExtraServiceTiers, ExtraSpeedTiers, ExtraTools, ExtraSearchTool, ExtraImageDetail,
	ExtraEffortUpdates}

var toolTypes = []string{ExtraApplyPatchTool, ExtraShellType, ExtraToolMode, ExtraWebSearchTool}

type lister struct{}

// Register registers both ChatGPT Codex listings (for OAuth accounts) and standard OpenAI API listings.
func Register(registry *models.Registry) {
	registry.Register(lister{})
	registry.Register(models.Listing{Provider: openaiconfig.Name})
}

func (lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != openaiconfig.Name || (route.Auth != provider.AuthOAuth && !provider.OfficialCodex(route.BaseURL)) {
		return nil, false
	}
	var getenv func(string) string
	if env.Config != nil {
		getenv = env.Config.Getenv
	}
	base := openaiconfig.CodexBase(route.BaseURL, getenv)
	if probeable(route.APIKey, base) {
		listed, err := entries(ctx, env.Config, route.APIKey, base)
		if err != nil {
			log.Debug().Err(err).Msg("The Codex model listing could not be read")
		}
		if rows := Rows(listed); len(rows) > 0 {
			return rows, true
		}
	}
	rows := cliRows(codexHome(env.Config))
	return rows, len(rows) > 0
}

// Rows returns every model's facts in a Codex listing's models array, in priority order with unranked models last.
func Rows(entries []any) []provider.Facts {
	zeroBased := false
	for _, raw := range entries {
		if item, ok := raw.(map[string]any); ok {
			if p, ok := item["priority"].(float64); ok && p == 0 {
				zeroBased = true
				break
			}
		}
	}
	rows := models.Rows(entries, func(item map[string]any, facts *provider.Facts) {
		read(item, facts)
		if zeroBased {
			if p, ok := item["priority"].(float64); ok && p >= 0 {
				facts.Rank = int(p) + 1
			}
		}
	})
	slices.SortStableFunc(rows, func(a, b provider.Facts) int {
		switch {
		case a.Rank == b.Rank:
			return 0
		case a.Rank == 0:
			return 1
		case b.Rank == 0:
			return -1
		}
		return a.Rank - b.Rank
	})
	return rows
}

func read(item map[string]any, facts *provider.Facts) {
	facts.Kind = cmp.Or(facts.Kind, "chat")
	for _, key := range copied {
		if value, ok := item[key]; ok && value != nil {
			if facts.Extra == nil {
				facts.Extra = map[string]any{}
			}
			facts.Extra[key] = value
		}
	}
	for _, key := range toolTypes {
		if kind, ok := item[key].(string); ok && strings.TrimSpace(kind) != "" {
			facts.Tools = provider.Yes
			break
		}
	}
	if modes := tierModes(item); len(modes) > 0 {
		facts.Modes = modes
	}
	if upgrade, ok := item[ExtraUpgrade].(map[string]any); ok {
		replacement, _ := upgrade["model"].(string)
		retires, _ := upgrade["retirement_at"].(string)
		if strings.TrimSpace(replacement) != "" || strings.TrimSpace(retires) != "" {
			facts.Deprecated = true
		}
	} else if raw, stated := item[ExtraUpgrade]; stated && raw != nil {
		log.Debug().Str("model", facts.ID).Msg("A Codex listing row has an upgrade that is not an object, so it was left out")
	}
}

func tierModes(item map[string]any) map[string]provider.Mode {
	modes := map[string]provider.Mode{}
	if tiers, ok := item[ExtraServiceTiers].([]any); ok {
		for _, raw := range tiers {
			tier, _ := raw.(map[string]any)
			id, _ := tier["id"].(string)
			if id = strings.TrimSpace(id); id == "" {
				log.Debug().Msg("A Codex listing row has a service tier without an id, so it was left out")
				continue
			}
			modes[id] = provider.Mode{Body: map[string]any{"service_tier": id}}
		}
	}
	if speeds, ok := item[ExtraSpeedTiers].([]any); ok {
		for _, raw := range speeds {
			speed, _ := raw.(string)
			if speed = strings.TrimSpace(speed); speed == "" {
				log.Debug().Msg("A Codex listing row has a speed tier that is not a word, so it was left out")
				continue
			}
			asked := speed
			if provider.TierOfMode(speed) == "priority" {
				asked = "priority"
			}
			if _, listed := modes[asked]; !listed {
				modes[speed] = provider.Mode{Body: map[string]any{"service_tier": asked}}
			}
		}
	}
	if len(modes) == 0 {
		return nil
	}
	return modes
}

// StatedTiers returns the tiers the listing states for the model, and whether any tier list was stated.
func StatedTiers(facts provider.Facts) ([]string, bool) {
	_, services := facts.Extra[ExtraServiceTiers]
	_, speeds := facts.Extra[ExtraSpeedTiers]
	return facts.Tiers(), services || speeds
}

// Programs returns the access programs stated for the model under kind.
func Programs(facts provider.Facts, kind string) []string {
	var listed []any
	switch programs := facts.Extra[ExtraAccessPrograms].(type) {
	case map[string]any:
		listed, _ = programs[kind].([]any)
	case nil:
		return nil
	default:
		log.Debug().Str("model", facts.ID).Msg("A Codex listing row has access programs that are not an object, so it was left out")
		return nil
	}
	out := make([]string, 0, len(listed))
	for _, raw := range listed {
		if program, ok := raw.(string); ok && strings.TrimSpace(program) != "" {
			out = append(out, strings.TrimSpace(program))
		}
	}
	return out
}

const catalogEndpoint = "https://chatgpt.com/backend-api/codex/models"

func probeable(token, base string) bool {
	if token == "" {
		return false
	}
	return !httpx.BaseHostMatches(cmp.Or(strings.TrimSpace(base), catalogEndpoint), "chatgpt.com") || len(credentials.Claims(token)) > 0
}

func entries(ctx context.Context, cfg *config.Config, token, base string) ([]any, error) {
	endpoint := catalogEndpoint
	if base = strings.TrimRight(strings.TrimSpace(base), "/"); base != "" {
		endpoint = base + "/models"
	}
	headers := AccountHeaders(token)
	headers["Authorization"] = "Bearer " + token
	for _, version := range []string{"99.0.0", "0.0.0"} {
		payload, err := models.Request(ctx, cfg, "GET", endpoint+"?client_version="+version, headers, nil, 10*time.Second)
		if models.Status(err) != 0 {
			continue
		}
		if err != nil {
			return nil, err
		}
		listed, ok := payload["models"].([]any)
		if !ok {
			log.Debug().Str("address", endpoint).Msg("A Codex model listing reply has no models array, so it was not read")
			continue
		}
		if len(listed) > 0 {
			return listed, nil
		}
	}
	return nil, nil
}

func codexHome(cfg *config.Config) string {
	if explicit := strings.TrimSpace(cfg.Getenv("CODEX_HOME")); explicit != "" {
		return fsx.ExpandHome(explicit)
	}
	return fsx.ExpandHome(filepath.Join("~", ".codex"))
}

func cliRows(home string) []provider.Facts {
	var rows []provider.Facts
	if raw, err := os.ReadFile(filepath.Join(home, "models_cache.json")); err == nil {
		var cache map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(string(raw), "\xef\xbb\xbf")), &cache); err != nil {
			log.Debug().Err(err).Msg("The Codex CLI's cached model listing is not JSON, so it was not read")
		} else if listed, ok := cache["models"].([]any); ok {
			rows = Rows(listed)
		} else {
			log.Debug().Msg("The Codex CLI's cached model listing has no models array, so it was not read")
		}
	}
	if pinned := pinnedModel(home); pinned != "" {
		at := slices.IndexFunc(rows, func(row provider.Facts) bool { return row.ID == pinned })
		if at < 0 {
			rows = append(rows, provider.Facts{ID: pinned})
			at = len(rows) - 1
		}
		rows[at].Default = true
	}
	for i := range rows {
		extra := maps.Clone(rows[i].Extra)
		if extra == nil {
			extra = map[string]any{}
		}
		extra[FromCLI] = true
		rows[i].Extra = extra
	}
	return rows
}

func pinnedModel(home string) string {
	raw, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), "\xef\xbb\xbf"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			return ""
		}
		name, value, ok := strings.Cut(trimmed, "=")
		if !ok || strings.HasPrefix(trimmed, "#") || strings.TrimSpace(name) != "model" {
			continue
		}
		value = strings.TrimSpace(value)
		switch {
		case strings.HasPrefix(value, `"`):
			if unquoted, err := strconv.Unquote(value[:strings.LastIndex(value, `"`)+1]); err == nil && len(value) >= 2 {
				return strings.TrimSpace(unquoted)
			}
		case strings.HasPrefix(value, "'") && strings.Count(value, "'") >= 2:
			return strings.TrimSpace(value[1 : 1+strings.Index(value[1:], "'")])
		}
		return ""
	}
	return ""
}

func account(token string) map[string]any {
	auth, _ := credentials.Claims(token)["https://api.openai.com/auth"].(map[string]any)
	return auth
}

// AccountHeaders returns the headers the Codex backend reads the account's id and residency from.
func AccountHeaders(token string) map[string]string {
	headers := map[string]string{}
	auth := account(token)
	if id, _ := auth["chatgpt_account_id"].(string); id != "" {
		headers["ChatGPT-Account-ID"] = id
	}
	residency, _ := auth["chatgpt_data_residency"].(string)
	if residency == "" {
		residency, _ = auth["chatgpt_compute_residency"].(string)
	}
	if residency = strings.TrimSpace(residency); residency != "" {
		headers["x-openai-internal-codex-residency"] = residency
	}
	return headers
}

// Headers returns the identity headers for a request to the Codex backend.
func Headers(token, base string) map[string]string {
	h := map[string]string{"User-Agent": "codex_cli_rs/0.0.0 (Icebath Agent)", "originator": "codex_cli_rs"}
	if provider.OfficialCodex(base) {
		h = map[string]string{"User-Agent": provider.UserAgent("IcebathAgent"), "originator": "icebath-agent"}
	}
	maps.Copy(h, AccountHeaders(token))
	return h
}

// Identity returns the non-secret id for the ChatGPT account and user that a token signs in.
func Identity(token string) string {
	id, _ := account(token)["chatgpt_account_id"].(string)
	subject, _ := credentials.Claims(token)["sub"].(string)
	if strings.TrimSpace(id) == "" || strings.TrimSpace(subject) == "" {
		return ""
	}
	return "codex:" + strings.TrimSpace(id) + ":" + strings.TrimSpace(subject)
}
