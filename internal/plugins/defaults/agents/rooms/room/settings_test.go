package room

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Error strings expected from settings validation for malformed whitespace/lead combinations and unknown routing modes.
const (
	testUntrimmed = "Room settings must have trimmed whitespace and specify a lead only under lead routing."
	testRouting   = "Routing mode must be everyone, lead, or auto."
)

// testText returns a pointer to text for optional string parameters in SaveSettings calls.
func testText(text string) *string {
	return &text
}

// testSave calls SaveSettings for found under event ID with member ann seated and empty notes.
func testSave(t *testing.T, s *Store, found Room, event, purpose string, routing, lead *string) (Settings, Event, bool) {
	t.Helper()
	saved, written, replayed, err := s.SaveSettings(t.Context(), found.Binding(), event, purpose, "", routing, lead, []string{"ann"})
	testOK(t, "saving room settings under "+event, err)
	return saved, written, replayed
}

// testLatestPayload returns the newest event payload of kind before seq, and reports whether one was found.
func testLatestPayload(t *testing.T, s *Store, room, kind string, before int64) (Payload, bool) {
	t.Helper()
	payload, ok, err := s.LatestPayload(t.Context(), room, kind, before)
	testOK(t, "reading latest "+kind+" payload", err)
	return payload, ok
}

