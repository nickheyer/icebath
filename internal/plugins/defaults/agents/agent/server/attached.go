package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/images"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentreferences "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/references"
	"github.com/lotekrelay/icebath/v2/internal/references"
	"github.com/lotekrelay/icebath/v2/pkg/clipimage"
	"github.com/lotekrelay/icebath/v2/pkg/filedrop"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pdfpages"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Limits of staged attachments: how many one session holds, and the bytes accepted inline for a PDF and for any other file. A file
// named by a server path is copied as a stream and has no size limit.
const (
	stagedMost      = 100
	stagedPDFBytes  = 50 << 20
	stagedFileBytes = 256 << 20
)

// stagedKeep is how long a staged file copy stays in its folder. Copies a stopped process never discarded are removed after it, on
// the next upload to that folder.
const stagedKeep = 7 * 24 * time.Hour

// Most characters and bytes a staged copy's name keeps, extension included. The byte bound leaves room for a numbering suffix under
// the 255-byte name limit of common file systems.
const (
	stagedNameRunes = 120
	stagedNameBytes = 200
)

// Kinds of staged attachments and of attach requests.
const (
	stagedImage = "image"
	stagedFile  = "file"
	attachPDF   = "pdf"
)

// Profile folders that hold staged copies. Both lie inside folders every terminal backend mounts for the agent, so a staged file
// is readable wherever the session's commands run.
const (
	stagedImagesDir = "images/attached"
	stagedPagesDir  = "images/pages"
	stagedFilesDir  = "attachments"
	// Folder inside the session folder that holds staged files when AttachStorage is AttachWorkspace.
	stagedWorkspaceDir = ".icebath/attachments"
)

// staging holds the attachments each session carries until its next message.
type staging struct {
	mu   sync.Mutex
	held map[string][]*agentv1.Staged
}

// list returns the attachments staged for session in the order they were attached.
func (s *staging) list(session string) []*agentv1.Staged {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.held[session])
}

// add stages items for session and returns how many it holds afterwards, refusing to exceed stagedMost.
func (s *staging) add(session string, items ...*agentv1.Staged) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held[session])+len(items) > stagedMost {
		return len(s.held[session]), connect.NewError(connect.CodeResourceExhausted, fmt.Sprintf("A message can carry at most %d attachments. "+
			"Send the message or remove some attachments first.", stagedMost))
	}
	if s.held == nil {
		s.held = map[string][]*agentv1.Staged{}
	}
	s.held[session] = append(s.held[session], items...)
	return len(s.held[session]), nil
}

// take removes and returns the staged attachments of session that pick accepts, leaving the rest staged.
func (s *staging) take(session string, pick func(item *agentv1.Staged) bool) []*agentv1.Staged {
	s.mu.Lock()
	defer s.mu.Unlock()
	var taken, kept []*agentv1.Staged
	for _, item := range s.held[session] {
		if pick(item) {
			taken = append(taken, item)
		} else {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 {
		delete(s.held, session)
	} else {
		s.held[session] = kept
	}
	return taken
}

// carry moves the attachments staged for a session to the session that continues it.
func (s *staging) carry(from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if items := s.held[from]; len(items) > 0 && from != to {
		s.held[to] = append(s.held[to], items...)
		delete(s.held, from)
	}
}

// stagedFolder returns the profile folder that holds staged copies of one kind.
func stagedFolder(cfg *config.Config, kind string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(kind))
}

// discard deletes the server copies made for items. A file that was attached where it already was is never touched.
func discard(cfg *config.Config, workspace string, items []*agentv1.Staged) {
	roots := []string{stagedFolder(cfg, stagedImagesDir), stagedFolder(cfg, stagedPagesDir), stagedFolder(cfg, stagedFilesDir)}
	if workspace != "" {
		roots = append(roots, filepath.Join(workspace, filepath.FromSlash(stagedWorkspaceDir)))
	}
	for _, item := range items {
		if !item.GetUploaded() {
			continue
		}
		path := fsx.Resolved(item.GetPath())
		if slices.ContainsFunc(roots, func(root string) bool { return fsx.Within(path, fsx.Resolved(root)) }) {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Debug().Str("path", path).Err(err).Msg("Could not delete a staged attachment copy")
			}
		}
	}
}

