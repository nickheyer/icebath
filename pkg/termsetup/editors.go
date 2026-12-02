package termsetup

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folder of the settings of each editor of the VS Code family whose terminal the setup gives its keys, by its id: alpha's three, and
// Insiders and VSCodium, which keep theirs the same way
var editors = map[string]string{"vscode": "Code", "insiders": "Code - Insiders", "vscodium": "VSCodium", "cursor": "Cursor",
	"windsurf": "Windsurf"}

// Command of the editors that has their terminal send a sequence
const sendSequence = "workbench.action.terminal.sendSequence"

// One entry of a keybindings file as far as the setup reads it, a field that is absent or no text left nil
type binding struct {
	key, command, when, text *string
}

// Bindings the setup adds to an editor of the VS Code family, alpha's exactly: shift+enter, ctrl+enter and cmd+enter break a line, cmd+z
// and shift+cmd+z undo and redo, and on macOS cmd+c copies the selection, first
func bindingsFor(goos string) []binding {
	send := func(key, when, text string) binding {
		command := sendSequence
		return binding{key: &key, command: &command, when: &when, text: &text}
	}
	base := []binding{
		send("shift+enter", "terminalFocus", shiftEnter),
		send("ctrl+enter", "terminalFocus", ctrlEnter),
		send("cmd+enter", "terminalFocus", superEnter),
		send("cmd+z", "terminalFocus", superZ),
		send("shift+cmd+z", "terminalFocus", shiftSupZ),
	}
	if goos == "darwin" {
		return append([]binding{send("cmd+c", "terminalFocus && terminalTextSelected", copyKey)}, base...)
	}
	return base
}

// Folder of the settings of an editor on the system, alpha's: Application Support on macOS, APPDATA on Windows, the XDG folder elsewhere;
// empty where the system gives none
func editorDir(app string, sys System) string {
	switch sys.GOOS {
	case "darwin":
		return underHome(sys, "Library", "Application Support", app, "User")
	case "windows":
		if appData := sys.Env("APPDATA"); appData != "" {
			return filepath.Join(appData, app, "User")
		}
		return ""
	}
	return filepath.Join(configHome(sys), app, "User")
}

// Member of a JSON object: its name and its value
type member struct {
	name  string
	value json.RawMessage
}

