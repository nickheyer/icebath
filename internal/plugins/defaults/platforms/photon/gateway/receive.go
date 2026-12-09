package gateway

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// fileWait is how long a chat waits for the file after iMessage writes the object replacement character, previewFor is how long after a
// link the preview pictures that iMessage sends for the link are skipped, and sentKept is the number of sent messages that icebath
// remembers
const (
	fileWait   = 15 * time.Second
	previewFor = 30 * time.Second
	sentKept   = 1000
)

// objectReplacement is the character that iMessage writes where a file is still on its way, and previewSuffix is the file name suffix
// on the preview pictures that iMessage sends with a link
const (
	objectReplacement = string(rune(0xfffc))
	previewSuffix     = ".pluginpayloadattachment"
)

// directChat matches the iMessage ID for a chat with one person, onlyLink matches a text that is only a web address, and linked matches
// a web address anywhere in a text
var (
	directChat = regexp.MustCompile(`^any;-;(\+\d{6,})$`)
	onlyLink   = regexp.MustCompile(`^https?://\S+$`)
	linked     = regexp.MustCompile(`(?i)https?://[^\s)'"<>]+`)
)

// event is one report from the program: a message, a mark on a message, or a read receipt for a message
type event struct {
	ID    string `json:"messageId"`
	Space struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		Phone string `json:"phone"`
	} `json:"space"`
	Sender struct {
		ID string `json:"id"`
	} `json:"sender"`
	Content   content `json:"content"`
	Timestamp string  `json:"timestamp"`
}

