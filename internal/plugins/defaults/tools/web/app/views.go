package app

import (
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	webtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// openRows is the number of rows a result shows open before it folds.
const openRows = 12

// results shows the web tools in the window
type results struct{}

// Views shows the web_search hits as titles, addresses and snippets, and the web_extract pages as their text
func (results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: webtools.Search, Result: searched},
		{Tool: webtools.Extract, Line: extractLine, Result: extracted},
	}
}

// plain returns web page text on one line and drops the escape sequences in it
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// searched returns a numbered list of the search hits at the width: each hit's title, address and snippet, set under its number.
func searched(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Data    *struct {
			Web []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"web"`
			Rescued string `json:"rescued_from"`
		} `json:"data"`
	}
	if !call.Decode(&r) {
		return nil
	}
	if !r.Success {
		return &toolsapp.Shown{Head: render.Bad(strs.Full(strs.Filled(r.Error, "The search failed")), look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim("Nothing found", look)}
	if r.Data == nil {
		return shown
	}
	if r.Data.Rescued != "" {
		shown.Rows = toolsapp.Notes(look, "Your search service failed, so a free one answered.")
	}
	if len(r.Data.Web) > 0 {
		shown.Head = render.Dim(strs.Count(len(r.Data.Web), "result"), look)
	}
	for i, hit := range r.Data.Web {
		address := plain(hit.URL)
		title := strs.Filled(plain(hit.Title), address)
		lines := []string{render.Heading(title, look)}
		if address != "" && address != title {
			lines = append(lines, render.Dim(address, look))
		}
		if about := plain(hit.Description); about != "" {
			lines = append(lines, about)
		}
		shown.Rows = append(shown.Rows, render.Item(render.Heading(strconv.Itoa(i+1)+".", look), lines, width)...)
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}

// extractLine returns the first requested address and a count for the other requested pages
func extractLine(call toolsapp.Call) string {
	var args struct {
		URLs []any `json:"urls"`
	}
	if !call.Args(&args) {
		return ""
	}
	var urls []string
	for _, item := range args.URLs {
		switch v := item.(type) {
		case string:
			urls = append(urls, v)
		case map[string]any:
			address, _ := v["url"].(string)
			if address == "" {
				address, _ = v["href"].(string)
			}
			urls = append(urls, address)
		}
	}
	switch len(urls) {
	case 0:
		return ""
	case 1:
		return urls[0]
	}
	return urls[0] + " and " + strs.Count(len(urls)-1, "more page")
}

// read is one page that the call read
type read struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Content string `json:"content"`
	Error   string `json:"error"`
}

// extracted shows the text for each page read under the page title, and the reason for each page that could not be read
func extracted(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Results []read `json:"results"`
		Error   string `json:"error"`
	}
	if !call.Decode(&r) {
		return nil
	}
	switch len(r.Results) {
	case 0:
		return &toolsapp.Shown{Head: render.Dim(strs.Full(strs.Filled(r.Error, "Nothing came back")), look)}
	case 1:
		one := r.Results[0]
		if one.Error != "" {
			return &toolsapp.Shown{Head: render.Bad(strs.Full(plain(one.Error)), look)}
		}
		text := pageText(one.Content, look)
		head := render.Dim(strs.Count(text.lines, "line"), look)
		if title := plain(one.Title); title != "" {
			head = render.Heading(title, look) + render.Dim(" · ", look) + head
		}
		shown := &toolsapp.Shown{Head: head, Rows: text.rows, Open: len(text.rows) <= openRows}
		if text.stored != "" {
			shown.Kept, shown.Open = []toolsapp.KeptText{{Path: text.stored, To: len(text.rows)}}, false
		}
		return shown
	}
	failed := 0
	shown := &toolsapp.Shown{}
	for _, got := range r.Results {
		// Each page is a block, a gap below the previous page block, with its text nested under its name
		if len(shown.Rows) > 0 {
			shown.Rows = append(shown.Rows, make([]string, space.Gap)...)
		}
		name := render.Heading(strs.Filled(plain(got.Title), plain(got.URL)), look)
		if got.Error != "" {
			failed++
			shown.Rows = append(shown.Rows, name, render.Nested(1, render.Bad(strs.Full(plain(got.Error)), look)))
			continue
		}
		text := pageText(got.Content, look)
		shown.Rows = append(shown.Rows, name+render.Dim(" · "+strs.Count(text.lines, "line"), look))
		from := len(shown.Rows)
		for _, row := range text.rows {
			shown.Rows = append(shown.Rows, render.Nested(1, row))
		}
		if text.stored != "" {
			shown.Kept = append(shown.Kept, toolsapp.KeptText{Path: text.stored, From: from, To: len(shown.Rows)})
		}
	}
	head := strs.Count(len(r.Results), "page")
	if failed > 0 {
		head += " · " + strconv.Itoa(failed) + " could not be read"
	}
	shown.Head = render.Dim(head, look)
	return shown
}

// pageLines is a page's text in a view: its rows, how many lines the model got, and the page's kept file when the model got only part.
type pageLines struct {
	rows   []string
	lines  int
	stored string
}

// pageText returns every line of the page text that the model got. Where the model got only part, the left-out middle's marker shows as a
// dim line, and the page's kept file is named so the window shows it in full once the fold opens. A page cut with no kept file ends in
// one plain line saying only part was kept.
func pageText(content string, look theme.Theme) pageLines {
	cut, stored := false, ""
	if at := strings.LastIndex(content, "\n"+webtools.Truncated+"\n"); at >= 0 {
		for line := range strings.SplitSeq(content[at:], "\n") {
			if path, ok := strings.CutPrefix(line, webtools.SavedTo); ok {
				stored = strings.TrimSpace(path)
			}
		}
		content, cut = content[:at], true
	}
	lines := toolsapp.Text(content)
	rows := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		if line == webtools.Omitted {
			line = render.Dim("The page's middle is left out here.", look)
		}
		rows = append(rows, line)
	}
	if cut && stored == "" {
		rows = append(rows, render.Dim("Only part of this page was kept.", look))
	}
	return pageLines{rows: rows, lines: len(lines), stored: stored}
}
