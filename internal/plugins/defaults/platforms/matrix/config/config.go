package config

import (
	"time"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Platform identifier recorded as the session source.
const Name = "matrix"

// Profile settings for the Matrix client.
const (
	Key = gatewayconfig.Key + "." + Name
	// Matrix homeserver URL and bot user ID (@name:server).
	Homeserver = Key + ".homeserver"
	UserID     = Key + ".user_id"
	// Authentication credentials: an access token or password.
	AccessToken = Key + ".access_token"
	Password    = Key + ".password"
	// Device ID used when logging in or when the token endpoint omits it.
	DeviceID = Key + ".device_id"
	// Recovery key used to verify the device and unlock room key backups.
	RecoveryKey = Key + ".recovery_key"
	// Automatically join rooms on invitation from allowed users.
	AutoJoin = Key + ".auto_join"
	// Regex patterns matching Matrix user IDs to ignore (such as bridge puppets).
	IgnorePatterns = Key + ".ignore_user_patterns"
	// Handle m.notice events as bot messages.
	ProcessNotices = Key + ".process_notices"
	// Policy for creating threads in direct-message rooms.
	DirectThreads = Key + ".dm_threads"
	// Allow @room mentions in outgoing messages.
	RoomMentions = Key + ".allow_room_mentions"
	// Maximum message byte length before splitting.
	Longest = Key + ".max_message_length"
	// Discard unread backlog queued while offline.
	SkipMissed = Key + ".skip_missed"
	// How far back messages sent while offline are answered after a restart.
	CatchUpWindow = Key + ".catch_up_window"
)

// Catch-up bounds: the widest window, and the most offline messages answered per room and in total after a restart.
const (
	MostCatchUp  = 24 * time.Hour
	CatchUpRoom  = 20
	CatchUpTotal = 100
)

// MessageLimit is the maximum bytes per Matrix message.
const MessageLimit = 15000

// Direct-message threading modes.
const (
	ThreadsNever  = "never"
	ThreadsNamed  = "named"
	ThreadsAlways = "always"
)
