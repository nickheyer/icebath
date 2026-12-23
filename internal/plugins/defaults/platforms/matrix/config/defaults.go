package config

import (
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Access control shape for Matrix rooms, threads, mentions, bots, and Matrix IDs.
var Shape = access.Shape{Env: "MATRIX", Groups: true, Mentions: true, Bots: true, ID: "a Matrix ID in @name:server format"}

func Register(cfg *config.Config) {
	// The sign-in files of this chat app, and what a homeserver access token looks like.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "gateway/matrix"}},
		Shapes: []config.CredentialShape{{Pattern: `syt_[A-Za-z0-9]{10,}`}}})
	settings := []config.Setting{
		{Key: Homeserver, Title: "Homeserver", About: "Matrix homeserver URL.", Default: "",
			Starts: []string{"http://", "https://"}, Env: []string{"MATRIX_HOMESERVER"}},
		{Key: UserID, Title: "Account", About: "Matrix ID for the bot account.",
			Help: "Use @name:server format. Required for password login. Access tokens identify the account automatically.", Default: "",
			Starts: []string{"@"}, Env: []string{"MATRIX_USER_ID"}},
		{Key: AccessToken, Title: "Access token", About: "Access token to use instead of a password.",
			Help: "Use a token created for icebath. Sharing a token with another app also shares its device, breaking encrypted rooms in both apps.", Default: "", Secret: true, Env: []string{"MATRIX_ACCESS_TOKEN"}},
		{Key: Password, Title: "Password", About: "Account password for signing in to a persistent icebath device.",
			Default: "", Secret: true, Env: []string{"MATRIX_PASSWORD"}},
		{Key: DeviceID, Title: "Device", About: "Device ID used to sign in and store room encryption keys.",
			Help: "For access tokens, required only if the homeserver omits the device ID. Password login uses this device.", Default: "", Empty: true, Env: []string{"MATRIX_DEVICE_ID"}, Advanced: true},
	}
	has := gatewayconfig.Has{Reactions: true, ReactionsOn: true, Silent: true, Threads: true, Quotes: true, Tier: gatewayconfig.TierMedium}
	settings = append(settings, gatewayconfig.Common(Name, "Matrix", has)...)
	settings = append(settings,
		config.Setting{Key: DirectThreads, Title: "Direct message threads",
			About:   "When to start threads for new direct messages.",
			Help:    "Each thread gets its own session. Choose When mentioned to start threads only when the account is mentioned.",
			Default: ThreadsNever, Env: []string{"MATRIX_DM_THREADS"}, Advanced: true, Options: config.Options(
				config.Option{Value: ThreadsNever, Title: "Never", About: "Reply directly without starting threads"},
				config.Option{Value: ThreadsNamed, Title: "When mentioned", About: "Start a thread when the account is mentioned"},
				config.Option{Value: ThreadsAlways, Title: "Always", About: "Start a thread for every new conversation"},
			)},
		config.Setting{Key: RecoveryKey, Title: "Recovery key", About: "Account recovery key for verifying this device.",
			Help: "Lets other devices trust this device and share room encryption keys. If the account has no recovery key, icebath creates and saves one here.", Default: "", Secret: true, Env: []string{"MATRIX_RECOVERY_KEY"}},
		config.Setting{Key: AutoJoin, Title: "Join rooms", About: "Automatically accept room invitations.",
			Help: "Only accepts invitations from allowed users.", Default: false, Env: []string{"MATRIX_AUTO_JOIN"}},
		config.Setting{Key: RoomMentions, Title: "Room mentions", About: "Allow @room mentions to notify everyone in the room.",
			Help: "Disable to display @room as plain text without notifications.", Default: false,
			Env: []string{"MATRIX_ALLOW_ROOM_MENTIONS"}, Advanced: true},
		config.Setting{Key: Longest, Title: "Message size", About: "Maximum size of a single message.",
			Help:    "Longer replies are split. Matrix limits each message to 64 KB, including both plain and formatted text.",
			Default: MessageLimit, Counts: config.Bytes, Least: config.Num(500), Most: config.Num(MessageLimit),
			Env: []string{"MATRIX_MAX_MESSAGE_LENGTH"}, Advanced: true},
		config.Setting{Key: SkipMissed, Title: "Discard backlog",
			About:   "Skip messages received while icebath was offline.",
			Help:    "The homeserver keeps messages between syncs. Enable to skip them on connection.",
			Default: false, Env: []string{"MATRIX_SKIP_MISSED"}, Advanced: true},
		config.Setting{Key: CatchUpWindow, Title: "Catch-up window",
			About:   "How far back to answer messages sent while offline.",
			Help:    "Up to 20 recent messages per room and 100 in total are answered after a restart. Set 0 to skip them.",
			Default: MostCatchUp, Empty: true, Unit: time.Minute, Max: config.Bound(MostCatchUp),
			Env: []string{"MATRIX_CATCH_UP_WINDOW"}, Advanced: true},
		config.Setting{Key: IgnorePatterns, Title: "Ignored senders", About: "Ignore messages from Matrix IDs matching these patterns.",
			Help:    "Enter regular expressions that match the full Matrix ID.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "pattern"}, Env: []string{"MATRIX_IGNORE_USER_PATTERNS"},
			Split: config.SplitLines, Advanced: true},
		config.Setting{Key: ProcessNotices, Title: "Read notices", About: "Process notices as bot messages.",
			Help: "Bot message access rules still apply.", Default: false,
			Env: []string{"MATRIX_PROCESS_NOTICES"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Matrix",
		About:    "Your Matrix account",
		Order:    80,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
