package client

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

// answeringAsk is one ask on the fake stream the answering loop reads.
type answeringAsk struct {
	id    string
	ended bool
	text  string
}

// answeringStream is an ask stream fed by the test.
type answeringStream struct {
	ch chan answeringAsk
}

func (f *answeringStream) Receive() (answeringAsk, error) {
	ask, ok := <-f.ch
	if !ok {
		return answeringAsk{}, io.EOF
	}
	return ask, nil
}

func (f *answeringStream) Close() error { return nil }

func answeringAbout(q answeringAsk) (string, bool) { return q.id, q.ended }

func TestAnsweringCancelsOnEndedReadyOnceAndStopsOnRefusals(t *testing.T) {
	// An ended ask cancels the running answer's context, ready and dropped are called once, and answering returns only after the work
	// of every ask ended.
	stream := &answeringStream{ch: make(chan answeringAsk, 4)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var readyCount, droppedCount atomic.Int32
	var finished atomic.Bool
	readyCh := make(chan struct{})
	started := make(chan struct{})
	lingering := make(chan struct{})
	canceled := make(chan struct{})
	a2Ended := make(chan struct{})
	held := make(chan struct{})
	// release lets the work of a2 finish. The test's end runs it as well, so that work finishes even when the test fails first.
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	done := make(chan struct{})

	go func() {
		defer close(done)
		answering(ctx,
			func(context.Context) (*answeringStream, error) { return stream, nil },
			answeringAbout,
			func(askCtx context.Context, q answeringAsk) {
				switch q.id {
				case "a1":
					close(started)
					<-askCtx.Done()
					close(canceled)
				case "a2":
					close(lingering)
					<-askCtx.Done()
					close(a2Ended)
					<-held
					finished.Store(true)
				}
			},
			func() {
				if readyCount.Add(1) == 1 {
					close(readyCh)
				}
			},
			func() { droppedCount.Add(1) },
		)
	}()

	awaitSignal(t, readyCh, "the first ready call")
	stream.ch <- answeringAsk{id: "a1", text: "work"}
	awaitSignal(t, started, "the start of the work for a1")
	stream.ch <- answeringAsk{id: "a1", ended: true}
	awaitSignal(t, canceled, "the end of the work for a1 after its ask ended")
	stream.ch <- answeringAsk{id: "a2", text: "slow"}
	awaitSignal(t, lingering, "the start of the work for a2")
	cancel()
	close(stream.ch)
	awaitSignal(t, a2Ended, "the end of the context for the work of a2")
	// The work of a2 is held, so answering cannot return in this window unless it returns before every ask finished its work.
	select {
	case <-done:
		t.Fatal("answering returned before a running ask finished its work")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	awaitSignal(t, done, "the end of answering once the work of a2 finished")
	if n := readyCount.Load(); n != 1 {
		t.Fatalf("ready called %d times, want 1", n)
	}
	if n := droppedCount.Load(); n != 1 {
		t.Fatalf("dropped called %d times, want 1", n)
	}
	if !finished.Load() {
		t.Fatal("answering returned before a running ask finished its work")
	}

	// First open failure still calls ready once.
	failCtx, cancelFail := context.WithCancel(t.Context())
	var failReady, failDropped atomic.Int32
	failDone := make(chan struct{})
	go func() {
		defer close(failDone)
		answering(failCtx,
			func(context.Context) (*answeringStream, error) {
				cancelFail()
				return nil, connect.NewError(connect.CodeUnavailable, "down")
			},
			answeringAbout,
			func(context.Context, answeringAsk) {},
			func() { failReady.Add(1) },
			func() { failDropped.Add(1) },
		)
	}()
	awaitSignal(t, failDone, "the end of answering after a failed open")
	if failReady.Load() != 1 || failDropped.Load() != 1 {
		t.Fatalf("after failed open: ready=%d dropped=%d, want 1 and 1", failReady.Load(), failDropped.Load())
	}

	// Already canceled context still calls ready once without calling open.
	doneCtx, cancelDone := context.WithCancel(t.Context())
	cancelDone()
	var canceledReady, canceledOpens atomic.Int32
	answering(doneCtx,
		func(context.Context) (*answeringStream, error) {
			canceledOpens.Add(1)
			return nil, nil
		},
		answeringAbout,
		func(context.Context, answeringAsk) {},
		func() { canceledReady.Add(1) },
		func() {},
	)
	if canceledReady.Load() != 1 || canceledOpens.Load() != 0 {
		t.Fatalf("canceled ctx: ready=%d opens=%d, want 1 and 0", canceledReady.Load(), canceledOpens.Load())
	}

	// A refusal ends answering at once without reopening.
	for _, code := range []connect.Code{connect.CodeUnimplemented, connect.CodeFailedPrecondition, connect.CodePermissionDenied} {
		t.Run(code.String(), func(t *testing.T) {
			var opens, ready atomic.Int32
			refusedDone := make(chan struct{})
			go func() {
				defer close(refusedDone)
				answering(t.Context(),
					func(context.Context) (*answeringStream, error) {
						opens.Add(1)
						return nil, connect.NewError(code, "refused")
					},
					answeringAbout,
					func(context.Context, answeringAsk) {},
					func() { ready.Add(1) },
					func() {},
				)
			}()
			select {
			case <-refusedDone:
			case <-time.After(awaited):
				t.Fatalf("answering did not end on %v within %s", code, awaited)
			}
			if opens.Load() != 1 || ready.Load() != 1 {
				t.Fatalf("%v: opens=%d ready=%d, want 1 and 1", code, opens.Load(), ready.Load())
			}
		})
	}
}

// refusingStream is an ask stream whose first Receive brings the server's error, as a stream opened over the network does.
type refusingStream struct {
	refusal error
}

func (f refusingStream) Receive() (answeringAsk, error) { return answeringAsk{}, f.refusal }

func (refusingStream) Close() error { return nil }

// TestAnsweringStopsOnARefusalItsFirstReceiveBrings verifies that a refusal a stream's first Receive brings ends answering for good.
func TestAnsweringStopsOnARefusalItsFirstReceiveBrings(t *testing.T) {
	for _, code := range []connect.Code{connect.CodeUnimplemented, connect.CodeFailedPrecondition, connect.CodePermissionDenied,
		connect.CodeUnavailable} {
		t.Run(code.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var opens, dropped atomic.Int32
			reopened := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				answering(ctx,
					func(context.Context) (refusingStream, error) {
						if opens.Add(1) == 2 {
							close(reopened)
						}
						return refusingStream{refusal: connect.NewError(code, "refused")}, nil
					},
					answeringAbout,
					func(context.Context, answeringAsk) {},
					func() {},
					func() { dropped.Add(1) },
				)
			}()
			if code == connect.CodeUnavailable {
				// A stream that ends any other way opens again after reopen.
				select {
				case <-reopened:
				case <-done:
					t.Fatalf("answering ended on %v, want the stream opened again", code)
				case <-time.After(awaited):
					t.Fatalf("answering did not open the stream again within %s after %v", awaited, code)
				}
				cancel()
				awaitSignal(t, done, "the end of answering once its context ended")
				return
			}
			select {
			case <-done:
			case <-reopened:
				t.Fatalf("answering opened the stream again after %v, want it stopped for good", code)
			case <-time.After(awaited):
				t.Fatalf("answering did not end on %v within %s", code, awaited)
			}
			if opens.Load() != 1 || dropped.Load() != 1 {
				t.Fatalf("%v: opens=%d dropped=%d, want 1 and 1", code, opens.Load(), dropped.Load())
			}
		})
	}
}

