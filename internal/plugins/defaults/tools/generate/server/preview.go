package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pictures"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Most bytes of an image file a preview reads.
	previewSource = 50 << 20
	// Side of the box a preview fits in when the request names none, and the largest side a request may name.
	previewSide = 2048
	previewMost = 4096
	// Most bytes of the preview one stream message carries.
	previewPart = 64 << 10
)

// Shown is a preview of an image on the server's computer.
type Shown struct {
	// PNG encoding of the preview.
	PNG []byte
	// Size of the preview in pixels.
	Width, Height int
	// Upright size of the image the preview shows, in pixels.
	SourceWidth, SourceHeight int
	// MIME type of the image file, read from its first bytes.
	Source string
	// Sentence saying the image no longer exists, when it does not. Every other field is then empty.
	Expired string
}

func (s *service) Preview(ctx context.Context, request *generatev1.PreviewRequest, out generatev1connect.GenerateServicePreviewServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	shown, err := s.verbs.Preview(ctx, cfg, request.GetSessionId(), request.GetPath(), int(request.GetWidth()), int(request.GetHeight()))
	if err != nil {
		return err
	}
	if shown.Expired != "" {
		return out.Send(&generatev1.PreviewResponse{Expired: shown.Expired, Done: true})
	}
	size := len(shown.PNG)
	for at := 0; ; at += previewPart {
		end := min(at+previewPart, size)
		part := &generatev1.PreviewResponse{Data: shown.PNG[at:end], Offset: int64(at), Size: int64(size), Done: end == size}
		if at == 0 {
			part.MimeType, part.Width, part.Height = "image/png", int32(shown.Width), int32(shown.Height)
			part.SourceWidth, part.SourceHeight, part.SourceType = int32(shown.SourceWidth), int32(shown.SourceHeight), shown.Source
		}
		if err := out.Send(part); err != nil {
			return err
		}
		if end == size {
			return nil
		}
	}
}

// Preview reads the image named, which the session sessionID of cfg's profile has to be able to read (previewable), decodes it
// whatever its format, turns it upright by its EXIF orientation, fits it within width by height pixels without enlarging it (2048 for
// a side given as 0, at most 4096) and encodes it as PNG. An image that no longer exists answers a Shown with only Expired set.
func (v *Verbs) Preview(ctx context.Context, cfg *config.Config, sessionID, named string, width, height int) (Shown, error) {
	session, err := v.session(ctx, cfg, sessionID)
	if err != nil {
		return Shown{}, err
	}
	host, err := v.previewable(cfg, session, named)
	if err != nil {
		return Shown{}, err
	}
	f, err := os.Open(host)
	if errors.Is(err, fs.ErrNotExist) {
		return Shown{Expired: "The image " + strings.TrimSpace(named) + " no longer exists. icebath removed it with its session or a cache " +
			"sweep, or something else deleted it."}, nil
	}
	if err != nil {
		return Shown{}, connect.NewError(connect.CodeUnavailable, "The image "+strings.TrimSpace(named)+" could not be opened. "+strs.Full(err.Error()))
	}
	defer f.Close()
	info, err := f.Stat()
	switch {
	case err != nil:
		return Shown{}, connect.NewError(connect.CodeUnavailable, "The image "+strings.TrimSpace(named)+" could not be read. "+strs.Full(err.Error()))
	case !info.Mode().IsRegular():
		return Shown{}, connect.NewError(connect.CodeInvalidArgument, strings.TrimSpace(named)+" is not a file.")
	case info.Size() > previewSource:
		return Shown{}, connect.NewError(connect.CodeResourceExhausted, fmt.Sprintf("The image %s is %s, more than the %s a preview reads.",
			strings.TrimSpace(named), strs.Size(float64(info.Size())), strs.Size(previewSource)))
	}
	data, err := io.ReadAll(io.LimitReader(f, previewSource))
	if err != nil {
		return Shown{}, connect.NewError(connect.CodeUnavailable, "The image "+strings.TrimSpace(named)+" could not be read. "+strs.Full(err.Error()))
	}
	sourceWidth, sourceHeight, err := pictures.Dimensions(data)
	if err != nil {
		return Shown{}, unreadable(err)
	}
	img, err := pictures.Decode(data, side(width), side(height))
	if err != nil {
		return Shown{}, unreadable(err)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		return Shown{}, connect.NewError(connect.CodeInternal, "The preview could not be encoded. "+strs.Full(err.Error()))
	}
	source := generation.Sniff(data)
	if source == "" {
		source = http.DetectContentType(data)
	}
	return Shown{PNG: encoded.Bytes(), Width: img.Bounds().Dx(), Height: img.Bounds().Dy(), SourceWidth: sourceWidth, SourceHeight: sourceHeight,
		Source: source}, nil
}

