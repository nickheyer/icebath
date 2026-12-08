package termsetup

import (
	"path/filepath"
	"strings"
)

// Program of macOS that reads and changes property lists, and the domains of the preferences of iTerm2 and of Terminal
const (
	plistBuddy = "/usr/libexec/PlistBuddy"
	itermApp   = "com.googlecode.iterm2"
	appleApp   = "com.apple.Terminal"
)

// Entries of iTerm2's global key map the setup adds, as iTerm2 names a key there (its character, its modifiers as macOS masks them, its
// key code: return is 0xd and 0x24, shift 0x20000, control 0x40000): each sends an escape and the rest of the keyboard protocol's
// sequence, iTerm2's action 10
var itermKeys = []struct {
	entry, key, text string
}{
	{"0xd-0x20000-0x24", "shift+enter", "[13;2u"},
	{"0xd-0x40000-0x24", "ctrl+enter", "[13;5u"},
}

// Key the setup puts beside Option as Meta in the profile of Terminal it turns it on in, so undo turns off only what the setup turned on
const appleMark = "icebathOptionAsMeta"

// The property list of a domain of preferences in the home folder, which the setup reads
func plistOf(sys System, domain string) string {
	return underHome(sys, "Library", "Preferences", domain+".plist")
}

// A copy of a domain's preferences to change through PlistBuddy, the commands that change it in between, and the import of it back,
// which goes through the preferences daemon of macOS so the program reads it as it starts. The original preferences are exported to a
// timestamped backup first, and the working copy is removed after.
func throughCopy(sys System, domain string, commands []string, gives []string) []Change {
	dir := sys.Env("TMPDIR")
	if dir == "" {
		dir = "/tmp"
	}
	plist := plistOf(sys, domain)
	backup := backupOf(plist, sys.Now)
	copied := filepath.Join(dir, "icebath-"+domain+".plist")
	edit := []string{plistBuddy}
	for _, command := range commands {
		edit = append(edit, "-c", command)
	}
	return []Change{
		{Run: []string{"defaults", "export", domain, backup}},
		{Run: []string{"defaults", "export", domain, copied}},
		{Run: append(edit, copied), Gives: gives},
		{Run: []string{"defaults", "import", domain, copied}, Edits: plist, Backup: backup},
		{Path: copied},
	}
}

// Setup of iTerm2: shift+return and ctrl+return send the keyboard protocol's sequences, from its global key map. Refused where the user
// mapped either to something else
func itermPlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	file := plistOf(sys, itermApp)
	_, err := sys.Ask(plistBuddy, "-c", "Print :GlobalKeyMap", file)
	hasMap := err == nil
	var commands, clash []string
	if !hasMap {
		commands = append(commands, "Add :GlobalKeyMap dict")
	}
	for _, key := range itermKeys {
		said, err := sys.Ask(plistBuddy, "-c", "Print :GlobalKeyMap:"+key.entry+":Text", file)
		switch {
		case err == nil && strings.TrimSpace(said) == key.text:
		case err == nil:
			clash = append(clash, key.key)
		default:
			plan.Missing = append(plan.Missing, key.key)
			at := ":GlobalKeyMap:" + key.entry
			commands = append(commands, "Add "+at+" dict", "Add "+at+":Action integer 10", "Add "+at+":Text string "+key.text)
		}
	}
	if len(clash) > 0 {
		plan.Refused = "Your own " + strings.Join(clash, " and ") + " key mappings in iTerm2 are kept, so icebath changed nothing."
		return plan
	}
	if len(plan.Missing) == 0 {
		plan.Notes = append(plan.Notes, "iTerm2 sends every key the app needs.")
		return plan
	}
	plan.Changes = throughCopy(sys, itermApp, commands, plan.Missing)
	plan.Notes = append(plan.Notes, "Restart iTerm2 for the keys to take effect.")
	return plan
}

// Undo of iTerm2: the entries of its key map the setup added, those that still send what it set, taken out
func itermUndo(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	file := plistOf(sys, itermApp)
	var commands []string
	for _, key := range itermKeys {
		if said, err := sys.Ask(plistBuddy, "-c", "Print :GlobalKeyMap:"+key.entry+":Text", file); err == nil && strings.TrimSpace(said) == key.text {
			commands = append(commands, "Delete :GlobalKeyMap:"+key.entry)
		}
	}
	if len(commands) == 0 {
		plan.Notes = append(plan.Notes, "/terminal-setup added nothing to iTerm2.")
		return plan
	}
	plan.Changes = throughCopy(sys, itermApp, commands, nil)
	plan.Notes = append(plan.Notes, "Restart iTerm2 for it to take effect.")
	return plan
}

// The profile Terminal opens its windows with, Basic when it names none
func appleProfile(sys System) string {
	if said, err := sys.Ask("defaults", "read", appleApp, "Default Window Settings"); err == nil && strings.TrimSpace(said) != "" {
		return strings.TrimSpace(said)
	}
	return "Basic"
}

// Setup of Terminal of macOS: icebath never modifies Terminal's global default profile (useOptionAsMetaKey), because turning Option into
// Meta alters typing special characters across all Terminal sessions. Users who want Option as Meta can enable it manually in Terminal's
// profile settings, or use ctrl+j for newline.
func applePlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	profile := appleProfile(sys)
	at := ":'Window Settings':'" + profile + "'"
	said, err := sys.Ask(plistBuddy, "-c", "Print "+at+":useOptionAsMetaKey", plistOf(sys, appleApp))
	if err == nil && strings.TrimSpace(said) == "true" {
		plan.Notes = append(plan.Notes, "Terminal sends alt with every key to the app. It sends shift+enter as enter, so option+return or ctrl+j "+
			"breaks a line.")
		return plan
	}
	plan.Notes = append(plan.Notes,
		"icebath does not modify Terminal's global "+profile+" profile (useOptionAsMetaKey), because enabling it changes how Option types characters across Terminal.",
		"Use ctrl+j to break a line, or enable \"Use Option as Meta Key\" manually in Terminal -> Settings -> Profiles -> "+profile+" -> Keyboard.")
	return plan
}

// Undo of Terminal: Option as Meta turned off again where the setup turned it on, as its mark beside it says
func appleUndo(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	profile := appleProfile(sys)
	at := ":'Window Settings':'" + profile + "'"
	if said, err := sys.Ask(plistBuddy, "-c", "Print "+at+":"+appleMark, plistOf(sys, appleApp)); err != nil || strings.TrimSpace(said) != "true" {
		plan.Notes = append(plan.Notes, "/terminal-setup did not turn Option as Meta on in Terminal, so it stays as you set it.")
		return plan
	}
	plan.Changes = throughCopy(sys, appleApp, []string{"Set " + at + ":useOptionAsMetaKey false", "Delete " + at + ":" + appleMark}, nil)
	plan.Notes = append(plan.Notes, "Open a new Terminal window for it to take effect.")
	return plan
}
