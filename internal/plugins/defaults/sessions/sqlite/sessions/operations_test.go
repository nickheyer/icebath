package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// opsRig drives session-family receipt stream operations on a locally owned session, advancing the sequence on each accepted write.
type opsRig struct {
	*streamRig
	next int64
}

// newOpsRig creates an opsRig inside dir.
func newOpsRig(t *testing.T, dir string) *opsRig {
	t.Helper()
	o := &opsRig{streamRig: newStreamRig(t, dir)}
	if err := o.st.Own(t.Context(), o.session); err != nil {
		t.Fatal(err)
	}
	return o
}

// try submits operation with payload at the next stream sequence.
func (o *opsRig) try(operation, payload string) (string, error) {
	answer, err := o.st.receipt(o.t.Context(), o.at(o.next+1), operation, json.RawMessage(payload), o.st.sessionOps())
	if err != nil {
		return "", err
	}
	o.next++
	return string(answer), nil
}

// again resends operation with payload at the previous stream sequence.
func (o *opsRig) again(operation, payload string) (string, error) {
	answer, err := o.st.receipt(o.t.Context(), o.at(o.next), operation, json.RawMessage(payload), o.st.sessionOps())
	return string(answer), err
}

// ran executes an operation expected to succeed and returns its receipt.
func (o *opsRig) ran(operation, payload string) string {
	o.t.Helper()
	answer, err := o.try(operation, payload)
	if err != nil {
		o.t.Fatalf("%s %s: %v", operation, payload, err)
	}
	return answer
}

// value executes an operation expected to succeed and returns the JSON-encoded "value" field.
func (o *opsRig) value(operation, payload string) string {
	o.t.Helper()
	var answer struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(o.ran(operation, payload)), &answer); err != nil {
		o.t.Fatalf("%s %s: %v", operation, payload, err)
	}
	return string(answer.Value)
}

// refuses asserts that operation with payload fails with reason.
func (o *opsRig) refuses(reason, operation, payload string) {
	o.t.Helper()
	answer, err := o.try(operation, payload)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		o.t.Fatalf("%s %s returned %s, %v, want refusal reason %s", operation, payload, answer, err, reason)
	}
}

// title runs session.title and decodes its TitleResult.
func (o *opsRig) title(payload string) workers.TitleResult {
	o.t.Helper()
	var result workers.TitleResult
	if err := json.Unmarshal([]byte(o.ran(workers.OpTitle, payload)), &result); err != nil {
		o.t.Fatal(err)
	}
	return result
}

// appended runs transcript.append and decodes its AppendResult.
func (o *opsRig) appended(payload string) workers.AppendResult {
	o.t.Helper()
	var result workers.AppendResult
	if err := json.Unmarshal([]byte(o.ran(workers.OpTranscriptAppend, payload)), &result); err != nil {
		o.t.Fatal(err)
	}
	return result
}

// put appends messages via store.Append on the owned session and returns their row IDs.
func (o *opsRig) put(session string, list ...*sessionsv1.Message) []int64 {
	o.t.Helper()
	if err := o.st.Own(o.t.Context(), session); err != nil {
		o.t.Fatal(err)
	}
	if err := o.st.Append(o.t.Context(), session, list...); err != nil {
		o.t.Fatal(err)
	}
	ids := make([]int64, len(list))
	for i, m := range list {
		ids[i] = m.GetId()
	}
	return ids
}

// opsRows scans the first column of each query result row as a string.
func opsRows(t *testing.T, st *store, query string, args ...any) []string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	return firstColumn(t, db, query, args...)
}

// opsStamp returns the session's last_activity_at timestamp, or -1 if unset.
func opsStamp(t *testing.T, st *store, id string) float64 {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var at sql.NullFloat64
	if err := db.QueryRowContext(t.Context(), `SELECT last_activity_at FROM sessions WHERE id = ?`, id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if !at.Valid {
		return -1
	}
	return at.Float64
}

// opsUser and opsAssistant build minimal user and assistant messages with text.
func opsUser(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
}

func opsAssistant(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}
}

// sessionOps and compressionOps together cover every worker operation with no overlap.
func TestSessionOpsHoldTheSessionFamily(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ops, compression := st.sessionOps(), st.compressionOps()
	want := slices.Concat(workers.SessionOperations(), []string{workers.OpMainUsage, workers.OpAuxUsage, workers.OpTurnAcquire,
		workers.OpTurnRenew, workers.OpFinish})
	if got := slices.Sorted(maps.Keys(ops)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("sessionOps = %q, want %q", got, slices.Sorted(slices.Values(want)))
	}
	for name := range compression {
		if _, both := ops[name]; both {
			t.Errorf("%s appears in both sessionOps and compressionOps", name)
		}
	}
	for _, name := range workers.PersistOperations() {
		_, session := ops[name]
		_, compressed := compression[name]
		if !session && !compressed {
			t.Errorf("unhandled worker operation %s", name)
		}
	}
}

// Every operation validates its payload after stream fences, rejecting malformed inputs with invalid_params without advancing sequence.
// Tool pins are stored normalized using Python json.dumps formatting.
func TestSessionOpsCheckPayloadsBeforeTheSequenceMoves(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	long := func(c string, n int) string { return strings.Repeat(c, n) }
	for _, bad := range []struct{ operation, payload string }{
		{workers.OpActivity, `{"ts": true, "description": null, "provenance": null}`},
		{workers.OpActivity, `{"ts": NaN, "description": null, "provenance": null}`},
		{workers.OpActivity, `{"ts": "1", "description": null, "provenance": null}`},
		{workers.OpActivity, `{"ts": null, "description": 3, "provenance": null}`},
		{workers.OpActivity, `{"ts": 1e15, "description": null, "provenance": null}`},
		{workers.OpActivity, `{"ts": null}`},
		{workers.OpActivityClear, `{"ts": null}`},
		{workers.OpBillingRoute, `{"provider": 1, "base_url": null, "billing_mode": null}`},
		{workers.OpCreate, `{"source": "app", "model_config": {"_reset_from": "x"}}`},
		{workers.OpCreate, `{"model": "m1"}`},
		{workers.OpSidecars, `{"patch": {"_branched_from": "x"}}`},
		{workers.OpSidecars, `{"patch": null}`},
		{workers.OpTools, `{"tool_names": "ab"}`},
		{workers.OpTools, `{"tool_names": 7}`},
		{workers.OpTools, `{"tool_names": ["` + long("a", 257) + `"]}`},
		{workers.OpTools, `{"tool_names": [""]}`},
		{workers.OpTools, `{"tool_names": {"tools": []}}`},
		{workers.OpTools, `{"tool_names": {"version": 1, "tools": []}}`},
		{workers.OpTools, `{"tool_names": {"version": "v", "tools": {}}}`},
		{workers.OpTools, `{"tool_names": {"version": "v", "tools": [], "extra": 1}}`},
		{workers.OpTools, `{"tool_names": {"version": "v", "tools": [], "delegation_backend": "` + long("b", 65) + `"}}`},
		{workers.OpTools, `{"tool_names": {"version": "v", "tools": ["` + long("x", workers.MaxPayload) + `"]}}`},
		{workers.OpMessageAPIContent, `{"row_id": 0, "content": "x", "api_content": "y"}`},
		{workers.OpMessageAPIContent, `{"row_id": true, "content": "x", "api_content": "y"}`},
		{workers.OpRowRole, `{"row_id": "1"}`},
		{workers.OpNextTitle, `{"base_title": null}`},
		{workers.OpEnd, `{"end_reason": ""}`},
		{workers.OpTitle, `{"title": "x", "source": "admin"}`},
		{workers.OpLifecycle, `{"x": 1}`},
		{workers.OpPrompt, `{"system_prompt": 1}`},
	} {
		o.refuses(fault.ReasonInvalidParams, bad.operation, bad.payload)
	}
	if n := o.sequence(streamExecution); n != 0 {
		t.Fatalf("refusals advanced sequence to %d", n)
	}
	names := `"a"` + strings.Repeat(`, "a"`, 4096)
	o.ran(workers.OpTools, `{"tool_names": [`+names+`]}`)
	o.ran(workers.OpTools, `{"tool_names": {"version": "v", "tools": [{"name": "t"}], "delegation_backend": "local"}}`)
	pin := fencedText(t, o.st, `SELECT p.prompt FROM sessions s JOIN system_prompts p ON p.hash = s.tools_hash WHERE s.id = ?`, o.session)
	if want := `{"delegation_backend": "local", "tools": [{"name": "t"}], "version": "v"}`; pin != want {
		t.Errorf("stored pin = %s, want %s", pin, want)
	}
}

