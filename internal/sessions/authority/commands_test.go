package authority

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// cmdReading pairs a decoder name with a decoded payload value.
type cmdReading struct {
	name  string
	value any
}

// cmdReadings decodes text using both jsonx.DecodeLoose and encoding/json.UseNumber.
func cmdReadings(t *testing.T, text string) []cmdReading {
	t.Helper()
	loose, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		t.Fatalf("jsonx.DecodeLoose(%s): %v", text, err)
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var plain any
	if err := decoder.Decode(&plain); err != nil {
		t.Fatalf("decoding %s with UseNumber: %v", text, err)
	}
	return []cmdReading{{"DecodeLoose", loose}, {"UseNumber", plain}}
}

// cmdRefusedAt reports whether err is an invalid_params refusal for field.
func cmdRefusedAt(err error, field string) bool {
	refusal, ok := errors.AsType[*fault.Refusal](err)
	return ok && refusal.Reason == fault.ReasonInvalidParams && refusal.Field == field
}

// cmdSame reports whether two commands share type, payload, and fields (comparing Import by payload).
func cmdSame(got, want Command) bool {
	if reflect.TypeOf(got) != reflect.TypeOf(want) || !jsonx.Equal(got.Payload(), want.Payload()) {
		return false
	}
	if _, ok := want.(Import); ok {
		return true
	}
	return reflect.DeepEqual(got, want)
}

// cmdValidCases returns valid mutation operation/payload/command fixtures.
func cmdValidCases() []struct {
	operation, payload string
	command            Command
} {
	return []struct {
		operation, payload string
		command            Command
	}{
		{"model", `{"model": "model-a", "provider": "vendor-a", "reasoning": "high"}`,
			ModelPick{Model: "model-a", Provider: "vendor-a", Reasoning: "high"}},
		{"branch", `{"title": "b", "through_message_id": 3, "mcp_servers": {"fingerprint": "f"}}`,
			Branch{Title: new("b"), Through: 3, Fingerprint: new("f")}},
		{"reasoning", `{"effort": null}`, ReasoningPick{}},
		{"reasoning", `{"effort": "XHigh"}`, ReasoningPick{Effort: new("XHigh")}},
		{"workspace", `{"cwd": "/w"}`, Workspace{Cwd: "/w"}},
		{"editor_mcp", `{"mcp_servers": {"fingerprint": "f"}}`, EditorMCP{Fingerprint: "f"}},
		{"edit_policy", `{"policy": "session"}`, EditPolicy{Policy: "session"}},
		{"compress", `{"focus": "x", "partial": true, "keep_last": 2}`, Compress{Focus: new("x"), Partial: new(true), KeepLast: 2}},
		{"delete", `{}`, Delete{}},
		{"delete", `{"keep_pinned": true}`, Delete{KeepPinned: new(true)}},
		{"reset", `{}`, Reset{}},
		{"import", `{"sessions": [{"id": "s"}]}`, Import{Sessions: []any{map[string]any{"id": "s"}}}},
		{"rewind", `{"target_message_id": 4, "preserve_compaction_handoff": false}`, Rewind{Target: 4, PreserveHandoff: new(false)}},
		{"rename", `{"title": "t"}`, Rename{Title: "t"}},
		{"archive", `{"archived": true}`, Archive{Archived: true}},
		{"sidebar", `{"pinned": true, "unread": false}`, Sidebar{Pinned: new(true), Unread: new(false)}},
		{"model", `{"model": " model-a ", "confirm": "token"}`, ModelPick{Model: " model-a ", Confirm: "token"}},
		{"model", `{"model": "vendor/model-b", "reasoning": " OFF "}`, ModelPick{Model: "vendor/model-b", Reasoning: " OFF "}},
		{"branch", `{}`, Branch{}},
		{"branch", `{"title": "", "mcp_servers": {"fingerprint": ""}}`, Branch{Title: new(""), Fingerprint: new("")}},
		{"branch", `{"through_message_id": 9223372036854775807}`, Branch{Through: math.MaxInt64}},
		{"reasoning", `{"effort": "\tnone\n"}`, ReasoningPick{Effort: new("\tnone\n")}},
		{"reasoning", `{"effort": "disabled"}`, ReasoningPick{Effort: new("disabled")}},
		{"reasoning", `{"effort": "ultra"}`, ReasoningPick{Effort: new("ultra")}},
		{"workspace", `{"cwd": " /w "}`, Workspace{Cwd: " /w "}},
		{"edit_policy", `{"policy": "ask"}`, EditPolicy{Policy: "ask"}},
		{"edit_policy", `{"policy": "workspace_session"}`, EditPolicy{Policy: "workspace_session"}},
		{"compress", `{}`, Compress{}},
		{"compress", `{"focus": "", "preview": true, "partial": false}`, Compress{Focus: new(""), Preview: new(true), Partial: new(false)}},
		{"delete", `{"keep_pinned": false}`, Delete{KeepPinned: new(false)}},
		{"import", `{"sessions": []}`, Import{Sessions: []any{}}},
		{"import", `{"sessions": [{"id": "s", "messages": [{"role": "user", "content": "hi"}]}, {"id": "t"}]}`,
			Import{Sessions: []any{map[string]any{"id": "s", "messages": []any{map[string]any{"role": "user", "content": "hi"}}},
				map[string]any{"id": "t"}}}},
		{"rewind", `{"target_message_id": 7}`, Rewind{Target: 7}},
		{"rename", `{"title": ""}`, Rename{Title: ""}},
		{"archive", `{"archived": false}`, Archive{Archived: false}},
		{"sidebar", `{"title": "t", "archived": true, "hidden": false}`, Sidebar{Title: new("t"), Archived: new(true), Hidden: new(false)}},
		{"sidebar", `{"project_membership": {"state": "assigned", "project_id": "p-1"}}`,
			Sidebar{Project: &ProjectMembership{State: ProjectAssigned, Project: "p-1"}}},
		{"sidebar", `{"pinned": false, "project_membership": {"state": "detached"}}`,
			Sidebar{Pinned: new(false), Project: &ProjectMembership{State: ProjectDetached}}},
		{"sidebar", `{"project_membership": {"state": "auto"}}`, Sidebar{Project: &ProjectMembership{State: ProjectAuto}}},
	}
}