// attachedEvent builds the Watch event that lists the attachments staged for a session.
func attachedEvent(items []*agentv1.Staged) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Attached{Attached: &agentv1.AttachedResponse{Staged: items}}}
}

// toldStaged tells the session's watchers which attachments are staged after a change.
func (a *Agent) toldStaged(id string) {
	r := a.here(id)
	if r == nil {
		return
	}
	event := attachedEvent(a.staging.list(id))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publish(event)
}

// unstage drops every attachment staged for a session that was released or deleted, with the copies made for them.
func (a *Agent) unstage(ctx context.Context, id string) {
	items := a.staging.take(id, func(*agentv1.Staged) bool { return true })
	if len(items) == 0 {
		return
	}
	cfg, workspace := a.config, ""
	if store, err := a.store(); err == nil {
		if session, err := store.Get(ctx, id); err == nil {
			cfg, workspace = a.config.In(session.GetProfile()), session.GetDirectory()
		}
	}
	discard(cfg, workspace, items)
}

// refusedAttachment builds the InvalidArgument error for an attachment the server will not stage.
func refusedAttachment(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(format, args...))
}

// attaching is the session context one attach call works in.
type attaching struct {
	cfg *config.Config
	// Session working directory, or empty when the session has none or it is not a folder on this host.
	workspace string
	// True if the session's model takes images directly.
	sees bool
}

// attachContext loads what staging needs to know about the session of r.
func (a *Agent) attachContext(ctx context.Context, r *run) (attaching, error) {
	store, err := a.store()
	if err != nil {
		return attaching{}, err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return attaching{}, err
	}
	at := attaching{cfg: a.ownSettings(r), sees: a.state(r).GetState().GetImages()}
	if dir := session.GetDirectory(); dir != "" && fsx.IsDir(dir) {
		at.workspace = fsx.Resolved(dir)
	}
	return at, nil
}

// Attach stages one attachment for the session's next message: an image from the server's clipboard, from sent bytes, or from a
// server path, the pages of a PDF as images, or any other file as a reference for the message text.
func (a *Agent) Attach(ctx context.Context, r *run, request *agentv1.AttachRequest) (*agentv1.AttachResponse, error) {
	at, err := a.attachContext(ctx, r)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(request.GetKind()))
	if kind != "" && kind != stagedImage && kind != stagedFile && kind != attachPDF {
		return nil, refusedAttachment("The attachment kind %q is not one of image, pdf, or file.", request.GetKind())
	}
	data, inline, err := sentBytes(request)
	if err != nil {
		return nil, err
	}
	var out *agentv1.AttachResponse
	switch {
	case request.GetClipboard():
		out, err = a.attachClipboard(ctx, at)
	case inline:
		out, err = a.attachBytes(ctx, at, kind, data, request.GetName(), request.GetPages())
	case strings.TrimSpace(request.GetPath()) != "":
		out, err = a.attachPath(ctx, at, kind, request.GetPath(), request.GetPages())
	default:
		return nil, refusedAttachment("Nothing to attach. Give a path on the server, the file's bytes, or ask for the clipboard image.")
	}
	if err != nil {
		return nil, err
	}
	count, err := a.staging.add(r.sessionID(), out.GetStaged()...)
	if err != nil {
		discard(at.cfg, at.workspace, out.GetStaged())
		return nil, err
	}
	out.Count = int32(count)
	a.toldStaged(r.sessionID())
	return out, nil
}

// dataURL matches a base64 data URL of any media type and captures its payload.
var dataURL = lazyRegexp(`(?is)^data:[^;,]*(?:;[^;,=]+=[^;,]+)*;base64,(.*)$`)

// sentBytes returns the bytes a request carries inline, from its data field or its base64 data URL (bare base64 is accepted too).
func sentBytes(request *agentv1.AttachRequest) ([]byte, bool, error) {
	if data := request.GetData(); len(data) > 0 {
		if len(data) > stagedFileBytes {
			return nil, false, refusedAttachment("The attachment is over the %s limit for files sent inline. Attach it by a path on the server instead.",
				strs.Size(stagedFileBytes))
		}
		return data, true, nil
	}
	raw := strings.TrimSpace(request.GetDataUrl())
	if raw == "" {
		return nil, false, nil
	}
	if found := dataURL().FindStringSubmatch(raw); found != nil {
		raw = found[1]
	}
	raw = strings.Join(strings.Fields(raw), "")
	// Refuse an oversized payload from its length before decoding it.
	if base64.StdEncoding.DecodedLen(len(raw)) > stagedFileBytes+2 {
		return nil, false, refusedAttachment("The attachment is over the %s limit for files sent inline. Attach it by a path on the server instead.",
			strs.Size(stagedFileBytes))
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(raw); err != nil {
			return nil, false, refusedAttachment("The attachment data is not valid base64.")
		}
	}
	if len(data) == 0 {
		return nil, false, refusedAttachment("The attachment is empty.")
	}
	return data, true, nil
}

