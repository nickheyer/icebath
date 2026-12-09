package authority

import (
	"errors"
	"math"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// TestSubagentValues pins the values that the subagent records share with their store and their callers.
func TestSubagentValues(t *testing.T) {
	if AutoResumeMax != 2 {
		t.Errorf("AutoResumeMax = %d, want 2", AutoResumeMax)
	}
	if ExpiredRetention != 7*24*time.Hour || ExpiredRetention.Seconds() != 604800 {
		t.Errorf("ExpiredRetention = %v, want seven days", ExpiredRetention)
	}
	for _, c := range []struct{ got, want string }{
		{AutoResumeCancelled, "Not continued: its parent cancelled the automatic resume"},
		{StopShutdown, "shutdown"},
		{ParentGone, "its parent session no longer exists"},
		{ParentStopped, "its parent stopped it"},
		{AutoPromisedKey, "auto_promised"},
		{AutoGaveUpKey, "auto_gave_up"},
		{AutoOffKey, "auto_off"},
		{AutoNoteKey, "auto_note"},
		{AutoAttemptsKey, "auto_attempts"},
		{AutoLastAtKey, "auto_last_at"},
		{AutoClaimKey, "auto_claim"},
		{AutoCancelKey, "auto_cancel"},
		{UnitKey, "unit_id"},
		{DelegationKey, "delegation_id"},
		{CwdKey, "cwd"},
		{BaselinesKey, "repo_baselines"},
		{string(GiveUpNotOwed), "not_owed"},
		{string(GiveUpNoRoute), "no_route"},
		{string(GiveUpRouteMoved), "route_moved"},
		{string(GiveUpRecorded), "recorded"},
		{string(Dismissed), "dismissed"},
		{string(DismissRecorded), "recorded"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}

// TestSubagentStates pins the state vocabulary in the order the schema check lists it, and the groups of states the verbs act on.
func TestSubagentStates(t *testing.T) {
	want := []SubagentState{"running", "claimed", "resumable", "completed", "stopped", "superseded", "expired"}
	if got := SubagentStates(); !slices.Equal(got, want) {
		t.Errorf("SubagentStates = %v, want %v", got, want)
	}
	for _, state := range want {
		if !state.Valid() || state.Check("state") != nil {
			t.Errorf("%s is not a valid state", state)
		}
	}
	for _, state := range []SubagentState{"", "RUNNING", "paused", "running "} {
		err := state.Check("state")
		if state.Valid() || !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "state", "")) {
			t.Errorf("%q: Valid = %v, Check = %v, want an invalid_params refusal for state", state, state.Valid(), err)
		}
	}
	// Each entry is Inflight, Finished and Cancels
	groups := map[SubagentState][3]bool{
		SubagentRunning:    {true, false, false},
		SubagentClaimed:    {true, false, false},
		SubagentResumable:  {false, true, false},
		SubagentCompleted:  {false, true, false},
		SubagentStopped:    {false, true, true},
		SubagentSuperseded: {false, true, true},
		SubagentExpired:    {false, false, false},
	}
	for state, group := range groups {
		if got := [3]bool{state.Inflight(), state.Finished(), state.Cancels()}; got != group {
			t.Errorf("%s: Inflight, Finished, Cancels = %v, want %v", state, got, group)
		}
	}
}

// TestParentSupersededNote checks the wording for a parent that moved on: a tip that does not exist, an open tip, and a tip that ended.
func TestParentSupersededNote(t *testing.T) {
	cases := []struct {
		reason string
		exists bool
		want   string
	}{
		{"", false, "its parent session no longer exists"},
		{"deleted", false, "its parent session no longer exists"},
		{"", true, ""},
		{"deleted", true, "its parent session ended (deleted)"},
		{"new_session", true, "its parent session ended (new_session)"},
		{"session_reset", true, "its parent session ended (session_reset)"},
		{"compression", true, "its parent session ended (compression)"},
	}
	for _, c := range cases {
		if got := ParentSupersededNote(c.reason, c.exists); got != c.want {
			t.Errorf("ParentSupersededNote(%q, %v) = %q, want %q", c.reason, c.exists, got, c.want)
		}
	}
}

// TestAutoResumeCancel checks the refusal texts that an automatic start answers with.
func TestAutoResumeCancel(t *testing.T) {
	cases := []struct{ got, want string }{
		{AutoResumeCancel(ParentSupersededNote("deleted", true)),
			"Not continued: its parent cancelled the automatic resume: its parent session ended (deleted)"},
		{AutoResumeCancel(RecordMoved(SubagentClaimed)),
			"Not continued: its parent cancelled the automatic resume: the record moved (claimed)"},
		{AutoResumeCancel(RecordMoved("")), "Not continued: its parent cancelled the automatic resume: the record moved (gone)"},
		{AutoResumeCancel("dismissed by its parent"), "Not continued: its parent cancelled the automatic resume: dismissed by its parent"},
		{AutoResumeCancel(ParentStopped), "Not continued: its parent cancelled the automatic resume: its parent stopped it"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}

// TestSubagentOwed checks the debt rule: a promise with no recorded give-up is owed, and the promise reads with Python truth while
// the give-up counts as recorded unless it is unset or null.
func TestSubagentOwed(t *testing.T) {
	cases := []struct {
		name string
		doc  *jsonx.Object
		want bool
	}{
		{"promised", jsonx.NewObject(AutoPromisedKey, true), true},
		{"given up", jsonx.NewObject(AutoPromisedKey, true, AutoGaveUpKey, "x"), false},
		{"given up with an empty reason", jsonx.NewObject(AutoPromisedKey, true, AutoGaveUpKey, ""), false},
		{"give-up null", jsonx.NewObject(AutoPromisedKey, true, AutoGaveUpKey, nil), true},
		{"plain", jsonx.NewObject("goal", "g"), false},
		{"promise false", jsonx.NewObject(AutoPromisedKey, false), false},
		{"promise one", jsonx.NewObject(AutoPromisedKey, int64(1)), true},
		{"promise zero", jsonx.NewObject(AutoPromisedKey, 0.0), false},
		{"promise text", jsonx.NewObject(AutoPromisedKey, "yes"), true},
		{"promise empty text", jsonx.NewObject(AutoPromisedKey, ""), false},
		{"promise empty list", jsonx.NewObject(AutoPromisedKey, []any{}), false},
		{"promise null", jsonx.NewObject(AutoPromisedKey, nil), false},
		{"no document", nil, false},
	}
	for _, c := range cases {
		if got := (&Subagent{State: SubagentResumable, Document: c.doc}).Owed(); got != c.want {
			t.Errorf("%s: Owed = %v, want %v", c.name, got, c.want)
		}
	}
	if (*Subagent)(nil).Owed() {
		t.Error("a nil record is owed")
	}
}

// TestSubagentAttempts checks how the attempt count reads: Python's int() over a value that reads as true, zero otherwise, the int
// range kept, and an invalid_params refusal for a count int() refuses.
func TestSubagentAttempts(t *testing.T) {
	huge := new(big.Int).Lsh(big.NewInt(1), 70)
	cases := []struct {
		name  string
		value any
		set   bool
		want  int
	}{
		{"unset", nil, false, 0},
		{"null", nil, true, 0},
		{"zero", int64(0), true, 0},
		{"one", int64(1), true, 1},
		{"float cut toward zero", 2.9, true, 2},
		{"true", true, true, 1},
		{"false", false, true, 0},
		{"text", "2", true, 2},
		{"empty text", "", true, 0},
		{"below zero", int64(-3), true, -3},
		{"past the int range", huge, true, math.MaxInt},
		{"below the int range", new(big.Int).Neg(huge), true, math.MinInt},
	}
	for _, c := range cases {
		doc := jsonx.NewObject("goal", "g")
		if c.set {
			doc.Set(AutoAttemptsKey, c.value)
		}
		got, err := (&Subagent{Document: doc}).Attempts()
		if err != nil || got != c.want {
			t.Errorf("%s: Attempts = %d, %v, want %d", c.name, got, err, c.want)
		}
	}
	for _, value := range []any{"two", math.NaN(), math.Inf(1), []any{int64(1)}, jsonx.NewObject("n", int64(1))} {
		got, err := (&Subagent{Document: jsonx.NewObject(AutoAttemptsKey, value)}).Attempts()
		if got != 0 || !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, AutoAttemptsKey, "")) {
			t.Errorf("Attempts over %v = %d, %v, want an invalid_params refusal for %s", value, got, err, AutoAttemptsKey)
		}
	}
	if got, err := (*Subagent)(nil).Attempts(); got != 0 || err != nil {
		t.Errorf("Attempts of a nil record = %d, %v, want 0", got, err)
	}
}

// TestSubagentClaimAndNote checks the automatic claim and the note as the store and the scheduler read them.
func TestSubagentClaimAndNote(t *testing.T) {
	claimed := &Subagent{State: SubagentClaimed, Document: jsonx.NewObject(AutoClaimKey, "p-1", AutoNoteKey, "later")}
	if claimed.Claim() != "p-1" || claimed.Note() != "later" || !claimed.UnstartedAutoClaim() {
		t.Errorf("an automatic claim reads Claim %q, Note %q, UnstartedAutoClaim %v", claimed.Claim(), claimed.Note(),
			claimed.UnstartedAutoClaim())
	}
	manual := &Subagent{State: SubagentClaimed, Document: jsonx.NewObject("goal", "g")}
	if manual.Claim() != "" || manual.Note() != "" || manual.UnstartedAutoClaim() {
		t.Error("the own continue of the parent reads as an automatic claim")
	}
	if (&Subagent{State: SubagentResumable, Document: jsonx.NewObject(AutoClaimKey, "p-1")}).UnstartedAutoClaim() {
		t.Error("a resumable record with auto_claim reads as an unstarted automatic claim")
	}
	blank := &Subagent{State: SubagentClaimed, Document: jsonx.NewObject(AutoClaimKey, "", AutoNoteKey, "")}
	if blank.UnstartedAutoClaim() || blank.Claim() != "" || blank.Note() != "" {
		t.Error("an empty auto_claim or auto_note reads as set")
	}
	numbered := &Subagent{Document: jsonx.NewObject(AutoNoteKey, int64(5), AutoClaimKey, 2.5)}
	if numbered.Note() != "5" || numbered.Claim() != "2.5" {
		t.Errorf("a note and a claim that are numbers read as %q and %q, want 5 and 2.5", numbered.Note(), numbered.Claim())
	}
	var none *Subagent
	if none.Claim() != "" || none.Note() != "" || none.UnstartedAutoClaim() {
		t.Error("a nil record reads as claimed or noted")
	}
}

// TestSubagentUnit checks the unit a record reports through: unit_id, else delegation_id when unit_id is unset or null.
func TestSubagentUnit(t *testing.T) {
	cases := []struct {
		name string
		doc  *jsonx.Object
		want string
	}{
		{"unit", jsonx.NewObject(UnitKey, "u-1"), "u-1"},
		{"delegation", jsonx.NewObject(DelegationKey, "u-1"), "u-1"},
		{"unit before delegation", jsonx.NewObject(UnitKey, "u-2", DelegationKey, "u-1"), "u-2"},
		{"null unit", jsonx.NewObject(UnitKey, nil, DelegationKey, "u-1"), "u-1"},
		{"unit that is not text", jsonx.NewObject(UnitKey, int64(5), DelegationKey, "u-1"), ""},
		{"neither", jsonx.NewObject("goal", "g"), ""},
		{"no document", nil, ""},
	}
	for _, c := range cases {
		if got := (&Subagent{Document: c.doc}).Unit(); got != c.want {
			t.Errorf("%s: Unit = %q, want %q", c.name, got, c.want)
		}
	}
	if (*Subagent)(nil).Unit() != "" {
		t.Error("a nil record names a unit")
	}
}

// TestSubagentExpired checks that a record expires at its expiry and stays live without one.
func TestSubagentExpired(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"never", time.Time{}, false},
		{"before now", now.Add(-time.Second), true},
		{"at now", now, true},
		{"after now", now.Add(time.Second), false},
	}
	for _, c := range cases {
		if got := (&Subagent{Expires: c.expires}).Expired(now); got != c.want {
			t.Errorf("%s: Expired = %v, want %v", c.name, got, c.want)
		}
	}
	if (*Subagent)(nil).Expired(now) {
		t.Error("a nil record expired")
	}
}

