// Package pdfpages renders PDF pages as PNG images using poppler.
package pdfpages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// MaxPages is the maximum number of PDF pages attached per message.
	MaxPages = 25
	// DPI is the default rendering resolution in dots per inch.
	DPI = 150
	// Limit is the timeout for each poppler subprocess.
	Limit = 2 * time.Minute
	// Maximum file size and pixel count per rendered page.
	maxBytes  = 20 << 20
	maxPixels = 100_000_000
	// smaller is the fallback long-edge pixel limit when a rendered page exceeds maxBytes or maxPixels.
	smaller = 4096
	// keptFor is the retention age for temporary rendered-page directories.
	keptFor = 7 * 24 * time.Hour
)

// rangeSpec matches a single page ("3") or page range ("2-5"), compiled on first use.
var rangeSpec = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^(\d+)(?:\s*-\s*(\d+))?$`) })

// Range parses a page selection spec against total pages, defaulting to 1..min(total, MaxPages) when empty.
func Range(spec string, total int) (int, int, error) {
	if total < 1 {
		return 0, 0, errors.New("The PDF has no pages.")
	}
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 1, min(total, MaxPages), nil
	}
	m := rangeSpec().FindStringSubmatch(spec)
	if m == nil {
		return 0, 0, fmt.Errorf("Invalid page selection: %s. Enter a page (3) or range (2-5).", spec)
	}
	first, _ := strconv.Atoi(m[1])
	last := first
	if m[2] != "" {
		last, _ = strconv.Atoi(m[2])
	}
	switch {
	case first < 1 || last < first || last > total:
		return 0, 0, fmt.Errorf("Page selection %s is out of range. This PDF has %s.", spec, strs.Count(total, "page"))
	case last-first+1 > MaxPages:
		return 0, 0, fmt.Errorf("One attachment can include at most %d PDF pages. Give a range with %d pages or fewer, such as %d-%d.", MaxPages,
			MaxPages, first, first+MaxPages-1)
	}
	return first, last, nil
}

// Output contains the captured stdout, stderr, and exit code of a subprocess.
type Output struct {
	Stdout, Stderr []byte
	Code           int
}

// Runner executes argv with a timeout and returns its Output.
type Runner func(ctx context.Context, argv []string, limit time.Duration) (Output, error)

// Run executes argv directly as a helper subprocess with no stdin.
func Run(ctx context.Context, argv []string, limit time.Duration) (Output, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := proc.Helper(ctx, nil, argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	switch exit, exited := errors.AsType[*exec.ExitError](err); {
	case ctx.Err() != nil:
		return Output{}, fmt.Errorf("%s took longer than %s", filepath.Base(argv[0]), limit)
	case exited:
		return Output{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Code: exit.ExitCode()}, nil
	case err != nil:
		return Output{}, err
	}
	return Output{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

// poppler maps package manager names to poppler package names, built on first use.
var poppler = sync.OnceValue(func() map[string]string {
	return map[string]string{"apt-get": "poppler-utils", "dnf": "poppler-utils", "yum": "poppler-utils", "zypper": "poppler-tools",
		"pacman": "poppler", "apk": "poppler-utils", "brew": "poppler", "port": "poppler", "pkg": "poppler",
		"winget": "oschwartz10612.Poppler", "scoop": "poppler", "choco": "poppler"}
})

// Missing describes missing poppler binaries and platform installation instructions.
type Missing struct {
	Programs []string
	Packages map[string]string
}

func (m *Missing) Error() string {
	return "Showing PDF pages as images needs " + strs.And(m.Programs) + " from poppler."
}

// Remedy returns an installation command or instructions for missing poppler tools.
func (m *Missing) Remedy() string {
	if installer, ok := proc.Installs(m.Packages); ok {
		return "Install it with `" + installer.Command() + "`."
	}
	return "Install poppler, which some systems call poppler-utils."
}

// Lacks returns a Missing error if pdfinfo or pdftoppm is unavailable, or nil if both exist.
func Lacks(has func(program string) bool) *Missing {
	var missing []string
	for _, program := range []string{"pdfinfo", "pdftoppm"} {
		if !has(program) {
			missing = append(missing, program)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return &Missing{Programs: missing, Packages: poppler()}
}

// Header reports whether head contains a "%PDF-" header within the first 1024 bytes.
func Header(head []byte) bool {
	return bytes.Contains(head[:min(len(head), 1024)], []byte("%PDF-"))
}

// Count parses the page count from pdfinfo output.
func Count(info string) int {
	for _, line := range strings.Split(info, "\n") {
		if rest, found := strings.CutPrefix(strings.TrimSpace(line), "Pages:"); found {
			n, _ := strconv.Atoi(strings.TrimSpace(rest))
			return n
		}
	}
	return 0
}

// Failure translates poppler stderr into an actionable error message.
func Failure(name, stderr string) error {
	switch lower := strings.ToLower(stderr); {
	case strings.Contains(lower, "incorrect password"), strings.Contains(lower, "encrypted"):
		return fmt.Errorf("%s is password-protected. Attach a copy without the password.", name)
	case strings.Contains(lower, "may not be a pdf"), strings.Contains(lower, "couldn't find trailer"), strings.Contains(lower, "couldn't read xref"):
		return fmt.Errorf("Could not read %s. The file is damaged or is not a PDF.", name)
	}
	said := strs.Line(stderr)
	if said == "" {
		return fmt.Errorf("Poppler could not read %s.", name)
	}
	return fmt.Errorf("Poppler could not read %s: %s", name, strs.Sentence(said))
}

// Info validates the PDF header and returns the page count using pdfinfo.
func Info(ctx context.Context, run Runner, path string) (int, error) {
	name := filepath.Base(path)
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("%s could not be read: %s.", name, err)
	}
	head := make([]byte, 1024)
	n, _ := f.Read(head)
	f.Close()
	if !Header(head[:n]) {
		return 0, fmt.Errorf("Cannot attach PDF pages: %s is not a PDF.", name)
	}
	out, err := run(ctx, []string{"pdfinfo", "--", path}, Limit)
	if err != nil {
		return 0, err
	}
	if out.Code != 0 {
		return 0, Failure(name, string(out.Stderr))
	}
	pages := Count(string(out.Stdout))
	if pages < 1 {
		return 0, fmt.Errorf("%s has no pages.", name)
	}
	return pages, nil
}

// Folder creates a new temporary directory for rendered pages under base after sweeping expired directories.
func Folder(base, pdf string) (string, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	fsx.Sweep(base, keptFor)
	return os.MkdirTemp(base, strings.TrimSuffix(filepath.Base(pdf), filepath.Ext(pdf))+"-*")
}

// PageFile returns the output PNG path for a rendered page.
func PageFile(dir, pdf string, page int) string {
	return filepath.Join(dir, filepath.Base(pdf)+" page "+strconv.Itoa(page)+".png")
}

// checkRendered verifies that file is a valid PNG and reports whether it exceeds maxBytes or maxPixels.
func checkRendered(file string) (bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	config, err := png.DecodeConfig(f)
	if err != nil {
		return false, err
	}
	if config.Width <= 0 || config.Height <= 0 {
		return false, errors.New("rendered page has invalid PNG dimensions")
	}
	return info.Size() > maxBytes || int64(config.Width)*int64(config.Height) > maxPixels, nil
}

// Render renders pages first..last into dir as PNGs at DPI (scaling down to smaller if needed), calling done after each page.
func Render(ctx context.Context, run Runner, pdf string, first, last int, dir string, done func(page int)) ([]string, error) {
	var files []string
	for page := first; page <= last; page++ {
		file := PageFile(dir, pdf, page)
		root := strings.TrimSuffix(file, ".png")
		number := strconv.Itoa(page)
		var over bool
		for _, size := range [][]string{{"-r", strconv.Itoa(DPI)}, {"-scale-to", strconv.Itoa(smaller)}} {
			argv := append(append([]string{"pdftoppm", "-png"}, size...), "-f", number, "-l", number, "-singlefile", "--", pdf, root)
			out, err := run(ctx, argv, Limit)
			if err != nil {
				return files, err
			}
			if out.Code != 0 {
				return files, Failure(filepath.Base(pdf), string(out.Stderr))
			}
			over, err = checkRendered(file)
			if err != nil {
				return files, Failure(filepath.Base(pdf), err.Error())
			}
			if !over {
				break
			}
		}
		if over {
			return files, fmt.Errorf("Page %d of %s is too large to attach even at %d pixels.", page, filepath.Base(pdf), smaller)
		}
		files = append(files, file)
		if done != nil {
			done(page)
		}
	}
	return files, nil
}
