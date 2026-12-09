package cards

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/nickheyer/icebath/v2/pkg/filedrop"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// imageLabel matches a prompt label for the image in the file at its path. The image is attached to the message when the message is sent.
// The model reads the label with the message, so it knows the source file for the image
var imageLabel = regexp.MustCompile(`\[\[ Image: ([^\n]+?) \]\]`)

// labelOf returns the prompt label for the image in the file at path
func labelOf(path string) string {
	return "[[ Image: " + path + " ]]"
}

const (
	// maxImage is the maximum image file size in bytes for a message, and maxPixels is the maximum pixel count for the image
	maxImage  = 20 << 20
	maxPixels = 100_000_000
	// imageQuestion is the question that a message with only an image asks the model, translated into the window language
	imageQuestion = "What do you see in this image?"
)

// imageReads maps each decoder format name that the model reads unchanged to its media type, and imageMade lists the formats that become
// PNG before they go
var (
	imageReads = map[string]string{"png": "image/png", "jpeg": "image/jpeg", "gif": "image/gif", "webp": "image/webp"}
	imageMade  = map[string]bool{"bmp": true, "tiff": true}
)

// Format and size in pixels of the image in the file, or why it is not attached, as a sentence after its name: too large, too many pixels,
// no image the model reads
func inspect(path string) (string, int, int, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, 0, readFailure(err)
	}
	if info.Size() > maxImage {
		said := lang.Window()
		return "", 0, 0, lang.Errorf("Image size: %s. Maximum: %s.", said.Size(float64(info.Size())), said.Size(maxImage))
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, 0, readFailure(err)
	}
	defer f.Close()
	config, format, err := image.DecodeConfig(f)
	switch {
	case err != nil, imageReads[format] == "" && !imageMade[format]:
		return "", 0, 0, lang.Errorf("Unsupported image format. Use PNG, JPEG, GIF, WebP, BMP or TIFF.")
	case config.Width*config.Height > maxPixels:
		said := lang.Window()
		return "", 0, 0, lang.Errorf("The image is %s by %s pixels and exceeds the pixel limit.", said.Number(config.Width), said.Number(config.Height))
	}
	return format, config.Width, config.Height, nil
}

// readImage returns the image in the file in the form the message carries: unchanged in a type that the model reads, or converted to PNG
// from BMP or TIFF
func readImage(path string) (Attachment, error) {
	format, _, _, err := inspect(path)
	if err != nil {
		return Attachment{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Attachment{}, readFailure(err)
	}
	if media := imageReads[format]; media != "" {
		return Attachment{Path: path, MediaType: media, Data: data}, nil
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return Attachment{}, lang.Errorf("Could not read the image.")
	}
	var out bytes.Buffer
	if err := png.Encode(&out, decoded); err != nil {
		return Attachment{}, lang.Errorf("Could not convert the image to PNG.")
	}
	return Attachment{Path: path, MediaType: "image/png", Data: out.Bytes()}, nil
}

// Why a file could not be read, as a sentence
func readFailure(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return filedrop.ErrMissing
	case errors.Is(err, fs.ErrPermission):
		return filedrop.ErrDenied
	}
	return lang.Errorf("Could not read the file.")
}

// dropped is the result of a drop: the text that replaces the typed paths in the prompt, the attached names, and the reason for each
// refused path
type dropped struct {
	text     string
	attached []string
	notes    []string
	// pdfs has the dropped PDFs. The app puts their pages in once the drop is in (pdf.go)
	pdfs []string
}

// dropOf turns the paths in a paste into prompt text: a label that attaches each image, the text that Mention writes for each other file
// and each folder, the path unchanged where Mention writes nothing, and the rest of the line after the paths. It returns false when the
// paste is not a drop. A paste with several lines is a drop only when it has nothing but paths, so a pasted text that starts with a path
// stays text
func (c *Composer) dropOf(content, base string) (dropped, bool) {
	drop := filedrop.Detect(content, base)
	if drop == nil || strings.ContainsAny(strings.TrimSpace(content), "\r\n") && drop.Rest != "" {
		return dropped{}, false
	}
	var out dropped
	var parts []string
	// mention returns the text that Mention writes for a file or a folder and lists the name among the attached names. Where Mention writes
	// nothing, it returns the path unchanged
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
			// A drawing or an icon no model reads as an image goes as a file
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

// drop takes a paste that looks like file paths dropped on the terminal. The paste goes in as text at once, then the composer reads what
// its paths refer to off the UI loop and puts the result in place of the paths as one more edit, so undo takes it back to the paths as
// text. The composer does not touch the prompt when it changed meanwhile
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
			// The composer separates the drop text from the words around it with spaces, so a reference that the drop writes stays a separate
			// word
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

// inserted returns the start and end rune offsets in after for the text that replaced part of before. The prefix and suffix that both
// strings share stay outside that span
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

// carriesImages reports whether a message sent from the prompt has images to read first: an image label, or an image path typed at its
// start
func (c *Composer) carriesImages(text string) bool {
	if !c.Drops {
		return false
	}
	if imageLabel.MatchString(text) {
		return true
	}
	token, _ := filedrop.Split(text)
	return filedrop.Looks(text) && filedrop.ImageExtensions[strings.ToLower(filepath.Ext(token))]
}

// sendImages sends the message with its images, read off the UI loop: the images referenced by its labels, and an image path typed at its
// start. A terminal that does not paste text as a paste types a dropped path instead, so that path is replaced by a label, and the rest
// becomes the message, or imageQuestion when nothing follows. The images are read from the message as typed, then its paste chips are
// expanded. An image that can't be read is reported in a notice, and the message is sent without it. The same applies to a file attached
// to a recalled prompt that can no longer be read
func (c *Composer) sendImages(session, text string, files []Attachment, chips []Chip) tea.Cmd {
	base := c.base()
	return func() tea.Msg {
		taken, notes := loaded(files)
		if token, rest := filedrop.Split(text); filedrop.Looks(text) && !imageLabel.MatchString(token) &&
			filedrop.ImageExtensions[strings.ToLower(filepath.Ext(token))] {
			if path, err := filedrop.Resolve(token, base); err == nil {
				text = strings.TrimSpace(labelOf(path) + " " + rest)
				if rest == "" {
					text += " " + lang.T(imageQuestion)
				}
			}
		}
		var seen []string
		for _, found := range imageLabel.FindAllStringSubmatch(text, -1) {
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

// labelled returns the names of the images that the prompt labels attach
func (c *Composer) labelled() []string {
	var names []string
	for _, found := range imageLabel.FindAllStringSubmatch(c.ta.Value(), -1) {
		if name := filepath.Base(found[1]); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}
