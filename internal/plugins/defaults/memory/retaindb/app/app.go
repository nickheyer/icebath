// How a window shows the RetainDB tools: the memories that a call found as a list under their count, a read file folded, the stored files
// as a list, and the result of a change in one word. The window never shows a memory ID or a file ID.
package app

import (
	"cmp"

	retaindbmemory "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb/memory"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// listOpen is the number of list rows that show without being unfolded.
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
		{Tool: retaindbmemory.Remember, Line: argument("content"), Result: done("Kept")},
		{Tool: retaindbmemory.Forget, Line: named("a memory"), Result: done("Forgotten")},
		{Tool: retaindbmemory.Upload, Line: uploadLine, Result: uploaded},
		{Tool: retaindbmemory.Files, Line: argument("prefix"), Result: files},
		{Tool: retaindbmemory.Read, Line: readLine, Result: read},
		{Tool: retaindbmemory.Ingest, Line: named("a file"), Result: done("Searchable now")},
		{Tool: retaindbmemory.Delete, Line: named("a file"), Result: done("Deleted")},
	}
}

// argument returns a call line that shows the text argument under key on one line
func argument(key string) func(toolsapp.Call) string {
	return func(call toolsapp.Call) string {
		var args map[string]any
		call.Args(&args)
		text, _ := args[key].(string)
		return strs.Line(text)
	}
}

// named returns a call line that describes the call target in words, because the ID in the call means nothing to the user
func named(what string) func(toolsapp.Call) string {
	return func(toolsapp.Call) string { return what }
}

// done returns a result head that reports a finished change in one word
func done(word string) func(toolsapp.Call, int, theme.Theme) *toolsapp.Shown {
	return func(_ toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
		return &toolsapp.Shown{Head: render.Good(word, look)}
	}
}

// memory is one memory in a service answer
type memory struct {
	Content string `json:"content"`
	Kind    string `json:"memory_type"`
}

// memories lists the memories under their count, each with its kind when the service includes the kind. When no memory has text, it shows
// only the none text as the head.
func memories(list []memory, none string, look theme.Theme) *toolsapp.Shown {
	var rows []string
	for _, m := range list {
		if text := strs.Line(m.Content); text != "" {
			row := render.Dim(look.Glyphs.Bullet, look) + " " + text
			if m.Kind != "" {
				row += render.Dim(" · "+m.Kind, look)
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

// recalled shows what the service knows about the user and the memories relevant to the task, with each group as a section of bulleted
// items at the width.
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
			items = append(items, render.Item(render.Dim(look.Glyphs.Bullet, look), []string{strs.Line(item)}, width)...)
		}
		sections = append(sections, render.Section(group.title, items, look))
	}
	shown.Rows = render.Blocks(sections...)
	shown.Open = len(shown.Rows) <= listOpen
	return shown
}

// uploadLine returns the local path for the uploaded file, followed by the store path when the call includes a store path
func uploadLine(call toolsapp.Call) string {
	var args struct {
		Local  string `json:"local_path"`
		Remote string `json:"remote_path"`
	}
	call.Args(&args)
	if args.Remote == "" {
		return args.Local
	}
	return args.Local + " → " + args.Remote
}

// uploaded shows the store address for the uploaded file, and whether the upload made the file searchable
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
	if r.File.Address != "" {
		head += render.Dim(" · "+r.File.Address, look)
	}
	if r.Ingest != nil {
		head += render.Dim(" · searchable", look)
	}
	return &toolsapp.Shown{Head: head}
}

// files lists the stored files, each by its store path or its name, with its size when the service gives the size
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
		row := cmp.Or(file.Path, file.Name)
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

// readLine returns the file name from the read result, or the words a file until the result includes a name
func readLine(call toolsapp.Call) string {
	var r struct {
		Name string `json:"name"`
	}
	if call.Decode(&r) && r.Name != "" {
		return r.Name
	}
	return "a file"
}

// read shows the file text folded under its line count, marked cut short when the service truncated the text, or the reason the file is
// not shown as text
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
		return &toolsapp.Shown{Head: render.Dim(cmp.Or(r.Note, "Not text"), look)}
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
