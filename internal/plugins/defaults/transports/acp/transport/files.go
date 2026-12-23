package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// fileLimit caps the size of files read or written via ACP.
const fileLimit = 8 << 20

// within resolves symlinks in named and verifies that the target stays inside the session directory dir.
func within(named, dir string) (string, error) {
	if strings.TrimSpace(named) == "" || !filepath.IsAbs(filepath.Clean(named)) {
		return "", acp.InvalidParams("File path must be absolute.")
	}
	root, err := fsx.Real(dir)
	if err != nil {
		return "", acp.InternalError("Failed to resolve session directory: " + err.Error())
	}
	// Target files may not exist yet, so resolve the deepest existing ancestor directory.
	path, rest := filepath.Clean(named), ""
	for {
		resolved, err := fsx.Real(path)
		if err == nil {
			path = filepath.Join(resolved, rest)
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || path == filepath.Dir(path) {
			return "", acp.InvalidParams("Failed to resolve path: " + err.Error())
		}
		path, rest = filepath.Dir(path), filepath.Join(filepath.Base(path), rest)
	}
	if inside, err := filepath.Rel(root, path); err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return "", acp.InvalidParams("Path " + path + " is outside the session directory " + root + ".")
	}
	return path, nil
}

// ownFolders returns the resolved icebath profile and config directories that store credentials.
func ownFolders(cfg *config.Config) []string {
	return []string{fsx.Resolved(cfg.ProfileDir(cfg.Profile())), fsx.Resolved(cfg.Dir())}
}

// masked strips resolved vault values and redacts secrets when configured or when reading icebath's own files.
func masked(cfg *config.Config, path, text string) string {
	text = redact.Filled(cfg.Profile(), text)
	folders := ownFolders(cfg)
	secret := redact.SecretFile(path, folders, fsx.Within)
	own := secret && slices.ContainsFunc(folders, func(folder string) bool { return fsx.Within(path, folder) })
	if !own && !cfg.GetBool(toolsconfig.RedactSecrets) {
		return text
	}
	return redact.File(text, secret)
}

// readFile reads a text file within dir (returning empty content if missing) and applies secret masking.
func readFile(cfg *config.Config, toolset *tools.Registry, dir string, request acp.ReadTextFileRequest) (*acp.ReadTextFileResponse, error) {
	path, err := within(request.Path, dir)
	if err != nil {
		return nil, err
	}
	if toolset != nil {
		if refusal := toolset.Unreadable(cfg, path); refusal != "" {
			return nil, acp.InvalidParams(refusal)
		}
	}
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &acp.ReadTextFileResponse{}, nil
	case err != nil:
		return nil, acp.InternalError(err.Error())
	case info.IsDir():
		return nil, acp.InvalidParams(path + " is a directory.")
	case info.Size() > fileLimit:
		return nil, acp.InvalidParams(path + " exceeds the file size limit.")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, acp.InternalError(err.Error())
	}
	if !utf8.Valid(data) {
		return nil, acp.InvalidParams(path + " is not valid UTF-8 text.")
	}
	text := strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(string(data), string(rune(0xFEFF))), "\r\n", "\n"), "\r", "\n")
	if request.Line != nil && *request.Line > 1 || request.Limit != nil && *request.Limit > 0 {
		lines := strings.SplitAfter(text, "\n")
		from := 0
		if request.Line != nil && *request.Line > 1 {
			from = min(*request.Line-1, len(lines))
		}
		to := len(lines)
		if request.Limit != nil && *request.Limit > 0 {
			to = min(from+*request.Limit, len(lines))
		}
		text = strings.Join(lines[from:to], "")
	}
	return &acp.ReadTextFileResponse{Content: masked(cfg, path, text)}, nil
}

// editRisk matches the approval key used by icebath's built-in file tools.
const editRisk = "file_edit"

// guardedFileName reports whether name is a sensitive filename that always requires approval when edit approval is enabled.
func guardedFileName(name string) bool {
	switch name {
	case ".env", ".env.local", ".env.production", "id_rsa", "id_ed25519":
		return true
	}
	return false
}

// guardedPath reports whether modifying path always requires edit approval (.git, .ssh, or sensitive filenames).
func guardedPath(path string) bool {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if lower := strings.ToLower(part); lower == ".git" || lower == ".ssh" {
			return true
		}
	}
	return guardedFileName(strings.ToLower(parts[len(parts)-1]))
}

// needsEditApproval reports whether writing path within the session directory requires user approval under cfg.
func (s *session) needsEditApproval(path string) bool {
	switch s.cfg.GetString(toolsconfig.EditApproval) {
	case toolsconfig.EditsAsk:
		return true
	case toolsconfig.EditsWorkspace, toolsconfig.EditsSession:
		// within already verified path is inside s.l.dir, so only sensitive paths still prompt here.
		return guardedPath(path)
	}
	return false
}

