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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// opsRig is a stream rig whose session this process owns and whose writes run the session family of the receipt stream, each at the next
// place of the stream, so a refusal leaves its place free for the next write
type opsRig struct {
	*streamRig
	next int64
}

// newOpsRig sets a rig up in the folder
func newOpsRig(t *testing.T, dir string) *opsRig {
	t.Helper()
	o := &opsRig{streamRig: newStreamRig(t, dir)}
	if err := o.st.Own(t.Context(), o.session); err != nil {
		t.Fatal(err)
	}
	return o
}

// try runs the operation with the payload text at the next place of the stream
func (o *opsRig) try(operation, payload string) (string, error) {
	answer, err := o.st.receipt(o.t.Context(), o.at(o.next+1), operation, json.RawMessage(payload), o.st.sessionOps())
	if err != nil {
		return "", err
	}
	o.next++
	return string(answer), nil
}

// again runs the operation with the payload text at the place the last write took, as a resend of it
func (o *opsRig) again(operation, payload string) (string, error) {
	answer, err := o.st.receipt(o.t.Context(), o.at(o.next), operation, json.RawMessage(payload), o.st.sessionOps())
	return string(answer), err
}

// ran runs a write that must land and returns its stored answer
func (o *opsRig) ran(operation, payload string) string {
	o.t.Helper()
	answer, err := o.try(operation, payload)
	if err != nil {
		o.t.Fatalf("%s %s: %v", operation, payload, err)
	}
	return answer
}

// value runs a write that must land and returns the value its answer holds, as JSON text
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

// refuses runs a write that must be refused with the reason
func (o *opsRig) refuses(reason, operation, payload string) {
	o.t.Helper()
	answer, err := o.try(operation, payload)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		o.t.Fatalf("%s %s answered %s, %v, want the %s refusal", operation, payload, answer, err, reason)
	}
}

// title runs session.title and returns its stored result
func (o *opsRig) title(payload string) workers.TitleResult {
	o.t.Helper()
	var result workers.TitleResult
	if err := json.Unmarshal([]byte(o.ran(workers.OpTitle, payload)), &result); err != nil {
		o.t.Fatal(err)
	}
	return result
}

// appended runs transcript.append and returns its stored result
func (o *opsRig) appended(payload string) workers.AppendResult {
	o.t.Helper()
	var result workers.AppendResult
	if err := json.Unmarshal([]byte(o.ran(workers.OpTranscriptAppend, payload)), &result); err != nil {
		o.t.Fatal(err)
	}
	return result
}

// put appends the messages to the session through the store's own Append, the session owned by this process, and returns their ids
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

// opsRows returns the first column of every row the query reads, as text, in order
func opsRows(t *testing.T, st *store, query string, args ...any) []string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	return firstColumn(t, db, query, args...)
}

// opsStamp returns the last activity time of the session, -1 when it has none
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

// opsUser returns a user message with the text, and opsAssistant an assistant message
func opsUser(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
}

func opsAssistant(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}
}

// The session family holds every session operation, the usage and turn lease operations and the finish, and no name of the compression
// family, so the two together run every operation a worker sends from its payload alone
func TestSessionOpsHoldTheSessionFamily(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ops, compression := st.sessionOps(), st.compressionOps()
	want := slices.Concat(workers.SessionOperations(), []string{workers.OpMainUsage, workers.OpAuxUsage, workers.OpTurnAcquire,
		workers.OpTurnRenew, workers.OpFinish})
	if got := slices.Sorted(maps.Keys(ops)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("the session family is %q, want %q", got, slices.Sorted(slices.Values(want)))
	}
	for name := range compression {
		if _, both := ops[name]; both {
			t.Errorf("%s is in the session family and in the compression family", name)
		}
	}
	for _, name := range workers.PersistOperations() {
		_, session := ops[name]
		_, compressed := compression[name]
		if !session && !compressed {
			t.Errorf("no family runs %s", name)
		}
	}
}

// Each operation checks its payload after the fences and refuses a malformed one with invalid_params, leaving the sequence where it was.
// A list pin of many names and a versioned pin with a delegation backend land, the pin kept as Python's json.dumps writes it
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
		t.Fatalf("the refusals moved the sequence to %d", n)
	}
	names := `"a"` + strings.Repeat(`, "a"`, 4096)
	o.ran(workers.OpTools, `{"tool_names": [`+names+`]}`)
	o.ran(workers.OpTools, `{"tool_names": {"version": "v", "tools": [{"name": "t"}], "delegation_backend": "local"}}`)
	pin := fencedText(t, o.st, `SELECT p.prompt FROM sessions s JOIN system_prompts p ON p.hash = s.tools_hash WHERE s.id = ?`, o.session)
	if want := `{"delegation_backend": "local", "tools": [{"name": "t"}], "version": "v"}`; pin != want {
		t.Errorf("the pin reads %s, want %s", pin, want)
	}
}

