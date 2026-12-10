package config

const (
	Key = "monitoring"
	// OpenTelemetry export configuration keys.
	ExportKey = Key + ".export"
	// Prometheus /metrics scrape configuration keys.
	ScrapeKey = Key + ".scrape"

	// Enables OpenTelemetry export; nothing leaves this host while false.
	Enabled = ExportKey + ".enabled"
	// Collector base URL (HTTP appends signal paths; gRPC dials host:port).
	Endpoint = ExportKey + ".endpoint"
	// Export transport protocol: http/protobuf, http/json, or grpc.
	Protocol = ExportKey + ".protocol"
	// Map of HTTP/gRPC header names to environment variable names holding their values.
	Headers = ExportKey + ".headers"
	// Request compression: gzip or none.
	Compression = ExportKey + ".compression"
	// Maximum duration per export request.
	Timeout = ExportKey + ".timeout"
	// Maximum duration to retry a failed export batch before dropping it.
	Retry = ExportKey + ".retry"
	// Metric export interval.
	Interval = ExportKey + ".interval"
	// Signal toggles for metrics, feature events, diagnostic logs, and trace spans.
	Metrics = ExportKey + ".metrics"
	Events  = ExportKey + ".events"
	Logs    = ExportKey + ".logs"
	Spans   = ExportKey + ".spans"
	// Metric aggregation temporality: cumulative or delta.
	Temporality = ExportKey + ".temporality"
	// Maximum queued events before dropping the oldest entries.
	Queue = ExportKey + ".queue"
	// Allowed user-defined resource attribute labels.
	Labels = ExportKey + ".labels"
	// TLS CA certificate and optional mTLS client certificate and key paths.
	Certificate       = ExportKey + ".certificate"
	ClientCertificate = ExportKey + ".client_certificate"
	ClientKey         = ExportKey + ".client_key"

	// Enables the /metrics Prometheus endpoint.
	Scrape = ScrapeKey + ".enabled"
	// Access control mode for /metrics.
	Access = ScrapeKey + ".access"
)

// Supported OpenTelemetry export protocols.
const (
	HTTP = "http/protobuf"
	JSON = "http/json"
	GRPC = "grpc"
)

// Supported export payload compression modes.
const (
	Gzip = "gzip"
	None = "none"
)

// Supported metric aggregation temporalities.
const (
	Cumulative = "cumulative"
	Delta      = "delta"
)

// Access control modes for /metrics.
const (
	// Require the bearer token for all requests.
	Token = "token"
	// Allow loopback requests without a token; require the token remotely.
	Local = "local"
	// Allow all requests without authentication.
	Open = "open"
)

// QueueDefault is the default maximum queued event count.
const QueueDefault = 2048

// TokenVariable is the environment variable storing the /metrics bearer token.
const TokenVariable = "ICEBATH_METRICS_TOKEN"

// ExportVariable is the environment variable enabling telemetry export.
const ExportVariable = "ICEBATH_MONITORING_EXPORT"
