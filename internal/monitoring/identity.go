package monitoring

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// resourceNames lists allowed user-configured resource attributes.
var resourceNames = []config.Option{
	{Value: "service.name", Title: "Service name", About: "icebath's name in the collector. Default: icebath"},
	{Value: "service.namespace", Title: "Service group", About: "icebath's service group"},
	{Value: "deployment.environment.name", Title: "Environment", About: "For example production or staging"},
	{Value: "cloud.provider", Title: "Cloud", About: "The cloud icebath runs in, such as aws or gcp"},
	{Value: "cloud.platform", Title: "Cloud service", About: "The cloud service that hosts icebath"},
	{Value: "cloud.region", Title: "Cloud region", About: "For example eu-west-1"},
	{Value: "k8s.cluster.name", Title: "Kubernetes cluster", About: "The cluster icebath runs in"},
	{Value: "k8s.namespace.name", Title: "Kubernetes namespace", About: "The namespace icebath runs in"},
}

// labelOptions returns the selectable resource attribute options for settings.
func labelOptions() []config.Option {
	return slices.Clone(resourceNames)
}

// safeValue restricts user resource attribute values to safe identifier characters.
var safeValue = lazyRegexp(`^[A-Za-z0-9._:/-]{1,128}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// cleanKept caps the cached redaction checks for label values.
const cleanKept = 4096

// clean reports whether text passes shared redaction unchanged, caching results up to cleanKept.
func (m *Monitoring) clean(text string) bool {
	m.cleaning.Lock()
	said, ok := m.cleaned[text]
	m.cleaning.Unlock()
	if ok {
		return said
	}
	said = redact.Shared(text) == text
	m.cleaning.Lock()
	if len(m.cleaned) < cleanKept {
		m.cleaned[text] = said
	}
	m.cleaning.Unlock()
	return said
}

// keySize is the HMAC key length in bytes.
const keySize = 32

// secret loads or generates the persistent HMAC key for opaque IDs, falling back to an ephemeral key on error.
func (m *Monitoring) secret() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.keyLoaded {
		return m.key
	}
	m.key, m.keyIssue, m.keyLoaded = loadKey(m.keyPath)
	return m.key
}

// KeyIssue returns any persistence error for the opaque ID key.
func (m *Monitoring) KeyIssue() string {
	m.secret()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keyIssue
}

// loadKey reads the HMAC key from path or generates and saves a new one.
func loadKey(path string) ([]byte, string, bool) {
	data, err := os.ReadFile(path)
	if err == nil && len(data) >= keySize {
		return data[:keySize], "", true
	}
	key := make([]byte, keySize)
	rand.Read(key)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return key, "Cannot read the monitoring ID key, so exported IDs will change on restart: " + err.Error() + ".", true
	}
	if err := fsx.Write(path, key, 0o600); err != nil {
		return key, "Cannot save the monitoring ID key, so exported IDs will change on restart: " + err.Error() + ".", true
	}
	return key, "", true
}

// Opaque hashes a user-chosen identifier into 16 hex characters using a local-only HMAC key.
func (m *Monitoring) Opaque(value string) string {
	mac := hmac.New(sha256.New, m.secret())
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

// Attribute is a resource key-value pair included on exported telemetry.
type Attribute struct {
	Key, Value string
}

// Resource returns the ordered process resource attributes and any rejected user attribute warnings.
func (m *Monitoring) Resource() ([]Attribute, []string) {
	given, dropped := m.given()
	version := release()
	name := "icebath"
	if value, ok := given["service.name"]; ok {
		name = value
	}
	attributes := []Attribute{
		{"service.name", name},
		{"service.version", version},
		{"service.instance.id", m.Instance()},
		{"icebath.install.id", m.Opaque("install:" + install.ID())},
		{"icebath.process.kind", string(m.Purpose())},
		{"icebath.supervisor", supervisor()},
		{"os.type", runtime.GOOS},
		{"host.arch", runtime.GOARCH},
		{"telemetry.sdk.name", "icebath"},
		{"telemetry.sdk.language", "go"},
		{"telemetry.sdk.version", version},
	}
	for _, option := range resourceNames {
		if value, ok := given[option.Value]; ok && option.Value != "service.name" {
			attributes = append(attributes, Attribute{option.Value, value})
		}
	}
	return attributes, dropped
}

// Instance returns a stable service.instance.id for the server, or a per-process ID for a program that runs an icebath server in its own
// process.
func (m *Monitoring) Instance() string {
	of := "instance:" + install.ID() + ":" + m.config.Dir() + ":" + string(m.Purpose())
	if m.Purpose() != install.Server {
		of += ":" + strconv.Itoa(os.Getpid()) + ":" + strconv.FormatInt(m.started.UnixNano(), 10)
	}
	return m.Opaque(of)
}

// release formats the build version for resource labels.
func release() string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '+':
			return r
		}
		return -1
	}, cmp.Or(install.Running().Shown(), "dev"))
}

// supervisor returns the process supervisor name (systemd, launchd, service, runit, container, or none).
func supervisor() string {
	if kind := install.Supervised().Kind; kind != "" {
		return kind
	}
	if proc.Contained() {
		return "container"
	}
	return "none"
}

// given collects valid user resource attributes from settings, OTEL_SERVICE_NAME, and OTEL_RESOURCE_ATTRIBUTES, returning rejected entries.
func (m *Monitoring) given() (map[string]string, []string) {
	kept, dropped := map[string]string{}, []string{}
	take := func(name, value, from string) {
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if _, taken := kept[name]; taken || name == "" {
			return
		}
		if !slices.ContainsFunc(resourceNames, func(o config.Option) bool { return o.Value == name }) {
			dropped = append(dropped, "Label "+name+" from "+from+" is not in the allowed resource attribute list.")
			return
		}
		if !safeValue().MatchString(value) || !m.clean(value) {
			dropped = append(dropped, "Label "+name+" from "+from+" contains disallowed characters or secrets and was skipped.")
			return
		}
		kept[name] = value
	}
	labels := cast.ToStringMap(m.config.Get(monitoringconfig.Labels))
	for _, name := range slices.Sorted(maps.Keys(labels)) {
		take(name, cast.ToString(labels[name]), "the settings")
	}
	if name := m.config.Getenv("OTEL_SERVICE_NAME"); name != "" {
		take("service.name", name, "OTEL_SERVICE_NAME")
	}
	for _, pair := range strings.Split(m.config.Getenv("OTEL_RESOURCE_ATTRIBUTES"), ",") {
		name, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		if decoded, err := url.PathUnescape(value); err == nil {
			value = decoded
		}
		take(name, value, "OTEL_RESOURCE_ATTRIBUTES")
	}
	return kept, dropped
}