// TestSubagentEqual checks the compare-and-swap rule: every column, and the documents compared the way Python compares decoded JSON.
func TestSubagentEqual(t *testing.T) {
	at := time.Unix(1_700_000_000, 500)
	base := func() *Subagent {
		return &Subagent{ID: "sa-1", Profile: "default", State: SubagentResumable, Pinned: true, Owner: "key-1",
			Document: jsonx.NewObject("goal", "g", "count", int64(1)), Created: at, Updated: at.Add(time.Second),
			Expires: at.Add(time.Hour)}
	}
	if !base().Equal(base()) {
		t.Fatal("a record does not equal its copy")
	}
	reordered := base()
	reordered.Document = jsonx.NewObject("count", 1.0, "goal", "g")
	if !base().Equal(reordered) {
		t.Error("another key order, or 1.0 for 1, makes the documents differ")
	}
	located := base()
	located.Updated = located.Updated.In(time.FixedZone("east", 3600))
	if !base().Equal(located) {
		t.Error("the same instant in another zone makes the records differ")
	}
	changes := map[string]func(*Subagent){
		"id":           func(s *Subagent) { s.ID = "sa-2" },
		"profile":      func(s *Subagent) { s.Profile = "work" },
		"state":        func(s *Subagent) { s.State = SubagentStopped },
		"pin":          func(s *Subagent) { s.Pinned = false },
		"stop cause":   func(s *Subagent) { s.StopCause = StopShutdown },
		"owner":        func(s *Subagent) { s.Owner = "key-2" },
		"value":        func(s *Subagent) { s.Document.Set("goal", "h") },
		"key":          func(s *Subagent) { s.Document.Set(CwdKey, "/a") },
		"created time": func(s *Subagent) { s.Created = s.Created.Add(time.Nanosecond) },
		"updated time": func(s *Subagent) { s.Updated = s.Updated.Add(time.Millisecond) },
		"expiry":       func(s *Subagent) { s.Expires = time.Time{} },
	}
	for name, change := range changes {
		other := base()
		change(other)
		if base().Equal(other) || other.Equal(base()) {
			t.Errorf("a record with another %s equals the original", name)
		}
	}
	var none *Subagent
	if !none.Equal(nil) || none.Equal(base()) || base().Equal(nil) {
		t.Error("a nil record does not stand for no row")
	}
	empty, bare := base(), base()
	empty.Document, bare.Document = jsonx.NewObject(), nil
	if !empty.Equal(bare) || !bare.Equal(empty) {
		t.Error("a nil document differs from an empty one")
	}
}

