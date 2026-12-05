// Package app shows x_search calls in a window: the query, the handles and the dates beside the call's title, and the answer with its cited posts
package app

import (
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	xsearchtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/xsearch/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// openRows is the row limit for a result that shows open before it folds.
const openRows = 12

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: xsearchtools.Name, Line: line, Result: answer}}
}

// handles returns the handles from a list or a single handle in the arguments, each with its @.
func handles(value any) []string {
	var named []string
	switch v := value.(type) {
	case string:
		named = []string{v}
	case []any:
		for _, item := range v {
			if text, ok := item.(string); ok {
				named = append(named, text)
			}
		}
	}
	var out []string
	for _, handle := range named {
		if handle = strings.TrimLeft(strings.TrimSpace(handle), "@"); handle != "" {
			out = append(out, "@"+handle)
		}
	}
	return out
}

// line returns the call line: the query, the included or excluded handles, and the date range.
func line(call toolsapp.Call) string {
	var args struct {
		Query    string `json:"query"`
		Allowed  any    `json:"allowed_x_handles"`
		Excluded any    `json:"excluded_x_handles"`
		From     string `json:"from_date"`
		To       string `json:"to_date"`
	}
	if !call.Args(&args) {
		return ""
	}
	parts := []string{strs.Line(args.Query)}
	if allowed := handles(args.Allowed); len(allowed) > 0 {
		parts = append(parts, "from "+strs.And(allowed))
	}
	if excluded := handles(args.Excluded); len(excluded) > 0 {
		parts = append(parts, "not from "+strs.And(excluded))
	}
	from, to := strings.TrimSpace(args.From), strings.TrimSpace(args.To)
	switch {
	case from != "" && to != "":
		parts = append(parts, from+" to "+to)
	case from != "":
		parts = append(parts, "since "+from)
	case to != "":
		parts = append(parts, "until "+to)
	}
	return strings.Join(parts, " · ")
}

// A post or page the answer cites
type source struct {
	URL   string `json:"url"`
	Title string `json:"title"`
}

// The answer xAI gave and the posts it cites, each once
func answer(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Answer    string   `json:"answer"`
		Citations []any    `json:"citations"`
		Inline    []source `json:"inline_citations"`
		Degraded  bool     `json:"degraded"`
	}
	if !call.Decode(&r) {
		return nil
	}
	var cited []source
	add := func(s source) {
		s.URL, s.Title = strs.Line(ansi.Strip(s.URL)), strs.Line(ansi.Strip(s.Title))
		if s.URL != "" && !slices.ContainsFunc(cited, func(c source) bool { return c.URL == s.URL }) {
			cited = append(cited, s)
		}
	}
	for _, citation := range r.Citations {
		switch v := citation.(type) {
		case string:
			add(source{URL: v})
		case map[string]any:
			address, _ := v["url"].(string)
			title, _ := v["title"].(string)
			add(source{URL: address, Title: title})
		}
	}
	for _, s := range r.Inline {
		add(s)
	}
	shown := &toolsapp.Shown{Head: render.Dim("No sources", look)}
	if len(cited) > 0 {
		shown.Head = render.Dim(strs.Count(len(cited), "source"), look)
	}
	if r.Degraded {
		shown.Rows = toolsapp.Notes(look, "No posts were cited, so the filters may have matched nothing.")
	}
	shown.Rows = append(shown.Rows, toolsapp.Text(r.Answer)...)
	var sources []string
	for i, s := range cited {
		lines := []string{render.Dim(s.URL, look)}
		if s.Title != "" && s.Title != s.URL {
			lines = []string{s.Title, render.Dim(s.URL, look)}
		}
		sources = append(sources, render.Item(render.Dim(strconv.Itoa(i+1)+".", look), lines, width)...)
	}
	shown.Rows = render.Blocks(shown.Rows, render.Section("Sources", sources, look))
	shown.Open = len(shown.Rows) <= openRows
	return shown
}