// TestParseMutationRoundTrips verifies ParseMutation round-tripping under DecodeLoose and UseNumber.
func TestParseMutationRoundTrips(t *testing.T) {
	for _, c := range cmdValidCases() {
		for _, reading := range cmdReadings(t, c.payload) {
			got, err := ParseMutation(c.operation, reading.value)
			if err != nil {
				t.Errorf("ParseMutation(%s, %s) [%s]: %v", c.operation, c.payload, reading.name, err)
				continue
			}
			if !cmdSame(got, c.command) {
				t.Errorf("ParseMutation(%s, %s) [%s] = %#v, want %#v", c.operation, c.payload, reading.name, got, c.command)
			}
			if got.Operation() != c.operation {
				t.Errorf("%s %s Operation() = %s", c.operation, c.payload, got.Operation())
			}
			if !jsonx.Equal(got.Payload(), reading.value) {
				t.Errorf("%s %s [%s] Payload() = %v", c.operation, c.payload, reading.name, got.Payload())
			}
			again, err := ParseMutation(got.Operation(), got.Payload())
			if err != nil || !cmdSame(again, got) {
				t.Errorf("re-parsing %#v Payload() = %#v, %v", got, again, err)
			}
		}
	}
}

// TestParseMutationReadsGoValues verifies Go map, pointer, slice, and integer handling in ParseMutation.
func TestParseMutationReadsGoValues(t *testing.T) {
	workspace, err := ParseMutation(OperationWorkspace, map[string]string{"cwd": "/w"})
	if err != nil || !cmdSame(workspace, Workspace{Cwd: "/w"}) {
		t.Errorf("string map parsed as %#v, %v", workspace, err)
	}
	rename, err := ParseMutation(OperationRename, &map[string]any{"title": "t"})
	if err != nil || !cmdSame(rename, Rename{Title: "t"}) {
		t.Errorf("map pointer parsed as %#v, %v", rename, err)
	}
	imported, err := ParseMutation(OperationImport, map[string]any{"sessions": []map[string]any{{"id": "s"}}})
	if err != nil || !cmdSame(imported, Import{Sessions: []any{map[string]any{"id": "s"}}}) {
		t.Errorf("slice of maps parsed as %#v, %v", imported, err)
	}
	rewind, err := ParseMutation(OperationRewind, map[string]any{"target_message_id": uint8(4), "preserve_compaction_handoff": true})
	if err != nil || !cmdSame(rewind, Rewind{Target: 4, PreserveHandoff: new(true)}) {
		t.Errorf("uint8 target_message_id parsed as %#v, %v", rewind, err)
	}
	if _, err := ParseMutation(OperationRewind, map[string]any{"target_message_id": float64(4)}); !cmdRefusedAt(err, "target_message_id") {
		t.Errorf("float64 target_message_id = %v, want invalid_params for target_message_id", err)
	}
	if _, err := ParseMutation(OperationRewind, map[string]any{"target_message_id": uint64(math.MaxInt64) + 1}); !cmdRefusedAt(err,
		"target_message_id") {
		t.Errorf("overflow target_message_id = %v, want invalid_params for target_message_id", err)
	}
}

