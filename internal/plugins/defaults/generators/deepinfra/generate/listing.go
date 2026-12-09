package generate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	deepinfraconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	deepinfraprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// native returns DeepInfra's own API address: the scheme and host in the route's OpenAI-compatible address.
func native(base string) string {
	for _, address := range []string{base, deepinfraprovider.BaseURL} {
		if u, err := url.Parse(strings.TrimSpace(address)); err == nil && u.Scheme != "" && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
	}
	return ""
}

// headers returns the request headers for reading DeepInfra's own API, with the key when the route has a key.
func headers(route provider.Route) map[string]string {
	out := map[string]string{"Accept": "application/json"}
	for name, value := range route.ModelsKeyForm().Headers(route.APIKey) {
		out[name] = value
	}
	return out
}

// read returns DeepInfra's models for the kind: from DeepInfra's own model listing, otherwise from the DeepInfra provider's listing rows
// that state the kind.
func (s *services) read(ctx context.Context, cfg *config.Config, route provider.Route, kind generation.Kind) ([]generation.Model, error) {
	rows, err := s.listed(ctx, cfg, route)
	out := slices.DeleteFunc(rows, func(row generation.Model) bool { return row.Kind != kind })
	if len(out) > 0 {
		return out, nil
	}
	provided, failed := shaping.Rows(ctx, s.models, cfg, route)
	out = slices.DeleteFunc(provided, func(row generation.Model) bool { return row.Kind != kind })
	if len(out) > 0 {
		return out, nil
	}
	return nil, cmp.Or(err, failed, fmt.Errorf("DeepInfra does not list any %s models", kind))
}

