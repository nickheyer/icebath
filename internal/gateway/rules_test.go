package gateway

import (
	"slices"
	"strings"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// kept returns the route for message's chat and sender.
func kept(t *testing.T, g *Gateway, link *Link, message Message) *route {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.routes[g.key(link, message.Chat, message.From)]
	if r == nil {
		t.Fatalf("missing route for %+v", message.Chat)
	}
	return r
}

func TestChatsFollowTheirRules(t *testing.T) {
	g, link, agent, _, cfg := routed(t)
	rules := accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.ChatRules)
	if err := cfg.Set(rules, map[string]any{
		"*":     map[string]any{accessconfig.RuleInstructions: "Be brief."},
		"g1":    map[string]any{accessconfig.RuleSkills: []any{"notes"}, accessconfig.RuleModel: "small", accessconfig.RuleProvider: "local"},
		"g1:t1": map[string]any{accessconfig.RuleInstructions: "Only discuss the trip here.", accessconfig.RuleSilence: accessconfig.May},
		"u9":    map[string]any{accessconfig.RuleSilence: accessconfig.MayNot},
	}); err != nil {
		t.Fatal(err)
	}
	last := func(want Tuning, times int) {
		t.Helper()
		agent.mu.Lock()
		defer agent.mu.Unlock()
		if len(agent.tuned) != times {
			t.Fatalf("Tune called %d times, want %d: %+v", len(agent.tuned), times, agent.tuned)
		}
		if got := agent.tuned[times-1]; got.Instructions != want.Instructions || !slices.Equal(got.Skills, want.Skills) ||
			got.Provider != want.Provider || got.Model != want.Model {
			t.Fatalf("last Tuning = %+v, want %+v", got, want)
		}
	}
	group, topic, direct := Chat{ID: "g1", Kind: Group}, Chat{ID: "g1", Kind: Group, Thread: "t1"}, Chat{ID: "u1", Kind: Direct}
	// Group chats include default silence instructions alongside inherited rules.
	talk(t, g, link, wrote(group, "u1", "hi"))
	last(Tuning{Instructions: "Be brief.\n\n" + silenceSome, Skills: []string{"notes"}, Provider: "local", Model: "small"}, 1)
	// Unchanged rules do not trigger another Tune call.
	talk(t, g, link, wrote(group, "u1", "again"))
	last(Tuning{Instructions: "Be brief.\n\n" + silenceSome, Skills: []string{"notes"}, Provider: "local", Model: "small"}, 1)
	talk(t, g, link, wrote(topic, "u1", "hi"))
	last(Tuning{Instructions: "Only discuss the trip here.\n\n" + silenceAny, Skills: []string{"notes"}, Provider: "local", Model: "small"}, 2)
	// Direct chats omit group silence instructions.
	talk(t, g, link, wrote(direct, "u1", "hi"))
	last(Tuning{Instructions: "Be brief."}, 3)
	// Updated rules apply on the next message and persist across /new resets.
	if err := cfg.Set(rules, map[string]any{"u1": map[string]any{accessconfig.RuleInstructions: "Answer in French."}}); err != nil {
		t.Fatal(err)
	}
	talk(t, g, link, wrote(direct, "u1", "hi"))
	last(Tuning{Instructions: "Answer in French."}, 4)
	talk(t, g, link, wrote(direct, "u1", "/new"))
	talk(t, g, link, wrote(direct, "u1", "hi"))
	last(Tuning{Instructions: "Answer in French."}, 5)
}

func TestRepliesTheAgentLeavesOut(t *testing.T) {
	g, link, agent, conn, cfg := routed(t)
	group := Chat{ID: "g1", Kind: Group}
	said := func(text, answer string, named bool) *route {
		t.Helper()
		agent.mu.Lock()
		agent.answer = answer
		agent.mu.Unlock()
		message := wrote(group, "u1", text)
		if err := g.converse(g.ctx, link, message, named, nil); err != nil {
			t.Fatal(err)
		}
		r := kept(t, g, link, message)
		g.catchUp(g.ctx, link, r)
		return r
	}
	posted := func() int {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return len(conn.posted)
	}
	// Unmentioned messages can be silenced using any recognized silence token variant.
	for _, word := range []string{"[SILENT]", " **no_reply**. ", "`[silent]`", "静默"} {
		r := said("just talking "+word, word, false)
		if posted() != 0 {
			t.Fatalf("%q was posted: %q", word, conn.posted)
		}
		if r.mu.Lock(); r.Sent == 0 || !r.Quiet {
			t.Fatalf("route state after %q: sent=%d quiet=%v", word, r.Sent, r.Quiet)
		}
		r.mu.Unlock()
	}
	// Mentioned messages and commands require a reply and emit unexpectedSilence if silenced.
	said("what now", "[SILENT]", true)
	if posted() != 1 || conn.last() != "g1 "+unexpectedSilence {
		t.Fatalf("posted %q", conn.posted)
	}
	said("/status", "SILENT", false)
	if posted() != 2 || conn.last() != "g1 "+unexpectedSilence {
		t.Fatalf("posted %q", conn.posted)
	}
	// Chat rules override whether silence is allowed or blocked.
	rules := accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.ChatRules)
	if err := cfg.Set(rules, map[string]any{"g1": map[string]any{accessconfig.RuleSilence: accessconfig.May}}); err != nil {
		t.Fatal(err)
	}
	said("anything to add", "NO REPLY", true)
	if posted() != 2 {
		t.Fatalf("posted %q", conn.posted)
	}
	if err := cfg.Set(rules, map[string]any{"g1": map[string]any{accessconfig.RuleSilence: accessconfig.MayNot}}); err != nil {
		t.Fatal(err)
	}
	said("more talk", "[SILENT]", false)
	if posted() != 3 || conn.last() != "g1 "+unexpectedSilence {
		t.Fatalf("posted %q", conn.posted)
	}
	// Trailing silence markers are stripped, while inline mentions of the token remain intact.
	said("and this", "Done.\n\n[SILENT]", false)
	if conn.last() != "g1 Done." {
		t.Fatalf("posted %q", conn.last())
	}
	said("what is the word", "The word is [SILENT] when nothing needs saying.", false)
	if !strings.HasSuffix(conn.last(), "when nothing needs saying.") || posted() != 5 {
		t.Fatalf("posted %q", conn.posted)
	}
}

func TestTheWordForStayingSilent(t *testing.T) {
	for text, want := range map[string]bool{"[SILENT]": true, "silent": true, "  No  Reply!": true, "*[Silent]*": true, "[沉默]": true,
		"": false, "Silence is golden": false, "[SILENT] but more": false, strings.Repeat("x", 80): false} {
		if silent(text) != want {
			t.Errorf("silent(%q) = %v", text, !want)
		}
	}
	for text, want := range map[string]string{"[SIL": "", "no_r": "", "Fine.\n[SILE": "Fine.", "Fine.\nNot yet": "Fine.\nNot yet", "Sil": "",
		"Silver lining": "Silver lining", "Fine.\n\n": "Fine.\n\n"} {
		if got := unsaid(text); got != want {
			t.Errorf("unsaid(%q) = %q, want %q", text, got, want)
		}
	}
	if unmarked("[SILENT]") != "[SILENT]" || unmarked("Done.\nNO_REPLY\n") != "Done." || unmarked("One\nTwo") != "One\nTwo" {
		t.Error("unmarked did not strip trailing silence token")
	}
}
