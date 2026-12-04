package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What becomes of a background task an icebath left cut off: as icebath stops, it ends as stopped, which the session that started it is
// told as it ends. Found cut off by an icebath that ended, the session that started it is told here, with the session that holds what the
// task did, and it is not run again, as alpha leaves a background task whose process died
func (d Driver) TakeUp(ctx context.Context, _ *config.Config, cut runs.Cut) runs.Taking {
	why := "The background task was cut off because icebath exited first, so it did not finish."
	if cut.Stopping || cut.Record.Origin == "" {
		return runs.Taking{Way: runs.TakeFail, Why: why}
	}
	text := "“" + strs.Clip(cut.Record.Title, 120) + "” was cut off because icebath exited first, so it did not finish."
	if cut.Record.Session != "" {
		text += " Its session " + cut.Record.Session + " has its progress."
	}
	if err := d.Note(ctx, cut.Record.Origin, text); err != nil {
		why += " The session that started it could not be notified: " + strs.Full(err.Error())
	}
	return runs.Taking{Way: runs.TakeFail, Why: why}
}
