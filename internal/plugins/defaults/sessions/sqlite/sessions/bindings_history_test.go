package sessions

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// historyCheck authorizes a history check for session under subject in the default profile.
func historyCheck(st *store, t *testing.T, session, subject string, mayCreate bool, native *bool) (bool, error) {
	t.Helper()
	return bindings{st}.AuthorizeHistory(t.Context(), authority.HistoryCheck{Session: session, Profile: "default", Subject: subject,
		MayCreate: mayCreate, Native: native}, nil)
}

// Missing and routed rows are not history; unrouted local history requires matching ownership and create permission.
func TestHistoryNeedsAnUnroutedRowItsOwnerAndCreate(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('h-free', 'default', 'tui', 'tui', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-owned', 'default', 'cli', 'cli', 'uid:7', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, started_at) VALUES ('h-routed', 'default', 'tui', 'tui', 'k', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('h-chat', 'default', 'telegram', 'telegram', 1)`)
	for _, session := range []string{"h-missing", "h-routed", "h-chat"} {
		if allowed, err := historyCheck(st, t, session, "uid:7", true, nil); err != nil || allowed {
			t.Fatalf("%s unexpectedly allowed as history: %v, %v", session, allowed, err)
		}
	}
	refusedWith(t, second(historyCheck(st, t, "h-free", "uid:7", false, nil)), fault.ReasonPermissionDenied, "caller without create permission")
	if allowed, err := historyCheck(st, t, "h-free", "uid:7", true, nil); err != nil || !allowed {
		t.Fatalf("unstamped local history failed: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-owned", "uid:8", true, nil)), fault.ReasonPermissionDenied, "mismatched user_id")
	if allowed, err := historyCheck(st, t, "h-owned", "uid:7", true, nil); err != nil || !allowed {
		t.Fatalf("matching owner history failed: %v, %v", allowed, err)
	}
}

// second extracts the error from a two-value result.
func second(_ bool, err error) error { return err }

// Stored history_controls bindings override session surface/user_id and ignore the binding's profile component
// so migrated stores keep existing bindings.
func TestHistoryBindingDecidesAlone(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-bound', 'default', 'telegram', 'telegram', 'uid:9', 1)`)
	binding := authority.ControlBinding("a-home-that-moved", "uid:7")
	fencedExec(t, st, `INSERT INTO history_controls (session_id, binding) VALUES ('h-bound', ?)`, binding)
	if allowed, err := historyCheck(st, t, "h-bound", "uid:7", false, nil); err != nil || !allowed {
		t.Fatalf("bound subject failed: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-bound", "uid:9", true, nil)), fault.ReasonPermissionDenied, "unbound subject")
	if saved, found, err := (bindings{st}).HistoryBinding(t.Context(), "h-bound"); err != nil || !found || saved != binding {
		t.Fatalf("HistoryBinding = %q, %v, %v, want %q", saved, found, err, binding)
	}
	if _, found, err := (bindings{st}).HistoryBinding(t.Context(), "h-none"); err != nil || found {
		t.Fatalf("unbound HistoryBinding = %v, %v", found, err)
	}
}

