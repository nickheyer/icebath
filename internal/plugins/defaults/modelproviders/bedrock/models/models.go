package models

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	"github.com/lotekrelay/icebath/v2/internal/models"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/provider"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// catalog lists Bedrock foundation models, inference profiles, and Mantle models with metadata and AWS pricing.
type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Kinds() []string {
	return []string{bedrockconfig.Name}
}

const (
	// listWait is the timeout per model listing request.
	listWait = 30 * time.Second
	// priceWait caps how long List waits for the region's price list before returning unpriced rows.
	priceWait = 20 * time.Second
)

// Facts.Extra keys populated by the listing.
const (
	extraARN         = "arn"
	extraInference   = "inference_types"
	extraCustomize   = "customizations"
	extraStreaming   = "streaming"
	extraLegacy      = "legacy_at"
	extraEndOfLife   = "end_of_life_at"
	extraExtended    = "extended_access_at"
	extraDescription = "description"
	extraProfileType = "profile_type"
	extraProfiled    = "models"
	extraCreated     = "created_at"
	extraUpdated     = "updated_at"
	extraMantlePath  = "mantle_path"
)

// bearer returns the route's Bedrock API key, or "" when AWS SigV4 signing is configured.
func bearer(route provider.Route) string {
	if route.Sign != nil {
		return ""
	}
	return strings.TrimSpace(route.APIKey)
}

// signed returns the request signer (SigV4 or API key headers) for listing calls.
func signed(route provider.Route) func(*http.Request, []byte) error {
	if route.Sign != nil {
		return route.Sign
	}
	key := bearer(route)
	if key == "" {
		return nil
	}
	form := route.ModelsKeyForm()
	return func(request *http.Request, _ []byte) error {
		form.Set(request.Header, key)
		return nil
	}
}

// control resolves the Bedrock control plane endpoint URL for route and region.
func control(route provider.Route, region string) (string, error) {
	if route.Endpoint == nil {
		return bedrockconfig.ControlURL(region), nil
	}
	return route.Endpoint(bedrockconfig.Control.ID, region)
}

// foundation represents a model entry in ListFoundationModels.
type foundation struct {
	ModelArn                   string   `json:"modelArn"`
	ModelID                    string   `json:"modelId"`
	ModelName                  string   `json:"modelName"`
	ProviderName               string   `json:"providerName"`
	InputModalities            []string `json:"inputModalities"`
	OutputModalities           []string `json:"outputModalities"`
	ResponseStreamingSupported *bool    `json:"responseStreamingSupported"`
	InferenceTypesSupported    []string `json:"inferenceTypesSupported"`
	CustomizationsSupported    []string `json:"customizationsSupported"`
	ModelLifecycle             struct {
		Status                   string `json:"status"`
		StartOfLifeTime          any    `json:"startOfLifeTime"`
		LegacyTime               any    `json:"legacyTime"`
		EndOfLifeTime            any    `json:"endOfLifeTime"`
		PublicExtendedAccessTime any    `json:"publicExtendedAccessTime"`
	} `json:"modelLifecycle"`
}

// profile represents an inference profile entry in ListInferenceProfiles.
type profile struct {
	InferenceProfileArn  string `json:"inferenceProfileArn"`
	InferenceProfileID   string `json:"inferenceProfileId"`
	InferenceProfileName string `json:"inferenceProfileName"`
	Description          string `json:"description"`
	Status               string `json:"status"`
	Type                 string `json:"type"`
	CreatedAt            any    `json:"createdAt"`
	UpdatedAt            any    `json:"updatedAt"`
	Models               []struct {
		ModelArn string `json:"modelArn"`
	} `json:"models"`
}

// mantleListing stores a Bedrock Mantle /models response and its API path.
type mantleListing struct {
	Path  string
	Items []any
}

// replies aggregates Bedrock model listing responses.
type replies struct {
	foundations []foundation
	profiles    []profile
	mantle      []mantleListing
	// read is true when at least one listing succeeded.
	read bool
}

