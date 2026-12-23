package config

import (
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines iMessage access capabilities over Photon.
var Shape = access.Shape{Env: "PHOTON", Groups: true, Mentions: true, ID: "a phone number with a plus sign and its country code"}

func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "gateway/photon/project.json"}}})
	settings := []config.Setting{
		{Key: Phone, Title: "Phone number", About: "Your phone number, including + and the country code.",
			Help: "Grants this number access in Photon and icebath. Leave empty to add your number manually in the Photon dashboard.", Default: "", Starts: []string{"+"}, Env: []string{"PHOTON_PHONE_NUMBER"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "iMessage by Photon", gatewayconfig.Has{Reactions: true, Off: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: ProjectID, Title: "Project", About: "Photon project ID.",
			Help:    "Leave empty to create a project when signing in to Photon.",
			Default: "", Env: []string{"PHOTON_PROJECT_ID"}},
		config.Setting{Key: ProjectSecret, Title: "Project secret", About: "Photon project secret.",
			Default: "", Secret: true, Env: []string{"PHOTON_PROJECT_SECRET"}},
		config.Setting{Key: ProjectName, Title: "Project name", About: "Name for newly created projects.",
			Default: DefaultProjectName, Advanced: true},
		config.Setting{Key: Markdown, Title: "Formatting", About: "Use iMessage bold and italic formatting.",
			Help: "Messages containing links always use plain text.", Default: true, Env: []string{"PHOTON_MARKDOWN"}},
		config.Setting{Key: ReadReceipts, Title: "Read receipts", About: "Mark messages as read when the agent processes them.", Default: true,
			Env: []string{"PHOTON_READ_RECEIPTS"}},
		config.Setting{Key: FirstName, Title: "First name", About: "First name associated with your number in Photon.",
			Help: "Sent to Photon when your number is added to the project.", Default: "", Advanced: true},
		config.Setting{Key: LastName, Title: "Last name", About: "Last name associated with your number in Photon.", Default: "",
			Advanced: true},
		config.Setting{Key: Email, Title: "Email", About: "Email address associated with your number in Photon.", Default: "",
			Advanced: true},
		config.Setting{Key: Telemetry, Title: "Telemetry", About: "Share connection diagnostics with Photon.", Default: false,
			Env: []string{"PHOTON_TELEMETRY"}, Advanced: true},
		config.Setting{Key: Autostart, Title: "Autostart", About: "Start the local Photon service automatically.",
			Help: "Disable to run it yourself from the profile's sidecar folder using the port and token below.", Default: true, Env: []string{"PHOTON_SIDECAR_AUTOSTART"}, Advanced: true},
		config.Setting{Key: Node, Title: "Node executable", About: "Path to the Node executable.",
			Help: "Leave empty to let icebath install Node.", Default: "", Empty: true,
			Path: &config.Path{Kind: config.PathProgram, Exists: true}, Env: []string{"PHOTON_NODE_BIN"}, Advanced: true},
		config.Setting{Key: Port, Title: "Port", About: "Port for the local Photon service.",
			Help: "Leave empty to choose a free port. Set a fixed port when running the service yourself.", Default: 0, Empty: true, Counts: "port",
			Least: config.Num(1),
			Most:  config.Num(65535), Env: []string{"PHOTON_SIDECAR_PORT"}, Advanced: true},
		config.Setting{Key: Token, Title: "Service token", About: "Token required for requests to the local Photon service.",
			Help: "Leave empty to generate a token each time the service starts.", Default: "", Secret: true,
			Env: []string{"PHOTON_SIDECAR_TOKEN"}, Advanced: true},
		config.Setting{Key: ProbeInterval, Title: "Idle check", About: "Check the Photon connection after this much inactivity.",
			Help: "Detects connections that fail silently.", Default: 10 * time.Minute, Empty: true,
			Min: config.Bound(time.Second), Advanced: true},
		config.Setting{Key: ProbeTimeout, Title: "Check timeout", About: "Maximum time to wait for a connection check.",
			Default: 10 * time.Second, Min: config.Bound(time.Second), Advanced: true},
		config.Setting{Key: ProbeFailures, Title: "Failed checks",
			About:   "Consecutive failed checks before restarting the service.",
			Default: 3, Counts: "checks", Least: config.Num(1), Advanced: true},
		config.Setting{Key: DashboardHost, Title: "Dashboard address", About: "Photon dashboard URL.",
			Default: DefaultDashboardHost, Starts: []string{"https://", "http://"}, Env: []string{"PHOTON_DASHBOARD_HOST"}, Advanced: true},
		config.Setting{Key: SpectrumHost, Title: "Service address", About: "Photon messaging service URL.",
			Default: DefaultSpectrumHost, Starts: []string{"https://", "http://"}, Env: []string{"PHOTON_SPECTRUM_HOST"}, Advanced: true})
	rules := access.Settings(Key, Shape)
	for i := range rules {
		if rules[i].Key == accessconfig.Of(Key, accessconfig.MentionWords) {
			rules[i].Default = wakeWords()
		}
	}
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "iMessage by Photon",
		About:    "iMessage through a Photon line",
		Order:    75,
		Settings: gatewayconfig.Private(slices.Concat(settings, rules)),
	}})
}

// wakeWords returns the mention patterns Photon uses until others are configured: iMessage has no bot mention of its own, so a group
// message or a spoken voice note names the bot by these words.
func wakeWords() []string {
	return []string{`(^|[^\w@])@?icebath\s+agent\b[,:\-]?`, `(^|[^\w@])@?icebath\b[,:\-]?`}
}