// The epoch fence answers before the payload check of an operation: a payload the operation refuses is stale_epoch on an epoch the store
// never issued, and invalid_params once the fences pass
func TestSessionOpsFenceTheEpochBeforeThePayload(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	never := o.at(1)
	never.Epoch = 0
	_, err := o.st.receipt(t.Context(), never, workers.OpNextTitle, json.RawMessage(`{"base_title": null}`), o.st.sessionOps())
	staleEpoch(t, err, "a refused payload on an epoch the store never issued")
	o.refuses(fault.ReasonInvalidParams, workers.OpNextTitle, `{"base_title": null}`)
	if n := o.sequence(streamExecution); n != 0 {
		t.Errorf("the refusals moved the sequence to %d", n)
	}
}

// A user title replaces an automatic one and an automatic title never replaces a user one. A title another session of the profile holds,
// and one too long, are receipted refusals, not errors: the exact resend replays the refusal and another payload at its place conflicts.
// An empty title clears the title and its source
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
	// The title carries a zero width space, which the title store strips with the spaces around it
	if got := o.title(`{"title": "  Mine` + string(rune(0x200b)) + ` ", "source": "user"}`); got != (workers.TitleResult{Value: true}) {
		t.Errorf("a user title answered %+v", got)
	}
	if got := titled(); got != "Mine|user" {
		t.Errorf("the session holds %s, want the sanitized user title", got)
	}
	if got := o.title(`{"title": "Auto", "source": "llm"}`); got != (workers.TitleResult{}) {
		t.Errorf("an automatic title over a user one answered %+v", got)
	}
	taken := `{"title": "Taken", "source": "user"}`
	first := o.ran(workers.OpTitle, taken)
	var refused workers.TitleResult
	if err := json.Unmarshal([]byte(first), &refused); err != nil || refused != workers.TitleUnavailable("Taken") {
		t.Errorf("a taken title answered %s, %v", first, err)
	}
	if again, err := o.again(workers.OpTitle, taken); err != nil || again != first {
		t.Errorf("the resend of a refused title answered %s, %v, want %s", again, err, first)
	}
	if _, err := o.again(workers.OpTitle, `{"title": "Other", "source": "user"}`); !errors.Is(err, fault.Refuse(fault.ReasonAdmissionConflict, "", "")) {
		t.Errorf("another payload at the place of the refusal answered %v", err)
	}
	long := strings.Repeat("x", sessions.MaxTitle+1)
	if got := o.title(`{"title": "` + long + `", "source": "user"}`); got != workers.TitleUnavailable(long) {
		t.Errorf("a title too long answered %+v", got)
	}
	if got := titled(); got != "Mine|user" {
		t.Errorf("the refusals left %s", got)
	}
	if got := o.title(`{"title": "", "source": "user"}`); got != (workers.TitleResult{Value: true}) {
		t.Errorf("clearing the title answered %+v", got)
	}
	if got := titled(); got != "|" {
		t.Errorf("the cleared title reads %s", got)
	}
}

// The title of a compression ancestor passes down the chain to the worker session that continues it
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
		t.Errorf("the ancestor's title answered %+v", got)
	}
	got := opsRows(t, o.st, `SELECT COALESCE(title, '') FROM sessions WHERE id IN (?, ?) ORDER BY id = ?`, parent, o.session, o.session)
	if !slices.Equal(got, []string{"", "Thread"}) {
		t.Errorf("the parent and the worker session hold %q", got)
	}
}

// The title source needs a title to land on
func TestSessionOpsTitleSourceNeedsATitle(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	if got := o.value(workers.OpTitleSource, `{"source": "llm"}`); got != "false" {
		t.Errorf("a session without a title answered %s", got)
	}
	if _, err := o.st.SetTitle(t.Context(), o.session, "Named", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	if got := o.value(workers.OpTitleSource, `{"source": "llm"}`); got != "true" {
		t.Errorf("a titled session answered %s", got)
	}
	if got := fencedText(t, o.st, `SELECT title_source FROM sessions WHERE id = ?`, o.session); got != sessions.TitleLLM {
		t.Errorf("the title source is %s", got)
	}
	before := o.revision(o.session)
	if got := o.value(workers.OpTitleSource, `{"source": "llm"}`); got != "true" {
		t.Errorf("the source the title has already answered %s", got)
	}
	if after := o.revision(o.session); after != before+1 {
		t.Errorf("the source the title has already moved the revision from %d to %d, want one step for the row the store matched", before, after)
	}
}

// The next title is allowed for the session's own title and for a candidate a refused title receipt of the running execution kept. The
// numbering reads every numbered title of the base in the profile, the base in any ASCII case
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
		t.Fatalf("the taken title answered %+v", got)
	}
	if got := o.value(workers.OpNextTitle, `{"base_title": "Held"}`); got != `"Held #2"` {
		t.Errorf("the refused candidate numbers as %s", got)
	}
	if _, err := o.st.SetTitle(ctx, third, "MINE #4", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	if got := o.title(`{"title": "Mine", "source": "user"}`); got != (workers.TitleResult{Value: true}) {
		t.Fatalf("a free title answered %+v", got)
	}
	if got := o.value(workers.OpNextTitle, `{"base_title": "Mine"}`); got != `"Mine #5"` {
		t.Errorf("the session's own title numbers as %s", got)
	}
}

