package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of monitoring, the labels a request may carry read each time they are shown
func Register(cfg *config.Config, labels func() []config.Option) {
	cfg.Register(config.Sections{
		{
			Key:    Key,
			Global: true,
			Title:  "Monitoring",
			About:  "Metrics and events for monitoring icebath",
			Group:  config.GroupApp,
			Order:  64,
		},
		{
			Key:    ExportKey,
			Parent: Key,
			Title:  "Collector export",
			About:  "Export metrics and events to OpenTelemetry",
			Order:  10,
			Settings: []config.Setting{
				{Key: Enabled, Title: "Enabled", About: "Export telemetry to an OpenTelemetry collector.",
					Help:    "Disabled by default. Exports exclude prompts, messages, and tool content.",
					Default: false, Env: []string{ExportVariable}},
				{Key: Endpoint, Title: "Address", About: "OpenTelemetry collector URL.",
					Help:    "For gRPC, enter the host and port. HTTP signals use separate paths under this URL.",
					Default: "", Empty: true, Starts: []string{"https://", "http://"}, Env: []string{"OTEL_EXPORTER_OTLP_ENDPOINT"}},
				{Key: Protocol, Title: "Protocol", About: "Protocol for sending telemetry.", Default: HTTP,
					Env: []string{"OTEL_EXPORTER_OTLP_PROTOCOL"},
					Options: config.Options(
						config.Option{Value: HTTP, Title: "HTTP", About: "Protobuf over HTTP, port 4318 by default"},
						config.Option{Value: JSON, Title: "HTTP with JSON", About: "JSON over HTTP"},
						config.Option{Value: GRPC, Title: "gRPC", About: "Port 4317 by default"},
					)},
				{Key: Headers, Title: "Headers", About: "Request headers whose values come from named variables.",
					Help:    "Values are read from the environment, profile .env, or secret store. Enter variable names here, not secret values.",
					Default: map[string]any{},
					Entry: &config.Entry{Noun: "header", Name: "Header name", IgnoreCase: true, Fields: []config.Setting{
						{Title: "Variable", About: "Variable containing the header value.", Default: ""}}}},
				{Key: Compression, Title: "Compression", About: "Request compression method.", Default: Gzip,
					Env: []string{"OTEL_EXPORTER_OTLP_COMPRESSION"}, Advanced: true,
					Options: config.Options(
						config.Option{Value: Gzip, Title: "Gzip", About: "Smaller requests"},
						config.Option{Value: None, Title: "None", About: "Uncompressed requests"},
					)},
				{Key: Timeout, Title: "Request timeout", About: "Maximum time for a telemetry request.",
					Help: "Overridden by OTEL_EXPORTER_OTLP_TIMEOUT, in milliseconds.", Default: 10 * time.Second,
					Min: config.Bound(time.Second), Max: config.Bound(5 * time.Minute), Advanced: true},
				{Key: Retry, Title: "Retry window", About: "How long to retry a failed batch before discarding it.",
					Help: "Honors collector retry delays within this window.", Default: time.Minute,
					Min: config.Bound(0), Max: config.Bound(time.Hour), Advanced: true},
				{Key: Interval, Title: "Export interval", About: "How often to export metrics.",
					Help: "Overridden by OTEL_METRIC_EXPORT_INTERVAL, in milliseconds.", Default: time.Minute,
					Min: config.Bound(5 * time.Second), Max: config.Bound(time.Hour)},
				{Key: Metrics, Title: "Metrics", About: "Export metrics such as service availability and memory usage.", Default: true},
				{Key: Events, Title: "Events", About: "Export events such as service failures and chat disconnections.", Default: true},
				{Key: Logs, Title: "Warnings and errors", About: "Export logged warnings and errors as events, excluding message text.",
					Default: true},
				{Key: Spans, Title: "Events as spans", About: "Also export events as trace spans.", Default: true,
					Advanced: true},
				{Key: Temporality, Title: "Metric totals", About: "Export running totals or changes since the last export.",
					Default: Cumulative, Env: []string{"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"}, Advanced: true,
					Options: config.Options(
						config.Option{Value: Cumulative, Title: "Cumulative", About: "Running totals, compatible with Prometheus"},
						config.Option{Value: Delta, Title: "Delta", About: "Changes since the previous export"},
					)},
				{Key: Queue, Title: "Queue size", About: "Maximum queued events before the oldest are discarded.",
					Default: QueueDefault, Counts: "events", Least: config.Num(100), Most: config.Num(100000), Advanced: true},
				{Key: Labels, Title: "Labels", About: "Labels sent with every request.",
					Help:    "Only listed label names are allowed. Values from OTEL_RESOURCE_ATTRIBUTES and OTEL_SERVICE_NAME follow the same restriction.",
					Default: map[string]any{}, Advanced: true,
					Entry: &config.Entry{Noun: "label", Name: "Label", Names: labels, Fields: []config.Setting{
						{Title: "Value", About: "Label value.", Default: ""}}}},
				{Key: Certificate, Title: "Trusted certificate", About: "Additional certificate to trust when verifying the collector.",
					Default: "", Empty: true, Env: []string{"OTEL_EXPORTER_OTLP_CERTIFICATE"}, Advanced: true,
					Path: &config.Path{Kind: config.PathFile, Exists: true}},
				{Key: ClientCertificate, Title: "Client certificate", About: "Client certificate for authenticating to the collector.",
					Default: "", Empty: true, Env: []string{"OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE"}, Advanced: true,
					Path: &config.Path{Kind: config.PathFile, Exists: true}},
				{Key: ClientKey, Title: "Client key", About: "Private key for the client certificate.", Default: "", Empty: true,
					Env: []string{"OTEL_EXPORTER_OTLP_CLIENT_KEY"}, Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
			},
		},
		{
			Key:    ScrapeKey,
			Parent: Key,
			Title:  "Prometheus",
			About:  "Expose Prometheus metrics at /metrics",
			Order:  20,
			Settings: []config.Setting{
				{Key: Scrape, Title: "Enabled", About: "Serve Prometheus metrics at /metrics.",
					Help: "Disabled by default. Metrics reveal agent activity.", Default: false},
				{Key: Access, Title: "Access", About: "Who can read the /metrics endpoint.", Default: Token,
					Help: "The token is stored as ICEBATH_METRICS_TOKEN in the server profile's .env and generated when first requested.",
					Options: config.Options(
						config.Option{Value: Token, Title: "Token required", About: "Require the token as a Bearer token or password"},
						config.Option{Value: Local, Title: "Local access", About: "Allow localhost without a token; require it elsewhere"},
						config.Option{Value: Open, Title: "Anyone"},
					)},
			},
		},
	})
}
