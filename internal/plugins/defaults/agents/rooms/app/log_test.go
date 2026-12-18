package app

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Test payloads containing ANSI escapes, carriage returns, bidi overrides, and hidden TAG characters.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// Matches ANSI SGR color sequences emitted by theme rendering
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// Verifies that draw renders hostile input identically to calm input with no control or bidi characters leaking into the output.
func drawsSafely(t *testing.T, site string, draw func(text string) []string) {
	t.Helper()
	got, want := strings.Join(draw(hostile), "\n"), strings.Join(draw(calm), "\n")
	if got != want {
		t.Errorf("%s rendered hostile text as %q, want %q", site, got, want)
	}
	bare := colors.ReplaceAllString(got, "")
	if !strings.Contains(bare, "Plan the") || !strings.Contains(bare, "release") {
		t.Errorf("%s dropped expected text: %q", site, bare)
	}
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s leaked control characters: %q", site, bare)
	}
}

// TestRoomsDrawStoredTextSafely verifies that all rooms UI renderers sanitize untrusted stored and remote strings.
func TestRoomsDrawStoredTextSafely(t *testing.T) {
	// Disable spinner frames so both render passes produce deterministic status bands
	look := theme.Plain()
	look.Glyphs.Spinner = nil
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Ctx: t.Context()}}
	d := &desk{kit: kit, md: render.NewMarkdown()}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	// Build a synthetic room populating every user-controlled and peer-controlled string field with text
	seated := func(text string) *room {
		member := &roomsv1.Member{Id: "m1", Name: text, Handle: text, Profile: text, Peer: text, PeerProfile: text, Installation: text,
			Link: linkUnavailable, LinkError: text}
		found := &roomsv1.Room{Id: text, Name: text, Here: true, Authority: text,
			Members: []*roomsv1.Member{member, {Id: text}},
			Shares:  []*roomsv1.Share{{Peer: text, Profile: text, Error: text, Synced: at}},
			Status: &roomsv1.Status{Stalled: true, Error: text, Waiting: 2,
				Approvals: []*roomsv1.Approval{
					{Member: "m1", Command: text, Title: text, Reason: text, Choice: text, Asked: at},
					{Member: text + "x", Title: text, Reason: text, Choices: []string{once, deny}},
				},
				Pending: []*roomsv1.Pending{{Member: text, Status: deferred, Reason: text, Since: at}, {Member: "m1", Status: stalled}},
				Tasks:   []*roomsv1.Task{{Id: "t1", Member: text, Status: queued}, {Id: "t2", Member: "m1", Status: running}}}}
		message := &roomsv1.Event{Seq: 2, Kind: kindMessage, At: at, Actor: &roomsv1.Actor{Id: text, Name: text},
			Payload: &roomsv1.Event_Message{Message: &roomsv1.Message{Text: text,
				Files: []*roomsv1.File{{Id: "f1", Kind: text, Name: text, Mime: text, Size: 3}}}}}
		return &room{d: d, id: text, name: text, found: found, loaded: true, events: []*roomsv1.Event{message}, attaching: []string{text},
			attached: []*roomsv1.File{{Id: "f0", Name: text, Size: 10}}}
	}
	// Build a synthetic host work evidence record populated with text
	evidence := func(text string) *roomsv1.Evidence {
		return &roomsv1.Evidence{Authority: text, Partial: text, Captured: at, Limits: []string{text},
			Tasks: []*roomsv1.EvidenceTask{{Member: text, Status: text, Answers: text}, {Member: "m1", Status: running, Answers: text}},
			Runs:  []*roomsv1.EvidenceRun{{Member: "m1", Installation: text, Profile: text, Run: text}}}
	}
	drawsSafely(t, "the log", func(text string) []string {
		r := seated(text)
		reply := func(member string) *roomsv1.Event_Reply {
			return &roomsv1.Event_Reply{Reply: &roomsv1.Reply{Coordinates: &roomsv1.Coordinates{Member: member}, Text: text,
				Files: []*roomsv1.File{{Id: "f2", Name: text, Size: 4}}, To: []string{text + "x", "m1"}}}
		}
		events := []*roomsv1.Event{
			r.events[0],
			{Kind: kindReply, At: at, Actor: &roomsv1.Actor{Id: "m1"}, Payload: reply("m1")},
			{Kind: kindReply, At: at, Actor: &roomsv1.Actor{Id: text + "x", Name: text}, Payload: reply(text + "x")},
			{Kind: kindStart, Payload: &roomsv1.Event_Start{Start: &roomsv1.Start{Coordinates: &roomsv1.Coordinates{Member: text + "x"},
				Generation: 2}}},
			{Kind: kindFailure, Payload: &roomsv1.Event_Failure{Failure: &roomsv1.Failure{Coordinates: &roomsv1.Coordinates{Member: "m1"},
				Error: text}}},
			{Kind: kindFailure, Payload: &roomsv1.Event_Failure{Failure: &roomsv1.Failure{Coordinates: &roomsv1.Coordinates{Member: text},
				Reason: text}}},
			{Kind: kindDeferral, Payload: &roomsv1.Event_Deferral{Deferral: &roomsv1.Deferral{Coordinates: &roomsv1.Coordinates{Member: text},
				Reason: text}}},
			{Kind: kindCreation, Payload: &roomsv1.Event_Creation{Creation: &roomsv1.Creation{Name: text, Members: []string{text, "m1"}}}},
			{Kind: kindRenaming, Payload: &roomsv1.Event_Renaming{Renaming: &roomsv1.Renaming{Name: text}}},
			{Kind: kindSettings, Payload: &roomsv1.Event_Settings{Settings: &roomsv1.ContextSet{Purpose: text, Notes: text, Routing: "lead",
				Lead: text + "x"}}},
			{Kind: kindMembers, Payload: &roomsv1.Event_Membership{Membership: &roomsv1.MembersChanged{
				Previous: []*roomsv1.Member{{Id: "a", Name: text}}, Members: []*roomsv1.Member{{Id: "b", Handle: text}}}}},
			{Kind: kindMembers, Payload: &roomsv1.Event_Membership{Membership: &roomsv1.MembersChanged{
				Previous: []*roomsv1.Member{{Id: text}}, Members: []*roomsv1.Member{{Id: text}}}}},
			{Kind: kindRouted, Payload: &roomsv1.Event_Routed{Routed: &roomsv1.Routed{Members: []string{text + "x", "m1"}}}},
			{Kind: kindAssignment, Payload: &roomsv1.Event_Assignment{Assignment: &roomsv1.Assignment{Lead: text + "x",
				Members: []string{"m1", text}}}},
			{Kind: kindActivity, Payload: &roomsv1.Event_Activity{Activity: &roomsv1.Activity{Status: restBounded, Reason: text}}},
			{Kind: kindOutage, Payload: &roomsv1.Event_Outage{Outage: &roomsv1.Outage{Error: text}}},
			{Kind: kindClaim, Payload: &roomsv1.Event_Claim{Claim: &roomsv1.Claim{Authority: text, Previous: text, Reason: text}}},
			{Kind: kindClaim, Payload: &roomsv1.Event_Claim{Claim: &roomsv1.Claim{Authority: text, Previous: text, Promoted: true}}},
			{Kind: kindLoss, Payload: &roomsv1.Event_Loss{Loss: &roomsv1.Loss{Authority: text, Previous: text}}},
		}
		var lines []string
		for _, e := range events {
			said := r.said(e, 400)
			if len(said) == 0 {
				t.Errorf("the log draws nothing for a %s event", e.GetKind())
			}
			lines = append(lines, said...)
		}
		return lines
	})
	drawsSafely(t, "the band under the log", func(text string) []string {
		r := seated(text)
		r.err = errors.New(text)
		active, own := r.drawBand(400)
		r.found = nil
		gone, _ := r.drawBand(400)
		return append(append(active, own...), gone...)
	})
	drawsSafely(t, "the room page", func(text string) []string {
		lines := []string{}
		for _, r := range []*room{seated(text), {d: d, id: "r2", found: &roomsv1.Room{Id: "r2", Name: text, Replica: true, Home: text,
			Authority: text}, loaded: true}} {
			s := &sheet{r: r}
			lines = append(lines, s.intro()...)
			for _, e := range s.made() {
				lines = append(append(lines, e.cells...), e.detail...)
			}
		}
		return lines
	})
	drawsSafely(t, "the room list", func(text string) []string {
		replica := &roomsv1.Room{Id: text, Name: text, Replica: true, Home: text, Authority: text, Synced: at}
		l := &lobby{d: d, rooms: []*roomsv1.Room{seated(text).found, replica}}
		var lines []string
		for _, row := range l.made() {
			lines = append(lines, row...)
		}
		for _, found := range l.rooms {
			lines = append(lines, l.detail(found)...)
		}
		return lines
	})
	drawsSafely(t, "the pages about a copy and about the hosts", func(text string) []string {
		r := seated(text)
		lines := r.copyRows(&roomsv1.ReplicaStateResponse{Authority: text, Home: text, Url: text, Through: text, Synced: at,
			Queued: []*roomsv1.Queued{{Op: text, Error: text, Queued: at}}, Work: evidence(text)})
		return append(lines, r.hostRows(&roomsv1.WorkResponse{Spans: []*roomsv1.Span{{Authority: text, Epoch: 2, From: 4}},
			Records: []*roomsv1.Evidence{evidence(text)}})...)
	})
	drawsSafely(t, "a file's text and a command's output", func(text string) []string {
		lines := append(textRows(text+"\n"+text), d.reading(text, text).Title())
		return append(lines, printed(text+"\n"+text)...)
	})
	drawsSafely(t, "the window title and the bar notice", func(text string) []string {
		r := seated(text)
		named := &room{d: d, id: "r3", name: text}
		return []string{r.Title(), r.asking(), named.Title()}
	})
	drawsSafely(t, "the members picked for a new room", func(text string) []string {
		chosen := []pick{{profile: text}, {peer: text}, {peer: text, there: text}}
		return []string{chosen[0].String(), chosen[1].String(), chosen[2].String(), picked(chosen)}
	})
}

