package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Orphaned background tasks from an abrupt shutdown are marked stopped and reported to their parent session rather than restarted.
func (d Driver) TakeUp(ctx context.Context, _ *config.Config, cut runs.Cut) runs.Taking {
	why := "The background task was cut off because icebath exited first, so it did not finish."
	if cut.Stopping || cut.Record.Origin == "" {
		return runs.Taking{Way: runs.TakeFail, Why: why}
	}
	text := "“" + cut.Record.Title + "” was cut off because icebath exited first, so it did not finish."
	if cut.Record.Session != "" {
		text += " Its session " + cut.Record.Session + " has its progress."
	}
	if err := d.Note(ctx, cut.Record.Origin, text); err != nil {
		why += " The session that started it could not be notified: " + strs.Full(err.Error())
	}
	return runs.Taking{Way: runs.TakeFail, Why: why}
}
