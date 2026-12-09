package fault

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestAncestry checks that each error matches its own kind and every kind above it, and no kind on another branch.
func TestAncestry(t *testing.T) {
	driver := errors.New("database is locked")
	cases := []struct {
		name  string
		err   error
		is    []*Kind
		isNot []*Kind
	}{
		{"row missing", &RowMissing{Session: "s"}, []*Kind{ErrRowMissing, ErrNotFound, ErrPersistence}, []*Kind{ErrConflict, ErrRefusal}},
		{"not found", &NotFound{Entity: "session", ID: "s"}, []*Kind{ErrNotFound, ErrPersistence}, []*Kind{ErrRowMissing, ErrConflict}},
		{"conflict", &Conflict{Entity: "session", ID: "s"}, []*Kind{ErrConflict, ErrPersistence}, []*Kind{ErrCompressionBusy, ErrRefusal}},
		{"compression closed", &CompressionClosed{Session: "s", Tip: "t"}, []*Kind{ErrCompressionClosed, ErrConflict, ErrPersistence},
			[]*Kind{ErrCompressionBusy, ErrTransient}},
		{"compression busy", CompressionBusy("s", ""), []*Kind{ErrCompressionBusy, ErrConflict, ErrPersistence},
			[]*Kind{ErrCompressionInProgress, ErrTurnLeaseLost}},
		{"compression in progress", CompressionInProgress("s"), []*Kind{ErrCompressionInProgress, ErrCompressionBusy, ErrConflict,
			ErrPersistence}, []*Kind{ErrTurnLeaseLost, ErrTransient}},
		{"turn lease lost", TurnLeaseLost("s", ""), []*Kind{ErrTurnLeaseLost, ErrConflict}, []*Kind{ErrCompressionBusy, ErrRefusal}},
		{"write guarded", WriteGuarded("s"), []*Kind{ErrWriteGuarded, ErrConflict}, []*Kind{ErrTurnLeaseLost}},
		{"rewind refused", &RewindRefused{Session: "s", Reason: RewindTargetChanged}, []*Kind{ErrRewindRefused, ErrConflict},
			[]*Kind{ErrHeldRowRewritten}},
		{"held row rewritten", HeldRowRewritten("s"), []*Kind{ErrHeldRowRewritten, ErrConflict}, []*Kind{ErrPruneRowUnresolved}},
		{"prune row unresolved", PruneRowUnresolved("s"), []*Kind{ErrPruneRowUnresolved, ErrConflict}, []*Kind{ErrPruneRowStale}},
		{"prune row stale", PruneRowStale("s"), []*Kind{ErrPruneRowStale, ErrPruneRowUnresolved, ErrConflict},
			[]*Kind{ErrHeldRowRewritten}},
		{"cooldown restore refused", CooldownRestoreRefused("s", ""), []*Kind{ErrCooldownRestoreRefused, ErrConflict},
			[]*Kind{ErrCompressionBusy}},
		{"publish refused", CompressionPublishRefused("s", ""), []*Kind{ErrCompressionPublishRefused, ErrConflict},
			[]*Kind{ErrCompressionBusy}},
		{"ledgered", Ledgered("s"), []*Kind{ErrLedgered, ErrConflict}, []*Kind{ErrWriteGuarded}},
		{"transient", &StoreError{Kind: ErrTransient}, []*Kind{ErrTransient, ErrPersistence}, []*Kind{ErrContention, ErrPermanent}},
		{"contention", Contention("", driver), []*Kind{ErrContention, ErrTransient, ErrPersistence},
			[]*Kind{ErrDiskFull, ErrPermanent, ErrRefusal}},
		{"disk full", &StoreError{Kind: ErrDiskFull}, []*Kind{ErrDiskFull, ErrTransient}, []*Kind{ErrContention}},
		{"permanent", &StoreError{}, []*Kind{ErrPermanent, ErrPersistence}, []*Kind{ErrCorrupt, ErrTransient}},
		{"quarantined", &StoreError{Kind: ErrQuarantined}, []*Kind{ErrQuarantined, ErrCorrupt, ErrPermanent},
			[]*Kind{ErrMalformedSchema, ErrIndexCorrupt, ErrReplaced}},
		{"malformed schema", &StoreError{Kind: ErrMalformedSchema}, []*Kind{ErrMalformedSchema, ErrCorrupt}, []*Kind{ErrQuarantined}},
		{"index corrupt", &StoreError{Kind: ErrIndexCorrupt}, []*Kind{ErrIndexCorrupt, ErrCorrupt, ErrPermanent}, []*Kind{ErrQuarantined}},
		{"drift", &Drift{Text: "missing column"}, []*Kind{ErrDrift, ErrPermanent, ErrPersistence}, []*Kind{ErrCorrupt}},
		{"unavailable", &StoreError{Kind: ErrUnavailable}, []*Kind{ErrUnavailable, ErrPersistence}, []*Kind{ErrTransient, ErrPermanent}},
		{"replaced", &StoreError{Kind: ErrReplaced}, []*Kind{ErrReplaced, ErrPersistence}, []*Kind{ErrDeletedWAL, ErrCorrupt}},
		{"deleted wal", &StoreError{Kind: ErrDeletedWAL}, []*Kind{ErrDeletedWAL, ErrReplaced, ErrPersistence}, []*Kind{ErrCorrupt}},
		{"export too large", &ExportTooLarge{Session: "s", Count: 250, Limit: 100}, []*Kind{ErrExportTooLarge, ErrPersistence},
			[]*Kind{ErrRefusal}},
		{"unsupported", &Unsupported{Capability: "full_text"}, []*Kind{ErrUnsupported, ErrPersistence}, []*Kind{ErrRefusal}},
		{"refusal", Refuse(ReasonQueueFull, "", ""), []*Kind{ErrRefusal, ErrPersistence}, []*Kind{ErrStale, ErrUnknownExecution}},
		{"plain fence refusal", Refuse(ReasonStaleEpoch, "", ""), []*Kind{ErrStaleEpoch, ErrStale, ErrRefusal},
			[]*Kind{ErrStaleGeneration}},
		{"stale generation", &Stale{Kind: StaleGeneration, Entity: "admission", ID: "a1"}, []*Kind{ErrStaleGeneration, ErrStale,
			ErrRefusal, ErrPersistence}, []*Kind{ErrStaleEpoch, ErrRevisionConflict}},
		{"revision conflict", &Stale{Kind: RevisionConflict, Entity: "session", ID: "s"}, []*Kind{ErrRevisionConflict, ErrStale},
			[]*Kind{ErrStaleGeneration, ErrConflict}},
		{"unknown execution", &UnknownExecution{Entity: "session", ID: "s"}, []*Kind{ErrUnknownExecution, ErrRefusal},
			[]*Kind{ErrStale, ErrProofRejected}},
		{"proof rejected", &ProofRejected{Entity: "worker_execution", ID: "w"}, []*Kind{ErrProofRejected, ErrRefusal},
			[]*Kind{ErrUnknownExecution}},
		{"handoff unsettled", &HandoffUnsettled{Reason: ReasonUnknownExecution}, []*Kind{ErrHandoffUnsettled, ErrRefusal},
			[]*Kind{ErrUnknownExecution, ErrRetired}},
		{"retired", &Retired{Session: "s"}, []*Kind{ErrRetired, ErrRefusal}, []*Kind{ErrNotFound, ErrHandoffUnsettled}},
		{"wrapped", fmt.Errorf("saving: %w", Contention("", driver)), []*Kind{ErrContention, ErrTransient}, []*Kind{ErrPermanent}},
		{"kind", ErrContention, []*Kind{ErrContention, ErrTransient, ErrPersistence}, []*Kind{ErrDiskFull}},
		{"kind with text", ErrHeldRowRewritten.With("The session changed while it was being summarized."),
			[]*Kind{ErrHeldRowRewritten, ErrConflict, ErrPersistence}, []*Kind{ErrTransient}},
		{"lost turn with text", ErrTurnLeaseLost.With("This session is not running here, so nothing was saved to it."),
			[]*Kind{ErrTurnLeaseLost, ErrConflict, ErrPersistence}, []*Kind{ErrCompressionBusy, ErrRefusal}},
		{"unavailable with text", ErrUnavailable.With("This terminal could not record itself in the settings folder."),
			[]*Kind{ErrUnavailable, ErrPersistence}, []*Kind{ErrTransient, ErrPermanent, ErrRefusal}},
	}
	for _, c := range cases {
		for _, kind := range c.is {
			if !errors.Is(c.err, kind) {
				t.Errorf("%s does not match %q", c.name, kind)
			}
		}
		for _, kind := range c.isNot {
			if errors.Is(c.err, kind) {
				t.Errorf("%s matches %q", c.name, kind)
			}
		}
	}
}

