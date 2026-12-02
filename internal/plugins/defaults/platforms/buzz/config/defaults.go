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
		{Key: RelayURL, Title: "Relay", About: "The address of your Buzz community.",
			Help: "It looks like https://yours.communities.buzz.xyz. The buzz program has to be installed on this computer.", Default: "",
			Starts: []string{"https://", "http://", "wss://", "ws://"}, Env: []string{"BUZZ_RELAY_URL"}},
		{Key: PrivateKey, Title: "Private key", About: "The key of the account, as an nsec or as 64 hex digits.", Default: "", Secret: true,
			Env: []string{"BUZZ_PRIVATE_KEY"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Buzz", gatewayconfig.Has{Reactions: true, ReactionsOn: true, Threads: true,
		Tier: gatewayconfig.TierMedium})...)
	settings = append(settings,
		config.Setting{Key: Channels, Title: "Channels", About: "The channels the account hears in, by their ids.",
			Help: "Leave it as it is to hear in every channel the account has joined.", Default: []string{}, Entry: &config.Entry{Noun: "channel"},
			Env: []string{"BUZZ_CHANNELS"}},
		config.Setting{Key: Credentials, Title: "Credentials file", About: "A file that holds the key, where no key is set here.",
			Help: "Left as it is with no key set, the credentials the buzz program keeps in ~/.config/buzz are read.", Default: "",
			Path: &config.Path{Kind: config.PathFile, Exists: true}, Env: []string{"BUZZ_CREDENTIALS_FILE"}, Advanced: true},
		config.Setting{Key: AuthTag, Title: "Owner approval", About: "The proof that the account's owner lets it sign in.",
			Help: "A community that asks for it gives you four quoted words in square brackets, the first of them auth.", Default: "",
			Secret: true, Env: []string{"BUZZ_AUTH_TAG"}, Advanced: true},
		config.Setting{Key: Program, Title: "Program", About: "Where the buzz program is on this computer.",
			Help: "Leave it as it is to have it found among your programs.", Default: "", Path: &config.Path{Kind: config.PathProgram, Exists: true},
			Env: []string{"BUZZ_CLI_PATH"}, Advanced: true},
		config.Setting{Key: Transport, Title: "Listening", About: "How the account hears of new messages.", Default: TransportAuto,
			Options: config.Options(
				config.Option{Value: TransportAuto, Title: "Automatic", About: "A connection kept open, and asking every so often without one"},
				config.Option{Value: TransportSocket, Title: "Kept open", About: "Only over a connection kept open to the relay"},
				config.Option{Value: TransportPoll, Title: "Asking", About: "Only by asking the relay every so often"}),
			Env: []string{"BUZZ_TRANSPORT"}, Advanced: true},
		config.Setting{Key: PollInterval, Title: "Asking every", About: "How often the relay is asked for new messages.", Default: 4 * time.Second,
			Min: config.Bound(time.Second), Env: []string{"BUZZ_POLL_INTERVAL"}, Advanced: true},
		config.Setting{Key: AttachmentHosts, Title: "File hosts", About: "Hosts besides the relay that files people send are fetched from.",
			Help: "Files on the relay's own host are always fetched.", Default: []string{}, Entry: &config.Entry{Noun: "host"}, Advanced: true},
		config.Setting{Key: ReactionOnly, Title: "Marked only", About: "People not let in whose messages still get a mark as seen.",
			Help:    "Name each by an npub or a public key. A message of theirs that names the account gets a mark and no answer.",
			Default: []string{}, Entry: &config.Entry{Noun: "person"}, Env: []string{"BUZZ_REACTION_ONLY_USERS"}, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Buzz",
		About:    "Your account in a Buzz community",
		Order:    240,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
