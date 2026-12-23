package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/document"
	"github.com/lotekrelay/icebath/v2/internal/web"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// fileLimit is the maximum number of characters from a file included inline in the prompt.
// remoteLimit and remoteWait bound remote file/image downloads by size and duration.
// imageLimit caps the images one message may carry, the same count a client may attach to one prompt.
const (
	fileLimit   = 65_536
	remoteLimit = 50 << 20
	remoteWait  = time.Minute
	imageLimit  = 10
)

// content stores extracted text and media attachments from a parsed message.
type content struct {
	text  string
	media []*sessionsv1.Media
}

// visible reports whether content contains any non-whitespace text or media.
func (c content) visible() bool {
	return strings.TrimSpace(c.text) != "" || len(c.media) > 0
}

// unreadable returns a 400 Bad Request API failure with the given error code and message.
func unreadable(code, message string, args ...any) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: code, Message: fmt.Sprintf(message, args...)}
}

// capped truncates text to fileLimit runes.
func capped(text string) string {
	if utf8.RuneCountInString(text) <= fileLimit {
		return text
	}
	return string([]rune(text)[:fileLimit])
}

// part represents a single item in a multi-part message payload across OpenAI API dialects.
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

// filePart contains inline data or URL fields for a file attachment.
type filePart struct {
	Data     string `json:"file_data"`
	URL      string `json:"file_url"`
	ID       string `json:"file_id"`
	Filename string `json:"filename"`
}

// upload is one document part decoded from a message, kept on disk only once the whole message passed its limits.
type upload struct {
	data       []byte
	kind, name string
}

// content parses a message content field as plain text or a list of parts. When textOnly is true, images and files are skipped. Every
// part is decoded and the message's images are checked against imageLimit and the attachment size limit before any file is written, so
// a refused message leaves nothing behind.
func (a *API) content(ctx context.Context, cfg *config.Config, raw json.RawMessage, textOnly bool) (content, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return content{}, nil
	}
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return content{text: plain}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return content{}, unreadable("invalid_content", "Message content must be a string or an array of parts.")
	}
	var out content
	// Text parts in order. A document part holds its place with an index into uploads until it is kept.
	var texts []string
	var uploads []upload
	places := map[int]int{}
	for _, item := range items {
		var text string
		if json.Unmarshal(item, &text) == nil {
			if text != "" {
				texts = append(texts, text)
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
				texts = append(texts, p.Text)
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
			paper, image, err := a.file(ctx, cfg, p)
			if err != nil {
				return content{}, err
			}
			if image != nil {
				out.media = append(out.media, image)
				continue
			}
			places[len(texts)] = len(uploads)
			uploads = append(uploads, paper)
			texts = append(texts, "")
		default:
			if textOnly {
				continue
			}
			return content{}, unreadable("unsupported_content_type", "Unsupported content part type %q. Supported types are text/input_text, "+
				"image_url/input_image, and file/input_file.", p.Type)
		}
	}
	if err := admitted(cfg, out.media); err != nil {
		return content{}, err
	}
	for at, index := range places {
		told, err := a.document(ctx, cfg, uploads[index])
		if err != nil {
			return content{}, err
		}
		texts[at] = told
	}
	out.text = strings.Join(slices.DeleteFunc(texts, func(text string) bool { return text == "" }), "\n")
	return out, nil
}

// admitted refuses a message carrying more than imageLimit images, or images whose total size passes the attachment size limit.
func admitted(cfg *config.Config, media []*sessionsv1.Media) error {
	if len(media) > imageLimit {
		return unreadable("too_many_images", "A message can carry at most %d images, and this one has %d. Send the rest in another message.",
			imageLimit, len(media))
	}
	var total int64
	for _, image := range media {
		total += int64(len(image.GetData()))
	}
	if most := int64(cfg.GetInt(gatewayconfig.MaxInbound)); most > 0 && total > most {
		return unreadable("images_too_large", "The images in this message total %s, over the %s attachment limit. Send fewer or smaller "+
			"images.", strs.Size(float64(total)), strs.Size(float64(most)))
	}
	return nil
}

// dataURL decodes a base64 data: URL into raw bytes and a lowercase MIME type.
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

// Validates image bytes and converts non-universal formats (except SVG) to PNG.
func handed(data []byte, kind string) (*sessionsv1.Media, error) {
	sniffed := images.Sniff(data)
	if slices.Contains(images.Universal, sniffed) {
		return &sessionsv1.Media{MimeType: sniffed, Data: data}, nil
	}
	converted, err := images.PNG(data, cmp.Or(sniffed, kind))
	if _, bomb := errors.AsType[*images.Bomb](err); bomb {
		return nil, unreadable("image_too_large", "Image exceeds maximum pixel dimensions. Send a smaller image.")
	}
	if err != nil {
		return nil, unreadable("unsupported_content_type", "Unsupported image format. Send a PNG, "+
			"JPEG, GIF, WebP, BMP, TIFF, HEIC, AVIF, or ICO image.")
	}
	return &sessionsv1.Media{MimeType: "image/png", Data: converted}, nil
}

