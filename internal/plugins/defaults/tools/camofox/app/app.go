// Package app renders Camofox tool calls and results in the UI.
package app

import (
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/generation"
	camofoxtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// openRows is the maximum row count displayed before collapsing.
const openRows = 12

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// views registers UI views for Camofox tools.
type views struct{}

func (v views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: camofoxtools.Navigate, Line: landed, Result: opened},
		{Tool: camofoxtools.Snapshot, Result: read},
		{Tool: camofoxtools.Click, Result: clicked},
		{Tool: camofoxtools.Type, Result: typed},
		{Tool: camofoxtools.Scroll, Result: scrolled},
		{Tool: camofoxtools.Back, Line: landed, Result: back},
		{Tool: camofoxtools.Press, Result: pressed},
		{Tool: camofoxtools.Images, Result: images},
		{Tool: camofoxtools.Vision, Result: v.looked},
		{Tool: camofoxtools.Console, Result: evaluated},
		{Tool: camofoxtools.Cookies, Line: cookiesLine, Result: imported},
	}
}

// page decodes Camofox tool result fields for rendering.
type page struct {
	URL      string `json:"url"`
	Title    string `json:"title"`
	Warning  string `json:"warning"`
	VNC      string `json:"vnc_url"`
	Snapshot string `json:"snapshot"`
	Elements any    `json:"element_count"`
	Typed    string `json:"typed"`
	Scrolled string `json:"scrolled"`
	Pressed  string `json:"pressed"`
	Images   []struct {
		Src string `json:"src"`
		Alt string `json:"alt"`
	} `json:"images"`
	Result     any    `json:"result"`
	Kind       string `json:"result_type"`
	Analysis   string `json:"analysis"`
	Screenshot string `json:"screenshot_path"`
	Imported   any    `json:"imported"`
}

// decoded unmarshals the call result into a page, returning false if unreadable.
func decoded(call toolsapp.Call) (page, bool) {
	var p page
	ok := call.Decode(&p)
	return p, ok
}

// count converts a JSON numeric field to an int, returning 0 if missing or invalid.
func count(value any) int {
	n, _ := value.(float64)
	return int(n)
}

// detailed joins text and detail with a separator when detail is non-empty.
func detailed(text, detail string) string {
	if detail == "" {
		return text
	}
	return text + " · " + detail
}

// plain collapses text to a single line and strips ANSI escape sequences.
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// landed returns the final page URL after navigation, or "" while pending.
func landed(call toolsapp.Call) string {
	var p struct {
		URL string `json:"url"`
	}
	call.Decode(&p)
	return plain(p.URL)
}

// pageText formats truncated snapshot lines and returns the file path holding the full snapshot if stored.
func pageText(snapshot string, look theme.Theme) ([]string, string) {
	text, left, stored := camofoxtools.Cut(snapshot)
	rows := toolsapp.Text(text)
	if left > 0 && stored == "" {
		rows = append(rows, render.Dim(strs.Count(left, "more line")+" omitted.", look))
	}
	return rows, stored
}

// kept builds a KeptText reference when the full snapshot is stored on disk.
func kept(stored string, from, to int) []toolsapp.KeptText {
	if stored == "" {
		return nil
	}
	return []toolsapp.KeptText{{Path: stored, From: from, To: to}}
}

// opened renders navigation results with title, element count, warnings, VNC link, and snapshot text.
func opened(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	head := render.Heading(strs.Filled(plain(p.Title), plain(p.URL)), look)
	if n := count(p.Elements); n > 0 {
		head += render.Dim(" · "+strs.Count(n, "element"), look)
	}
	shown := &toolsapp.Shown{Head: head, Rows: toolsapp.Notes(look, p.Warning)}
	if vnc := plain(p.VNC); vnc != "" {
		shown.Rows = append(shown.Rows, render.Dim("Watch it live at ", look)+vnc)
	}
	text, stored := pageText(p.Snapshot, look)
	from := len(shown.Rows)
	shown.Rows = append(shown.Rows, text...)
	shown.Kept = kept(stored, from, len(shown.Rows))
	shown.Open = len(shown.Rows) <= openRows && stored == ""
	return shown
}

