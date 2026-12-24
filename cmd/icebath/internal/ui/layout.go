package ui

import (
	"cmp"
	"strings"
	"sync/atomic"
	"unicode"

	m "github.com/lotekrelay/matrix"
)

// Layout defines every spacing, padding, gutter, and column dimension used across the TUI.
// Keeping these parameterized in one place ensures consistent breathing room between content,
// borders, scrollbars, and window edges on every screen.
type Layout struct {
	EdgeX        int // Horizontal padding from window edges in top and bottom bars.
	PaneX        int // Horizontal padding inside panes away from borders and edges.
	PaneY        int // Vertical padding inside panes.
	CardX        int // Horizontal padding inside cards and dialogs.
	CardY        int // Vertical padding inside cards and dialogs.
	ScrollGap    int // Right-side clearance between scrollable content and a vertical scrollbar.
	GapInline    int // Gap between adjacent controls on the same row.
	GapBlock     int // Vertical gap between distinct blocks or sections.
	GapCol       int // Horizontal gap between side-by-side borderless columns.
	SidebarW     int // Chat sessions sidebar width.
	InspectorW   int // Chat right inspector width (fits 4 compact tabs on one row).
	ListColW     int // Master list column width in split views (Providers, Settings, Setup, RPC).
	MaxFormW     int // Maximum content width in wide detail/form panes so actions stay anchored.
	StatusLabelW int // Label column width in status and diagnostic tables.
	CronColW     int // Scheduled jobs list column width in cron and logs view.
	DialogFormW  int // Preferred width for form and confirmation dialogs.
	DialogAuthW  int // Preferred width for sign-in and authentication dialogs.
}

// layoutFor returns the active layout scale for a default wide-short terminal size.
func layoutFor(compact bool) Layout {
	return layoutForSize(compact, 180, 28)
}

// layoutForSize returns the responsive layout scale for compact mode and viewport size.
// Horizontal sizing follows terminal width while vertical padding tightens independently
// on short wide terminals (such as 180x28) so horizontal space stays productive.
func layoutForSize(compact bool, w, h int) Layout {
	narrowW := compact || (w > 0 && w < 105)
	shortH := compact || (h > 0 && h <= 32)
	py := 1
	cy := 1
	if shortH {
		py = 0
		cy = 0
	}
	if narrowW {
		return Layout{
			EdgeX:        2,
			PaneX:        2,
			PaneY:        py,
			CardX:        1,
			CardY:        cy,
			ScrollGap:    1,
			GapInline:    1,
			GapBlock:     1,
			GapCol:       2,
			SidebarW:     24,
			InspectorW:   35,
			ListColW:     28,
			MaxFormW:     96,
			StatusLabelW: 16,
			CronColW:     26,
			DialogFormW:  54,
			DialogAuthW:  72,
		}
	}
	return Layout{
		EdgeX:        3,
		PaneX:        3,
		PaneY:        py,
		CardX:        2,
		CardY:        cy,
		ScrollGap:    2,
		GapInline:    2,
		GapBlock:     1,
		GapCol:       3,
		SidebarW:     28,
		InspectorW:   41,
		ListColW:     34,
		MaxFormW:     116,
		StatusLabelW: 20,
		CronColW:     34,
		DialogFormW:  64,
		DialogAuthW:  86,
	}
}

// clampDialogW clamps a preferred dialog width to fit inside winW with edge clearance.
func clampDialogW(want, winW int) int {
	if winW <= 0 {
		return want
	}
	return max(36, min(want, winW-4))
}

// modalInnerW returns the exact usable text column width inside a uiModal overlay.
func modalInnerW(wantW, winW int) int {
	padX := 3
	if winW > 0 && winW < 100 {
		padX = 2
	}
	return max(20, clampDialogW(wantW, winW)-2*padX-2)
}

// scrollPad returns inner padding for scrollable content so text and cards never touch the scrollbar.
func (l Layout) scrollPad() m.Style {
	return m.NewStyle().WPct(100).PadTRBL(l.PaneY, l.PaneX+l.ScrollGap, l.PaneY, l.PaneX)
}

// listColStyle returns the flush left master-list column style with a right divider border.
// Callers place paneHeader and padded list content inside so dividers run seam-to-seam and
// scrollbars sit flush against BorderRight.
func (l Layout) listColStyle(th m.Theme) m.Style {
	return m.NewStyle().
		W(l.ListColW).Fixed().HPct(100).Col().
		WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
}

// listColFlushStyle returns the same flush master-list column style as listColStyle.
func (l Layout) listColFlushStyle(th m.Theme) m.Style {
	return l.listColStyle(th)
}

// detailWrap bounds form/detail panes to MaxFormW with clean top and bottom clearance.
func (l Layout) detailWrap(children ...m.Node) m.Node {
	topPad := l.PaneY
	if l.PaneX >= 2 {
		topPad = max(1, l.PaneY)
	}
	botPad := max(1, l.PaneY)
	return m.VStack(children...).Gap(l.GapBlock).Style(
		m.NewStyle().WPct(100).MaxW(l.MaxFormW).PadTRBL(topPad, l.PaneX, botPad, l.PaneX),
	)
}

// paneWrap pads full-width scrolling detail panes; ScrollView already allocates 1 col for its scrollbar,
// so PadRight(l.ScrollGap) leaves exact ScrollGap clearance and aligns content 1:1 with paneHeader.
func (l Layout) paneWrap(children ...m.Node) m.Node {
	topPad := l.PaneY
	if l.PaneX >= 2 {
		topPad = max(1, l.PaneY)
	}
	botPad := max(1, l.PaneY)
	return m.VStack(children...).Gap(l.GapBlock).Style(
		m.NewStyle().WPct(100).PadTRBL(topPad, l.ScrollGap, botPad, l.PaneX),
	)
}

