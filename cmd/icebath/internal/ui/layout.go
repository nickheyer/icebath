package ui

import (
	"cmp"
	"strings"
	"sync"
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
	GapTextBtn   int // Minimum gap between adjacent borderless text buttons/tabs so labels never fuse.
	GapWrapY     int // Vertical gap between wrapped rows of filled buttons/chips so boxes never touch.
	GapBlock     int // Vertical gap between distinct blocks or sections.
	GapCol       int // Horizontal gap between side-by-side borderless columns.
	SidebarW     int // Chat sessions sidebar width.
	NavRailW     int // Grouped left navigation rail width in Workspace and System.
	InspectorW   int // Chat right inspector width (fits 5 tabs with count badges cleanly).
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
			GapTextBtn:   2,
			GapWrapY:     1,
			GapBlock:     1,
			GapCol:       2,
			SidebarW:     24,
			NavRailW:     20,
			InspectorW:   36,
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
		GapTextBtn:   2,
		GapWrapY:     1,
		GapBlock:     1,
		GapCol:       3,
		SidebarW:     32,
		NavRailW:     23,
		InspectorW:   44,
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
	if winW < 26 {
		return max(12, winW-2)
	}
	return min(winW-2, max(24, min(want, winW-4)))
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

// wrapTextActionRow renders a wrapping row of borderless text actions using GapTextBtn so
// multi-word links never fuse on narrow terminals and wrapped rows keep vertical separation.
func wrapTextActionRow(l Layout, children ...m.Node) m.Node {
	return m.HStack(children...).Gap(0).Style(
		m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(l.GapTextBtn, l.GapWrapY).WrapItems(),
	)
}

// wrapActionRow renders a wrapping row of buttons or chips with guaranteed vertical separation
// (l.GapWrapY) so wrapped rows of filled boxes never touch vertically.
func wrapActionRow(l Layout, children ...m.Node) m.Node {
	return m.HStack(children...).Gap(0).Style(
		m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(l.GapInline, l.GapWrapY).WrapItems(),
	)
}

// editorialSection groups a micro-label header row above its body with guaranteed breathing room
// so section headings never sit glued to inputs, chips, or lists.
func editorialSection(l Layout, header m.Node, body ...m.Node) m.Node {
	parts := make([]m.Node, 0, len(body)+1)
	if header != nil {
		parts = append(parts, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 1, 0),
		}, header))
	}
	parts = append(parts, body...)
	return m.VStack(parts...).Gap(0).Style(m.NewStyle().WPct(100))
}

