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
	// listOpen is the maximum row count for a skill list that shows unfolded
	listOpen = 12
	// changesOpen is the maximum row count for a change batch that shows unfolded
	changesOpen = 8
)

// bundleNote starts the note that comes before plugin skill instructions sent to the agent. A bracket and a blank line end the note.
const bundleNote = "[Bundle context: "

// batchFailed and batchAborted split the error for a failed change batch into the failed change, the reason and the rollback note.
// rolledBack is the note when every touched skill was rolled back.
const (
	batchFailed  = ") failed: "
	batchAborted = " The batch was aborted, "
	rolledBack   = "all touched skills rolled back"
)

// byteOrder is the byte order mark that may start a file.
var byteOrder = string(rune(0xfeff))

// doing maps each skill_manage action to the verb on the line beside the call, and did maps it to the verb in the list of saved changes.
var (
	doing = map[string]string{"create": "new", "patch": "edit", "write_file": "write", "remove_file": "remove", "delete": "delete"}
	did   = map[string]string{"create": "created", "patch": "edited", "write_file": "wrote", "remove_file": "removed"}
)

// results gives the window views for the skill tools: the skill list as a table under its count, a read skill with its description and
// missing setup above its instructions, and the result for each skill change.
type results struct{}

func (results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: skills.ListTool, Result: skillsListed},
		{Tool: skills.ViewTool, Line: readLine, Result: skillRead, Fails: true},
		{Tool: skills.ManageTool, Line: changeLine, Result: skillsChanged, Fails: true},
	}
}

// listedSkill is one skill in a skill list result.
type listedSkill struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Category    *string `json:"category"`
}

// skillsListed shows the skills found as a table of names and descriptions. It adds a category column when the skills span more than
// one category, and a skill without a category counts as a separate group. The skills' words read safe to draw.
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
	if category := plain(args.Category); category != "" {
		in = " in " + category
	}
	if len(r.Skills) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No skills"+in, look)}
	}
	head := strs.Count(len(r.Skills), "skill") + in
	grouped := len(r.Categories) > 1 || len(r.Categories) == 1 && slices.ContainsFunc(r.Skills, func(s listedSkill) bool {
		return strs.Deref(s.Category) == ""
	})
	cols := []render.Column{{Title: "Skill"}, {Title: "About", Flex: 1}}
	if grouped {
		head += " · " + strs.Count(len(r.Categories), "category")
		cols = append([]render.Column{{Title: "Category"}}, cols...)
	}
	cells := make([][]string, len(r.Skills))
	last := ""
	for i, skill := range r.Skills {
		cells[i] = []string{plain(skill.Name), plain(skill.Description)}
		if grouped {
			category := plain(strs.Deref(skill.Category))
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

// readLine shows the skill name from the call, and the file path when the call reads a single file in the skill, both safe to draw.
func readLine(call toolsapp.Call) string {
	var args struct {
		Name string `json:"name"`
		File string `json:"file_path"`
	}
	if !call.Args(&args) || args.Name == "" {
		return ""
	}
	if args.File != "" {
		return plain(args.Name) + " · " + plain(args.File)
	}
	return plain(args.Name)
}

// skillRead shows a skill with its description, its missing setup and its files above its instructions, folded unless setup is missing.
// A single skill file shows its lines, folded. A skill read earlier shows as unchanged, and a skill that could not be read shows the
// reason. The skill's author wrote all of it, so it is made safe to draw first, and a carriage return in it breaks the line rather than
// hiding the words before it.
func skillRead(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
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
		lines := toolsapp.Text(drawable(r.Content))
		if len(lines) == 0 {
			return &toolsapp.Shown{Head: render.Dim("The file is empty", look)}
		}
		return &toolsapp.Shown{Head: render.Dim(strs.Count(len(lines), "line"), look), Rows: lines}
	}
	lines := toolsapp.Text(drawable(instructions(r.Content)))
	var files []string
	for _, group := range slices.Sorted(maps.Keys(r.Linked)) {
		files = append(files, plainAll(r.Linked[group])...)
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
	if description, ok := r.Description.(string); ok && plain(description) != "" {
		rows = append(rows, plain(description))
	}
	if len(r.Missing) > 0 {
		note := "Needs " + strs.And(plainAll(r.Missing))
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
		rows = append(rows, toolsapp.Notes(look, "Needs "+noun+strs.And(plainAll(r.Files)))...)
	}
	if needs && plain(r.Help) != "" {
		rows = append(rows, render.Dim(plain(r.Help), look))
	}
	rows = render.Blocks(append(rows, render.Facts([]render.Fact{{Label: "Files", Value: strings.Join(files, ", ")}}, width, look)...),
		lines)
	return &toolsapp.Shown{Head: head, Rows: rows, Open: needs}
}

// instructions returns the skill instructions in content. It drops the plugin skill note, a byte order mark and the frontmatter.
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

// changeLine shows the action, the skill and any file for a call with one change. For several changes, it lists every skill touched and
// the change count. The model wrote the call, so its words read safe to draw.
func changeLine(call toolsapp.Call) string {
	ops := operations(call)
	switch len(ops) {
	case 0:
		return ""
	case 1:
		op := ops[0]
		line := strings.TrimSpace(strs.Filled(doing[op.Action], plain(op.Action)) + " " + plain(op.Name))
		if op.File != "" && op.Action != "create" && op.Action != "delete" {
			line += " · " + plain(op.File)
		}
		return line
	}
	var names []string
	for _, op := range ops {
		if name := plain(op.Name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return strs.And(names) + " · " + strs.Count(len(ops), "change")
}

// operation is one change in a skill_manage call.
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

// skillsChanged shows the skill_manage result. Saved changes get a list when there are several, a deleted or archived skill shows any
// merge target, and a failed call shows why nothing was saved.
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
			shown.Rows = []string{render.Dim("Merged into "+plain(ops[0].Into), look)}
		}
		return shown
	}
	head := render.Good("Saved", look)
	if len(r.Results) == 1 {
		return &toolsapp.Shown{Head: head}
	}
	shown := &toolsapp.Shown{Head: head + render.Dim(" · "+strs.Count(len(r.Results), "change"), look), Open: len(r.Results) <= changesOpen}
	for _, op := range r.Results {
		what := strs.Filled(did[op.Action], plain(op.Action))
		if op.File != "" && op.Action != "create" {
			what += " " + plain(op.File)
		}
		shown.Rows = append(shown.Rows, render.Good(look.Glyphs.Check, look)+" "+plain(op.Name)+render.Dim(" · "+what, look))
	}
	return shown
}

// unsaved shows why a failed skill_manage call saved nothing: the error from the failed change, and whether every touched skill was
// rolled back.
func unsaved(call toolsapp.Call, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Error  string `json:"error"`
		Failed *int   `json:"failed_index"`
	}
	if !call.Decode(&r) || strings.TrimSpace(r.Error) == "" {
		return toolsapp.Failure(call, look)
	}
	if r.Failed == nil {
		return &toolsapp.Shown{Head: render.Bad(strs.Full(plain(r.Error)), look)}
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
	return &toolsapp.Shown{Head: render.Bad(strs.Full(plain(reason)), look), Rows: []string{row}, Open: true}
}

// refused shows the full refusal for a skill that could not be read.
func refused(call toolsapp.Call, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Error string `json:"error"`
	}
	if !call.Decode(&r) || strings.TrimSpace(r.Error) == "" {
		return toolsapp.Failure(call, look)
	}
	return &toolsapp.Shown{Head: render.Bad(strs.Full(plain(r.Error)), look)}
}
