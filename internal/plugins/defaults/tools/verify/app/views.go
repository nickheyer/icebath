package app

import (
	"strconv"
	"strings"

	verifytools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Lines of what a step that failed printed last shown in the window, its end kept
const tailRows = 20

// Columns of the tables of a recipe and of a run
var (
	recipeColumns = []render.Column{{Title: "Step"}, {Title: "Runs", Flex: 1}}
	runColumns    = []render.Column{{Title: "Step"}, {Title: "Result"}, {Title: "Time", Right: true}, {Title: "Command", Flex: 1}}
)

// How the window shows the tool that verifies a project: the folder and the steps asked for beside its title, the recipe as a table of its
// steps for a call that only reads it, otherwise how each step went with the last lines of each that failed
type results struct{}

func (results) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: verifytools.Project, Line: verifyLine, Result: verifyResult, Fails: true}}
}

// The folder of the project, and what of it the call runs when not every step
func verifyLine(call toolsapp.Call) string {
	var args struct {
		Path       string   `json:"path"`
		Phases     []string `json:"phases"`
		SkipStart  bool     `json:"skip_start"`
		DetectOnly bool     `json:"detect_only"`
	}
	call.Args(&args)
	var r struct {
		Root string `json:"root"`
	}
	folder := strings.TrimSpace(args.Path)
	if call.Decode(&r) && r.Root != "" {
		folder = r.Root
	}
	parts := []string{fsx.Tilde(strs.Filled(folder, "this folder"))}
	switch {
	case args.DetectOnly:
		parts = append(parts, "recipe")
	case len(args.Phases) > 0:
		words := make([]string, len(args.Phases))
		for i, phase := range args.Phases {
			words[i] = strings.ToLower(verifytools.Word(phase))
		}
		parts = append(parts, strs.And(words))
	case args.SkipStart:
		parts = append(parts, "without starting the app")
	}
	return strings.Join(parts, " · ")
}

// What the tool answers, as far as the window shows it
type verified struct {
	Source string `json:"source"`
	Saved  string `json:"saved"`
	Recipe struct {
		Name      string   `json:"name"`
		Bootstrap []string `json:"bootstrap"`
		Build     []string `json:"build"`
		Test      []string `json:"test"`
		Start     string   `json:"start"`
		Port      int      `json:"port"`
		Path      string   `json:"readinessPath"`
		Evidence  []string `json:"evidence"`
	} `json:"recipe"`
	OK     bool `json:"ok"`
	Result *struct {
		Phases []struct {
			Phase    string  `json:"phase"`
			Command  string  `json:"command"`
			Duration float64 `json:"duration"`
			OK       bool    `json:"ok"`
			TimedOut bool    `json:"timedOut"`
			Tail     string  `json:"outputTail"`
		} `json:"phases"`
		Readiness *struct {
			URL      string  `json:"url"`
			Ready    bool    `json:"ready"`
			Status   *int    `json:"statusCode"`
			Duration float64 `json:"duration"`
			Error    *string `json:"error"`
			Tail     string  `json:"outputTail"`
		} `json:"readiness"`
	} `json:"result"`
}

