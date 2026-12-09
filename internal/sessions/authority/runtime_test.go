package authority

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// TestMutationRequestCheck checks the refusals a mutation meets before the store (test_runtime_contract.py, the input shapes): identity
// texts, a negative revision or generation, a command that does not parse back from its payload, and a missing generation on an
// operation that requires one. Each is an invalid_params refusal for its field, in the order the store runs the checks.
func TestMutationRequestCheck(t *testing.T) {
	valid := MutationRequest{Principal: "principal-a", Session: "s-shape", Request: "r", Command: Sidebar{Pinned: new(true)}}
	if err := valid.Check(); err != nil {
		t.Fatalf("a valid request gives %v", err)
	}
	if err := (Mutation{MutationRequest: valid, Owner: &OwnerRule{}, MediaRoot: "/media"}).Check(); err != nil {
		t.Errorf("a valid mutation gives %v", err)
	}
	guarded := valid
	guarded.Guard = &GateRefusal{Reason: fault.ReasonCoordinationRequired, Field: "live"}
	if err := guarded.Check(); err != nil {
		t.Errorf("a request with a guard gives %v before the store, want nil: the store raises the guard after its replay", err)
	}
	pointed := valid
	pointed.Command = &Sidebar{Hidden: new(true)}
	if err := pointed.Check(); err != nil {
		t.Errorf("a request with a pointer to a command gives %v", err)
	}
	cases := []struct {
		name  string
		edit  func(r *MutationRequest)
		field string
	}{
		{"an empty principal", func(r *MutationRequest) { r.Principal = "" }, "principal_id"},
		{"a request id past 1024 characters", func(r *MutationRequest) { r.Request = strings.Repeat("x", IdentityMax+1) }, "request_id"},
		{"an empty session", func(r *MutationRequest) { r.Session = "" }, "session_id"},
		{"a negative revision", func(r *MutationRequest) { r.Revision = -1 }, "expected_revision"},
		{"a negative generation", func(r *MutationRequest) { r.Generation = new(Generation(-1)) }, "expected_generation"},
		{"a delete without a generation", func(r *MutationRequest) { r.Command = Delete{} }, "expected_generation"},
		{"an empty sidebar", func(r *MutationRequest) { r.Command = Sidebar{} }, "payload"},
		{"no command", func(r *MutationRequest) { r.Command = nil }, "command"},
		{"a nil command pointer", func(r *MutationRequest) { r.Command = (*Sidebar)(nil) }, "command"},
		{"an unknown edit policy", func(r *MutationRequest) { r.Command = EditPolicy{Policy: "never"} }, "policy"},
		{"a model pick without a model", func(r *MutationRequest) {
			r.Command, r.Generation = ModelPick{}, new(Generation(0))
		}, "model"},
		{"a rewind without a target", func(r *MutationRequest) {
			r.Command, r.Generation = Rewind{}, new(Generation(0))
		}, "target_message_id"},
		{"an import entry that is not an object", func(r *MutationRequest) { r.Command = Import{Sessions: []any{1}} }, "sessions"},
		{"an assigned project without an id", func(r *MutationRequest) {
			r.Command = Sidebar{Project: &ProjectMembership{State: ProjectAssigned}}
		}, "project_membership"},
		{"a blank folder", func(r *MutationRequest) { r.Command = Workspace{Cwd: " "} }, "cwd"},
		{"keep_last without partial", func(r *MutationRequest) {
			r.Command, r.Generation = Compress{KeepLast: 2}, new(Generation(0))
		}, "keep_last"},
		{"a principal before a revision", func(r *MutationRequest) { r.Principal, r.Revision = "", -1 }, "principal_id"},
		{"a revision before a command", func(r *MutationRequest) {
			r.Revision, r.Command = -1, EditPolicy{Policy: "never"}
		}, "expected_revision"},
		{"a command before a generation", func(r *MutationRequest) {
			r.Command, r.Generation = EditPolicy{Policy: "never"}, new(Generation(-1))
		}, "policy"},
	}
	for _, c := range cases {
		request := valid
		c.edit(&request)
		if err := request.Check(); !cmdRefusedAt(err, c.field) {
			t.Errorf("%s gives %v, want an invalid_params refusal for %s", c.name, err, c.field)
		}
		if err := (Mutation{MutationRequest: request}).Check(); !cmdRefusedAt(err, c.field) {
			t.Errorf("a mutation with %s gives %v, want an invalid_params refusal for %s", c.name, err, c.field)
		}
	}
	for _, command := range []Command{Delete{}, Rewind{Target: 4}, Reset{}, Branch{}, ModelPick{Model: "model-a"}, Compress{}} {
		request := valid
		request.Command = command
		if err := request.Check(); !cmdRefusedAt(err, "expected_generation") {
			t.Errorf("a %s request without a generation gives %v, want an invalid_params refusal", command.Operation(), err)
		}
		request.Generation = new(Generation(0))
		if err := request.Check(); err != nil {
			t.Errorf("a %s request at generation 0 gives %v", command.Operation(), err)
		}
	}
	for _, command := range []Command{ReasoningPick{}, Workspace{Cwd: "/w"}, EditorMCP{Fingerprint: "f"}, EditPolicy{Policy: EditAsk},
		Import{Sessions: []any{}}, Rename{Title: "t"}, Archive{Archived: true}, Sidebar{Unread: new(false)}} {
		request := valid
		request.Command = command
		if err := request.Check(); err != nil {
			t.Errorf("a %s request without a generation gives %v, want nil", command.Operation(), err)
		}
	}
}

