package relay

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// What becomes of the run of a delivery an icebath left cut off. As icebath stops it ends as stopped now, which the delivery follows as
// it does every run's end. Found cut off by an icebath that ended, it goes on in its session from where it was, so the bot finishes the
// reply it began rather than leaving whether it finished unknown, while the delivery still waits for that try with no stop asked of it and
// the run was not cut off time after time. The delivery settles from it as it ends. Any other is told as cut off, and the delivery goes
// back to wait, or is told as not known once its reply began
func (r *Relay) TakeUp(ctx context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	if cut.Stopping || cut.Record.Session == "" || cut.Record.Attempt >= mostCuts || !r.waits(ctx, cut.Record.Origin) {
		return runner.Taking{Way: runner.TakeFail}
	}
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed()}
}

// Whether the delivery the origin names still waits for the run of that try: it runs, at that try, and no stop was asked of it
func (r *Relay) waits(ctx context.Context, at string) bool {
	id, _, ok := strings.Cut(at, "/")
	if !ok {
		return false
	}
	found, err := r.store.Delivery(ctx, id)
	return err == nil && found.Status == mail.Running && found.Stop == "" && origin(found.ID, found.Tries) == at
}