// The activity stamp moves only forward, and a clear empties the labels and keeps the stamp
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
		t.Errorf("the activity reads %s at %v", got, opsStamp(t, o.st, o.session))
	}
	o.ran(workers.OpActivityClear, `{}`)
	if got := labels(); got != "|"+sessions.ProvenanceUnknown || opsStamp(t, o.st, o.session) != stamp {
		t.Errorf("the cleared activity reads %s at %v", got, opsStamp(t, o.st, o.session))
	}
}

// A billing route replaces the provider and base URL and keeps the mode it leaves null and the stored prompt
func TestSessionOpsBillingRouteKeepsTheStoredPrompt(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	o.ran(workers.OpPrompt, `{"system_prompt": "cached"}`)
	o.ran(workers.OpBillingRoute, `{"provider": "p", "base_url": "https://b", "billing_mode": "metered"}`)
	o.ran(workers.OpBillingRoute, `{"provider": "q", "base_url": null, "billing_mode": null}`)
	route := fencedText(t, o.st, `SELECT COALESCE(billing_provider, '-') || ' ' || COALESCE(billing_base_url, '-') || ' ' || COALESCE(billing_mode, '-')
		FROM sessions WHERE id = ?`, o.session)
	if route != "q - metered" {
		t.Errorf("the route reads %s", route)
	}
	if prompt, err := o.st.SystemPrompt(t.Context(), o.session); err != nil || prompt != "cached" {
		t.Errorf("the prompt reads %q, %v", prompt, err)
	}
}

// The prompt, the tool pin and the sidecars land on the session and clear again. A pin stays kept while another session is deleted, so
// the sweep of unused prompts never meets the reference from tools_hash
func TestSessionOpsPromptToolsAndSidecarsLand(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOpsRig(t, t.TempDir())
	o.ran(workers.OpPrompt, `{"system_prompt": "be brief"}`)
	o.ran(workers.OpTools, `{"tool_names": {"version": "v1", "tools": [{"type": "function", "function": {"name": "terminal"}}]}}`)
	o.ran(workers.OpSidecars, `{"patch": {"_usage_anchor": {"input": 3}, "_proactive_prune_rearm_tokens": 9, "_rejected_thinking": ["f"]}}`)
	o.ran(workers.OpSidecars, `{"patch": {"_proactive_prune_rearm_tokens": null}}`)
	if prompt, err := o.st.SystemPrompt(ctx, o.session); err != nil || prompt != "be brief" {
		t.Errorf("the prompt reads %q, %v", prompt, err)
	}
	pinned := `SELECT COALESCE(p.prompt, '') FROM sessions s LEFT JOIN system_prompts p ON p.hash = s.tools_hash WHERE s.id = ?`
	if pin := fencedText(t, o.st, pinned, o.session); pin != `{"tools": [{"function": {"name": "terminal"}, "type": "function"}], "version": "v1"}` {
		t.Errorf("the pin reads %s", pin)
	}
	settings := fencedText(t, o.st, `SELECT json_extract(model_config, '$._usage_anchor.input') || ' ' || json_extract(model_config,
		'$._rejected_thinking[0]') || ' ' || COALESCE(json_type(model_config, '$._proactive_prune_rearm_tokens'), 'gone') FROM sessions
		WHERE id = ?`, o.session)
	if settings != "3 f gone" {
		t.Errorf("the settings read %s", settings)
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
		t.Errorf("the delete left %d rows of the pin", n)
	}
	o.ran(workers.OpTools, `{"tool_names": null}`)
	o.ran(workers.OpPrompt, `{"system_prompt": null}`)
	if pin := fencedText(t, o.st, pinned, o.session); pin != "" {
		t.Errorf("the cleared pin reads %s", pin)
	}
	if n := readCount(t, o.st, `SELECT COUNT(*) FROM system_prompts`); n != 0 {
		t.Errorf("clearing the prompt and the pin kept %d rows no session names", n)
	}
}

// A create fills an unset model and settings and refuses a foreign source or identity, comparing a fact as stored text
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
		t.Errorf("the create answered %s", got)
	}
	o.ran(workers.OpCreate, `{"source": "app", "model": "m2", "model_config": {"_seats": {"a": 1}}}`)
	row := fencedText(t, o.st, `SELECT model || ' ' || session_key || ' ' || json_extract(model_config, '$._settings.max_turns') || ' ' ||
		COALESCE(json_type(model_config, '$._seats'), 'none') FROM sessions WHERE id = ?`, o.session)
	if row != "m1 peer 5 none" {
		t.Errorf("the session reads %s, want the first model and settings kept", row)
	}
}

