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

// cmdReading is a payload text read one way a store reads stored JSON back
type cmdReading struct {
	name  string
	value any
}

// cmdReadings returns text read by jsonx.DecodeLoose and by encoding/json with UseNumber, the two readings a store gives a payload.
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

// cmdRefusedAt reports whether err is an invalid_params refusal that names field.
func cmdRefusedAt(err error, field string) bool {
	refusal, ok := errors.AsType[*fault.Refusal](err)
	return ok && refusal.Reason == fault.ReasonInvalidParams && refusal.Field == field
}

// cmdSame reports whether two commands are the same: one type, equal payloads, and equal fields. Import entries come back in the form
// their reader gave them, so two imports compare by payload alone.
func cmdSame(got, want Command) bool {
	if reflect.TypeOf(got) != reflect.TypeOf(want) || !jsonx.Equal(got.Payload(), want.Payload()) {
		return false
	}
	if _, ok := want.(Import); ok {
		return true
	}
	return reflect.DeepEqual(got, want)
}

// cmdValidCases returns the payloads the upstream contract parses (test_mutation_commands_contract.py VALID, with synthetic model
// names), followed by the other valid shapes of each rule.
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

// TestParseMutationRoundTrips checks that ParseMutation builds the typed command whose payload is the one it parsed, under both
// readings of the payload text, and that the payload of the command parses back to the same command.
func TestParseMutationRoundTrips(t *testing.T) {
	for _, c := range cmdValidCases() {
		for _, reading := range cmdReadings(t, c.payload) {
			got, err := ParseMutation(c.operation, reading.value)
			if err != nil {
				t.Errorf("ParseMutation(%s, %s) read by %s: %v", c.operation, c.payload, reading.name, err)
				continue
			}
			if !cmdSame(got, c.command) {
				t.Errorf("ParseMutation(%s, %s) read by %s = %#v, want %#v", c.operation, c.payload, reading.name, got, c.command)
			}
			if got.Operation() != c.operation {
				t.Errorf("the command for %s %s has the operation %s", c.operation, c.payload, got.Operation())
			}
			if !jsonx.Equal(got.Payload(), reading.value) {
				t.Errorf("the command for %s %s read by %s has the payload %v", c.operation, c.payload, reading.name, got.Payload())
			}
			again, err := ParseMutation(got.Operation(), got.Payload())
			if err != nil || !cmdSame(again, got) {
				t.Errorf("the payload of %#v parses back to %#v, %v", got, again, err)
			}
		}
	}
}

// TestParseMutationReadsGoValues checks that a payload built in Go parses the way the same JSON does: a map with string keys of any
// value type, behind a pointer, and lists of any element type.
func TestParseMutationReadsGoValues(t *testing.T) {
	workspace, err := ParseMutation(OperationWorkspace, map[string]string{"cwd": "/w"})
	if err != nil || !cmdSame(workspace, Workspace{Cwd: "/w"}) {
		t.Errorf("a map of strings parses to %#v, %v", workspace, err)
	}
	rename, err := ParseMutation(OperationRename, &map[string]any{"title": "t"})
	if err != nil || !cmdSame(rename, Rename{Title: "t"}) {
		t.Errorf("a pointer to a map parses to %#v, %v", rename, err)
	}
	imported, err := ParseMutation(OperationImport, map[string]any{"sessions": []map[string]any{{"id": "s"}}})
	if err != nil || !cmdSame(imported, Import{Sessions: []any{map[string]any{"id": "s"}}}) {
		t.Errorf("a list of maps parses to %#v, %v", imported, err)
	}
	rewind, err := ParseMutation(OperationRewind, map[string]any{"target_message_id": uint8(4), "preserve_compaction_handoff": true})
	if err != nil || !cmdSame(rewind, Rewind{Target: 4, PreserveHandoff: new(true)}) {
		t.Errorf("a Go integer parses to %#v, %v", rewind, err)
	}
	if _, err := ParseMutation(OperationRewind, map[string]any{"target_message_id": float64(4)}); !cmdRefusedAt(err, "target_message_id") {
		t.Errorf("a Go float as a message id gives %v, want a refusal for target_message_id", err)
	}
	if _, err := ParseMutation(OperationRewind, map[string]any{"target_message_id": uint64(math.MaxInt64) + 1}); !cmdRefusedAt(err,
		"target_message_id") {
		t.Errorf("a message id past the 64-bit range gives %v, want a refusal for target_message_id", err)
	}
}

