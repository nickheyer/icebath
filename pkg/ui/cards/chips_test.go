package cards

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// Prompts sent, kept in memory as the history of a window keeps them
type sentPrompts []Entry

func (s *sentPrompts) Entries() []Entry { return slices.Clone(*s) }

func (s *sentPrompts) Add(e Entry) { *s = append(*s, e) }

// Runs a command of the composer as the program would, what it read off the UI loop handed back to it, gathering the messages it sends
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

// A file attached to the prompt stays with the prompt of the session it was attached in: the prompt bound to another session holds none of
// it, and the first session's draft brings it back with its text. A message sent with it keeps it in the history, a recalled entry
// brings it back by its path and sends it again with its bytes, the draft past the newest entry has its own files again, and a recalled
// file that is gone is let go of rather than sent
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
		t.Fatalf("the prompt holds the files %v after attaching %s", got, image)
	}
	settle(c, c.Bind("second"))
	if c.Value() != "" || len(c.Attachments()) != 0 {
		t.Fatalf("the prompt bound to another session holds %q and the files %v", c.Value(), c.Attachments())
	}
	settle(c, c.Bind("first"))
	if c.Value() != "look at this" || !slices.Equal(c.Attachments(), []string{image}) {
		t.Fatalf("the draft of the first session came back as %q with the files %v", c.Value(), c.Attachments())
	}
	sent := sending(c, c.Send())
	if len(sent) != 1 || len(sent[0].Attachments) != 1 || string(sent[0].Attachments[0].Data) != string(bytes) {
		t.Fatalf("the message went as %+v", sent)
	}
	if len(c.Attachments()) != 0 || len(*history) != 1 || !slices.Equal(attachedPaths((*history)[0].Chips), []string{image}) {
		t.Fatalf("after the send the prompt holds the files %v and the history %+v", c.Attachments(), *history)
	}
	settle(c, c.Action("composer.history.prev"))
	if c.Value() != "look at this" || !slices.Equal(c.Attachments(), []string{image}) {
		t.Fatalf("the recalled entry reads %q with the files %v", c.Value(), c.Attachments())
	}
	settle(c, c.Action("composer.history.next"))
	if c.Value() != "" || len(c.Attachments()) != 0 {
		t.Fatalf("the draft past the newest entry reads %q with the files %v", c.Value(), c.Attachments())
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
		t.Fatalf("a recalled entry whose file is gone reads %q with the files %v", c.Value(), c.Attachments())
	}
}
