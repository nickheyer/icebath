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
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// File kind the service sends for a picture
const fileImage = "image"

// A file from a logged message, with its sender and send time
type logged struct {
	file *roomsv1.File
	from string
	at   *timestamppb.Timestamp
}

// Files attached to a logged message or reply. Any other event kind gives nil
func carried(e *roomsv1.Event) []*roomsv1.File {
	switch e.GetKind() {
	case kindMessage:
		return e.GetMessage().GetFiles()
	case kindReply:
		return e.GetReply().GetFiles()
	}
	return nil
}

// Files in the messages read so far, newest first, each listed once with its sender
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

// Asks for the path to a local file to attach to the next message: over the hub, or in a separate dialog when there is no hub
func (r *room) choose(hub *cards.Hub) tea.Cmd {
	if !r.live() {
		return say(hub, r.shut(), wm.Warn)
	}
	kit := r.d.kit
	title := "Attach a file to " + r.Title()
	field := cards.Field{Label: "File", Path: cards.PathFile, Help: "Tab completes the path."}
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

// Reads the file off the UI loop and keeps it in the room for the next message. A file over the room limits for one file or for the
// files in one message is refused before it is read in full, and the refusal states the limit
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
				return wm.Notify(lang.Reason(err), wm.Error)
			}
			r.attached = append(r.attached, kept)
			r.show()
			return wm.Notify("Attached "+kept.GetName()+", "+strs.Bytes(kept.GetSize())+", to the next message.", wm.Success)
		}
	})
}

// Keeps the file at the path in the room under the upload id. Keeping the same bytes again under that id gives back the file kept the
// first time. It first refuses a path that is not a regular file, an empty file, a file over most bytes, and a file that would take the
// message past whole bytes on top of the held bytes already attached. A zero limit means the limit is unknown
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
		return nil, errors.New(shown + " is not a file that can be attached.")
	case info.Size() == 0:
		return nil, errors.New(shown + " is empty, and empty files can't be attached.")
	case most > 0 && info.Size() > most:
		return nil, errors.New(shown + " is " + strs.Bytes(info.Size()) + ", over the " + strs.Bytes(most) + " limit per file.")
	case whole > 0 && held+info.Size() > whole:
		return nil, errors.New("Adding " + shown + " would put the message's files over the " + strs.Bytes(whole) +
			" limit per message. Send the attached files first, or remove them.")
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
		return nil, errors.New("The room did not return a reference for " + shown + ", so it is not attached. Attach it again.")
	}
	return kept.GetFile(), nil
}

// Takes the files attached to the next message off it. The room drops them once they expire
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

// Reads the file and shows it on a page over the room page: a picture drawn in cell colours, text line by line. Bytes that turn out to be
// neither are saved to the working folder instead, with a note naming the saved file
func (s *sheet) open(file *roomsv1.File) tea.Cmd {
	r := s.r
	ctx, dir := r.d.kit.Env.Ctx, r.d.kit.Env.WorkDir()
	s.hub.Busy("Reading " + plain(file.GetName()) + "...")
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
				return s.hub.Fail(lang.Reason(err))
			case saved != "":
				return s.hub.Done("Saved " + fsx.Tilde(saved) + " because it can't be shown here.")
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
	s.hub.Busy("Saving " + plain(file.GetName()) + "...")
	return tui.Async(func() func() tea.Cmd {
		got, err := r.d.service.Download(ctx, &roomsv1.DownloadRequest{Room: r.id, File: file.GetId()})
		var saved string
		if err == nil {
			saved, err = place(dir, cmp.Or(got.GetFile().GetName(), file.GetName()), got.GetData())
		}
		return func() tea.Cmd {
			if err != nil {
				return s.hub.Fail(lang.Reason(err))
			}
			return s.hub.Done("Saved " + fsx.Tilde(saved) + ".")
		}
	})
}

// Writes the bytes into the folder under the given base name, adding a number while a file with that name exists, and returns the path
// written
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

// Builds a page for a picture, fitted to the page and drawn the way the terminal and the Images setting allow. The plain style cannot
// draw images, so the page shows a line explaining that instead
func (d *desk) picture(title string, data []byte) *cards.Page {
	return cards.NewPage(d.kit.Env, cards.PageSpec{Title: plain(title), Key: "rooms.picture", Fitted: true, Picture: d.kit.Env.Graphics.Picture(data),
		Lines: func(int) []string {
			if t := d.kit.Env.Theme; t.Plain {
				return []string{render.Dim("The plain style can't show images. Save the file to view it.", t)}
			}
			return nil
		}})
}

// Builds a page that shows file text line by line, under the file name
func (d *desk) reading(title, text string) *cards.Page {
	lines := textRows(text)
	return cards.NewPage(d.kit.Env, cards.PageSpec{Title: plain(title), Key: "rooms.text", Lines: func(int) []string { return lines }})
}

// textRows returns the lines of a file's text. The text comes from a member, so it is made safe to draw first: a carriage return starts a
// line of its own and cannot hide the text before it, and each tab turns into blanks up to the next tab stop
func textRows(text string) []string {
	return strings.Split(render.Untab(strings.TrimRight(drawable(text), "\n")), "\n")
}
