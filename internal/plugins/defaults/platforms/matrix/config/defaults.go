package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Matrix has: rooms with threads, names people call the account by, other bots, and ids written as @name:server
var Shape = access.Shape{Env: "MATRIX", Groups: true, Mentions: true, Bots: true, ID: "a Matrix id, written as @name:server"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Homeserver, Title: "Homeserver", About: "The address of your Matrix homeserver.", Help: "Such as https://matrix.org.",
			Default: "", Starts: []string{"http://", "https://"}, Env: []string{"MATRIX_HOMESERVER"}},
		{Key: UserID, Title: "Account", About: "The Matrix id of the account that answers.",
			Help: "Written as @name:server. An access token tells it, so only a password needs it.", Default: "",
			Starts: []string{"@"}, Env: []string{"MATRIX_USER_ID"}},
		{Key: AccessToken, Title: "Access token", About: "An access token of the account, used in place of the password.",
			Help: "Use one made for icebath alone. A token copied from another app shares that app's device, which breaks encrypted rooms " +
				"for both.", Default: "", Secret: true, Env: []string{"MATRIX_ACCESS_TOKEN"}},
		{Key: Password, Title: "Password", About: "The password of the account, which signs in a device that icebath keeps.",
			Default: "", Secret: true, Env: []string{"MATRIX_PASSWORD"}},
		{Key: DeviceID, Title: "Device", About: "The device the account signs in as, which keeps the keys of encrypted rooms.",
			Help: "Needed only when the homeserver does not tell it for an access token. With a password, the account signs in on this " +
				"device.", Default: "", Zero: "From the homeserver", Env: []string{"MATRIX_DEVICE_ID"}, Advanced: true},
	}
	has := gatewayconfig.Has{Reactions: true, ReactionsOn: true, Silent: true, Threads: true, Quotes: true, Tier: gatewayconfig.TierMedium}
	settings = append(settings, gatewayconfig.Common(Name, "Matrix", has)...)
	settings = append(settings,
		config.Setting{Key: DirectThreads, Title: "Threads in direct chats",
			About:   "Move a talk that begins in a direct chat into a thread made for it.",
			Help:    "Each such talk keeps to a thread and a session. When named, a message that names the account starts one.",
			Default: ThreadsNever, Env: []string{"MATRIX_DM_THREADS"}, Advanced: true, Options: config.Options(
				config.Option{Value: ThreadsNever, Title: "Never", About: "Direct chats are answered in place"},
				config.Option{Value: ThreadsNamed, Title: "When named", About: "A message that names the account starts a thread"},
				config.Option{Value: ThreadsAlways, Title: "Always", About: "Every talk that begins there starts a thread"},
			)},
		config.Setting{Key: RecoveryKey, Title: "Recovery key", About: "The recovery key of the account, which verifies this device.",
			Help: "With it your other devices trust this one and share the keys of encrypted rooms with it. When the account has none, " +
				"icebath makes one and keeps it here.", Default: "", Secret: true, Env: []string{"MATRIX_RECOVERY_KEY"}},
		config.Setting{Key: AutoJoin, Title: "Join rooms", About: "Join the rooms that the account is invited to.",
			Help: "Only invitations of people who may write to the agent are taken up.", Default: true, Env: []string{"MATRIX_AUTO_JOIN"}},
		config.Setting{Key: RoomMentions, Title: "Room mentions", About: "Let a reply that writes @room call on everyone in the room.",
			Help: "Turned off, @room in a reply is plain text and calls on nobody.", Default: false,
			Env: []string{"MATRIX_ALLOW_ROOM_MENTIONS"}, Advanced: true},
		config.Setting{Key: Longest, Title: "Longest message", About: "The most of a reply that one message holds.",
			Help:    "A longer reply goes in parts. A message of Matrix holds its text twice, plain and formatted, in 64 KB at most.",
			Default: 15000, Counts: config.Bytes, Least: config.Num(500), Most: config.Num(15000),
			Env: []string{"MATRIX_MAX_MESSAGE_LENGTH"}, Advanced: true},
		config.Setting{Key: SkipMissed, Title: "Skip missed messages",
			About:   "Leave unanswered what was written while icebath was not running.",
			Help:    "The homeserver keeps what was written while nobody synced. Turned on, none of it is read as the account connects.",
			Default: false, Env: []string{"MATRIX_SKIP_MISSED"}, Advanced: true},
		config.Setting{Key: IgnorePatterns, Title: "Ignored senders", About: "Patterns of Matrix ids whose messages are never read.",
			Help:    "Each is a regular expression, such as ^@telegram_.*:example.org$ for the people a bridge stands in for.",
			Default: []string{}, Zero: "Nobody", Entry: &config.Entry{Noun: "pattern"}, Env: []string{"MATRIX_IGNORE_USER_PATTERNS"},
			Advanced: true},
		config.Setting{Key: ProcessNotices, Title: "Read notices", About: "Read the notices that bots send, as messages of a bot.",
			Help: "Whether messages of bots are answered is still decided by the settings below.", Default: false,
			Env: []string{"MATRIX_PROCESS_NOTICES"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Matrix",
		About:    "An account on a Matrix homeserver",
		Order:    80,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
