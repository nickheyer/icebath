package approvals

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// ScriptBytes is the maximum script size read by the lifecycle guard. Readers return one extra byte when a script exceeds this limit
// so the guard fails closed instead of scanning a truncated prefix.
const ScriptBytes = 1024 * 1024

// ReadHostScript reads a local script file with relative paths resolved against cwd. Returns read=false if path cannot be opened locally
// or exceeds ScriptBytes so callers can try backend readers. Existing non-regular files and binary files return read=true with empty text.
func ReadHostScript(cwd, path string) (text string, ok, read bool) {
	file := fsx.ExpandHome(path)
	if !filepath.IsAbs(file) {
		file = filepath.Join(cwd, file)
	}
	f, info, err := openRegular(file)
	if errors.Is(err, errKind) {
		// Pipes and device nodes are not scripts, and opening them through another reader could block until timeout.
		return "", false, true
	}
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	if info.Size() > ScriptBytes {
		return "", false, false
	}
	data, err := io.ReadAll(io.LimitReader(f, ScriptBytes+1))
	if err != nil || len(data) > ScriptBytes {
		return "", false, false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", false, true
	}
	return strings.ToValidUTF8(string(data), "�"), true, true
}

// HostScript returns a local script reader rooted at cwd for lifecycle checks on host commands (such as recipes and local terminal runs).
func HostScript(cwd string) func(path string) (string, bool) {
	return func(path string) (string, bool) {
		text, ok, _ := ReadHostScript(cwd, path)
		return text, ok
	}
}