// paneWrapStatic pads full-width non-scrolling detail panes aligned 1:1 with paneHeader.
func (l Layout) paneWrapStatic(children ...m.Node) m.Node {
	topPad := l.PaneY
	if l.PaneX >= 2 {
		topPad = max(1, l.PaneY)
	}
	botPad := max(1, l.PaneY)
	return m.VStack(children...).Gap(l.GapBlock).Style(
		m.NewStyle().WPct(100).PadTRBL(topPad, l.PaneX, botPad, l.PaneX),
	)
}

// paneHeader renders a 1-row pane header bar above a full-bleed horizontal divider.
func paneHeader(l Layout, th m.Theme, left, right m.Node) m.Node {
	_ = th
	barStyle := m.NewStyle().WPct(100).H(1).Fixed().Row().
		Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
		GapAll(l.GapCol).PadXY(l.PaneX, 0).Clip()
	var bar m.Node
	if right == nil {
		bar = m.Box(m.Props{Style: barStyle}, left)
	} else {
		bar = m.Box(m.Props{Style: barStyle}, left, right)
	}
	return m.VStack(bar, m.Divider()).Style(m.NewStyle().WPct(100).Fixed())
}

// cardBox renders a cohesive rounded-border card without background fill on the border node
// so background colors never extend outside the border frame.
func cardBox(l Layout, th m.Theme, compactY bool, children ...m.Node) m.Node {
	return cardBoxColored(l, th, th.Border, compactY, children...)
}

// cardBoxColored renders a rounded-border card with an explicit border color and zero background bleed.
func cardBoxColored(l Layout, th m.Theme, borderColor m.Color, compactY bool, children ...m.Node) m.Node {
	if !borderColor.IsSet() {
		borderColor = th.Border
	}
	py, gap := l.CardY, l.GapBlock
	if compactY {
		py, gap = 0, 0
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Col().GapAll(gap).
			WithBorder(m.BorderRounded).WithBorderColor(borderColor).
			PadXY(l.CardX, py),
	}, children...)
}

// cardBoxPadY renders a rounded-border card with explicit vertical padding and inner gap.
func cardBoxPadY(l Layout, th m.Theme, padY, gap int, children ...m.Node) m.Node {
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Col().GapAll(gap).
			WithBorder(m.BorderRounded).WithBorderColor(th.Border).
			PadXY(l.CardX, padY),
	}, children...)
}

// uiBtn renders a crisp rectangular compact button with zero pill end-caps.
func uiBtn(id, label string, variant m.ButtonVariant, role m.ColorRole, disabled bool, onClick func()) m.Node {
	return uiBtnLoading(id, label, variant, role, disabled, false, onClick)
}

// uiBtnLoading renders a crisp rectangular compact button with optional loading spinner and zero pill caps.
func uiBtnLoading(id, label string, variant m.ButtonVariant, role m.ColorRole, disabled, loading bool, onClick func()) m.Node {
	return uiBtnComp(uiBtnProps{
		id:       id,
		label:    label,
		variant:  variant,
		role:     role,
		disabled: disabled,
		loading:  loading,
		onClick:  onClick,
	})
}

// uiBtnAutoFocus renders a crisp rectangular compact button that requests focus on mount.
func uiBtnAutoFocus(id, label string, variant m.ButtonVariant, role m.ColorRole, disabled bool, onClick func()) m.Node {
	return uiBtnComp(uiBtnProps{
		id:        id,
		label:     label,
		variant:   variant,
		role:      role,
		disabled:  disabled,
		autoFocus: true,
		onClick:   onClick,
	})
}

type uiBtnProps struct {
	id        string
	label     string
	variant   m.ButtonVariant
	role      m.ColorRole
	disabled  bool
	loading   bool
	autoFocus bool
	onClick   func()
}

// colorsClose reports whether two RGB colors are visually near-identical (such as mono Primary vs FGHighlightStrong).
func colorsClose(a, b m.Color) bool {
	dr := int(a.R) - int(b.R)
	if dr < 0 {
		dr = -dr
	}
	dg := int(a.G) - int(b.G)
	if dg < 0 {
		dg = -dg
	}
	db := int(a.B) - int(b.B)
	if db < 0 {
		db = -db
	}
	return dr+dg+db < 72
}

