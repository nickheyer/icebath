package room

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The words that a settings check gives for a record with untrimmed text or a stray lead, and for an unknown routing mode
const (
	testUntrimmed = "Room settings are stored with their spaces trimmed and with a lead only under lead routing."
	testRouting   = "A room routes messages to everyone, to its lead, or automatically."
)

// testText returns a pointer to the text, for the routing mode and the lead that a settings save leaves out with nil
func testText(text string) *string {
	return &text
}

// testSave saves settings for the room under the event id with ann seated and empty notes, and stops the test when the save fails
func testSave(t *testing.T, s *Store, found Room, event, purpose string, routing, lead *string) (Settings, Event, bool) {
	t.Helper()
	saved, written, replayed, err := s.SaveSettings(t.Context(), found.Binding(), event, purpose, "", routing, lead, []string{"ann"})
	testOK(t, "saving the room settings under "+event, err)
	return saved, written, replayed
}

// testLatestPayload reads the payload in the newest event with the kind below the seq given, and reports whether the log has such an
// event
func testLatestPayload(t *testing.T, s *Store, room, kind string, before int64) (Payload, bool) {
	t.Helper()
	payload, ok, err := s.LatestPayload(t.Context(), room, kind, before)
	testOK(t, "reading the newest "+kind+" payload", err)
	return payload, ok
}

