package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Kind of a file of a room that is a picture, as the service names it
const fileImage = "image"

// A file of a message of the log, with who sent it and when
type logged struct {
	file *roomsv1.File
	from string
	at   *timestamppb.Timestamp
}

// Files a message or a reply of the log carries, none for any other event
func carried(e *roomsv1.Event) []*roomsv1.File {
	switch e.GetKind() {
	case kindMessage:
		return e.GetMessage().GetFiles()
	case kindReply:
		return e.GetReply().GetFiles()
	}
	return nil
}

// Files of the messages of the log read so far, the newest first, each once, with who sent each
func (r *room) files() []logged {
	var out []logged
	seen := map[string]bool{}
	for i := len(r.events) - 1; i >= 0; i-- {
		e := r.events[i]
		from := cmp.Or(sender(e.GetActor()), "you")
		if reply := e.GetReply(); e.GetKind() == kindReply {
			from = r.who(cmp.Or(reply.GetCoordinates().GetMember(), e.GetActor().GetId()))
		}
		for _, file := range carried(e) {
			if !seen[file.GetId()] {
				seen[file.GetId()] = true
				out = append(out, logged{file: file, from: from, at: e.GetAt()})
			}
		}
	}
	return out
}

// Asks for the path of a file of this computer to attach to the next message: over the hub, or in a dialog of its own for none
func (r *room) choose(hub *cards.Hub) tea.Cmd {
	if !r.live() {
		return say(hub, r.shut(), wm.Warn)
	}
	kit := r.d.kit
	title := "Attach a file to " + r.Title()
	field := cards.Field{Label: "File", Path: cards.PathFile,
		Help: "A file of this computer, such as ~/notes/plan.md; tab completes its path"}
	if hub != nil {
		return kit.Ask(hub, title, field, "Attach", r.attach)
	}
	field.ID, field.Required = "path", true
	var own *cards.Hub
	form := cards.NewForm(kit.Env, cards.FormSpec{
		Title:  title,
		Fields: []cards.Field{field},
		Submit: "Attach",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(own.Leave(), r.attach(strings.TrimSpace(values["path"])))
		},
	})
	own = kit.Hub("rooms.attach:"+r.id, form)
	return kit.WM.ShowOverlay(own)
}

// Reads the file off the UI loop and keeps it in the room for the next message. A file past what one file or the files of one message
// take, as the limits of the rooms say, is refused before it is read whole, with what the room takes said
func (r *room) attach(path string) tea.Cmd {
	if path == "" {
		return r.choose(nil)
	}
	if !r.live() {
		return wm.Notify(r.shut(), wm.Warn)
	}
	caps := r.d.caps
	if most := int(caps.GetMessageFiles()); most > 0 && len(r.attached)+len(r.attaching) >= most {
		return wm.Notify("A message takes "+strs.Count(most, "file")+" at most.", wm.Warn)
	}
	path = fsx.ExpandHome(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.d.kit.Env.WorkDir(), path)
	}
	held := int64(0)
	for _, file := range r.attached {
		held += file.GetSize()
	}
	name := filepath.Base(path)
	r.attaching = append(r.attaching, name)
	r.gen++
	r.show()
	ctx, id, upload := r.d.kit.Env.Ctx, r.id, "upload:"+strs.Random(16)
	most, whole := caps.GetFileBytes(), caps.GetMessageBytes()
	return tui.AsyncTo(r, func() func() tea.Cmd {
		kept, err := r.d.upload(ctx, id, upload, path, most, whole, held)
		return func() tea.Cmd {
			if at := slices.Index(r.attaching, name); at >= 0 {
				r.attaching = slices.Delete(r.attaching, at, at+1)
			}
			r.gen++
			if err != nil {
				r.show()
				return wm.Notify(tui.Reason(err), wm.Error)
			}
			r.attached = append(r.attached, kept)
			r.show()
			return wm.Notify("Attached "+kept.GetName()+", "+render.Bytes(kept.GetSize())+", to the next message.", wm.Success)
		}
	})
}

// Keeps the file at the path in the room under the upload id, which keeping the same bytes again under gives the file kept the first time.
// It refuses first what is no file, an empty one, one past most bytes, and one that takes the files of the message past whole bytes with
// the held bytes already attached; a limit of zero is none known
func (d *desk) upload(ctx context.Context, id, upload, path string, most, whole, held int64) (*roomsv1.File, error) {
	shown := fsx.Tilde(path)
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errors.New("There is no file at " + shown + ".")
	case errors.Is(err, fs.ErrPermission):
		return nil, errors.New("You are not allowed to read " + shown + ".")
	case err != nil:
		return nil, errors.New("The file " + shown + " could not be read. " + strs.Full(err.Error()))
	case info.IsDir():
		return nil, errors.New(shown + " is a folder. Attach the files in it one at a time.")
	case !info.Mode().IsRegular():
		return nil, errors.New(shown + " is no file a message can carry.")
	case info.Size() == 0:
		return nil, errors.New(shown + " is empty, and a room takes no empty file.")
	case most > 0 && info.Size() > most:
		return nil, errors.New(shown + " is " + render.Bytes(info.Size()) + ", and a room takes files of " + render.Bytes(most) +
			" at most.")
	case whole > 0 && held+info.Size() > whole:
		return nil, errors.New("With " + shown + " the files of the message would come to more than the " + render.Bytes(whole) +
			" one message takes. Send those attached first, or drop them.")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("The file " + shown + " could not be read. " + strs.Full(err.Error()))
	}
	media, _, _ := strings.Cut(mime.TypeByExtension(strings.ToLower(filepath.Ext(path))), ";")
	kept, err := d.service.Upload(ctx, &roomsv1.UploadRequest{Room: id, Upload: upload, Name: filepath.Base(path),
		Mime: strings.TrimSpace(media), Data: data})
	if err != nil {
		return nil, err
	}
	if kept.GetFile() == nil {
		return nil, errors.New("The room did not say what it kept of " + shown + ", so it is not attached. Attach it again.")
	}
	return kept.GetFile(), nil
}