// askedWindow returns the window ID the request in ctx carries.
func askedWindow(ctx context.Context) string {
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		return info.RequestHeader().Get(server.WindowHeader)
	}
	return ""
}

// answeredDoctor is a DoctorClientService that records each window's stream in a broker, like the server's own service. hold delays
// the recording, so a client that does not wait for it would return first.
type answeredDoctor struct {
	asks   server.Asks[*doctorv1.Ask, *doctorv1.AnswerRequest]
	opens  atomic.Int32
	refuse bool
	hold   time.Duration
}

func (d *answeredDoctor) Asks(ctx context.Context, _ *doctorv1.AsksRequest, out doctorv1connect.DoctorClientServiceAsksServerStream) error {
	d.opens.Add(1)
	if d.refuse {
		return connect.NewError(connect.CodeFailedPrecondition, "This client did not declare support for doctor requests.")
	}
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(d.hold):
	}
	asks, gone, done := d.asks.Open(askedWindow(ctx))
	defer done()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-gone:
			return nil
		case ask := <-asks:
			if err := out.Send(ask); err != nil {
				return err
			}
		}
	}
}

func (d *answeredDoctor) Answer(ctx context.Context, request *doctorv1.AnswerRequest) (*doctorv1.AnswerResponse, error) {
	return &doctorv1.AnswerResponse{Gone: d.asks.Answer(askedWindow(ctx), request.GetId(), request)}, nil
}

