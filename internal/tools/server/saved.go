package server

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
)

const (
	// savedChunk is the most bytes one SavedResponse carries.
	savedChunk = 64 << 10
	// sandboxMost is the most bytes read from a file that only a session's sandbox holds.
	sandboxMost = 64 << 20
	// sniffed is how many leading bytes the MIME type of a saved file is detected from.
	sniffed = 512
)

// gone is the expired sentence for a saved file that is no longer there and whose path says nothing of why.
const gone = "This file no longer exists: icebath removed it with its session or in a cache sweep."

// Saved streams a file a stored tool result names, from the offset the request asks for. The file has to be one the typed result of
// that stored message lists (tools.Registry.Result), of a session of a profile the caller may read, and it is read from the folders of
// the profile tools save output in on this computer without following a link out of the folder it lies in, or from the private
// results folder of the session's sandbox.
func (s *service) Saved(ctx context.Context, request *toolsv1.SavedRequest, stream toolsv1connect.ToolServiceSavedServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	if !server.Reaches(ctx, cfg.Profile()) {
		return connect.NewError(connect.CodePermissionDenied, "This connection cannot read the sessions of profile "+cfg.Profile()+".")
	}
	named := request.GetPath()
	if err := plainPath(named); err != nil {
		return err
	}
	if request.GetOffset() < 0 || request.GetLimit() < 0 {
		return connect.NewError(connect.CodeInvalidArgument, "The offset and the limit of a saved file read cannot be negative.")
	}
	if s.sessions == nil {
		return connect.NewError(connect.CodeUnavailable, "No session store is open, so no stored tool result can be read.")
	}
	store, err := s.sessions.Current()
	if err != nil {
		return stored(err)
	}
	target, err := sessionsserver.ReadTarget(ctx, store, cfg.Profile(), request.GetSessionId())
	if err != nil {
		return stored(err)
	}
	message, err := store.Expand(ctx, target, request.GetMessage(), true)
	if err != nil {
		return stored(err)
	}
	if message == nil {
		return connect.NewError(connect.CodeNotFound, "The session shows no message with that ID, so no file of it can be read.")
	}
	if !slices.ContainsFunc(s.tools.Result(message).GetSaved(), func(file *toolsv1.SavedFile) bool { return file.GetPath() == named }) {
		return connect.NewError(connect.CodePermissionDenied, "That message names no saved file at "+named+
			", so it was not read. Read the files the message's tool result lists.")
	}
	if host := s.hosted(cfg, named); host != "" {
		return s.fromHost(ctx, cfg, named, host, request, stream)
	}
	if s.terminal != nil {
		session, err := store.Get(ctx, target)
		if err != nil {
			return stored(err)
		}
		if sandbox := s.terminal.Sandbox(cfg, target, session.GetDirectory()); sandbox != nil {
			return fromSandbox(ctx, cfg, sandbox, named, request, stream)
		}
	}
	return outside(named)
}

// stored passes a Connect error of the session store through, a store error that carries its own Connect code (a session that is
// not there) too, and answers any other one as FailedPrecondition with its words.
func stored(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

// plainPath refuses an empty path, a path holding a NUL byte, and a path with a ".." element, whatever the rest of it says.
func plainPath(named string) error {
	switch {
	case strings.TrimSpace(named) == "":
		return connect.NewError(connect.CodeInvalidArgument, "Name the saved file to read, as the tool result lists it.")
	case strings.ContainsRune(named, 0):
		return connect.NewError(connect.CodePermissionDenied, "A saved file path cannot hold a NUL byte, so it was not read.")
	case slices.Contains(strings.FieldsFunc(named, func(r rune) bool { return r == '/' || r == '\\' }), ".."):
		return connect.NewError(connect.CodePermissionDenied, "A saved file path cannot climb out of a folder with \"..\", so "+named+
			" was not read.")
	}
	return nil
}

// outside refuses a file that is in no folder icebath saves tool output in.
func outside(named string) error {
	return connect.NewError(connect.CodePermissionDenied, named+" is not in a folder icebath saves tool output in, so it was not read.")
}

// folders returns the profile-relative folders tools save output in: the cache folders every sandbox shares (terminal.CacheDirs) and
// those the tool registrants name (tools.Saver). A named folder that is not a plain relative path inside the profile is left out.
func (s *service) folders() []string {
	folders := slices.Clone(terminal.CacheDirs)
	for _, folder := range s.tools.SavedFolders() {
		local := filepath.FromSlash(folder)
		if filepath.IsLocal(local) && local != "." && !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	return folders
}

// hosted returns the file on this computer that named stands for when it lies in a folder tools save output in (folders), in either the
// form this computer or the session's sandbox reads it in, or empty when it lies anywhere else.
func (s *service) hosted(cfg *config.Config, named string) string {
	if s.terminal != nil {
		if host := s.terminal.Hosted(cfg, named); host != "" {
			return host
		}
	}
	if !filepath.IsAbs(named) {
		return ""
	}
	if folder, _ := s.within(cfg, filepath.Clean(named)); folder != "" {
		return filepath.Clean(named)
	}
	return ""
}

// within returns the folder of folders host lies in, relative to cfg's profile folder, and the path of host inside it, or empty when
// host lies in none of them.
func (s *service) within(cfg *config.Config, host string) (folder, rel string) {
	dir := cfg.ProfileDir(cfg.Profile())
	for _, saved := range s.folders() {
		if at := filepath.Join(dir, filepath.FromSlash(saved)); fsx.Below(host, at) {
			if inside, err := filepath.Rel(at, host); err == nil {
				return saved, inside
			}
		}
	}
	return "", ""
}

// fromHost streams host, a file in a folder tools save output in. The folder is opened inside the profile folder and the file inside
// the folder, so neither the folder nor the file can be a link that leads out of where the tool wrote it. The file has to be a regular
// file, not a link, and the one that was checked is the one that is read.
func (s *service) fromHost(ctx context.Context, cfg *config.Config, named, host string, request *toolsv1.SavedRequest,
	stream toolsv1connect.ToolServiceSavedServerStream) error {
	dir := cfg.ProfileDir(cfg.Profile())
	cache, rel := s.within(cfg, host)
	if cache == "" {
		return outside(named)
	}
	profile, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return expired(stream, named)
	}
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, "The folder of profile "+cfg.Profile()+" could not be opened: "+err.Error()+".")
	}
	defer profile.Close()
	folder, err := profile.OpenRoot(filepath.FromSlash(cache))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return expired(stream, named)
	case err != nil:
		return connect.NewError(connect.CodePermissionDenied, "The folder of "+named+" leads out of the profile folder, so it was not read.")
	}
	defer folder.Close()
	checked, err := folder.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return expired(stream, named)
	case err != nil:
		return connect.NewError(connect.CodePermissionDenied, named+" leads out of the folder icebath saved it in, so it was not read.")
	case !checked.Mode().IsRegular():
		return connect.NewError(connect.CodePermissionDenied, named+" is no longer the file icebath saved, so it was not read.")
	}
	file, err := folder.OpenFile(rel, readFlags, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return expired(stream, named)
	case err != nil:
		return connect.NewError(connect.CodePermissionDenied, named+" could not be opened in the folder icebath saved it in: "+err.Error()+".")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(checked, opened) {
		return connect.NewError(connect.CodePermissionDenied, named+" changed while it was opened, so it was not read.")
	}
	return send(ctx, file, opened.Size(), request, stream)
}

