package display_test

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

// TestFlag verifies boolean switch parsing, toggling, whitespace trimming, and invalid input handling.
func TestFlag(t *testing.T) {
	cases := []struct {
		word string
		now  bool
		want bool
		ok   bool
	}{
		{"", false, true, true},
		{"", true, false, true},
		{"toggle", true, false, true},
		{"  TOGGLE  ", false, true, true},
		{"on", false, true, true},
		{"yes", false, true, true},
		{"true", false, true, true},
		{"show", false, true, true},
		{"off", true, false, true},
		{"no", true, false, true},
		{"false", true, false, true},
		{"hide", true, false, true},
		{" ON ", false, true, true},
		{"status", true, true, false},
		{"maybe", false, false, false},
	}
	for _, tc := range cases {
		got, ok := display.Flag(tc.word, tc.now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Flag(%q, %v) = (%v, %v), want (%v, %v)", tc.word, tc.now, got, ok, tc.want, tc.ok)
		}
	}
}

// TestMouse verifies /mouse argument parsing, toggling, synonyms, and completion word validity.
func TestMouse(t *testing.T) {
	for _, word := range display.MouseWords {
		if _, ok := display.Mouse(word, display.MouseClicks); !ok {
			t.Errorf("MouseWords entry %q rejected by Mouse", word)
		}
	}
	cases := []struct {
		word, now, want string
		ok              bool
	}{
		{"", display.MouseAll, display.MouseOff, true},
		{"", display.MouseClicks, display.MouseOff, true},
		{"", display.MouseOff, display.MouseAll, true},
		{"toggle", display.MouseAll, display.MouseOff, true},
		{"toggle", display.MouseOff, display.MouseAll, true},
		{"all", display.MouseOff, display.MouseAll, true},
		{"any", display.MouseOff, display.MouseAll, true},
		{"full", display.MouseOff, display.MouseAll, true},
		{"on", display.MouseOff, display.MouseAll, true},
		{"button", display.MouseOff, display.MouseClicks, true},
		{"buttons", display.MouseOff, display.MouseClicks, true},
		{"click", display.MouseOff, display.MouseClicks, true},
		{"clicks", display.MouseOff, display.MouseClicks, true},
		{"scroll", display.MouseOff, display.MouseClicks, true},
		{"  Wheel ", display.MouseOff, display.MouseClicks, true},
		{"off", display.MouseAll, display.MouseOff, true},
		{"drag", display.MouseClicks, display.MouseClicks, false},
	}
	for _, tc := range cases {
		got, ok := display.Mouse(tc.word, tc.now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Mouse(%q, %q) = (%q, %v), want (%q, %v)", tc.word, tc.now, got, ok, tc.want, tc.ok)
		}
	}
}

// TestStatusBar verifies /statusbar argument parsing, toggling, and completion word validity.
func TestStatusBar(t *testing.T) {
	for _, word := range display.StatusWords {
		if _, ok := display.StatusBar(word, display.StatusTop); !ok {
			t.Errorf("StatusWords entry %q rejected by StatusBar", word)
		}
	}
	cases := []struct {
		word, now, want string
		ok              bool
	}{
		{"", display.StatusBottom, display.StatusOff, true},
		{"", display.StatusTop, display.StatusOff, true},
		{"", display.StatusOff, display.StatusTop, true},
		{"toggle", display.StatusOff, display.StatusTop, true},
		{"on", display.StatusOff, display.StatusTop, true},
		{"top", display.StatusBottom, display.StatusTop, true},
		{"  BOTTOM ", display.StatusTop, display.StatusBottom, true},
		{"off", display.StatusTop, display.StatusOff, true},
		{"left", display.StatusBottom, display.StatusBottom, false},
	}
	for _, tc := range cases {
		got, ok := display.StatusBar(tc.word, tc.now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("StatusBar(%q, %q) = (%q, %v), want (%q, %v)", tc.word, tc.now, got, ok, tc.want, tc.ok)
		}
	}
}

// TestDensity verifies /density argument parsing, toggling, and rejection of unknown modes.
func TestDensity(t *testing.T) {
	cases := []struct {
		word, now, want string
		ok              bool
	}{
		{"", "", display.DensityCompact, true},
		{"", display.DensityComfortable, display.DensityCompact, true},
		{"", display.DensityCompact, display.DensityComfortable, true},
		{"", display.DensityDense, display.DensityComfortable, true},
		{"toggle", display.DensityCompact, display.DensityComfortable, true},
		{"on", display.DensityComfortable, display.DensityCompact, true},
		{"off", display.DensityCompact, display.DensityComfortable, true},
		{"comfortable", display.DensityCompact, display.DensityComfortable, true},
		{"compact", display.DensityComfortable, display.DensityCompact, true},
		{"  DENSE ", display.DensityComfortable, display.DensityDense, true},
		{"wide", display.DensityDense, display.DensityDense, false},
	}
	for _, tc := range cases {
		got, ok := display.Density(tc.word, tc.now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Density(%q, %q) = (%q, %v), want (%q, %v)", tc.word, tc.now, got, ok, tc.want, tc.ok)
		}
	}
}

