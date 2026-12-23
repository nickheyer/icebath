package server

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	workspacev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/workspace/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/workspace/v1/workspacev1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Streaming settings: chunks read on this computer and through a terminal environment, where each chunk is one remote command.
const (
	hostChunk  = 256 << 10
	shellChunk = 1 << 20
	// factsMost bounds the remembered environments; past it they are forgotten and probed again.
	factsMost = 512
)

// stagedDirs are the profile folders that hold the copies attached files are staged as (agent plugin, attached.go). A staged copy
// lives on this computer even when the workspace is elsewhere, so it is read here, and it is the one part of icebath's data folder
// workspace files may read.
var stagedDirs = []string{"attachments", "images/attached", "images/pages"}

type service struct {
	config   *config.Config
	sessions *sessions.Registry
	terminal *terminal.Terminal
	// guards holds the read and write guards file tools honor.
	guards *tools.Registry

	mu    sync.Mutex
	known map[string]*facts
	// Answers of the Rename requests that carried a request ID
	renamed server.Receipts[*workspacev1.RenameResponse]
}

// facts is what is remembered about one terminal environment: its home folder and whether rename works there.
type facts struct {
	env  terminal.Environment
	user string

	mu      sync.Mutex
	renamed *bool
}

func (f *facts) renamesKnown() (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renamed == nil {
		return false, false
	}
	return *f.renamed, true
}

func (f *facts) setRenames(works bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renamed = &works
}

// Register registers the workspace file service. stores holds the sessions a scope names, host is the terminal whose environments
// hold the files and guards the registry of read and write guards.
func Register(registry *server.Registry, cfg *config.Config, stores *sessions.Registry, host *terminal.Terminal, guards *tools.Registry) {
	registry.Register(&service{config: cfg, sessions: stores, terminal: host, guards: guards, known: map[string]*facts{}})
}

func (s *service) Mount(services *connect.Server) {
	workspacev1connect.RegisterWorkspaceServiceHandler(services, s)
}

// statusOf returns the Connect status a client branches on for a workspace failure code. codeBroken and any code outside the set map
// to unavailable, the status failed also gives errors that are not workspace failures.
func statusOf(code string) connect.Code {
	switch code {
	case codeMissing:
		return connect.CodeNotFound
	case codeNotFolder, codeNotFile, codeInvalid:
		return connect.CodeInvalidArgument
	case codeDenied:
		return connect.CodePermissionDenied
	case codeTooBig:
		return connect.CodeResourceExhausted
	case codeTaken:
		return connect.CodeAlreadyExists
	case codeUnsupported:
		return connect.CodeFailedPrecondition
	}
	return connect.CodeUnavailable
}

// failed converts a workspace error into a Connect error.
func failed(err error) error {
	if found, ok := err.(*fsError); ok {
		return connect.NewError(statusOf(found.code), found.text)
	}
	if connected, ok := err.(*connect.Error); ok {
		return connected
	}
	return connect.NewError(connect.CodeUnavailable, failure(codeBroken, "").text)
}

// opened is a workspace ready for one request: its profile, the files, the lease that keeps its environment alive and the limits of
// what the caller may reach there.
type opened struct {
	cfg   *config.Config
	files place
	lease *terminal.Lease
	// staged lists host directories containing staged attachment copies for this profile (symlinks resolved).
	staged []string
	// here is true when the files live on the local host, so icebath's data directory and local tool guards apply.
	here bool
	// trusted is set for local clients acting on a local profile (interactive host user), allowing writes that remote callers cannot make.
	trusted bool
	// data is icebath's data directory (symlink-resolved locally, or its expected path under the remote workspace user's home).
	data string
	// root and real confine paths to the session's workspace directory (raw and symlink-resolved), or empty when unconstrained.
	root, real string
}

func (o *opened) close() {
	if o.lease != nil {
		o.lease.Release()
	}
}

