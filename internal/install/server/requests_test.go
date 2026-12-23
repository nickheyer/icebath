package server

import (
	"errors"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TestTheLedgerAnswersARepeatAfterARestart verifies that a request sent again with the same request ID gets the first answer without the
// work running again, also from a fresh service over the same ledger file, as after the restart Remove or Restart causes, that another
// request ID, another scope or none runs the work, that failed work leaves no answer behind, and that an answer given keptFor ago or longer
// is forgotten.
func TestTheLedgerAnswersARepeatAfterARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service", "requests.json")
	var runs atomic.Int32
	work := func() (*wrapperspb.StringValue, error) {
		return wrapperspb.String("run " + strconv.Itoa(int(runs.Add(1)))), nil
	}
	ctx := t.Context()
	l := &ledger{path: path}
	var receipts server.Receipts[*wrapperspb.StringValue]
	if first, err := once(ctx, l, &receipts, "folder-a", "request-a", work); err != nil || first.GetValue() != "run 1" {
		t.Fatalf("first request = %v, %v, want run 1", first, err)
	}
	if again, err := once(ctx, l, &receipts, "folder-a", "request-a", work); err != nil || again.GetValue() != "run 1" || runs.Load() != 1 {
		t.Errorf("the same request sent again = %v, %v after %d runs, want run 1 after one run", again, err, runs.Load())
	}
	// A fresh service over the same file stands for the server that takes the settings folder over after a restart.
	var restarted server.Receipts[*wrapperspb.StringValue]
	if after, err := once(ctx, &ledger{path: path}, &restarted, "folder-a", "request-a", work); err != nil || after.GetValue() != "run 1" ||
		runs.Load() != 1 {
		t.Errorf("the same request sent again after a restart = %v, %v after %d runs, want run 1 after one run", after, err, runs.Load())
	}
	for i, c := range []struct{ scope, id string }{{"folder-a", "request-b"}, {"folder-b", "request-a"}, {"folder-a", ""}} {
		if other, err := once(ctx, l, &receipts, c.scope, c.id, work); err != nil || other.GetValue() != "run "+strconv.Itoa(i+2) {
			t.Errorf("request %q in scope %q = %v, %v, want run %d", c.id, c.scope, other, err, i+2)
		}
	}
	refused := errors.New("refused")
	failing := func() (*wrapperspb.StringValue, error) { return nil, refused }
	if _, err := once(ctx, l, &receipts, "folder-a", "request-c", failing); !errors.Is(err, refused) {
		t.Fatalf("a failing request = %v, want its own error", err)
	}
	fresh := &ledger{path: path}
	if retried, err := once(ctx, fresh, &restarted, "folder-a", "request-c", work); err != nil || retried.GetValue() != "run 5" {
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
		(*held)["folder-a\x00request-old"] = entry{Answer: data, At: time.Now().Add(-keptFor - time.Minute)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if aged, err := once(ctx, fresh, &restarted, "folder-a", "request-old", work); err != nil || aged.GetValue() != "run 6" {
		t.Errorf("a request whose answer was given longer than keptFor ago = %v, %v, want run 6", aged, err)
	}
}

// TestTheLedgerHoldsTheNewestAnswers verifies that a ledger that would hold more than keptMost answers drops the oldest one.
func TestTheLedgerHoldsTheNewestAnswers(t *testing.T) {
	l := &ledger{path: filepath.Join(t.TempDir(), "service", "requests.json")}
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
