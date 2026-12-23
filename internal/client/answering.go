package client

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Answers are the asks a client answers from its own process. A nil function leaves that kind undeclared.
type Answers struct {
	// Doctor answers one DoctorClientService ask with the plan for the client's own checks, their results and repairs, or an error
	// sentence. Answer sets the answer's id, counts a nil answer as an empty answer, and sends nothing for an ask that ended.
	Doctor func(ctx context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest
	// Status answers one StatusClientService ask with the client's own report sections and the counts of the sections it left out, or
	// an error sentence, under the same rules as Doctor.
	Status func(ctx context.Context, ask *statusv1.Ask) *statusv1.AnswerRequest
	// AwaitDoctor and AwaitStatus wait until an in-process server recorded this window's stream, nil for a server over the network.
	AwaitDoctor, AwaitStatus func(ctx context.Context, window string) error
}

// Kinds returns the request kinds a must be declared with, doctor and status first.
func (a Answers) Kinds() []string {
	var kinds []string
	if a.Doctor != nil {
		kinds = append(kinds, server.RequestDoctor)
	}
	if a.Status != nil {
		kinds = append(kinds, server.RequestStatus)
	}
	return kinds
}

// answersWait is the longest Answer waits for the server to record each ask stream, so the client's first doctor or status call
// already includes the client's part.
const answersWait = 2 * time.Second

// reopen is the wait before an ask stream that closed opens again.
const reopen = 3 * time.Second

// Answer opens the ask streams for each kind in negotiated that a answers, waits up to 2 seconds for the server to record each one
// (response headers over the network, the Await hook in process), and answers asks until ctx ends. It returns once the streams are
// recorded or the wait ran out, and stop ends the loops and waits for them. A client calls it again after each hello, with the kinds
// that hello negotiated.
func Answer(ctx context.Context, conn *connect.Client, id *Identity, negotiated []string, a Answers) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	window := id.ID()
	var running, recorded sync.WaitGroup
	waiting, waited := context.WithTimeout(ctx, answersWait)
	defer waited()
	start := func(run func(ready, dropped func()), await func(context.Context, string) error) {
		opened := make(chan struct{})
		// A stream that is refused or drops before the server recorded it ends the wait, since the server will never record it.
		recording, settled := context.WithCancel(waiting)
		running.Go(func() {
			defer settled()
			run(func() { close(opened) }, settled)
		})
		recorded.Go(func() {
			select {
			case <-opened:
			case <-recording.Done():
				return
			}
			if await != nil && window != "" {
				_ = await(recording, window)
			}
		})
	}
	if a.Doctor != nil && slices.Contains(negotiated, server.RequestDoctor) {
		start(func(ready, dropped func()) { answerDoctor(ctx, conn, a.Doctor, ready, dropped) }, a.AwaitDoctor)
	}
	if a.Status != nil && slices.Contains(negotiated, server.RequestStatus) {
		start(func(ready, dropped func()) { answerStatus(ctx, conn, a.Status, ready, dropped) }, a.AwaitStatus)
	}
	recorded.Wait()
	return func() {
		cancel()
		running.Wait()
	}
}

// answerDoctor keeps a DoctorClientService.Asks stream open over conn until ctx ends and answers each ask with answer.
func answerDoctor(ctx context.Context, conn *connect.Client, answer func(context.Context, *doctorv1.Ask) *doctorv1.AnswerRequest,
	ready, dropped func()) {
	service := doctorv1connect.NewDoctorClientServiceClient(conn)
	answering(ctx,
		func(ctx context.Context) (doctorv1connect.DoctorClientServiceAsksClientStream, error) {
			return service.Asks(ctx, &doctorv1.AsksRequest{})
		},
		func(ask *doctorv1.Ask) (string, bool) { return ask.GetId(), ask.GetEnded() },
		func(ctx context.Context, ask *doctorv1.Ask) {
			out := &doctorv1.AnswerRequest{Id: ask.GetId(), RequestId: ask.GetId()}
			switch said, broke := guarded(ctx, ask, answer); {
			case broke != nil:
				out.Error = fmt.Sprintf("This client's doctor checks panicked: %v.", broke)
			case said != nil:
				out.Plan, out.Results, out.Error = said.GetPlan(), said.GetResults(), strs.Full(said.GetError())
			}
			if ctx.Err() == nil {
				service.Answer(ctx, out)
			}
		}, ready, dropped)
}