var uiBtnComp = m.Component(func(c *m.Ctx, p uiBtnProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, AutoFocus: p.autoFocus, Disabled: p.disabled})
	hovered, setHovered := m.UseState(c, false)
	if p.disabled {
		// Keep disabled controls subtle yet legible with clean surface bounds.
		var bg m.Color
		fg := th.FGDisabled
		padX := 2
		if p.variant == m.ButtonText {
			padX = 0
		} else {
			bg = m.Mix(th.BG, th.BGSecondary, 0.85)
		}
		boxSt := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).Justify(m.JustifyCenter).GapAll(1).PadXY(padX, 0)
		if bg.IsSet() {
			boxSt = boxSt.BGColor(bg)
		}
		txtSt := m.NewStyle().FGColor(fg).NoWrapText()
		if bg.IsSet() {
			txtSt = txtSt.BGColor(bg)
		}
		var parts []m.Node
		if p.loading {
			parts = append(parts, m.Spinner(m.SpinnerProps{}))
		}
		parts = append(parts, m.Text(p.label, txtSt))
		return m.Box(m.Props{ID: p.id, Style: boxSt}, parts...)
	}

	roleCol := th.Primary
	switch p.role {
	case m.RoleDanger:
		roleCol = th.Error
	case m.RoleWarning:
		roleCol = th.Warning
	case m.RoleSuccess:
		roleCol = th.Success
	}

	var bg, fg m.Color
	bold := false
	focusUnderline := false
	padX := 2
	switch p.variant {
	case m.ButtonSolid:
		switch p.role {
		case m.RoleDanger:
			bg = m.Mix(th.BG, th.Error, 0.22)
			fg = th.Error
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Error, 0.10)
				fg = m.Mix(th.FGHighlightStrong, th.Error, 0.72)
			}
			if focus.Visible || hovered {
				bg = th.Error
				fg = th.BG
			}
		case m.RoleWarning:
			bg = m.Mix(th.BG, th.Warning, 0.20)
			fg = th.Warning
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Warning, 0.10)
				fg = m.Mix(th.FGHighlightStrong, th.Warning, 0.72)
			}
			if focus.Visible || hovered {
				bg = th.Warning
				fg = th.BG
			}
		case m.RoleSuccess:
			bg = m.Mix(th.BG, th.Success, 0.20)
			fg = th.Success
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Success, 0.10)
				fg = m.Mix(th.FGHighlightStrong, th.Success, 0.72)
			}
			if focus.Visible || hovered {
				bg = th.Success
				fg = th.BG
			}
		default:
			// Primary hero CTA uses crisp high-contrast frosted snow on obsidian (shifting to vivid
			// glacial cyan on focus), or obsidian on alabaster light mode. When Primary is mono-close
			// to FGHighlightStrong, focus shifts to a high-contrast surface with underline.
			monoPrimary := colorsClose(th.Primary, th.FGHighlightStrong)
			if th.Mode == m.ModeLight {
				bg = th.FGHighlightStrong
				fg = th.BG
				if focus.Visible {
					if monoPrimary {
						bg = th.BGInset
						fg = th.FGHighlightStrong
						focusUnderline = true
					} else {
						bg = th.Primary
						fg = th.BG
					}
				} else if hovered {
					bg = m.Mix(th.FGHighlightStrong, th.Primary, 0.5)
					fg = th.BG
				}
			} else {
				bg = m.Mix(th.FGHighlightStrong, th.Primary, 0.22)
				fg = th.BG
				if focus.Visible {
					if monoPrimary {
						bg = th.BGSecondaryHover
						fg = th.FGHighlightStrong
						focusUnderline = true
					} else {
						bg = th.Primary
					}
				} else if hovered {
					bg = th.FGHighlightStrong
				}
			}
		}
		bold = true
	case m.ButtonText:
		padX = 0
		fg = th.FGSecondary
		if p.role != m.RoleDefault {
			fg = roleCol
		}
		if focus.Visible {
			bg = m.Mix(th.BG, roleCol, 0.18)
			fg = th.FGHighlightStrong
			focusUnderline = true
		} else if hovered {
			bg = m.Mix(th.BG, th.BGSecondary, 0.90)
			fg = th.FGHighlightStrong
		}
	default:
		// Secondary actions use subtle recessed/lifted surfaces with restrained semantic ink
		// instead of loud filled blocks, shifting to crisp accent fill on keyboard focus without underline.
		bg = m.Mix(th.BG, th.BGSecondary, 0.90)
		fg = m.Mix(th.FGSecondary, th.FG, 0.85)
		if th.Mode == m.ModeLight {
			bg = th.BGSecondary
			fg = th.FG
		}
		switch p.role {
		case m.RolePrimary:
			fg = th.Primary
			bg = m.Mix(th.BG, th.Primary, 0.14)
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Primary, 0.10)
			}
		case m.RoleDanger:
			fg = m.Mix(th.FGSecondary, th.Error, 0.85)
			bg = m.Mix(th.BG, th.Error, 0.12)
			if th.Mode == m.ModeLight {
				fg = th.Error
			}
		case m.RoleWarning:
			fg = th.Warning
			bg = m.Mix(th.BG, th.Warning, 0.12)
		case m.RoleSuccess:
			fg = th.Success
			bg = m.Mix(th.BG, th.Success, 0.12)
		}
		if focus.Visible {
			bg = roleCol
			fg = th.BG
			bold = true
		} else if hovered {
			bg = m.Mix(th.BGSecondary, roleCol, 0.18)
			fg = th.FGHighlightStrong
		}
	}

	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).Justify(m.JustifyCenter).GapAll(1).PadXY(padX, 0)
	if !p.loading {
		st.MouseShape = m.MouseShapePointer
	}
	if bg.IsSet() {
		st = st.BGColor(bg)
	}
	st = st.FGColor(fg)

	labelSt := m.NewStyle().FGColor(fg).NoWrapText()
	if bg.IsSet() {
		labelSt = labelSt.BGColor(bg)
	}
	if bold {
		labelSt = labelSt.Bold()
	}
	if focus.Visible {
		labelSt = labelSt.Bold()
		if focusUnderline {
			labelSt = labelSt.Underline()
		}
	}

	var parts []m.Node
	if p.loading {
		parts = append(parts, m.Spinner(m.SpinnerProps{}))
	}
	parts = append(parts, m.Text(p.label, labelSt))

	trigger := func() {
		if !p.disabled && !p.loading && p.onClick != nil {
			p.onClick()
		}
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  true,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, parts...)
})

type uiSwitchProps struct {
	id       string
	checked  bool
	disabled bool
	label    string
	onChange func(bool)
}

// uiSwitch renders a crisp flat rectangular toggle control (zero rounded pill caps) aligned to switchLabelIndent.
func uiSwitch(id string, checked, disabled bool, label string, onChange func(bool)) m.Node {
	return uiSwitchComp(uiSwitchProps{
		id:       id,
		checked:  checked,
		disabled: disabled,
		label:    label,
		onChange: onChange,
	})
}

