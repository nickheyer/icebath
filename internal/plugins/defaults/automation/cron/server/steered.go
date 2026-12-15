package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools"
)

// steered rejects behavior edits or one-time run context on jobs with unattended writable folders when steers is true and the
// sender carries a guard (tools.GuardOf). Rescheduling, pausing, renaming, redirecting, or editing jobs without writable folders
// is always permitted.
func steered(ctx context.Context, job *Job, steers bool) error {
	why := tools.GuardOf(ctx)
	if why == "" || !steers || len(job.Writable) == 0 {
		return nil
	}
	return fmt.Errorf("%s writes to %s without approval, so its behavior cannot be changed from here. %s", job.Title(),
		strings.Join(job.Writable, ", "), why)
}

// repurposed reports whether after does something other than before: another prompt, script, monitor, folder, skills, tools, answers
// read from other jobs, or another folder it changes without asking.
func repurposed(before, after *Job) bool {
	toolsets := func(job *Job) []string {
		if job.EnabledToolsets == nil {
			return nil
		}
		return *job.EnabledToolsets
	}
	return before.Prompt != after.Prompt || before.Script != after.Script || before.Interpreter != after.Interpreter ||
		before.MonitorScript != after.MonitorScript || before.MonitorURL != after.MonitorURL || before.Workdir != after.Workdir ||
		before.NoAgent != after.NoAgent || !slices.Equal(before.Skills, after.Skills) || !slices.Equal(before.ContextFrom, after.ContextFrom) ||
		(before.EnabledToolsets == nil) != (after.EnabledToolsets == nil) || !slices.Equal(toolsets(before), toolsets(after)) ||
		slices.ContainsFunc(after.Writable, func(folder string) bool { return !slices.Contains(before.Writable, folder) })
}
