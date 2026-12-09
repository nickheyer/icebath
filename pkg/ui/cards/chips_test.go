package cards

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// sentPrompts is an in-memory prompt history for a window
type sentPrompts []Entry

func (s *sentPrompts) Entries() []Entry { return slices.Clone(*s) }

func (s *sentPrompts) Add(e Entry) { *s = append(*s, e) }

// sending runs a composer command the way the program runs it, passes the results read off the UI loop back to the composer, and collects
// the messages that the composer sends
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

// A file attached to the prompt stays with the prompt for the session where the user attached it. The prompt bound to another session has
// no attached files, and the draft for the first session brings the file back with its text. A message sent with the file keeps it in the
// history, a recalled entry brings the file back by its path and sends it again with its bytes, the draft after the last entry has its
// own files again, and a recalled file that is gone is dropped rather than sent
func TestAttachedFilesStayWithTheirPrompt(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "shot.png")
	bytes := []byte("the bytes of an image")
	if err := os.WriteFile(image, bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	c := stashComposer()
	c.SetDraftDir(dir)
	history := &sentPrompts{}
	c.History = history
	settle(c, c.Bind("first"))
	settle(c, c.SetValue("look at this"))
	settle(c, c.Attach(image))
	if got := c.Attachments(); !slices.Equal(got, []string{image}) {
		t.Fatalf("the prompt has the files %v after attaching %s", got, image)
	}
	settle(c, c.Bind("second"))
	if c.Value() != "" || len(c.Attachments()) != 0 {
		t.Fatalf("the prompt bound to another session has %q and the files %v", c.Value(), c.Attachments())
	}
	settle(c, c.Bind("first"))
	if c.Value() != "look at this" || !slices.Equal(c.Attachments(), []string{image}) {
		t.Fatalf("the first session draft came back as %q with the files %v", c.Value(), c.Attachments())
	}
	sent := sending(c, c.Send())
	if len(sent) != 1 || len(sent[0].Attachments) != 1 || string(sent[0].Attachments[0].Data) != string(bytes) {
		t.Fatalf("the message went as %+v", sent)
	}
	if len(c.Attachments()) != 0 || len(*history) != 1 || !slices.Equal(attachedPaths((*history)[0].Chips), []string{image}) {
		t.Fatalf("after the send the prompt has the files %v and the history %+v", c.Attachments(), *history)
	}
	settle(c, c.Action("composer.history.prev"))
	if c.Value() != "look at this" || !slices.Equal(c.Attachments(), []string{image}) {
		t.Fatalf("the recalled entry reads %q with the files %v", c.Value(), c.Attachments())
	}
	settle(c, c.Action("composer.history.next"))
	if c.Value() != "" || len(c.Attachments()) != 0 {
		t.Fatalf("the draft after the last entry reads %q with the files %v", c.Value(), c.Attachments())
	}
	settle(c, c.Action("composer.history.prev"))
	again := sending(c, c.Send())
	if len(again) != 1 || len(again[0].Attachments) != 1 || string(again[0].Attachments[0].Data) != string(bytes) {
		t.Fatalf("the recalled entry went as %+v", again)
	}
	if err := os.Remove(image); err != nil {
		t.Fatal(err)
	}
	settle(c, c.Action("composer.history.prev"))
	if c.Value() != "look at this" || len(c.Attachments()) != 0 {
		t.Fatalf("a recalled entry with a missing file reads %q with the files %v", c.Value(), c.Attachments())
	}
}
