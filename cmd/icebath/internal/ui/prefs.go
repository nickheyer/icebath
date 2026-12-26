// Package ui implements the icebath terminal client natively on github.com/lotekrelay/matrix.
package ui

import (
	"encoding/json"
	"os"
	"path/filepath"

	m "github.com/lotekrelay/matrix"
)

// Prefs holds client-local TUI appearance and layout preferences stored in tui.json.
type Prefs struct {
	Mode      string `json:"mode,omitempty"`      // "auto", "dark", "light"
	Palette   string `json:"palette,omitempty"`   // "default", "emerald", "amber", "violet", "mono"
	Compact   bool   `json:"compact,omitempty"`   // compact spacing density
	HideSide  bool   `json:"hide_side,omitempty"` // collapse left sidebar by default
	HideRight bool   `json:"hide_right,omitempty"`
}

func prefsPath() string {
	if home := os.Getenv("ICEBATH_HOME"); home != "" {
		return filepath.Join(home, "tui.json")
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "icebath", "tui.json")
}

// LoadPrefs reads local TUI preferences, returning defaults when missing or unreadable.
func LoadPrefs() Prefs {
	p := Prefs{Mode: "auto", Palette: "default"}
	path := prefsPath()
	if path == "" {
		return p
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return p
	}
	_ = json.Unmarshal(data, &p)
	if p.Mode == "" {
		p.Mode = "auto"
	}
	if p.Palette == "" {
		p.Palette = "default"
	}
	return p
}

// Save writes local TUI preferences atomically to tui.json.
func (p Prefs) Save() {
	path := prefsPath()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// BuildThemes returns the signature Glacial Obsidian (dark) and Glacial Alabaster (light)
// Matrix themes for the chosen palette preset.
func BuildThemes(palette string, compact bool) (dark, light m.Theme) {
	darkPrimary := m.Hex("#7dd3fc")  // Glacial ice cyan
	lightPrimary := m.Hex("#0369a1") // Deep glacier blue (WCAG AA on alabaster)
	switch palette {
	case "emerald":
		darkPrimary = m.Hex("#34d399")
		lightPrimary = m.Hex("#047857")
	case "amber":
		darkPrimary = m.Hex("#fbbf24")
		lightPrimary = m.Hex("#92400e")
	case "violet":
		darkPrimary = m.Hex("#c084fc")
		lightPrimary = m.Hex("#6d28d9")
	case "mono":
		darkPrimary = m.Hex("#e4e4e7")
		lightPrimary = m.Hex("#18181b")
	}

	darkBG := m.Hex("#0c0e13")
	darkFG := m.Hex("#d4dce7")
	dark = m.BuildTheme(m.ThemeOpts{
		Name:       "Icebath Obsidian",
		Mode:       m.ModeDark,
		Background: darkBG,
		Text:       darkFG,
		Primary:    darkPrimary,
	})
	dark.BG = darkBG
	dark.BGSecondary = m.Hex("#151b26")
	dark.BGSecondaryHover = m.Hex("#1c2433")
	dark.BGHover = m.Hex("#171d29")
	dark.BGInset = m.Hex("#11161f")
	dark.Backdrop = m.RGB(4, 6, 10).Alpha(0.76)
	dark.FG = darkFG
	dark.FGHighlight = m.Hex("#eaf0f8")
	dark.FGHighlightStrong = m.Hex("#f6f9fd")
	dark.FGSecondary = m.Hex("#8794aa")
	dark.FGSecondaryHover = m.Hex("#a4b2c8")
	dark.FGDisabled = m.Hex("#637085")
	dark.Border = m.Hex("#283142")
	dark.BorderHighlight = m.Hex("#3c4b66")
	dark.BorderFocused = darkPrimary
	dark.Primary = darkPrimary
	dark.Primary50 = darkPrimary.Alpha(0.50)
	dark.FGHighlightBG = m.Mix(darkBG, darkPrimary, 0.14)
	dark.Scrollbar = m.Hex("#3b4963")
	dark.Success = m.Hex("#4ade80")
	dark.Warning = m.Hex("#fbbf24")
	dark.Error = m.Hex("#f87171")

	lightBG := m.Hex("#f8fafc")
	lightFG := m.Hex("#1e293b")
	light = m.BuildTheme(m.ThemeOpts{
		Name:       "Icebath Alabaster",
		Mode:       m.ModeLight,
		Background: lightBG,
		Text:       lightFG,
		Primary:    lightPrimary,
	})
	light.BG = lightBG
	light.BGSecondary = m.Hex("#eef2f7")
	light.BGSecondaryHover = m.Hex("#e2e8f0")
	light.BGHover = m.Hex("#f1f5f9")
	light.BGInset = m.Hex("#e2e8f0")
	light.FG = lightFG
	light.FGHighlight = m.Hex("#0f172a")
	light.FGHighlightStrong = m.Hex("#020617")
	light.FGSecondary = m.Hex("#475569")
	light.FGSecondaryHover = m.Hex("#334155")
	light.FGDisabled = m.Hex("#64748b")
	light.Border = m.Hex("#cbd5e1")
	light.BorderHighlight = m.Hex("#94a3b8")
	light.BorderFocused = lightPrimary
	light.Primary = lightPrimary
	light.Primary50 = lightPrimary.Alpha(0.50)
	light.FGHighlightBG = m.Mix(lightBG, lightPrimary, 0.14)
	light.Scrollbar = m.Hex("#94a3b8")
	light.Success = m.Hex("#166534")
	light.Warning = m.Hex("#92400e")
	light.Error = m.Hex("#b91c1c")

	if compact {
		dark = dark.WithDensity(m.DensityCompact)
		light = light.WithDensity(m.DensityCompact)
	}
	return dark, light
}
