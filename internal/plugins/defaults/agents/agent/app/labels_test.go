package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// An extension card is a user row an extension posted: the exit summary does not count it as a message from the person, /history
// puts it under the extension's name with the card's text, and a message only the model reads is in neither.
func TestAnExtensionCardIsNotAMessageFromThePerson(t *testing.T) {
	c := &chat{id: "s1", tookUp: time.Now().Add(-time.Minute)}
	c.did.said = time.Now()
	shown, err := json.Marshal(extensionCardPayload{Extension: "weather", Title: "Forecast", Text: "Rain at noon."})
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "what is the weather"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Let me look."},
		{Role: sessionsv1.Role_ROLE_USER, Text: "[card weather/1]", Display: extensionCardDisplay, Shown: string(shown)},
		{Role: sessionsv1.Role_ROLE_USER, Text: "[note for the model]", Display: "hidden"},
	} {
		c.log.add(entry{message: message})
	}
	visit, ok := c.visit("")
	if !ok {
		t.Fatal("the window that sent a message has no visit to sum up")
	}
	if visit.Mine != 1 {
		t.Errorf("messages from the person = %d, want 1: the card and the note for the model are not theirs", visit.Mine)
	}
	got := strings.Join(c.historyLines(), "\n")
	for _, want := range []string{"**You · 1**", "**Agent · 2**", "**Forecast · 3**", "Rain at noon."} {
		if !strings.Contains(got, want) {
			t.Errorf("/history lacks %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"[card weather/1]", "[note for the model]", "**You · 3**", "**You · 4**"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("/history shows %q:\n%s", unwanted, got)
		}
	}
	if c.opening() != "what is the weather" {
		t.Errorf("window title fallback = %q, want the person's first message", c.opening())
	}
}

type labelTools []tools.Def

func (l labelTools) Tools() []tools.Def { return l }

// A call is drawn with the label the server gave the tool it calls. A tool_call that carries more calls than one tool_call may run is
// stored as it came, with a label for each call it carries, and none of them names it, so it is drawn as the tool_call it is rather
// than as the first tool it names, with that tool's title, icon and view.
func TestACallIsDrawnWithItsOwnLabelOnly(t *testing.T) {
	registry := new(tools.Registry)
	registry.Register(labelTools{
		{Name: "read_notes", Title: "Read notes", Subject: "path", Icon: tools.IconRead, View: "notes"},
		{Name: "write_notes", Title: "Write notes", Subject: "path", Icon: tools.IconWrite},
	})
	type entry struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	var batch []entry
	for i := range toolsearch.MostCalls + 1 {
		batch = append(batch, entry{Name: "read_notes", Arguments: map[string]any{"path": fmt.Sprintf("n%d.md", i)}})
	}
	batched, err := json.Marshal(map[string]any{"calls": batch})
	if err != nil {
		t.Fatal(err)
	}
	single, err := json.Marshal(map[string]any{"calls": batch[:1]})
	if err != nil {
		t.Fatal(err)
	}
	message := sessionsserver.Labelled(lang.English(), registry, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{
			{Id: "c1", Name: "write_notes", Arguments: `{"path":"a.md"}`},
			{Id: "c2", Name: tools.CallTool, Arguments: string(single)},
			{Id: "c3", Name: tools.CallTool, Arguments: string(batched)},
		}})
	calls := message.GetToolCalls()

	if label := primaryLabel(tools.Shown(calls[0])); label.GetText() != "Write notes" {
		t.Errorf("a direct call was drawn with label %q, want its own", label.GetText())
	}
	if label := primaryLabel(tools.Shown(calls[1])); label.GetText() != "Read notes" || label.GetViewHint() != "notes" {
		t.Errorf("a tool_call of one call was drawn with label %q, want the label of the tool it calls", label.GetText())
	}
	if got := len(calls[2].GetLabels()); got != toolsearch.MostCalls+1 {
		t.Fatalf("the oversized tool_call carries %d labels, want one for each call", got)
	}
	if label := primaryLabel(tools.Shown(calls[2])); label != nil {
		t.Errorf("an oversized tool_call was drawn as %q with view %q, the first tool it names", label.GetText(), label.GetViewHint())
	}
}
