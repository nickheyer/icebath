package cards

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Lines of a paste the tests fold: five, alpha's least
const fivePasted = "The quick brown fox jumps over\nthe lazy dog again and again\nline three\nline four\nthe very last line of it"

// Its chip, alpha's head and tail around the count
const fiveLabel = "[[ The quick brown.. [5 lines] .. our the very last line of it ]]"

// Runs a command of the composer as the program would and answers the lines it sent
func sentBy(c *Composer, cmd tea.Cmd) []SubmitMsg {
	if cmd == nil {
		return nil
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		var out []SubmitMsg
		for _, each := range msg {
			out = append(out, sentBy(c, each)...)
		}
		return out
	case ComposerMsg:
		return sentBy(c, c.Update(msg))
	case SubmitMsg:
		return []SubmitMsg{msg}
	}
	return nil
}

// Prompts sent, kept in memory as the app's history keeps them
type recorded struct{ entries []Entry }

func (r *recorded) Entries() []Entry { return append([]Entry(nil), r.entries...) }
func (r *recorded) Add(e Entry)      { r.entries = append(r.entries, e) }

// A composer in focus that hands every line it sends as it is typed, folding at alpha's bounds
func foldComposer() *Composer {
	c := stashComposer()
	c.Literal = true
	c.Settings = func() map[string]string { return map[string]string{FoldLines: "5", FoldCharacters: "2000"} }
	c.SetFocus(true)
	return c
}

func TestWhatFolds(t *testing.T) {
	for _, step := range []struct {
		text         string
		lines, chars int
		folds        bool
	}{
		{"one\ntwo\nthree\nfour", 5, 2000, false},
		{"one\ntwo\nthree\nfour\nfive", 5, 2000, true},
		{strings.Repeat("x", 1999), 5, 2000, false},
		{strings.Repeat("x", 2000), 5, 2000, true},
		{strings.Repeat("é", 2000), 5, 2000, true},
		{"one\ntwo\nthree\nfour\nfive", 0, 0, false},
		{strings.Repeat("x\n", 50), 0, 2000, false},
	} {
		if got := Folds(step.text, step.lines, step.chars); got != step.folds {
			t.Errorf("%q at %d lines and %d characters folds %v, want %v", step.text[:min(len(step.text), 20)], step.lines, step.chars, got,
				step.folds)
		}
	}
	if got := CleanPaste("a\nb\n\n\n"); got != "a\nb" {
		t.Errorf("the line breaks at the end were kept: %q", got)
	}
	if got := CleanPaste("\n\n"); got != "\n\n" {
		t.Errorf("a paste of line breaks alone was emptied: %q", got)
	}
}

func TestChipLabel(t *testing.T) {
	for text, want := range map[string]string{
		fivePasted:                            fiveLabel,
		"one\ntwo\nthree\nfour\nfive":         "[[ one two three four five [5 lines] ]]",
		"a single long line":                  "[[ a single long line [1 line] ]]",
		"\n\n":                                "[[ [3 lines] ]]",
		"x]]y\nb\nc\nd\ne":                    "[[ x] ]y b c d e [5 lines] ]]",
		strings.Repeat("row\n", 1499) + "row": "[[ row row row row.. [1.5k lines] .. row row row row row row row ]]",
	} {
		if got := PasteLabel(text); got != want {
			t.Errorf("%q is labelled %q, want %q", text[:min(len(text), 20)], got, want)
		}
		if !pasteLabel.MatchString(PasteLabel(text)) {
			t.Errorf("the label of %q is not read as one", text[:min(len(text), 20)])
		}
	}
}

