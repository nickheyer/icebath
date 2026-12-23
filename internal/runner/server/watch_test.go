package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	runnerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
)

// offering provides the given delivery targets and no run sources.
type offering []runner.Target

func (offering) Sources() []runner.Source { return nil }

func (o offering) Targets(*config.Config) []runner.Target { return o }

// places offers a chat target with one listed chat and a room target that needs a room id.
var places = offering{
	{Kind: "telegram", Title: "Telegram", Places: func(context.Context, *config.Config) []runner.Place {
		return []runner.Place{{Rest: "100", Title: "Team"}}
	}},
	{Kind: "room", Title: "Room", Rest: "room id"},
}

// composed builds an unstarted runner and its RunnerService on a fresh settings folder with the default profile active, and returns
// an in-process client of the service.
func composed(t *testing.T, registrants ...runner.Registrant) (*config.Config, *runner.Runner, runnerv1connect.RunnerServiceClient) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
	for _, registrant := range registrants {
		rn.Register(registrant)
	}
	Register(srv, cfg, rn)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir(profile.Default), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rn.Close() })
	return cfg, rn, runnerv1connect.NewRunnerServiceClient(client.InProcess(srv.Services, client.NewIdentity(profile.Default)))
}

// ended writes the record of a finished run to the profile's runs folder, as the icebath process that ran it does.
func ended(t *testing.T, cfg *config.Config, record runner.Record) {
	t.Helper()
	record.Profile = profile.Default
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.Write(filepath.Join(cfg.ProfileDir(profile.Default), "runs", record.ID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// restOf returns what a client completing an address of kind starts from, by the rule CheckResponse.addresses documents: the rest of
// the only address, when the list holds exactly one address of that kind.
func restOf(addresses []*runnerv1.Address, kind string) string {
	if len(addresses) != 1 || addresses[0].GetKind() != kind {
		return ""
	}
	return addresses[0].GetRest()
}

// TestCheckMarksAndCompletesOnlyOneHeldAddress verifies that Check marks a held list of several addresses as nothing to select
// rather than as the target its first address belongs to, and that its parsed addresses let a client complete an address only from a
// single held address of the same target.
func TestCheckMarksAndCompletesOnlyOneHeldAddress(t *testing.T) {
	_, _, rpc := composed(t, places)
	for held, want := range map[string]string{
		"":                       "",
		runner.Local:             runner.Local,
		"telegram":               "telegram",
		"telegram:100":           "telegram:100",
		"telegram:200":           "",
		"room:5":                 "room:",
		"room:5,telegram:100":    "",
		"telegram:100, room:5":   "",
		"file:~/digest.md":       "",
		" room:5 , ":             "room:",
		"session:abc,room:5":     "",
		"room:5,room:6,session:": "",
	} {
		answer, err := rpc.Check(t.Context(), &runnerv1.CheckRequest{Addresses: held})
		if err != nil {
			t.Fatalf("Check(%q): %v", held, err)
		}
		if got := answer.GetMarks(); got != want {
			t.Errorf("Check(%q).marks = %q, want %q", held, got, want)
		}
	}
	for held, want := range map[string]string{
		"":                   "",
		"room:5":             "5",
		"ROOM:5":             "5",
		"room:5,room:6":      "",
		"telegram:100":       "",
		"room":               "",
		"session:abc,room:5": "",
		"room:5:thread":      "5:thread",
	} {
		answer, err := rpc.Check(t.Context(), &runnerv1.CheckRequest{Addresses: held})
		if err != nil {
			t.Fatalf("Check(%q): %v", held, err)
		}
		if got := restOf(answer.GetAddresses(), "room"); got != want {
			t.Errorf("rest of %q = %q, want %q", held, got, want)
		}
	}
}

// TestCheckLabelsAndValidatesEachAddress verifies that Check labels each address for a person, strips what a label must not carry, and
// says which address of a list is wrong.
func TestCheckLabelsAndValidatesEachAddress(t *testing.T) {
	_, _, rpc := composed(t, places)
	answer, err := rpc.Check(t.Context(), &runnerv1.CheckRequest{
		Addresses: "local, origin,telegram,room:Plan\x1b[31m the\rrelease,room,mail:x"})
	if err != nil {
		t.Fatal(err)
	}
	type seen struct{ address, kind, rest, shown string }
	var got []seen
	var problems []string
	for _, address := range answer.GetAddresses() {
		got = append(got, seen{address.GetAddress(), address.GetKind(), address.GetRest(), address.GetShown()})
		if address.GetProblem() != "" {
			problems = append(problems, address.GetAddress())
		}
	}
	want := []seen{
		{runner.Local, runner.Local, "", "Nowhere"},
		{runner.FromOrigin, runner.FromOrigin, "", "Origin"},
		{"telegram", "telegram", "", "Telegram"},
		{"room:Plan\x1b[31m the\rrelease", "room", "Plan\x1b[31m the\rrelease", "Room Plan the release"},
		{"room", "room", "", "Room"},
		{"mail:x", "mail", "x", "mail:x"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Check addresses = %+v, want %+v", got, want)
	}
	if !slices.Equal(problems, []string{"room", "mail:x"}) {
		t.Errorf("addresses with a problem = %v, want [room mail:x]", problems)
	}
	if answer.GetProblem() == "" {
		t.Error("Check said nothing is wrong with a list holding two invalid addresses")
	}
}

// TestRunsSayWhatResendAndDropAccept verifies that List labels a run's delivery targets and says of each delivery whether Resend and
// Drop accept it.
func TestRunsSayWhatResendAndDropAccept(t *testing.T) {
	cfg, _, rpc := composed(t, places)
	at := time.Now().Add(-time.Minute)
	ended(t, cfg, runner.Record{ID: "r1", Source: "test", Title: "Digest", State: runner.Done, Deliver: "room:5,local,telegram",
		Started: at.Add(-time.Minute), Ended: at, Sent: []runner.Sending{
			{ID: "s1", Address: "room:5", State: runner.DeliveryFailed, Tries: 3, Err: "No such room."},
			{ID: "s2", Address: "room:6", State: runner.DeliveryUnknown, Unknown: true},
			{ID: "s3", Address: "room:7", State: runner.DeliveryWaiting, Next: at.Add(time.Hour)},
			{ID: "s4", Address: "room:8", State: runner.DeliverySending, Next: at},
			{ID: "s5", Address: "telegram", State: runner.DeliveryDelivered, Delivered: true},
			{ID: "s6", Address: "room:9"},
		}})
	answer, err := rpc.List(t.Context(), &runnerv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(answer.GetRecent()) != 1 {
		t.Fatalf("List recent = %v, want the one run", answer.GetRecent())
	}
	run := answer.GetRecent()[0]
	if got := run.GetDeliverShown(); got != "Room 5, Nowhere, Telegram" {
		t.Errorf("deliver_shown = %q, want %q", got, "Room 5, Nowhere, Telegram")
	}
	type flags struct {
		resend, drop bool
		shown        string
	}
	want := map[string]flags{"s1": {true, false, "Room 5"}, "s2": {true, false, "Room 6"}, "s3": {false, true, "Room 7"},
		"s4": {false, false, "Room 8"}, "s5": {false, false, "Telegram"}, "s6": {false, false, "Room 9"}}
	for _, sent := range run.GetSent() {
		if got := (flags{sent.GetResendable(), sent.GetDroppable(), sent.GetShown()}); got != want[sent.GetId()] {
			t.Errorf("delivery %s = %+v, want %+v", sent.GetId(), got, want[sent.GetId()])
		}
	}
}

// TestWatchSendsRunsOnceEachTimeTheyChange verifies that Watch sends the runs at once and again after each change another process
// makes, and sends nothing for a change that leaves them as they were.
func TestWatchSendsRunsOnceEachTimeTheyChange(t *testing.T) {
	cfg, _, rpc := composed(t, places)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := rpc.Watch(ctx, &runnerv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	ids := func(answer *runnerv1.ListResponse) []string {
		var out []string
		for _, run := range answer.GetRecent() {
			out = append(out, run.GetId())
		}
		return out
	}
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(first.GetLive())+len(first.GetRecent()) != 0 {
		t.Fatalf("first Watch answer = %v, want no runs", first)
	}
	at := time.Now().Add(-time.Hour)
	ended(t, cfg, runner.Record{ID: "r1", Source: "test", Title: "Digest", State: runner.Done, Deliver: "room:5",
		Started: at.Add(-time.Minute), Ended: at})
	second, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(second); !slices.Equal(got, []string{"r1"}) || second.GetRecent()[0].GetDeliverShown() != "Room 5" {
		t.Fatalf("second Watch answer = %v, want run r1 delivering to Room 5", second)
	}
	// A change in the runs folder that leaves the runs as they were sends nothing, so the next answer is the next change.
	if err := fsx.Write(filepath.Join(cfg.ProfileDir(profile.Default), "runs", "note.txt"), []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	ended(t, cfg, runner.Record{ID: "r2", Source: "test", Title: "Report", State: runner.Failed, Deliver: runner.Local,
		Started: at, Ended: at.Add(time.Minute), Reply: runner.Reply{Failure: "The model refused."}})
	third, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(third); !slices.Equal(got, []string{"r2", "r1"}) {
		t.Fatalf("third Watch answer lists %v, want [r2 r1] (an unchanged answer was sent again)", got)
	}
}

// TestAttemptsSaysHowManyMatchAcrossPages verifies that Attempts answers one page and the number of attempts matching across every
// page.
func TestAttemptsSaysHowManyMatchAcrossPages(t *testing.T) {
	sent := offering{{Kind: "inbox", Title: "Inbox",
		Deliver: func(context.Context, *config.Config, string, runner.Delivery) error { return nil }}}
	cfg, rn, rpc := composed(t, sent)
	for range 3 {
		rn.Deliver(nil, cfg.In(profile.Default), "inbox", runner.Delivery{Title: "Digest", Text: "The news.", Source: "test"}, nil)
	}
	answer, err := rpc.Attempts(t.Context(), &runnerv1.AttemptsRequest{Kind: runner.KindDelivery, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(answer.GetAttempts()) != 1 || answer.GetTotal() != 3 {
		t.Fatalf("Attempts = %d attempts of %d, want 1 of 3", len(answer.GetAttempts()), answer.GetTotal())
	}
}

// TestWatchServicesSendsEachChangeOfAService verifies that WatchServices sends the services at once, again as a service stops, and never
// the same answer twice in a row.
func TestWatchServicesSendsEachChangeOfAService(t *testing.T) {
	_, rn, rpc := composed(t, &testStarter{name: "sched"})
	rn.Start(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, met, err := rn.Await(ctx, []string{"sched"}, runner.UntilUp, false, 0); err != nil || !met {
		t.Fatalf("sched did not start: met=%t err=%v", met, err)
	}
	stream, err := rpc.WatchServices(ctx, &runnerv1.ServicesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	sched := func(answer *runnerv1.ServicesResponse) *runnerv1.Service {
		for _, each := range answer.GetServices() {
			if each.GetName() == "sched" {
				return each
			}
		}
		t.Fatalf("WatchServices answer %v has no sched service", answer)
		return nil
	}
	last, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if !sched(last).GetUp() {
		t.Fatalf("first WatchServices answer = %v, want sched up", last)
	}
	if _, err := rn.Control("sched", runner.VerbDown, 0); err != nil {
		t.Fatal(err)
	}
	for sched(last).GetUp() {
		next, err := stream.Receive()
		if err != nil {
			t.Fatalf("WatchServices ended before sched stopped: %v", err)
		}
		if proto.Equal(next, last) {
			t.Fatalf("WatchServices sent the same answer twice: %v", next)
		}
		last = next
	}
}
