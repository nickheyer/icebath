package proc

import (
	"strings"
	"testing"
)

// alpha names every process icebath; here the name says what the process is, within the fifteen bytes Linux keeps, and never holds what
// a person wrote, a key or a path: a profile is named only while it has a profile's shape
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
			t.Errorf("%+v is named %q, want %q", c.title, got, c.want)
		}
		if len(got) > titleBytes {
			t.Errorf("%+v is named %q, past %d bytes", c.title, got, titleBytes)
		}
		for _, banned := range []string{"/", "\x1b", "\n", "'", ">", " key"} {
			if strings.Contains(got, banned) {
				t.Errorf("%+v is named %q, which holds %q", c.title, got, banned)
			}
		}
	}
	Retitle(Title{Profile: "work"})
	if name, _ := Titled(); name != "icebath work" {
		t.Errorf("the name kept is %q", name)
	}
}
