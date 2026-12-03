package app

import (
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/skills"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// Rows of a list of skills that show without being unfolded
	listOpen = 12
	// Lines of a skill's instructions or of one of its files shown before the rest is counted
	readRows = 60
	// Widest the name of a skill is laid out in a list
	nameWidth = 40
	// Rows of a batch of changes that show without being unfolded
	changesOpen = 8
)

// Start of the note a skill of a plugin is handed the agent under, ended by a bracket and a blank line
const bundleNote = "[Bundle context: "

// Parts of the error of a batch of changes one of which failed: which one, then why, then how the batch was put back
const (
	batchFailed  = ") failed: "
	batchAborted = " The batch was aborted, "
	rolledBack   = "all touched skills rolled back"
)

// Mark of the byte order a file may start with
var byteOrder = string(rune(0xfeff))

// What each action of skill_manage does, as the line beside the call says it and as a change it made is listed
var (
	doing = map[string]string{"create": "new", "patch": "edit", "write_file": "write", "remove_file": "remove", "delete": "delete"}
	did   = map[string]string{"create": "created", "patch": "edited", "write_file": "wrote", "remove_file": "removed"}
)

// How a window shows the skill tools: the skills listed as a table under their count, a skill read as what it is for and what it still
// needs over its instructions, and a change as what it did to each skill
type results struct{}

func (results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: skills.ListTool, Result: skillsListed},
		{Tool: skills.ViewTool, Line: readLine, Result: skillRead, Fails: true},
		{Tool: skills.ManageTool, Line: changeLine, Result: skillsChanged, Fails: true},
	}
}

// One skill a list found
type listedSkill struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Category    *string `json:"category"`
}

// The skills found as a table of their names and what each is for, under their categories when there are several
func skillsListed(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Skills     []listedSkill `json:"skills"`
		Categories []string      `json:"categories"`
	}
	if !call.Decode(&r) {
		return nil
	}
	var args struct {
		Category string `json:"category"`
	}
	call.Args(&args)
	in := ""
	if args.Category != "" {
		in = " in " + args.Category
	}
	if len(r.Skills) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No skills"+in, look)}
	}
	head := strs.Count(len(r.Skills), "skill") + in
	grouped := len(r.Categories) > 1 || len(r.Categories) == 1 && slices.ContainsFunc(r.Skills, func(s listedSkill) bool {
		return strs.Deref(s.Category) == ""
	})
	cols := []render.Column{{Title: "Skill", Max: nameWidth}, {Title: "About", Flex: 1}}
	if grouped {
		head += " · " + strs.Count(len(r.Categories), "category")
		cols = append([]render.Column{{Title: "Category"}}, cols...)
	}
	cells := make([][]string, len(r.Skills))
	last := ""
	for i, skill := range r.Skills {
		cells[i] = []string{skill.Name, strs.Line(skill.Description)}
		if grouped {
			category := strs.Deref(skill.Category)
			shown := category
			if i > 0 && category == last {
				shown = ""
			}
			last = category
			cells[i] = append([]string{shown}, cells[i]...)
		}
	}
	rows := strings.Split(render.Table(cols, cells, width, look), "\n")
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: rows, Open: len(rows) <= listOpen}
}

// The skill read, and the file of it when the call names one
func readLine(call toolsapp.Call) string {
	var args struct {
		Name string `json:"name"`
		File string `json:"file_path"`
	}
	if !call.Args(&args) || args.Name == "" {
		return ""
	}
	if args.File != "" {
		return args.Name + " · " + args.File
	}
	return args.Name
}

// A skill read as what it is for, what it still needs and the files it has over its instructions, folded; one of its files as its lines,
// folded; one read already as unchanged; one that could not be read as why
func skillRead(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	if call.Failed {
		return refused(call, look)
	}
	var r struct {
		Status      string              `json:"status"`
		File        string              `json:"file"`
		Content     string              `json:"content"`
		Description any                 `json:"description"`
		Linked      map[string][]string `json:"linked_files"`
		Missing     []string            `json:"missing_required_environment_variables"`
		Files       []string            `json:"missing_credential_files"`
		Skipped     bool                `json:"setup_skipped"`
		Help        string              `json:"setup_help"`
	}
	if !call.Decode(&r) {
		return nil
	}
	if r.Status == "unchanged" {
		return &toolsapp.Shown{Head: render.Dim("Unchanged since it was read earlier", look)}
	}
	if r.File != "" {
		lines := toolsapp.Text(r.Content)
		if len(lines) == 0 {
			return &toolsapp.Shown{Head: render.Dim("The file is empty", look)}
		}
		return &toolsapp.Shown{Head: render.Dim(strs.Count(len(lines), "line"), look), Rows: toolsapp.Clip(lines, readRows, look)}
	}
	lines := toolsapp.Text(instructions(r.Content))
	var files []string
	for _, group := range slices.Sorted(maps.Keys(r.Linked)) {
		files = append(files, r.Linked[group]...)
	}
	parts := []string{strs.Count(len(lines), "line")}
	if len(files) > 0 {
		parts = append(parts, strs.Count(len(files), "file"))
	}
	head := render.Dim(strings.Join(parts, " · "), look)
	needs := len(r.Missing)+len(r.Files) > 0
	if needs {
		head += render.Warm(" · needs setup", look)
	}
	var rows []string
	if description, ok := r.Description.(string); ok && strs.Line(description) != "" {
		rows = append(rows, strs.Line(description))
	}
	if len(r.Missing) > 0 {
		note := "Needs " + strs.And(r.Missing)
		if r.Skipped {
			note += ", which you skipped"
		}
		rows = append(rows, toolsapp.Notes(look, note)...)
	}
	if len(r.Files) > 0 {
		noun := "the file "
		if len(r.Files) > 1 {
			noun = "the files "
		}
		rows = append(rows, toolsapp.Notes(look, "Needs "+noun+strs.And(r.Files))...)
	}
	if needs && r.Help != "" {
		rows = append(rows, render.Dim(strs.Line(r.Help), look))
	}
	if len(files) > 0 {
		rows = append(rows, render.Dim("Files  ", look)+strings.Join(files, ", "))
	}
	if len(rows) > 0 && len(lines) > 0 {
		rows = append(rows, "")
	}
	rows = append(rows, toolsapp.Clip(lines, readRows, look)...)
	return &toolsapp.Shown{Head: head, Rows: rows, Open: needs}
}

