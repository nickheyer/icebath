package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools/document"
	"github.com/nickheyer/icebath/v2/internal/web"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters read of one text of a message, most parts read of a message, most bytes of an image or a file a message names by its
// address, and how long such a file may take to arrive
const (
	textLimit   = 65_536
	partLimit   = 1_000
	remoteLimit = 50 << 20
	remoteWait  = time.Minute
)

// What a message of a request carries once it is read: its text, with what is told of each file sent with it, and the images the
// model is shown
type content struct {
	text  string
	media []*sessionsv1.Media
}

// Whether the message says or shows anything at all
func (c content) visible() bool {
	return strings.TrimSpace(c.text) != "" || len(c.media) > 0
}

// A part of a message the API can make nothing of, with the code a client tells it by
func unreadable(code, message string, args ...any) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: code, Message: fmt.Sprintf(message, args...)}
}

// The text cut to the most characters read of one text
func capped(text string) string {
	if utf8.RuneCountInString(text) <= textLimit {
		return text
	}
	return string([]rune(text)[:textLimit])
}

// One part of a message as clients write it, whichever of the API's dialects it is in
type part struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Image    json.RawMessage `json:"image_url"`
	Detail   string          `json:"detail"`
	File     *filePart       `json:"file"`
	Data     string          `json:"file_data"`
	URL      string          `json:"file_url"`
	ID       string          `json:"file_id"`
	Filename string          `json:"filename"`
}

// A file a part carries: its bytes as a data URL or as base64, or the address they are read from
type filePart struct {
	Data     string `json:"file_data"`
	URL      string `json:"file_url"`
	ID       string `json:"file_id"`
	Filename string `json:"filename"`
}

// Reads what a message carries: plain text, or parts of text, images and files. Text only reads the text and says nothing of the rest,
// as for a message of the conversation so far, whose files were dealt with when it was sent
func (a *API) content(ctx context.Context, cfg *config.Config, raw json.RawMessage, textOnly bool) (content, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return content{}, nil
	}
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return content{text: capped(plain)}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return content{}, unreadable("invalid_content", "The content of a message is neither text nor a list of parts. Send one of them.")
	}
	if len(items) > partLimit {
		items = items[:partLimit]
	}
	var out content
	var texts []string
	for _, item := range items {
		var text string
		if json.Unmarshal(item, &text) == nil {
			if text != "" {
				texts = append(texts, capped(text))
			}
			continue
		}
		var p part
		if err := json.Unmarshal(item, &p); err != nil {
			continue
		}
		switch kind := strings.ToLower(strings.TrimSpace(p.Type)); kind {
		case "text", "input_text", "output_text":
			if p.Text != "" {
				texts = append(texts, capped(p.Text))
			}
		case "image_url", "input_image":
			if textOnly {
				continue
			}
			image, err := a.image(ctx, cfg, p)
			if err != nil {
				return content{}, err
			}
			out.media = append(out.media, image)
		case "file", "input_file":
			if textOnly {
				continue
			}
			told, image, err := a.file(ctx, cfg, p)
			if err != nil {
				return content{}, err
			}
			if image != nil {
				out.media = append(out.media, image)
			} else {
				texts = append(texts, told)
			}
		default:
			if textOnly {
				continue
			}
			return content{}, unreadable("unsupported_content_type", "Unsupported content part type %q. Content parts are text/input_text, "+
				"image_url/input_image and file/input_file.", p.Type)
		}
	}
	out.text = strings.Join(texts, "\n")
	return out, nil
}

// The bytes and the media type a data URL holds, false for what is none that carries its bytes as base64
func dataURL(address string) ([]byte, string, bool) {
	if len(address) < 5 || !strings.EqualFold(address[:5], "data:") {
		return nil, "", false
	}
	meta, encoded, found := strings.Cut(address[5:], ",")
	if !found {
		return nil, "", false
	}
	kind, coding, _ := strings.Cut(meta, ";")
	if !strings.EqualFold(strings.TrimSpace(coding[strings.LastIndex(coding, ";")+1:]), "base64") {
		return nil, "", false
	}
	encoded = strings.TrimSpace(encoded)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(encoded, "=")); err != nil {
			return nil, "", false
		}
	}
	return data, strings.ToLower(strings.TrimSpace(kind)), true
}

// Reads what an address serves, where it leads to no private network: its bytes and the media type it was served as
func (a *API) remote(ctx context.Context, cfg *config.Config, address string) ([]byte, string, error) {
	if !web.SafeURL(cfg, address) {
		return nil, "", unreadable("invalid_file_url", "The address leads into a private network, which nothing is read from.")
	}
	ctx, cancel := context.WithTimeout(ctx, remoteWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", unreadable("invalid_file_url", "The address is none a file can be read from.")
	}
	response, err := web.Client(cfg, 0, true).Do(request)
	if err != nil {
		if _, blocked := errors.AsType[*web.BlockedError](err); blocked {
			return nil, "", unreadable("invalid_file_url", "The address leads into a private network, which nothing is read from.")
		}
		return nil, "", unreadable("file_fetch_failed", "The file could not be read from its address.")
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return nil, "", unreadable("file_fetch_failed", "The address of the file answered %s.", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, remoteLimit+1))
	if err != nil {
		return nil, "", unreadable("file_fetch_failed", "The file could not be read from its address.")
	}
	if len(data) > remoteLimit {
		return nil, "", unreadable("file_too_large", "The file is larger than the %s a file read from an address may be.", strs.Size(remoteLimit))
	}
	kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	return data, strings.ToLower(kind), nil
}

