package pasted

import (
	"slices"
	"strings"
	"testing"
)

// fivePasted is a five-line paste exceeding the default folding threshold.
const fivePasted = "The quick brown fox jumps over\nthe lazy dog again and again\nline three\nline four\nthe very last line of it"

// fiveLabel is the chip label generated for fivePasted.
const fiveLabel = "[[ [5 lines · 105 characters] ]]"

func TestWhatFolds(t *testing.T) {
	for _, step := range []struct {
		text         string
		lines, chars int
		folds        bool
	}{
		{"one\ntwo\nthree\nfour", 5, 2000, false},
		{"one\ntwo\nthree\nfour\nfive", 5, 2000, true},
		{strings.Repeat("x", 1999), 5, 2000, false},
		{strings.Repeat("x", 2000), 5, 2000, true},
		{strings.Repeat("é", 2000), 5, 2000, true},
		{"one\ntwo\nthree\nfour\nfive", 0, 0, false},
		{strings.Repeat("x\n", 50), 0, 2000, false},
	} {
		if got := Folds(step.text, step.lines, step.chars); got != step.folds {
			t.Errorf("Folds(%q, %d, %d) = %v, want %v", step.text[:min(len(step.text), 20)], step.lines, step.chars, got,
				step.folds)
		}
	}
	if got := Clean("a\nb\n\n\n"); got != "a\nb" {
		t.Errorf("Clean trailing newlines = %q, want %q", got, "a\nb")
	}
	if got := Clean("\n\n"); got != "\n\n" {
		t.Errorf("Clean newline-only input = %q, want %q", got, "\n\n")
	}
}

func TestLabel(t *testing.T) {
	for text, want := range map[string]string{
		fivePasted:                            fiveLabel,
		"one\ntwo\nthree\nfour\nfive":         "[[ one two three four five [5 lines] ]]",
		"a single long line":                  "[[ a single long line [1 line] ]]",
		"\n\n":                                "[[ [3 lines · 2 characters] ]]",
		" ":                                   "[[ [1 line · 1 character] ]]",
		"x]]y\nb\nc\nd\ne":                    "[[ x] ]y b c d e [5 lines] ]]",
		strings.Repeat("row\n", 1499) + "row": "[[ [1.5k lines · 5999 characters] ]]",
	} {
		if got := Label(text, 0); got != want {
			t.Errorf("Label(%q, 0) = %q, want %q", text[:min(len(text), 20)], got, want)
		}
		if !labelPattern().MatchString(Label(text, 0)) {
			t.Errorf("Label(%q, 0) did not match labelPattern", text[:min(len(text), 20)])
		}
	}
	// Indices above 1 append #n; 0 and 1 omit the suffix.
	if got, want := Label(fivePasted, 2), "[[ [5 lines · 105 characters #2] ]]"; got != want || !labelPattern().MatchString(got) {
		t.Errorf("Label(..., 2) = %q, want %q", got, want)
	}
	if got := Label(fivePasted, 1); got != fiveLabel {
		t.Errorf("Label(..., 1) = %q, want %q", got, fiveLabel)
	}
}

func TestExpand(t *testing.T) {
	other := Label("x\ny\nz\nw\nv", 0)
	pastes := []Folded{{Label: fiveLabel, Text: fivePasted}, {Label: other, Text: "see " + fiveLabel}}
	// Expand replaces labels in a single pass, so labels inside pasted text remain unexpanded.
	if got, want := Expand(other+" and "+fiveLabel, pastes), "see "+fiveLabel+" and "+fivePasted; got != want {
		t.Errorf("Expand() = %q, want %q", got, want)
	}
	if got := Expand("keep "+fiveLabel, nil); got != "keep "+fiveLabel {
		t.Errorf("Expand() with nil pastes = %q", got)
	}
	if got := Expand("abc", []Folded{{Text: "x"}}); got != "abc" {
		t.Errorf("Expand() with empty label = %q", got)
	}
	// Expanding recovered Unfolded pastes reconstructs the sent message.
	shown := "look at " + fiveLabel + " and " + other
	sent := "look at " + fivePasted + " and x\ny\nz\nw\nv"
	if found, ok := Unfolded(shown, sent); !ok || Expand(shown, found) != sent {
		t.Errorf("Unfolded() = %+v, %v; Expand() = %q", found, ok, Expand(shown, found))
	}
}