// TestCauses checks the cause every class declares and the first declared cause CauseOf finds in a chain.
func TestCauses(t *testing.T) {
	causes := Causes()
	want := []Cause{"locked", "compression", "compression_closed", "turn_lease", "corrupt", "fts_index", "replaced", "deleted_wal",
		"disk", "session_row_missing", "unknown"}
	if !slices.Equal(causes, want) {
		t.Fatalf("causes are %v, want %v", causes, want)
	}
	cases := []struct {
		err   error
		cause Cause
	}{
		{&RowMissing{Session: "s"}, CauseRowMissing},
		{&CompressionClosed{Session: "s", Tip: "t"}, CauseCompressionClosed},
		{CompressionBusy("s", ""), CauseCompression},
		{CompressionInProgress("s"), CauseCompression},
		{TurnLeaseLost("s", ""), CauseTurnLease},
		{WriteGuarded("s"), CauseUnknown},
		{HeldRowRewritten("s"), CauseUnknown},
		{PruneRowStale("s"), CauseUnknown},
		{&StoreError{Kind: ErrTransient}, CauseDisk},
		{Contention("", nil), CauseLocked},
		{&StoreError{Kind: ErrDiskFull}, CauseDisk},
		{&StoreError{Kind: ErrQuarantined}, CauseCorrupt},
		{&StoreError{Kind: ErrMalformedSchema}, CauseCorrupt},
		{&StoreError{Kind: ErrIndexCorrupt}, CauseIndex},
		{&Drift{Text: "missing column"}, CauseUnknown},
		{&StoreError{Kind: ErrReplaced}, CauseReplaced},
		{&StoreError{Kind: ErrDeletedWAL}, CauseDeletedWAL},
		{Refuse(ReasonQueueFull, "", ""), CauseUnknown},
		{nil, CauseUnknown},
		{errors.New("disk I/O error"), CauseUnknown},
		{&StoreError{Err: Contention("", nil)}, CauseLocked},
		{fmt.Errorf("flush: %w", &RowMissing{Session: "s"}), CauseRowMissing},
		{errors.Join(errors.New("first"), TurnLeaseLost("s", "")), CauseTurnLease},
		{ErrIndexCorrupt.With("The index is damaged."), CauseIndex},
	}
	for _, c := range cases {
		got := CauseOf(c.err)
		if got != c.cause {
			t.Errorf("cause of %v is %q, want %q", c.err, got, c.cause)
		}
		if !slices.Contains(causes, got) {
			t.Errorf("cause %q of %v is not a known cause", got, c.err)
		}
	}
}

