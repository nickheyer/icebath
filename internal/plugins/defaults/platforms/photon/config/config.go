package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the Photon platform identifier.
const Name = "photon"

// Photon configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// Photon project credentials (auto-created on sign-in if unset).
	ProjectID     = Key + ".project_id"
	ProjectSecret = Key + ".project_secret"
	ProjectName   = Key + ".project_name"
	// User phone number and optional profile metadata registered with the project.
	Phone     = Key + ".phone_number"
	FirstName = Key + ".first_name"
	LastName  = Key + ".last_name"
	Email     = Key + ".email"
	// Outbound formatting, read receipt, and sidecar telemetry flags.
	Markdown     = Key + ".markdown"
	ReadReceipts = Key + ".read_receipts"
	Telemetry    = Key + ".telemetry"
	// Local Photon sidecar process, Node binary, port (0 picks a free port), and auth token settings.
	Autostart = Key + ".sidecar_autostart"
	Node      = Key + ".node_bin"
	Port      = Key + ".sidecar_port"
	Token     = Key + ".sidecar_token"
	// Stream health probe interval (0 disables), timeout, and failure threshold before restarting.
	ProbeInterval = Key + ".probe_interval"
	ProbeTimeout  = Key + ".probe_timeout"
	ProbeFailures = Key + ".probe_max_failures"
	// Photon dashboard and Spectrum service base URLs.
	DashboardHost = Key + ".dashboard_host"
	SpectrumHost  = Key + ".spectrum_host"
)

const (
	DefaultProjectName   = "icebath"
	DefaultDashboardHost = "https://app.photon.codes"
	DefaultSpectrumHost  = "https://spectrum.photon.codes"
)
