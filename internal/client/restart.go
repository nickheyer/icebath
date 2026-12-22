package client

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"time"

	"connectrpc.com/connect/v2"
)

// restartBudget bounds how long a session open waits for the server of its settings folder to come back from a restart: the longest a
// service definition lets the server stop, and the longest a client waits for a server that starts.
const restartBudget = 2*time.Minute + LongestWait

// The pause between two looks at a restarting server grows from restartLook to restartLookMost, half of it drawn at random so the
// clients of one folder do not all ask at once.
const (
	restartLook     = 500 * time.Millisecond
	restartLookMost = 5 * time.Second
)

// RestartLook is the longest pause between two looks at a restarting server when the window sets none of its own (Looks).
const RestartLook = restartLookMost

// Looks sets the longest pause between two looks a session open of the window takes at a server of its settings folder that restarts,
// any positive wait. Zero takes RestartLook.
func (i *Identity) Looks(most time.Duration) {
	i.looks.Store(int64(most))
}

// restartLooks returns the longest pause between two looks at a restarting server.
func (i *Identity) restartLooks() time.Duration {
	if i != nil {
		if most := time.Duration(i.looks.Load()); most > 0 {
			return most
		}
	}
	return RestartLook
}

// What a session open that waited for a restart answers when the wait ends without the server.
const (
	saidRestartStopped = "Stopped waiting for icebath to restart. Nothing was opened."
	saidRestartLate    = "icebath did not come back from its restart in time. Nothing was opened."
)

// replaying marks the context of a session open that is sent again to the server that took the folder over, so that call is not carried
// across a restart a second time.
type replaying struct{}

// served is the server of a settings folder on this computer that a connection is bound to, which a restart replaces with another,
// and what the tickets of the connection ask for, which a connection to the next server asks for again.
type served struct {
	dir, instance string
	ticketing     Ticketing
}

// successor looks at the server of the folder after a call to it was refused or dropped. ready reports that another server than the
// one the call went to serves the folder now and can be sent the call. waiting reports that a server of the folder is stopping or
// starting, an update holds starts back, or a service of the folder is installed whose manager starts the server again.
func (s *served) successor(ctx context.Context) (ready, waiting bool) {
	o := Observe(ctx, s.dir)
	switch {
	case o.UpdatePaused:
		return false, true
	case o.State == StateReady || o.State == StateHosted:
		// A server embedded in this very process has no connection of its own to send the call over.
		return o.Identity.Instance != s.instance && o.Identity.PID != os.Getpid(), false
	case o.State == StateDraining, o.State == StateStarting:
		return false, true
	case o.State == StateAbsent:
		return false, o.ServiceMayStart || o.Service.Kind != ""
	}
	return false, false
}

// lost reports whether a call failed because the server could not be reached or refused it because it is stopping, which a restart
// brings about.
func lost(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable
}

// restarted carries a session open across a restart of the server of its settings folder. When the server refuses the open because it
// is stopping, or the connection drops while the server restarts, the person is told once, and the same request, so the same request
// id, is sent to the server that takes the folder over once it is ready, until the restart budget runs out or the caller stops waiting.
// Anything else the server answers, and a request that changes something without a request id, is returned at once.
type restarted struct {
	bounds *bounds
	ctx    context.Context
	spec   connect.Spec
	stream connect.ClientStream
	// failed holds a failure of opening, Send or CloseSend kept for Receive, which decides whether the server restarts.
	failed error
	// request and closed record what the caller sent, for the server that takes the folder over.
	request any
	closed  bool
	// transport carries the connection the call was sent again over, nil until then.
	transport *ticketed
}

// restarts opens a session open through call, carried across a restart of the server.
func (b *bounds) restarts(ctx context.Context, spec connect.Spec, call connect.ClientFunc) (connect.ClientStream, error) {
	r := &restarted{bounds: b, ctx: ctx, spec: spec}
	stream, err := call(ctx, spec)
	if err != nil && !lost(err) {
		return nil, err
	}
	r.stream, r.failed = stream, err
	return r, nil
}

