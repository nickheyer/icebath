package client

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

const (
	// hostTries bounds how often in a row the host a client follows may refuse the watch before it said anything, while the folder's
	// control channel still identifies that host as ready, before the client stops following it.
	hostTries = 3
	// refollow is the pause before a client watches its host again after the watch broke while the folder's control channel still
	// identifies that same host.
	refollow = time.Second
)

// Left is what a client learned about the host it followed when that host stopped hosting the settings folder.
type Left struct {
	// Embedded is set when that host was a program with an embedded server, and Replaced when a standalone server took the folder over
	// from it.
	Embedded, Replaced bool
}

// Follow watches the host of the settings folder dir that conn reaches, which the client attached to as joined (the identity Local or
// Attach returned), and delivers one Left once that host stops hosting the folder, so the client attaches to the next host or serves
// the folder itself instead of talking to a process that is gone. A watch that breaks while the folder's control channel still
// identifies the same host as ready is opened again, so only a host that is gone or replaced counts as left. wait returns the client's request
// wait, which bounds each look at the control channel and is never taken below Least. Nil takes Least.
//
// Once the host left, the watch stays open until ctx ends, so a host that is closing waits for this client to leave: the caller ends
// ctx once it stopped using conn. The channel is closed when ctx ends, and at once with no Left when the host does not report its
// hosting, or keeps refusing the watch while the control channel still identifies it, which leaves nothing to follow.
func Follow(ctx context.Context, conn *connect.Client, dir string, joined server.Identity, wait func() time.Duration) <-chan Left {
	left := make(chan Left, 1)
	go func() {
		defer close(left)
		watchHost(ctx, conn, dir, joined, wait, left)
	}()
	return left
}

// watchHost follows the host behind conn until it stops hosting the folder or ctx ends, and sends what it learned to left when the
// host stopped hosting. A watch that breaks while the folder's control channel still identifies the same host is opened again, so
// only a host that is gone or replaced moves the client. A host that refuses the watch hostTries times in a row before saying
// anything is left unwatched. Once the host left, the watch stays open until ctx ends, so a host that is closing waits for this
// client to leave.
func watchHost(ctx context.Context, conn *connect.Client, dir string, joined server.Identity, wait func() time.Duration,
	left chan<- Left) {
	hosts := serverv1connect.NewServerServiceClient(conn)
	refused := 0
	for {
		stream, err := hosts.Hosting(ctx, &serverv1.HostingRequest{})
		opened := err == nil
		shut := func() {
			if opened {
				stream.Close()
			}
		}
		var seen *serverv1.HostingEvent
		for err == nil {
			var event *serverv1.HostingEvent
			if event, err = stream.Receive(); err == nil {
				seen, refused = event, 0
				if event.GetLeaving() {
					break
				}
			}
		}
		if seen == nil {
			refused++
		}
		switch {
		case ctx.Err() != nil:
			shut()
			return
		case err == nil:
			// The host said it is leaving.
		case connect.CodeOf(err) == connect.CodeUnimplemented:
			// A host that does not report its hosting leaves nothing to follow.
			log.Debug().Err(err).Msg("The host of this settings folder does not report its hosting, so this client does not follow it")
			shut()
			return
		case sameHost(ctx, dir, joined, wait):
			shut()
			if refused >= hostTries {
				log.Debug().Err(err).Msg("The host of this settings folder keeps refusing to report its hosting, so this client does not " +
					"follow it")
				return
			}
			pause := time.NewTimer(refollow)
			select {
			case <-ctx.Done():
				pause.Stop()
				return
			case <-pause.C:
			}
			continue
		case ctx.Err() != nil:
			// The look at the control channel ended with ctx, which says nothing about the host.
			shut()
			return
		}
		gone := Left{Embedded: joined.Embedded}
		if seen != nil {
			gone = Left{Embedded: seen.GetEmbedded(), Replaced: seen.GetReplaced()}
		}
		log.Info().Bool("embedded", gone.Embedded).Bool("replaced", gone.Replaced).AnErr("watch", err).
			Msg("The host of this settings folder stopped hosting it, so this client leaves it")
		left <- gone
		<-ctx.Done()
		shut()
		return
	}
}

// sameHost reports whether the folder's control channel still identifies the host joined that the client attached to, ready for
// clients. It looks twice at most, each look bounded by the client's request wait: a look that answers settles it, and so does one that
// fails once the host's process is gone. A channel that does not answer counts as that host only while its process lives and the last
// look timed out too, and only while the channel is one this account alone controls.
func sameHost(ctx context.Context, dir string, joined server.Identity, wait func() time.Duration) bool {
	if joined.Instance == "" {
		return false
	}
	bound := Least
	if wait != nil {
		bound = max(wait(), Least)
	}
	said := lookUnsure
	for range 2 {
		if ctx.Err() != nil {
			return false
		}
		asked, cancel := context.WithTimeout(ctx, bound)
		var answered server.Identity
		err := server.Query(asked, dir, server.VerbIdentify, nil, &answered)
		cancel()
		if said = judgeLook(joined, answered, err, err != nil && hostProcessAlive(dir, joined.PID)); said == lookSame || said == lookGone {
			return said == lookSame
		}
	}
	// A look that ended with ctx says nothing about the host.
	return said == lookSilent && ctx.Err() == nil && inspect(dir) == nil
}

// hostLook is what one look at the settings folder's control channel says about the host a client attached to.
type hostLook int

const (
	// The channel answered as that host, ready for clients.
	lookSame hostLook = iota
	// The channel answered as another host or a host that is not ready, or the look failed once the registry no longer recorded the
	// host's process.
	lookGone
	// Nothing answered in time while the host's process lives, as with a host that is stuck.
	lookSilent
	// The look failed otherwise while the host's process lives, which settles nothing.
	lookUnsure
)

// judgeLook judges one look at the folder's control channel for the host joined: the identity the channel answered, or the error of a
// look that got none, while alive says whether the registry still recorded the host's process for the folder after that look failed.
func judgeLook(joined, answered server.Identity, err error, alive bool) hostLook {
	switch {
	case err == nil && answered.Instance == joined.Instance && answered.State == server.StateReady:
		return lookSame
	case err == nil, !alive:
		return lookGone
	case noAnswer(err):
		return lookSilent
	}
	return lookUnsure
}

// hostProcessAlive reports whether the process registry records pid as a live icebath process for the settings folder dir.
func hostProcessAlive(dir string, pid int) bool {
	if pid <= 0 {
		return false
	}
	for _, process := range install.OfSettings(install.Processes(), dir) {
		if process.PID == pid {
			return true
		}
	}
	return false
}
