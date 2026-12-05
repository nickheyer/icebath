package fsx

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// What the repair of a tree an elevated run left to the administrators plans to change: every entry the user lacks granted, folders first,
// and nothing granted to or through a link, below one, to a file of other names, to what the system places elsewhere or what is outside
func TestTheRepairPlansGrantsOfTheTreeAlone(t *testing.T) {
	sep := string(filepath.Separator)
	at := func(parts ...string) string { return sep + filepath.Join(parts...) }
	root, real := at("h"), at("real", "h")
	seen := []Seen{
		{Path: at("h", "b", "f"), Names: 1, Final: at("real", "h", "b", "f")},
		{Path: at("h"), Dir: true, Final: real},
		{Path: at("h", "a"), Dir: true, Final: at("real", "h", "a")},
		{Path: at("h", "a", "link"), Dir: true, Reparse: true},
		{Path: at("h", "a", "link", "x"), Names: 1},
		{Path: at("h", "b"), Dir: true, Granted: true, Final: at("real", "h", "b")},
		{Path: at("h", "c"), Names: 2, Final: at("real", "h", "c")},
		{Path: at("h", "d"), Dir: true, Final: at("other", "d")},
		{Path: at("h", "e"), Names: 1, Problem: "access is denied"},
		{Path: at("elsewhere", "z"), Names: 1},
		{Path: at("h", "B", "F2"), Names: 1, Final: at("REAL", "H", "b", "f2")},
	}
	plan := Plan(root, real, seen)
	want := []Grant{{Path: at("h"), Dir: true, Bounded: true}, {Path: at("h", "a"), Dir: true, Bounded: true}, {Path: at("h", "e")},
		{Path: at("h", "b", "f")}, {Path: at("h", "B", "F2")}}
	if !slices.Equal(plan.Grants, want) {
		t.Fatalf("plans the grants %+v; want %+v", plan.Grants, want)
	}
	if plan.Kept != 1 {
		t.Fatalf("keeps %d as the user's already; want 1", plan.Kept)
	}
	whys := map[string]string{
		at("h", "a", "link"):      "a link, a junction",
		at("h", "a", "link", "x"): "below " + at("h", "a", "link"),
		at("h", "c"):              "file with 2 hard links",
		at("h", "d"):              "places it at " + at("other", "d"),
		at("elsewhere", "z"):      "not in " + root,
	}
	if len(plan.Skips) != len(whys) {
		t.Fatalf("leaves %+v; want %d entries left", plan.Skips, len(whys))
	}
	for _, s := range plan.Skips {
		if want, ok := whys[s.Path]; !ok || !strings.Contains(s.Why, want) {
			t.Fatalf("leaves %s because %q; want it to say %q", s.Path, s.Why, want)
		}
	}
	// A tree with no link below a folder grants the folder unbounded, so the system may carry the grant down it
	plain := Plan(root, real, []Seen{{Path: at("h"), Dir: true, Final: real}, {Path: at("h", "f"), Names: 1}})
	if len(plain.Grants) != 2 || plain.Grants[0].Bounded {
		t.Fatalf("plans %+v for a tree with no link", plain.Grants)
	}
	if Remedy(root) == "" || !strings.Contains(Remedy(root), root) {
		t.Fatalf("the remedy %q names no folder", Remedy(root))
	}
}
