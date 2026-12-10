package authority

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// TestMutationRequestCheck verifies validation ordering and invalid_params errors for MutationRequest and Mutation.
func TestMutationRequestCheck(t *testing.T) {
	valid := MutationRequest{Principal: "principal-a", Session: "s-shape", Request: "r", Command: Sidebar{Pinned: new(true)}}
	if err := valid.Check(); err != nil {
		t.Fatalf("valid Check() = %v", err)
	}
	if err := (Mutation{MutationRequest: valid, Owner: &OwnerRule{}, MediaRoot: "/media"}).Check(); err != nil {
		t.Errorf("valid Mutation.Check() = %v", err)
	}
	guarded := valid
	guarded.Guard = &GateRefusal{Reason: fault.ReasonCoordinationRequired, Field: "live"}
	if err := guarded.Check(); err != nil {
		t.Errorf("guarded Check() = %v, want nil (guard runs after replay check)", err)
	}
	pointed := valid
	pointed.Command = &Sidebar{Hidden: new(true)}
	if err := pointed.Check(); err != nil {
		t.Errorf("pointer command Check() = %v", err)
	}
	cases := []struct {
		name  string
		edit  func(r *MutationRequest)
		field string
	}{
		{"empty principal", func(r *MutationRequest) { r.Principal = "" }, "principal_id"},
		{"request exceeding 1024 runes", func(r *MutationRequest) { r.Request = strings.Repeat("x", IdentityMax+1) }, "request_id"},
		{"empty session", func(r *MutationRequest) { r.Session = "" }, "session_id"},
		{"negative revision", func(r *MutationRequest) { r.Revision = -1 }, "expected_revision"},
		{"negative generation", func(r *MutationRequest) { r.Generation = new(Generation(-1)) }, "expected_generation"},
		{"delete missing generation", func(r *MutationRequest) { r.Command = Delete{} }, "expected_generation"},
		{"empty sidebar", func(r *MutationRequest) { r.Command = Sidebar{} }, "payload"},
		{"nil command", func(r *MutationRequest) { r.Command = nil }, "command"},
		{"nil command pointer", func(r *MutationRequest) { r.Command = (*Sidebar)(nil) }, "command"},
		{"unknown edit policy", func(r *MutationRequest) { r.Command = EditPolicy{Policy: "never"} }, "policy"},
		{"model pick missing model", func(r *MutationRequest) {
			r.Command, r.Generation = ModelPick{}, new(Generation(0))
		}, "model"},
		{"rewind missing target", func(r *MutationRequest) {
			r.Command, r.Generation = Rewind{}, new(Generation(0))
		}, "target_message_id"},
		{"non-object import entry", func(r *MutationRequest) { r.Command = Import{Sessions: []any{1}} }, "sessions"},
		{"assigned project missing id", func(r *MutationRequest) {
			r.Command = Sidebar{Project: &ProjectMembership{State: ProjectAssigned}}
		}, "project_membership"},
		{"blank workspace cwd", func(r *MutationRequest) { r.Command = Workspace{Cwd: " "} }, "cwd"},
		{"keep_last without partial", func(r *MutationRequest) {
			r.Command, r.Generation = Compress{KeepLast: 2}, new(Generation(0))
		}, "keep_last"},
		{"principal checked before revision", func(r *MutationRequest) { r.Principal, r.Revision = "", -1 }, "principal_id"},
		{"revision checked before command", func(r *MutationRequest) {
			r.Revision, r.Command = -1, EditPolicy{Policy: "never"}
		}, "expected_revision"},
		{"command checked before generation", func(r *MutationRequest) {
			r.Command, r.Generation = EditPolicy{Policy: "never"}, new(Generation(-1))
		}, "policy"},
	}
	for _, c := range cases {
		request := valid
		c.edit(&request)
		if err := request.Check(); !cmdRefusedAt(err, c.field) {
			t.Errorf("%s: Check() = %v, want invalid_params for %s", c.name, err, c.field)
		}
		if err := (Mutation{MutationRequest: request}).Check(); !cmdRefusedAt(err, c.field) {
			t.Errorf("%s: Mutation.Check() = %v, want invalid_params for %s", c.name, err, c.field)
		}
	}
	for _, command := range []Command{Delete{}, Rewind{Target: 4}, Reset{}, Branch{}, ModelPick{Model: "model-a"}, Compress{}} {
		request := valid
		request.Command = command
		if err := request.Check(); !cmdRefusedAt(err, "expected_generation") {
			t.Errorf("%s without generation: Check() = %v, want invalid_params", command.Operation(), err)
		}
		request.Generation = new(Generation(0))
		if err := request.Check(); err != nil {
			t.Errorf("%s at generation 0: Check() = %v", command.Operation(), err)
		}
	}
	for _, command := range []Command{ReasoningPick{}, Workspace{Cwd: "/w"}, EditorMCP{Fingerprint: "f"}, EditPolicy{Policy: EditAsk},
		Import{Sessions: []any{}}, Rename{Title: "t"}, Archive{Archived: true}, Sidebar{Unread: new(false)}} {
		request := valid
		request.Command = command
		if err := request.Check(); err != nil {
			t.Errorf("%s without generation: Check() = %v, want nil", command.Operation(), err)
		}
	}
}

