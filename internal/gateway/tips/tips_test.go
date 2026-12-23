package tips

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

type stubCommands []slash.Command

// Commands returns the stubs, each with a Run that answers nothing, since the registry leaves out a command with no Run of its own.
func (s stubCommands) Commands(*config.Config) []slash.Command {
	out := slices.Clone([]slash.Command(s))
	for i := range out {
		if out[i].Run == nil {
			out[i].Run = func(context.Context, *slash.Call) (string, error) { return "", nil }
		}
	}
	return out
}

func tipKeys(list []Tip) []string {
	out := make([]string, len(list))
	for i, tip := range list {
		out[i] = tip.Key
	}
	return out
}

// TestEveryTipHasAStableUniqueKey pins the catalog keys: each is unique, names the command its tip is about and stays with that tip
// whatever else the catalog gains or loses. Every tip names a command, so no chat hears a tip whatever it can run, and no tip talks
// about how a client looks or about something only a client shows.
func TestEveryTipHasAStableUniqueKey(t *testing.T) {
	shape := regexp.MustCompile(`^tip:[a-z0-9.-]+:text$`)
	stale := regexp.MustCompile(`(?i)\b(styles?|themes?|colou?rs?|widgets?|screen|terminal app|command line|keyboard|status bar|window)\b`)
	seen := map[string]bool{}
	byKey := map[string]Tip{}
	for _, tip := range All() {
		if !shape.MatchString(tip.Key) {
			t.Errorf("tip key %q does not match %s", tip.Key, shape)
		}
		if seen[tip.Key] {
			t.Errorf("tip key %q is used twice", tip.Key)
		}
		seen[tip.Key], byKey[tip.Key] = true, tip
		if len(tip.Commands) == 0 {
			t.Errorf("%s names no slash command", tip.Key)
			continue
		}
		if subject := strings.TrimSuffix(strings.TrimPrefix(tip.Key, "tip:"), ":text"); subject != tip.Commands[0] {
			t.Errorf("%s first names /%s, want its key named after that command", tip.Key, tip.Commands[0])
		}
		if found := stale.FindString(tip.Text); found != "" {
			t.Errorf("%s says %q, which is about a client and not something a chat can do: %q", tip.Key, found, tip.Text)
		}
	}

	anchors := map[string]string{
		"tip:background:text": "/background ",
		"tip:busy:text":       "/busy ",
		"tip:verbose:text":    "/verbose cycles ",
		"tip:resume:text":     "/resume ",
		"tip:extensions:text": "/extensions ",
		"tip:voice:text":      "/voice on ",
		"tip:snapshot:text":   "/snapshot ",
		"tip:moa:text":        "/moa ",
	}
	for key, prefix := range anchors {
		tip, ok := byKey[key]
		if !ok {
			t.Errorf("missing catalog key %s", key)
			continue
		}
		if !strings.HasPrefix(tip.Text, prefix) {
			t.Errorf("%s text = %q, want prefix %q", key, tip.Text, prefix)
		}
	}
	// Tips about something a chat app is never offered are gone for good.
	for _, gone := range []string{"tip:verbose.focus:text", "tip:statusbar:text", "tip:detail:text", "tip:handoff:text", "tip:pet:text",
		"tip:computer:text", "tip:browser:text", "tip:checkpoints:text", "tip:search:text", "tip:sessions:text", "tip:worktree:text",
		"tip:secrets:text", "tip:profiles:text", "tip:export:text"} {
		if _, ok := byKey[gone]; ok {
			t.Errorf("catalog holds %s, a tip about a command no chat app is offered", gone)
		}
	}

	// The commands of a tip are read from its text: each once, and never a word after the command.
	if got := byKey["tip:undo:text"].Commands; !slices.Equal(got, []string{"undo"}) {
		t.Errorf("tip:undo:text Commands = %v, want [undo]", got)
	}
	if got := byKey["tip:voice:text"].Commands; !slices.Equal(got, []string{"voice"}) {
		t.Errorf("tip:voice:text Commands = %v, want [voice]", got)
	}
}

// TestForGivesOnlyTipsTheChatAppIsOffered pins the one rule: a chat app hears a tip when it is offered every command the tip names.
func TestForGivesOnlyTipsTheChatAppIsOffered(t *testing.T) {
	registry := &slash.Registry{}
	registry.Register(stubCommands{
		{Name: "background"},
		{Name: "verbose", ChatGate: "gateway.progress_command"},
		{Name: "rollback", LocalOnly: true},
		{Name: "voice", Off: []string{"discord"}},
		{Name: "resume", Aliases: []string{"sessions"}},
	})
	// A chat command whose setting is off is not offered, nor a local one, nor one turned off on the chat app.
	if got, want := tipKeys(For(registry, nil, "telegram")), []string{"tip:background:text", "tip:resume:text", "tip:voice:text"}; !slices.Equal(got, want) {
		t.Errorf("For(telegram) = %v, want %v", got, want)
	}
	if got, want := tipKeys(For(registry, nil, "discord")), []string{"tip:background:text", "tip:resume:text"}; !slices.Equal(got, want) {
		t.Errorf("For(discord) = %v, want %v", got, want)
	}
	// A tip whose command is not registered at all is given to no chat app.
	if got := For(&slash.Registry{}, nil, "telegram"); len(got) != 0 {
		t.Errorf("For(empty registry) = %v, want no tip", tipKeys(got))
	}
	if got := For(nil, nil, "telegram"); len(got) != 0 {
		t.Errorf("For(no registry) = %v, want no tip", tipKeys(got))
	}
}

// TestATipIsSaidInTheChatsLanguage verifies that a tip reads its catalog entry by key, falls back to English without one, and that a
// told tip carries the translated label.
func TestATipIsSaidInTheChatsLanguage(t *testing.T) {
	german := lang.New(lang.Known{ID: "de", Endonym: "Deutsch", English: "German"}, lang.Catalog{
		"tip:background:text": {Text: "Hintergrundtipp"},
		"Tip: %s":             {Text: "Tipp: %s"},
	})
	all := All()
	if got := all[0].In(german); got != "Hintergrundtipp" {
		t.Errorf("In(de) = %q, want Hintergrundtipp", got)
	}
	if got := all[1].In(german); got != all[1].Text {
		t.Errorf("In(de) without an entry = %q, want the English %q", got, all[1].Text)
	}
	if got := Told(german, all[0].In(german)); got != "Tipp: Hintergrundtipp" {
		t.Errorf("Told(de) = %q, want Tipp: Hintergrundtipp", got)
	}
	if got := Told(lang.English(), "x"); got != "Tip: x" {
		t.Errorf("Told(en) = %q, want Tip: x", got)
	}
}

func TestRandom(t *testing.T) {
	if got, ok := Random(nil); ok || got.Key != "" {
		t.Errorf("Random(nil) = (%+v, %v), want zero value and false", got, ok)
	}
	only := Tip{Key: "tip:background:text", Text: "example"}
	if got, ok := Random([]Tip{only}); !ok || got.Key != only.Key {
		t.Errorf("Random([only]) = (%+v, %v), want (%+v, true)", got, ok, only)
	}
	all := All()
	got, ok := Random(all)
	if !ok || !slices.Contains(tipKeys(all), got.Key) {
		t.Errorf("Random(All()) = (%+v, %v), want an entry from All()", got, ok)
	}
}
