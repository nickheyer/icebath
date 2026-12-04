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

// How long a placeholder of iMessage waits for the file it stands for, how long the pictures a link is shown with are left out after the
// link, and how many of the messages icebath sent are remembered
const (
	placeholderFor = 15 * time.Second
	previewFor     = 30 * time.Second
	sentKept       = 1000
)

// What iMessage writes where a file is still on its way, and what the pictures a link is shown with are named
const (
	placeholder   = string(rune(0xfffc))
	previewSuffix = ".pluginpayloadattachment"
)

// A chat with one person as iMessage names it, a text that is nothing but a web address, and a web address anywhere in a text
var (
	directChat = regexp.MustCompile(`^any;-;(\+\d{6,})$`)
	onlyLink   = regexp.MustCompile(`^https?://\S+$`)
	linked     = regexp.MustCompile(`(?i)https?://[^\s)'"<>]+`)
)

// What the program tells of: a message, a mark on one, or word that one was read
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

// What a message holds, by its kind: text, a link, a file or a voice message, several of those, an answer to another message, a mark
// on one, or a choice picked
type content struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	URL     string `json:"url"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	// A file: what it is called and what its bytes are, when they were few enough to send along
	FileID   string  `json:"id"`
	Name     string  `json:"name"`
	MIME     string  `json:"mimeType"`
	Size     int64   `json:"size"`
	Duration float64 `json:"duration"`
	Data     string  `json:"data"`
	Items    []struct {
		Content content `json:"content"`
	} `json:"items"`
	// An answer or a mark: the message it is on, who sent that one and how it starts
	Inner     *content `json:"content"`
	Target    string   `json:"targetMessageId"`
	Direction string   `json:"targetDirection"`
	TargetSay string   `json:"targetText"`
	Emoji     string   `json:"emoji"`
	Selected  *bool    `json:"selected"`
}

// The id a chat is kept under: the phone number for a chat with one person, whichever way iMessage names it
func chatKey(id string) string {
	if found := directChat.FindStringSubmatch(id); found != nil {
		return found[1]
	}
	return id
}

// The address a text is when it is nothing else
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

// A link as the agent reads it: what it is called, what it says of itself, and where it goes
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

// Whether a file is one of the pictures iMessage shows a link with, which is no file anyone sent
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

// The link a message is, when it is nothing else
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

// Keeps a file that came with its bytes in the profile's folder, and gives it as the host takes it. A file that came without them
// leaves a line saying what was sent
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

// What a message says and the files it carries
func (b *bridge) said(c content) (string, []gateway.File) {
	switch c.Type {
	case "text":
		// A file stands in the text as one placeholder character
		return strings.TrimSpace(strings.ReplaceAll(c.Text, placeholder, "")), nil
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

// What icebath said in a message it sent, and whether it sent it
func (b *bridge) own(id string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	said, ok := b.wrote[id]
	return said, ok
}

// Hands the host what the program told of
func (b *bridge) arrived(e event) {
	if e.Space.ID == "" {
		return
	}
	// Whoever was told to text the line first has done so once anything arrives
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
		// What the answered message said comes from Photon, otherwise from what icebath sent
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
		// A mark someone set goes to the host as one, which answers a prompt it is set on and tells the hooks
		if c.Target != "" && strings.TrimSpace(c.Emoji) != "" {
			b.link.Receive(gateway.Message{Chat: chat, From: out.From, Reaction: &gateway.Reaction{Message: c.Target, Emoji: c.Emoji}})
		}
		return
	}
	// iMessage writes a placeholder where a file is still on its way: the file follows as a message of its own, so the placeholder is
	// dropped, and said to be all there was when no file comes
	if c.Type == "text" && strings.TrimSpace(c.Text) == placeholder {
		b.mu.Lock()
		if waiting := b.placeholders[chat.ID]; waiting != nil {
			waiting.Stop()
		}
		b.placeholders[chat.ID] = time.AfterFunc(placeholderFor, func() {
			b.mu.Lock()
			delete(b.placeholders, chat.ID)
			b.mu.Unlock()
			b.link.Log().Info().Str("chat", chat.ID).Str("message", e.ID).Msg("A file someone sent over iMessage never arrived")
		})
		b.mu.Unlock()
		return
	}
	b.mu.Lock()
	if waiting := b.placeholders[chat.ID]; waiting != nil && (c.Type == "attachment" || c.Type == "voice" || c.Type == "group") {
		waiting.Stop()
		delete(b.placeholders, chat.ID)
	}
	recent, seen := b.links[chat.ID]
	b.mu.Unlock()
	// The pictures a link is shown with follow the link as files of their own, which nobody sent
	if seen && time.Since(recent) < previewFor && c.preview() {
		b.link.Log().Info().Str("chat", chat.ID).Msg("The pictures iMessage showed a link with were left out")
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
		// A choice picked comes back by what it is called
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