// TestSentences checks that every error reads as a full sentence and that the store's own text replaces the usual one.
func TestSentences(t *testing.T) {
	if got := TurnLeaseLost("s", "custom text").Error(); got != "custom text" {
		t.Errorf("a turn lease conflict with its own text says %q", got)
	}
	if got := (&RewindRefused{Session: "s", Reason: RewindHistoryChanged, Text: "custom text"}).Error(); got != "custom text" {
		t.Errorf("a rewind refusal with its own text says %q", got)
	}
	records := []error{CompressionBusy("s1", ""), CompressionInProgress("s1"), TurnLeaseLost("s1", ""), WriteGuarded("s1"),
		HeldRowRewritten("s1"), PruneRowUnresolved("s1"), PruneRowStale("s1"), CooldownRestoreRefused("s1", ""),
		CompressionPublishRefused("s1", ""), Ledgered("s1"), &CompressionClosed{Session: "s1"}, &RowMissing{Session: "s1"},
		&NotFound{Entity: "admission", ID: "s1"}, &Conflict{Entity: "admission", ID: "s1"}, &ExportTooLarge{Session: "s1", Limit: 10}}
	for _, err := range records {
		if !strings.Contains(err.Error(), "s1") {
			t.Errorf("%q leaves out the record id", err)
		}
		sentence(t, err.Error())
	}
	if got := (&CompressionClosed{Session: "s", Tip: "t2"}).Error(); !strings.Contains(got, "session t2") {
		t.Errorf("a closed session with a continuation says %q", got)
	}
	if got := (&CompressionClosed{Session: "s", Tip: "s"}).Error(); strings.Contains(got, "Continue in") {
		t.Errorf("a closed session without a continuation says %q", got)
	}
	if got := (&ExportTooLarge{Session: "s", Count: 2500, Limit: 1000}).Error(); !strings.Contains(got, "1,000") {
		t.Errorf("an export over the limit says %q", got)
	}
	if got := (&NotFound{Entity: "worker_execution"}).Error(); got != "There is no such worker execution, so nothing was changed." {
		t.Errorf("a missing record without an id says %q", got)
	}
	if got := (&Unsupported{Capability: "full_text_search"}).Error(); !strings.Contains(got, "full text search") {
		t.Errorf("an unsupported capability says %q", got)
	}
	if got := ErrHeldRowRewritten.With("Kept text.").Error(); got != "Kept text." {
		t.Errorf("a kind with its own text says %q", got)
	}
	kinds := []*Kind{ErrPersistence, ErrNotFound, ErrRowMissing, ErrExportTooLarge, ErrUnsupported, ErrConflict, ErrCompressionClosed,
		ErrCompressionBusy, ErrCompressionInProgress, ErrTurnLeaseLost, ErrWriteGuarded, ErrRewindRefused, ErrHeldRowRewritten,
		ErrPruneRowUnresolved, ErrPruneRowStale, ErrCooldownRestoreRefused, ErrCompressionPublishRefused, ErrLedgered, ErrTransient,
		ErrContention, ErrDiskFull, ErrPermanent, ErrCorrupt, ErrQuarantined, ErrMalformedSchema, ErrIndexCorrupt, ErrDrift,
		ErrUnavailable, ErrReplaced, ErrDeletedWAL, ErrRefusal, ErrStale, ErrStaleEpoch, ErrStaleGeneration, ErrRevisionConflict,
		ErrUnknownExecution, ErrProofRejected, ErrHandoffUnsettled, ErrRetired}
	for _, kind := range kinds {
		sentence(t, kind.Error())
	}
	reasons := []string{ReasonAdmissionConflict, ReasonAdmissionStarted, ReasonInvalidParams, ReasonNotFound, ReasonOwnershipConflict,
		ReasonPermissionDenied, ReasonQueueFull, ReasonRevisionConflict, ReasonCoordinationRequired, ReasonSessionBusy, ReasonSessionIdle,
		ReasonSessionPinned, ReasonStaleEpoch, ReasonStaleGeneration, ReasonStorageUnavailable, ReasonUnknownExecution,
		ReasonProducerNotStarted, ReasonWorkerNotLive, ReasonUnsupportedProducer, ReasonChainMoved, ReasonSessionDeleted, "unlisted_code"}
	for _, reason := range reasons {
		sentence(t, Refuse(reason, "", "").Error())
	}
	for _, reason := range []RewindReason{RewindHistoryChanged, RewindTargetUnidentified, RewindTargetChanged, RewindHandoffLost, ""} {
		sentence(t, (&RewindRefused{Session: "s", Reason: reason}).Error())
	}
}