// Epoch fences run before payload validation: bad payloads return stale_epoch on stale epochs and invalid_params on current epochs.
func TestSessionOpsFenceTheEpochBeforeThePayload(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	never := o.at(1)
	never.Epoch = 0
	_, err := o.st.receipt(t.Context(), never, workers.OpNextTitle, json.RawMessage(`{"base_title": null}`), o.st.sessionOps())
	staleEpoch(t, err, "a refused payload on an epoch the store never issued")
	o.refuses(fault.ReasonInvalidParams, workers.OpNextTitle, `{"base_title": null}`)
	if n := o.sequence(streamExecution); n != 0 {
		t.Errorf("refusals advanced sequence to %d", n)
	}
}

// User titles override automatic titles, but not vice versa. Profile title conflicts and oversized titles return TitleUnavailable
// receipts that replay idempotently on exact resend and conflict on different payloads. Empty titles clear title and source.
func TestSessionOpsTitleFollowsPrecedenceAndRecordsRefusals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOpsRig(t, t.TempDir())
	other := authoritySession(t, o.st)
	if _, err := o.st.SetTitle(ctx, other, "Taken", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	titled := func() string {
		return fencedText(t, o.st, `SELECT COALESCE(title, '') || '|' || COALESCE(title_source, '') FROM sessions WHERE id = ?`, o.session)
	}
	// Zero-width spaces and surrounding whitespace are stripped when storing titles.
	if got := o.title(`{"title": "  Mine` + string(rune(0x200b)) + ` ", "source": "user"}`); got != (workers.TitleResult{Value: true}) {
		t.Errorf("user title returned %+v", got)
	}
	if got := titled(); got != "Mine|user" {
		t.Errorf("session title = %s, want sanitized user title", got)
	}
	if got := o.title(`{"title": "Auto", "source": "llm"}`); got != (workers.TitleResult{}) {
		t.Errorf("automatic title over user title returned %+v", got)
	}
	taken := `{"title": "Taken", "source": "user"}`
	first := o.ran(workers.OpTitle, taken)
	var refused workers.TitleResult
	if err := json.Unmarshal([]byte(first), &refused); err != nil || refused != workers.TitleUnavailable("Taken") {
		t.Errorf("conflicting title returned %s, %v", first, err)
	}
	if again, err := o.again(workers.OpTitle, taken); err != nil || again != first {
		t.Errorf("resend of unavailable title returned %s, %v, want %s", again, err, first)
	}
	if _, err := o.again(workers.OpTitle, `{"title": "Other", "source": "user"}`); !errors.Is(err, fault.Refuse(fault.ReasonAdmissionConflict, "", "")) {
		t.Errorf("different payload at same sequence returned %v", err)
	}
	long := strings.Repeat("x", sessions.MaxTitle+1)
	if got := o.title(`{"title": "` + long + `", "source": "user"}`); got != workers.TitleUnavailable(long) {
		t.Errorf("oversized title returned %+v", got)
	}
	if got := titled(); got != "Mine|user" {
		t.Errorf("refusals modified title to %s", got)
	}
	if got := o.title(`{"title": "", "source": "user"}`); got != (workers.TitleResult{Value: true}) {
		t.Errorf("clearing title returned %+v", got)
	}
	if got := titled(); got != "|" {
		t.Errorf("cleared title = %s", got)
	}
}

// Titles propagate down compression chains from ancestor sessions to continuations.
func TestSessionOpsTitleTakesTheTitleOfACompressionAncestor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOpsRig(t, t.TempDir())
	parent := authoritySession(t, o.st)
	if _, err := o.st.SetTitle(ctx, parent, "Thread", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, o.st, `UPDATE sessions SET ended_at = 1, end_reason = 'compression' WHERE id = ?`, parent)
	fencedExec(t, o.st, `UPDATE sessions SET relation = 'continuation', parent_session_id = ? WHERE id = ?`, parent, o.session)
	if got := o.title(`{"title": "Thread", "source": "user"}`); got != (workers.TitleResult{Value: true}) {
		t.Errorf("ancestor title returned %+v", got)
	}
	got := opsRows(t, o.st, `SELECT COALESCE(title, '') FROM sessions WHERE id IN (?, ?) ORDER BY id = ?`, parent, o.session, o.session)
	if !slices.Equal(got, []string{"", "Thread"}) {
		t.Errorf("parent and worker titles = %q", got)
	}
}