// TestProgressAndIndicator verifies empty cycling and explicit mode validation for Progress and Indicator.
func TestProgressAndIndicator(t *testing.T) {
	progressCycle := []string{display.ProgressNew, display.ProgressAll, display.ProgressVerbose, display.ProgressOff}
	now := display.ProgressOff
	for _, want := range progressCycle {
		got, ok := display.Progress("", now)
		if !ok || got != want {
			t.Fatalf("Progress(%q, %q) = (%q, %v), want (%q, true)", "", now, got, ok, want)
		}
		now = got
	}
	if got, ok := display.Progress("", "unknown"); !ok || got != display.Progresses[0] {
		t.Errorf("Progress(%q, %q) = (%q, %v), want (%q, true)", "", "unknown", got, ok, display.Progresses[0])
	}
	if got, ok := display.Progress("  VERBOSE ", display.ProgressOff); !ok || got != display.ProgressVerbose {
		t.Errorf("Progress verbose = (%q, %v), want (%q, true)", got, ok, display.ProgressVerbose)
	}
	if got, ok := display.Progress("debug", display.ProgressAll); ok || got != display.ProgressAll {
		t.Errorf("Progress invalid = (%q, %v), want (%q, false)", got, ok, display.ProgressAll)
	}

	indicatorCycle := []string{display.IndicatorEmoji, display.IndicatorASCII, display.IndicatorUnicode}
	now = display.IndicatorUnicode
	for _, want := range indicatorCycle {
		got, ok := display.Indicator("", now)
		if !ok || got != want {
			t.Fatalf("Indicator(%q, %q) = (%q, %v), want (%q, true)", "", now, got, ok, want)
		}
		now = got
	}
	if got, ok := display.Indicator("", "unknown"); !ok || got != display.Indicators[0] {
		t.Errorf("Indicator(%q, %q) = (%q, %v), want (%q, true)", "", "unknown", got, ok, display.Indicators[0])
	}
	if got, ok := display.Indicator("  ASCII ", display.IndicatorUnicode); !ok || got != display.IndicatorASCII {
		t.Errorf("Indicator ascii = (%q, %v), want (%q, true)", got, ok, display.IndicatorASCII)
	}
	if got, ok := display.Indicator("dots", display.IndicatorEmoji); ok || got != display.IndicatorEmoji {
		t.Errorf("Indicator invalid = (%q, %v), want (%q, false)", got, ok, display.IndicatorEmoji)
	}
}

// TestDetail verifies /detail argument parsing for presets, --session scope, ordering, and invalid arguments.
func TestDetail(t *testing.T) {
	cases := []struct {
		words   string
		level   string
		session bool
		ok      bool
	}{
		{"", "", false, true},
		{display.SessionScope, "", true, true},
		{"minimal", display.DetailMinimal, false, true},
		{"everything --session", display.DetailEverything, true, true},
		{"  --session   DETAILED  ", display.DetailDetailed, true, true},
		{"normal minimal", "", false, false},
		{"loud", "", false, false},
		{"--other", "", false, false},
	}
	for _, tc := range cases {
		level, session, ok := display.Detail(tc.words)
		if level != tc.level || session != tc.session || ok != tc.ok {
			t.Errorf("Detail(%q) = (%q, %v, %v), want (%q, %v, %v)", tc.words, level, session, ok, tc.level, tc.session, tc.ok)
		}
	}
}

// TestFocus verifies /verbose focus argument parsing, fallback mode normalization, and status/toggle phrasing.
func TestFocus(t *testing.T) {
	for _, word := range display.FocusWords {
		if action, _ := display.Focus(word, false); action == display.FocusUsage {
			t.Errorf("FocusWords entry %q returned FocusUsage", word)
		}
	}
	cases := []struct {
		word   string
		now    bool
		action display.FocusAction
		on     bool
	}{
		{"", false, display.FocusSet, true},
		{"", true, display.FocusSet, false},
		{"toggle", true, display.FocusSet, false},
		{"status", true, display.FocusStatus, false},
		{"show", false, display.FocusStatus, false},
		{"?", false, display.FocusStatus, false},
		{"on", false, display.FocusSet, true},
		{"enable", false, display.FocusSet, true},
		{"enabled", false, display.FocusSet, true},
		{"true", false, display.FocusSet, true},
		{"yes", false, display.FocusSet, true},
		{"1", false, display.FocusSet, true},
		{"off", true, display.FocusSet, false},
		{"disable", true, display.FocusSet, false},
		{"disabled", true, display.FocusSet, false},
		{"false", true, display.FocusSet, false},
		{"no", true, display.FocusSet, false},
		{"  0 ", true, display.FocusSet, false},
		{"maybe", false, display.FocusUsage, false},
	}
	for _, tc := range cases {
		action, on := display.Focus(tc.word, tc.now)
		if action != tc.action || on != tc.on {
			t.Errorf("Focus(%q, %v) = (%v, %v), want (%v, %v)", tc.word, tc.now, action, on, tc.action, tc.on)
		}
	}

	if got := display.ProgressOf("  NEW ", display.ProgressAll); got != display.ProgressNew {
		t.Errorf("ProgressOf = %q, want %q", got, display.ProgressNew)
	}
	if got := display.ProgressOf("bogus", display.ProgressAll); got != display.ProgressAll {
		t.Errorf("ProgressOf fallback = %q, want %q", got, display.ProgressAll)
	}
	if said := display.FocusSaid(true, display.ProgressNew); !strings.Contains(said, "restores tool lines: new.") {
		t.Errorf("FocusSaid(true, new) = %q", said)
	}
	if said := display.FocusSaid(false, "invalid"); !strings.Contains(said, "Tool lines: all.") {
		t.Errorf("FocusSaid(false, invalid) = %q", said)
	}
	if toggled := display.FocusToggled(true, display.ProgressNew); !strings.Contains(toggled, "Focus view is on") {
		t.Errorf("FocusToggled(true) = %q", toggled)
	}
	if toggled := display.FocusToggled(false, "invalid"); !strings.Contains(toggled, "Tool lines: all.") {
		t.Errorf("FocusToggled(false, invalid) = %q", toggled)
	}
}
