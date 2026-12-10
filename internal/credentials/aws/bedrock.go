package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// BedrockRuntime describes the AWS Bedrock Runtime service and its FIPS regions (no dual-stack support).
var BedrockRuntime = Service{ID: "bedrock_runtime", Title: "Bedrock Runtime", Prefix: "bedrock-runtime", FIPSPrefix: "bedrock-runtime-fips",
	FIPS: []string{"us-east-1", "us-east-2", "us-west-2", "ca-central-1", "us-gov-east-1", "us-gov-west-1"}}

// BedrockControl describes the AWS Bedrock control plane service and its FIPS regions (no dual-stack support).
var BedrockControl = Service{ID: "bedrock", Title: "Bedrock control plane", Prefix: "bedrock", FIPSPrefix: "bedrock-fips",
	FIPS: []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "ca-west-1", "us-gov-east-1", "us-gov-west-1"}}

// BedrockMantle describes Bedrock Mantle, serving OpenAI-compatible Responses API endpoints on dual-stack domains without FIPS or custom endpoint overrides.
var BedrockMantle = Service{Title: "Bedrock Mantle", Prefix: "bedrock-mantle", FIPSPrefix: "bedrock-mantle-fips", Stacked: true}

// bedrockRegion extracts the AWS region from Bedrock runtime, control-plane, Mantle, or VPC endpoint hostnames.
var bedrockRegion = regexp.MustCompile(`(?:^|\.)bedrock(?:-runtime|-mantle)?(?:-fips)?\.([a-z]{2,4}(?:-[a-z]+)+-\d+)\.`)

// EndpointRegion returns the AWS region parsed from a Bedrock URL or hostname, or "" if unmatched.
func EndpointRegion(address string) string {
	if m := bedrockRegion.FindStringSubmatch(strings.ToLower(hostOf(address)) + "."); m != nil {
		return m[1]
	}
	return ""
}

// ControlURL returns the standard HTTPS endpoint URL for the Bedrock control plane in region.
func ControlURL(region string) string {
	return "https://" + BedrockControl.host(region, Variant{})
}

// MantleURL returns the Bedrock Mantle OpenAI-compatible base URL for region.
func MantleURL(region string) string {
	return "https://" + BedrockMantle.host(region, Variant{}) + "/openai/v1"
}

// ModelPath builds the Bedrock runtime path for operation on model, percent-encoding reserved bytes except colons.
func ModelPath(model, operation string) string {
	var b strings.Builder
	for i := 0; i < len(model); i++ {
		c := model[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~', c == ':':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return "/model/" + b.String() + "/" + operation
}

// ErrorOf extracts the AWS error code and message from response headers, JSON body, or HTTP status.
func ErrorOf(header http.Header, status int, body []byte) (string, string) {
	var payload map[string]any
	_ = json.Unmarshal(body, &payload)
	message, _ := payload["message"].(string)
	if message == "" {
		message, _ = payload["Message"].(string)
	}
	code := header.Get("x-amzn-ErrorType")
	for _, key := range []string{"__type", "code", "Code"} {
		if code != "" {
			break
		}
		code, _ = payload[key].(string)
	}
	if code == "" {
		code = strconv.Itoa(status)
	}
	code, _, _ = strings.Cut(code, ":")
	if i := strings.LastIndexByte(code, '#'); i >= 0 {
		code = code[i+1:]
	}
	return strings.TrimSpace(code), message
}

// Call executes an AWS JSON API request using sign or a bearer token, decoding the response into out.
func Call(ctx context.Context, client *http.Client, operation, method, address string, in any, sign func(*http.Request, []byte) error, bearer string,
	out any) error {
	var body []byte
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = data
	}
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Accept", "application/json")
	switch {
	case sign != nil:
		if err := sign(request, body); err != nil {
			return err
		}
	case bearer != "":
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		code, message := ErrorOf(response.Header, response.StatusCode, data)
		return &ServiceError{Operation: operation, StatusCode: response.StatusCode, Code: code, Message: message}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

var (
	applicationProfile = regexp.MustCompile(`:application-inference-profile/`)
	arnRegion          = regexp.MustCompile(`(?i)^arn:[^:]+:bedrock:([a-z0-9-]+):`)
)

// ApplicationProfile reports whether model is a Bedrock application inference profile ARN.
func ApplicationProfile(model string) bool {
	return applicationProfile.MatchString(model)
}

// Profiles caches resolved target model ARNs for Bedrock application inference profiles.
type Profiles struct {
	mu       sync.Mutex
	resolved map[string]string
}

// Resolve looks up the underlying model ARN for an application inference profile, caching the result.
// Returns model unchanged if it is not an application profile or if resolution fails.
func (p *Profiles) Resolve(ctx context.Context, client *http.Client, model, region string, control func(region string) (string, error),
	sign func(*http.Request, []byte) error, bearer string) string {
	if !ApplicationProfile(model) {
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
	if m := arnRegion.FindStringSubmatch(model); m != nil {
		region = m[1]
	}
	var answer struct {
		Models []struct {
			ModelArn string `json:"modelArn"`
		} `json:"models"`
	}
	resolved := model
	base := ControlURL(region)
	if control != nil {
		found, err := control(region)
		if err != nil {
			log.Debug().Str("inference_profile", model).Err(err).Msg("Inference profile resolution skipped")
			return model
		}
		base = found
	}
	address := strings.TrimRight(base, "/") + "/inference-profiles/" + strings.TrimPrefix(ModelPath(model, ""), "/model/")
	address = strings.TrimSuffix(address, "/")
	if err := Call(ctx, client, "GetInferenceProfile", http.MethodGet, address, nil, sign, bearer, &answer); err != nil {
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

// Signer returns a SigV4 request signer for service, using the request's Bedrock region when available or falling back to region.
func Signer(keys Provider, service, region string) func(request *http.Request, body []byte) error {
	return func(request *http.Request, body []byte) error {
		current, err := keys.Retrieve(request.Context())
		if err != nil {
			return err
		}
		signing := region
		if named := EndpointRegion(request.URL.Host); named != "" {
			signing = named
		}
		return Sign(request, body, current, service, signing, time.Now())
	}
}

// VerifyBedrock confirms that the AWS credentials can reach the Bedrock control plane and list models in region.
func VerifyBedrock(ctx context.Context, env httpx.Env, chain *Chain, region string) (int, error) {
	control, err := chain.Endpoint(BedrockControl, region)
	if err != nil {
		return 0, err
	}
	var reply struct {
		ModelSummaries []struct {
			ModelID string `json:"modelId"`
		} `json:"modelSummaries"`
	}
	client := httpx.Client(env, 15*time.Second)
	address := strings.TrimRight(control.URL, "/") + "/foundation-models?byOutputModality=TEXT"
	if err := Call(ctx, client, "ListFoundationModels", http.MethodGet, address, nil, Signer(chain, "bedrock", region), "", &reply); err != nil {
		return 0, err
	}
	return len(reply.ModelSummaries), nil
}