// The constructor settings of a create merge beside the marker of a reserved subagent row, and beside a reset marker that is all a row
// holds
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
		t.Errorf("the subagent settings read %s", merged)
	}
	reset := newOpsRig(t, t.TempDir())
	fencedExec(t, reset.st, `UPDATE sessions SET model_config = '{"`+resetMarker+`": "before"}' WHERE id = ?`, reset.session)
	reset.ran(workers.OpCreate, `{"source": "app", "model_config": {"_settings": {"max_turns": 3}}}`)
	if got := fencedText(t, reset.st, `SELECT json_extract(model_config, '$.`+resetMarker+`') || ' ' || json_extract(model_config,
		'$._settings.max_turns') FROM sessions WHERE id = ?`, reset.session); got != "before 3" {
		t.Errorf("the reset settings read %s", got)
	}
}

// An end keeps the first reason, and the lifecycle reads the newest message of any visibility
func TestSessionOpsEndKeepsTheFirstReasonAndLifecycleReadsTheNewestRow(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	lifecycle := func() string { return o.value(workers.OpLifecycle, `{}`) }
	if got := lifecycle(); got != `"`+string(workers.LifecycleEmpty)+`"` {
		t.Errorf("a session without messages reads %s", got)
	}
	calling := opsAssistant("")
	calling.ToolCalls = []*sessionsv1.ToolCall{{Id: "c", Name: "terminal"}}
	o.put(o.session, calling)
	if got := lifecycle(); got != `"`+string(workers.LifecycleInterrupted)+`"` {
		t.Errorf("a pending call reads %s", got)
	}
	o.put(o.session, opsAssistant("done"))
	if got := lifecycle(); got != `"`+string(workers.LifecycleComplete)+`"` {
		t.Errorf("a reply reads %s", got)
	}
	o.ran(workers.OpEnd, `{"end_reason": "user_exit"}`)
	o.ran(workers.OpEnd, `{"end_reason": "other"}`)
	if got := fencedText(t, o.st, `SELECT end_reason FROM sessions WHERE id = ?`, o.session); got != "user_exit" {
		t.Errorf("the session ended for %s", got)
	}
}

// The text sent to the model lands on the newest active user row only while its stored text matches the content
func TestSessionOpsAPIContentLandsOnTheNewestMatchingUserRowOnly(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	o.put(o.session, opsUser("first"), opsUser("second"))
	if got := o.value(workers.OpAPIContent, `{"content": "first", "api_content": "sent-1"}`); got != "0" {
		t.Errorf("an older row answered %s", got)
	}
	if got := o.value(workers.OpAPIContent, `{"content": "second", "api_content": "sent-2"}`); got != "1" {
		t.Errorf("the newest row answered %s", got)
	}
	if got := o.value(workers.OpAPIContent, `{"content": [{"type": "text", "text": "second"}], "api_content": "x"}`); got != "0" {
		t.Errorf("content no message holds answered %s", got)
	}
	got := opsRows(t, o.st, `SELECT COALESCE(api_content, '-') FROM messages WHERE session_id = ? ORDER BY id`, o.session)
	if !slices.Equal(got, []string{"-", "sent-2"}) {
		t.Errorf("the sent texts read %q", got)
	}
}

// The row-addressed edits touch only an active user row of this session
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
			t.Errorf("%s answered %s, want %s", c.payload, got, c.want)
		}
	}
	for _, c := range []struct{ row, want string }{{first, "1"}, {reply, "0"}, {strconv.FormatInt(foreign, 10), "0"}} {
		if got := o.value(workers.OpUserContent, `{"row_id": `+c.row+`, "content": "edited"}`); got != c.want {
			t.Errorf("the rewrite of %s answered %s, want %s", c.row, got, c.want)
		}
	}
	got := opsRows(t, o.st, `SELECT content || '|' || COALESCE(api_content, '-') FROM messages WHERE session_id IN (?, ?) ORDER BY id`, o.session, other)
	if !slices.Equal(got, []string{"edited|sent", "reply|-", "theirs|-"}) {
		t.Errorf("the rows read %q", got)
	}
}

// A user rewrite with display metadata merges it, a null removing its key, and clears the sent text, and the payload takes only a row id,
// a content and the display metadata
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
		t.Fatalf("the refused rewrites moved the sequence to %d", n)
	}
	withheld := `"display_metadata": {"withheld_prompt": "typed", "typed_ask": null}`
	if got := o.value(workers.OpUserContent, `{"row_id": `+typed+`, "content": "[withheld]", `+withheld+`}`); got != "1" {
		t.Errorf("the rewrite with metadata answered %s", got)
	}
	if got := o.value(workers.OpUserContent, `{"row_id": `+plain+`, "content": "edited"}`); got != "1" {
		t.Errorf("the plain rewrite answered %s", got)
	}
	if got := o.value(workers.OpUserContent, `{"row_id": `+strconv.FormatInt(foreign, 10)+`, "content": "[withheld]", `+withheld+`}`); got != "0" {
		t.Errorf("the rewrite of another session's row answered %s", got)
	}
	if got := o.value(workers.OpUserContent, `{"row_id": `+typed+`, "content": "[withheld]", "display_metadata": {}}`); got != "1" {
		t.Errorf("the rewrite with empty metadata answered %s", got)
	}
	got := opsRows(t, o.st, `SELECT content || '|' || COALESCE(api_content, '-') || '|' || COALESCE(display_metadata, '-') FROM messages
		WHERE session_id IN (?, ?) ORDER BY id`, o.session, other)
	if want := []string{`[withheld]|-|{"old":1,"withheld_prompt":"typed"}`, `edited|sent|{"keep":1}`, `theirs|sent|{"keep":1}`}; !slices.Equal(got, want) {
		t.Errorf("the rows read %q, want %q", got, want)
	}
	bare := o.put(o.session, opsUser("bare"))[0]
	fencedExec(t, o.st, `UPDATE messages SET api_content = 'sent' WHERE id = ?`, bare)
	if got := o.value(workers.OpUserContent, `{"row_id": `+strconv.FormatInt(bare, 10)+`, "content": "x", "display_metadata": {"a": 1}}`); got != "1" {
		t.Errorf("the rewrite of a row without display metadata answered %s", got)
	}
	if got := fencedText(t, o.st, `SELECT content || '|' || COALESCE(api_content, '-') || '|' || COALESCE(display_metadata, '-') FROM messages
		WHERE id = ?`, bare); got != `x|-|{"a":1}` {
		t.Errorf("the rewritten row without display metadata reads %s", got)
	}
}

