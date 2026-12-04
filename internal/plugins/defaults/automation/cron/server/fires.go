package server

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the scheduled jobs the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.CronIncident, By: "the scheduled jobs",
		When: "when an incident for a repeatedly failing job is opened, reported, closed or acknowledged"},
}