// TestMutationRequestKey verifies key/digest parity with MutationKey and exclusion of non-wire Mutation fields.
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
		t.Errorf("Key() = %s, %s; want %s, %s", key, digest, wantKey, wantDigest)
	}
	want := sha256Hex(`{"payload":{"expected_generation":5,"expected_revision":2,"operation":"rewind","payload":{"target_message_id":4}},` +
		`"target":"s-key"}`)
	if digest != want {
		t.Errorf("digest = %s, want %s", digest, want)
	}
	parsed, err := ParseMutation(OperationRewind, jsonx.NewObject("target_message_id", json.Number("4")))
	if err != nil {
		t.Fatalf("ParseMutation: %v", err)
	}
	fromWire := request
	fromWire.Command = parsed
	if _, got, err := fromWire.Key(); err != nil || got != digest {
		t.Errorf("parsed command digest = %s, %v; want %s", got, err, digest)
	}
	committed := Mutation{MutationRequest: request, History: ClaimHistory{Actor: NewHistoryActor("default", "user-1", true)},
		Prepared: &PreparedMutation{Policy: map[string]any{"model": "model-a"}}, MediaRoot: "/media",
		Owner: &OwnerRule{HostSubject: "uid:1"}}
	committed.Guard = &GateRefusal{Reason: fault.ReasonCoordinationRequired, Field: "live"}
	if gotKey, got, err := committed.Key(); err != nil || gotKey != key || got != digest {
		t.Errorf("committed Mutation Key() = %s, %s, %v; want %s, %s", gotKey, got, err, key, digest)
	}
	if _, _, err := (MutationRequest{}).Key(); !cmdRefusedAt(err, "command") {
		t.Errorf("empty MutationRequest.Key() = %v, want invalid_params for command", err)
	}
}

// TestDeferredPickCheck verifies DeferredPick validation for model and reasoning picks.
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
			t.Errorf("%#v.Check() = %v, want invalid_params for %s", c.pick, err, c.field)
		}
	}
}

// TestRuntimeVocabulary pins Gone reasons, DeferredStatus, and DeferredRequest formatting.
func TestRuntimeVocabulary(t *testing.T) {
	if GoneDelete != "delete" || GoneArchive != "archive" {
		t.Errorf("Gone reasons = %s, %s", GoneDelete, GoneArchive)
	}
	if DeferredStatus != "deferred" {
		t.Errorf("DeferredStatus = %s", DeferredStatus)
	}
	if got := DeferredRequest("m1"); got != "deferred-pick:m1" {
		t.Errorf("DeferredRequest(m1) = %s, want deferred-pick:m1", got)
	}
}

// TestGenerationChains verifies API, room, and local generation chain ID derivation.
func TestGenerationChains(t *testing.T) {
	api := APIChain{Session: "api-conv"}
	if api.ID(0) != "api-conv" || api.ID(2) != APIGeneration("api-conv", 2) {
		t.Errorf("API chain = %s, %s", api.ID(0), api.ID(2))
	}
	if want := "api-" + sha256Hex("api-conv\x001")[:16]; api.ID(1) != want {
		t.Errorf("API chain gen 1 = %s, want %s", api.ID(1), want)
	}
	room := RoomChain{Identity: [4]string{"install", "room", "member", "profile"}}
	if want := "room_" + sha256Hex("install\x00room\x00member\x00profile")[:32]; room.ID(0) != want {
		t.Errorf("room chain gen 0 = %s, want %s", room.ID(0), want)
	}
	if want := "room_" + sha256Hex("install\x00room\x00member\x00profile\x001")[:32]; room.ID(1) != want ||
		room.ID(1) != RoomID(room.Identity, 1) {
		t.Errorf("room chain gen 1 = %s, want %s", room.ID(1), want)
	}
	local := LocalChain{Profile: "default", Principal: "bot", Base: "bot-chat"}
	if want := "local-" + sha256Hex(`["default","bot","bot-chat:3"]`); local.ID(3) != want {
		t.Errorf("local chain gen 3 = %s, want %s", local.ID(3), want)
	}
	if local.ID(0) != LocalID("default", "bot", "bot-chat") || local.ID(3) != LocalID("default", "bot", GenerationRequest("bot-chat", 3)) {
		t.Errorf("local chain = %s, %s", local.ID(0), local.ID(3))
	}
	for _, chain := range []GenerationChain{api, room, local} {
		if chain.ID(1) == chain.ID(2) || chain.ID(0) == chain.ID(1) {
			t.Errorf("chain %#v produced duplicate generation IDs", chain)
		}
	}
}

// TestNewHistoryActor verifies LoginLabel population on NewHistoryActor.
func TestNewHistoryActor(t *testing.T) {
	signed := NewHistoryActor("default", LoginPrefix+`["github","","octo"]`, true)
	if signed != (HistoryActor{Profile: "default", Subject: LoginPrefix + `["github","","octo"]`, Login: "github:octo", MayCreate: true}) {
		t.Errorf("signed-in actor = %#v", signed)
	}
	local := NewHistoryActor("work", "uid:1000", false)
	if local != (HistoryActor{Profile: "work", Subject: "uid:1000"}) {
		t.Errorf("OS actor = %#v", local)
	}
}

// TestLocalSnapshotEqual verifies value equality for LocalSnapshot across JSON decoding representations.
func TestLocalSnapshotEqual(t *testing.T) {
	receipt := map[string]any{"policy": map[string]any{"model": "model-a", "cwd": "/w"}, "lineage": []any{"s-1"}, "count": int64(2)}
	decoder := json.NewDecoder(strings.NewReader(`{"count": 2, "lineage": ["s-1"], "policy": {"cwd": "/w", "model": "model-a"}}`))
	decoder.UseNumber()
	var read map[string]any
	if err := decoder.Decode(&read); err != nil {
		t.Fatalf("decoding receipt: %v", err)
	}
	prepared := LocalSnapshot{Receipt: receipt, Target: "s-1", TargetRevision: 3}
	if current := (LocalSnapshot{Receipt: read, Target: "s-1", TargetRevision: 3}); !prepared.Equal(current) || !current.Equal(prepared) {
		t.Error("equivalent decoded snapshots failed Equal")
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
			t.Errorf("distinct snapshot %#v matched prepared", current)
		}
	}
}
