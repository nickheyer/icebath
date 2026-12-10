package sessions

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// receiptRow stores a local receipt under the creation id, whose session row the caller adds first, expecting the route and targeting
// the target, with the stored lineage text, nil for none
func receiptRow(t *testing.T, db *sql.DB, owner, route, target string, lineage any) {
	t.Helper()
	ledgerRun(t, db, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		lineage_json, created_at) VALUES (?, 'default', 'uid:7', ?, ?, ?, '{}', '{}', ?, 1)`, owner, "req-"+owner, route, target, lineage)
}

// laneText returns the one value the query reads as text, empty for NULL
func laneText(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var value sql.NullString
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&value); err != nil {
		t.Fatalf("%s %v: %v", query, args, err)
	}
	return value.String
}

// handedIn runs movedReceipts over the targets and handOff over the receipts it finds in one transaction, and returns what handOff
// returns
func handedIn(t *testing.T, db *sql.DB, targets []string) (map[string]authority.HandedOff, []string) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := movedReceipts(t.Context(), tx, targets)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	handed, touched, err := handOff(t.Context(), tx, moved)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return handed, touched
}

// A receipt is moved when a chat lane holds its current target: the row is keyed by another key than the route the receipt expects. A
// target on the receipt's own route, an unkeyed one, one keyed empty and a missing one are not, and only the current target counts. The
// chat app read is the surface of the row, and the source that made it when no surface took it up. Nil targets reads every receipt, an
// empty list reads nothing, and a list reads through idx_receipts_target, fresh and after ANALYZE, also with many receipts on one target
// (upstream test_local_receipt_target_lookup)
func TestMovedReceiptsFindTheTargetsALaneTook(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ctx := t.Context()
	chatRow(t, db, "head", map[string]any{"source": "tui", "surface": "discord", "session_key": "peer"})
	chatRow(t, db, "made", map[string]any{"source": "telegram", "session_key": "peer3"})
	chatRow(t, db, "other", map[string]any{"source": "tui", "surface": "telegram", "session_key": "peer2"})
	chatRow(t, db, "same", map[string]any{"source": "tui", "session_key": "local"})
	chatRow(t, db, "unrouted", map[string]any{"source": "tui"})
	chatRow(t, db, "blank", map[string]any{"source": "tui", "session_key": ""})
	for owner, target := range map[string]string{"owner": "head", "made-owner": "made", "same-owner": "same", "missing-owner": "gone",
		"unrouted-owner": "unrouted", "blank-owner": "blank"} {
		chatRow(t, db, owner, map[string]any{"source": "tui", "session_key": "local"})
		receiptRow(t, db, owner, "local", target, nil)
	}
	const crowd = 200
	for i := range crowd {
		owner := fmt.Sprintf("other-%d", i)
		chatRow(t, db, owner, map[string]any{"source": "tui"})
		receiptRow(t, db, owner, "local", "other", nil)
	}
	moved := func(targets []string) map[string]authority.HandedOff {
		t.Helper()
		got, err := movedReceipts(ctx, db, targets)
		if err != nil || got == nil {
			t.Fatalf("movedReceipts(%v) = %v, %v", targets, got, err)
		}
		return got
	}
	want := map[string]authority.HandedOff{"owner": {Row: "head", Source: "discord"}, "made-owner": {Row: "made", Source: "telegram"}}
	if got := moved([]string{"head", "made", "head"}); !maps.Equal(got, want) {
		t.Fatalf("the receipts of head and made are %v, want %v", got, want)
	}
	for _, targets := range [][]string{{"gone", "same", "unrouted", "blank"}, {}} {
		if got := moved(targets); len(got) != 0 {
			t.Fatalf("the receipts of %v are %v, want none", targets, got)
		}
	}
	if got := moved(nil); len(got) != crowd+2 || got["owner"] != want["owner"] || got["other-7"] != (authority.HandedOff{Row: "other",
		Source: "telegram"}) {
		t.Fatalf("every moved receipt reads %d receipts: %v", len(got), got["other-7"])
	}
	ledgerPlan(t, db, "idx_receipts_target", movedOf, `["head"]`)
	ledgerRun(t, db, `ANALYZE`)
	ledgerPlan(t, db, "idx_receipts_target", movedOf, `["head"]`)
	if got := moved([]string{"head"}); !maps.Equal(got, map[string]authority.HandedOff{"owner": want["owner"]}) {
		t.Fatalf("after ANALYZE the receipts of head are %v", got)
	}
	// A receipt whose target moved on is found by its new target only
	ledgerRun(t, db, `UPDATE session_receipts SET target_id = 'other' WHERE session_id = 'owner'`)
	if got := moved([]string{"head"}); len(got) != 0 {
		t.Fatalf("a receipt that moved on is still found by its old target: %v", got)
	}
	if got := moved([]string{"other"}); len(got) != crowd+1 || got["owner"] != (authority.HandedOff{Row: "other", Source: "telegram"}) {
		t.Fatalf("the receipts of other are %d, %v", len(got), got["owner"])
	}
}

// A hand-off gives the conversation's earlier segments the chat identity of the row the lane took, with the lane that holds that row
// as their surface, and leaves the row itself as it is. The title of the creation id moves to the head of the segment the lane
// continues, with its source and whether it is hidden, over a title of lower rank and never over one of equal or higher rank. The receipt
// goes with its segment list and its adoption binding, and every row the hand-off changed is returned (upstream
// test_release_handed_off_receipts_hands_the_conversation_to_the_lane,
// test_record_peer_with_ancestors_hands_a_moved_conversation_to_a_messaging_lane)
func TestHandOffMovesTheRestOfTheConversation(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	chatRow(t, db, "s0", map[string]any{"source": "tui", "session_key": "route-1", "chat_id": "s0", "user_id": "uid:7", "chat_type": "dm",
		"thread_id": "local", "title": "Trip plans", "title_source": sessions.TitleUser, "hidden": 1, "ended_at": 150.0,
		"end_reason": sessions.EndReset})
	chatRow(t, db, "s1", map[string]any{"source": "tui", "surface": "telegram", "parent_session_id": "s0", "session_key": "lane-key",
		"user_id": "u9", "chat_id": "42", "chat_type": "dm", "display_name": "Nine", "origin_json": `{"o":1}`, "transport_profile": "bot",
		"title": "Generated", "title_source": sessions.TitleLLM})
	receiptRow(t, db, "s0", "route-1", "s1", `["s0","s1"]`)
	ledgerRun(t, db, `INSERT INTO session_receipt_segments (segment_id, owner_id, position) VALUES ('s0', 's0', 0), ('s1', 's0', 1)`)
	ledgerRun(t, db, `INSERT INTO state_meta (key, value) VALUES (?, '{}')`, adoptedPrefix+"s0")
	handed, touched := handedIn(t, db, []string{"s1"})
	if !maps.Equal(handed, map[string]authority.HandedOff{"s0": {Row: "s1", Source: "telegram"}}) || !slices.Equal(touched, []string{"s0", "s1"}) {
		t.Fatalf("handOff = %v, %v", handed, touched)
	}
	row := `SELECT session_key || '|' || surface || '|' || user_id || '|' || chat_id || '|' || chat_type || '|' || COALESCE(thread_id, '-') ||
		'|' || display_name || '|' || origin_json || '|' || transport_profile FROM sessions WHERE id = ?`
	if got, want := laneText(t, db, row, "s0"), `lane-key|telegram|u9|42|dm|-|Nine|{"o":1}|bot`; got != want {
		t.Fatalf("the first segment carries %q, want %q", got, want)
	}
	for query, want := range map[string]string{
		`SELECT COALESCE(title, '-') FROM sessions WHERE id = 's0'`:                          "-",
		`SELECT title || '|' || title_source || '|' || hidden FROM sessions WHERE id = 's1'`: "Trip plans|user|1",
		`SELECT session_key FROM sessions WHERE id = 's1'`:                                   "lane-key",
		`SELECT COUNT(*) FROM session_receipts`:                                              "0",
		`SELECT COUNT(*) FROM session_receipt_segments`:                                      "0",
		`SELECT COUNT(*) FROM state_meta WHERE key = '` + adoptedPrefix + `s0'`:              "0",
	} {
		if got := laneText(t, db, query); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}

	// A head with a title of equal or higher rank keeps it, and the creation id keeps its own
	for i, titles := range [][4]string{{"Mine", sessions.TitleLLM, "Named", sessions.TitleUser},
		{"Mine 2", sessions.TitleLLM, "Also", sessions.TitleLLM}} {
		owner, head := fmt.Sprintf("k%d", i), fmt.Sprintf("k%d-head", i)
		chatRow(t, db, owner, map[string]any{"source": "tui", "session_key": "route-k", "title": titles[0], "title_source": titles[1],
			"ended_at": 150.0, "end_reason": sessions.EndReset})
		chatRow(t, db, head, map[string]any{"source": "tui", "surface": "telegram", "parent_session_id": owner, "session_key": "lane-k" + owner,
			"title": titles[2], "title_source": titles[3]})
		receiptRow(t, db, owner, "route-k", head, fmt.Sprintf(`["%s","%s"]`, owner, head))
		if handed, _ := handedIn(t, db, []string{head}); len(handed) != 1 {
			t.Fatalf("the receipt of %s was not handed off: %v", owner, handed)
		}
		if got := laneText(t, db, `SELECT title FROM sessions WHERE id = ?`, head); got != titles[2] {
			t.Fatalf("the head %s holds %q, want its own %q", head, got, titles[2])
		}
		if got := laneText(t, db, `SELECT title FROM sessions WHERE id = ?`, owner); got != titles[0] {
			t.Fatalf("the creation id %s holds %q, want %q", owner, got, titles[0])
		}
	}

	// A title stored without a source ranks as a person's and moves over a model's
	chatRow(t, db, "n0", map[string]any{"source": "tui", "session_key": "route-n", "title": "Notes", "ended_at": 150.0,
		"end_reason": sessions.EndReset})
	chatRow(t, db, "n1", map[string]any{"source": "tui", "surface": "telegram", "parent_session_id": "n0", "session_key": "lane-n",
		"title": "Model words", "title_source": sessions.TitleLLM})
	receiptRow(t, db, "n0", "route-n", "n1", `["n0","n1"]`)
	handedIn(t, db, []string{"n1"})
	if got := laneText(t, db, `SELECT title || '|' || COALESCE(title_source, 'none') FROM sessions WHERE id = 'n1'`); got != "Notes|none" {
		t.Fatalf("a title without a source left the head with %q", got)
	}
}

// The head of the segment a lane continues is found back from the target through the sessions a summary ended, and a session that a
// reset ended stops the walk. The segments before the head take the lane's identity too, and the target keeps its own title. A receipt
// that stores no lineage hands off its creation id alone, and one whose lineage is no list of session ids stays as it is with its rows
// (upstream _segment_root, hand_off_conversations)
func TestHandOffFindsTheHeadAndSkipsBrokenLineages(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	chatRow(t, db, "r0", map[string]any{"source": "tui", "session_key": "route-r", "title": "Road", "title_source": sessions.TitleUser,
		"ended_at": 150.0, "end_reason": sessions.EndReset})
	chatRow(t, db, "r1", map[string]any{"source": "tui", "parent_session_id": "r0", "session_key": "route-r", "ended_at": 160.0,
		"end_reason": sessions.EndCompression})
	chatRow(t, db, "r2", map[string]any{"source": "tui", "surface": "telegram", "parent_session_id": "r1", "relation": "continuation",
		"session_key": "lane-r", "title": "Auto", "title_source": sessions.TitleDerived})
	receiptRow(t, db, "r0", "route-r", "r2", `["r0","r1","r2"]`)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		segments []string
		target   string
		want     string
	}{{[]string{"r0", "r1", "r2"}, "r2", "r1"}, {[]string{"r0", "r1", "r2"}, "r1", "r1"}, {[]string{"r0", "r1"}, "x", "x"},
		{[]string{"gone", "r1", "r2"}, "r2", "r1"}, {[]string{"r1", "r2"}, "r2", "r1"}} {
		head, err := segmentRoot(t.Context(), tx, step.segments, step.target)
		if err != nil || head != step.want {
			tx.Rollback()
			t.Fatalf("segmentRoot(%v, %s) = %q, %v, want %q", step.segments, step.target, head, err, step.want)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if handed, touched := handedIn(t, db, nil); len(handed) != 1 || !slices.Equal(touched, []string{"r0", "r1", "r2"}) {
		t.Fatalf("handOff = %v, %v", handed, touched)
	}
	for query, want := range map[string]string{
		`SELECT title FROM sessions WHERE id = 'r1'`:                         "Road",
		`SELECT title FROM sessions WHERE id = 'r2'`:                         "Auto",
		`SELECT COALESCE(title, '-') FROM sessions WHERE id = 'r0'`:          "-",
		`SELECT session_key || '|' || surface FROM sessions WHERE id = 'r0'`: "lane-r|telegram",
		`SELECT session_key || '|' || surface FROM sessions WHERE id = 'r1'`: "lane-r|telegram",
	} {
		if got := laneText(t, db, query); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}

	chatRow(t, db, "lane", map[string]any{"source": "tui", "surface": "discord", "session_key": "lane-b"})
	for owner, lineage := range map[string]string{"b-null": `null`, "b-object": `{"a":1}`, "b-number": `["b-number",7]`, "b-text": `not json`} {
		chatRow(t, db, owner, map[string]any{"source": "tui", "session_key": "route-" + owner})
		receiptRow(t, db, owner, "route-"+owner, "lane", lineage)
	}
	chatRow(t, db, "p0", map[string]any{"source": "tui", "session_key": "route-p0", "title": "Plain", "title_source": sessions.TitleUser})
	receiptRow(t, db, "p0", "route-p0", "lane", nil)
	handed, touched := handedIn(t, db, []string{"lane"})
	if !maps.Equal(handed, map[string]authority.HandedOff{"p0": {Row: "lane", Source: "discord"}}) || !slices.Equal(touched, []string{"lane", "p0"}) {
		t.Fatalf("handOff = %v, %v", handed, touched)
	}
	// The target outside the creation id's lineage is the head, so the title moves to it
	if got := laneText(t, db, `SELECT session_key || '|' || COALESCE(title, '-') FROM sessions WHERE id = 'p0'`); got != "lane-b|-" {
		t.Fatalf("the creation id without a lineage reads %q", got)
	}
	if got := laneText(t, db, `SELECT title FROM sessions WHERE id = 'lane'`); got != "Plain" {
		t.Fatalf("the target the lane holds is titled %q, want the conversation's title", got)
	}
	for _, owner := range []string{"b-null", "b-object", "b-number", "b-text"} {
		if got := laneText(t, db, `SELECT session_key FROM sessions WHERE id = ?`, owner); got != "route-"+owner {
			t.Fatalf("a broken lineage moved %s to %q", owner, got)
		}
	}
	if n := ledgerCount(t, db, `SELECT COUNT(*) FROM session_receipts`); n != 4 {
		t.Fatalf("%d receipts are left, want the four with a broken lineage", n)
	}
}

// A title a person set ranks above one a model wrote, which ranks above a derived one and any other source, and a title stored without a
// source ranks as a person's
func TestTitleRankOrdersTheSources(t *testing.T) {
	t.Parallel()
	for source, want := range map[sql.NullString]int{
		{}: 2, {String: sessions.TitleUser, Valid: true}: 2, {String: sessions.TitleLLM, Valid: true}: 1,
		{String: sessions.TitleDerived, Valid: true}: 0, {String: "imported", Valid: true}: 0,
	} {
		if got := titleRank(source); got != want {
			t.Fatalf("titleRank(%v) = %d, want %d", source, got, want)
		}
	}
}