// TestParseMutationRefuses checks that every payload the upstream contract refuses (test_mutation_commands_contract.py INVALID) and every
// other payload that breaks a rule is an invalid_params refusal naming the key at fault, under both readings of the payload text.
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
				t.Errorf("ParseMutation(%q, %s) read by %s = %#v, %v, want an invalid_params refusal for %s", c.operation, c.payload,
					reading.name, command, err, c.field)
			}
			if command != nil {
				t.Errorf("ParseMutation(%q, %s) refused and still returned %#v", c.operation, c.payload, command)
			}
		}
	}
}

// TestOperationsAreClosed checks that the command set is closed over fourteen operations, each with its own command type, and that
// ParseMutation knows every one of them.
func TestOperationsAreClosed(t *testing.T) {
	operations := Operations()
	if len(operations) != 14 || len(slices.Compact(slices.Sorted(slices.Values(operations)))) != 14 {
		t.Fatalf("Operations() = %v, want fourteen distinct operations", operations)
	}
	types := map[string]reflect.Type{}
	for _, c := range cmdValidCases() {
		operation := c.command.Operation()
		if known, ok := types[operation]; ok && known != reflect.TypeOf(c.command) {
			t.Errorf("the operation %s has the command types %v and %v", operation, known, reflect.TypeOf(c.command))
		}
		types[operation] = reflect.TypeOf(c.command)
	}
	for _, operation := range operations {
		if _, ok := types[operation]; !ok {
			t.Errorf("no command type parses the operation %s", operation)
		}
	}
	if len(types) != len(operations) {
		t.Errorf("the commands answer %d operations, want %d", len(types), len(operations))
	}
}

// TestGenerationRequired checks the operations that must send the generation their sender read: delete, rewind, reset, branch, model
// and compress, and no other.
func TestGenerationRequired(t *testing.T) {
	required := []string{OperationDelete, OperationRewind, OperationReset, OperationBranch, OperationModel, OperationCompress}
	for _, operation := range append(Operations(), "unknown", "") {
		if got, want := GenerationRequired(operation), slices.Contains(required, operation); got != want {
			t.Errorf("GenerationRequired(%q) = %v, want %v", operation, got, want)
		}
	}
}