// attachClipboard stages the image on the server host's clipboard.
func (a *Agent) attachClipboard(ctx context.Context, at attaching) (*agentv1.AttachResponse, error) {
	sys := clipimage.Here()
	if err := clipimage.Blocker(sys, clipimage.Installed); err != nil {
		words := err.Error()
		if missing, ok := errors.AsType[*clipimage.Missing](err); ok {
			words += " " + missing.Remedy()
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, words)
	}
	img, err := clipimage.Read(ctx, sys, clipimage.Run)
	switch {
	case errors.Is(err, clipimage.ErrNone) && clipimage.Has(ctx, sys, clipimage.Run):
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The server's clipboard holds an image, but it could not be read. "+
			"Copy the image again, or save it to a file and attach the file by its path.")
	case errors.Is(err, clipimage.ErrNone):
		return nil, connect.NewError(connect.CodeNotFound, "No image found on the server's clipboard.")
	case err != nil:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The clipboard has an image, but it could not be read. "+strs.Full(err.Error()))
	}
	if err := profileGone(at.cfg); err != nil {
		return nil, err
	}
	path, err := clipimage.Keep(stagedFolder(at.cfg, stagedImagesDir), img)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "The clipboard image could not be saved. "+strs.Full(err.Error()))
	}
	item := &agentv1.Staged{Id: rand.Text(), Kind: stagedImage, Name: filepath.Base(path), Path: path, MimeType: "image/png",
		Size: int64(len(img.PNG)), Width: int32(img.Width), Height: int32(img.Height), Uploaded: true}
	return &agentv1.AttachResponse{Staged: []*agentv1.Staged{item}, Text: "[User attached image: " + item.GetName() + "]"}, nil
}

// imageEnding returns the file ending the staged copy of an image with the media type mime gets, or "" for a type it does not list.
func imageEnding(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	case "image/tiff":
		return ".tiff"
	case "image/heic":
		return ".heic"
	case "image/heif":
		return ".heif"
	case "image/avif":
		return ".avif"
	case "image/x-icon":
		return ".ico"
	}
	return ""
}

