package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum byte size for a prompt-referenced image URL.
const imageLimit = 20 << 20

// entry pairs a dataset row JSON object with its zero-based line index.
type entry struct {
	index int
	row   *jsonx.Object
}

// loadDataset parses a JSONL dataset file, returning rows with prompts and warning on malformed or promptless lines.
func loadDataset(path string, warn func(text string)) ([]entry, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("Dataset file %s not found.", path)
	}
	if err != nil {
		return nil, fmt.Errorf("Could not read dataset file %s: %v.", path, err)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("Dataset file %s is not valid UTF-8. Save it as UTF-8 and restart the batch.", path)
	}
	var out []entry
	// Strip UTF-8 BOM if present.
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	for n, line := range splitLines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		decoded, err := jsonx.Decode([]byte(line))
		if err != nil {
			warn(fmt.Sprintf("Skipping dataset line %d (invalid JSON): %v.", n+1, err))
			continue
		}
		row, ok := decoded.(*jsonx.Object)
		if ok {
			_, ok = row.Get("prompt")
		}
		if !ok {
			warn(fmt.Sprintf("Skipping dataset line %d (missing prompt).", n+1))
			continue
		}
		out = append(out, entry{index: len(out), row: row})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("Dataset file %s contains no prompt objects to run.", path)
	}
	return out, nil
}

// stripped formats a JSON value as trimmed text for prompt matching, returning empty for falsy values.
func stripped(value any) string {
	if !jsonx.Truthy(value) {
		return ""
	}
	return strings.TrimSpace(jsonx.Text(value))
}

// promptText extracts trimmed prompt text from prompt or the first user turn in conversations/messages.
func promptText(object *jsonx.Object) string {
	if text := stripped(object.Value("prompt")); text != "" {
		return text
	}
	for _, key := range []string{"conversations", "messages"} {
		list, _ := object.Value(key).([]any)
		for _, item := range list {
			message, ok := item.(*jsonx.Object)
			if !ok {
				continue
			}
			role := message.Value("role")
			if !jsonx.Truthy(role) {
				role = message.Value("from")
			}
			if role != "user" && role != "human" {
				continue
			}
			content := message.Value("content")
			if !jsonx.Truthy(content) {
				content = message.Value("value")
			}
			if text := stripped(content); text != "" {
				return text
			}
		}
	}
	return ""
}

// done reports whether this row's prompt (raw or file-masked) is already in completed.
func (e entry) done(completed map[string]bool) bool {
	if text := promptText(e.row); text != "" && completed[text] {
		return true
	}
	prompt := e.row.Value("prompt")
	return completed[stripped(export.Mask(prompt, export.FileMask))]
}

// prompt resolves the row's text and any inline or fetched images, returning an error if prompt is neither a string nor a list of parts.
func (e entry) prompt(ctx context.Context, cfg *config.Config) (string, []*sessionsv1.Media, error) {
	switch prompt := e.row.Value("prompt").(type) {
	case string:
		return prompt, nil, nil
	case []any:
		var texts []string
		var media []*sessionsv1.Media
		for _, item := range prompt {
			part, ok := item.(*jsonx.Object)
			if !ok {
				if text, ok := item.(string); ok {
					texts = append(texts, text)
				}
				continue
			}
			switch kind, _ := part.Value("type").(string); kind {
			case "text", "input_text":
				if text, ok := part.Value("text").(string); ok {
					texts = append(texts, text)
				}
			case "image_url", "input_image", "image":
				image, err := picture(ctx, cfg, part)
				if err != nil {
					return "", nil, err
				}
				if image != nil {
					media = append(media, image)
				}
			}
		}
		text := strings.Join(texts, "\n\n")
		if strings.TrimSpace(text) == "" && len(media) > 0 {
			text = strings.Repeat("[image] ", len(media))
		}
		return strings.TrimSpace(text), media, nil
	}
	return "", nil, fmt.Errorf("Row prompt is %s, but it must be a string or a list of parts.", kindOf(e.row.Value("prompt")))
}

// kindOf returns a readable label for a JSON value's type.
func kindOf(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case bool:
		return "true or false"
	case *jsonx.Object:
		return "an object"
	case []any:
		return "a list"
	case string:
		return "text"
	}
	return "a number"
}

