package models

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/models"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	azurefoundryprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/provider"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// projectVersion and openAIVersion are the API versions for the Foundry project API and the Azure OpenAI authoring API.
const (
	projectVersion = "v1"
	openAIVersion  = "2022-12-01"
	// pages caps pagination per deployment list fetch.
	pages = 20
	wait  = 10 * time.Second
)

type deployments struct{}

func Register(registry *models.Registry) {
	registry.Register(deployments{})
}

func (deployments) Kinds() []string {
	return []string{azurefoundryconfig.Name}
}

// List fetches deployments from the Foundry project API or Azure OpenAI authoring API, enriched with base model metadata and Azure Retail Prices.
func (deployments) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if strings.TrimSpace(route.BaseURL) == "" {
		return nil, false
	}
	headers, ok := credential(route)
	if !ok {
		return nil, false
	}
	var rows []provider.Facts
	if project := projectEndpoint(route.BaseURL); project != "" {
		rows = paged(ctx, env, project+"/deployments?"+url.Values{"api-version": {projectVersion}}.Encode(), headers, "value", ProjectDeployment)
	}
	if len(rows) == 0 {
		if root := rootOf(route.BaseURL); root != "" {
			rows = paged(ctx, env, root+"/openai/deployments?"+url.Values{"api-version": {openAIVersion}}.Encode(), headers, "data", OpenAIDeployment)
		}
	}
	if len(rows) == 0 {
		return nil, false
	}
	listed := baseModels(ctx, env, headers)
	for i := range rows {
		row := &rows[i]
		deployed, _ := row.Extra[deployedKey].(string)
		delete(row.Extra, deployedKey)
		if found, ok := models.Find(listed, row.Canonical); ok && row.Canonical != "" {
			found.ID, found.Canonical = row.ID, row.Canonical
			row.Fill(found)
		}
		if row.Released.IsZero() && deployed != "" {
			row.Released, _ = time.Parse(time.RFC3339, deployed)
		}
		priced := route
		priced.Model = row.ID
		standard, tiers, ok := azurefoundryprovider.Prices(ctx, env.Config, priced, *row)
		if !ok {
			continue
		}
		row.Price = &standard
		for tier, price := range tiers {
			if row.Modes == nil {
				row.Modes = map[string]provider.Mode{}
			}
			row.Modes[tier] = provider.Mode{Price: &price}
		}
	}
	return rows, true
}

// deployedKey is the temporary Facts.Extra key storing a deployment's creation timestamp.
const deployedKey = "deployed_at"

// credential builds request headers from the route's API key or request signer, returning false if unauthenticated.
func credential(route provider.Route) (map[string]string, bool) {
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath")}
	switch {
	case route.APIKey != "":
		for name, value := range route.ModelsKeyForm().Headers(route.APIKey) {
			headers[name] = value
		}
	case route.Sign != nil:
		probe, err := http.NewRequest(http.MethodGet, route.BaseURL, nil)
		if err != nil {
			return nil, false
		}
		if err := route.Sign(probe, nil); err != nil {
			log.Debug().Err(err).Msg("Failed to sign Azure Foundry deployment list request")
			return nil, false
		}
		signed := probe.Header.Get("Authorization")
		if signed == "" {
			return nil, false
		}
		headers["Authorization"] = signed
	default:
		return nil, false
	}
	return headers, true
}

// projectEndpoint derives the Foundry project endpoint URL from base, or returns "" for non-Foundry hosts.
func projectEndpoint(base string) string {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Host == "" {
		return ""
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == "api" && parts[i+1] == "projects" && parts[i+2] != "" {
			return parsed.Scheme + "://" + parsed.Host + "/" + strings.Join(parts[:i+3], "/")
		}
	}
	if strings.HasSuffix(strings.ToLower(parsed.Hostname()), ".services.ai.azure.com") {
		return parsed.Scheme + "://" + parsed.Host + "/api/projects/_project"
	}
	return ""
}

