package tui

import (
	tea "charm.land/bubbletea/v2"
)

// Which style the window wears: the style it is set to, the one for a light background, and which of the two it takes
type Looks struct {
	Style, Light string
	// LookLight or LookDark to take one of the two always, anything else to go by the background of the terminal
	Mode string
}

// Modes of Looks that take one of the styles whatever the terminal
const (
	LookLight = "light"
	LookDark  = "dark"
)

// What the window wears from, and what the terminal said of its background
type looking struct {
	Looks
	// The terminal said the color of its background, and that it is dark
	told, dark bool
}

// Changes what the window wears from, and wears the style that comes to
func (k *Kit) Look(change func(looks *Looks)) tea.Cmd {
	change(&k.looking.Looks)
	return Theme(k.Worn())
}

// Name of the style the window wears now, empty before the style it is set to is known
func (k *Kit) Worn() string {
	return k.as(k.looking.Style)
}

// Whether the terminal said the color of its background, and whether it is dark
func (k *Kit) Dark() (dark, told bool) {
	return k.looking.dark, k.looking.told
}

// The style to wear for a style the settings name: the light style in its place where the mode takes it, or goes by the terminal and its
// background is light
func (k *Kit) as(style string) string {
	l := k.looking
	if l.Light != "" && (l.Mode == LookLight || l.Mode != LookDark && l.told && !l.dark) {
		return l.Light
	}
	return style
}

// Takes what the terminal said of its background, wearing again when that changes the style the window wears
func (k *Kit) heard(dark bool) tea.Cmd {
	was := k.Worn()
	k.looking.told, k.looking.dark = true, dark
	if now := k.Worn(); now != was && now != "" {
		return Theme(now)
	}
	return nil
}
