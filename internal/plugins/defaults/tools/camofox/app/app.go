// How the window shows the camofox tools: the page each opened or read as its lines, what each click, key and scroll did, the images a page
// holds, the screenshot it looked at with what was seen there, a page script's value and the cookies imported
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

const (
	// Most rows of a page's text shown before the rest is counted
	pageRows = 200
	// Most rows a result shows open before it folds
	openRows = 12
)

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// Views of the camofox tools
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

// What a camofox tool answered, as far as the window shows it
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

// The result read, false when it holds none
func decoded(call toolsapp.Call) (page, bool) {
	var p page
	ok := call.Decode(&p)
	return p, ok
}

// Whole number of a count the server gave, 0 for one it gave none of
func count(value any) int {
	n, _ := value.(float64)
	return int(n)
}

// Text and a detail after it, the text alone when there is no detail
func detailed(text, detail string) string {
	if detail == "" {
		return text
	}
	return text + " · " + detail
}

// Text of a page on one line, escape sequences it carries dropped
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// The address the page ended up at, once the call answered. The one asked for until then. The address alone is read of the result, the
// text of the page skipped rather than copied
func landed(call toolsapp.Call) string {
	var p struct {
		URL string `json:"url"`
	}
	call.Decode(&p)
	return plain(p.URL)
}

// Rows of a page's text and a last row counting what was left out, with the file the whole of it is in when it was kept
func pageText(snapshot string, look theme.Theme) []string {
	text, left, stored := camofoxtools.Cut(snapshot)
	lines := toolsapp.Text(text)
	rows := lines[:min(len(lines), pageRows)]
	if more := len(lines) - len(rows) + left; more > 0 {
		note := strs.Count(more, "more line")
		if stored != "" {
			note += " in " + stored
		}
		rows = append(rows, render.Dim(note, look))
	}
	return rows
}

// The page opened under its title and how many things on it can be used, what to note of it and where to watch it, then its text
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
	shown.Rows = append(shown.Rows, pageText(p.Snapshot, look)...)
	shown.Open = len(shown.Rows) <= openRows
	return shown
}

// The text of the page and how many things on it can be used
func read(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	rows := pageText(p.Snapshot, look)
	head := "Nothing on the page"
	switch n := count(p.Elements); {
	case n > 0:
		head = strs.Count(n, "element")
	case len(rows) > 0:
		head = strs.Count(len(rows), "line")
	}
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: rows, Open: len(rows) <= openRows}
}

// Where the page is after the click
func clicked(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	return &toolsapp.Shown{Head: render.Dim(detailed("Clicked", plain(p.URL)), look)}
}

// What was typed, a secret in it masked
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

// The images of the page, each its description and its address
func images(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	if len(p.Images) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No images", look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim(strs.Count(len(p.Images), "image"), look)}
	for _, image := range p.Images {
		// An image without a description is listed by its address alone
		row := render.Dim(plain(image.Src), look)
		if about := plain(image.Alt); about != "" {
			row = about + render.Dim("  "+plain(image.Src), look)
		}
		shown.Rows = append(shown.Rows, row)
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}

// The screenshot looked at and what the helper model saw in it
func (v views) looked(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		// A result too long for the session that went to a file, which the guard leaves to a view whose call carries a screenshot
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

// What the page script returned: a short value on the head, a text as its lines, a list or object laid out
func evaluated(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	p, ok := decoded(call)
	if !ok {
		return nil
	}
	if p.Kind == "" {
		return &toolsapp.Shown{Head: render.Dim("Camofox has no console log", look)}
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

// The cookie file, and the sites it is kept to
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
