package turns

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// replies builds a synthetic turn with assistant messages using the given tiers.
func replies(tiers ...string) []*sessionsv1.Message {
	out := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "go"}}
	for _, tier := range tiers {
		out = append(out, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done", Spent: &sessionsv1.Usage{Output: 1, Tier: tier}})
	}
	return out
}

func TestTheFastestTierOfTheRepliesIsTold(t *testing.T) {
	cases := []struct {
		tiers []string
		want  string
	}{
		{[]string{summary.Fast, summary.Slow}, summary.Fast},
		{[]string{"", summary.Slow}, ""},
		{[]string{summary.Slow, ""}, ""},
		{[]string{summary.Slow, summary.Slow}, summary.Slow},
		{[]string{summary.Fast, summary.Ultrafast, summary.Fast}, summary.Ultrafast},
		{nil, ""},
	}
	for _, c := range cases {
		if _, spent := Tallied(replies(c.tiers...)); spent.Tier != c.want {
			t.Errorf("%q: got %q want %q", c.tiers, spent.Tier, c.want)
		}
	}
}
