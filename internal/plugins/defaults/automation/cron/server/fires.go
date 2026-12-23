package server

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires describes the hook events emitted by scheduled jobs.
var Fires = []hooks.Site{
	{Point: hooks.CronIncident, By: "scheduled jobs",
		When: "when an incident for a repeatedly failing job is opened, reported, closed, or acknowledged"},
}