// sentence fails the test when text does not start like a sentence or does not end with a period
func sentence(t *testing.T, text string) {
	t.Helper()
	first, _ := utf8.DecodeRuneInString(text)
	if !(unicode.IsUpper(first) || strings.HasPrefix(text, "icebath ")) || !strings.HasSuffix(text, ".") {
		t.Errorf("%q is not a full sentence", text)
	}
}

// TestRefusalCuts checks that a refusal field and detail become one printable line of at most 80 and 160 characters.
func TestRefusalCuts(t *testing.T) {
	refusal := Refuse(ReasonInvalidParams, "a\nb", strings.Repeat("x", 500))
	if refusal.Reason != ReasonInvalidParams || refusal.Field != "a b" || utf8.RuneCountInString(refusal.Detail) != 160 {
		t.Errorf("the refusal is %+v", refusal)
	}
	if got := Refuse("x", "\x00\x01", "").Field; got != "" {
		t.Errorf("a field with no printable character keeps %q", got)
	}
	cases := []struct {
		text  string
		limit int
		want  string
	}{
		{"  a \t\r\n b  ", 80, "a b"},
		{"a\x1cb", 80, "a b"},
		{"a\xc2\xa0b", 80, "a b"},
		{"a \x00 b", 80, "a  b"},
		{"a\xe2\x80\x8bb", 80, "ab"},
		{"a\xffb", 80, "a\xef\xbf\xbdb"},
		{strings.Repeat("é", 200), 160, strings.Repeat("é", 160)},
		{"\x00\x01", 80, ""},
		{"", 80, ""},
	}
	for _, c := range cases {
		if got := line(c.text, c.limit); got != c.want {
			t.Errorf("line(%q, %d) is %q, want %q", c.text, c.limit, got, c.want)
		}
	}
	built := &Refusal{Reason: ReasonSessionPinned, Field: "session_id\nlist", Detail: strings.Repeat("y", 300)}
	wire := detail(t, built)
	if wire.GetReason() != ReasonSessionPinned || wire.GetField() != "session_id list" || utf8.RuneCountInString(wire.GetDetail()) != 160 {
		t.Errorf("a refusal literal sends the service detail %v", wire)
	}
}

