package icebath

import (
	"cmp"
	"context"
	"slices"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// attendPause is the first pause before a client holds its window on its profile again after the hold broke. It doubles up to
// server.AttendPauseMost, the time a server keeps a window that lost its last stream.
const attendPause = time.Second

// attend holds the window on its profile on t's server for as long as the client uses t, as every window of a client program does. While
// the hold stands, the server keeps the window's declaration and presence also when no other stream is open, counts the window among
// the profile's own, never deletes the profile under it unannounced, and tells it when the profile is renamed or deleted: the window then
// works in the renamed profile, or in the profile the deletion falls back to, and the client tells EventProfile. A profile that went
// before the hold was made is followed the same way. The hold moves to the window's new profile at once when the window switches, and
// is made again after it broke, after a pause that doubles from a second up to 30 seconds. It ends for good when the server holds no
// windows, when the host of an attached target stops hosting the folder, and once Left is closed.
func (c *Client) attend(ctx context.Context, t *target) {
	profiles := profilev1connect.NewProfileServiceClient(t.conn)
	pause := attendPause
	for ctx.Err() == nil {
		name, switched := c.id.Profile(), c.profileChanged()
		hold, release := context.WithCancel(ctx)
		go func() {
			select {
			case <-switched:
				release()
			case <-c.left:
				// A host that stops hosting waits for its clients to leave it, so the hold ends at once.
				release()
			case <-t.gone:
				release()
			case <-hold.Done():
			}
		}()
		opened := time.Now()
		stream, err := profiles.Attend(hold, &profilev1.AttendRequest{Profile: name})
		if err == nil {
			for {
				var told *profilev1.AttendResponse
				if told, err = stream.Receive(); err != nil {
					break
				}
				pause = attendPause
				c.attended(t, name, told)
			}
			stream.Close()
		}
		moved := hold.Err() != nil && ctx.Err() == nil
		release()
		select {
		case <-c.left:
			return
		case <-t.gone:
			return
		default:
		}
		switch {
		case ctx.Err() != nil, connect.CodeOf(err) == connect.CodeUnimplemented:
			return
		case moved:
			// The window switched profile, so the hold moves to the new one at once.
			pause = attendPause
			continue
		case connect.CodeOf(err) == connect.CodeNotFound && name != "":
			if now, said := c.successor(ctx, t, name); now != name {
				// The profile went before the hold was made: the window follows it to where it went and holds that profile at once.
				c.renamed(t, name, now, said)
				pause = attendPause
				continue
			}
		}
		if time.Since(opened) > pause {
			// A hold that stood longer than the pause broke on its own, so the pause starts over.
			pause = attendPause
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-switched:
			// The window switched profile while the hold waited, so the hold on the new profile is made at once.
			timer.Stop()
			pause = attendPause
			continue
		case <-c.left:
			timer.Stop()
			return
		case <-t.gone:
			timer.Stop()
			return
		case <-timer.C:
		}
		pause = min(2*pause, server.AttendPauseMost)
	}
}

// attended follows what the server told about name, the profile the window holds on t's server: a rename or a deletion.
func (c *Client) attended(t *target, name string, told *profilev1.AttendResponse) {
	held := "The profile this window works in"
	if name != "" {
		held = "Profile " + name
	}
	switch change := told.GetChange().(type) {
	case *profilev1.AttendResponse_Renamed:
		if change.Renamed != "" && change.Renamed != name {
			c.renamed(t, name, change.Renamed, held+" was renamed to "+change.Renamed+", and this window works in it under its new name.")
		}
	case *profilev1.AttendResponse_Deleted:
		fallback := cmp.Or(told.GetFallback(), profile.Default)
		c.renamed(t, name, fallback, held+" was deleted, so this window works in the profile "+fallback+".")
	}
}

// successor returns the profile the window works in now that t's server has no profile named was, with a sentence that says so: the
// profile that had that name before, when the window missed its rename, and otherwise the default profile, as after a deletion.
func (c *Client) successor(ctx context.Context, t *target, was string) (string, string) {
	listed, err := profilev1connect.NewProfileServiceClient(t.conn).List(ctx, &profilev1.ListRequest{})
	if err == nil {
		for _, row := range listed.GetProfiles() {
			if slices.Contains(row.GetPreviousNames(), was) {
				return row.GetName(), "Profile " + was + " was renamed to " + row.GetName() + ", and this window works in it under its " +
					"new name."
			}
		}
	}
	return profile.Default, "Profile " + was + " was not found on the server, so this window works in the profile " + profile.Default + "."
}

// renamed moves the window from the profile was to the profile now, unless the window switched away from was meanwhile, and tells the
// program with said. A window that names no profile follows the server's active profile, which the server moves itself, so only the
// profile it reports changes. A client made with Connect runs its rule again for a profile of the settings folder that changed its
// name, so it follows that profile's saved server under the new name.
func (c *Client) renamed(t *target, was, now, said string) {
	c.mu.Lock()
	if c.closed || c.sw.current() != t || c.id.Profile() != was {
		c.mu.Unlock()
		return
	}
	if was != "" {
		c.id.Use(now)
	}
	c.reach.Profile = now
	reach := c.reach
	c.mu.Unlock()
	if was != "" {
		c.changedProfile()
	}
	c.out.post(Event{Kind: EventProfile, Profile: now, Reach: reach, Text: said})
	j := c.joiner
	if j == nil || t.kind == dialed || was == "" {
		return
	}
	j.mu.Lock()
	local := j.name == was
	if local {
		j.name = now
	}
	j.mu.Unlock()
	if local {
		j.again(false)
	}
}

// profileChanged returns what is closed the next time the window's profile changes.
func (c *Client) profileChanged() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.switched
}

// changedProfile tells whatever follows the window's profile that it changed.
func (c *Client) changedProfile() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.switched)
	c.switched = make(chan struct{})
}