// SaveSettings writes one room.context_set event with the resolved record, keeps the routing a save leaves out, checks the record and
// the lead, and replays a retry from its own first event. Each subtest that ports an upstream case carries the upstream test name from
// tests/contracts/gateway/test_hosted_room_log_contract.py
func TestRoomSettings(t *testing.T) {
	t.Run("test_save_room_settings_appends_one_settings_event_with_the_resolved_record", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		saved, written, replayed, err := s.SaveSettings(ctx, made.Binding(), "c1", "  Ship   the release ", " Friday \n", nil, nil,
			[]string{"ann"})
		testOK(t, "saving the first room settings", err)
		record := Settings{Purpose: "Ship the release", Notes: "Friday", Routing: RoutingEveryone}
		testSame(t, "the resolved settings", saved, record)
		testTrue(t, "a first save is new", !replayed)
		testSame(t, "the settings event seq after the creation event", written.Seq, 2)
		testSame(t, "the settings event kind", written.Kind(), KindSettings)
		testSame(t, "the settings event author", written.Actor, system())
		testSame(t, "the settings event epoch", written.Epoch, 1)
		testSame(t, "the settings event payload", written.Payload, Payload(record))
		latest, ok := testLatestPayload(t, s, "room", KindSettings, 0)
		testTrue(t, "the log has a settings event", ok)
		testSame(t, "the newest settings payload", latest, Payload(record))
		current, err := s.Settings(ctx, "room")
		testOK(t, "reading the room settings", err)
		testSame(t, "the room settings", current, record)
		stored, ok, err := s.Event(ctx, "room", "c1", false)
		testOK(t, "reading the settings event by id", err)
		testTrue(t, "the settings event is in the log", ok)
		testDeep(t, "the settings event read by id", stored, written)
	})
	t.Run("test_save_room_settings_keeps_the_routing_a_save_omits", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		saved, _, _ := testSave(t, s, made, "c1", "Ship", testText(RoutingLead), testText("ann"))
		testSame(t, "the settings with lead routing", saved, Settings{Purpose: "Ship", Routing: RoutingLead, Lead: "ann"})
		// The routing mode and the lead that a save leaves out come from the newest settings event inside the write
		saved, _, _ = testSave(t, s, made, "c2", "New purpose", nil, nil)
		testSame(t, "the settings after a save without routing", saved, Settings{Purpose: "New purpose", Routing: RoutingLead,
			Lead: "ann"})
		// Everyone routing never keeps a lead
		saved, _, _ = testSave(t, s, made, "c3", "New purpose", testText(RoutingEveryone), nil)
		testSame(t, "the settings after a switch to everyone routing", saved, Settings{Purpose: "New purpose",
			Routing: RoutingEveryone})
	})
	t.Run("test_save_room_settings_accepts_auto_routing_with_no_lead", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		saved, _, _ := testSave(t, s, made, "c1", "Ship", testText(RoutingAuto), testText("ann"))
		testSame(t, "the settings with auto routing", saved, Settings{Purpose: "Ship", Routing: RoutingAuto})
		latest, _ := testLatestPayload(t, s, "room", KindSettings, 0)
		testSame(t, "the newest settings payload with auto routing", latest, Payload(saved))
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
			{"a purpose that is not text", "\xff", "", nil, nil, []string{"ann"}, "Room settings are text."},
			{"a purpose over 500 characters", strings.Repeat("x", 501), "", nil, nil, []string{"ann"},
				"A room purpose has 500 characters at most."},
			{"notes over 4096 bytes", "Ship", strings.Repeat("x", 4097), nil, nil, []string{"ann"}, "Room notes take 4096 bytes at most."},
			{"an unknown routing mode", "Ship", "", testText("some"), nil, []string{"ann"}, testRouting},
			{"lead routing without a lead", "Ship", "", lead, nil, []string{"ann"}, "Lead routing needs a lead member."},
			{"lead routing with a blank lead", "Ship", "", lead, testText("  "), []string{"ann"}, "Lead routing needs a lead member."},
			{"a lead outside the room", "Ship", "", lead, testText("cat"), []string{"ann"}, "The lead must be a member of this room."},
			{"a lead on the roster without a seat", "Ship", "", lead, testText("bob"), []string{"ann"},
				"The lead must be a member of this room."},
			{"a seated lead off the roster", "Ship", "", lead, testText("zed"), []string{"ann", "zed"},
				"The lead must be a member of this room."},
		} {
			_, _, _, err := s.SaveSettings(ctx, made.Binding(), "c1", bad.purpose, bad.notes, bad.routing, bad.lead, bad.seated)
			testRefused(t, "saving settings with "+bad.what, err, ErrInvalid)
			testWords(t, "the refusal for "+bad.what, err, bad.words)
		}
		_, _, _, err := s.SaveSettings(ctx, made.Binding(), "c1", "Ship", "", lead, testText("bad id"), []string{"bad id"})
		testRefused(t, "saving settings with a lead id that has a space", err, ErrInvalid)
		_, ok := testLatestPayload(t, s, "room", KindSettings, 0)
		testTrue(t, "the log has no settings event after the refused saves", !ok)
		stale := made.Binding()
		stale.Epoch = 2
		_, _, _, err = s.SaveSettings(ctx, stale, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "saving settings at a stale epoch", err, ErrAuthority)
		moved := made.Binding()
		moved.Authority = "install:other"
		_, _, _, err = s.SaveSettings(ctx, moved, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "saving settings for another host", err, ErrAuthority)
		unhosted := made.Binding()
		unhosted.Epoch = 0
		_, _, _, err = s.SaveSettings(ctx, unhosted, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "saving settings at epoch 0", err, ErrInvalid)
		missing := made.Binding()
		missing.Room = "missing"
		_, _, _, err = s.SaveSettings(ctx, missing, "c1", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "saving settings for a missing room", err, ErrNoRoom)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "bad id", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "saving settings under an event id that has a space", err, ErrInvalid)
		// The limits count characters for the purpose and bytes for the notes, after the spaces are collapsed and trimmed
		saved, _, _, err := s.SaveSettings(ctx, made.Binding(), "c-max", " "+strings.Repeat("é", MaxPurpose)+" ", "\n"+
			strings.Repeat("n", MaxNotes)+"\n", nil, nil, []string{"ann"})
		testOK(t, "saving settings at both limits", err)
		testSame(t, "the purpose at the character limit", saved.Purpose, strings.Repeat("é", MaxPurpose))
		testSame(t, "the notes at the byte limit", len(saved.Notes), MaxNotes)
	})
	t.Run("test_a_retried_settings_save_returns_its_first_event_in_its_own_fields", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		first, written, _ := testSave(t, s, made, "c-notes", "Notes only", nil, nil)
		testSave(t, s, made, "c-lead", "Ship", testText(RoutingLead), testText("ann"))
		// A retry resolves the fields it leaves out from its own first event, so it replays after a routing change
		saved, again, replayed, err := s.SaveSettings(ctx, made.Binding(), "c-notes", "Notes only", "", nil, nil, nil)
		testOK(t, "retrying the first save", err)
		testTrue(t, "the retry replays", replayed)
		testDeep(t, "the event the retry returns", again, written)
		testSame(t, "the settings the retry returns", saved, first)
		_, _, replayed, err = s.SaveSettings(ctx, made.Binding(), "c-notes", "Notes only", "", testText(RoutingEveryone), nil, nil)
		testOK(t, "retrying with the routing mode given in full", err)
		testTrue(t, "the retry with the routing mode given replays", replayed)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c-notes", "Other", "", nil, nil, nil)
		testRefused(t, "retrying with another purpose", err, ErrEventTaken)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c-notes", "Notes only", "", testText(RoutingLead), testText("ann"),
			[]string{"ann"})
		testRefused(t, "retrying with another routing mode", err, ErrEventTaken)
		said := testSay(t, s, made, "m1", "Hello.")
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), said.ID, "Ship", "", nil, nil, nil)
		testRefused(t, "saving settings under the id for a message", err, ErrEventTaken)
	})
	t.Run("test_a_retried_settings_save_replays_after_the_room_is_disbanded", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		_, written, _ := testSave(t, s, made, "c1", "Ship", testText(RoutingLead), testText("ann"))
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		// The stored event is read before the room, so an exact retry replays after the disband
		_, again, replayed, err := s.SaveSettings(ctx, made.Binding(), "c1", "Ship", "", testText(RoutingLead), testText("ann"),
			[]string{"ann"})
		testOK(t, "retrying the save after the disband", err)
		testTrue(t, "the retry after the disband replays", replayed)
		testDeep(t, "the event the retry after the disband returns", again, written)
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c2", "Ship", "", nil, nil, []string{"ann"})
		testRefused(t, "a new save after the disband", err, ErrNoRoom)
	})
	t.Run("test_latest_event_payload_reads_the_newest_event_of_a_kind_before_a_sequence", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		_, ok := testLatestPayload(t, s, "room", KindSettings, 0)
		testTrue(t, "a room without settings has no settings event", !ok)
		_, one, _ := testSave(t, s, made, "c1", "one", nil, nil)
		testSay(t, s, made, "m1", "u1")
		_, two, _ := testSave(t, s, made, "c2", "two", nil, nil)
		latest, _ := testLatestPayload(t, s, "room", KindSettings, 0)
		testSame(t, "the newest settings payload", latest, two.Payload)
		latest, _ = testLatestPayload(t, s, "room", KindSettings, two.Seq)
		testSame(t, "the settings payload below the second save", latest, one.Payload)
		_, ok = testLatestPayload(t, s, "room", KindSettings, one.Seq)
		testTrue(t, "below the first save the log has no settings event", !ok)
		latest, _ = testLatestPayload(t, s, "room", KindMessage, 0)
		testDeep(t, "the newest message payload", latest, Payload(Message{Thread: "main", Text: "u1"}))
		latest, _ = testLatestPayload(t, s, "room", KindCreation, 0)
		testDeep(t, "the creation payload", latest, Payload(Creation{Name: "Room room", Members: []string{"ann", "bob"}}))
		// The read needs no room row, so a room the store does not keep has no such event
		_, ok = testLatestPayload(t, s, "nope", KindSettings, 0)
		testTrue(t, "a room missing from the store has no settings event", !ok)
	})
	t.Run("a room without saved settings reads the default settings", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		for _, room := range []string{"room", "missing"} {
			current, err := s.Settings(ctx, room)
			testOK(t, "reading the default settings for "+room, err)
			testSame(t, "the default settings for "+room, current, Settings{Routing: RoutingEveryone})
		}
		_, err := s.Settings(ctx, "bad id")
		testRefused(t, "reading the settings for a room id with a space", err, ErrInvalid)
	})
	t.Run("only the room writes its settings events", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		_, _, err := s.Append(t.Context(), Draft{Binding: made.Binding(), ID: "c1", Payload: Settings{Purpose: "Ship",
			Routing: RoutingEveryone}})
		testRefused(t, "appending a settings event", err, ErrInvalid)
		testWords(t, "the refusal for an appended settings event", err, "A room.context_set event is written by the room itself when "+
			"the room changes, so it can't be appended.")
		testSame(t, "the author for settings events", authors[KindSettings], ActorSystem)
		testSame(t, "the author for roster events", authors[KindMembers], ActorSystem)
	})
}