// rootOf returns the scheme and host of base, or "" if invalid.
func rootOf(base string) string {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

// paged fetches paginated items under key from address, following nextLink only while on the initial origin.
func paged(ctx context.Context, env *models.Env, address string, headers map[string]string, key string,
	read func(item map[string]any) (provider.Facts, bool)) []provider.Facts {
	var rows []provider.Facts
	first := address
	for page := 0; address != "" && page < pages; page++ {
		reply, err := models.Request(ctx, env.Config, http.MethodGet, address, headers, nil, wait)
		if err != nil {
			log.Debug().Err(err).Str("address", env.Route.Address.Put(address)).Msg("Failed to fetch Azure Foundry deployment list")
			return rows
		}
		items, ok := reply[key].([]any)
		if !ok {
			log.Warn().Str("address", env.Route.Address.Put(address)).Msg("Azure Foundry deployment list response missing deployment array")
			return rows
		}
		for _, raw := range items {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if row, ok := read(item); ok {
				rows = append(rows, row)
			}
		}
		next, _ := reply["nextLink"].(string)
		if link, err := url.Parse(next); err == nil && next != "" && !link.IsAbs() {
			if current, err := url.Parse(address); err == nil {
				next = current.ResolveReference(link).String()
			}
		}
		if next != "" && !httpx.SameBaseOrigin(first, next) {
			log.Warn().Str("host", httpx.BaseHost(next)).Msg("Azure Foundry deployment list nextLink points to a different origin, " +
				"stopping pagination to avoid leaking credentials")
			return rows
		}
		address = next
	}
	return rows
}

// ProjectDeployment parses a Foundry project deployment item into provider.Facts, returning false if name is empty.
func ProjectDeployment(item map[string]any) (provider.Facts, bool) {
	name := text(item["name"])
	if name == "" {
		return provider.Facts{}, false
	}
	facts := provider.Facts{ID: name, Canonical: text(item["modelName"]), Vendor: text(item["modelPublisher"])}
	extra := map[string]any{}
	if version := text(item["modelVersion"]); version != "" {
		extra[azurefoundryprovider.VersionKey] = version
	}
	if sku, ok := item["sku"].(map[string]any); ok {
		if named := text(sku["name"]); named != "" {
			extra[azurefoundryprovider.SKUKey] = named
		}
	}
	if len(extra) > 0 {
		facts.Extra = extra
	}
	switch stated := item["capabilities"].(type) {
	case map[string]any:
		abilities(stated, &facts)
	case nil:
	default:
		log.Debug().Str("deployment", name).Msg("Azure Foundry deployment capabilities field is not an object; skipping")
	}
	return facts, true
}

// OpenAIDeployment parses an Azure OpenAI deployment item into provider.Facts, hiding non-succeeded deployments.
func OpenAIDeployment(item map[string]any) (provider.Facts, bool) {
	name := text(item["id"])
	if name == "" {
		return provider.Facts{}, false
	}
	facts := provider.Facts{ID: name, Canonical: text(item["model"])}
	if status := text(item["status"]); status != "" && !strings.EqualFold(status, "succeeded") {
		facts.Hidden = true
	}
	if at := unix(item["created_at"]); !at.IsZero() {
		facts.Extra = map[string]any{deployedKey: at.Format(time.RFC3339)}
	}
	return facts, true
}

// baseModels fetches base model metadata from the OpenAI v1 or Azure OpenAI models endpoint.
func baseModels(ctx context.Context, env *models.Env, headers map[string]string) []provider.Facts {
	var addresses []string
	base := strings.TrimRight(strings.TrimSpace(env.Route.BaseURL), "/")
	if strings.HasSuffix(strings.ToLower(base), "/v1") {
		addresses = append(addresses, base+"/models")
	}
	if root := rootOf(base); root != "" {
		addresses = append(addresses, root+"/openai/models?"+url.Values{"api-version": {openAIVersion}}.Encode())
	}
	for _, address := range addresses {
		reply, err := models.Request(ctx, env.Config, http.MethodGet, address, headers, nil, wait)
		if err != nil {
			log.Debug().Err(err).Str("address", env.Route.Address.Put(address)).Msg("Failed to fetch Azure Foundry model list")
			continue
		}
		items, ok := reply["data"].([]any)
		if !ok {
			log.Warn().Str("address", env.Route.Address.Put(address)).Msg("Azure Foundry model list response missing data array")
			continue
		}
		var rows []provider.Facts
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok {
				if row, ok := BaseModel(item, time.Now()); ok {
					rows = append(rows, row)
				}
			}
		}
		if len(rows) > 0 {
			return rows
		}
	}
	return nil
}

// BaseModel parses a Foundry model item into provider.Facts, marking deprecated models with an expired inference window.
func BaseModel(item map[string]any, now time.Time) (provider.Facts, bool) {
	id := text(item["id"])
	if id == "" {
		return provider.Facts{}, false
	}
	facts := provider.Facts{ID: id, Released: unix(item["created_at"])}
	switch stated := item["capabilities"].(type) {
	case map[string]any:
		abilities(stated, &facts)
	case nil:
	default:
		log.Debug().Str("model", id).Msg("Azure Foundry model capabilities field is not an object; skipping")
	}
	if deprecation, ok := item["deprecation"].(map[string]any); ok {
		if end := unix(deprecation["inference"]); !end.IsZero() && end.Before(now) {
			facts.Deprecated = true
		}
	}
	return facts, true
}

// abilities populates model capabilities and token limits from a capabilities map, ignoring unknown keys.
func abilities(stated map[string]any, facts *provider.Facts) {
	for key, value := range stated {
		on, flag := truth(value)
		switch strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key)) {
		case "chatcompletion":
			if flag && on {
				facts.Kind = "chat"
				facts.APIs = append([]provider.APIMode{provider.ModeChatCompletions}, facts.APIs...)
			}
		case "responses":
			if flag && on {
				facts.Kind = "chat"
				facts.APIs = append(facts.APIs, provider.ModeCodexResponses)
			}
		case "completion":
			if flag && on && facts.Kind == "" {
				facts.Kind = "chat"
			}
		case "embeddings":
			if flag && on && facts.Kind == "" {
				facts.Kind = "embedding"
			}
		case "imagegenerations", "imagegeneration":
			if flag && on && facts.Kind == "" {
				facts.Kind = "image"
			}
		case "maxcontexttoken", "maxcontexttokens":
			facts.Window = count(value)
		case "maxoutputtoken", "maxoutputtokens":
			facts.MaxOutput = count(value)
		case "jsonschemaresponse":
			if flag {
				facts.Structured = provider.TriOf(on)
			}
		case "functioncalling", "toolcalling":
			if flag {
				facts.Tools = provider.TriOf(on)
			}
		}
	}
}

// truth parses a boolean or "true"/"false" string.
func truth(value any) (on, flag bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(v))
		return parsed, err == nil
	}
	return false, false
}

// count parses a positive integer from a number or string, returning 0 otherwise.
func count(value any) int {
	switch v := value.(type) {
	case float64:
		if v > 0 {
			return int(v)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// unix parses a timestamp from Unix seconds or RFC 3339 text, returning the zero time otherwise.
func unix(value any) time.Time {
	switch v := value.(type) {
	case float64:
		if v > 0 {
			return time.Unix(int64(v), 0).UTC()
		}
	case string:
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(v)); err == nil {
			return at.UTC()
		}
	}
	return time.Time{}
}

func text(value any) string {
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}
