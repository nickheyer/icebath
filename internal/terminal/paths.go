package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// SandboxDir returns the configured sandbox directory and creates it if missing.
func SandboxDir(cfg *config.Config) (string, error) {
	dir := cfg.GetPath(terminalconfig.SandboxDir)
	return dir, os.MkdirAll(dir, 0o755)
}

// Characters disallowed in sandbox folder or container names.
var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// SafeName converts key into a valid sandbox name, appending a short digest when sanitized or truncated.
func SafeName(key string) string {
	if key == "" {
		return "default"
	}
	cleaned := unsafeName.ReplaceAllString(key, "_")
	if cleaned == key && len(key) <= 128 && key != "." && key != ".." && !strings.HasSuffix(key, ".") {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	stem := strings.Trim(cleaned[:min(len(cleaned), 128-12-1)], "._")
	if stem == "" {
		stem = "task"
	}
	return stem + "-" + hex.EncodeToString(sum[:])[:12]
}

// Matches Windows drive letter prefixes.
var windowsDrive = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// hostPath reports whether p looks like a host home or Windows drive path.
func hostPath(p string) bool {
	return strings.HasPrefix(p, "/Users/") || strings.HasPrefix(p, "/home/") || windowsDrive.MatchString(p)
}

// HostKey normalizes a host path for comparison, unifying slashes and drive letter case.
func HostKey(p string) string {
	text := strings.ReplaceAll(p, `\`, "/")
	if len(text) >= 2 && text[1] == ':' {
		text = strings.ToLower(text[:1]) + text[1:]
	}
	if len(text) > 3 {
		text = strings.TrimRight(text, "/")
	}
	return text
}

// TranslateMounted maps a host path under host to its sandbox path under mount, or returns empty.
func TranslateMounted(p, host, mount string) string {
	if p == "" || host == "" || mount == "" {
		return ""
	}
	key, root := HostKey(p), HostKey(host)
	if key == "" || root == "" {
		return ""
	}
	mount = strings.TrimRight(mount, "/")
	if mount == "" {
		mount = "/"
	}
	if key == root {
		return mount
	}
	prefix := strings.TrimSuffix(root, "/") + "/"
	if !strings.HasPrefix(key, prefix) {
		return ""
	}
	return mount + "/" + key[len(prefix):]
}

// Unmounted maps a sandbox path under mount back to its host path under host, or returns empty.
func Unmounted(p, host, mount string) string {
	mount = strings.TrimRight(mount, "/")
	if p == "" || host == "" || mount == "" {
		return ""
	}
	clean := path.Clean(filepath.ToSlash(p))
	if clean == mount {
		return host
	}
	if !strings.HasPrefix(clean, mount+"/") {
		return ""
	}
	return filepath.Join(host, filepath.FromSlash(clean[len(mount)+1:]))
}

// mountedHost reports whether cwd equals the mounted host directory.
func mountedHost(cwd, host string) bool {
	if cwd == "" || host == "" {
		return false
	}
	left, err1 := filepath.Abs(fsx.ExpandHome(cwd))
	right, err2 := filepath.Abs(fsx.ExpandHome(host))
	return err1 == nil && err2 == nil && filepath.Clean(left) == filepath.Clean(right)
}

// unusableInContainer reports whether cwd is a host or relative path invalid inside a container.
func unusableInContainer(cwd, host string) bool {
	if cwd == "" {
		return false
	}
	return mountedHost(cwd, host) || hostPath(cwd) || !path.IsAbs(cwd)
}

// inSandboxHome reports whether cwd is inside the sandbox's home directory.
func inSandboxHome(cwd string, e Environment) bool {
	home := e.SandboxHome()
	if home == "" || home == "/" || !path.IsAbs(home) || cwd == "" || !path.IsAbs(cwd) {
		return false
	}
	home, cwd = path.Clean(home), path.Clean(cwd)
	return cwd == home || strings.HasPrefix(cwd, home+"/")
}
