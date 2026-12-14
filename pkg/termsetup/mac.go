package termsetup

import (
	"crypto/rand"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// macOS PlistBuddy binary and terminal preference domains.
const (
	plistBuddy = "/usr/libexec/PlistBuddy"
	itermApp   = "com.googlecode.iterm2"
	appleApp   = "com.apple.Terminal"
)

// itermKeys defines iTerm2 GlobalKeyMap entries for shift+enter and ctrl+enter using action 10 (send escape sequence).
var itermKeys = []struct {
	entry, key, text string
}{
	{"0xd-0x20000-0x24", "shift+enter", "[13;2u"},
	{"0xd-0x40000-0x24", "ctrl+enter", "[13;5u"},
}

// appleMark records when /terminal-setup enabled Option as Meta in a Terminal profile.
const appleMark = "icebathOptionAsMeta"

// plistOf returns the preference plist path for domain under the user's Library/Preferences.
func plistOf(sys System, domain string) string {
	return underHome(sys, "Library", "Preferences", domain+".plist")
}

// tempToken returns an unpredictable 16-hex-char suffix for temporary plist copies.
func tempToken() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// plistKey formats a dictionary key segment for a PlistBuddy -c keypath, returning false if key contains control characters.
func plistKey(key string) (string, bool) {
	if key == "" || strings.ContainsAny(key, "\x00\r\n") {
		return "", false
	}
	escaped := strings.NewReplacer(`\`, `\\`, `'`, `\'`, `"`, `\"`, `:`, `\:`).Replace(key)
	return "'" + escaped + "'", true
}

// throughCopy exports domain to a timestamped backup and an unpredictable temporary copy, edits the copy with PlistBuddy,
// imports it back via defaults, and removes the temporary copy.
func throughCopy(sys System, domain string, commands []string, gives []string) []Change {
	plist := plistOf(sys, domain)
	dir := sys.Env("TMPDIR")
	if dir == "" {
		dir = filepath.Dir(plist)
	}
	backup := backupOf(plist, sys.Now)
	copied := filepath.Join(dir, "icebath-"+domain+"-"+tempToken()+".plist")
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

// itermPlan plans adding shift+enter and ctrl+enter mappings to iTerm2's GlobalKeyMap, refusing if either is already mapped.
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
		plan.Refused = "Your " + strings.Join(clash, " and ") + " key mappings in iTerm2 are already configured, so icebath made no changes."
		return plan
	}
	if len(plan.Missing) == 0 {
		plan.Notes = append(plan.Notes, "iTerm2 already sends all required keys.")
		return plan
	}
	plan.Changes = throughCopy(sys, itermApp, commands, plan.Missing)
	plan.Notes = append(plan.Notes, "Restart iTerm2 for the keys to take effect.")
	return plan
}

// itermUndo plans removing /terminal-setup key mappings from iTerm2's GlobalKeyMap.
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
		plan.Notes = append(plan.Notes, "/terminal-setup did not add any entries to iTerm2.")
		return plan
	}
	plan.Changes = throughCopy(sys, itermApp, commands, nil)
	plan.Notes = append(plan.Notes, "Restart iTerm2 for it to take effect.")
	return plan
}

// appleProfile returns Terminal's default profile name, falling back to Basic.
func appleProfile(sys System) string {
	if said, err := sys.Ask("defaults", "read", appleApp, "Default Window Settings"); err == nil && strings.TrimSpace(said) != "" {
		return strings.TrimSpace(said)
	}
	return "Basic"
}

// applePlan inspects Terminal's default profile for useOptionAsMetaKey without changing the profile,
// because enabling it alters Option key input across all sessions.
func applePlan(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	profile := appleProfile(sys)
	if quoted, ok := plistKey(profile); ok {
		at := ":'Window Settings':" + quoted
		said, err := sys.Ask(plistBuddy, "-c", "Print "+at+":useOptionAsMetaKey", plistOf(sys, appleApp))
		if err == nil && strings.TrimSpace(said) == "true" {
			plan.Notes = append(plan.Notes, "Terminal sends Alt with every key. It sends shift+enter as enter, so use option+return or ctrl+j for a newline.")
			return plan
		}
	}
	plan.Notes = append(plan.Notes,
		"icebath does not modify Terminal's global "+profile+" profile (useOptionAsMetaKey), because enabling it changes how Option types characters across Terminal.",
		"Use ctrl+j to break a line, or enable \"Use Option as Meta Key\" manually in Terminal -> Settings -> Profiles -> "+profile+" -> Keyboard.")
	return plan
}

// appleUndo plans disabling useOptionAsMetaKey in Terminal if /terminal-setup enabled it.
func appleUndo(t Terminal, sys System) Plan {
	plan := Plan{Terminal: t}
	profile := appleProfile(sys)
	quoted, ok := plistKey(profile)
	if !ok {
		plan.Notes = append(plan.Notes, "/terminal-setup did not enable Option as Meta in Terminal, so your setting stays unchanged.")
		return plan
	}
	at := ":'Window Settings':" + quoted
	if said, err := sys.Ask(plistBuddy, "-c", "Print "+at+":"+appleMark, plistOf(sys, appleApp)); err != nil || strings.TrimSpace(said) != "true" {
		plan.Notes = append(plan.Notes, "/terminal-setup did not enable Option as Meta in Terminal, so your setting stays unchanged.")
		return plan
	}
	plan.Changes = throughCopy(sys, appleApp, []string{"Set " + at + ":useOptionAsMetaKey false", "Delete " + at + ":" + appleMark}, nil)
	plan.Notes = append(plan.Notes, "Open a new Terminal window for it to take effect.")
	return plan
}