// The image a part shows: the one its data URL holds, or the one its address serves
func (a *API) image(ctx context.Context, cfg *config.Config, p part) (*sessionsv1.Media, error) {
	var address string
	if json.Unmarshal(p.Image, &address) != nil {
		var named struct {
			URL string `json:"url"`
		}
		json.Unmarshal(p.Image, &named)
		address = named.URL
	}
	address = strings.TrimSpace(address)
	if address == "" {
		return nil, unreadable("invalid_image_url", "An image part names no image. Send its address or a data URL as image_url.")
	}
	lowered := strings.ToLower(address)
	switch {
	case strings.HasPrefix(lowered, "data:"):
		data, kind, ok := dataURL(address)
		if !ok || !strings.HasPrefix(kind, "image/") || len(data) == 0 {
			return nil, unreadable("unsupported_content_type",
				"The data URL of an image part holds no image as base64. Send one as data:image/...;base64,...")
		}
		return &sessionsv1.Media{MimeType: kind, Data: data}, nil
	case strings.HasPrefix(lowered, "http://"), strings.HasPrefix(lowered, "https://"):
		data, kind, err := a.remote(ctx, cfg, address)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(kind, "image/") {
			kind, _, _ = mime.ParseMediaType(http.DetectContentType(data))
		}
		if !strings.HasPrefix(kind, "image/") || len(data) == 0 {
			return nil, unreadable("invalid_image_url", "The address of the image serves no image.")
		}
		return &sessionsv1.Media{MimeType: kind, Data: data}, nil
	}
	return nil, unreadable("invalid_image_url",
		"An image part names its image by neither an http or https address nor a data URL. Send one of them.")
}

// What a file part carries: an image the model is shown, or what the agent is told of a document, which is kept where its tools read it
func (a *API) file(ctx context.Context, cfg *config.Config, p part) (string, *sessionsv1.Media, error) {
	sent := filePart{Data: p.Data, URL: p.URL, ID: p.ID, Filename: p.Filename}
	if p.File != nil {
		sent = *p.File
	}
	var data []byte
	var kind string
	switch {
	case strings.TrimSpace(sent.Data) != "":
		held, named, ok := dataURL(strings.TrimSpace(sent.Data))
		if !ok {
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sent.Data))
			if err != nil {
				return "", nil, unreadable("invalid_file_data",
					"The file_data of a file part is neither a data URL nor base64. Send the file as one of them.")
			}
			held = decoded
		}
		data, kind = held, named
	case strings.TrimSpace(sent.URL) != "":
		address := strings.TrimSpace(sent.URL)
		if lowered := strings.ToLower(address); !strings.HasPrefix(lowered, "http://") && !strings.HasPrefix(lowered, "https://") {
			return "", nil, unreadable("invalid_file_url", "The file_url of a file part is no http or https address. Send one that is.")
		}
		var err error
		if data, kind, err = a.remote(ctx, cfg, address); err != nil {
			return "", nil, err
		}
	case strings.TrimSpace(sent.ID) != "":
		return "", nil, unreadable("invalid_content_part", "file_id names an upload of the Files API, which this server keeps none of. "+
			"Send the file inline as file_data, a data: URL or base64, or as file_url.")
	default:
		return "", nil, unreadable("invalid_content_part", "File parts need file_data, a data: URL or base64, or file_url.")
	}
	if len(data) == 0 {
		return "", nil, unreadable("invalid_file_data", "The file sent holds nothing. Send one that does.")
	}
	if kind == "" || kind == "application/octet-stream" {
		kind, _, _ = mime.ParseMediaType(http.DetectContentType(data))
	}
	if strings.HasPrefix(kind, "image/") {
		return "", &sessionsv1.Media{MimeType: kind, Data: data}, nil
	}
	name := mediacache.Clean(sent.Filename)
	if name == "" {
		name = "document"
		if endings, _ := mime.ExtensionsByType(kind); len(endings) > 0 {
			name += endings[0]
		}
	}
	kept, err := mediacache.Keep(cfg, mediacache.Source{Name: name, MIME: kind, Kind: mediacache.Document}, bytes.NewReader(data), 0)
	if err != nil {
		return "", nil, err
	}
	at := kept.Path
	if a.terminal != nil {
		at = a.terminal.Visible(cfg, at)
	}
	said, err := a.read(ctx, cfg, data, name)
	if err != nil {
		return fmt.Sprintf("[A file came with the message: %s, kept at %s. What it says could not be read here: %s Read the file where it "+
			"is kept before answering.]", name, at, strings.TrimRight(err.Error(), ".")+"."), nil, nil
	}
	told := fmt.Sprintf("[A file came with the message: %s, kept at %s. What it says follows.]\n", name, at)
	if body := capped(said); len(body) < len(said) {
		return told + body + "\n[It goes on past this point. Read the file where it is kept for the rest.]", nil, nil
	}
	return told + said, nil, nil
}

// What a document says: text as it is, anything else through the reader of documents
func (a *API) read(ctx context.Context, cfg *config.Config, data []byte, name string) (string, error) {
	if utf8.Valid(data) && !bytes.ContainsRune(data, 0) && !document.Is(data[:min(len(data), 1024)], name) {
		return string(data), nil
	}
	a.mu.Lock()
	if a.documents == nil {
		a.documents = document.New()
	}
	reader := a.documents
	a.mu.Unlock()
	return reader.Extract(ctx, data, filepath.Base(name), document.Using{Scratch: terminal.Scratch(cfg.ProfileDir(cfg.Profile()))})
}