// TestReasonsHandlesAndActionsRead verifies the reason and queued operation words, handle checks, @all mentions, the column gap, and
// that the Rooms screen actions include the leader chords and stay the same list.
func TestReasonsHandlesAndActionsRead(t *testing.T) {
	for reason, want := range map[string]string{"max_rounds": "reached round limit", " prepare_failed ": "room preparation failed",
		"disk_full": "disk full", "Disk is full.": "Disk is full."} {
		if got := plainly(reason); got != want {
			t.Errorf("plainly(%q) = %q, want %q", reason, got, want)
		}
	}
	if why, known := reasons("outcome_unknown"); !known || why != "outcome is unknown" {
		t.Errorf("reasons(outcome_unknown) = %q, %v", why, known)
	}
	if got, unknown := queuedOp("members"), queuedOp("rebuild"); got != "a member change" || unknown != "" {
		t.Errorf("queuedOp(members) = %q and queuedOp(rebuild) = %q, want a member change and nothing", got, unknown)
	}
	if handled("helper.one") != "" || handled("-lead") == "" || handled(strings.Repeat("h", handleChars+1)) == "" {
		t.Error("handled accepted a bad handle or refused a good one")
	}
	if names, every := (&room{}).addressed("Hi @Everyone."); !every || names != nil {
		t.Errorf("addressed(@Everyone) = %v, %v, want everyone", names, every)
	}
	if apart() != strings.Repeat(" ", render.ColumnGap) {
		t.Errorf("apart = %q", apart())
	}
	actions := roomsKeys()
	leaders := 0
	for _, action := range actions {
		if strings.HasPrefix(action.ID, keys.LeaderID+".") {
			leaders++
		}
	}
	if leaders != 6 || &roomsKeys()[0] != &actions[0] {
		t.Errorf("Rooms actions list %d leader chords, want 6 in one shared list", leaders)
	}
}
