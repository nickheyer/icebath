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

// imageUsage is the argument syntax for /image.
const imageUsage = "<path> [pages]"

// attachImage handles /image to attach an image file or PDF pages to the draft.
func (c *chat) attachImage(argument string) (tea.Cmd, bool) {
	echo := strings.TrimSpace("/image " + argument)
	if strings.TrimSpace(argument) == "" {
		c.say(echo, "Usage: /image "+imageUsage+". Attaches an image or PDF pages to your draft message.")
		return nil, true
	}
	token, rest := filedrop.Split(strings.TrimSpace(argument))
	path, err := filedrop.Resolve(token, c.kit.Env.WorkDir())
	if err != nil {
		c.say(echo, "Could not attach file. "+strs.Full(err.Error()))
		return nil, true
	}
	rest = strings.TrimSpace(rest)
	switch ext := strings.ToLower(filepath.Ext(path)); {
	case ext == ".pdf":
		return c.pages(path, rest, echo), true
	case rest != "":
		c.say(echo, "Could not attach file. Page ranges only apply to PDFs, not "+filepath.Base(path)+".")
	case !filedrop.ImageExtensions[ext]:
		c.say(echo, "Could not attach file. "+filepath.Base(path)+" is not an image or PDF. Use "+referenceTo(path, false)+" to attach any file.")
	default:
		c.say(echo, "Attached "+filepath.Base(path)+" to your next message.")
		return c.composer.PlaceImages([]string{path}), true
	}
	return nil, true
}

// onPath reports whether program exists on PATH.
func onPath(program string) bool {
	_, err := exec.LookPath(program)
	return err == nil
}

// pages renders and attaches PDF pages as images, or falls back to @file text references.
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
				return tell("Could not attach pages from "+name+". "+strs.Full(err.Error()), wm.Warn)
			case c.composer.Revision() != revision:
				return tell("Could not attach pages from "+name+" because the draft changed.", wm.Info)
			}
			words := fmt.Sprintf("Attached pages %d-%d of %s from %s.", first, last, strs.Count(total, "page"), name)
			if first == last {
				words = fmt.Sprintf("Attached page %d of %s from %s.", first, strs.Count(total, "page"), name)
			}
			if spec == "" && last < total {
				words += fmt.Sprintf(" Run /image %s %d-%d for the next pages.", quotedPath(path), last+1, min(total, last+pdfpages.MaxPages))
			}
			return tea.Batch(c.composer.PlaceImages(files), tell(words, wm.Success))
		}
	})
}

// pagesAsText attaches an @file reference for a PDF when image rendering is unavailable.
func (c *chat) pagesAsText(path, spec, lead string, tell func(string, wm.Level) tea.Cmd) tea.Cmd {
	ref := referenceTo(path, false)
	what := "the text from " + filepath.Base(path) + " is attached instead"
	if spec != "" {
		first, last, err := pdfpages.Range(spec, math.MaxInt32)
		if err != nil {
			return tell("Could not attach PDF. "+err.Error(), wm.Warn)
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

// quotedPath quotes path using shell rules compatible with /image.
func quotedPath(path string) string {
	windows := runtime.GOOS == "windows"
	// Quote whitespace, quotes, and platform-specific escape characters.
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
