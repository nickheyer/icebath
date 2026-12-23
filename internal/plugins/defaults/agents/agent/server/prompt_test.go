package server

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// partsKey is the System prompt setting of the rig's provider.
const partsKey = providerconfig.Key + ".acme." + providerconfig.PromptParts

// tieredSections is a prompt registrant with one section in each of three tiers. Its project section carries a Model line of its own.
type tieredSections struct{}

func (tieredSections) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) {
	return []prompt.Section{
		{Tier: prompt.Stable, Name: "identity", Text: "You are model-a."},
		{Tier: prompt.Project, Name: "context files", Text: "Project rules.\nModel: the project's own"},
		{Tier: prompt.Turn, Name: "timestamp", Text: "Model: a1\nProvider: acme"},
	}, nil
}

// TestAProviderIsSentOnlyItsPartsOfThePrompt verifies that the prompt is cut to the parts the provider a request goes to is set to
// receive, on the session's own route and on a fallback, and that the overlay goes either way.
func TestAProviderIsSentOnlyItsPartsOfThePrompt(t *testing.T) {
	rig := ledgered(t, false)
	settings := rig.cfg.In("default")
	sections, _ := tieredSections{}.Sections(t.Context(), nil)
	built := &system{text: prompt.Join(sections), spans: prompt.Spans(sections), static: prompt.Prefix(sections), overlay: "Answer in French."}
	own, other := provider.Route{Provider: "acme", Model: "a1"}, provider.Route{Provider: "other", Model: "b1"}
	text := func(s *system, route, primary provider.Route) string {
		t.Helper()
		messages := s.messages(settings, route, primary)
		if len(messages) != 1 || messages[0].GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			t.Fatalf("messages = %v, want one system message", messages)
		}
		return messages[0].GetText()
	}
	keep := func(parts ...string) {
		t.Helper()
		if err := settings.Set(partsKey, append([]string{}, parts...)); err != nil {
			t.Fatal(err)
		}
	}
	project, turn := "Project rules.\nModel: the project's own", "Model: a1\nProvider: acme"
	if got := text(built, own, own); got != built.text+"\n\nAnswer in French." {
		t.Errorf("whole prompt = %q", got)
	}
	if got := built.prefix(settings, own); got != "You are model-a." {
		t.Errorf("static prefix of the whole prompt = %q", got)
	}

	keep(prompt.Project.String(), prompt.Turn.String())
	if got := text(built, own, own); got != project+"\n\n"+turn+"\n\nAnswer in French." {
		t.Errorf("prompt without the stable part = %q", got)
	}
	if got := built.session(settings, own, own); got != project+"\n\n"+turn {
		t.Errorf("session prompt without the stable part = %q", got)
	}
	if got := built.prefix(settings, own); got != "" {
		t.Errorf("static prefix without the stable part = %q, want none", got)
	}
	// The setting belongs to the provider a request goes to, whichever provider the session is on.
	if got := text(built, own, other); got != project+"\n\nModel: a1\nProvider: acme\n\nAnswer in French." {
		t.Errorf("prompt on a fallback to the provider = %q", got)
	}
	if got := text(built, other, own); got != "You are model-a.\n\n"+project+"\n\nModel: b1\nProvider: other\n\nAnswer in French." {
		t.Errorf("prompt on a fallback from the provider = %q", got)
	}

	// Without the turn tier the prompt has no Model line of its own, so a fallback renames nothing in what is left.
	keep(prompt.Stable.String(), prompt.Project.String())
	if got := text(built, own, other); got != "You are model-a.\n\n"+project+"\n\nAnswer in French." {
		t.Errorf("fallback prompt without the turn part = %q", got)
	}
	if got := built.prefix(settings, own); got != "You are model-a." {
		t.Errorf("static prefix with the stable part kept = %q", got)
	}

	keep(promptconfig.None)
	if got := text(built, own, own); got != "Answer in French." {
		t.Errorf("prompt with every part left out = %q, want only the overlay", got)
	}
	if got := built.session(settings, own, own); got != "" {
		t.Errorf("session prompt with every part left out = %q", got)
	}
	bare := *built
	bare.overlay = ""
	if got := bare.messages(settings, own, own); len(got) != 0 {
		t.Errorf("messages with every part left out and no overlay = %v, want none", got)
	}

	// A prompt whose parts cannot be told apart is withheld whole rather than sent with a part the provider leaves out.
	keep(prompt.Project.String())
	unmarked := &system{text: built.text, static: built.static, overlay: "Answer in French."}
	if got := text(unmarked, own, own); got != "Answer in French." {
		t.Errorf("unmarked prompt for a provider leaving parts out = %q, want only the overlay", got)
	}
	if got := unmarked.prefix(settings, own); got != "" {
		t.Errorf("static prefix of an unmarked prompt = %q, want none", got)
	}
	if got := text(unmarked, other, other); got != built.text+"\n\nAnswer in French." {
		t.Errorf("unmarked prompt for a provider receiving every part = %q", got)
	}

	// With the setting empty the service of the route's kind decides: one that refuses icebath's prompt is sent none of it, on its
	// own route and as a fallback, until the setting names the parts to send it anyway.
	keep()
	refusing := provider.Route{Provider: "acme", Model: "a1", Resolved: &provider.Spec{PromptRefused: promptconfig.Parts()}}
	if got := text(built, own, own); got != built.text+"\n\nAnswer in French." {
		t.Errorf("prompt with the setting emptied = %q, want the whole prompt", got)
	}
	if got := text(built, refusing, refusing); got != "Answer in French." {
		t.Errorf("prompt to a refusing service = %q, want only the overlay", got)
	}
	if got := text(built, refusing, other); got != "Answer in French." {
		t.Errorf("prompt on a fallback to a refusing service = %q, want only the overlay", got)
	}
	if got := built.prefix(settings, refusing); got != "" {
		t.Errorf("static prefix to a refusing service = %q, want none", got)
	}
	keep(prompt.Project.String())
	if got := text(built, refusing, refusing); got != project+"\n\nAnswer in French." {
		t.Errorf("prompt to a refusing service with a part named = %q", got)
	}

	// The note a compacted session's prompt ends with is icebath's own advice: it goes with the stable part and not without it.
	keep()
	compacted := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Summary: true, Text: "Summary: an outage."}}
	ending := func(route provider.Route) string {
		t.Helper()
		head := noted(settings, route, built.messages(settings, route, route), compacted)
		if len(head) != 1 {
			t.Fatalf("leading system messages = %d, want 1", len(head))
		}
		return head[0].GetText()
	}
	if got := ending(own); got != built.text+"\n\nAnswer in French.\n\n"+contexts.CompressionNote {
		t.Errorf("compacted prompt = %q, want it to end with the note", got)
	}
	if got := ending(refusing); got != "Answer in French." {
		t.Errorf("compacted prompt to a refusing service = %q, want only the overlay", got)
	}
	keep(prompt.Project.String(), prompt.Turn.String())
	if got := ending(own); strings.Contains(got, contexts.CompressionNote) {
		t.Errorf("compacted prompt without the stable part = %q, want no note", got)
	}
	keep(prompt.Stable.String())
	if got := ending(refusing); got != "You are model-a.\n\nAnswer in French.\n\n"+contexts.CompressionNote {
		t.Errorf("compacted prompt to a refusing service with the stable part named = %q", got)
	}
}

