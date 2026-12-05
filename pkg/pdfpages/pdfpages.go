// Pages of a PDF rendered as images with poppler, each a file a message attaches as an image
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
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Pages one attach of a PDF takes at most, the first ones when it names none
	MaxPages = 25
	// Resolution the pages are rendered at, in dots per inch
	DPI = 150
	// Longest one program reading or rendering the PDF may take
	Limit = 2 * time.Minute
	// Largest page file a message takes, and the most pixels it may be, as the labels of the prompt take them
	maxBytes  = 20 << 20
	maxPixels = 100_000_000
	// Pixels of the long side of a page rendered again because it was too large at the resolution
	smaller = 4096
	// Age past which a folder of rendered pages is removed as the next one is made
	keptFor = 7 * 24 * time.Hour
)

// One page or a range of them, as a user writes it after the PDF
var rangeSpec = regexp.MustCompile(`^(\d+)(?:\s*-\s*(\d+))?$`)

// First and last page of a PDF of the pages given that the words ask for, the first 25 for none. Refused in words for a range that is
// none, one outside the PDF or one of more than 25 pages
func Range(spec string, total int) (int, int, error) {
	if total < 1 {
		return 0, 0, errors.New("The PDF has no pages.")
	}
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 1, min(total, MaxPages), nil
	}
	m := rangeSpec.FindStringSubmatch(spec)
	if m == nil {
		return 0, 0, fmt.Errorf("“%s” is not a page or a page range such as 3 or 2-5.", spec)
	}
	first, _ := strconv.Atoi(m[1])
	last := first
	if m[2] != "" {
		last, _ = strconv.Atoi(m[2])
	}
	switch {
	case first < 1 || last < first || last > total:
		return 0, 0, fmt.Errorf("Pages %s are outside the PDF's %s.", spec, strs.Count(total, "page"))
	case last-first+1 > MaxPages:
		return 0, 0, fmt.Errorf("One attachment can include at most %d PDF pages. Give a range with %d pages or fewer, such as %d-%d.", MaxPages,
			MaxPages, first, first+MaxPages-1)
	}
	return first, last, nil
}

// What a program printed and how it ended
type Output struct {
	Stdout, Stderr []byte
	Code           int
}

// Runs a program to its end within its limit, with nothing on its input, and gives what it printed. An error for one that could not start
// or ran past its limit, exec.ErrNotFound under it for one that is not installed
type Runner func(ctx context.Context, argv []string, limit time.Duration) (Output, error)

// Runs a program of this computer as a helper acting for no profile, never through a shell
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

// Package of poppler with each package manager
var poppler = map[string]string{"apt-get": "poppler-utils", "dnf": "poppler-utils", "yum": "poppler-utils", "zypper": "poppler-tools",
	"pacman": "poppler", "apk": "poppler-utils", "brew": "poppler", "port": "poppler", "pkg": "poppler", "winget": "oschwartz10612.Poppler",
	"scoop": "poppler", "choco": "poppler"}

// The programs of poppler this computer lacks to render the pages of a PDF, with the package of each manager that installs them
type Missing struct {
	Programs []string
	Packages map[string]string
}

func (m *Missing) Error() string {
	return "Showing PDF pages as images needs " + strs.And(m.Programs) + " from poppler."
}

// What installs it here: the command of the package manager of this system, otherwise the package to install
func (m *Missing) Remedy() string {
	if installer, ok := proc.Installs(m.Packages); ok {
		return "Install it with `" + installer.Command() + "`."
	}
	return "Install poppler, which some systems call poppler-utils."
}

// The programs of poppler that are missing, nil when both are there. Has says whether a program is installed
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
	return &Missing{Programs: missing, Packages: poppler}
}

// Whether the bytes a file starts with hold the header of a PDF within the first kilobyte, where readers look for it
func Header(head []byte) bool {
	return bytes.Contains(head[:min(len(head), 1024)], []byte("%PDF-"))
}

// Pages of the PDF as pdfinfo printed them, 0 when it printed none
func Count(info string) int {
	for _, line := range strings.Split(info, "\n") {
		if rest, found := strings.CutPrefix(strings.TrimSpace(line), "Pages:"); found {
			n, _ := strconv.Atoi(strings.TrimSpace(rest))
			return n
		}
	}
	return 0
}

// Failure returns why poppler could not read the named PDF, from its whole output, as a sentence that says what to do.
func Failure(name, stderr string) error {
	switch lower := strings.ToLower(stderr); {
	case strings.Contains(lower, "incorrect password"), strings.Contains(lower, "encrypted"):
		return fmt.Errorf("%s is locked with a password, so its pages can't be read. Save a copy without the password and attach that.", name)
	case strings.Contains(lower, "may not be a pdf"), strings.Contains(lower, "couldn't find trailer"), strings.Contains(lower, "couldn't read xref"):
		return fmt.Errorf("%s is damaged or is not a PDF, so its pages can't be read.", name)
	}
	said := strs.Line(stderr)
	if said == "" {
		return fmt.Errorf("Poppler could not read %s.", name)
	}
	return fmt.Errorf("Poppler could not read %s: %s", name, strs.Sentence(said))
}

// How many pages the PDF at the path holds, read by pdfinfo. Refused in words for a file that is no PDF, one locked with a password and
// one poppler can't read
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
		return 0, fmt.Errorf("%s is not a PDF, so it has no pages to attach.", name)
	}
	out, err := run(ctx, []string{"pdfinfo", path}, Limit)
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

// A new folder for the pages of the PDF under the folder given, named for the PDF. The folders kept there longer than a week removed first
func Folder(base, pdf string) (string, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	fsx.Sweep(base, keptFor)
	return os.MkdirTemp(base, strings.TrimSuffix(filepath.Base(pdf), filepath.Ext(pdf))+"-*")
}

// File a page is rendered into in the folder, named for the PDF and the page, which the label of the prompt shows the model
func PageFile(dir, pdf string, page int) string {
	return filepath.Join(dir, filepath.Base(pdf)+" page "+strconv.Itoa(page)+".png")
}

// Whether a rendered page is too large for a message to take: past 20 MB, or past 100 megapixels
func tooLarge(file string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	config, err := png.DecodeConfig(bytes.NewReader(data))
	return len(data) > maxBytes || err == nil && config.Width*config.Height > maxPixels
}

// Renders the pages from first to last of the PDF into the folder at 150 dpi with pdftoppm, one at a time so each is told to done as it
// is ready, a page too large for a message rendered again at 4096 pixels on its long side. The files in page order
func Render(ctx context.Context, run Runner, pdf string, first, last int, dir string, done func(page int)) ([]string, error) {
	var files []string
	for page := first; page <= last; page++ {
		file := PageFile(dir, pdf, page)
		root := strings.TrimSuffix(file, ".png")
		number := strconv.Itoa(page)
		for _, size := range [][]string{{"-r", strconv.Itoa(DPI)}, {"-scale-to", strconv.Itoa(smaller)}} {
			argv := append(append([]string{"pdftoppm", "-png"}, size...), "-f", number, "-l", number, "-singlefile", pdf, root)
			out, err := run(ctx, argv, Limit)
			if err != nil {
				return files, err
			}
			if out.Code != 0 {
				return files, Failure(filepath.Base(pdf), string(out.Stderr))
			}
			if !tooLarge(file) {
				break
			}
		}
		if tooLarge(file) {
			return files, fmt.Errorf("Page %d of %s is too large to attach even at %d pixels.", page, filepath.Base(pdf), smaller)
		}
		files = append(files, file)
		if done != nil {
			done(page)
		}
	}
	return files, nil
}