var uiSwitchComp = m.Component(func(c *m.Ctx, p uiSwitchProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: p.disabled})
	hovered, setHovered := m.UseState(c, false)
	// Minimalist glacial track switch ("◦─" off, "─●" on) with zero chunky background brick.
	trackText := "◦─"
	trackFG := th.FGSecondary
	labelFG := th.FG
	var hoverBG m.Color
	if p.checked {
		trackText = "─●"
		trackFG = th.Primary
		labelFG = th.FGHighlightStrong
	}
	if p.disabled {
		trackFG = th.FGDisabled
		labelFG = m.Mix(th.FGDisabled, th.FGSecondary, 0.55)
	} else if focus.Visible {
		hoverBG = m.Mix(th.BG, th.Primary, 0.14)
		trackFG = th.Primary
		labelFG = th.FGHighlightStrong
	} else if hovered {
		hoverBG = m.Mix(th.BG, th.BGSecondary, 0.90)
		if !p.checked {
			trackFG = th.FG
		}
		labelFG = th.FGHighlightStrong
	}
	trigger := func() {
		if !p.disabled && p.onChange != nil {
			p.onChange(!p.checked)
		}
	}
	rowSt := m.NewStyle().H(1).MinW(0).Row().Align(m.AlignCenter).GapAll(1).PadXY(0, 0).Clip()
	if hoverBG.IsSet() {
		rowSt = rowSt.BGColor(hoverBG)
	}
	if !p.disabled {
		rowSt.MouseShape = m.MouseShapePointer
	}
	trackBoxSt := m.NewStyle().W(2).H(1).Fixed().Row().Align(m.AlignCenter)
	trackSt := m.NewStyle().FGColor(trackFG).NoWrapText()
	if hoverBG.IsSet() {
		trackBoxSt = trackBoxSt.BGColor(hoverBG)
		trackSt = trackSt.BGColor(hoverBG)
	}
	if (p.checked || focus.Visible) && !p.disabled {
		trackSt = trackSt.Bold()
	}
	parts := []m.Node{m.Box(m.Props{Style: trackBoxSt}, m.Text(trackText, trackSt))}
	if p.label != "" {
		lblSt := m.NewStyle().MinW(0).FGColor(labelFG).NoWrapText().Truncate()
		if hoverBG.IsSet() {
			lblSt = lblSt.BGColor(hoverBG)
		}
		if focus.Visible && !p.disabled {
			lblSt = lblSt.Bold().Underline()
		}
		parts = append(parts, m.Text(p.label, lblSt))
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  !p.disabled,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered && !p.disabled,
		Focused:    false,
		Style:      rowSt,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, parts...)
})

type uiModalProps struct {
	open     bool
	title    string
	subtitle string
	width    int
	winW     int
	winH     int
	footer   m.Node
	onClose  func()
	body     []m.Node
}

// uiModal renders a crisp zero-bleed rounded-border modal overlay with a flat rectangular close button
// and zero half-block morph perimeter or smudged shadow artifacts.
func uiModal(open bool, title, subtitle string, width, winW, winH int, footer m.Node, onClose func(), body ...m.Node) m.Node {
	if !open {
		return nil
	}
	return uiModalComp(uiModalProps{
		open:     open,
		title:    title,
		subtitle: subtitle,
		width:    width,
		winW:     winW,
		winH:     winH,
		footer:   footer,
		onClose:  onClose,
		body:     body,
	})
}

var activeModalCount atomic.Int32
var portalChordHandler atomic.Pointer[func(*m.KeyEvent)]

// uiModalCount returns the number of currently mounted uiModal overlays.
func uiModalCount() int32 {
	return activeModalCount.Load()
}

// anyUIModalOpen reports whether any uiModal overlay is currently mounted.
func anyUIModalOpen() bool {
	return activeModalCount.Load() > 0
}

// anyOtherUIModalOpen reports whether a uiModal other than the Command Palette is currently mounted.
func anyOtherUIModalOpen(paletteOpen bool) bool {
	n := activeModalCount.Load()
	if paletteOpen {
		n--
	}
	return n > 0
}

// setPortalChordHandler registers shellComp's capture-phase chrome chord handler for Portal modals.
func setPortalChordHandler(fn func(*m.KeyEvent)) {
	if fn == nil {
		portalChordHandler.Store(nil)
		return
	}
	portalChordHandler.Store(&fn)
}

var uiModalComp = m.Component(func(c *m.Ctx, p uiModalProps) m.Node {
	th := m.UseTheme(c)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !p.open {
			return nil
		}
		activeModalCount.Add(1)
		return func() {
			activeModalCount.Add(-1)
		}
	}, p.open)
	m.UseKey(c, func(ev *m.KeyEvent) {
		if p.open && ev.Key == m.KeyEscape && ev.Mod == m.ModNone && p.onClose != nil {
			ev.StopPropagation()
			ev.PreventDefault()
			p.onClose()
		}
	})
	if !p.open {
		return nil
	}
	w := clampDialogW(p.width, p.winW)
	maxH := 24
	if p.winH > 0 {
		maxH = max(8, p.winH-2)
	}
	bg := th.BG
	var headerLeft m.Node = m.Text(p.title, m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(bg).Bold().Truncate().Grow(1).MinW(0))
	if p.subtitle != "" {
		headerLeft = m.VStack(
			m.Text(p.title, m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(bg).Bold().Truncate()),
			m.Text(p.subtitle, m.NewStyle().FGColor(th.FGSecondary).BGColor(bg).Truncate()),
		).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).BGColor(bg))
	}
	headerParts := []m.Node{headerLeft}
	if p.onClose != nil {
		// Keep the top-right close glyph pointer-only because Escape already closes every modal,
		// preventing FocusTrap from landing initial focus on the corner icon in confirmation dialogs.
		closeSt := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).BGColor(bg)
		closeSt.MouseShape = m.MouseShapePointer
		headerParts = append(headerParts, m.Box(m.Props{
			ID:    "modal-close-" + p.title,
			Style: closeSt,
			OnClick: func(ev *m.MouseEvent) {
				ev.StopPropagation()
				p.onClose()
			},
		}, m.Text("×", m.NewStyle().FGColor(th.FGSecondary).BGColor(bg).NoWrapText())))
	}
	headerRow := m.HStack(headerParts...).Gap(2).Style(
		m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(bg).Fixed(),
	)
	headerBlock := m.VStack(headerRow, m.Divider()).Gap(0).Style(m.NewStyle().WPct(100).BGColor(bg).Fixed())
	innerParts := []m.Node{headerBlock}
	if len(p.body) > 0 {
		innerParts = append(innerParts, m.VStack(p.body...).Gap(1).Style(m.NewStyle().WPct(100).Grow(1).MinH(0).BGColor(bg)))
	}
	if p.footer != nil {
		innerParts = append(innerParts, m.VStack(m.Divider(), p.footer).Gap(0).Style(m.NewStyle().WPct(100).BGColor(bg).Fixed()))
	}
	// Outer border box has no contrasting BG and interior matches th.BG so there is zero BG bleed.
	// Generous horizontal padding (3 on wide, 2 on narrow) gives floating dialogs web-UI breathing room.
	modalPadX := 3
	if p.winW > 0 && p.winW < 100 {
		modalPadX = 2
	}
	card := m.Box(m.Props{
		FocusTrap: true,
		Style: m.NewStyle().W(w).MaxH(maxH).Fixed().Col().
			WithBorder(m.BorderRounded).WithBorderColor(th.BorderHighlight),
		OnClick: func(ev *m.MouseEvent) { ev.StopPropagation() },
		OnKeyDownCapture: func(ev *m.KeyEvent) {
			if h := portalChordHandler.Load(); h != nil && *h != nil {
				(*h)(ev)
			}
		},
		OnKeyDown: func(ev *m.KeyEvent) {
			if p.open && ev.Key == m.KeyEscape && ev.Mod == m.ModNone && p.onClose != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				p.onClose()
			}
		},
	}, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().GapAll(0).
			BGColor(bg).PadXY(modalPadX, 0),
	}, innerParts...))

	return m.Portal(900, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).
			BGColor(th.Backdrop).
			Justify(m.JustifyCenter).Align(m.AlignCenter),
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			if p.onClose != nil {
				p.onClose()
			}
		},
	}, card))
})

