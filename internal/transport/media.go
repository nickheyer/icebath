package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most time one converter is given to draw an SVG image
const drawBound = 30 * time.Second

// Bytes every PNG image starts with
const pngSignature = "\x89PNG\r\n\x1a\n"

// Programs that draw an SVG image as a PNG, in the order they are tried, each with its arguments for the SVG it reads and the PNG it writes
var converters = []struct {
	name string
	args func(svg, png string) []string
}{
	{"rsvg-convert", func(svg, png string) []string { return []string{"-o", png, svg} }},
	{"inkscape", func(svg, png string) []string { return []string{svg, "--export-type=png", "--export-filename=" + png} }},
}

// PNG image of an SVG image, drawn by rsvg-convert, otherwise by inkscape, as the search path finds them. Each converter gets 30 seconds
// and a temporary folder of its own, removed whatever happens. An error when neither is installed, when neither drew it, or ctx's error
// once ctx ends
func Rasterize(ctx context.Context, svg []byte) ([]byte, error) {
	if len(bytes.TrimSpace(svg)) == 0 {
		return nil, errors.New("The SVG image has no content, so there is nothing to draw as a PNG.")
	}
	var reasons []string
	installed := false
	for _, converter := range converters {
		bin, err := exec.LookPath(converter.name)
		if err != nil {
			reasons = append(reasons, converter.name+" is not installed.")
			continue
		}
		installed = true
		drawn, reason, err := draw(ctx, converter.name, bin, converter.args, svg)
		if err != nil {
			return nil, err
		}
		if reason == "" {
			return drawn, nil
		}
		reasons = append(reasons, reason)
	}
	if !installed {
		return nil, errors.New("No SVG converter is installed, so the SVG image can't be drawn as a PNG. Install rsvg-convert or inkscape.")
	}
	return nil, fmt.Errorf("The SVG image could not be drawn as a PNG. %s", strings.Join(reasons, " "))
}

// The PNG one converter drew of the SVG in a temporary folder of its own, which is removed on every path, or a sentence saying why it drew
// none. An error ends every try: the folder or the SVG in it could not be written, or ctx ended
func draw(ctx context.Context, name, bin string, args func(svg, png string) []string, svg []byte) ([]byte, string, error) {
	dir, err := os.MkdirTemp("", "icebath-svg-")
	if err != nil {
		return nil, "", fmt.Errorf("A temporary folder to draw the SVG image in could not be made: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Warn().Err(err).Str("folder", dir).Msg("The temporary folder an SVG image was drawn in could not be removed")
		}
	}()
	in, out := filepath.Join(dir, "image.svg"), filepath.Join(dir, "image.png")
	if err := os.WriteFile(in, svg, 0o600); err != nil {
		return nil, "", fmt.Errorf("The SVG image could not be written to a temporary folder to be drawn: %w", err)
	}
	run, cancel := context.WithTimeout(ctx, drawBound)
	defer cancel()
	cmd := proc.Helper(run, nil, append([]string{bin}, args(in, out)...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Cancel = func() error { return stopTree(cmd) }
	cmd.WaitDelay = time.Second
	ran := cmd.Run()
	if ran == nil || errors.Is(ran, exec.ErrWaitDelay) {
		data, err := os.ReadFile(out)
		if err != nil || !bytes.HasPrefix(data, []byte(pngSignature)) {
			return nil, name + " finished without writing a PNG image.", nil
		}
		return data, "", nil
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if errors.Is(run.Err(), context.DeadlineExceeded) {
		return nil, name + " did not finish within " + strs.Span(drawBound) + ", so it was stopped.", nil
	}
	if _, exited := errors.AsType[*exec.ExitError](ran); !exited {
		return nil, fmt.Sprintf("%s could not be run: %v.", name, ran), nil
	}
	if said := strs.Last(stderr.String()); said != "" {
		return nil, name + " failed: " + strings.TrimRight(said, ".") + ".", nil
	}
	return nil, fmt.Sprintf("%s failed with %v.", name, ran), nil
}

// Ends a converter. On Windows, where a converter such as inkscape.com hands the work to a program of its own, taskkill ends the whole tree;
// elsewhere, and where taskkill can't, the converter alone is ended
func stopTree(cmd *exec.Cmd) error {
	if runtime.GOOS == "windows" {
		ending, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if proc.Helper(ending, nil, "taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run() == nil {
			return nil
		}
	}
	return cmd.Process.Kill()
}