// The settings and roster edit payloads refuse every malformed form through check and through Decode
func TestSettingsAndRosterPayloads(t *testing.T) {
	testSame(t, "the settings event kind", Settings{}.Kind(), "room.context_set")
	testSame(t, "the roster edit event kind", Membership{}.Kind(), "room.members_changed")
	valid := Settings{Purpose: "Ship", Routing: RoutingLead, Lead: "ann"}
	testOK(t, "checking normalized settings", valid.check())
	for _, bad := range []struct {
		what    string
		payload Settings
		words   string
	}{
		{"a purpose with spaces around it", Settings{Purpose: " Ship ", Routing: RoutingEveryone}, testUntrimmed},
		{"a purpose with doubled spaces", Settings{Purpose: "Ship  it", Routing: RoutingEveryone}, testUntrimmed},
		{"notes with spaces around them", Settings{Notes: "Friday ", Routing: RoutingEveryone}, testUntrimmed},
		{"a lead under everyone routing", Settings{Routing: RoutingEveryone, Lead: "ann"}, testUntrimmed},
		{"a lead under auto routing", Settings{Routing: RoutingAuto, Lead: "ann"}, testUntrimmed},
		{"an empty routing mode", Settings{}, testRouting},
		{"lead routing without a lead", Settings{Routing: RoutingLead}, "Lead routing needs a lead member."},
		{"a purpose over 500 characters", Settings{Purpose: strings.Repeat("x", 501), Routing: RoutingEveryone},
			"A room purpose has 500 characters at most."},
		{"notes over 4096 bytes", Settings{Notes: strings.Repeat("x", 4097), Routing: RoutingEveryone}, "Room notes take 4096 bytes at most."},
		{"a purpose that is not text", Settings{Purpose: "\xff", Routing: RoutingEveryone}, "Room settings are text."},
	} {
		testWords(t, "checking settings with "+bad.what, bad.payload.check(), bad.words)
	}
	decoded, err := Decode(KindSettings, `{"purpose":"Ship","notes":"","routing":"lead","lead":"ann"}`)
	testOK(t, "decoding stored settings", err)
	testSame(t, "the decoded settings", decoded, Payload(valid))
	_, err = Decode(KindSettings, `{"purpose":" Ship ","notes":"","routing":"everyone","lead":""}`)
	testWords(t, "decoding settings with untrimmed text", err, testUntrimmed)
	for _, raw := range []string{`{"purpose":1}`, `{"purpose":`, `[]`} {
		_, err = Decode(KindSettings, raw)
		testWords(t, "decoding the settings text "+raw, err, "A room.context_set event is not valid.")
	}
	_, err = Decode("room.unknown", `{}`)
	testRefused(t, "decoding an unknown event kind", err, ErrInvalid)

	roster := testMembers()
	remote := Member{ID: "rex", Handle: "rex", Peer: &Peer{Installation: "install:peer", Profile: "work", URL: "https://peer.example/p/work"}}
	edit := Membership{Previous: roster, Members: []Member{roster[0], remote}, Revision: 1}
	testOK(t, "checking a roster edit", edit.check())
	testOK(t, "checking a roster edit to an empty roster", Membership{Previous: roster, Revision: 3}.check())
	trimmed := "A roster edit lists its members with their ids, handles and names trimmed."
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
		{"revision 0", Membership{Previous: roster, Members: roster}, "A roster edit records the room revision it was made against, from 1."},
		{"a name with spaces around it", Membership{Previous: roster, Members: []Member{{ID: "ann", Profile: "default", Handle: "ann",
			Name: " Ann"}}, Revision: 1}, trimmed},
		{"an id with spaces around it", Membership{Previous: []Member{{ID: " ann", Profile: "default", Handle: "ann"}}, Revision: 1},
			trimmed},
		{"a member seated twice", Membership{Previous: roster, Members: []Member{roster[0], roster[0]}, Revision: 1},
			"The member ann is seated twice. Member ids must be unique in a room."},
		{"a remote member with a local profile", Membership{Members: []Member{{ID: "rex", Profile: "work", Handle: "rex",
			Peer: remote.Peer}}, Revision: 1}, "The member rex answers from another icebath, so it is not a local profile."},
		{"more members than a room seats", Membership{Members: crowd, Revision: 1}, "A room seats 128 members at most."},
	} {
		testWords(t, "checking a roster edit with "+bad.what, bad.edit.check(), bad.words)
	}
	testRefused(t, "checking a roster edit with a member id that has a space", Membership{Members: []Member{{ID: "bad id",
		Profile: "default", Handle: "bad"}}, Revision: 1}.check(), ErrInvalid)
	encoded, err := json.Marshal(edit)
	testOK(t, "encoding a roster edit", err)
	decoded, err = Decode(KindMembers, string(encoded))
	testOK(t, "decoding a stored roster edit", err)
	testDeep(t, "the decoded roster edit", decoded, Payload(edit))
	_, err = Decode(KindMembers, `{"previous":[],"members":[],"revision":0}`)
	testWords(t, "decoding a roster edit at revision 0", err, "A roster edit records the room revision it was made against, from 1.")
	_, err = Decode(KindMembers, `[]`)
	testWords(t, "decoding a roster edit that is not an object", err, "A room.members_changed event is not valid.")
}

