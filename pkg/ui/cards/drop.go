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

// Label in the prompt that stands for the image in the file it names, attached to the message as it is sent; the model reads the label
// with the message, so it knows the file the image came from
var imageLabel = regexp.MustCompile(`\[\[ Image: ([^\n]+?) \]\]`)

// Label of the image in the file at the path
func labelOf(path string) string {
	return "[[ Image: " + path + " ]]"
}

const (
	// Largest image file a message takes, and the most pixels it may be
	maxImage  = 20 << 20
	maxPixels = 100_000_000
	// What a message that is only an image asks of the model, as alpha asked it, said in the window's language
	imageQuestion = "What do you see in this image?"
)

// Image types the model reads as they are, by the format the decoder names, and those made PNG before they go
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
		return "", 0, 0, lang.Errorf("It is %s, more than the %s an image may be.", said.Size(float64(info.Size())), said.Size(maxImage))
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, 0, readFailure(err)
	}
	defer f.Close()
	config, format, err := image.DecodeConfig(f)
	switch {
	case err != nil, imageReads[format] == "" && !imageMade[format]:
		return "", 0, 0, lang.Errorf("It is no image the model can read, such as PNG, JPEG, GIF, WebP, BMP or TIFF.")
	case config.Width*config.Height > maxPixels:
		said := lang.Window()
		return "", 0, 0, lang.Errorf("It is %s by %s pixels, more than an image may be.", said.Number(config.Width), said.Number(config.Height))
	}
	return format, config.Width, config.Height, nil
}

// The image in the file as the message carries it: as it is in a type the model reads, made PNG from BMP or TIFF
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
		return Attachment{}, lang.Errorf("It could not be read as an image.")
	}
	var out bytes.Buffer
	if err := png.Encode(&out, decoded); err != nil {
		return Attachment{}, lang.Errorf("It could not be made a PNG the model reads.")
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
	return lang.Errorf("It could not be read.")
}

// What a drop put in the prompt in place of what the terminal typed, what it attached by name and why what it named was refused
type dropped struct {
	text     string
	attached []string
	notes    []string
	// PDFs dropped, whose pages the app puts in once the drop is in (pdf.go)
	pdfs []string
}

// What the paths of a paste name: each image a label that attaches it, each other file and each folder what Mention writes for it, the
// path as it was written where Mention writes nothing, and the rest of the line after them; false when the paste is no drop. A paste of
// several lines is one only when nothing but paths is in it, so a pasted text that starts with a path stays text
func (c *Composer) dropOf(content, base string) (dropped, bool) {
	drop := filedrop.Detect(content, base)
	if drop == nil || strings.ContainsAny(strings.TrimSpace(content), "\r\n") && drop.Rest != "" {
		return dropped{}, false
	}
	var out dropped
	var parts []string
	// A file or a folder as Mention writes it, said among what was attached; the path as it was where Mention writes nothing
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

// Takes a paste that looks like the paths of files dropped on the terminal: the paste goes in as text at once, then what its paths name is
// read off the UI loop and put in place of it as one more edit, so undo takes it back to the paths as text; the prompt left alone when it
// changed meanwhile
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
			// What the drop puts in stands apart from the words around it, so a reference it writes is read as one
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
				words := lang.T("Attached %s.", lang.Window().ListMore(4, found.attached...))
				if undo := c.keys.Display("text.undo"); undo != "" {
					words += " " + lang.T("%s puts the paths back as text.", undo)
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

// Start and end, in characters, of what after holds in place of what before held: what the two share at their start and at their end left
// out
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

// Whether a message sent from the prompt carries images to read first: a label of one, or the path of one typed at its start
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

// Sends the message with the images it carries, read off the UI loop: those its labels name, and the one whose path was typed at its
// start, as a terminal that pastes no text as a paste types a dropped path, which takes a label in its place and leaves the rest as the
// message, alpha's question when nothing follows. The images are read from the message as typed, then its chips of pastes are expanded. An
// image that can't be read is said in a notice, and the message goes without it; so is a file attached to the prompt that was recalled
// with it and can't be read any more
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

// Images the labels of the prompt attach, by name
func (c *Composer) labelled() []string {
	var names []string
	for _, found := range imageLabel.FindAllStringSubmatch(c.ta.Value(), -1) {
		if name := filepath.Base(found[1]); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}
