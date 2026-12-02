package server

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the scheduled jobs the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.CronIncident, By: "the scheduled jobs",
		When: "as an incident of a job that keeps failing opens, is told, closes or is acknowledged"},
}