// session returns the session id names, refusing one that does not belong to cfg's profile.
func (s *service) session(ctx context.Context, cfg *config.Config, id string) (*sessionsv1.Session, error) {
	store, err := s.sessions.Of(cfg)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "The sessions of profile "+cfg.Profile()+" could not be read. "+
			strs.Full(err.Error()))
	}
	found, err := store.Get(ctx, id)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, connect.NewError(connect.CodeUnavailable, "The session could not be read. "+strs.Full(err.Error()))
	case err != nil || found.GetProfile() != cfg.Profile():
		return nil, connect.NewError(connect.CodeNotFound, "Session "+id+" does not exist in profile "+cfg.Profile()+".")
	}
	return found, nil
}

// open resolves scope to its profile and workspace. A session's workspace runs in the session's terminal environment, settings and
// folder; with no session, folder names the workspace in the profile's terminal, which only a caller on this computer may do for a
// profile that runs here. A caller on another computer, or a hosted profile, reaches files on this computer only inside a session's
// workspace folder.
func (s *service) open(ctx context.Context, scope *workspacev1.Scope) (*opened, error) {
	cfg, err := server.Profile(ctx, s.config, scope.GetProfile())
	if err != nil {
		return nil, err
	}
	if s.terminal == nil {
		return nil, connect.NewError(connect.CodeUnavailable, "No terminal is available, so the workspace files cannot be reached.")
	}
	settings, id, folder := cfg, strings.TrimSpace(scope.GetSessionId()), strings.TrimSpace(scope.GetFolder())
	if id != "" {
		found, err := s.session(ctx, cfg, id)
		if err != nil {
			return nil, err
		}
		settings, folder = sessions.Settings(cfg, found), found.GetDirectory()
	}
	_, hosted := terminal.Hosted(settings)
	trusted := server.Local(ctx) && !hosted
	if id == "" && folder != "" && !trusted {
		return nil, connect.NewError(connect.CodePermissionDenied, "A folder can be named only from a client on the computer that runs "+
			"icebath, for a profile that runs there. Name a session instead.")
	}
	lease, err := s.terminal.Acquire(ctx, settings, id, folder)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "The workspace could not be opened. "+strs.Full(err.Error()))
	}
	out := &opened{cfg: settings, lease: lease, here: lease.Env.HostFiles() || !lease.Backend.Remote && !lease.Backend.Container,
		trusted: trusted}
	for _, dir := range stagedDirs {
		out.staged = append(out.staged, fsx.Resolved(filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(dir))))
	}
	dir := lease.Folder(folder)
	if lease.Env.HostFiles() {
		user, _ := os.UserHomeDir()
		if !filepath.IsAbs(dir) {
			dir, _ = filepath.Abs(dir)
		}
		out.files = &hostPlace{dir: filepath.Clean(dir), user: user}
	} else {
		known := s.factsFor(ctx, lease)
		if !strings.HasPrefix(dir, "/") {
			dir = path.Join(cmp.Or(known.user, "/"), dir)
		}
		out.files = &shellPlace{env: lease.Env, dir: path.Clean(dir), user: known.user, facts: known}
	}
	if out.here {
		out.data = fsx.Resolved(s.config.Dir())
	} else {
		hostHome, _ := os.UserHomeDir()
		out.data = dataOff(s.config.Dir(), hostHome, out.files.home())
	}
	if !trusted {
		if id == "" {
			out.close()
			return nil, connect.NewError(connect.CodePermissionDenied, "Files on the computer that runs icebath can be reached from "+
				"another computer, or for a hosted profile, only inside a session's workspace. Name a session.")
		}
		out.root = out.files.folder()
		if out.real = out.files.resolve(ctx, out.root); out.root == "" || out.real == "" || isRoot(out.real, out.files.local()) {
			out.close()
			return nil, connect.NewError(connect.CodePermissionDenied, "The session's workspace is the whole file system, so its files "+
				"can be reached only from a client on the computer that runs icebath.")
		}
	}
	return out, nil
}

// isRoot reports whether p is the root of its file system.
func isRoot(p string, local bool) bool {
	if local {
		return filepath.Dir(p) == p
	}
	return p == "/"
}

