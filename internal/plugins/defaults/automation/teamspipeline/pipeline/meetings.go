package pipeline

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/msgraph"
)

// NotFound indicates that Microsoft Graph could not find the requested meeting, transcript, or recording.
type NotFound struct {
	Text string
}

func (n *NotFound) Error() string { return n.Text }

// collection returns the Microsoft Graph onlineMeetings base path for organizer or application-wide lookups.
func collection(organizer string) string {
	if organizer != "" {
		return "/users/" + url.PathEscape(organizer) + "/onlineMeetings"
	}
	return "/communications/onlineMeetings"
}

// meetingPath returns the Microsoft Graph API path for m.
func meetingPath(m Meeting) string {
	return collection(m.Organizer) + "/" + url.PathEscape(m.ID)
}

// onlineMeeting represents a Microsoft Graph onlineMeeting resource.
type onlineMeeting struct {
	ID       string    `json:"id"`
	Subject  string    `json:"subject"`
	JoinURL  string    `json:"joinWebUrl"`
	Calendar string    `json:"calendarEventId"`
	Thread   string    `json:"threadId"`
	Start    time.Time `json:"startDateTime"`
	End      time.Time `json:"endDateTime"`
	Chat     struct {
		Thread string `json:"threadId"`
	} `json:"chatInfo"`
	Participants struct {
		Organizer map[string]any   `json:"organizer"`
		Attendees []map[string]any `json:"attendees"`
	} `json:"participants"`
}

// participantName extracts the display name or UPN from a Graph participant object.
func participantName(p map[string]any) string {
	if name, _ := p["displayName"].(string); strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	if identity, _ := p["identity"].(map[string]any); identity != nil {
		if user, _ := identity["user"].(map[string]any); user != nil {
			if name, _ := user["displayName"].(string); strings.TrimSpace(name) != "" {
				return strings.TrimSpace(name)
			}
		}
	}
	if upn, _ := p["upn"].(string); upn != "" {
		return upn
	}
	return ""
}

// Resolve looks up a meeting by ID or join URL, rejecting transcript IDs when no join URL is present.
func Resolve(ctx context.Context, client *msgraph.Client, ref Meeting) (Meeting, error) {
	id := ref.ID
	if id != "" && transcriptID(id, "") {
		if ref.JoinURL == "" {
			return Meeting{}, errors.New("The notification includes a transcript ID without a meeting reference, and Microsoft Graph cannot " +
				"look up a meeting by transcript ID. Subscribe to the organizer's meeting transcripts instead so notifications include the meeting.")
		}
		id = ""
	}
	var found onlineMeeting
	switch {
	case id != "":
		if err := client.Get(ctx, collection(ref.Organizer)+"/"+url.PathEscape(id), nil, &found); err != nil {
			if msgraph.StatusOf(err) == http.StatusNotFound {
				return Meeting{}, &NotFound{Text: "Teams meeting " + id + " not found."}
			}
			return Meeting{}, err
		}
	case ref.JoinURL != "":
		var listing struct {
			Value []onlineMeeting `json:"value"`
		}
		query := url.Values{"$filter": {"JoinWebUrl eq '" + strings.ReplaceAll(ref.JoinURL, "'", "''") + "'"}}
		if err := client.Get(ctx, collection(ref.Organizer), query, &listing); err != nil {
			return Meeting{}, err
		}
		if len(listing.Value) == 0 {
			return Meeting{}, &NotFound{Text: "Teams meeting at " + ref.JoinURL + " not found."}
		}
		found = listing.Value[0]
	default:
		return Meeting{}, errors.New("Provide a meeting ID or join URL.")
	}
	if found.ID == "" {
		return Meeting{}, &NotFound{Text: "Teams meeting " + id + " not found."}
	}
	out := ref
	out.ID, out.Subject, out.JoinURL, out.Calendar = found.ID, found.Subject, first(found.JoinURL, ref.JoinURL), found.Calendar
	out.Thread, out.Start, out.End = first(found.Chat.Thread, found.Thread), found.Start, found.End
	out.Organizer = first(ref.Organizer, organizerOf(found.Participants.Organizer))
	out.Participants = nil
	for _, p := range append([]map[string]any{found.Participants.Organizer}, found.Participants.Attendees...) {
		if name := participantName(p); name != "" {
			out.Participants = append(out.Participants, name)
		}
	}
	return out, nil
}

