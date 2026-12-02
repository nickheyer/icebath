package generation

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Arguments image_generate gives every service, besides the creative controls, which no service's own argument may take
var sharedArguments = []string{"prompt", "aspect_ratio", "image_url", "reference_image_urls", "upscale", "model"}

// Whether image_generate gives every service an argument of the name, so no service's own argument may take it
func Shared(name string) bool {
	return slices.Contains(sharedArguments, name) || slices.Contains(Controls, name)
}

// Properties of the service's own arguments by name, a name image_generate gives every service left out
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

// The service's own arguments a call hands it: the values the person set on its page, the call's own over them, each checked against the
// schema the service declares before it is asked. Refused in words when the call gives one it does not declare, when its schema can't be
// read, or when a value does not fit; nil when it declares none and the call gives none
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
		return nil, &Refusal{Text: service + " takes no arguments of its own, so " + strs.And(unknown) + " can't be passed."}
	case len(unknown) > 0:
		return nil, &Refusal{Text: service + " takes no argument " + strs.And(unknown) + ". Its own arguments are " +
			strs.And(slices.Sorted(maps.Keys(properties))) + "."}
	case len(properties) == 0:
		return nil, nil
	}
	if err := schema.Check(t.Arguments); err != nil {
		return nil, &Refusal{Text: "The arguments " + service + " declares can't be read (" + strings.TrimSuffix(err.Error(), ".") +
			"), so none of them can be passed."}
	}
	out := map[string]any{}
	for name, value := range t.Defaults {
		if _, ok := properties[name]; ok {
			out[name] = value
		}
	}
	maps.Copy(out, given)
	if misfit := schema.Misfit(t.Arguments, out); misfit != "" {
		return nil, &Refusal{Text: "The arguments for " + service + " do not fit what it takes: " + misfit + "."}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// Factor an upscale enlarges a picture by: the one a call asks when the service takes it, else the first it takes; refused in words when
// the service upscales nothing or takes no such factor
func (t ImageTakes) Factor(service string, asked int) (int, error) {
	factors := make([]string, len(t.Factors))
	for i, factor := range t.Factors {
		factors[i] = strconv.Itoa(factor)
	}
	switch {
	case len(t.Factors) == 0:
		return 0, &Refusal{Text: service + " does not upscale pictures."}
	case asked == 0:
		return t.Factors[0], nil
	case !slices.Contains(t.Factors, asked):
		return 0, &Refusal{Text: service + " enlarges pictures " + strs.Or(factors) + " times, not " + strconv.Itoa(asked) + "."}
	}
	return asked, nil
}