// TestParseMutationRefuses verifies invalid_params field rejections for malformed mutation payloads.
func TestParseMutationRefuses(t *testing.T) {
	cases := []struct{ operation, payload, field string }{
		{"model", `{"model": " "}`, "model"},
		{"model", `{"model": "m", "reasoning": "hgih"}`, "reasoning"},
		{"model", `{"model": "m", "extra": "x"}`, "extra"},
		{"branch", `{"through_message_id": 0}`, "through_message_id"},
		{"branch", `{"mcp_servers": {"fingerprint": 1}}`, "mcp_servers"},
		{"reasoning", `{"effort": "loud"}`, "effort"},
		{"workspace", `{"cwd": "  "}`, "cwd"},
		{"edit_policy", `{"policy": "never"}`, "policy"},
		{"compress", `{"keep_last": 2}`, "keep_last"},
		{"compress", `{"preview": 1}`, "preview"},
		{"delete", `{"x": 1}`, "x"},
		{"delete", `{"keep_pinned": 1}`, "keep_pinned"},
		{"import", `{"sessions": {}}`, "sessions"},
		{"rewind", `{"target_message_id": true}`, "target_message_id"},
		{"rename", `{"title": 1}`, "title"},
		{"archive", `{"archived": 1}`, "archived"},
		{"sidebar", `{}`, "payload"},
		{"sidebar", `{"color": "red"}`, "color"},
		{"unknown", `{}`, "operation"},
		{"", `{}`, "operation"},
		{"rename", `["title"]`, "payload"},
		{"model", `{"provider": "vendor-a"}`, "model"},
		{"model", `{"model": 5}`, "model"},
		{"model", `{"model": "model-a", "provider": ""}`, "provider"},
		{"branch", `{"through_message_id": 3.0}`, "through_message_id"},
		{"branch", `{"through_message_id": 99999999999999999999}`, "through_message_id"},
		{"branch", `{"through_message_id": -3}`, "through_message_id"},
		{"branch", `{"mcp_servers": {"fingerprint": "f", "extra": 1}}`, "mcp_servers"},
		{"branch", `{"mcp_servers": {}}`, "mcp_servers"},
		{"branch", `{"title": null}`, "title"},
		{"branch", `{"x": 1}`, "x"},
		{"reasoning", `{}`, "effort"},
		{"reasoning", `{"effort": "high", "x": 1}`, "x"},
		{"reasoning", `{"effort": 3}`, "effort"},
		{"reasoning", `{"effort": "on"}`, "effort"},
		{"workspace", `{"cwd": "/w", "x": 1}`, "x"},
		{"workspace", `{"cwd": null}`, "cwd"},
		{"editor_mcp", `{"mcp_servers": "f"}`, "mcp_servers"},
		{"editor_mcp", `{}`, "mcp_servers"},
		{"edit_policy", `{"policy": "Session"}`, "policy"},
		{"edit_policy", `{"policy": " ask"}`, "policy"},
		{"compress", `{"partial": false, "keep_last": 2}`, "keep_last"},
		{"compress", `{"partial": true, "keep_last": 0}`, "keep_last"},
		{"compress", `{"partial": true, "keep_last": true}`, "keep_last"},
		{"compress", `{"partial": true, "keep_last": 2.0}`, "keep_last"},
		{"compress", `{"focus": 1}`, "focus"},
		{"compress", `{"partial": "yes"}`, "partial"},
		{"compress", `{"x": 1}`, "x"},
		{"delete", `{"keep_pinned": null}`, "keep_pinned"},
		{"reset", `{"x": 1}`, "x"},
		{"import", `{"sessions": [1]}`, "sessions"},
		{"import", `{"sessions": [{"id": "s"}, null]}`, "sessions"},
		{"import", `{"sessions": [{"id": "s"}], "x": 1}`, "x"},
		{"import", `{}`, "sessions"},
		{"rewind", `{}`, "target_message_id"},
		{"rewind", `{"target_message_id": -4}`, "target_message_id"},
		{"rewind", `{"target_message_id": 4, "preserve_compaction_handoff": null}`, "preserve_compaction_handoff"},
		{"rewind", `{"target_message_id": 4, "x": 1}`, "x"},
		{"rename", `{"title": "t", "x": 1}`, "x"},
		{"rename", `{}`, "title"},
		{"archive", `{}`, "archived"},
		{"sidebar", `{"pinned": 1}`, "pinned"},
		{"sidebar", `{"title": null}`, "title"},
		{"sidebar", `{"title": "t", "unread": "yes"}`, "unread"},
		{"sidebar", `{"project_membership": null}`, "project_membership"},
		{"sidebar", `{"project_membership": {"state": "assigned"}}`, "project_membership"},
		{"sidebar", `{"project_membership": {"state": "assigned", "project_id": "  "}}`, "project_membership"},
		{"sidebar", `{"project_membership": {"state": "assigned", "project_id": 1}}`, "project_membership"},
		{"sidebar", `{"project_membership": {"state": "auto", "project_id": "p"}}`, "project_membership"},
		{"sidebar", `{"project_membership": {"state": "detached", "project_id": null}}`, "project_membership"},
		{"sidebar", `{"project_membership": {"state": "other"}}`, "project_membership"},
		{"model", `"text"`, "payload"},
		{"reset", `null`, "payload"},
		{"reset", `1`, "payload"},
	}
	for _, c := range cases {
		for _, reading := range cmdReadings(t, c.payload) {
			command, err := ParseMutation(c.operation, reading.value)
			if !cmdRefusedAt(err, c.field) {
				t.Errorf("ParseMutation(%q, %s) [%s] = %#v, %v; want invalid_params for %s", c.operation, c.payload,
					reading.name, command, err, c.field)
			}
			if command != nil {
				t.Errorf("ParseMutation(%q, %s) returned non-nil command %#v on error", c.operation, c.payload, command)
			}
		}
	}
}

