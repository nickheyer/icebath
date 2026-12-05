package provider

import (
	"maps"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	openaicodexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/config"
	codexmodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// identity returns the identity the Codex backend takes a request under, with the token's account.
func identity(call *provider.Call) map[string]string {
	return codexmodels.Headers(call.Route.APIKey, call.Route.BaseURL)
}

// daybreakProgram is the cyber access program the research access setting asks for.
const daybreakProgram = "daybreak_blue"

// ownSurfaces lists the user's own surfaces, the only sessions research access is asked in.
var ownSurfaces = []string{"cli", "tui", "gui", "desktop", "oneshot"}

// finish shapes the request the way the account's listing takes it on OpenAI's own backend: a faster tier asked for is moved onto one the
// listing states for the model, and to the usual tier when the listing states tiers and none of them fits. Research access is asked for in
// the user's own sessions when it is on and the listing offers it for the model.
func finish(call *provider.Call, body map[string]any) {
	token := strings.TrimSpace(call.Route.APIKey)
	if !provider.OfficialCodex(call.Route.BaseURL) || token == "" || len(credentials.Claims(token)) == 0 {
		return
	}
	if requested, _ := body["service_tier"].(string); requested == "ultrafast" || requested == "priority" {
		if tiers, stated := codexmodels.StatedTiers(call.Facts); stated {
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
	if !call.Settings.GetBool(openaicodexconfig.Daybreak) || !slices.Contains(ownSurfaces, call.Source) {
		return
	}
	if !slices.Contains(codexmodels.Programs(call.Facts, "cyber"), daybreakProgram) {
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
