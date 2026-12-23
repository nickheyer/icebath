package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	runnerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// TestAResendSentAgainQueuesTheDeliveryOnce verifies that a resend sent again with the request ID of an earlier one gets that one's
// answer and leaves a delivery that failed again failed, while another request ID and no request ID each queue it again.
func TestAResendSentAgainQueuesTheDeliveryOnce(t *testing.T) {
	cfg, _, rpc := composed(t)
	ctx := t.Context()
	// A resend of a delivery the ledger does not hold is refused, and it leaves the ledger made for the rows below.
	if _, err := rpc.Resend(ctx, &runnerv1.ResendRequest{Id: "missing"}); err == nil {
		t.Fatal("a resend of a delivery the ledger does not hold was accepted")
	}
	uri, err := sqlitex.URI(filepath.Join(cfg.ProfileDir(profile.Default), "runs", "executions.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	const at = "2026-12-08T00:00:00.000000000Z"
	if _, err := db.Exec(`INSERT INTO deliveries (id, address, payload, state, created_at, updated_at)
		VALUES ('d-1', 'room:5', '{}', ?, ?, ?)`, runner.DeliveryFailed, at, at); err != nil {
		t.Fatal(err)
	}
	failed := func() {
		t.Helper()
		if _, err := db.Exec(`UPDATE deliveries SET state = ? WHERE id = 'd-1'`, runner.DeliveryFailed); err != nil {
			t.Fatal(err)
		}
	}
	state := func() string {
		t.Helper()
		var got string
		if err := db.QueryRow(`SELECT state FROM deliveries WHERE id = 'd-1'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	resend := func(request string) string {
		t.Helper()
		answer, err := rpc.Resend(ctx, &runnerv1.ResendRequest{Id: "d-1", RequestId: request})
		if err != nil {
			t.Fatalf("Resend with request ID %q: %v", request, err)
		}
		return answer.GetDone()
	}
	first := resend("again-1")
	if got := state(); got != runner.DeliveryWaiting {
		t.Fatalf("a resent delivery is %s, want %s", got, runner.DeliveryWaiting)
	}
	failed()
	if again := resend("again-1"); again != first || state() != runner.DeliveryFailed {
		t.Fatalf("a resend sent again answered %q and left the delivery %s, want %q and still %s", again, state(), first,
			runner.DeliveryFailed)
	}
	for _, request := range []string{"again-2", ""} {
		resend(request)
		if got := state(); got != runner.DeliveryWaiting {
			t.Fatalf("a resend with request ID %q left the delivery %s, want %s", request, got, runner.DeliveryWaiting)
		}
		failed()
	}
}

// TestAControlSentAgainRestartsTheServiceOnce verifies that a restart sent again with the request ID of an earlier one gets that one's
// answer without restarting the service a second time, while another request ID and no request ID each restart it.
func TestAControlSentAgainRestartsTheServiceOnce(t *testing.T) {
	var starts atomic.Int32
	_, rn, rpc := composed(t, &testStarter{name: "pinger", plan: func(ctx context.Context) error {
		starts.Add(1)
		<-ctx.Done()
		return nil
	}})
	rn.Start(t.Context())
	waitUntil(t, 5*time.Second, func() bool { return starts.Load() == 1 }, "the service to start")
	restart := func(request string) string {
		t.Helper()
		answer, err := rpc.Control(t.Context(), &runnerv1.ControlRequest{Name: "pinger", Verb: runner.VerbRestart, RequestId: request})
		if err != nil {
			t.Fatalf("Control restart with request ID %q: %v", request, err)
		}
		return answer.GetDone()
	}
	first := restart("bounce-1")
	waitUntil(t, 5*time.Second, func() bool { return starts.Load() == 2 }, "the restarted service to start again")
	if again := restart("bounce-1"); again != first {
		t.Fatalf("a restart sent again answered %q, want %q", again, first)
	}
	time.Sleep(300 * time.Millisecond)
	if got := starts.Load(); got != 2 {
		t.Fatalf("the service started %d times after a restart sent again, want 2", got)
	}
	restart("bounce-2")
	waitUntil(t, 5*time.Second, func() bool { return starts.Load() == 3 }, "a restart with another request ID")
	restart("")
	waitUntil(t, 5*time.Second, func() bool { return starts.Load() == 4 }, "a restart with no request ID")
}

// ledger opens the default profile's execution ledger, which a resend of a delivery it does not hold makes first.
func ledger(t *testing.T, cfg *config.Config, rpc runnerv1connect.RunnerServiceClient) *sql.DB {
	t.Helper()
	if _, err := rpc.Resend(t.Context(), &runnerv1.ResendRequest{Id: "missing"}); err == nil {
		t.Fatal("a resend of a delivery the ledger does not hold was accepted")
	}
	uri, err := sqlitex.URI(filepath.Join(cfg.ProfileDir(profile.Default), "runs", "executions.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestADropSentAgainDropsTheDeliveryOnce verifies that a drop sent again with the request ID of an earlier one gets that one's answer
// and leaves a delivery that waits again waiting, while another request ID and no request ID each drop it again.
func TestADropSentAgainDropsTheDeliveryOnce(t *testing.T) {
	cfg, _, rpc := composed(t)
	db := ledger(t, cfg, rpc)
	const at = "2026-12-08T00:00:00.000000000Z"
	if _, err := db.Exec(`INSERT INTO deliveries (id, address, payload, state, created_at, updated_at)
		VALUES ('d-2', 'room:5', '{}', ?, ?, ?)`, runner.DeliveryWaiting, at, at); err != nil {
		t.Fatal(err)
	}
	waiting := func() {
		t.Helper()
		if _, err := db.Exec(`UPDATE deliveries SET state = ? WHERE id = 'd-2'`, runner.DeliveryWaiting); err != nil {
			t.Fatal(err)
		}
	}
	state := func() string {
		t.Helper()
		var got string
		if err := db.QueryRow(`SELECT state FROM deliveries WHERE id = 'd-2'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	drop := func(request string) *runnerv1.DropResponse {
		t.Helper()
		answer, err := rpc.Drop(t.Context(), &runnerv1.DropRequest{Id: "d-2", RequestId: request})
		if err != nil {
			t.Fatalf("Drop with request ID %q: %v", request, err)
		}
		return answer
	}
	first := drop("drop-1")
	if got := state(); got != runner.DeliveryFailed {
		t.Fatalf("a dropped delivery is %s, want %s", got, runner.DeliveryFailed)
	}
	waiting()
	if again := drop("drop-1"); !proto.Equal(again, first) || state() != runner.DeliveryWaiting {
		t.Fatalf("a drop sent again answered %v and left the delivery %s, want %v and still %s", again, state(), first,
			runner.DeliveryWaiting)
	}
	for _, request := range []string{"drop-2", ""} {
		drop(request)
		if got := state(); got != runner.DeliveryFailed {
			t.Fatalf("a drop with request ID %q left the delivery %s, want %s", request, got, runner.DeliveryFailed)
		}
		waiting()
	}
}

// TestAReviveSentAgainRevivesTheDestinationOnce verifies that a revive sent again with the request ID of an earlier one gets that one's
// answer and leaves a destination marked gone again marked, while another request ID and no request ID each revive it again.
func TestAReviveSentAgainRevivesTheDestinationOnce(t *testing.T) {
	cfg, rn, rpc := composed(t)
	registry := filepath.Join(cfg.ProfileDir(profile.Default), "runs", "dead_targets.json")
	// gone marks room 5 gone for good, as a delivery the room refused does.
	gone := func() {
		t.Helper()
		data, err := json.Marshal(map[string]runner.DeadTarget{"room:5": {Key: "room:5", Kind: "room", Chat: "5", Address: "room:5",
			Why: "The room was deleted.", Marked: time.Now()}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(registry), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(registry, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	marked := func() bool { return len(rn.DeadTargets(cfg)) == 1 }
	revive := func(request string) *runnerv1.ReviveResponse {
		t.Helper()
		answer, err := rpc.Revive(t.Context(), &runnerv1.ReviveRequest{Target: "room:5", RequestId: request})
		if err != nil {
			t.Fatalf("Revive with request ID %q: %v", request, err)
		}
		return answer
	}
	gone()
	first := revive("revive-1")
	if marked() {
		t.Fatal("a revived destination is still marked gone")
	}
	gone()
	if again := revive("revive-1"); !proto.Equal(again, first) || !marked() {
		t.Fatalf("a revive sent again answered %v with the destination marked %v, want %v and still marked", again, marked(), first)
	}
	for _, request := range []string{"revive-2", ""} {
		revive(request)
		if marked() {
			t.Fatalf("a revive with request ID %q left the destination marked gone", request)
		}
		gone()
	}
}

// TestACancelSentAgainGetsTheFirstAnswer verifies that a cancel sent again with the request ID of an earlier one gets that one's answer
// after the run it stopped was booked, while another request ID and no request ID run again and find no run to stop.
func TestACancelSentAgainGetsTheFirstAnswer(t *testing.T) {
	cfg, _, rpc := composed(t)
	// A run whose icebath process exited is listed from its live record until the keeper books it.
	live := filepath.Join(cfg.ProfileDir(profile.Default), "runs", "live", "run-left.json")
	data, err := json.Marshal(runner.Record{ID: "run-left", Source: "test", Profile: profile.Default, Started: time.Now(),
		PID: os.Getpid() + 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(live), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cancel := func(request string) (*runnerv1.CancelResponse, error) {
		return rpc.Cancel(t.Context(), &runnerv1.CancelRequest{Id: "run-left", Reason: "Not needed.", RequestId: request})
	}
	first, err := cancel("cancel-1")
	if err != nil {
		t.Fatalf("cancelling the run left behind: %v", err)
	}
	// The keeper books the stop, and the live record goes.
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if again, err := cancel("cancel-1"); err != nil || !proto.Equal(again, first) {
		t.Fatalf("a cancel sent again answered %v, %v, want the first answer %v", again, err, first)
	}
	for _, request := range []string{"cancel-2", ""} {
		if _, err := cancel(request); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("a cancel with request ID %q of a booked run = %v, want NotFound", request, err)
		}
	}
}