// TestOperationsAreClosed verifies all 14 operations map 1:1 to Command implementations.
func TestOperationsAreClosed(t *testing.T) {
	operations := Operations()
	if len(operations) != 14 || len(slices.Compact(slices.Sorted(slices.Values(operations)))) != 14 {
		t.Fatalf("Operations() = %v, want 14 distinct operations", operations)
	}
	types := map[string]reflect.Type{}
	for _, c := range cmdValidCases() {
		operation := c.command.Operation()
		if known, ok := types[operation]; ok && known != reflect.TypeOf(c.command) {
			t.Errorf("operation %s mapped to multiple types: %v and %v", operation, known, reflect.TypeOf(c.command))
		}
		types[operation] = reflect.TypeOf(c.command)
	}
	for _, operation := range operations {
		if _, ok := types[operation]; !ok {
			t.Errorf("missing Command case for operation %s", operation)
		}
	}
	if len(types) != len(operations) {
		t.Errorf("mapped %d operations, want %d", len(types), len(operations))
	}
}

// TestGenerationRequired verifies which operations require expected_generation.
func TestGenerationRequired(t *testing.T) {
	required := []string{OperationDelete, OperationRewind, OperationReset, OperationBranch, OperationModel, OperationCompress}
	for _, operation := range append(Operations(), "unknown", "") {
		if got, want := GenerationRequired(operation), slices.Contains(required, operation); got != want {
			t.Errorf("GenerationRequired(%q) = %v, want %v", operation, got, want)
		}
	}
}