// TestMutationRequestKey checks that the key and digest of a request are MutationKey over the payload of its command, that a command
// parsed from the wire payload gives the same digest, and that the guard and what only a commit reads never enter the digest.
func TestMutationRequestKey(t *testing.T) {
	request := MutationRequest{Principal: "principal-a", Session: "s-key", Request: "req-key", Revision: 2, Generation: new(Generation(5)),
		Command: Rewind{Target: 4}}
	key, digest, err := request.Key()
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	wantKey, wantDigest, _ := MutationKey("principal-a", "s-key", "req-key", OperationRewind, map[string]any{"target_message_id": 4}, 2,
		new(Generation(5)))
	if key != wantKey || digest != wantDigest {
		t.Errorf("Key() = %s, %s, want %s, %s", key, digest, wantKey, wantDigest)
	}
	want := sha256Hex(`{"payload":{"expected_generation":5,"expected_revision":2,"operation":"rewind","payload":{"target_message_id":4}},` +
		`"target":"s-key"}`)
	if digest != want {
		t.Errorf("the digest is %s, want %s", digest, want)
	}
	parsed, err := ParseMutation(OperationRewind, jsonx.NewObject("target_message_id", json.Number("4")))
	if err != nil {
		t.Fatalf("ParseMutation: %v", err)
	}
	fromWire := request
	fromWire.Command = parsed
	if _, got, err := fromWire.Key(); err != nil || got != digest {
		t.Errorf("the parsed command gives the digest %s, %v, want %s", got, err, digest)
	}
	committed := Mutation{MutationRequest: request, History: ClaimHistory{Actor: NewHistoryActor("default", "user-1", true)},
		Prepared: &PreparedMutation{Policy: map[string]any{"model": "model-a"}}, MediaRoot: "/media",
		Owner: &OwnerRule{HostSubject: "uid:1"}}
	committed.Guard = &GateRefusal{Reason: fault.ReasonCoordinationRequired, Field: "live"}
	if gotKey, got, err := committed.Key(); err != nil || gotKey != key || got != digest {
		t.Errorf("a mutation with a guard and commit fields gives %s, %s, %v, want %s, %s", gotKey, got, err, key, digest)
	}
	if _, _, err := (MutationRequest{}).Key(); !cmdRefusedAt(err, "command") {
		t.Errorf("a request without a command gives %v, want an invalid_params refusal for command", err)
	}
}

