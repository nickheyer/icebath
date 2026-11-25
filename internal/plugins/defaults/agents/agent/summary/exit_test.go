package summary

import (
	"slices"
	"testing"
	"time"
)

func TestExitLines(t *testing.T) {
	tally := &Tally{}
	tally.Record("patch", `{"diff": "--- a\n+++ b\n+one\n+two\n-three"}`, false)
	tally.Record("write_file", `{}`, false)
	tally.Record("read_file", `{}`, false)
	visit := Visit{ID: "3f2a9c41", Title: "Fix the login bug", Profile: "work", Lasted: 12*time.Minute + 5*time.Second + 400*time.Millisecond,
		Messages: 42, Mine: 6, Calls: 17, Spent: Spent{Tokens: 1_234_567, Cost: 0.4215}, Tally: tally}
	want := []string{
		"To come back to this session, type /resume 3f2a9c41 in icebath, or run:",
		"  icebath -p work --resume 3f2a9c41",
		`  icebath -p work -c "Fix the login bug"`,
		"",
		"Session:  3f2a9c41",
		"Title:    Fix the login bug",
		"Profile:  work",
		"Duration: 12 minutes and 5 seconds",
		"Messages: 42 messages (6 from you, 17 tool calls)",
		"Spent:    1.2M tokens, $0.42",
		"Files:    edited 2 files +2 -1",
	}
	if got := visit.Lines(); !slices.Equal(got, want) {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	// A session of the profile icebath was started on, with no title, a message alone and nothing spent, says only what is so
	bare := Visit{ID: "abc", Lasted: 300 * time.Millisecond, Messages: 1, Mine: 1}
	want = []string{
		"To come back to this session, type /resume abc in icebath, or run:",
		"  icebath --resume abc",
		"",
		"Session:  abc",
		"Duration: Less than a second",
		"Messages: 1 message (1 from you)",
	}
	if got := bare.Lines(); !slices.Equal(got, want) {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	for length, said := range map[time.Duration]string{time.Hour + 2*time.Minute + 5*time.Second: "1 hour, 2 minutes and 5 seconds",
		time.Minute: "1 minute", 0: "Less than a second"} {
		if got := Lasted(length); got != said {
			t.Errorf("%v lasted %q, want %q", length, got, said)
		}
	}
}
