package app

import (
	"slices"
	"strings"
	"testing"

	agentslash "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/slash"
)

// The terminal app declares that it performs every session command a client performs itself, so the server offers it all of them.
// Each one has to be a command the chat window runs under the same name, or the server would offer a command that does nothing here.
// A client action the chat window does not run from its own table it runs through the screen opened by that slash word
// (handleUiAction), such as /detail, which keeps a detail level for one session.
func TestTheChatWindowPerformsEveryClientActionTheTerminalDeclares(t *testing.T) {
	performed := map[string]bool{}
	for _, command := range locals() {
		performed[command.name] = true
	}
	for _, screen := range (*desk)(nil).switches() {
		for _, word := range slices.Concat(screen.Slash, screen.Aliases) {
			performed[word] = true
		}
	}
	declared := agentslash.ClientFeatures()
	if len(declared) == 0 {
		t.Fatal("the list of commands a client performs itself is empty")
	}
	for _, feature := range declared {
		name, ok := strings.CutPrefix(feature, "action.")
		if !ok {
			t.Errorf("client feature %q is not a client action feature", feature)
			continue
		}
		if !performed[name] {
			t.Errorf("the terminal app declares it performs /%s, and the chat window has no such command", name)
		}
	}
	if !slices.Contains(declared, "action.detail") {
		t.Error("the terminal app keeps a detail level for one session and does not declare action.detail, so /detail <level> " +
			"--session is refused to it")
	}
	if len(slices.Compact(slices.Sorted(slices.Values(declared)))) != len(declared) {
		t.Errorf("client features are declared more than once: %v", declared)
	}
}
