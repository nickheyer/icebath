package policy

import (
	"regexp"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// TestSeatHoldsTheHandleGrammarClientsAreTold verifies that Seat accepts exactly the handles that IDPattern, MaxID and Reserved
// describe to clients, and refuses two members with one handle in different case.
func TestSeatHoldsTheHandleGrammarClientsAreTold(t *testing.T) {
	pattern := regexp.MustCompile(IDPattern)
	for _, check := range []struct {
		handle string
		fits   bool
	}{
		{"helper.one", true},
		{"a:b_c-d", true},
		{"9lives", true},
		{"-lead", false},
		{".hidden", false},
		{"two words", false},
		{"all", false},
		{"Everyone", false},
		{strings.Repeat("h", MaxID), true},
		{strings.Repeat("h", MaxID+1), false},
	} {
		told := pattern.MatchString(check.handle) && len(check.handle) <= MaxID
		for _, reserved := range Reserved() {
			told = told && !strings.EqualFold(check.handle, reserved)
		}
		if told != check.fits {
			t.Errorf("published grammar for %q: want fits=%t, got %t", check.handle, check.fits, told)
		}
		_, err := Seat([]room.Member{{Profile: "default", Handle: check.handle}, {Profile: "helper", Handle: "helpy"}}, nil)
		if (err == nil) != check.fits {
			t.Errorf("Seat with handle %q: want fits=%t, got %v", check.handle, check.fits, err)
		}
	}
	if _, err := Seat([]room.Member{{Profile: "default", Handle: "Maple"}, {Profile: "helper", Handle: "maple"}}, nil); err == nil {
		t.Error("Seat accepted two members whose handles differ only in case")
	}
}

// TestMentionsFollowTheTrimmingRule verifies that a mention drops trailing punctuation only when no member has the whole word as its
// handle, and that @all and @everyone address every member in any case.
func TestMentionsFollowTheTrimmingRule(t *testing.T) {
	roster := []room.Member{{ID: "a", Handle: "maple"}, {ID: "b", Handle: "maple.two"}, {ID: "c", Handle: "helpy"}}
	for text, want := range map[string][]string{
		"@maple.":          {"a"},
		"@maple.two, look": {"b"},
		"@HELPY:":          {"c"},
		"Hi @Everyone.":    {"a", "b", "c"},
		"@ALL":             {"a", "b", "c"},
		"no mention":       nil,
	} {
		var got []string
		for _, member := range addressed([]string{text}, roster, false) {
			got = append(got, member.ID)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("addressed(%q) = %v, want %v", text, got, want)
		}
	}
}