// listed reads DeepInfra's own model listing: every model with the kind that its type or tags state, its title, description and price,
// and every other listed field. A reply in an unknown shape is logged and gives an empty list.
func (s *services) listed(ctx context.Context, cfg *config.Config, route provider.Route) ([]generation.Model, error) {
	address := native(route.BaseURL) + "/models/list"
	reply, err := listing.Get(ctx, cfg.Getenv, address, headers(route))
	if err != nil {
		return nil, httpx.Said(err, route.BaseURL, route.Shown())
	}
	items, ok := reply.([]any)
	if !ok {
		for _, key := range []string{"data", "models"} {
			if items, ok = generation.Object(reply)[key].([]any); ok {
				break
			}
		}
	}
	if !ok {
		return nil, listing.Unexpected("DeepInfra", address, reply)
	}
	var rows []generation.Model
	for _, raw := range items {
		item := generation.Object(raw)
		id := cmp.Or(listing.Text(item["model_name"]), listing.Text(item["id"]), listing.Text(item["name"]))
		if id == "" {
			continue
		}
		row := generation.Model{ID: id, Title: cmp.Or(listing.Text(item["display_name"]), listing.Text(item["title"])),
			Strengths: listing.Text(item["description"]), Price: price(item["pricing"])}
		shaping.Fill(item, &row)
		row.Kind, row.Inputs = kind(item)
		if row.Price == "" {
			row.Price = price(generation.Object(item["metadata"])["pricing"])
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 && len(items) > 0 {
		return nil, listing.Unexpected("DeepInfra", address, reply)
	}
	return rows, nil
}

// kind returns the kind of output a listed model's type states, such as image for text-to-image, and the inputs it names. A type in
// another form leaves the kind to the surface tag the listing gives, such as image-gen.
func kind(item map[string]any) (generation.Kind, []string) {
	for _, key := range []string{"type", "reported_type", "task"} {
		if inputs, output, ok := strings.Cut(strings.ToLower(listing.Text(item[key])), "-to-"); ok && output != "" {
			return generation.Kind(output), strings.Split(inputs, "-")
		}
	}
	tags := listing.Texts(item["tags"])
	tags = append(tags, listing.Texts(generation.Object(item["metadata"])["tags"])...)
	for _, tag := range tags {
		if surface, ok := strings.CutSuffix(strings.ToLower(tag), "-gen"); ok && surface != "" {
			return generation.Kind(surface), nil
		}
	}
	return "", nil
}

// price returns a listed price for the picker: every amount in the pricing, each with the unit in its key. Cents are shown in dollars.
// It is empty when the pricing does not state an amount.
func price(pricing any) string {
	object := generation.Object(pricing)
	var parts []string
	for _, key := range slices.Sorted(maps.Keys(object)) {
		amount, ok := object[key].(float64)
		if !ok {
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(listing.Text(object[key])), 64); err == nil {
				amount, ok = parsed, true
			}
		}
		if !ok || amount <= 0 {
			continue
		}
		unit := strings.ToLower(key)
		if !strings.Contains(unit, "cents") && !strings.HasPrefix(unit, "per_") && !strings.Contains(unit, "price") && !strings.Contains(unit, "cost") {
			continue
		}
		if rest, cents := strings.CutPrefix(unit, "cents_"); cents {
			amount, unit = amount/100, rest
		}
		unit = strings.TrimPrefix(unit, "per_")
		parts = append(parts, "$"+strconv.FormatFloat(amount, 'f', -1, 64)+" per "+strings.ReplaceAll(unit, "_", " "))
	}
	return strings.Join(parts, ", ")
}

// schema returns the request schema that DeepInfra publishes for the model, kept for a day. It is nil when DeepInfra publishes none or the
// reply has an unknown shape, which is logged.
func (s *services) schema(ctx context.Context, cfg *config.Config, route provider.Route, model string) map[string]any {
	if model == "" {
		return nil
	}
	base := native(route.BaseURL)
	return generation.Schema(ctx, cfg, deepinfraconfig.Name, model, []string{base}, func(ctx context.Context) (map[string]any, error) {
		parts := strings.Split(model, "/")
		for i, part := range parts {
			parts[i] = url.PathEscape(part)
		}
		address := base + "/models/" + strings.Join(parts, "/")
		reply, err := listing.Get(ctx, cfg.Getenv, address, headers(route))
		if err != nil {
			return nil, httpx.Said(err, route.BaseURL, route.Shown())
		}
		object := generation.Object(reply)
		for _, key := range []string{"in_schema", "input_schema", "schema", "inputs"} {
			if found := generation.Object(object[key]); found != nil && generation.Object(found["properties"]) != nil {
				return found, nil
			}
		}
		if object == nil {
			return nil, listing.Unexpected("DeepInfra", address, reply)
		}
		return nil, errors.New("DeepInfra does not publish a request schema for " + model)
	})
}

// properties returns the schema's properties by name, each with the references it makes resolved.
func properties(schema map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for name, raw := range generation.Object(schema["properties"]) {
		out[name] = resolve(schema, generation.Object(raw), 0)
	}
	return out
}

// resolve returns a schema node with its $ref followed and the branches of its allOf, anyOf or oneOf merged into it.
func resolve(root, node map[string]any, depth int) map[string]any {
	if node == nil || depth > 8 {
		return node
	}
	out := maps.Clone(node)
	if ref := listing.Text(node["$ref"]); strings.HasPrefix(ref, "#/") {
		var target any = root
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			target = generation.Object(target)[part]
		}
		for key, value := range resolve(root, generation.Object(target), depth+1) {
			if _, own := out[key]; !own {
				out[key] = value
			}
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		for _, branch := range generation.List(node, key) {
			for name, value := range resolve(root, generation.Object(branch), depth+1) {
				if _, own := out[name]; !own {
					out[name] = value
				}
			}
		}
	}
	return out
}

// enum returns the values a schema node lists as its only ones.
func enum(node map[string]any) []string {
	var out []string
	for _, value := range generation.List(node, "enum") {
		if value != nil {
			out = append(out, strings.TrimSpace(fmt.Sprint(value)))
		}
	}
	return out
}

// named reports whether a schema has a property with the word in its name.
func named(schema map[string]any, word string) bool {
	for name := range properties(schema) {
		if strings.Contains(strings.ToLower(name), word) {
			return true
		}
	}
	return false
}

// stated fills in the row with the facts in the model's published request schema: the listed sizes, aspect ratios, resolutions and
// lengths, whether it accepts a picture, and how many. A fact that the row's listing already states is kept.
func stated(schema map[string]any, row *generation.Model) {
	if schema == nil {
		return
	}
	row.Schema = schema
	pictures := false
	listed := properties(schema)
	for _, name := range slices.Sorted(maps.Keys(listed)) {
		node := listed[name]
		lower := strings.ToLower(name)
		values := enum(node)
		typed := listing.Text(node["type"])
		switch {
		case strings.Contains(lower, "aspect") && len(values) > 0 && len(row.Aspects) == 0:
			row.Aspects = values
		case strings.Contains(lower, "resolution") && len(values) > 0 && len(row.Resolutions) == 0:
			row.Resolutions = values
		case strings.Contains(lower, "size") && len(values) > 0 && len(row.Sizes) == 0:
			row.Sizes = values
		case strings.Contains(lower, "duration") || lower == "seconds":
			for _, value := range values {
				if n, err := strconv.Atoi(strings.TrimSuffix(value, "s")); err == nil {
					row.Durations = append(row.Durations, n)
				}
			}
			if least, ok := node["minimum"].(float64); ok && row.MinDuration == 0 {
				row.MinDuration = int(least)
			}
			if most, ok := node["maximum"].(float64); ok && row.MaxDuration == 0 {
				row.MaxDuration = int(most)
			}
			if len(row.Durations) > 0 {
				row.MinDuration = cmp.Or(row.MinDuration, slices.Min(row.Durations))
				row.MaxDuration = cmp.Or(row.MaxDuration, slices.Max(row.Durations))
			}
		case strings.Contains(lower, "image") && !strings.Contains(lower, "num") && !strings.Contains(lower, "size") && typed != "integer" &&
			typed != "number" && typed != "boolean":
			pictures = true
			if most, ok := node["maxItems"].(float64); ok && typed == "array" && row.References == 0 {
				row.References = int(most)
			}
		case lower == "prompt":
			if most, ok := node["maxLength"].(float64); ok && row.Prompt == 0 {
				row.Prompt = int(most)
			}
		}
	}
	if !pictures {
		row.Inputs = []string{"text"}
	} else if !slices.Contains(row.Inputs, "image") {
		row.Inputs = append(row.Inputs, "image")
	}
}