// side returns the side of the box a preview fits in for a side a request asks for.
func side(asked int) int {
	if asked <= 0 {
		return previewSide
	}
	return min(asked, previewMost)
}

// unreadable maps an error of pkg/pictures to the Connect error a client gets.
func unreadable(err error) error {
	if errors.Is(err, pictures.ErrTooBig) {
		return connect.NewError(connect.CodeResourceExhausted, err.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

// session returns the session id of cfg's profile, or NotFound when the profile has no such session.
func (v *Verbs) session(ctx context.Context, cfg *config.Config, id string) (*sessionsv1.Session, error) {
	if strings.TrimSpace(id) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the session the image is for.")
	}
	store, err := v.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, err
	case err != nil || session.GetProfile() != cfg.Profile():
		return nil, connect.NewError(connect.CodeNotFound, "Session "+id+" does not exist in profile "+cfg.Profile()+".")
	}
	return session, nil
}

// previewable returns the file on the server's computer that named, a path the session gave, stands for, when the session may read it:
// a file in the profile's media folders (terminal.CacheDirs), where icebath keeps what tools save and generate and which a stored tool
// result names, read on this computer whether named is the path there or in the session's sandbox; or a file in the session's own
// folder, when the session runs its commands on this computer, that no guard of the tool registry keeps from the session's tools. A
// path with a ".." element is refused, and so is a path whose links lead out of the folder it is named in.
func (v *Verbs) previewable(cfg *config.Config, session *sessionsv1.Session, named string) (string, error) {
	named = strings.TrimSpace(named)
	if named == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, "Name the image to preview.")
	}
	refused := connect.NewError(connect.CodePermissionDenied, "The session does not read "+named+". A preview shows an image in the "+
		"profile's media folders, or in the session's own folder when its commands run on the server's computer.")
	if slices.Contains(strings.FieldsFunc(filepath.ToSlash(named), func(r rune) bool { return r == '/' }), "..") {
		return "", refused
	}
	if host := v.terminal.Hosted(cfg, named); host != "" {
		profile := cfg.ProfileDir(cfg.Profile())
		for _, cache := range terminal.CacheDirs {
			root := filepath.Join(profile, filepath.FromSlash(cache))
			if fsx.Below(host, root) && fsx.Below(fsx.Resolved(host), fsx.Resolved(root)) {
				return host, nil
			}
		}
		return "", refused
	}
	folder := session.GetDirectory()
	if folder == "" || tools.HostedProfile(cfg) || v.terminal.Sandboxed(cfg) {
		return "", refused
	}
	path := fsx.ExpandHome(named)
	if !filepath.IsAbs(path) {
		path = filepath.Join(folder, path)
	}
	path = filepath.Clean(path)
	if !fsx.Below(path, filepath.Clean(folder)) || !fsx.Below(fsx.Resolved(path), fsx.Resolved(folder)) {
		return "", refused
	}
	if why := v.guard.Unreadable(cfg, path); why != "" {
		return "", connect.NewError(connect.CodePermissionDenied, strs.Full(why))
	}
	return path, nil
}