// factsFor returns what is remembered about the lease's environment, learning its home folder the first time.
func (s *service) factsFor(ctx context.Context, lease *terminal.Lease) *facts {
	s.mu.Lock()
	known := s.known[lease.Key]
	if known != nil && known.env == lease.Env {
		s.mu.Unlock()
		return known
	}
	s.mu.Unlock()
	user := lease.Env.SandboxHome()
	if user == "" {
		probe := &shellPlace{env: lease.Env}
		if result, err := probe.run(ctx, `printf '%s' "$HOME"`, nil, probeTimeout); err == nil && result.Code == 0 {
			user = strings.TrimSpace(result.Output)
		}
	}
	known = &facts{env: lease.Env, user: path.Clean(cmp.Or(user, "/"))}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.known) >= factsMost {
		clear(s.known)
	}
	s.known[lease.Key] = known
	return known
}

// stagedCopy reports whether resolved, a path on this computer with links resolved, is a staged attachment copy of the profile.
func (o *opened) stagedCopy(resolved string) bool {
	return slices.ContainsFunc(o.staged, func(dir string) bool { return fsx.Below(resolved, dir) })
}

// reader returns the files that serve path for reading: this computer's for a staged attachment copy of the profile, else the
// workspace's. A link inside the staging folders that leads elsewhere is not a staged copy.
func (o *opened) reader(raw string) (place, string, error) {
	if filepath.IsAbs(raw) {
		if candidate := fsx.Resolved(filepath.Clean(raw)); o.stagedCopy(candidate) {
			return &hostPlace{dir: filepath.Dir(candidate)}, candidate, nil
		}
	}
	normalized, err := o.files.normalize(raw)
	return o.files, normalized, err
}

// reach refuses a path the caller may not touch in files: outside the workspace folder a confined caller is held to, inside
// icebath's own data folder (a staged attachment copy is readable), a credential file or folder, a Windows device or stream, or one
// the tool read or write guards protect. raw is the path as normalized and resolved the same path with links resolved, which the
// remote scripts report and this computer resolves.
func (s *service) reach(ctx context.Context, o *opened, files place, raw, resolved string, write bool) error {
	local := files.local()
	if resolved == "" {
		// Every caller is judged by where the path leads as well as by its name, so a link never carries a read, write or rename to
		// credentials, a startup file or an account file.
		resolved = files.resolve(ctx, raw)
		if resolved == "" {
			return failure(codeDenied, "That path could not be resolved safely.")
		}
	}
	if local && o.stagedCopy(resolved) {
		if write {
			return failure(codeDenied, "Staged attachment copies cannot be changed.")
		}
		return nil
	}
	if local {
		for _, p := range []string{raw, resolved} {
			if why := device(p); why != "" {
				return failure(codeInvalid, why)
			}
		}
	}
	if o.root != "" && (!inside(raw, o.root, local) || !inside(resolved, o.real, local)) {
		return failure(codeDenied, "That path is outside the session's workspace folder.")
	}
	if o.data != "" && (inside(raw, o.data, local) || inside(resolved, o.data, local)) {
		return failure(codeDenied, "Cannot access icebath's data folder through the workspace API.")
	}
	if secrets := o.cfg.Secrets(); secrets.Marked(raw) || secrets.Marked(resolved) {
		return failure(codeDenied, "Cannot access credential files through the workspace API.")
	}
	if !o.here {
		switch home := files.home(); {
		case !write:
		case system(raw) || system(resolved):
			return failure(codeDenied, "Cannot modify system account or privilege files through the workspace API.")
		case !o.trusted && (guarded(raw, home) || guarded(resolved, home)):
			return failure(codeDenied, "Shell startup files can only be modified by a local client for a local profile.")
		}
		return nil
	}
	// Trusted local clients may edit instruction, startup, and auto-run files directly, while untrusted callers fail unprompted checks.
	refuses := s.guards.Unreadable
	switch {
	case write && o.trusted:
		refuses = s.guards.Unwritable
	case write:
		refuses = s.guards.Unprompted
	}
	for _, p := range []string{raw, resolved} {
		if refusal := refuses(o.cfg, p); refusal != "" {
			return failure(codeDenied, refusal)
		}
	}
	return nil
}