// Takes the files attached to the next message off it; the room lets go of them once they are past their time
func (r *room) detach() tea.Cmd {
	n := len(r.attached)
	if n == 0 {
		return wm.Notify("No file is attached to the next message.", wm.Info)
	}
	r.attached = nil
	r.gen++
	r.show()
	return wm.Notify("Took "+strs.Count(n, "file")+" off the next message.", wm.Info)
}

// Whether the app shows the file itself: a picture, or text
func opens(file *roomsv1.File) bool {
	return file.GetKind() == fileImage || textual(file.GetMime())
}

// Whether a media type is one of text, which a page shows line by line
func textual(media string) bool {
	switch media {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml", "application/toml", "application/javascript",
		"application/x-sh", "application/sql":
		return true
	}
	return strings.HasPrefix(media, "text/") || strings.HasSuffix(media, "+json") || strings.HasSuffix(media, "+xml")
}

// Reads the file and shows it on a page over the page of the room: a picture laid out in the colours of the cells, text as its lines.
// Bytes that turn out to be neither are saved instead, as save does, and so said
func (s *sheet) open(file *roomsv1.File) tea.Cmd {
	r := s.r
	ctx, dir := r.d.kit.Env.Ctx, r.d.kit.Env.WorkDir()
	s.hub.Busy("Reading " + file.GetName() + "…")
	return tui.Async(func() func() tea.Cmd {
		got, err := r.d.service.Download(ctx, &roomsv1.DownloadRequest{Room: r.id, File: file.GetId()})
		data := got.GetData()
		picture := false
		var text, saved string
		if err == nil {
			if file.GetKind() == fileImage {
				_, _, unread := gfx.Dimensions(data)
				picture = unread == nil
			}
			switch {
			case picture:
			case utf8.Valid(data) && !bytes.ContainsRune(data, 0):
				text = string(data)
			default:
				saved, err = place(dir, cmp.Or(got.GetFile().GetName(), file.GetName()), data)
			}
		}
		return func() tea.Cmd {
			switch {
			case err != nil:
				return s.hub.Fail(tui.Reason(err))
			case saved != "":
				return s.hub.Done("Saved " + fsx.Tilde(saved) + ", as it can't be shown here.")
			}
			s.hub.Quiet()
			if picture {
				return s.hub.Push(r.d.picture(file.GetName(), data))
			}
			return s.hub.Push(r.d.reading(file.GetName(), text))
		}
	})
}

// Saves the file in the folder the window works in, under its own name, with a number after it while that is taken
func (s *sheet) save(file *roomsv1.File) tea.Cmd {
	r := s.r
	ctx, dir := r.d.kit.Env.Ctx, r.d.kit.Env.WorkDir()
	s.hub.Busy("Saving " + file.GetName() + "…")
	return tui.Async(func() func() tea.Cmd {
		got, err := r.d.service.Download(ctx, &roomsv1.DownloadRequest{Room: r.id, File: file.GetId()})
		var saved string
		if err == nil {
			saved, err = place(dir, cmp.Or(got.GetFile().GetName(), file.GetName()), got.GetData())
		}
		return func() tea.Cmd {
			if err != nil {
				return s.hub.Fail(tui.Reason(err))
			}
			return s.hub.Done("Saved " + fsx.Tilde(saved) + ".")
		}
	})
}

// Writes the bytes into the folder under the bare name given, with a number after it while a file of that name is there, and hands back
// where they went
func place(dir, name string, data []byte) (string, error) {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "." || name == ".." || name == string(filepath.Separator) {
		name = "file"
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	path := filepath.Join(dir, name)
	for n := 2; fsx.Lexists(path); n++ {
		path = filepath.Join(dir, stem+"-"+strconv.Itoa(n)+ext)
	}
	if err := fsx.Write(path, data, 0o644); err != nil {
		return "", errors.New("The file could not be saved in " + fsx.Tilde(dir) + ". " + strs.Full(err.Error()))
	}
	return path, nil
}

// Page of a picture, drawn as large as the page as the terminal draws images and Images asks; in the plain style, which draws none, a line
// saying so
func (d *desk) picture(title string, data []byte) *cards.Page {
	return cards.NewPage(d.kit.Env, cards.PageSpec{Title: title, Key: "rooms.picture", Fitted: true, Picture: d.kit.Env.Graphics.Picture(data),
		Lines: func(int) []string {
			if t := d.kit.Env.Theme; t.Plain {
				return []string{render.Dim("The plain style draws no images. Save the file to look at it.", t)}
			}
			return nil
		}})
}

// Page of the text of a file, line by line as it is
func (d *desk) reading(title, text string) *cards.Page {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = printable(line)
	}
	return cards.NewPage(d.kit.Env, cards.PageSpec{Title: title, Key: "rooms.text", Lines: func(int) []string { return lines }})
}

// The line with its escape sequences and control characters taken out and its tabs as spaces, so it shows as text and moves nothing of
// the terminal
func printable(line string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, strings.ReplaceAll(ansi.Strip(line), "\t", "    "))
}
