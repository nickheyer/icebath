package relay

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// TakeUp decides whether an interrupted delivery run should be resumed or failed.
// During shutdown, or when the delivery was cancelled, is missing a session, or hit the cut limit, the run fails;
// otherwise it resumes from its saved session so the reply can complete.
func (r *Relay) TakeUp(ctx context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	if cut.Stopping || cut.Record.Session == "" || cut.Record.Attempt >= mostCuts || !r.waits(ctx, cut.Record.Origin) {
		return runner.Taking{Way: runner.TakeFail}
	}
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed()}
}

// Reports whether the delivery identified by origin is still running on the same attempt without a stop request.
func (r *Relay) waits(ctx context.Context, at string) bool {
	id, _, ok := strings.Cut(at, "/")
	if !ok {
		return false
	}
	found, err := r.store.Delivery(ctx, id)
	return err == nil && found.Status == mail.Running && found.Stop == "" && origin(found.ID, found.Tries) == at
}
