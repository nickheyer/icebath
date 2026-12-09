package models

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	kimicodingconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// listing reads a Moonshot kind's models listing at the route's own address: the platform address, or the coding endpoint once a
// coding plan's key moved the route there.
type listing struct {
	name string
	base string
}

func Register(registry *models.Registry) {
	registry.Register(listing{name: kimicodingconfig.GlobalName, base: kimicodingconfig.GlobalEndpoint})
	registry.Register(listing{name: kimicodingconfig.CNName, base: kimicodingconfig.CNEndpoint})
}

func (l listing) Kinds() []string {
	return []string{l.name}
}

// List returns every model the route's endpoint lists, with every fact each row states.
func (l listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	items, ok := models.Fetch(ctx, env.Config, env.Route, endpoint(cmp.Or(env.Route.BaseURL, l.base)))
	if !ok {
		return nil, false
	}
	return models.Rows(items, Read), true
}

// Read takes the abilities that Moonshot's listing states for one model beside the generic fields: image and video input, and reasoning.
func Read(item map[string]any, facts *provider.Facts) {
	for _, stated := range [][2]string{{"image", "supports_image_in"}, {"video", "supports_video_in"}} {
		input, field := stated[0], stated[1]
		takes, ok := item[field].(bool)
		if ok && len(facts.Inputs) == 0 {
			// A stated ability, either way, says the model reads text and what else it reads.
			facts.Inputs = []string{"text"}
		}
		if takes && !slices.Contains(facts.Inputs, input) {
			facts.Inputs = append(facts.Inputs, input)
		}
	}
	if reasons, ok := item["supports_reasoning"].(bool); ok {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, reasons
	}
}

// endpoint returns a base's models address. The coding endpoint lists its models under its v1 path.
func endpoint(base string) string {
	effective := strings.TrimRight(strings.TrimSpace(base), "/")
	if address, err := url.Parse(effective); err == nil && coding(address) && strings.TrimRight(address.Path, "/") == "/coding" {
		effective += "/v1"
	}
	return effective + "/models"
}

// coding reports whether the address is Moonshot's coding endpoint over https.
func coding(address *url.URL) bool {
	if port := address.Port(); port != "" {
		if number, err := strconv.Atoi(port); err != nil || number != 443 {
			return false
		}
	}
	path := strings.TrimRight(address.Path, "/")
	return strings.ToLower(address.Scheme) == "https" && strings.ToLower(address.Hostname()) == "api.kimi.com" && address.User == nil &&
		(path == "/coding" || path == "/coding/v1") && address.RawQuery == "" && address.Fragment == ""
}
