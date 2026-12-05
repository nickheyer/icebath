package acp

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// attachedLimit is the model's context budget for a file a prompt attaches, in bytes: a longer text file is cut there with a line
	// saying how much was kept, and a longer picture is left out with a line saying so.
	attachedLimit = 512 << 10
	// Longest a picture a prompt names by its address is waited for
	remoteWait = 20 * time.Second
)

// Kinds of content that are text though their names do not start with text, and the kinds of picture files are told to be by how
// their names end
var (
	textKinds = strs.Set("application/json", "application/javascript", "application/typescript", "application/xml", "application/x-yaml",
		"application/yaml", "application/toml", "application/sql")
	pictureKinds = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
		".webp": "image/webp", ".bmp": "image/bmp", ".svg": "image/svg+xml"}
)

// The kind of content without what follows it, in small letters
func kindOf(mime string) string {
	main, _, _ := strings.Cut(mime, ";")
	return strings.ToLower(strings.TrimSpace(main))
}

func textual(mime string) bool {
	kind := kindOf(mime)
	return strings.HasPrefix(kind, "text/") || textKinds[kind]
}

func pictured(mime string) bool { return strings.HasPrefix(kindOf(mime), "image/") }

// The file of this computer an address names: a path, or a file address of this computer. A path of Windows, which an editor that
// runs there sends an agent that runs in Linux beside it, is the path the drive is mounted at here
func local(address string) (string, bool) {
	raw := strings.TrimSpace(address)
	if raw == "" {
		return "", false
	}
	drive := func(text string) (string, string, bool) {
		letter := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
		switch {
		case len(text) >= 3 && text[0] == '/' && letter(text[1]) && text[2] == ':':
			return text[1:2], text[3:], true
		case len(text) >= 2 && letter(text[0]) && text[1] == ':':
			return text[0:1], text[2:], true
		}
		return "", "", false
	}
	named := raw
	if letter, _, windows := drive(raw); windows && letter != "" {
		named = strings.ReplaceAll(raw, `\`, "/")
	} else if parsed, err := url.Parse(raw); err == nil && parsed.Scheme != "" {
		if parsed.Scheme != "file" || parsed.Host != "" && parsed.Host != "localhost" {
			return "", false
		}
		named = parsed.Path
	}
	if letter, rest, windows := drive(named); windows {
		rest = strings.ReplaceAll(strings.TrimLeft(rest, `/\`), `\`, "/")
		if runtime.GOOS == "windows" {
			return letter + ":/" + rest, true
		}
		return filepath.Clean("/mnt/" + strings.ToLower(letter) + "/" + rest), true
	}
	return filepath.Clean(named), true
}

// What an attached thing is called where the prompt tells of it: its title and its name, otherwise the last part of its address
func called(address, name, title string) string {
	name, title = strings.TrimSpace(name), strings.TrimSpace(title)
	switch {
	case title != "" && name != "" && title != name:
		return title + " (" + name + ")"
	case title != "":
		return title
	case name != "":
		return name
	}
	at := address
	if parsed, err := url.Parse(address); err == nil && parsed.Scheme != "" {
		at = parsed.Path
	}
	if last := path.Base(strings.TrimRight(strings.ReplaceAll(at, `\`, "/"), "/")); last != "" && last != "." && last != "/" {
		return last
	}
	return strs.Filled(address, "resource")
}

// What a file says as the agent reads it attached to a prompt
func attached(address, body, name, title, note string) string {
	head := "[Attached file: " + called(address, name, title) + "]"
	if note != "" {
		head += " (" + note + ")"
	}
	return head + "\nURI: " + address + "\n\n" + body
}

// Bytes as the text they are, false for bytes that are none
func decoded(data []byte, mime string) (string, bool) {
	if strings.ContainsRune(string(data), 0) && !textual(mime) {
		return "", false
	}
	if utf8.Valid(data) {
		return strings.TrimPrefix(string(data), "\ufeff"), true
	}
	// Bytes of an older encoding are read a byte to a letter, which keeps what of them is plain
	letters := make([]rune, len(data))
	for i, b := range data {
		letters[i] = rune(b)
	}
	return string(letters), true
}

// Reads the picture an address of the web serves, where the address leads into no private network: its bytes and its kind, false for
// one that can't be read, is no picture or is larger than a prompt may attach
func remote(ctx context.Context, cfg *config.Config, address string) ([]byte, string, bool) {
	if !strings.HasPrefix(address, "http://") && !strings.HasPrefix(address, "https://") || !web.SafeURL(cfg, address) {
		return nil, "", false
	}
	ctx, cancel := context.WithTimeout(ctx, remoteWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", false
	}
	response, err := web.Client(cfg, 0, true).Do(request)
	if err != nil {
		return nil, "", false
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return nil, "", false
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, attachedLimit+1))
	if err != nil || len(data) > attachedLimit {
		return nil, "", false
	}
	kind := kindOf(response.Header.Get("Content-Type"))
	if !pictured(kind) {
		kind = kindOf(http.DetectContentType(data))
	}
	return data, kind, pictured(kind)
}

// What a prompt of an editor sends the agent: its words, with every file it attaches written out under a heading that names it, and
// the pictures it carries. A file the profile keeps from the agent is not read
func (a *ACP) prompted(ctx context.Context, cfg *config.Config, blocks []acp.ContentBlock) (string, []*sessionsv1.Media) {
	var parts []string
	var media []*sessionsv1.Media
	picture := func(address, name string, data []byte, mime string) {
		head := "[Attached image: " + name + "]"
		if address != "" {
			head += "\nURI: " + address
		}
		parts = append(parts, head)
		media = append(media, &sessionsv1.Media{MimeType: mime, Data: data})
	}
	for _, block := range blocks {
		switch {
		case block.Text != nil:
			if block.Text.Text != "" {
				parts = append(parts, block.Text.Text)
			}
		case block.Image != nil:
			raw := strings.TrimSpace(block.Image.Data)
			if _, encoded, cut := strings.Cut(raw, ";base64,"); cut && strings.HasPrefix(raw, "data:") {
				raw = encoded
			}
			data, err := base64.StdEncoding.DecodeString(raw)
			switch {
			case raw != "" && err == nil:
				// The kind the bytes are wins over the kind the editor named, which a model reading the picture goes by
				kind := kindOf(http.DetectContentType(data))
				if !pictured(kind) {
					kind = strs.Filled(kindOf(block.Image.MimeType), "image/png")
				}
				media = append(media, &sessionsv1.Media{MimeType: kind, Data: data})
			case block.Image.URI != "":
				// A picture named by where it is on the web is read from there, and told by its address alone where it can't be
				if data, kind, ok := remote(ctx, cfg, strings.TrimSpace(block.Image.URI)); ok {
					media = append(media, &sessionsv1.Media{MimeType: kind, Data: data})
				} else {
					parts = append(parts, "[Attached image: "+block.Image.URI+"]")
				}
			}
		case block.Audio != nil:
			parts = append(parts, fmt.Sprintf("[Attached audio left out: %s]", strs.Filled(kindOf(block.Audio.MimeType), "unknown kind")))
		case block.Link != nil:
			address := strings.TrimSpace(block.Link.URI)
			if address == "" {
				continue
			}
			name, title, mime := block.Link.Name, block.Link.Title, block.Link.MimeType
			file, here := local(address)
			if !here {
				parts = append(parts, attached(address, "[Resource link only. icebath cannot read non-file ACP resource URIs directly.]", name, title, ""))
				continue
			}
			if why := a.tools.Unreadable(cfg, file); why != "" {
				parts = append(parts, attached(address, "[Could not read attached file: "+why+"]", name, title, ""))
				continue
			}
			as := pictureKinds[strings.ToLower(filepath.Ext(file))]
			if pictured(mime) {
				as = kindOf(mime)
			}
			info, err := os.Stat(file)
			if err != nil {
				parts = append(parts, attached(address, "[Could not read attached file: "+strs.Full(err.Error())+"]", name, title, ""))
				continue
			}
			if as != "" && info.Size() > attachedLimit {
				parts = append(parts, attached(address, fmt.Sprintf("[Image too large to inline: %d bytes, cap=%d]", info.Size(), attachedLimit), name, title, ""))
				continue
			}
			var data []byte
			if opened, err := os.Open(file); err == nil {
				data, err = io.ReadAll(io.LimitReader(opened, attachedLimit))
				opened.Close()
				if err != nil {
					data = nil
				}
			}
			if data == nil && info.Size() > 0 {
				parts = append(parts, attached(address, "[Could not read attached file.]", name, title, ""))
				continue
			}
			if as != "" {
				picture(address, called(address, name, title), data, as)
				continue
			}
			text, isText := decoded(data, mime)
			if !isText {
				parts = append(parts, attached(address, fmt.Sprintf("[Binary file omitted: %d bytes, mime=%s]", info.Size(), strs.Filled(mime, "unknown")),
					name, title, ""))
				continue
			}
			note := ""
			if info.Size() > attachedLimit {
				note = fmt.Sprintf("truncated to %d of %d bytes", attachedLimit, info.Size())
			}
			parts = append(parts, attached(address, text, name, title, note))
		case block.Resource != nil:
			held := block.Resource.Resource
			address := strings.TrimSpace(held.URI)
			if held.Text != nil {
				parts = append(parts, attached(address, *held.Text, "", "", ""))
				continue
			}
			if held.Blob == nil {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(*held.Blob)
			if err != nil {
				data = []byte(*held.Blob)
			}
			if pictured(held.MimeType) {
				if len(data) > attachedLimit {
					parts = append(parts, attached(address, fmt.Sprintf("[Embedded image too large to inline: %d bytes, cap=%d]", len(data), attachedLimit),
						"", "", ""))
					continue
				}
				picture(address, called(address, "", ""), data, kindOf(held.MimeType))
				continue
			}
			body, isText := decoded(data[:min(len(data), attachedLimit)], held.MimeType)
			switch {
			case !isText:
				body = fmt.Sprintf("[Binary embedded file omitted: %d bytes, mime=%s]", len(data), strs.Filled(held.MimeType, "unknown"))
			case len(data) > attachedLimit:
				body += fmt.Sprintf("\n\n[Truncated to %d of %d bytes]", attachedLimit, len(data))
			}
			parts = append(parts, attached(address, body, "", "", ""))
		}
	}
	return strings.Join(parts, "\n"), media
}
