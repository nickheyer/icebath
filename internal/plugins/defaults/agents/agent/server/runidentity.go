package server

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
)

// runIdentity returns the unattended run ctx runs inside, such as a scheduled job's run, as tool hooks and plugins read it, or nil
// outside any run. A delegated child executes outside its parent's run (child.execute), so it reads nil.
func runIdentity(ctx context.Context) *hooks.Run {
	run, ok := runs.Executing(ctx)
	if !ok {
		return nil
	}
	apps := run.Apps
	if apps == nil {
		apps = []string{}
	}
	return &hooks.Run{ID: run.Run, Source: run.Source, Origin: run.Origin, Title: run.Title, Profile: run.Profile,
		Occurrence: utcStamp(run.Occurrence), Started: utcStamp(run.Started), Kinds: apps}
}

// utcStamp formats at as RFC 3339 in UTC, or empty when at is zero.
func utcStamp(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.UTC().Format(time.RFC3339)
}