// modalFooter renders the canonical modal footer: left-aligned muted hint and right-aligned actions.
func modalFooter(l Layout, th m.Theme, hint string, buttons ...m.Node) m.Node {
	var left m.Node
	if hint != "" {
		left = m.Text(hint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).NoWrapText().Truncate().Grow(1).MinW(0))
	} else {
		left = m.Spacer()
	}
	right := m.HStack(buttons...).Gap(l.GapInline).Style(
		m.NewStyle().Fixed().Align(m.AlignCenter).BGColor(th.BG),
	)
	return m.HStack(left, right).Gap(l.GapCol).Style(
		m.NewStyle().WPct(100).Align(m.AlignCenter).Justify(m.JustifySpaceBetween).BGColor(th.BG),
	)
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
	inModal := m.UseContext(c, modalLayerCtx)
	// Keep loading buttons focusable so async actions (Scan, Run Doctor) do not drop keyboard focus mid-flight.
	hardDisabled := p.disabled && !p.loading
	// Latch AutoFocus per focus ID on first enabled mount without changing UseFocus deps so
	// disabled toggles or closing an unrelated foreground modal never churn fm.order or re-hijack focus,
	// while swapping p.id in the same unkeyed slot still auto-focuses the new target cleanly.
	autoFocusedIDRef := m.UseRef(c, "")
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: hardDisabled})
	latchKey := focus.ID
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !p.autoFocus {
			autoFocusedIDRef.Current = ""
			return nil
		}
		if autoFocusedIDRef.Current != latchKey && !hardDisabled {
			autoFocusedIDRef.Current = latchKey
			if (inModal || !anyUIModalOpen()) && focus.Focus != nil {
				focus.Focus()
			}
		}
		return nil
	}, p.autoFocus, latchKey, hardDisabled)
	hovered, setHovered := m.UseState(c, false)
	m.UseEffect(c, func() m.Cleanup {
		if hardDisabled {
			setHovered(false)
		}
		return nil
	}, hardDisabled)
	if hardDisabled {
		// Disabled controls sit cleanly on recessed BGInset so they never impersonate enabled ButtonFlat.
		var bg m.Color
		fg := th.FGDisabled
		padX := 2
		if p.variant == m.ButtonText {
			padX = 0
		} else {
			bg = th.BGInset
		}
		boxSt := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).Justify(m.JustifyCenter).GapAll(1).PadXY(padX, 0)
		if bg.IsSet() {
			boxSt = boxSt.BGColor(bg)
		}
		txtSt := m.NewStyle().FGColor(fg).NoWrapText()
		if bg.IsSet() {
			txtSt = txtSt.BGColor(bg)
		}
		// Omit ID on the non-focusable Box so Matrix's findNodeByFocusID does not return a non-nil
		// RelatedTarget when disabling a focused button triggers synthetic focus.repair().
		return m.Box(m.Props{Style: boxSt}, m.Text(p.label, txtSt))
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
			bg = m.Mix(th.BG, th.Error, 0.34)
			fg = m.Mix(th.FGHighlightStrong, th.Error, 0.55)
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Error, 0.12)
				fg = m.Mix(th.FGHighlightStrong, th.Error, 0.72)
			}
			if focus.Visible || hovered {
				bg = th.Error
				fg = th.BG
			}
		case m.RoleWarning:
			bg = m.Mix(th.BG, th.Warning, 0.26)
			fg = th.Warning
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Warning, 0.12)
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
		// Interactive text actions sit noticeably brighter than passive FGSecondary captions.
		// Focus uses crisp bold underlined accent ink with transparent background so zero-pad
		// text links never collapse into clipped solid blocks beside padded buttons.
		fg = m.Mix(th.FG, th.FGSecondary, 0.45)
		if p.role != m.RoleDefault {
			fg = roleCol
		}
		if focus.Visible {
			fg = roleCol
			bold = true
			focusUnderline = true
		} else if hovered {
			fg = th.FGHighlightStrong
		}
	default:
		// Secondary actions sit cleanly lifted above disabled BGInset surfaces; default-role focus uses
		// a distinct neutral-accent tint instead of full solid cyan so Cancel never hijacks primary CTAs.
		bg = th.BGSecondaryHover
		fg = th.FGHighlight
		if th.Mode == m.ModeLight {
			bg = th.BGSecondary
			fg = th.FGHighlight
		}
		switch p.role {
		case m.RolePrimary:
			fg = th.Primary
			bg = m.Mix(th.BG, th.Primary, 0.16)
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Primary, 0.12)
				fg = m.Mix(th.FGHighlightStrong, th.Primary, 0.72)
			}
		case m.RoleDanger:
			fg = m.Mix(th.FGHighlight, th.Error, 0.85)
			bg = m.Mix(th.BG, th.Error, 0.16)
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Error, 0.12)
				fg = m.Mix(th.FGHighlightStrong, th.Error, 0.72)
			}
		case m.RoleWarning:
			fg = th.Warning
			bg = m.Mix(th.BG, th.Warning, 0.16)
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Warning, 0.10)
				fg = m.Mix(th.FGHighlightStrong, th.Warning, 0.72)
			}
		case m.RoleSuccess:
			fg = th.Success
			bg = m.Mix(th.BG, th.Success, 0.16)
			if th.Mode == m.ModeLight {
				bg = m.Mix(th.BG, th.Success, 0.10)
				fg = m.Mix(th.FGHighlightStrong, th.Success, 0.72)
			}
		}
		if focus.Visible {
			if p.role == m.RoleDefault {
				if th.Mode == m.ModeLight {
					bg = m.Mix(th.BGSecondary, th.Primary, 0.30)
				} else {
					bg = m.Mix(th.BGSecondaryHover, th.Primary, 0.34)
				}
				fg = th.FGHighlightStrong
				focusUnderline = true
			} else {
				bg = roleCol
				fg = th.BG
			}
			bold = true
		} else if hovered {
			bg = m.Mix(th.BGSecondaryHover, roleCol, 0.18)
			fg = th.FGHighlightStrong
		}
	}

	if p.loading {
		if p.variant != m.ButtonText {
			bg = th.BGInset
		}
		fg = th.FGSecondary
		if focus.Visible {
			if p.variant != m.ButtonText {
				bg = m.Mix(th.BGInset, th.Primary, 0.20)
			}
			fg = th.FGHighlight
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
		spinSt := m.NewStyle()
		if bg.IsSet() {
			spinSt = spinSt.BGColor(bg)
		}
		parts = append(parts, m.Spinner(m.SpinnerProps{Style: spinSt}))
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
	busy     bool
	label    string
	onChange func(bool)
}

// uiSwitch renders a crisp flat rectangular toggle control (zero rounded pill caps) aligned to switchLabelIndent.
func uiSwitch(id string, checked, disabled bool, label string, onChange func(bool)) m.Node {
	return uiSwitchBusy(id, checked, disabled, false, label, onChange)
}

// uiSwitchBusy renders a toggle control that stays focusable while an async save is in flight
// so keyboard focus never drops onto an unrelated control during toggle RPCs.
func uiSwitchBusy(id string, checked, disabled, busy bool, label string, onChange func(bool)) m.Node {
	return uiSwitchComp(uiSwitchProps{
		id:       id,
		checked:  checked,
		disabled: disabled,
		busy:     busy,
		label:    label,
		onChange: onChange,
	})
}

var uiSwitchComp = m.Component(func(c *m.Ctx, p uiSwitchProps) m.Node {
	th := m.UseTheme(c)
	hardDisabled := p.disabled && !p.busy
	inactive := p.disabled || p.busy
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: hardDisabled})
	hovered, setHovered := m.UseState(c, false)
	m.UseEffect(c, func() m.Cleanup {
		if hardDisabled {
			setHovered(false)
		}
		return nil
	}, hardDisabled)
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
	if hardDisabled {
		trackFG = th.FGDisabled
		labelFG = m.Mix(th.FGDisabled, th.FGSecondary, 0.55)
		rowSt := m.NewStyle().H(1).MinW(0).Row().Align(m.AlignCenter).GapAll(1).PadXY(0, 0).Clip()
		trackBoxSt := m.NewStyle().W(2).H(1).Fixed().Row().Align(m.AlignCenter)
		trackSt := m.NewStyle().FGColor(trackFG).NoWrapText()
		parts := []m.Node{m.Box(m.Props{Style: trackBoxSt}, m.Text(trackText, trackSt))}
		if p.label != "" {
			lblSt := m.NewStyle().MinW(0).FGColor(labelFG).NoWrapText().Truncate()
			parts = append(parts, m.Text(p.label, lblSt))
		}
		// Omit ID on the non-focusable Box so disabling a focused switch reports RelatedTarget == nil on repair.
		return m.Box(m.Props{Style: rowSt}, parts...)
	}
	if p.busy {
		trackFG = th.Primary
		labelFG = th.FGSecondary
		if focus.Visible {
			hoverBG = m.Mix(th.BG, th.Primary, 0.14)
			labelFG = th.FGHighlightStrong
		}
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
		if !inactive && p.onChange != nil {
			p.onChange(!p.checked)
		}
	}
	rowSt := m.NewStyle().H(1).MinW(0).Row().Align(m.AlignCenter).GapAll(1).PadXY(0, 0).Clip()
	if hoverBG.IsSet() {
		rowSt = rowSt.BGColor(hoverBG)
	}
	if !inactive {
		rowSt.MouseShape = m.MouseShapePointer
	}
	trackBoxSt := m.NewStyle().W(2).H(1).Fixed().Row().Align(m.AlignCenter)
	var trackNode m.Node
	if p.busy {
		spinSt := m.NewStyle().FGColor(trackFG)
		if hoverBG.IsSet() {
			trackBoxSt = trackBoxSt.BGColor(hoverBG)
			spinSt = spinSt.BGColor(hoverBG)
		}
		if focus.Visible {
			spinSt = spinSt.Bold()
		}
		trackNode = m.Box(m.Props{Style: trackBoxSt.Justify(m.JustifyCenter)}, m.Spinner(m.SpinnerProps{Style: spinSt}))
	} else {
		trackSt := m.NewStyle().FGColor(trackFG).NoWrapText()
		if hoverBG.IsSet() {
			trackBoxSt = trackBoxSt.BGColor(hoverBG)
			trackSt = trackSt.BGColor(hoverBG)
		}
		if p.checked || focus.Visible {
			trackSt = trackSt.Bold()
		}
		trackNode = m.Box(m.Props{Style: trackBoxSt}, m.Text(trackText, trackSt))
	}
	parts := []m.Node{trackNode}
	if p.label != "" {
		lblSt := m.NewStyle().MinW(0).FGColor(labelFG).NoWrapText().Truncate()
		if hoverBG.IsSet() {
			lblSt = lblSt.BGColor(hoverBG)
		}
		if focus.Visible {
			lblSt = lblSt.Bold().Underline()
		}
		parts = append(parts, m.Text(p.label, lblSt))
	}
	return m.Surface(m.SurfaceProps{
		ID:         focus.ID,
		Focusable:  true,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered && !inactive,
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
	onEscape func()
	body     []m.Node
}

// modalMaxBodyH returns the exact usable interior body height inside uiModalComp
// so scrollable modals never overflow maxH or push their footers off-screen.
func modalMaxBodyH(winH int, hasSubtitle, hasFooter bool) int {
	maxH := 24
	if winH > 0 {
		if winH >= 32 {
			maxH = max(10, winH-6)
		} else {
			maxH = max(8, winH-4)
		}
	}
	bodyPadY := 1
	if winH > 0 && winH < 22 {
		bodyPadY = 0
	}
	chrome := 2 + 2 + 2*bodyPadY // border (2) + header row + header divider (2) + body vertical padding
	if hasSubtitle {
		chrome++
	}
	if hasFooter {
		chrome += 2 // footer divider + footer row
	}
	return max(1, maxH-chrome)
}

// modalFrameColors returns the opaque scrim-matched border-cell background and hairline border color
// for rounded modals so underlying filled controls never bleed through border cells and corners have
// zero rectangular background overhang.
func modalFrameColors(th m.Theme) (frameBG, borderCol m.Color) {
	frameBG = th.Backdrop.BlendOver(th.BG)
	borderCol = th.BorderHighlight
	if th.Mode == m.ModeLight {
		borderCol = m.Mix(th.FGSecondary, th.FGHighlight, 0.35)
	}
	return frameBG, borderCol
}

// uiModal renders a crisp zero-bleed rounded-border modal overlay with a flat rectangular close button
// and zero half-block morph perimeter or smudged shadow artifacts.
func uiModal(open bool, title, subtitle string, width, winW, winH int, footer m.Node, onClose func(), body ...m.Node) m.Node {
	return uiModalWithEscape(open, title, subtitle, width, winW, winH, footer, onClose, nil, body...)
}

// uiModalWithEscape renders a uiModal with a custom Escape handler (for example, clearing a search
// query before closing) while keeping the close button and backdrop click bound to onClose.
func uiModalWithEscape(open bool, title, subtitle string, width, winW, winH int, footer m.Node, onClose, onEscape func(), body ...m.Node) m.Node {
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
		onEscape: onEscape,
		body:     body,
	})
}

