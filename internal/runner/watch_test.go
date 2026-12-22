package runner

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// TestAttemptsTotalCountsEveryPage verifies that AttemptsTotal counts the attempts matching a query's filters across every page,
// ignoring its Before, Limit and Offset.
func TestAttemptsTotalCountsEveryPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refused := &place{fail: func(int) error { return Permanent(errors.New("No such chat.")) }}
		rn, cfg := runnerOn(t, settingsOf(t), places{flaky: &place{}, refusing: refused})
		rn.Start(t.Context())
		for range 3 {
			rn.Deliver(nil, cfg, "flaky:home", Delivery{Title: "Digest", Text: "The news.", Source: "test"}, nil)
		}
		rn.Deliver(nil, cfg, "refusing:nowhere", Delivery{Title: "Digest", Text: "The news.", Source: "test"}, nil)
		synctest.Wait()
		page, err := rn.Attempts(cfg, Query{Kind: KindDelivery, Limit: 2, Offset: 1})
		if err != nil || len(page) != 2 {
			t.Fatalf("Attempts page = %d attempts, %v, want 2", len(page), err)
		}
		for _, each := range []struct {
			query Query
			want  int
		}{
			{Query{Kind: KindDelivery, Limit: 2, Offset: 1}, 4},
			{Query{Kind: KindDelivery, Status: AttemptFailed}, 1},
			{Query{Kind: KindDelivery, Status: AttemptCompleted, Before: time.Now().Add(-time.Hour)}, 3},
			{Query{Kind: KindRun}, 0},
		} {
			got, err := rn.AttemptsTotal(cfg, each.query)
			if err != nil || got != each.want {
				t.Errorf("AttemptsTotal(%+v) = %d, %v, want %d", each.query, got, err, each.want)
			}
		}
		if err := rn.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
	})
}

// TestSentStatesSayWhatResendAndDropAccept verifies that a settled delivery carries its delivery queue state, that Resendable and
// Droppable agree with what Resend and Drop accept, and that the ledger write wakes the runs followers of this process.
func TestSentStatesSayWhatResendAndDropAccept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refused := &place{fail: func(int) error { return Permanent(errors.New("No such chat.")) }}
		rn, cfg := runnerOn(t, settingsOf(t), places{flaky: &place{}, refusing: refused})
		rn.Start(t.Context())
		moved := rn.moves.next()
		var sent []Sending
		rn.Send(nil, cfg, "flaky:home,refusing:nowhere", Delivery{Title: "Digest", Text: "The news.", Source: "test"},
			func(settled []Sending) { sent = settled })
		synctest.Wait()
		select {
		case <-moved:
		default:
			t.Error("queueing and sending deliveries did not wake the runs followers")
		}
		if len(sent) != 2 {
			t.Fatalf("Send settled %d deliveries, want 2", len(sent))
		}
		delivered, failed := sent[0], sent[1]
		if delivered.State != DeliveryDelivered || delivered.Resendable() || delivered.Droppable() {
			t.Errorf("delivered = %+v (resendable %t, droppable %t), want state delivered and neither", delivered, delivered.Resendable(),
				delivered.Droppable())
		}
		if failed.State != DeliveryFailed || !failed.Resendable() || failed.Droppable() {
			t.Errorf("failed = %+v (resendable %t, droppable %t), want state failed and resendable only", failed, failed.Resendable(),
				failed.Droppable())
		}
		if _, err := rn.Drop(cfg, failed.ID); err == nil {
			t.Error("Drop accepted a failed delivery, which Droppable refuses")
		}
		if _, err := rn.Resend(cfg, delivered.ID); err == nil {
			t.Error("Resend accepted a delivered delivery, which Resendable refuses")
		}
		if _, err := rn.Resend(cfg, failed.ID); err != nil {
			t.Errorf("Resend refused a failed delivery, which Resendable accepts: %v", err)
		}
		synctest.Wait()
		for _, each := range []struct {
			sending           Sending
			resend, droppable bool
		}{
			{Sending{ID: "s1", State: DeliveryFailed}, true, false},
			{Sending{ID: "s2", State: DeliveryUnknown, Unknown: true}, true, false},
			{Sending{ID: "s3", State: DeliveryWaiting, Next: time.Now()}, false, true},
			{Sending{ID: "s4", State: DeliverySending, Next: time.Now()}, false, false},
			{Sending{ID: "s5", State: DeliveryDelivered, Delivered: true}, false, false},
			{Sending{ID: "s6"}, false, false},
			{Sending{State: DeliveryFailed}, false, false},
		} {
			if each.sending.Resendable() != each.resend || each.sending.Droppable() != each.droppable {
				t.Errorf("%+v: resendable %t, droppable %t, want %t and %t", each.sending, each.sending.Resendable(),
					each.sending.Droppable(), each.resend, each.droppable)
			}
		}
		if err := rn.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
	})
}
