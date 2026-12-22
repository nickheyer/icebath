package server

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// TestReceiptsAnswerARepeatOnce verifies that a request sent again with the same request ID gets the first answer, a copy of it, without
// the work running again, that another scope, another ID or no ID runs the work, that a failed request leaves no receipt, and that a
// request ID longer than RequestIDMost is refused.
func TestReceiptsAnswerARepeatOnce(t *testing.T) {
	var made Receipts[*wrapperspb.StringValue]
	var runs atomic.Int32
	work := func() (*wrapperspb.StringValue, error) {
		return wrapperspb.String("made " + strconv.Itoa(int(runs.Add(1)))), nil
	}
	ctx := t.Context()
	first, err := made.Once(ctx, "default", "request-a", work)
	if err != nil || first.GetValue() != "made 1" {
		t.Fatalf("first request = %v, %v, want made 1", first, err)
	}
	first.Value = "changed by the caller"
	again, err := made.Once(ctx, "default", "request-a", work)
	if err != nil || again.GetValue() != "made 1" || runs.Load() != 1 {
		t.Fatalf("repeated request = %v, %v after %d runs, want made 1 after one run", again, err, runs.Load())
	}
	if other, _ := made.Once(ctx, "work", "request-a", work); other.GetValue() != "made 2" {
		t.Errorf("the same ID in another scope = %v, want made 2", other)
	}
	if other, _ := made.Once(ctx, "default", "request-b", work); other.GetValue() != "made 3" {
		t.Errorf("another ID = %v, want made 3", other)
	}
	for want := 4; want <= 5; want++ {
		if bare, _ := made.Once(ctx, "default", "", work); bare.GetValue() != "made "+strconv.Itoa(want) {
			t.Errorf("a request with no ID = %v, want made %d", bare, want)
		}
	}
	refused := errors.New("refused")
	if _, err := made.Once(ctx, "default", "request-c", func() (*wrapperspb.StringValue, error) { return nil, refused }); !errors.Is(err, refused) {
		t.Fatalf("a failing request = %v, want its own error", err)
	}
	if retried, err := made.Once(ctx, "default", "request-c", work); err != nil || retried.GetValue() != "made 6" {
		t.Errorf("a request repeating a failed one = %v, %v, want made 6", retried, err)
	}
	long := strings.Repeat("x", RequestIDMost+1)
	if _, err := made.Once(ctx, "default", long, work); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a request ID of %d bytes = %v, want InvalidArgument", len(long), err)
	}
	if runs.Load() != 6 {
		t.Errorf("the work ran %d times, want 6", runs.Load())
	}
}

// TestReceiptsWaitForTheFirstRequest verifies that a repeat arriving while the first request with its ID still runs waits for it and
// gets its answer, that a repeat whose caller stops waiting is cancelled, and that a repeat of a first request that fails does the work.
func TestReceiptsWaitForTheFirstRequest(t *testing.T) {
	var made Receipts[*wrapperspb.StringValue]
	var runs atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	slow := func() (*wrapperspb.StringValue, error) {
		runs.Add(1)
		close(started)
		<-release
		return wrapperspb.String("slow"), nil
	}
	ctx := t.Context()
	done := make(chan *wrapperspb.StringValue, 1)
	go func() {
		answer, _ := made.Once(ctx, "default", "request-a", slow)
		done <- answer
	}()
	<-started
	waited, stop := context.WithCancel(ctx)
	stop()
	if _, err := made.Once(waited, "default", "request-a", slow); connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("a repeat whose caller stopped waiting = %v, want Canceled", err)
	}
	repeated := make(chan *wrapperspb.StringValue, 1)
	go func() {
		answer, _ := made.Once(ctx, "default", "request-a", slow)
		repeated <- answer
	}()
	close(release)
	for _, got := range []chan *wrapperspb.StringValue{done, repeated} {
		select {
		case answer := <-got:
			if answer.GetValue() != "slow" {
				t.Errorf("answer = %v, want slow", answer)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a request under the receipt never answered")
		}
	}
	if runs.Load() != 1 {
		t.Errorf("the work ran %d times, want once", runs.Load())
	}

	failing, letFail := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = made.Once(ctx, "default", "request-b", func() (*wrapperspb.StringValue, error) {
			close(failing)
			<-letFail
			return nil, errors.New("refused")
		})
	}()
	<-failing
	after := make(chan *wrapperspb.StringValue, 1)
	go func() {
		answer, _ := made.Once(ctx, "default", "request-b", func() (*wrapperspb.StringValue, error) { return wrapperspb.String("again"), nil })
		after <- answer
	}()
	close(letFail)
	select {
	case answer := <-after:
		if answer.GetValue() != "again" {
			t.Errorf("a repeat of a failed request = %v, want again", answer)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a repeat of a failed request never answered")
	}
}

// TestReceiptsForgetTheOldest verifies that a Receipts keeps the answers of the latest ReceiptsKept request IDs and runs the work again
// for an ID older than those.
func TestReceiptsForgetTheOldest(t *testing.T) {
	var made Receipts[*wrapperspb.StringValue]
	var runs atomic.Int32
	work := func() (*wrapperspb.StringValue, error) {
		return wrapperspb.String(strconv.Itoa(int(runs.Add(1)))), nil
	}
	ctx := t.Context()
	for i := range ReceiptsKept + 1 {
		if _, err := made.Once(ctx, "default", "request-"+strconv.Itoa(i), work); err != nil {
			t.Fatal(err)
		}
	}
	if kept, _ := made.Once(ctx, "default", "request-"+strconv.Itoa(ReceiptsKept), work); kept.GetValue() != strconv.Itoa(ReceiptsKept+1) {
		t.Errorf("the newest ID = %v, want its first answer %d", kept, ReceiptsKept+1)
	}
	if forgotten, _ := made.Once(ctx, "default", "request-0", work); forgotten.GetValue() != strconv.Itoa(ReceiptsKept+2) {
		t.Errorf("the oldest ID = %v, want the work run again as %d", forgotten, ReceiptsKept+2)
	}
}