// inside reports whether p is root or lies beneath it.
func inside(p, root string, local bool) bool {
	if local {
		return fsx.Within(filepath.Clean(p), filepath.Clean(root))
	}
	return under(path.Clean(p), path.Clean(root))
}

// Where describes the workspace a scope names.
func (s *service) Where(ctx context.Context, request *workspacev1.WhereRequest) (*workspacev1.WhereResponse, error) {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	defer o.close()
	return &workspacev1.WhereResponse{Folder: o.files.folder(), Home: o.files.home(), Terminal: o.lease.Backend.Name,
		Local: o.files.local(), Renames: o.files.renames(ctx)}, nil
}

// List lists a folder's entries, folders first, leaving out credential files and folders and icebath's own data folder.
func (s *service) List(ctx context.Context, request *workspacev1.ListRequest) (*workspacev1.ListResponse, error) {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	defer o.close()
	dir, err := o.files.normalize(request.GetPath())
	if err != nil {
		return nil, failed(err)
	}
	if err := s.reach(ctx, o, o.files, dir, "", false); err != nil {
		return nil, failed(err)
	}
	entries, err := o.files.list(ctx, dir)
	if err != nil {
		return nil, failed(err)
	}
	local := o.files.local()
	out := &workspacev1.ListResponse{Path: dir}
	secrets := o.cfg.Secrets()
	for _, e := range sorted(entries, request.GetHidden()) {
		if secrets.Marked(e.path) || o.data != "" && inside(e.path, o.data, local) {
			continue
		}
		out.Entries = append(out.Entries, &workspacev1.Entry{Name: e.name, Path: e.path, Folder: e.folder})
	}
	return out, nil
}

// readable opens a regular file for reading: it checks the path as named, resolves it, and checks what it resolves to, so a link
// never leads a read where the caller may not go.
func (s *service) readable(ctx context.Context, o *opened, raw string) (place, string, string, int64, string, error) {
	files, file, err := o.reader(raw)
	if err != nil {
		return nil, "", "", 0, "", err
	}
	if err := s.reach(ctx, o, files, file, "", false); err != nil {
		return nil, "", "", 0, "", err
	}
	resolved, size, stamp, err := files.probe(ctx, file)
	if err != nil {
		return nil, "", "", 0, "", err
	}
	if err := s.reach(ctx, o, files, file, resolved, false); err != nil {
		return nil, "", "", 0, "", err
	}
	return files, file, resolved, size, stamp, nil
}

// Read reads a regular file, refusing files past the size limit.
func (s *service) Read(ctx context.Context, request *workspacev1.ReadRequest) (*workspacev1.ReadResponse, error) {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	defer o.close()
	files, file, resolved, _, _, err := s.readable(ctx, o, request.GetPath())
	if err != nil {
		return nil, failed(err)
	}
	most := int64(readDefault)
	if asked := request.GetMaxBytes(); asked > 0 {
		most = min(asked, readMost)
	}
	limit := int64(-1)
	if request.Limit != nil {
		limit = max(request.GetLimit(), 0)
	}
	data, size, _, err := files.read(ctx, resolved, most, limit)
	if err != nil {
		return nil, failed(err)
	}
	return &workspacev1.ReadResponse{Path: file, Data: data, Size: size}, nil
}