// TestReasoningLevels verifies valid reasoning effort values, whitespace trimming, and Turkish dotted-I handling.
func TestReasoningLevels(t *testing.T) {
	for _, level := range []string{"none", "false", "disabled", "off", "minimal", "low", "medium", "high", "xhigh", "max", "ultra",
		"XHigh", " High ", "\tMAX\n", "\u00a0low\u3000", "None"} {
		if !reasoningLevel(level) {
			t.Errorf("reasoningLevel(%q) = false, want true", level)
		}
	}
	for _, level := range []string{"", " ", "hgih", "loud", "on", "enabled", "x high", "mİnimal", "dİsabled", "min imal"} {
		if reasoningLevel(level) {
			t.Errorf("reasoningLevel(%q) = true, want false", level)
		}
	}
	if !slices.Equal(reasoningEfforts(), []string{"minimal", "low", "medium", "high", "xhigh", "max", "ultra"}) {
		t.Errorf("reasoningEfforts() = %v", reasoningEfforts())
	}
	if !slices.Equal(reasoningOff(), []string{"none", "false", "disabled", "off"}) {
		t.Errorf("reasoningOff() = %v", reasoningOff())
	}
}

// TestProjectMembership verifies ProjectMembership serialization, database storage mapping, and character length validation.
func TestProjectMembership(t *testing.T) {
	assigned := ProjectMembership{State: ProjectAssigned, Project: "p-1"}
	if !jsonx.Equal(assigned.Wire(), map[string]any{"state": "assigned", "project_id": "p-1"}) || *assigned.Stored() != "p-1" {
		t.Errorf("assigned Wire=%v Stored=%v", assigned.Wire(), assigned.Stored())
	}
	detached := ProjectMembership{State: ProjectDetached}
	if !jsonx.Equal(detached.Wire(), map[string]any{"state": "detached"}) || detached.Stored() == nil || *detached.Stored() != "" {
		t.Errorf("detached Wire=%v Stored=%v", detached.Wire(), detached.Stored())
	}
	auto := ProjectMembership{State: ProjectAuto}
	if !jsonx.Equal(auto.Wire(), map[string]any{"state": "auto"}) || auto.Stored() != nil {
		t.Errorf("auto Wire=%v Stored=%v", auto.Wire(), auto.Stored())
	}
	for _, membership := range []ProjectMembership{assigned, detached, auto,
		{State: ProjectAssigned, Project: strings.Repeat("é", ProjectMax)},
		{State: ProjectAssigned, Project: strings.Repeat("a", ProjectMax-1) + "\xed\xa0\x80"},
		{State: ProjectAssigned, Project: " p "}} {
		if err := membership.Check(); err != nil {
			t.Errorf("%#v.Check() = %v, want nil", membership, err)
		}
		parsed, err := ParseProjectMembership(membership)
		if err != nil || parsed != membership {
			t.Errorf("ParseProjectMembership(%#v) = %#v, %v", membership, parsed, err)
		}
		pointed, err := ParseProjectMembership(&membership)
		if err != nil || pointed != membership {
			t.Errorf("ParseProjectMembership(&%#v) = %#v, %v", membership, pointed, err)
		}
		wired, err := ParseProjectMembership(membership.Wire())
		if err != nil || wired != membership {
			t.Errorf("ParseProjectMembership(%#v.Wire()) = %#v, %v", membership, wired, err)
		}
	}
	for _, membership := range []ProjectMembership{
		{State: ProjectAssigned},
		{State: ProjectAssigned, Project: " \u3000\t"},
		{State: ProjectAssigned, Project: strings.Repeat("a", ProjectMax+1)},
		{State: ProjectAssigned, Project: strings.Repeat("a", ProjectMax) + "\xed\xa0\x80"},
		{State: ProjectDetached, Project: "p"},
		{State: ProjectAuto, Project: "p"},
		{State: "other"},
		{}} {
		if err := membership.Check(); !cmdRefusedAt(err, "project_membership") {
			t.Errorf("%#v.Check() = %v, want invalid_params for project_membership", membership, err)
		}
		if _, err := ParseProjectMembership(membership); !cmdRefusedAt(err, "project_membership") {
			t.Errorf("ParseProjectMembership(%#v) = %v, want invalid_params for project_membership", membership, err)
		}
	}
	for _, value := range []any{nil, (*ProjectMembership)(nil), "assigned", []any{"assigned"},
		map[string]any{"state": "assigned", "project_id": "p", "x": 1}, map[string]any{"state": 1}} {
		if _, err := ParseProjectMembership(value); !cmdRefusedAt(err, "project_membership") {
			t.Errorf("ParseProjectMembership(%#v) = %v, want invalid_params for project_membership", value, err)
		}
	}
}

