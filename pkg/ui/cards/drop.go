package cards

import (
	"bytes"
	"errors"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/filedrop"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// imageLabel matches an inline prompt label for an attached image file path, compiled on first use.
var imageLabel = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\[\[ Image: ([^\n]+?) \]\]`) })

// labelOf formats the inline prompt label for path.
func labelOf(path string) string {
	return "[[ Image: " + path + " ]]"
}

const (
	// maxImage and maxPixels limit attached image file size and pixel count.
	maxImage  = 20 << 20
	maxPixels = 100_000_000
	// imageQuestion is the default prompt appended when sending a standalone image.
	imageQuestion = "What do you see in this image?"
)

// imageReads returns the MIME type of an image format a model reads as it is, or an empty string for any other format.
func imageReads(format string) string {
	switch format {
	case "png", "jpeg", "gif", "webp":
		return "image/" + format
	}
	return ""
}

// imageMade reports whether format is converted to PNG before sending, so the terminal app attaches every format the server's attach
// path takes.
func imageMade(format string) bool {
	switch format {
	case "bmp", "tiff", "ico", "avif", "heic":
		return true
	}
	return false
}

// inspect validates an image file and returns its format and pixel dimensions.
func inspect(path string) (string, int, int, error) {
	_, format, width, height, err := examined(path)
	return format, width, height, err
}

// openRegular validates and opens path as a regular file, rejecting devices, pipes, and folders before opening
// and re-checking the opened descriptor against the stat metadata.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, readFailure(err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, lang.Errorf("%s is not a regular file.", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, readFailure(err)
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, readFailure(err)
	}
	if !opened.Mode().IsRegular() {
		file.Close()
		return nil, nil, lang.Errorf("%s is not a regular file.", filepath.Base(path))
	}
	if !os.SameFile(info, opened) {
		file.Close()
		return nil, nil, lang.Errorf("Could not read the file.")
	}
	return file, opened, nil
}

// readRegular reads at most maxImage bytes from a single regular-file descriptor.
func readRegular(path string, tooLarge func(int64) error) ([]byte, error) {
	file, info, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info.Size() > maxImage {
		return nil, tooLarge(info.Size())
	}
	data, err := io.ReadAll(io.LimitReader(file, maxImage+1))
	if err != nil {
		return nil, readFailure(err)
	}
	if len(data) > maxImage {
		return nil, tooLarge(int64(len(data)))
	}
	return data, nil
}

// examined reads an image file within maxImage and validates its format and pixel count from its header through the guarded pictures
// reader, returning its bytes, format and pixel dimensions.
func examined(path string) ([]byte, string, int, int, error) {
	tooLarge := func(size int64) error {
		said := lang.Window()
		return lang.Errorf("Image size: %s. Maximum: %s.", said.Size(float64(size)), said.Size(maxImage))
	}
	data, err := readRegular(path, tooLarge)
	if err != nil {
		return nil, "", 0, 0, err
	}
	format, width, height, err := pictures.Probe(data)
	switch {
	case errors.Is(err, pictures.ErrFormat), err == nil && imageReads(format) == "" && !imageMade(format):
		return nil, "", 0, 0, lang.Errorf("Unsupported image format. Use PNG, JPEG, GIF, WebP, BMP, TIFF, ICO, AVIF or HEIC.")
	case err != nil:
		return nil, "", 0, 0, lang.Errorf("Could not read the image.")
	case int64(width)*int64(height) > maxPixels:
		said := lang.Window()
		return nil, "", 0, 0, lang.Errorf("The image is %s by %s pixels and exceeds the pixel limit.", said.Number(width), said.Number(height))
	}
	return data, format, width, height, nil
}

// readImage loads an image file as an Attachment, converting BMP, TIFF, ICO, AVIF and HEIC images to PNG.
func readImage(path string) (Attachment, error) {
	data, format, _, _, err := examined(path)
	if err != nil {
		return Attachment{}, err
	}
	if media := imageReads(format); media != "" {
		return Attachment{Path: path, MediaType: media, Data: data}, nil
	}
	decoded, _, err := pictures.Read(data, maxPixels)
	if err != nil {
		return Attachment{}, lang.Errorf("Could not read the image.")
	}
	var out bytes.Buffer
	if err := png.Encode(&out, decoded); err != nil {
		return Attachment{}, lang.Errorf("Could not convert the image to PNG.")
	}
	return Attachment{Path: path, MediaType: "image/png", Data: out.Bytes()}, nil
}

// readAttachment loads and validates an attachment file, routing images through readImage and capping non-image size at maxImage.
func readAttachment(path, media string) (Attachment, error) {
	ext := strings.ToLower(filepath.Ext(filepath.Clean(path)))
	if strings.HasPrefix(media, "image/") || filedrop.ImageExtensions()[ext] {
		return readImage(path)
	}
	tooLarge := func(size int64) error {
		said := lang.Window()
		return lang.Errorf("File size: %s. Maximum: %s.", said.Size(float64(size)), said.Size(maxImage))
	}
	// Only a regular file is read, as for images, and never past maxImage.
	data, err := readRegular(path, tooLarge)
	if err != nil {
		return Attachment{}, err
	}
	return Attachment{Path: path, MediaType: media, Data: data}, nil
}

// readFailure maps filesystem read errors to localized attachment error values.
func readFailure(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return filedrop.ErrMissing
	case errors.Is(err, fs.ErrPermission):
		return filedrop.ErrDenied
	}
	return lang.Errorf("Could not read the file.")
}

// dropped stores the rewritten prompt text, attachment descriptions, warnings, and dropped PDF paths.
type dropped struct {
	text     string
	attached []string
	notes    []string
	// pdfs lists dropped PDF paths to render into page attachments after insertion.
	pdfs []string
}

// dropOf converts pasted file paths into image labels, file mentions, and error notes, returning false if the paste is plain text.
func (c *Composer) dropOf(content, base string) (dropped, bool) {
	drop := filedrop.Detect(content, base)
	if drop == nil || strings.ContainsAny(strings.TrimSpace(content), "\r\n") && drop.Rest != "" {
		return dropped{}, false
	}
	var out dropped
	var parts []string
	// mention formats a file or folder mention using c.Mention and records its display name.
	mention := func(path string, folder bool) (string, bool) {
		if c.Mention != nil {
			if written := c.Mention(path, folder); written != "" {
				name := filepath.Base(path)
				if folder {
					name += string(filepath.Separator)
				}
				out.attached = append(out.attached, name)
				return written, true
			}
		}
		return path, false
	}
	for _, file := range drop.Files {
		name := filepath.Base(file.Path)
		if !file.Image && c.paged(file.Path) {
			out.pdfs = append(out.pdfs, file.Path)
			continue
		}
		if !file.Image {
			written, _ := mention(file.Path, false)
			parts = append(parts, written)
			continue
		}
		_, width, height, err := inspect(file.Path)
		switch ext := strings.ToLower(filepath.Ext(file.Path)); {
		case err == nil:
			parts = append(parts, labelOf(file.Path))
			said := lang.Window()
			out.attached = append(out.attached, lang.T("%s (%s by %s pixels, %s)", name, said.Number(width), said.Number(height),
				said.Size(float64(file.Size))))
		case ext == ".svg" || ext == ".ico":
			// Attach unsupported icon/vector formats as file mentions.
			written, _ := mention(file.Path, false)
			parts = append(parts, written)
		default:
			parts = append(parts, file.Path)
			out.notes = append(out.notes, lang.T("%s was not attached. %s", name, lang.Error(err)))
		}
	}
	for _, refused := range drop.Refused {
		if errors.Is(refused.Err, filedrop.ErrFolder) {
			if written, ok := mention(refused.Path, true); ok {
				parts = append(parts, written)
				continue
			}
		}
		parts = append(parts, refused.Path)
		out.notes = append(out.notes, lang.T("%s was not attached. %s", refused.Path, lang.Error(refused.Err)))
	}
	if drop.Rest != "" {
		parts = append(parts, drop.Rest)
	}
	out.text = strings.Join(parts, " ")
	return out, true
}

// drop inserts pasted file paths immediately, resolves them asynchronously, and replaces them in a separate undoable edit.
func (c *Composer) drop(msg tea.PasteMsg) tea.Cmd {
	before := c.snap()
	var cmd tea.Cmd
	c.ta, cmd = c.ta.Update(msg)
	c.tracked(before)
	c.follow()
	pasted := c.ta.Value()
	start, end := inserted(before.value, pasted)
	content, base := msg.Content, c.base()
	return tea.Batch(cmd, c.persist(), func() tea.Msg {
		found, ok := c.dropOf(content, base)
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			if !ok || c.ta.Value() != pasted || c.search != nil {
				return nil
			}
			runes := []rune(pasted)
			text := found.text
			// Pad inserted drop text with spaces so mentions remain separate tokens.
			if start > 0 && !unicode.IsSpace(runes[start-1]) {
				text = " " + text
			}
			if end < len(runes) && !unicode.IsSpace(runes[end]) {
				text += " "
			}
			at := c.snap()
			c.restore(composerSnap{value: string(runes[:start]) + text + string(runes[end:]), cursor: start + len([]rune(text))})
			c.tracked(at)
			c.follow()
			var told []tea.Cmd
			if len(found.attached) > 0 {
				words := lang.T("Attached %s.", lang.Window().List(found.attached...))
				if undo := c.keys.Display("text.undo"); undo != "" {
					words += " " + lang.T("Press %s to restore the paths as text.", undo)
				}
				told = append(told, wm.Notify(words, wm.Success))
			}
			if len(found.notes) > 0 {
				told = append(told, wm.Notify(strings.Join(found.notes, " "), wm.Warn))
			}
			for _, pdf := range found.pdfs {
				told = append(told, c.Pages(pdf, ""))
			}
			return tea.Batch(append(told, c.persist())...)
		}}
	})
}

// inserted returns the start and end rune offsets in after corresponding to the text inserted into before.
func inserted(before, after string) (int, int) {
	a, b := []rune(before), []rune(after)
	start := 0
	for start < len(a) && start < len(b) && a[start] == b[start] {
		start++
	}
	tail := 0
	for tail < len(a)-start && tail < len(b)-start && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	return start, len(b) - tail
}

// carriesImages reports whether text references inline image labels or starts with an image file path.
func (c *Composer) carriesImages(text string) bool {
	if !c.Drops {
		return false
	}
	if imageLabel().MatchString(text) {
		return true
	}
	token, _ := filedrop.Split(text)
	return filedrop.Looks(text) && filedrop.ImageExtensions()[strings.ToLower(filepath.Ext(token))]
}

// sendImages resolves inline image labels and leading image paths asynchronously, expands paste chips, and submits the message.
func (c *Composer) sendImages(session, text string, files []Attachment, chips []Chip) tea.Cmd {
	base := c.base()
	return func() tea.Msg {
		taken, notes := loaded(files)
		if token, rest := filedrop.Split(text); filedrop.Looks(text) && !imageLabel().MatchString(token) &&
			filedrop.ImageExtensions()[strings.ToLower(filepath.Ext(token))] {
			if path, err := filedrop.Resolve(token, base); err == nil {
				text = strings.TrimSpace(labelOf(path) + " " + rest)
				if rest == "" {
					text += " " + lang.T(imageQuestion)
				}
			}
		}
		var seen []string
		for _, found := range imageLabel().FindAllStringSubmatch(text, -1) {
			path := found[1]
			if slices.Contains(seen, path) {
				continue
			}
			seen = append(seen, path)
			read, err := readImage(path)
			if err != nil {
				notes = append(notes, lang.T("%s was not attached. %s", filepath.Base(path), lang.Error(err)))
				continue
			}
			taken = append(taken, read)
		}
		full, shown := expanded(text, chips)
		return ComposerMsg{composer: c, apply: func() tea.Cmd {
			return without(notes, func() tea.Msg { return SubmitMsg{Session: session, Text: full, Shown: shown, Attachments: taken} })
		}}
	}
}

// labelled returns unique base filenames referenced by inline image labels in the prompt.
func (c *Composer) labelled() []string {
	var names []string
	for _, found := range imageLabel().FindAllStringSubmatch(c.ta.Value(), -1) {
		if name := filepath.Base(found[1]); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}
