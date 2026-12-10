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

	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Where a Messages request is served: Anthropic's API or an endpoint speaking it, Bedrock's runtime, or Vertex AI
const (
	direct    = "direct"
	onBedrock = provider.PlatformBedrock
	onVertex  = provider.PlatformVertex
)

// Versions of the API the cloud platforms take in the body
const (
	apiVersion     = "2023-06-01"
	bedrockVersion = "bedrock-2023-05-31"
	vertexVersion  = "vertex-2023-10-16"
)

// Betas of the requests to Anthropic's API and the endpoints that speak it
const (
	interleavedBeta = "interleaved-thinking-2025-05-14"
	streamingBeta   = "fine-grained-tool-streaming-2025-05-14"
	longContextBeta = "context-1m-2025-08-07"
	fastBeta        = "fast-mode-2026-02-01"
	fallbackBeta    = "server-side-fallback-2026-07-01"
)

// Field of a Bedrock reply that says a guardrail replaced it
const guardrailAction = "amazon-bedrock-guardrailAction"

// Platform the route's requests are served on: the one its signing names, else the one the kind claiming its address or the route's kind
// serves Messages requests on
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

// Betas the endpoint takes: interleaved thinking and tool streaming, the 1M window on Bedrock and where the kind gates it behind its beta
// unless it was refused, neither of the last two where the kind refuses them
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

// Address and body of a Messages request on the platform: the API's /v1/messages. Bedrock's InvokeModel of the model, the version and
// betas in the body. Vertex's rawPredict of the model under the project and region its address names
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
	// A route that names no address is on the one its kind gives
	base := cmp.Or(normalized(p.route.BaseURL), normalized(p.spec.BaseURL))
	target, err := url.Parse(base)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return "", nil, fmt.Errorf("The Base URL %s must be a full address, such as https://host.", cmp.Or(p.route.BaseURL, p.spec.BaseURL))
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

// Origin, project and region of a Vertex address of the form projects/P/locations/R, the global region and its origin when it names none
func vertexTarget(base string) (string, string, string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", "", fmt.Errorf("The Vertex AI address %s must be a full address, such as https://host.", base)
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
		return "", "", "", errors.New("No Google Cloud project is known for Vertex AI. Set the project in /providers or set VERTEX_PROJECT_ID, or use credentials that include a project.")
	}
	// The host is the route's own, which the provider's plugin sets for the project's region, or which a proxy in front of Vertex AI is at
	return u.Scheme + "://" + u.Host, project, cmp.Or(region, "global"), nil
}

// Next Messages event of a Bedrock stream, the Anthropic event inside each chunk frame as a frame of its own. An exception frame as the
// provider's error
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
				return nil, fmt.Errorf("A piece of the Bedrock reply can't be read: %w", err)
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

// Whether the platform can't stream the request: a stream not supported, events out of order, or IAM denying Bedrock's streaming call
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
