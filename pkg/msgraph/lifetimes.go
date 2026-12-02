package msgraph

import (
	"strings"
	"time"
)

// Shortest lifetime Graph gives a subscription: one asked to end sooner ends 45 minutes after the request
const Shortest = 45 * time.Minute

// Lifetime of a subscription of a resource not in Graph's table: under three days, which every resource of the table that lasts longer
// takes too
const unlisted = 4230 * time.Minute

// Longest lifetimes Graph gives subscriptions of each kind of resource, as its documentation of the subscription resource lists them, the
// first of the list whose words the resource holds deciding; words are matched against the resource in lower case with slashes around it
var lifetimes = []struct {
	words []string
	limit time.Duration
}{
	{[]string{"/communications/presences"}, 60 * time.Minute},
	{[]string{"/schedule/shifts", "/schedule/openshiftchangerequests", "/schedule/offershiftrequests", "/schedule/swapshiftschangerequests",
		"/schedule/timeoffrequests"}, 360 * time.Minute},
	{[]string{"/communications/callrecords"}, 4230 * time.Minute},
	{[]string{"/getalltranscripts", "/transcripts", "/getallrecordings", "/recordings"}, 4320 * time.Minute},
	{[]string{"/communications/onlinemeetings", "/onlinemeetings"}, 4230 * time.Minute},
	{[]string{"/chats", "/teams", "/channels", "/getallchannels", "/getallmessages", "/getallmembers", "/installedapps",
		"/teamsappinstallation"}, 4320 * time.Minute},
	{[]string{"/copilot/"}, 4320 * time.Minute},
	{[]string{"/approval"}, 43200 * time.Minute},
	{[]string{"/security/alerts"}, 43200 * time.Minute},
	{[]string{"/healthmonitoring"}, 42300 * time.Minute},
	{[]string{"/print/"}, 4230 * time.Minute},
	{[]string{"/todo/"}, 4230 * time.Minute},
	{[]string{"/conversations"}, 4230 * time.Minute},
	{[]string{"/messages", "/mailfolders", "/events", "/calendar", "/contacts", "/contactfolders"}, 10080 * time.Minute},
	{[]string{"/drive", "/drives", "/lists"}, 42300 * time.Minute},
	{[]string{"/users", "/groups", "/me", "/directory", "/devices", "/applications", "/serviceprincipals"}, 41760 * time.Minute},
}

// Longest a subscription of the resource may last, as Graph's table has it; with resource data, an Outlook message, event or contact
// lasts a day at most
func Longest(resource string, data bool) time.Duration {
	lowered := "/" + strings.Trim(plainResource(resource), "/") + "/"
	for _, entry := range lifetimes {
		for _, word := range entry.words {
			if !strings.Contains(lowered, strings.TrimSuffix(word, "/")+"/") && !strings.Contains(lowered, strings.TrimSuffix(word, "/")+"(") {
				continue
			}
			if data && entry.limit == 10080*time.Minute {
				return 1440 * time.Minute
			}
			return entry.limit
		}
	}
	return unlisted
}

// When a subscription of the resource made or renewed now should end: as late as Graph lets it, five minutes short of that so a clock
// that runs ahead is no refusal, never under Graph's shortest
func Until(resource string, data bool, now time.Time) time.Time {
	return now.UTC().Add(max(Longest(resource, data)-5*time.Minute, Shortest)).Truncate(time.Second)
}
