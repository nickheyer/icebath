package tui

import (
	tea "charm.land/bubbletea/v2"
)

// Looks configures dark, light, and background-adaptive theme selection.
type Looks struct {
	Style, Light string
	// Mode is LookLight, LookDark, or empty/auto to follow terminal background.
	Mode string
}

// LookLight and LookDark force light or dark theme selection regardless of terminal background.
const (
	LookLight = "light"
	LookDark  = "dark"
)

// looking holds theme preferences and detected terminal background state.
type looking struct {
	Looks
	// told indicates whether background brightness is known; dark records whether it is dark.
	told, dark bool
}

// Look updates theme preferences and applies the resolved theme.
func (k *Kit) Look(change func(looks *Looks)) tea.Cmd {
	change(&k.looking.Looks)
	return Theme(k.Worn())
}

// Worn returns the active theme name, or empty string if unconfigured.
func (k *Kit) Worn() string {
	return k.as(k.looking.Style)
}

// Dark reports whether the terminal background is dark and whether that state has been determined.
func (k *Kit) Dark() (dark, told bool) {
	return k.looking.dark, k.looking.told
}

// as resolves style against Mode and detected background, returning Light when appropriate and non-empty.
func (k *Kit) as(style string) string {
	l := k.looking
	if l.Light != "" && (l.Mode == LookLight || l.Mode != LookDark && l.told && !l.dark) {
		return l.Light
	}
	return style
}

// heard records the detected dark state and switches themes if the resolved theme name changed.
func (k *Kit) heard(dark bool) tea.Cmd {
	was := k.Worn()
	k.looking.told, k.looking.dark = true, dark
	if now := k.Worn(); now != was && now != "" {
		return Theme(now)
	}
	return nil
}