// statusTag renders a flat typographic status label without any rounded capsule background.
func statusTag(th m.Theme, label string, fg m.Color) m.Node {
	if !fg.IsSet() {
		fg = th.FGSecondary
	}
	return m.Text(label, m.NewStyle().FGColor(fg).Bold().NoWrapText().Fixed())
}

// statusDotTrunc renders a glyph-plus-label indicator whose label truncates gracefully inside tight headers.
func statusDotTrunc(th m.Theme, glyph, label string, glyphFG, textFG, bg m.Color) m.Node {
	if glyph == "○" {
		glyph = "◦"
	}
	if !glyphFG.IsSet() {
		glyphFG = th.Primary
	}
	if !textFG.IsSet() {
		textFG = th.FGSecondary
	}
	gSt := m.NewStyle().W(2).H(1).Fixed().FGColor(glyphFG).NoWrapText()
	tSt := m.NewStyle().H(1).MinW(0).FGColor(textFG).NoWrapText().Truncate()
	rowSt := m.NewStyle().H(1).MinW(0).Row().Align(m.AlignCenter).Clip()
	if bg.IsSet() {
		gSt = gSt.BGColor(bg)
		tSt = tSt.BGColor(bg)
		rowSt = rowSt.BGColor(bg)
	}
	return m.HStack(
		m.Text(glyph, gSt),
		m.Text(label, tSt),
	).Gap(0).Style(rowSt)
}

// statusDot renders an inline glyph-plus-label indicator (such as "● Local") with no capsule,
// normalizing wide U+25CB hollow circles to single-cell U+25E6 ("◦") so they never clip into "C".
func statusDot(th m.Theme, glyph, label string, glyphFG, textFG, bg m.Color) m.Node {
	if glyph == "○" {
		glyph = "◦"
	}
	if !glyphFG.IsSet() {
		glyphFG = th.Primary
	}
	if !textFG.IsSet() {
		textFG = th.FGSecondary
	}
	gSt := m.NewStyle().W(2).H(1).Fixed().FGColor(glyphFG).NoWrapText()
	tSt := m.NewStyle().H(1).Fixed().FGColor(textFG).NoWrapText()
	rowSt := m.NewStyle().H(1).Fixed().Row().Align(m.AlignCenter)
	if bg.IsSet() {
		gSt = gSt.BGColor(bg)
		tSt = tSt.BGColor(bg)
		rowSt = rowSt.BGColor(bg)
	}
	return m.HStack(
		m.Text(glyph, gSt),
		m.Text(label, tSt),
	).Gap(0).Style(rowSt)
}

type framedTextAreaProps struct {
	focused bool
	rows    int
	ta      m.TextAreaProps
}

// framedTextArea renders a flat borderless TextArea strictly inside an uncolored rounded border frame
// using th.BG fill and SurfaceFilled+RadiusNone so there is zero double-moat, zero dark slit, and zero BG bleed.
// For 3+ rows, Matrix's borderless relief insets (bt=1, bb=1) are clipped away by an inner Clip box while
// keeping an identical tree shape across all row counts so growing lines never unmounts the editor.
// Active-line tinting is cleanly neutralized via taTheme.Primary = th.BG while a sibling pointer-transparent
// cursor overlay preserves a high-contrast hardware caret at the exact screen position.
func framedTextArea(th m.Theme, focused bool, rows int, p m.TextAreaProps) m.Node {
	_ = th
	return framedTextAreaComp(framedTextAreaProps{
		focused: focused,
		rows:    rows,
		ta:      p,
	})
}