// List returns foundation models, inference profiles, and Mantle-only models for the route region with pricing.
func (catalog) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Sign == nil && bearer(route) == "" {
		return nil, false
	}
	got := read(ctx, env, route)
	if !got.read {
		return nil, false
	}
	rows := rowsOf(got)
	if len(rows) == 0 {
		return nil, true
	}
	if len(got.mantle) > 0 {
		paths := map[string]string{}
		for _, row := range rows {
			if path, ok := row.Extra[extraMantlePath].(string); ok {
				paths[row.ID] = path
			}
		}
		bedrockprovider.SaveMantlePaths(env.Config, bedrockprovider.Region(route), paths)
	}
	waiting, cancel := context.WithTimeout(ctx, priceWait)
	defer cancel()
	priced(rows, bedrockprovider.Prices(waiting, env.Config, route, env.Refresh))
	return rows, true
}

// read fetches model listings from the Bedrock control plane and Bedrock Mantle.
func read(ctx context.Context, env *models.Env, route provider.Route) replies {
	var got replies
	client := httpx.Client(env.Config.Getenv, listWait)
	region := bedrockprovider.Region(route)
	if base, err := control(route, region); err != nil {
		log.Warn().Err(err).Str("region", region).Msg("Failed to resolve Bedrock control plane endpoint; skipping model listing")
	} else {
		base = strings.TrimRight(base, "/")
		var listing struct {
			ModelSummaries []foundation `json:"modelSummaries"`
		}
		if err := aws.Call(ctx, client, "ListFoundationModels", http.MethodGet, base+"/foundation-models", nil, signed(route), "",
			&listing); err != nil {
			log.Warn().Err(err).Str("region", region).Msg("Failed to list Bedrock foundation models")
		} else {
			got.foundations, got.read = listing.ModelSummaries, true
		}
		next := ""
		for {
			address := base + "/inference-profiles"
			if next != "" {
				address += "?" + url.Values{"nextToken": {next}}.Encode()
			}
			var page struct {
				Summaries []profile `json:"inferenceProfileSummaries"`
				NextToken string    `json:"nextToken"`
			}
			if err := aws.Call(ctx, client, "ListInferenceProfiles", http.MethodGet, address, nil, signed(route), "", &page); err != nil {
				log.Debug().Err(err).Str("region", region).Msg("Failed to list Bedrock inference profiles")
				break
			}
			got.profiles, got.read = append(got.profiles, page.Summaries...), true
			if next = page.NextToken; next == "" {
				break
			}
		}
	}
	if !bedrockprovider.MantleListed(route.BaseURL) {
		return got
	}
	host := bedrockprovider.MantleHost(region)
	for _, path := range mantlePaths {
		var reply any
		address := host + path + "/models"
		if err := aws.Call(ctx, client, "ListModels", http.MethodGet, address, nil, signed(route), "", &reply); err != nil {
			log.Debug().Err(err).Str("address", address).Msg("Failed to list Bedrock Mantle models")
			continue
		}
		object, _ := reply.(map[string]any)
		items, ok := object["data"].([]any)
		if !ok {
			log.Warn().Str("address", address).
				Msg("Bedrock Mantle models response missing data array; skipping")
			continue
		}
		got.mantle, got.read = append(got.mantle, mantleListing{Path: path, Items: items}), true
	}
	return got
}

// mantlePaths lists the API paths served by Bedrock Mantle.
var mantlePaths = []string{"/v1", "/openai/v1"}