func TestUnfolded(t *testing.T) {
	shown := "look at " + fiveLabel + " and say"
	if pastes, ok := Unfolded(shown, "look at "+fivePasted+" and say"); !ok || len(pastes) != 1 || pastes[0].Text != fivePasted {
		t.Fatalf("Unfolded() = %+v, %v", pastes, ok)
	}
	// Recover a paste with text containing the literal separator between two labels.
	tricky := "one and two\nthree\nfour\nfive\nsix and"
	both := Label(tricky, 0) + " and " + Label("x\ny\nz\nw\nv", 0)
	if pastes, ok := Unfolded(both, tricky+" and x\ny\nz\nw\nv"); !ok || len(pastes) != 2 || pastes[0].Text != tricky {
		t.Fatalf("Unfolded() = %+v, %v", pastes, ok)
	}
	// Recover a short paste that embeds a long-paste label using its own line count.
	quoted := "see " + fiveLabel + "\na\nb\nc\nd"
	if pastes, ok := Unfolded("x "+Label(quoted, 0)+" y", "x "+quoted+" y"); !ok || len(pastes) != 1 || pastes[0].Text != quoted {
		t.Fatalf("Unfolded() = %+v, %v", pastes, ok)
	}
	// Recover a single-character paste using singular count wording.
	if pastes, ok := Unfolded("a "+Label(" ", 0)+" b", "a "+" "+" b"); !ok || len(pastes) != 1 || pastes[0].Text != " " {
		t.Fatalf("Unfolded() = %+v, %v", pastes, ok)
	}
	for _, sent := range []string{"", "look at something else and say", "look at " + fivePasted, "say look at " + fivePasted + " and say"} {
		if _, ok := Unfolded(shown, sent); ok {
			t.Errorf("Unfolded(%q) unexpectedly matched", sent)
		}
	}
	if _, ok := Unfolded("no label here", "no label here"); ok {
		t.Error("expected false when message contains no chip label")
	}
}

func TestUnfoldedBoundsBacktrackingAndLabels(t *testing.T) {
	unit := Label("a", 0)
	// 40 inline labels separated by single spaces with 8-space runs in sent and a non-matching last paste.
	const count = 40
	shownParts := slices.Repeat([]string{unit}, count)
	sentParts := slices.Repeat([]string{"a"}, count)
	sentParts[count-1] = "mismatch"
	if _, ok := Unfolded(strings.Join(shownParts, " "), strings.Join(sentParts, strings.Repeat(" ", 8))); ok {
		t.Fatal("Unfolded() unexpectedly matched when the final paste does not match")
	}
	// Up to maxLabels chip labels are accepted, and more than maxLabels are refused.
	fitShown := strings.Join(slices.Repeat([]string{unit}, maxLabels), " ")
	fitSent := strings.Join(slices.Repeat([]string{"a"}, maxLabels), " ")
	if pastes, ok := Unfolded(fitShown, fitSent); !ok || len(pastes) != maxLabels {
		t.Fatalf("Unfolded(%d labels) = %d, %v, want %d, true", maxLabels, len(pastes), ok, maxLabels)
	}
	overShown := fitShown + " " + unit
	overSent := fitSent + " a"
	if _, ok := Unfolded(overShown, overSent); ok {
		t.Fatalf("Unfolded(%d labels) unexpectedly succeeded past limit %d", maxLabels+1, maxLabels)
	}
}