// When Native is provided, unbound history requires either matching profile+user_id or a verified native client before authorization.
func TestHistoryClaimCheckRunsFirst(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	yes, no := true, false
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('h-free', 'default', 'tui', 'tui', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-mine', 'default', 'tui', 'tui', 'uid:7', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-away', 'work', 'tui', 'tui', 'uid:7', 1)`)
	refusedWith(t, second(historyCheck(st, t, "h-free", "uid:7", true, &no)), fault.ReasonPermissionDenied, "non-native caller on unstamped row")
	if allowed, err := historyCheck(st, t, "h-free", "uid:7", true, &yes); err != nil || !allowed {
		t.Fatalf("native caller failed: %v, %v", allowed, err)
	}
	if allowed, err := historyCheck(st, t, "h-mine", "uid:7", true, &no); err != nil || !allowed {
		t.Fatalf("matching owner in same profile failed: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-away", "uid:7", true, &no)), fault.ReasonPermissionDenied, "owner in different profile")
	if allowed, err := historyCheck(st, t, "h-missing", "uid:7", true, &no); err != nil || allowed {
		t.Fatalf("missing session returned allowed=%v, err=%v", allowed, err)
	}
}

// authorizeHistory(claim=true) binds unbound history; Import binds imported sessions to the host owner and clears matching tombstones.
func TestHistoryClaimAndImportWriteTheBinding(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('h-free', 'default', 'tui', 'tui', 1)`)
	actor := authority.NewHistoryActor("default", "uid:7", true)
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := authorizeHistory(t.Context(), tx, actor, "h-free", true, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT binding FROM history_controls WHERE session_id = 'h-free'`); got != authority.ControlBinding("default", "uid:7") {
		t.Fatalf("claimed binding = %q", got)
	}
	owner, err := authority.HostOwner()
	if err != nil {
		t.Fatalf("HostOwner: %v", err)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('h-imported', ?, 0)`, now())
	made, err := st.Import(t.Context(), "default", []*sessionsv1.Transcript{{Session: &sessionsv1.Session{Id: "h-imported", Source: "tui"}}})
	if err != nil || len(made.GetIds()) != 1 {
		t.Fatalf("Import = %v, %v", made, err)
	}
	if saved, found, _ := (bindings{st}).HistoryBinding(t.Context(), "h-imported"); !found || saved != authority.ControlBinding("default", owner) {
		t.Fatalf("import binding = %q, %v", saved, found)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'h-imported'`); n != 0 {
		t.Fatal("import did not clear tombstone for restored session ID")
	}
	if allowed, err := historyCheck(st, t, "h-imported", owner, false, nil); err != nil || !allowed {
		t.Fatalf("host owner denied on imported session: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-imported", owner+"0", true, nil)), fault.ReasonPermissionDenied, "non-owner on imported session")
}

// sameOwner checks sameHistoryOwner between anchor and member under rule.
func sameOwner(t *testing.T, st *store, anchor, member string, rule *authority.OwnerRule) bool {
	t.Helper()
	same, err := sameHistoryOwner(t.Context(), readDB(t, st), anchor, member, rule)
	if err != nil {
		t.Fatalf("sameHistoryOwner(%s, %s): %v", anchor, member, err)
	}
	return same
}

// Routed members match the anchor only when user_id, session_key, and chat_id match; missing sessions never match.
func TestSameHistoryOwnerOfARoutedMember(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, row := range []struct{ id, user, key, chat string }{
		{"r-anchor", "telegram:42", "agent:main:telegram:dm:42", "42"},
		{"r-copy", "telegram:42", "agent:main:telegram:dm:42", "42"},
		{"r-user", "telegram:43", "agent:main:telegram:dm:42", "42"},
		{"r-key", "telegram:42", "agent:main:telegram:dm:43", "42"},
		{"r-chat", "telegram:42", "agent:main:telegram:dm:42", "43"},
	} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, session_key, chat_id, started_at)
			VALUES (?, 'default', 'telegram', 'telegram', ?, ?, ?, 1)`, row.id, row.user, row.key, row.chat)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('r-plain', 'default', 'telegram', 'telegram', 1)`)
	if !sameOwner(t, st, "r-anchor", "r-copy", nil) {
		t.Fatal("identical route did not match anchor")
	}
	for _, member := range []string{"r-user", "r-key", "r-chat"} {
		if sameOwner(t, st, "r-anchor", member, nil) {
			t.Fatalf("%s with differing route matched anchor", member)
		}
	}
	if sameOwner(t, st, "r-plain", "r-copy", nil) {
		t.Fatal("routed member matched unrouted anchor")
	}
	if sameOwner(t, st, "r-missing", "r-copy", nil) || sameOwner(t, st, "r-anchor", "r-missing", nil) {
		t.Fatal("missing anchor or member matched")
	}
}

// Unrouted, unbound members match when local/imported or sharing an unrouted anchor's surface,
// provided user_id is empty or matches the anchor owner; unstamped anchors never match stamped members.
func TestSameHistoryOwnerOfAnUnboundMember(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('u-plain', 'default', 'desktop', 'desktop', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('u-free', 'default', 'tui', 'tui', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('u-alice', 'default', 'desktop', 'desktop', 'basic:alice', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('u-bob', 'default', 'desktop', 'desktop', 'basic:bob', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at)
		VALUES ('u-login', 'default', 'desktop', 'desktop', 'auth:v1:["basic","","alice"]', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('u-cron', 'default', 'cron', 'cron', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('u-cron-next', 'default', 'cron', 'cron', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, started_at) VALUES ('u-cron-routed', 'default', 'cron', 'cron', 'k', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('u-import', 'default', 'import', 'webhook', 1)`)
	for _, pair := range [][2]string{
		{"u-alice", "u-alice"},      // self-match with stamped owner
		{"u-plain", "u-free"},       // unstamped local under unstamped anchor
		{"u-alice", "u-free"},       // unstamped member under stamped anchor
		{"u-login", "u-alice"},      // matching login subject and label
		{"u-alice", "u-login"},      // symmetric login match
		{"u-cron", "u-cron-next"},   // matching non-history surface under unrouted anchor
		{"u-plain", "u-import"},     // imported session regardless of surface
		{"u-cron-routed", "u-free"}, // local history under routed anchor
	} {
		if !sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s failed to match anchor %s", pair[1], pair[0])
		}
	}
	for _, pair := range [][2]string{
		{"u-plain", "u-alice"},           // unstamped anchor must not match stamped member
		{"u-bob", "u-alice"},             // different owners
		{"u-plain", "u-cron"},            // mismatched non-history surface
		{"u-cron-routed", "u-cron-next"}, // non-history surface under routed anchor
	} {
		if sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s unexpectedly matched anchor %s", pair[1], pair[0])
		}
	}
}