// The recipe read, or how each step of the run went, under what the recipe is of. A run the approvals stopped as what the user was told
// of it, any other failure as its sentence
func verifyResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	if call.Failed {
		var refused struct {
			Summary string `json:"user_summary"`
		}
		if call.Decode(&refused) && refused.Summary != "" {
			return &toolsapp.Shown{Head: render.Warm(refused.Summary, look)}
		}
		return toolsapp.Failure(call, look)
	}
	var r verified
	if !call.Decode(&r) {
		return nil
	}
	// The folder is on the line beside the title already
	about := verifytools.Described(r.Recipe.Name, "", r.Source == "manifest")
	if r.Saved != "" {
		about += " · saved"
	}
	if r.Result == nil {
		shown := &toolsapp.Shown{Head: render.Dim(about, look), Open: true}
		cells := recipeTable(r.Recipe.Bootstrap, r.Recipe.Build, r.Recipe.Test, r.Recipe.Start, r.Recipe.Port, r.Recipe.Path)
		if len(cells) == 0 {
			shown.Rows = append(shown.Rows, toolsapp.Notes(look, "It runs nothing")...)
		} else {
			shown.Rows = append(shown.Rows, strings.Split(render.Table(recipeColumns, cells, width, look), "\n")...)
		}
		if len(r.Recipe.Evidence) > 0 {
			shown.Rows = append(shown.Rows, render.Heading("Found", look))
		}
		for _, line := range r.Recipe.Evidence {
			shown.Rows = append(shown.Rows, render.Dim(line, look))
		}
		return shown
	}
	head := render.Good("Every step passed", look)
	if !r.OK {
		head = render.Bad("Not every step passed", look)
	}
	shown := &toolsapp.Shown{Head: head + render.Dim(" · "+about, look), Open: !r.OK}
	var cells [][]string
	for _, p := range r.Result.Phases {
		cells = append(cells, stepCells(p.Phase, p.OK, p.TimedOut, p.Duration, p.Command))
	}
	ready := r.Result.Readiness
	if ready != nil {
		cells = append(cells, stepCells("start", ready.Ready, false, ready.Duration, r.Recipe.Start))
	}
	if len(cells) == 0 {
		shown.Rows = append(shown.Rows, toolsapp.Notes(look, "No step ran")...)
	} else {
		shown.Rows = append(shown.Rows, strings.Split(render.Table(runColumns, cells, width, look), "\n")...)
	}
	if ready != nil {
		status, failure := 0, ""
		if ready.Status != nil {
			status = *ready.Status
		}
		if ready.Error != nil {
			failure = *ready.Error
		}
		answered := verifytools.Answered(ready.URL, ready.Ready, int32(status), failure)
		if ready.Ready {
			shown.Rows = append(shown.Rows, render.Good(answered, look))
		} else {
			shown.Rows = append(shown.Rows, render.Bad(answered, look))
		}
	}
	for _, p := range r.Result.Phases {
		if !p.OK {
			shown.Rows = append(shown.Rows, printed("Last lines of "+strings.ToLower(verifytools.Word(p.Phase))+", "+p.Command, p.Tail, look)...)
		}
	}
	if ready != nil && !ready.Ready {
		shown.Rows = append(shown.Rows, printed("Last lines of the app", ready.Tail, look)...)
	}
	return shown
}

// Rows of a recipe: each command of its steps by the step it is of, then the command that starts the app, its port and its path
func recipeTable(bootstrap, build, test []string, start string, port int, path string) [][]string {
	var rows [][]string
	for _, step := range []struct {
		name     string
		commands []string
	}{{"bootstrap", bootstrap}, {"build", build}, {"test", test}} {
		for _, command := range step.commands {
			rows = append(rows, []string{verifytools.Word(step.name), command})
		}
	}
	if start != "" {
		rows = append(rows, []string{verifytools.Word("start"), start})
	}
	if port != 0 {
		rows = append(rows, []string{"Port", strconv.Itoa(port)})
	}
	if path != "" {
		rows = append(rows, []string{"Path", path})
	}
	return rows
}

// Row of one step of a run: its word, how it went, how long it took and what it ran
func stepCells(step string, ok, timedOut bool, seconds float64, command string) []string {
	return []string{verifytools.Word(step), verifytools.Outcome(ok, timedOut), verifytools.Took(seconds), command}
}

// The last lines a step printed under its heading, none when it printed nothing
func printed(heading, text string, look theme.Theme) []string {
	lines := toolsapp.Text(text)
	if len(lines) == 0 {
		return nil
	}
	rows := []string{render.Heading(heading, look)}
	if len(lines) > tailRows {
		rows = append(rows, render.Dim(strs.Count(len(lines)-tailRows, "earlier line"), look))
		lines = lines[len(lines)-tailRows:]
	}
	for _, line := range lines {
		rows = append(rows, render.Dim(line, look))
	}
	return rows
}