// TestCommandVocabulary pins shared operation names, edit policies, project states, metadata fields, and rewind detail strings.
func TestCommandVocabulary(t *testing.T) {
	if !slices.Equal(Operations(), []string{"model", "branch", "reasoning", "workspace", "editor_mcp", "edit_policy", "compress",
		"delete", "reset", "import", "rewind", "rename", "archive", "sidebar"}) {
		t.Errorf("Operations() = %v", Operations())
	}
	if EditAsk != "ask" || EditWorkspaceSession != "workspace_session" || EditSession != "session" {
		t.Errorf("edit policies = %s, %s, %s", EditAsk, EditWorkspaceSession, EditSession)
	}
	if ProjectAssigned != "assigned" || ProjectDetached != "detached" || ProjectAuto != "auto" || ProjectMax != 256 {
		t.Errorf("project states = %s, %s, %s (cap %d)", ProjectAssigned, ProjectDetached, ProjectAuto, ProjectMax)
	}
	if !slices.Equal(MetadataFields(), []string{"title", "archived", "hidden", "pinned", "unread"}) {
		t.Errorf("MetadataFields() = %v", MetadataFields())
	}
	if CompactedTargetDetail != "compacted: target user message was summarized when the session was compressed" ||
		!strings.HasPrefix(CompactedTargetDetail, CompactedPrefix) || CompactedPrefix != "compacted:" {
		t.Errorf("CompactedTargetDetail=%q CompactedPrefix=%q", CompactedTargetDetail, CompactedPrefix)
	}
}

// TestMutationKey verifies receipt key and digest fingerprinting for MutationKey.
func TestMutationKey(t *testing.T) {
	key, digest, err := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": true}, 0, nil)
	if err != nil {
		t.Fatalf("MutationKey: %v", err)
	}
	if want := sha256Hex(`{"payload":{"principal":"principal-a","request":"req-key"},"target":"s-key"}`); key != want {
		t.Errorf("receipt key = %s, want %s", key, want)
	}
	want := sha256Hex(`{"payload":{"expected_revision":0,"operation":"sidebar","payload":{"pinned":true}},"target":"s-key"}`)
	if digest != want {
		t.Errorf("receipt digest = %s, want %s", digest, want)
	}
	if len(key) != 64 || len(digest) != 64 || strings.ToLower(key) != key || strings.ToLower(digest) != digest {
		t.Errorf("key=%s digest=%s must be 64 lowercase hex chars", key, digest)
	}
	_, fenced, err := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": true}, 0,
		new(Generation(3)))
	if err != nil {
		t.Fatalf("MutationKey with generation: %v", err)
	}
	want = sha256Hex(`{"payload":{"expected_generation":3,"expected_revision":0,"operation":"sidebar","payload":{"pinned":true}},` +
		`"target":"s-key"}`)
	if fenced != want {
		t.Errorf("fenced digest = %s, want %s", fenced, want)
	}
	otherKey, other, err := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": false}, 0, nil)
	if err != nil || otherKey != key || other == digest {
		t.Errorf("mismatched payload under same key: key=%s digest=%s err=%v", otherKey, other, err)
	}
	ordered := jsonx.NewObject("title", "b", "through_message_id", json.Number("3"))
	_, fromObject, err := MutationKey("p", "s", "r", OperationBranch, ordered, 1, new(Generation(0)))
	if err != nil {
		t.Fatalf("MutationKey(ordered): %v", err)
	}
	_, fromMap, err := MutationKey("p", "s", "r", OperationBranch, map[string]any{"through_message_id": int64(3), "title": "b"}, 1,
		new(Generation(0)))
	if err != nil || fromMap != fromObject {
		t.Errorf("container digest mismatch: %s vs %s (%v)", fromObject, fromMap, err)
	}
	command := Branch{Title: new("b"), Through: 3}
	_, fromCommand, err := MutationKey("p", "s", "r", command.Operation(), command.Payload(), 1, new(Generation(0)))
	if err != nil || fromCommand != fromObject {
		t.Errorf("command vs payload digest mismatch: %s vs %s (%v)", fromCommand, fromObject, err)
	}
	if _, _, err := MutationKey("p", "s", "r", OperationSidebar, map[string]any{"x": math.NaN()}, 0, nil); !invalidParams(err) {
		t.Errorf("NaN payload = %v, want invalid_params", err)
	}
}

