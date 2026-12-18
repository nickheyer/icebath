package traces

import (
	"cmp"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
)

// tracesPath is the Langfuse OTLP trace ingestion path.
const tracesPath = "/api/public/otel/v1/traces"

// defaultService is the fallback OpenTelemetry service.name.
const defaultService = "icebath-agent"

// Expected prefixes for Langfuse project API keys.
const (
	publicPrefix = "pk-lf-"
	secretPrefix = "sk-lf-"
)

// templateRest reports whether rest, what a key holds past its prefix, is a placeholder of an unconfigured template key.
func templateRest(rest string) bool {
	return rest == "" || rest == "..." || rest == "***"
}

// Placeholder words used to detect unconfigured template keys.
var (
	templateWords = []string{"placeholder", "your-", "your_", "changeme", "change-me", "test-key", "example", "unset", "dummy", "xxx"}
)

// releaseVariables lists CI environment variables checked for fallback release metadata.
var releaseVariables = []string{"RENDER_GIT_COMMIT", "CI_COMMIT_SHA", "CIRCLE_SHA1", "SOURCE_VERSION", "TRAVIS_COMMIT", "GIT_COMMIT", "GITHUB_SHA",
	"BITBUCKET_COMMIT", "BUILD_SOURCEVERSION", "DRONE_COMMIT_SHA"}

