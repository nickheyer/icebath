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

// Most bytes of a file a program is handed or may write through icebath
const fileLimit = 8 << 20

// The file a program names, as it is on this computer once every link in the path is followed. A program reads and writes only inside
// the folder its session works in, by full paths
func within(named, dir string) (string, error) {
	if strings.TrimSpace(named) == "" || !filepath.IsAbs(filepath.Clean(named)) {
		return "", acp.InvalidParams("The path of a file must be a full path.")
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", acp.InternalError("The folder of the session can't be read: " + err.Error())
	}
	// A file to be written need not be there yet, so the folders above it are what is followed
	path, rest := filepath.Clean(named), ""
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			path = filepath.Join(resolved, rest)
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || path == filepath.Dir(path) {
			return "", acp.InvalidParams("The path can't be read: " + err.Error())
		}
		path, rest = filepath.Dir(path), filepath.Join(filepath.Base(path), rest)
	}
	if inside, err := filepath.Rel(root, path); err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return "", acp.InvalidParams("The path " + path + " is outside the folder of the session, " + root + ".")
	}
	return path, nil
}

// Folders of icebath's own as this computer has them, whose files hold its keys
func ownFolders(cfg *config.Config) []string {
	return []string{fsx.Resolved(cfg.ProfileDir(cfg.Profile())), fsx.Resolved(cfg.Dir())}
}

// Text of a file a program reads, as the model reads it through the file tools: what the vault filled for the profile taken out, and the
// secrets masked where the profile hides them, always in a file of icebath's own that holds them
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

// Hands a program the text of a file of the session's folder, from a line on and for so many lines when it says so, its secrets masked
// as the model's reads mask them. A file that is not there reads as nothing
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
		return nil, acp.InvalidParams(path + " is a folder.")
	case info.Size() > fileLimit:
		return nil, acp.InvalidParams(path + " is too large to hand over whole.")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, acp.InternalError(err.Error())
	}
	if !utf8.Valid(data) {
		return nil, acp.InvalidParams(path + " holds no text.")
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

// Writes the text a program hands over into a file of the session's folder, making the folders above it. A file that is there keeps
// the line ends of Windows and the mark of its encoding where it had them, which what the program read of it left out
func writeFile(cfg *config.Config, toolset *tools.Registry, dir string, request acp.WriteTextFileRequest) error {
	path, err := within(request.Path, dir)
	if err != nil {
		return err
	}
	if len(request.Content) > fileLimit {
		return acp.InvalidParams("The text is too large to write at once.")
	}
	if toolset != nil {
		if refusal := toolset.Unwritable(cfg, path); refusal != "" {
			return acp.InvalidParams(refusal)
		}
	}
	content, mode := request.Content, fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return acp.InvalidParams(path + " is a folder.")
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