// The tail role and the row role read active rows of this session, and a read receipt replays what it read then
func TestSessionOpsTailAndRowRolesReadActiveRowsOfThisSession(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	other := authoritySession(t, o.st)
	if got := o.value(workers.OpTailRole, `{}`); got != "null" {
		t.Errorf("an empty session's tail role is %s", got)
	}
	first := o.put(o.session, opsUser("q"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "note"})[0]
	foreign := o.put(other, opsAssistant("theirs"))[0]
	tail := `{}`
	if got := o.value(workers.OpTailRole, tail); got != `"user"` {
		t.Errorf("the tail role is %s", got)
	}
	read := o.next
	for _, c := range []struct {
		row  int64
		want string
	}{{first, `"user"`}, {foreign, "null"}, {999999, "null"}} {
		if got := o.value(workers.OpRowRole, `{"row_id": `+strconv.FormatInt(c.row, 10)+`}`); got != c.want {
			t.Errorf("the role of row %d is %s, want %s", c.row, got, c.want)
		}
	}
	o.put(o.session, opsAssistant("a"))
	replayed, err := o.st.receipt(t.Context(), o.at(read), workers.OpTailRole, json.RawMessage(tail), o.st.sessionOps())
	if err != nil || string(replayed) != `{"value":"user"}` {
		t.Errorf("the replayed tail role answered %s, %v", replayed, err)
	}
	if got := o.value(workers.OpTailRole, tail); got != `"assistant"` {
		t.Errorf("the new tail role is %s", got)
	}
}

// A batch appends once and answers the row state of each row. A row named by its id is not stored again: a blank reply takes its text in
// place and the row answers its new version. A restored row that replays a stored row as it is stored is not stored again, while a
// restored row that differs is new
func TestSessionOpsTranscriptAppendsOnceAndTakesNamedRows(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	batch := `{"messages": [{"role": "ROLE_USER", "text": "q"}, {"role": "ROLE_ASSISTANT", "text": ""}]}`
	result := o.appended(batch)
	if result.Count != 2 || len(result.Annotations) != 2 {
		t.Fatalf("the batch answered %+v", result)
	}
	first := o.streamRig.stored(streamExecution, int(o.next))
	if again, err := o.again(workers.OpTranscriptAppend, batch); err != nil || again != first {
		t.Errorf("the resend answered %s, %v, want %s", again, err, first)
	}
	stored := opsRows(t, o.st, `SELECT id || ' ' || message_uid FROM messages WHERE session_id = ? ORDER BY id`, o.session)
	var annotated []string
	for _, note := range result.Annotations {
		if note.Row == nil || note.UID == "" || note.At == nil || note.Snapshot == "" {
			t.Fatalf("an annotation lacks row state: %+v", note)
		}
		annotated = append(annotated, strconv.FormatInt(*note.Row, 10)+" "+note.UID)
	}
	if !slices.Equal(stored[:2], annotated) {
		t.Errorf("the annotations name %q, the rows are %q", annotated, stored[:2])
	}
	blank := *result.Annotations[1].Row
	named := o.appended(`{"messages": [{"role": "ROLE_ASSISTANT", "text": "a", "id": ` + strconv.FormatInt(blank, 10) + `}]}`)
	if named.Count != 0 || *named.Annotations[0].Row != blank || named.Annotations[0].Snapshot == "" ||
		named.Annotations[0].Snapshot == result.Annotations[1].Snapshot {
		t.Errorf("a row named by its id answered %+v", named)
	}
	if got := fencedText(t, o.st, `SELECT content FROM messages WHERE id = ?`, blank); got != "a" {
		t.Errorf("the blank reply holds %q, want the text of the row that named it", got)
	}
	before := readCount(t, o.st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, o.session)
	uids := []string{result.Annotations[0].UID, result.Annotations[1].UID}
	again := o.appended(`{"messages": [{"role": "ROLE_USER", "text": "q", "uid": "` + uids[0] + `", "restored": true},
		{"role": "ROLE_ASSISTANT", "text": "a", "uid": "` + uids[1] + `", "restored": true}]}`)
	if again.Count != 0 || again.Annotations[0].UID != uids[0] || again.Annotations[1].UID != uids[1] {
		t.Errorf("the restored rows answered %+v", again)
	}

	// The repair lent nothing, and a reply named by its id over the row the repair filled adopts that row: it is not stored again, the row
	// keeps its version, and the annotation lends the stored text alone
	if named.Annotations[0].Canonical != nil {
		t.Errorf("the repair of the blank reply lent %s", named.Annotations[0].Canonical)
	}
	adopted := o.appended(`{"messages": [{"role": "ROLE_ASSISTANT", "text": "b", "id": ` + strconv.FormatInt(blank, 10) + `}]}`)
	if adopted.Count != 0 || *adopted.Annotations[0].Row != blank || adopted.Annotations[0].Snapshot != named.Annotations[0].Snapshot ||
		string(adopted.Annotations[0].Canonical) != `{"_content_only":true,"text":"a"}` {
		t.Errorf("a reply named by its id over the filled row answered %+v", adopted)
	}
	if got := opsRows(t, o.st, `SELECT content FROM messages WHERE session_id = ? ORDER BY id`, o.session); !slices.Equal(got, []string{"q", "a"}) {
		t.Errorf("the repair and the adoption left %q", got)
	}
	edited := o.appended(`{"messages": [{"role": "ROLE_ASSISTANT", "text": "a (edited)", "uid": "` + uids[1] + `", "restored": true}]}`)
	if edited.Count != 1 {
		t.Errorf("an edited restored row answered %+v", edited)
	}
	if n := readCount(t, o.st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, o.session); n != before+1 {
		t.Errorf("the session holds %d rows, want %d", n, before+1)
	}
	if got := fencedText(t, o.st, `SELECT message_uid FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT 1`, o.session); got != uids[1] {
		t.Errorf("the edited row has the uid %s", got)
	}
}

