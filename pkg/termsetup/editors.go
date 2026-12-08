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

// bindingsFor returns the editor bindings that send shift+enter and ctrl+enter apart from enter.
// Nothing is bound on cmd, which the editor keeps for itself.
func bindingsFor() []binding {
	send := func(key, when, text string) binding {
		command := sendSequence
		return binding{key: &key, command: &command, when: &when, text: &text}
	}
	return []binding{
		send("shift+enter", "terminalFocus", shiftEnter),
		send("ctrl+enter", "terminalFocus", ctrlEnter),
	}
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

const (
	// legacyCopyKey and legacyCopyWhen are the exact payload and when clause written by older /terminal-setup releases for cmd+c.
	legacyCopyKey  = "\x1b[99;13u"
	legacyCopyWhen = "terminalFocus && terminalTextSelected"
)

// isLegacyCmdC reports whether an entry is the exact legacy cmd+c sendSequence override written by an older /terminal-setup.
func isLegacyCmdC(b binding) bool {
	if b.key == nil || b.command == nil || b.when == nil || b.text == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(*b.key), "cmd+c") &&
		*b.command == sendSequence &&
		strings.Join(strings.Fields(*b.when), " ") == legacyCopyWhen &&
		*b.text == legacyCopyKey
}

// stripPrecedingComma removes a dangling top-level comma right before pos inside a JSONC array.
func stripPrecedingComma(s string, pos int) string {
	open := codeIndex(s, '[')
	if open < 0 || open >= pos {
		return s
	}
	lastComma := -1
	depth := 1
	for i := open + 1; i < pos && depth > 0; {
		switch {
		case s[i] == '"':
			i = stringEnd(s, i)
			if depth == 1 {
				lastComma = -1
			}
		case strings.HasPrefix(s[i:], "//"):
			if eol := strings.IndexByte(s[i:], '\n'); eol >= 0 {
				i += eol + 1
			} else {
				i = pos
			}
		case strings.HasPrefix(s[i:], "/*"):
			if end := strings.Index(s[i+2:], "*/"); end >= 0 {
				i += end + 4
			} else {
				i = pos
			}
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n':
			i++
		case s[i] == '{' || s[i] == '[':
			if depth == 1 {
				lastComma = -1
			}
			depth++
			i++
		case s[i] == '}' || s[i] == ']':
			depth--
			i++
			if depth == 1 {
				lastComma = -1
			}
		case s[i] == ',' && depth == 1:
			lastComma = i
			i++
		default:
			if depth == 1 {
				lastComma = -1
			}
			i++
		}
	}
	if lastComma >= 0 {
		return s[:lastComma] + s[lastComma+1:]
	}
	return s
}

// stripLegacyCmdC removes legacy cmd+c sendSequence overrides from a JSONC keybindings array while preserving comments and other entries.
func stripLegacyCmdC(content string) (string, int) {
	open := codeIndex(content, '[')
	if open < 0 {
		return content, 0
	}
	type span struct{ start, end int }
	var drop []span
	depth := 1
	objStart := -1
	for i := open + 1; i < len(content) && depth > 0; {
		switch {
		case content[i] == '"':
			i = stringEnd(content, i)
		case strings.HasPrefix(content[i:], "//"):
			if eol := strings.IndexByte(content[i:], '\n'); eol >= 0 {
				i += eol + 1
			} else {
				i = len(content)
			}
		case strings.HasPrefix(content[i:], "/*"):
			if end := strings.Index(content[i+2:], "*/"); end >= 0 {
				i += end + 4
			} else {
				i = len(content)
			}
		case content[i] == '{' || content[i] == '[':
			if depth == 1 && content[i] == '{' {
				objStart = i
			}
			depth++
			i++
		case content[i] == '}' || content[i] == ']':
			depth--
			i++
			if depth == 1 && objStart >= 0 && content[i-1] == '}' {
				raw := strings.TrimSpace(stripComments(content[objStart:i]))
				if b, ok := readBinding(json.RawMessage(raw)); ok && isLegacyCmdC(b) {
					drop = append(drop, span{objStart, i})
				}
				objStart = -1
			}
		default:
			i++
		}
	}
	if len(drop) == 0 {
		return content, 0
	}
	out := content
	for k := len(drop) - 1; k >= 0; k-- {
		start, end := drop[k].start, drop[k].end
		comma := -1
		for j := end; j < len(out); {
			switch {
			case out[j] == ' ' || out[j] == '\t' || out[j] == '\r' || out[j] == '\n':
				j++
			case strings.HasPrefix(out[j:], "//"):
				if eol := strings.IndexByte(out[j:], '\n'); eol >= 0 {
					j += eol + 1
				} else {
					j = len(out)
				}
			case strings.HasPrefix(out[j:], "/*"):
				if closeAt := strings.Index(out[j+2:], "*/"); closeAt >= 0 {
					j += closeAt + 4
				} else {
					j = len(out)
				}
			case out[j] == ',':
				comma = j
				j = len(out)
			default:
				j = len(out)
			}
		}
		if comma >= 0 {
			end = comma + 1
		}
		lineStart := start
		for lineStart > 0 && (out[lineStart-1] == ' ' || out[lineStart-1] == '\t') {
			lineStart--
		}
		lineEnd := end
		for lineEnd < len(out) && (out[lineEnd] == ' ' || out[lineEnd] == '\t') {
			lineEnd++
		}
		if lineStart > 0 && out[lineStart-1] == '\n' {
			if lineEnd < len(out) && out[lineEnd] == '\r' {
				lineEnd++
			}
			if lineEnd < len(out) && out[lineEnd] == '\n' {
				start, end = lineStart, lineEnd+1
			}
		}
		out = out[:start] + out[end:]
		if comma < 0 {
			out = stripPrecedingComma(out, start)
		}
	}
	return out, len(drop)
}

