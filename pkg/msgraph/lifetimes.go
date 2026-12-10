package msgraph

import (
	"strings"
	"time"
)

// Shortest is the minimum Graph subscription lifetime.
const Shortest = 45 * time.Minute

// unlisted is the default subscription lifetime for resources not listed in lifetimes.
const unlisted = 4230 * time.Minute

// lifetimes maps resource path prefixes (in priority order) to maximum Graph subscription durations.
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

// Longest returns the maximum Graph subscription lifetime for resource (capped at 1 day for Outlook resources when data is true).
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

// Until returns the recommended expiration timestamp for a subscription created or renewed at now.
func Until(resource string, data bool, now time.Time) time.Time {
	return now.UTC().Add(max(Longest(resource, data)-5*time.Minute, Shortest)).Truncate(time.Second)
}
