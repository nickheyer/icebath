package models

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	azurefoundryprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/provider"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// projectVersion and openAIVersion are the API versions for the Foundry project API and the Azure OpenAI authoring API.
const (
	projectVersion = "v1"
	openAIVersion  = "2022-12-01"
	// pages limits the pages that one list read follows.
	pages = 20
	wait  = 10 * time.Second
)

type deployments struct{}

func Register(registry *models.Registry) {
	registry.Register(deployments{})
}

// List returns the deployments in the route's Foundry resource, because a request gives a deployment rather than a model. Each row has the
// deployment's name as its id, the model the deployment serves as its canonical id, the facts the resource's model list states for that
// model, and the model's prices from the Azure Retail Prices API. It reads the Foundry project's deployment list, then the Azure OpenAI
// deployment list. ok is false when neither list can be read with the route's credential. The user then types the deployment's name.
func (deployments) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != azurefoundryconfig.Name || strings.TrimSpace(route.BaseURL) == "" {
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

// deployedKey is the Facts.Extra key for a deployment's creation time. List uses it as the release date when the model list has no
// release date, and then removes it.
const deployedKey = "deployed_at"

// credential returns the headers with the route's credential: an API key in api-key, or an Entra token as a bearer token, signed now when
// the route signs its requests. ok is false when the route has no credential.
func credential(route provider.Route) (map[string]string, bool) {
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	switch {
	case route.APIKey != "" && route.Auth == provider.AuthOAuth:
		headers["Authorization"] = "Bearer " + route.APIKey
	case route.APIKey != "":
		headers["api-key"] = route.APIKey
	case route.Sign != nil:
		probe, err := http.NewRequest(http.MethodGet, route.BaseURL, nil)
		if err != nil {
			return nil, false
		}
		if err := route.Sign(probe, nil); err != nil {
			log.Debug().Err(err).Msg("An Azure Foundry deployment list could not be signed")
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

// projectEndpoint returns a base URL's Foundry project endpoint: the address up to the project's name, or the default project (_project)
// on a Foundry resource's host. It returns an empty string for an address on another host.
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

// rootOf returns a base URL's scheme and host. It returns an empty string when the URL has no host.
func rootOf(base string) string {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

// paged reads a list at the address and every page in its nextLink, and returns the rows that read finds in the items under key. A reply
// without a list under key is logged, and the reading stops. A nextLink comes from the service's answer and is a new request, not a
// redirect, so httpx.Redirect never checks it: a relative nextLink is resolved against the page that named it, and the credential headers
// go to a nextLink only when httpx.SameBaseOrigin puts it on the origin of the first address. A nextLink on another origin gets no
// request, and the reading stops with a warning that names only its host.
func paged(ctx context.Context, env *models.Env, address string, headers map[string]string, key string,
	read func(item map[string]any) (provider.Facts, bool)) []provider.Facts {
	var rows []provider.Facts
	first := address
	for page := 0; address != "" && page < pages; page++ {
		reply, err := models.Request(ctx, env.Config, http.MethodGet, address, headers, nil, wait)
		if err != nil {
			log.Debug().Err(err).Str("address", env.Route.Address.Put(address)).Msg("An Azure Foundry deployment list could not be read")
			return rows
		}
		items, ok := reply[key].([]any)
		if !ok {
			log.Warn().Str("address", env.Route.Address.Put(address)).Msg("An Azure Foundry deployment list answered without a list of deployments")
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
			log.Warn().Str("host", httpx.BaseHost(next)).Msg("An Azure Foundry deployment list named its next page on another address, so " +
				"icebath did not send the credential there and read no more pages")
			return rows
		}
		address = next
	}
	return rows
}

// ProjectDeployment returns the facts in one item from a Foundry project's deployment list: its name, the served model, the model's
// publisher and version, the SKU, and the stated capabilities. ok is false when the item has no name.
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
		log.Debug().Str("deployment", name).Msg("An Azure Foundry deployment's capabilities are not a set of fields, so they are not read")
	}
	return facts, true
}

// OpenAIDeployment returns the facts in one item from the Azure OpenAI deployment list: its id, which is the deployment's name, the served
// model, and its creation time. A deployment with a status other than succeeded can't serve requests and is hidden. ok is false when the
// item has no id.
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

// baseModels returns the resource's models from its OpenAI v1 model list, then from the Azure OpenAI authoring model list. It returns nil
// when neither list can be read.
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
			log.Debug().Err(err).Str("address", env.Route.Address.Put(address)).Msg("An Azure Foundry model list could not be read")
			continue
		}
		items, ok := reply["data"].([]any)
		if !ok {
			log.Warn().Str("address", env.Route.Address.Put(address)).Msg("An Azure Foundry model list answered without a list of models")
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

// BaseModel returns the facts in one item from a Foundry resource's model list: its kind and APIs from its capabilities, its creation
// time, and whether its deprecation's inference end date is before now. ok is false when the item has no id.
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
		log.Debug().Str("model", id).Msg("An Azure Foundry model's capabilities are not a set of fields, so they are not read")
	}
	if deprecation, ok := item["deprecation"].(map[string]any); ok {
		if end := unix(deprecation["inference"]); !end.IsZero() && end.Before(now) {
			facts.Deprecated = true
		}
	}
	return facts, true
}

// abilities reads the facts in a capabilities object. Flags can be booleans or the text true or false, and sizes can be numbers or text.
// Unknown keys are skipped.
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

// truth reads a flag written as a boolean or as the text true or false. For any other value, flag is false.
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

// count reads a size written as a number or as text. Any other value reads as 0.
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

// unix reads a time written as seconds since 1970, or as RFC 3339 text. It returns the zero time for any other value.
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