// listed represents a transcript or recording entry returned by Microsoft Graph.
type listed struct {
	ID            string    `json:"id"`
	Name          string    `json:"displayName"`
	ContentType   string    `json:"contentType"`
	MimeType      string    `json:"fileMimeType"`
	WebURL        string    `json:"webUrl"`
	ContentURL    string    `json:"contentUrl"`
	Download      string    `json:"@microsoft.graph.downloadUrl"`
	RecordingURL  string    `json:"recordingContentUrl"`
	TranscriptURL string    `json:"transcriptContentUrl"`
	Status        string    `json:"status"`
	Created       time.Time `json:"createdDateTime"`
	Modified      time.Time `json:"lastModifiedDateTime"`
	Ended         time.Time `json:"meetingEndDateTime"`
	Size          int64     `json:"size"`
}

// artifacts fetches all pages of transcripts or recordings for m.
func artifacts(ctx context.Context, client *msgraph.Client, m Meeting, kind string) ([]Artifact, error) {
	items, err := client.Collect(ctx, meetingPath(m)+"/"+kind+"s", nil)
	if err != nil {
		if msgraph.StatusOf(err) == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	var out []Artifact
	for _, raw := range items {
		var item listed
		if json.Unmarshal(raw, &item) != nil || item.ID == "" {
			continue
		}
		available := item.Modified
		if available.IsZero() {
			available = item.Ended
		}
		out = append(out, Artifact{Kind: kind, ID: item.ID, Name: item.Name, ContentType: first(item.ContentType, item.MimeType),
			Source: first(item.WebURL, item.ContentURL), Download: first(item.Download, item.RecordingURL, item.TranscriptURL),
			Status: item.Status, Created: item.Created, Available: available, Size: item.Size})
	}
	return out, nil
}

// better ranks transcripts by completion status, download URL presence, and timestamp.
func better(a, b Artifact) bool {
	done := func(x Artifact) bool {
		switch strings.ToLower(x.Status) {
		case "available", "completed", "succeeded":
			return true
		}
		return false
	}
	if done(a) != done(b) {
		return done(a)
	}
	if (a.Download != "" || a.Source != "") != (b.Download != "" || b.Source != "") {
		return a.Download != "" || a.Source != ""
	}
	stamp := func(x Artifact) time.Time {
		if !x.Available.IsZero() {
			return x.Available
		}
		return x.Created
	}
	return stamp(a).After(stamp(b))
}

// download saves an artifact to file using its download URL or the Graph content endpoint.
func download(ctx context.Context, client *msgraph.Client, m Meeting, a Artifact, file, accept string) error {
	path := a.Download
	if path == "" {
		path = meetingPath(m) + "/" + a.Kind + "s/" + url.PathEscape(a.ID) + "/content"
	}
	_, _, err := client.Download(ctx, path, file, accept)
	if msgraph.StatusOf(err) == http.StatusNotFound {
		return &NotFound{Text: fmt.Sprintf("The %s %s for meeting %s was not found.", strings.ReplaceAll(a.Kind, "_", " "), a.ID, m.ID)}
	}
	return err
}

// WebVTT cue timestamp, speaker voice tag, and HTML tag patterns.
var (
	cueTime = lazyRegexp(`^(\d{1,2}:)?(\d{2}):(\d{2})[.,]\d{3}\s+-->`)
	voice   = lazyRegexp(`^<v(?:\.[^ >]*)?\s+([^>]+)>(.*?)(?:</v>)?$`)
	tags    = lazyRegexp(`</?[^>]+>`)
)

// readVTT formats WebVTT cues as "[HH:MM:SS] Speaker: text", returning non-VTT input trimmed as-is.
func readVTT(text string) string {
	if !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(text, string(rune(0xfeff)))), "WEBVTT") {
		return strings.TrimSpace(text)
	}
	var lines []string
	at := ""
	scan := bufio.NewScanner(strings.NewReader(text))
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	cue, spoken, tag := cueTime(), voice(), tags()
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		switch {
		case line == "", strings.HasPrefix(line, "WEBVTT"), strings.HasPrefix(line, "NOTE"):
			continue
		case cue.MatchString(line):
			m := cue.FindStringSubmatch(line)
			hours, _ := strconv.Atoi(strings.TrimSuffix(m[1], ":"))
			at = fmt.Sprintf("[%02d:%s:%s] ", hours, m[2], m[3])
			continue
		case at == "":
			// Skip cue identifier lines before the first timestamp.
			continue
		}
		if m := spoken.FindStringSubmatch(line); m != nil {
			lines = append(lines, at+strings.TrimSpace(m[1])+": "+strings.TrimSpace(tag.ReplaceAllString(m[2], "")))
			continue
		}
		lines = append(lines, at+strings.TrimSpace(tag.ReplaceAllString(line, "")))
	}
	return strings.Join(lines, "\n")
}