// answeredStatus is the StatusClientService twin of answeredDoctor.
type answeredStatus struct {
	asks  server.Asks[*statusv1.Ask, *statusv1.AnswerRequest]
	opens atomic.Int32
	hold  time.Duration
}

func (s *answeredStatus) Asks(ctx context.Context, _ *statusv1.AsksRequest, out statusv1connect.StatusClientServiceAsksServerStream) error {
	s.opens.Add(1)
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(s.hold):
	}
	asks, gone, done := s.asks.Open(askedWindow(ctx))
	defer done()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-gone:
			return nil
		case ask := <-asks:
			if err := out.Send(ask); err != nil {
				return err
			}
		}
	}
}

func (s *answeredStatus) Answer(ctx context.Context, request *statusv1.AnswerRequest) (*statusv1.AnswerResponse, error) {
	return &statusv1.AnswerResponse{Gone: s.asks.Answer(askedWindow(ctx), request.GetId(), request)}, nil
}

// answeredServices returns fake ask services in this process and a function that connects a new client window to them.
func answeredServices(doctor *answeredDoctor, status *answeredStatus) func() (*connect.Client, *Identity) {
	services := connect.NewServer()
	doctorv1connect.RegisterDoctorClientServiceHandler(services, doctor)
	statusv1connect.RegisterStatusClientServiceHandler(services, status)
	return func() (*connect.Client, *Identity) {
		id := NewIdentity("default")
		return InProcess(func() *connect.Server { return services }, id), id
	}
}

func TestKindsListDoctorAndStatusFirst(t *testing.T) {
	doctor := func(context.Context, *doctorv1.Ask) *doctorv1.AnswerRequest { return nil }
	status := func(context.Context, *statusv1.Ask) *statusv1.AnswerRequest { return nil }
	for _, c := range []struct {
		answers Answers
		want    []string
	}{
		{Answers{}, nil},
		{Answers{Doctor: doctor}, []string{server.RequestDoctor}},
		{Answers{Status: status}, []string{server.RequestStatus}},
		{Answers{Doctor: doctor, Status: status}, []string{server.RequestDoctor, server.RequestStatus}},
	} {
		if got := c.answers.Kinds(); !slices.Equal(got, c.want) {
			t.Errorf("Kinds() = %v, want %v", got, c.want)
		}
	}
}