var framedTextAreaComp = m.Component(func(c *m.Ctx, props framedTextAreaProps) m.Node {
	th := m.UseTheme(c)
	clipRef, clipRect := m.UseMeasure(c)
	caret, setCaret := m.UseState(c, m.TextCaret{})

	p := props.ta
	borderCol := th.Border
	if props.focused {
		borderCol = th.Primary
	}
	innerH := max(1, props.rows)
	st := p.Style
	st.Width = m.Pct(100)
	if innerH >= 3 {
		st.Position = m.PositionAbsolute
		st.Top = m.OptInt{Set: true, Val: -1}
		st.Left = m.OptInt{Set: true, Val: 0}
		st.Height = m.Cells(innerH + 2)
	} else {
		st.Position = m.PositionRelative
		st.Top = m.OptInt{}
		st.Left = m.OptInt{}
		st.Height = m.Cells(innerH)
	}
	st.BG = th.BG
	st.FG = th.FG
	st.SurfaceBorderless = true
	st.SurfaceFilled = true
	st.SurfaceRadius = m.RadiusNone
	if st.Padding == (m.Edges{}) {
		st.Padding = m.PadXY(1, 0)
	}
	p.Style = st
	origCaretCb := p.OnCaretChange
	p.OnCaretChange = func(tc m.TextCaret) {
		setCaret(tc)
		if origCaretCb != nil {
			origCaretCb(tc)
		}
	}

	// Set Primary = th.BG inside TextArea so Primary.Alpha(.08) blends invisibly to exact th.BG
	// on dark and light themes; restore high-contrast cursor via the sibling overlay below.
	taTheme := th
	taTheme.Primary = th.BG

	var overlayCursor m.Cursor
	if props.focused && !p.Disabled && !clipRect.Empty() {
		cx := 1
		cy := 0
		if !caret.ScreenRect.Empty() {
			cx = max(0, min(clipRect.W-1, caret.ScreenRect.X-clipRect.X))
			cy = max(0, min(clipRect.H-1, caret.ScreenRect.Y-clipRect.Y))
		}
		overlayCursor = m.Cursor{
			Active: true,
			X:      cx,
			Y:      cy,
			Shape:  m.CursorBar,
			Blink:  true,
			Color:  th.Primary,
		}
	}

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Fixed().
			WithBorder(m.BorderRounded).WithBorderColor(borderCol),
	}, m.Box(m.Props{
		Ref:   clipRef,
		Style: m.NewStyle().WPct(100).H(innerH).Fixed().Clip(),
	},
		m.ThemeContext.Provider(taTheme, m.TextArea(p)),
		m.Box(m.Props{
			Cursor: overlayCursor,
			Style:  m.NewStyle().Absolute().TopOffset(0).LeftOffset(0).WPct(100).HPct(100).IgnorePointer(),
		}),
	))
})

// framedCodeBox renders syntax-highlighted code lines directly inside a plain inset box wrapped by
// an uncolored rounded border frame so there is zero nested surface moat and zero BG bleed.
func framedCodeBox(th m.Theme, lang, code string) m.Node {
	trimmed := strings.TrimSuffix(code, "\n")
	lines := m.Highlight(trimmed, lang, th)
	rows := make([]m.Node, 0, max(1, len(lines)))
	for _, spans := range lines {
		if len(spans) == 0 {
			rows = append(rows, m.Text(" ", m.NewStyle().WPct(100).BGColor(th.BGInset)))
			continue
		}
		rows = append(rows, m.RichText(m.Props{
			Style: m.NewStyle().WPct(100).BGColor(th.BGInset).WrapMode(m.WrapChar),
		}, spans...))
	}
	if len(rows) == 0 {
		rows = append(rows, m.Text(" ", m.NewStyle().WPct(100).BGColor(th.BGInset)))
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).
			WithBorder(m.BorderRounded).WithBorderColor(th.Border),
	}, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Col().BGColor(th.BGInset).PadXY(1, 0),
	}, rows...))
}

// hasUnsupportedTerminalScript reports whether s contains script ranges (such as Arabic, Hebrew,
// Indic, Thai, or CJK/Hangul) that render as missing-glyph tofu boxes in standard monospace fonts.
func hasUnsupportedTerminalScript(s string) bool {
	for _, r := range s {
		if r < 0x0590 {
			continue
		}
		if unicode.In(r,
			unicode.Arabic,
			unicode.Hebrew,
			unicode.Syriac,
			unicode.Devanagari,
			unicode.Bengali,
			unicode.Gurmukhi,
			unicode.Gujarati,
			unicode.Tamil,
			unicode.Telugu,
			unicode.Kannada,
			unicode.Malayalam,
			unicode.Thai,
			unicode.Lao,
			unicode.Tibetan,
			unicode.Myanmar,
			unicode.Khmer,
			unicode.Han,
			unicode.Hiragana,
			unicode.Katakana,
			unicode.Hangul,
		) {
			return true
		}
	}
	return false
}

// safePickerTitle returns title unless it contains scripts that render as tofu boxes in monospace
// terminals, in which case it falls back cleanly to an ASCII/Latin description or code.
func safePickerTitle(title, desc, value string) string {
	if title != "" && !hasUnsupportedTerminalScript(title) {
		return title
	}
	if desc != "" {
		// Pick the last clean Latin segment when descriptions look like "Right to left · Arabic".
		for _, sep := range []string{" · ", " - ", ", "} {
			if strings.Contains(desc, sep) {
				parts := strings.Split(desc, sep)
				for i := len(parts) - 1; i >= 0; i-- {
					cand := strings.TrimSpace(parts[i])
					if cand != "" && !hasUnsupportedTerminalScript(cand) &&
						!strings.EqualFold(cand, "Right to left") {
						return cand
					}
				}
			}
		}
		if !hasUnsupportedTerminalScript(desc) {
			return desc
		}
	}
	return cmp.Or(value, title)
}

// listGroupHeader renders a quiet, restrained uppercase section micro-label for master lists.
func listGroupHeader(l Layout, th m.Theme, label string) m.Node {
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).
			PadTRBL(0, l.ScrollGap, 0, l.PaneX).Clip(),
	}, m.Text(strings.ToUpper(label), m.NewStyle().
		FGColor(th.FGSecondary).NoWrapText().Truncate()))
}

// microLabel renders a subtle uppercase editorial section label matching modern web dashboards.
func microLabel(th m.Theme, label string) m.Node {
	return m.Text(strings.ToUpper(label), m.NewStyle().
		FGColor(th.FGSecondary).NoWrapText().Truncate())
}

// formInputStyle returns the shared single-line input style, leaving BG unset so Matrix applies
// native inset idle, hover, and primary focus highlights cleanly.
func formInputStyle(th m.Theme) m.Style {
	_ = th
	return m.NewStyle().PadXY(1, 0)
}

// listRow renders a 1-row selectable item keeping ScrollGap outside the highlight background.
func listRow(l Layout, th m.Theme, selected bool, content m.Node) m.Node {
	return listRowPad(l, th, selected, l.ScrollGap, content)
}

// listRowPad renders a 1-row selectable item with explicit right clearance outside the highlight background.
func listRowPad(l Layout, th m.Theme, selected bool, rightPad int, content m.Node) m.Node {
	return listRowFocus(l, th, selected, true, rightPad, content)
}