// detail returns the refusal detail the service error of err carries
func detail(t *testing.T, err error) *sessionsv1.Refusal {
	t.Helper()
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Fatalf("%v has no service error", err)
	}
	details := refused.Details()
	if len(details) != 1 {
		t.Fatalf("%v has %d details", err, len(details))
	}
	message, decodeErr := connectproto.UnmarshalErrorDetail(details[0])
	if decodeErr != nil {
		t.Fatal(decodeErr)
	}
	wire, ok := message.(*sessionsv1.Refusal)
	if !ok {
		t.Fatalf("%v has a %T detail", err, message)
	}
	return wire
}

// TestTypedRefusals checks the reason and fields each typed refusal carries and the Refusal errors.As finds in its chain.
func TestTypedRefusals(t *testing.T) {
	stale := &Stale{Kind: StaleGeneration, Entity: "admission", ID: "a1", Field: "generation"}
	if stale.Kind != StaleGeneration || stale.Entity != "admission" || stale.ID != "a1" {
		t.Errorf("the fence refusal is %+v", stale)
	}
	cases := []struct {
		err    error
		reason string
	}{
		{stale, ReasonStaleGeneration},
		{&Stale{Kind: StaleEpoch, Entity: "authority"}, ReasonStaleEpoch},
		{&Stale{Kind: RevisionConflict, Entity: "session", ID: "s"}, ReasonRevisionConflict},
		{&UnknownExecution{Entity: "session", ID: "s"}, ReasonUnknownExecution},
		{&ProofRejected{Entity: "worker_execution", ID: "w"}, ReasonPermissionDenied},
		{&HandoffUnsettled{Reason: ReasonSessionBusy}, ReasonSessionBusy},
		{&HandoffUnsettled{Reason: ReasonUnknownExecution}, ReasonUnknownExecution},
		{&Retired{Session: "s"}, ReasonSessionDeleted},
		{&Retired{Session: "s", Reason: ReasonNotFound}, ReasonNotFound},
	}
	for _, c := range cases {
		var refusal *Refusal
		if !errors.As(c.err, &refusal) || refusal.Reason != c.reason {
			t.Errorf("%v carries refusal %+v, want reason %q", c.err, refusal, c.reason)
			continue
		}
		if !errors.Is(c.err, ErrRefusal) || c.err.Error() != refusal.Error() {
			t.Errorf("%v says something other than its refusal", c.err)
		}
		if got := detail(t, c.err).GetReason(); got != c.reason {
			t.Errorf("%v sends a service detail with reason %q", c.err, got)
		}
	}
	var refusal *Refusal
	if !errors.As(stale, &refusal) || refusal.Field != "generation" {
		t.Errorf("the fence refusal carries %+v", refusal)
	}
	if !errors.Is(Refuse(ReasonQueueFull, "queue", "full"), &Refusal{Reason: ReasonQueueFull}) {
		t.Error("a refusal does not match a refusal with the same reason")
	}
	if errors.Is(Refuse(ReasonQueueFull, "queue", ""), &Refusal{Reason: ReasonQueueFull, Field: "other"}) {
		t.Error("a refusal matches a refusal with another field")
	}
	if errors.Is(Refuse(ReasonQueueFull, "", ""), &Refusal{Reason: ReasonSessionBusy}) {
		t.Error("a refusal matches a refusal with another reason")
	}
}

// TestStoreFailures checks that a settlement retry loop retries store failures and never a refusal or a conflict.
func TestStoreFailures(t *testing.T) {
	failures := []error{Contention("", nil), &StoreError{Kind: ErrDiskFull}, &StoreError{Kind: ErrQuarantined},
		&StoreError{Kind: ErrUnavailable}, &StoreError{Kind: ErrDeletedWAL}, &StoreError{}, &Drift{},
		fmt.Errorf("settle: %w", &StoreError{Kind: ErrTransient}), ErrUnavailable.With("The process list can't be written.")}
	for _, err := range failures {
		if !StoreFailure(err) {
			t.Errorf("%v is not a store failure", err)
		}
	}
	others := []error{Refuse(ReasonSessionBusy, "", ""), TurnLeaseLost("s", ""), &NotFound{Entity: "session", ID: "s"},
		&Stale{Kind: StaleEpoch}, errors.Join(Refuse(ReasonStorageUnavailable, "", ""), Contention("", nil)), errors.New("plain"), nil,
		ErrHeldRowRewritten.With("The session changed while it was being summarized.")}
	for _, err := range others {
		if StoreFailure(err) {
			t.Errorf("%v is a store failure", err)
		}
	}
}