// rowsOf merges foundation models, inference profiles, and Mantle models into deduplicated Facts rows.
func rowsOf(got replies) []provider.Facts {
	rows := make([]provider.Facts, 0, len(got.foundations)+len(got.profiles))
	at := map[string]int{}
	add := func(row provider.Facts) {
		if _, seen := at[row.ID]; row.ID == "" || seen {
			return
		}
		at[row.ID] = len(rows)
		rows = append(rows, row)
	}
	for _, model := range got.foundations {
		add(foundationRow(model))
	}
	for _, p := range got.profiles {
		add(profileRow(p, rows, at))
	}
	for _, listing := range got.mantle {
		for _, row := range models.Rows(listing.Items, nil) {
			row.Extra = map[string]any{extraMantlePath: listing.Path}
			i, listed := at[row.ID]
			if !listed {
				row.APIs = []provider.APIMode{provider.ModeCodexResponses}
				add(row)
				continue
			}
			held := &rows[i]
			if _, read := held.Extra[extraMantlePath]; read {
				continue
			}
			if !slices.Contains(held.APIs, provider.ModeCodexResponses) {
				held.APIs = append(held.APIs, provider.ModeCodexResponses)
			}
			held.Fill(row)
		}
	}
	return rows
}

// foundationRow converts a foundation model into provider.Facts.
func foundationRow(model foundation) provider.Facts {
	row := provider.Facts{ID: strings.TrimSpace(model.ModelID), Title: strings.TrimSpace(model.ModelName),
		Vendor: strings.TrimSpace(model.ProviderName), Inputs: modalities(model.InputModalities), Outputs: modalities(model.OutputModalities)}
	row.Kind = kindOf(row.Outputs)
	row.APIs = apisOf(row)
	status := strings.ToUpper(strings.TrimSpace(model.ModelLifecycle.Status))
	row.Deprecated = status == "LEGACY"
	row.Released = moment(model.ModelLifecycle.StartOfLifeTime)
	// Hide models not available on demand; they require an inference profile or provisioned throughput.
	onDemand := len(model.InferenceTypesSupported) == 0 || slices.ContainsFunc(model.InferenceTypesSupported, func(t string) bool {
		return strings.EqualFold(t, "ON_DEMAND")
	})
	streams := model.ResponseStreamingSupported == nil || *model.ResponseStreamingSupported
	row.Hidden = !onDemand || status != "" && status != "ACTIVE" && status != "LEGACY" || row.Kind == "chat" && !streams
	row.Extra = map[string]any{}
	extra := func(key string, value any) {
		switch stated := value.(type) {
		case string:
			if stated != "" {
				row.Extra[key] = stated
			}
		case []string:
			if len(stated) > 0 {
				row.Extra[key] = stated
			}
		case time.Time:
			if !stated.IsZero() {
				row.Extra[key] = stated.Format(time.RFC3339)
			}
		case *bool:
			if stated != nil {
				row.Extra[key] = *stated
			}
		}
	}
	extra(extraARN, model.ModelArn)
	extra(extraInference, model.InferenceTypesSupported)
	extra(extraCustomize, model.CustomizationsSupported)
	extra(extraStreaming, model.ResponseStreamingSupported)
	extra(extraLegacy, moment(model.ModelLifecycle.LegacyTime))
	extra(extraEndOfLife, moment(model.ModelLifecycle.EndOfLifeTime))
	extra(extraExtended, moment(model.ModelLifecycle.PublicExtendedAccessTime))
	if len(row.Extra) == 0 {
		row.Extra = nil
	}
	return row
}

