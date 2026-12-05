package app

import (
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	webtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// Most rows of the text of a page shown before the rest is counted, of the one page a call read and of each when it read several
	pageRows, pagesRows = 200, 40
	// Most rows a result shows open before it folds
	openRows = 12
)

// Views of the web tools
type results struct{}

// web_search shows what it found as titles, addresses and snippets, web_extract the pages it read as their text
func (results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: webtools.Search, Result: searched},
		{Tool: webtools.Extract, Line: extractLine, Result: extracted},
	}
}

// Text of a web page on one line, escape sequences it carries dropped
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// What the search found, each hit its title, its address and its snippet
func searched(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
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
		number := strconv.Itoa(i+1) + ". "
		under := strings.Repeat(" ", len(number))
		shown.Rows = append(shown.Rows, render.Heading(number+title, look))
		if address != "" && address != title {
			shown.Rows = append(shown.Rows, under+render.Dim(address, look))
		}
		if about := plain(hit.Description); about != "" {
			shown.Rows = append(shown.Rows, under+about)
		}
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}

// The first address asked for, and how many more there are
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

// One page as the call read it
type read struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Content string `json:"content"`
	Error   string `json:"error"`
}

// The pages read as their text under their titles, a page that could not be read as why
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
		rows, lines := pageText(one.Content, pageRows, look)
		head := render.Dim(strs.Count(lines, "line"), look)
		if title := plain(one.Title); title != "" {
			head = render.Heading(title, look) + render.Dim(" · ", look) + head
		}
		return &toolsapp.Shown{Head: head, Rows: rows, Open: len(rows) <= openRows}
	}
	failed := 0
	shown := &toolsapp.Shown{}
	for _, got := range r.Results {
		name := render.Heading(strs.Filled(plain(got.Title), plain(got.URL)), look)
		if got.Error != "" {
			failed++
			shown.Rows = append(shown.Rows, name, "  "+render.Bad(strs.Full(plain(got.Error)), look))
			continue
		}
		rows, lines := pageText(got.Content, pagesRows, look)
		shown.Rows = append(shown.Rows, name+render.Dim(" · "+strs.Count(lines, "line"), look))
		for _, row := range rows {
			shown.Rows = append(shown.Rows, "  "+row)
		}
	}
	head := strs.Count(len(r.Results), "page")
	if failed > 0 {
		head += " · " + strconv.Itoa(failed) + " could not be read"
	}
	shown.Head = render.Dim(head, look)
	return shown
}

// Rows of the text of a page, at most keep of its lines with the middle a cut left out marked, the rest counted, and where the whole of
// it is when it was cut to fit. And how many lines it came with
func pageText(content string, keep int, look theme.Theme) ([]string, int) {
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
	rows := make([]string, 0, min(len(lines), keep)+2)
	for _, line := range lines[:min(len(lines), keep)] {
		if line == webtools.Omitted {
			line = render.Dim(look.Glyphs.Ellipsis, look)
		}
		rows = append(rows, line)
	}
	if len(lines) > keep {
		rows = append(rows, render.Dim(strs.Count(len(lines)-keep, "more line"), look))
	}
	switch {
	case cut && stored != "":
		rows = append(rows, render.Dim("Cut to fit. The whole page is in "+stored, look))
	case cut:
		rows = append(rows, render.Dim("Cut to fit", look))
	}
	return rows, len(lines)
}
