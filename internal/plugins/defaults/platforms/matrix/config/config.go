package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "matrix"

// Settings each profile has for its account on a Matrix homeserver
const (
	Key = gatewayconfig.Key + "." + Name
	// Address of the homeserver, and the account, as @name:server
	Homeserver = Key + ".homeserver"
	UserID     = Key + ".user_id"
	// What signs the account in: an access token of a device of its own, or its password, with which icebath makes the device
	AccessToken = Key + ".access_token"
	Password    = Key + ".password"
	// Device the account signs in as, for a homeserver that does not tell it with an access token
	DeviceID = Key + ".device_id"
	// Key that proves the device to the account's other devices, so they share the keys of encrypted rooms with it
	RecoveryKey = Key + ".recovery_key"
	// Rooms the account is invited to are joined
	AutoJoin = Key + ".auto_join"
	// Patterns of the ids of people whose messages are never read, such as the puppets of a bridge
	IgnorePatterns = Key + ".ignore_user_patterns"
	// Notices, which bots send, are read as messages of a bot
	ProcessNotices = Key + ".process_notices"
	// Which talks that begin in a direct chat outside a thread go on in a thread made for them
	DirectThreads = Key + ".dm_threads"
	// A reply that writes @room calls on everyone in the room
	RoomMentions = Key + ".allow_room_mentions"
	// Most bytes of a reply one message holds, past which it goes in parts
	Longest = Key + ".max_message_length"
	// What was written while icebath was not running is left unread
	SkipMissed = Key + ".skip_missed"
)

// MessageLimit is how many bytes one Matrix message takes.
const MessageLimit = 15000

// Which talks that begin in a direct chat go on in a thread of their own: none, those whose first message names the account, or all
const (
	ThreadsNever  = "never"
	ThreadsNamed  = "named"
	ThreadsAlways = "always"
)