// TestRoomSettings verifies settings persistence, omitted-field inheritance, validation, idempotent replay, and LatestPayload queries.
func TestRoomSettings(t *testing.T) {
	t.Run("test_save_room_settings_appends_one_settings_event_with_the_resolved_record", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		saved, written, replayed, err := s.SaveSettings(ctx, made.Binding(), "c1", "  Ship   the release ", " Friday \n", nil, nil,
			[]string{"ann"})
		testOK(t, "saving initial room settings", err)
		record := Settings{Purpose: "Ship the release", Notes: "Friday", Routing: RoutingEveryone}
		testSame(t, "resolved settings", saved, record)
		testTrue(t, "initial save is not a replay", !replayed)
		testSame(t, "settings event seq follows creation", written.Seq, 2)
		testSame(t, "settings event kind", written.Kind(), KindSettings)
		testSame(t, "settings event actor", written.Actor, system())
		testSame(t, "settings event epoch", written.Epoch, 1)
		testSame(t, "settings event payload", written.Payload, Payload(record))
		latest, ok := testLatestPayload(t, s, "room", KindSettings, 0)
		testTrue(t, "settings event present in log", ok)
		testSame(t, "latest settings payload", latest, Payload(record))
		current, err := s.Settings(ctx, "room")
		testOK(t, "reading room settings", err)
		testSame(t, "current room settings", current, record)
		stored, ok, err := s.Event(ctx, "room", "c1", false)
		testOK(t, "reading settings event by ID", err)
		testTrue(t, "settings event found by ID", ok)
		testDeep(t, "settings event fetched by ID", stored, written)
	})
	t.Run("test_save_room_settings_keeps_the_routing_a_save_omits", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		saved, _, _ := testSave(t, s, made, "c1", "Ship", testText(RoutingLead), testText("ann"))
		testSame(t, "settings with lead routing", saved, Settings{Purpose: "Ship", Routing: RoutingLead, Lead: "ann"})
		// Omitted routing and lead are inherited from the newest settings event inside the transaction.
		saved, _, _ = testSave(t, s, made, "c2", "New purpose", nil, nil)
		testSame(t, "settings inheriting routing and lead", saved, Settings{Purpose: "New purpose", Routing: RoutingLead,
			Lead: "ann"})
		// Switching to everyone routing clears any prior lead.
		saved, _, _ = testSave(t, s, made, "c3", "New purpose", testText(RoutingEveryone), nil)
		testSame(t, "settings after switching to everyone routing", saved, Settings{Purpose: "New purpose",
			Routing: RoutingEveryone})
	})
	t.Run("test_save_room_settings_accepts_auto_routing_with_no_lead", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		saved, _, _ := testSave(t, s, made, "c1", "Ship", testText(RoutingAuto), testText("ann"))
		testSame(t, "settings with auto routing", saved, Settings{Purpose: "Ship", Routing: RoutingAuto})
		latest, _ := testLatestPayload(t, s, "room", KindSettings, 0)
		testSame(t, "latest payload with auto routing", latest, Payload(saved))
	})
	t.Run("test_save_room_settings_validates_the_resolved_record_and_the_lead", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		lead := testText(RoutingLead)
		for _, bad := range []struct {
			what, purpose, notes string
			routing, lead        *string
			seated               []string
			words                string
		}{
			{"non-UTF-8 purpose", "\xff", "", nil, nil, []string{"ann"}, "Room settings must be valid UTF-8."},
			{"purpose over 500 chars", strings.Repeat("x", 501), "", nil, nil, []string{"ann"},
				"Room purpose cannot exceed 500 characters."},
			{"notes over 4096 bytes", "Ship", strings.Repeat("x", 4097), nil, nil, []string{"ann"}, "Room notes cannot exceed 4096 bytes."},
			{"unknown routing mode", "Ship", "", testText("some"), nil, []string{"ann"}, testRouting},
			{"lead routing without lead", "Ship", "", lead, nil, []string{"ann"}, "Lead routing requires a lead member."},
			{"lead routing with blank lead", "Ship", "", lead, testText("  "), []string{"ann"}, "Lead routing requires a lead member."},
			{"lead outside room", "Ship", "", lead, testText("cat"), []string{"ann"}, "Lead must be an active member of this room."},
			{"lead on roster without seat", "Ship", "", lead, testText("bob"), []string{"ann"},
				"Lead must be an active member of this room."},
			{"seated lead off roster", "Ship", "", lead, testText("zed"), []string{"ann", "zed"},
				"Lead must be an active member of this room."},
		} {
			_, _, _, err := s.SaveSettings(ctx, made.Binding(), "c1", bad.purpose, bad.notes, bad.routing, bad.lead, bad.seated)
			testRefused(t, "rejecting "+bad.what, err, ErrInvalid)
			testWords(t, "error message for "+bad.what, err, bad.words)
		}
		_, _, _, err := s.SaveSettings(ctx, made.Binding(), "c1", "Ship", "", lead, testText("bad id"), []string{"bad id"})
		testRefused(t, "rejecting lead id with whitespace", err, ErrInvalid)
		_, ok := testLatestPayload(t, s, "room", KindSettings, 0)
		testTrue(t, "no settings written after validation failures", !ok)
		stale := made.Binding()
		stale.Epoch = 2
		_, _, _, err = s.SaveSettings(ctx, stale, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "rejecting stale epoch", err, ErrAuthority)
		moved := made.Binding()
		moved.Authority = "install:other"
		_, _, _, err = s.SaveSettings(ctx, moved, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "rejecting wrong authority", err, ErrAuthority)
		unhosted := made.Binding()
		unhosted.Epoch = 0
		_, _, _, err = s.SaveSettings(ctx, unhosted, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "rejecting epoch 0", err, ErrInvalid)
		missing := made.Binding()
		missing.Room = "missing"
		_, _, _, err = s.SaveSettings(ctx, missing, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "rejecting missing room", err, ErrNoRoom)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "bad id", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "rejecting event id with whitespace", err, ErrInvalid)
		// Purpose is bounded by Unicode characters and notes by bytes after whitespace normalization.
		saved, _, _, err := s.SaveSettings(ctx, made.Binding(), "c-max", " "+strings.Repeat("é", MaxPurpose)+" ", "\n"+
			strings.Repeat("n", MaxNotes)+"\n", nil, nil, []string{"ann"})
		testOK(t, "saving settings at maximum bounds", err)
		testSame(t, "purpose at character limit", saved.Purpose, strings.Repeat("é", MaxPurpose))
		testSame(t, "notes at byte limit", len(saved.Notes), MaxNotes)
	})
	t.Run("test_a_retried_settings_save_returns_its_first_event_in_its_own_fields", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		first, written, _ := testSave(t, s, made, "c-notes", "Notes only", nil, nil)
		testSave(t, s, made, "c-lead", "Ship", testText(RoutingLead), testText("ann"))
		// Retries inherit omitted fields from the stored original event so later routing changes do not conflict.
		saved, again, replayed, err := s.SaveSettings(ctx, made.Binding(), "c-notes", "Notes only", "", nil, nil, nil)
		testOK(t, "retrying initial save", err)
		testTrue(t, "retry reports replayed=true", replayed)
		testDeep(t, "replayed event matches original", again, written)
		testSame(t, "replayed settings match original", saved, first)
		_, _, replayed, err = s.SaveSettings(ctx, made.Binding(), "c-notes", "Notes only", "", testText(RoutingEveryone), nil, nil)
		testOK(t, "retrying with explicit original routing", err)
		testTrue(t, "explicit retry reports replayed=true", replayed)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c-notes", "Other", "", nil, nil, nil)
		testRefused(t, "rejecting retry with different purpose", err, ErrEventTaken)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c-notes", "Notes only", "", testText(RoutingLead), testText("ann"),
			[]string{"ann"})
		testRefused(t, "rejecting retry with different routing", err, ErrEventTaken)
		said := testSay(t, s, made, "m1", "Hello.")
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), said.ID, "Ship", "", nil, nil, nil)
		testRefused(t, "rejecting settings save colliding with message ID", err, ErrEventTaken)
	})
	t.Run("test_a_retried_settings_save_replays_after_the_room_is_disbanded", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		_, written, _ := testSave(t, s, made, "c1", "Ship", testText(RoutingLead), testText("ann"))
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		// Idempotent replay succeeds even after disband because stored events are checked first.
		_, again, replayed, err := s.SaveSettings(ctx, made.Binding(), "c1", "Ship", "", testText(RoutingLead), testText("ann"),
			[]string{"ann"})
		testOK(t, "retrying save after disband", err)
		testTrue(t, "retry after disband reports replayed=true", replayed)
		testDeep(t, "replayed event after disband", again, written)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c2", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "rejecting new save after disband", err, ErrNoRoom)
	})
	t.Run("test_latest_event_payload_reads_the_newest_event_of_a_kind_before_a_sequence", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		_, ok := testLatestPayload(t, s, "room", KindSettings, 0)
		testTrue(t, "no settings payload before first save", !ok)
		_, one, _ := testSave(t, s, made, "c1", "one", nil, nil)
		testSay(t, s, made, "m1", "u1")
		_, two, _ := testSave(t, s, made, "c2", "two", nil, nil)
		latest, _ := testLatestPayload(t, s, "room", KindSettings, 0)
		testSame(t, "latest settings payload", latest, two.Payload)
		latest, _ = testLatestPayload(t, s, "room", KindSettings, two.Seq)
		testSame(t, "settings payload before second save", latest, one.Payload)
		_, ok = testLatestPayload(t, s, "room", KindSettings, one.Seq)
		testTrue(t, "no settings payload before first save seq", !ok)
		latest, _ = testLatestPayload(t, s, "room", KindMessage, 0)
		testDeep(t, "latest message payload", latest, Payload(Message{Thread: "main", Text: "u1"}))
		latest, _ = testLatestPayload(t, s, "room", KindCreation, 0)
		testDeep(t, "creation payload", latest, Payload(Creation{Name: "Room room", Members: []string{"ann", "bob"}}))
		// Queries for nonexistent rooms return ok=false without error.
		_, ok = testLatestPayload(t, s, "nope", KindSettings, 0)
		testTrue(t, "nonexistent room returns ok=false", !ok)
	})
	t.Run("unsaved room returns default settings", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		for _, room := range []string{"room", "missing"} {
			current, err := s.Settings(ctx, room)
			testOK(t, "reading default settings for "+room, err)
			testSame(t, "default settings for "+room, current, Settings{Routing: RoutingEveryone})
		}
		_, err := s.Settings(ctx, "bad id")
		testRefused(t, "rejecting room id with whitespace", err, ErrInvalid)
	})
	t.Run("system-only settings events", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		_, _, err := s.Append(t.Context(), Draft{Binding: made.Binding(), ID: "c1", Payload: Settings{Purpose: "Ship",
			Routing: RoutingEveryone}})
		testRefused(t, "rejecting direct settings event append", err, ErrInvalid)
		testWords(t, "error message for direct settings append", err, "A room.context_set event is generated by room state changes and cannot be appended directly.")
		testSame(t, "settings event actor kind", authorKind(KindSettings), ActorSystem)
		testSame(t, "membership event actor kind", authorKind(KindMembers), ActorSystem)
	})
}

