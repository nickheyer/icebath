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
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Inbound attachment wait, link preview suppression, and sent message history constants.
const (
	fileWait   = 15 * time.Second
	previewFor = 30 * time.Second
	sentKept   = 1000
)

// objectReplacement is iMessage's inline attachment placeholder; previewSuffix identifies link preview files.
const (
	objectReplacement = string(rune(0xfffc))
	previewSuffix     = ".pluginpayloadattachment"
)

// Patterns matching direct chat IDs, standalone URLs, and inline links.
var (
	directChat = lazyRegexp(`^any;-;(\+\d{6,})$`)
	onlyLink   = lazyRegexp(`^https?://\S+$`)
	linked     = lazyRegexp(`(?i)https?://[^\s)'"<>]+`)
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// event represents an inbound sidecar event (message, reaction, or read receipt).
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

// content holds the typed payload of a Photon inbound event.
type content struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	URL     string `json:"url"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	// Attachment metadata and optional base64 inline data.
	FileID   string  `json:"id"`
	Name     string  `json:"name"`
	MIME     string  `json:"mimeType"`
	Size     int64   `json:"size"`
	Duration float64 `json:"duration"`
	Data     string  `json:"data"`
	Items    []struct {
		Content content `json:"content"`
	} `json:"items"`
	// Reply, reaction, and poll option fields.
	Inner     *content `json:"content"`
	Target    string   `json:"targetMessageId"`
	Direction string   `json:"targetDirection"`
	TargetSay string   `json:"targetText"`
	Emoji     string   `json:"emoji"`
	Selected  *bool    `json:"selected"`
}

// chatKey extracts the phone number from direct chat IDs (any;-;+...) and leaves other IDs unchanged.
func chatKey(id string) string {
	if found := directChat().FindStringSubmatch(id); found != nil {
		return found[1]
	}
	return id
}

// bareLink returns the trimmed URL if text is a standalone HTTP(S) URL with a host.
func bareLink(text string) string {
	text = strings.TrimSpace(text)
	if !onlyLink().MatchString(text) {
		return ""
	}
	if parsed, err := url.Parse(text); err != nil || parsed.Host == "" {
		return ""
	}
	return text
}

// link formats a rich link's title, distinct summary, and URL on separate lines.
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

// preview reports whether content is an iMessage link-preview attachment or group of them.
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

// onlyLink returns the URL if content contains only a single link.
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

// file decodes and saves an inline attachment, or returns a descriptive fallback note.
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

// said extracts message text and attachments from content.
func (b *bridge) said(c content) (string, []gateway.File) {
	switch c.Type {
	case "text":
		// Strip iMessage object-replacement placeholders from text.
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

// own returns the sent text for id and whether it was sent by icebath.
func (b *bridge) own(id string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	said, ok := b.wrote[id]
	return said, ok
}

// arrived converts an inbound Photon event into a host gateway message.
func (b *bridge) arrived(e event) {
	if e.Space.ID == "" {
		return
	}
	// Clear the initial opt-in prompt once any inbound event arrives.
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
		// Mark replies to outbound messages as mentions and populate quoted text.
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
		// Forward user reactions to the host.
		if c.Target != "" && strings.TrimSpace(c.Emoji) != "" {
			b.link.Receive(gateway.Message{Chat: chat, From: out.From, Reaction: &gateway.Reaction{Message: c.Target, Emoji: c.Emoji}})
		}
		return
	}
	// Drop standalone object-replacement messages and start a timeout waiting for the attachment.
	if c.Type == "text" && strings.TrimSpace(c.Text) == objectReplacement {
		b.mu.Lock()
		if waiting := b.awaiting[chat.ID]; waiting != nil {
			waiting.Stop()
		}
		b.awaiting[chat.ID] = time.AfterFunc(fileWait, func() {
			b.mu.Lock()
			delete(b.awaiting, chat.ID)
			b.mu.Unlock()
			b.link.Log().Info().Str("chat", b.link.Hashed(chat.ID)).Str("message", e.ID).Msg("Timed out waiting for iMessage attachment")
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
	// Suppress link-preview attachments arriving shortly after a standalone link.
	if seen && time.Since(recent) < previewFor && c.preview() {
		b.link.Log().Info().Str("chat", b.link.Hashed(chat.ID)).Msg("Skipped iMessage link-preview attachments")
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
		// Map selected poll options back to offered button data, or forward as text.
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
	// A mention word names the bot in a group chat; a leading one is stripped when the message says more after it.
	if chat.Kind == gateway.Group {
		if at := b.mention(out.Text); at != nil {
			out.Mentioned = true
			if strings.TrimSpace(out.Text[:at[0]]) == "" {
				if rest := strings.TrimLeft(out.Text[at[1]:], " ,:-"); rest != "" {
					out.Text = rest
				}
			}
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	b.link.Receive(out)
}
