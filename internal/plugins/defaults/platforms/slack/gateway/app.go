package gateway

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Slack app manifest limits and defaults.
const (
	// LongMin and LongMax bound the long description Slack accepts for the app directory page, in characters.
	LongMin = 175
	LongMax = 4000
	// appName, botName and appAbout are the display lengths Slack keeps for the app name, bot name and short description.
	appName  = 35
	botName  = 80
	appAbout = 140
	// AppName and AppAbout fill an empty name and description.
	AppName  = "icebath"
	AppAbout = "Your icebath agent on Slack"
	// AppFile is the manifest's file name in the profile folder.
	AppFile = "slack-manifest.json"
)

// Experience names how people talk to the app in Slack.
type Experience string

// Messaging experiences a manifest can declare.
const (
	// Assistant is Slack's assistant view: threads in a side panel and direct messages.
	Assistant Experience = "assistant"
	// Agent is Slack's agent view in the Messages tab, with the channel a person is looking at passed along.
	Agent Experience = "agent"
	// Plain offers bot direct messages and mentions only.
	Plain Experience = "none"
)

// AppManifest is a complete Slack app manifest, pasted into "Create New App, From an app manifest" or the App Manifest page of an app.
// Left names the commands past Slack's 50-command cap, which stay reachable only as /icebath <command>; it is not part of the manifest.
type AppManifest struct {
	Meta     appMeta     `json:"_metadata"`
	Display  appDisplay  `json:"display_information"`
	Features appFeatures `json:"features"`
	OAuth    appOAuth    `json:"oauth_config"`
	Settings appSettings `json:"settings"`
	Left     []string    `json:"-"`
}

type appMeta struct {
	Major int `json:"major_version"`
	Minor int `json:"minor_version"`
}

type appDisplay struct {
	Name       string `json:"name"`
	About      string `json:"description"`
	Long       string `json:"long_description,omitempty"`
	Background string `json:"background_color"`
}

type appFeatures struct {
	Home      appHome           `json:"app_home"`
	Bot       appBot            `json:"bot_user"`
	Slashes   []ManifestCommand `json:"slash_commands"`
	Assistant *appView          `json:"assistant_view,omitempty"`
	Agent     *appAgentView     `json:"agent_view,omitempty"`
}

type appHome struct {
	HomeTab      bool `json:"home_tab_enabled"`
	MessagesTab  bool `json:"messages_tab_enabled"`
	MessagesRead bool `json:"messages_tab_read_only_enabled"`
}

type appBot struct {
	Name   string `json:"display_name"`
	Online bool   `json:"always_online"`
}

type appView struct {
	About string `json:"assistant_description"`
}

type appAgentView struct {
	About string `json:"agent_description"`
}

type appOAuth struct {
	Scopes struct {
		Bot []string `json:"bot"`
	} `json:"scopes"`
}

type appSettings struct {
	Events struct {
		Bot []string `json:"bot_events"`
	} `json:"event_subscriptions"`
	Interactivity struct {
		Enabled bool `json:"is_enabled"`
	} `json:"interactivity"`
	OrgDeploy     bool `json:"org_deploy_enabled"`
	SocketMode    bool `json:"socket_mode_enabled"`
	TokenRotation bool `json:"token_rotation_enabled"`
}

// AppAsk holds what a person chose for the manifest.
type AppAsk struct {
	// Name and About fill the display information; empty values take AppName and AppAbout.
	Name, About string
	// Long is the app directory description, LongMin to LongMax characters, or empty to leave it out.
	Long       string
	Experience Experience
	// Address is the request URL written on each command; ManifestURL is used when it is empty.
	Address string
}