// TestSettingsAndRosterPayloads validates check and Decode behavior on Settings and Membership payloads.
func TestSettingsAndRosterPayloads(t *testing.T) {
	testSame(t, "settings event kind", Settings{}.Kind(), "room.context_set")
	testSame(t, "membership event kind", Membership{}.Kind(), "room.members_changed")
	valid := Settings{Purpose: "Ship", Routing: RoutingLead, Lead: "ann"}
	testOK(t, "validating normalized settings", valid.check())
	for _, bad := range []struct {
		what    string
		payload Settings
		words   string
	}{
		{"purpose with surrounding spaces", Settings{Purpose: " Ship ", Routing: RoutingEveryone}, testUntrimmed},
		{"purpose with double spaces", Settings{Purpose: "Ship  it", Routing: RoutingEveryone}, testUntrimmed},
		{"notes with trailing space", Settings{Notes: "Friday ", Routing: RoutingEveryone}, testUntrimmed},
		{"lead set under everyone routing", Settings{Routing: RoutingEveryone, Lead: "ann"}, testUntrimmed},
		{"lead set under auto routing", Settings{Routing: RoutingAuto, Lead: "ann"}, testUntrimmed},
		{"empty routing mode", Settings{}, testRouting},
		{"lead routing without lead", Settings{Routing: RoutingLead}, "Lead routing requires a lead member."},
		{"purpose over 500 chars", Settings{Purpose: strings.Repeat("x", 501), Routing: RoutingEveryone},
			"Room purpose cannot exceed 500 characters."},
		{"notes over 4096 bytes", Settings{Notes: strings.Repeat("x", 4097), Routing: RoutingEveryone}, "Room notes cannot exceed 4096 bytes."},
		{"non-UTF-8 purpose", Settings{Purpose: "\xff", Routing: RoutingEveryone}, "Room settings must be valid UTF-8."},
	} {
		testWords(t, "rejecting settings with "+bad.what, bad.payload.check(), bad.words)
	}
	decoded, err := Decode(KindSettings, `{"purpose":"Ship","notes":"","routing":"lead","lead":"ann"}`)
	testOK(t, "decoding valid settings", err)
	testSame(t, "decoded settings payload", decoded, Payload(valid))
	_, err = Decode(KindSettings, `{"purpose":" Ship ","notes":"","routing":"everyone","lead":""}`)
	testWords(t, "decoding settings with untrimmed whitespace", err, testUntrimmed)
	for _, raw := range []string{`{"purpose":1}`, `{"purpose":`, `[]`} {
		_, err = Decode(KindSettings, raw)
		testWords(t, "decoding invalid settings JSON "+raw, err, "Invalid room.context_set event.")
	}
	_, err = Decode("room.unknown", `{}`)
	testRefused(t, "rejecting unknown event kind", err, ErrInvalid)

	roster := testMembers()
	remote := Member{ID: "rex", Handle: "rex", Peer: &Peer{Installation: "install:peer", Profile: "work", URL: "https://peer.example/p/work"}}
	edit := Membership{Previous: roster, Members: []Member{roster[0], remote}, Revision: 1}
	testOK(t, "validating membership change", edit.check())
	testOK(t, "validating membership change to empty roster", Membership{Previous: roster, Revision: 3}.check())
	trimmed := "Member IDs, handles, and names must have trimmed whitespace."
	crowd := make([]Member, MaxMembers+1)
	for i := range crowd {
		id := "m" + strings.Repeat("x", i)
		crowd[i] = Member{ID: id, Profile: "default", Handle: id}
	}
	for _, bad := range []struct {
		what  string
		edit  Membership
		words string
	}{
		{"revision 0", Membership{Previous: roster, Members: roster}, "A roster edit requires the 1-based base room revision."},
		{"name with surrounding space", Membership{Previous: roster, Members: []Member{{ID: "ann", Profile: "default", Handle: "ann",
			Name: " Ann"}}, Revision: 1}, trimmed},
		{"id with leading space", Membership{Previous: []Member{{ID: " ann", Profile: "default", Handle: "ann"}}, Revision: 1},
			trimmed},
		{"duplicate member id", Membership{Previous: roster, Members: []Member{roster[0], roster[0]}, Revision: 1},
			"Member ann is listed twice. Member IDs must be unique within a room."},
		{"remote member with local profile", Membership{Members: []Member{{ID: "rex", Profile: "work", Handle: "rex",
			Peer: remote.Peer}}, Revision: 1}, "Remote member rex cannot specify a local profile."},
		{"member count exceeding limit", Membership{Members: crowd, Revision: 1}, "A room can have at most 128 members."},
	} {
		testWords(t, "rejecting membership edit with "+bad.what, bad.edit.check(), bad.words)
	}
	testRefused(t, "rejecting member id with space", Membership{Members: []Member{{ID: "bad id",
		Profile: "default", Handle: "bad"}}, Revision: 1}.check(), ErrInvalid)
	encoded, err := json.Marshal(edit)
	testOK(t, "marshaling membership event", err)
	decoded, err = Decode(KindMembers, string(encoded))
	testOK(t, "decoding membership event", err)
	testDeep(t, "decoded membership event", decoded, Payload(edit))
	_, err = Decode(KindMembers, `{"previous":[],"members":[],"revision":0}`)
	testWords(t, "decoding membership event at revision 0", err, "A roster edit requires the 1-based base room revision.")
	_, err = Decode(KindMembers, `[]`)
	testWords(t, "decoding non-object membership event", err, "Invalid room.members_changed event.")
}