// attachBytes stages bytes a client sent because the server cannot read the file by path.
func (a *Agent) attachBytes(ctx context.Context, at attaching, kind string, data []byte, name, pages string) (*agentv1.AttachResponse, error) {
	name = cleanName(name)
	sniffed := images.Sniff(data)
	if kind == "" {
		switch {
		case pdfpages.Header(data):
			kind = attachPDF
		case sniffed != "" && sniffed != "image/svg+xml":
			kind = stagedImage
		default:
			kind = stagedFile
		}
	}
	switch kind {
	case stagedImage:
		switch {
		case len(data) > chatImageLimit:
			return nil, refusedAttachment("The image is %s, over the %s image limit. Send a smaller image.", strs.Size(float64(len(data))),
				strs.Size(chatImageLimit))
		case sniffed == "image/svg+xml":
			return nil, refusedAttachment("The image is an SVG drawing, which a model can't read. Send it as a PNG or JPEG image.")
		case sniffed == "":
			return nil, refusedAttachment("The attachment is not a supported image format. Send a PNG, JPEG, GIF, WebP, BMP, TIFF, HEIC, AVIF, " +
				"or ICO image.")
		}
		ending := imageEnding(sniffed)
		if ending == "" {
			ending = strings.ToLower(filepath.Ext(name))
		}
		path, err := writeStaged(at.cfg, stagedFolder(at.cfg, stagedImagesDir), "upload-"+time.Now().Format("20060102-150405")+ending,
			bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		fsx.Sweep(stagedFolder(at.cfg, stagedImagesDir), clipimage.KeptFor)
		item := stagedPicture(path, sniffed, int64(len(data)), true)
		if name != "" {
			item.Name = name
		}
		if width, height, err := images.Size(data, sniffed); err == nil {
			item.Width, item.Height = int32(width), int32(height)
		}
		return &agentv1.AttachResponse{Staged: []*agentv1.Staged{item}, Text: "[User attached image: " + item.GetName() + "]"}, nil
	case attachPDF:
		switch {
		case len(data) > stagedPDFBytes:
			return nil, refusedAttachment("The PDF is %s, over the %s limit for PDFs sent inline. Attach it by a path on the server instead.",
				strs.Size(float64(len(data))), strs.Size(stagedPDFBytes))
		case !pdfpages.Header(data):
			return nil, refusedAttachment("The attachment is not a PDF.")
		}
		if name == "" || !strings.EqualFold(filepath.Ext(name), ".pdf") {
			name = strings.TrimSuffix(cmpName(name, "document"), filepath.Ext(name)) + ".pdf"
		}
		path, err := writeStaged(at.cfg, a.filesFolder(at), name, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		fsx.Sweep(a.filesFolder(at), stagedKeep)
		out, err := a.attachPages(ctx, at, path, pages)
		if err != nil {
			os.Remove(path)
			return nil, err
		}
		// Rendered pages stand on their own, so the uploaded document is only kept when the message refers to it as text.
		if len(out.GetStaged()) > 0 && out.GetStaged()[0].GetKind() == stagedImage {
			os.Remove(path)
		} else {
			for _, item := range out.GetStaged() {
				item.Uploaded = true
			}
		}
		return out, nil
	}
	path, err := writeStaged(at.cfg, a.filesFolder(at), cmpName(name, "attachment"), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	fsx.Sweep(a.filesFolder(at), stagedKeep)
	return fileResponse(at, path, true, ""), nil
}

// cmpName returns name, or fallback when name is empty.
func cmpName(name, fallback string) string {
	if name == "" {
		return fallback
	}
	return name
}

// controlRunes matches the control characters stripped from a client's file name.
var controlRunes = lazyRegexp(`[\x00-\x1f]+`)

// cleanName reduces a client's file name hint to a single safe path element, or "" when nothing usable is left.
func cleanName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	// A client on another system may send either separator.
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Trim(strings.TrimSpace(controlRunes().ReplaceAllString(name, "_")), ".")
	if name == "" || name == string(filepath.Separator) {
		return ""
	}
	// A name past the file system's limit fails the write, so it is cut, keeping the extension.
	ending := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ending)
	ending = headBounded(ending, stagedNameRunes-1, stagedNameBytes-1)
	return headBounded(stem, stagedNameRunes-utf8.RuneCountInString(ending), stagedNameBytes-len(ending)) + ending
}

// headBounded returns the longest start of text with at most runes characters and size bytes.
func headBounded(text string, runes, size int) string {
	count := 0
	for at, r := range text {
		if count == runes || at+utf8.RuneLen(r) > size {
			return text[:at]
		}
		count++
	}
	return text
}

// profileGone refuses a staged copy for a profile deleted while the attach was in flight, so its folder is never created again.
func profileGone(cfg *config.Config) error {
	if cfg.Exists(cfg.Profile()) {
		return nil
	}
	return connect.NewError(connect.CodeFailedPrecondition, "The profile was deleted, so the attachment was not saved.")
}

// filesFolder returns where copies of attached files go for the session: a hidden folder inside the session folder when the profile
// asks for that and the folder is on this host, otherwise the profile's attachments folder.
func (a *Agent) filesFolder(at attaching) string {
	if at.workspace != "" && at.cfg.GetString(agentconfig.AttachStorage) == agentconfig.AttachWorkspace {
		return filepath.Join(at.workspace, filepath.FromSlash(stagedWorkspaceDir))
	}
	return stagedFolder(at.cfg, stagedFilesDir)
}

// writeStaged copies from into a new file named name inside dir, numbering the name when it is taken. The file is created
// exclusively, so a planted link is never followed and two uploads of one name never share a file. The bytes are on disk before the
// path is returned, and a copy for a profile deleted meanwhile is refused and removed.
func writeStaged(cfg *config.Config, dir, name string, from io.Reader) (string, error) {
	if err := profileGone(cfg); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", connect.NewError(connect.CodeInternal, "The attachment folder could not be created. "+strs.Full(err.Error()))
	}
	ending := filepath.Ext(name)
	stem := cmpName(strings.TrimSuffix(name, ending), "attachment")
	for n := 1; ; n++ {
		path := filepath.Join(dir, stem+ending)
		if n > 1 {
			path = filepath.Join(dir, stem+"-"+strconv.Itoa(n)+ending)
		}
		// An existing link of any kind occupies the name, even when it dangles.
		if _, err := os.Lstat(path); err == nil {
			continue
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", connect.NewError(connect.CodeInternal, "The attachment could not be saved. "+strs.Full(err.Error()))
		}
		_, err = io.Copy(f, from)
		if err == nil {
			err = f.Sync()
		}
		if closed := f.Close(); err == nil {
			err = closed
		}
		if err != nil {
			os.Remove(path)
			return "", connect.NewError(connect.CodeInternal, "The attachment could not be saved. "+strs.Full(err.Error()))
		}
		if err := profileGone(cfg); err != nil {
			os.Remove(path)
			return "", err
		}
		return path, nil
	}
}

