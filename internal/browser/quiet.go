package browser

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Unreachable loopback port used to blackhole unwanted Chromium background endpoints.
const deadEndpoint = "http://127.0.0.1:9"

// Flags disabling Chromium telemetry, updates, sync, and Google service calls.
var quietSwitches = []string{
	"--no-first-run", "--no-default-browser-check", "--disable-search-engine-choice-screen",
	"--disable-background-networking", "--disable-component-update", "--disable-default-apps",
	"--disable-component-extensions-with-background-pages", "--disable-sync",
	"--disable-breakpad", "--metrics-recording-only", "--disable-domain-reliability", "--disable-field-trial-config",
	"--variations-server-url=" + deadEndpoint,
	"--component-updater=url-source=" + deadEndpoint + ",disable-pings",
	"--gcm-checkin-url=" + deadEndpoint, "--gcm-registration-url=" + deadEndpoint, "--gcm-mcs-endpoint=" + deadEndpoint,
	"--gaia-url=" + deadEndpoint, "--google-apis-url=" + deadEndpoint,
	"--google-doodle-url=" + deadEndpoint, "--third-party-doodle-url=" + deadEndpoint,
}

// Chromium features disabled to prevent background network requests and UI promos.
var quietFeatures = []string{
	"Translate", "NetworkTimeServiceQuerying", "OptimizationHints", "OptimizationTargetPrediction",
	"OptimizationGuideOnDeviceModel", "MediaRouter", "AutofillServerCommunication", "AimEnabled",
	"AimServerEligibilityEnabled", "AimServerRequestOnStartupEnabled", "PreconnectToSearch", "NtpOneGoogleBar",
	"NtpMiddleSlotPromo",
}

const (
	disableFeatures = "--disable-features="
	enableFeatures  = "--enable-features="
)

// QuietArgs returns the command-line flags applied to suppress background Chromium traffic.
func QuietArgs() []string {
	return append(slices.Clone(quietSwitches), disableFeatures+strings.Join(quietFeatures, ","))
}

// MergeFeatures combines duplicate --disable-features and --enable-features flags into single flags.
func MergeFeatures(argv []string) []string {
	lists := map[string][]string{}
	out := make([]string, 0, len(argv))
	for _, arg := range argv {
		prefix := ""
		for _, p := range []string{disableFeatures, enableFeatures} {
			if strings.HasPrefix(arg, p) {
				prefix = p
			}
		}
		if prefix == "" {
			out = append(out, arg)
			continue
		}
		if _, seen := lists[prefix]; !seen {
			out = append(out, prefix)
			lists[prefix] = nil
		}
		for _, name := range strings.Split(arg[len(prefix):], ",") {
			if name != "" && !slices.Contains(lists[prefix], name) {
				lists[prefix] = append(lists[prefix], name)
			}
		}
	}
	for i, arg := range out {
		if names, ok := lists[arg]; ok {
			out[i] = arg + strings.Join(names, ",")
		}
	}
	return out
}

// quietFiles builds Chromium preference overlays; owned=true also disables browser sign-in.
func quietFiles(owned bool) map[string]map[string]any {
	prefs := map[string]any{
		"search":                map[string]any{"suggest_enabled": false},
		"net":                   map[string]any{"network_prediction_options": 2},
		"alternate_error_pages": map[string]any{"enabled": false},
		"safebrowsing":          map[string]any{"enabled": false, "enhanced": false},
		"browser":               map[string]any{"enable_spellchecking": false},
		"spellcheck":            map[string]any{"use_spelling_service": false},
		"translate":             map[string]any{"enabled": false},
		"profile":               map[string]any{"password_manager_leak_detection": false},
	}
	if owned {
		prefs["signin"] = map[string]any{"allowed": false, "allowed_on_next_startup": false}
	}
	return map[string]map[string]any{
		"Default/Preferences": prefs,
		"Local State": {
			"network_time":            map[string]any{"network_time_queries_enabled": false},
			"user_experience_metrics": map[string]any{"reporting_enabled": false},
		},
	}
}

// merge deep-merges keys into an existing JSON object, treating missing or invalid input as empty.
func merge(existing []byte, keys map[string]any) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(existing))
		decoder.UseNumber()
		var parsed any
		if decoder.Decode(&parsed) == nil {
			if obj, ok := parsed.(map[string]any); ok {
				doc = obj
			}
		}
	}
	setAll(doc, keys)
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(doc); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func setAll(dst, src map[string]any) {
	for k, v := range src {
		if sub, ok := v.(map[string]any); ok {
			child, ok := dst[k].(map[string]any)
			if !ok {
				child = map[string]any{}
				dst[k] = child
			}
			setAll(child, sub)
			continue
		}
		dst[k] = v
	}
}

// Seed writes quiet Chromium preferences into userDataDir atomically.
func Seed(userDataDir string, owned bool) error {
	for rel, keys := range quietFiles(owned) {
		path := filepath.Join(userDataDir, filepath.FromSlash(rel))
		existing, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		data, err := merge(existing, keys)
		if err != nil {
			return err
		}
		if err := fsx.Write(path, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Runner executes a command with stdin in a remote or sandbox environment.
type Runner func(argv []string, stdin []byte) ([]byte, int, error)

const writeScript = `mkdir -p "$(dirname "$1")" && cat > "$1.icebath-tmp" && mv -f "$1.icebath-tmp" "$1"`

// SeedRemote writes quiet Chromium preferences into a remote or sandbox userDataDir.
func SeedRemote(userDataDir string, owned bool, run Runner) error {
	for rel, keys := range quietFiles(owned) {
		path := strings.TrimRight(userDataDir, "/") + "/" + rel
		existing, code, err := run([]string{"bash", "-c", `[ -e "$1" ] || exit 3; cat "$1"`, "icebath-read-pref", path}, nil)
		if err != nil {
			return err
		}
		switch code {
		case 0:
		case 3:
			existing = nil
		default:
			return fmt.Errorf("reading %s ended with exit code %d", path, code)
		}
		data, err := merge(existing, keys)
		if err != nil {
			return err
		}
		if _, code, err := run([]string{"bash", "-c", writeScript, "icebath-write-pref", path}, data); err != nil {
			return err
		} else if code != 0 {
			return fmt.Errorf("writing %s ended with exit code %d", path, code)
		}
	}
	return nil
}