// Transcript downloads the best available WebVTT transcript for m and returns its parsed text.
func Transcript(ctx context.Context, client *msgraph.Client, m Meeting, scratch string) (*Artifact, string, error) {
	found, err := artifacts(ctx, client, m, TranscriptKind)
	if err != nil {
		return nil, "", err
	}
	var best *Artifact
	for i := range found {
		if m.Transcript != "" && found[i].ID == m.Transcript {
			best = &found[i]
			break
		}
		if best == nil || better(found[i], *best) {
			best = &found[i]
		}
	}
	if best == nil {
		return nil, "", nil
	}
	file := filepath.Join(scratch, "transcript.vtt")
	defer os.Remove(file)
	if err := download(ctx, client, m, *best, file, "text/vtt"); err != nil {
		if _, missing := errors.AsType[*NotFound](err); missing {
			return nil, "", nil
		}
		return nil, "", err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, "", err
	}
	text := readVTT(strings.ReplaceAll(strings.ToValidUTF8(string(data), "�"), "\r\n", "\n"))
	if text == "" {
		return nil, "", nil
	}
	return best, text, nil
}

// Recordings returns all recordings for m, ordered newest first.
func Recordings(ctx context.Context, client *msgraph.Client, m Meeting) ([]Artifact, error) {
	found, err := artifacts(ctx, client, m, RecordingKind)
	if err != nil {
		return nil, err
	}
	for i := 1; i < len(found); i++ {
		for j := i; j > 0 && found[j].Created.After(found[j-1].Created); j-- {
			found[j], found[j-1] = found[j-1], found[j]
		}
	}
	return found, nil
}

// CallRecord fetches call record metadata and metrics by ID, returning nil if missing or inaccessible.
func CallRecord(ctx context.Context, client *msgraph.Client, id string) (*Artifact, error) {
	if id == "" {
		return nil, nil
	}
	var record struct {
		ID           string           `json:"id"`
		Type         string           `json:"type"`
		Version      any              `json:"version"`
		Modalities   []string         `json:"modalities"`
		Start        time.Time        `json:"startDateTime"`
		End          time.Time        `json:"endDateTime"`
		WebURL       string           `json:"joinWebUrl"`
		Organizer    map[string]any   `json:"organizer"`
		Participants []map[string]any `json:"participants"`
		Sessions     []map[string]any `json:"sessions"`
	}
	if err := client.Get(ctx, "/communications/callRecords/"+url.PathEscape(id), nil, &record); err != nil {
		switch msgraph.StatusOf(err) {
		case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
			return nil, nil
		}
		return nil, err
	}
	if record.ID == "" {
		return nil, nil
	}
	metrics := map[string]any{"version": record.Version, "modalities": record.Modalities, "participant_count": len(record.Participants),
		"organizer": organizerOf(record.Organizer)}
	if len(record.Sessions) > 0 {
		metrics["session_count"] = len(record.Sessions)
	}
	if !record.Start.IsZero() && !record.End.IsZero() {
		metrics["minutes"] = int(record.End.Sub(record.Start).Minutes())
	}
	return &Artifact{Kind: CallRecordKind, ID: record.ID, Name: first(record.Type, "call_record"), Source: record.WebURL,
		Created: record.Start, Available: record.End, Metrics: metrics}, nil
}
