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

// Timeout per SVG-to-PNG conversion attempt.
const drawBound = 30 * time.Second

// PNG file magic header bytes.
const pngSignature = "\x89PNG\r\n\x1a\n"

// SVG-to-PNG converters tried in order of preference.
var converters = []struct {
	name string
	args func(svg, png string) []string
}{
	{"rsvg-convert", func(svg, png string) []string { return []string{"-o", png, svg} }},
	{"inkscape", func(svg, png string) []string { return []string{svg, "--export-type=png", "--export-filename=" + png} }},
}

// Rasterize converts an SVG image into PNG bytes using rsvg-convert or inkscape.
// Each converter runs in a temporary directory with a 30-second timeout.
func Rasterize(ctx context.Context, svg []byte) ([]byte, error) {
	if len(bytes.TrimSpace(svg)) == 0 {
		return nil, errors.New("SVG image is empty; cannot convert to PNG.")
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
		return nil, errors.New("No SVG converter is installed; cannot convert SVG to PNG. Install rsvg-convert or inkscape.")
	}
	return nil, fmt.Errorf("Failed to convert SVG to PNG. %s", strings.Join(reasons, " "))
}

// draw runs a single SVG converter inside an isolated temporary directory and returns PNG bytes or a failure reason.
func draw(ctx context.Context, name, bin string, args func(svg, png string) []string, svg []byte) ([]byte, string, error) {
	dir, err := os.MkdirTemp("", "icebath-svg-")
	if err != nil {
		return nil, "", fmt.Errorf("failed to create temporary directory for SVG conversion: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Warn().Err(err).Str("folder", dir).Msg("Failed to remove temporary directory after SVG conversion")
		}
	}()
	in, out := filepath.Join(dir, "image.svg"), filepath.Join(dir, "image.png")
	if err := os.WriteFile(in, svg, 0o600); err != nil {
		return nil, "", fmt.Errorf("failed to write SVG image to temporary directory: %w", err)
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
			return nil, name + " finished without producing a PNG image.", nil
		}
		return data, "", nil
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if errors.Is(run.Err(), context.DeadlineExceeded) {
		return nil, name + " timed out after " + strs.Span(drawBound) + " and was stopped.", nil
	}
	if _, exited := errors.AsType[*exec.ExitError](ran); !exited {
		return nil, fmt.Sprintf("failed to run %s: %v.", name, ran), nil
	}
	if said := strs.Last(stderr.String()); said != "" {
		return nil, name + " failed: " + strings.TrimRight(said, ".") + ".", nil
	}
	return nil, fmt.Sprintf("%s failed with %v.", name, ran), nil
}

// stopTree terminates the converter process tree (via taskkill on Windows to catch child processes like inkscape.com).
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
