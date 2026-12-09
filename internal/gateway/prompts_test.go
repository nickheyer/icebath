package gateway

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// The agent of the test, which keeps the choices each answer to a question gives it
type chooser struct {
	*echo
	picked [][]string
}

func (c *chooser) Answer(_ context.Context, _, _, _ string, values []string) error {
	c.picked = append(c.picked, values)
	return nil
}

// The prompt of an approval and a question with its choices are masked before the chat is shown them: a secret that the command, reason,
// title, question or a choice quotes is masked, a character that could hide part of a question or a choice is made visible, and a prompt
// closed once it waits no more keeps the masked text it was posted with. An answer still gives the agent the choice as it was written
func TestPromptsAndQuestionsTheChatIsShownHaveTheirSecretsMasked(t *testing.T) {
	conn := &board{}
	g, f, _ := streamed(t, conn)
	token := "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"
	body := token[len("ghp_"):]
	// A space of no width, which shows nothing where it stands
	hidden := string(rune(0x200b))
	choices := []Choice{{Value: "once", Label: "Allow once"}, {Value: "deny", Label: "Deny"}}
	g.prompt(g.ctx, f, []Approval{{ID: "a1", Command: "curl -H 'Authorization: Bearer " + token + "' https://example.invalid",
		Reason: "It sends " + token + " to another host.", Title: "Send " + token, Choices: choices}})
	if len(conn.did) != 1 || !strings.Contains(conn.did[0], "https://example.invalid") {
		t.Fatalf("prompted %q", conn.did)
	}
	f.route.mu.Lock()
	kept := f.route.prompts["a1"]
	f.route.mu.Unlock()
	if kept == nil || !strings.Contains(kept.text, "https://example.invalid") {
		t.Fatalf("the prompt shown was kept as %+v", kept)
	}
	if raw := rawRuns([]string{kept.text}, body); len(raw) > 0 {
		t.Fatalf("the prompt was kept with %q of the token", raw)
	}
	// The prompt that waits no more is closed where it stands, with the masked text it was posted with
	g.prompt(g.ctx, f, nil)
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p1 ") || !strings.Contains(last, "No longer waiting") {
		t.Fatalf("the prompt was not closed: %q", conn.did)
	}
	g.ask(g.ctx, f, &Questions{ID: "q1", Questions: []Question{{ID: "x", Text: "Use " + token + "?" + hidden,
		Choices: []string{"yes " + token, "no", "skip" + hidden + "it"}}}})
	asked := conn.did[len(conn.did)-1]
	if !strings.HasPrefix(asked, "post ") || !strings.Contains(asked, "❓ Use ") || !strings.Contains(asked, "1. yes ") ||
		!strings.Contains(asked, "3. skip") {
		t.Fatalf("asked %q", conn.did)
	}
	if strings.Contains(asked, hidden) {
		t.Fatalf("the question shows a character that hides part of it: %q", asked)
	}
	if raw := rawRuns(framesOf(conn.did), body); len(raw) > 0 {
		t.Fatalf("the chat was shown %q of the token: %q", raw, conn.did)
	}
	// The number the user writes gives the agent the choice as the question has it, not as the chat was shown it
	agent, _ := g.agent()
	answers := &chooser{echo: agent.(*echo)}
	took, err := g.answer(g.ctx, f.link, f.route, answers, wrote(f.route.Chat, "u1", "1"))
	if err != nil || !took {
		t.Fatalf("the answer was taken %v: %v", took, err)
	}
	if len(answers.picked) != 1 || !slices.Equal(answers.picked[0], []string{"yes " + token}) {
		t.Fatalf("the agent was given %q", answers.picked)
	}
}