// TestDeferredPickCheck checks what a deferred pick must be before the store keeps it: a valid model or reasoning pick
// (test_runtime_picks_contract.py refuses a model pick with an empty model), named by an identity principal and request id.
func TestDeferredPickCheck(t *testing.T) {
	for _, pick := range []DeferredPick{
		{Command: ModelPick{Model: "model-a"}, Principal: "p", Request: "m1"},
		{Command: ModelPick{Model: "model-a", Reasoning: "low"}, Principal: "p", Request: "m3", Shown: "model-b"},
		{Command: &ModelPick{Model: "vendor/model-b"}, Principal: "messaging:chat", Request: "m2"},
		{Command: ReasoningPick{Effort: new("high")}, Principal: "p", Request: "r1"},
		{Command: ReasoningPick{}, Principal: "p", Request: "r2"},
	} {
		if err := pick.Check(); err != nil {
			t.Errorf("%#v.Check() = %v, want nil", pick, err)
		}
	}
	cases := []struct {
		pick  DeferredPick
		field string
	}{
		{DeferredPick{Command: ModelPick{Model: ""}, Principal: "p", Request: "m5"}, "model"},
		{DeferredPick{Command: ModelPick{Model: "model-a", Reasoning: "hgih"}, Principal: "p", Request: "m6"}, "reasoning"},
		{DeferredPick{Command: ReasoningPick{Effort: new("loud")}, Principal: "p", Request: "r3"}, "effort"},
		{DeferredPick{Command: Rename{Title: "t"}, Principal: "p", Request: "x"}, "operation"},
		{DeferredPick{Command: Workspace{Cwd: "/w"}, Principal: "p", Request: "x"}, "operation"},
		{DeferredPick{Principal: "p", Request: "x"}, "command"},
		{DeferredPick{Command: (*ReasoningPick)(nil), Principal: "p", Request: "x"}, "command"},
		{DeferredPick{Command: ModelPick{Model: "model-a"}, Request: "m1"}, "principal_id"},
		{DeferredPick{Command: ModelPick{Model: "model-a"}, Principal: "p"}, "request_id"},
		{DeferredPick{Command: ModelPick{}, Principal: "", Request: ""}, "principal_id"},
	}
	for _, c := range cases {
		if err := c.pick.Check(); !cmdRefusedAt(err, c.field) {
			t.Errorf("%#v.Check() = %v, want an invalid_params refusal for %s", c.pick, err, c.field)
		}
	}
}

// TestRuntimeVocabulary checks the wire words that stores, servers and clients share: the reasons of a Gone event, the status of a
// deferred receipt, and the request id that applies a deferred pick.
func TestRuntimeVocabulary(t *testing.T) {
	if GoneDelete != "delete" || GoneArchive != "archive" {
		t.Errorf("the Gone reasons are %s and %s", GoneDelete, GoneArchive)
	}
	if DeferredStatus != "deferred" {
		t.Errorf("DeferredStatus = %s", DeferredStatus)
	}
	if got := DeferredRequest("m1"); got != "deferred-pick:m1" {
		t.Errorf("DeferredRequest(m1) = %s, want deferred-pick:m1", got)
	}
}