// History-control bindings govern unrouted members strictly: bound anchors only match agreeingly bound members,
// and OwnerRule aligns login bindings with the host owner.
func TestSameHistoryOwnerReadsTheBindings(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, id := range []string{"b-anchor", "b-same", "b-moved", "b-other", "b-free", "b-login"} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES (?, 'default', 'telegram', 'telegram', 'telegram:9', 1)`, id)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('b-plain', 'default', 'tui', 'tui', 1)`)
	for id, binding := range map[string]string{
		"b-anchor": authority.ControlBinding("default", "uid:7"),
		"b-same":   authority.ControlBinding("default", "uid:7"),
		"b-moved":  authority.ControlBinding("a-home-that-moved", "uid:7"),
		"b-other":  authority.ControlBinding("default", "uid:8"),
		"b-login":  authority.ControlBinding("default", `auth:v1:["basic","","alice"]`),
	} {
		fencedExec(t, st, `INSERT INTO history_controls (session_id, binding) VALUES (?, ?)`, id, binding)
	}
	for _, member := range []string{"b-same", "b-moved"} {
		if !sameOwner(t, st, "b-anchor", member, nil) {
			t.Errorf("%s with matching binding failed to match anchor", member)
		}
	}
	for _, pair := range [][2]string{{"b-anchor", "b-other"}, {"b-anchor", "b-free"}, {"b-anchor", "b-plain"}, {"b-plain", "b-same"},
		{"b-anchor", "b-login"}} {
		if sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s unexpectedly matched anchor %s", pair[1], pair[0])
		}
	}
	rule := &authority.OwnerRule{HostSubject: "uid:7", LoginProviders: map[string]bool{"basic": true}}
	if !sameOwner(t, st, "b-anchor", "b-login", rule) || !sameOwner(t, st, "b-login", "b-anchor", rule) {
		t.Error("OwnerRule failed to align login binding with host owner")
	}
	if sameOwner(t, st, "b-other", "b-login", rule) {
		t.Error("OwnerRule aligned login binding with unrelated account")
	}
}