// TestReasoningLevels checks the levels a reasoning or model pick takes: the four words that turn reasoning off and the seven efforts,
// in any letter case and with spaces around, and nothing else. A capital I with a dot lowers the way Python lowers it, to an i and a
// combining dot, so it never reads as a plain i.
func TestReasoningLevels(t *testing.T) {
	for _, level := range []string{"none", "false", "disabled", "off", "minimal", "low", "medium", "high", "xhigh", "max", "ultra",
		"XHigh", " High ", "\tMAX\n", " low　", "None"} {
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

// TestProjectMembership checks the three states: what each sends, what each stores in the project_id column, and the checks on the
// project id, which counts characters the way Python does.
func TestProjectMembership(t *testing.T) {
	assigned := ProjectMembership{State: ProjectAssigned, Project: "p-1"}
	if !jsonx.Equal(assigned.Wire(), map[string]any{"state": "assigned", "project_id": "p-1"}) || *assigned.Stored() != "p-1" {
		t.Errorf("an assigned membership sends %v and stores %v", assigned.Wire(), assigned.Stored())
	}
	detached := ProjectMembership{State: ProjectDetached}
	if !jsonx.Equal(detached.Wire(), map[string]any{"state": "detached"}) || detached.Stored() == nil || *detached.Stored() != "" {
		t.Errorf("a detached membership sends %v and stores %v", detached.Wire(), detached.Stored())
	}
	auto := ProjectMembership{State: ProjectAuto}
	if !jsonx.Equal(auto.Wire(), map[string]any{"state": "auto"}) || auto.Stored() != nil {
		t.Errorf("an automatic membership sends %v and stores %v", auto.Wire(), auto.Stored())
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
			t.Errorf("the wire form of %#v parses to %#v, %v", membership, wired, err)
		}
	}
	for _, membership := range []ProjectMembership{
		{State: ProjectAssigned},
		{State: ProjectAssigned, Project: " 　\t"},
		{State: ProjectAssigned, Project: strings.Repeat("a", ProjectMax+1)},
		{State: ProjectAssigned, Project: strings.Repeat("a", ProjectMax) + "\xed\xa0\x80"},
		{State: ProjectDetached, Project: "p"},
		{State: ProjectAuto, Project: "p"},
		{State: "other"},
		{}} {
		if err := membership.Check(); !cmdRefusedAt(err, "project_membership") {
			t.Errorf("%#v.Check() = %v, want an invalid_params refusal for project_membership", membership, err)
		}
		if _, err := ParseProjectMembership(membership); !cmdRefusedAt(err, "project_membership") {
			t.Errorf("ParseProjectMembership(%#v) = %v, want an invalid_params refusal for project_membership", membership, err)
		}
	}
	for _, value := range []any{nil, (*ProjectMembership)(nil), "assigned", []any{"assigned"},
		map[string]any{"state": "assigned", "project_id": "p", "x": 1}, map[string]any{"state": 1}} {
		if _, err := ParseProjectMembership(value); !cmdRefusedAt(err, "project_membership") {
			t.Errorf("ParseProjectMembership(%#v) = %v, want an invalid_params refusal for project_membership", value, err)
		}
	}
}

// TestCommandVocabulary checks the wire words that clients and stores share: the operation names, the edit policies, the project states,
// the sidebar fields and the detail of a rewind refusal for a summarized target, whose prefix clients match.
func TestCommandVocabulary(t *testing.T) {
	if !slices.Equal(Operations(), []string{"model", "branch", "reasoning", "workspace", "editor_mcp", "edit_policy", "compress",
		"delete", "reset", "import", "rewind", "rename", "archive", "sidebar"}) {
		t.Errorf("Operations() = %v", Operations())
	}
	if EditAsk != "ask" || EditWorkspaceSession != "workspace_session" || EditSession != "session" {
		t.Errorf("the edit policies are %s, %s and %s", EditAsk, EditWorkspaceSession, EditSession)
	}
	if ProjectAssigned != "assigned" || ProjectDetached != "detached" || ProjectAuto != "auto" || ProjectMax != 256 {
		t.Errorf("the project states are %s, %s and %s, with a cap of %d", ProjectAssigned, ProjectDetached, ProjectAuto, ProjectMax)
	}
	if !slices.Equal(MetadataFields(), []string{"title", "archived", "hidden", "pinned", "unread"}) {
		t.Errorf("MetadataFields() = %v", MetadataFields())
	}
	if CompactedTargetDetail != "compacted: target user message was summarized when the session was compressed" ||
		!strings.HasPrefix(CompactedTargetDetail, CompactedPrefix) || CompactedPrefix != "compacted:" {
		t.Errorf("the summarized target detail is %q with the prefix %q", CompactedTargetDetail, CompactedPrefix)
	}
}

// TestMutationKey checks the receipt key and digest byte for byte: the key is the fingerprint of the principal and the request id over
// the session, and the digest the fingerprint of the operation, payload, expected revision and, when sent, expected generation. The
// identity finds the receipt whatever the change, and the digest tells an exact retry from a request id reused for another change.
func TestMutationKey(t *testing.T) {
	key, digest, err := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": true}, 0, nil)
	if err != nil {
		t.Fatalf("MutationKey: %v", err)
	}
	if want := sha256Hex(`{"payload":{"principal":"principal-a","request":"req-key"},"target":"s-key"}`); key != want {
		t.Errorf("the receipt key is %s, want %s", key, want)
	}
	want := sha256Hex(`{"payload":{"expected_revision":0,"operation":"sidebar","payload":{"pinned":true}},"target":"s-key"}`)
	if digest != want {
		t.Errorf("the receipt digest is %s, want %s", digest, want)
	}
	if len(key) != 64 || len(digest) != 64 || strings.ToLower(key) != key || strings.ToLower(digest) != digest {
		t.Errorf("the key %s and the digest %s are not 64 lowercase hex digits", key, digest)
	}
	_, fenced, err := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": true}, 0,
		new(Generation(3)))
	if err != nil {
		t.Fatalf("MutationKey with a generation: %v", err)
	}
	want = sha256Hex(`{"payload":{"expected_generation":3,"expected_revision":0,"operation":"sidebar","payload":{"pinned":true}},` +
		`"target":"s-key"}`)
	if fenced != want {
		t.Errorf("the digest with a generation is %s, want %s", fenced, want)
	}
	otherKey, other, err := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": false}, 0, nil)
	if err != nil || otherKey != key || other == digest {
		t.Errorf("another change under the same identity gives the key %s and the digest %s, %v", otherKey, other, err)
	}
	ordered := jsonx.NewObject("title", "b", "through_message_id", json.Number("3"))
	_, fromObject, err := MutationKey("p", "s", "r", OperationBranch, ordered, 1, new(Generation(0)))
	if err != nil {
		t.Fatalf("MutationKey over an object: %v", err)
	}
	_, fromMap, err := MutationKey("p", "s", "r", OperationBranch, map[string]any{"through_message_id": int64(3), "title": "b"}, 1,
		new(Generation(0)))
	if err != nil || fromMap != fromObject {
		t.Errorf("the digest of a payload depends on how it was read: %s and %s, %v", fromObject, fromMap, err)
	}
	command := Branch{Title: new("b"), Through: 3}
	_, fromCommand, err := MutationKey("p", "s", "r", command.Operation(), command.Payload(), 1, new(Generation(0)))
	if err != nil || fromCommand != fromObject {
		t.Errorf("the digest of the parsed command differs from the digest of its payload: %s and %s, %v", fromCommand, fromObject, err)
	}
	if _, _, err := MutationKey("p", "s", "r", OperationSidebar, map[string]any{"x": math.NaN()}, 0, nil); !invalidParams(err) {
		t.Errorf("a payload with NaN gives %v, want an invalid_params refusal", err)
	}
}