// Members of a JSON object in their order, false for anything that is no object
func members(raw json.RawMessage) ([]member, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var out []member
	for dec.More() {
		tok, err := dec.Token()
		name, isName := tok.(string)
		if err != nil || !isName {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		out = append(out, member{name: name, value: value})
	}
	return out, true
}

// Reads one entry of a keybindings file, false for one that is no object
func readBinding(raw json.RawMessage) (binding, bool) {
	fields, ok := members(raw)
	if !ok {
		return binding{}, false
	}
	var b binding
	for _, field := range fields {
		switch field.name {
		case "key":
			b.key = text(field.value)
		case "command":
			b.command = text(field.value)
		case "when":
			b.when = text(field.value)
		case "args":
			b.text = nil
			if args, ok := members(field.value); ok {
				for _, arg := range args {
					if arg.name == "text" {
						b.text = text(arg.value)
					}
				}
			}
		}
	}
	return b, true
}

func sameText(a, b *string) bool { return a != nil && b != nil && *a == *b }

// Whether an entry of the file is the binding the setup adds
func sameBinding(existing, target binding) bool {
	return sameText(existing.key, target.key) && sameText(existing.command, target.command) && sameText(existing.when, target.when) &&
		sameText(existing.text, target.text)
}

var whenToken = regexp.MustCompile(`!?[A-Za-z_][\w.]*`)

// Whether two when clauses can hold at once, alpha's: an empty clause holds everywhere, a context one needs and the other negates keeps them
// apart, and one shared needed context counts as both holding without reading the whole clause
func whensOverlap(a, b string) bool {
	if a == b || a == "" || b == "" {
		return true
	}
	parse := func(when string) (needed, barred map[string]bool) {
		needed, barred = map[string]bool{}, map[string]bool{}
		for _, token := range whenToken.FindAllString(when, -1) {
			if name, negated := strings.CutPrefix(token, "!"); negated {
				barred[name] = true
			} else {
				needed[token] = true
			}
		}
		return needed, barred
	}
	leftNeeded, leftBarred := parse(a)
	rightNeeded, rightBarred := parse(b)
	for token := range leftNeeded {
		if rightBarred[token] {
			return false
		}
	}
	for token := range rightNeeded {
		if leftBarred[token] {
			return false
		}
	}
	for token := range leftNeeded {
		if rightNeeded[token] {
			return true
		}
	}
	return false
}

// Whether an entry of the file would shadow a binding the setup adds: the same key where both can hold, doing something else
func conflicts(existing, target binding) bool {
	if !sameText(existing.key, target.key) {
		return false
	}
	when := ""
	if existing.when != nil {
		when = *existing.when
	}
	return whensOverlap(when, *target.when) && !sameBinding(existing, target)
}

// Entry the setup writes for a binding, alpha's form
func bindingJSON(b binding) string {
	return `{"key": ` + encode(*b.key) + `, "command": ` + encode(*b.command) + `, "when": ` + encode(*b.when) + `, "args": {"text": ` +
		encode(*b.text) + `}}`
}

// Setup of the terminal of an editor of the VS Code family: alpha's bindings put into its keybindings.json between the marks, right after
// the list opens, the person's comments and entries left as they are; refused for a file that holds no list, and for a key the person bound
// to something else in the terminal
func editorPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	dir := editorDir(editors[t.ID], sys)
	if dir == "" {
		plan.Refused = "icebath can't tell where " + t.Name + " keeps its settings here, as APPDATA is not set."
		return plan
	}
	file := filepath.Join(dir, "keybindings.json")
	before, err := read(sys, file)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	content := string(before)
	stripped := strings.TrimSpace(stripComments(content))
	var entries []json.RawMessage
	if stripped != "" && (json.Unmarshal([]byte(stripped), &entries) != nil || !strings.HasPrefix(stripped, "[")) {
		plan.Refused = file + " holds no list of keybindings, so icebath left it as it is. Mend it in " + t.Name + ", then run /terminal-setup again."
		return plan
	}
	var held []binding
	for _, raw := range entries {
		if b, ok := readBinding(raw); ok {
			held = append(held, b)
		}
	}
	var clash []string
	var missing []binding
	for _, target := range bindingsFor(sys.GOOS) {
		present := false
		for _, b := range held {
			if conflicts(b, target) {
				clash = append(clash, *target.key)
				break
			}
			present = present || sameBinding(b, target)
		}
		if !present {
			missing = append(missing, target)
			plan.Missing = append(plan.Missing, *target.key)
		}
	}
	if len(clash) > 0 {
		plan.Refused = "Your own keybindings of " + strs.And(clash) + " in " + file + " do something else in the terminal, so icebath wrote nothing. " +
			"Change or remove them, then run /terminal-setup again."
		return plan
	}
	if len(missing) == 0 {
		plan.Notes = append(plan.Notes, "The terminal of "+t.Name+" sends every key the app needs.")
		return plan
	}
	lines := make([]string, len(missing))
	for i, b := range missing {
		lines[i] = bindingJSON(b)
	}
	var after string
	switch open := codeIndex(content, '['); {
	case stripped != "" && open >= 0:
		after = content[:open+1] + entriesBlock(lines, len(entries) > 0) + content[open+1:]
	case strings.TrimSpace(content) != "":
		// A file of comments alone keeps them, the list after them
		after = strings.TrimRight(content, "\n") + "\n[" + entriesBlock(lines, false) + "\n]\n"
	default:
		after = "[" + entriesBlock(lines, false) + "\n]\n"
	}
	plan.Changes = []Change{rewrite(file, before, []byte(after), sys.Now, plan.Missing)}
	plan.Notes = append(plan.Notes, "Open a new terminal in "+t.Name+", or restart it, for the keys to take hold.")
	return plan
}

// Undo of the setup of an editor: what the setup put into its keybindings.json taken out, the rest as it is
func editorUndo(t Terminal, sys System) Plan {
	dir := editorDir(editors[t.ID], sys)
	if dir == "" {
		return Plan{Terminal: t, Refused: "icebath can't tell where " + t.Name + " keeps its settings here, as APPDATA is not set."}
	}
	return undoFile(t, sys, filepath.Join(dir, "keybindings.json"))
}

// Undo of what the setup added to a file of text between its marks, the file backed up first; a note when it added nothing there
func undoFile(t Terminal, sys System, file string) Plan {
	plan := Plan{Terminal: t}
	before, err := read(sys, file)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	after, found := unmarked(string(before))
	if !found {
		plan.Notes = append(plan.Notes, "/terminal-setup added nothing to "+file+".")
		return plan
	}
	plan.Changes = []Change{rewrite(file, before, []byte(after), sys.Now, nil)}
	return plan
}