// stagedPicture describes an image file as a staged attachment.
func stagedPicture(path, mime string, size int64, uploaded bool) *agentv1.Staged {
	return &agentv1.Staged{Id: rand.Text(), Kind: stagedImage, Name: filepath.Base(path), Path: path, MimeType: mime, Size: size, Uploaded: uploaded}
}

// attachPath stages a file the server reads by path. The path is written the way a user types or drops it.
func (a *Agent) attachPath(ctx context.Context, at attaching, kind, written, pages string) (*agentv1.AttachResponse, error) {
	token, rest := filedrop.Split(strings.TrimSpace(written))
	path, err := filedrop.Resolve(token, at.workspace)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "Could not attach "+token+". "+strs.Full(err.Error()))
	}
	if refusal := a.unattachable(at, path); refusal != "" {
		return nil, connect.NewError(connect.CodePermissionDenied, "Could not attach "+filepath.Base(path)+". "+strs.Full(refusal))
	}
	ending := strings.ToLower(filepath.Ext(path))
	if kind == "" {
		switch {
		case ending == ".pdf":
			kind = attachPDF
		case filedrop.ImageExtensions()[ending] && ending != ".svg":
			kind = stagedImage
		default:
			kind = stagedFile
		}
	}
	var out *agentv1.AttachResponse
	switch kind {
	case stagedImage:
		if !filedrop.ImageExtensions()[ending] || ending == ".svg" {
			return nil, refusedAttachment("%s is not an image a model can read. Attach it as a file instead.", filepath.Base(path))
		}
		item, err := pictureAt(path)
		if err != nil {
			return nil, err
		}
		out = &agentv1.AttachResponse{Staged: []*agentv1.Staged{item}, Text: cmpName(rest, "[User attached image: "+item.GetName()+"]")}
	case attachPDF:
		if ending != ".pdf" {
			return nil, refusedAttachment("%s is not a PDF.", filepath.Base(path))
		}
		if out, err = a.attachPages(ctx, at, path, pages); err != nil {
			return nil, err
		}
	default:
		if strings.TrimSpace(pages) != "" {
			return nil, refusedAttachment("Page ranges only apply to PDFs, not %s.", filepath.Base(path))
		}
		if out, err = a.attachFile(at, path); err != nil {
			return nil, err
		}
	}
	out.Rest = rest
	return out, nil
}

// unattachable returns why a server file must not be attached, or "" when it may. Staging reads or copies the file on the user's
// behalf, so it honours the read guards of the tools and the protection of key and credential files that typed references honour.
func (a *Agent) unattachable(at attaching, path string) string {
	if refusal := a.tools.Unreadable(at.cfg, path); refusal != "" {
		return refusal
	}
	return agentreferences.Secret(at.cfg, fsx.Resolved(path))
}

// pictureAt stages an image where it lies on the server, refusing one too large to send.
func pictureAt(path string) (*agentv1.Staged, error) {
	f, info, err := openRegular(path)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "Could not attach "+filepath.Base(path)+". "+strs.Full(err.Error()))
	}
	defer f.Close()
	if info.Size() > chatImageLimit {
		return nil, refusedAttachment("%s is %s, over the %s image limit. Attach a smaller image.", filepath.Base(path),
			strs.Size(float64(info.Size())), strs.Size(chatImageLimit))
	}
	item := stagedPicture(path, "", info.Size(), false)
	// The header is enough to learn the format and the pixel size.
	head := make([]byte, 64<<10)
	n, _ := io.ReadFull(f, head)
	item.MimeType = images.Sniff(head[:n])
	if width, height, err := images.Size(head[:n], item.GetMimeType()); err == nil {
		item.Width, item.Height = int32(width), int32(height)
	}
	return item, nil
}