// TestReceiptKey checks that a receipt is found by its identity alone, and that an identity text that is not valid is an invalid_params
// refusal for its field, in the order principal, session, request.
func TestReceiptKey(t *testing.T) {
	key, err := ReceiptKey("principal-a", "s-key", "req-key")
	want, _, _ := MutationKey("principal-a", "s-key", "req-key", OperationSidebar, map[string]any{"pinned": true}, 0, nil)
	if err != nil || key != want {
		t.Errorf("ReceiptKey = %s, %v, want %s", key, err, want)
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
			t.Errorf("ReceiptKey(%q, %q, %q) = %v, want an invalid_params refusal for %s", c.principal, c.session, c.request, err, c.field)
		}
	}
}

// TestChatPickKey checks the key and digest of a chat pick, which carry both fences, and the refusals before them: the identity texts,
// a revision or generation below zero (test_runtime_picks_contract.py), and a payload with no canonical JSON form.
func TestChatPickKey(t *testing.T) {
	pick := ChatPick{Request: "pick-1", Operation: OperationModel, Payload: map[string]any{"model": "model-a"}}
	key, digest, err := ChatPickKey("p", "s-pick", pick)
	if err != nil {
		t.Fatalf("ChatPickKey: %v", err)
	}
	wantKey, wantDigest, _ := MutationKey("p", "s-pick", "pick-1", OperationModel, pick.Payload, 0, new(Generation(0)))
	if key != wantKey || digest != wantDigest {
		t.Errorf("ChatPickKey = %s, %s, want %s, %s", key, digest, wantKey, wantDigest)
	}
	want := sha256Hex(`{"payload":{"expected_generation":0,"expected_revision":0,"operation":"model","payload":{"model":"model-a"}},` +
		`"target":"s-pick"}`)
	if digest != want {
		t.Errorf("the chat pick digest is %s, want %s", digest, want)
	}
	other := ChatPick{Request: "pick-1", Operation: OperationModel, Payload: map[string]any{"model": "model-b"}, Revision: 1}
	otherKey, otherDigest, err := ChatPickKey("p", "s-pick", other)
	if err != nil || otherKey != key || otherDigest == digest {
		t.Errorf("another pick under the same request id gives %s, %s, %v, want the same key and another digest", otherKey, otherDigest,
			err)
	}
	if _, _, err := ChatPickKey("p", "s-pick", ChatPick{Request: "x", Operation: OperationModel}); err != nil {
		t.Errorf("a pick with no payload fields gives %v, want nil", err)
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
			t.Errorf("ChatPickKey(%q, %q, %#v) = %v, want an invalid_params refusal for %s", c.principal, c.session, c.pick, err, c.field)
		}
	}
	infinite := ChatPick{Request: "x", Operation: OperationModel, Payload: map[string]any{"weight": math.Inf(1)}}
	if _, _, err := ChatPickKey("p", "s-pick", infinite); !invalidParams(err) {
		t.Errorf("a payload with an infinity gives %v, want an invalid_params refusal", err)
	}
}
