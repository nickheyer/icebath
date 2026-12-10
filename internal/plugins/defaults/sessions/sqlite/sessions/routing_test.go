package sessions

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// routesAre fails the test unless the scope holds exactly the routes
func routesAre(t *testing.T, st *store, scope string, want map[string]string) {
	t.Helper()
	got, err := st.Routes(t.Context(), scope)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("the routes of scope %q are %v, %v, want %v", scope, got, err, want)
	}
}

// routeTime returns the time the route in the scope was written
func routeTime(t *testing.T, st *store, scope, key string) float64 {
	t.Helper()
	var at float64
	if err := readDB(t, st).QueryRowContext(t.Context(), `SELECT updated_at FROM gateway_routing WHERE scope = ? AND session_key = ?`, scope,
		key).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// A saved route keeps the text as it was given and the last save wins, also for a text that names no session. Scopes keep apart. An
// empty key or entry writes nothing, and an entry that is not JSON is refused as invalid_params and writes nothing anywhere
func TestSetRouteKeepsTheTextAsGiven(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	odd := `{"session_id":"s1",  "z": 1, "a": [1,2]}`
	for _, route := range [][3]string{{"", "k1", odd}, {"", "k2", `{"session_id":"s2"}`}, {"", "k3", "[1,2]"}, {"", "k4", `{"a": 1}`},
		{"other", "k1", `{"session_id":"s-other"}`}, {"", "", `{"session_id":"s"}`}, {"", "empty", ""}} {
		if err := st.SetRoute(ctx, route[0], route[1], route[2]); err != nil {
			t.Fatalf("SetRoute(%q, %q, %q): %v", route[0], route[1], route[2], err)
		}
	}
	routesAre(t, st, "", map[string]string{"k1": odd, "k2": `{"session_id":"s2"}`, "k3": "[1,2]", "k4": `{"a": 1}`})
	routesAre(t, st, "other", map[string]string{"k1": `{"session_id":"s-other"}`})
	routesAre(t, st, "none", map[string]string{})
	if err := st.SetRoute(ctx, "", "k1", `{"session_id":"s1b","note":"later"}`); err != nil {
		t.Fatal(err)
	}
	deep := strings.Repeat("[", routeDepth) + strings.Repeat("]", routeDepth)
	for _, bad := range []string{"not json", "x{", "[" + deep + "]"} {
		if err := st.SetRoute(ctx, "", "k1", bad); !isInvalidEntry(err) {
			t.Fatalf("SetRoute of %.40q answered %v", bad, err)
		}
	}
	routesAre(t, st, "", map[string]string{"k1": `{"session_id":"s1b","note":"later"}`, "k2": `{"session_id":"s2"}`, "k3": "[1,2]",
		"k4": `{"a": 1}`})
	// An entry at the deepest nesting the store reads is kept as it was given
	if err := st.SetRoute(ctx, "deep", "k", deep); err != nil {
		t.Fatalf("SetRoute of the deepest entry: %v", err)
	}
	routesAre(t, st, "deep", map[string]string{"k": deep})
}

// A route save skips an entry that names a session a delete retired, for good, and one a sweep retired, until the retry horizon: the
// check, the single save and the whole-scope save agree, and the whole-scope save returns the keys it skipped
func TestRouteSavesSkipRetiredSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	r := routing{st}
	retiredMarker(t, st, "deleted", beyondHorizon(), false)
	retiredMarker(t, st, "swept", now(), true)
	retiredMarker(t, st, "aged", beyondHorizon(), true)
	for entry, want := range map[string]bool{`{"session_id":"deleted"}`: true, `{"session_id":"swept"}`: true, `{"session_id":"aged"}`: false,
		`{"session_id":"live"}`: false, `[1]`: false} {
		if got, err := r.RouteRetired(ctx, entry); err != nil || got != want {
			t.Fatalf("RouteRetired(%s) = %v, %v, want %v", entry, got, err, want)
		}
	}
	if _, err := r.RouteRetired(ctx, "nope"); !isInvalidEntry(err) {
		t.Fatalf("RouteRetired of a text that is not JSON answered %v", err)
	}
	for _, id := range []string{"deleted", "swept", "aged"} {
		if err := st.SetRoute(ctx, "", "agent:main:chatapp:dm:"+id, `{"session_id":"`+id+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	routesAre(t, st, "", map[string]string{"agent:main:chatapp:dm:aged": `{"session_id":"aged"}`})
	skipped, err := r.ReplaceRoutes(ctx, "z", map[string]string{"b": `{"session_id":"swept"}`, "a": `{"session_id":"deleted"}`,
		"live": `{"session_id":"live"}`, "plain": "[1]"})
	if err != nil || !slices.Equal(skipped, []string{"a", "b"}) {
		t.Fatalf("ReplaceRoutes skipped %v, %v, want [a b]", skipped, err)
	}
	routesAre(t, st, "z", map[string]string{"live": `{"session_id":"live"}`, "plain": "[1]"})
	// A route saved before its session was retired leaves the scope on the next save, also with its entry unchanged
	retiredMarker(t, st, "live", now(), false)
	if skipped, err := r.ReplaceRoutes(ctx, "z", map[string]string{"live": `{"session_id":"live"}`, "plain": "[1]"}); err != nil ||
		!slices.Equal(skipped, []string{"live"}) {
		t.Fatalf("ReplaceRoutes skipped %v, %v, want [live]", skipped, err)
	}
	routesAre(t, st, "z", map[string]string{"plain": "[1]"})
}

// A whole-scope save replaces only its own scope and writes only the difference: an unchanged route keeps its row and its time, a
// changed one is written again, a key the save does not send leaves, and no entries empties the scope. Pairs with an empty key or entry
// are dropped, and an entry that is not JSON refuses the whole save with nothing written
func TestReplaceRoutesWritesTheDifference(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	r := routing{st}
	if err := st.SetRoute(ctx, "q", "other", `{"session_id":"s-other"}`); err != nil {
		t.Fatal(err)
	}
	first := map[string]string{"same": `{"session_id":"s1"}`, "moved": `{"session_id":"s2"}`, "gone": `{"session_id":"s3"}`}
	if skipped, err := r.ReplaceRoutes(ctx, "r", first); err != nil || len(skipped) != 0 || skipped == nil {
		t.Fatalf("ReplaceRoutes skipped %#v, %v", skipped, err)
	}
	kept, moved := routeTime(t, st, "r", "same"), routeTime(t, st, "r", "moved")
	fencedExec(t, st, `UPDATE gateway_routing SET updated_at = updated_at - 100 WHERE scope = 'r'`)
	second := map[string]string{"same": `{"session_id":"s1"}`, "moved": `{"session_id":"s2b"}`, "new": `{"session_id":"s4"}`, "": "x",
		"blank": ""}
	if _, err := r.ReplaceRoutes(ctx, "r", second); err != nil {
		t.Fatal(err)
	}
	routesAre(t, st, "r", map[string]string{"same": `{"session_id":"s1"}`, "moved": `{"session_id":"s2b"}`, "new": `{"session_id":"s4"}`})
	if got := routeTime(t, st, "r", "same"); got != kept-100 {
		t.Fatalf("the unchanged route was written again: %v, want %v", got, kept-100)
	}
	if got := routeTime(t, st, "r", "moved"); got <= moved-100 {
		t.Fatalf("the changed route kept its old time %v", got)
	}
	if _, err := r.ReplaceRoutes(ctx, "r", map[string]string{"a": "x{", "b": `{"session_id":"s"}`}); !isInvalidEntry(err) {
		t.Fatalf("a save with an entry that is not JSON answered %v", err)
	}
	deeper := strings.Repeat(`{"a":`, routeDepth+1) + "1" + strings.Repeat("}", routeDepth+1)
	if _, err := r.ReplaceRoutes(ctx, "r", map[string]string{"a": deeper, "b": `{"session_id":"s"}`}); !isInvalidEntry(err) {
		t.Fatalf("a save with an entry nested deeper than the store reads answered %v", err)
	}
	routesAre(t, st, "r", map[string]string{"same": `{"session_id":"s1"}`, "moved": `{"session_id":"s2b"}`, "new": `{"session_id":"s4"}`})
	if _, err := r.ReplaceRoutes(ctx, "r", nil); err != nil {
		t.Fatal(err)
	}
	routesAre(t, st, "r", map[string]string{})
	routesAre(t, st, "q", map[string]string{"other": `{"session_id":"s-other"}`})
	// A save larger than one batch writes every route
	many := map[string]string{}
	for i := range saveBatch + 7 {
		many["key-"+strconv.Itoa(i)] = `{"session_id":"s-` + strconv.Itoa(i) + `"}`
	}
	if _, err := r.ReplaceRoutes(ctx, "big", many); err != nil {
		t.Fatal(err)
	}
	routesAre(t, st, "big", many)
}

// The entry of a session is found in any scope, parsed, the one written last first, and returned as a copy. An entry that is not an
// object, names the session as no text, or moved to another session is not found
func TestRouteForSearchesEveryScope(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	r := routing{st}
	for _, route := range [][3]string{{"", "bad", "[1,2]"}, {"launch", "k1", `{"session_id":"e1","suspended":true}`},
		{"profile", "k2", `{"session_id":"e2","origin":{"chat_id":"9"}}`}, {"", "k3", `{"session_id":5}`}} {
		if err := st.SetRoute(ctx, route[0], route[1], route[2]); err != nil {
			t.Fatal(err)
		}
	}
	found, err := r.RouteFor(ctx, "e2")
	if err != nil || !reflect.DeepEqual(found, map[string]any{"session_id": "e2", "origin": map[string]any{"chat_id": "9"}}) {
		t.Fatalf("RouteFor(e2) = %v, %v", found, err)
	}
	if found, err := r.RouteFor(ctx, "e1"); err != nil || found["suspended"] != true {
		t.Fatalf("RouteFor(e1) = %v, %v", found, err)
	}
	for _, missing := range []string{"none", "5", ""} {
		if found, err := r.RouteFor(ctx, missing); err != nil || found != nil {
			t.Fatalf("RouteFor(%q) = %v, %v", missing, found, err)
		}
	}
	found["origin"].(map[string]any)["chat_id"] = "changed"
	if again, err := r.RouteFor(ctx, "e2"); err != nil || again["origin"].(map[string]any)["chat_id"] != "9" {
		t.Fatalf("a change to a found entry reached the store: %v, %v", again, err)
	}
	if err := st.SetRoute(ctx, "launch", "k1", `{"session_id":"e1b"}`); err != nil {
		t.Fatal(err)
	}
	if found, err := r.RouteFor(ctx, "e1"); err != nil || found != nil {
		t.Fatalf("a moved entry still names its old session: %v, %v", found, err)
	}
	if err := st.SetRoute(ctx, "said", "k9", `{"session_id":"e2","said":1}`); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE gateway_routing SET updated_at = updated_at + 50 WHERE session_key = 'k9'`)
	if found, err := r.RouteFor(ctx, "e2"); err != nil || found["said"] != float64(1) {
		t.Fatalf("RouteFor(e2) = %v, %v, want the entry written last", found, err)
	}
}

// A sweep drops every route in any scope that names one of the sessions and returns the count, leaves the rest, and writes nothing when
// no route names them
func TestSweepRoutesDropsTheNamedRoutes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	r := routing{st}
	for _, route := range [][3]string{{"", "k1", `{"session_id":"s1"}`}, {"said", "k1", `{"session_id":"s1"}`},
		{"", "k2", `{"session_id":"s2"}`}, {"", "k3", `{"session_id":"s3"}`}} {
		if err := st.SetRoute(ctx, route[0], route[1], route[2]); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.SweepRoutes(ctx, []string{"s1", "s3", "s1", "", "gone"}); err != nil || n != 3 {
		t.Fatalf("SweepRoutes dropped %d, %v, want 3", n, err)
	}
	routesAre(t, st, "", map[string]string{"k2": `{"session_id":"s2"}`})
	routesAre(t, st, "said", map[string]string{})
	for _, ids := range [][]string{nil, {""}, {"gone"}} {
		if n, err := r.SweepRoutes(ctx, ids); err != nil || n != 0 {
			t.Fatalf("SweepRoutes(%v) dropped %d, %v", ids, n, err)
		}
	}
	// A route that a save pointed at a live session after it named the swept one stays: the sweep matches each route as it is stored
	if err := st.SetRoute(ctx, "said", "k1", `{"session_id":"dead"}`); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRoute(ctx, "said", "k1", `{"session_id":"live"}`); err != nil {
		t.Fatal(err)
	}
	if n, err := r.SweepRoutes(ctx, []string{"dead"}); err != nil || n != 0 {
		t.Fatalf("SweepRoutes of a route pointed elsewhere dropped %d, %v", n, err)
	}
	routesAre(t, st, "said", map[string]string{"k1": `{"session_id":"live"}`})
}
