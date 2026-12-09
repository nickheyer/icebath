package tui

import (
	tea "charm.land/bubbletea/v2"
)

// Looks sets the window style: Style is the configured style, Light is the style for a light background, and Mode picks between them.
type Looks struct {
	Style, Light string
	// Mode is LookLight to always use Light, or LookDark to always use Style. Any other value follows the terminal background.
	Mode string
}

// LookLight and LookDark are the Looks modes that always pick one style, regardless of the terminal background.
const (
	LookLight = "light"
	LookDark  = "dark"
)

// looking keeps the window style settings and what the kit learned about the terminal background.
type looking struct {
	Looks
	// told reports whether the kit learned the background brightness, from the terminal or from a fallback signal, and dark reports
	// whether that background is dark.
	told, dark bool
}

// Look changes the window style settings and applies the style that results.
func (k *Kit) Look(change func(looks *Looks)) tea.Cmd {
	change(&k.looking.Looks)
	return Theme(k.Worn())
}

// Returns the current window style name, or an empty string until the configured style is known.
func (k *Kit) Worn() string {
	return k.as(k.looking.Style)
}

// Dark reports whether the terminal background is dark, and told reports whether the kit has learned the background brightness.
func (k *Kit) Dark() (dark, told bool) {
	return k.looking.dark, k.looking.told
}

// as returns the style to use for the configured style. The light style replaces it when the mode is LookLight, or when the mode follows
// the terminal and the terminal background is known to be light. A missing light style leaves the configured style unchanged.
func (k *Kit) as(style string) string {
	l := k.looking
	if l.Light != "" && (l.Mode == LookLight || l.Mode != LookDark && l.told && !l.dark) {
		return l.Light
	}
	return style
}

// heard records whether the terminal background is dark and applies the style again when the change picks a different style.
func (k *Kit) heard(dark bool) tea.Cmd {
	was := k.Worn()
	k.looking.told, k.looking.dark = true, dark
	if now := k.Worn(); now != was && now != "" {
		return Theme(now)
	}
	return nil
}