// fromSandbox streams named, a file in the private results folder of the session's sandbox, through a copy on this computer that is
// removed once it is sent.
func fromSandbox(ctx context.Context, cfg *config.Config, sandbox tools.Sandbox, named string, request *toolsv1.SavedRequest,
	stream toolsv1connect.ToolServiceSavedServerStream) error {
	scratch := terminal.Scratch(cfg.ProfileDir(cfg.Profile()))
	if scratch == "" {
		return connect.NewError(connect.CodeUnavailable, "The scratch folder of profile "+cfg.Profile()+" could not be made, so "+named+
			" could not be copied out of the sandbox.")
	}
	copied, err := os.CreateTemp(scratch, "icebath-saved-*")
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, "A copy of "+named+" could not be made: "+err.Error()+".")
	}
	local := copied.Name()
	copied.Close()
	defer os.Remove(local)
	if err := sandbox.Fetch(ctx, named, local, sandboxMost); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return expired(stream, named)
		}
		return connect.NewError(connect.CodeFailedPrecondition, named+" could not be read from the sandbox: "+strings.TrimSuffix(err.Error(),
			".")+".")
	}
	file, err := os.Open(local)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, "The copy of "+named+" could not be opened: "+err.Error()+".")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, "The copy of "+named+" could not be read: "+err.Error()+".")
	}
	return send(ctx, file, info.Size(), request, stream)
}

// expired answers a saved file that is no longer there with the one message that says so.
func expired(stream toolsv1connect.ToolServiceSavedServerStream, named string) error {
	return stream.Send(&toolsv1.SavedResponse{Expired: cmp.Or(tools.Expired(named), gone), Done: true})
}

// send streams file, of size bytes, from the request's offset to its limit or the end, in parts of at most savedChunk bytes. Every
// part is a new slice, so a part already handed to the stream is never written again.
func send(ctx context.Context, file io.ReaderAt, size int64, request *toolsv1.SavedRequest,
	stream toolsv1connect.ToolServiceSavedServerStream) error {
	head := make([]byte, min(size, sniffed))
	n, err := file.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return connect.NewError(connect.CodeUnavailable, "The saved file could not be read: "+err.Error()+".")
	}
	kind := http.DetectContentType(head[:n])
	at := min(request.GetOffset(), size)
	end := size
	if limit := request.GetLimit(); limit > 0 && limit < end-at {
		end = at + limit
	}
	if at == end {
		return stream.Send(&toolsv1.SavedResponse{Offset: at, Size: size, MimeType: kind, Done: true})
	}
	for at < end {
		if err := ctx.Err(); err != nil {
			return err
		}
		part := make([]byte, min(int64(savedChunk), end-at))
		read, err := file.ReadAt(part, at)
		if read == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				// The file shrank while it was read: what it holds now has all been sent.
				return stream.Send(&toolsv1.SavedResponse{Offset: at, Size: at, MimeType: kind, Done: true})
			}
			return connect.NewError(connect.CodeUnavailable, "The saved file could not be read: "+err.Error()+".")
		}
		done := at+int64(read) >= end
		if err := stream.Send(&toolsv1.SavedResponse{Data: part[:read], Offset: at, Size: size, MimeType: kind, Done: done}); err != nil {
			return err
		}
		at += int64(read)
	}
	return nil
}
