package cards

import (
	"os"
	"slices"
	"strconv"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/stylefile"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// stashTexts returns the prompt texts in s from newest to oldest.
func stashTexts(s *Stash) []string {
	var out []string
	for _, entry := range s.Items() {
		out = append(out, entry.Text)
	}
	return out
}

// threeStashed returns an open Stash containing three sample prompts.
func threeStashed() *Stash {
	s := &Stash{}
	for _, text := range []string{"oldest", "middle", "newest"} {
		s.Push(Stashed{Text: text})
	}
	s.Open()
	return s
}

func TestStash(t *testing.T) {
	t.Run("blank prompts are rejected", func(t *testing.T) {
		for _, text := range []string{"", "  \n \n  ", "\t"} {
			s := &Stash{}
			if s.Push(Stashed{Text: text}) || s.Len() != 0 {
				t.Fatalf("%q was unexpectedly stashed", text)
			}
		}
		if _, ok := (&Stash{}).Pop(0); ok {
			t.Fatal("Pop(0) succeeded on an empty stash")
		}
		if (&Stash{}).Open() || (&Stash{}).Delete() {
			t.Fatal("Open or Delete succeeded on an empty stash")
		}
		if _, ok := (&Stash{}).Take(); ok {
			t.Fatal("Take succeeded on an empty stash")
		}
	})
	t.Run("image-only prompt is stashed", func(t *testing.T) {
		s := &Stash{}
		if !s.Push(Stashed{Files: []StashedFile{{Path: "/tmp/a.png", Media: "image/png"}}}) || s.Len() != 1 {
			t.Fatal("image-only prompt was rejected")
		}
	})
	t.Run("prompt round-trips unchanged", func(t *testing.T) {
		for _, text := range []string{"\n  leading blank and indented\n", "para one\n\npara two\n\n\npara three", "tabs\there\tand\there   ",
			"unicode ünïcödé 中文 🎉 mixed"} {
			s := &Stash{}
			files := []StashedFile{{Path: "/tmp/one.png", Media: "image/png"}}
			s.Push(Stashed{Text: text, Cursor: 3, Files: files, Chips: []Chip{{Kind: "paste", Label: "[[ x ]]", Text: "x"}}})
			files[0].Path = "/tmp/changed.png"
			back, ok := s.Pop(0)
			if !ok || back.Text != text || back.Cursor != 3 || len(back.Chips) != 1 || back.Files[0].Path != "/tmp/one.png" || s.Len() != 0 {
				t.Fatalf("%q round-tripped as %+v", text, back)
			}
		}
	})
	t.Run("newest comes first without overwriting", func(t *testing.T) {
		s := &Stash{}
		for _, text := range []string{"oldest", "middle", "newest"} {
			s.Push(Stashed{Text: text})
		}
		if got := stashTexts(s); !slices.Equal(got, []string{"newest", "middle", "oldest"}) {
			t.Fatalf("order %q", got)
		}
		if back, _ := s.Pop(0); back.Text != "newest" {
			t.Fatalf("first Pop returned %q, want newest", back.Text)
		}
	})
	t.Run("full stash evicts oldest prompt", func(t *testing.T) {
		s := &Stash{}
		for i := range MaxStashed + 5 {
			s.Push(Stashed{Text: "draft " + strconv.Itoa(i)})
		}
		got := stashTexts(s)
		if len(got) != MaxStashed || got[0] != "draft 24" || got[len(got)-1] != "draft 5" {
			t.Fatalf("kept %q", got)
		}
	})
	t.Run("step transitions", func(t *testing.T) {
		s := &Stash{}
		if step, _ := s.Step(Stashed{}); step != StashNothing {
			t.Fatalf("empty draft on empty stash = %v, want StashNothing", step)
		}
		if step, _ := s.Step(Stashed{Text: "a long prompt\nwith lines\n"}); step != StashKept || s.Len() != 1 {
			t.Fatalf("non-empty draft = %v, len = %d", step, s.Len())
		}
		if step, back := s.Step(Stashed{Text: "   "}); step != StashBack || back.Text != "a long prompt\nwith lines\n" || s.Len() != 0 {
			t.Fatalf("blank draft on single stash = %v %q", step, back.Text)
		}
		s.Push(Stashed{Text: "first"})
		s.Push(Stashed{Text: "second"})
		if step, _ := s.Step(Stashed{}); step != StashBrowse || !s.Opened() || s.Len() != 2 {
			t.Fatalf("blank draft on multiple stashes = %v, open = %v, len = %d", step, s.Opened(), s.Len())
		}
		if step, _ := s.Step(Stashed{Text: "typed meanwhile"}); step != StashClosed || s.Opened() || s.Len() != 2 {
			t.Fatalf("step while panel open = %v, open = %v, len = %d", step, s.Opened(), s.Len())
		}
		if step, _ := (&Stash{}).Step(Stashed{Files: []StashedFile{{Path: "/tmp/x.png"}}}); step != StashKept {
			t.Fatalf("image-only draft = %v, want StashKept", step)
		}
	})
	t.Run("panel moves, deletes, and restores", func(t *testing.T) {
		three := threeStashed()
		if !three.Opened() || three.Highlighted() != 0 {
			t.Fatal("panel did not open at index 0")
		}
		for _, step := range []struct{ delta, want int }{{1, 1}, {1, 2}, {1, 2}, {-5, 0}} {
			if got := three.Move(step.delta); got != step.want {
				t.Fatalf("Move(%d) = %d, want %d", step.delta, got, step.want)
			}
		}
		three.Move(1)
		back, ok := three.Take()
		if !ok || back.Text != "middle" || three.Opened() || !slices.Equal(stashTexts(three), []string{"newest", "oldest"}) {
			t.Fatalf("Take returned %q, remaining %q", back.Text, stashTexts(three))
		}
		three = threeStashed()
		three.Move(1)
		if !three.Delete() || !three.Opened() || !slices.Equal(stashTexts(three), []string{"newest", "oldest"}) {
			t.Fatalf("after Delete: remaining = %q, open = %v", stashTexts(three), three.Opened())
		}
		three = threeStashed()
		three.Move(2)
		if three.Delete(); three.Highlighted() != 1 {
			t.Fatalf("highlighted index after deleting last row = %d, want 1", three.Highlighted())
		}
		for three.Delete() {
		}
		if three.Len() != 0 || three.Opened() {
			t.Fatal("panel remained open after deleting all items")
		}
		three = threeStashed()
		if three.Push(Stashed{Text: "brand new"}); three.Opened() {
			t.Fatal("panel remained open after Push")
		}
		for _, i := range []int{99, -1} {
			if _, ok := threeStashed().Pop(i); ok {
				t.Fatalf("Pop(%d) succeeded unexpectedly", i)
			}
		}
	})
}

// settle executes a composer command synchronously, feeding ComposerMsg updates back and ignoring other messages.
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

// stashComposer creates a Composer with default theme and keys and no disk persistence.
func stashComposer() *Composer {
	look, _ := theme.Named(stylefile.DefaultName)
	return NewComposer(look, keys.Default(), "", nil)
}

// stashText sets the composer value and triggers the stash action.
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
		t.Fatalf("prompt = %q, stashed count = %d", c.Value(), len(c.PutAside()))
	}
	if _, err := os.Stat(StashPath(dir, "session-1")); err != nil {
		t.Fatalf("session stash file missing: %v", err)
	}
	// Reopen composer bound to the same session and verify persisted stash entries.
	again := stashComposer()
	settle(again, again.StashIn(dir, "session-1"))
	kept := again.PutAside()
	if len(kept) != 2 || kept[0].Text != "the second" || kept[1].Text != "the first message\nof two lines" || kept[1].Cursor != 30 {
		t.Fatalf("reloaded stash = %+v", kept)
	}
	// Opening the stash panel, moving down, and restoring recovers the older entry and its cursor.
	settle(again, again.Action("composer.stash"))
	if !again.Stashing() {
		t.Fatal("stash action did not open the panel")
	}
	settle(again, again.Action("stash.down"))
	settle(again, again.Action("stash.restore"))
	if again.Value() != "the first message\nof two lines" || again.Offset() != 30 || again.Stashing() {
		t.Fatalf("restored %q at offset %d", again.Value(), again.Offset())
	}
	third := stashComposer()
	settle(third, third.StashIn(dir, "session-1"))
	if texts := third.PutAside(); len(texts) != 1 || texts[0].Text != "the second" {
		t.Fatalf("remaining after restart = %+v", texts)
	}
	// Verify disk persistence enforces MaxStashed, keeping the newest entries.
	for i := range MaxStashed + 5 {
		stashText(third, "draft "+strconv.Itoa(i))
	}
	full := stashComposer()
	settle(full, full.StashIn(dir, "session-1"))
	if kept := full.PutAside(); len(kept) != MaxStashed || kept[0].Text != "draft 24" {
		t.Fatalf("full stash reloaded %d entries, newest %q", len(kept), kept[0].Text)
	}
	// Prompts stashed before session binding migrate to the bound session.
	early := stashComposer()
	stashText(early, "before any session")
	settle(early, early.StashIn(dir, "session-2"))
	moved := stashComposer()
	settle(moved, moved.StashIn(dir, "session-2"))
	if kept := moved.PutAside(); len(kept) != 1 || kept[0].Text != "before any session" {
		t.Fatalf("migrated session stash = %+v", kept)
	}
}