// attachFile stages a file for reference from the message text: where it lies when it is inside the session folder, otherwise as a
// copy in the attachments folder so the agent can read it wherever its commands run.
func (a *Agent) attachFile(at attaching, path string) (*agentv1.AttachResponse, error) {
	resolved := fsx.Resolved(path)
	// A file inside the session folder is referenced where it lies, and so is one this server already copied into its attachments.
	if at.workspace != "" && fsx.Within(resolved, at.workspace) || fsx.Within(resolved, fsx.Resolved(a.filesFolder(at))) {
		return fileResponse(at, resolved, false, ""), nil
	}
	source, _, err := openRegular(resolved)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "Could not attach "+filepath.Base(path)+". "+strs.Full(err.Error()))
	}
	defer source.Close()
	copied, err := writeStaged(at.cfg, a.filesFolder(at), cleanName(filepath.Base(resolved)), source)
	if err != nil {
		return nil, err
	}
	fsx.Sweep(a.filesFolder(at), stagedKeep)
	return fileResponse(at, copied, true, ""), nil
}

// fileResponse describes a staged file with the reference the message text carries for it.
func fileResponse(at attaching, path string, uploaded bool, note string) *agentv1.AttachResponse {
	shown := path
	if at.workspace != "" && fsx.Within(fsx.Resolved(path), at.workspace) {
		if rel, err := filepath.Rel(at.workspace, fsx.Resolved(path)); err == nil {
			shown = filepath.ToSlash(rel)
		}
	}
	item := &agentv1.Staged{Id: rand.Text(), Kind: stagedFile, Name: filepath.Base(path), Path: path, Reference: fileReference(shown),
		Uploaded: uploaded}
	if info, err := os.Stat(path); err == nil {
		item.Size = info.Size()
	}
	return &agentv1.AttachResponse{Staged: []*agentv1.Staged{item}, Text: item.GetReference(), Note: note}
}

// fileReference writes path as an @file reference, quoted as the reference parser reads it back (references.Written).
func fileReference(path string) string {
	return references.Written("@file:", path)
}

// onPath reports whether program can be run from PATH.
func onPath(program string) bool {
	_, err := exec.LookPath(program)
	return err == nil
}

// attachPages stages the pages of a PDF as images. When the session's model takes no images, or the page renderer is not installed,
// the PDF is staged as a text reference instead and the response says why.
func (a *Agent) attachPages(ctx context.Context, at attaching, path, spec string) (*agentv1.AttachResponse, error) {
	name, spec := filepath.Base(path), strings.TrimSpace(spec)
	asText := func(lead string) (*agentv1.AttachResponse, error) {
		out, err := a.attachFile(at, path)
		if err != nil {
			return nil, err
		}
		item := out.GetStaged()[0]
		what := "the text from " + name + " is attached instead"
		if spec != "" {
			// The page count is unknown without the renderer, so only the shape of the range is checked.
			first, last, err := pdfpages.Range(spec, 1<<30)
			if err != nil {
				return nil, refusedAttachment("%s", err.Error())
			}
			item.Reference += ":" + strconv.Itoa(first)
			what = fmt.Sprintf("the text from page %d of %s is attached instead", first, name)
			if last > first {
				item.Reference += "-" + strconv.Itoa(last)
				what = fmt.Sprintf("the text from pages %d to %d of %s is attached instead", first, last, name)
			}
		}
		out.Text, out.Note = item.GetReference(), lead+what+"."
		return out, nil
	}
	if !at.sees {
		return asText("This session's model does not accept images, so ")
	}
	if missing := pdfpages.Lacks(onPath); missing != nil {
		return asText(missing.Error() + " " + missing.Remedy() + " Meanwhile ")
	}
	if info, err := os.Stat(path); err == nil && info.Size() > stagedPDFBytes {
		return nil, refusedAttachment("%s is %s, over the %s limit for rendering PDF pages. Attach it as a file instead.", name,
			strs.Size(float64(info.Size())), strs.Size(stagedPDFBytes))
	}
	total, err := pdfpages.Info(ctx, pdfpages.Run, path)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Could not attach pages from "+name+". "+strs.Full(err.Error()))
	}
	first, last, err := pdfpages.Range(spec, total)
	if err != nil {
		return nil, refusedAttachment("%s", err.Error())
	}
	if err := profileGone(at.cfg); err != nil {
		return nil, err
	}
	dir, err := pdfpages.Folder(stagedFolder(at.cfg, stagedPagesDir), path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "The folder for rendered PDF pages could not be created. "+strs.Full(err.Error()))
	}
	files, err := pdfpages.Render(ctx, pdfpages.Run, path, first, last, dir, func(int) {})
	if err != nil {
		os.RemoveAll(dir)
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Could not attach pages from "+name+". "+strs.Full(err.Error()))
	}
	if len(files) == 0 {
		os.RemoveAll(dir)
		return nil, connect.NewError(connect.CodeFailedPrecondition, "No pages could be rendered from "+name+". The PDF may be damaged.")
	}
	out := &agentv1.AttachResponse{Pages: int32(total), FirstPage: int32(first), LastPage: int32(last),
		Text: fmt.Sprintf("[User attached PDF: %s (%s)]", name, strs.Count(len(files), "page"))}
	for i, file := range files {
		item, err := pictureAt(file)
		if err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
		item.Uploaded, item.Page, item.Document = true, int32(first+i), name
		out.Staged = append(out.Staged, item)
	}
	return out, nil
}