var activeModalCount atomic.Int32
var activeModalStore = m.NewStore(int32(0))
var topModalSeqStore = m.NewStore(int64(0))
var nextModalSeq atomic.Int64
var nextPortalSeq atomic.Int64
var modalSeqMu sync.Mutex
var modalSeqStack []int64
var portalChordHandler atomic.Pointer[func(*m.KeyEvent)]

// allocPortalZ allocates a strictly increasing portal z-index for each newly opened modal.
// It never resets during the session so same-frame handoffs can never invert z-order.
func allocPortalZ() int {
	return 900 + int(nextPortalSeq.Add(1))
}

// pushModalSeq appends seq onto the active modal stack.
func pushModalSeq(seq int64) {
	modalSeqMu.Lock()
	modalSeqStack = append(modalSeqStack, seq)
	modalSeqMu.Unlock()
	topModalSeqStore.Set(seq)
}

// removeModalSeq removes seq from any position in the active modal stack so out-of-order closes
// never orphan Escape handling on underlying modals.
func removeModalSeq(seq int64) {
	modalSeqMu.Lock()
	for i := len(modalSeqStack) - 1; i >= 0; i-- {
		if modalSeqStack[i] == seq {
			modalSeqStack = append(modalSeqStack[:i], modalSeqStack[i+1:]...)
			break
		}
	}
	var top int64
	if len(modalSeqStack) > 0 {
		top = modalSeqStack[len(modalSeqStack)-1]
	}
	modalSeqMu.Unlock()
	topModalSeqStore.Set(top)
}