// botScopes and botEvents are what every manifest grants and subscribes to; the messaging experience adds to them.
var (
	botScopes = []string{"app_mentions:read", "channels:history", "channels:read", "chat:write", "commands", "files:read", "files:write",
		"groups:history", "groups:read", "im:history", "im:read", "im:write", "mpim:history", "mpim:read", "reactions:read", "users:read"}
	botEvents = []string{"app_mention", "message.channels", "message.groups", "message.im", "message.mpim", "reaction_added",
		"reaction_removed"}
)

// CheckLong returns a refusal when long is a long description Slack would reject, or nil when it is empty or fits.
func CheckLong(long string) error {
	if long == "" {
		return nil
	}
	switch n := utf8.RuneCountInString(long); {
	case n < LongMin:
		return fmt.Errorf("The long description must be at least %d characters, and this one has %d. Write more or leave it out.", LongMin, n)
	case n > LongMax:
		return fmt.Errorf("The long description can be at most %d characters, and this one has %d. Shorten it.", LongMax, n)
	}
	return nil
}

// AppFor builds the complete app manifest for cfg: display information, the bot user, the messaging view of ask's experience with
// the scopes and events it needs, Socket Mode settings and every slash command the gateway offers on Slack (see ManifestFor).
func AppFor(ctx context.Context, cfg *config.Config, apps *gateway.Registry, ask AppAsk) (AppManifest, error) {
	if err := CheckLong(ask.Long); err != nil {
		return AppManifest{}, err
	}
	switch ask.Experience {
	case "":
		ask.Experience = Assistant
	case Assistant, Agent, Plain:
	default:
		return AppManifest{}, fmt.Errorf("The messaging experience %q is not known. Use assistant, agent or none.", ask.Experience)
	}
	listed, err := ManifestFor(ctx, cfg, apps, ask.Address)
	if err != nil {
		return AppManifest{}, err
	}
	name := strs.Filled(strs.Line(ask.Name), AppName)
	out := AppManifest{Meta: appMeta{Major: 1, Minor: 1}, Left: listed.Left}
	out.Display = appDisplay{Name: strs.Head(name, appName), About: strs.Head(strs.Filled(strs.Line(ask.About), AppAbout), appAbout),
		Long: ask.Long, Background: "#1a1a2e"}
	out.Features.Home = appHome{MessagesTab: true}
	out.Features.Bot = appBot{Name: strs.Head(name, botName), Online: true}
	out.Features.Slashes = listed.Features.Slashes
	scopes, events := slices.Clone(botScopes), slices.Clone(botEvents)
	switch ask.Experience {
	case Assistant:
		out.Features.Assistant = &appView{About: "Chat with " + name + " in threads and direct messages."}
		scopes = append(scopes, "assistant:write")
		events = append(events, "assistant_thread_context_changed", "assistant_thread_started")
	case Agent:
		out.Features.Agent = &appAgentView{About: "Chat with " + name + " in Slack Messages."}
		scopes = append(scopes, "assistant:write")
		// Slack sends the channel a person is viewing with agent direct messages only after this subscription is on.
		events = append(events, "app_context_changed", "app_home_opened")
	}
	slices.Sort(scopes)
	slices.Sort(events)
	out.OAuth.Scopes.Bot = scopes
	out.Settings.Events.Bot = events
	out.Settings.Interactivity.Enabled = true
	out.Settings.SocketMode = true
	return out, nil
}

// AppSteps returns the steps that install or update a Slack app from a manifest saved at path, or pasted when path is empty.
func AppSteps(path string) []string {
	paste := "Under Features, open App Manifest and paste the manifest."
	if path != "" {
		paste = "Under Features, open App Manifest and paste the contents of " + path + "."
	}
	return []string{
		"Open https://api.slack.com/apps and pick your app, or create one with Create New App, From an app manifest.",
		paste,
		"Save. Slack asks you to reinstall the app when its scopes or slash commands changed.",
		"Turn on Socket Mode and set the bot token (xoxb-) and app token (xapp-) in /settings slack.",
	}
}

// AppPath returns where AppFor's manifest is saved for cfg.
func AppPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), AppFile)
}
