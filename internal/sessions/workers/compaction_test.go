package workers

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestCompactionRecordsSendEveryKey ports upstream's records_send_the_producer_payload_key_for_key: a compaction always sends its nine
// keys, the carried rows as an empty list and every other unset key as null, a publication always sends its fourteen keys with the
// lease checked by default, and an append always sends its four keys.
func TestCompactionRecordsSendEveryKey(t *testing.T) {
	payload, err := Compaction{}.Payload()
	if err != nil {
		t.Fatalf("an empty compaction has no payload: %v", err)
	}
	data, err := authority.Canonical(payload)
	if err != nil {
		t.Fatalf("the compaction payload does not encode: %v", err)
	}
	want := `{"carried_messages":[],"covered_ids":null,"held_for_cas":null,"lock_holder":null,"messages":[],"model_config_patch":null,` +
		`"tail_count":0,"unresolved_held":null,"watermark":null}`
	if string(data) != want {
		t.Errorf("an empty compaction sends %s, want %s", data, want)
	}

	publication := NewPublication("sess-cont", "cli", nil)
	publication.Watermark, publication.Refresh = pointTo(int64(0)), true
	payload, err = publication.Payload()
	if err != nil {
		t.Fatalf("the publication has no payload: %v", err)
	}
	if len(payload) != 14 {
		t.Errorf("the publication sends %d keys, want 14: %v", len(payload), slices.Sorted(maps.Keys(payload)))
	}
	if payload["watermark"] != int64(0) || payload["profile_name"] != nil || payload["require_compression_lease"] != true ||
		payload["require_lease_refresh"] != true || payload["lease_ttl_seconds"] != LeaseTTL {
		t.Errorf("the publication sends %v, want watermark 0, no profile, the lease checked and renewed for LeaseTTL", payload)
	}

	payload, err = CompressionAppend{}.Payload()
	if err != nil {
		t.Fatalf("an empty append has no payload: %v", err)
	}
	if keys := slices.Sorted(maps.Keys(payload)); !slices.Equal(keys, []string{"compression_lock_holder", "messages", "turn_lease_holder",
		"turn_lease_ttl_seconds"}) {
		t.Errorf("an append sends the keys %v, want its four keys", keys)
	}
}