// A row is the protojson object of a message: a key the message lacks, a row without a role and a batch past the cap are refused
func TestSessionOpsTranscriptRowsAreMessages(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	row := `{"role": "ROLE_TOOL", "text": "out", "tool_call_id": "call-1", "tool_name": "terminal", "time": "2026-09-25T12:00:00Z"}`
	if got := o.appended(`{"messages": [` + row + `]}`); got.Count != 1 {
		t.Fatalf("a tool row answered %+v", got)
	}
	stored := fencedText(t, o.st, `SELECT role || ' ' || tool_call_id || ' ' || tool_name || ' ' || CAST(timestamp AS INTEGER) FROM messages
		WHERE session_id = ?`, o.session)
	if want := "tool call-1 terminal " + strconv.FormatInt(time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC).Unix(), 10); stored != want {
		t.Errorf("the row reads %s, want %s", stored, want)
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

// A refused append commits nothing: a row id of another session, an id key that names no row, 0 or null as upstream's _row_id of None,
// a turn lease another holder has, also for an empty batch, and a session a summary ended, which refuses with the tip of its chain. Rows
// are judged in order, so a row of another session refuses before a later row without a role. The append writes no activity stamp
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
			t.Errorf("%s answered %v, want a lost turn lease", payload, err)
		}
	}
	stamp := opsStamp(t, o.st, o.session)
	if got := o.appended(`{"messages": [{"role": "ROLE_USER", "text": "ok"}], "turn_lease_holder": "live"}`); got.Count != 1 {
		t.Fatalf("the holder's append answered %+v", got)
	}
	if after := opsStamp(t, o.st, o.session); after != stamp {
		t.Errorf("the append moved the activity stamp from %v to %v", stamp, after)
	}
	fencedExec(t, o.st, `UPDATE sessions SET ended_at = 1, end_reason = 'compression' WHERE id = ?`, o.session)
	for _, payload := range []string{`{"messages": [{"role": "ROLE_USER", "text": "closed"}]}`, `{"messages": []}`} {
		_, err := o.try(workers.OpTranscriptAppend, payload)
		var closed *fault.CompressionClosed
		if !errors.As(err, &closed) || closed.Session != o.session || closed.Tip != o.session {
			t.Errorf("%s answered %v, want the session closed", payload, err)
		}
	}
	if got := opsRows(t, o.st, `SELECT content FROM messages WHERE session_id = ? ORDER BY id`, o.session); !slices.Equal(got, []string{"ok"}) {
		t.Errorf("the session holds %q", got)
	}
	if n := o.sequence(streamExecution); n != 1 {
		t.Errorf("the refusals moved the sequence to %d", n)
	}
}

