package cua

import (
	"encoding/base64"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// TestScreenshotMetricsReadOnlyHeaders verifies that screenshots with boxes that make the AVIF reader panic keep the dimensions the driver
// reported, and that a PNG reports the size its header declares.
func TestScreenshotMetricsReadOnlyHeaders(t *testing.T) {
	for name, broken := range map[string][]byte{"empty pitm AVIF": imagestest.EmptyPitm(), "wrapped box AVIF": imagestest.WrappedBox()} {
		malformed := base64.StdEncoding.EncodeToString(broken)
		if size, width, height := metrics(malformed, 1280, 800); size != len(broken) || width != 1280 || height != 800 {
			t.Errorf("metrics(%s) = %d, %d, %d, want %d, 1280, 800", name, size, width, height, len(broken))
		}
	}
	header := imagestest.PNGHeader(1920, 1080)
	if size, width, height := metrics(base64.StdEncoding.EncodeToString(header), 1280, 800); size != len(header) || width != 1920 ||
		height != 1080 {
		t.Errorf("metrics(PNG header) = %d, %d, %d, want %d, 1920, 1080", size, width, height, len(header))
	}
}

// TestTreeElementsReadEachElementLine verifies that element lines in get_window_state markdown give their index, role and first label,
// written as a value, a quoted title, a parenthesized description or an id, and that other lines are skipped.
func TestTreeElementsReadEachElementLine(t *testing.T) {
	markdown := "Window: Mail\n- [12] AXButton \"Save\"\n  [3] AXTextField = \"query\"\n- [7] AXLink (Docs)\n- [8] AXCell (2) id=cell-8\n" +
		"plain text line"
	want := []Element{{Index: 12, Role: "AXButton", Label: "Save"}, {Index: 3, Role: "AXTextField", Label: "query"},
		{Index: 7, Role: "AXLink", Label: "Docs"}, {Index: 8, Role: "AXCell", Label: "cell-8"}}
	if got := treeElements(markdown); !slices.Equal(got, want) {
		t.Errorf("treeElements = %+v, want %+v", got, want)
	}
}

// TestXpropActiveReadsTheWindowID verifies that the active window ID is read after "window id #", or from the first hexadecimal number
// when that label is missing, and that xpropActive reports failure for output without a hexadecimal number.
func TestXpropActiveReadsTheWindowID(t *testing.T) {
	for stdout, want := range map[string]int64{"_NET_ACTIVE_WINDOW(WINDOW): window id # 0x3a00007": 0x3a00007, "0x1c": 0x1c} {
		if got, ok := xpropActive(stdout); !ok || got != want {
			t.Errorf("xpropActive(%q) = %d, %v, want %d", stdout, got, ok, want)
		}
	}
	if got, ok := xpropActive("_NET_ACTIVE_WINDOW: not found."); ok {
		t.Errorf("xpropActive without an ID = %d, want failure", got)
	}
}

// TestKeyComboSplitsAChord verifies that a chord joined by plus or minus signs splits into its primary key and its modifiers, with the
// long modifier names shortened.
func TestKeyComboSplitsAChord(t *testing.T) {
	for _, c := range []struct {
		keys, key string
		modifiers []string
	}{
		{"cmd+shift+s", "s", []string{"cmd", "shift"}},
		{"Control-Alt-T", "t", []string{"ctrl", "option"}},
		{"command + q", "q", []string{"cmd"}},
	} {
		if key, modifiers := keyCombo(c.keys); key != c.key || !slices.Equal(modifiers, c.modifiers) {
			t.Errorf("keyCombo(%q) = %q, %v, want %q, %v", c.keys, key, modifiers, c.key, c.modifiers)
		}
	}
}

// TestWindowTitlesAndAppLinesAreRead verifies that a capture without a structured title takes it from the AXWindow line in its tree, that a
// structured title wins, and that a text app listing line gives the app name and process ID.
func TestWindowTitlesAndAppLinesAreRead(t *testing.T) {
	tree, title := treeOf(&Result{Data: "window state\n- AXWindow \"Inbox\" [1]\n  - [2] AXButton \"Send\""})
	if tree != "- AXWindow \"Inbox\" [1]\n  - [2] AXButton \"Send\"" || title != "Inbox" {
		t.Errorf("treeOf = %q, %q, want the tree after the first line and the title Inbox", tree, title)
	}
	if _, title := treeOf(&Result{Data: "state\n- AXWindow \"Inbox\"", Structured: map[string]any{"window_title": "Drafts"}}); title != "Drafts" {
		t.Errorf("treeOf with a structured title = %q, want Drafts", title)
	}
	if m := appPid().FindStringSubmatch("Safari (pid 412)"); m == nil || m[1] != "Safari" || m[2] != "412" {
		t.Errorf("app line match = %q, want Safari and 412", m)
	}
}