// TestGuardRefusals checks which conflicts a transcript guard refuses with and the session_busy refusal a client reads for them.
func TestGuardRefusals(t *testing.T) {
	for _, err := range []error{TurnLeaseLost("s", ""), CompressionInProgress("s"), fmt.Errorf("write: %w", TurnLeaseLost("s", "")),
		ErrTurnLeaseLost.With("This session is not running here, so nothing was saved to it.")} {
		if !GuardRefusal(err) {
			t.Errorf("%v is not a guard refusal", err)
		}
	}
	for _, err := range []error{CompressionBusy("s", ""), WriteGuarded("s"), Refuse(ReasonSessionBusy, "", ""), nil} {
		if GuardRefusal(err) {
			t.Errorf("%v is a guard refusal", err)
		}
	}
	turn := Busy(TurnLeaseLost("s", ""))
	if turn.Reason != ReasonSessionBusy || turn.Field != "" {
		t.Errorf("a lost turn lease reads as %+v", turn)
	}
	compressing := Busy(CompressionInProgress("s"))
	if compressing.Reason != ReasonSessionBusy || compressing.Field != "compression" {
		t.Errorf("a live summary lease reads as %+v", compressing)
	}
}

// TestServiceErrors checks the code and message a handler answers with for each error, and that the driver error stays in the chain.
func TestServiceErrors(t *testing.T) {
	driver := errors.New("database is locked")
	cases := []struct {
		err  error
		code connect.Code
	}{
		{&NotFound{Entity: "session", ID: "s"}, connect.CodeNotFound},
		{&RowMissing{Session: "s"}, connect.CodeNotFound},
		{CompressionInProgress("s"), connect.CodeAborted},
		{&RewindRefused{Session: "s", Reason: RewindTargetChanged}, connect.CodeAborted},
		{&CompressionClosed{Session: "s", Tip: "t"}, connect.CodeFailedPrecondition},
		{WriteGuarded("s"), connect.CodeFailedPrecondition},
		{Ledgered("s"), connect.CodeFailedPrecondition},
		{Contention("", driver), connect.CodeUnavailable},
		{&StoreError{Kind: ErrDiskFull}, connect.CodeResourceExhausted},
		{&StoreError{Kind: ErrIndexCorrupt}, connect.CodeDataLoss},
		{&StoreError{}, connect.CodeInternal},
		{&StoreError{Kind: ErrUnavailable}, connect.CodeUnavailable},
		{&StoreError{Kind: ErrDeletedWAL}, connect.CodeFailedPrecondition},
		{&Drift{Text: "The table is missing."}, connect.CodeInternal},
		{&ExportTooLarge{Session: "s", Count: 250, Limit: 100}, connect.CodeFailedPrecondition},
		{&Unsupported{Capability: "full_text"}, connect.CodeUnimplemented},
		{Refuse(ReasonQueueFull, "", ""), connect.CodeResourceExhausted},
		{Refuse(ReasonInvalidParams, "", ""), connect.CodeInvalidArgument},
		{Refuse(ReasonAdmissionConflict, "", ""), connect.CodeAlreadyExists},
		{Refuse(ReasonSessionBusy, "", ""), connect.CodeFailedPrecondition},
		{Refuse(ReasonStorageUnavailable, "", ""), connect.CodeUnavailable},
		{Refuse("unlisted_code", "", ""), connect.CodeFailedPrecondition},
		{&Stale{Kind: StaleEpoch}, connect.CodeAborted},
		{&ProofRejected{Entity: "worker_execution", ID: "w"}, connect.CodePermissionDenied},
		{&HandoffUnsettled{}, connect.CodeFailedPrecondition},
		{&Retired{Session: "s"}, connect.CodeAlreadyExists},
		{&Retired{Session: "s", Reason: ReasonNotFound}, connect.CodeNotFound},
		{ErrContention, connect.CodeUnavailable},
		{ErrStaleEpoch.With("The epoch is gone."), connect.CodeAborted},
		{ErrHeldRowRewritten.With("The session changed while it was being summarized."), connect.CodeAborted},
		{ErrTurnLeaseLost.With("This session is not running here, so nothing was saved to it."), connect.CodeAborted},
		{ErrUnavailable.With("This terminal could not record itself in the settings folder."), connect.CodeUnavailable},
	}
	for _, c := range cases {
		refused, ok := errors.AsType[*connect.Error](c.err)
		if !ok {
			t.Errorf("%v has no service error", c.err)
			continue
		}
		if refused.Code() != c.code || refused.Message() != c.err.Error() {
			t.Errorf("%v answers %v %q, want %v %q", c.err, refused.Code(), refused.Message(), c.code, c.err.Error())
		}
	}
	if !errors.Is(Contention("", driver), driver) {
		t.Error("a store error loses the driver error it translates")
	}
	if !errors.Is(&Drift{Err: driver}, driver) {
		t.Error("a drift loses the error its check met")
	}
	if got := Contention("", driver).Reason; got != ReasonBusy {
		t.Errorf("a write that gave up waiting has reason %q", got)
	}
	if got := Contention("The database is busy.", driver).Error(); got != "The database is busy." {
		t.Errorf("a store error with its own text says %q", got)
	}
}