// Stream sends a regular file, or one byte range of it, in chunks.
func (s *service) Stream(ctx context.Context, request *workspacev1.StreamRequest, stream workspacev1connect.WorkspaceServiceStreamServerStream) error {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return err
	}
	defer o.close()
	files, _, resolved, size, _, err := s.readable(ctx, o, request.GetPath())
	if err != nil {
		return failed(err)
	}
	offset := request.GetOffset()
	if offset < 0 || offset > size {
		return connect.NewError(connect.CodeOutOfRange, "The offset is outside the file.")
	}
	end := size
	if request.Length != nil {
		if request.GetLength() < 0 {
			return connect.NewError(connect.CodeInvalidArgument, "The length cannot be negative.")
		}
		end = min(size, offset+request.GetLength())
	}
	step := int64(hostChunk)
	if !files.local() {
		step = shellChunk
	}
	first := true
	for at := offset; at < end || first; {
		want := min(step, end-at)
		var data []byte
		if want > 0 {
			if data, err = files.chunk(ctx, resolved, at, want); err != nil {
				return failed(err)
			}
		}
		message := &workspacev1.StreamResponse{Chunk: data}
		if first {
			message.Path, message.Size, first = resolved, size, false
		}
		if err := stream.Send(message); err != nil {
			return err
		}
		if len(data) == 0 {
			// The file shrank under the stream; what is left was sent.
			return nil
		}
		at += int64(len(data))
	}
	return nil
}

// Stat resolves a regular file and reports its size and change stamp.
func (s *service) Stat(ctx context.Context, request *workspacev1.StatRequest) (*workspacev1.StatResponse, error) {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	defer o.close()
	_, _, resolved, size, stamp, err := s.readable(ctx, o, request.GetPath())
	if err != nil {
		return nil, failed(err)
	}
	return &workspacev1.StatResponse{Path: resolved, Size: size, Stamp: stamp}, nil
}

// Write replaces a file's text atomically. The path and the place its folder's links lead to pass the same checks as a read and the
// tool write guards.
func (s *service) Write(ctx context.Context, request *workspacev1.WriteRequest) (*workspacev1.WriteResponse, error) {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	defer o.close()
	file, err := o.files.normalize(request.GetPath())
	if err != nil {
		return nil, failed(err)
	}
	resolved := o.files.resolve(ctx, file)
	if resolved == "" {
		return nil, failed(failure(codeDenied, "That path could not be resolved safely."))
	}
	if err := s.reach(ctx, o, o.files, file, resolved, true); err != nil {
		return nil, failed(err)
	}
	if _, size, err := o.files.write(ctx, resolved, request.GetText()); err != nil {
		return nil, failed(err)
	} else {
		return &workspacev1.WriteResponse{Path: file, Size: size}, nil
	}
}

// Rename renames a file or folder within its parent folder. Every entry it moves, under its old and new path and where its folder's
// links lead, passes the write checks, and the root, the workspace user's home, icebath's data folder and the folders above them are
// never renamed.
func (s *service) Rename(ctx context.Context, request *workspacev1.RenameRequest) (*workspacev1.RenameResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetScope().GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	scope := strings.Join([]string{cfg.Profile(), request.GetScope().GetSessionId(), request.GetScope().GetFolder(), request.GetPath(),
		request.GetName()}, "\x00")
	return s.renamed.Once(ctx, scope, id, func() (*workspacev1.RenameResponse, error) {
		if id != "" {
			// The first request finishes the rename it started when its caller goes away, so a repeat reads the new path.
			return s.rename(context.WithoutCancel(ctx), request)
		}
		return s.rename(ctx, request)
	})
}