// TestRoutingPayloads validates Routed, Assignment, and routing Work payloads alongside snapshot projection for continued threads.
func TestRoutingPayloads(t *testing.T) {
	testSame(t, "routed event kind", Routed{}.Kind(), "room.routed")
	testSame(t, "assignment event kind", Assignment{}.Kind(), "room.assignment")
	testSame(t, "routed event actor kind", authorKind(KindRouted), ActorHost)
	testSame(t, "assignment event actor kind", authorKind(KindAssignment), ActorHost)
	task := "dtask:" + strings.Repeat("0", 48)
	crowd := make([]string, MaxMembers+1)
	for i := range crowd {
		crowd[i] = "m" + strings.Repeat("x", i)
	}
	seats := "A room can have at most 128 members."
	twice := "Member ann is listed twice."

	picked := Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann", "bob"}}
	everyone := Routed{Discussion: "user:m1", Thread: "main", Members: []string{}, Everyone: true}
	failed := Routed{Discussion: "user:m1", Thread: "main", Members: []string{}, Everyone: true, Fallback: true}
	for _, valid := range []Routed{picked, everyone, failed} {
		testOK(t, "validating routed event", valid.check())
		encoded, err := json.Marshal(valid)
		testOK(t, "marshaling routed event", err)
		decoded, err := Decode(KindRouted, string(encoded))
		testOK(t, "decoding routed event", err)
		testDeep(t, "decoded routed event", decoded, Payload(valid))
	}
	either := "Routed events must target specific members or everyone, and fallback routing must target everyone."
	for _, bad := range []struct {
		what  string
		said  Routed
		words string
	}{
		{"nil members list", Routed{Discussion: "user:m1", Thread: "main", Everyone: true},
			"Routed events require a members slice (empty when everyone receives the message)."},
		{"members and everyone both set", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann"}, Everyone: true}, either},
		{"no targets", Routed{Discussion: "user:m1", Thread: "main", Members: []string{}}, either},
		{"fallback with specific members", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann"}, Fallback: true}, either},
		{"duplicate member", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann", "bob", "ann"}}, twice},
		{"excess members", Routed{Discussion: "user:m1", Thread: "main", Members: crowd}, seats},
	} {
		testWords(t, "rejecting routed event with "+bad.what, bad.said.check(), bad.words)
	}
	for _, bad := range []struct {
		what string
		said Routed
	}{
		{"missing discussion", Routed{Thread: "main", Members: []string{}, Everyone: true}},
		{"untrimmed thread", Routed{Discussion: "user:m1", Thread: " main", Members: []string{}, Everyone: true}},
		{"invalid member id", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"bad id"}}},
	} {
		testRefused(t, "rejecting routed event with "+bad.what, bad.said.check(), ErrInvalid)
	}
	_, err := Decode(KindRouted, `{"discussion":"user:m1","thread":"main","members":null,"everyone":true,"fallback":true}`)
	testWords(t, "decoding routed event with null members", err,
		"Routed events require a members slice (empty when everyone receives the message).")
	_, err = Decode(KindRouted, `[]`)
	testWords(t, "decoding non-object routed event", err, "Invalid room.routed event.")

	given := Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{"bob", "ann"}}
	alone := Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{"ann"}, Fallback: true}
	itself := Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{"ann"}}
	for _, valid := range []Assignment{given, alone, itself} {
		testOK(t, "validating assignment event", valid.check())
		encoded, err := json.Marshal(valid)
		testOK(t, "marshaling assignment event", err)
		decoded, err := Decode(KindAssignment, string(encoded))
		testOK(t, "decoding assignment event", err)
		testDeep(t, "decoded assignment event", decoded, Payload(valid))
	}
	nobody := "Lead assignment must target at least one member."
	unpicked := "Fallback lead assignment must target only the lead."
	for _, bad := range []struct {
		what  string
		said  Assignment
		words string
	}{
		{"nil members list", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann"}, nobody},
		{"empty members list", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{}}, nobody},
		{"fallback targeting another member", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann",
			Members: []string{"bob"}, Fallback: true}, unpicked},
		{"fallback targeting lead plus another", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann",
			Members: []string{"ann", "bob"}, Fallback: true}, unpicked},
		{"duplicate member", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "bob",
			Members: []string{"ann", "ann"}}, twice},
		{"excess members", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: crowd},
			seats},
	} {
		testWords(t, "rejecting assignment event with "+bad.what, bad.said.check(), bad.words)
	}
	for _, bad := range []struct {
		what string
		said Assignment
	}{
		{"missing discussion", Assignment{Thread: "main", Task: task, Lead: "ann", Members: []string{"ann"}}},
		{"missing thread", Assignment{Discussion: "user:m1", Task: task, Lead: "ann", Members: []string{"ann"}}},
		{"missing task", Assignment{Discussion: "user:m1", Thread: "main", Lead: "ann", Members: []string{"ann"}}},
		{"missing lead", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Members: []string{"ann"}}},
		{"untrimmed lead", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann ",
			Members: []string{"ann"}}},
		{"invalid member id", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann",
			Members: []string{"bad id"}}},
	} {
		testRefused(t, "rejecting assignment event with "+bad.what, bad.said.check(), ErrInvalid)
	}
	_, err = Decode(KindAssignment, `{"discussion":"user:m1","thread":"main","task":"`+task+`","lead":"ann","members":[],"fallback":false}`)
	testWords(t, "decoding assignment event with empty members", err, nobody)
	_, err = Decode(KindAssignment, `{"members":"ann"}`)
	testWords(t, "decoding assignment event with invalid members field", err, "Invalid room.assignment event.")

	routing := Work{Member: "ann", Discussion: "user:m1", Source: 5, Prompt: "Pick who takes it.", Input: Input{Watermark: 4}, Seen: 4,
		Routing: true}
	testOK(t, "validating routing task work", routing.check())
	shaped := "A routing task must be the lead's first reply read up to Source-1 with no inputs or files."
	for _, bad := range []struct {
		what   string
		change func(w *Work)
	}{
		{"non-zero index", func(w *Work) { w.Index = 1 }},
		{"non-zero round", func(w *Work) { w.Round = 1 }},
		{"seen at source", func(w *Work) { w.Seen, w.Input.Watermark = 5, 5 }},
		{"seen before source-1", func(w *Work) { w.Seen, w.Input.Watermark = 3, 3 }},
		{"mismatched input watermark", func(w *Work) { w.Input.Watermark = 3 }},
		{"non-empty input seqs", func(w *Work) { w.Input.Seqs = []int64{5} }},
		{"attached files", func(w *Work) {
			w.Files = []Bound{{File: File{ID: "f1", Kind: "document", Name: "a.txt"}, Event: "user:m1"}}
		}},
		{"source at seq 1", func(w *Work) { w.Source, w.Seen, w.Input.Watermark = 1, 0, 0 }},
	} {
		changed := routing
		bad.change(&changed)
		testWords(t, "rejecting routing task with "+bad.what, changed.check(), shaped)
	}
	ordinary := routing
	ordinary.Routing = false
	testWords(t, "rejecting reply task without inputs", ordinary.check(), "A reply task requires between 1 and 128 input messages.")
	ordinary.Input.Seqs = []int64{5}
	testWords(t, "rejecting reply task with seen below source", ordinary.check(), "Seen position must cover the source message and all input messages.")
	ordinary.Input.Seqs, ordinary.Input.Watermark = []int64{3}, 2
	testWords(t, "rejecting reply task with watermark below source", ordinary.check(), "Seen position must cover the source message and all input messages.")
	// Omit the routing field on normal tasks to preserve task ID and work digest compatibility.
	encoded, _, err := ordinary.encoded()
	testOK(t, "encoding normal task work", err)
	testTrue(t, "normal task omits routing flag", !strings.Contains(encoded, `"routing"`))
	encoded, _, err = routing.encoded()
	testOK(t, "encoding routing task work", err)
	testTrue(t, "routing task includes routing flag", strings.Contains(encoded, `"routing":true`))

	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "talk")
	asked := testSay(t, s, found, "m1", "Who takes this?")
	routed := testTell(t, s, found, "droute:"+asked.ID, Routed{Discussion: asked.ID, Thread: "main", Members: []string{"bob"}})
	testSame(t, "routed event actor", routed.Actor, Actor{Kind: ActorHost, ID: found.Authority})
	assigned := testTell(t, s, found, "dassign:0", Assignment{Discussion: asked.ID, Thread: "main", Task: task, Lead: "ann",
		Members: []string{"bob"}})
	testSame(t, "assignment event actor", assigned.Actor, Actor{Kind: ActorHost, ID: found.Authority})
	_, _, err = s.Append(ctx, Draft{Binding: found.Binding(), ID: "droute:other", Actor: Actor{Kind: ActorUser, ID: "local"},
		Payload: Routed{Discussion: asked.ID, Thread: "main", Members: []string{}, Everyone: true}})
	testRefused(t, "rejecting user-authored routed event", err, ErrInvalid)
	_, _, err = s.Append(ctx, Draft{Binding: found.Binding(), ID: "dassign:1", Payload: Assignment{Discussion: asked.ID, Thread: "main",
		Task: task, Lead: "ann", Members: []string{}}})
	testWords(t, "rejecting assignment event without members", err, nobody)
	page, err := s.Events(ctx, "talk", asked.Seq, 2, false)
	testOK(t, "reading routing events from log", err)
	testDeep(t, "routing payloads read from log", []Payload{page.Events[0].Payload, page.Events[1].Payload}, []Payload{routed.Payload,
		assigned.Payload})
	snapshot := func(what string) Snapshot {
		t.Helper()
		shot, err := s.Snapshot(ctx, "talk")
		testOK(t, "reading snapshot "+what, err)
		return shot
	}
	testDeep(t, "snapshot includes routing events", testIDs(snapshot("with routing events").Events),
		[]string{asked.ID, routed.ID, assigned.ID})
	testTell(t, s, found, "dactivity:1", Activity{Discussion: asked.ID, Thread: "main", Status: ActivityBounded, Reason: "max_rounds"})
	testSame(t, "thread cleared when bounded", snapshot("after bound").Thread, "")
	again := testTell(t, s, found, "dcontinue:1", Continuation{Discussion: asked.ID, Thread: "main", Grant: 1})
	testDeep(t, "snapshot after continuation preserves routing events", testIDs(snapshot("after continuation").Events), []string{asked.ID, routed.ID, assigned.ID, again.ID})
}