func TestFoldUnfoldSend(t *testing.T) {
	t.Run("a long paste goes in as its chip and goes whole with the message", func(t *testing.T) {
		c := foldComposer()
		history := &recorded{}
		c.History = history
		c.Update(tea.PasteMsg{Content: fivePasted + "\n"})
		if c.Value() != fiveLabel+" " {
			t.Fatalf("the prompt holds %q", c.Value())
		}
		c.Insert("explain this")
		sent := sentBy(c, c.Send())
		if len(sent) != 1 || sent[0].Text != fivePasted+" explain this" || sent[0].Shown != fiveLabel+" explain this" {
			t.Fatalf("sent %+v", sent)
		}
		if entries := history.Entries(); len(entries) != 1 || len(entries[0].Chips) != 1 || entries[0].Chips[0].Text != fivePasted {
			t.Fatalf("the history keeps %+v", entries)
		}
		// The entry recalled brings its chip back, and goes whole again
		c.Action("composer.history.prev")
		if sent := sentBy(c, c.Send()); len(sent) != 1 || sent[0].Text != fivePasted+" explain this" {
			t.Fatalf("the recalled entry sent %+v", sent)
		}
	})
	t.Run("a chip survives a reopened window, kept in the draft and in the stash", func(t *testing.T) {
		dir := t.TempDir()
		reopened := func() *Composer {
			look, _ := theme.Named(theme.DefaultName)
			c := NewComposer(look, keys.Default(), dir, nil)
			c.Literal = true
			c.Settings = func() map[string]string { return map[string]string{FoldLines: "5", FoldCharacters: "2000"} }
			c.SetFocus(true)
			return c
		}
		first := reopened()
		settle(first, first.Bind("session-1"))
		settle(first, first.Update(tea.PasteMsg{Content: fivePasted}))
		settle(first, first.Insert("in the draft"))
		again := reopened()
		settle(again, again.Bind("session-1"))
		if again.Value() != fiveLabel+" in the draft" {
			t.Fatalf("the draft came back as %q", again.Value())
		}
		if sent := sentBy(again, again.Send()); len(sent) != 1 || sent[0].Text != fivePasted+" in the draft" ||
			sent[0].Shown != fiveLabel+" in the draft" {
			t.Fatalf("the draft sent %+v", sent)
		}
		stashed := reopened()
		settle(stashed, stashed.StashIn(dir, "session-2"))
		settle(stashed, stashed.Update(tea.PasteMsg{Content: fivePasted}))
		settle(stashed, stashed.Action("composer.stash"))
		back := reopened()
		settle(back, back.StashIn(dir, "session-2"))
		settle(back, back.Action("composer.stash"))
		if back.Value() != fiveLabel+" " {
			t.Fatalf("the stash brought back %q", back.Value())
		}
		if sent := sentBy(back, back.Send()); len(sent) != 1 || sent[0].Text != fivePasted || sent[0].Shown != fiveLabel {
			t.Fatalf("the stash sent %+v", sent)
		}
	})
	t.Run("a short paste stays text", func(t *testing.T) {
		c := foldComposer()
		c.Update(tea.PasteMsg{Content: "two\nlines"})
		if c.Value() != "two\nlines" {
			t.Fatalf("the prompt holds %q", c.Value())
		}
	})
	t.Run("the key unfolds the chip and folds the edited text back", func(t *testing.T) {
		c := foldComposer()
		c.Update(tea.PasteMsg{Content: fivePasted})
		if _, ok := c.TogglePaste(); !ok || c.Value() != fivePasted+" " {
			t.Fatalf("unfolded into %q", c.Value())
		}
		// Typed at the end of the paste, the text joins it, and so does a paste there, which folds into no chip of its own
		c.Insert("\nand one more")
		c.Update(tea.PasteMsg{Content: "\nl1\nl2\nl3\nl4\nl5"})
		if strings.Contains(c.Value(), "[[") {
			t.Fatalf("a paste inside the unfolded one was folded: %q", c.Value())
		}
		if _, ok := c.TogglePaste(); !ok {
			t.Fatal("the unfolded paste did not fold back")
		}
		folded := fivePasted + "\nand one more\nl1\nl2\nl3\nl4\nl5"
		if c.Value() != PasteLabel(folded)+" " {
			t.Fatalf("folded back into %q", c.Value())
		}
		if sent := sentBy(c, c.Send()); len(sent) != 1 || sent[0].Text != folded {
			t.Fatalf("sent %+v", sent)
		}
		if _, ok := foldComposer().TogglePaste(); ok {
			t.Fatal("a prompt with no chip took the key")
		}
	})
	t.Run("a chip is deleted and crossed as one, and undo brings it back whole", func(t *testing.T) {
		c := foldComposer()
		c.Insert("see ")
		c.Update(tea.PasteMsg{Content: fivePasted})
		c.Action("text.left")
		c.Action("text.left")
		if c.Offset() != len([]rune("see ")) {
			t.Fatalf("two lefts from after the chip went to %d", c.Offset())
		}
		c.Action("text.right")
		c.Action("text.delete.back")
		if c.Value() != "see  " {
			t.Fatalf("one backspace left %q", c.Value())
		}
		c.Action("text.undo")
		if sent := sentBy(c, c.Send()); len(sent) != 1 || sent[0].Text != "see "+fivePasted {
			t.Fatalf("after undo sent %+v", sent)
		}
	})
	t.Run("several pastes in one message, alike ones told apart", func(t *testing.T) {
		c := foldComposer()
		other := strings.Replace(fivePasted, "line three", "line THREE", 1)
		c.Update(tea.PasteMsg{Content: fivePasted})
		c.Insert("and ")
		c.Update(tea.PasteMsg{Content: other})
		c.Update(tea.PasteMsg{Content: fivePasted})
		second := strings.Replace(fiveLabel, "[5 lines]", "[5 lines #2]", 1)
		if want := fiveLabel + " and " + second + " " + fiveLabel + " "; c.Value() != want {
			t.Fatalf("the prompt holds %q, want %q", c.Value(), want)
		}
		sent := sentBy(c, c.Send())
		if len(sent) != 1 || sent[0].Text != fivePasted+" and "+other+" "+fivePasted {
			t.Fatalf("sent %+v", sent)
		}
		// The transcript reads the pastes back from the message as typed and as sent
		pastes, ok := Unfolded(sent[0].Shown, sent[0].Text)
		if !ok || len(pastes) != 3 || pastes[0].Text != fivePasted || pastes[1].Text != other || pastes[1].Label != second ||
			pastes[2].Text != fivePasted {
			t.Fatalf("read back %+v, %v", pastes, ok)
		}
	})
}

func TestUnfolded(t *testing.T) {
	shown := "look at " + fiveLabel + " and say"
	if pastes, ok := Unfolded(shown, "look at "+fivePasted+" and say"); !ok || len(pastes) != 1 || pastes[0].Text != fivePasted {
		t.Fatalf("read back %+v, %v", pastes, ok)
	}
	// A paste that holds the text between two labels is still read whole
	tricky := "one and two\nthree\nfour\nfive\nsix and"
	both := PasteLabel(tricky) + " and " + PasteLabel("x\ny\nz\nw\nv")
	if pastes, ok := Unfolded(both, tricky+" and x\ny\nz\nw\nv"); !ok || len(pastes) != 2 || pastes[0].Text != tricky {
		t.Fatalf("read back %+v, %v", pastes, ok)
	}
	for _, sent := range []string{"", "look at something else and say", "look at " + fivePasted, "say look at " + fivePasted + " and say"} {
		if _, ok := Unfolded(shown, sent); ok {
			t.Errorf("%q was read as the message typed", sent)
		}
	}
	if _, ok := Unfolded("no label here", "no label here"); ok {
		t.Error("a message with no chip was read as one")
	}
}
