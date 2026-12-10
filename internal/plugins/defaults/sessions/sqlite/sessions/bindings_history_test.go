package sessions

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// historyCheck authorizes a history edit of the session by the subject in the default profile, and native is the transport registry's
// answer, nil for a listing
func historyCheck(st *store, t *testing.T, session, subject string, mayCreate bool, native *bool) (bool, error) {
	t.Helper()
	return bindings{st}.AuthorizeHistory(t.Context(), authority.HistoryCheck{Session: session, Profile: "default", Subject: subject,
		MayCreate: mayCreate, Native: native}, nil)
}

// A missing row and a routed row are not history, and unrouted local history needs its owner and a caller that may create sessions
func TestHistoryNeedsAnUnroutedRowItsOwnerAndCreate(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('h-free', 'default', 'tui', 'tui', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-owned', 'default', 'cli', 'cli', 'uid:7', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, started_at) VALUES ('h-routed', 'default', 'tui', 'tui', 'k', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('h-chat', 'default', 'telegram', 'telegram', 1)`)
	for _, session := range []string{"h-missing", "h-routed", "h-chat"} {
		if allowed, err := historyCheck(st, t, session, "uid:7", true, nil); err != nil || allowed {
			t.Fatalf("%s is history: %v, %v", session, allowed, err)
		}
	}
	refusedWith(t, second(historyCheck(st, t, "h-free", "uid:7", false, nil)), fault.ReasonPermissionDenied, "a caller that may not create")
	if allowed, err := historyCheck(st, t, "h-free", "uid:7", true, nil); err != nil || !allowed {
		t.Fatalf("unstamped local history: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-owned", "uid:8", true, nil)), fault.ReasonPermissionDenied, "a foreign user stamp")
	if allowed, err := historyCheck(st, t, "h-owned", "uid:7", true, nil); err != nil || !allowed {
		t.Fatalf("history of its own owner: %v, %v", allowed, err)
	}
}

// second returns the error of a two-value answer
func second(_ bool, err error) error { return err }

// A history-control binding decides alone, whatever the row's label, and its profile half is never compared, so a store that moved with
// its home keeps its bindings
func TestHistoryBindingDecidesAlone(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-bound', 'default', 'telegram', 'telegram', 'uid:9', 1)`)
	binding := authority.ControlBinding("a-home-that-moved", "uid:7")
	fencedExec(t, st, `INSERT INTO history_controls (session_id, binding) VALUES ('h-bound', ?)`, binding)
	if allowed, err := historyCheck(st, t, "h-bound", "uid:7", false, nil); err != nil || !allowed {
		t.Fatalf("the bound subject: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-bound", "uid:9", true, nil)), fault.ReasonPermissionDenied, "another subject")
	if saved, found, err := (bindings{st}).HistoryBinding(t.Context(), "h-bound"); err != nil || !found || saved != binding {
		t.Fatalf("HistoryBinding = %q, %v, %v, want %q", saved, found, err, binding)
	}
	if _, found, err := (bindings{st}).HistoryBinding(t.Context(), "h-none"); err != nil || found {
		t.Fatalf("HistoryBinding of an unbound session = %v, %v", found, err)
	}
}

// With the transport registry's answer the claim check runs first: an unbound row passes only for its stamped owner in its own profile
// or when the registry holds the caller, and a bound or routed row passes to the authorization
func TestHistoryClaimCheckRunsFirst(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	yes, no := true, false
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('h-free', 'default', 'tui', 'tui', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-mine', 'default', 'tui', 'tui', 'uid:7', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('h-away', 'work', 'tui', 'tui', 'uid:7', 1)`)
	refusedWith(t, second(historyCheck(st, t, "h-free", "uid:7", true, &no)), fault.ReasonPermissionDenied, "an unknown caller")
	if allowed, err := historyCheck(st, t, "h-free", "uid:7", true, &yes); err != nil || !allowed {
		t.Fatalf("a caller the registry holds: %v, %v", allowed, err)
	}
	if allowed, err := historyCheck(st, t, "h-mine", "uid:7", true, &no); err != nil || !allowed {
		t.Fatalf("the stamped owner in its profile: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-away", "uid:7", true, &no)), fault.ReasonPermissionDenied, "the owner in another profile")
	if allowed, err := historyCheck(st, t, "h-missing", "uid:7", true, &no); err != nil || allowed {
		t.Fatalf("a missing row passes the claim check and is no history: %v, %v", allowed, err)
	}
}