// read renders snapshot results with element or line counts.
func read(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	rows, stored := pageText(p.Snapshot, look)
	head := "Empty page"
	switch n := count(p.Elements); {
	case n > 0:
		head = strs.Count(n, "element")
	case len(rows) > 0:
		head = strs.Count(len(rows), "line")
	}
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: rows, Open: len(rows) <= openRows && stored == "", Kept: kept(stored, 0, len(rows))}
}

// clicked renders click results with the resulting page URL.
func clicked(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	return &toolsapp.Shown{Head: render.Dim(detailed("Clicked", plain(p.URL)), look)}
}

// typed renders type results showing the redacted typed text.
func typed(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	return &toolsapp.Shown{Head: render.Dim("Typed “"+plain(p.Typed)+"”", look)}
}

func scrolled(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	return &toolsapp.Shown{Head: render.Dim(strings.TrimSpace("Scrolled "+plain(p.Scrolled)), look)}
}

func back(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	if _, ok := decoded(call); !ok {
		return nil
	}
	return &toolsapp.Shown{Head: render.Dim("Went back", look)}
}

func pressed(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	return &toolsapp.Shown{Head: render.Dim(strings.TrimSpace("Pressed "+plain(p.Pressed)), look)}
}

// images renders page image entries with descriptions and URLs.
func images(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	if len(p.Images) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No images", look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim(strs.Count(len(p.Images), "image"), look)}
	for _, image := range p.Images {
		// List images without alt text by URL only.
		lines := []string{render.Dim(plain(image.Src), look)}
		if about := plain(image.Alt); about != "" {
			lines = append([]string{about}, lines...)
		}
		shown.Rows = append(shown.Rows, render.Item(render.Dim(look.Glyphs.Bullet, look), lines, width)...)
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}

// looked renders screenshot analysis results and attached image thumbnails.
func (v views) looked(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		// Render the saved file when oversized results were offloaded to disk.
		return toolsapp.Saved(toolsapp.Call{Result: call.Result}, look)
	}
	data, _, _ := generation.Inline(call.Display)
	picture := toolsapp.PictureOf(data, p.Screenshot, 0)
	lines := toolsapp.Text(p.Analysis)
	head := strs.Count(len(lines), "line")
	if picture != nil {
		head = "Screenshot · " + head
	}
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: lines, Pictures: toolsapp.Pictures(picture), Open: true}
}

// evaluated renders console evaluation results by type.
func evaluated(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	if p.Kind == "" {
		return &toolsapp.Shown{Head: render.Dim("Camofox console log unavailable", look)}
	}
	switch value := p.Result.(type) {
	case nil:
		return &toolsapp.Shown{Head: render.Dim("Returned nothing", look)}
	case string:
		lines := toolsapp.Text(value)
		switch len(lines) {
		case 0:
			return &toolsapp.Shown{Head: render.Dim("Returned empty text", look)}
		case 1:
			return &toolsapp.Shown{Head: render.Dim("Returned “"+lines[0]+"”", look)}
		}
		return &toolsapp.Shown{Head: render.Dim("Text · "+strs.Count(len(lines), "line"), look), Rows: lines, Open: len(lines) <= openRows}
	case bool:
		return &toolsapp.Shown{Head: render.Dim("Returned "+strconv.FormatBool(value), look)}
	case float64:
		return &toolsapp.Shown{Head: render.Dim("Returned "+strconv.FormatFloat(value, 'f', -1, 64), look)}
	case []any:
		rows := toolsapp.Outline(value, width, look)
		return &toolsapp.Shown{Head: render.Dim("List · "+strs.Count(len(value), "item"), look), Rows: rows, Open: len(rows) <= openRows}
	case map[string]any:
		rows := toolsapp.Outline(value, width, look)
		return &toolsapp.Shown{Head: render.Dim("Object · "+strs.Count(len(value), "field"), look), Rows: rows, Open: len(rows) <= openRows}
	}
	return nil
}

// cookiesLine formats the cookie import path and optional domain suffix.
func cookiesLine(call toolsapp.Call) string {
	var args struct {
		Path   string `json:"cookies_path"`
		Suffix string `json:"domain_suffix"`
	}
	if !call.Args(&args) {
		return ""
	}
	if args.Suffix == "" {
		return args.Path
	}
	return args.Path + " · only " + args.Suffix
}

func imported(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	return &toolsapp.Shown{Head: render.Good("Imported "+strs.Count(count(p.Imported), "cookie"), look)}
}
