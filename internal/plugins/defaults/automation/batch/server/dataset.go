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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of one image a prompt names by its address
const imageLimit = 20 << 20

// One row of the dataset with its place in it
type entry struct {
	index int
	row   *jsonx.Object
}

// Rows of the dataset: each line that is an object with a prompt, in order; a blank line skipped, and a line that is not one skipped with a
// warning
func loadDataset(path string, warn func(text string)) ([]entry, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("There is no dataset file %s.", path)
	}
	if err != nil {
		return nil, fmt.Errorf("The dataset file %s could not be read: %v.", path, err)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("The dataset file %s is not UTF-8 text. Save it as UTF-8 and start the batch again.", path)
	}
	var out []entry
	// A byte order mark some editors put at the start of a file is no part of the first row
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	for n, line := range splitLines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		decoded, err := jsonx.Decode([]byte(line))
		if err != nil {
			warn(fmt.Sprintf("Line %d of the dataset is no valid JSON, so it is skipped: %v.", n+1, err))
			continue
		}
		row, ok := decoded.(*jsonx.Object)
		if ok {
			_, ok = row.Get("prompt")
		}
		if !ok {
			warn(fmt.Sprintf("Line %d of the dataset has no prompt, so it is skipped.", n+1))
			continue
		}
		out = append(out, entry{index: len(out), row: row})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("No line of the dataset file %s is an object with a prompt, so there is nothing to run.", path)
	}
	return out, nil
}

// Text of a value as a batch matches prompts by: as Python's str writes it, trimmed, empty for one that holds nothing
func stripped(value any) string {
	if !jsonx.Truthy(value) {
		return ""
	}
	return strings.TrimSpace(jsonx.Text(value))
}

// Prompt a row of the dataset or of a batch file holds, trimmed: its prompt, else the first message of the person among its conversations
// or messages; empty for none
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

// Whether a batch file holds the row of the dataset already: its prompt as written, or as the trajectory masks it
func (e entry) done(completed map[string]bool) bool {
	if text := promptText(e.row); text != "" && completed[text] {
		return true
	}
	prompt := e.row.Value("prompt")
	return completed[stripped(export.Mask(prompt, export.FileMask))]
}

// Prompt of the row as the agent is sent it: its text, and the images of a prompt of parts, read from data addresses or fetched; an error a
// person reads for a prompt that is neither text nor parts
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
	return "", nil, fmt.Errorf("The prompt of the row is %s, but it must be text or a list of parts.", kindOf(e.row.Value("prompt")))
}

// Words of what kind of JSON value a value is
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

// Image a part of a prompt names: a data address, an address of the web fetched through the profile's guard of the web, or base64 data
// with its type; nil for a part that names none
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
				return nil, errors.New("An image of the prompt is no base64 data.")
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
			return nil, errors.New("An image of the prompt is a data address that is not base64.")
		}
		decoded, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return nil, errors.New("An image of the prompt is a data address that does not decode.")
		}
		return &sessionsv1.Media{MimeType: mime, Data: decoded}, nil
	case strings.HasPrefix(address, "http://") || strings.HasPrefix(address, "https://"):
		return fetch(ctx, cfg, address)
	}
	return nil, fmt.Errorf("The image %s of the prompt is neither a data address nor one of the web.", strs.Head(address, 80))
}

// Image at an address of the web, through the profile's guard of the web and its proxy
func fetch(ctx context.Context, cfg *config.Config, address string) (*sessionsv1.Media, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("The image address %s does not read: %v.", address, err)
	}
	response, err := web.Client(cfg, 0, true).Do(request)
	if err != nil {
		return nil, fmt.Errorf("The image %s could not be fetched: %v.", address, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return nil, fmt.Errorf("The image %s could not be fetched: the server answered %s.", address, response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, imageLimit+1))
	if err != nil {
		return nil, fmt.Errorf("The image %s could not be fetched: %v.", address, err)
	}
	if len(data) > imageLimit {
		return nil, fmt.Errorf("The image %s is larger than %s.", address, strs.Size(imageLimit))
	}
	mime := response.Header.Get("Content-Type")
	if mime == "" || !strings.HasPrefix(mime, "image/") {
		mime = http.DetectContentType(data)
	}
	return &sessionsv1.Media{MimeType: mime, Data: data}, nil
}

// Text value of a field of the row, trimmed, empty when it has none
func (e entry) text(key string) string {
	text, _ := e.row.Value(key).(string)
	return strings.TrimSpace(text)
}

// Image the row's sandbox starts from, empty for none
func (e entry) image() string {
	if image := e.text("image"); image != "" {
		return image
	}
	return e.text("docker_image")
}

// Folder the row works in, a relative one below the folder of the dataset; empty for none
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

// Toolsets the row names for itself, a list or a comma list; nil when it names none, an empty list when it names none in a list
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
