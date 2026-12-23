package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum byte size for source images read from host or sandbox.
const maxSource = 50 << 20

// Matches URL schemes (e.g. https://, file://) while ignoring Windows drive paths, compiled on first use.
var scheme = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*://`) })

// refusal represents a source image validation error with a structured error type.
type refusal struct {
	kind, text string
}

func (e *refusal) Error() string { return e.text }

// confine resolves source paths and URLs into service-readable inputs, converting sandbox paths into data URLs. A hosted profile is
// refused before any source is read: generation runs and keeps its results on the server's own computer.
func (r *registrant) confine(ctx context.Context, call *tools.Call, sources []string) ([]string, error) {
	cfg := call.Env.Config
	if call.Env.Hosted() {
		return nil, &refusal{"HostedProfile", "Media generation runs on the server's own computer, which a hosted profile cannot use."}
	}
	local := !r.terminal.Sandboxed(cfg)
	out := make([]string, len(sources))
	schemed := scheme()
	for i, source := range sources {
		trimmed := strings.TrimSpace(source)
		lower := strings.ToLower(trimmed)
		if trimmed == "" || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:") {
			out[i] = source
			continue
		}
		if schemed.MatchString(trimmed) && !strings.HasPrefix(lower, "file://") {
			return nil, &refusal{"UnsupportedScheme", "Unrecognized image source scheme. Use an http(s) URL, a local file path, a file:// URI, or a data: URL."}
		}
		p := trimmed
		if strings.HasPrefix(lower, "file://") {
			p = trimmed[len("file://"):]
		}
		if local {
			if p = fsx.ExpandHome(p); !filepath.IsAbs(p) && call.Env.Cwd != "" {
				p = filepath.Join(call.Env.Cwd, p)
			}
			out[i] = p
			continue
		}
		data, err := r.read(ctx, call, p)
		if err != nil {
			return nil, err
		}
		kind := generation.Sniff(data)
		if kind == "" {
			return nil, &refusal{"NotAnImage", "source is not a recognized image"}
		}
		out[i] = generation.DataURL(kind, data)
	}
	return out, nil
}

// cached reads host (the host-side file backing a sandbox media cache path) and reports whether the read completed there.
// It returns false when host is empty or not a regular file so the caller falls back to reading the sandbox copy.
func (r *registrant) cached(call *tools.Call, host string) ([]byte, bool, error) {
	if host == "" {
		return nil, false, nil
	}
	if refused := r.guard.Unreadable(call.Env.Config, host); refused != "" {
		return nil, true, &refusal{"SourceUnsafe", refused}
	}
	info, err := os.Stat(host)
	if err == nil && info.Size() > maxSource {
		return nil, true, &refusal{"SourceTooLarge", "media exceeds size limit"}
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := os.ReadFile(host)
	return data, true, err
}

// read loads bytes for a sandbox path from host cache mounts or via FetchFile.
func (r *registrant) read(ctx context.Context, call *tools.Call, p string) ([]byte, error) {
	cfg := call.Env.Config
	if data, settled, err := r.cached(call, r.terminal.Hosted(cfg, p)); settled {
		return data, err
	}
	lease, err := r.terminal.Acquire(ctx, cfg, call.SessionID, call.Env.Cwd)
	if err != nil {
		return nil, &refusal{"SourceNotFound", fmt.Sprintf("'%s' is not reachable inside the sandbox and no active sandbox session is available to read it", p)}
	}
	defer lease.Release()
	mountHost, mount := lease.Env.Mount()
	if translated := terminal.TranslateMounted(p, mountHost, strs.Filled(mount, "/workspace")); translated != "" {
		p = translated
	}
	home := strings.TrimSuffix(lease.Env.SandboxHome(), "/")
	// Never join a ~ path to the working directory, which would look for a literal "~" folder.
	switch {
	case p == "~" || strings.HasPrefix(p, "~/"):
		if home == "" {
			return nil, &refusal{"SourceNotFound", fmt.Sprintf("'%s' starts with ~, but the sandbox has no known home folder. Pass the full path.", p)}
		}
		p = home + p[1:]
	case strings.HasPrefix(p, "~"):
		return nil, &refusal{"SourceNotFound", fmt.Sprintf("'%s' references another account's home folder. Pass the full path inside the sandbox.", p)}
	}
	if !strings.HasPrefix(p, "/") {
		cwd := lease.Env.Cwd()
		if !strings.HasPrefix(cwd, "/") {
			return nil, &refusal{"SourceNotFound", fmt.Sprintf("'%s' is not an absolute path inside the sandbox. Pass the full path.", p)}
		}
		p = path.Join(cwd, p)
	}
	p = path.Clean(p)
	if data, settled, err := r.cached(call, lease.Hosted(p)); settled {
		return data, err
	}
	// Resolve symlinks before the protected-folder check so a link cannot reach a credential file.
	real, kept := lease.Resolved(ctx, cfg.Secrets(), p)
	if kept {
		return nil, &refusal{"SourceUnsafe", fmt.Sprintf("'%s' is inside a sandbox system or credential folder and cannot be sent to a media service.", p)}
	}
	if real != "" {
		p = real
	}
	temp, err := os.CreateTemp(terminal.Scratch(cfg.ProfileDir(cfg.Profile())), "icebath-source-*")
	if err != nil {
		return nil, err
	}
	temp.Close()
	defer os.Remove(temp.Name())
	if err := lease.Env.FetchFile(ctx, p, temp.Name(), maxSource); err != nil {
		var fetch *terminal.FetchError
		if errors.As(err, &fetch) && fetch.TooLarge {
			return nil, &refusal{"SourceTooLarge", "media exceeds size limit"}
		}
		return nil, &refusal{"SourceNotFound", fmt.Sprintf("could not read '%s' inside the sandbox (%s)", p, err.Error())}
	}
	return os.ReadFile(temp.Name())
}