// TestTheStaticPrefixIsTheStaticPartsAProviderReceives verifies that the prefix a provider's prompt cache keeps is the identity and
// the advice it is sent: both, either one for a provider that goes without the other, or nothing.
func TestTheStaticPrefixIsTheStaticPartsAProviderReceives(t *testing.T) {
	rig := ledgered(t, false)
	settings := rig.cfg.In("default")
	sections := []prompt.Section{
		{Tier: prompt.Identity, Name: "identity", Text: "You are model-a."},
		{Tier: prompt.Stable, Name: "advice", Text: "Be brief."},
		{Tier: prompt.Turn, Name: "timestamp", Text: "It is noon."},
	}
	built := &system{text: prompt.Join(sections), spans: prompt.Spans(sections), static: prompt.Prefix(sections)}
	own := provider.Route{Provider: "acme", Model: "a1"}
	// A service that keeps an identity of its own refuses icebath's and is sent the rest.
	nameless := provider.Route{Provider: "acme", Model: "a1", Resolved: &provider.Spec{PromptRefused: []string{promptconfig.Identity}}}
	keep := func(parts ...string) {
		t.Helper()
		if err := settings.Set(partsKey, append([]string{}, parts...)); err != nil {
			t.Fatal(err)
		}
	}
	if got := built.prefix(settings, own); got != "You are model-a.\n\nBe brief." {
		t.Errorf("static prefix of the whole prompt = %q", got)
	}
	if got := built.prefix(settings, nameless); got != "Be brief." {
		t.Errorf("static prefix to a service refusing the identity = %q, want the advice alone", got)
	}
	if got := built.session(settings, nameless, nameless); got != "Be brief.\n\nIt is noon." {
		t.Errorf("prompt to a service refusing the identity = %q, want every part but the identity", got)
	}
	keep(prompt.Identity.String(), prompt.Turn.String())
	for name, route := range map[string]provider.Route{"the provider": own, "a service refusing the identity": nameless} {
		if got := built.prefix(settings, route); got != "You are model-a." {
			t.Errorf("static prefix of %s with the identity named and the advice left out = %q, want the identity alone", name, got)
		}
	}
	keep(prompt.Turn.String())
	if got := built.prefix(settings, own); got != "" {
		t.Errorf("static prefix with neither static part = %q, want none", got)
	}
}

