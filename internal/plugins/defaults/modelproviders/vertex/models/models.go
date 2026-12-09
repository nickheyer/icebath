package models

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Facts.Extra keys that a Model Garden listing row fills, each with its listing field.
const (
	ExtraVersion      = "version_id"
	ExtraLaunchStage  = "launch_stage"
	ExtraVersionState = "version_state"
	ExtraOpenSource   = "open_source_category"
	ExtraTemplate     = "publisher_model_template"
	ExtraFrameworks   = "frameworks"
	ExtraActions      = "supported_actions"
)

// publisherAPIs maps a publisher in Vertex AI's Model Garden to the API Vertex serves its models over, for a publisher served apart from
// the OpenAI compatible endpoint. Every other publisher's models are served over the OpenAI compatible endpoint.
var publisherAPIs = map[string]provider.APIMode{"anthropic": provider.ModeAnthropicMessages}

const (
	// pageSize is how many models one listing page asks for, and pagesMost the most pages read.
	pageSize  = 200
	pagesMost = 25
)

// lister reads Vertex AI's Model Garden listing.
type lister struct{}

// Register registers the Model Garden listing with the models host.
func Register(registry *models.Registry) {
	registry.Register(lister{})
}

func (lister) Kinds() []string {
	return []string{vertexconfig.Name}
}

// List reads Vertex AI's Model Garden publisher models at the route's location, with the route's Google credential and project, and
// returns a row for each model, with the API it is served over and the id that API takes.
func (lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	origin, project, ok := target(route.BaseURL)
	if !ok {
		log.Debug().Str("address", route.Shown()).Msg("A Vertex AI address names no project and location, so its models were not listed")
		return nil, false
	}
	headers, ok := authorized(ctx, route, origin, project)
	if !ok {
		return nil, false
	}
	var rows []provider.Facts
	token := ""
	for range pagesMost {
		query := url.Values{"pageSize": {strconv.Itoa(pageSize)}, "view": {"PUBLISHER_MODEL_VIEW_BASIC"}}
		if token != "" {
			query.Set("pageToken", token)
		}
		data, err := models.GetJSON(ctx, env.Config, origin+"/v1beta1/publishers/*/models?"+query.Encode(), 15*time.Second, headers)
		if err != nil {
			log.Debug().Err(err).Msg("The Vertex AI model listing could not be read")
			return rows, len(rows) > 0
		}
		page, _ := data.(map[string]any)
		items, listed := page["publisherModels"].([]any)
		if !listed && page["publisherModels"] != nil {
			log.Debug().Msg("A Vertex AI model listing page has publisherModels that are not a list, so it was not read")
			return rows, len(rows) > 0
		}
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if facts, ok := Row(item); ok {
				rows = append(rows, facts)
			}
		}
		token, _ = page["nextPageToken"].(string)
		if strings.TrimSpace(token) == "" {
			break
		}
	}
	return rows, len(rows) > 0
}

// Row returns one Model Garden publisher model's facts: the publisher as Vendor, the API Vertex serves it over, and the id form for
// that API: publisher/model on the OpenAI compatible endpoint, model@version on Anthropic's. A model the listing states is deployed
// to a project endpoint before use is Hidden. ok is false for an item with a name that is not publishers/<publisher>/models/<model>.
func Row(item map[string]any) (provider.Facts, bool) {
	name, _ := item["name"].(string)
	parts := strings.Split(strings.TrimSpace(name), "/")
	if len(parts) != 4 || parts[0] != "publishers" || parts[2] != "models" || parts[1] == "" || parts[3] == "" {
		log.Debug().Str("name", name).Msg("A Vertex AI listing row has a name that is not publishers/<publisher>/models/<model>, so it was left out")
		return provider.Facts{}, false
	}
	publisher, model := parts[1], parts[3]
	version, _ := item["versionId"].(string)
	version = strings.TrimSpace(version)
	api, ok := publisherAPIs[publisher]
	if !ok {
		api = provider.ModeChatCompletions
	}
	facts := provider.Facts{Vendor: publisher, APIs: []provider.APIMode{api}, Canonical: model}
	switch api {
	case provider.ModeAnthropicMessages:
		facts.ID = model
		if version != "" {
			facts.ID += "@" + version
		}
	default:
		facts.ID = publisher + "/" + model
	}
	if facts.Canonical == facts.ID {
		facts.Canonical = ""
	}
	for key, field := range map[string]string{ExtraVersion: "versionId", ExtraLaunchStage: "launchStage", ExtraVersionState: "versionState",
		ExtraOpenSource: "openSourceCategory", ExtraTemplate: "publisherModelTemplate", ExtraFrameworks: "frameworks"} {
		if value, ok := item[field]; ok && value != nil {
			if facts.Extra == nil {
				facts.Extra = map[string]any{}
			}
			facts.Extra[key] = value
		}
	}
	switch actions := item["supportedActions"].(type) {
	case map[string]any:
		if facts.Extra == nil {
			facts.Extra = map[string]any{}
		}
		facts.Extra[ExtraActions] = slices.Sorted(maps.Keys(actions))
		for action := range actions {
			if lower := strings.ToLower(action); strings.HasPrefix(lower, "deploy") || strings.HasPrefix(lower, "multideploy") {
				facts.Hidden = true
			}
		}
	case nil:
	default:
		log.Debug().Str("model", facts.ID).Msg("A Vertex AI listing row has supported actions that are not an object, so they were left out")
	}
	stage, _ := item["launchStage"].(string)
	facts.Deprecated = strings.EqualFold(strings.TrimSpace(stage), "deprecated")
	return facts, true
}

// target returns a Vertex AI address's origin and project, for an address in the form
// https://<host>/v1beta1/projects/<project>/locations/<location>/... ok is false for any other address.
func target(base string) (origin, project string, ok bool) {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	for i := 0; i+3 < len(parts); i++ {
		if parts[i] == "projects" && parts[i+2] == "locations" && parts[i+1] != "" && parts[i+3] != "" {
			return parsed.Scheme + "://" + parsed.Host, parts[i+1], true
		}
	}
	return "", "", false
}

// authorized returns the headers that authorize a listing request with the route's credential: its token, or the headers its signer sets,
// with the project billed for the request. ok is false when the route has no credential or the signer fails.
func authorized(ctx context.Context, route provider.Route, origin, project string) (map[string]string, bool) {
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	maps.Copy(headers, route.Headers)
	switch {
	case route.APIKey != "":
		maps.Copy(headers, route.ModelsKeyForm().Headers(route.APIKey))
	case route.Sign != nil:
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/v1beta1/publishers/*/models", nil)
		if err != nil {
			return nil, false
		}
		if err := route.Sign(request, nil); err != nil {
			log.Debug().Err(err).Msg("A Vertex AI model listing request could not be signed")
			return nil, false
		}
		for name := range request.Header {
			headers[name] = request.Header.Get(name)
		}
	default:
		return nil, false
	}
	if _, set := headers["X-Goog-User-Project"]; !set {
		headers["x-goog-user-project"] = project
	}
	return headers, true
}
