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
			About:  "How icebath stands, read by the tools of an operator",
			Group:  config.GroupApp,
			Order:  64,
		},
		{
			Key:    ExportKey,
			Parent: Key,
			Title:  "Collector export",
			About:  "What is sent to an OpenTelemetry collector, and where",
			Order:  10,
			Settings: []config.Setting{
				{Key: Enabled, Title: "Sending", About: "Send how icebath stands to a collector of OpenTelemetry.",
					Help:    "Nothing leaves this computer until this is on. Prompts, messages and what tools read or write are never sent.",
					Default: false, Env: []string{ExportVariable}},
				{Key: Endpoint, Title: "Address", About: "The web address of the collector, such as http://localhost:4318.",
					Help:    "Over gRPC its address and port, such as http://localhost:4317. Over HTTP each signal goes to a path of its own below it.",
					Default: "", Zero: "This computer", Starts: []string{"https://", "http://"}, Env: []string{"OTEL_EXPORTER_OTLP_ENDPOINT"}},
				{Key: Protocol, Title: "Protocol", About: "How the requests reach the collector.", Default: HTTP,
					Env: []string{"OTEL_EXPORTER_OTLP_PROTOCOL"},
					Options: config.Options(
						config.Option{Value: HTTP, Title: "HTTP", About: "Protobuf over HTTP, port 4318 by default"},
						config.Option{Value: JSON, Title: "HTTP with JSON", About: "JSON over HTTP, for collectors that read JSON alone"},
						config.Option{Value: GRPC, Title: "gRPC", About: "Port 4317 by default"},
					)},
				{Key: Headers, Title: "Headers", About: "Headers each request carries, each read from a variable you name.",
					Help: "Such as Authorization from OTLP_TOKEN. The variable comes from the environment, the .env of the profile or a secret store, " +
						"never from the settings.", Default: map[string]any{},
					Entry: &config.Entry{Noun: "header", Name: "Header name", IgnoreCase: true, Fields: []config.Setting{
						{Title: "Variable", About: "The variable that holds the value of the header.", Default: ""}}}},
				{Key: Compression, Title: "Compression", About: "Whether the requests are compressed.", Default: Gzip,
					Env: []string{"OTEL_EXPORTER_OTLP_COMPRESSION"}, Advanced: true,
					Options: config.Options(
						config.Option{Value: Gzip, Title: "Gzip", About: "Smaller requests"},
						config.Option{Value: None, Title: "None", About: "For collectors that take no compression"},
					)},
				{Key: Timeout, Title: "Request time", About: "How long one request may take before it counts as failed.",
					Help: "OTEL_EXPORTER_OTLP_TIMEOUT, in milliseconds, wins over this.", Default: 10 * time.Second,
					Min: config.Bound(time.Second), Max: config.Bound(5 * time.Minute), Advanced: true},
				{Key: Retry, Title: "Tried again for", About: "How long a batch that failed is tried again before it is dropped.",
					Help: "A collector that asks for a wait is waited for, within this time.", Default: time.Minute, Zero: "Not tried again",
					Min: config.Bound(0), Max: config.Bound(time.Hour), Advanced: true},
				{Key: Interval, Title: "Measures every", About: "How often the measures are sent.",
					Help: "OTEL_METRIC_EXPORT_INTERVAL, in milliseconds, wins over this.", Default: time.Minute,
					Min: config.Bound(5 * time.Second), Max: config.Bound(time.Hour)},
				{Key: Metrics, Title: "Measures", About: "Send the measures, such as the services up and the memory in use.", Default: true},
				{Key: Events, Title: "Events", About: "Send events, such as a service that died or a chat app that went offline.", Default: true},
				{Key: Logs, Title: "Warnings and errors", About: "Send the warnings and errors of the log as events, without their text.",
					Default: true},
				{Key: Spans, Title: "Events as spans", About: "Send each event as a span too, for collectors that read traces.", Default: true,
					Advanced: true},
				{Key: Temporality, Title: "Counting", About: "Whether totals are sent as they stand or as what changed since the last send.",
					Default: Cumulative, Env: []string{"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"}, Advanced: true,
					Options: config.Options(
						config.Option{Value: Cumulative, Title: "Since the start", About: "Each total as it stands, as Prometheus reads it"},
						config.Option{Value: Delta, Title: "Since the last send", About: "What each total grew by, as some services ask"},
					)},
				{Key: Queue, Title: "Events waiting", About: "How many events may wait to be sent before the oldest are dropped.",
					Default: QueueDefault, Counts: "events", Least: config.Num(100), Most: config.Num(100000), Advanced: true},
				{Key: Labels, Title: "Labels", About: "Labels every request carries, such as the name of the environment.",
					Help:    "Kept to the names offered. OTEL_RESOURCE_ATTRIBUTES and OTEL_SERVICE_NAME are read too, kept to the same names.",
					Default: map[string]any{}, Advanced: true,
					Entry: &config.Entry{Noun: "label", Name: "Label", Names: labels, Fields: []config.Setting{
						{Title: "Value", About: "The word it carries, such as production.", Default: ""}}}},
				{Key: Certificate, Title: "Trusted certificate", About: "A certificate the collector is checked against, besides those of this computer.",
					Default: "", Zero: "System certificates", Env: []string{"OTEL_EXPORTER_OTLP_CERTIFICATE"}, Advanced: true,
					Path: &config.Path{Kind: config.PathFile, Exists: true}},
				{Key: ClientCertificate, Title: "Client certificate", About: "The certificate icebath shows a collector that asks for one.",
					Default: "", Zero: "None", Env: []string{"OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE"}, Advanced: true,
					Path: &config.Path{Kind: config.PathFile, Exists: true}},
				{Key: ClientKey, Title: "Client key", About: "The private key of the client certificate.", Default: "", Zero: "None",
					Env: []string{"OTEL_EXPORTER_OTLP_CLIENT_KEY"}, Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
			},
		},
		{
			Key:    ScrapeKey,
			Parent: Key,
			Title:  "Scraping",
			About:  "The measures served for Prometheus at /metrics",
			Order:  20,
			Settings: []config.Setting{
				{Key: Scrape, Title: "Served", About: "Serve the measures in the Prometheus text format at /metrics.",
					Help: "Off until you turn it on, as what it serves tells how busy your agent is.", Default: false},
				{Key: Access, Title: "Who may read", About: "Who may read /metrics of the server.", Default: Token,
					Help: "The token is ICEBATH_METRICS_TOKEN in the .env of the profile the server runs on, made the first time it is asked for.",
					Options: config.Options(
						config.Option{Value: Token, Title: "With the token", About: "A request carries the token, as Bearer or as the password"},
						config.Option{Value: Local, Title: "This computer", About: "No token from this computer, the token from any other"},
						config.Option{Value: Open, Title: "Anyone", About: "Anyone who reaches the server"},
					)},
			},
		},
	})
}