// TestSubagentWriteRecord checks that a write keeps the run record without the columns and the claim marks, in its key order, and
// leaves the document of the caller alone.
func TestSubagentWriteRecord(t *testing.T) {
	doc := jsonx.NewObject("goal", "g", "state", "running", CwdKey, "/a", AutoClaimKey, "p", AutoCancelKey,
		jsonx.NewObject("state", "stopped"), "stop_cause", "x", "stop_cause_extra", int64(1))
	record := SubagentWrite{State: SubagentRunning, Pinned: true, Document: doc}.Record()
	if keys := record.Keys(); !slices.Equal(keys, []string{"goal", CwdKey, "stop_cause_extra"}) {
		t.Errorf("Record keys = %v, want goal, cwd, stop_cause_extra", keys)
	}
	if doc.Len() != 7 || doc.Value(AutoClaimKey) != "p" {
		t.Errorf("Record changed the document of the caller to %v", doc.Keys())
	}
	if empty := (SubagentWrite{}).Record(); empty == nil || empty.Len() != 0 {
		t.Errorf("Record of a write without a document = %v, want an empty object", empty)
	}
}

// TestSubagentLimits checks the cap and the deletion horizon that the limits apply, with values below zero read as zero.
func TestSubagentLimits(t *testing.T) {
	limits := SubagentLimits{TTL: 48 * time.Hour, Max: 32}
	if limits.Cap() != 32 || limits.Horizon() != 7*24*time.Hour+48*time.Hour {
		t.Errorf("Cap, Horizon = %d, %v, want 32 and nine days", limits.Cap(), limits.Horizon())
	}
	below := SubagentLimits{TTL: -time.Hour, Max: -1}
	if below.Cap() != 0 || below.Horizon() != ExpiredRetention {
		t.Errorf("Cap, Horizon = %d, %v below zero, want 0 and seven days", below.Cap(), below.Horizon())
	}
	if (SubagentLimits{}).Horizon().Seconds() != 604800 {
		t.Errorf("Horizon without a TTL = %v, want seven days", (SubagentLimits{}).Horizon())
	}
}

