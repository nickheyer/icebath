package cards

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// sentPrompts is an in-memory prompt history for testing.
type sentPrompts []Entry

func (s *sentPrompts) Entries() []Entry { return slices.Clone(*s) }

func (s *sentPrompts) Add(e Entry) { *s = append(*s, e) }

// sending executes a composer command synchronously, feeding ComposerMsg updates back until SubmitMsg results are collected.
func sending(c *Composer, cmd tea.Cmd) []SubmitMsg {
	if cmd == nil {
		return nil
	}
	var sent []SubmitMsg
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, each := range msg {
			sent = append(sent, sending(c, each)...)
		}
	case ComposerMsg:
		sent = append(sent, sending(c, c.Update(msg))...)
	case SubmitMsg:
		sent = append(sent, msg)
	}
	return sent
}

// Verify per-session attachment isolation, draft restoration, history recall, and missing-file cleanup.
func TestAttachedFilesStayWithTheirPrompt(t *testing.T) {
	dir := t.TempDir()
	shot := filepath.Join(dir, "shot.png")
	var raw bytes.Buffer
	if err := png.Encode(&raw, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	pngBytes := raw.Bytes()
	if err := os.WriteFile(shot, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	c := stashComposer()
	c.SetDraftDir(dir)
	history := &sentPrompts{}
	c.History = history
	settle(c, c.Bind("first"))
	settle(c, c.SetValue("look at this"))
	settle(c, c.Attach(shot))
	if got := c.Attachments(); !slices.Equal(got, []string{shot}) {
		t.Fatalf("got attachments %v after attaching %s, want [%s]", got, shot, shot)
	}
	settle(c, c.Bind("second"))
	if c.Value() != "" || len(c.Attachments()) != 0 {
		t.Fatalf("other session composer has value %q and attachments %v, want empty", c.Value(), c.Attachments())
	}
	settle(c, c.Bind("first"))
	if c.Value() != "look at this" || !slices.Equal(c.Attachments(), []string{shot}) {
		t.Fatalf("restored draft = %q, attachments = %v", c.Value(), c.Attachments())
	}
	sent := sending(c, c.Send())
	if len(sent) != 1 || len(sent[0].Attachments) != 1 || !bytes.Equal(sent[0].Attachments[0].Data, pngBytes) {
		t.Fatalf("sent = %+v, want 1 message with matching attachment data", sent)
	}
	if len(c.Attachments()) != 0 || len(*history) != 1 || !slices.Equal(attachedPaths((*history)[0].Chips), []string{shot}) {
		t.Fatalf("after send: attachments = %v, history = %+v", c.Attachments(), *history)
	}
	settle(c, c.Action("composer.history.prev"))
	if c.Value() != "look at this" || !slices.Equal(c.Attachments(), []string{shot}) {
		t.Fatalf("recalled entry = %q, attachments = %v", c.Value(), c.Attachments())
	}
	settle(c, c.Action("composer.history.next"))
	if c.Value() != "" || len(c.Attachments()) != 0 {
		t.Fatalf("draft after last entry = %q, attachments = %v", c.Value(), c.Attachments())
	}
	settle(c, c.Action("composer.history.prev"))
	again := sending(c, c.Send())
	if len(again) != 1 || len(again[0].Attachments) != 1 || !bytes.Equal(again[0].Attachments[0].Data, pngBytes) {
		t.Fatalf("re-sent recalled entry = %+v, want matching attachment data", again)
	}
	if err := os.Remove(shot); err != nil {
		t.Fatal(err)
	}
	settle(c, c.Action("composer.history.prev"))
	if c.Value() != "look at this" || len(c.Attachments()) != 0 {
		t.Fatalf("recalled entry with missing file = %q, attachments = %v", c.Value(), c.Attachments())
	}
}