func TestAnswerOpensTheNegotiatedKindsAndWaitsUntilTheServerRecordsThem(t *testing.T) {
	doctor := &answeredDoctor{hold: 50 * time.Millisecond}
	status := &answeredStatus{hold: 50 * time.Millisecond}
	window := answeredServices(doctor, status)
	slowStarted, cancelled := make(chan struct{}), make(chan struct{})
	answers := Answers{
		Doctor: func(ctx context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest {
			switch {
			case slices.Contains(ask.GetRun().GetOnly(), "boom"):
				panic("broken check")
			case slices.Contains(ask.GetRun().GetOnly(), "refuse"):
				return &doctorv1.AnswerRequest{Id: "ignored", Error: "the checks cannot run here"}
			case ask.GetPlanOnly():
				return &doctorv1.AnswerRequest{Plan: &doctorv1.ChecksResponse{Checks: []*doctorv1.Check{{Name: "app.keys", Client: true}}}}
			}
			return nil
		},
		Status: func(ctx context.Context, ask *statusv1.Ask) *statusv1.AnswerRequest {
			if ask.GetReport().GetSection() == "slow" {
				close(slowStarted)
				<-ctx.Done()
				close(cancelled)
				return nil
			}
			return &statusv1.AnswerRequest{Sections: []*statusv1.Section{{Name: "app", Rows: []*statusv1.Row{{Label: "Mode", Value: "on"}}}},
				Late: 1}
		},
		AwaitDoctor: doctor.asks.Await,
		AwaitStatus: status.asks.Await,
	}

	// Only negotiated kinds open: status is answered but not negotiated here. Answer returns once the server recorded each stream, or
	// once its wait ran out, which only a computer too busy to record a stream within answersWait sees. The wait cannot run out sooner
	// than answersWait after the call began, so a stream not recorded when Answer returned before then is a return too early.
	onlyConn, onlyID := window()
	began := time.Now()
	only := Answer(t.Context(), onlyConn, onlyID, []string{server.RequestDoctor}, answers)
	if took := time.Since(began); !doctor.asks.Listening(onlyID.ID()) && took < answersWait {
		t.Fatalf("Answer returned after %v, before the server recorded the doctor stream", took)
	}
	if status.opens.Load() != 0 {
		t.Fatalf("status streams opened = %d for a kind not negotiated, want 0", status.opens.Load())
	}
	awaitReturn(t, only, "stopping the answers for the window that negotiated only doctor")

	conn, id := window()
	began = time.Now()
	stop := Answer(t.Context(), conn, id, []string{server.RequestDoctor, server.RequestStatus}, answers)
	defer awaitReturn(t, stop, "stopping the answers at the test's end")
	if took := time.Since(began); (!doctor.asks.Listening(id.ID()) || !status.asks.Listening(id.ID())) && took < answersWait {
		t.Fatalf("Answer returned after %v, before the server recorded both streams", took)
	}
	// The asks below need both streams recorded, and a wait that ran out returned before the server recorded them.
	if err := doctor.asks.Await(limited(t), id.ID()); err != nil {
		t.Fatalf("the server did not record the doctor stream: %v", err)
	}
	if err := status.asks.Await(limited(t), id.ID()); err != nil {
		t.Fatalf("the server did not record the status stream: %v", err)
	}

	ask := func(run *doctorv1.RunRequest, planOnly bool) (string, *doctorv1.AnswerRequest) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), awaited)
		defer cancel()
		var sent string
		answer, err := doctor.asks.Ask(ctx, id.ID(),
			func(asked string) *doctorv1.Ask {
				sent = asked
				return &doctorv1.Ask{Id: asked, Run: run, PlanOnly: planOnly}
			},
			func(asked string) *doctorv1.Ask { return &doctorv1.Ask{Id: asked, Ended: true} })
		if err != nil {
			t.Fatalf("doctor ask failed: %v", err)
		}
		return sent, answer
	}

	// The answer carries the ask's id whatever the callback set, and a plan comes back unchanged.
	sent, answer := ask(&doctorv1.RunRequest{}, true)
	if answer.GetId() != sent || len(answer.GetPlan().GetChecks()) != 1 || answer.GetPlan().GetChecks()[0].GetName() != "app.keys" {
		t.Fatalf("plan answer = %+v, want id %q and the app.keys check", answer, sent)
	}
	sent, answer = ask(&doctorv1.RunRequest{Only: []string{"refuse"}}, false)
	if answer.GetId() != sent || answer.GetError() != "The checks cannot run here." {
		t.Fatalf("refusal answer = %+v, want id %q and a whole sentence", answer, sent)
	}
	// A nil answer counts as an empty one.
	if _, answer = ask(&doctorv1.RunRequest{Only: []string{"app.keys"}}, false); answer.GetError() != "" || len(answer.GetResults()) != 0 {
		t.Fatalf("nil answer = %+v, want an empty answer", answer)
	}
	// A panic becomes an error answer and the client keeps answering.
	if _, answer = ask(&doctorv1.RunRequest{Only: []string{"boom"}}, false); !strings.Contains(answer.GetError(), "panicked") ||
		!strings.Contains(answer.GetError(), "broken check") {
		t.Fatalf("panic answer = %+v, want an error that says the checks panicked", answer)
	}
	if _, answer = ask(&doctorv1.RunRequest{}, true); len(answer.GetPlan().GetChecks()) != 1 {
		t.Fatalf("plan after a panic = %+v, want the client still answering", answer)
	}

	// A status ask gets the sections and counts back.
	ctx, cancel := context.WithTimeout(t.Context(), awaited)
	defer cancel()
	sections, err := status.asks.Ask(ctx, id.ID(),
		func(asked string) *statusv1.Ask { return &statusv1.Ask{Id: asked, Report: &statusv1.ReportRequest{}} },
		func(asked string) *statusv1.Ask { return &statusv1.Ask{Id: asked, Ended: true} })
	if err != nil || len(sections.GetSections()) != 1 || sections.GetSections()[0].GetName() != "app" || sections.GetLate() != 1 {
		t.Fatalf("status answer = %+v, %v, want the app section and one late", sections, err)
	}

	// An ask that ended on the server cancels the work the client started for it.
	slow, stopSlow := context.WithCancel(t.Context())
	defer stopSlow()
	asked := make(chan error, 1)
	go func() {
		_, err := status.asks.Ask(slow, id.ID(),
			func(asked string) *statusv1.Ask {
				return &statusv1.Ask{Id: asked, Report: &statusv1.ReportRequest{Section: "slow"}}
			},
			func(asked string) *statusv1.Ask { return &statusv1.Ask{Id: asked, Ended: true} })
		asked <- err
	}()
	awaitSignal(t, slowStarted, "the client's start on the slow status ask")
	stopSlow()
	select {
	case err := <-asked:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ended status ask = %v, want context.Canceled", err)
		}
	case <-time.After(awaited):
		t.Fatalf("the slow status ask did not end within %s once its context ended", awaited)
	}
	awaitSignal(t, cancelled, "the end of the client's work for the slow status ask")

	// stop closes both streams and waits for the loops.
	awaitReturn(t, stop, "stopping both answer loops")
	ctx, cancel = context.WithTimeout(t.Context(), awaited)
	defer cancel()
	if _, err := doctor.asks.Ask(ctx, id.ID(),
		func(asked string) *doctorv1.Ask { return &doctorv1.Ask{Id: asked, PlanOnly: true} },
		func(asked string) *doctorv1.Ask { return &doctorv1.Ask{Id: asked, Ended: true} }); !errors.Is(err, server.ErrNoClient) {
		t.Fatalf("doctor ask after stop = %v, want ErrNoClient", err)
	}
}

func TestAnswerDoesNotWaitForAStreamTheServerRefused(t *testing.T) {
	doctor := &answeredDoctor{refuse: true}
	conn, id := answeredServices(doctor, &answeredStatus{})()
	// outlasted records whether the wait for the server to record the stream ran out instead of ending with the refusal. Answer waits
	// for the hook before it returns, so the record is complete once Answer returned.
	var outlasted atomic.Bool
	stop := Answer(t.Context(), conn, id, []string{server.RequestDoctor}, Answers{
		Doctor: func(context.Context, *doctorv1.Ask) *doctorv1.AnswerRequest { return nil },
		AwaitDoctor: func(ctx context.Context, window string) error {
			err := doctor.asks.Await(ctx, window)
			outlasted.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
			return err
		},
	})
	defer awaitReturn(t, stop, "stopping the answers")
	if outlasted.Load() {
		t.Fatalf("Answer waited out its %v for a stream the server refused", answersWait)
	}
	if doctor.opens.Load() == 0 {
		t.Fatal("Answer never opened the doctor stream")
	}
}