// topModalSeq returns the sequence number of the currently topmost active modal, or 0 if none.
func topModalSeq() int64 {
	modalSeqMu.Lock()
	var top int64
	if len(modalSeqStack) > 0 {
		top = modalSeqStack[len(modalSeqStack)-1]
	}
	modalSeqMu.Unlock()
	return top
}

// useTopModalSeq reactively subscribes a component to the topmost active modal sequence.
func useTopModalSeq(c *m.Ctx) int64 {
	return m.UseStore(c, topModalSeqStore)
}

// isTopModalSeq reports whether seq is currently the topmost active modal on the stack.
func isTopModalSeq(seq int64) bool {
	if seq == 0 {
		return false
	}
	modalSeqMu.Lock()
	top := len(modalSeqStack) > 0 && modalSeqStack[len(modalSeqStack)-1] == seq
	modalSeqMu.Unlock()
	return top
}

// enterUIModal increments the mounted modal count and notifies reactive subscribers.
func enterUIModal() int32 {
	n := activeModalCount.Add(1)
	activeModalStore.Set(n)
	return n
}

// leaveUIModal decrements the mounted modal count and notifies reactive subscribers.
func leaveUIModal() int32 {
	n := activeModalCount.Add(-1)
	if n <= 0 {
		n = 0
		activeModalCount.Store(0)
	}
	activeModalStore.Set(n)
	return n
}

