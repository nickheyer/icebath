package provider

import (
	"cmp"
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var (
	// applicationProfile matches the resource type of an application inference profile ARN, compiled on first use.
	applicationProfile = lazyRegexp(`:application-inference-profile/`)
	// arnRegion matches the region of a Bedrock ARN, compiled on first use.
	arnRegion = lazyRegexp(`(?i)^arn:[^:]+:bedrock:([a-z0-9-]+):`)
)

// inference caches the foundation models application inference profiles stand for.
type inference struct {
	mu       sync.Mutex
	resolved map[string]string
}

// foundation returns the foundation model the application inference profile model stands for, asking the control plane of the route's
// region once and caching the answer. It returns model itself when model is not such a profile or the control plane cannot be asked.
func (p *inference) foundation(ctx context.Context, client *http.Client, route provider.Route, model string) string {
	if !applicationProfile().MatchString(model) {
		return model
	}
	p.mu.Lock()
	if p.resolved == nil {
		p.resolved = map[string]string{}
	}
	if found, ok := p.resolved[model]; ok {
		p.mu.Unlock()
		return found
	}
	p.mu.Unlock()
	region := cmp.Or(route.Region, bedrockconfig.RegionOf(route.BaseURL), bedrockconfig.DefaultRegion)
	if m := arnRegion().FindStringSubmatch(model); m != nil {
		region = m[1]
	}
	base := bedrockconfig.ControlURL(region)
	if route.Endpoint != nil {
		found, err := route.Endpoint(bedrockconfig.Control.ID, region)
		if err != nil {
			log.Debug().Str("inference_profile", model).Err(err).Msg("Inference profile resolution skipped")
			return model
		}
		base = found
	}
	bearer := ""
	if route.Sign == nil {
		bearer = strings.TrimSpace(route.APIKey)
	}
	var answer struct {
		Models []struct {
			ModelArn string `json:"modelArn"`
		} `json:"models"`
	}
	resolved := model
	address := strings.TrimRight(base, "/") + "/inference-profiles/" + strings.TrimPrefix(aws.ModelPath(model, ""), "/model/")
	address = strings.TrimSuffix(address, "/")
	if err := aws.Call(ctx, client, "GetInferenceProfile", http.MethodGet, address, nil, route.Sign, bearer, &answer); err != nil {
		log.Debug().Str("inference_profile", model).Err(err).Msg("Inference profile resolution skipped")
	} else {
		for _, m := range answer.Models {
			if m.ModelArn != "" {
				resolved = m.ModelArn
				break
			}
		}
	}
	p.mu.Lock()
	p.resolved[model] = resolved
	p.mu.Unlock()
	return resolved
}
