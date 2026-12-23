package transport

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Target platforms for Anthropic Messages requests.
const (
	direct    = "direct"
	onBedrock = provider.PlatformBedrock
	onVertex  = provider.PlatformVertex
)

// API version strings required in request bodies.
const (
	apiVersion     = "2023-06-01"
	bedrockVersion = "bedrock-2023-05-31"
	vertexVersion  = "vertex-2023-10-16"
)

// Anthropic beta feature flags.
const (
	interleavedBeta = "interleaved-thinking-2025-05-14"
	streamingBeta   = "fine-grained-tool-streaming-2025-05-14"
	longContextBeta = "context-1m-2025-08-07"
	fastBeta        = "fast-mode-2026-02-01"
	fallbackBeta    = "server-side-fallback-2026-07-01"
)

// guardrailAction marks a Bedrock response intercepted by a guardrail.
const guardrailAction = "amazon-bedrock-guardrailAction"

// platform returns direct, onBedrock, or onVertex based on route auth and provider specs.
func platform(route provider.Route, spec, hosted provider.Spec) string {
	kind := cmp.Or(hosted.MessagesPlatform, spec.MessagesPlatform)
	switch {
	case route.Auth == provider.AuthAWSSigV4 || kind == onBedrock:
		return onBedrock
	case route.Auth == provider.AuthGCPOAuth || kind == onVertex:
		return onVertex
	}
	return direct
}

// betas returns the anthropic-beta flags enabled for the target platform and provider spec.
func betas(where string, spec, hosted provider.Spec, drop1M bool) []string {
	out := []string{interleavedBeta, streamingBeta}
	switch {
	case where == onBedrock:
		if !drop1M {
			out = append(out, longContextBeta)
		}
		return out
	case where == onVertex:
		return out
	case (spec.MessagesLongContextBeta || hosted.MessagesLongContextBeta) && !drop1M:
		out = append(out, longContextBeta)
	}
	if spec.MessagesBasicBetas || hosted.MessagesBasicBetas {
		return slices.DeleteFunc(out, func(b string) bool { return b == streamingBeta || b == longContextBeta })
	}
	return out
}

// target builds the final request URL and marshaled JSON body for direct, Bedrock, or Vertex.
func (p *prepared) target(stream bool) (string, []byte, error) {
	body := maps.Clone(p.body)
	switch p.where {
	case onBedrock:
		body["anthropic_version"] = bedrockVersion
		if len(p.betas) > 0 {
			body["anthropic_beta"] = p.betas
		}
		delete(body, "model")
		delete(body, "stream")
		base := strings.TrimSpace(p.bedrockBase)
		base = cmp.Or(base, p.route.BaseURL)
		operation := "invoke"
		if stream {
			operation = "invoke-with-response-stream"
		}
		data, err := json.Marshal(body)
		return strings.TrimRight(base, "/") + aws.ModelPath(p.model, operation), data, err
	case onVertex:
		origin, project, region, err := vertexTarget(p.route.BaseURL)
		if err != nil {
			return "", nil, err
		}
		body["anthropic_version"] = vertexVersion
		delete(body, "model")
		method := "rawPredict"
		if stream {
			method = "streamRawPredict"
			body["stream"] = true
		} else {
			delete(body, "stream")
		}
		data, err := json.Marshal(body)
		return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/anthropic/models/%s:%s", origin, project, region, p.model, method), data, err
	}
	if stream {
		body["stream"] = true
	} else {
		delete(body, "stream")
	}
	// Fall back to the provider spec base URL when the route omits it.
	base := cmp.Or(normalized(p.route.BaseURL), normalized(p.spec.BaseURL))
	target, err := url.Parse(base)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return "", nil, fmt.Errorf("Base URL %q must include scheme and host, such as https://host.", cmp.Or(p.route.BaseURL, p.spec.BaseURL))
	}
	target.Path = strings.TrimRight(target.Path, "/") + "/v1/messages"
	if version := cmp.Or(p.hosted.MessagesAPIVersion, p.spec.MessagesAPIVersion); version != "" && !strings.Contains(base, "api-version") {
		query := target.Query()
		query.Set("api-version", version)
		target.RawQuery = query.Encode()
	}
	data, err := json.Marshal(body)
	return target.String(), data, err
}

// vertexTarget parses the origin, project, and region (defaulting to global) from a Vertex AI base URL.
func vertexTarget(base string) (string, string, string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", "", fmt.Errorf("Vertex AI URL %q must include scheme and host, such as https://host.", base)
	}
	project, region := "", ""
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		switch parts[i] {
		case "projects":
			project = parts[i+1]
		case "locations":
			region = parts[i+1]
		}
	}
	if project == "" {
		return "", "", "", errors.New("No Google Cloud project configured for Vertex AI. Set the project in /providers, set VERTEX_PROJECT_ID, or use credentials with a default project.")
	}
	// Preserve the configured scheme and host (regional host or custom proxy).
	return u.Scheme + "://" + u.Host, project, cmp.Or(region, "global"), nil
}

// bedrockEvents decodes AWS event-stream chunk frames into Anthropic SSE frames.
func bedrockEvents(body io.Reader, header http.Header) func() (*transport.Frame, error) {
	stream := transport.NewEventStream(body)
	return func() (*transport.Frame, error) {
		for {
			m, err := stream.Next()
			if err != nil {
				return nil, err
			}
			if failure := m.Exception(header); failure != nil {
				return nil, failure
			}
			if m.Header(":event-type") != "chunk" {
				continue
			}
			var chunk struct {
				Bytes *string `json:"bytes"`
			}
			if json.Unmarshal(m.Payload, &chunk) != nil || chunk.Bytes == nil {
				return nil, transport.FrameError(string(m.Payload), header)
			}
			data, err := base64.StdEncoding.DecodeString(*chunk.Bytes)
			if err != nil {
				return nil, fmt.Errorf("Failed to decode Bedrock stream chunk: %w", err)
			}
			var payload map[string]any
			if json.Unmarshal(data, &payload) != nil {
				return nil, transport.FrameError(string(data), header)
			}
			transport.ExactFields(payload, data, "input")
			event, _ := payload["type"].(string)
			if event == "ping" {
				continue
			}
			return &transport.Frame{Event: event, Data: string(data), Fields: map[string]string{}}, nil
		}
	}
}

// streamless reports whether an error indicates streaming is unsupported or denied by IAM.
func streamless(err error, where string) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*orderError](err); ok {
		return true
	}
	text := strings.ToLower(err.Error())
	if failure, ok := errors.AsType[*provider.APIError](err); ok && failure.Err != nil {
		text += " " + strings.ToLower(failure.Err.Error())
	}
	if strings.Contains(text, "stream") && strings.Contains(text, "not supported") {
		return true
	}
	return where == onBedrock && strings.Contains(text, "invokemodelwithresponsestream") &&
		anyIn(text, "accessdeniedexception", "unauthorizedexception", "not authorized", "accessdenied")
}