// TestRouterClaims verifies single-owner router claim exclusivity, expiration takeover, release, and input validation.
func TestRouterClaims(t *testing.T) {
	t.Run("test_a_router_call_claim_has_one_holder_until_it_expires_or_is_released", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		other := New(s.config, s.host)
		t.Cleanup(func() { other.Close() })
		until := time.Now().Add(time.Hour)
		claim := func(store *Store, room, discussion, owner string) bool {
			t.Helper()
			held, err := store.ClaimRouter(ctx, room, discussion, owner, until)
			testOK(t, "claiming router lock for "+owner, err)
			return held
		}
		testTrue(t, "initial router claim succeeds", claim(s, "room", "user:m1", "a"))
		testSame(t, "stored claim expiry", testValue[int64](t, s, `SELECT expires_at FROM router_claims WHERE room_id = 'room' AND `+
			`discussion = 'user:m1'`), until.UnixMilli())
		testTrue(t, "second store observes existing claim", !claim(other, "room", "user:m1", "b"))
		testTrue(t, "same owner does not re-acquire active claim", !claim(s, "room", "user:m1", "a"))
		testTrue(t, "independent discussion claim succeeds", claim(s, "room", "user:m2", "b"))
		testTrue(t, "independent room claim succeeds", claim(s, "room-2", "user:m1", "b"))
		testOK(t, "release by non-owner is a no-op", s.ReleaseRouter(ctx, "room", "user:m1", "b"))
		testTrue(t, "claim remains held after non-owner release", !claim(other, "room", "user:m1", "b"))
		testExec(t, s, `UPDATE router_claims SET expires_at = ? WHERE room_id = 'room' AND discussion = 'user:m1'`, testPast())
		testTrue(t, "expired claim is acquired by new owner", claim(other, "room", "user:m1", "b"))
		testSame(t, "new claim owner recorded", testValue[string](t, s, `SELECT owner FROM router_claims WHERE room_id = `+
			`'room' AND discussion = 'user:m1'`), "b")
		testOK(t, "owner releases claim", other.ReleaseRouter(ctx, "room", "user:m1", "b"))
		testSame(t, "no claims left after release", testValue[int](t, s, `SELECT COUNT(*) FROM router_claims WHERE `+
			`room_id = 'room' AND discussion = 'user:m1'`), 0)
		testTrue(t, "claim succeeds after release", claim(s, "room", "user:m1", "c"))
	})
	t.Run("router claim parameter validation", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		until := time.Now().Add(time.Hour)
		for _, bad := range []struct{ what, room, discussion, owner string }{
			{"room id with space", "bad id", "user:m1", "a"},
			{"discussion id with whitespace", "room", " user:m1 ", "a"},
			{"empty owner", "room", "user:m1", ""},
		} {
			_, err := s.ClaimRouter(ctx, bad.room, bad.discussion, bad.owner, until)
			testRefused(t, "rejecting router claim with "+bad.what, err, ErrInvalid)
		}
		testRefused(t, "rejecting router release for invalid room id", s.ReleaseRouter(ctx, "bad id", "user:m1", "a"), ErrInvalid)
	})
}