// Detach removes the staged attachment named by its ID or path, or every staged attachment of the session, with the copies made
// for them. It reports whether anything was removed and how many attachments stay staged.
func (a *Agent) Detach(ctx context.Context, r *run, which string, all bool) (bool, int, error) {
	which = strings.TrimSpace(which)
	if !all && which == "" {
		return false, 0, refusedAttachment("Name the attachment to remove by its ID or path, or ask to remove all of them.")
	}
	at, err := a.attachContext(ctx, r)
	if err != nil {
		return false, 0, err
	}
	removed := a.staging.take(r.sessionID(), func(item *agentv1.Staged) bool {
		return all || item.GetId() == which || item.GetPath() == which
	})
	discard(at.cfg, at.workspace, removed)
	if len(removed) > 0 {
		a.toldStaged(r.sessionID())
	}
	return len(removed) > 0, len(a.staging.list(r.sessionID())), nil
}

// DetectDrop recognizes file paths at the start of text, the way a terminal pastes a dropped file. Images among them are staged
// where they lie. Other files are named in the returned text so the agent can read them.
func (a *Agent) DetectDrop(ctx context.Context, r *run, text string) (*agentv1.DetectDropResponse, error) {
	at, err := a.attachContext(ctx, r)
	if err != nil {
		return nil, err
	}
	drop := filedrop.Detect(text, at.workspace)
	if drop == nil {
		return &agentv1.DetectDropResponse{Count: int32(len(a.staging.list(r.sessionID())))}, nil
	}
	out := &agentv1.DetectDropResponse{Matched: true}
	for _, refusal := range drop.Refused {
		out.Refused = append(out.Refused, &agentv1.DropRefusal{Path: refusal.Path, Reason: refusal.Err.Error()})
	}
	var pictures []*agentv1.Staged
	var lines, shown []string
	for _, file := range drop.Files {
		dropped := &agentv1.Dropped{Path: file.Path, Name: filepath.Base(file.Path), Size: file.Size}
		ending := strings.ToLower(filepath.Ext(file.Path))
		if refusal := a.unattachable(at, file.Path); refusal != "" {
			out.Refused = append(out.Refused, &agentv1.DropRefusal{Path: file.Path, Reason: strs.Full(refusal)})
			continue
		}
		if file.Image && ending != ".svg" {
			item, err := pictureAt(file.Path)
			if err != nil {
				out.Refused = append(out.Refused, &agentv1.DropRefusal{Path: file.Path, Reason: connectWords(err)})
				continue
			}
			dropped.Image, dropped.Staged = true, item
			pictures = append(pictures, item)
			shown = append(shown, item.GetName())
		} else {
			lines = append(lines, "[User attached file: "+file.Path+"]")
		}
		out.Files = append(out.Files, dropped)
	}
	count, err := a.staging.add(r.sessionID(), pictures...)
	if err != nil {
		return nil, err
	}
	out.Count = int32(count)
	if len(pictures) > 0 {
		a.toldStaged(r.sessionID())
	}
	if rest := strings.TrimSpace(drop.Rest); rest != "" {
		lines = append(lines, rest)
	}
	switch {
	case len(lines) > 0:
		out.Text = strings.Join(lines, "\n")
	case len(shown) == 1:
		out.Text = "[User attached image: " + shown[0] + "]"
	case len(shown) > 1:
		out.Text = "[User attached images: " + strings.Join(shown, ", ") + "]"
	}
	return out, nil
}