// The routed and assignment payloads refuse every malformed form through check and through Decode, the way upstream
// validate_routed_event and validate_assignment_event do, and the index reads them with the discussion of their message, a continued
// discussion too. The work of a routing task is the lead's first reply, read through the event before its message and handed nothing
func TestRoutingPayloads(t *testing.T) {
	testSame(t, "the routed event kind", Routed{}.Kind(), "room.routed")
	testSame(t, "the assignment event kind", Assignment{}.Kind(), "room.assignment")
	testSame(t, "the author for routed events", authors[KindRouted], ActorHost)
	testSame(t, "the author for assignment events", authors[KindAssignment], ActorHost)
	task := "dtask:" + strings.Repeat("0", 48)
	crowd := make([]string, MaxMembers+1)
	for i := range crowd {
		crowd[i] = "m" + strings.Repeat("x", i)
	}
	seats := "A room seats 128 members at most."
	twice := "The member ann is named twice."

	picked := Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann", "bob"}}
	everyone := Routed{Discussion: "user:m1", Thread: "main", Members: []string{}, Everyone: true}
	failed := Routed{Discussion: "user:m1", Thread: "main", Members: []string{}, Everyone: true, Fallback: true}
	for _, valid := range []Routed{picked, everyone, failed} {
		testOK(t, "checking a routed message", valid.check())
		encoded, err := json.Marshal(valid)
		testOK(t, "encoding a routed message", err)
		decoded, err := Decode(KindRouted, string(encoded))
		testOK(t, "decoding a stored routed message", err)
		testDeep(t, "the decoded routed message", decoded, Payload(valid))
	}
	either := "A routed message goes to the members picked or to every member, and a failed pick gives it to every member."
	for _, bad := range []struct {
		what  string
		said  Routed
		words string
	}{
		{"no member list", Routed{Discussion: "user:m1", Thread: "main", Everyone: true},
			"A routed message lists the members picked, and the list is empty when every member takes it."},
		{"members and every member", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann"}, Everyone: true}, either},
		{"nobody", Routed{Discussion: "user:m1", Thread: "main", Members: []string{}}, either},
		{"a failed pick of members", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann"}, Fallback: true}, either},
		{"a member named twice", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"ann", "bob", "ann"}}, twice},
		{"more members than a room seats", Routed{Discussion: "user:m1", Thread: "main", Members: crowd}, seats},
	} {
		testWords(t, "checking a routed message with "+bad.what, bad.said.check(), bad.words)
	}
	for _, bad := range []struct {
		what string
		said Routed
	}{
		{"no discussion", Routed{Thread: "main", Members: []string{}, Everyone: true}},
		{"a thread with spaces around it", Routed{Discussion: "user:m1", Thread: " main", Members: []string{}, Everyone: true}},
		{"a member id with a space", Routed{Discussion: "user:m1", Thread: "main", Members: []string{"bad id"}}},
	} {
		testRefused(t, "checking a routed message with "+bad.what, bad.said.check(), ErrInvalid)
	}
	_, err := Decode(KindRouted, `{"discussion":"user:m1","thread":"main","members":null,"everyone":true,"fallback":true}`)
	testWords(t, "decoding a routed message with no member list", err,
		"A routed message lists the members picked, and the list is empty when every member takes it.")
	_, err = Decode(KindRouted, `[]`)
	testWords(t, "decoding a routed message that is not an object", err, "A room.routed event is not valid.")

	given := Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{"bob", "ann"}}
	alone := Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{"ann"}, Fallback: true}
	itself := Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{"ann"}}
	for _, valid := range []Assignment{given, alone, itself} {
		testOK(t, "checking a pick of a lead", valid.check())
		encoded, err := json.Marshal(valid)
		testOK(t, "encoding a pick of a lead", err)
		decoded, err := Decode(KindAssignment, string(encoded))
		testOK(t, "decoding a stored pick of a lead", err)
		testDeep(t, "the decoded pick of a lead", decoded, Payload(valid))
	}
	nobody := "A lead gives a message to one member at least."
	unpicked := "A lead that could not pick takes the message alone."
	for _, bad := range []struct {
		what  string
		said  Assignment
		words string
	}{
		{"no member list", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann"}, nobody},
		{"an empty member list", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: []string{}}, nobody},
		{"a fallback to another member", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann",
			Members: []string{"bob"}, Fallback: true}, unpicked},
		{"a fallback to more than the lead", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann",
			Members: []string{"ann", "bob"}, Fallback: true}, unpicked},
		{"a member named twice", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "bob",
			Members: []string{"ann", "ann"}}, twice},
		{"more members than a room seats", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann", Members: crowd},
			seats},
	} {
		testWords(t, "checking a pick of a lead with "+bad.what, bad.said.check(), bad.words)
	}
	for _, bad := range []struct {
		what string
		said Assignment
	}{
		{"no discussion", Assignment{Thread: "main", Task: task, Lead: "ann", Members: []string{"ann"}}},
		{"no thread", Assignment{Discussion: "user:m1", Task: task, Lead: "ann", Members: []string{"ann"}}},
		{"no task", Assignment{Discussion: "user:m1", Thread: "main", Lead: "ann", Members: []string{"ann"}}},
		{"no lead", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Members: []string{"ann"}}},
		{"a lead with spaces around it", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann ",
			Members: []string{"ann"}}},
		{"a member id with a space", Assignment{Discussion: "user:m1", Thread: "main", Task: task, Lead: "ann",
			Members: []string{"bad id"}}},
	} {
		testRefused(t, "checking a pick of a lead with "+bad.what, bad.said.check(), ErrInvalid)
	}
	_, err = Decode(KindAssignment, `{"discussion":"user:m1","thread":"main","task":"`+task+`","lead":"ann","members":[],"fallback":false}`)
	testWords(t, "decoding a pick of a lead that names nobody", err, nobody)
	_, err = Decode(KindAssignment, `{"members":"ann"}`)
	testWords(t, "decoding a pick of a lead whose members are no list", err, "A room.assignment event is not valid.")

	routing := Work{Member: "ann", Discussion: "user:m1", Source: 5, Prompt: "Pick who takes it.", Input: Input{Watermark: 4}, Seen: 4,
		Routing: true}
	testOK(t, "checking the work of a routing task", routing.check())
	shaped := "A routing task is the lead's first reply to a message, read through the event before it and handed nothing."
	for _, bad := range []struct {
		what   string
		change func(w *Work)
	}{
		{"a later place in the round", func(w *Work) { w.Index = 1 }},
		{"a later round", func(w *Work) { w.Round = 1 }},
		{"a read through its message", func(w *Work) { w.Seen, w.Input.Watermark = 5, 5 }},
		{"a read that stops short of the event before its message", func(w *Work) { w.Seen, w.Input.Watermark = 3, 3 }},
		{"a watermark apart from its read", func(w *Work) { w.Input.Watermark = 3 }},
		{"a message handed", func(w *Work) { w.Input.Seqs = []int64{5} }},
		{"a file handed", func(w *Work) {
			w.Files = []Bound{{File: File{ID: "f1", Kind: "document", Name: "a.txt"}, Event: "user:m1"}}
		}},
		{"a message at the start of the log", func(w *Work) { w.Source, w.Seen, w.Input.Watermark = 1, 0, 0 }},
	} {
		changed := routing
		bad.change(&changed)
		testWords(t, "checking a routing task with "+bad.what, changed.check(), shaped)
	}
	ordinary := routing
	ordinary.Routing = false
	testWords(t, "checking a reply handed nothing", ordinary.check(), "A member gets between 1 and 128 messages for a reply.")
	ordinary.Input.Seqs = []int64{5}
	testWords(t, "checking a reply whose read stops before its message", ordinary.check(), "After answering, a member's read position "+
		"must cover its target message and its input messages.")
	ordinary.Input.Seqs, ordinary.Input.Watermark = []int64{3}, 2
	testWords(t, "checking a reply read through the event before its message", ordinary.check(), "After answering, a member's read "+
		"position must cover its target message and its input messages.")
	// The routing flag is left out of the work of every other task, so its digest and every member task id stay as they were
	encoded, _, err := ordinary.encoded()
	testOK(t, "encoding the work of a reply", err)
	testTrue(t, "the work of a reply leaves the routing flag out", !strings.Contains(encoded, `"routing"`))
	encoded, _, err = routing.encoded()
	testOK(t, "encoding the work of a routing task", err)
	testTrue(t, "the work of a routing task carries the routing flag", strings.Contains(encoded, `"routing":true`))

	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "talk")
	asked := testSay(t, s, found, "m1", "Who takes this?")
	routed := testTell(t, s, found, "droute:"+asked.ID, Routed{Discussion: asked.ID, Thread: "main", Members: []string{"bob"}})
	testSame(t, "the author of a routed message", routed.Actor, Actor{Kind: ActorHost, ID: found.Authority})
	assigned := testTell(t, s, found, "dassign:0", Assignment{Discussion: asked.ID, Thread: "main", Task: task, Lead: "ann",
		Members: []string{"bob"}})
	testSame(t, "the author of a pick of a lead", assigned.Actor, Actor{Kind: ActorHost, ID: found.Authority})
	_, _, err = s.Append(ctx, Draft{Binding: found.Binding(), ID: "droute:other", Actor: Actor{Kind: ActorUser, ID: "local"},
		Payload: Routed{Discussion: asked.ID, Thread: "main", Members: []string{}, Everyone: true}})
	testRefused(t, "writing a routed message as the user", err, ErrInvalid)
	_, _, err = s.Append(ctx, Draft{Binding: found.Binding(), ID: "dassign:1", Payload: Assignment{Discussion: asked.ID, Thread: "main",
		Task: task, Lead: "ann", Members: []string{}}})
	testWords(t, "writing a pick of a lead that names nobody", err, nobody)
	page, err := s.Events(ctx, "talk", asked.Seq, 2, false)
	testOK(t, "reading the picks back from the log", err)
	testDeep(t, "the picks read back from the log", []Payload{page.Events[0].Payload, page.Events[1].Payload}, []Payload{routed.Payload,
		assigned.Payload})
	snapshot := func(what string) Snapshot {
		t.Helper()
		shot, err := s.Snapshot(ctx, "talk")
		testOK(t, "reading the snapshot "+what, err)
		return shot
	}
	testDeep(t, "the events of a discussion with the picks of who takes its message", testIDs(snapshot("with the picks").Events),
		[]string{asked.ID, routed.ID, assigned.ID})
	testTell(t, s, found, "dactivity:1", Activity{Discussion: asked.ID, Thread: "main", Status: ActivityBounded, Reason: "max_rounds"})
	testSame(t, "the thread once the discussion paused", snapshot("once the discussion paused").Thread, "")
	again := testTell(t, s, found, "dcontinue:1", Continuation{Discussion: asked.ID, Thread: "main", Grant: 1})
	testDeep(t, "the events of a continued discussion, with the picks of who takes its message", testIDs(snapshot("once the "+
		"discussion went on").Events), []string{asked.ID, routed.ID, assigned.ID, again.ID})
}