// Setting title_source requires an existing title.
func TestSessionOpsTitleSourceNeedsATitle(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	if got := o.value(workers.OpTitleSource, `{"source": "llm"}`); got != "false" {
		t.Errorf("untitled session returned %s", got)
	}
	if _, err := o.st.SetTitle(t.Context(), o.session, "Named", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	if got := o.value(workers.OpTitleSource, `{"source": "llm"}`); got != "true" {
		t.Errorf("titled session returned %s", got)
	}
	if got := fencedText(t, o.st, `SELECT title_source FROM sessions WHERE id = ?`, o.session); got != sessions.TitleLLM {
		t.Errorf("title source = %s", got)
	}
	before := o.revision(o.session)
	if got := o.value(workers.OpTitleSource, `{"source": "llm"}`); got != "true" {
		t.Errorf("unchanged title source returned %s", got)
	}
	if after := o.revision(o.session); after != before+1 {
		t.Errorf("unchanged title source moved revision from %d to %d, want delta 1", before, after)
	}
}

// next_title permits the session's current title and candidates from prior unavailable session.title receipts, incrementing
// past existing numbered variants in the profile case-insensitively.
func TestSessionOpsNextTitleNeedsTheTitleOrARefusedCandidate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOpsRig(t, t.TempDir())
	other, third := authoritySession(t, o.st), authoritySession(t, o.st)
	if _, err := o.st.SetTitle(ctx, other, "Held", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	o.refuses(fault.ReasonPermissionDenied, workers.OpNextTitle, `{"base_title": "Held"}`)
	if got := o.title(`{"title": "Held", "source": "user"}`); got.Candidate != "Held" {
		t.Fatalf("taken title returned %+v", got)
	}
	if got := o.value(workers.OpNextTitle, `{"base_title": "Held"}`); got != `"Held #2"` {
		t.Errorf("unavailable candidate next_title = %s", got)
	}
	if _, err := o.st.SetTitle(ctx, third, "MINE #4", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	if got := o.title(`{"title": "Mine", "source": "user"}`); got != (workers.TitleResult{Value: true}) {
		t.Fatalf("available title returned %+v", got)
	}
	if got := o.value(workers.OpNextTitle, `{"base_title": "Mine"}`); got != `"Mine #5"` {
		t.Errorf("current title next_title = %s", got)
	}
}

// Activity timestamps only advance, and activity_clear empties labels while preserving the timestamp.
func TestSessionOpsActivityMovesForwardOnlyAndClearKeepsTheStamp(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	stamp := float64(time.Date(2099, 9, 25, 10, 0, 0, 0, time.UTC).Unix())
	at := strconv.FormatFloat(stamp, 'f', -1, 64)
	o.ran(workers.OpActivity, `{"ts": `+at+`, "description": "tool: x", "provenance": "`+sessions.ProvenanceCompression+`"}`)
	o.ran(workers.OpActivity, `{"ts": `+strconv.FormatFloat(stamp-3600, 'f', -1, 64)+`, "description": "old", "provenance": "model"}`)
	labels := func() string {
		return fencedText(t, o.st, `SELECT COALESCE(last_activity_description, '') || '|' || COALESCE(last_activity_provenance, '') FROM sessions
			WHERE id = ?`, o.session)
	}
	if got := labels(); got != "tool: x|"+sessions.ProvenanceCompression || opsStamp(t, o.st, o.session) != stamp {
		t.Errorf("activity = %s at %v", got, opsStamp(t, o.st, o.session))
	}
	o.ran(workers.OpActivityClear, `{}`)
	if got := labels(); got != "|"+sessions.ProvenanceUnknown || opsStamp(t, o.st, o.session) != stamp {
		t.Errorf("cleared activity = %s at %v", got, opsStamp(t, o.st, o.session))
	}
}

// billing_route replaces provider and base URL while keeping billing_mode when null and preserving system prompt.
func TestSessionOpsBillingRouteKeepsTheStoredPrompt(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	o.ran(workers.OpPrompt, `{"system_prompt": "cached"}`)
	o.ran(workers.OpBillingRoute, `{"provider": "p", "base_url": "https://b", "billing_mode": "metered"}`)
	o.ran(workers.OpBillingRoute, `{"provider": "q", "base_url": null, "billing_mode": null}`)
	route := fencedText(t, o.st, `SELECT COALESCE(billing_provider, '-') || ' ' || COALESCE(billing_base_url, '-') || ' ' || COALESCE(billing_mode, '-')
		FROM sessions WHERE id = ?`, o.session)
	if route != "q - metered" {
		t.Errorf("billing route = %s", route)
	}
	if prompt, err := o.st.SystemPrompt(t.Context(), o.session); err != nil || prompt != "cached" {
		t.Errorf("system prompt = %q, %v", prompt, err)
	}
}

// Prompts, tool pins, and sidecars update and clear cleanly; shared tool pins survive sibling session deletion.
func TestSessionOpsPromptToolsAndSidecarsLand(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOpsRig(t, t.TempDir())
	o.ran(workers.OpPrompt, `{"system_prompt": "be brief"}`)
	o.ran(workers.OpTools, `{"tool_names": {"version": "v1", "tools": [{"type": "function", "function": {"name": "terminal"}}]}}`)
	o.ran(workers.OpSidecars, `{"patch": {"_usage_anchor": {"input": 3}, "_proactive_prune_rearm_tokens": 9, "_rejected_thinking": ["f"]}}`)
	o.ran(workers.OpSidecars, `{"patch": {"_proactive_prune_rearm_tokens": null}}`)
	if prompt, err := o.st.SystemPrompt(ctx, o.session); err != nil || prompt != "be brief" {
		t.Errorf("system prompt = %q, %v", prompt, err)
	}
	pinned := `SELECT COALESCE(p.prompt, '') FROM sessions s LEFT JOIN system_prompts p ON p.hash = s.tools_hash WHERE s.id = ?`
	if pin := fencedText(t, o.st, pinned, o.session); pin != `{"tools": [{"function": {"name": "terminal"}, "type": "function"}], "version": "v1"}` {
		t.Errorf("tool pin = %s", pin)
	}
	settings := fencedText(t, o.st, `SELECT json_extract(model_config, '$._usage_anchor.input') || ' ' || json_extract(model_config,
		'$._rejected_thinking[0]') || ' ' || COALESCE(json_type(model_config, '$._proactive_prune_rearm_tokens'), 'gone') FROM sessions
		WHERE id = ?`, o.session)
	if settings != "3 f gone" {
		t.Errorf("model settings = %s", settings)
	}
	other := authoritySession(t, o.st)
	if err := o.st.Own(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := o.st.SetSystemPrompt(ctx, other, "another prompt", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := o.st.Delete(ctx, other); err != nil {
		t.Fatalf("deleting a session while another pins tools: %v", err)
	}
	if n := readCount(t, o.st, `SELECT COUNT(*) FROM system_prompts p JOIN sessions s ON s.tools_hash = p.hash WHERE s.id = ?`, o.session); n != 1 {
		t.Errorf("delete left %d pin rows", n)
	}
	o.ran(workers.OpTools, `{"tool_names": null}`)
	o.ran(workers.OpPrompt, `{"system_prompt": null}`)
	if pin := fencedText(t, o.st, pinned, o.session); pin != "" {
		t.Errorf("cleared pin = %s", pin)
	}
	if n := readCount(t, o.st, `SELECT COUNT(*) FROM system_prompts`); n != 0 {
		t.Errorf("clearing prompt and pin left %d unreferenced prompt rows", n)
	}
}

// session.create fills unset model and settings and rejects mismatched source or owner identity columns.
func TestSessionOpsCreateFillsUnsetFactsAndRefusesForeignIdentity(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	origin := `{"platform": "telegram", "chat_id": "7"}`
	fencedExec(t, o.st, `UPDATE sessions SET session_key = 'peer', origin_json = ? WHERE id = ?`, origin, o.session)
	o.refuses(fault.ReasonPermissionDenied, workers.OpCreate, `{"source": "cli"}`)
	o.refuses(fault.ReasonPermissionDenied, workers.OpCreate, `{"source": "app", "session_key": "other"}`)
	o.refuses(fault.ReasonPermissionDenied, workers.OpCreate, `{"source": "app", "cwd": "/elsewhere"}`)
	o.refuses(fault.ReasonPermissionDenied, workers.OpCreate, `{"source": "app", "origin_json": "{\"chat_id\": \"7\", \"platform\": \"telegram\"}"}`)
	o.refuses(fault.ReasonInvalidParams, workers.OpCreate, `{"source": "app", "model_config": {"max_tokens": 5}}`)
	o.refuses(fault.ReasonInvalidParams, workers.OpCreate, `{"source": "app", "model": 1}`)
	payload := `{"source": "app", "session_key": "peer", "origin_json": "{\"platform\": \"telegram\", \"chat_id\": \"7\"}", "profile_name": "default",
		"model": "m1", "model_config": {"_settings": {"max_turns": 5}}}`
	if got := o.value(workers.OpCreate, payload); got != `"`+o.session+`"` {
		t.Errorf("session.create returned %s", got)
	}
	o.ran(workers.OpCreate, `{"source": "app", "model": "m2", "model_config": {"_seats": {"a": 1}}}`)
	row := fencedText(t, o.st, `SELECT model || ' ' || session_key || ' ' || json_extract(model_config, '$._settings.max_turns') || ' ' ||
		COALESCE(json_type(model_config, '$._seats'), 'none') FROM sessions WHERE id = ?`, o.session)
	if row != "m1 peer 5 none" {
		t.Errorf("session row = %s, want initial model and settings preserved", row)
	}
}

// Constructor model_config merges alongside reserved subagent and reset markers.
func TestSessionOpsCreateMergesConstructorKeysBesideAMarker(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	parent := authoritySession(t, o.st)
	fencedExec(t, o.st, `UPDATE sessions SET model_config = ?, relation = 'subagent', parent_session_id = ? WHERE id = ?`,
		`{"`+reserveDelegateKey+`": "`+parent+`", "_settings": {"effort": "low", "max_turns": 2}}`, parent, o.session)
	o.ran(workers.OpCreate, `{"source": "app", "parent_session_id": "`+parent+`", "model_config": {"_settings": {"max_turns": 7}, "_seats": {"a": 1}}}`)
	merged := fencedText(t, o.st, `SELECT json_extract(model_config, '$.`+reserveDelegateKey+`') || ' ' || json_extract(model_config,
		'$._settings.effort') || ' ' || json_extract(model_config, '$._settings.max_turns') || ' ' || json_extract(model_config, '$._seats.a')
		FROM sessions WHERE id = ?`, o.session)
	if merged != parent+" low 7 1" {
		t.Errorf("subagent settings = %s", merged)
	}
	reset := newOpsRig(t, t.TempDir())
	fencedExec(t, reset.st, `UPDATE sessions SET model_config = '{"`+resetMarker+`": "before"}' WHERE id = ?`, reset.session)
	reset.ran(workers.OpCreate, `{"source": "app", "model_config": {"_settings": {"max_turns": 3}}}`)
	if got := fencedText(t, reset.st, `SELECT json_extract(model_config, '$.`+resetMarker+`') || ' ' || json_extract(model_config,
		'$._settings.max_turns') FROM sessions WHERE id = ?`, reset.session); got != "before 3" {
		t.Errorf("reset settings = %s", got)
	}
}

// session.end preserves the first end_reason, and session.lifecycle inspects the newest message regardless of visibility.
func TestSessionOpsEndKeepsTheFirstReasonAndLifecycleReadsTheNewestRow(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	lifecycle := func() string { return o.value(workers.OpLifecycle, `{}`) }
	if got := lifecycle(); got != `"`+string(workers.LifecycleEmpty)+`"` {
		t.Errorf("empty session lifecycle = %s", got)
	}
	calling := opsAssistant("")
	calling.ToolCalls = []*sessionsv1.ToolCall{{Id: "c", Name: "terminal"}}
	o.put(o.session, calling)
	if got := lifecycle(); got != `"`+string(workers.LifecycleInterrupted)+`"` {
		t.Errorf("pending tool call lifecycle = %s", got)
	}
	o.put(o.session, opsAssistant("done"))
	if got := lifecycle(); got != `"`+string(workers.LifecycleComplete)+`"` {
		t.Errorf("reply lifecycle = %s", got)
	}
	o.ran(workers.OpEnd, `{"end_reason": "user_exit"}`)
	o.ran(workers.OpEnd, `{"end_reason": "other"}`)
	if got := fencedText(t, o.st, `SELECT end_reason FROM sessions WHERE id = ?`, o.session); got != "user_exit" {
		t.Errorf("end_reason = %s", got)
	}
}

// session.api_content updates Sent only on the newest active user row when stored content matches.
func TestSessionOpsAPIContentLandsOnTheNewestMatchingUserRowOnly(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	o.put(o.session, opsUser("first"), opsUser("second"))
	if got := o.value(workers.OpAPIContent, `{"content": "first", "api_content": "sent-1"}`); got != "0" {
		t.Errorf("older row api_content returned %s", got)
	}
	if got := o.value(workers.OpAPIContent, `{"content": "second", "api_content": "sent-2"}`); got != "1" {
		t.Errorf("newest row api_content returned %s", got)
	}
	if got := o.value(workers.OpAPIContent, `{"content": [{"type": "text", "text": "second"}], "api_content": "x"}`); got != "0" {
		t.Errorf("non-matching content returned %s", got)
	}
	got := opsRows(t, o.st, `SELECT COALESCE(api_content, '-') FROM messages WHERE session_id = ? ORDER BY id`, o.session)
	if !slices.Equal(got, []string{"-", "sent-2"}) {
		t.Errorf("sent texts = %q", got)
	}
}

// Row-addressed message_api_content and user_content affect only active user rows in this session.
func TestSessionOpsRowEditsTouchOnlyAnActiveUserRowOfThisSession(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	other := authoritySession(t, o.st)
	ids := o.put(o.session, opsUser("first"), opsAssistant("reply"))
	foreign := o.put(other, opsUser("theirs"))[0]
	first, reply := strconv.FormatInt(ids[0], 10), strconv.FormatInt(ids[1], 10)
	for _, c := range []struct{ payload, want string }{
		{`{"row_id": ` + first + `, "content": "first", "api_content": "sent"}`, "1"},
		{`{"row_id": ` + first + `, "content": "changed", "api_content": "sent"}`, "0"},
		{`{"row_id": ` + reply + `, "content": "reply", "api_content": "sent"}`, "0"},
		{`{"row_id": ` + strconv.FormatInt(foreign, 10) + `, "content": "theirs", "api_content": "sent"}`, "0"},
	} {
		if got := o.value(workers.OpMessageAPIContent, c.payload); got != c.want {
			t.Errorf("%s returned %s, want %s", c.payload, got, c.want)
		}
	}
	for _, c := range []struct{ row, want string }{{first, "1"}, {reply, "0"}, {strconv.FormatInt(foreign, 10), "0"}} {
		if got := o.value(workers.OpUserContent, `{"row_id": `+c.row+`, "content": "edited"}`); got != c.want {
			t.Errorf("rewrite of %s returned %s, want %s", c.row, got, c.want)
		}
	}
	got := opsRows(t, o.st, `SELECT content || '|' || COALESCE(api_content, '-') FROM messages WHERE session_id IN (?, ?) ORDER BY id`, o.session, other)
	if !slices.Equal(got, []string{"edited|sent", "reply|-", "theirs|-"}) {
		t.Errorf("rows = %q", got)
	}
}

// user_content merges display_metadata (null deletes keys) and clears Sent; extra payload keys are rejected.
func TestSessionOpsUserRewriteMergesDisplayMetadata(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	other := authoritySession(t, o.st)
	ids := o.put(o.session, opsUser("typed"), opsUser("plain"))
	foreign := o.put(other, opsUser("theirs"))[0]
	fencedExec(t, o.st, `UPDATE messages SET api_content = 'sent', display_metadata = '{"old":1,"typed_ask":"typed"}' WHERE id = ?`, ids[0])
	fencedExec(t, o.st, `UPDATE messages SET api_content = 'sent', display_metadata = '{"keep":1}' WHERE id IN (?, ?)`, ids[1], foreign)
	typed, plain := strconv.FormatInt(ids[0], 10), strconv.FormatInt(ids[1], 10)
	for _, payload := range []string{
		`{"row_id": ` + typed + `, "content": "x", "display_metadata": {"a": 1}, "api_content": "y"}`,
		`{"row_id": ` + typed + `, "display_metadata": {"a": 1}}`,
		`{"content": "x", "display_metadata": {"a": 1}}`,
		`{"row_id": 0, "content": "x", "display_metadata": {"a": 1}}`,
		`{"row_id": "` + typed + `", "content": "x", "display_metadata": {"a": 1}}`,
		`{"row_id": ` + typed + `, "content": [1], "display_metadata": {"a": 1}}`,
	} {
		o.refuses(fault.ReasonInvalidParams, workers.OpUserContent, payload)
	}
	if n := o.sequence(streamExecution); n != 0 {
		t.Fatalf("refused rewrites advanced sequence to %d", n)
	}
	withheld := `"display_metadata": {"withheld_prompt": "typed", "typed_ask": null}`
	if got := o.value(workers.OpUserContent, `{"row_id": `+typed+`, "content": "[withheld]", `+withheld+`}`); got != "1" {
		t.Errorf("rewrite with metadata returned %s", got)
	}
	if got := o.value(workers.OpUserContent, `{"row_id": `+plain+`, "content": "edited"}`); got != "1" {
		t.Errorf("plain rewrite returned %s", got)
	}
	if got := o.value(workers.OpUserContent, `{"row_id": `+strconv.FormatInt(foreign, 10)+`, "content": "[withheld]", `+withheld+`}`); got != "0" {
		t.Errorf("foreign-session rewrite returned %s", got)
	}
	if got := o.value(workers.OpUserContent, `{"row_id": `+typed+`, "content": "[withheld]", "display_metadata": {}}`); got != "1" {
		t.Errorf("rewrite with empty metadata returned %s", got)
	}
	got := opsRows(t, o.st, `SELECT content || '|' || COALESCE(api_content, '-') || '|' || COALESCE(display_metadata, '-') FROM messages
		WHERE session_id IN (?, ?) ORDER BY id`, o.session, other)
	if want := []string{`[withheld]|-|{"old":1,"withheld_prompt":"typed"}`, `edited|sent|{"keep":1}`, `theirs|sent|{"keep":1}`}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	bare := o.put(o.session, opsUser("bare"))[0]
	fencedExec(t, o.st, `UPDATE messages SET api_content = 'sent' WHERE id = ?`, bare)
	if got := o.value(workers.OpUserContent, `{"row_id": `+strconv.FormatInt(bare, 10)+`, "content": "x", "display_metadata": {"a": 1}}`); got != "1" {
		t.Errorf("rewrite without metadata returned %s", got)
	}
	if got := fencedText(t, o.st, `SELECT content || '|' || COALESCE(api_content, '-') || '|' || COALESCE(display_metadata, '-') FROM messages
		WHERE id = ?`, bare); got != `x|-|{"a":1}` {
		t.Errorf("rewritten row metadata = %s", got)
	}
}

// tail_role and row_role query active rows in this session and replay their receipted results.
func TestSessionOpsTailAndRowRolesReadActiveRowsOfThisSession(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	other := authoritySession(t, o.st)
	if got := o.value(workers.OpTailRole, `{}`); got != "null" {
		t.Errorf("empty session tail_role = %s", got)
	}
	first := o.put(o.session, opsUser("q"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "note"})[0]
	foreign := o.put(other, opsAssistant("theirs"))[0]
	tail := `{}`
	if got := o.value(workers.OpTailRole, tail); got != `"user"` {
		t.Errorf("tail_role = %s", got)
	}
	read := o.next
	for _, c := range []struct {
		row  int64
		want string
	}{{first, `"user"`}, {foreign, "null"}, {999999, "null"}} {
		if got := o.value(workers.OpRowRole, `{"row_id": `+strconv.FormatInt(c.row, 10)+`}`); got != c.want {
			t.Errorf("row %d role = %s, want %s", c.row, got, c.want)
		}
	}
	o.put(o.session, opsAssistant("a"))
	replayed, err := o.st.receipt(t.Context(), o.at(read), workers.OpTailRole, json.RawMessage(tail), o.st.sessionOps())
	if err != nil || string(replayed) != `{"value":"user"}` {
		t.Errorf("replayed tail_role returned %s, %v", replayed, err)
	}
	if got := o.value(workers.OpTailRole, tail); got != `"assistant"` {
		t.Errorf("updated tail_role = %s", got)
	}
}

// transcript.append inserts batches idempotently, repairs blank replies in place by row id, and deduplicates matching restored rows.
func TestSessionOpsTranscriptAppendsOnceAndTakesNamedRows(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	batch := `{"messages": [{"role": "ROLE_USER", "text": "q"}, {"role": "ROLE_ASSISTANT", "text": ""}]}`
	result := o.appended(batch)
	if result.Count != 2 || len(result.Annotations) != 2 {
		t.Fatalf("batch returned %+v", result)
	}
	first := o.streamRig.stored(streamExecution, int(o.next))
	if again, err := o.again(workers.OpTranscriptAppend, batch); err != nil || again != first {
		t.Errorf("resend returned %s, %v, want %s", again, err, first)
	}
	stored := opsRows(t, o.st, `SELECT id || ' ' || message_uid FROM messages WHERE session_id = ? ORDER BY id`, o.session)
	var annotated []string
	for _, note := range result.Annotations {
		if note.Row == nil || note.UID == "" || note.At == nil || note.Snapshot == "" {
			t.Fatalf("annotation missing row state: %+v", note)
		}
		annotated = append(annotated, strconv.FormatInt(*note.Row, 10)+" "+note.UID)
	}
	if !slices.Equal(stored[:2], annotated) {
		t.Errorf("annotated row ids = %q, want %q", annotated, stored[:2])
	}
	blank := *result.Annotations[1].Row
	named := o.appended(`{"messages": [{"role": "ROLE_ASSISTANT", "text": "a", "id": ` + strconv.FormatInt(blank, 10) + `}]}`)
	if named.Count != 0 || *named.Annotations[0].Row != blank || named.Annotations[0].Snapshot == "" ||
		named.Annotations[0].Snapshot == result.Annotations[1].Snapshot {
		t.Errorf("row matched by id returned %+v", named)
	}
	if got := fencedText(t, o.st, `SELECT content FROM messages WHERE id = ?`, blank); got != "a" {
		t.Errorf("blank reply text = %q, want repaired text", got)
	}
	before := readCount(t, o.st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, o.session)
	uids := []string{result.Annotations[0].UID, result.Annotations[1].UID}
	again := o.appended(`{"messages": [{"role": "ROLE_USER", "text": "q", "uid": "` + uids[0] + `", "restored": true},
		{"role": "ROLE_ASSISTANT", "text": "a", "uid": "` + uids[1] + `", "restored": true}]}`)
	if again.Count != 0 || again.Annotations[0].UID != uids[0] || again.Annotations[1].UID != uids[1] {
		t.Errorf("restored rows returned %+v", again)
	}

	// Subsequent append by id over the populated row adopts it without re-inserting, annotating only the adopted stored text.
	if named.Annotations[0].Canonical != nil {
		t.Errorf("blank reply repair annotated %s", named.Annotations[0].Canonical)
	}
	adopted := o.appended(`{"messages": [{"role": "ROLE_ASSISTANT", "text": "b", "id": ` + strconv.FormatInt(blank, 10) + `}]}`)
	if adopted.Count != 0 || *adopted.Annotations[0].Row != blank || adopted.Annotations[0].Snapshot != named.Annotations[0].Snapshot ||
		string(adopted.Annotations[0].Canonical) != `{"_content_only":true,"text":"a"}` {
		t.Errorf("adoption over populated row returned %+v", adopted)
	}
	if got := opsRows(t, o.st, `SELECT content FROM messages WHERE session_id = ? ORDER BY id`, o.session); !slices.Equal(got, []string{"q", "a"}) {
		t.Errorf("transcript after repair and adoption = %q", got)
	}
	edited := o.appended(`{"messages": [{"role": "ROLE_ASSISTANT", "text": "a (edited)", "uid": "` + uids[1] + `", "restored": true}]}`)
	if edited.Count != 1 {
		t.Errorf("edited restored row returned %+v", edited)
	}
	if n := readCount(t, o.st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, o.session); n != before+1 {
		t.Errorf("session row count = %d, want %d", n, before+1)
	}
	if got := fencedText(t, o.st, `SELECT message_uid FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT 1`, o.session); got != uids[1] {
		t.Errorf("edited row uid = %s", got)
	}
}

// Message objects use protojson fields; unknown keys, missing roles, and oversized batches are rejected.
func TestSessionOpsTranscriptRowsAreMessages(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	row := `{"role": "ROLE_TOOL", "text": "out", "tool_call_id": "call-1", "tool_name": "terminal", "time": "2026-09-25T12:00:00Z"}`
	if got := o.appended(`{"messages": [` + row + `]}`); got.Count != 1 {
		t.Fatalf("tool row returned %+v", got)
	}
	stored := fencedText(t, o.st, `SELECT role || ' ' || tool_call_id || ' ' || tool_name || ' ' || CAST(timestamp AS INTEGER) FROM messages
		WHERE session_id = ?`, o.session)
	if want := "tool call-1 terminal " + strconv.FormatInt(time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC).Unix(), 10); stored != want {
		t.Errorf("stored row = %s, want %s", stored, want)
	}
	for _, payload := range []string{
		`{"messages": [{"role": "ROLE_USER", "text": "x", "unknown": 1}]}`,
		`{"messages": [{"text": "x"}]}`,
		`{"messages": ["x"]}`,
		`{"messages": {}}`,
		`{"messages": [], "extra": 1}`,
		`{"messages": [], "turn_lease_holder": 7}`,
		`{"messages": [` + strings.TrimSuffix(strings.Repeat(`{"role": "ROLE_USER", "text": "x"},`, workers.MaxBatch+1), ",") + `]}`,
	} {
		o.refuses(fault.ReasonInvalidParams, workers.OpTranscriptAppend, payload)
	}
}

// Rejected appends roll back atomically (foreign or invalid row id, lost turn lease, or closed session) and do not stamp activity.
func TestSessionOpsTranscriptRefusalsCommitNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOpsRig(t, t.TempDir())
	other := authoritySession(t, o.st)
	foreign := o.put(other, opsAssistant("theirs"))[0]
	for _, named := range []string{strconv.FormatInt(foreign, 10), "0", "null", `"0"`} {
		o.refuses(fault.ReasonPermissionDenied, workers.OpTranscriptAppend, `{"messages": [{"role": "ROLE_ASSISTANT", "text": "x", "id": `+
			named+`}]}`)
	}
	o.refuses(fault.ReasonPermissionDenied, workers.OpTranscriptAppend, `{"messages": [{"role": "ROLE_ASSISTANT", "text": "x", "id": `+
		strconv.FormatInt(foreign, 10)+`}, {"text": "no role"}]}`)
	if won, err := (coordination{o.st}).TryTurnLease(ctx, o.session, "live", time.Minute, 0); err != nil || !won {
		t.Fatalf("TryTurnLease = %v, %v", won, err)
	}
	for _, payload := range []string{`{"messages": [{"role": "ROLE_USER", "text": "late"}], "turn_lease_holder": "gone"}`,
		`{"messages": [], "turn_lease_holder": "gone"}`} {
		if _, err := o.try(workers.OpTranscriptAppend, payload); !errors.Is(err, fault.ErrTurnLeaseLost) {
			t.Errorf("%s returned %v, want ErrTurnLeaseLost", payload, err)
		}
	}
	stamp := opsStamp(t, o.st, o.session)
	if got := o.appended(`{"messages": [{"role": "ROLE_USER", "text": "ok"}], "turn_lease_holder": "live"}`); got.Count != 1 {
		t.Fatalf("lease holder append returned %+v", got)
	}
	if after := opsStamp(t, o.st, o.session); after != stamp {
		t.Errorf("append changed activity timestamp from %v to %v", stamp, after)
	}
	fencedExec(t, o.st, `UPDATE sessions SET ended_at = 1, end_reason = 'compression' WHERE id = ?`, o.session)
	for _, payload := range []string{`{"messages": [{"role": "ROLE_USER", "text": "closed"}]}`, `{"messages": []}`} {
		_, err := o.try(workers.OpTranscriptAppend, payload)
		var closed *fault.CompressionClosed
		if !errors.As(err, &closed) || closed.Session != o.session || closed.Tip != o.session {
			t.Errorf("%s returned %v, want CompressionClosed", payload, err)
		}
	}
	if got := opsRows(t, o.st, `SELECT content FROM messages WHERE session_id = ? ORDER BY id`, o.session); !slices.Equal(got, []string{"ok"}) {
		t.Errorf("session rows = %q", got)
	}
	if n := o.sequence(streamExecution); n != 1 {
		t.Errorf("refusals advanced sequence to %d", n)
	}
}

// External summary locks do not block worker appends, whereas closed/continued sessions reject both store and worker appends
// with the continuation tip without altering state (upstream test_runtime_worker.py test_worker_append_preserves_compression_write_guards).
func TestSessionOpsTranscriptAppendKeepsTheCompressionGuards(t *testing.T) {
	t.Parallel()
	for _, closed := range []bool{false, true} {
		o := newOpsRig(t, t.TempDir())
		first := `{"messages": [{"role": "ROLE_ASSISTANT", "text": "before closure"}]}`
		receipt := o.ran(workers.OpTranscriptAppend, first)
		lockTaken(t, o.st.Coordination(), o.session, "compressor", authority.CompressionLockTTL, true)
		next := `{"messages": [{"role": "ROLE_ASSISTANT", "text": "new output"}]}`
		ordinary := opsAssistant("ordinary")
		if closed {
			tip := authoritySession(t, o.st)
			fencedExec(t, o.st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, o.session)
			fencedExec(t, o.st, `UPDATE sessions SET parent_session_id = ?, relation = 'continuation' WHERE id = ?`, o.session, tip)
			before := persistStored(t, o.st)
			var refused *fault.CompressionClosed
			if err := o.st.Append(t.Context(), o.session, ordinary); !errors.As(err, &refused) || refused.Session != o.session || refused.Tip != tip {
				t.Fatalf("store append to closed session returned %v", err)
			}
			if _, err := o.try(workers.OpTranscriptAppend, next); !errors.As(err, &refused) || refused.Session != o.session || refused.Tip != tip {
				t.Fatalf("worker append to closed session returned %v", err)
			}
			if after := persistStored(t, o.st); !slices.Equal(after, before) {
				t.Fatalf("refused appends mutated store:\n%s", persistDiff(before, after))
			}
			if receipts := readCount(t, o.st, `SELECT COUNT(*) FROM worker_receipts`); receipts != 1 || o.sequence(streamExecution) != 1 {
				t.Fatalf("refused worker append left %d receipts and sequence %d", receipts, o.sequence(streamExecution))
			}
		} else {
			if err := o.st.Append(t.Context(), o.session, ordinary); err != nil {
				t.Fatalf("store append under external summary lock failed: %v", err)
			}
			o.ran(workers.OpTranscriptAppend, next)
			got := opsRows(t, o.st, `SELECT content FROM messages WHERE session_id = ? ORDER BY id`, o.session)
			if !slices.Equal(got, []string{"before closure", "ordinary", "new output"}) {
				t.Fatalf("appends under external summary lock left %q", got)
			}
		}
		if err := o.st.LetGo(); err != nil {
			t.Fatal(err)
		}
		again, err := o.st.receipt(t.Context(), o.at(1), workers.OpTranscriptAppend, json.RawMessage(first), o.st.sessionOps())
		if err != nil || string(again) != receipt {
			t.Fatalf("closed %v: resend after reopen returned %s, %v, want %s", closed, again, err, receipt)
		}
	}
}

// usageRead returns session token/cost/route summary and attribution rows.
func usageRead(t *testing.T, st *store, id string) (string, []string) {
	t.Helper()
	session := fencedText(t, st, `SELECT input_tokens || ' ' || output_tokens || ' ' || api_call_count || ' ' ||
		CAST(ROUND(COALESCE(estimated_cost_usd, 0) * 100) AS INTEGER) || ' ' || COALESCE(model, '-') || ' ' || COALESCE(billing_provider, '-')
		FROM sessions WHERE id = ?`, id)
	rows := opsRows(t, st, `SELECT model || ' ' || billing_provider || ' ' || billing_mode || ' ' || task || ' ' || api_call_count || ' ' ||
		input_tokens FROM session_model_usage WHERE session_id = ? ORDER BY model, task`, id)
	return session, rows
}

// usage.main applies counters and attribution idempotently, setting unset session model/provider on the first report.
func TestSessionOpsUsageLandsOnce(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	usage := `{"input_tokens": 100, "output_tokens": 40, "api_call_count": 2, "estimated_cost_usd": 0.25, "model": "model-x",
		"billing_provider": "prov"}`
	o.ran(workers.OpMainUsage, usage)
	if _, err := o.again(workers.OpMainUsage, usage); err != nil {
		t.Fatal(err)
	}
	session, rows := usageRead(t, o.st, o.session)
	if session != "100 40 2 25 model-x prov" || !slices.Equal(rows, []string{"model-x prov   2 100"}) {
		t.Errorf("usage = %s and %q", session, rows)
	}
	if _, err := o.again(workers.OpMainUsage, `{"input_tokens": 999}`); !errors.Is(err, fault.Refuse(fault.ReasonAdmissionConflict, "", "")) {
		t.Errorf("conflicting report at same sequence returned %v", err)
	}
}

// Usage reports reject out-of-range values and unknown keys, and ignore non-string source labels.
func TestSessionOpsUsageRefusesValuesOutOfBounds(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	for _, bad := range []string{`{"input_tokens": -1}`, `{"api_call_count": true}`, `{"output_tokens": 9007199254740993}`,
		`{"input_tokens": 1.0}`, `{"estimated_cost_usd": -0.1}`, `{"actual_cost_usd": 2e12}`, `{"absolute": 1}`,
		`{"model": "` + strings.Repeat("m", workers.UsageTextMax+1) + `"}`, `{"unknown_key": 1}`, `{"prompt_cache_clock": 7}`,
		`{"prompt_cache_clock": "` + strings.Repeat("x", workers.UsageTextMax+1) + `"}`} {
		o.refuses(fault.ReasonInvalidParams, workers.OpMainUsage, bad)
	}
	if n := o.sequence(streamExecution); n != 0 {
		t.Fatalf("refusals advanced sequence to %d", n)
	}
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "source": {"not": "a label"}}`)
}

// A usage source label backfills unset source fields on the session and its compression ancestors without overwriting existing ones.
func TestSessionOpsUsageStampsTheSurfaceOnAnUnsetSource(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	parent := authoritySession(t, o.st)
	fencedExec(t, o.st, `UPDATE sessions SET source = 'unknown', ended_at = 1, end_reason = 'compression' WHERE id = ?`, parent)
	fencedExec(t, o.st, `UPDATE sessions SET source = 'local', relation = 'continuation', parent_session_id = ? WHERE id = ?`, parent, o.session)
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "source": "GUI"}`)
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "source": "tui"}`)
	got := opsRows(t, o.st, `SELECT source FROM sessions WHERE id IN (?, ?) ORDER BY id = ?`, parent, o.session, o.session)
	if !slices.Equal(got, []string{"gui", "gui"}) {
		t.Errorf("parent and session sources = %q", got)
	}
}

// Task-scoped turn usage adds counts to the session without overwriting the session's selected model, recording the turn's route
// in usage attribution (upstream test_runtime_worker_usage.py test_worker_voice_turn_usage_counts_but_never_rewrites_the_session_route).
func TestSessionOpsUsageOfATaskCountsWithoutTheSessionRoute(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	fencedExec(t, o.st, `UPDATE sessions SET model = 'main-model' WHERE id = ?`, o.session)
	o.ran(workers.OpMainUsage, `{"input_tokens": 10, "api_call_count": 1, "model": "voice-model", "billing_provider": "voicep",
		"task": "voice_chat"}`)
	session, rows := usageRead(t, o.st, o.session)
	if session != "10 0 1 0 main-model voicep" || !slices.Equal(rows, []string{"voice-model voicep  voice_chat 1 10"}) {
		t.Errorf("usage = %s and %q", session, rows)
	}
}

// Absolute usage reports set session totals directly without creating attribution rows.
func TestSessionOpsUsageAbsoluteSetsTheCountersWithoutAttribution(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	o.ran(workers.OpMainUsage, `{"input_tokens": 10, "api_call_count": 2, "model": "m", "billing_provider": "p"}`)
	o.ran(workers.OpMainUsage, `{"input_tokens": 4, "api_call_count": 1, "absolute": true}`)
	session, rows := usageRead(t, o.st, o.session)
	if session != "4 0 1 0 m p" || !slices.Equal(rows, []string{"m p   2 10"}) {
		t.Errorf("usage = %s and %q", session, rows)
	}
}

// usage.auxiliary writes only task attribution rows (defaulting calls to 1) and rejects empty tasks and main-loop keys.
func TestSessionOpsAuxiliaryUsageKeepsOffTheSessionCounters(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	baseline, _ := usageRead(t, o.st, o.session)
	o.ran(workers.OpAuxUsage, `{"task": "vision", "input_tokens": 50, "api_call_count": 3, "model": "model-aux"}`)
	o.ran(workers.OpAuxUsage, `{"task": "title", "input_tokens": 5}`)
	session, rows := usageRead(t, o.st, o.session)
	if session != baseline || !slices.Equal(rows, []string{"model-aux   vision 3 50", "unknown   title 1 5"}) {
		t.Errorf("usage = %s and %q, baseline %s", session, rows, baseline)
	}
	o.refuses(fault.ReasonInvalidParams, workers.OpAuxUsage, `{"task": "", "input_tokens": 1}`)
	for _, key := range []string{"actual_cost_usd", "cost_status", "cost_source", "billing_mode", "pricing_version", "absolute", "source"} {
		o.refuses(fault.ReasonInvalidParams, workers.OpAuxUsage, `{"task": "vision", "input_tokens": 1, "`+key+`": null}`)
	}
}

// JSON-object prompt cache clocks get stamped with context_generation; non-object clocks store verbatim and omitted clocks leave stored values untouched.
func TestSessionOpsUsageClockStampsTheContextGeneration(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	o.put(o.session, opsUser("turn 0"), opsAssistant("turn 1"), opsUser("turn 2"))
	fencedExec(t, o.st, `UPDATE messages SET active = 0, compacted = 1 WHERE session_id = ?`, o.session)
	clock := func() string {
		return fencedText(t, o.st, `SELECT COALESCE(prompt_cache_clock, '') FROM sessions WHERE id = ?`, o.session)
	}
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "prompt_cache_clock": "{\"tier\": \"5m\", \"sent_at\": 100.0, \"generation\": 0}"}`)
	stamped := `{"tier":"5m","sent_at":100.0,"generation":3}`
	if got := clock(); got != stamped {
		t.Errorf("clock = %s, want %s", got, stamped)
	}
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "prompt_cache_clock": null}`)
	o.ran(workers.OpMainUsage, `{"input_tokens": 1}`)
	if got := clock(); got != stamped {
		t.Errorf("report without clock left %s", got)
	}
	for _, sent := range []string{"not json", "[1, 2]"} {
		o.ran(workers.OpMainUsage, `{"input_tokens": 1, "prompt_cache_clock": "`+sent+`"}`)
		if got := clock(); got != sent {
			t.Errorf("clock %s stored as %s", sent, got)
		}
	}
	// Empty-string clock is stored verbatim, clearing any previous clock.
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "prompt_cache_clock": ""}`)
	if got := fencedText(t, o.st, `SELECT COALESCE(prompt_cache_clock, '-') FROM sessions WHERE id = ?`, o.session); got != "" {
		t.Errorf("empty clock left %q", got)
	}
}

