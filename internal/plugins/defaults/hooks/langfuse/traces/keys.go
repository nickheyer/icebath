package traces

import (
	"cmp"
	"net/url"
	"regexp"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
)

// Path of Langfuse's OpenTelemetry ingestion of traces below its address
const tracesPath = "/api/public/otel/v1/traces"

// Service the traces name when the profile's variables name none, as alpha named it
const defaultService = "icebath-agent"

// Starts of the keys Langfuse issues
const (
	publicPrefix = "pk-lf-"
	secretPrefix = "sk-lf-"
)

// What is left of a key after its start that a template holds rather than a key, and the words a template's key holds
var (
	templateRests = map[string]bool{"": true, "...": true, "***": true}
	templateWords = []string{"placeholder", "your-", "your_", "changeme", "change-me", "test-key", "example", "unset", "dummy", "xxx"}
)

// Variables of CI systems whose commit marks the release when the settings name none, in the order alpha read them
var releaseVariables = []string{"RENDER_GIT_COMMIT", "CI_COMMIT_SHA", "CIRCLE_SHA1", "SOURCE_VERSION", "TRAVIS_COMMIT", "GIT_COMMIT", "GITHUB_SHA",
	"BITBUCKET_COMMIT", "BUILD_SOURCEVERSION", "DRONE_COMMIT_SHA"}

// An environment Langfuse takes: lower case letters, digits, dashes and underscores, at most 40, not starting with langfuse
var environmentPattern = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)

// Where the traces of one profile go and with what, as its settings and variables say now
type Target struct {
	// The profile sends its traces, otherwise why not, a sentence a user reads
	On  bool
	Off string
	// The user turned sending on
	Enabled bool
	// Keys of the project, and whether each is set
	Public, Secret string
	// Address of the Langfuse as it is used, and as the settings write it, every ${NAME} kept, which is what a user is told
	Base, Shown string
	// Address the spans are posted to
	Endpoint string
	// The address is Langfuse Cloud's, whose keys carry their starts
	Cloud bool
	// What keeps the keys from being used, each a sentence. And what is odd of them without stopping them
	Problems, Warnings []string
	// Environment and release the traces are marked with, empty for none
	Environment, Release string
	// Service the resource names, and the other attributes of the resource the profile's variables give
	Service  string
	Resource [][2]string
	// Share of the traces kept, from 0 to 1
	Sample float64
	// What the traces carry of what sessions say, and the bounds of it
	Capture        string
	Chars, Depth   int
	Media, EndUser bool
	// Each step of the tracing is said in the log at info
	Verbose bool
}

// Where the traces of the profile go, as its settings say now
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
		t.Problems = append(t.Problems, "The address of Langfuse, "+t.Shown+", is not a web address. Set one such as "+
			langfuseconfig.DefaultBaseURL+" under Langfuse in the settings.")
	} else {
		host := strings.TrimRight(strings.ToLower(parsed.Hostname()), ".")
		t.Cloud = host == "langfuse.com" || strings.HasSuffix(host, ".langfuse.com")
	}
	t.check("public key", t.Public, publicPrefix)
	t.check("secret key", t.Secret, secretPrefix)
	if t.Public != "" && t.Public == t.Secret {
		t.Problems = append(t.Problems, "The public key and the secret key are the same. Copy each from the project's settings in Langfuse.")
	}
	if environment := strings.TrimSpace(cfg.GetString(langfuseconfig.Environment)); environment != "" {
		if environmentPattern.MatchString(environment) && !strings.HasPrefix(environment, "langfuse") {
			t.Environment = environment
		} else {
			t.Warnings = append(t.Warnings, "Langfuse takes no environment named "+environment+", so the traces are marked with none. Use lower "+
				"case letters, digits, dashes and underscores, not starting with langfuse.")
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
		t.Off = "Sending traces is off for this profile."
	case t.Public == "" || t.Secret == "":
		t.Off = "Both keys of the Langfuse project are needed. Set them under Langfuse in the settings."
	case len(t.Problems) > 0:
		t.Off = t.Problems[0]
	case strings.EqualFold(strings.TrimSpace(cfg.Getenv("LANGFUSE_TRACING_ENABLED")), "false"):
		t.Off = "LANGFUSE_TRACING_ENABLED is false in the profile's variables, which stops the traces whatever the settings say."
	case config.Yes(cfg.Getenv("OTEL_SDK_DISABLED")):
		t.Off = "OTEL_SDK_DISABLED is set in the profile's variables, which stops the traces whatever the settings say."
	default:
		t.On = true
	}
	return t
}

// What the traces carry of what sessions say, as the settings name it. A name they do not know is the masked text
func capture(cfg *config.Config) string {
	switch mode := strings.ToLower(strings.TrimSpace(cfg.GetString(langfuseconfig.Capture))); mode {
	case langfuseconfig.CaptureMetadata, langfuseconfig.CaptureFull:
		return mode
	}
	return langfuseconfig.CaptureSanitized
}

// Notes what is wrong with a key as given: a key a template holds, or one without the start Langfuse Cloud gives every key. Elsewhere a
// missing start is only said, a server of the user's own may issue keys of its own
func (t *Target) check(what, key, prefix string) {
	if key == "" {
		return
	}
	rest := strings.ToLower(strings.TrimPrefix(key, prefix))
	template := templateRests[rest]
	for _, word := range templateWords {
		template = template || strings.Contains(rest, word)
	}
	switch {
	case template:
		t.Problems = append(t.Problems, "The "+what+" looks like a template rather than a key Langfuse issued. Copy the real one from the "+
			"project's settings in Langfuse.")
	case !strings.HasPrefix(key, prefix) && t.Cloud:
		t.Problems = append(t.Problems, "The "+what+" does not start with "+prefix+", as every key of Langfuse Cloud does. Check that the two "+
			"keys are not swapped, and copy them again from the project's settings.")
	case !strings.HasPrefix(key, prefix):
		t.Warnings = append(t.Warnings, "The "+what+" does not start with "+prefix+". A Langfuse server of your own may issue such keys, "+
			"otherwise check that the two keys are not swapped.")
	}
}

// Name of the service the traces come from and the other attributes of their resource, as OpenTelemetry's variables of the profile give
// them: OTEL_SERVICE_NAME, then service.name of OTEL_RESOURCE_ATTRIBUTES, otherwise icebath-agent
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
