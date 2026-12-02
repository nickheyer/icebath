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

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Labels a person may give every request, by the settings or OTEL_RESOURCE_ATTRIBUTES, each with what a person calls it: a label of
// another name is never sent
var resourceNames = []config.Option{
	{Value: "service.name", Title: "Service name", About: "What the collector calls icebath, icebath unless given"},
	{Value: "service.namespace", Title: "Service group", About: "A group of services icebath is one of"},
	{Value: "deployment.environment.name", Title: "Environment", About: "Such as production or staging"},
	{Value: "cloud.provider", Title: "Cloud", About: "The cloud icebath runs in, such as aws or gcp"},
	{Value: "cloud.platform", Title: "Cloud service", About: "The service of the cloud icebath runs on"},
	{Value: "cloud.region", Title: "Cloud region", About: "Such as eu-west-1"},
	{Value: "k8s.cluster.name", Title: "Kubernetes cluster", About: "The cluster icebath runs in"},
	{Value: "k8s.namespace.name", Title: "Kubernetes namespace", About: "The namespace icebath runs in"},
}

// Labels a person may give, as the settings offer them
func labelOptions() []config.Option {
	return slices.Clone(resourceNames)
}

// What a label a person gave may hold: words of letters, digits and the marks of names and addresses, at most 128
var safeValue = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,128}$`)

// Words whose redaction is remembered, the most of them: the words of the code that labels carry are few, and a word past these is checked
// each time it comes
const cleanKept = 4096

// Whether the one redaction of what leaves this computer leaves the text as it is, so it holds no secret, address of mail or number; what
// it said of a word is remembered, as the same words come with every event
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

// Bytes of the key ids are made with
const keySize = 32

// The key the ids of what a person named are made with: read from the monitoring folder of the settings folder, made there the first time;
// a key of this process alone when it can't be kept, which the doctor says
func (m *Monitoring) secret() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.keyLoaded {
		return m.key
	}
	m.key, m.keyIssue, m.keyLoaded = loadKey(m.keyPath)
	return m.key
}

// Why the key can't be kept, so the ids change at every start; empty while it is kept
func (m *Monitoring) KeyIssue() string {
	m.secret()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keyIssue
}

// The key at the path, made and written there when it is missing; one made for this process with why when it can't be read or written
func loadKey(path string) ([]byte, string, bool) {
	data, err := os.ReadFile(path)
	if err == nil && len(data) >= keySize {
		return data[:keySize], "", true
	}
	key := make([]byte, keySize)
	rand.Read(key)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return key, "The key of the ids sent to the collector can't be read, so they change at every start: " + err.Error() + ".", true
	}
	if err := fsx.Write(path, key, 0o600); err != nil {
		return key, "The key of the ids sent to the collector can't be kept, so they change at every start: " + err.Error() + ".", true
	}
	return key, "", true
}

// The id a thing a person named leaves this computer as, such as a profile or a job: sixteen hex digits of its digest under a key that
// never leaves, the same for the same thing on this install and saying nothing of it elsewhere
func (m *Monitoring) Opaque(value string) string {
	mac := hmac.New(sha256.New, m.secret())
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

// One label every request carries, of the process it comes from
type Attribute struct {
	Key, Value string
}

// What every request says of the process it comes from, in the order it is sent, and the labels a person gave that are not sent, each with
// why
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

// The id of this process as the collector names it: of the install, the settings folder and the server, the same from one start to the
// next; or of a window, which is one process and starts anew each time
func (m *Monitoring) Instance() string {
	of := "instance:" + install.ID() + ":" + m.config.Dir() + ":" + string(m.Purpose())
	if m.Purpose() != install.Server {
		of += ":" + strconv.Itoa(os.Getpid()) + ":" + strconv.FormatInt(m.started.UnixNano(), 10)
	}
	return m.Opaque(of)
}

// Version of this build as the export names it, the marks a label can't hold taken out
func release() string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '+':
			return r
		}
		return -1
	}, cmp.Or(install.Running().Shown(), "dev"))
}

// What supervises this process, one word: systemd, launchd, service, runit, container, or none
func supervisor() string {
	if kind := install.Supervised().Kind; kind != "" {
		return kind
	}
	if proc.Contained() {
		return "container"
	}
	return "none"
}

// The labels a person gave every request, by name, kept to the names allowed and values that are safe words: the settings first, then
// OTEL_SERVICE_NAME, then OTEL_RESOURCE_ATTRIBUTES; and what was not kept, each in a sentence
func (m *Monitoring) given() (map[string]string, []string) {
	kept, dropped := map[string]string{}, []string{}
	take := func(name, value, from string) {
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if _, taken := kept[name]; taken || name == "" {
			return
		}
		if !slices.ContainsFunc(resourceNames, func(o config.Option) bool { return o.Value == name }) {
			dropped = append(dropped, "The label "+name+" of "+from+" is not one that is sent.")
			return
		}
		if !safeValue.MatchString(value) || !m.clean(value) {
			dropped = append(dropped, "The label "+name+" of "+from+" holds more than a plain word, so it is not sent.")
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