// profileRow converts an inference profile into provider.Facts, inheriting metadata from its wrapped model.
func profileRow(p profile, rows []provider.Facts, at map[string]int) provider.Facts {
	row := provider.Facts{ID: strings.TrimSpace(p.InferenceProfileID), Title: strings.TrimSpace(p.InferenceProfileName)}
	row.Hidden = p.Status != "" && !strings.EqualFold(p.Status, "ACTIVE")
	row.Extra = map[string]any{}
	for key, value := range map[string]string{extraARN: p.InferenceProfileArn, extraDescription: strings.TrimSpace(p.Description),
		extraProfileType: p.Type} {
		if value != "" {
			row.Extra[key] = value
		}
	}
	for key, value := range map[string]time.Time{extraCreated: moment(p.CreatedAt), extraUpdated: moment(p.UpdatedAt)} {
		if !value.IsZero() {
			row.Extra[key] = value.Format(time.RFC3339)
		}
	}
	var arns []string
	for _, model := range p.Models {
		if model.ModelArn != "" {
			arns = append(arns, model.ModelArn)
		}
	}
	if len(arns) > 0 {
		row.Extra[extraProfiled] = arns
	}
	for _, arn := range arns {
		id := wrapped(arn)
		if id == "" {
			continue
		}
		row.Canonical = id
		i, listed := at[id]
		if !listed {
			continue
		}
		model := rows[i]
		row.Vendor, row.Inputs, row.Outputs, row.Kind = model.Vendor, slices.Clone(model.Inputs), slices.Clone(model.Outputs), model.Kind
		row.APIs, row.Deprecated, row.Released = slices.Clone(model.APIs), model.Deprecated, model.Released
		if model.Canonical != "" {
			row.Canonical = model.Canonical
		}
		if name, _ := model.Extra[bedrockprovider.ExtraModelName].(string); name != "" {
			row.Extra[bedrockprovider.ExtraModelName] = name
		} else if model.Title != "" {
			row.Extra[bedrockprovider.ExtraModelName] = model.Title
		}
		break
	}
	if len(row.Extra) == 0 {
		row.Extra = nil
	}
	return row
}

// wrapped extracts the foundation model or inference profile ID from an ARN.
func wrapped(arn string) string {
	for _, resource := range []string{":foundation-model/", ":inference-profile/"} {
		if _, id, ok := strings.Cut(arn, resource); ok {
			return strings.TrimSpace(id)
		}
	}
	return ""
}

// apisOf returns the preferred API modes for a chat model (Messages for SigV4 Anthropic, Converse otherwise).
func apisOf(row provider.Facts) []provider.APIMode {
	switch {
	case row.Kind != "chat":
		return nil
	case strings.EqualFold(row.Vendor, "anthropic"):
		return []provider.APIMode{provider.ModeAnthropicMessages}
	}
	return []provider.APIMode{provider.ModeBedrockConverse}
}

// modalities normalizes modality strings to lowercase, mapping "speech" to "audio".
func modalities(stated []string) []string {
	var out []string
	for _, modality := range stated {
		modality = strings.ToLower(strings.TrimSpace(modality))
		if modality == "speech" {
			modality = "audio"
		}
		if modality != "" && !slices.Contains(out, modality) {
			out = append(out, modality)
		}
	}
	return out
}

// kindOf determines the model kind from its output modalities.
func kindOf(outputs []string) string {
	for _, kind := range []struct{ output, kind string }{{"text", "chat"}, {"embedding", "embedding"}, {"image", "image"}, {"video", "video"},
		{"audio", "speech"}} {
		if slices.Contains(outputs, kind.output) {
			return kind.kind
		}
	}
	return ""
}

// moment parses a timestamp from Unix seconds or ISO 8601 text, returning the zero time otherwise.
func moment(value any) time.Time {
	switch stated := value.(type) {
	case float64:
		if stated > 0 {
			return time.Unix(int64(stated), 0).UTC()
		}
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02"} {
			if at, err := time.Parse(layout, strings.TrimSpace(stated)); err == nil {
				return at.UTC()
			}
		}
	}
	return time.Time{}
}

// priced populates standard and per-tier prices on each row from list.
func priced(rows []provider.Facts, list bedrockprovider.PriceList) {
	for i := range rows {
		row := &rows[i]
		standard, tiers, ok := list.Match(*row)
		if !ok {
			continue
		}
		if standard.Input != "" || standard.Output != "" {
			row.Price = &standard
		}
		for tier, price := range tiers {
			if row.Modes == nil {
				row.Modes = map[string]provider.Mode{}
			}
			row.Modes[tier] = provider.Mode{Price: &price}
		}
	}
}