// deleteTargets walks compaction predecessors only within matching history ownership, stopping at foreign owners.
func TestDeleteWalkStopsAtAnotherOwner(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at, ended_at, end_reason)
		VALUES ('w-first', 'default', 'tui', 'tui', 1, 2, ?)`, sessions.EndCompression)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, parent_session_id, relation, started_at, ended_at, end_reason)
		VALUES ('w-second', 'default', 'tui', 'tui', 'w-first', ?, 2, 3, ?)`, sessions.RelationContinuation, sessions.EndCompression)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, parent_session_id, relation, started_at)
		VALUES ('w-foreign', 'default', 'tui', 'tui', 'basic:mallory', 'w-second', ?, 3)`, sessions.RelationContinuation)
	targets, err := deleteTargets(t.Context(), readDB(t, st), "w-first", nil)
	if err != nil || !slices.Equal(targets, []string{"w-first", "w-second"}) {
		t.Fatalf("deleteTargets from w-first = %v, %v", targets, err)
	}
	targets, err = deleteTargets(t.Context(), readDB(t, st), "w-foreign", nil)
	if err != nil || !slices.Equal(targets, []string{"w-foreign", "w-first", "w-second"}) {
		t.Fatalf("deleteTargets from w-foreign = %v, %v", targets, err)
	}
}

// historyUnder authorizes a history edit for subject in the default profile with MayCreate enabled.
func historyUnder(st *store, t *testing.T, session, subject string, native *bool, rule *authority.OwnerRule) (bool, error) {
	t.Helper()
	return bindings{st}.AuthorizeHistory(t.Context(), authority.HistoryCheck{Session: session, Profile: "default", Subject: subject,
		MayCreate: true, Native: native}, rule)
}

// Under OwnerRule, login-stamped rows and login bindings authorize and bind for the host owner without native verification.
func TestHistoryReadsStampsAndBindingsThroughTheRule(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	rule := &authority.OwnerRule{HostSubject: "uid:7", LoginProviders: map[string]bool{"basic": true}}
	no := false
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('o-login', 'default', 'cli', 'cli', 'basic:admin', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('o-imp', 'default', 'webhook', 'webhook', 1)`)
	fencedExec(t, st, `INSERT INTO history_controls (session_id, binding) VALUES ('o-imp', ?)`,
		authority.ControlBinding("default", `auth:v1:["basic","","admin"]`))
	for _, session := range []string{"o-login", "o-imp"} {
		if allowed, err := historyUnder(st, t, session, "uid:7", &no, rule); err != nil || !allowed {
			t.Fatalf("%s under OwnerRule failed: %v, %v", session, allowed, err)
		}
		refusedWith(t, second(historyUnder(st, t, session, "uid:8", nil, rule)), fault.ReasonPermissionDenied, session+" under wrong subject")
		refusedWith(t, second(historyUnder(st, t, session, "uid:7", nil, nil)), fault.ReasonPermissionDenied, session+" without OwnerRule")
	}
	actor := authority.NewHistoryActor("default", "uid:7", true)
	claim := func(rule *authority.OwnerRule) error {
		return st.write(t.Context(), func(tx *sql.Tx) error {
			_, err := authorizeHistory(t.Context(), tx, actor, "o-login", true, rule)
			return err
		})
	}
	refusedWith(t, claim(nil), fault.ReasonPermissionDenied, "claim without OwnerRule")
	if n := readCount(t, st, `SELECT COUNT(*) FROM history_controls WHERE session_id = 'o-login'`); n != 0 {
		t.Fatal("refused claim persisted history_controls row")
	}
	if err := claim(rule); err != nil {
		t.Fatalf("claim under OwnerRule failed: %v", err)
	}
	if got := fencedText(t, st, `SELECT binding FROM history_controls WHERE session_id = 'o-login'`); got != authority.ControlBinding("default", "uid:7") {
		t.Fatalf("claimed binding = %q", got)
	}
}

// Legacy provider:user labels authorize issuer-less login subjects, failed claims write nothing,
// and stored bindings canonicalize as ASCII-escaped compact JSON tuples.
func TestHistoryOfASignInLabelAndARefusedClaim(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	alice, bob := `auth:v1:["basic","","alice"]`, `auth:v1:["basic","","bob"]`
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('l-label', 'default', 'desktop', 'desktop', 'basic:alice', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('l-subject', 'default', 'desktop', 'desktop', ?, 1)`, alice)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('l-free', 'default', 'tui', 'tui', 1)`)
	for _, session := range []string{"l-label", "l-subject"} {
		if allowed, err := historyUnder(st, t, session, alice, nil, nil); err != nil || !allowed {
			t.Fatalf("%s for matching login failed: %v, %v", session, allowed, err)
		}
		refusedWith(t, second(historyUnder(st, t, session, bob, nil, nil)), fault.ReasonPermissionDenied, session+" for mismatched login")
	}
	refusedWith(t, second(historyUnder(st, t, "l-label", `auth:v1:["basic","https://idp.example","alice"]`, nil, nil)),
		fault.ReasonPermissionDenied, "login with issuer against issuer-less label")
	claim := func(session, subject string) error {
		return st.write(t.Context(), func(tx *sql.Tx) error {
			_, err := authorizeHistory(t.Context(), tx, authority.NewHistoryActor("default", subject, true), session, true, nil)
			return err
		})
	}
	refusedWith(t, claim("l-label", bob), fault.ReasonPermissionDenied, "claim by mismatched login")
	if _, found, err := (bindings{st}).HistoryBinding(t.Context(), "l-label"); err != nil || found {
		t.Fatalf("refused claim persisted binding: %v, %v", found, err)
	}
	if allowed, err := historyUnder(st, t, "l-label", alice, nil, nil); err != nil || !allowed {
		t.Fatalf("owner access after refused claim failed: %v, %v", allowed, err)
	}
	subject := "alice-\xc3\xa9"
	if err := claim("l-free", subject); err != nil {
		t.Fatalf("claim of unstamped local history failed: %v", err)
	}
	want := `["default","alice-` + "\\" + `u00e9"]`
	if saved, found, err := (bindings{st}).HistoryBinding(t.Context(), "l-free"); err != nil || !found || saved != want ||
		saved != authority.ControlBinding("default", subject) {
		t.Fatalf("HistoryBinding = %q, %v, %v, want %q", saved, found, err, want)
	}
}