// picture resolves a prompt image part from a data URL, HTTP(S) URL, or base64 payload, returning nil when no source is set.
func picture(ctx context.Context, cfg *config.Config, part *jsonx.Object) (*sessionsv1.Media, error) {
	address := ""
	for _, key := range []string{"image_url", "url", "image"} {
		switch value := part.Value(key).(type) {
		case string:
			address = value
		case *jsonx.Object:
			if url, ok := value.Value("url").(string); ok {
				address = url
			}
		}
		if address != "" {
			break
		}
	}
	if source, ok := part.Value("source").(*jsonx.Object); ok && address == "" {
		data, _ := source.Value("data").(string)
		mime, _ := source.Value("media_type").(string)
		if url, ok := source.Value("url").(string); ok {
			address = url
		} else if data != "" {
			decoded, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				return nil, errors.New("Prompt image is not valid base64 data.")
			}
			return &sessionsv1.Media{MimeType: mime, Data: decoded}, nil
		}
	}
	switch {
	case address == "":
		return nil, nil
	case strings.HasPrefix(address, "data:"):
		head, body, ok := strings.Cut(strings.TrimPrefix(address, "data:"), ",")
		mime, encoding, _ := strings.Cut(head, ";")
		if !ok || encoding != "base64" {
			return nil, errors.New("Prompt image data URL is not base64-encoded.")
		}
		decoded, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return nil, errors.New("Prompt image data URL could not be decoded.")
		}
		return &sessionsv1.Media{MimeType: mime, Data: decoded}, nil
	case strings.HasPrefix(address, "http://") || strings.HasPrefix(address, "https://"):
		return fetch(ctx, cfg, address)
	}
	return nil, fmt.Errorf("Prompt image %s is neither a data URL nor an HTTP(S) URL.", address)
}

// fetch downloads an image URL through the profile's web proxy and security filter.
func fetch(ctx context.Context, cfg *config.Config, address string) (*sessionsv1.Media, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("Invalid image URL %s: %v.", address, err)
	}
	response, err := web.Client(cfg, 0, true).Do(request)
	if err != nil {
		return nil, fmt.Errorf("Could not fetch image %s: %v.", address, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return nil, fmt.Errorf("Could not fetch image %s: HTTP %s.", address, response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, imageLimit+1))
	if err != nil {
		return nil, fmt.Errorf("Could not read image %s: %v.", address, err)
	}
	if len(data) > imageLimit {
		return nil, fmt.Errorf("Image %s exceeds the %s size limit.", address, strs.Size(imageLimit))
	}
	mime := response.Header.Get("Content-Type")
	if mime == "" || !strings.HasPrefix(mime, "image/") {
		mime = http.DetectContentType(data)
	}
	return &sessionsv1.Media{MimeType: mime, Data: data}, nil
}

// text returns a trimmed string field from the row, or empty if absent.
func (e entry) text(key string) string {
	text, _ := e.row.Value(key).(string)
	return strings.TrimSpace(text)
}

// image returns the sandbox container image for the row, or empty if unspecified.
func (e entry) image() string {
	if image := e.text("image"); image != "" {
		return image
	}
	return e.text("docker_image")
}

// folder returns the row's working directory resolved relative to the dataset folder, or empty if unset.
func (e entry) folder(dataset string) string {
	dir := e.text("cwd")
	if dir == "" {
		return ""
	}
	if dir = fsx.ExpandHome(dir); !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(dataset), dir)
	}
	return filepath.Clean(dir)
}

// toolsets parses row-level toolset overrides from an array or comma-separated string, returning nil if unspecified.
func (e entry) toolsets() []string {
	var names []any
	switch value := e.row.Value("toolsets").(type) {
	case []any:
		names = value
	case string:
		for _, name := range strings.Split(value, ",") {
			names = append(names, name)
		}
	default:
		return nil
	}
	out := []string{}
	for _, item := range names {
		if name, ok := item.(string); ok && strings.TrimSpace(name) != "" {
			out = append(out, strings.TrimSpace(name))
		}
	}
	return out
}