// Turn lease ops share coordination-facet semantics: acquire claims free/expired/dead leases cleanly, renew extends only the
// current holder's lease, and payloads require exact holder and ttl_seconds fields.
func TestSessionOpsTurnLeaseSharesTheCoordinationLease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	o := newOpsRig(t, dir)
	c := coordination{o.st}
	turn := func(operation, holder string, ttl string) string {
		return o.value(operation, `{"holder": "`+holder+`", "ttl_seconds": `+ttl+`}`)
	}
	other := func() bool {
		won, err := c.TryTurnLease(ctx, o.session, "other", time.Minute, 0)
		if err != nil {
			t.Fatal(err)
		}
		return won
	}
	if got := turn(workers.OpTurnAcquire, "turn-holder", "300"); got != "true" {
		t.Errorf("free lease acquire returned %s", got)
	}
	if other() {
		t.Error("contending holder stole live lease")
	}
	if got := turn(workers.OpTurnAcquire, "turn-holder", "300.0"); got != "true" {
		t.Errorf("same-holder acquire returned %s", got)
	}
	if got := turn(workers.OpTurnRenew, "turn-holder", "60"); got != "true" {
		t.Errorf("holder renewal returned %s", got)
	}
	if got := turn(workers.OpTurnRenew, "other", "60"); got != "false" {
		t.Errorf("other-holder renewal returned %s", got)
	}
	fencedExec(t, o.st, `UPDATE session_turn_leases SET expires_at = 1`)
	if got := turn(workers.OpTurnAcquire, "worker-turn", "300"); got != "true" {
		t.Errorf("expired lease acquire returned %s", got)
	}
	if err := c.ReleaseTurnLease(ctx, o.session, "worker-turn"); err != nil {
		t.Fatal(err)
	}
	if won, err := c.TryTurnLease(ctx, o.session, authority.LeaseHolder(endedKey(t, dir), "turn"), time.Minute, 0); err != nil || !won {
		t.Fatalf("TryTurnLease of an ended process = %v, %v", won, err)
	}
	if got := turn(workers.OpTurnAcquire, "worker-turn", "300"); got != "true" {
		t.Errorf("dead-process lease acquire returned %s", got)
	}
	if other() {
		t.Error("contending holder stole acquired lease")
	}
	for _, bad := range []string{`{"holder": "", "ttl_seconds": 300}`, `{"holder": "` + strings.Repeat("h", authority.IdentityMax+1) + `", "ttl_seconds": 300}`,
		`{"holder": "h", "ttl_seconds": 0.05}`, `{"holder": "h", "ttl_seconds": 3601}`, `{"holder": "h", "ttl_seconds": true}`,
		`{"holder": "h", "ttl_seconds": "300"}`, `{"holder": "h"}`} {
		o.refuses(fault.ReasonInvalidParams, workers.OpTurnAcquire, bad)
	}
}

// finish completes the execution.
func TestSessionOpsFinishEndsTheExecution(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	if got := o.ran(workers.OpFinish, `{}`); got != `{"status":"terminal"}` {
		t.Errorf("finish returned %s", got)
	}
	if got := o.status(streamExecution); got != string(workers.StatusTerminal) {
		t.Errorf("execution state = %s", got)
	}
}