// remote downloads a file or image from a public HTTP(S) URL within remoteLimit and remoteWait.
func (a *API) remote(ctx context.Context, cfg *config.Config, address string) ([]byte, string, error) {
	if !web.SafeURL(cfg, address) {
		return nil, "", unreadable("invalid_file_url", "URL points to a blocked private network address.")
	}
	ctx, cancel := context.WithTimeout(ctx, remoteWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", unreadable("invalid_file_url", "Invalid file URL.")
	}
	response, err := web.Client(cfg, 0, true).Do(request)
	if err != nil {
		if _, blocked := errors.AsType[*web.BlockedError](err); blocked {
			return nil, "", unreadable("invalid_file_url", "URL points to a blocked private network address.")
		}
		return nil, "", unreadable("file_fetch_failed", "Failed to download file from URL.")
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return nil, "", unreadable("file_fetch_failed", "File URL returned HTTP %s.", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, remoteLimit+1))
	if err != nil {
		return nil, "", unreadable("file_fetch_failed", "Failed to read file response body.")
	}
	if len(data) > remoteLimit {
		return nil, "", unreadable("file_too_large", "File exceeds the %s limit for URL downloads.", strs.Size(remoteLimit))
	}
	kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	return data, strings.ToLower(kind), nil
}

// image decodes an inline data URL or fetches a remote image URL.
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
		return nil, unreadable("invalid_image_url", "Image part is missing a URL or data URL.")
	}
	lowered := strings.ToLower(address)
	switch {
	case strings.HasPrefix(lowered, "data:"):
		data, kind, ok := dataURL(address)
		if ok && !strings.HasPrefix(kind, "image/") {
			kind = images.Sniff(data)
		}
		if !ok || !strings.HasPrefix(kind, "image/") || len(data) == 0 {
			return nil, unreadable("unsupported_content_type",
				"Image data URL must contain a base64-encoded image (data:image/...;base64,...).")
		}
		return handed(data, kind)
	case strings.HasPrefix(lowered, "http://"), strings.HasPrefix(lowered, "https://"):
		data, kind, err := a.remote(ctx, cfg, address)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(kind, "image/") {
			detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
			kind = cmp.Or(images.Sniff(data), detected)
		}
		if !strings.HasPrefix(kind, "image/") || len(data) == 0 {
			return nil, unreadable("invalid_image_url", "The image URL did not return a valid image.")
		}
		return handed(data, kind)
	}
	return nil, unreadable("invalid_image_url",
		"Image part requires an http, https, or data URL.")
}

// file decodes a file part into model-visible image media, or into a document that document keeps and reads once the message passed its
// limits.
func (a *API) file(ctx context.Context, cfg *config.Config, p part) (upload, *sessionsv1.Media, error) {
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
				return upload{}, nil, unreadable("invalid_file_data",
					"file_data must be a base64 string or a data: URL.")
			}
			held = decoded
		}
		data, kind = held, named
	case strings.TrimSpace(sent.URL) != "":
		address := strings.TrimSpace(sent.URL)
		if lowered := strings.ToLower(address); !strings.HasPrefix(lowered, "http://") && !strings.HasPrefix(lowered, "https://") {
			return upload{}, nil, unreadable("invalid_file_url", "file_url must use http or https.")
		}
		var err error
		if data, kind, err = a.remote(ctx, cfg, address); err != nil {
			return upload{}, nil, err
		}
	case strings.TrimSpace(sent.ID) != "":
		return upload{}, nil, unreadable("invalid_content_part", "file_id is not supported. "+
			"Send the file inline via file_data (data URL or base64) or via file_url.")
	default:
		return upload{}, nil, unreadable("invalid_content_part", "File parts require file_data (data URL or base64) or file_url.")
	}
	if len(data) == 0 {
		return upload{}, nil, unreadable("invalid_file_data", "The file is empty.")
	}
	if kind == "" || kind == "application/octet-stream" {
		detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
		kind = cmp.Or(images.Sniff(data), detected)
	}
	// Pass SVG files as documents so tools can inspect them as text.
	if strings.HasPrefix(kind, "image/") && kind != "image/svg+xml" {
		image, err := handed(data, kind)
		if err != nil {
			return upload{}, nil, err
		}
		return upload{}, image, nil
	}
	name := mediacache.Clean(sent.Filename)
	if name == "" {
		name = "document"
		if endings, _ := mime.ExtensionsByType(kind); len(endings) > 0 {
			name += endings[0]
		}
	}
	return upload{data: data, kind: kind, name: name}, nil, nil
}

// document keeps a decoded document in the media cache and returns the prompt text naming where it was saved, with its extracted text.
func (a *API) document(ctx context.Context, cfg *config.Config, doc upload) (string, error) {
	data, kind, name := doc.data, doc.kind, doc.name
	kept, err := mediacache.Keep(cfg, mediacache.Source{Name: name, MIME: kind, Kind: mediacache.Document}, bytes.NewReader(data), 0)
	if err != nil {
		return "", err
	}
	at := kept.Path
	if a.terminal != nil {
		at = a.terminal.Visible(cfg, at)
	}
	said, err := a.read(ctx, cfg, data, name)
	if err != nil {
		return fmt.Sprintf("[Attached file %s saved at %s. Text extraction failed: %s Read the saved file before answering.]",
			name, at, strings.TrimRight(err.Error(), ".")+"."), nil
	}
	told := fmt.Sprintf("[Attached file %s saved at %s]\n", name, at)
	if body := capped(said); len(body) < len(said) {
		return told + body + "\n[Truncated. Read the saved file for the remainder.]", nil
	}
	return told + said, nil
}

// read extracts text from UTF-8 payloads directly or delegates binary documents to document.Reader.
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