// shownPath formats path relative to dir when inside it, or returns path as-is.
func shownPath(path, dir string) string {
	if root, err := fsx.Real(dir); err == nil {
		if rel, err := filepath.Rel(root, path); err == nil && rel != "" && rel != "." &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel
		}
	}
	return path
}

// fileSnapshot records on-disk file state before an approval prompt so concurrent changes invalidate the write.
type fileSnapshot struct {
	existed bool
	mode    fs.FileMode
	size    int64
	text    *string
	raw     []byte
	sum     [sha256.Size]byte
	hasSum  bool
}

// captureFile inspects path on disk for diff previews and TOCTOU comparison.
func captureFile(path string) (fileSnapshot, error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fileSnapshot{mode: 0o644}, nil
	case err != nil:
		return fileSnapshot{}, acp.InternalError(err.Error())
	case info.IsDir():
		return fileSnapshot{}, acp.InvalidParams(path + " is a directory.")
	}
	snap := fileSnapshot{existed: true, mode: info.Mode().Perm(), size: info.Size()}
	if info.Size() <= fileLimit {
		data, err := os.ReadFile(path)
		if err != nil {
			return fileSnapshot{}, acp.InternalError(err.Error())
		}
		snap.raw = data
		snap.sum = sha256.Sum256(data)
		snap.hasSum = true
		if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
			text := string(data)
			snap.text = &text
		} else {
			note := "(a " + strs.Size(float64(info.Size())) + " binary file)"
			snap.text = &note
		}
	}
	return snap, nil
}

// sameSnapshot reports whether two snapshots reflect identical on-disk content.
func sameSnapshot(a, b fileSnapshot) bool {
	if a.existed != b.existed || a.size != b.size || a.hasSum != b.hasSum {
		return false
	}
	if !a.existed {
		return true
	}
	if a.hasSum {
		return a.sum == b.sum
	}
	return true
}

// writeFile writes text to a file within the session directory, consulting approvals when edit approval requires it,
// creating parent directories, and preserving any existing CRLF line endings or UTF-8 BOM.
func (s *session) writeFile(ctx context.Context, request acp.WriteTextFileRequest) error {
	path, err := within(request.Path, s.l.dir)
	if err != nil {
		return err
	}
	if len(request.Content) > fileLimit {
		return acp.InvalidParams("Content exceeds the file size limit.")
	}
	if s.r.tools != nil {
		if refusal := s.r.tools.Unprompted(s.cfg, path); refusal != "" {
			return acp.InvalidParams(refusal)
		}
	}
	before, err := captureFile(path)
	if err != nil {
		return err
	}
	content := request.Content
	if before.existed && len(before.raw) > 0 {
		mark := string(rune(0xFEFF))
		was := string(before.raw)
		if strings.Contains(was, "\r\n") && !strings.Contains(content, "\r\n") {
			content = strings.ReplaceAll(content, "\n", "\r\n")
		}
		if strings.HasPrefix(was, mark) && !strings.HasPrefix(content, mark) {
			content = mark + content
		}
	}
	if before.existed && before.hasSum && bytes.Equal(before.raw, []byte(content)) {
		return nil
	}
	if s.needsEditApproval(path) {
		shown := shownPath(path, s.l.dir)
		if !s.canApprove() {
			return acp.InvalidParams("This session requires approval before modifying " + shown + ", and no approval handler is available.")
		}
		var preview string
		if before.text != nil {
			preview = diff.Files(*before.text, content, shown)
		} else {
			preview = diff.Files("", content, shown)
		}
		after := content
		edit := tools.Edit{Path: path, Before: before.text, After: &after}
		if _, err := s.approveAction(ctx, editRisk, "The agent wants to change "+shown+".", strings.TrimRight(preview, "\n"),
			[]tools.Edit{edit}, true); err != nil {
			if ctx.Err() != nil {
				return &acp.Error{Code: acp.CodeRequestCancelled, Message: "The file write was cancelled before approval finished."}
			}
			return acp.InvalidParams(err.Error())
		}
		// Re-verify containment and disk state after waiting on the user.
		path, err = within(request.Path, s.l.dir)
		if err != nil {
			return err
		}
		now, err := captureFile(path)
		if err != nil {
			return err
		}
		if !sameSnapshot(before, now) {
			return acp.InvalidParams(shown + " changed on disk during the approval prompt, so the file was not modified.")
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return acp.InternalError(err.Error())
	}
	if err := fsx.Write(path, []byte(content), before.mode); err != nil {
		return acp.InternalError(err.Error())
	}
	if s.r.tools != nil {
		s.r.tools.Outdated(s.cfg, s.sessionID, s.l.dir, []string{path})
	}
	return nil
}