// TestCompactionHeldRowsTravelKeyForKey ports the wire half of upstream test_held_records_validate_and_round_trip_the_wire: one held row,
// with its tool call, its stored time, its row id, its row version and the marks the repair of alternating messages left on it, goes out
// as the same message in the carried rows and in the unresolved rows, each reading back whole, and the covered ids go out as given
func TestCompactionHeldRowsTravelKeyForKey(t *testing.T) {
	held := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "c", ToolCalls: []*sessionsv1.ToolCall{{Id: "t"}},
		Time: timestamppb.New(time.Unix(1790614856, 938279100)), Id: 4, Version: "v4", Unnamed: 1, AbsorbedIds: []int64{3},
		Retired: []*sessionsv1.Retired{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "b", CallIds: []string{"t"}}}}
	payload, err := Compaction{Carried: []*sessionsv1.Message{held}, Covered: []int64{2}, Unresolved: []*sessionsv1.Message{held}}.Payload()
	if err != nil {
		t.Fatalf("the compaction with held rows has no payload: %v", err)
	}
	data, err := authority.Canonical(payload)
	if err != nil {
		t.Fatalf("the compaction payload does not encode: %v", err)
	}
	var wire struct {
		Carried    []json.RawMessage `json:"carried_messages"`
		Covered    []int64           `json:"covered_ids"`
		Unresolved []json.RawMessage `json:"unresolved_held"`
		Held       json.RawMessage   `json:"held_for_cas"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("the compaction payload %s does not read: %v", data, err)
	}
	if len(wire.Carried) != 1 || len(wire.Unresolved) != 1 || !slices.Equal(wire.Covered, []int64{2}) || string(wire.Held) != "null" {
		t.Fatalf("the compaction sends %s, want the held row once in each list, the covered id 2 and no rows held for the compare", data)
	}
	for name, row := range map[string]json.RawMessage{"carried": wire.Carried[0], "unresolved": wire.Unresolved[0]} {
		read := &sessionsv1.Message{}
		if err := protojson.Unmarshal(row, read); err != nil || !proto.Equal(read, held) {
			t.Errorf("the %s row %s reads back as %v (%v), want the held row %v", name, row, read, err, held)
		}
	}
}

// TestCompactionVerbsSendTheProducerPayload checks that each row-carrying write sends its operation with the payload the wire carries,
// byte for byte in the canonical encoding: rows as their protojson objects, numbers in their Python form, held-row lists as null only
// when unset. Each verb also reads its stored result back: the active row count or the assignment, and an annotation for each row.
func TestCompactionVerbsSendTheProducerPayload(t *testing.T) {
	ctx := t.Context()
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "summary"}
	keep := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "keep"}
	held := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "b", Id: 3, Version: "v3"}
	carried := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "c", Id: 5}
	publication := NewPublication("sess-cont", "cli", []*sessionsv1.Message{summary})
	publication.Holder, publication.Refresh, publication.Profile = pointTo("holder-a"), true, pointTo("default")
	publication.Watermark, publication.Ceiling, publication.Config = pointTo(int64(0)), pointTo(int64(9)), map[string]any{"max_tokens": 5}
	checkProduced(t, []producedCase{
		{"archive under the lock", func(p Producer) (any, error) {
			return CompactTranscript(ctx, p, Compaction{Messages: []*sessionsv1.Message{summary, keep}, Patch: map[string]any{"_usage_anchor": 5},
				Watermark: pointTo(int64(4)), Holder: pointTo("holder-a"), Tail: 1, Covered: []int64{1, 2},
				HeldForCAS: []*sessionsv1.Message{held}})
		}, `{"annotations":[{"_row_id":7,"message_uid":"u7"},{"_row_id":8,"message_uid":"u8"}],"value":3}`, OpCompressionArchive,
			`{"carried_messages":[],"covered_ids":[1,2],"held_for_cas":[{"id":"3","role":"ROLE_USER","text":"b","version":"v3"}],` +
				`"lock_holder":"holder-a","messages":[{"role":"ROLE_ASSISTANT","text":"summary"},{"role":"ROLE_USER","text":"keep"}],` +
				`"model_config_patch":{"_usage_anchor":5},"tail_count":1,"unresolved_held":null,"watermark":4}`,
			ArchiveResult{Value: 3, Annotations: []Annotation{{Row: pointTo(int64(7)), UID: "u7"}, {Row: pointTo(int64(8)), UID: "u8"}}}},
		{"archive without a lock", func(p Producer) (any, error) {
			return CompactTranscript(ctx, p, Compaction{Messages: []*sessionsv1.Message{summary}, Carried: []*sessionsv1.Message{carried},
				Unresolved: []*sessionsv1.Message{}})
		}, `{"annotations":[],"value":1}`, OpCompressionArchive,
			`{"carried_messages":[{"id":"5","role":"ROLE_USER","text":"c"}],"covered_ids":null,"held_for_cas":null,"lock_holder":null,` +
				`"messages":[{"role":"ROLE_ASSISTANT","text":"summary"}],"model_config_patch":null,"tail_count":0,"unresolved_held":[],` +
				`"watermark":null}`,
			ArchiveResult{Value: 1, Annotations: []Annotation{}}},
		{"publish", func(p Producer) (any, error) { return PublishCompressionChild(ctx, p, publication) },
			`{"annotations":[{"_row_id":11,"message_uid":"u11"}],"value":null,"worker_assignment":{"parent":"sess-1","session_id":"sess-cont"}}`,
			OpCompressionPublish,
			`{"child_session_id":"sess-cont","compression_lock_holder":"holder-a","cwd":null,"lease_ttl_seconds":300.0,` +
				`"messages":[{"role":"ROLE_ASSISTANT","text":"summary"}],"model":null,"model_config":{"max_tokens":5},"profile_name":"default",` +
				`"require_compression_lease":true,"require_lease_refresh":true,"source":"cli","system_prompt":null,"watermark":0,` +
				`"watermark_ceiling":9}`,
			PublishResult{Parent: "sess-1", Session: "sess-cont", Annotations: []Annotation{{Row: pointTo(int64(11)), UID: "u11"}}}},
		{"append under the lock and the lease", func(p Producer) (any, error) {
			return AppendCompressionTranscript(ctx, p, CompressionAppend{Messages: []*sessionsv1.Message{keep}, Holder: pointTo("holder-a"),
				Lease: pointTo("turn-a"), TTL: 60})
		}, `{"annotations":[{"_row_id":12,"message_uid":"u12"}],"count":1}`, OpCompressionAppend,
			`{"compression_lock_holder":"holder-a","messages":[{"role":"ROLE_USER","text":"keep"}],"turn_lease_holder":"turn-a",` +
				`"turn_lease_ttl_seconds":60.0}`,
			AppendResult{Count: 1, Annotations: []Annotation{{Row: pointTo(int64(12)), UID: "u12"}}}},
		{"append without holders", func(p Producer) (any, error) {
			return AppendCompressionTranscript(ctx, p, CompressionAppend{TTL: 0.5})
		}, `{"annotations":[],"count":0}`, OpCompressionAppend,
			`{"compression_lock_holder":null,"messages":[],"turn_lease_holder":null,"turn_lease_ttl_seconds":0.5}`,
			AppendResult{Count: 0, Annotations: []Annotation{}}},
	})
}

// TestCompactionResultsRecordTheirShape checks the results the store records: a compaction answers its value and annotations, and a
// publication answers a null value, the worker assignment under its parent and session_id keys that the claim origin and the replay
// of a publication read, and its annotations. Each reads back to the same result.
func TestCompactionResultsRecordTheirShape(t *testing.T) {
	archive := ArchiveResult{Value: 2, Annotations: []Annotation{{Row: pointTo(int64(4)), UID: "u4"}}}
	data, err := json.Marshal(archive)
	if err != nil {
		t.Fatalf("the compaction result does not encode: %v", err)
	}
	var readArchive ArchiveResult
	if err := json.Unmarshal(data, &readArchive); err != nil || readArchive.Value != 2 || len(readArchive.Annotations) != 1 ||
		*readArchive.Annotations[0].Row != 4 || readArchive.Annotations[0].UID != "u4" {
		t.Errorf("the compaction result %s reads back as %+v (%v), want %+v", data, readArchive, err, archive)
	}
	if data, err := json.Marshal(ArchiveResult{Value: 1}); err != nil || string(data) != `{"value":1,"annotations":[]}` {
		t.Errorf("a compaction result without annotations encodes as %s (%v), want an empty annotations list", data, err)
	}

	data, err = json.Marshal(PublishResult{Parent: "sess-1", Session: "sess-cont"})
	if err != nil {
		t.Fatalf("the publication result does not encode: %v", err)
	}
	if want := `{"value":null,"worker_assignment":{"parent":"sess-1","session_id":"sess-cont"},"annotations":[]}`; string(data) != want {
		t.Errorf("the publication result encodes as %s, want %s", data, want)
	}
	var readPublish PublishResult
	if err := json.Unmarshal(data, &readPublish); err != nil || readPublish.Parent != "sess-1" || readPublish.Session != "sess-cont" ||
		readPublish.Annotations == nil || len(readPublish.Annotations) != 0 {
		t.Errorf("the publication result %s reads back as %+v (%v)", data, readPublish, err)
	}
}

// TestCompactionVerbsRefuseUnreadableAnswers checks that a stored result without the shape of its write is a permanent store failure
// and never a zero value: a compaction without a whole-number value or annotations, a publication whose worker assignment is not an
// object with a parent and a session, the one unexpected assignment upstream raises on, and an append without a count or annotations.
func TestCompactionVerbsRefuseUnreadableAnswers(t *testing.T) {
	ctx := t.Context()
	calls := map[string]func(p Producer) error{
		"archive": func(p Producer) error { _, err := CompactTranscript(ctx, p, Compaction{}); return err },
		"publish": func(p Producer) error {
			_, err := PublishCompressionChild(ctx, p, NewPublication("c", "cli", nil))
			return err
		},
		"append": func(p Producer) error {
			_, err := AppendCompressionTranscript(ctx, p, CompressionAppend{TTL: 1})
			return err
		},
	}
	cases := []struct{ call, answer string }{
		{"archive", `{"value":null,"annotations":[]}`}, {"archive", `{"value":3}`}, {"archive", `{"annotations":[]}`},
		{"archive", `{"value":"3","annotations":[]}`}, {"archive", `{"value":3,"annotations":null}`}, {"archive", `[1]`},
		{"publish", `{"value":null,"annotations":[]}`}, {"publish", `{"worker_assignment":"sess-cont","annotations":[]}`},
		{"publish", `{"worker_assignment":null,"annotations":[]}`}, {"publish", `{"worker_assignment":["p","c"],"annotations":[]}`},
		{"publish", `{"worker_assignment":{"parent":"p"},"annotations":[]}`},
		{"publish", `{"worker_assignment":{"session_id":"c"},"annotations":[]}`},
		{"publish", `{"worker_assignment":{"parent":"p","session_id":"c"}}`},
		{"append", `{"count":null,"annotations":[]}`}, {"append", `{"count":1}`}, {"append", `{"count":1,"annotations":null}`},
		{"append", `{"count":"1","annotations":[]}`}, {"append", `{"retired":true}`},
	}
	for _, c := range cases {
		err := calls[c.call](&producerLog{answers: []string{c.answer}})
		if !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("%s with the answer %s = %v, want a permanent store failure", c.call, c.answer, err)
		}
	}
}

// TestCompactionRowsWithoutJSONFormAreRefusedUnsent checks that a row with no protojson form, here a time past the year 9999, is an
// invalid_params refusal before anything is sent, in any row list of any of the three writes, so the stream keeps its next sequence
// free.
func TestCompactionRowsWithoutJSONFormAreRefusedUnsent(t *testing.T) {
	ctx := t.Context()
	broken := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "\xff", Time: &timestamppb.Timestamp{Seconds: 1 << 40}}}
	invalid := fault.Refuse(fault.ReasonInvalidParams, "", "")
	log := &producerLog{}
	sends := map[string]func() error{
		"messages":     func() error { _, err := CompactTranscript(ctx, log, Compaction{Messages: broken}); return err },
		"carried":      func() error { _, err := CompactTranscript(ctx, log, Compaction{Carried: broken}); return err },
		"unresolved":   func() error { _, err := CompactTranscript(ctx, log, Compaction{Unresolved: broken}); return err },
		"held for CAS": func() error { _, err := CompactTranscript(ctx, log, Compaction{HeldForCAS: broken}); return err },
		"publication": func() error {
			_, err := PublishCompressionChild(ctx, log, NewPublication("c", "cli", broken))
			return err
		},
		"append": func() error {
			_, err := AppendCompressionTranscript(ctx, log, CompressionAppend{Messages: broken, TTL: 1})
			return err
		},
	}
	for name, send := range sends {
		if err := send(); !errors.Is(err, invalid) {
			t.Errorf("a %s row with no JSON form = %v, want invalid_params", name, err)
		}
	}
	if len(log.writes) != 0 {
		t.Errorf("the refused rows sent %q, want nothing sent", log.writes)
	}
}

// TestCompactionVerbsPassRefusalsOn checks that the typed conflicts of the owner's bodies come back unchanged, so a caller tells a lost
// lease, a rewritten held row, a refused publication and a lost turn lease apart with errors.Is.
func TestCompactionVerbsPassRefusalsOn(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		refusal error
		kind    error
		send    func(p Producer) error
	}{
		{fault.CompressionInProgress("sess-1"), fault.ErrCompressionInProgress,
			func(p Producer) error { _, err := CompactTranscript(ctx, p, Compaction{}); return err }},
		{fault.HeldRowRewritten("sess-1"), fault.ErrHeldRowRewritten,
			func(p Producer) error { _, err := CompactTranscript(ctx, p, Compaction{}); return err }},
		{fault.CompressionPublishRefused("sess-1", "the parent already ended"), fault.ErrCompressionPublishRefused,
			func(p Producer) error {
				_, err := PublishCompressionChild(ctx, p, NewPublication("c", "cli", nil))
				return err
			}},
		{fault.CompressionBusy("sess-1", ""), fault.ErrCompressionBusy,
			func(p Producer) error {
				_, err := PublishCompressionChild(ctx, p, NewPublication("c", "cli", nil))
				return err
			}},
		{fault.TurnLeaseLost("sess-1", ""), fault.ErrTurnLeaseLost,
			func(p Producer) error {
				_, err := AppendCompressionTranscript(ctx, p, CompressionAppend{TTL: 1})
				return err
			}},
		{&fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: "e1"}, fault.ErrStaleGeneration,
			func(p Producer) error {
				_, err := PublishCompressionChild(ctx, p, NewPublication("c", "cli", nil))
				return err
			}},
	}
	for _, c := range cases {
		if err := c.send(&producerLog{refusal: c.refusal}); !errors.Is(err, c.kind) {
			t.Errorf("a write refused with %v = %v, want that refusal", c.refusal, err)
		}
	}
}

// TestCompactionOperationsAreOneClosedFamily checks that the compaction family names each of its three operations once, each a
// compression operation.
func TestCompactionOperationsAreOneClosedFamily(t *testing.T) {
	ops := CompactionOperations()
	if !slices.Equal(ops, []string{OpCompressionArchive, OpCompressionPublish, OpCompressionAppend}) {
		t.Fatalf("CompactionOperations is %v, want the archive, publish and append writes", ops)
	}
	for _, op := range ops {
		if !strings.HasPrefix(op, "compression.") {
			t.Errorf("CompactionOperations names %s, which is not a compression operation", op)
		}
	}
}
