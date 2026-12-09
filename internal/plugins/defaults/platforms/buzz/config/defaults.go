package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Buzz has: channels where people name the account, and people known by their public key
var Shape = access.Shape{Env: "BUZZ", Groups: true, Mentions: true, ID: "an npub, or a public key of 64 hex digits"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: RelayURL, Title: "Relay", About: "Buzz community URL.",
			Help: "Requires the buzz CLI on this computer.", Default: "",
			Starts: []string{"https://", "http://", "wss://", "ws://"}, Env: []string{"BUZZ_RELAY_URL"}},
		{Key: PrivateKey, Title: "Private key", About: "Account private key as an nsec or 64 hex digits.", Default: "", Secret: true,
			Env: []string{"BUZZ_PRIVATE_KEY"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Buzz", gatewayconfig.Has{Reactions: true, ReactionsOn: true, Threads: true,
		Tier: gatewayconfig.TierMedium})...)
	settings = append(settings,
		config.Setting{Key: Channels, Title: "Channels", About: "Channel IDs to read messages from.",
			Help: "Leave empty to read all joined channels.", Default: []string{}, Entry: &config.Entry{Noun: "channel"},
			Env: []string{"BUZZ_CHANNELS"}},
		config.Setting{Key: Credentials, Title: "Credentials file", About: "Credentials file to use when no private key is set.",
			Help: "Leave empty to use credentials from ~/.config/buzz.", Default: "",
			Path: &config.Path{Kind: config.PathFile, Exists: true}, Env: []string{"BUZZ_CREDENTIALS_FILE"}, Advanced: true},
		config.Setting{Key: AuthTag, Title: "Owner approval", About: "Authorization tag for account sign-in.",
			Help: "If required, your community provides a bracketed list of four quoted values starting with auth.", Default: "",
			Secret: true, Env: []string{"BUZZ_AUTH_TAG"}, Advanced: true},
		config.Setting{Key: Program, Title: "Program", About: "Path to the buzz executable.",
			Help: "Leave empty to find it on PATH.", Default: "", Path: &config.Path{Kind: config.PathProgram, Exists: true},
			Env: []string{"BUZZ_CLI_PATH"}, Advanced: true},
		config.Setting{Key: Transport, Title: "Connection mode", About: "How to receive new messages.", Default: TransportAuto,
			Options: config.Options(
				config.Option{Value: TransportAuto, Title: "Automatic", About: "Use a persistent connection with polling as a fallback"},
				config.Option{Value: TransportSocket, Title: "Persistent", About: "Keep a connection open to the relay"},
				config.Option{Value: TransportPoll, Title: "Polling", About: "Poll the relay for new messages"}),
			Env: []string{"BUZZ_TRANSPORT"}, Advanced: true},
		config.Setting{Key: PollInterval, Title: "Poll interval", About: "How often to poll for new messages.", Default: 4 * time.Second,
			Min: config.Bound(time.Second), Env: []string{"BUZZ_POLL_INTERVAL"}, Advanced: true},
		config.Setting{Key: AttachmentHosts, Title: "File hosts", About: "Additional hosts allowed for attachment downloads.",
			Help: "The relay's host is always allowed.", Default: []string{}, Entry: &config.Entry{Noun: "host"}, Advanced: true},
		config.Setting{Key: ReactionOnly, Title: "React-only users", About: "React to mentions from these users without granting them chat access.",
			Help:    "Enter npubs or public keys. Mentions from these users receive a reaction but no reply.",
			Default: []string{}, Entry: &config.Entry{Noun: "person"}, Env: []string{"BUZZ_REACTION_ONLY_USERS"}, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Buzz",
		About:    "Your account in a Buzz community",
		Order:    240,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
