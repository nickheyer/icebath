package pipeline

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
)

// Microsoft Graph resource path patterns for organizer, meeting, transcript, and recording IDs.
var (
	usersMeeting = lazyRegexp(`(?i)(?:^|/)users(?:\('([^']+)'\)|/([^/'()]+))/onlineMeetings(?:\('([^']+)'\)|/([^/'?]+))`)
	commMeeting  = lazyRegexp(`(?i)(?:^|/)communications/onlineMeetings(?:\('([^']+)'\)|/([^/'?]+))`)
	transcriptOf = lazyRegexp(`(?i)/transcripts(?:\('([^']+)'\)|/([^/'?]+))`)
	recordingOf  = lazyRegexp(`(?i)/recordings(?:\('([^']+)'\)|/([^/'?]+))`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// collectionName reports whether a lowercase path segment is a collection endpoint, which must not be treated as a meeting ID.
func collectionName(segment string) bool {
	switch segment {
	case "getalltranscripts", "getallrecordings", "transcripts", "recordings":
		return true
	}
	return false
}

// matched returns the first non-empty path-unescaped capture group from m.
func matched(m []string, groups ...int) string {
	if m == nil {
		return ""
	}
	for _, g := range groups {
		if m[g] != "" {
			value, err := url.PathUnescape(m[g])
			if err != nil {
				value = m[g]
			}
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// parseResource extracts organizer, meeting, transcript, and recording IDs from a Graph resource string.
func parseResource(text string) (organizer, meeting, transcript, recording string) {
	users := usersMeeting().FindStringSubmatch(text)
	meeting = matched(users, 3, 4)
	if meeting == "" {
		meeting = matched(commMeeting().FindStringSubmatch(text), 1, 2)
	}
	if collectionName(strings.ToLower(meeting)) {
		meeting = ""
	}
	return matched(users, 1, 2), meeting, matched(transcriptOf().FindStringSubmatch(text), 1, 2),
		matched(recordingOf().FindStringSubmatch(text), 1, 2)
}

// transcriptID reports whether value or kind identifies a transcript rather than a meeting.
func transcriptID(value, kind string) bool {
	if strings.Contains(strings.ToLower(kind), "calltranscript") {
		return true
	}
	if strings.Contains(strings.ToLower(value), "transcript") {
		return true
	}
	stripped := strings.TrimSpace(value)
	if utf8.RuneCountInString(stripped) < 16 {
		return false
	}
	padded := stripped + strings.Repeat("=", (4-len(stripped)%4)%4)
	for _, decoding := range []*base64.Encoding{base64.URLEncoding, base64.StdEncoding} {
		if raw, err := decoding.DecodeString(padded); err == nil {
			return strings.Contains(strings.ToLower(strings.ToValidUTF8(string(raw), "")), "transcript")
		}
	}
	return false
}

// field returns the first non-empty string value from data for the given keys.
func field(data map[string]any, names ...string) string {
	for _, name := range names {
		if text, ok := data[name].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// organizerOf extracts the organizer user ID from a Graph organizer object.
func organizerOf(value any) string {
	organizer, _ := value.(map[string]any)
	if organizer == nil {
		return ""
	}
	user, _ := organizer["user"].(map[string]any)
	if user == nil {
		if identity, _ := organizer["identity"].(map[string]any); identity != nil {
			user, _ = identity["user"].(map[string]any)
		}
	}
	if user != nil {
		if id, _ := user["id"].(string); strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return ""
}

// MeetingOf extracts meeting, organizer, transcript, recording, and call record identifiers from a Graph notification,
// falling back to the notification receipt key if no ID is present.
func MeetingOf(n graph.Notification) Meeting {
	data := n.Data
	if data == nil {
		data = map[string]any{}
	}
	kind := field(data, "@odata.type", "odata.type")
	var organizer, meeting, transcript, recording string
	for _, raw := range []string{field(data, "@odata.id", "odata.id"), n.Resource, field(data, "transcriptContentUrl")} {
		o, m, t, r := parseResource(raw)
		organizer, meeting = first(organizer, o), first(meeting, m)
		transcript, recording = first(transcript, t), first(recording, r)
	}
	organizer = first(organizer, organizerOf(data["meetingOrganizer"]), organizerOf(data["organizer"]), field(data, "organizerUserId"))
	meeting = first(meeting, field(data, "meetingId"))
	id := field(data, "id")
	lowered := strings.ToLower(n.Resource)
	artifact := strings.Contains(strings.ToLower(kind), "calltranscript") || strings.Contains(strings.ToLower(kind), "callrecording") ||
		strings.Contains(lowered, "getalltranscripts") || strings.Contains(lowered, "getallrecordings") ||
		strings.Contains(lowered, "/transcripts") || strings.Contains(lowered, "/recordings") || transcriptID(id, kind)
	switch {
	case id != "" && !artifact:
		meeting = first(meeting, id)
	case id != "" && transcript == "" && transcriptID(id, kind):
		transcript = id
	}
	callRecord := field(data, "callRecordId")
	if strings.Contains(lowered, "callrecords") && callRecord == "" {
		callRecord = id
	}
	meeting = first(meeting, transcript, recording)
	if meeting == "" {
		meeting = graph.ReceiptKey(n)
	}
	return Meeting{ID: meeting, Organizer: organizer, JoinURL: field(data, "joinWebUrl"), Tenant: first(field(data, "tenantId"), n.Tenant),
		Transcript: transcript, Recording: recording, CallRecord: callRecord}
}

// first returns the first non-empty string in values.
func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