// TestAutoRefusalCheck checks the three kinds of refused continue and the refusal for any other kind.
func TestAutoRefusalCheck(t *testing.T) {
	if AutoRefusalCancelled != "cancelled" || AutoRefusalTransient != "transient" || AutoRefusalPermanent != "permanent" {
		t.Errorf("the refusal kinds are %q, %q and %q", AutoRefusalCancelled, AutoRefusalTransient, AutoRefusalPermanent)
	}
	for _, kind := range []AutoRefusal{AutoRefusalCancelled, AutoRefusalTransient, AutoRefusalPermanent} {
		if err := kind.Check("kind"); err != nil {
			t.Errorf("%s: Check = %v, want nil", kind, err)
		}
	}
	for _, kind := range []AutoRefusal{"", "Transient", "later"} {
		if err := kind.Check("kind"); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "kind", "")) {
			t.Errorf("%q: Check = %v, want an invalid_params refusal for kind", kind, err)
		}
	}
}

// TestGaveUpCompletion checks the id and the task of the failed completion row that a give-up inserts.
func TestGaveUpCompletion(t *testing.T) {
	event := jsonx.NewObject("type", "async_delegation", DelegationKey, "u-1:auto:sa-1", "session_key", "sk", "goal", "g",
		"model", "model-a", "status", "failed")
	completion := &GaveUpCompletion{Unit: "u-1", Event: event, Result: jsonx.NewObject("status", "failed"), Owner: "key-1"}
	if completion.ID() != "u-1:auto:sa-1" {
		t.Errorf("ID = %q, want u-1:auto:sa-1", completion.ID())
	}
	task := completion.Task()
	if keys := task.Keys(); !slices.Equal(keys, []string{"goal", "goals", "context", "toolsets", "role", "model", "is_batch"}) {
		t.Errorf("Task keys = %v", keys)
	}
	want := jsonx.NewObject("goal", "g", "goals", nil, "context", nil, "toolsets", nil, "role", nil, "model", "model-a", "is_batch", nil)
	if !jsonx.Equal(task, want) {
		t.Errorf("Task = %v, want %v", task, want)
	}
	var none *GaveUpCompletion
	if none.ID() != "" || (&GaveUpCompletion{}).ID() != "" {
		t.Error("a completion without an event has an id")
	}
	if empty := none.Task(); empty.Len() != 7 || empty.Value("goal") != nil {
		t.Errorf("Task of a nil completion = %v, want every task key null", empty)
	}
}
