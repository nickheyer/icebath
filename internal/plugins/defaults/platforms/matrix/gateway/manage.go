package gateway

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
)

// Account is the room and presence management a live Matrix connection offers to the Matrix tools.
type Account interface {
	// CreateRoom creates a room, optionally a direct chat, encrypted, and with invitees, and returns its ID.
	CreateRoom(ctx context.Context, spec RoomSpec) (string, error)
	// Invite invites a user to a room.
	Invite(ctx context.Context, room, user string) error
	// Presence sets the account's presence (online, offline, or unavailable) and status message.
	Presence(ctx context.Context, state, status string) error
	// Diagnostics reports the account, sync and encryption state without secrets.
	Diagnostics(ctx context.Context) Diagnostics
}

// RoomSpec describes a room to create.
type RoomSpec struct {
	Name, Topic string
	Invite      []string
	Direct      bool
	Encrypted   bool
}

// Diagnostics is a secret-free snapshot of a Matrix connection.
type Diagnostics struct {
	Homeserver, User string
	DeviceKnown      bool
	TokenSet         bool
	PasswordSet      bool
	Joined           int
	SyncAge          time.Duration
	Encrypted        bool
	RecoveryKeySet   bool
	CryptoStore      string
}

// presences returns the map from accepted presence words to Matrix presence states.
var presences = sync.OnceValue(func() map[string]event.Presence {
	return map[string]event.Presence{"online": event.PresenceOnline, "offline": event.PresenceOffline,
		"unavailable": event.PresenceUnavailable, "away": event.PresenceUnavailable, "idle": event.PresenceUnavailable}
})

// CreateRoom creates a room with the bot as creator.
func (a *account) CreateRoom(ctx context.Context, spec RoomSpec) (string, error) {
	request := &mautrix.ReqCreateRoom{Name: strings.TrimSpace(spec.Name), Topic: strings.TrimSpace(spec.Topic), IsDirect: spec.Direct,
		Preset: "private_chat"}
	for _, user := range spec.Invite {
		if user = strings.TrimSpace(user); user != "" {
			if _, _, err := id.UserID(user).Parse(); err != nil {
				return "", fmt.Errorf("%q is not a Matrix ID in @name:server format.", user)
			}
			request.Invite = append(request.Invite, id.UserID(user))
		}
	}
	if spec.Direct {
		request.Preset = "trusted_private_chat"
	}
	if spec.Encrypted {
		request.InitialState = append(request.InitialState, &event.Event{Type: event.StateEncryption,
			Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}}})
	}
	made, err := a.client.CreateRoom(ctx, request)
	if err != nil {
		return "", fmt.Errorf("The homeserver refused to create the room: %w", err)
	}
	return string(made.RoomID), nil
}

// Invite invites user to room.
func (a *account) Invite(ctx context.Context, room, user string) error {
	if !strings.HasPrefix(room, "!") {
		return fmt.Errorf("%q is not a Matrix room ID, which starts with !.", room)
	}
	if _, _, err := id.UserID(user).Parse(); err != nil {
		return fmt.Errorf("%q is not a Matrix ID in @name:server format.", user)
	}
	if _, err := a.client.InviteUser(ctx, id.RoomID(room), &mautrix.ReqInviteUser{UserID: id.UserID(user)}); err != nil {
		return fmt.Errorf("The homeserver refused the invitation: %w", err)
	}
	return nil
}

// Presence sets the account's presence and status message.
func (a *account) Presence(ctx context.Context, state, status string) error {
	presence, ok := presences()[strings.ToLower(strings.TrimSpace(state))]
	if !ok {
		return errors.New("Presence must be online, offline, or unavailable.")
	}
	if err := a.client.SetPresence(ctx, mautrix.ReqPresence{Presence: presence, StatusMsg: strings.TrimSpace(status)}); err != nil {
		return fmt.Errorf("The homeserver refused the presence change: %w", err)
	}
	return nil
}

// Diagnostics reports the connection state without secrets.
func (a *account) Diagnostics(ctx context.Context) Diagnostics {
	cfg := a.link.Config
	out := Diagnostics{Homeserver: strings.TrimSpace(cfg.GetString(matrixconfig.Homeserver)), User: string(a.client.UserID),
		DeviceKnown: a.client.DeviceID != "", TokenSet: strings.TrimSpace(cfg.GetString(matrixconfig.AccessToken)) != "",
		PasswordSet: strings.TrimSpace(cfg.GetString(matrixconfig.Password)) != "", Encrypted: a.keys != nil,
		RecoveryKeySet: strings.TrimSpace(cfg.GetString(matrixconfig.RecoveryKey)) != "",
		CryptoStore:    filepath.Join(a.link.Folder(), "matrix.db")}
	if joined, err := a.client.JoinedRooms(ctx); err == nil {
		out.Joined = len(joined.JoinedRooms)
	}
	if last := a.synced.Load(); last > 0 {
		out.SyncAge = time.Since(time.UnixMilli(last))
	}
	return out
}
