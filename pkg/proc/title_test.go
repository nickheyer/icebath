package proc

import (
	"strings"
	"testing"
)

// Verify Title formatting enforces the 15-byte limit and rejects unsafe or invalid profile names.
func TestTheTitleOfAProcess(t *testing.T) {
	for _, c := range []struct {
		title Title
		want  string
	}{
		{Title{}, "icebath"},
		{Title{Profile: "default"}, "icebath"},
		{Title{Server: true, Profile: "work"}, "icebath server"},
		{Title{Profile: "work"}, "icebath work"},
		{Title{Profile: "a-very-long-profile-name"}, "icebath a-very-"},
		{Title{Profile: "/home/ann/secret"}, "icebath"},
		{Title{Profile: "sk-ant-api03 key"}, "icebath"},
		{Title{Profile: "Work Notes"}, "icebath"},
		{Title{Profile: "x\x1b]0;owned\x07"}, "icebath"},
		{Title{Profile: "../../etc"}, "icebath"},
		{Title{Profile: strings.Repeat("a", 65)}, "icebath"},
		{Title{Profile: "ok_name-2"}, "icebath ok_name"},
		{Title{Profile: "ünicode"}, "icebath"},
		{Title{Profile: "printf 'hello' > ~/notes"}, "icebath"},
		{Title{Profile: "dev\nnext"}, "icebath"},
		{Title{Profile: "dev", Server: true}, "icebath server"},
		{Title{Profile: "abcdefghabcdefgh"}, "icebath abcdefg"},
		{Title{Profile: "7"}, "icebath 7"},
		{Title{Profile: "-dash"}, "icebath"},
		{Title{Profile: "under_score_name_that_runs"}, "icebath under_s"},
	} {
		got := c.title.String()
		if got != c.want {
			t.Errorf("%+v.String() = %q; want %q", c.title, got, c.want)
		}
		if len(got) > titleBytes {
			t.Errorf("%+v.String() = %q; exceeds %d bytes", c.title, got, titleBytes)
		}
		for _, banned := range []string{"/", "\x1b", "\n", "'", ">", " key"} {
			if strings.Contains(got, banned) {
				t.Errorf("%+v.String() = %q; contains disallowed substring %q", c.title, got, banned)
			}
		}
	}
	Retitle(Title{Profile: "work"})
	if name, _ := Titled(); name != "icebath work" {
		t.Errorf("Titled() = %q; want %q", name, "icebath work")
	}
}
