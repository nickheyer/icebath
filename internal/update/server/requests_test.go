package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/update"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
)

// homed points the home and cache folders at a fresh folder and returns a loaded settings folder inside it, with the updater of its
// installation.
func homed(t *testing.T) (*config.Config, *update.Updater) {
	t.Helper()
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache")
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "settings"))
	t.Cleanup(func() { cfg.Close() })
	up := update.New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	return cfg, up
}

// served registers a fresh UpdateService for cfg and up on a server of its own and returns its client, as the server that takes the
// settings folder over after a restart serves it.
func served(cfg *config.Config, up *update.Updater) updatev1connect.UpdateServiceClient {
	srv := server.New(cfg)
	Register(srv, cfg, up)
	return updatev1connect.NewUpdateServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
}

// restarted opens the settings folder of cfg again with a configuration and an updater of their own, as the process that takes the
// folder over after a restart does.
func restarted(t *testing.T, cfg *config.Config) (*config.Config, *update.Updater) {
	t.Helper()
	again := config.New(cfg.Dir())
	t.Cleanup(func() { again.Close() })
	up := update.New(again, nil, nil)
	if err := again.Load(); err != nil {
		t.Fatal(err)
	}
	return again, up
}

// unfinished writes the receipt of an update named id that started and never finished, which recovering marks as interrupted.
func unfinished(t *testing.T, cfg *config.Config, id string) {
	t.Helper()
	started := time.Now()
	data, err := json.Marshal(update.Receipt{ID: id, Install: install.ID(), Started: started, Outcome: update.Going})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.Dir(), "updates", "receipts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "update-"+started.UTC().Format("20060102-150405")+"-"+id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestSettleAndCommandAnswerARepeatOnce verifies that Settle, and Command running /update settle, sent again with the same request ID get
// the first answer without recovering again, also from a fresh service over the same settings folder, as after a restart, and that a
// request with another request ID or none recovers again.
func TestSettleAndCommandAnswerARepeatOnce(t *testing.T) {
	cfg, up := homed(t)
	ctx := t.Context()
	first := served(cfg, up)
	settle := func(c updatev1connect.UpdateServiceClient, id string) []string {
		t.Helper()
		settled, err := c.Settle(ctx, &updatev1.SettleRequest{RequestId: id})
		if err != nil {
			t.Fatalf("Settle with request ID %q: %v", id, err)
		}
		return settled.GetSaid()
	}
	command := func(c updatev1connect.UpdateServiceClient, id string) string {
		t.Helper()
		answered, err := c.Command(ctx, &updatev1.CommandRequest{Line: "settle", RequestId: id})
		if err != nil {
			t.Fatalf("Command with request ID %q: %v", id, err)
		}
		return answered.GetSaid()
	}
	unfinished(t, cfg, "update-a")
	marked := settle(first, "settle-a")
	// A second unfinished update waits for the next request that recovers, so a repeat that recovered again would mark it.
	unfinished(t, cfg, "update-b")
	if again := settle(first, "settle-a"); !slices.Equal(again, marked) {
		t.Errorf("Settle sent again with the same request ID = %q, want the first answer %q", again, marked)
	}
	if after := settle(served(restarted(t, cfg)), "settle-a"); !slices.Equal(after, marked) {
		t.Errorf("Settle sent again with the same request ID after a restart = %q, want the first answer %q", after, marked)
	}
	if other := settle(first, "settle-b"); !slices.Equal(other, marked) {
		t.Errorf("Settle with another request ID = %q, want it to mark the second unfinished update as the first request did: %q", other,
			marked)
	}
	if bare := settle(first, ""); slices.Equal(bare, marked) {
		t.Errorf("Settle with no request ID = %q, want a recovery that finds nothing left to mark", bare)
	}
	unfinished(t, cfg, "update-c")
	said := command(first, "command-a")
	unfinished(t, cfg, "update-d")
	if again := command(first, "command-a"); again != said {
		t.Errorf("Command sent again with the same request ID = %q, want the first answer %q", again, said)
	}
	if after := command(served(restarted(t, cfg)), "command-a"); after != said {
		t.Errorf("Command sent again with the same request ID after a restart = %q, want the first answer %q", after, said)
	}
	if other := command(first, "command-b"); other != said {
		t.Errorf("Command with another request ID = %q, want it to mark the second unfinished update as the first did: %q", other, said)
	}
	if bare := command(first, ""); bare == said {
		t.Errorf("Command with no request ID = %q, want a recovery that finds nothing left to mark", bare)
	}
}

// TestApplyAnswersARepeatFromTheLedger verifies that an Apply stream sent with the request ID of an update a server that restarted ran
// gets the last event that update gave, without updating again, and that a stream with another request ID runs an update of its own.
func TestApplyAnswersARepeatFromTheLedger(t *testing.T) {
	cfg, up := homed(t)
	ctx := t.Context()
	c := served(cfg, up)
	last := &updatev1.ApplyResponse{Event: &updatev1.ApplyResponse_Receipt{Receipt: &updatev1.Receipt{Id: "update-a", Outcome: "success"}}}
	(&ledger{path: filepath.Join(cfg.Dir(), "updates", "requests.json")}).keep(asker(ctx)+"\x00apply-a", last)
	events := func(id string) []*updatev1.ApplyResponse {
		t.Helper()
		stream, err := c.Apply(ctx, &updatev1.ApplyRequest{RequestId: id})
		if err != nil {
			t.Fatalf("Apply with request ID %q: %v", id, err)
		}
		defer stream.Close()
		var got []*updatev1.ApplyResponse
		for {
			event, err := stream.Receive()
			if err != nil {
				return got
			}
			got = append(got, event)
		}
	}
	if got := events("apply-a"); len(got) != 1 || !proto.Equal(got[0], last) || len(up.History()) != 0 {
		t.Errorf("Apply sent again with the request ID of a finished update = %v with %d updates recorded, want its last event and none",
			got, len(up.History()))
	}
	got := events("apply-b")
	if len(got) == 0 || got[len(got)-1].GetReceipt().GetId() == "update-a" || len(up.History()) != 1 {
		t.Errorf("Apply with another request ID = %v with %d updates recorded, want an update of its own", got, len(up.History()))
	}
}

// TestAFollowerGetsEveryEventOfTheUpdate verifies that a stream following an update started for a request ID gets the events the update
// gave before it joined and those it gives after, in order, and ends as the update ended, that a dropped update leaves its request ID free
// for a new one, and that applying holds no more than appliedMost updates.
func TestAFollowerGetsEveryEventOfTheUpdate(t *testing.T) {
	var a applying
	run, first := a.hold("key-a")
	if !first {
		t.Fatal("the first request under a key was not the first")
	}
	if again, first := a.hold("key-a"); first || again != run {
		t.Fatal("a request sent again under the same key did not find the first update")
	}
	line := func(text string) *updatev1.ApplyResponse {
		return &updatev1.ApplyResponse{Event: &updatev1.ApplyResponse_Line{Line: text}}
	}
	follow := func() ([]string, error) {
		var lines []string
		err := run.follow(t.Context(), func(event *updatev1.ApplyResponse) error {
			lines = append(lines, event.GetLine())
			return nil
		})
		return lines, err
	}
	run.add(line("one"))
	type followed struct {
		lines []string
		err   error
	}
	done := make(chan followed, 1)
	go func() {
		lines, err := follow()
		done <- followed{lines, err}
	}()
	run.add(line("two"))
	refused := errors.New("refused")
	run.end(refused)
	if got := <-done; !slices.Equal(got.lines, []string{"one", "two"}) || !errors.Is(got.err, refused) {
		t.Errorf("a follower got %q and ended with %v, want one and two and the update's error", got.lines, got.err)
	}
	if lines, err := follow(); !slices.Equal(lines, []string{"one", "two"}) || !errors.Is(err, refused) {
		t.Errorf("a follower that joined after the end got %q and ended with %v, want one and two and the update's error", lines, err)
	}
	a.drop("key-a", run)
	if _, first := a.hold("key-a"); !first {
		t.Error("a request under the key of a dropped update found it still")
	}
	for i := range appliedMost {
		a.hold("key-" + strconv.Itoa(i))
	}
	if _, first := a.hold("key-a"); !first {
		t.Errorf("applying still holds the oldest of %d updates, want it forgotten", appliedMost+1)
	}
}

// TestTheLedgerAnswersARepeatAfterARestart verifies that a request sent again with the same request ID gets the first answer without the
// work running again, also from a fresh service over the same ledger file, as after a restart, that another request ID, another scope or
// none runs the work, that failed work leaves no answer behind, and that an answer given keptFor ago or longer is forgotten.
func TestTheLedgerAnswersARepeatAfterARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updates", "requests.json")
	var runs atomic.Int32
	work := func() (*wrapperspb.StringValue, error) {
		return wrapperspb.String("run " + strconv.Itoa(int(runs.Add(1)))), nil
	}
	ctx := t.Context()
	l := &ledger{path: path}
	var receipts server.Receipts[*wrapperspb.StringValue]
	if first, err := once(ctx, l, &receipts, "scope-a", "request-a", work); err != nil || first.GetValue() != "run 1" {
		t.Fatalf("first request = %v, %v, want run 1", first, err)
	}
	if again, err := once(ctx, l, &receipts, "scope-a", "request-a", work); err != nil || again.GetValue() != "run 1" || runs.Load() != 1 {
		t.Errorf("the same request sent again = %v, %v after %d runs, want run 1 after one run", again, err, runs.Load())
	}
	// A fresh service over the same file stands for the server that takes the settings folder over after a restart.
	var restarted server.Receipts[*wrapperspb.StringValue]
	if after, err := once(ctx, &ledger{path: path}, &restarted, "scope-a", "request-a", work); err != nil || after.GetValue() != "run 1" ||
		runs.Load() != 1 {
		t.Errorf("the same request sent again after a restart = %v, %v after %d runs, want run 1 after one run", after, err, runs.Load())
	}
	for i, c := range []struct{ scope, id string }{{"scope-a", "request-b"}, {"scope-b", "request-a"}, {"scope-a", ""}} {
		if other, err := once(ctx, l, &receipts, c.scope, c.id, work); err != nil || other.GetValue() != "run "+strconv.Itoa(i+2) {
			t.Errorf("request %q in scope %q = %v, %v, want run %d", c.id, c.scope, other, err, i+2)
		}
	}
	refused := errors.New("refused")
	failing := func() (*wrapperspb.StringValue, error) { return nil, refused }
	if _, err := once(ctx, l, &receipts, "scope-a", "request-c", failing); !errors.Is(err, refused) {
		t.Fatalf("a failing request = %v, want its own error", err)
	}
	fresh := &ledger{path: path}
	if retried, err := once(ctx, fresh, &restarted, "scope-a", "request-c", work); err != nil || retried.GetValue() != "run 5" {
		t.Errorf("a request repeating a failed one after a restart = %v, %v, want run 5", retried, err)
	}
	data, err := proto.Marshal(wrapperspb.String("run 0"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.UpdateJSON(path, 0o600, func(held *map[string]entry) error {
		if *held == nil {
			*held = map[string]entry{}
		}
		(*held)["scope-a\x00request-old"] = entry{Answer: data, At: time.Now().Add(-keptFor - time.Minute)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if aged, err := once(ctx, fresh, &restarted, "scope-a", "request-old", work); err != nil || aged.GetValue() != "run 6" {
		t.Errorf("a request whose answer was given longer than keptFor ago = %v, %v, want run 6", aged, err)
	}
}

// TestTheLedgerHoldsTheNewestAnswers verifies that a ledger that would hold more than keptMost answers drops the oldest one.
func TestTheLedgerHoldsTheNewestAnswers(t *testing.T) {
	l := &ledger{path: filepath.Join(t.TempDir(), "updates", "requests.json")}
	given := time.Now().Add(-time.Hour)
	if err := fsx.UpdateJSON(l.path, 0o600, func(held *map[string]entry) error {
		*held = map[string]entry{}
		for i := range keptMost {
			data, err := proto.Marshal(wrapperspb.String(strconv.Itoa(i)))
			if err != nil {
				return err
			}
			(*held)["scope-a\x00request-"+strconv.Itoa(i)] = entry{Answer: data, At: given.Add(time.Duration(i) * time.Second)}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	l.keep("scope-a\x00request-new", wrapperspb.String("new"))
	if _, ok := kept[*wrapperspb.StringValue](l, "scope-a\x00request-0"); ok {
		t.Error("the oldest answer is still held past keptMost answers")
	}
	for _, key := range []string{"scope-a\x00request-1", "scope-a\x00request-new"} {
		if _, ok := kept[*wrapperspb.StringValue](l, key); !ok {
			t.Errorf("the answer under %q is gone, want only the oldest dropped", key)
		}
	}
}
