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

// Addresses of a collector on this computer, the standard ones OpenTelemetry names, used when no address is set
const (
	localHTTP = "http://localhost:4318"
	localGRPC = "http://localhost:4317"
)

// Least time between two sends of the measures
const leastInterval = 5 * time.Second

// The export as the settings and the variables of OpenTelemetry say it, read again before each send
type Plan struct {
	// The export is on, otherwise why not
	On  bool
	Off string
	// Of each signal: where it goes, by what protocol, how compressed, and the headers each request carries
	Targets map[string]Target
	// Longest one request may take, how long a failed batch is tried again, how often the measures are sent
	Timeout, Retry, Interval time.Duration
	// What is sent: the measures, the events, the warnings and errors of the log, the events as spans too
	Metrics, Events, Logs, Spans bool
	// Totals as what changed since the last send rather than as they stand
	Delta bool
	// Most events that wait to be sent
	Queue int
	// What keeps the export from being whole, each a sentence: a variable a header names that is not set, a certificate that does not read
	Problems []string
}

// Where one signal goes and how
type Target struct {
	Signal string
	// HTTP with protobuf, HTTP with JSON, or gRPC
	Protocol string
	// The web address a request over HTTP is posted to. Over gRPC, the address it dials
	Address string
	// Over gRPC, the connection is not encrypted
	Plain bool
	// gzip or none
	Compression string
	// Headers each request carries, by name
	Headers map[string]string
	// The address as a user reads it, with no password or query
	Shown string
	// The address was not set, so the standard one of this computer is used
	Standard bool
	// Certificates of the requests, nil for those of this computer alone, and the files they were read from, which tell one set from another
	TLS   *tls.Config
	certs string
}

// The export as it stands now
func (m *Monitoring) Plan() Plan {
	cfg := m.config
	plan := Plan{On: cfg.GetBool(monitoringconfig.Enabled), Targets: map[string]Target{}, Metrics: cfg.GetBool(monitoringconfig.Metrics),
		Events: cfg.GetBool(monitoringconfig.Events), Logs: cfg.GetBool(monitoringconfig.Logs), Spans: cfg.GetBool(monitoringconfig.Spans),
		Retry: cfg.GetDuration(monitoringconfig.Retry), Queue: max(cfg.GetInt(monitoringconfig.Queue), 1),
		Delta: strings.EqualFold(cfg.GetString(monitoringconfig.Temporality), monitoringconfig.Delta) ||
			strings.EqualFold(cfg.Getenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"), "lowmemory")}
	switch {
	case !plan.On:
		plan.Off = "The export is off. Turn on Sending in /settings monitoring to send to a collector."
	case config.Yes(cfg.Getenv("OTEL_SDK_DISABLED")):
		plan.On, plan.Off = false, "OTEL_SDK_DISABLED is set, which turns the export off regardless of the settings."
	}
	plan.Timeout = cmp.Or(millis(cfg.Getenv("OTEL_EXPORTER_OTLP_TIMEOUT")), cfg.GetDuration(monitoringconfig.Timeout), 10*time.Second)
	plan.Interval = max(cmp.Or(millis(cfg.Getenv("OTEL_METRIC_EXPORT_INTERVAL")), cfg.GetDuration(monitoringconfig.Interval), time.Minute),
		leastInterval)
	headers, missing := m.headers("")
	for _, name := range missing {
		plan.Problems = append(plan.Problems, "The header "+name+" is configured, but its environment variable is not set.")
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

// Length of time of a variable that counts milliseconds, as those of OpenTelemetry do. Zero for none or one that is no whole number
func millis(text string) time.Duration {
	n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Millisecond
}

// The variable of the signal when it is set, otherwise the one of every signal: OTEL_EXPORTER_OTLP_LOGS_TIMEOUT, then
// OTEL_EXPORTER_OTLP_TIMEOUT
func (m *Monitoring) either(signal, what string) string {
	if value := strings.TrimSpace(m.config.Getenv("OTEL_EXPORTER_OTLP_" + strings.ToUpper(signal) + "_" + what)); value != "" {
		return value
	}
	return strings.TrimSpace(m.config.Getenv("OTEL_EXPORTER_OTLP_" + what))
}

// Where the signal goes and how: the protocol of the signal's variable or the settings. The address of the signal's variable as it is,
// otherwise the address of the settings with the signal's path below it over HTTP, otherwise the standard one of this computer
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

// The host and port a gRPC connection dials of an address, and whether it goes unencrypted: an address of http says so, one of https
// does not, one of no scheme as the insecure variable says. The port is 4317 when it names none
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

// Host an address names, empty for none
func hostOf(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// The address as a user reads it: no password and no query
func Shown(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return address
	}
	parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
	return parsed.String()
}

// Headers every request of the signal carries, of every signal for none: OTEL_EXPORTER_OTLP_HEADERS (or the signal's), then the headers of
// the settings, each read from the variable it names. And the names of the headers whose variables are not set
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

// Certificates the requests of the signal use: the trusted one added to the authorities of the environment, the client's pair when both are
// given, each of the signal's variable, otherwise the variable of every signal, otherwise the settings. nil when none is given. The files
// they were read from, and the problems with what is given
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
			problems = append(problems, "The trusted certificate can't be read: "+err.Error()+".")
		case !pool.AppendCertsFromPEM(data):
			problems = append(problems, "The trusted certificate file has no PEM certificate.")
		default:
			out.RootCAs = pool
		}
	}
	switch {
	case client != "" && key != "":
		pair, err := tls.LoadX509KeyPair(client, key)
		if err != nil {
			problems = append(problems, "The client certificate and key can't be used: "+err.Error()+".")
		} else {
			out.Certificates = []tls.Certificate{pair}
		}
	case client != "" || key != "":
		problems = append(problems, "A client certificate needs its key and the key its certificate. Set both, or neither.")
	}
	return out, files, problems
}