// connectWords returns the message of err without the code prefix a connect error prints.
func connectWords(err error) string {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return refused.Message()
	}
	return err.Error()
}

// stagedMedia reads the staged images a message carries. With no IDs named, every attachment staged for the session rides the
// message. The returned IDs are the attachments the message uses up, to drop once it was accepted.
func (a *Agent) stagedMedia(session string, ids []string) ([]*sessionsv1.Media, []string, error) {
	var media []*sessionsv1.Media
	var used []string
	for _, item := range a.staging.list(session) {
		if len(ids) > 0 && !slices.Contains(ids, item.GetId()) {
			continue
		}
		used = append(used, item.GetId())
		if item.GetKind() != stagedImage {
			continue
		}
		data, err := readStagedImage(item.GetPath())
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeFailedPrecondition, "The attached image "+item.GetName()+
				" can no longer be read. Remove it or attach it again. "+strs.Full(err.Error()))
		}
		mime := item.GetMimeType()
		if sniffed := images.Sniff(data); sniffed != "" {
			mime = sniffed
		}
		media = append(media, &sessionsv1.Media{MimeType: mime, Data: data})
	}
	if missing := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(used, id) }); len(missing) > 0 {
		return nil, nil, connect.NewError(connect.CodeFailedPrecondition, "An attachment named by the message is no longer staged. Attach it again.")
	}
	return media, used, nil
}

// openRegular opens path for reading and refuses anything but a regular file. The check runs on the opened file, so a file swapped for
// a link to a device or a pipe after it was staged is never read.
func openRegular(path string) (*os.File, fs.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file.", filepath.Base(path))
	}
	return f, info, nil
}

// readStagedImage reads a staged image, bounding the read itself so a file that grew after it was staged never reaches memory whole.
func readStagedImage(path string) ([]byte, error) {
	f, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, chatImageLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > chatImageLimit {
		return nil, fmt.Errorf("The image grew over the %s image limit after it was attached.", strs.Size(chatImageLimit))
	}
	return data, nil
}

// sentStaged forgets the attachments a message used up. Copies of images stay on disk until they age out, because the transcript
// and the model request were built from them.
func (a *Agent) sentStaged(session string, used []string) {
	if len(used) == 0 {
		return
	}
	a.staging.take(session, func(item *agentv1.Staged) bool { return slices.Contains(used, item.GetId()) })
	a.toldStaged(session)
}

// Attach stages an attachment for the session's next message, once per request ID.
func (s *service) Attach(ctx context.Context, request *agentv1.AttachRequest) (*agentv1.AttachResponse, error) {
	return once(ctx, s.agent, &s.keyed.attach, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.AttachResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			return s.agent.Attach(ctx, r, request)
		})
}

func (s *service) Detach(ctx context.Context, request *agentv1.DetachRequest) (*agentv1.DetachResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	detached, count, err := s.agent.Detach(ctx, r, request.GetId(), request.GetAll())
	if err != nil {
		return nil, err
	}
	return &agentv1.DetachResponse{Detached: detached, Count: int32(count)}, nil
}

func (s *service) Attached(ctx context.Context, request *agentv1.AttachedRequest) (*agentv1.AttachedResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &agentv1.AttachedResponse{Staged: s.agent.staging.list(id)}, nil
}

// DetectDrop stages the images among the paths dropped at the start of the text, once per request ID.
func (s *service) DetectDrop(ctx context.Context, request *agentv1.DetectDropRequest) (*agentv1.DetectDropResponse, error) {
	return once(ctx, s.agent, &s.keyed.detectDrop, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.DetectDropResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			return s.agent.DetectDrop(ctx, r, request.GetText())
		})
}
