package models

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	fireworksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Limit on the pages read from one account's model list, and the models each page asks for
const (
	maxPages = 25
	pageSize = 200
)

// catalog lists Fireworks' models from the OpenAI compatible models listing and fills each model from Fireworks' control plane.
type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Kinds() []string {
	return []string{fireworksconfig.Name}
}

// List reads the OpenAI compatible listing at the provider's base URL, then the model list of every account the listed ids name, and
// fills each listed model with the control plane's facts for it. The listing's own facts win.
func (catalog) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	items, ok := models.Fetch(ctx, env.Config, route, "")
	if !ok {
		return nil, false
	}
	rows := models.Rows(items, Read)
	control := plane(ctx, env, route, rows)
	for i := range rows {
		if found, ok := models.Find(control, rows[i].ID); ok {
			rows[i].Fill(found)
		}
	}
	return rows, true
}

// Read takes the facts that only Fireworks' OpenAI compatible listing states for a model: whether it chats, sees images and calls
// tools. The host reads the id, owner, creation time and window.
func Read(item map[string]any, facts *provider.Facts) {
	if chat, ok := item["supports_chat"].(bool); ok && chat && facts.Kind == "" {
		facts.Kind = "chat"
	}
	if images, ok := item["supports_image_input"].(bool); ok {
		facts.Inputs = inputs(facts.Inputs, images)
	}
	if tools, ok := item["supports_tools"].(bool); ok {
		facts.Tools = provider.TriOf(tools)
	}
}

// inputs returns the inputs with text, and with image when the model sees images.
func inputs(have []string, images bool) []string {
	out := append([]string{}, have...)
	add := func(input string) {
		for _, held := range out {
			if held == input {
				return
			}
		}
		out = append(out, input)
	}
	add("text")
	if images {
		add("image")
	}
	return out
}

// plane reads the control plane's model list for every account that the listed ids name, page by page, until it finds every listed model
// in the account or the pages run out. A list that can't be read or has an unknown shape is logged and gives nothing.
func plane(ctx context.Context, env *models.Env, route provider.Route, rows []provider.Facts) []provider.Facts {
	base, err := url.Parse(strings.TrimSpace(route.BaseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil
	}
	wanted := map[string]map[string]bool{}
	for _, row := range rows {
		parts := strings.Split(row.ID, "/")
		if len(parts) == 4 && parts[0] == "accounts" && parts[2] == "models" {
			if wanted[parts[1]] == nil {
				wanted[parts[1]] = map[string]bool{}
			}
			wanted[parts[1]][row.ID] = true
		}
	}
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	for name, value := range route.ModelsKeyForm().Headers(route.APIKey) {
		headers[name] = value
	}
	var out []provider.Facts
	for account, ids := range wanted {
		token := ""
		for range maxPages {
			query := url.Values{"pageSize": {strconv.Itoa(pageSize)}}
			if token != "" {
				query.Set("pageToken", token)
			}
			target := base.Scheme + "://" + base.Host + "/v1/accounts/" + url.PathEscape(account) + "/models?" + query.Encode()
			data, err := models.GetJSON(ctx, env.Config, target, 8*time.Second, headers)
			if err != nil {
				log.Debug().Err(err).Str("address", target).Msg("Fireworks' control plane model list could not be read")
				break
			}
			page, _ := data.(map[string]any)
			items, ok := page["models"].([]any)
			if !ok {
				log.Debug().Str("address", target).Msg("Fireworks' control plane answered in an unknown shape, so its model list was not read")
				break
			}
			for _, facts := range Control(items) {
				out = append(out, facts)
				delete(ids, facts.ID)
			}
			token, _ = page["nextPageToken"].(string)
			if token == "" || len(ids) == 0 {
				break
			}
		}
	}
	return out
}

// Control returns what each item on a page from Fireworks' control plane states: the id from name, the title, window, image input, tool
// calling, the Hugging Face repository, and whether the model is deprecated or its deprecation date passed.
func Control(items []any) []provider.Facts {
	rows := make([]provider.Facts, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id, _ := item["name"].(string)
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		facts := provider.Facts{ID: id}
		facts.Title, _ = item["displayName"].(string)
		if window, ok := item["contextLength"].(float64); ok && window > 0 {
			facts.Window = int(window)
		}
		if images, ok := item["supportsImageInput"].(bool); ok {
			facts.Inputs = inputs(nil, images)
		}
		if tools, ok := item["supportsTools"].(bool); ok {
			facts.Tools = provider.TriOf(tools)
		}
		if address, ok := item["huggingFaceUrl"].(string); ok {
			if repo, found := strings.CutPrefix(strings.TrimRight(strings.TrimSpace(address), "/"), "https://huggingface.co/"); found {
				facts.Repo = repo
			}
		}
		if state, ok := item["state"].(string); ok && strings.EqualFold(state, "DEPRECATED") {
			facts.Deprecated = true
		}
		if stated, ok := item["deprecationDate"].(map[string]any); ok {
			year, _ := stated["year"].(float64)
			month, _ := stated["month"].(float64)
			day, _ := stated["day"].(float64)
			if year > 0 && month > 0 && day > 0 && time.Now().After(time.Date(int(year), time.Month(month), int(day), 0, 0, 0, 0, time.UTC)) {
				facts.Deprecated = true
			}
		}
		rows = append(rows, facts)
	}
	return rows
}
