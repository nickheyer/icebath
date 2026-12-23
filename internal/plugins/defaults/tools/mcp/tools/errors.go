package tools

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// classify categorizes connection errors as permanent (non-retryable) or transient.
func classify(err error) string {
	if err == nil {
		return "transient"
	}
	if mcp.AuthFailure(err) {
		return "permanent"
	}
	_, foreign := errors.AsType[*mcp.NonMCPError](err)
	_, invalid := errors.AsType[*mcp.InvalidURLError](err)
	_, abi := errors.AsType[*abiError](err)
	_, unset := errors.AsType[*unsetError](err)
	_, absent := errors.AsType[*unavailable](err)
	if foreign || invalid || abi || unset || absent || missing(err) != "" {
		return "permanent"
	}
	if status, ok := errors.AsType[*mcp.HTTPStatusError](err); ok && (status.Status == 401 || status.Status == 403) {
		return "permanent"
	}
	return "transient"
}

// unavailable refuses a connection to a server whose desktop application is missing, too old or not running here, with the sentence
// that says what to do. It is permanent until the person acts, so the server waits for the next reload or reconnect.
type unavailable struct{ msg string }

func (e *unavailable) Error() string { return e.msg }

// missing extracts the executable or file path from a not-found error, or returns empty.
func missing(err error) string {
	if exe, ok := errors.AsType[*exec.Error](err); ok && (errors.Is(exe.Err, exec.ErrNotFound) || errors.Is(exe.Err, fs.ErrNotExist)) {
		return exe.Name
	}
	if path, ok := errors.AsType[*fs.PathError](err); ok && (errors.Is(path.Err, fs.ErrNotExist) || errors.Is(path.Err, syscall.ENOENT)) {
		return path.Path
	}
	return ""
}

// nodeBins returns the Node.js programs whose missing-program error suggests installing Node.js.
var nodeBins = sync.OnceValue(func() map[string]bool { return map[string]bool{"npx": true, "npm": true, "node": true} })

// notFound is the suffix checked by NextStep to detect missing-executable errors.
const notFound = "was not found on this computer"

// describe formats a concise, redacted connection error message with actionable hints for missing commands or ABI mismatches.
func describe(err error) string {
	if abi, ok := errors.AsType[*abiError](err); ok {
		return mcp.Redact(abi.Error())
	}
	if name := missing(err); name != "" {
		message := fmt.Sprintf("The program “%s” %s.", name, notFound)
		if nodeBins()[filepath.Base(name)] {
			message += " Install Node.js and put its folder on your PATH, or set the server's command to the program's full path and add its " +
				"folder to PATH in the server's variables."
		}
		return mcp.Redact(message)
	}
	text := strings.TrimSpace(err.Error())
	if text == "" {
		text = "Failed without a reason."
	}
	return mcp.Redact(text)
}

// abiError reports a Node.js native add-on compiled for an incompatible ABI version.
type abiError struct{ msg string }

func (e *abiError) Error() string { return e.msg }

// abiModule and abiVersions extract the failing add-on path and the built and required module versions from a Node.js load error.
var (
	abiModule   = lazyRegexp(`'([^'\n]+?\.node)'|(\S+?\.node):`)
	abiVersions = lazyRegexp(`(?s)using\s+NODE_MODULE_VERSION (\d+)\..*?requires\s+NODE_MODULE_VERSION (\d+)`)
)

// abiOr inspects child stderr for Node ABI errors and returns an actionable rebuild error if matched.
func (p *pool) abiOr(server, stderr string, err error) error {
	if !strings.Contains(stderr, "NODE_MODULE_VERSION") && !strings.Contains(stderr, "ERR_DLOPEN_FAILED") {
		return err
	}
	module := ""
	if m := abiModule().FindStringSubmatch(stderr); m != nil {
		module = cmp.Or(m[1], m[2])
	}
	pm := p.m.helpers.Packages
	add := "This server's native add-on (" + cmp.Or(module, "see logs/mcp-stderr.log") + ") "
	if missing, merr := pm.Missing(packages.NPM); merr == nil && missing == "" {
		node, _ := pm.Installed(packages.Node, false)
		npm, _ := pm.Installed(packages.NPM, false)
		ours := "icebath's Node.js"
		if node != nil && node.Version != "" {
			ours = "icebath's Node.js " + node.Version
		}
		head := add + "does not load under " + ours + ", which runs the MCP servers."
		if v := abiVersions().FindStringSubmatch(stderr); v != nil {
			head = fmt.Sprintf("%swas built for Node.js module version %s, but %s, which runs the MCP servers, needs %s.", add, v[1], ours, v[2])
		}
		if node == nil || node.Binary == "" || npm == nil || npm.Binary == "" {
			return &abiError{msg: fmt.Sprintf("%s Install npm with /programs install npm, then test it with /mcp test %s.", head, server)}
		}
		root, pkg := packageOf(module)
		return &abiError{msg: head + " To rebuild it under that Node.js, " + rebuild(root, pkg, node.Binary, npm.Binary) + "."}
	}
	head := add + "does not load under the Node.js on your PATH."
	if v := abiVersions().FindStringSubmatch(stderr); v != nil {
		head = fmt.Sprintf("%swas built for Node.js module version %s, but the Node.js on your PATH needs %s.", add, v[1], v[2])
	}
	// Inspect Node.js and npm on the profile's child PATH.
	env := p.m.helpers.Terminal.ChildEnv(p.cfg, nil)
	key, _ := terminal.PathKey(env)
	node, npm := packages.Which("node", env[key]), packages.Which("npm", env[key])
	if node == "" || npm == "" {
		return &abiError{msg: fmt.Sprintf("%s Install Node.js and npm, then test it with /mcp test %s.", head, server)}
	}
	root, pkg := packageOf(module)
	return &abiError{msg: head + " To rebuild it under that Node.js, " + rebuild(root, pkg, node, npm) + "."}
}

// packageOf extracts the package root directory and package name from a node_modules module path.
func packageOf(module string) (string, string) {
	parts := strings.Split(filepath.ToSlash(module), "/")
	for i := len(parts) - 2; i >= 0; i-- {
		if parts[i] != "node_modules" || i+1 >= len(parts) {
			continue
		}
		name := parts[i+1]
		if strings.HasPrefix(name, "@") && i+2 < len(parts) {
			name += "/" + parts[i+2]
		}
		return filepath.FromSlash(strings.Join(parts[:i], "/")), name
	}
	return "", ""
}

// rebuild returns a shell command to rebuild a native add-on or clear a cached npx copy.
func rebuild(root, pkg, node, npm string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }
	if runtime.GOOS == "windows" {
		quote = func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	}
	target := ""
	if root != "" {
		target = fmt.Sprintf(" %s --prefix %s", quote(pkg), quote(root))
	}
	command := fmt.Sprintf("PATH=%s:\"$PATH\" %s rebuild%s", quote(filepath.Dir(node)), quote(npm), target)
	if runtime.GOOS == "windows" {
		command = fmt.Sprintf("$env:Path = %s + $env:Path; & %s rebuild%s", quote(filepath.Dir(node)+";"), quote(npm), target)
	}
	if root == "" {
		return "run " + command + " in the server's package folder"
	}
	if filepath.Base(filepath.Dir(root)) != "_npx" {
		return "run " + command
	}
	remove := "rm -rf " + quote(root)
	if runtime.GOOS == "windows" {
		remove = "Remove-Item -Recurse -Force " + quote(root)
	}
	return "run " + remove + " and icebath installs it again on the next start, or run " + command
}
