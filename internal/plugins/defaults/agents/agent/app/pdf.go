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

// Argument syntax for /image
const imageUsage = "<path> [pages]"

// /image <path> [pages]: attaches the image at the path, or pages from a PDF, to the message being written, as their labels at the cursor.
// The PDF pages are the first 25, or the pages that the argument lists, such as 3 or 2-5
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

// Whether a program is on this computer's search path
func onPath(program string) bool {
	_, err := exec.LookPath(program)
	return err == nil
}

// Puts the PDF pages that spec lists at the cursor, or the first 25 pages when spec is empty. For a model that accepts images, poppler
// renders the pages as images, the window spinner shows the progress page by page, and the result includes the command for the next pages
// when more pages remain. For a model without image input, or when poppler is missing, an @file reference attaches the page text instead.
// The result appears after the echoed command, or as a notice when the user dropped the PDF on the terminal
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
						reading = c.await("Attaching pages from " + name + "...")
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

// Puts an @file reference to the PDF at the cursor, with the page range from spec after the path. That reference attaches the page text when
// the user sends the message. The notice starts with lead, which gives the reason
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

// Returns the path in the shell quoting that /image reads back. A path without characters that a shell treats specially stays bare, and
// any other path goes between single quotes. Inside the quotes outside Windows, each quote mark closes the quotes, adds an escaped quote
// mark and opens the quotes again, the way a POSIX shell writes it. On Windows each quote mark doubles, the way PowerShell writes it
func quotedPath(path string) string {
	windows := runtime.GOOS == "windows"
	// Characters that the path reader treats specially: whitespace, both quote marks and the escape character, which is a backslash
	// outside Windows and a backtick on Windows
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