// The instructions of a skill without the note a plugin's skill is handed under and without its frontmatter
func instructions(content string) string {
	if rest, ok := strings.CutPrefix(content, bundleNote); ok {
		if _, after, found := strings.Cut(rest, "]\n\n"); found {
			content = after
		}
	}
	content = strings.TrimPrefix(content, byteOrder)
	rest, ok := strings.CutPrefix(content, "---")
	if !ok {
		return content
	}
	at := strings.Index(rest, "\n---")
	if at < 0 {
		return content
	}
	_, after, _ := strings.Cut(rest[at+len("\n---"):], "\n")
	return after
}

// Each change of the call: what it does to which skill, every skill it touches with how many changes when it makes several
func changeLine(call toolsapp.Call) string {
	ops := operations(call)
	switch len(ops) {
	case 0:
		return ""
	case 1:
		op := ops[0]
		line := strings.TrimSpace(strs.Filled(doing[op.Action], op.Action) + " " + op.Name)
		if op.File != "" && op.Action != "create" && op.Action != "delete" {
			line += " · " + op.File
		}
		return line
	}
	var names []string
	for _, op := range ops {
		if op.Name != "" && !slices.Contains(names, op.Name) {
			names = append(names, op.Name)
		}
	}
	return strs.AndMore(names, 3) + " · " + strs.Count(len(ops), "change")
}

// One change a call of skill_manage asks for
type operation struct {
	Action string `json:"action"`
	Name   string `json:"name"`
	File   string `json:"file_path"`
	Into   string `json:"absorbed_into"`
}

func operations(call toolsapp.Call) []operation {
	var args struct {
		Operations []operation `json:"operations"`
	}
	call.Args(&args)
	return args.Operations
}

// What the changes did: saved, with each skill they touched when there are several, a skill deleted, or why nothing changed
func skillsChanged(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	if call.Failed {
		return unsaved(call, look)
	}
	var r struct {
		Results []operation `json:"results"`
		Moved   bool        `json:"_archived"`
	}
	if !call.Decode(&r) {
		return nil
	}
	ops := operations(call)
	if len(r.Results) == 0 {
		head := "Deleted"
		if r.Moved {
			head = "Archived"
		}
		shown := &toolsapp.Shown{Head: render.Good(head, look), Open: true}
		if len(ops) == 1 && ops[0].Into != "" {
			shown.Rows = []string{render.Dim("Merged into "+ops[0].Into, look)}
		}
		return shown
	}
	head := render.Good("Saved", look)
	if len(r.Results) == 1 {
		return &toolsapp.Shown{Head: head}
	}
	shown := &toolsapp.Shown{Head: head + render.Dim(" · "+strs.Count(len(r.Results), "change"), look), Open: len(r.Results) <= changesOpen}
	for _, op := range r.Results {
		what := strs.Filled(did[op.Action], op.Action)
		if op.File != "" && op.Action != "create" {
			what += " " + op.File
		}
		shown.Rows = append(shown.Rows, render.Good(look.Glyphs.Check, look)+" "+op.Name+render.Dim(" · "+what, look))
	}
	return shown
}

// Why a batch of changes saved nothing: the reason of the change that failed, and whether every skill it touched was put back
func unsaved(call toolsapp.Call, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Error  string `json:"error"`
		Failed *int   `json:"failed_index"`
	}
	if !call.Decode(&r) || strings.TrimSpace(r.Error) == "" {
		return toolsapp.Failure(call, look)
	}
	if r.Failed == nil {
		return &toolsapp.Shown{Head: render.Bad(strs.Full(strs.Opening(r.Error)), look)}
	}
	reason, note := r.Error, rolledBack
	if _, after, ok := strings.Cut(reason, batchFailed); ok {
		reason = after
	}
	if at := strings.LastIndex(reason, batchAborted); at >= 0 {
		reason, note = reason[:at], strings.TrimSuffix(reason[at+len(batchAborted):], ".")
	}
	row := render.Dim("Nothing was saved", look)
	if note != rolledBack {
		row = render.Warm("Some changes could not be undone", look)
	}
	return &toolsapp.Shown{Head: render.Bad(strs.Full(strs.Opening(reason)), look), Rows: []string{row}, Open: true}
}

// Why a skill could not be read, in the first sentence of the refusal, the rest of it being what the agent is told to do
func refused(call toolsapp.Call, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Error string `json:"error"`
	}
	if !call.Decode(&r) || strings.TrimSpace(r.Error) == "" {
		return toolsapp.Failure(call, look)
	}
	return &toolsapp.Shown{Head: render.Bad(strs.Full(strs.Opening(r.Error)), look)}
}
