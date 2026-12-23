package generation

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sharedArguments lists built-in image_generate parameters that services cannot override with custom arguments.
var sharedArguments = []string{"prompt", "aspect_ratio", "image_url", "reference_image_urls", "upscale", "model"}

// Shared reports whether name is a built-in image_generate parameter or creative control.
func Shared(name string) bool {
	return slices.Contains(sharedArguments, name) || slices.Contains(Controls, name)
}

// Properties returns the service's custom argument schemas by name, excluding shared image_generate parameters.
func (t ImageTakes) Properties() map[string]map[string]any {
	properties, _ := t.Arguments["properties"].(map[string]any)
	out := map[string]map[string]any{}
	for name, property := range properties {
		if held, ok := property.(map[string]any); ok && !Shared(name) {
			out[name] = held
		}
	}
	return out
}

// Checked validates and merges the service's default argument values with given overrides against the declared JSON schema.
// It returns a Refusal if any argument is undeclared, the schema is invalid, or a value fails validation.
func (t ImageTakes) Checked(service string, given map[string]any) (map[string]any, error) {
	properties := t.Properties()
	var unknown []string
	for name := range given {
		if _, ok := properties[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	slices.Sort(unknown)
	switch {
	case len(unknown) > 0 && len(properties) == 0:
		return nil, &Refusal{Text: service + " has no custom arguments, so " + strs.And(unknown) + " cannot be passed."}
	case len(unknown) > 0:
		return nil, &Refusal{Text: service + " does not accept " + strs.And(unknown) + ". Supported custom arguments: " +
			strs.And(slices.Sorted(maps.Keys(properties))) + "."}
	case len(properties) == 0:
		return nil, nil
	}
	if err := schema.Check(t.Arguments); err != nil {
		return nil, &Refusal{Text: "The argument schema for " + service + " is invalid (" + strings.TrimSuffix(err.Error(), ".") +
			"), so custom arguments cannot be passed."}
	}
	out := map[string]any{}
	for name, value := range t.Defaults {
		if _, ok := properties[name]; ok {
			out[name] = value
		}
	}
	maps.Copy(out, given)
	if misfit := schema.Misfit(t.Arguments, out); misfit != "" {
		return nil, &Refusal{Text: "Invalid arguments for " + service + ": " + misfit + "."}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// Factor returns the requested upscale factor if supported by the service, or the default factor when asked is 0.
// It returns a Refusal if the service does not support upscaling or rejects the requested factor.
func (t ImageTakes) Factor(service string, asked int) (int, error) {
	factors := make([]string, len(t.Factors))
	for i, factor := range t.Factors {
		factors[i] = strconv.Itoa(factor)
	}
	switch {
	case len(t.Factors) == 0:
		return 0, &Refusal{Text: service + " does not support image upscaling."}
	case asked == 0:
		return t.Factors[0], nil
	case !slices.Contains(t.Factors, asked):
		return 0, &Refusal{Text: service + " supports upscale factors " + strs.Or(factors) + ", not " + strconv.Itoa(asked) + "."}
	}
	return asked, nil
}
