package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// replyFileLimit is the most bytes one reply file holds; a longer reply is sent as numbered files.
const replyFileLimit = 8 << 20

// fileCaption opens the first file of a reply sent as a file.
const fileCaption = "\U0001F4CE Long reply: the full text is attached."

// capped reports whether a reply split into parts needs more messages than the chat app takes for one reply (Platform.MostParts).
func (l *Link) capped(parts int) bool {
	most := l.Platform.MostParts
	return most > 1 && parts > most
}

// replyFileParts cuts text into parts of at most limit bytes, at a line break when one falls in the back half of a part and never
// inside a character. Text that fits is one part.
func replyFileParts(text string, limit int) []string {
	var parts []string
	for len(text) > limit {
		cut := strings.LastIndexByte(text[:limit], '\n') + 1
		if cut < limit/2 {
			cut = limit
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		parts = append(parts, text[:cut])
		text = text[cut:]
	}
	if text != "" || len(parts) == 0 {
		parts = append(parts, text)
	}
	return parts
}

// errUnfiled reports that a reply file upload was not confirmed, so the reply goes out as messages instead.
var errUnfiled = errors.New("The chat app did not confirm the reply file upload.")

// filed uploads markdown whole as a reply-<id>.md file (numbered files when it is over replyFileLimit), the caption and out's reply
// quote, role and visibility on the first, and returns the posted message IDs. An error means an upload was not confirmed: the caller
// then sends the reply as messages and deletes nothing, so no text is lost.
func (g *Gateway) filed(ctx context.Context, link *Link, conn Connection, chat Chat, markdown string, out Outgoing) ([]string, error) {
	if strings.TrimSpace(markdown) == "" {
		return nil, errUnfiled
	}
	folder, err := os.MkdirTemp("", "icebath-reply-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(folder)
	id := make([]byte, 4)
	rand.Read(id)
	stem := "reply-" + hex.EncodeToString(id)
	parts := replyFileParts(markdown, replyFileLimit)
	var ids []string
	for i, part := range parts {
		name := stem + ".md"
		if len(parts) > 1 {
			name = fmt.Sprintf("%s-%d.md", stem, i+1)
		}
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, []byte(part), 0o600); err != nil {
			return nil, err
		}
		each := Outgoing{Files: []File{{Kind: Document, Name: name, Path: path, Size: int64(len(part)), MIME: "text/markdown"}},
			Silent: out.Silent, Role: out.Role, Private: out.Private, To: out.To}
		if i == 0 {
			each.Text, each.Reply, each.Mentions = link.Platform.render(fileCaption), out.Reply, out.Mentions
		}
		posted, err := conn.Send(ctx, chat, each)
		if err != nil {
			link.Log().Warn().Str("chat", chat.ID).Str("file", name).Err(link.sayErr(err)).
				Msg("Long reply file was not confirmed; sending the reply as messages")
			return nil, errors.Join(errUnfiled, err)
		}
		ids = append(ids, posted.IDs...)
	}
	link.Log().Info().Str("chat", link.Hashed(chat.ID)).Int("files", len(parts)).Msg("Long reply sent as a file")
	return ids, nil
}
