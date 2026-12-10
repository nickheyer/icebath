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

// results registers UI renderers for web tools.
type results struct{}

// Views returns UI renderers for web_search and web_extract.
func (results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: webtools.Search, Result: searched},
		{Tool: webtools.Extract, Line: extractLine, Result: extracted},
	}
}

// plain strips ANSI escape sequences and collapses text to a single line.
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// searched renders web_search results in a numbered list.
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
		shown.Rows = toolsapp.Notes(look, "Primary search service failed. Fell back to a free service.")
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

// extractLine formats the summary line for a web_extract call.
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

// read decodes a single extracted page entry.
type read struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Content string `json:"content"`
	Error   string `json:"error"`
}

// extracted renders extracted page contents and per-URL errors.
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
		// Separate multi-page blocks with vertical spacing and indent content under each title.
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

// pageLines stores rendered page rows, line count, and optional path to the full saved text.
type pageLines struct {
	rows   []string
	lines  int
	stored string
}

// pageText parses page lines, replaces truncation markers with UI hints, and extracts the saved full-text path.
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
			line = render.Dim("Middle of page omitted here.", look)
		}
		rows = append(rows, line)
	}
	if cut && stored == "" {
		rows = append(rows, render.Dim("Only part of this page was returned.", look))
	}
	return pageLines{rows: rows, lines: len(lines), stored: stored}
}