// rename renames the file or folder request names within its parent folder, as Rename describes.
func (s *service) rename(ctx context.Context, request *workspacev1.RenameRequest) (*workspacev1.RenameResponse, error) {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	defer o.close()
	name, err := checkName(request.GetName())
	if err != nil {
		return nil, failed(err)
	}
	source, err := renameSource(o.files, request.GetPath())
	if err != nil {
		return nil, failed(err)
	}
	local := o.files.local()
	join, base, dirOf := filepath.Join, filepath.Base, filepath.Dir
	if !local {
		join, base, dirOf = path.Join, path.Base, path.Dir
	}
	destination := join(dirOf(source), name)
	parent := dirOf(source)
	real := o.files.resolve(ctx, parent)
	if real == "" {
		return nil, failed(failure(codeDenied, "That path could not be resolved safely."))
	}
	for _, protected := range []string{o.files.home(), o.data} {
		if protected == "" {
			continue
		}
		for _, p := range []string{source, destination, join(real, base(source)), join(real, name)} {
			if within(protected, p, local) {
				return nil, connect.NewError(connect.CodeInvalidArgument, "That folder holds the home folder or icebath's own files, so "+
					"it cannot be renamed.")
			}
		}
	}
	if !o.files.isLink(ctx, source) {
		if err := s.reach(ctx, o, o.files, source, "", true); err != nil {
			return nil, failed(err)
		}
	}
	if err := s.reach(ctx, o, o.files, source, join(real, base(source)), true); err != nil {
		return nil, failed(err)
	}
	// The footprint walk also proves the source exists, so renaming a missing entry to its own name still fails.
	moved, err := o.files.footprint(ctx, source)
	if err != nil {
		return nil, failed(err)
	}
	// Each moved entry is checked under the resolved parent folder, not at its symlink target.
	for _, entry := range moved {
		mapped := destination
		if entry != source {
			mapped = destination + entry[len(source):]
		}
		if err := s.reach(ctx, o, o.files, entry, join(real, entry[len(parent):]), true); err != nil {
			return nil, failed(err)
		}
		if err := s.reach(ctx, o, o.files, mapped, join(real, mapped[len(parent):]), true); err != nil {
			return nil, failed(err)
		}
	}
	if base(source) == name {
		return &workspacev1.RenameResponse{Path: source}, nil
	}
	if err := o.files.rename(ctx, source, destination); err != nil {
		return nil, failed(err)
	}
	return &workspacev1.RenameResponse{Path: destination}, nil
}

// renameSource checks a rename's source path: absolute, free of "." and ".." segments, and not a root.
func renameSource(files place, raw string) (string, error) {
	if strings.ContainsRune(raw, 0) || strings.TrimSpace(raw) == "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "file:") ||
		dotted(raw) {
		return "", failure(codeInvalid, "")
	}
	if files.local() {
		if !filepath.IsAbs(raw) {
			return "", failure(codeInvalid, "The path to rename must be absolute.")
		}
		cleaned := filepath.Clean(raw)
		if cleaned == filepath.Dir(cleaned) {
			return "", failure(codeInvalid, "The root folder cannot be renamed.")
		}
		return cleaned, nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", failure(codeInvalid, "The path to rename must be absolute.")
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" {
		return "", failure(codeInvalid, "The root folder cannot be renamed.")
	}
	return cleaned, nil
}

// within reports whether protected is p or lies beneath it, so renaming p would move protected.
func within(protected, p string, local bool) bool {
	if local {
		return fsx.Within(filepath.Clean(protected), filepath.Clean(p))
	}
	protected, p = path.Clean(protected), path.Clean(p)
	return protected == p || strings.HasPrefix(protected, strings.TrimSuffix(p, "/")+"/")
}

// Git finds the repository holding a path and its current branch. A confined caller learns only of a repository inside the
// workspace folder. The branch is read from the repository's HEAD file, so no git command runs and nothing the repository's
// configuration names is started.
func (s *service) Git(ctx context.Context, request *workspacev1.GitRequest) (*workspacev1.GitResponse, error) {
	o, err := s.open(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	defer o.close()
	target, err := o.files.normalize(request.GetPath())
	if err != nil {
		return nil, failed(err)
	}
	if err := s.reach(ctx, o, o.files, target, "", false); err != nil {
		return nil, failed(err)
	}
	root := o.files.gitRoot(ctx, target)
	if root == "" || s.reach(ctx, o, o.files, root, "", false) != nil {
		return &workspacev1.GitResponse{}, nil
	}
	return &workspacev1.GitResponse{Root: root, Branch: branchOf(o.files.gitHead(ctx, root))}, nil
}

// branchOf returns the branch a HEAD file names, or "" when HEAD is detached or unreadable.
func branchOf(head string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(head), "\n")
	ref, ok := strings.CutPrefix(strings.TrimSpace(line), "ref:")
	if !ok {
		return ""
	}
	branch, ok := strings.CutPrefix(strings.TrimSpace(ref), "refs/heads/")
	if !ok {
		return ""
	}
	return branch
}
