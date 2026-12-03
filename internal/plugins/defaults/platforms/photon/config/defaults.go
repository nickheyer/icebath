package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access iMessage has: group chats, where the agent is named by the words the profile sets or by answering one of its
// messages, and people known by their phone number
var Shape = access.Shape{Env: "PHOTON", Groups: true, Mentions: true, ID: "a phone number with a plus sign and its country code"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Phone, Title: "Your number", About: "Your own phone number, with the country code.",
			Help: "Photon lets this number text your agent, and icebath lets it in. Without it, add your number in Photon's dashboard " +
				"yourself.", Default: "", Starts: []string{"+"}, Env: []string{"PHOTON_PHONE_NUMBER"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "iMessage by Photon", gatewayconfig.Has{Reactions: true, Off: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: ProjectID, Title: "Project", About: "The id of your Photon project.",
			Help:    "Leave it as it is to have a project made for you when you sign in to Photon.",
			Default: "", Env: []string{"PHOTON_PROJECT_ID"}},
		config.Setting{Key: ProjectSecret, Title: "Project secret", About: "The secret that goes with the project.",
			Default: "", Secret: true, Env: []string{"PHOTON_PROJECT_SECRET"}},
		config.Setting{Key: ProjectName, Title: "Project name", About: "What the project made for you is called.",
			Default: DefaultProjectName, Advanced: true},
		config.Setting{Key: Markdown, Title: "Formatting", About: "Send bold and italic text as iMessage shows them.",
			Help: "A message with a link in it always goes as plain text.", Default: true, Env: []string{"PHOTON_MARKDOWN"}},
		config.Setting{Key: ReadReceipts, Title: "Read receipts", About: "Tell people that the agent read their message.", Default: true,
			Env: []string{"PHOTON_READ_RECEIPTS"}},
		config.Setting{Key: FirstName, Title: "First name", About: "Your first name, as Photon shows it with your number.",
			Help: "Photon is told them once, as your number is named to the project.", Default: "", Advanced: true},
		config.Setting{Key: LastName, Title: "Last name", About: "Your last name, as Photon shows it with your number.", Default: "",
			Advanced: true},
		config.Setting{Key: Email, Title: "Email", About: "Your email address, as Photon shows it with your number.", Default: "",
			Advanced: true},
		config.Setting{Key: Telemetry, Title: "Telemetry", About: "Share how the connection runs with Photon.", Default: false,
			Env: []string{"PHOTON_TELEMETRY"}, Advanced: true},
		config.Setting{Key: Autostart, Title: "Start the program", About: "Start the program beside icebath that talks to Photon.",
			Help: "Turn it off to run the program yourself from the sidecar folder of the profile, on the port and with the token " +
				"below.", Default: true, Env: []string{"PHOTON_SIDECAR_AUTOSTART"}, Advanced: true},
		config.Setting{Key: Node, Title: "Node program", About: "Where Node is on this computer.",
			Help: "Leave it as it is to have icebath install its own.", Default: "", Empty: true,
			Path: &config.Path{Kind: config.PathProgram, Exists: true}, Env: []string{"PHOTON_NODE_BIN"}, Advanced: true},
		config.Setting{Key: Port, Title: "Port", About: "The port the program beside icebath listens on.",
			Help: "Empty takes a free port, so set one when you run the program yourself.", Default: 0, Empty: true, Counts: "port",
			Least: config.Num(1),
			Most:  config.Num(65535), Env: []string{"PHOTON_SIDECAR_PORT"}, Advanced: true},
		config.Setting{Key: Token, Title: "Program token", About: "What every call to the program carries, which it checks.",
			Help: "Left as it is, a new one is made each time icebath starts the program.", Default: "", Secret: true,
			Env: []string{"PHOTON_SIDECAR_TOKEN"}, Advanced: true},
		config.Setting{Key: ProbeInterval, Title: "Quiet check", About: "How long the line may stay quiet before Photon is asked whether it still answers.",
			Help: "A connection can die without a word, and this check finds it.", Default: 10 * time.Minute, Empty: true,
			Min: config.Bound(time.Second), Advanced: true},
		config.Setting{Key: ProbeTimeout, Title: "Check timeout", About: "How long a check waits for Photon before it counts as hung.",
			Default: 10 * time.Second, Min: config.Bound(time.Second), Advanced: true},
		config.Setting{Key: ProbeFailures, Title: "Failed checks",
			About:   "How many checks in a row may hang before the program is started anew.",
			Default: 3, Counts: "checks", Least: config.Num(1), Advanced: true},
		config.Setting{Key: DashboardHost, Title: "Dashboard address", About: "The address of Photon's dashboard.",
			Default: DefaultDashboardHost, Starts: []string{"https://", "http://"}, Env: []string{"PHOTON_DASHBOARD_HOST"}, Advanced: true},
		config.Setting{Key: SpectrumHost, Title: "Service address", About: "The address of Photon's messaging service.",
			Default: DefaultSpectrumHost, Starts: []string{"https://", "http://"}, Env: []string{"PHOTON_SPECTRUM_HOST"}, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "iMessage by Photon",
		About:    "iMessage through a Photon line",
		Order:    75,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
