package cards

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Texts of the prompts of a stash, the newest first
func stashTexts(s *Stash) []string {
	var out []string
	for _, entry := range s.Items() {
		out = append(out, entry.Text)
	}
	return out
}

// A stash holding the three prompts, the panel open over them
func threeStashed() *Stash {
	s := &Stash{}
	for _, text := range []string{"oldest", "middle", "newest"} {
		s.Push(Stashed{Text: text})
	}
	s.Open()
	return s
}

func TestStash(t *testing.T) {
	t.Run("blank prompts are refused", func(t *testing.T) {
		for _, text := range []string{"", "  \n \n  ", "\t"} {
			s := &Stash{}
			if s.Push(Stashed{Text: text}) || s.Len() != 0 {
				t.Fatalf("%q was put aside", text)
			}
		}
		if _, ok := (&Stash{}).Pop(0); ok {
			t.Fatal("an empty stash gave a prompt back")
		}
		if (&Stash{}).Open() || (&Stash{}).Delete() {
			t.Fatal("the panel opened or deleted over an empty stash")
		}
		if _, ok := (&Stash{}).Take(); ok {
			t.Fatal("an empty stash gave the highlighted prompt back")
		}
	})
	t.Run("a prompt of images alone is put aside", func(t *testing.T) {
		s := &Stash{}
		if !s.Push(Stashed{Files: []StashedFile{{Path: "/tmp/a.png", Media: "image/png"}}}) || s.Len() != 1 {
			t.Fatal("a prompt of images alone was refused")
		}
	})
	t.Run("a prompt comes back exactly as it was", func(t *testing.T) {
		for _, text := range []string{"\n  leading blank and indented\n", "para one\n\npara two\n\n\npara three", "tabs\there\tand\there   ",
			"unicode ünïcödé 中文 🎉 mixed"} {
			s := &Stash{}
			files := []StashedFile{{Path: "/tmp/one.png", Media: "image/png"}}
			s.Push(Stashed{Text: text, Cursor: 3, Files: files, Chips: []Chip{{Kind: "paste", Label: "[[ x ]]", Text: "x"}}})
			files[0].Path = "/tmp/changed.png"
			back, ok := s.Pop(0)
			if !ok || back.Text != text || back.Cursor != 3 || len(back.Chips) != 1 || back.Files[0].Path != "/tmp/one.png" || s.Len() != 0 {
				t.Fatalf("%q came back as %+v", text, back)
			}
		}
	})
	t.Run("the newest comes first and nothing is overwritten", func(t *testing.T) {
		s := &Stash{}
		for _, text := range []string{"oldest", "middle", "newest"} {
			s.Push(Stashed{Text: text})
		}
		if got := stashTexts(s); !slices.Equal(got, []string{"newest", "middle", "oldest"}) {
			t.Fatalf("order %q", got)
		}
		if back, _ := s.Pop(0); back.Text != "newest" {
			t.Fatalf("the first pop gave %q", back.Text)
		}
	})
	t.Run("a full stash lets go of the oldest", func(t *testing.T) {
		s := &Stash{}
		for i := range MaxStashed + 5 {
			s.Push(Stashed{Text: "draft " + strconv.Itoa(i)})
		}
		got := stashTexts(s)
		if len(got) != MaxStashed || got[0] != "draft 24" || got[len(got)-1] != "draft 5" {
			t.Fatalf("kept %q", got)
		}
	})
	t.Run("the key does what alpha's table says", func(t *testing.T) {
		s := &Stash{}
		if step, _ := s.Step(Stashed{}); step != StashNothing {
			t.Fatalf("an empty prompt over an empty stash: %v", step)
		}
		if step, _ := s.Step(Stashed{Text: "a long prompt\nwith lines\n"}); step != StashKept || s.Len() != 1 {
			t.Fatalf("a prompt with text: %v, %d put aside", step, s.Len())
		}
		if step, back := s.Step(Stashed{Text: "   "}); step != StashBack || back.Text != "a long prompt\nwith lines\n" || s.Len() != 0 {
			t.Fatalf("a blank prompt over one: %v %q", step, back.Text)
		}
		s.Push(Stashed{Text: "first"})
		s.Push(Stashed{Text: "second"})
		if step, _ := s.Step(Stashed{}); step != StashBrowse || !s.Opened() || s.Len() != 2 {
			t.Fatalf("an empty prompt over two: %v, open %v, %d", step, s.Opened(), s.Len())
		}
		if step, _ := s.Step(Stashed{Text: "typed meanwhile"}); step != StashClosed || s.Opened() || s.Len() != 2 {
			t.Fatalf("the key over the open panel: %v, open %v, %d", step, s.Opened(), s.Len())
		}
		if step, _ := (&Stash{}).Step(Stashed{Files: []StashedFile{{Path: "/tmp/x.png"}}}); step != StashKept {
			t.Fatalf("a prompt of images alone: %v", step)
		}
	})
	t.Run("the panel moves, deletes and brings back", func(t *testing.T) {
		three := threeStashed()
		if !three.Opened() || three.Highlighted() != 0 {
			t.Fatal("the panel opened elsewhere than on the newest")
		}
		for _, step := range []struct{ delta, want int }{{1, 1}, {1, 2}, {1, 2}, {-5, 0}} {
			if got := three.Move(step.delta); got != step.want {
				t.Fatalf("a move of %d went to %d, want %d", step.delta, got, step.want)
			}
		}
		three.Move(1)
		back, ok := three.Take()
		if !ok || back.Text != "middle" || three.Opened() || !slices.Equal(stashTexts(three), []string{"newest", "oldest"}) {
			t.Fatalf("took %q, left %q", back.Text, stashTexts(three))
		}
		three = threeStashed()
		three.Move(1)
		if !three.Delete() || !three.Opened() || !slices.Equal(stashTexts(three), []string{"newest", "oldest"}) {
			t.Fatalf("a delete left %q, open %v", stashTexts(three), three.Opened())
		}
		three = threeStashed()
		three.Move(2)
		if three.Delete(); three.Highlighted() != 1 {
			t.Fatalf("deleting the last row left the highlight on %d", three.Highlighted())
		}
		for three.Delete() {
		}
		if three.Len() != 0 || three.Opened() {
			t.Fatal("deleting everything left the panel open")
		}
		three = threeStashed()
		if three.Push(Stashed{Text: "brand new"}); three.Opened() {
			t.Fatal("putting a prompt aside left the panel open")
		}
		for _, i := range []int{99, -1} {
			if _, ok := threeStashed().Pop(i); ok {
				t.Fatalf("a pop of %d gave a prompt back", i)
			}
		}
	})
	t.Run("the preview is one line of alpha's", func(t *testing.T) {
		for text, want := range map[string]string{"": "", "hello world": "hello world", "a\nb": "a ⏎ b", "a\r\nb": "a ⏎ b",
			"a     b\t\tc": "a b c"} {
			if got := StashPreview(text, stashPreview); got != want {
				t.Fatalf("%q previewed as %q, want %q", text, got, want)
			}
		}
		if got := StashPreview(strings.Repeat("x\n", 30), 200); strings.Contains(got, "\n") {
			t.Fatalf("%q holds a line break", got)
		}
		if got := StashPreview(strings.Repeat("y", 500), 20); utf8.RuneCountInString(got) != 20 || !strings.HasSuffix(got, "...") {
			t.Fatalf("%q is not cut to 20 with an ellipsis", got)
		}
	})
}

