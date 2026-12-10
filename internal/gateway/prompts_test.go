package gateway

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// chooser records question answers submitted to the test agent.
type chooser struct {
	*echo
	picked [][]string
}

func (c *chooser) Answer(_ context.Context, _, _, _ string, values []string) error {
	c.picked = append(c.picked, values)
	return nil
}

// Verify that secrets and hidden characters are sanitized in prompts and questions while preserving raw answers.
func TestPromptsAndQuestionsTheChatIsShownHaveTheirSecretsMasked(t *testing.T) {
	conn := &board{}
	g, f, _ := streamed(t, conn)
	token := "ghp_" + "Ab3Cd4Ef5Gh6Ij7Kl8Mn9Op0Qr1St2Uv3Wx"
	body := token[len("ghp_"):]
	// Zero-width space character.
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
		t.Fatalf("stored prompt = %+v", kept)
	}
	if raw := rawRuns([]string{kept.text}, body); len(raw) > 0 {
		t.Fatalf("stored prompt leaked token fragments %q", raw)
	}
	// Closed prompts retain the redacted text they were originally posted with.
	g.prompt(g.ctx, f, nil)
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p1 ") || !strings.Contains(last, "No longer waiting") {
		t.Fatalf("prompt was not closed: %q", conn.did)
	}
	g.ask(g.ctx, f, &Questions{ID: "q1", Questions: []Question{{ID: "x", Text: "Use " + token + "?" + hidden,
		Choices: []string{"yes " + token, "no", "skip" + hidden + "it"}}}})
	asked := conn.did[len(conn.did)-1]
	if !strings.HasPrefix(asked, "post ") || !strings.Contains(asked, "❓ Use ") || !strings.Contains(asked, "1. yes ") ||
		!strings.Contains(asked, "3. skip") {
		t.Fatalf("asked %q", conn.did)
	}
	if strings.Contains(asked, hidden) {
		t.Fatalf("question contains hidden character: %q", asked)
	}
	if raw := rawRuns(framesOf(conn.did), body); len(raw) > 0 {
		t.Fatalf("chat leaked token fragments %q: %q", raw, conn.did)
	}
	// Replying by number sends the unredacted original choice to the agent.
	agent, _ := g.agent()
	answers := &chooser{echo: agent.(*echo)}
	took, err := g.answer(g.ctx, f.link, f.route, answers, wrote(f.route.Chat, "u1", "1"))
	if err != nil || !took {
		t.Fatalf("answer returned %v, %v", took, err)
	}
	if len(answers.picked) != 1 || !slices.Equal(answers.picked[0], []string{"yes " + token}) {
		t.Fatalf("agent received %q", answers.picked)
	}
}
