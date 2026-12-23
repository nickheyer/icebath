package server

import (
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/update"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
)

// TestAnUpdateFromAClientIsRecordedAsTheClients verifies that an UpdateService call that names no trigger is recorded as a client's,
// that a trigger the caller names is kept, and that the receipt says who started the update.
func TestAnUpdateFromAClientIsRecordedAsTheClients(t *testing.T) {
	ctx := t.Context()
	for _, o := range []*updatev1.Options{nil, {}, {Yes: true}} {
		if got := options(ctx, o, byClient).By; got != "client" {
			t.Errorf("options(%v).By = %q, want client", o, got)
		}
	}
	if got := options(ctx, &updatev1.Options{By: "chat"}, byClient).By; got != "chat" {
		t.Errorf("options with By chat = %q, want chat", got)
	}
	said := Shown(update.Receipt{ID: "u1", Outcome: "success", By: options(ctx, nil, byClient).By, Started: time.Now()})
	if !strings.HasPrefix(said, "Update u1, success, started ") || !strings.HasSuffix(strings.SplitN(said, "\n", 2)[0], " by client.") {
		t.Fatalf("receipt = %q, want it started by client", said)
	}
}