// A claim binds unbound history to the actor inside the caller's write, and an import binds every session it creates to the owner of
// this computer and lifts the deletion marker of an id it restores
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
		t.Fatalf("the import's binding = %q, %v", saved, found)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'h-imported'`); n != 0 {
		t.Fatal("the import kept the deletion marker of the id it restored")
	}
	if allowed, err := historyCheck(st, t, "h-imported", owner, false, nil); err != nil || !allowed {
		t.Fatalf("the importer: %v, %v", allowed, err)
	}
	refusedWith(t, second(historyCheck(st, t, "h-imported", owner+"0", true, nil)), fault.ReasonPermissionDenied, "another owner")
}

// sameOwner asks the delete walk's question about the member from the anchor under the rule
func sameOwner(t *testing.T, st *store, anchor, member string, rule *authority.OwnerRule) bool {
	t.Helper()
	same, err := sameHistoryOwner(t.Context(), readDB(t, st), anchor, member, rule)
	if err != nil {
		t.Fatalf("sameHistoryOwner(%s, %s): %v", anchor, member, err)
	}
	return same
}

// A routed member of a chain is the anchor's history only with the anchor's exact user stamp, session key and chat id, which a real
// continuation copies from its parent. A missing anchor or member is nobody's history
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
		t.Fatal("a member with the anchor's route is not its history")
	}
	for _, member := range []string{"r-user", "r-key", "r-chat"} {
		if sameOwner(t, st, "r-anchor", member, nil) {
			t.Fatalf("%s, which has another route, is the anchor's history", member)
		}
	}
	if sameOwner(t, st, "r-plain", "r-copy", nil) {
		t.Fatal("a routed member is the history of an anchor without a route")
	}
	if sameOwner(t, st, "r-missing", "r-copy", nil) || sameOwner(t, st, "r-anchor", "r-missing", nil) {
		t.Fatal("a missing anchor or member is history")
	}
}

// A member without a route and without a binding is the anchor's history when it is local or imported history, or has the surface of
// an anchor that has no route itself, and its user stamp is empty or names the anchor's owner. A stamped member is never the history of
// an anchor without a stamp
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
		{"u-alice", "u-alice"},      // a stamped row with itself
		{"u-plain", "u-free"},       // unstamped local history under an unstamped anchor
		{"u-alice", "u-free"},       // an unstamped member under a stamped anchor
		{"u-login", "u-alice"},      // the label of the sign-in the anchor's stamp names
		{"u-alice", "u-login"},      // the same two the other way round
		{"u-cron", "u-cron-next"},   // a surface that is no history, under an anchor of that surface without a route
		{"u-plain", "u-import"},     // a row an import made, whatever surface it has
		{"u-cron-routed", "u-free"}, // local history under a routed anchor
	} {
		if !sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s is not the history of the anchor %s", pair[1], pair[0])
		}
	}
	for _, pair := range [][2]string{
		{"u-plain", "u-alice"},           // an anchor without a stamp does not reach a stamped row
		{"u-bob", "u-alice"},             // another owner's stamp
		{"u-plain", "u-cron"},            // a surface that is no history, under an anchor of another surface
		{"u-cron-routed", "u-cron-next"}, // the same surface, but the anchor has a route
	} {
		if sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s is the history of the anchor %s", pair[1], pair[0])
		}
	}
}

// History-control bindings decide for a member without a route: a bound member is the anchor's history exactly when the two bindings
// name the same owner, whatever the row's label and stamp, and a bound anchor never reaches an unbound row, nor an unbound anchor a
// bound one. Under the owner rule a binding a sign-in stored agrees with the binding of the owner of this computer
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
			t.Errorf("%s, bound to the anchor's owner, is not its history", member)
		}
	}
	for _, pair := range [][2]string{{"b-anchor", "b-other"}, {"b-anchor", "b-free"}, {"b-anchor", "b-plain"}, {"b-plain", "b-same"},
		{"b-anchor", "b-login"}} {
		if sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s is the history of the anchor %s", pair[1], pair[0])
		}
	}
	rule := &authority.OwnerRule{HostSubject: "uid:7", LoginProviders: map[string]bool{"basic": true}}
	if !sameOwner(t, st, "b-anchor", "b-login", rule) || !sameOwner(t, st, "b-login", "b-anchor", rule) {
		t.Error("under the owner rule a sign-in's binding does not agree with the binding of the owner of this computer")
	}
	if sameOwner(t, st, "b-other", "b-login", rule) {
		t.Error("under the owner rule a sign-in's binding agrees with the binding of another account")
	}
}

// The delete walk takes a compression step only into history of the same owner: the continuation of an unstamped local session goes
// with it, and a continuation that carries another owner's stamp stays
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
		t.Fatalf("the walk from the first segment reached %v, %v", targets, err)
	}
	targets, err = deleteTargets(t.Context(), readDB(t, st), "w-foreign", nil)
	if err != nil || !slices.Equal(targets, []string{"w-foreign", "w-first", "w-second"}) {
		t.Fatalf("the walk from the stamped segment reached %v, %v", targets, err)
	}
}

// historyUnder authorizes a history edit of the session by the subject in the default profile under the owner rule, for a caller that
// may create sessions. native is the transport registry's answer, nil for a listing
func historyUnder(st *store, t *testing.T, session, subject string, native *bool, rule *authority.OwnerRule) (bool, error) {
	t.Helper()
	return bindings{st}.AuthorizeHistory(t.Context(), authority.HistoryCheck{Session: session, Profile: "default", Subject: subject,
		MayCreate: true, Native: native}, rule)
}

// Under the owner rule a row that a sign-in stamped and a binding that a sign-in stored belong to the owner of this computer: the claim
// check passes both without the transport registry and the authorization allows them, while another subject, and the owner without the
// rule, are refused. A claim reads the stamp of the row through the rule as well, and a refused claim binds nothing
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
			t.Fatalf("%s for the owner under the rule, without the registry: %v, %v", session, allowed, err)
		}
		refusedWith(t, second(historyUnder(st, t, session, "uid:8", nil, rule)), fault.ReasonPermissionDenied, session+" for another subject")
		refusedWith(t, second(historyUnder(st, t, session, "uid:7", nil, nil)), fault.ReasonPermissionDenied, session+" without the rule")
	}
	actor := authority.NewHistoryActor("default", "uid:7", true)
	claim := func(rule *authority.OwnerRule) error {
		return st.write(t.Context(), func(tx *sql.Tx) error {
			_, err := authorizeHistory(t.Context(), tx, actor, "o-login", true, rule)
			return err
		})
	}
	refusedWith(t, claim(nil), fault.ReasonPermissionDenied, "a claim of a row a sign-in stamped, without the rule")
	if n := readCount(t, st, `SELECT COUNT(*) FROM history_controls WHERE session_id = 'o-login'`); n != 0 {
		t.Fatal("a refused claim bound the session")
	}
	if err := claim(rule); err != nil {
		t.Fatalf("the owner's claim under the rule: %v", err)
	}
	if got := fencedText(t, st, `SELECT binding FROM history_controls WHERE session_id = 'o-login'`); got != authority.ControlBinding("default", "uid:7") {
		t.Fatalf("the claimed binding = %q", got)
	}
}

// A row that a desktop client stamped with the provider:user label of a sign-in belongs to the subject of that sign-in, also without a
// rule, and to no sign-in with an issuer, whose label would drop the issuer. A claim that another sign-in is refused writes no binding
// and leaves the row with its owner. The binding a claim stores is the compact JSON array of the profile and the subject with every
// character past ASCII escaped, which HistoryBinding returns byte for byte
func TestHistoryOfASignInLabelAndARefusedClaim(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	alice, bob := `auth:v1:["basic","","alice"]`, `auth:v1:["basic","","bob"]`
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('l-label', 'default', 'desktop', 'desktop', 'basic:alice', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at) VALUES ('l-subject', 'default', 'desktop', 'desktop', ?, 1)`, alice)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('l-free', 'default', 'tui', 'tui', 1)`)
	for _, session := range []string{"l-label", "l-subject"} {
		if allowed, err := historyUnder(st, t, session, alice, nil, nil); err != nil || !allowed {
			t.Fatalf("%s for its sign-in: %v, %v", session, allowed, err)
		}
		refusedWith(t, second(historyUnder(st, t, session, bob, nil, nil)), fault.ReasonPermissionDenied, session+" for another sign-in")
	}
	refusedWith(t, second(historyUnder(st, t, "l-label", `auth:v1:["basic","https://idp.example","alice"]`, nil, nil)),
		fault.ReasonPermissionDenied, "a sign-in with an issuer on the label that drops it")
	claim := func(session, subject string) error {
		return st.write(t.Context(), func(tx *sql.Tx) error {
			_, err := authorizeHistory(t.Context(), tx, authority.NewHistoryActor("default", subject, true), session, true, nil)
			return err
		})
	}
	refusedWith(t, claim("l-label", bob), fault.ReasonPermissionDenied, "a claim by another sign-in")
	if _, found, err := (bindings{st}).HistoryBinding(t.Context(), "l-label"); err != nil || found {
		t.Fatalf("a refused claim bound the session: %v, %v", found, err)
	}
	if allowed, err := historyUnder(st, t, "l-label", alice, nil, nil); err != nil || !allowed {
		t.Fatalf("the row after a refused claim, for its sign-in: %v, %v", allowed, err)
	}
	subject := "alice-\xc3\xa9"
	if err := claim("l-free", subject); err != nil {
		t.Fatalf("a claim of unstamped local history: %v", err)
	}
	want := `["default","alice-` + "\\" + `u00e9"]`
	if saved, found, err := (bindings{st}).HistoryBinding(t.Context(), "l-free"); err != nil || !found || saved != want ||
		saved != authority.ControlBinding("default", subject) {
		t.Fatalf("HistoryBinding = %q, %v, %v, want %q", saved, found, err, want)
	}
}

// Every label of a session that a user runs at this computer makes an unrouted row history, and so does the label of an import,
// whichever of the two labels of the row carries it. The unrouted row of an API session is no history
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
			t.Errorf("%s is history: %v, %v", id, allowed, err)
		}
	}
}

// A routed member carries the anchor's route only when each of its user stamp, session key and chat id is the anchor's as the rows
// store them: a stored empty value and an absent one are two values, so neither row is the history of the other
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
			t.Errorf("%s, which stores the anchor's route, is not the history of %s", pair[1], pair[0])
		}
	}
	for _, pair := range [][2]string{{"n-empty", "n-absent"}, {"n-absent", "n-empty"}, {"n-nochat", "n-emptychat"}, {"n-emptychat", "n-nochat"}} {
		if sameOwner(t, st, pair[0], pair[1], nil) {
			t.Errorf("%s is the history of %s, whose stored route differs in an absent value", pair[1], pair[0])
		}
	}
}

// A member without a route and without a binding whose user stamp names the anchor's owner under the owner rule is the anchor's history,
// and without the rule it is not, so the delete walk takes the continuation that a sign-in stamped only under the rule
func TestSameHistoryOwnerAgreesOnAStampUnderTheRule(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	rule := &authority.OwnerRule{HostSubject: "uid:7", LoginProviders: map[string]bool{"basic": true}}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, started_at, ended_at, end_reason)
		VALUES ('g-root', 'default', 'cli', 'cli', 'uid:7', 1, 2, ?)`, sessions.EndCompression)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, parent_session_id, relation, started_at)
		VALUES ('g-tip', 'default', 'cli', 'cli', 'basic:admin', 'g-root', ?, 2)`, sessions.RelationContinuation)
	if !sameOwner(t, st, "g-root", "g-tip", rule) || !sameOwner(t, st, "g-tip", "g-root", rule) {
		t.Error("under the rule a sign-in's stamp and the stamp of the owner of this computer do not name one owner")
	}
	if sameOwner(t, st, "g-root", "g-tip", nil) {
		t.Error("without the rule a sign-in's stamp names the owner of this computer")
	}
	targets, err := deleteTargets(t.Context(), readDB(t, st), "g-root", rule)
	if err != nil || !slices.Equal(targets, []string{"g-root", "g-tip"}) {
		t.Fatalf("the walk under the rule reached %v, %v", targets, err)
	}
	targets, err = deleteTargets(t.Context(), readDB(t, st), "g-root", nil)
	if err != nil || !slices.Equal(targets, []string{"g-root"}) {
		t.Fatalf("the walk without the rule reached %v, %v", targets, err)
	}
}