// Setup of the terminal of an editor of the VS Code family: alpha's bindings put into its keybindings.json between the marks, right after
// the list opens, the user's comments and entries left as they are. Refused for a file that holds no list, and for a key the user bound
// to something else in the terminal
func editorPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	dir := editorDir(editors[t.ID], sys)
	if dir == "" {
		plan.Refused = "icebath can't tell where " + t.Name + " keeps its settings here because APPDATA is not set."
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
		plan.Refused = file + " is not a keybindings list, so icebath did not change it. Fix it in " + t.Name + ", then run /terminal-setup again."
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
	for _, target := range bindingsFor() {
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
		plan.Refused = "Your own " + strs.And(clash) + " keybindings in " + file + " do something else in the terminal, so icebath wrote nothing. " +
			"Change or remove them, then run /terminal-setup again."
		return plan
	}
	cleaned, legacy := stripLegacyCmdC(content)
	if legacy > 0 {
		plan.Missing = append(plan.Missing, "remove legacy cmd+c override")
	}
	if len(missing) == 0 && legacy == 0 {
		plan.Notes = append(plan.Notes, "The "+t.Name+" terminal sends every key the app needs.")
		return plan
	}
	after := cleaned
	if len(missing) > 0 {
		lines := make([]string, len(missing))
		for i, b := range missing {
			lines[i] = bindingJSON(b)
		}
		remaining := max(len(entries)-legacy, 0)
		switch open := codeIndex(after, '['); {
		case stripped != "" && open >= 0:
			after = after[:open+1] + entriesBlock(lines, remaining > 0) + after[open+1:]
		case strings.TrimSpace(after) != "":
			// A file of comments alone keeps them, the list after them
			after = strings.TrimRight(after, "\n") + "\n[" + entriesBlock(lines, false) + "\n]\n"
		default:
			after = "[" + entriesBlock(lines, false) + "\n]\n"
		}
	}
	plan.Changes = []Change{rewrite(file, before, []byte(after), sys.Now, plan.Missing)}
	if legacy > 0 {
		plan.Notes = append(plan.Notes, "Removes legacy cmd+c terminal override left by an older /terminal-setup so Command+C copies normally.")
	}
	plan.Notes = append(plan.Notes, "Open a new terminal in "+t.Name+", or restart it, for the keys to take effect.")
	return plan
}

// Undo of the setup of an editor: what the setup put into its keybindings.json and any legacy cmd+c override taken out, the rest as it is
func editorUndo(t Terminal, sys System) Plan {
	dir := editorDir(editors[t.ID], sys)
	if dir == "" {
		return Plan{Terminal: t, Refused: "icebath can't tell where " + t.Name + " keeps its settings here because APPDATA is not set."}
	}
	file := filepath.Join(dir, "keybindings.json")
	plan := Plan{Terminal: t}
	before, err := read(sys, file)
	if err != nil {
		plan.Refused = file + " could not be read. " + strs.Full(err.Error())
		return plan
	}
	after, found := unmarked(string(before))
	after, legacy := stripLegacyCmdC(after)
	if !found && legacy == 0 {
		plan.Notes = append(plan.Notes, "/terminal-setup added nothing to "+file+".")
		return plan
	}
	plan.Changes = []Change{rewrite(file, before, []byte(after), sys.Now, nil)}
	return plan
}

// Undo of what the setup added to a file of text between its marks, the file backed up first. A note when it added nothing there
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
