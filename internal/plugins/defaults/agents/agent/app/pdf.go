package app

import (
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/pkg/filedrop"
	"github.com/nickheyer/icebath/v2/pkg/pdfpages"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// What /image takes after it
const imageUsage = "<path> [pages]"

// /image <path> [pages]: attaches the image at the path, or the pages of a PDF, the first 25 or those named such as 3 or 2-5, to the
// message being written, as their labels at the cursor
func (c *chat) attachImage(argument string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/image " + argument)
	if strings.TrimSpace(argument) == "" {
		c.say(echo, "Usage: /image "+imageUsage+". It attaches an image or PDF pages to your draft message.")
		return nil, true
	}
	token, rest := filedrop.Split(strings.TrimSpace(argument))
	path, err := filedrop.Resolve(token, c.kit.Env.WorkDir())
	if err != nil {
		c.say(echo, "Nothing was attached. "+strs.Full(err.Error()))
		return nil, true
	}
	rest = strings.TrimSpace(rest)
	switch ext := strings.ToLower(filepath.Ext(path)); {
	case ext == ".pdf":
		return c.pages(path, rest, echo), true
	case rest != "":
		c.say(echo, "Nothing was attached. Page ranges only work for PDFs, and "+filepath.Base(path)+" is not a PDF.")
	case !filedrop.ImageExtensions[ext]:
		c.say(echo, "Nothing was attached. "+filepath.Base(path)+" is not an image or a PDF. "+referenceTo(path, false)+" attaches any file.")
	default:
		c.say(echo, "Attached "+filepath.Base(path)+". It goes with the message you send next.")
		return c.composer.PlaceImages([]string{path}), true
	}
	return nil, true
}

// Whether a program is on the search path of this computer
func onPath(program string) bool {
	_, err := exec.LookPath(program)
	return err == nil
}

// Puts the pages of the PDF the words name, the first 25 for none, in at the cursor: rendered as images with poppler for a model that takes
// them, the rendering said page by page beside the spinner of the window, and the next pages named when more are left. As their text
// through @file for a model that takes none, or where poppler is missing. What came of it is said after the command echoed, or as a notice
// for a PDF dropped on the terminal
func (c *chat) pages(path, spec, echo string) tea.Cmd {
	name := filepath.Base(path)
	tell := func(words string, level wm.Level) tea.Cmd {
		if echo != "" {
			c.say(echo, words)
			return nil
		}
		return wm.Notify(words, level)
	}
	if state := c.log.state; state != nil && !state.GetImages() {
		return c.pagesAsText(path, spec, "This session's model does not accept images, so ", tell)
	}
	if missing := pdfpages.Lacks(onPath); missing != nil {
		return c.pagesAsText(path, spec, missing.Error()+" "+missing.Remedy()+" Meanwhile ", tell)
	}
	revision, ctx := c.composer.Revision(), c.kit.Env.Ctx
	reading := c.await("Reading " + name + "...")
	return tui.Async(func() func() tea.Cmd {
		total, err := pdfpages.Info(ctx, pdfpages.Run, path)
		first, last := 0, 0
		if err == nil {
			first, last, err = pdfpages.Range(spec, total)
		}
		dir := ""
		if err == nil {
			dir, err = pdfpages.Folder(filepath.Join(agentconfig.Attached(), "pdf"), path)
		}
		var files []string
		if err == nil {
			files, err = pdfpages.Render(ctx, pdfpages.Run, path, first, last, dir, func(page int) {
				c.kit.ApplyTo(c, func() tea.Cmd {
					reading()
					if page < last {
						reading = c.await(fmt.Sprintf("Rendering page %d of %s, %d of %d...", page+1, name, page+2-first, last-first+1))
					} else {
						reading = c.await("Attaching the pages of " + name + "...")
					}
					return nil
				})
			})
		}
		return func() tea.Cmd {
			reading()
			switch {
			case err != nil:
				return tell("Pages from "+name+" were not attached. "+strs.Full(err.Error()), wm.Warn)
			case c.composer.Revision() != revision:
				return tell("Pages from "+name+" were not attached because the draft was sent or replaced.", wm.Info)
			}
			words := fmt.Sprintf("Attached pages %d to %d out of %s from %s.", first, last, strs.Count(total, "page"), name)
			if first == last {
				words = fmt.Sprintf("Attached page %d out of %s from %s.", first, strs.Count(total, "page"), name)
			}
			if spec == "" && last < total {
				words += fmt.Sprintf(" /image %s %d-%d attaches the next pages.", quotedPath(path), last+1, min(total, last+pdfpages.MaxPages))
			}
			return tea.Batch(c.composer.PlaceImages(files), tell(words, wm.Success))
		}
	})
}

// Puts the PDF in at the cursor as an @file reference, the pages named after it, which attaches their text as the message is sent, and
// says why after the lead given
func (c *chat) pagesAsText(path, spec, lead string, tell func(string, wm.Level) tea.Cmd) tea.Cmd {
	ref := referenceTo(path, false)
	what := "the text from " + filepath.Base(path) + " is attached instead"
	if spec != "" {
		first, last, err := pdfpages.Range(spec, math.MaxInt32)
		if err != nil {
			return tell("Nothing was attached. "+err.Error(), wm.Warn)
		}
		ref += ":" + strconv.Itoa(first)
		what = fmt.Sprintf("the text from page %d in %s is attached instead", first, filepath.Base(path))
		if last > first {
			ref += "-" + strconv.Itoa(last)
			what = fmt.Sprintf("the text from pages %d to %d in %s is attached instead", first, last, filepath.Base(path))
		}
	}
	return tea.Batch(c.composer.Place(ref), tell(lead+what+" ("+ref+").", wm.Info))
}

// A path as /image takes it back, written as a shell writes it, which is how the path after /image is read: bare when it holds nothing a
// shell reads otherwise, otherwise between single quotes, a quote mark in it closed, escaped and opened again as a POSIX shell writes it,
// or doubled on Windows as PowerShell writes it
func quotedPath(path string) string {
	windows := runtime.GOOS == "windows"
	// What the reading of a path takes for more than the path: a space, a quote mark and the escape, a backslash outside Windows and a
	// backtick on it
	read := " \t\r\n'\"\\"
	if windows {
		read = " \t\r\n'\"`"
	}
	switch {
	case !strings.ContainsAny(path, read):
		return path
	case windows:
		return "'" + strings.ReplaceAll(path, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