// A live summary lock of another holder leaves the worker append alone, as it leaves the store's own append. A session a summary ended
// and continued refuses both, naming the continuation as the tip, and the refusals leave every table as it was, with one receipt and the
// stream at 1. The first receipt replays across a reopen either way (upstream test_runtime_worker.py
// test_worker_append_preserves_compression_write_guards)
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
				t.Fatalf("the store's own append to the closed session answered %v", err)
			}
			if _, err := o.try(workers.OpTranscriptAppend, next); !errors.As(err, &refused) || refused.Session != o.session || refused.Tip != tip {
				t.Fatalf("the worker append to the closed session answered %v", err)
			}
			if after := persistStored(t, o.st); !slices.Equal(after, before) {
				t.Fatalf("the refused appends changed the store:\n%s", persistDiff(before, after))
			}
			if receipts := readCount(t, o.st, `SELECT COUNT(*) FROM worker_receipts`); receipts != 1 || o.sequence(streamExecution) != 1 {
				t.Fatalf("the refused worker append left %d receipts with the stream at %d", receipts, o.sequence(streamExecution))
			}
		} else {
			if err := o.st.Append(t.Context(), o.session, ordinary); err != nil {
				t.Fatalf("the store's own append under another holder's summary lock: %v", err)
			}
			o.ran(workers.OpTranscriptAppend, next)
			got := opsRows(t, o.st, `SELECT content FROM messages WHERE session_id = ? ORDER BY id`, o.session)
			if !slices.Equal(got, []string{"before closure", "ordinary", "new output"}) {
				t.Fatalf("the appends under another holder's summary lock left %q", got)
			}
		}
		if err := o.st.LetGo(); err != nil {
			t.Fatal(err)
		}
		again, err := o.st.receipt(t.Context(), o.at(1), workers.OpTranscriptAppend, json.RawMessage(first), o.st.sessionOps())
		if err != nil || string(again) != receipt {
			t.Fatalf("closed %v: the resend of the first append after the reopen answered %s, %v, want %s", closed, again, err, receipt)
		}
	}
}

// usageRead returns the counters, the estimate in cents and the route of the session row, and the attribution rows of the session
func usageRead(t *testing.T, st *store, id string) (string, []string) {
	t.Helper()
	session := fencedText(t, st, `SELECT input_tokens || ' ' || output_tokens || ' ' || api_call_count || ' ' ||
		CAST(ROUND(COALESCE(estimated_cost_usd, 0) * 100) AS INTEGER) || ' ' || COALESCE(model, '-') || ' ' || COALESCE(billing_provider, '-')
		FROM sessions WHERE id = ?`, id)
	rows := opsRows(t, st, `SELECT model || ' ' || billing_provider || ' ' || billing_mode || ' ' || task || ' ' || api_call_count || ' ' ||
		input_tokens FROM session_model_usage WHERE session_id = ? ORDER BY model, task`, id)
	return session, rows
}

// A usage report lands on the session counters and its attribution row once: the resend replays it and another payload at its place
// conflicts. The first accounted report takes the session's model and provider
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
		t.Errorf("the usage reads %s and %q", session, rows)
	}
	if _, err := o.again(workers.OpMainUsage, `{"input_tokens": 999}`); !errors.Is(err, fault.Refuse(fault.ReasonAdmissionConflict, "", "")) {
		t.Errorf("another report at the place answered %v", err)
	}
}