// environmentPattern validates Langfuse environment names, compiled on first use.
var environmentPattern = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9_-]{1,40}$`) })

// Target stores resolved Langfuse export settings and validation state for a profile.
type Target struct {
	// Active export flag and reason when disabled or invalid.
	On  bool
	Off string
	// Whether tracing is enabled in config.
	Enabled bool
	// Configured API keys.
	Public, Secret string
	// Effective base URL and unexpanded display URL.
	Base, Shown string
	// Full OTLP trace export URL.
	Endpoint string
	// True when targeting Langfuse Cloud.
	Cloud bool
	// Validation errors and non-fatal warnings.
	Problems, Warnings []string
	// Optional trace environment and release tags.
	Environment, Release string
	// OpenTelemetry service name and extra resource attributes.
	Service  string
	Resource [][2]string
	// Trace sampling rate in [0, 1].
	Sample float64
	// Capture mode, truncation bounds, and privacy flags.
	Capture        string
	Chars, Depth   int
	Media, EndUser bool
	// Enables info-level tracing logs.
	Verbose bool
}

// traces.Of resolves and validates Langfuse export settings for cfg.
func Of(cfg *config.Config) Target {
	t := Target{Enabled: cfg.GetBool(langfuseconfig.Enabled), Public: strings.TrimSpace(cfg.GetString(langfuseconfig.PublicKey)),
		Secret: strings.TrimSpace(cfg.GetString(langfuseconfig.SecretKey)), Capture: capture(cfg), Chars: max(cfg.GetInt(langfuseconfig.MaxChars), 100),
		Depth: max(cfg.GetInt(langfuseconfig.MaxDepth), 0), Media: cfg.GetBool(langfuseconfig.Media), EndUser: cfg.GetBool(langfuseconfig.EndUser),
		Verbose: cfg.GetBool(langfuseconfig.Verbose)}
	t.Base = strings.TrimRight(cmp.Or(strings.TrimSpace(cfg.GetString(langfuseconfig.BaseURL)), langfuseconfig.DefaultBaseURL), "/")
	t.Shown = strings.TrimRight(cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(langfuseconfig.BaseURL))), langfuseconfig.DefaultBaseURL), "/")
	t.Endpoint = t.Base + tracesPath
	if path := strings.TrimSpace(cfg.Getenv("LANGFUSE_OTEL_TRACES_EXPORT_PATH")); path != "" {
		t.Endpoint = t.Base + "/" + strings.TrimLeft(path, "/")
	}
	parsed, err := url.Parse(t.Base)
	if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
		t.Problems = append(t.Problems, "Invalid Langfuse address \""+t.Shown+"\". Set a valid HTTP(S) URL such as "+
			langfuseconfig.DefaultBaseURL+" in Langfuse settings.")
	} else {
		host := strings.TrimRight(strings.ToLower(parsed.Hostname()), ".")
		t.Cloud = host == "langfuse.com" || strings.HasSuffix(host, ".langfuse.com")
	}
	t.check("public key", t.Public, publicPrefix)
	t.check("secret key", t.Secret, secretPrefix)
	if t.Public != "" && t.Public == t.Secret {
		t.Problems = append(t.Problems, "Public key and secret key are identical. Copy each key from your Langfuse project settings.")
	}
	if environment := strings.TrimSpace(cfg.GetString(langfuseconfig.Environment)); environment != "" {
		if environmentPattern().MatchString(environment) && !strings.HasPrefix(environment, "langfuse") {
			t.Environment = environment
		} else {
			t.Warnings = append(t.Warnings, "Invalid Langfuse environment \""+environment+"\", so it is omitted. Use up to 40 lowercase "+
				"letters, digits, dashes, or underscores, not starting with langfuse.")
		}
	}
	t.Release = strings.TrimSpace(cfg.GetString(langfuseconfig.Release))
	for _, name := range releaseVariables {
		if t.Release != "" {
			break
		}
		t.Release = strings.TrimSpace(cfg.Getenv(name))
	}
	t.Service, t.Resource = resource(cfg)
	t.Sample = min(max(cast.ToFloat64(cfg.Get(langfuseconfig.SampleRate)), 0), 1)
	switch {
	case !t.Enabled:
		t.Off = "Trace export is disabled for this profile."
	case t.Public == "" || t.Secret == "":
		t.Off = "Both Langfuse project keys are required. Set them in Langfuse settings."
	case len(t.Problems) > 0:
		t.Off = t.Problems[0]
	case strings.EqualFold(strings.TrimSpace(cfg.Getenv("LANGFUSE_TRACING_ENABLED")), "false"):
		t.Off = "LANGFUSE_TRACING_ENABLED is false in environment variables, overriding settings."
	case config.Yes(cfg.Getenv("OTEL_SDK_DISABLED")):
		t.Off = "OTEL_SDK_DISABLED is set in environment variables, overriding settings."
	default:
		t.On = true
	}
	return t
}

// capture returns the normalized capture mode, defaulting to sanitized.
func capture(cfg *config.Config) string {
	switch mode := strings.ToLower(strings.TrimSpace(cfg.GetString(langfuseconfig.Capture))); mode {
	case langfuseconfig.CaptureMetadata, langfuseconfig.CaptureFull:
		return mode
	}
	return langfuseconfig.CaptureSanitized
}

// check validates a Langfuse key against placeholder patterns and expected cloud prefixes.
func (t *Target) check(what, key, prefix string) {
	if key == "" {
		return
	}
	rest := strings.ToLower(strings.TrimPrefix(key, prefix))
	template := templateRest(rest)
	for _, word := range templateWords {
		template = template || strings.Contains(rest, word)
	}
	switch {
	case template:
		t.Problems = append(t.Problems, "The "+what+" looks like a placeholder template. Copy the real key from your Langfuse project settings.")
	case !strings.HasPrefix(key, prefix) && t.Cloud:
		t.Problems = append(t.Problems, "The "+what+" does not start with "+prefix+", which Langfuse Cloud keys require. Verify that public "+
			"and secret keys are not swapped.")
	case !strings.HasPrefix(key, prefix):
		t.Warnings = append(t.Warnings, "The "+what+" does not start with "+prefix+". Self-hosted servers may use custom keys. Otherwise, "+
			"verify the keys are not swapped.")
	}
}

// resource extracts service.name and OTEL_RESOURCE_ATTRIBUTES from environment variables.
func resource(cfg *config.Config) (string, [][2]string) {
	var pairs [][2]string
	service := ""
	for item := range strings.SplitSeq(cfg.Getenv("OTEL_RESOURCE_ATTRIBUTES"), ",") {
		key, value, ok := strings.Cut(item, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			continue
		}
		if unescaped, err := url.PathUnescape(strings.TrimSpace(value)); err == nil {
			value = unescaped
		}
		if key == "service.name" {
			service = value
			continue
		}
		pairs = append(pairs, [2]string{key, strings.TrimSpace(value)})
	}
	return cmp.Or(strings.TrimSpace(cfg.Getenv("OTEL_SERVICE_NAME")), service, defaultService), pairs
}