// TestReceiptKey verifies identity validation order and key parity with MutationKey.
func TestReceiptKey(t *testing.T) {
	key, err := ReceiptKey("principal-a", "s-key", "req-key")
	want, _, _ := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": true}, 0, nil)
	if err != nil || key != want {
		t.Errorf("ReceiptKey = %s, %v; want %s", key, err, want)
	}
	cases := []struct {
		principal        Principal
		session, request string
		field            string
	}{
		{"", "s-key", "req-key", "principal_id"},
		{"principal-a", "", "req-key", "session_id"},
		{"principal-a", "s-key", "", "request_id"},
		{"principal-a", strings.Repeat("x", IdentityMax+1), "req-key", "session_id"},
		{"principal-a", "s-key", "\xff", "request_id"},
		{"", "", "", "principal_id"},
		{"principal-a", "", "", "session_id"},
	}
	for _, c := range cases {
		if _, err := ReceiptKey(c.principal, c.session, c.request); !cmdRefusedAt(err, c.field) {
			t.Errorf("ReceiptKey(%q, %q, %q) = %v, want invalid_params for %s", c.principal, c.session, c.request, err, c.field)
		}
	}
}

// TestChatPickKey verifies key/digest generation and input validation for ChatPickKey.
func TestChatPickKey(t *testing.T) {
	pick := ChatPick{Request: "pick-1", Operation: OperationModel, Payload: map[string]any{"model": "model-a"}}
	key, digest, err := ChatPickKey("p", "s-pick", pick)
	if err != nil {
		t.Fatalf("ChatPickKey: %v", err)
	}
	wantKey, wantDigest, _ := MutationKey("p", "s-pick", "pick-1", OperationModel, pick.Payload, 0, new(Generation(0)))
	if key != wantKey || digest != wantDigest {
		t.Errorf("ChatPickKey = %s, %s; want %s, %s", key, digest, wantKey, wantDigest)
	}
	want := sha256Hex(`{"payload":{"expected_generation":0,"expected_revision":0,"operation":"model","payload":{"model":"model-a"}},` +
		`"target":"s-pick"}`)
	if digest != want {
		t.Errorf("chat pick digest = %s, want %s", digest, want)
	}
	other := ChatPick{Request: "pick-1", Operation: OperationModel, Payload: map[string]any{"model": "model-b"}, Revision: 1}
	otherKey, otherDigest, err := ChatPickKey("p", "s-pick", other)
	if err != nil || otherKey != key || otherDigest == digest {
		t.Errorf("different pick under same key = %s, %s, %v; want same key and different digest", otherKey, otherDigest, err)
	}
	if _, _, err := ChatPickKey("p", "s-pick", ChatPick{Request: "x", Operation: OperationModel}); err != nil {
		t.Errorf("empty payload pick = %v, want nil", err)
	}
	cases := []struct {
		principal Principal
		session   string
		pick      ChatPick
		field     string
	}{
		{"p", "s-pick", ChatPick{Request: "x", Operation: OperationModel, Payload: map[string]any{}, Revision: -1}, "expected_revision"},
		{"p", "s-pick", ChatPick{Request: "x", Operation: OperationModel, Generation: -1}, "expected_generation"},
		{"", "s-pick", ChatPick{Request: "x", Revision: -1}, "principal_id"},
		{"p", "", ChatPick{Request: "x"}, "session_id"},
		{"p", "s-pick", ChatPick{}, "request_id"},
		{"p", "s-pick", ChatPick{Request: "x", Revision: -1, Generation: -1}, "expected_revision"},
	}
	for _, c := range cases {
		if _, _, err := ChatPickKey(c.principal, c.session, c.pick); !cmdRefusedAt(err, c.field) {
			t.Errorf("ChatPickKey(%q, %q, %#v) = %v, want invalid_params for %s", c.principal, c.session, c.pick, err, c.field)
		}
	}
	infinite := ChatPick{Request: "x", Operation: OperationModel, Payload: map[string]any{"weight": math.Inf(1)}}
	if _, _, err := ChatPickKey("p", "s-pick", infinite); !invalidParams(err) {
		t.Errorf("Inf payload = %v, want invalid_params", err)
	}
}