// A usage report refuses each value out of its bounds and a key it does not take, and drops a surface label that is not text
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
		t.Fatalf("the refusals moved the sequence to %d", n)
	}
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "source": {"not": "a label"}}`)
}

// The surface label of a usage report fills an unset source of the session and of the compression ancestors it continues, and a later
// label replaces nothing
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
		t.Errorf("the parent and the session hold the sources %q", got)
	}
}

// A usage report of a turn that ran on a route of its own names its task: its counts land on the session, the session keeps the model the
// user picked, and the attribution row of the task keeps the route of the turn (upstream test_runtime_worker_usage.py
// test_worker_voice_turn_usage_counts_but_never_rewrites_the_session_route)
func TestSessionOpsUsageOfATaskCountsWithoutTheSessionRoute(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	fencedExec(t, o.st, `UPDATE sessions SET model = 'main-model' WHERE id = ?`, o.session)
	o.ran(workers.OpMainUsage, `{"input_tokens": 10, "api_call_count": 1, "model": "voice-model", "billing_provider": "voicep",
		"task": "voice_chat"}`)
	session, rows := usageRead(t, o.st, o.session)
	if session != "10 0 1 0 main-model voicep" || !slices.Equal(rows, []string{"voice-model voicep  voice_chat 1 10"}) {
		t.Errorf("the usage reads %s and %q", session, rows)
	}
}

// An absolute report sets the counters and records no attribution row
func TestSessionOpsUsageAbsoluteSetsTheCountersWithoutAttribution(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	o.ran(workers.OpMainUsage, `{"input_tokens": 10, "api_call_count": 2, "model": "m", "billing_provider": "p"}`)
	o.ran(workers.OpMainUsage, `{"input_tokens": 4, "api_call_count": 1, "absolute": true}`)
	session, rows := usageRead(t, o.st, o.session)
	if session != "4 0 1 0 m p" || !slices.Equal(rows, []string{"m p   2 10"}) {
		t.Errorf("the usage reads %s and %q", session, rows)
	}
}

// A helper report lands on the attribution row of its task alone, one call when it names none, and refuses an empty task and the keys of
// the main loop
func TestSessionOpsAuxiliaryUsageKeepsOffTheSessionCounters(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	baseline, _ := usageRead(t, o.st, o.session)
	o.ran(workers.OpAuxUsage, `{"task": "vision", "input_tokens": 50, "api_call_count": 3, "model": "model-aux"}`)
	o.ran(workers.OpAuxUsage, `{"task": "title", "input_tokens": 5}`)
	session, rows := usageRead(t, o.st, o.session)
	if session != baseline || !slices.Equal(rows, []string{"model-aux   vision 3 50", "unknown   title 1 5"}) {
		t.Errorf("the usage reads %s and %q, the session before %s", session, rows, baseline)
	}
	o.refuses(fault.ReasonInvalidParams, workers.OpAuxUsage, `{"task": "", "input_tokens": 1}`)
	for _, key := range []string{"actual_cost_usd", "cost_status", "cost_source", "billing_mode", "pricing_version", "absolute", "source"} {
		o.refuses(fault.ReasonInvalidParams, workers.OpAuxUsage, `{"task": "vision", "input_tokens": 1, "`+key+`": null}`)
	}
}

// A prompt cache clock that is a JSON object gets the context generation of the session, a clock that is not is kept as sent, and a
// report without a clock keeps the stored one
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
		t.Errorf("the clock reads %s, want %s", got, stamped)
	}
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "prompt_cache_clock": null}`)
	o.ran(workers.OpMainUsage, `{"input_tokens": 1}`)
	if got := clock(); got != stamped {
		t.Errorf("a report without a clock left %s", got)
	}
	for _, sent := range []string{"not json", "[1, 2]"} {
		o.ran(workers.OpMainUsage, `{"input_tokens": 1, "prompt_cache_clock": "`+sent+`"}`)
		if got := clock(); got != sent {
			t.Errorf("the clock %s reads %s", sent, got)
		}
	}
	// A clock of empty text is stored as sent, so the clock the session held before is gone, as upstream's stamp stores it
	o.ran(workers.OpMainUsage, `{"input_tokens": 1, "prompt_cache_clock": ""}`)
	if got := fencedText(t, o.st, `SELECT COALESCE(prompt_cache_clock, '-') FROM sessions WHERE id = ?`, o.session); got != "" {
		t.Errorf("the empty clock left %q", got)
	}
}

// The turn lease operations share the lease of the coordination facet: an acquire takes a free, expired or dead holder's lease and keeps
// a live one of another holder, a renew moves only the holder's own lease, and the payload takes exactly a holder and a lease time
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
		t.Errorf("a free lease answered %s", got)
	}
	if other() {
		t.Error("another holder took the worker's live lease")
	}
	if got := turn(workers.OpTurnAcquire, "turn-holder", "300.0"); got != "true" {
		t.Errorf("the holder's live lease answered %s", got)
	}
	if got := turn(workers.OpTurnRenew, "turn-holder", "60"); got != "true" {
		t.Errorf("the holder's renewal answered %s", got)
	}
	if got := turn(workers.OpTurnRenew, "other", "60"); got != "false" {
		t.Errorf("another holder's renewal answered %s", got)
	}
	fencedExec(t, o.st, `UPDATE session_turn_leases SET expires_at = 1`)
	if got := turn(workers.OpTurnAcquire, "worker-turn", "300"); got != "true" {
		t.Errorf("an expired lease answered %s", got)
	}
	if err := c.ReleaseTurnLease(ctx, o.session, "worker-turn"); err != nil {
		t.Fatal(err)
	}
	if won, err := c.TryTurnLease(ctx, o.session, authority.LeaseHolder(endedKey(t, dir), "turn"), time.Minute, 0); err != nil || !won {
		t.Fatalf("TryTurnLease of an ended process = %v, %v", won, err)
	}
	if got := turn(workers.OpTurnAcquire, "worker-turn", "300"); got != "true" {
		t.Errorf("the lease of an ended process answered %s", got)
	}
	if other() {
		t.Error("another holder took the lease the worker took over")
	}
	for _, bad := range []string{`{"holder": "", "ttl_seconds": 300}`, `{"holder": "` + strings.Repeat("h", authority.IdentityMax+1) + `", "ttl_seconds": 300}`,
		`{"holder": "h", "ttl_seconds": 0.05}`, `{"holder": "h", "ttl_seconds": 3601}`, `{"holder": "h", "ttl_seconds": true}`,
		`{"holder": "h", "ttl_seconds": "300"}`, `{"holder": "h"}`} {
		o.refuses(fault.ReasonInvalidParams, workers.OpTurnAcquire, bad)
	}
}

// The finish of the session family ends the execution
func TestSessionOpsFinishEndsTheExecution(t *testing.T) {
	t.Parallel()
	o := newOpsRig(t, t.TempDir())
	if got := o.ran(workers.OpFinish, `{}`); got != `{"status":"terminal"}` {
		t.Errorf("the finish answered %s", got)
	}
	if got := o.status(streamExecution); got != string(workers.StatusTerminal) {
		t.Errorf("the execution is %s", got)
	}
}
