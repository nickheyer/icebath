package monitoring

import (
	"cmp"
	"crypto/tls"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Default local OpenTelemetry collector endpoints.
const (
	localHTTP = "http://localhost:4318"
	localGRPC = "http://localhost:4317"
)

// leastInterval is the minimum metric export interval.
const leastInterval = 5 * time.Second

// Plan stores the resolved OpenTelemetry export settings.
type Plan struct {
	// Whether export is enabled, and the reason if disabled.
	On  bool
	Off string
	// Per-signal destination, protocol, compression, and headers.
	Targets map[string]Target
	// Request timeout, batch retry duration, and metric export interval.
	Timeout, Retry, Interval time.Duration
	// Enabled signal categories.
	Metrics, Events, Logs, Spans bool
	// Whether counters and histograms export deltas instead of cumulative totals.
	Delta bool
	// Maximum queued events before dropping oldest items.
	Queue int
	// Configuration errors such as missing header environment variables or unreadable certificates.
	Problems []string
}

// Target describes the resolved export destination and transport options for one signal.
type Target struct {
	Signal string
	// Transport protocol (http/protobuf, http/json, or grpc).
	Protocol string
	// HTTP endpoint URL or gRPC dial target.
	Address string
	// Disables TLS for gRPC connections.
	Plain bool
	// Payload compression (gzip or none).
	Compression string
	// Request headers keyed by header name.
	Headers map[string]string
	// Redacted endpoint address safe for display.
	Shown string
	// True when falling back to the default localhost collector address.
	Standard bool
	// Custom TLS configuration and source file key, or nil to use system roots.
	TLS   *tls.Config
	certs string
}

// Plan resolves the current monitoring configuration and OpenTelemetry environment variables.
func (m *Monitoring) Plan() Plan {
	cfg := m.config
	plan := Plan{On: cfg.GetBool(monitoringconfig.Enabled), Targets: map[string]Target{}, Metrics: cfg.GetBool(monitoringconfig.Metrics),
		Events: cfg.GetBool(monitoringconfig.Events), Logs: cfg.GetBool(monitoringconfig.Logs), Spans: cfg.GetBool(monitoringconfig.Spans),
		Retry: cfg.GetDuration(monitoringconfig.Retry), Queue: max(cfg.GetInt(monitoringconfig.Queue), 1),
		Delta: strings.EqualFold(cfg.GetString(monitoringconfig.Temporality), monitoringconfig.Delta) ||
			strings.EqualFold(cfg.Getenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"), "lowmemory")}
	switch {
	case !plan.On:
		plan.Off = "Telemetry export is off. Enable it in /settings monitoring to send to a collector."
	case config.Yes(cfg.Getenv("OTEL_SDK_DISABLED")):
		plan.On, plan.Off = false, "Export is disabled because OTEL_SDK_DISABLED is set."
	}
	plan.Timeout = cmp.Or(millis(cfg.Getenv("OTEL_EXPORTER_OTLP_TIMEOUT")), cfg.GetDuration(monitoringconfig.Timeout), 10*time.Second)
	plan.Interval = max(cmp.Or(millis(cfg.Getenv("OTEL_METRIC_EXPORT_INTERVAL")), cfg.GetDuration(monitoringconfig.Interval), time.Minute),
		leastInterval)
	headers, missing := m.headers("")
	for _, name := range missing {
		plan.Problems = append(plan.Problems, "Header "+name+" is configured, but its environment variable is unset.")
	}
	for _, signal := range Signals {
		target := m.target(signal, headers)
		var problems []string
		target.TLS, target.certs, problems = m.certificates(signal)
		for _, problem := range problems {
			if !slices.Contains(plan.Problems, problem) {
				plan.Problems = append(plan.Problems, problem)
			}
		}
		plan.Targets[signal] = target
	}
	return plan
}

// millis parses a positive integer millisecond string, returning 0 if invalid.
func millis(text string) time.Duration {
	n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Millisecond
}

// either returns the signal-specific OTEL_EXPORTER_OTLP_<SIGNAL>_<KEY> value or falls back to OTEL_EXPORTER_OTLP_<KEY>.
func (m *Monitoring) either(signal, what string) string {
	if value := strings.TrimSpace(m.config.Getenv("OTEL_EXPORTER_OTLP_" + strings.ToUpper(signal) + "_" + what)); value != "" {
		return value
	}
	return strings.TrimSpace(m.config.Getenv("OTEL_EXPORTER_OTLP_" + what))
}

// target resolves the protocol, compression, headers, and endpoint for one telemetry signal.
func (m *Monitoring) target(signal string, headers map[string]string) Target {
	cfg := m.config
	protocol := strings.ToLower(cmp.Or(strings.TrimSpace(m.config.Getenv("OTEL_EXPORTER_OTLP_"+strings.ToUpper(signal)+"_PROTOCOL")),
		cfg.GetString(monitoringconfig.Protocol)))
	if !slices.Contains([]string{monitoringconfig.HTTP, monitoringconfig.JSON, monitoringconfig.GRPC}, protocol) {
		protocol = monitoringconfig.HTTP
	}
	compression := strings.ToLower(cmp.Or(strings.TrimSpace(m.config.Getenv("OTEL_EXPORTER_OTLP_"+strings.ToUpper(signal)+"_COMPRESSION")),
		cfg.GetString(monitoringconfig.Compression)))
	if compression != monitoringconfig.Gzip {
		compression = monitoringconfig.None
	}
	target := Target{Signal: signal, Protocol: protocol, Compression: compression, Headers: maps.Clone(headers)}
	own, _ := m.headers(signal)
	maps.Copy(target.Headers, own)
	address := strings.TrimSpace(m.config.Getenv("OTEL_EXPORTER_OTLP_" + strings.ToUpper(signal) + "_ENDPOINT"))
	whole := address != ""
	if address == "" {
		address = strings.TrimSpace(cfg.GetString(monitoringconfig.Endpoint))
	}
	if address == "" {
		address, target.Standard = localHTTP, true
		if protocol == monitoringconfig.GRPC {
			address = localGRPC
		}
	}
	if protocol == monitoringconfig.GRPC {
		target.Address, target.Plain = dialed(address, config.Yes(m.either(signal, "INSECURE")))
		target.Shown = Shown(address)
		return target
	}
	if !strings.Contains(address, "://") {
		address = "https://" + address
		if httpx.Loopback(hostOf(address)) {
			address = "http://" + strings.TrimPrefix(address, "https://")
		}
	}
	if !whole {
		address = strings.TrimRight(address, "/") + "/v1/" + signal
	}
	target.Address, target.Shown = address, Shown(address)
	return target
}

// dialed extracts the gRPC host:port (defaulting to 4317) and plaintext flag from an address.
func dialed(address string, insecure bool) (string, bool) {
	plain := insecure
	switch {
	case strings.HasPrefix(address, "http://"):
		plain = true
	case strings.HasPrefix(address, "https://"):
		plain = false
	}
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		address = parsed.Host
	}
	address = strings.TrimRight(address, "/")
	if _, _, err := net.SplitHostPort(address); err != nil {
		address = net.JoinHostPort(strings.Trim(address, "[]"), "4317")
	}
	return address, plain
}

// hostOf returns the hostname from address, or "" if invalid.
func hostOf(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// Shown strips credentials, query parameters, and fragments from address, including schemeless gRPC endpoints.
func Shown(address string) string {
	raw := strings.TrimSpace(address)
	if raw == "" {
		return ""
	}
	schemeless := !strings.Contains(raw, "://")
	candidate := raw
	if schemeless {
		candidate = "dns://" + raw
	}
	if parsed, err := url.Parse(candidate); err == nil && (parsed.Host != "" || !schemeless) {
		parsed.User, parsed.RawQuery, parsed.ForceQuery, parsed.Fragment, parsed.RawFragment = nil, "", false, "", ""
		out := parsed.String()
		if schemeless {
			out = strings.TrimPrefix(out, "dns://")
		}
		return out
	}
	if end := strings.IndexAny(raw, "?#"); end >= 0 {
		raw = raw[:end]
	}
	head, rest, hasScheme := strings.Cut(raw, "://")
	if hasScheme {
		head += "://"
	} else {
		head, rest = "", raw
	}
	authority, tail, hasPath := strings.Cut(rest, "/")
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	if hasPath {
		return head + authority + "/" + tail
	}
	return head + authority
}

// headers parses OTEL headers from the environment and settings, returning any headers with missing env vars.
func (m *Monitoring) headers(signal string) (map[string]string, []string) {
	out := map[string]string{}
	name := "OTEL_EXPORTER_OTLP_HEADERS"
	if signal != "" {
		name = "OTEL_EXPORTER_OTLP_" + strings.ToUpper(signal) + "_HEADERS"
	}
	for _, pair := range strings.Split(m.config.Getenv(name), ",") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		if decoded, err := url.PathUnescape(strings.TrimSpace(value)); err == nil {
			value = decoded
		}
		out[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	if signal != "" {
		return out, nil
	}
	var missing []string
	given := cast.ToStringMap(m.config.Get(monitoringconfig.Headers))
	for _, header := range slices.Sorted(maps.Keys(given)) {
		variable := strings.TrimSpace(cast.ToString(given[header]))
		value := ""
		if variable != "" {
			value = m.config.Getenv(variable)
		}
		if value == "" {
			missing = append(missing, header)
			continue
		}
		out[header] = value
	}
	return out, missing
}

// certificates loads custom CA and mTLS client certificates from environment variables or settings.
func (m *Monitoring) certificates(signal string) (*tls.Config, string, []string) {
	cfg := m.config
	trusted := fsx.ExpandHome(cmp.Or(m.either(signal, "CERTIFICATE"), cfg.GetString(monitoringconfig.Certificate)))
	client := fsx.ExpandHome(cmp.Or(m.either(signal, "CLIENT_CERTIFICATE"), cfg.GetString(monitoringconfig.ClientCertificate)))
	key := fsx.ExpandHome(cmp.Or(m.either(signal, "CLIENT_KEY"), cfg.GetString(monitoringconfig.ClientKey)))
	var problems []string
	if trusted == "" && client == "" && key == "" {
		return nil, "", nil
	}
	files := trusted + "\x00" + client + "\x00" + key
	out := &tls.Config{MinVersion: tls.VersionTLS12}
	if trusted != "" {
		pool := httpx.Pool(cfg.Getenv)
		data, err := os.ReadFile(trusted)
		switch {
		case err != nil:
			problems = append(problems, "Cannot read trusted certificate: "+err.Error()+".")
		case !pool.AppendCertsFromPEM(data):
			problems = append(problems, "Trusted certificate file contains no valid PEM certificates.")
		default:
			out.RootCAs = pool
		}
	}
	switch {
	case client != "" && key != "":
		pair, err := tls.LoadX509KeyPair(client, key)
		if err != nil {
			problems = append(problems, "Cannot load client certificate and key: "+err.Error()+".")
		} else {
			out.Certificates = []tls.Certificate{pair}
		}
	case client != "" || key != "":
		problems = append(problems, "Client certificate and client key must both be set or both left empty.")
	}
	return out, files, problems
}
