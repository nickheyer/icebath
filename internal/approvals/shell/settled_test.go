package shell

import (
	"slices"
	"testing"
)

func TestSelfReferentialAssignmentsSettle(t *testing.T) {
	for _, cmd := range []string{
		"export PATH=/tmp/x:$PATH",
		`export PATH="$HOME/bin:$PATH"`,
	} {
		if got := New(cmd).Resolved(cmd); len(got) != 0 {
			t.Errorf("Resolved(%q) = %q, want empty", cmd, got)
		}
	}

	got := New("X=a:$X; $X").Resolved("X=a:$X; $X")
	if want := []string{"X=a:$X; a:"}; !slices.Equal(got, want) {
		t.Fatalf("Resolved(\"X=a:$X; $X\") = %q, want %q", got, want)
	}
	if again := New(got[0]).Resolved(got[0]); len(again) != 0 {
		t.Fatalf("Resolved(%q) = %q, want empty", got[0], again)
	}

	multi := New("X=1; X=a:$X; $X").Resolved("X=1; X=a:$X; $X")
	for _, want := range []string{"X=1; X=a:1; 1", "X=1; X=a:1; a:1"} {
		if !slices.Contains(multi, want) {
			t.Errorf("Resolved(\"X=1; X=a:$X; $X\") = %q, missing %q", multi, want)
		}
	}

	carried := ReadCarried("declare -x PATH=\"/usr/bin\"\n")
	cmd := "export PATH=/tmp/x:$PATH"
	withCarried := NewIn(cmd, carried).Resolved(cmd)
	if !slices.Contains(withCarried, "export PATH=/tmp/x:/usr/bin") {
		t.Fatalf("Resolved(%q) with carried PATH = %q, want export PATH=/tmp/x:/usr/bin", cmd, withCarried)
	}
	for _, copy := range withCarried {
		if further := NewIn(copy, carried).Resolved(copy); len(further) != 0 {
			t.Errorf("Resolved(%q) with carried PATH = %q, want empty", copy, further)
		}
	}

	if !New("$X").Expands("$X", map[string][]string{"X": {"a:$X"}}) {
		t.Error("Expands(\"$X\") with only self-referential value = false, want true")
	}
	if New("$X").Expands("$X", map[string][]string{"X": {"1", "a:$X"}}) {
		t.Error("Expands(\"$X\") with settled prior value = true, want false")
	}

	if vals, decided := settled("X", []string{"${X:-d}"}); len(vals) != 0 || decided {
		t.Errorf("settled(X, [${X:-d}]) = (%q, %v), want (nil, false)", vals, decided)
	}
	if got := prior("X", []string{"1", "a:$X"}); !slices.Equal(got, []string{"1"}) {
		t.Errorf("prior(X, [1 a:$X]) = %q, want [1]", got)
	}

	// Mutual self-reference resolves to a fixed point within 8 rounds.
	start := "A=x$B; B=y$A; $A"
	seen := map[string]bool{start: true}
	frontier := []string{start}
	rounds := 0
	for len(frontier) > 0 && rounds <= 8 {
		rounds++
		var next []string
		for _, text := range frontier {
			for _, copy := range New(text).Resolved(text) {
				if !seen[copy] {
					seen[copy] = true
					next = append(next, copy)
				}
			}
		}
		frontier = next
	}
	if len(frontier) > 0 || rounds > 8 {
		t.Errorf("mutual self-reference did not settle within 8 rounds (rounds=%d, remaining=%q)", rounds, frontier)
	}
}