// listRowFocus renders a 1-row selectable item that distinguishes focused active selection from
// dimmed unfocused selection on multi-pane screens, keeping 1 cell of left clearance away from
// window edges and vertical dividers on wide layouts.
func listRowFocus(l Layout, th m.Theme, selected, focused bool, rightPad int, content m.Node) m.Node {
	return listRowFocusPad(l, th, selected, focused, max(0, l.PaneX-1), rightPad, content)
}

// unfocusedSelBG returns a whisper-subtle neutral selection fill for selected rows in unfocused master panes.
func unfocusedSelBG(th m.Theme) m.Color {
	return m.Mix(th.BG, th.BGSecondary, 0.80)
}

// listRowFocusPad renders a 1-row selectable item with explicit left and right clearance outside the highlight.
func listRowFocusPad(l Layout, th m.Theme, selected, focused bool, leftPad, rightPad int, content m.Node) m.Node {
	_ = l
	innerStyle := m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 1, 0, 0)
	var rail m.Node
	if selected && focused {
		innerStyle = innerStyle.BGColor(th.FGHighlightBG).FGColor(th.FGHighlightStrong).Bold()
		rail = m.Text("▎", m.NewStyle().W(1).Fixed().FGColor(th.Primary).BGColor(th.FGHighlightBG))
	} else if selected {
		bg := unfocusedSelBG(th)
		innerStyle = innerStyle.BGColor(bg).FGColor(th.FG)
		rail = m.Text("▎", m.NewStyle().W(1).Fixed().FGColor(th.BorderHighlight).BGColor(bg))
	} else {
		rail = m.Box(m.Props{Style: m.NewStyle().W(1).Fixed()})
	}
	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).H(1).Fixed().PadTRBL(0, rightPad, 0, leftPad),
	}, m.Box(m.Props{
		Style: innerStyle,
	}, rail, m.Box(m.Props{
		Style: m.NewStyle().Grow(1).MinW(0).H(1).Row().Align(m.AlignCenter).Clip(),
	}, content)))
}

type flushTextBtnProps struct {
	id          string
	label       string
	fg          m.Color
	interactive bool
	onClick     func()
}

// flushTextBtnComp uses Surface directly because Matrix Button replaces PadXY(0, 0) with PadXY(1, 0).
var flushTextBtnComp = m.Component(func(c *m.Ctx, p flushTextBtnProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	hovered, setHovered := m.UseState(c, false)
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(0, 0)
	st.MouseShape = m.MouseShapePointer
	fg := p.fg
	if !fg.IsSet() {
		if p.interactive {
			fg = m.Mix(th.FG, th.Primary, 0.30)
		} else {
			fg = th.FGSecondary
		}
	}
	var bg m.Color
	txtSt := m.NewStyle().NoWrapText()
	if focus.Visible {
		tint := p.fg
		if !tint.IsSet() {
			tint = th.Primary
		}
		bg = m.Mix(th.BGSecondary, tint, 0.22)
		st = st.BGColor(bg)
		fg = th.FGHighlightStrong
		txtSt = txtSt.BGColor(bg).Bold().Underline()
	} else if hovered {
		fg = th.FGHighlightStrong
	}
	st = st.FGColor(fg)
	txtSt = txtSt.FGColor(fg)
	trigger := func() {
		if p.onClick != nil {
			p.onClick()
		}
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  true,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, m.Text(p.label, txtSt))
})

// flushTextBtn renders a zero-padded borderless text action aligned flush with surrounding text.
func flushTextBtn(id, label string, fg m.Color, onClick func()) m.Node {
	return flushTextBtnComp(flushTextBtnProps{
		id:      id,
		label:   label,
		fg:      fg,
		onClick: onClick,
	})
}

// refreshBtn renders a quiet ghost refresh action for pane headers.
func refreshBtn(id, label string, onClick func()) m.Node {
	lbl := cmp.Or(strings.TrimSpace(strings.TrimPrefix(label, "↻ ")), "Refresh")
	return flushTextBtnComp(flushTextBtnProps{
		id:          id,
		label:       lbl,
		interactive: false,
		onClick:     onClick,
	})
}

type toggleChipProps struct {
	id       string
	checked  bool
	selected bool
	focused  bool
	disabled bool
	noFocus  bool
	onChange func(bool)
}

var toggleChipComp = m.Component(func(c *m.Ctx, p toggleChipProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: p.disabled || p.noFocus})
	hovered, setHovered := m.UseState(c, false)
	st := m.NewStyle().W(3).H(1).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyCenter).PadXY(0, 0)
	if !p.disabled {
		st.MouseShape = m.MouseShapePointer
	}
	glyph := "◦"
	fg := th.FGSecondary
	bold := false
	if p.checked {
		glyph = "●"
		fg = th.Primary
		bold = true
	}
	var chipBG m.Color
	if p.disabled {
		if p.checked {
			// Locked-on items (such as Essential skills) stay visibly active instead of looking off.
			fg = m.Mix(th.Primary, th.FGSecondary, 0.45)
		} else {
			fg = th.FGDisabled
		}
		bold = false
		if p.selected {
			if p.focused {
				chipBG = th.FGHighlightBG
			} else {
				chipBG = unfocusedSelBG(th)
			}
		}
	} else {
		if p.selected {
			if p.focused {
				chipBG = th.FGHighlightBG
				if p.checked {
					fg = th.FGHighlightStrong
				} else {
					fg = th.FGHighlight
				}
			} else {
				chipBG = unfocusedSelBG(th)
				if p.checked {
					fg = m.Mix(th.Primary, th.FGHighlightStrong, 0.35)
				} else {
					fg = th.FGSecondary
				}
			}
		}
		if focus.Visible {
			if p.selected && p.focused {
				chipBG = m.Mix(th.FGHighlightBG, th.Primary, 0.34)
			} else {
				chipBG = m.Mix(th.BGSecondary, th.Primary, 0.32)
			}
			fg = th.FGHighlightStrong
			bold = true
		} else if hovered {
			if p.selected && p.focused {
				chipBG = m.Mix(th.FGHighlightBG, th.Primary, 0.18)
			} else {
				chipBG = m.Mix(th.BGSecondary, th.Primary, 0.14)
			}
			if !p.checked {
				fg = th.FGHighlight
			}
		}
	}
	textSt := m.NewStyle().FGColor(fg).NoWrapText()
	if chipBG.IsSet() {
		st = st.BGColor(chipBG)
		textSt = textSt.BGColor(chipBG)
	}
	if bold {
		textSt = textSt.Bold()
	}
	trigger := func() {
		if !p.disabled && p.onChange != nil {
			p.onChange(!p.checked)
		}
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  !p.disabled && !p.noFocus,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered && !p.disabled,
		Focused:    false,
		Style:      st.FGColor(fg),
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, m.Text(glyph, textSt))
})