// answerStatus keeps a StatusClientService.Asks stream open over conn until ctx ends and answers each ask with answer.
func answerStatus(ctx context.Context, conn *connect.Client, answer func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest,
	ready, dropped func()) {
	service := statusv1connect.NewStatusClientServiceClient(conn)
	answering(ctx,
		func(ctx context.Context) (statusv1connect.StatusClientServiceAsksClientStream, error) {
			return service.Asks(ctx, &statusv1.AsksRequest{})
		},
		func(ask *statusv1.Ask) (string, bool) { return ask.GetId(), ask.GetEnded() },
		func(ctx context.Context, ask *statusv1.Ask) {
			out := &statusv1.AnswerRequest{Id: ask.GetId(), RequestId: ask.GetId()}
			switch said, broke := guarded(ctx, ask, answer); {
			case broke != nil:
				out.Error = fmt.Sprintf("This client's status sections panicked: %v.", broke)
			case said != nil:
				out.Sections, out.Late, out.Broken = said.GetSections(), said.GetLate(), said.GetBroken()
				out.Error = strs.Full(said.GetError())
			}
			if ctx.Err() == nil {
				service.Answer(ctx, out)
			}
		}, ready, dropped)
}

// guarded returns what answer says to ask, or the value answer panicked with.
func guarded[Q, A any](ctx context.Context, ask Q, answer func(context.Context, Q) A) (said A, broke any) {
	defer func() {
		if p := recover(); p != nil {
			broke = p
		}
	}()
	return answer(ctx, ask), nil
}

// answering keeps an ask stream open until ctx ends and answers each ask on it. Each ask runs in its own cancellable goroutine, and
// an ended ask cancels the running work for the same id. about returns an ask's id and whether it is ended. ready is called once,
// after the first stream opened or failed to open, and dropped once, after the first stream closed or failed to open. A stream that
// closes opens again after reopen. An Unimplemented, FailedPrecondition or PermissionDenied refusal stops it for good. It returns
// once every ask's work ended.
func answering[Q any, S interface {
	Receive() (Q, error)
	Close() error
}](ctx context.Context, open func(context.Context) (S, error), about func(Q) (id string, ended bool), answer func(context.Context, Q),
	ready, dropped func()) {
	var asked sync.WaitGroup
	defer asked.Wait()
	var readied, left sync.Once
	defer left.Do(dropped)
	defer readied.Do(ready)
	for ctx.Err() == nil {
		stream, err := open(ctx)
		readied.Do(ready)
		if err == nil {
			// A server refuses a stream with the error of its first Receive, which over the network comes after open returned.
			err = dispatch(ctx, stream.Receive, about, answer, &asked)
			stream.Close()
		}
		if code := connect.CodeOf(err); code == connect.CodeUnimplemented || code == connect.CodeFailedPrecondition ||
			code == connect.CodePermissionDenied {
			return
		}
		left.Do(dropped)
		select {
		case <-ctx.Done():
		case <-time.After(reopen):
		}
	}
}

// dispatch answers each ask that one stream brings until the stream closes, then cancels the work still running and returns the error
// that closed the stream. asked counts that work.
func dispatch[Q any](ctx context.Context, receive func() (Q, error), about func(Q) (string, bool), answer func(context.Context, Q),
	asked *sync.WaitGroup) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var mu sync.Mutex
	running := map[string]context.CancelFunc{}
	for {
		ask, err := receive()
		if err != nil {
			return err
		}
		id, ended := about(ask)
		mu.Lock()
		if ended {
			if cancel := running[id]; cancel != nil {
				cancel()
			}
			mu.Unlock()
			continue
		}
		work, cancel := context.WithCancel(ctx)
		running[id] = cancel
		mu.Unlock()
		asked.Go(func() {
			defer func() {
				mu.Lock()
				delete(running, id)
				mu.Unlock()
				cancel()
			}()
			answer(work, ask)
		})
	}
}
