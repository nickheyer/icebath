package icebath

import (
	"context"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// Presence limits and the ways a window measures how long the user has been idle (Activity).
const (
	// PresenceSessionsMost is the most sessions one activity report names. Report sends the first ones a program lists.
	PresenceSessionsMost = 16
	// BasisSystem measures idle time with this computer's own idle clock, which counts input to every program.
	BasisSystem = "system"
	// BasisWindow measures idle time from input inside the client's window only.
	BasisWindow = "window"
)

// Activity is what a window reports about the user at it, so the server knows who watches a session and whether to alert the user
// elsewhere, such as through a chat app, when a session needs them.
type Activity struct {
	// Sessions are the sessions the window shows right now, most important first. It is the window's whole statement: a session left
	// out is one the window no longer shows
	Sessions []string
	// Idle is how long ago the user last gave input
	Idle time.Duration
	// Basis says how Idle was measured: BasisSystem or BasisWindow. Empty takes BasisWindow
	Basis string
	// Silent says the client cannot get the user's attention for these sessions itself, so the server alerts the user another way
	Silent bool
	// Away says the user is gone: the screen locked, or the computer suspends. It clears what the window reported
	Away bool
}

// Report tells the server the client reaches what the window shows and how long the user has been idle (ServerService.Activity). A
// program reports whenever either changes, and Away when the user leaves. A report naming more than PresenceSessionsMost sessions names
// the first ones.
func (c *Client) Report(ctx context.Context, activity Activity) error {
	sessions := activity.Sessions
	if len(sessions) > PresenceSessionsMost {
		sessions = sessions[:PresenceSessionsMost]
	}
	basis := activity.Basis
	if basis == "" {
		basis = BasisWindow
	}
	_, err := serverv1connect.NewServerServiceClient(c.conn).Activity(ctx, &serverv1.ActivityRequest{Sessions: sessions,
		IdleSeconds: max(activity.Idle, 0).Seconds(), Basis: basis, CanAlert: proto.Bool(!activity.Silent), Away: activity.Away})
	return err
}

// Change is the new value of one setting a program follows (Client.FollowSettings).
type Change struct {
	// Key is the setting's key
	Key string
	// Found is set while the setting has a value
	Found bool
	// JSON is the value as JSON, unmasked, as Value returns it, and null while Found is not set
	JSON string
}

// Value returns the value of the setting key in profile, the window's profile when empty, on the server the client reaches: as JSON,
// unmasked, with the variables it names expanded, as a session uses it. found is false while the setting has no value. A key may also
// name a variable of the profile's keys file.
func (c *Client) Value(ctx context.Context, key, profile string) (value string, found bool, err error) {
	answer, err := configv1connect.NewConfigServiceClient(c.conn).Value(ctx, &configv1.ValueRequest{Key: key, Profile: profile, Raw: true})
	if err != nil {
		return "", false, err
	}
	if !answer.GetFound() {
		return "null", false, nil
	}
	return answer.GetJson(), true, nil
}

// Referencing reports whether a setting value the server shows for display still names a variable or a secret store, or hides a secret,
// so a program reads it with Value before it uses it.
func Referencing(value string) bool {
	return config.Referencing(value) || strings.Contains(value, config.Hidden)
}

// FollowSettings follows the settings of keys in profile, the window's profile when empty, on the server the client reaches
// (ConfigService.Watch): it calls changed first with the value of every key as the follow starts, then with the keys whose values
// changed, whichever client or file edit changed them, one call at a time, in order. It runs until ctx ends, which it returns as ctx's
// cause, until the client closes (ErrClosed), or until the server turns out to have no settings stream. A stream that broke is opened
// again after a pause that doubles from a second up to 30 seconds, at once on the server a client made with Connect moved to, and at once
// in the window's new profile when the window it follows switches profile, and each time its first call brings every key's value again.
// opts, at most one, sets other pauses and receives what happens to the stream (FollowOptions.Events). With no keys there is nothing to
// follow, and it returns nil at once.
func (c *Client) FollowSettings(ctx context.Context, profile string, keys []string, changed func([]Change), opts ...FollowOptions) error {
	if len(keys) == 0 {
		return nil
	}
	var follow FollowOptions
	if len(opts) > 0 {
		follow = opts[0]
	}
	if follow.PauseMost <= 0 {
		follow.PauseMost = server.AttendPauseMost
	}
	if follow.Final == nil {
		// A settings stream another server or profile refuses for now is opened again: only a server with no such stream ends the follow.
		follow.Final = []connect.Code{connect.CodeUnimplemented}
	}
	settings := configv1connect.NewConfigServiceClient(c.conn)
	request := &configv1.WatchRequest{Profile: profile, Keys: keys}
	return Follow(ctx, Course[configv1.WatchRequest, configv1.WatchResponse]{
		Open:    Opens[configv1.WatchRequest, configv1.WatchResponse](settings.Watch),
		Request: func(Opening) *configv1.WatchRequest { return request },
		Take: func(told *configv1.WatchResponse) bool {
			var changes []Change
			for _, change := range told.GetChanges() {
				value := "null"
				if change.GetFound() {
					value = change.GetJson()
				}
				changes = append(changes, Change{Key: change.GetKey(), Found: change.GetFound(), JSON: value})
			}
			if len(changes) == 0 {
				return false
			}
			changed(changes)
			return true
		},
	}, c.tracking(profile, follow)).Wait()
}

// BrowserElsewhere reports whether the user's web browser is on another computer than the server the client reaches, which a sign-in
// the window starts tells the server in StartSignInRequest.remote, so the sign-in gives steps the user can follow from another computer:
// this process runs in a remote shell with no browser of its own, such as one reached over SSH, or the server runs on another
// computer, which a server that names another host than this computer's also shows.
func (c *Client) BrowserElsewhere(ctx context.Context) bool {
	if credentials.Remote() || !SameComputer(c.Reach().Server) {
		return true
	}
	files, err := configv1connect.NewConfigServiceClient(c.conn).Files(ctx, &configv1.FilesRequest{Profile: c.Profile()})
	if err != nil {
		return false
	}
	host, err := os.Hostname()
	return err == nil && host != "" && files.GetHost() != "" && !strings.EqualFold(files.GetHost(), host)
}
