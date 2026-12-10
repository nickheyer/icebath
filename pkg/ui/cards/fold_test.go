package cards

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Five lines of test text matching the test fold threshold.
const fivePasted = "The quick brown fox jumps over\nthe lazy dog again and again\nline three\nline four\nthe very last line of it"

// Expected chip label for fivePasted.
const fiveLabel = "[[ [5 lines · 105 characters] ]]"

// sentBy runs a composer command synchronously and collects emitted SubmitMsg values.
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

// recorded is an in-memory prompt history for testing.
type recorded struct{ entries []Entry }

func (r *recorded) Entries() []Entry { return append([]Entry(nil), r.entries...) }
func (r *recorded) Add(e Entry)      { r.entries = append(r.entries, e) }

// foldComposer returns a focused literal composer configured with a 5-line fold threshold.
func foldComposer() *Composer {
	c := stashComposer()
	c.Literal = true
	c.Settings = func() map[string]string { return map[string]string{FoldLines: "5", FoldCharacters: "2000"} }
	c.SetFocus(true)
	return c
}

func TestFoldUnfoldSend(t *testing.T) {
	t.Run("long paste collapses to chip and expands on send", func(t *testing.T) {
		c := foldComposer()
		history := &recorded{}
		c.History = history
		c.Update(tea.PasteMsg{Content: fivePasted + "\n"})
		if c.Value() != fiveLabel+" " {
			t.Fatalf("prompt = %q", c.Value())
		}
		c.Insert("explain this")
		sent := sentBy(c, c.Send())
		if len(sent) != 1 || sent[0].Text != fivePasted+" explain this" || sent[0].Shown != fiveLabel+" explain this" {
			t.Fatalf("sent %+v", sent)
		}
		if entries := history.Entries(); len(entries) != 1 || len(entries[0].Chips) != 1 || entries[0].Chips[0].Text != fivePasted {
			t.Fatalf("history entries = %+v", entries)
		}
		// Recalling the history entry restores its chip and expands on send.
		c.Action("composer.history.prev")
		if sent := sentBy(c, c.Send()); len(sent) != 1 || sent[0].Text != fivePasted+" explain this" {
			t.Fatalf("recalled send = %+v", sent)
		}
	})
	t.Run("chip persists across restarts in draft and stash", func(t *testing.T) {
		dir := t.TempDir()
		reopened := func() *Composer {
			look, _ := theme.Named(stylefile.DefaultName)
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
			t.Fatalf("restored draft = %q", again.Value())
		}
		if sent := sentBy(again, again.Send()); len(sent) != 1 || sent[0].Text != fivePasted+" in the draft" ||
			sent[0].Shown != fiveLabel+" in the draft" {
			t.Fatalf("draft send = %+v", sent)
		}
		stashed := reopened()
		settle(stashed, stashed.StashIn(dir, "session-2"))
		settle(stashed, stashed.Update(tea.PasteMsg{Content: fivePasted}))
		settle(stashed, stashed.Action("composer.stash"))
		back := reopened()
		settle(back, back.StashIn(dir, "session-2"))
		settle(back, back.Action("composer.stash"))
		if back.Value() != fiveLabel+" " {
			t.Fatalf("unstashed prompt = %q", back.Value())
		}
		if sent := sentBy(back, back.Send()); len(sent) != 1 || sent[0].Text != fivePasted || sent[0].Shown != fiveLabel {
			t.Fatalf("stash send = %+v", sent)
		}
	})
	t.Run("short paste stays inline", func(t *testing.T) {
		c := foldComposer()
		c.Update(tea.PasteMsg{Content: "two\nlines"})
		if c.Value() != "two\nlines" {
			t.Fatalf("prompt = %q", c.Value())
		}
	})
	t.Run("toggle key unfolds chip and refolds edited text", func(t *testing.T) {
		c := foldComposer()
		c.Update(tea.PasteMsg{Content: fivePasted})
		if _, ok := c.TogglePaste(); !ok || c.Value() != fivePasted+" " {
			t.Fatalf("unfolded into %q", c.Value())
		}
		// Appending text or pasting inside an unfolded paste merges into it without folding.
		c.Insert("\nand one more")
		c.Update(tea.PasteMsg{Content: "\nl1\nl2\nl3\nl4\nl5"})
		if strings.Contains(c.Value(), "[[") {
			t.Fatalf("paste inside unfolded text was folded: %q", c.Value())
		}
		if _, ok := c.TogglePaste(); !ok {
			t.Fatal("unfolded paste failed to refold")
		}
		folded := fivePasted + "\nand one more\nl1\nl2\nl3\nl4\nl5"
		if c.Value() != pasted.Label(folded, 0)+" " {
			t.Fatalf("refolded value = %q", c.Value())
		}
		if sent := sentBy(c, c.Send()); len(sent) != 1 || sent[0].Text != folded {
			t.Fatalf("sent %+v", sent)
		}
		if _, ok := foldComposer().TogglePaste(); ok {
			t.Fatal("TogglePaste succeeded with no chips present")
		}
	})
	t.Run("chip deletes and navigates atomically and undoes cleanly", func(t *testing.T) {
		c := foldComposer()
		c.Insert("see ")
		c.Update(tea.PasteMsg{Content: fivePasted})
		c.Action("text.left")
		c.Action("text.left")
		if c.Offset() != len([]rune("see ")) {
			t.Fatalf("cursor offset = %d, want %d", c.Offset(), len([]rune("see ")))
		}
		c.Action("text.right")
		c.Action("text.delete.back")
		if c.Value() != "see  " {
			t.Fatalf("prompt after backspace = %q, want %q", c.Value(), "see  ")
		}
		c.Action("text.undo")
		if sent := sentBy(c, c.Send()); len(sent) != 1 || sent[0].Text != "see "+fivePasted {
			t.Fatalf("send after undo = %+v", sent)
		}
	})
	t.Run("multiple pastes differentiate identical counts", func(t *testing.T) {
		c := foldComposer()
		other := strings.Replace(fivePasted, "line three", "line THREE", 1)
		c.Update(tea.PasteMsg{Content: fivePasted})
		c.Insert("and ")
		c.Update(tea.PasteMsg{Content: other})
		c.Update(tea.PasteMsg{Content: fivePasted})
		second := strings.Replace(fiveLabel, " characters]", " characters #2]", 1)
		if want := fiveLabel + " and " + second + " " + fiveLabel + " "; c.Value() != want {
			t.Fatalf("prompt = %q, want %q", c.Value(), want)
		}
		sent := sentBy(c, c.Send())
		if len(sent) != 1 || sent[0].Text != fivePasted+" and "+other+" "+fivePasted {
			t.Fatalf("sent %+v", sent)
		}
		// Verify pasted.Unfolded recovers all paste chips from Shown and Text.
		pastes, ok := pasted.Unfolded(sent[0].Shown, sent[0].Text)
		if !ok || len(pastes) != 3 || pastes[0].Text != fivePasted || pastes[1].Text != other || pastes[1].Label != second ||
			pastes[2].Text != fivePasted {
			t.Fatalf("unfolded = %+v, ok = %v", pastes, ok)
		}
	})
}
