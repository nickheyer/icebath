package tools

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Refusals for the parts of media handling that would run on this computer for a hosted profile.
const (
	hostedDownload = "Downloading a URL runs on the server's own computer, which a hosted profile cannot use. Download the file inside your " +
		"sandbox with the terminal, then pass its path."
	hostedRelative = "A hosted profile reads media only by its absolute path inside the sandbox. Pass the full path."
)

// inSandbox reports whether path sources name files inside the session's command sandbox rather than on this computer: always for a
// hosted profile, otherwise when commands run in a container, on a remote machine, or under a separate sandbox home.
func (r *registrant) inSandbox(call *tools.Call) bool {
	return call.Env.Hosted() || r.terminal != nil && r.terminal.Sandboxed(call.Env.Config)
}

// named reads a media file named by source: on this computer when commands run here, otherwise inside the session's command sandbox.
func (r *registrant) named(ctx context.Context, call *tools.Call, source string) (string, []byte, error) {
	if !r.inSandbox(call) {
		return r.file(call, source)
	}
	return r.sandboxed(ctx, call, source)
}

// sandboxed reads a media file inside the session's command sandbox. A file under the profile's media caches is read from this computer,
// where it lives, except for a hosted profile, which reads every file through its own sandbox and only into memory, so nothing it names
// lands on this computer. System and credential folders stay unreadable, and symlinks are resolved before that check.
func (r *registrant) sandboxed(ctx context.Context, call *tools.Call, source string) (string, []byte, error) {
	cfg, hosted := call.Env.Config, call.Env.Hosted()
	p := strings.TrimSpace(source)
	if r.terminal == nil {
		return "", nil, &prepError{fmt.Sprintf("'%s' is inside the command sandbox, and this server has no command sandbox to read it from.", p)}
	}
	if len(p) >= 7 && strings.EqualFold(p[:7], "file://") {
		p = p[7:]
	}
	if !hosted {
		if host := r.terminal.Hosted(cfg, p); host != "" {
			return r.file(call, host)
		}
	}
	lease, err := r.terminal.Acquire(ctx, cfg, call.SessionID, call.Env.Cwd)
	if err != nil {
		return "", nil, &prepError{fmt.Sprintf("'%s' is inside the command sandbox, which could not be reached: %s", p, strs.Sentence(err.Error()))}
	}
	defer lease.Release()
	home := strings.TrimSuffix(lease.Env.SandboxHome(), "/")
	at := p
	switch {
	case at == "~" || strings.HasPrefix(at, "~/"):
		if home == "" {
			return "", nil, &prepError{fmt.Sprintf("'%s' starts with ~, but the sandbox has no known home folder. Pass the full path.", p)}
		}
		at = home + at[1:]
	case strings.HasPrefix(at, "~"):
		return "", nil, &prepError{fmt.Sprintf("'%s' references another account's home folder. Pass the full path inside the sandbox.", p)}
	}
	if !hosted {
		if mountHost, mount := lease.Env.Mount(); mountHost != "" {
			if translated := terminal.TranslateMounted(at, mountHost, strs.Filled(mount, "/workspace")); translated != "" {
				at = translated
			}
		}
	}
	if !strings.HasPrefix(at, "/") {
		cwd := lease.Env.Cwd()
		if hosted || !strings.HasPrefix(cwd, "/") {
			return "", nil, &prepError{hostedRelative}
		}
		at = path.Join(cwd, at)
	}
	at = path.Clean(at)
	if !hosted {
		if host := lease.Hosted(at); host != "" {
			return r.file(call, host)
		}
	}
	real, kept := lease.Resolved(ctx, call.Env.Config.Secrets(), at)
	switch {
	case kept:
		return "", nil, &refusal{fmt.Sprintf("'%s' is inside a sandbox system or credential folder and cannot be read by media tools.", p)}
	case real == "":
		return "", nil, &prepError{fmt.Sprintf("media file not found: '%s'", at)}
	}
	var data []byte
	if hosted {
		data, err = carried(ctx, lease.Env, "[ -f "+strs.Quote(real)+" ] && cat -- "+strs.Quote(real), nil, maxMedia)
	} else {
		data, err = fetched(ctx, call, lease.Env, real)
	}
	if err != nil {
		return "", nil, err
	}
	return real, data, nil
}

