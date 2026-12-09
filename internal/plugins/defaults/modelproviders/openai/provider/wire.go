package provider

import (
	"maps"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaimodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

func identity(call *provider.Call) map[string]string {
	if call.Route.Auth != provider.AuthOAuth && !httpx.BaseHostMatches(call.Route.BaseURL, "chatgpt.com") {
		return nil
	}
	return openaimodels.Headers(call.Route.APIKey, call.Route.BaseURL)
}

const daybreakProgram = "daybreak_blue"

var ownSurfaces = []string{"cli", "tui", "gui", "desktop", "oneshot"}

func finish(call *provider.Call, body map[string]any) {
	if region, ok := openaiconfig.Region(call.Route.BaseURL); ok && !slices.Contains(openaiconfig.FastRegions, region) {
		requested, _ := body["service_tier"].(string)
		if slices.Contains(fastTiers, strings.ToLower(strings.TrimSpace(requested))) {
			delete(body, "service_tier")
			log.Debug().Str("asked", requested).Msg("A fast service tier was left out because OpenAI serves none in the " + region + " region")
		}
	}
	token := strings.TrimSpace(call.Route.APIKey)
	if !provider.OfficialCodex(call.Route.BaseURL) || token == "" || len(credentials.Claims(token)) == 0 {
		return
	}
	if requested, _ := body["service_tier"].(string); requested == "ultrafast" || requested == "priority" {
		if tiers, stated := openaimodels.StatedTiers(call.Facts); stated {
			candidates := []string{"priority"}
			if requested == "ultrafast" {
				candidates = []string{"ultrafast", "priority"}
			}
			effective := ""
			for _, tier := range candidates {
				if slices.Contains(tiers, tier) {
					effective = tier
					break
				}
			}
			if effective == "" {
				delete(body, "service_tier")
			} else {
				body["service_tier"] = effective
			}
			if effective != requested {
				log.Debug().Str("asked", requested).Str("sent", effective).Msg("A Codex service tier was moved to one the model's listing states")
			}
		}
	}
	if !call.Settings.GetBool(openaiconfig.Daybreak) || !slices.Contains(ownSurfaces, call.Source) {
		return
	}
	if !slices.Contains(openaimodels.Programs(call.Facts, "cyber"), daybreakProgram) {
		return
	}
	access, _ := body["access_programs"].(map[string]any)
	access = maps.Clone(access)
	if access == nil {
		access = map[string]any{}
	}
	access["cyber"] = daybreakProgram
	body["access_programs"] = access
}