// All unrouted local and imported source/surface labels qualify as history, while unrouted API rows do not.
func TestHistoryOfEveryLocalLabelAndAnImport(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	rows := map[string][2]string{"e-import": {importSource, importSource}, "e-imported": {importSource, "webhook"},
		"e-api": {authority.APISource, authority.APISource}}
	for _, label := range authority.LocalSources() {
		rows["e-"+label] = [2]string{label, label}
	}
	for id, labels := range rows {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, 'default', ?, ?, 1)`, id, labels[0], labels[1])
	}
	for id := range rows {
		if allowed, err := historyUnder(st, t, id, "uid:7", nil, nil); err != nil || allowed != (id != "e-api") {
			t.Errorf("%s history allowed = %v, %v", id, allowed, err)
		}
	}
}

// Route equality treats empty strings and SQL NULLs as distinct values.
func TestSameHistoryOwnerTellsAnAbsentStampFromAnEmptyOne(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, id := range []string{"n-empty", "n-empty-copy"} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, session_key, chat_id, started_at)
			VALUES (?, 'default', 'api_server', 'api_server', '', 'k', 'c', 1)`, id)
	}
	for _, id := range []string{"n-absent", "n-absent-copy"} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, chat_id, started_at)
			VALUES (?, 'default', 'api_server', 'api_server', 'k', 'c', 1)`, id)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, started_at) VALUES ('n-nochat', 'default', 'api_server', 'api_server', 'k', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, chat_id, started_at)
		VALUES ('n-emptychat', 'default', 'api_server', 'api_server', 'k', '', 1)`)
	for _, pair := range [][2]string{{"n-empty", "n-empty-copy"}, {"n-absent", "n-absent-copy"}} {
		if !sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s failed to match identical route %s", pair[1], pair[0])
		}
	}
	for _, pair := range [][2]string{{"n-empty", "n-absent"}, {"n-absent", "n-empty"}, {"n-nochat", "n-emptychat"}, {"n-emptychat", "n-nochat"}} {
		if sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s unexpectedly matched distinct null/empty route %s", pair[1], pair[0])
		}
	}
}

// OwnerRule aligns host-owned root sessions with login-stamped continuations during sameHistoryOwner and deleteTargets walks.
func TestSameHistoryOwnerAgreesOnAStampUnderTheRule(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	rule := &authority.OwnerRule{HostSubject: "uid:7", LoginProviders: map[string]bool{"basic": true}}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at, ended_at, end_reason)
		VALUES ('g-root', 'default', 'cli', 'cli', 'uid:7', 1, 2, ?)`, sessions.EndCompression)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, parent_session_id, relation, started_at)
		VALUES ('g-tip', 'default', 'cli', 'cli', 'basic:admin', 'g-root', ?, 2)`, sessions.RelationContinuation)
	if !sameOwner(t, st, "g-root", "g-tip", rule) || !sameOwner(t, st, "g-tip", "g-root", rule) {
		t.Error("OwnerRule failed to align login stamp with host owner")
	}
	if sameOwner(t, st, "g-root", "g-tip", nil) {
		t.Error("login stamp matched host owner without OwnerRule")
	}
	targets, err := deleteTargets(t.Context(), readDB(t, st), "g-root", rule)
	if err != nil || !slices.Equal(targets, []string{"g-root", "g-tip"}) {
		t.Fatalf("deleteTargets with rule = %v, %v", targets, err)
	}
	targets, err = deleteTargets(t.Context(), readDB(t, st), "g-root", nil)
	if err != nil || !slices.Equal(targets, []string{"g-root"}) {
		t.Fatalf("deleteTargets without rule = %v, %v", targets, err)
	}
}
