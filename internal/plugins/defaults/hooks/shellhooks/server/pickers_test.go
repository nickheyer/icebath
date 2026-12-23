package server

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// fixedTools registers a fixed set of tool definitions.
type fixedTools []tools.Def

func (f fixedTools) Tools() []tools.Def { return f }

// TestToolPatternChoicesAreThoseOfTheProfile verifies that the hook matcher picker offers the tools a session of the asked profile can
// call: the shared ones and the profile's own, never the tools only another profile has, such as that profile's MCP server tools.
func TestToolPatternChoicesAreThoseOfTheProfile(t *testing.T) {
	s, _ := served(t)
	catalog := &tools.Registry{}
	catalog.Register(fixedTools{
		{Name: "terminal", Title: "Shell", Group: "Terminal"},
		{Name: "mcp_mine_lookup", Title: "mine · lookup", Group: "mine", Profile: "default"},
		{Name: "mcp_theirs_send", Title: "theirs · send", Group: "theirs", Profile: "other"},
	})
	s.verbs.catalog = catalog
	result, err := s.verbs.pickTools(t.Context(), s.config, config.PickerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, option := range result.Options {
		values = append(values, option.Value)
	}
	for _, want := range []string{"*", "terminal", "mcp_mine_lookup"} {
		if !slices.Contains(values, want) {
			t.Errorf("tool pattern choices %v leave out %q", values, want)
		}
	}
	if slices.Contains(values, "mcp_theirs_send") {
		t.Errorf("tool pattern choices %v offer mcp_theirs_send, a tool of profile other, to profile %s", values, s.config.Profile())
	}
}
