package pasted

import (
	"strings"
	"testing"
)

// Five lines of pasted text, enough to fold into a chip at the default limits
const fivePasted = "The quick brown fox jumps over\nthe lazy dog again and again\nline three\nline four\nthe very last line of it"

// The chip label for fivePasted, with its line and character counts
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
			t.Errorf("%q at %d lines and %d characters folds %v, want %v", step.text[:min(len(step.text), 20)], step.lines, step.chars, got,
				step.folds)
		}
	}
	if got := Clean("a\nb\n\n\n"); got != "a\nb" {
		t.Errorf("the line breaks at the end were kept: %q", got)
	}
	if got := Clean("\n\n"); got != "\n\n" {
		t.Errorf("a paste with nothing but line breaks was emptied: %q", got)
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
			t.Errorf("%q is labelled %q, want %q", text[:min(len(text), 20)], got, want)
		}
		if !labelPattern.MatchString(Label(text, 0)) {
			t.Errorf("the paste label for %q does not match the label pattern", text[:min(len(text), 20)])
		}
	}
	// A number above 1 goes after the counts, and a number of 0 or 1 is left out
	if got, want := Label(fivePasted, 2), "[[ [5 lines · 105 characters #2] ]]"; got != want || !labelPattern.MatchString(got) {
		t.Errorf("the second label is %q, want %q", got, want)
	}
	if got := Label(fivePasted, 1); got != fiveLabel {
		t.Errorf("the label numbered 1 is %q, want %q", got, fiveLabel)
	}
}

func TestExpand(t *testing.T) {
	other := Label("x\ny\nz\nw\nv", 0)
	pastes := []Folded{{Label: fiveLabel, Text: fivePasted}, {Label: other, Text: "see " + fiveLabel}}
	// Each label goes back to its paste in one pass, so the label inside the second paste stays a label
	if got, want := Expand(other+" and "+fiveLabel, pastes), "see "+fiveLabel+" and "+fivePasted; got != want {
		t.Errorf("expanded into %q, want %q", got, want)
	}
	if got := Expand("keep "+fiveLabel, nil); got != "keep "+fiveLabel {
		t.Errorf("a label with no paste given was expanded into %q", got)
	}
	if got := Expand("abc", []Folded{{Text: "x"}}); got != "abc" {
		t.Errorf("an empty label was expanded into %q", got)
	}
	// Expanding the pastes that Unfolded finds gives back the message as sent
	shown := "look at " + fiveLabel + " and " + other
	sent := "look at " + fivePasted + " and x\ny\nz\nw\nv"
	if found, ok := Unfolded(shown, sent); !ok || Expand(shown, found) != sent {
		t.Errorf("read back %+v, %v, expanding into %q", found, ok, Expand(shown, found))
	}
}

func TestUnfolded(t *testing.T) {
	shown := "look at " + fiveLabel + " and say"
	if pastes, ok := Unfolded(shown, "look at "+fivePasted+" and say"); !ok || len(pastes) != 1 || pastes[0].Text != fivePasted {
		t.Fatalf("read back %+v, %v", pastes, ok)
	}
	// A paste that contains the text between two labels still comes back in full
	tricky := "one and two\nthree\nfour\nfive\nsix and"
	both := Label(tricky, 0) + " and " + Label("x\ny\nz\nw\nv", 0)
	if pastes, ok := Unfolded(both, tricky+" and x\ny\nz\nw\nv"); !ok || len(pastes) != 2 || pastes[0].Text != tricky {
		t.Fatalf("read back %+v, %v", pastes, ok)
	}
	// A short paste with a long paste's label in its text comes back by its own line count
	quoted := "see " + fiveLabel + "\na\nb\nc\nd"
	if pastes, ok := Unfolded("x "+Label(quoted, 0)+" y", "x "+quoted+" y"); !ok || len(pastes) != 1 || pastes[0].Text != quoted {
		t.Fatalf("read back %+v, %v", pastes, ok)
	}
	// A one-character paste comes back by its singular count
	if pastes, ok := Unfolded("a "+Label(" ", 0)+" b", "a "+" "+" b"); !ok || len(pastes) != 1 || pastes[0].Text != " " {
		t.Fatalf("read back %+v, %v", pastes, ok)
	}
	for _, sent := range []string{"", "look at something else and say", "look at " + fivePasted, "say look at " + fivePasted + " and say"} {
		if _, ok := Unfolded(shown, sent); ok {
			t.Errorf("%q was read as the message typed", sent)
		}
	}
	if _, ok := Unfolded("no label here", "no label here"); ok {
		t.Error("a message with no chip was read as one")
	}
}