// TestGrantRevokeBounds verifies queued revocation quotas, grant digests, and hard expiry parsing.
func TestGrantRevokeBounds(t *testing.T) {
	testSame(t, "per-member queued revocation limit", owedPerMember, 4)
	testSame(t, "total queued revocation limit", owedTotal, 512)
	// Seat grants remain pollable up to 31 days (horizon), bounding revocation retry duration.
	testSame(t, "revocation retention horizon", owedHorizon, 31*24*time.Hour)
	testSame(t, "empty grant digest", GrantDigest(""), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	testSame(t, "digest for grant abc", GrantDigest("abc"), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")
	now := time.UnixMilli(1_000_000)
	fallback := now.Add(owedHorizon)
	encode := base64.RawURLEncoding.EncodeToString
	token := func(claims string) string {
		return encode([]byte(claims)) + "." + encode([]byte("sign"))
	}
	padded := base64.URLEncoding.EncodeToString([]byte(`{"expires":5000,"horizon":9000}`)) + "." +
		base64.URLEncoding.EncodeToString([]byte("sign"))
	for _, grant := range []struct {
		what, grant string
		want        time.Time
	}{
		{"grant with horizon", token(`{"expires":5000,"horizon":9000}`), time.UnixMilli(9000)},
		{"grant without horizon", token(`{"expires":5000}`), time.UnixMilli(5000)},
		{"padded base64 grant", padded, time.UnixMilli(9000)},
		{"grant without dot separator", "abc", fallback},
		{"non-base64 claims", "!!!." + encode([]byte("sign")), fallback},
		{"non-base64 signature", encode([]byte(`{"expires":5000}`)) + ".!!!", fallback},
		{"non-object JSON claims", token(`[5000]`), fallback},
		{"claims missing expires", token(`{"horizon":9000}`), fallback},
		{"null expires", token(`{"expires":null}`), fallback},
		{"null horizon", token(`{"expires":5000,"horizon":null}`), fallback},
		{"string expires", token(`{"expires":"5000"}`), fallback},
	} {
		if got := HardExpiry(grant.grant, now); !got.Equal(grant.want) {
			t.Errorf("hard expiry for %s: expected %v, got %v", grant.what, grant.want, got)
		}
	}
}

// TestClaimed verifies Claimed lookup semantics across local, promoted, demoted, and disbanded rooms.
func TestClaimed(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	self, err := s.Authority(ctx)
	testOK(t, "reading store authority", err)
	local := testRoom(t, s, "local")
	_, ok, err := s.Claimed(ctx, "local", false)
	testOK(t, "querying claim for locally created room", err)
	testTrue(t, "locally created room has no claim event", !ok)
	testShared(t, s, "copy")
	promoted, err := s.Promote(ctx, "copy", "The home went away.", "")
	testOK(t, "promoting replica", err)
	claim, ok, err := s.Claimed(ctx, "copy", false)
	testOK(t, "querying claim for promoted room", err)
	testTrue(t, "promoted room has claim event", ok)
	testSame(t, "claim event id", claim.ID, "system:authority-claimed:2")
	testSame(t, "claim event seq", claim.Seq, promoted.Latest)
	testSame(t, "claim event epoch", claim.Epoch, 2)
	testSame(t, "claim event actor", claim.Actor, handover())
	testSame(t, "claim event payload", claim.Payload, Payload(Claim{Previous: "install:home", Authority: self, Epoch: 2, Promoted: true,
		Reason: "The home went away."}))
	_, err = s.Demote(ctx, "copy", "install:third", 3)
	testOK(t, "demoting promoted room", err)
	_, ok, err = s.Claimed(ctx, "copy", false)
	testOK(t, "querying claim after demotion", err)
	testTrue(t, "epoch-2 claim ignored at epoch 3", !ok)
	testShared(t, s, "kept")
	kept, err := s.Promote(ctx, "kept", "", "")
	testOK(t, "promoting second replica", err)
	_, err = s.Disband(ctx, kept.Binding())
	testOK(t, "disbanding promoted room", err)
	_, err = s.Disband(ctx, local.Binding())
	testOK(t, "disbanding local room", err)
	_, ok, err = s.Claimed(ctx, "kept", true)
	testOK(t, "querying claim for disbanded room with disbanded=true", err)
	testTrue(t, "disbanded promoted room retains claim event", ok)
	_, _, err = s.Claimed(ctx, "kept", false)
	testRefused(t, "querying claim for disbanded room with disbanded=false", err, ErrNoRoom)
	_, ok, err = s.Claimed(ctx, "local", true)
	testOK(t, "querying claim for disbanded local room", err)
	testTrue(t, "disbanded local room has no claim event", !ok)
	_, _, err = s.Claimed(ctx, "missing", false)
	testRefused(t, "querying claim for missing room", err, ErrNoRoom)
	_, _, err = s.Claimed(ctx, "bad id", false)
	testRefused(t, "querying claim for invalid room id", err, ErrInvalid)
}

// TestRoomTextsTrimLikeUpstream verifies that identifiers, names, and settings strip ASCII separator controls (0x1c-0x1f) matching Python str.strip/str.split semantics.
func TestRoomTextsTrimLikeUpstream(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	members := testMembers()
	members[0].Name = "\x1fAnn\x1c"
	made, fresh, err := s.Create(ctx, Spec{ID: "\x1croom\x1d", Name: "\x1eRoom\x1f", Members: members})
	testOK(t, "creating room with separator control characters", err)
	testTrue(t, "created room is new", fresh)
	testSame(t, "trimmed room id", made.ID, "room")
	testSame(t, "trimmed room name", made.Name, "Room")
	testSame(t, "trimmed member name", made.Members[0].Name, "Ann")
	saved, written, _, err := s.SaveSettings(ctx, made.Binding(), "c1", "\x1fShip\x1c\x1dthe release\x1e", "\x1c Friday \x1f",
		testText(RoutingLead), testText("\x1fann\x1c"), []string{"ann"})
	testOK(t, "saving settings with separator control characters", err)
	record := Settings{Purpose: "Ship the release", Notes: "Friday", Routing: RoutingLead, Lead: "ann"}
	testSame(t, "normalized settings", saved, record)
	testSame(t, "settings event payload", written.Payload, Payload(record))
	_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c2", "Ship", "", testText(RoutingLead), testText("\x1c\x1f"), []string{"ann"})
	testRefused(t, "rejecting separator-only lead", err, ErrInvalid)
}

// testKindIndex returns the indexed column names of events_kind in ordinal order.
func testKindIndex(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	testOK(t, "reading columns of events_kind index", s.read(t.Context(), func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(t.Context(), `SELECT name FROM pragma_index_info('events_kind') ORDER BY seqno`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			out = append(out, name)
		}
		return rows.Err()
	}))
	return out
}

// TestTheLogHasItsKindIndex verifies that events_kind exists, serves LatestPayload queries, and is recreated if missing when reopening the database.
func TestTheLogHasItsKindIndex(t *testing.T) {
	cfg, host, _ := testHome(t)
	ctx := t.Context()
	first := New(cfg, host)
	t.Cleanup(func() { first.Close() })
	made := testRoom(t, first, "room")
	testSave(t, first, made, "c1", "Ship", nil, nil)
	testDeep(t, "events_kind index columns", testKindIndex(t, first), []string{"room_id", "kind", "seq"})
	var plan []string
	testOK(t, "explaining LatestPayload query plan", first.read(ctx, func(q sqlitex.Querier) error {
		plan = nil
		rows, err := q.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT payload FROM events WHERE room_id = ? AND kind = ? ORDER BY seq DESC LIMIT 1`,
			"room", KindSettings)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int64
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				return err
			}
			plan = append(plan, detail)
		}
		return rows.Err()
	}))
	testTrue(t, "LatestPayload query uses events_kind index", slices.ContainsFunc(plan, func(step string) bool {
		return strings.Contains(step, "events_kind")
	}))
	testExec(t, first, `DROP INDEX events_kind`)
	testOK(t, "closing first store", first.Close())
	second := New(cfg, host)
	t.Cleanup(func() { second.Close() })
	testDeep(t, "recreated events_kind index columns", testKindIndex(t, second), []string{"room_id", "kind", "seq"})
	latest, ok, err := second.LatestPayload(ctx, "room", KindSettings, 0)
	testOK(t, "reading latest settings after reopening", err)
	testTrue(t, "settings event preserved across reopen", ok)
	testSame(t, "latest settings payload after reopen", latest, Payload(Settings{Purpose: "Ship", Routing: RoutingEveryone}))
}

// TestCausesKindsAndStatusesAreClassified verifies parent causes for errors.Is, the actor kind that writes each event kind, the
// reserve kinds, the task statuses, and the shared names of shortened tools.
func TestCausesKindsAndStatusesAreClassified(t *testing.T) {
	for _, c := range []struct {
		err, target error
		want        bool
	}{
		{ErrExpired, ErrNoRoom, true}, {ErrNoRoom, ErrExpired, false}, {ErrFiles, ErrChanged, true}, {ErrMembersChanged, ErrChanged, true},
		{ErrQuota, ErrFile, true}, {ErrDamaged, ErrFile, true}, {ErrNoFile, ErrFile, true}, {ErrFileTaken, ErrFile, true},
		{ErrReauthorize, ErrGrant, true}, {ErrGap, ErrInvalid, true}, {ErrMemberPeer, ErrInvalid, true}, {ErrRegression, ErrAuthority, true},
		{ErrOwedFull, ErrFull, true}, {ErrQuota, ErrChanged, false}, {ErrFull, ErrOwedFull, false},
		{ErrUncopied, ErrNoRoom, true}, {ErrUncopied, ErrExpired, false}, {ErrExpired, ErrUncopied, false},
	} {
		testSame(t, c.err.Error()+" is "+c.target.Error(), errors.Is(c.err, c.target), c.want)
	}
	for kind, want := range map[string]string{KindMessage: ActorUser, KindReply: ActorMember, KindStart: ActorHost, KindHalt: ActorHost,
		KindOutage: ActorHost, KindTools: ActorHost, KindCreation: ActorSystem, KindLoss: ActorSystem, KindClaim: ActorSystem, "room.unknown": ""} {
		testSame(t, "actor kind writing "+kind, authorKind(kind), want)
	}
	testTrue(t, "a stop request is written from the reserve", control(KindHalt) && !control(KindMessage))
	for _, status := range []string{Queued, Running, Stopping, Indeterminate, Deferred, Settled, Failed, Cancelled} {
		testTrue(t, "known task status "+status, knownStatus(status))
	}
	testTrue(t, "unknown task status", !knownStatus("paused"))
	shortenedName := "mcp__" + strings.Repeat("s", 50) + "_1a2b3c4d"
	testSame(t, "shared name of a shortened tool", SharedTool(shortenedName), "mcp__tool")
	testSame(t, "shared name of a namespaced tool", SharedTool("mcp__server__read"), "mcp__read")
	testSame(t, "shared name of a plain tool", SharedTool("terminal"), "terminal")
}