// TestGenerationChains checks the session id of each generation that FirstGeneration walks (test_runtime_reads_contract.py, the room
// and local chains): an API chain starts at its own id, a room chain at the member's room id, and a local chain at the local id of the
// base request, and every later generation derives its id with the generation number, byte for byte as upstream derives it.
func TestGenerationChains(t *testing.T) {
	api := APIChain{Session: "api-conv"}
	if api.ID(0) != "api-conv" || api.ID(2) != APIGeneration("api-conv", 2) {
		t.Errorf("the API chain gives %s and %s", api.ID(0), api.ID(2))
	}
	if want := "api-" + sha256Hex("api-conv\x001")[:16]; api.ID(1) != want {
		t.Errorf("generation 1 of the API chain is %s, want %s", api.ID(1), want)
	}
	room := RoomChain{Identity: [4]string{"install", "room", "member", "profile"}}
	if want := "room_" + sha256Hex("install\x00room\x00member\x00profile")[:32]; room.ID(0) != want {
		t.Errorf("generation 0 of the room chain is %s, want %s", room.ID(0), want)
	}
	if want := "room_" + sha256Hex("install\x00room\x00member\x00profile\x001")[:32]; room.ID(1) != want ||
		room.ID(1) != RoomID(room.Identity, 1) {
		t.Errorf("generation 1 of the room chain is %s, want %s", room.ID(1), want)
	}
	local := LocalChain{Profile: "default", Principal: "bot", Base: "bot-chat"}
	if want := "local-" + sha256Hex(`["default","bot","bot-chat:3"]`); local.ID(3) != want {
		t.Errorf("generation 3 of the local chain is %s, want %s", local.ID(3), want)
	}
	if local.ID(0) != LocalID("default", "bot", "bot-chat") || local.ID(3) != LocalID("default", "bot", GenerationRequest("bot-chat", 3)) {
		t.Errorf("the local chain gives %s and %s", local.ID(0), local.ID(3))
	}
	for _, chain := range []GenerationChain{api, room, local} {
		if chain.ID(1) == chain.ID(2) || chain.ID(0) == chain.ID(1) {
			t.Errorf("the chain %#v repeats an id across generations", chain)
		}
	}
}

// TestNewHistoryActor checks that a history control actor carries the provider:user label of its subject, and none for a subject that
// maps to no label.
func TestNewHistoryActor(t *testing.T) {
	signed := NewHistoryActor("default", LoginPrefix+`["github","","octo"]`, true)
	if signed != (HistoryActor{Profile: "default", Subject: LoginPrefix + `["github","","octo"]`, Login: "github:octo", MayCreate: true}) {
		t.Errorf("a signed-in actor is %#v", signed)
	}
	local := NewHistoryActor("work", "uid:1000", false)
	if local != (HistoryActor{Profile: "work", Subject: "uid:1000"}) {
		t.Errorf("an operating system actor is %#v", local)
	}
}

// TestLocalSnapshotEqual checks that a prepared commit finds its snapshot unmoved when the receipt reads back with the same JSON values,
// whatever form its numbers and objects took, and moved when the receipt, the target or the revision of the target changed.
func TestLocalSnapshotEqual(t *testing.T) {
	receipt := map[string]any{"policy": map[string]any{"model": "model-a", "cwd": "/w"}, "lineage": []any{"s-1"}, "count": int64(2)}
	decoder := json.NewDecoder(strings.NewReader(`{"count": 2, "lineage": ["s-1"], "policy": {"cwd": "/w", "model": "model-a"}}`))
	decoder.UseNumber()
	var read map[string]any
	if err := decoder.Decode(&read); err != nil {
		t.Fatalf("decoding the receipt: %v", err)
	}
	prepared := LocalSnapshot{Receipt: receipt, Target: "s-1", TargetRevision: 3}
	if current := (LocalSnapshot{Receipt: read, Target: "s-1", TargetRevision: 3}); !prepared.Equal(current) || !current.Equal(prepared) {
		t.Error("a snapshot read back with the same values is not equal to the prepared one")
	}
	moved := []LocalSnapshot{
		{Receipt: read, Target: "s-2", TargetRevision: 3},
		{Receipt: read, Target: "s-1", TargetRevision: 4},
		{Receipt: map[string]any{"policy": map[string]any{"model": "model-b", "cwd": "/w"}, "lineage": []any{"s-1"}, "count": 2},
			Target: "s-1", TargetRevision: 3},
		{Receipt: map[string]any{"policy": map[string]any{"model": "model-a", "cwd": "/w"}, "lineage": []any{"s-1"}}, Target: "s-1",
			TargetRevision: 3},
	}
	for _, current := range moved {
		if prepared.Equal(current) {
			t.Errorf("the snapshot %#v is equal to the prepared one, want moved", current)
		}
	}
}
