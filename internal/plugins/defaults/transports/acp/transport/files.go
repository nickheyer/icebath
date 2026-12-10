package transport

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// fileLimit caps the size of files read or written via ACP.
const fileLimit = 8 << 20

// within resolves symlinks in named and verifies that the target stays inside the session directory dir.
func within(named, dir string) (string, error) {
	if strings.TrimSpace(named) == "" || !filepath.IsAbs(filepath.Clean(named)) {
		return "", acp.InvalidParams("File path must be absolute.")
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", acp.InternalError("Failed to resolve session directory: " + err.Error())
	}
	// Target files may not exist yet, so resolve the deepest existing ancestor directory.
	path, rest := filepath.Clean(named), ""
	for {
		resolved, err := filepath.EvalSymlinks(path)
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

// writeFile writes text to a file within dir, creating parent directories and preserving any existing CRLF line endings or UTF-8 BOM.
func writeFile(cfg *config.Config, toolset *tools.Registry, dir string, request acp.WriteTextFileRequest) error {
	path, err := within(request.Path, dir)
	if err != nil {
		return err
	}
	if len(request.Content) > fileLimit {
		return acp.InvalidParams("Content exceeds the file size limit.")
	}
	if toolset != nil {
		if refusal := toolset.Unwritable(cfg, path); refusal != "" {
			return acp.InvalidParams(refusal)
		}
	}
	content, mode := request.Content, fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return acp.InvalidParams(path + " is a directory.")
		}
		mode = info.Mode().Perm()
		if info.Size() <= fileLimit {
			if was, err := os.ReadFile(path); err == nil {
				mark := string(rune(0xFEFF))
				if strings.Contains(string(was), "\r\n") && !strings.Contains(content, "\r\n") {
					content = strings.ReplaceAll(content, "\n", "\r\n")
				}
				if strings.HasPrefix(string(was), mark) && !strings.HasPrefix(content, mark) {
					content = mark + content
				}
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return acp.InternalError(err.Error())
	}
	if err := fsx.Write(path, []byte(content), mode); err != nil {
		return acp.InternalError(err.Error())
	}
	return nil
}