// TestATurnGoesOutWithThePartsItsProviderReceives verifies a whole turn: the request carries only the parts the provider is set to
// receive from the next message on, while the session keeps its whole prompt and reuses it once the parts are restored.
func TestATurnGoesOutWithThePartsItsProviderReceives(t *testing.T) {
	rig := ledgered(t, false)
	rig.a.prompts.Register(tieredSections{})
	ctx := t.Context()
	settings := rig.cfg.In("default")
	driver := rig.a.Drives(nil)
	ask := func(text string) string {
		t.Helper()
		reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: text,
			Instructions: "Answer in French."}})
		if err != nil || reply.Text != "ok" {
			t.Fatalf("drive result = %+v, %v", reply, err)
		}
		return rig.wire.lastSystem()
	}
	whole := ask("First.")
	for _, part := range []string{"You are model-a.", "Project rules.", "Provider: acme", "Answer in French."} {
		if !strings.Contains(whole, part) {
			t.Fatalf("first system prompt = %q, want %q in it", whole, part)
		}
	}
	stored, err := rig.store.SystemPrompt(ctx, rig.id)
	if err != nil || !strings.Contains(stored, "You are model-a.") {
		t.Fatalf("stored prompt = %q, %v", stored, err)
	}

	if err := settings.Set(partsKey, []string{prompt.Project.String(), prompt.Turn.String()}); err != nil {
		t.Fatal(err)
	}
	cut := ask("Second.")
	if strings.Contains(cut, "You are model-a.") {
		t.Errorf("system prompt = %q, want the stable part left out", cut)
	}
	for _, part := range []string{"Project rules.", "Provider: acme", "Answer in French."} {
		if !strings.Contains(cut, part) {
			t.Errorf("system prompt = %q, want %q kept", cut, part)
		}
	}

	if err := settings.Set(partsKey, []string{promptconfig.None}); err != nil {
		t.Fatal(err)
	}
	if none := ask("Third."); none != "Answer in French." {
		t.Errorf("system prompt = %q, want only the run's instructions", none)
	}
	// What is left out is not sent, but the session's prompt is still whole.
	if kept, err := rig.store.SystemPrompt(ctx, rig.id); err != nil || kept != stored {
		t.Errorf("stored prompt changed to %q, %v", kept, err)
	}

	if err := settings.Set(partsKey, []string{}); err != nil {
		t.Fatal(err)
	}
	if again := ask("Fourth."); again != whole {
		t.Errorf("system prompt with every part restored = %q, want %q", again, whole)
	}
}