// A router call claim has one holder until it expires or its holder releases it, and every store over the same rooms file sees it. The
// subtest carries the upstream test name from tests/contracts/gateway/test_hosted_rooms_contract.py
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
			testOK(t, "claiming the router call for "+owner, err)
			return held
		}
		testTrue(t, "the first claim", claim(s, "room", "user:m1", "a"))
		testSame(t, "the stored claim expiry", testValue[int64](t, s, `SELECT expires_at FROM router_claims WHERE room_id = 'room' AND `+
			`discussion = 'user:m1'`), until.UnixMilli())
		testTrue(t, "a second store over the same file sees the claim", !claim(other, "room", "user:m1", "b"))
		testTrue(t, "the holder does not claim again", !claim(s, "room", "user:m1", "a"))
		testTrue(t, "a claim for another discussion", claim(s, "room", "user:m2", "b"))
		testTrue(t, "a claim for another room", claim(s, "room-2", "user:m1", "b"))
		testOK(t, "a release by an actor without the claim", s.ReleaseRouter(ctx, "room", "user:m1", "b"))
		testTrue(t, "the claim stays after a release by another actor", !claim(other, "room", "user:m1", "b"))
		testExec(t, s, `UPDATE router_claims SET expires_at = ? WHERE room_id = 'room' AND discussion = 'user:m1'`, testPast())
		testTrue(t, "an expired claim is taken over", claim(other, "room", "user:m1", "b"))
		testSame(t, "the claim holder after the takeover", testValue[string](t, s, `SELECT owner FROM router_claims WHERE room_id = `+
			`'room' AND discussion = 'user:m1'`), "b")
		testOK(t, "the holder releasing the claim", other.ReleaseRouter(ctx, "room", "user:m1", "b"))
		testSame(t, "the claims left for the released discussion", testValue[int](t, s, `SELECT COUNT(*) FROM router_claims WHERE `+
			`room_id = 'room' AND discussion = 'user:m1'`), 0)
		testTrue(t, "a claim after the release", claim(s, "room", "user:m1", "c"))
	})
	t.Run("a router claim needs a room id, a discussion id and an owner", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		until := time.Now().Add(time.Hour)
		for _, bad := range []struct{ what, room, discussion, owner string }{
			{"a room id with a space", "bad id", "user:m1", "a"},
			{"a discussion id with spaces around it", "room", " user:m1 ", "a"},
			{"an empty owner", "room", "user:m1", ""},
		} {
			_, err := s.ClaimRouter(ctx, bad.room, bad.discussion, bad.owner, until)
			testRefused(t, "claiming the router call with "+bad.what, err, ErrInvalid)
		}
		testRefused(t, "releasing the router call for a room id with a space", s.ReleaseRouter(ctx, "bad id", "user:m1", "a"), ErrInvalid)
	})
}

