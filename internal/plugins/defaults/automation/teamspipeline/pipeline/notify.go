package pipeline

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
)

// Parts of Graph resources, alpha's patterns: the organizer and the meeting, quoted or not, and a transcript or a recording
var (
	usersMeeting = regexp.MustCompile(`(?i)(?:^|/)users(?:\('([^']+)'\)|/([^/'()]+))/onlineMeetings(?:\('([^']+)'\)|/([^/'?]+))`)
	commMeeting  = regexp.MustCompile(`(?i)(?:^|/)communications/onlineMeetings(?:\('([^']+)'\)|/([^/'?]+))`)
	transcriptOf = regexp.MustCompile(`(?i)/transcripts(?:\('([^']+)'\)|/([^/'?]+))`)
	recordingOf  = regexp.MustCompile(`(?i)/recordings(?:\('([^']+)'\)|/([^/'?]+))`)
)

// Names of collections the meeting pattern takes for an id
var collections = map[string]bool{"getalltranscripts": true, "getallrecordings": true, "transcripts": true, "recordings": true}

// The first capture of the groups that matched, unescaped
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

// The organizer, meeting, transcript and recording a resource of Graph names
func parseResource(text string) (organizer, meeting, transcript, recording string) {
	users := usersMeeting.FindStringSubmatch(text)
	meeting = matched(users, 3, 4)
	if meeting == "" {
		meeting = matched(commMeeting.FindStringSubmatch(text), 1, 2)
	}
	if collections[strings.ToLower(meeting)] {
		meeting = ""
	}
	return matched(users, 1, 2), meeting, matched(transcriptOf.FindStringSubmatch(text), 1, 2), matched(recordingOf.FindStringSubmatch(text), 1, 2)
}

// Whether an id names a transcript rather than a meeting: its type says so, or it reads so, or its base64 does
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

// Text of a field of the resource data
func field(data map[string]any, names ...string) string {
	for _, name := range names {
		if text, ok := data[name].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// The organizer's id an organizer object of Graph holds, under user or identity.user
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

// The meeting a notification tells of, as alpha read it: its resource, its data's @odata.id and transcript address parsed for the
// organizer, the meeting, the transcript and the recording. The data's id taken as the meeting unless it names an artifact. The meeting
// never empty, the receipt key standing in for an id Graph gave none of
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

// The first text that is not empty
func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