// keep holds a failure a restart may have caused for Receive, and returns any other failure.
func (r *restarted) keep(err error) error {
	if err != nil && lost(err) {
		r.failed = err
		return nil
	}
	return err
}

func (r *restarted) SendHeaders() error {
	if r.failed != nil {
		return nil
	}
	return r.keep(r.stream.SendHeaders())
}

func (r *restarted) Send(msg any) error {
	r.request = msg
	if r.failed != nil {
		return nil
	}
	return r.keep(r.stream.Send(msg))
}

func (r *restarted) CloseSend() error {
	r.closed = true
	if r.failed != nil {
		return nil
	}
	return r.keep(r.stream.CloseSend())
}

// Receive reads the answer, and sends the request again to the server that took the folder over when the first one restarted.
func (r *restarted) Receive(msg any) error {
	err := r.failed
	if err == nil {
		if err = r.stream.Receive(msg); err == nil || errors.Is(err, io.EOF) {
			return err
		}
	}
	if !lost(err) || !r.repeatable() {
		return err
	}
	return r.replay(err, msg)
}

func (r *restarted) Close() error {
	var err error
	if r.stream != nil {
		err = r.stream.Close()
	}
	if r.transport != nil {
		r.transport.release()
	}
	return err
}

// identified is implemented by a request that carries the id a server answers a repeated request by.
type identified interface {
	GetRequestId() string
}

// keyed reports whether request carries a request id, which the server answers a repeated request by without applying it twice.
func keyed(request any) bool {
	asked, ok := request.(identified)
	return ok && asked.GetRequestId() != ""
}

// repeatable reports whether the request may reach a second server without opening a second session: it reads, or it carries a request
// id the server answers a repeated request by.
func (r *restarted) repeatable() bool {
	if _, ok := r.request.(identified); ok {
		return keyed(r.request)
	}
	return r.request != nil
}

// replay waits for the server that takes the folder over and sends it the request, starting from failure, the failure of the first
// server. It returns failure when no server is restarting, and says once that the open waits when one is.
func (r *restarted) replay(failure error, msg any) error {
	ctx := context.WithValue(r.ctx, replaying{}, true)
	deadline := time.Now().Add(restartBudget)
	announced := false
	for tries := 0; ; tries++ {
		ready, waiting := r.bounds.served.successor(ctx)
		switch {
		case ctx.Err() != nil:
			return connect.NewError(connect.CodeCanceled, saidRestartStopped).WithCause(ctx.Err())
		case ready:
			err := r.resend(ctx, msg)
			if err == nil || !lost(err) {
				return err
			}
			failure = err
		case !waiting:
			return failure
		}
		if !announced {
			announced = true
			r.bounds.id.restartingSaid()
		}
		left := time.Until(deadline)
		if left <= 0 {
			return connect.NewError(connect.CodeUnavailable, saidRestartLate).WithCause(failure)
		}
		most := r.bounds.id.restartLooks()
		pause := min(restartLook<<min(tries, 4), most)
		pause = min(pause/2+rand.N(pause/2+1), left)
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return connect.NewError(connect.CodeCanceled, saidRestartStopped).WithCause(ctx.Err())
		case <-timer.C:
		}
	}
}

// resend sends the request to the server that serves the folder now, over a connection of its own that asks for the tickets the first
// one asked for, and reads its answer into msg. The connection is kept for the call until Close.
func (r *restarted) resend(ctx context.Context, msg any) error {
	conn, _, transport, err := dialed(ctx, r.bounds.served.dir, r.bounds.id, r.bounds.served.ticketing)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
	}
	stream, err := conn.CallClientStream(ctx, r.spec)
	if err != nil {
		transport.release()
		return err
	}
	if err = stream.Send(r.request); err == nil && r.closed {
		err = stream.CloseSend()
	}
	if err == nil {
		err = stream.Receive(msg)
	}
	if err != nil && lost(err) {
		stream.Close()
		transport.release()
		return err
	}
	if r.stream != nil {
		r.stream.Close()
	}
	if r.transport != nil {
		r.transport.release()
	}
	r.stream, r.failed, r.transport = stream, nil, transport
	return err
}