// fetched copies a sandbox file through the backend's own transfer into the profile scratch folder and returns its bytes, removing the
// copy before it returns.
func fetched(ctx context.Context, call *tools.Call, env terminal.Environment, remote string) ([]byte, error) {
	cfg := call.Env.Config
	temp, err := os.CreateTemp(terminal.Scratch(cfg.ProfileDir(cfg.Profile())), "icebath-vision-*")
	if err != nil {
		return nil, err
	}
	temp.Close()
	defer os.Remove(temp.Name())
	if err := env.FetchFile(ctx, remote, temp.Name(), maxMedia); err != nil {
		if refused, ok := errors.AsType[*terminal.FetchError](err); ok {
			if refused.TooLarge {
				return nil, &prepError{"media exceeds size limit"}
			}
			return nil, &prepError{strs.Full(refused.Reason)}
		}
		return nil, &prepError{fmt.Sprintf("could not read '%s' inside the sandbox: %s", remote, strs.Sentence(err.Error()))}
	}
	return os.ReadFile(temp.Name())
}

// carried runs producer inside the sandbox, with stdin when given, and returns at most limit bytes of its output, carried back as
// base64 between two markers so nothing it produces is written on this computer. A producer that fails or prints nothing is reported
// as unreadable, and one that prints more than limit as too large.
func carried(ctx context.Context, env terminal.Environment, producer string, stdin *string, limit int) ([]byte, error) {
	marker := "__ICEBATH_MEDIA_" + strs.Random(6) + "__"
	command := fmt.Sprintf("echo %s && { %s | head -c %d | base64; } && echo %s", marker, producer, limit+1, marker)
	result, err := env.Execute(ctx, command, terminal.Exec{Stdin: stdin, Raw: true})
	if err != nil {
		return nil, &prepError{"could not read the media inside the sandbox: " + strs.Sentence(err.Error())}
	}
	first, last := strings.Index(result.Output, marker), strings.LastIndex(result.Output, marker)
	if result.Code != 0 || first == -1 || last <= first {
		return nil, &prepError{"the media inside the sandbox is missing, not a regular file, or unreadable"}
	}
	data, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(result.Output[first+len(marker):last]), ""))
	switch {
	case err != nil:
		return nil, &prepError{"the media read from the sandbox was corrupted in transit"}
	case len(data) > limit:
		return nil, &prepError{"media exceeds size limit"}
	case len(data) == 0:
		return nil, &prepError{"the media inside the sandbox is missing, not a regular file, or unreadable"}
	}
	return data, nil
}

// sandboxRasterizer returns the shell command that draws an SVG read from stdin as PNG on stdout with rsvg-convert, or with Inkscape
// when rsvg-convert is missing, fitting an SVG that does not declare its canvas size (sized is false) to the unsizedSVG square.
func sandboxRasterizer(sized bool) string {
	rsvg, inkscape := svgFit(sized)
	return strings.Join(slices.Concat([]string{"if command -v rsvg-convert > /dev/null 2>&1; then rsvg-convert"}, rsvg,
		[]string{"; else inkscape --pipe --export-type=png"}, inkscape, []string{"--export-filename=- 2> /dev/null; fi"}), " ")
}

// rasterizeInside renders an SVG to PNG inside a hosted profile's sandbox, so neither the drawing nor its files run on this computer.
func (r *registrant) rasterizeInside(ctx context.Context, call *tools.Call, data []byte, sized bool) ([]byte, error) {
	if r.terminal == nil {
		return nil, &prepError{"This is an SVG, which must be drawn inside the sandbox, and this server has no command sandbox."}
	}
	lease, err := r.terminal.Acquire(ctx, call.Env.Config, call.SessionID, call.Env.Cwd)
	if err != nil {
		return nil, &prepError{"This is an SVG, which must be drawn inside the sandbox, and the sandbox could not be reached: " +
			strs.Sentence(err.Error())}
	}
	defer lease.Release()
	drawing := string(data)
	drawn, err := carried(ctx, lease.Env, sandboxRasterizer(sized), &drawing, maxMedia)
	if err != nil {
		return nil, &prepError{"This is an SVG, which vision models cannot read directly, and the sandbox could not draw it (tried rsvg-convert " +
			"and inkscape). Install librsvg in the sandbox, or convert the SVG to PNG there, then re-run vision_analyze on the PNG."}
	}
	return drawn, nil
}