// TestRecords checks the record error fields and how a NotFound matches another NotFound.
func TestRecords(t *testing.T) {
	anySession := &NotFound{Entity: "session", Text: "There is no such session."}
	if !errors.Is(&NotFound{Entity: "session", ID: "s"}, anySession) || !errors.Is(&RowMissing{Session: "s"}, anySession) {
		t.Error("a missing session does not match the missing session sentinel")
	}
	if errors.Is(&NotFound{Entity: "admission", ID: "s"}, anySession) {
		t.Error("a missing admission matches the missing session sentinel")
	}
	if errors.Is(&NotFound{Entity: "session", ID: "s"}, &NotFound{Entity: "session", ID: "t"}) {
		t.Error("a missing session matches another missing session")
	}
	var missing *NotFound
	if !errors.As(&RowMissing{Session: "s"}, &missing) || missing.Entity != "session" || missing.ID != "s" {
		t.Errorf("a missing row carries %+v", missing)
	}
	var conflict *Conflict
	if !errors.As(&RewindRefused{Session: "s", Reason: RewindHistoryChanged}, &conflict) || conflict.Entity != "transcript" ||
		conflict.ID != "s" {
		t.Errorf("a refused rewind carries %+v", conflict)
	}
	if !errors.As(&CompressionClosed{Session: "s", Tip: "t"}, &conflict) || conflict.Entity != "session" || conflict.ID != "s" {
		t.Errorf("a closed session carries %+v", conflict)
	}
	if busy := CompressionBusy("s", ""); busy.Entity != "session" || busy.ID != "s" {
		t.Errorf("a summary conflict carries %+v", busy)
	}
	large := &ExportTooLarge{Session: "s", Count: 250, Limit: 100}
	if large.Session != "s" || large.Count != 250 || large.Limit != 100 {
		t.Errorf("an export over the limit carries %+v", large)
	}
	if unsupported := (&Unsupported{Capability: "full_text"}); unsupported.Capability != "full_text" {
		t.Errorf("an unsupported capability carries %+v", unsupported)
	}
	if drift := (&Drift{Text: "The table is missing.", Owned: true}); !drift.Owned || drift.Error() != "The table is missing." {
		t.Errorf("a drift carries %+v", drift)
	}
}