// toggleChip renders a crisp 1-row focusable glyph toggle for dense tables and lists.
func toggleChip(id string, checked, disabled bool, onChange func(bool)) m.Node {
	return toggleChipSelected(id, checked, false, disabled, onChange)
}

// toggleChipSelected renders a 1-row glyph toggle with high-contrast colors when its row is selected and focused.
func toggleChipSelected(id string, checked, selected, disabled bool, onChange func(bool)) m.Node {
	return toggleChipFocus(id, checked, selected, true, disabled, onChange)
}

// toggleChipFocus renders a 1-row glyph toggle matching focused or unfocused row selection fills.
func toggleChipFocus(id string, checked, selected, focused, disabled bool, onChange func(bool)) m.Node {
	return toggleChipComp(toggleChipProps{
		id:       id,
		checked:  checked,
		selected: selected,
		focused:  focused,
		disabled: disabled,
		onChange: onChange,
	})
}

// toggleChipRow renders a mouse-clickable non-focusable glyph toggle for use inside VirtualList rows
// so pressing Tab exits the list instead of trapping focus across every row's dot.
func toggleChipRow(id string, checked, selected, focused, disabled bool, onChange func(bool)) m.Node {
	return toggleChipComp(toggleChipProps{
		id:       id,
		checked:  checked,
		selected: selected,
		focused:  focused,
		disabled: disabled,
		noFocus:  true,
		onChange: onChange,
	})
}

type flushTabBtnProps struct {
	id       string
	label    string
	active   bool
	disabled bool
	onClick  func()
}

var flushTabBtnComp = m.Component(func(c *m.Ctx, p flushTabBtnProps) m.Node {
	th := m.UseTheme(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: p.disabled})
	hovered, setHovered := m.UseState(c, false)
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(0, 0)
	if !p.disabled {
		st.MouseShape = m.MouseShapePointer
	}
	labelSt := m.NewStyle().NoWrapText()
	fg := th.FGSecondary
	var bg m.Color
	switch {
	case p.active:
		fg = th.FGHighlightStrong
		labelSt = labelSt.Bold().Underline().WithUnderlineColor(th.Primary)
		if focus.Visible {
			bg = m.Mix(th.BGSecondary, th.Primary, 0.24)
		}
	case p.disabled:
		fg = th.FGDisabled
	case focus.Visible:
		// Signal keyboard focus on inactive tabs with fill and bold ink without mimicking the active underline.
		fg = th.FGHighlightStrong
		bg = m.Mix(th.BGSecondary, th.Primary, 0.24)
		labelSt = labelSt.Bold()
	case hovered:
		fg = th.FGHighlight
	}
	if bg.IsSet() {
		st = st.BGColor(bg)
		labelSt = labelSt.BGColor(bg)
	}
	st = st.FGColor(fg)
	labelSt = labelSt.FGColor(fg)
	trigger := func() {
		if !p.disabled && p.onClick != nil {
			p.onClick()
		}
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  !p.disabled,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered && !p.disabled,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			trigger()
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnKeyDown: func(ev *m.KeyEvent) {
			if (ev.Key == m.KeyEnter || ev.Key == m.KeySpace) && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				trigger()
			}
		},
	}, m.Text(p.label, labelSt))
})

// flushTabBtn renders a true zero-padding focusable tab button aligned flush with surrounding text.
func flushTabBtn(id, label string, active, disabled bool, onClick func()) m.Node {
	return flushTabBtnComp(flushTabBtnProps{
		id:       id,
		label:    label,
		active:   active,
		disabled: disabled,
		onClick:  onClick,
	})
}

// subTab describes one item in a compact single-row inline navigation strip.
type subTab struct {
	ID    string
	Label string
	Badge string
}

// renderSubNav draws a crisp 1-row secondary tab strip on the base background, aligned with EdgeX.
func renderSubNav(l Layout, th m.Theme, idPrefix, active string, items []subTab, onSelect func(string), trailing ...m.Node) m.Node {
	btns := make([]m.Node, 0, len(items))
	for _, it := range items {
		item := it
		lbl := item.Label
		if item.Badge != "" {
			lbl += " " + item.Badge
		}
		btns = append(btns, flushTabBtn(
			idPrefix+"-"+item.ID,
			lbl,
			item.ID == active,
			false,
			func() { onSelect(item.ID) },
		))
	}
	barStyle := m.NewStyle().WPct(100).H(1).Fixed().Row().
		Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
		BGColor(th.BG).PadXY(l.EdgeX, 0).Clip()
	tabRow := m.HStack(btns...).Gap(l.GapCol).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
	var bar m.Node
	if len(trailing) == 0 {
		bar = m.Box(m.Props{Style: barStyle}, tabRow)
	} else {
		right := m.HStack(trailing...).Gap(l.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		bar = m.Box(m.Props{Style: barStyle}, tabRow, right)
	}
	return m.VStack(bar, m.Divider()).Style(m.NewStyle().WPct(100).Fixed())
}

// sectionHeading renders a consistent uppercase-style or bold section header with a subtle muted subtitle.
func sectionHeading(th m.Theme, title, subtitle string) m.Node {
	if subtitle == "" {
		return m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText())
	}
	return m.VStack(
		m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()),
		m.Text(subtitle, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
	)
}
