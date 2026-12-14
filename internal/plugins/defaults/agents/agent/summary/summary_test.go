package summary

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func tallyOf(verbs ...[3]any) *Tally {
	t := &Tally{}
	for _, v := range verbs {
		t.add(v[0].(string), v[1].(string), v[2].(int))
	}
	return t
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func TestElapsed(t *testing.T) {
	cases := map[float64]string{0.0: "0.0s", 12.44: "12.4s", 59.9: "59.9s", 59.95: "1m00s", 59.99: "1m00s", 60.0: "1m00s",
		125.0: "2m05s", -3.0: "0.0s", 150.5: "2m30s", 151.5: "2m32s"}
	for s, want := range cases {
		if got := Elapsed(seconds(s)); got != want {
			t.Errorf("%v: got %q want %q", s, got, want)
		}
	}
}

func TestPluralization(t *testing.T) {
	cases := map[*Tally]string{
		tallyOf([3]any{"read", "files", 1}):             "⋯ 1.0s · read 1 file",
		tallyOf([3]any{"read", "files", 3}):             "⋯ 1.0s · read 3 files",
		tallyOf([3]any{"updated", "memories", 1}):       "⋯ 1.0s · updated 1 memory",
		tallyOf([3]any{"searched the web", "times", 1}): "⋯ 1.0s · searched the web 1 time",
	}
	for tally, want := range cases {
		if got := Line(time.Second, tally, Spent{}); got != want {
			t.Errorf("got %q want %q", got, want)
		}
	}
	if got := Plural(1, "processes"); got != "1 process" {
		t.Fatalf("ses: %q", got)
	}
}

func TestLongTalliesNameEveryVerb(t *testing.T) {
	tally := tallyOf([3]any{"edited", "files", 1}, [3]any{"read", "files", 2}, [3]any{"ran", "commands", 3}, [3]any{"searched", "paths", 4},
		[3]any{"browsed", "pages", 5}, [3]any{"delegated", "tasks", 6})
	line := Line(9*time.Second, tally, Spent{})
	if strings.Contains(line, "more") || strings.Count(line, "·") != 6 || !strings.Contains(line, "delegated 6 tasks") {
		t.Fatalf("line: %q", line)
	}
	ordered := Line(9*time.Second, tallyOf([3]any{"browsed", "pages", 1}, [3]any{"ran", "commands", 2}, [3]any{"edited", "files", 1}), Spent{})
	if ordered != "⋯ 9.0s · edited 1 file · ran 2 commands · browsed 1 page" {
		t.Fatalf("priority order: %q", ordered)
	}
}

func TestRecordSkipsFailuresAndOwnWork(t *testing.T) {
	var nilTally *Tally
	nilTally.Record("patch", "", false)
	if nilTally.Tools() != 0 {
		t.Fatal("expected zero tools for nil tally")
	}
	tally := &Tally{}
	if tally.Tools() != 0 || Line(500*time.Millisecond, tally, Spent{}) != "" {
		t.Fatal("expected empty summary for fast tool-less reply")
	}
	tally.Record("_thinking", "", false)
	tally.Record("write_file", "", true)
	tally.Record("mcp_custom", "", false)
	tally.Record("", "", false)
	if got := Line(500*time.Millisecond, tally, Spent{}); got != "⋯ 0.5s · called 1 tool" {
		t.Fatalf("skips: %q", got)
	}
	if got := Line(2500*time.Millisecond, &Tally{}, Spent{}); got != "⋯ 2.5s" {
		t.Fatalf("slow reply without tools: %q", got)
	}
}

func encoded(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDiffsCountTheirLines(t *testing.T) {
	free := &Tally{}
	free.Record("patch", encoded(t, map[string]any{"success": true, "diff": "@@ -1,3 +1,15 @@"}), false)
	if line := Line(3*time.Second, free, Spent{}); !strings.Contains(line, "edited 1 file") || strings.Contains(line, "+0 -0") {
		t.Fatalf("content free: %q", line)
	}
	real := &Tally{}
	real.Record("patch", encoded(t, map[string]any{"success": true, "diff": "--- a/x\n+++ b/x\n@@ -1 +1,2 @@\n-old\n+new\n+extra\n"}), false)
	if line := Line(time.Second, real, Spent{}); !strings.Contains(line, "+2 -1") {
		t.Fatalf("real diff: %q", line)
	}
	raw := &Tally{}
	raw.Record("patch", "{\"diff\": \"+a\tb\n-c\"}", false)
	if line := Line(time.Second, raw, Spent{}); !strings.Contains(line, "edited 1 file +1 -1") {
		t.Fatalf("raw control character in JSON: %q", line)
	}
	added := &Tally{}
	added.Record("patch", encoded(t, map[string]any{"success": true, "diff": "+one\n"})+"\n\n[Security guidance: review this change]", false)
	if line := Line(time.Second, added, Spent{}); !strings.Contains(line, "+1 -0") {
		t.Fatalf("trailing text after JSON result: %q", line)
	}
}

func TestTokensAndCost(t *testing.T) {
	tally := tallyOf([3]any{"ran", "commands", 2})
	cases := map[Spent]string{
		{}:                               "⋯ 4.0s · ran 2 commands",
		{Tokens: 999}:                    "⋯ 4.0s · ran 2 commands · 999 tokens",
		{Tokens: 1200, Cost: 0.0042}:     "⋯ 4.0s · ran 2 commands · 1.2k tokens · $0.0042",
		{Tokens: 2_500_000, Cost: 1.234}: "⋯ 4.0s · ran 2 commands · 2.5M tokens · $1.23",
		{Tokens: 1, Cost: 0}:             "⋯ 4.0s · ran 2 commands · 1 token",
	}
	for spent, want := range cases {
		if got := Line(4*time.Second, tally, spent); got != want {
			t.Errorf("%+v: got %q want %q", spent, got, want)
		}
	}
	if Line(time.Second, &Tally{}, Spent{Tokens: 300}) != "" {
		t.Fatal("expected empty summary for fast tool-less reply with tokens")
	}
}