// Runs a command of the composer as the program would: what it read off the UI loop handed back to it, batches run in turn, everything
// else, such as notices, left alone
func settle(c *Composer, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, each := range msg {
			settle(c, each)
		}
	case ComposerMsg:
		settle(c, c.Update(msg))
	}
}

// A composer of the default style and keys, keeping nothing of its drafts
func stashComposer() *Composer {
	look, _ := theme.Named(theme.DefaultName)
	return NewComposer(look, keys.Default(), "", nil)
}

// Puts the text aside through the key, as a person does
func stashText(c *Composer, text string) {
	settle(c, c.SetValue(text))
	settle(c, c.Action("composer.stash"))
}

func TestStashKeptAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	c := stashComposer()
	settle(c, c.StashIn(dir, "session-1"))
	stashText(c, "the first message\nof two lines")
	stashText(c, "the second")
	if c.Value() != "" || len(c.PutAside()) != 2 {
		t.Fatalf("the prompt holds %q and %d are put aside", c.Value(), len(c.PutAside()))
	}
	if _, err := os.Stat(StashPath(dir, "session-1")); err != nil {
		t.Fatalf("the stash of the session is not on disk: %v", err)
	}
	// The window starts again: a new composer bound to the same session reads what was put aside
	again := stashComposer()
	settle(again, again.StashIn(dir, "session-1"))
	kept := again.PutAside()
	if len(kept) != 2 || kept[0].Text != "the second" || kept[1].Text != "the first message\nof two lines" || kept[1].Cursor != 30 {
		t.Fatalf("read back %+v", kept)
	}
	// The key over two opens the panel, the older one is brought back with its cursor, and one is left on disk
	settle(again, again.Action("composer.stash"))
	if !again.Stashing() {
		t.Fatal("the key over two put aside opened no panel")
	}
	settle(again, again.Action("stash.down"))
	settle(again, again.Action("stash.restore"))
	if again.Value() != "the first message\nof two lines" || again.Offset() != 30 || again.Stashing() {
		t.Fatalf("brought back %q at %d", again.Value(), again.Offset())
	}
	third := stashComposer()
	settle(third, third.StashIn(dir, "session-1"))
	if texts := third.PutAside(); len(texts) != 1 || texts[0].Text != "the second" {
		t.Fatalf("after a restart %+v is left", texts)
	}
	// A full stash keeps the newest on disk too
	for i := range MaxStashed + 5 {
		stashText(third, "draft "+strconv.Itoa(i))
	}
	full := stashComposer()
	settle(full, full.StashIn(dir, "session-1"))
	if kept := full.PutAside(); len(kept) != MaxStashed || kept[0].Text != "draft 24" {
		t.Fatalf("a full stash read back %d, the newest %q", len(kept), kept[0].Text)
	}
	// What was put aside before a session was bound moves to the session once one is
	early := stashComposer()
	stashText(early, "before any session")
	settle(early, early.StashIn(dir, "session-2"))
	moved := stashComposer()
	settle(moved, moved.StashIn(dir, "session-2"))
	if kept := moved.PutAside(); len(kept) != 1 || kept[0].Text != "before any session" {
		t.Fatalf("the session made later holds %+v", kept)
	}
}