// TestRefused checks the refusal a caller reads from an error: the Refusal in the chain when this process made the error, a Refusal
// rebuilt from the service detail when the error came over the wire, and none when the error has neither.
func TestRefused(t *testing.T) {
	made := Refuse(ReasonQueueFull, "queue", "8 inputs wait")
	if got, ok := Refused(fmt.Errorf("admit: %w", made)); !ok || got != made {
		t.Errorf("a refusal in the chain reads as %+v, %v", got, ok)
	}
	stale := &Stale{Kind: StaleEpoch, Entity: "authority", Field: "epoch", Detail: "epoch 3 is retired"}
	if got, ok := Refused(stale); !ok || got.Reason != ReasonStaleEpoch || got.Field != "epoch" || got.Detail != "epoch 3 is retired" ||
		!errors.Is(got, ErrStaleEpoch) {
		t.Errorf("a fence refusal reads as %+v, %v", got, ok)
	}
	if got, ok := Refused(&HandoffUnsettled{Reason: ReasonSessionBusy}); !ok || got.Reason != ReasonSessionBusy ||
		!errors.Is(got, ErrHandoffUnsettled) {
		t.Errorf("an unsettled handoff reads as %+v, %v", got, ok)
	}
	if got, ok := Refused(Busy(CompressionInProgress("s"))); !ok || got.Reason != ReasonSessionBusy || got.Field != "compression" {
		t.Errorf("a busy refusal reads as %+v, %v", got, ok)
	}

	crossed := []error{
		Refuse(ReasonSessionPinned, "session_id", "s1 is pinned"),
		&Stale{Kind: RevisionConflict, Entity: "session", ID: "s1", Field: "expected_revision", Detail: "the session is at revision 4"},
		&Stale{Kind: StaleGeneration, Entity: "admission", ID: "a1", Field: "generation"},
		&UnknownExecution{Entity: "session", ID: "s1", Field: "admission", Detail: "a1 has an unknown outcome"},
		&ProofRejected{Entity: "worker_execution", ID: "w1"},
		&Retired{Session: "s1"},
		&HandoffUnsettled{Reason: ReasonUnknownExecution},
		Refuse("unlisted_code", "a\nb", strings.Repeat("x", 300)),
	}
	for _, err := range crossed {
		local, _ := Refused(err)
		sent := received(t, err)
		got, ok := Refused(fmt.Errorf("call: %w", sent))
		if !ok || got == local || got.Reason != local.Reason || got.Field != local.Field || got.Detail != local.Detail {
			t.Errorf("%v reads over the wire as %+v, %v, want %+v", err, got, ok, local)
			continue
		}
		answered, ok := errors.AsType[*connect.Error](got)
		if !ok || answered.Code() != sent.Code() {
			t.Errorf("%v answers over the wire with %v, want %v", err, answered, sent.Code())
		}
	}
	if fence, ok := Refused(received(t, &Stale{Kind: RevisionConflict, Entity: "session", ID: "s1"})); !ok ||
		!errors.Is(fence, ErrRevisionConflict) || !errors.Is(fence, ErrStale) || errors.Is(fence, ErrStaleEpoch) {
		t.Errorf("a fence refusal from the wire reads as %+v, %v", fence, ok)
	}
	uncut, err := connectproto.NewErrorDetail(&sessionsv1.Refusal{Reason: ReasonInvalidParams, Field: "a\tb\n",
		Detail: strings.Repeat("y", 400)})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := Refused(connect.NewError(connect.CodeInvalidArgument, "The request is not valid.").WithDetail(uncut).WithRemote()); !ok ||
		got.Reason != ReasonInvalidParams || got.Field != "a b" || utf8.RuneCountInString(got.Detail) != 160 {
		t.Errorf("a refusal a peer sent uncut reads as %+v, %v", got, ok)
	}

	probe, err := connectproto.NewErrorDetail(&sessionsv1.Probe{Status: "degraded", Detail: "slow", State: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	refusalType := string((&sessionsv1.Refusal{}).ProtoReflect().Descriptor().FullName())
	neither := []error{
		nil,
		errors.New("plain"),
		TurnLeaseLost("s", ""),
		Contention("", errors.New("database is locked")),
		&NotFound{Entity: "session", ID: "s"},
		fmt.Errorf("open: %w", ErrUnavailable),
		connect.NewError(connect.CodeFailedPrecondition, "The session is busy.").WithRemote(),
		connect.NewError(connect.CodeUnavailable, "The store is slow.").WithDetail(probe).WithRemote(),
		connect.NewError(connect.CodeAborted, "The detail is damaged.").WithDetail(&connect.ErrorDetail{Type: refusalType,
			Value: []byte{0xff}}).WithRemote(),
		connect.NewError(connect.CodeAborted, "The detail is unknown.").WithDetail(&connect.ErrorDetail{Type: "example.v1.Unknown"}).
			WithRemote(),
	}
	for _, err := range neither {
		if got, ok := Refused(err); ok || got != nil {
			t.Errorf("%v reads as the refusal %+v", err, got)
		}
	}
}

// received returns the service error for err after a trip over the wire. The code, the message and the details stay, the chain in this
// process is dropped, and the error is marked as the verdict from a peer
func received(t *testing.T, err error) *connect.Error {
	t.Helper()
	local, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Fatalf("%v has no service error", err)
	}
	sent := connect.NewError(local.Code(), local.Message())
	for _, detail := range local.Details() {
		sent = sent.WithDetail(&connect.ErrorDetail{Type: detail.Type, Value: slices.Clone(detail.Value)})
	}
	return sent.WithRemote()
}