// useAnyUIModalOpen reactively subscribes a component to whether any modal overlay is mounted.
func useAnyUIModalOpen(c *m.Ctx) bool {
	return m.UseStoreSelect(c, activeModalStore, func(n int32) bool { return n > 0 })
}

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
	seqRef := m.UseRef(c, int64(0))
	// Allocate a strictly increasing portal z-index on open so same-frame handoffs
	// and stacked prompts always layer in exact open order.
	portalZ := m.UseMemo(c, func() int {
		if !p.open {
			return 900
		}
		return allocPortalZ()
	}, p.open)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !p.open {
			return nil
		}
		enterUIModal()
		mySeq := nextModalSeq.Add(1)
		pushModalSeq(mySeq)
		seqRef.Current = mySeq
		return func() {
			leaveUIModal()
			removeModalSeq(mySeq)
			seqRef.Current = 0
		}
	}, p.open)
	isTopModal := func() bool {
		return isTopModalSeq(seqRef.Current)
	}
	escHandler := p.onEscape
	if escHandler == nil {
		escHandler = p.onClose
	}
	m.UseKey(c, func(ev *m.KeyEvent) {
		if p.open && isTopModal() && ev.Key == m.KeyEscape && ev.Mod == m.ModNone && escHandler != nil {
			ev.StopPropagation()
			ev.PreventDefault()
			escHandler()
		}
	})
	if !p.open {
		return nil
	}
	w := clampDialogW(p.width, p.winW)
	maxH := 24
	if p.winH > 0 {
		if p.winH >= 32 {
			maxH = max(10, p.winH-6)
		} else {
			maxH = max(8, p.winH-4)
		}
	}
	modalPadX := 3
	if p.winW > 0 && p.winW < 100 {
		modalPadX = 2
	}
	bodyPadY := 1
	if p.winH > 0 && p.winH < 22 {
		bodyPadY = 0
	}
	bg := th.BG
	title := oneLine(p.title, 0)
	subtitle := oneLine(p.subtitle, 0)
	var headerLeft m.Node = m.Text(title, m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(bg).Bold().NoWrapText().Truncate().Grow(1).MinW(0))
	if subtitle != "" {
		headerLeft = m.VStack(
			m.Text(title, m.NewStyle().FGColor(th.FGHighlightStrong).BGColor(bg).Bold().NoWrapText().Truncate()),
			m.Text(subtitle, m.NewStyle().FGColor(th.FGSecondary).BGColor(bg).NoWrapText().Truncate()),
		).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).BGColor(bg))
	}
	headerParts := []m.Node{headerLeft}
	if p.onClose != nil {
		// Keep the top-right close glyph pointer-only because Escape already closes every modal,
		// preventing FocusTrap from landing initial focus on the corner icon in confirmation dialogs.
		closeSt := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).BGColor(bg)
		closeSt.MouseShape = m.MouseShapePointer
		headerParts = append(headerParts, m.Box(m.Props{
			ID:    "modal-close-" + title,
			Style: closeSt,
			OnClick: func(ev *m.MouseEvent) {
				ev.StopPropagation()
				p.onClose()
			},
		}, m.Text("×", m.NewStyle().FGColor(th.FGSecondary).BGColor(bg).NoWrapText())))
	}
	headerRow := m.HStack(headerParts...).Gap(2).Style(
		m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
			BGColor(bg).PadXY(modalPadX, 0).Fixed(),
	)
	headerBlock := m.VStack(headerRow, m.Divider()).Gap(0).Style(m.NewStyle().WPct(100).BGColor(bg).Fixed())
	innerParts := []m.Node{headerBlock}
	if len(p.body) > 0 {
		innerParts = append(innerParts, m.VStack(p.body...).Gap(1).Style(
			m.NewStyle().WPct(100).Grow(1).MinH(0).BGColor(bg).PadTRBL(bodyPadY, modalPadX, bodyPadY, modalPadX).Clip(),
		))
	}
	if p.footer != nil {
		footerPadded := m.Box(m.Props{
			Style: m.NewStyle().WPct(100).BGColor(bg).PadXY(modalPadX, 0),
		}, p.footer)
		innerParts = append(innerParts, m.VStack(m.Divider(), footerPadded).Gap(0).Style(m.NewStyle().WPct(100).BGColor(bg).Fixed()))
	}
	// Paint the opaque scrim-matched backdrop color on the rounded modal border frame so underlying
	// filled buttons never bleed through translucent border cells and rounded corners show zero overhang.
	frameBG, frameBorder := modalFrameColors(th)
	card := m.Box(m.Props{
		FocusTrap: true,
		Style: m.NewStyle().W(w).MaxH(maxH).Fixed().Col().BGColor(frameBG).
			WithBorder(m.BorderRounded).WithBorderColor(frameBorder),
		OnFocusCapture: func(*m.FocusEvent) { topBarFocused.Store(false) },
		OnClick:        func(ev *m.MouseEvent) { ev.StopPropagation() },
		OnKeyDownCapture: func(ev *m.KeyEvent) {
			if h := portalChordHandler.Load(); h != nil && *h != nil {
				(*h)(ev)
			}
		},
		OnKeyDown: func(ev *m.KeyEvent) {
			if p.open && isTopModal() && ev.Key == m.KeyEscape && ev.Mod == m.ModNone && escHandler != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				escHandler()
			}
		},
	}, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col().GapAll(0).BGColor(bg),
	}, innerParts...))

	return m.Portal(portalZ, modalLayerCtx.Provider(true, m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).
			BGColor(th.Backdrop).
			Justify(m.JustifyCenter).Align(m.AlignCenter),
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			if p.onClose != nil {
				p.onClose()
			}
		},
	}, card)))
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

