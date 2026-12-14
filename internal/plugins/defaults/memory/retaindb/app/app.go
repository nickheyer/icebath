// Package app renders RetainDB tool calls and results in the chat view without exposing internal IDs.
package app

import (
	"cmp"

	retaindbmemory "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb/memory"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// listOpen is the maximum number of list rows shown expanded by default.
const listOpen = 12

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: retaindbmemory.Profile, Result: profile},
		{Tool: retaindbmemory.Search, Line: argument("query"), Result: search},
		{Tool: retaindbmemory.Context, Line: argument("query"), Result: recalled},
		{Tool: retaindbmemory.Remember, Line: argument("content"), Result: done("Saved")},
		{Tool: retaindbmemory.Forget, Line: named("a memory"), Result: done("Forgotten")},
		{Tool: retaindbmemory.Upload, Line: uploadLine, Result: uploaded},
		{Tool: retaindbmemory.Files, Line: argument("prefix"), Result: files},
		{Tool: retaindbmemory.Read, Line: readLine, Result: read},
		{Tool: retaindbmemory.Ingest, Line: named("a file"), Result: done("Searchable now")},
		{Tool: retaindbmemory.Delete, Line: named("a file"), Result: done("Deleted")},
	}
}

// argument returns a call line formatter that displays the string argument for key.
func argument(key string) func(toolsapp.Call) string {
	return func(call toolsapp.Call) string {
		var args map[string]any
		call.Args(&args)
		text, _ := args[key].(string)
		return render.CleanLine(text)
	}
}

// named returns a static call line label when the call identifies its target by an opaque ID.
func named(what string) func(toolsapp.Call) string {
	return func(toolsapp.Call) string { return what }
}

// done returns a result renderer displaying a one-word confirmation.
func done(word string) func(toolsapp.Call, int, theme.Theme) *toolsapp.Shown {
	return func(_ toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
		return &toolsapp.Shown{Head: render.Good(word, look)}
	}
}

// memory represents a memory entry in a RetainDB response.
type memory struct {
	Content string `json:"content"`
	Kind    string `json:"memory_type"`
}

// memories renders a list of memories with their count, or a dim fallback message when empty.
func memories(list []memory, none string, look theme.Theme) *toolsapp.Shown {
	var rows []string
	for _, m := range list {
		if text := render.CleanLine(m.Content); text != "" {
			row := render.Dim(look.Glyphs.Bullet, look) + " " + text
			if kind := render.CleanLine(m.Kind); kind != "" {
				row += render.Dim(" · "+kind, look)
			}
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return &toolsapp.Shown{Head: render.Dim(none, look)}
	}
	return &toolsapp.Shown{Head: render.Dim(strs.Count(len(rows), "memory"), look), Rows: rows, Open: len(rows) <= listOpen}
}

func profile(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Memories []memory `json:"memories"`
	}
	if !call.Decode(&r) {
		return nil
	}
	return memories(r.Memories, "No memories about you yet", look)
}

func search(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Results []memory `json:"results"`
	}
	if !call.Decode(&r) {
		return nil
	}
	return memories(r.Results, "Nothing found", look)
}

// recalled renders user profile facts and relevant memories as bulleted sections.
func recalled(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Profile  []string `json:"profile"`
		Relevant []string `json:"relevant"`
	}
	if !call.Decode(&r) {
		return nil
	}
	if len(r.Profile)+len(r.Relevant) == 0 {
		return &toolsapp.Shown{Head: render.Dim(retaindbmemory.Unrelated, look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim(strs.Count(len(r.Profile)+len(r.Relevant), "memory"), look)}
	var sections [][]string
	for _, group := range []struct {
		title string
		items []string
	}{{"Known about you", r.Profile}, {"Relevant", r.Relevant}} {
		var items []string
		for _, item := range group.items {
			items = append(items, render.Item(render.Dim(look.Glyphs.Bullet, look), []string{render.CleanLine(item)}, width)...)
		}
		sections = append(sections, render.Section(group.title, items, look))
	}
	shown.Rows = render.Blocks(sections...)
	shown.Open = len(shown.Rows) <= listOpen
	return shown
}

// uploadLine formats the local path and optional remote store path for an upload call.
func uploadLine(call toolsapp.Call) string {
	var args struct {
		Local  string `json:"local_path"`
		Remote string `json:"remote_path"`
	}
	call.Args(&args)
	local, remote := render.CleanLine(args.Local), render.CleanLine(args.Remote)
	if remote == "" {
		return local
	}
	return local + " → " + remote
}

// uploaded shows the resulting store URI and whether ingestion was requested.
func uploaded(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		File struct {
			Address string `json:"rdb_uri"`
		} `json:"file"`
		Ingest any `json:"ingest"`
	}
	if !call.Decode(&r) {
		return nil
	}
	head := render.Good("Uploaded", look)
	if addr := render.CleanLine(r.File.Address); addr != "" {
		head += render.Dim(" · "+addr, look)
	}
	if r.Ingest != nil {
		head += render.Dim(" · searchable", look)
	}
	return &toolsapp.Shown{Head: head}
}

// files lists stored files with their paths and sizes.
func files(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Files []struct {
			Path string  `json:"path"`
			Name string  `json:"name"`
			Size float64 `json:"size"`
		} `json:"files"`
	}
	if !call.Decode(&r) {
		return nil
	}
	if len(r.Files) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No files", look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim(strs.Count(len(r.Files), "file"), look), Open: len(r.Files) <= listOpen}
	for _, file := range r.Files {
		row := render.CleanLine(cmp.Or(file.Path, file.Name))
		if file.Size > 0 {
			size := render.Dim(strs.Size(file.Size), look)
			if row != "" {
				size = render.Dim(" · ", look) + size
			}
			row += size
		}
		shown.Rows = append(shown.Rows, row)
	}
	return shown
}

// readLine displays the file name from a read result, falling back to "a file".
func readLine(call toolsapp.Call) string {
	var r struct {
		Name string `json:"name"`
	}
	if call.Decode(&r) {
		if name := render.CleanLine(r.Name); name != "" {
			return name
		}
	}
	return "a file"
}

// read renders stored file content folded by default, or a note when the file is binary or empty.
func read(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Content *string `json:"content"`
		Note    string  `json:"note"`
		Cut     bool    `json:"truncated"`
	}
	if !call.Decode(&r) {
		return nil
	}
	if r.Content == nil {
		return &toolsapp.Shown{Head: render.Dim(cmp.Or(render.CleanLine(r.Note), "Not text"), look)}
	}
	lines := toolsapp.Text(*r.Content)
	if len(lines) == 0 {
		return &toolsapp.Shown{Head: render.Dim("The file is empty", look)}
	}
	head := strs.Count(len(lines), "line")
	if r.Cut {
		head += " · cut short"
	}
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: lines}
}