// content is the message content, by type: text, a link, a file or a voice message, a group of several of those, a reply to another
// message, a mark on a message, or a picked poll option
type content struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	URL     string `json:"url"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	// A file: the file ID, name, media type, size in bytes and duration in seconds, and the file bytes in base64 when the file was small
	// enough to send inline
	FileID   string  `json:"id"`
	Name     string  `json:"name"`
	MIME     string  `json:"mimeType"`
	Size     int64   `json:"size"`
	Duration float64 `json:"duration"`
	Data     string  `json:"data"`
	Items    []struct {
		Content content `json:"content"`
	} `json:"items"`
	// A reply or a mark: the reply content, the target message ID, the target direction that shows who sent the target message, the
	// target message text up to a fixed length, and the mark emoji. Selected is true when the user picks a poll option and false when the
	// user clears the pick
	Inner     *content `json:"content"`
	Target    string   `json:"targetMessageId"`
	Direction string   `json:"targetDirection"`
	TargetSay string   `json:"targetText"`
	Emoji     string   `json:"emoji"`
	Selected  *bool    `json:"selected"`
}

// chatKey returns the key for a chat ID: the phone number for a chat with one person, both for an iMessage ID such as any;-;+15551234567
// and for a bare number, and the ID unchanged for any other chat
func chatKey(id string) string {
	if found := directChat.FindStringSubmatch(id); found != nil {
		return found[1]
	}
	return id
}

// bareLink returns the trimmed text when it is only a web address with a host, or an empty string otherwise
func bareLink(text string) string {
	text = strings.TrimSpace(text)
	if !onlyLink.MatchString(text) {
		return ""
	}
	if parsed, err := url.Parse(text); err != nil || parsed.Host == "" {
		return ""
	}
	return text
}

// link returns the link text for the agent: the title, the summary when it differs from the title, and the URL, each on a separate line
func (c content) link() string {
	summary := strings.TrimSpace(c.Summary)
	if summary == strings.TrimSpace(c.Title) {
		summary = ""
	}
	var parts []string
	for _, part := range []string{strings.TrimSpace(c.Title), summary, strings.TrimSpace(c.URL)} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n")
}

// preview reports whether the content is a preview picture that iMessage sends with a link, or a group that has only such pictures. These
// pictures are not files that a user sent
func (c content) preview() bool {
	switch c.Type {
	case "attachment":
		return strings.Contains(strings.ToLower(c.Name), previewSuffix) || strings.Contains(strings.ToLower(c.FileID), previewSuffix)
	case "group":
		for _, item := range c.Items {
			if !item.Content.preview() {
				return false
			}
		}
		return len(c.Items) > 0
	}
	return false
}

// onlyLink returns the web address when the content is only a link, or an empty string otherwise. For a group, it returns the first
// item that is only a link
func (c content) onlyLink() string {
	switch c.Type {
	case "text":
		return bareLink(c.Text)
	case "richlink":
		return bareLink(c.URL)
	case "group":
		for _, item := range c.Items {
			if found := item.Content.onlyLink(); found != "" {
				return found
			}
		}
	}
	return ""
}

// file saves a file that arrived with its bytes in the profile folder and returns it in the host format. For a file that arrived without
// its bytes, or that icebath cannot decode or save, it returns a note that describes the file instead
func (b *bridge) file(c content) (gateway.File, string) {
	voice := c.Type == "voice" || strings.HasSuffix(strings.ToLower(c.Name), ".caf") || c.MIME == "audio/x-caf"
	called, name := "attachment", strs.Filled(c.Name, "file")
	if voice {
		called, name = "voice", strs.Filled(c.Name, "voice")
	}
	kind := gateway.KindOf(name)
	switch family, _, _ := strings.Cut(strings.ToLower(c.MIME), "/"); {
	case voice:
		kind = gateway.Voice
	case family == "image":
		kind = gateway.Image
	case family == "video":
		kind = gateway.Video
	case family == "audio":
		kind = gateway.Audio
	}
	lasts := ""
	if c.Duration > 0 {
		lasts = ", duration: " + strconv.FormatFloat(c.Duration, 'f', -1, 64) + "s"
	}
	note := fmt.Sprintf("[Photon %s received: %s (%s%s)]", called, name, strs.Filled(c.MIME, "unknown MIME"), lasts)
	raw, err := base64.StdEncoding.DecodeString(c.Data)
	if c.Data == "" || err != nil {
		return gateway.File{}, note
	}
	dir := filepath.Join(b.link.Folder(), "incoming", strs.Random(8))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return gateway.File{}, note
	}
	path := filepath.Join(dir, filepath.Base(strings.ReplaceAll(name, "\\", "/")))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return gateway.File{}, note
	}
	return gateway.File{Kind: kind, Name: filepath.Base(path), MIME: c.MIME, Size: int64(len(raw)), Seconds: c.Duration, Path: path}, ""
}

// said returns the text and the files in a message content. A group joins the item texts, each on a separate line, and any other type
// gives a note with the type
func (b *bridge) said(c content) (string, []gateway.File) {
	switch c.Type {
	case "text":
		// The text marks each file with one object replacement character, and said removes those characters
		return strings.TrimSpace(strings.ReplaceAll(c.Text, objectReplacement, "")), nil
	case "richlink":
		return strs.Filled(c.link(), "[Photon rich link received with no URL]"), nil
	case "attachment", "voice":
		file, note := b.file(c)
		if note != "" {
			return note, nil
		}
		return "", []gateway.File{file}
	case "group":
		var words []string
		var files []gateway.File
		for _, item := range c.Items {
			said, held := b.said(item.Content)
			files = append(files, held...)
			if said != "" {
				words = append(words, said)
			}
		}
		return strings.TrimSpace(strings.Join(words, "\n")), files
	}
	return fmt.Sprintf("[Photon content type not handled: %q]", c.Type), nil
}

// own returns the text that icebath sent in the message with this ID, and reports whether icebath sent that message
func (b *bridge) own(id string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	said, ok := b.wrote[id]
	return said, ok
}

// arrived passes an event from the program to the host
func (b *bridge) arrived(e event) {
	if e.Space.ID == "" {
		return
	}
	// Any event from the program means the line got a text, so the notice that asks the user to text the line first goes away
	b.mu.Lock()
	invited := b.invited
	b.invited = false
	b.mu.Unlock()
	if invited {
		b.link.Tell("")
	}
	chat := gateway.Chat{ID: chatKey(e.Space.ID), Kind: gateway.Direct}
	if e.Space.Type == "group" {
		chat.Kind = gateway.Group
	}
	from := strs.Filled(e.Sender.ID, e.Space.Phone, chat.ID)
	out := gateway.Message{ID: e.ID, Chat: chat, From: gateway.Person{ID: from, Name: from}, Mentioned: chat.Kind == gateway.Direct}
	out.Time, _ = time.Parse(time.RFC3339Nano, e.Timestamp)
	c := e.Content
	if c.Type == "reply" && c.Inner != nil && c.Inner.Type != "" && c.Inner.Type != "unknown" {
		// The quoted text comes from Photon, otherwise from the text that icebath sent. A reply counts as aimed at icebath when icebath
		// sent the answered message
		said, sent := b.own(c.Target)
		mine := c.Direction == "outbound" || sent
		out.Reply = &gateway.Quote{ID: c.Target, Text: strs.Filled(c.TargetSay, said), Own: mine}
		out.Mentioned = out.Mentioned || mine
		c = *c.Inner
	}
	switch c.Type {
	case "read", "read_receipt":
		return
	case "reaction":
		// A mark from a user goes to the host as a reaction. The host passes the reaction to the hooks, and a reaction on a waiting
		// prompt can answer the prompt
		if c.Target != "" && strings.TrimSpace(c.Emoji) != "" {
			b.link.Receive(gateway.Message{Chat: chat, From: out.From, Reaction: &gateway.Reaction{Message: c.Target, Emoji: c.Emoji}})
		}
		return
	}
	// iMessage writes the object replacement character where a file is still on its way, and the file follows in a separate message. A
	// text with only that character is dropped, and a timer waits fileWait for the file. When no file arrives, the timer logs the missing
	// file
	if c.Type == "text" && strings.TrimSpace(c.Text) == objectReplacement {
		b.mu.Lock()
		if waiting := b.awaiting[chat.ID]; waiting != nil {
			waiting.Stop()
		}
		b.awaiting[chat.ID] = time.AfterFunc(fileWait, func() {
			b.mu.Lock()
			delete(b.awaiting, chat.ID)
			b.mu.Unlock()
			b.link.Log().Info().Str("chat", chat.ID).Str("message", e.ID).Msg("A file someone sent over iMessage never arrived")
		})
		b.mu.Unlock()
		return
	}
	b.mu.Lock()
	if waiting := b.awaiting[chat.ID]; waiting != nil && (c.Type == "attachment" || c.Type == "voice" || c.Type == "group") {
		waiting.Stop()
		delete(b.awaiting, chat.ID)
	}
	recent, seen := b.links[chat.ID]
	b.mu.Unlock()
	// iMessage sends the preview pictures for a link as separate files after the link. No user sent those files, so they are skipped
	// within previewFor after the link
	if seen && time.Since(recent) < previewFor && c.preview() {
		b.link.Log().Info().Str("chat", chat.ID).Msg("The preview pictures that iMessage sent after a link were skipped")
		return
	}
	b.mu.Lock()
	if e.ID != "" {
		b.last[chat.ID] = e.ID
	}
	if c.onlyLink() != "" {
		b.links[chat.ID] = time.Now()
	}
	b.mu.Unlock()
	if c.Type == "poll_option" {
		// A picked poll option comes back by its title. A title that icebath offered in the chat becomes the button press for that
		// choice, and any other title becomes text
		if c.Selected != nil && !*c.Selected {
			return
		}
		picked := strings.TrimSpace(strs.Filled(c.Title, c.Text))
		if picked == "" {
			return
		}
		b.mu.Lock()
		data, offered := b.choices[chat.ID][picked]
		if offered {
			delete(b.choices, chat.ID)
		}
		b.mu.Unlock()
		if offered {
			out.Press = &gateway.Press{Data: data}
		} else {
			out.Text = picked
		}
		b.link.Receive(out)
		return
	}
	out.Text, out.Files = b.said(c)
	out.Text = strings.TrimSpace(out.Text)
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	b.link.Receive(out)
}
