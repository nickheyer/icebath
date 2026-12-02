package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "photon"

// Settings each profile has for iMessage through Photon
const (
	Key = gatewayconfig.Key + "." + Name
	// The Photon project the profile texts through and the secret that goes with it, both made by signing in when neither is set, under
	// the name given
	ProjectID     = Key + ".project_id"
	ProjectSecret = Key + ".project_secret"
	ProjectName   = Key + ".project_name"
	// The person's own number, which Photon lets text the agent once it is named to the project, and what Photon shows with it
	Phone     = Key + ".phone_number"
	FirstName = Key + ".first_name"
	LastName  = Key + ".last_name"
	Email     = Key + ".email"
	// How messages go out and what Photon is told: formatting, that a message was read, and what the program shares with Photon
	Markdown     = Key + ".markdown"
	ReadReceipts = Key + ".read_receipts"
	Telemetry    = Key + ".telemetry"
	// The Node program beside icebath: whether icebath starts it, where Node is, the port the program listens on, one picked when zero,
	// and the token its calls carry, one made for each start when none is set
	Autostart = Key + ".sidecar_autostart"
	Node      = Key + ".node_bin"
	Port      = Key + ".sidecar_port"
	Token     = Key + ".sidecar_token"
	// How often Photon is checked for whether it still answers, never when zero, how long a check waits, and how many checks in a row may
	// hang before the program is started anew
	ProbeInterval = Key + ".probe_interval"
	ProbeTimeout  = Key + ".probe_timeout"
	ProbeFailures = Key + ".probe_max_failures"
	// Where Photon's dashboard and its messaging service are
	DashboardHost = Key + ".dashboard_host"
	SpectrumHost  = Key + ".spectrum_host"
)

const (
	DefaultProjectName   = "icebath"
	DefaultDashboardHost = "https://app.photon.codes"
	DefaultSpectrumHost  = "https://spectrum.photon.codes"
)