type framedTextRelCaret struct {
	known bool
	valid bool
	x     int
	y     int
}

var framedTextAreaComp = m.Component(func(c *m.Ctx, props framedTextAreaProps) m.Node {
	th := m.UseTheme(c)
	inModal := m.UseContext(c, modalLayerCtx)
	uiModalOpen := useAnyUIModalOpen(c)
	clipRef, clipRect := m.UseMeasure(c)
	clipRectRef := m.UseRef(c, m.Rect{})
	clipRectRef.Current = clipRect
	localHandleRef := m.UseRef(c, (*m.TextAreaHandle)(nil))
	caret, setCaret := m.UseState(c, m.TextCaret{})
	caretRel, setCaretRel := m.UseState(c, framedTextRelCaret{})

	p := props.ta
	if p.HandleRef == nil {
		p.HandleRef = localHandleRef
	}
	handleRef := p.HandleRef
	activeFocus := props.focused && !p.Disabled && (inModal || !uiModalOpen)
	borderCol := th.Border
	if activeFocus {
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
		cr := clipRectRef.Current
		if !cr.Empty() {
			if tc.ScreenRect.Empty() {
				setCaretRel(framedTextRelCaret{known: true, valid: false})
			} else {
				rx := tc.ScreenRect.X - cr.X
				ry := tc.ScreenRect.Y - cr.Y
				if rx >= 0 && rx < cr.W && ry >= 0 && ry < cr.H {
					setCaretRel(framedTextRelCaret{known: true, valid: true, x: rx, y: ry})
				} else {
					setCaretRel(framedTextRelCaret{known: true, valid: false})
				}
			}
		}
		if origCaretCb != nil {
			origCaretCb(tc)
		}
	}
	valStr := ""
	if p.Value != nil {
		valStr = *p.Value
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if clipRect.Empty() || handleRef.Current == nil || handleRef.Current.Caret == nil {
			return nil
		}
		tc := handleRef.Current.Caret()
		next := framedTextRelCaret{known: true, valid: false}
		if !tc.ScreenRect.Empty() {
			rx := tc.ScreenRect.X - clipRect.X
			ry := tc.ScreenRect.Y - clipRect.Y
			if rx >= 0 && rx < clipRect.W && ry >= 0 && ry < clipRect.H {
				next = framedTextRelCaret{known: true, valid: true, x: rx, y: ry}
			}
		}
		if caretRel != next {
			setCaretRel(next)
		}
		return nil
	}, clipRect.X, clipRect.Y, clipRect.W, clipRect.H, props.rows, activeFocus, valStr)

	// Set Primary = th.BG inside TextArea so Primary.Alpha(.08) blends invisibly to exact th.BG
	// on dark and light themes; restore high-contrast cursor via the sibling overlay below.
	taTheme := th
	taTheme.Primary = th.BG

	var overlayCursor m.Cursor
	if activeFocus && !p.ReadOnly && !clipRect.Empty() {
		showCaret := false
		cx := 1
		cy := 0
		if caretRel.valid {
			showCaret = true
			cx = max(0, min(clipRect.W-1, caretRel.x))
			cy = max(0, min(clipRect.H-1, caretRel.y))
		} else if !caretRel.known {
			showCaret = true
			if !caret.ScreenRect.Empty() {
				cx = max(0, min(clipRect.W-1, caret.ScreenRect.X-clipRect.X))
				cy = max(0, min(clipRect.H-1, caret.ScreenRect.Y-clipRect.Y))
			}
		}
		if showCaret {
			overlayCursor = m.Cursor{
				Active: true,
				X:      cx,
				Y:      cy,
				Shape:  m.CursorBar,
				Blink:  true,
				Color:  th.Primary,
			}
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
// dimmed unfocused selection on multi-pane screens, keeping 1 cell between the left rail and text
// while aligning row text dead-flush with l.PaneX headers.
func listRowFocus(l Layout, th m.Theme, selected, focused bool, rightPad int, content m.Node) m.Node {
	return listRowFocusPad(l, th, selected, focused, max(0, l.PaneX-2), rightPad, content)
}

// unfocusedSelBG returns a clearly legible neutral selection fill for selected rows in unfocused master panes.
func unfocusedSelBG(th m.Theme) m.Color {
	return m.Mix(th.BGSecondary, th.BorderHighlight, 0.28)
}

// matchHighlightFG returns WCAG AA compliant accent ink for matched search substrings,
// darkening Primary slightly on light-mode selection fills so contrast exceeds 5.5:1 across all palettes.
func matchHighlightFG(th m.Theme, selected bool) m.Color {
	if selected && th.Mode == m.ModeLight {
		return m.Mix(th.Primary, th.FGHighlightStrong, 0.28)
	}
	return th.Primary
}

// selectedAccentFG darkens accent and semantic inks on light-mode selection fills (FGHighlightBG
// and unfocusedSelBG) so status dots, badges, and row actions keep > 5.5:1 WCAG AA contrast.
func selectedAccentFG(th m.Theme, col m.Color, selected bool) m.Color {
	if selected && th.Mode == m.ModeLight {
		return m.Mix(col, th.FGHighlightStrong, 0.35)
	}
	return col
}

// listRowFocusPad renders a 1-row selectable item with explicit left and right clearance outside the highlight
// and a 1-cell breathing gap between the left selection rail and content.
func listRowFocusPad(l Layout, th m.Theme, selected, focused bool, leftPad, rightPad int, content m.Node) m.Node {
	_ = l
	innerStyle := m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 1, 0, 0)
	var rail m.Node
	if selected && focused {
		innerStyle = innerStyle.BGColor(th.FGHighlightBG).FGColor(th.FGHighlightStrong).Bold()
		rail = m.Text("▎ ", m.NewStyle().W(2).Fixed().FGColor(th.Primary).BGColor(th.FGHighlightBG))
	} else if selected {
		bg := unfocusedSelBG(th)
		innerStyle = innerStyle.BGColor(bg).FGColor(th.FGHighlight)
		rail = m.Text("▎ ", m.NewStyle().W(2).Fixed().FGColor(th.FGSecondary).BGColor(bg))
	} else {
		rail = m.Box(m.Props{Style: m.NewStyle().W(2).Fixed()})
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
	txtSt := m.NewStyle().NoWrapText()
	if focus.Visible {
		// Use transparent background with bold underlined accent ink so zero-pad inline text
		// buttons (Refresh, Rescan, Copy, Pin, Rename, Fork) never collapse into rectangular bricks.
		// Preserve custom color only for semantic status roles; upgrade all neutral inks to Primary.
		tint := th.Primary
		if p.fg.IsSet() && (colorsClose(p.fg, th.Error) || colorsClose(p.fg, th.Warning) || colorsClose(p.fg, th.Success)) {
			tint = p.fg
		}
		fg = tint
		txtSt = txtSt.Bold().Underline()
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
	warn     bool
	selected bool
	focused  bool
	disabled bool
	busy     bool
	noFocus  bool
	onChange func(bool)
}

var toggleChipComp = m.Component(func(c *m.Ctx, p toggleChipProps) m.Node {
	th := m.UseTheme(c)
	// Keep busy chips focusable so async toggles (such as MCP SetTools) do not eject keyboard focus.
	hardDisabled := p.disabled && !p.busy
	inactive := p.disabled || p.busy
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: hardDisabled || p.noFocus})
	hovered, setHovered := m.UseState(c, false)
	m.UseEffect(c, func() m.Cleanup {
		if hardDisabled {
			setHovered(false)
		}
		return nil
	}, hardDisabled)
	st := m.NewStyle().W(3).H(1).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyCenter).PadXY(0, 0)
	if !inactive {
		st.MouseShape = m.MouseShapePointer
	}
	glyph := "◦"
	fg := th.FGSecondary
	bold := false
	if p.checked {
		glyph = "●"
		if p.warn {
			fg = th.Warning
		} else {
			fg = th.Primary
		}
		bold = true
	}
	var chipBG m.Color
	if hardDisabled {
		if p.checked {
			// Locked-on items (such as Essential skills) stay visibly active instead of looking off.
			base := th.Primary
			if p.warn {
				base = th.Warning
			}
			fg = m.Mix(base, th.FGSecondary, 0.45)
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
			if p.checked {
				fg = selectedAccentFG(th, fg, true)
			} else {
				fg = th.FGSecondaryHover
			}
		}
	} else {
		if p.selected {
			if p.focused {
				chipBG = th.FGHighlightBG
				if p.checked && p.warn {
					fg = selectedAccentFG(th, th.Warning, true)
				} else if p.checked {
					fg = th.FGHighlightStrong
				} else {
					fg = th.FGHighlight
				}
			} else {
				chipBG = unfocusedSelBG(th)
				if p.checked && p.warn {
					fg = selectedAccentFG(th, th.Warning, true)
				} else if p.checked {
					fg = m.Mix(th.Primary, th.FGHighlightStrong, 0.35)
				} else {
					fg = th.FGSecondaryHover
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
		} else if p.busy {
			fg = th.FGSecondary
			bold = false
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
		if !inactive && p.onChange != nil {
			p.onChange(!p.checked)
		}
	}
	surfID := focus.ID
	if hardDisabled || p.noFocus {
		surfID = ""
	}
	return m.Surface(m.SurfaceProps{
		ID:         surfID,
		Focusable:  !hardDisabled && !p.noFocus,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered && !inactive,
		Focused:    false,
		Style:      st.FGColor(fg),
		OnClick: func(ev *m.MouseEvent) {
			if hardDisabled {
				return
			}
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

// toggleChipBusy renders a focusable glyph toggle that stays focusable while an async toggle RPC is in flight.
func toggleChipBusy(id string, checked, selected, focused, disabled, busy bool, onChange func(bool)) m.Node {
	return toggleChipComp(toggleChipProps{
		id:       id,
		checked:  checked,
		selected: selected,
		focused:  focused,
		disabled: disabled,
		busy:     busy,
		onChange: onChange,
	})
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
	return toggleChipRowWarn(id, checked, false, selected, focused, disabled, onChange)
}

// toggleChipRowWarn renders a non-focusable glyph toggle using th.Warning ink when checked and blocked.
func toggleChipRowWarn(id string, checked, warn, selected, focused, disabled bool, onChange func(bool)) m.Node {
	return toggleChipComp(toggleChipProps{
		id:       id,
		checked:  checked,
		warn:     warn,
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

// modalLayerCtx marks subtrees rendered inside an active foreground modal portal so
// modal-internal active tabs keep their primary underline while background tabs dim cleanly.
var modalLayerCtx = m.NewContext(false)

var flushTabBtnComp = m.Component(func(c *m.Ctx, p flushTabBtnProps) m.Node {
	th := m.UseTheme(c)
	inModal := m.UseContext(c, modalLayerCtx)
	modalOpen := useAnyUIModalOpen(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id, Disabled: p.disabled})
	hovered, setHovered := m.UseState(c, false)
	m.UseEffect(c, func() m.Cleanup {
		if p.disabled {
			setHovered(false)
		}
		return nil
	}, p.disabled)
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(0, 0)
	if !p.disabled {
		st.MouseShape = m.MouseShapePointer
	}
	labelSt := m.NewStyle().NoWrapText()
	fg := th.FGSecondary
	var tabBG m.Color
	switch {
	case p.active:
		fg = th.FGHighlightStrong
		labelSt = labelSt.Bold().Underline()
		if inModal || !modalOpen {
			labelSt = labelSt.WithUnderlineColor(th.Primary)
		}
		if focus.Visible {
			fg = th.Primary
			if colorsClose(th.Primary, th.FGHighlightStrong) {
				if th.Mode == m.ModeLight {
					tabBG = th.BGInset
				} else {
					tabBG = th.BGSecondaryHover
				}
			}
		}
	case p.disabled:
		fg = th.FGDisabled
	case focus.Visible:
		// Signal keyboard focus on inactive zero-pad tabs with bold Primary ink (no cramped brick
		// and no active underline) matching flushTextBtnComp, with monochrome surface fallback.
		fg = th.Primary
		labelSt = labelSt.Bold()
		if colorsClose(th.Primary, th.FGHighlightStrong) {
			if th.Mode == m.ModeLight {
				tabBG = th.BGInset
			} else {
				tabBG = th.BGSecondaryHover
			}
		}
	case hovered:
		fg = th.FGHighlight
	}
	st = st.FGColor(fg)
	labelSt = labelSt.FGColor(fg)
	if tabBG.IsSet() {
		st = st.BGColor(tabBG)
		labelSt = labelSt.BGColor(tabBG)
	}
	trigger := func() {
		if !p.disabled && p.onClick != nil {
			p.onClick()
		}
	}
	surfID := focus.ID
	if p.disabled {
		surfID = ""
	}
	return m.Surface(m.SurfaceProps{
		ID:         surfID,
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