// The bounds for owed grant revokes, the digest that keys an owed revoke and the hard expiry read from a grant
func TestGrantRevokeBounds(t *testing.T) {
	testSame(t, "the revokes owed to one member at most", owedPerMember, 4)
	testSame(t, "the revokes owed together at most", owedTotal, 512)
	// A seat grant serves a day to start replies and a month to follow them, so a revoke stays owed up to 31 days
	testSame(t, "the time a revoke stays owed", owedHorizon, 31*24*time.Hour)
	testSame(t, "the digest for an empty grant", GrantDigest(""), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	testSame(t, "the digest for the grant abc", GrantDigest("abc"), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")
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
		{"a grant with a horizon", token(`{"expires":5000,"horizon":9000}`), time.UnixMilli(9000)},
		{"a grant without a horizon", token(`{"expires":5000}`), time.UnixMilli(5000)},
		{"a grant in padded base64", padded, time.UnixMilli(9000)},
		{"a grant without a dot", "abc", fallback},
		{"claims that are not base64", "!!!." + encode([]byte("sign")), fallback},
		{"a signature that is not base64", encode([]byte(`{"expires":5000}`)) + ".!!!", fallback},
		{"claims that are not a JSON object", token(`[5000]`), fallback},
		{"claims without an expiry", token(`{"horizon":9000}`), fallback},
		{"a null expiry", token(`{"expires":null}`), fallback},
		{"a null horizon", token(`{"expires":5000,"horizon":null}`), fallback},
		{"an expiry in quotes", token(`{"expires":"5000"}`), fallback},
	} {
		if got := HardExpiry(grant.grant, now); !got.Equal(grant.want) {
			t.Errorf("the hard expiry for %s: expected %v, got %v", grant.what, grant.want, got)
		}
	}
}

// Claimed reads the newest authority.claimed event at the epoch the room is hosted at now
func TestClaimed(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	self, err := s.Authority(ctx)
	testOK(t, "opening the store", err)
	local := testRoom(t, s, "local")
	_, ok, err := s.Claimed(ctx, "local", false)
	testOK(t, "reading the claim for a room made here", err)
	testTrue(t, "a room made here has no takeover claim", !ok)
	testShared(t, s, "copy")
	promoted, err := s.Promote(ctx, "copy", "The home went away.", "")
	testOK(t, "promoting the copy", err)
	claim, ok, err := s.Claimed(ctx, "copy", false)
	testOK(t, "reading the claim for the promoted room", err)
	testTrue(t, "the promoted room has a takeover claim", ok)
	testSame(t, "the claim event id", claim.ID, "system:authority-claimed:2")
	testSame(t, "the claim event seq", claim.Seq, promoted.Latest)
	testSame(t, "the claim event epoch", claim.Epoch, 2)
	testSame(t, "the claim event author", claim.Actor, handover())
	testSame(t, "the claim payload", claim.Payload, Payload(Claim{Previous: "install:home", Authority: self, Epoch: 2, Promoted: true,
		Reason: "The home went away."}))
	_, err = s.Demote(ctx, "copy", "install:third", 3)
	testOK(t, "giving the promoted room up to a third icebath", err)
	_, ok, err = s.Claimed(ctx, "copy", false)
	testOK(t, "reading the claim after the room moved on", err)
	testTrue(t, "the claim at epoch 2 does not count at epoch 3", !ok)
	testShared(t, s, "kept")
	kept, err := s.Promote(ctx, "kept", "", "")
	testOK(t, "promoting another copy", err)
	_, err = s.Disband(ctx, kept.Binding())
	testOK(t, "disbanding the promoted room", err)
	_, err = s.Disband(ctx, local.Binding())
	testOK(t, "disbanding the room made here", err)
	_, ok, err = s.Claimed(ctx, "kept", true)
	testOK(t, "reading the claim for a disbanded room when asked", err)
	testTrue(t, "a disbanded room keeps its takeover claim", ok)
	_, _, err = s.Claimed(ctx, "kept", false)
	testRefused(t, "reading the claim for a disbanded room without asking", err, ErrNoRoom)
	_, ok, err = s.Claimed(ctx, "local", true)
	testOK(t, "reading the claim for the disbanded room made here", err)
	testTrue(t, "the disbanded room made here has no takeover claim", !ok)
	_, _, err = s.Claimed(ctx, "missing", false)
	testRefused(t, "reading the claim for a missing room", err, ErrNoRoom)
	_, _, err = s.Claimed(ctx, "bad id", false)
	testRefused(t, "reading the claim for a room id with a space", err, ErrInvalid)
}

// The whitespace a room id, a room name, a member name and a settings save are trimmed and collapsed of is the whitespace Python's
// str.strip and str.split know, as upstream's identifier rule and validate_context trim it: the separator controls 0x1c to 0x1f too
func TestRoomTextsTrimLikeUpstream(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	members := testMembers()
	members[0].Name = "\x1fAnn\x1c"
	made, fresh, err := s.Create(ctx, Spec{ID: "\x1croom\x1d", Name: "\x1eRoom\x1f", Members: members})
	testOK(t, "making a room whose id, name and member name carry separator controls around them", err)
	testTrue(t, "the room with separator controls around its texts is new", fresh)
	testSame(t, "the room id", made.ID, "room")
	testSame(t, "the room name", made.Name, "Room")
	testSame(t, "the member name", made.Members[0].Name, "Ann")
	saved, written, _, err := s.SaveSettings(ctx, made.Binding(), "c1", "\x1fShip\x1c\x1dthe release\x1e", "\x1c Friday \x1f",
		testText(RoutingLead), testText("\x1fann\x1c"), []string{"ann"})
	testOK(t, "saving settings whose texts carry separator controls", err)
	record := Settings{Purpose: "Ship the release", Notes: "Friday", Routing: RoutingLead, Lead: "ann"}
	testSame(t, "the settings resolved from texts with separator controls", saved, record)
	testSame(t, "the settings event payload", written.Payload, Payload(record))
	_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c2", "Ship", "", testText(RoutingLead), testText("\x1c\x1f"), []string{"ann"})
	testRefused(t, "lead routing whose lead is separator controls only", err, ErrInvalid)
}

// testKindIndex returns the columns of the events_kind index in the file of the store, in index order
func testKindIndex(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	testOK(t, "reading the columns of the kind index", s.read(t.Context(), func(q sqlitex.Querier) error {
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

// The log is read by kind through the events_kind index, as upstream reads it through idx_hosted_room_events_kind, and a store that
// opens a file without the index makes it again
func TestTheLogHasItsKindIndex(t *testing.T) {
	cfg, host, _ := testHome(t)
	ctx := t.Context()
	first := New(cfg, host)
	t.Cleanup(func() { first.Close() })
	made := testRoom(t, first, "room")
	testSave(t, first, made, "c1", "Ship", nil, nil)
	testDeep(t, "the columns of the kind index", testKindIndex(t, first), []string{"room_id", "kind", "seq"})
	var plan []string
	testOK(t, "reading the plan of the newest payload read", first.read(ctx, func(q sqlitex.Querier) error {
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
	testTrue(t, "the newest payload of a kind is read through the kind index", slices.ContainsFunc(plan, func(step string) bool {
		return strings.Contains(step, "events_kind")
	}))
	testExec(t, first, `DROP INDEX events_kind`)
	testOK(t, "closing the store whose file lost the kind index", first.Close())
	second := New(cfg, host)
	t.Cleanup(func() { second.Close() })
	testDeep(t, "the columns of the kind index made again", testKindIndex(t, second), []string{"room_id", "kind", "seq"})
	latest, ok, err := second.LatestPayload(ctx, "room", KindSettings, 0)
	testOK(t, "reading the newest settings once the index is made again", err)
	testTrue(t, "the log still has its settings event", ok)
	testSame(t, "the newest settings payload", latest, Payload(Settings{Purpose: "Ship", Routing: RoutingEveryone}))
}
