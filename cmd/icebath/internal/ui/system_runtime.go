package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	installv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1/installv1connect"
	packagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
)

type pendingPkgAction struct {
	verb    string
	label   string
	role    m.ColorRole
	name    string
	title   string
	confirm string
}

type pendingBackupRestore struct {
	kind      string // "snapshot" or "archive"
	target    string // snapshot ID or archive path
	label     string
	openerID  string
	trust     bool
	others    bool
	untrusted bool
	key       string
	windows   int32
}

type pkgActionChipProps struct {
	label   string
	role    m.ColorRole
	rowSel  bool
	rowFoc  bool
	busy    bool
	compact bool
	onClick func()
}

// pkgActionChipComp renders a non-focusable hoverable action chip inside managed program rows
// so pressing Tab exits VirtualList cleanly while mouse hover and clicks stay responsive.
var pkgActionChipComp = m.Component(func(c *m.Ctx, p pkgActionChipProps) m.Node {
	th := m.UseTheme(c)
	hovered, setHovered := m.UseState(c, false)
	var rowBG m.Color
	if p.rowSel {
		if p.rowFoc {
			rowBG = th.FGHighlightBG
		} else {
			rowBG = unfocusedSelBG(th)
		}
	}

	var bg m.Color
	fg := th.FGSecondary
	bold := false
	padX := 0
	switch p.role {
	case m.RolePrimary:
		padX = 2
		if p.compact {
			padX = 1
		}
		bg = m.Mix(th.BG, th.Primary, 0.14)
		fg = th.Primary
		if th.Mode == m.ModeLight {
			fg = m.Mix(th.FGHighlightStrong, th.Primary, 0.72)
		}
		if p.rowSel && p.rowFoc {
			bg = th.Primary
			fg = th.BG
			bold = true
		} else if p.rowSel && rowBG.IsSet() {
			if th.Mode == m.ModeLight {
				bg = m.Mix(rowBG, th.Primary, 0.22)
				fg = selectedAccentFG(th, th.Primary, true)
			} else {
				bg = m.Mix(rowBG, th.Primary, 0.28)
				fg = th.FGHighlightStrong
			}
		}
	case m.RoleWarning:
		padX = 2
		if p.compact {
			padX = 1
		}
		bg = m.Mix(th.BG, th.Warning, 0.14)
		fg = th.Warning
		if th.Mode == m.ModeLight {
			fg = m.Mix(th.FGHighlightStrong, th.Warning, 0.72)
		}
		if p.rowSel && p.rowFoc {
			bg = th.Warning
			fg = th.BG
			bold = true
		} else if p.rowSel && rowBG.IsSet() {
			if th.Mode == m.ModeLight {
				bg = m.Mix(rowBG, th.Warning, 0.22)
				fg = selectedAccentFG(th, th.Warning, true)
			} else {
				bg = m.Mix(rowBG, th.Warning, 0.28)
				fg = th.FGHighlightStrong
			}
		}
	case m.RoleDanger:
		bg = rowBG
		fg = m.Mix(th.FGSecondary, th.Error, 0.85)
		if th.Mode == m.ModeLight {
			fg = m.Mix(th.FGHighlightStrong, th.Error, 0.72)
		}
		if p.rowSel {
			fg = selectedAccentFG(th, th.Error, true)
		}
	default:
		bg = rowBG
		fg = th.FGSecondary
		if p.rowSel && p.rowFoc {
			fg = th.FGHighlight
		} else if p.rowSel {
			fg = th.FGSecondaryHover
		}
	}

	if p.busy {
		if p.role == m.RolePrimary || p.role == m.RoleWarning {
			bg = m.Mix(th.BG, th.BGSecondary, 0.40)
		} else {
			bg = rowBG
		}
		fg = th.FGDisabled
		bold = false
	} else if hovered {
		switch p.role {
		case m.RolePrimary:
			if p.rowSel && p.rowFoc {
				bg = m.Mix(th.Primary, th.FGHighlightStrong, 0.22)
				fg = th.BG
				bold = true
			} else {
				bg = m.Mix(th.BGSecondary, th.Primary, 0.28)
				fg = th.FGHighlightStrong
			}
		case m.RoleWarning:
			if p.rowSel && p.rowFoc {
				bg = m.Mix(th.Warning, th.FGHighlightStrong, 0.22)
				fg = th.BG
				bold = true
			} else {
				bg = m.Mix(th.BGSecondary, th.Warning, 0.28)
				fg = th.FGHighlightStrong
			}
		case m.RoleDanger:
			bg = m.Mix(th.BGSecondary, th.Error, 0.24)
			fg = th.FGHighlightStrong
		default:
			if rowBG.IsSet() {
				bg = m.Mix(rowBG, th.Primary, 0.18)
			} else {
				bg = m.Mix(th.BG, th.BGSecondary, 0.90)
			}
			fg = th.FGHighlightStrong
		}
	}

	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(padX, 0)
	txtSt := m.NewStyle().FGColor(fg).NoWrapText()
	if bold {
		txtSt = txtSt.Bold()
	}
	if bg.IsSet() {
		st = st.BGColor(bg)
		txtSt = txtSt.BGColor(bg)
	}
	if !p.busy {
		st = st.CursorShape(m.MouseShapePointer)
	}
	return m.Box(m.Props{
		Style:        st,
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			if !p.busy && p.onClick != nil {
				p.onClick()
			}
		},
	}, m.Text(p.label, txtSt))
})

func pkgActionChip(label string, role m.ColorRole, rowSel, rowFoc, busy, compact bool, onClick func()) m.Node {
	return pkgActionChipComp(pkgActionChipProps{
		label:   label,
		role:    role,
		rowSel:  rowSel,
		rowFoc:  rowFoc,
		busy:    busy,
		compact: compact,
		onClick: onClick,
	})
}

// Tools (ToolService: List, Turn)
var sysToolsOnlyComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysToolsState struct {
		gen            uint64
		seq            uint64
		tools          []*toolsv1.Tool
		toolGroups     []*toolsv1.Group
		loadErr        string
		loading        bool
		loaded         bool
		rollbackResync bool
		toggleBusy     map[string]uint64
		pendingFocusID string
	}

	toolsState, updateToolsState := m.UseUpdater(c, sysToolsState{})
	tools := toolsState.tools
	toolGroups := toolsState.toolGroups
	filter, setFilter := m.UseState(c, "")
	selectedIdx, setSelectedIdx := m.UseState(c, 0)
	loading := toolsState.loading
	toolsLoaded := toolsState.loaded
	loadErr := toolsState.loadErr
	toggleBusy := toolsState.toggleBusy
	toolsFilterFocused, setToolsFilterFocused := m.UseState(c, false)
	toolsListFocused, setToolsListFocused := m.UseState(c, false)
	pendingFocusID := toolsState.pendingFocusID
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocusID
	setPendingFocusID := func(id string) {
		updateToolsState(func(prev sysToolsState) sysToolsState {
			prev.pendingFocusID = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	toolBusyRef := m.UseRef(c, &inFlightSet{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	groupLinkFocusedRef := m.UseRef(c, &atomic.Bool{})
	toolsFilterFocusedRef := m.UseRef(c, false)
	toolsListFocusedRef := m.UseRef(c, false)
	hasFilteredRef := m.UseRef(c, false)
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLayoutProfileRef := m.UseRef(c, p.profile)
	prevLayoutProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLayoutLinkRevRef := m.UseRef(c, p.linkRev)
	type toolsLinkFocusSnap struct {
		wasFocused   bool
		wasGroupLink bool
	}
	linkFocusSnapRef := m.UseRef(c, toolsLinkFocusSnap{})

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() {
			return
		}
		if !toolsFilterFocusedRef.Current && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			focusPromRef.Current.cancel()
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("tools-filter")
			}
		}
	})

	reloadTools := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateToolsState(func(prev sysToolsState) sysToolsState {
					if prev.gen != gen || prev.seq > seq {
						return prev
					}
					if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateToolsState(func(prev sysToolsState) sysToolsState {
						if prev.gen != gen || prev.seq > seq {
							return prev
						}
						if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			updateToolsState(func(prev sysToolsState) sysToolsState {
				if prev.gen != gen || prev.seq > seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.seq = seq
						prev.rollbackResync = true
					}
					return prev
				}
				prev.seq = seq
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Tools", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updateToolsState(func(prev sysToolsState) sysToolsState {
			if prev.gen != gen || prev.seq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.seq = seq
					prev.rollbackResync = true
				}
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.rollbackResync = false
			prev.loadErr = ""
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if committed || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
					return
				}
				updateToolsState(func(prev sysToolsState) sysToolsState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				})
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := toolsv1connect.NewToolServiceClient(cli.Conn()).List(ctx, &toolsv1.ListRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := scrubSlashError(err)
				committed = true
				updateToolsState(func(prev sysToolsState) sysToolsState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.loadErr = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
				return
			}
			var nextTools []*toolsv1.Tool
			var nextGroups []*toolsv1.Group
			hasResp := r != nil
			if hasResp {
				nextTools = r.GetTools()
				nextGroups = r.GetGroups()
			}
			committed = true
			updateToolsState(func(prev sysToolsState) sysToolsState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.loadErr = ""
				if hasResp {
					prev.tools = nextTools
					prev.toolGroups = nextGroups
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if prevLayoutProfileRef.Current != p.profile || prevLayoutProfileSwitchSeqRef.Current != profileSwitchSeq || prevLayoutLinkRevRef.Current != p.linkRev {
			prevLayoutProfileRef.Current = p.profile
			prevLayoutProfileSwitchSeqRef.Current = profileSwitchSeq
			prevLayoutLinkRevRef.Current = p.linkRev
			snap := linkFocusSnapRef.Current
			snap.wasFocused = snap.wasFocused || paneFocusedRef.Current.Load()
			snap.wasGroupLink = snap.wasGroupLink || groupLinkFocusedRef.Current.Load()
			linkFocusSnapRef.Current = snap
		}
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		snap := linkFocusSnapRef.Current
		linkFocusSnapRef.Current = toolsLinkFocusSnap{}
		wasFocused := paneFocusedRef.Current.Load() || snap.wasFocused
		wasGroupLink := groupLinkFocusedRef.Current.Load() || snap.wasGroupLink
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		toolBusyRef.Current.reset()
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			toolsFilterFocusedRef.Current = false
			setToolsFilterFocused(false)
			toolsListFocusedRef.Current = false
			setToolsListFocused(false)
			groupLinkFocusedRef.Current.Store(false)
			setFilter("")
			setSelectedIdx(0)
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "tools-refresh"
				} else {
					nextPendingFocus = "__tools_primary__"
				}
			}
		} else if linkChanged && isOfflineNow && wasGroupLink {
			groupLinkFocusedRef.Current.Store(false)
			if hasFilteredRef.Current {
				nextPendingFocus = "tools-list"
			} else {
				nextPendingFocus = "tools-refresh"
			}
		}
		updateToolsState(func(prev sysToolsState) sysToolsState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.loadErr = ""
			next.rollbackResync = false
			next.toggleBusy = nil
			next.pendingFocusID = nextPendingFocus
			if profileChanged {
				next.loading = false
				next.loaded = false
				next.tools = nil
				next.toolGroups = nil
			}
			return next
		})
		reloadTools(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !toolsState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !toolsState.loaded || toolsState.rollbackResync || (rollbackChanged && toolsState.loading) {
			if toolsState.rollbackResync {
				gen := genRef.Current.Load()
				updateToolsState(func(prev sysToolsState) sysToolsState {
					if prev.gen != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			reloadTools(false)
		}
		return nil
	}, rollbackSeq, toolsState.rollbackResync)

	toggleTool := func(name string, on bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(name, "Tools"), "Not connected to server.")
			return
		}
		if name == "" {
			return
		}
		tok, ok := toolBusyRef.Current.tryEnter(name)
		if !ok {
			return
		}
		gen := genRef.Current.Load()
		updateToolsState(func(prev sysToolsState) sysToolsState {
			if prev.gen != gen {
				return prev
			}
			nextBusy := maps.Clone(prev.toggleBusy)
			if nextBusy == nil {
				nextBusy = make(map[string]uint64, 1)
			}
			nextBusy[name] = tok
			prev.toggleBusy = nextBusy
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var lseq uint64
			defer func() {
				toolBusyRef.Current.leave(name, tok)
				if !committed && genRef.Current.Load() == gen {
					listMatch := lseq != 0 && seqRef.Current.Load() == lseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					updateToolsState(func(prev sysToolsState) sysToolsState {
						if prev.gen != gen {
							return prev
						}
						changed := false
						if prev.toggleBusy[name] == tok {
							nextBusy := maps.Clone(prev.toggleBusy)
							delete(nextBusy, name)
							prev.toggleBusy = nextBusy
							changed = true
						}
						if listMatch && prev.seq <= lseq {
							prev.loading = false
							changed = true
						}
						if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							changed = true
						}
						if !changed {
							return prev
						}
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			svc := toolsv1connect.NewToolServiceClient(cli.Conn())
			resp, err := svc.Turn(ctx, &toolsv1.TurnRequest{
				Words: []string{name},
				On:    on,
			})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if err == nil && !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if err != nil {
				p.app.Notify("error", name, scrubSlashError(err))
				return
			}
			if resp != nil {
				if said := scrubSlashText(resp.GetSaid()); said != "" {
					p.app.Notify("info", name, said)
				}
			}
			lseq = seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer lcancel()
			r, lerr := svc.List(lctx, &toolsv1.ListRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != lseq {
				return
			}
			if lerr != nil {
				errMsg := scrubSlashError(lerr)
				committed = true
				updateToolsState(func(prev sysToolsState) sysToolsState {
					if prev.gen != gen {
						return prev
					}
					if prev.toggleBusy[name] == tok {
						nextBusy := maps.Clone(prev.toggleBusy)
						delete(nextBusy, name)
						prev.toggleBusy = nextBusy
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.seq <= lseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if prev.seq <= lseq {
						prev.seq = lseq
						prev.loadErr = errMsg
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
				return
			}
			var nextTools []*toolsv1.Tool
			var nextGroups []*toolsv1.Group
			hasResp := r != nil
			if hasResp {
				nextTools = r.GetTools()
				nextGroups = r.GetGroups()
			}
			committed = true
			updateToolsState(func(prev sysToolsState) sysToolsState {
				if prev.gen != gen {
					return prev
				}
				if prev.toggleBusy[name] == tok {
					nextBusy := maps.Clone(prev.toggleBusy)
					delete(nextBusy, name)
					prev.toggleBusy = nextBusy
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if prev.seq <= lseq {
						prev.loading = false
					}
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				if prev.seq <= lseq {
					prev.seq = lseq
					prev.loadErr = ""
					if hasResp {
						prev.tools = nextTools
						prev.toolGroups = nextGroups
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
				}
				return prev
			})
		}()
	}

	groupByTitle := make(map[string]*toolsv1.Group, len(toolGroups))
	for _, g := range toolGroups {
		if t := strings.ToLower(strings.TrimSpace(g.GetTitle())); t != "" {
			groupByTitle[t] = g
		}
	}
	toolGroupFor := func(t *toolsv1.Tool) *toolsv1.Group {
		if t == nil {
			return nil
		}
		return groupByTitle[strings.ToLower(strings.TrimSpace(t.GetGroup()))]
	}
	isExternalTool := func(t *toolsv1.Tool) bool {
		g := toolGroupFor(t)
		return g != nil && g.GetManagement() == toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL
	}
	toolSummary := func(t *toolsv1.Tool) string {
		if t == nil {
			return ""
		}
		return oneLineSummary(cmp.Or(t.GetAbout(), t.GetDescription()))
	}
	scrubbedToolSummary := func(t *toolsv1.Tool) string {
		raw := toolSummary(t)
		if raw == "" || !strings.Contains(raw, "/") {
			return raw
		}
		s, _ := extractSettingsSlashHint(raw)
		return rewriteSlashFindingText(s, nil)
	}

	onFilter := func(v string) {
		focusPromRef.Current.cancel()
		setFilter(v)
		setSelectedIdx(0)
	}

	q := strings.ToLower(strings.TrimSpace(filter))
	var filtered []*toolsv1.Tool
	for _, t := range tools {
		if q != "" && !strings.Contains(strings.ToLower(t.GetName()+" "+t.GetGroup()+" "+t.GetAbout()+" "+t.GetDescription()), q) {
			continue
		}
		filtered = append(filtered, t)
	}
	slices.SortFunc(filtered, func(a, b *toolsv1.Tool) int {
		if d := strings.Compare(strings.ToLower(a.GetGroup()), strings.ToLower(b.GetGroup())); d != 0 {
			return d
		}
		if d := strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName())); d != 0 {
			return d
		}
		return strings.Compare(a.GetName(), b.GetName())
	})

	hasFilteredRef.Current = len(filtered) > 0
	toolsInitialPending := !offline && !toolsLoaded && len(tools) == 0 && loadErr == ""
	toolsPending := loading || toolsInitialPending
	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if toolsInitialPending {
				prom.pending = true
				prom.autoFallbackID = "tools-filter"
				appHandle.SetFocus("tools-filter")
				return nil
			}
			prom.cancel()
			if len(filtered) > 0 {
				appHandle.SetFocus("tools-list")
			} else if offline {
				appHandle.SetFocus("tools-refresh")
			} else {
				appHandle.SetFocus("tools-filter")
			}
			return nil
		}
		if prom.pending && !toolsInitialPending {
			prom.cancel()
			if len(filtered) > 0 {
				appHandle.SetFocus("tools-list")
			} else if offline {
				appHandle.SetFocus("tools-refresh")
			} else {
				appHandle.SetFocus("tools-filter")
			}
		}
		return nil
	}, p.focusSeq, offline, toolsInitialPending, toolsLoaded, len(filtered), uiModalOpen)

	toolsModalOpen := uiModalOpen || anyUIModalOpen()
	toolsModalClosing, toolsPostModalTick := useSysModalCloseDelay(c, toolsModalOpen)
	prevToolsOfflineRef := m.UseRef(c, offline)
	m.UseLayoutEffect(c, func() m.Cleanup {
		wentOffline := !prevToolsOfflineRef.Current && offline
		prevToolsOfflineRef.Current = offline
		if !wentOffline || toolsModalOpen || toolsModalClosing || appHandle.SetFocus == nil {
			return nil
		}
		if groupLinkFocusedRef.Current.Load() || linkFocusSnapRef.Current.wasGroupLink {
			groupLinkFocusedRef.Current.Store(false)
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if hasFilteredRef.Current {
				appHandle.SetFocus("tools-list")
			} else {
				appHandle.SetFocus("tools-refresh")
			}
		}
		return nil
	}, offline, uiModalOpen, toolsModalClosing, len(filtered) > 0)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || toolsModalOpen || toolsModalClosing || pendingFocusID == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocusID
		if offline {
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if target == "tools-refresh" || target == "tools-list" || paneFocusedRef.Current.Load() {
				if target == "__tools_primary__" || (target == "tools-list" && !hasFilteredRef.Current) {
					target = "tools-refresh"
				}
				if appHandle.Blur != nil {
					appHandle.Blur()
				}
				appHandle.SetFocus(target)
			}
			return nil
		}
		if loading || toolsInitialPending {
			return nil
		}
		if target == "__tools_primary__" {
			if len(filtered) > 0 {
				target = "tools-list"
			} else {
				target = "tools-filter"
			}
		} else if target == "tools-list" && len(filtered) == 0 {
			target = "tools-filter"
		}
		clickGuard.clearOrigin()
		setPendingFocusID("")
		if appHandle.Blur != nil {
			appHandle.Blur()
		}
		appHandle.SetFocus(target)
		return nil
	}, pendingFocusID, offline, loading, toolsInitialPending, toolsLoaded, len(filtered), uiModalOpen, scopePendingReset, toolsModalClosing, toolsPostModalTick)

	selIdx := selectedIdx
	if len(filtered) == 0 {
		selIdx = 0
	} else if selIdx >= len(filtered) {
		selIdx = len(filtered) - 1
	} else if selIdx < 0 {
		selIdx = 0
	}

	m.UseEffect(c, func() m.Cleanup {
		if len(filtered) == 0 && (toolsListFocused || toolsListFocusedRef.Current) {
			toolsListFocusedRef.Current = false
			setToolsListFocused(false)
		}
		return nil
	}, len(filtered) == 0, toolsListFocused)

	subCtx := "tools:none"
	switch {
	case toolsFilterFocused:
		subCtx = "tools:filter"
	case toolsListFocused && !offline && len(filtered) > 0 && selIdx >= 0 && selIdx < len(filtered) && !isExternalTool(filtered[selIdx]):
		subCtx = "tools:toggle"
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(subCtx)
		}
		return nil
	}, subCtx)

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := max(20, effW-2*L.PaneX)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}

	nameW := toolsColNameW
	if effW >= 150 {
		nameW = toolsColNameWideW
	} else if contentW < 90 {
		nameW = toolsColNameCompactW
	}
	tightVertical := winH <= 26
	filterPadTop, filterPadBot := max(1, L.PaneY), 1
	detailTopPad, detailBotPad := 1, 1
	bodyPadTop := 1
	colHeaderPadBot := 1
	if tightVertical {
		filterPadTop, filterPadBot = 0, 0
		detailTopPad, detailBotPad = 0, 0
		bodyPadTop = 0
		colHeaderPadBot = 0
	}

	toolsTitle := "Tools"
	if len(tools) > 0 {
		if q != "" {
			toolsTitle = fmt.Sprintf("Tools (%d of %d)", len(filtered), len(tools))
		} else {
			toolsTitle = fmt.Sprintf("Tools (%d)", len(tools))
		}
	}

	filterRow := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) {
				toolsFilterFocusedRef.Current = true
				setToolsFilterFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				toolsFilterFocusedRef.Current = false
				setToolsFilterFocused(false)
			},
		}, m.Input(m.InputProps{
			ID:          "tools-filter",
			Value:       &filter,
			Placeholder: "Filter tools…",
			Rounded:     m.RadiusNone,
			OnChange:    onFilter,
			OnSubmit: func(string) {
				if len(filtered) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("tools-list")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filtered) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("tools-list")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if filter != "" {
						onFilter("")
					} else if len(filtered) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("tools-list")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if filter != "" {
		filterRow = append(filterRow, uiBtn("tools-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			onFilter("")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("tools-filter")
			}
		}))
	}

	toggleColW := toggleChipColW + L.GapInline
	estVisH := max(1, winH-15-detailTopPad-bodyPadTop-colHeaderPadBot)
	toolsScrolls := len(filtered) > estVisH
	rowRightPad := max(0, L.PaneX-1)
	colRightPad := L.PaneX
	if toolsScrolls {
		rowRightPad = L.ScrollGap
		colRightPad = L.ScrollGap + 2
	}
	colHeader := m.HStack(
		m.Text("Tool", m.NewStyle().W(nameW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
		m.Text("Description", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
		m.Text("Group", m.NewStyle().W(toolsColGroupW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
	).Gap(L.GapCol).Style(m.NewStyle().WPct(100).H(1+colHeaderPadBot).Fixed().Align(m.AlignCenter).PadTRBL(0, colRightPad, colHeaderPadBot, L.PaneX+toggleColW))

	var toolsBody m.Node
	switch {
	case offline && len(tools) == 0:
		toolsBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	case !offline && toolsPending && len(tools) == 0:
		toolsBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Spinner(m.SpinnerProps{Label: "Loading tools…"}),
		)
	case !offline && loadErr != "" && len(filtered) == 0:
		toolsBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Text("Failed to load tools: "+loadErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
		)
	case !toolsPending && (offline || loadErr == "") && len(filtered) == 0:
		emptyMsg := "No tools reported."
		if q != "" {
			emptyMsg = "No tools match the current filter."
		}
		if offline {
			toolsBody = m.VStack(
				m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(max(1, L.PaneY), L.PaneX, 0, L.PaneX)},
					m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				),
				m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
					m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary)),
				),
			).Gap(0).Style(m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)))
		} else {
			toolsBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
				m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary)),
			)
		}
	default:
		listNode := m.VirtualList(m.VirtualListProps[*toolsv1.Tool]{
			ID:         "tools-list",
			Items:      filtered,
			Selected:   &selIdx,
			ItemHeight: 1,
			ItemKey:    func(t *toolsv1.Tool) string { return t.GetName() },
			Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnSelect:   func(i int, _ *toolsv1.Tool) { setSelectedIdx(i) },
			RenderItem: func(t *toolsv1.Tool, idx int, selected, focused bool) m.Node {
				name := t.GetName()
				enabled := !t.GetDisabled()
				external := isExternalTool(t)
				blocked := enabled && !t.GetAvailable()
				nameSt := m.NewStyle().Grow(1).MinW(0).Truncate()
				descSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()
				grpSt := m.NewStyle().W(toolsColGroupW).Fixed().FGColor(th.FGSecondary).Truncate()
				if selected && focused {
					nameSt = nameSt.FGColor(th.FGHighlightStrong).Bold()
					descSt = descSt.FGColor(th.FGHighlight)
					grpSt = grpSt.FGColor(th.FGHighlight)
				} else if selected {
					nameSt = nameSt.FGColor(th.FGHighlight).Bold()
					descSt = descSt.FGColor(th.FG)
					grpSt = grpSt.FGColor(th.FG)
				}
				lead := m.HStack(
					toggleChipRowWarn("tool-tog-"+name, enabled, blocked, selected, focused, external || offline || toggleBusy[name] != 0, func(v bool) {
						setSelectedIdx(idx)
						if external {
							return
						}
						toggleTool(name, v)
					}),
					m.Text(name, nameSt),
				).Gap(L.GapInline).Style(m.NewStyle().W(toggleColW + nameW).Fixed().Align(m.AlignCenter).Clip())
				rowContent := m.HStack(
					lead,
					m.Text(scrubbedToolSummary(t), descSt),
					m.Text(oneLineSummary(t.GetGroup()), grpSt),
				).Gap(L.GapCol).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter))
				return listRowFocus(L, th, selected, focused, rowRightPad, rowContent)
			},
		}).Key("tools-list-" + q)
		listWrap := m.Box(m.Props{
			Key:   "tools-list-wrap",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(bodyPadTop, 0, 0, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				toolsListFocusedRef.Current = true
				setToolsListFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if !anyUIModalOpen() {
					toolsListFocusedRef.Current = false
					setToolsListFocused(false)
				}
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !toolsListFocusedRef.Current || ev.Mod != m.ModNone || (ev.Key != m.KeySpace && ev.Key != m.KeyEnter) || len(filtered) == 0 {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				t := filtered[selIdx]
				if isExternalTool(t) {
					if g := toolGroupFor(t); g != nil {
						note, _ := extractSettingsSlashHint(oneLineSummary(g.GetManagedNote()))
						note = rewriteSlashFindingText(note, nil)
						if note != "" {
							p.app.Notify("info", t.GetName(), note)
						}
					}
					return
				}
				toggleTool(t.GetName(), t.GetDisabled())
			},
		}, listNode)
		toolsStack := make([]m.Node, 0, 2)
		if offline {
			toolsStack = append(toolsStack, m.Box(m.Props{
				Key:   "tools-banner",
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(max(1, L.PaneY), L.PaneX, 0, L.PaneX),
			},
				m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			))
		} else if loadErr != "" {
			toolsStack = append(toolsStack, m.Box(m.Props{
				Key:   "tools-banner",
				Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, max(1, L.PaneY)),
			},
				m.Text("Failed to load tools: "+loadErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
			))
		}
		toolsStack = append(toolsStack, listWrap)
		toolsBody = m.VStack(toolsStack...).Gap(0).Style(m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)))
	}

	var detailStrip m.Node
	if len(filtered) > 0 {
		curTool := filtered[selIdx]
		curGroup := toolGroupFor(curTool)
		external := curGroup != nil && curGroup.GetManagement() == toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL
		var hintNavAct docNavAction
		recordHintAct := func(act docNavAction) {
			if hintNavAct.kind == "" && !(act.kind == "system" && act.target == "tools") {
				hintNavAct = act
			}
		}
		availW := contentW
		lacksRaw := oneLineSummary(curTool.GetLacks())
		lacks, lacksSettingKey := extractSettingsSlashHint(lacksRaw)
		lacks = rewriteSlashFindingText(lacks, recordHintAct)
		rawDesc := toolSummary(curTool)
		desc, descSettingKey := extractSettingsSlashHint(rawDesc)
		desc = rewriteSlashFindingText(desc, recordHintAct)
		if desc == "" {
			desc = "No description available."
		}
		managedNote := ""
		managedSettingKey := ""
		if external && curGroup != nil {
			managedNote, managedSettingKey = extractSettingsSlashHint(oneLineSummary(curGroup.GetManagedNote()))
			managedNote = rewriteSlashFindingText(managedNote, recordHintAct)
		}
		hintSettingKey := cmp.Or(lacksSettingKey, descSettingKey, managedSettingKey)

		var detailActionBtn m.Node
		detailActionW := 0
		if external && curGroup != nil && curGroup.GetLink() != nil {
			link := curGroup.GetLink()
			btnLbl := cmp.Or(state.CleanText(link.GetLabel()), "Open Settings")
			if sec := strings.TrimSpace(link.GetConfigSection()); sec != "" && p.openSettings != nil {
				targetSec := sec
				detailActionW = m.StringWidth(btnLbl) + 4
				detailActionBtn = uiBtn("tool-group-link", btnLbl, m.ButtonFlat, m.RolePrimary, false, func() {
					p.openSettings(targetSec, "")
				})
			} else if sc := strings.TrimSpace(link.GetSlashCommand()); sc != "" {
				cmd := sc
				if !strings.HasPrefix(cmd, "/") {
					cmd = "/" + cmd
				}
				if act, ok := resolveSlashNavAction(cmd); ok && docNavActionEnabled(act, p) && !(act.kind == "system" && act.target == "tools") {
					targetAct := act
					btnLbl = cmp.Or(state.CleanText(link.GetLabel()), targetAct.label)
					detailActionW = m.StringWidth(btnLbl) + 4
					detailActionBtn = uiBtn("tool-group-link", btnLbl, m.ButtonFlat, m.RolePrimary, false, func() {
						runDocNavAction(targetAct, p)
					})
				} else {
					detailActionW = m.StringWidth(btnLbl) + 4
					isLocalSettings := strings.HasPrefix(cmd, "/settings ") && p.openSettings != nil
					detailActionBtn = m.Box(m.Props{
						Style: m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) {
							groupLinkFocusedRef.Current.Store(!isLocalSettings)
						},
						OnBlurCapture: func(*m.FocusEvent) {
							if !anyUIModalOpen() {
								groupLinkFocusedRef.Current.Store(false)
							}
						},
					}, uiBtn("tool-group-link", btnLbl, m.ButtonFlat, m.RolePrimary, offline && !isLocalSettings, func() {
						if rest, ok := strings.CutPrefix(cmd, "/settings "); ok && p.openSettings != nil {
							target := strings.TrimSpace(rest)
							if strings.Contains(target, ".") {
								p.openSettings("", target)
							} else {
								p.openSettings(strings.ToLower(target), "")
							}
							return
						}
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						if p.app.Client() == nil {
							p.app.Notify("error", btnLbl, "Not connected to server.")
							return
						}
						p.app.Send(cmd)
						if p.openChat != nil {
							p.openChat()
						}
					}))
				}
			}
		} else if hintSettingKey != "" && p.openSettings != nil {
			keyTarget := hintSettingKey
			secTarget := ""
			btnLbl := "Open Setting"
			if !strings.Contains(keyTarget, ".") {
				secTarget = strings.ToLower(keyTarget)
				keyTarget = ""
				btnLbl = settingsNavLabel(secTarget, "")
			}
			detailActionW = m.StringWidth(btnLbl) + 4
			detailActionBtn = uiBtn("tool-open-setting", btnLbl, m.ButtonFlat, m.RolePrimary, false, func() {
				p.openSettings(secTarget, keyTarget)
			})
		} else if hintNavAct.kind != "" && docNavActionEnabled(hintNavAct, p) {
			targetAct := hintNavAct
			detailActionW = m.StringWidth(targetAct.label) + 4
			detailActionBtn = uiBtn("tool-open-nav", targetAct.label, m.ButtonFlat, m.RolePrimary, false, func() {
				runDocNavAction(targetAct, p)
			})
		}

		statusLbl, statusCol := "Enabled", th.Success
		switch {
		case external:
			statusLbl = cmp.Or(state.CleanText(curGroup.GetManagedState()), "Managed externally")
			statusCol = th.Primary
			if !curTool.GetAvailable() {
				statusCol = th.Warning
			}
		case curTool.GetDisabled():
			statusLbl, statusCol = "Disabled", th.FGSecondary
		case !curTool.GetAvailable() && lacks != "":
			statusLbl, statusCol = "Blocked: "+lacks, th.Warning
		case !curTool.GetAvailable():
			statusLbl, statusCol = "Unavailable", th.Warning
		}
		clampTwoLinesW := func(text string, maxW int) []string {
			w := max(12, maxW)
			lines := m.WrapText(text, w, m.WrapWord)
			if len(lines) > 2 {
				line2 := strings.TrimRight(lines[1], ",;:- .…")
				for m.StringWidth(line2) > w-1 {
					if idx := strings.LastIndexByte(line2, ' '); idx > 0 {
						line2 = strings.TrimRight(line2[:idx], ",;:- .…")
					} else {
						runes := []rune(line2)
						if len(runes) == 0 {
							break
						}
						line2 = strings.TrimRight(string(runes[:len(runes)-1]), ",;:- .…")
					}
				}
				lines = []string{lines[0], line2 + "…"}
			}
			return lines
		}
		hdrW := availW
		if detailActionBtn != nil {
			hdrW = max(16, availW-detailActionW-L.GapInline)
		}
		var descRows []m.Node
		if external || (!curTool.GetDisabled() && !curTool.GetAvailable() && lacks != "") {
			namePart := curTool.GetName()
			sepPart := " · "
			hdrText := statusLbl
			if external && managedNote != "" {
				hdrText = statusLbl + " · " + managedNote
			}
			prefix := namePart + sepPart
			hdrLines := clampTwoLinesW(prefix+hdrText, hdrW)
			var firstLine m.Node
			if len(hdrLines) > 0 {
				if rest, ok := strings.CutPrefix(hdrLines[0], prefix); ok {
					firstLine = m.RichText(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1).Truncate()},
						m.S(namePart, m.NewStyle().FGColor(th.FGHighlight).Bold()),
						m.S(sepPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(rest, m.NewStyle().FGColor(statusCol).Bold()),
					)
				} else {
					firstLine = m.Text(hdrLines[0], m.NewStyle().Grow(1).MinW(0).H(1).FGColor(th.FGHighlight).Bold().Truncate())
				}
			}
			if firstLine != nil {
				if detailActionBtn != nil {
					descRows = append(descRows, m.HStack(firstLine, detailActionBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)))
				} else {
					descRows = append(descRows, firstLine)
				}
			}
			if len(hdrLines) > 1 {
				descRows = append(descRows, m.Text(hdrLines[1], m.NewStyle().WPct(100).H(1).Fixed().FGColor(statusCol).Bold().Truncate()))
			}
			for _, dl := range clampTwoLinesW(desc, availW) {
				descRows = append(descRows, m.Text(dl, m.NewStyle().WPct(100).H(1).Fixed().FGColor(th.FGSecondary).Truncate()))
			}
		} else {
			namePart := curTool.GetName()
			sepPart := " · "
			midPart := ": "
			prefix := namePart + sepPart + statusLbl + midPart
			lines := clampTwoLinesW(prefix+desc, hdrW)
			var firstLine m.Node
			if len(lines) > 0 {
				if rest, ok := strings.CutPrefix(lines[0], prefix); ok {
					firstLine = m.RichText(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1).Truncate()},
						m.S(namePart, m.NewStyle().FGColor(th.FGHighlight).Bold()),
						m.S(sepPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(statusLbl, m.NewStyle().FGColor(statusCol).Bold()),
						m.S(midPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(rest, m.NewStyle().FGColor(th.FGSecondary)),
					)
				} else {
					firstLine = m.RichText(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1).Truncate()},
						m.S(namePart, m.NewStyle().FGColor(th.FGHighlight).Bold()),
						m.S(sepPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(statusLbl, m.NewStyle().FGColor(statusCol).Bold()),
					)
				}
			}
			if firstLine != nil {
				if detailActionBtn != nil {
					descRows = append(descRows, m.HStack(firstLine, detailActionBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)))
				} else {
					descRows = append(descRows, firstLine)
				}
			}
			if len(lines) > 1 {
				descRows = append(descRows, m.Text(lines[1], m.NewStyle().WPct(100).H(1).Fixed().FGColor(th.FGSecondary).Truncate()))
			}
		}
		detailStrip = m.VStack(
			m.Divider(),
			m.VStack(descRows...).Gap(0).Style(m.NewStyle().WPct(100).Fixed().PadTRBL(detailTopPad, L.PaneX, detailBotPad, L.PaneX)),
		).Gap(0).Style(m.NewStyle().WPct(100).Fixed())
	}

	bodyCols := []m.Node{
		m.HStack(filterRow...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(filterPadTop, L.PaneX, filterPadBot, max(0, L.PaneX-1))),
		colHeader,
		m.Divider(),
		toolsBody,
	}
	if detailStrip != nil {
		bodyCols = append(bodyCols, detailStrip)
	}

	var hdrRight m.Node = refreshBtn("tools-refresh", "Refresh", func() { reloadTools(true) })
	if offline {
		hdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("tools-refresh", "Refresh", func() { reloadTools(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocusID("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusPromRef.Current.onBlurOutside(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingFocusID("")
				}
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, toolsTitle), hdrRight),
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
		}, bodyCols...),
	)
})

// Programs (PackageService: List, Install, Update, Check, Remove, Pin, Verify)
var sysProgramsComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysProgramsState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		programs       []*packagesv1.Program
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		busy           bool
		action         string
		status         string
		statusCol      string
		pendingConfirm *pendingPkgAction
		pendingFocusID string
	}

	pkgState, updatePkgState := m.UseUpdater(c, sysProgramsState{})
	programs := pkgState.programs
	pkgFilter, setPkgFilter := m.UseState(c, "")
	pkgSelectedIdx, setPkgSelectedIdx := m.UseState(c, 0)
	pkgFilterFocused, setPkgFilterFocused := m.UseState(c, false)
	pkgListFocused, setPkgListFocused := m.UseState(c, false)
	pkgLoading := pkgState.loading
	pkgLoaded := pkgState.loaded
	pkgErr := pkgState.err
	pkgBusy := pkgState.busy
	pkgAction := pkgState.action
	pkgStatus := pkgState.status
	pkgStatusCol := pkgState.statusCol
	pendingPkgConfirm := pkgState.pendingConfirm
	pendingFocusID := pkgState.pendingFocusID
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocusID
	localModal := pendingPkgConfirm != nil
	setPendingPkgConfirm := func(act *pendingPkgAction) {
		updatePkgState(func(prev sysProgramsState) sysProgramsState {
			prev.pendingConfirm = act
			return prev
		})
	}
	setPendingFocusID := func(id string) {
		updatePkgState(func(prev sysProgramsState) sysProgramsState {
			prev.pendingFocusID = id
			return prev
		})
	}

	pkgCancelRef := m.UseRef(c, &streamCancelBox{})
	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	streamSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	pkgFilterFocusedRef := m.UseRef(c, false)
	pkgListFocusedRef := m.UseRef(c, false)
	pkgInstAllFocusedRef := m.UseRef(c, false)
	pkgToolbarFocusedRef := m.UseRef(c, false)
	installAllTriggeredRef := m.UseRef(c, false)
	pkgInstAllDisabledRef := m.UseRef(c, false)
	hasFilteredRef := m.UseRef(c, false)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)

	offline := p.app.Client() == nil
	pkgControlsDisabled := pkgBusy || offline
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
			streamSeqRef.Current.Add(1)
			pkgCancelRef.Current.stop()
		}
	}, m.OnMount)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if pendingPkgConfirm != nil || anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() {
			return
		}
		if !pkgFilterFocusedRef.Current && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			focusPromRef.Current.cancel()
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("pkg-filter")
			}
		}
	})

	reloadPkgs := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.seq > seq {
						return prev
					}
					if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updatePkgState(func(prev sysProgramsState) sysProgramsState {
						if prev.gen != gen || prev.seq > seq {
							return prev
						}
						if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			updatePkgState(func(prev sysProgramsState) sysProgramsState {
				if prev.gen != gen || prev.seq > seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.seq = seq
						prev.rollbackResync = true
					}
					return prev
				}
				prev.seq = seq
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Programs", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updatePkgState(func(prev sysProgramsState) sysProgramsState {
			if prev.gen != gen || prev.seq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.seq = seq
					prev.rollbackResync = true
				}
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.rollbackResync = false
			prev.err = ""
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if committed || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
					return
				}
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				})
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			r, err := packagesv1connect.NewPackageServiceClient(cli.Conn()).List(ctx, &packagesv1.ListRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := cleanProgramText(state.ErrorMessage(err), false, false)
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.err = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
				return
			}
			var nextProgs []*packagesv1.Program
			hasResp := r != nil
			if hasResp {
				nextProgs = r.GetPrograms()
			}
			committed = true
			updatePkgState(func(prev sysProgramsState) sysProgramsState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.err = ""
				if hasResp {
					prev.programs = nextProgs
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		wasFocused := paneFocusedRef.Current.Load()
		hadConfirm := pendingPkgConfirm != nil
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := streamSeqRef.Current.Add(1)
		pkgInstAllFocusedRef.Current = false
		pkgToolbarFocusedRef.Current = false
		installAllTriggeredRef.Current = false
		pkgCancelRef.Current.stop()
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			pkgFilterFocusedRef.Current = false
			setPkgFilterFocused(false)
			pkgListFocusedRef.Current = false
			setPkgListFocused(false)
			setPkgFilter("")
			setPkgSelectedIdx(0)
			if wasFocused || hadConfirm {
				if isOfflineNow {
					nextPendingFocus = "pkg-refresh"
				} else {
					nextPendingFocus = "__pkg_primary__"
				}
			}
		} else if linkChanged && isOfflineNow && (wasFocused || hadConfirm) {
			nextPendingFocus = "pkg-refresh"
		} else if linkChanged && hadConfirm && wasFocused {
			if hasFilteredRef.Current {
				nextPendingFocus = "pkg-list"
			} else {
				nextPendingFocus = "pkg-filter"
			}
		}
		updatePkgState(func(prev sysProgramsState) sysProgramsState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.busy = false
			next.action = ""
			next.status = ""
			next.statusCol = ""
			next.err = ""
			next.rollbackResync = false
			next.pendingConfirm = nil
			next.pendingFocusID = nextPendingFocus
			if profileChanged {
				next.loading = false
				next.loaded = false
				next.programs = nil
			}
			return next
		})
		reloadPkgs(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !pkgState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !pkgState.loaded || pkgState.rollbackResync || (rollbackChanged && pkgState.loading) {
			if pkgState.rollbackResync {
				gen := genRef.Current.Load()
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			reloadPkgs(false)
		}
		return nil
	}, rollbackSeq, pkgState.rollbackResync)

	runPkgStream := func(actionKey, title string, open func(context.Context, packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error)) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(title, "Programs"), "Not connected to server.")
			return
		}
		if pkgBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := streamSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 5*time.Minute)
		pkgCancelRef.Current.replace(cancel)
		updatePkgState(func(prev sysProgramsState) sysProgramsState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.busy = true
			prev.action = actionKey
			prev.status = title + "…"
			prev.statusCol = "info"
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen {
					actMatch := streamSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updatePkgState(func(prev sysProgramsState) sysProgramsState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.busy = false
								prev.action = ""
								prev.status = ""
								prev.statusCol = ""
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || streamSeqRef.Current.Load() != actSeq {
				return
			}
			svc := packagesv1connect.NewPackageServiceClient(cli.Conn())
			recv, closeStream, err := open(ctx, svc)
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || streamSeqRef.Current.Load() != actSeq {
					return
				}
				msg := cleanProgramText(state.ErrorMessage(err), false, false)
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.busy = false
						prev.action = ""
						prev.status = ""
						prev.statusCol = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.status = msg
					prev.statusCol = "error"
					prev.busy = false
					prev.action = ""
					return prev
				})
				p.app.Notify("error", title, msg)
				return
			}
			defer func() { _ = closeStream() }()
			var lastSummary string
			var failed bool
			for {
				ev, rerr := recv()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || streamSeqRef.Current.Load() != actSeq {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						abortedAfterMutate = true
					}
					return
				}
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						msg := cleanProgramText(state.ErrorMessage(rerr), false, false)
						updatePkgState(func(prev sysProgramsState) sysProgramsState {
							if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								return prev
							}
							prev.status = msg
							prev.statusCol = "error"
							return prev
						})
						p.app.Notify("error", title, msg)
						failed = true
					}
					break
				}
				nextStatus := ""
				nextCol := ""
				setStatus := false
				setCol := false
				switch {
				case ev.GetProgress() != nil && ev.GetProgress().GetText() != "":
					nextStatus = cleanProgramText(ev.GetProgress().GetText(), false, false)
					setStatus = true
				case ev.GetLine() != nil && ev.GetLine().GetText() != "":
					nextStatus = cleanProgramText(ev.GetLine().GetText(), false, false)
					setStatus = true
				case ev.GetStep() != nil:
					st := ev.GetStep()
					nextStatus = fmt.Sprintf("%s: %s", st.GetName(), cmp.Or(cleanProgramText(st.GetDetail(), false, false), "done"))
					setStatus = true
				case ev.GetRefusal() != "":
					lastSummary = cleanProgramText(ev.GetRefusal(), false, false)
					nextStatus = lastSummary
					nextCol = "error"
					setStatus = true
					setCol = true
					failed = true
				case ev.GetWarning() != "":
					nextStatus = cleanProgramText(ev.GetWarning(), false, false)
					setStatus = true
				case ev.GetDone() != nil:
					d := ev.GetDone()
					if d.GetOk() {
						lastSummary = cmp.Or(cleanProgramText(d.GetResult(), false, false), title+" complete.")
						nextStatus = lastSummary
						nextCol = "success"
						setStatus = true
						setCol = true
					} else {
						lastSummary = cmp.Or(cleanProgramText(d.GetError(), false, false), title+" failed.")
						nextStatus = lastSummary
						nextCol = "error"
						setStatus = true
						setCol = true
						failed = true
					}
				}
				if setStatus || setCol {
					updatePkgState(func(prev sysProgramsState) sysProgramsState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						if setStatus {
							prev.status = nextStatus
						}
						if setCol {
							prev.statusCol = nextCol
						}
						return prev
					})
				}
			}
			if ctx.Err() == context.Canceled || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || streamSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if !failed {
				p.app.Notify("success", title, cmp.Or(lastSummary, title+" complete."))
			} else if lastSummary != "" {
				p.app.Notify("error", title, lastSummary)
			}
			rseq = seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			pkgCancelRef.Current.replace(lcancel)
			listResp, lerr := svc.List(lctx, &packagesv1.ListRequest{})
			lcancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || streamSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.busy = false
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						prev.statusCol = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					return prev
				})
				return
			}
			if lerr == nil && listResp != nil {
				nextProgs := listResp.GetPrograms()
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.busy = false
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						prev.statusCol = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.err = ""
						prev.programs = nextProgs
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
			} else {
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.busy = false
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						prev.statusCol = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reloadPkgs(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updatePkgState(func(prev sysProgramsState) sysProgramsState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						return prev
					})
				}
			}
		}()
	}

	installPkgs := func(names []string) {
		actionKey := "install-all"
		lbl := "Install Missing"
		if len(names) == 1 {
			actionKey = "install:" + names[0]
			lbl = "Install " + names[0]
		} else if len(names) > 1 {
			actionKey = "install:" + strings.Join(names, ",")
		}
		runPkgStream(actionKey, lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Install(ctx, &packagesv1.InstallRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	updatePkgs := func(names []string) {
		actionKey := "update-all"
		lbl := "Update Programs"
		if len(names) == 1 {
			actionKey = "update:" + names[0]
			lbl = "Update " + names[0]
		} else if len(names) > 1 {
			actionKey = "update:" + strings.Join(names, ",")
		}
		runPkgStream(actionKey, lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Update(ctx, &packagesv1.UpdateRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	checkPkgs := func(names []string) {
		actionKey := "check-all"
		lbl := "Check Programs"
		if len(names) == 1 {
			actionKey = "check:" + names[0]
			lbl = "Check " + names[0]
		} else if len(names) > 1 {
			actionKey = "check:" + strings.Join(names, ",")
		}
		runPkgStream(actionKey, lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Check(ctx, &packagesv1.CheckRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	removePkgs := func(names []string) {
		actionKey := "remove-all"
		lbl := "Remove Programs"
		if len(names) == 1 {
			actionKey = "remove:" + names[0]
			lbl = "Remove " + names[0]
		} else if len(names) > 1 {
			actionKey = "remove:" + strings.Join(names, ",")
		}
		runPkgStream(actionKey, lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Remove(ctx, &packagesv1.RemoveRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	resetPkgPin := func(name string) {
		runPkgStream("reset", "Reset "+name, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Pin(ctx, &packagesv1.PinRequest{Name: name})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	verifyPkgs := func() {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Verify Programs", "Not connected to server.")
			return
		}
		if pkgBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := streamSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
		pkgCancelRef.Current.replace(cancel)
		updatePkgState(func(prev sysProgramsState) sysProgramsState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.busy = true
			prev.action = "verify"
			prev.status = "Verifying installed programs…"
			prev.statusCol = "info"
			return prev
		})
		go func() {
			committed := false
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen && streamSeqRef.Current.Load() == actSeq {
					updatePkgState(func(prev sysProgramsState) sysProgramsState {
						if prev.gen != gen || prev.actSeq != actSeq {
							return prev
						}
						prev.busy = false
						prev.action = ""
						prev.status = ""
						prev.statusCol = ""
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || streamSeqRef.Current.Load() != actSeq {
				return
			}
			r, err := packagesv1connect.NewPackageServiceClient(cli.Conn()).Verify(ctx, &packagesv1.VerifyRequest{})
			if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || streamSeqRef.Current.Load() != actSeq {
				return
			}
			if err != nil {
				msg := cleanProgramText(state.ErrorMessage(err), false, false)
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.busy = false
						prev.action = ""
						prev.status = ""
						prev.statusCol = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.status = msg
					prev.statusCol = "error"
					prev.busy = false
					prev.action = ""
					return prev
				})
				p.app.Notify("error", "Verify Programs", msg)
				return
			}
			if r != nil && r.GetOk() {
				msg := fmt.Sprintf("Verified %d programs cleanly.", len(r.GetPrograms()))
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.busy = false
						prev.action = ""
						prev.status = ""
						prev.statusCol = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.status = msg
					prev.statusCol = "success"
					prev.busy = false
					prev.action = ""
					return prev
				})
				p.app.Notify("success", "Verify Programs", msg)
			} else if r != nil {
				issues := 0
				for _, vp := range r.GetPrograms() {
					switch vp.GetVerdict() {
					case packagesv1.Verdict_VERDICT_ABSENT, packagesv1.Verdict_VERDICT_OUTDATED:
						if !vp.GetOptional() {
							issues++
						}
					case packagesv1.Verdict_VERDICT_BROKEN, packagesv1.Verdict_VERDICT_TAMPERED, packagesv1.Verdict_VERDICT_UNREADABLE:
						issues++
					}
				}
				totalIssues := issues + len(r.GetCorrupt())
				cacheErr := cleanProgramText(state.CleanText(r.GetCacheError()), false, false)
				var msg string
				switch {
				case totalIssues > 0 && cacheErr != "":
					msg = fmt.Sprintf("Verification found %s (cache error: %s).", pluralCount(totalIssues, "issue", "issues"), cacheErr)
				case totalIssues > 0:
					msg = fmt.Sprintf("Verification found %s.", pluralCount(totalIssues, "issue", "issues"))
				case cacheErr != "":
					msg = "Verification failed: " + cacheErr
				default:
					msg = "Verification reported issues."
				}
				committed = true
				updatePkgState(func(prev sysProgramsState) sysProgramsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.busy = false
						prev.action = ""
						prev.status = ""
						prev.statusCol = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.status = msg
					prev.statusCol = "warning"
					prev.busy = false
					prev.action = ""
					return prev
				})
				p.app.Notify("warning", "Verify Programs", msg)
			}
		}()
	}

	installedCnt, missingCnt := 0, 0
	for _, pr := range programs {
		switch pr.GetState() {
		case packagesv1.State_STATE_CURRENT, packagesv1.State_STATE_OUTDATED:
			installedCnt++
		case packagesv1.State_STATE_ABSENT, packagesv1.State_STATE_BROKEN:
			missingCnt++
		}
	}
	pq := strings.ToLower(strings.TrimSpace(pkgFilter))
	filteredPrograms := make([]*packagesv1.Program, 0, len(programs))
	for _, pr := range programs {
		if pq != "" {
			hay := strings.ToLower(pr.GetName() + " " + pr.GetTitle() + " " + pr.GetFeature() + " " + pr.GetAbout() + " " + pr.GetNote() + " " + pr.GetUnsupported() + " " + pr.GetVersion())
			if !strings.Contains(hay, pq) {
				continue
			}
		}
		filteredPrograms = append(filteredPrograms, pr)
	}
	hasFilteredRef.Current = len(filteredPrograms) > 0
	pkgInitialPending := !offline && !pkgLoaded && len(programs) == 0 && pkgErr == ""
	pkgPending := pkgLoading || pkgInitialPending
	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || localModal || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if pkgInitialPending {
				prom.pending = true
				prom.autoFallbackID = "pkg-filter"
				appHandle.SetFocus("pkg-filter")
				return nil
			}
			prom.cancel()
			if len(filteredPrograms) > 0 {
				appHandle.SetFocus("pkg-list")
			} else if offline {
				appHandle.SetFocus("pkg-refresh")
			} else {
				appHandle.SetFocus("pkg-filter")
			}
			return nil
		}
		if prom.pending && !pkgInitialPending {
			prom.cancel()
			if len(filteredPrograms) > 0 {
				appHandle.SetFocus("pkg-list")
			} else if offline {
				appHandle.SetFocus("pkg-refresh")
			} else {
				appHandle.SetFocus("pkg-filter")
			}
		}
		return nil
	}, p.focusSeq, offline, pkgInitialPending, pkgLoaded, len(filteredPrograms), uiModalOpen, localModal)

	pkgModalOpen := uiModalOpen || anyUIModalOpen() || localModal
	pkgModalClosing, pkgPostModalTick := useSysModalCloseDelay(c, pkgModalOpen)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || pkgModalOpen || pkgModalClosing || pendingFocusID == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocusID
		if offline {
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if target == "pkg-refresh" || paneFocusedRef.Current.Load() {
				if target == "__pkg_primary__" || target == "pkg-inst-all" || target == "pkg-upd-all" || target == "pkg-chk-all" || target == "pkg-ver-all" || (target == "pkg-list" && !hasFilteredRef.Current) {
					target = "pkg-refresh"
				}
				if appHandle.Blur != nil {
					appHandle.Blur()
				}
				appHandle.SetFocus(target)
			}
			return nil
		}
		if target == "__pkg_primary__" {
			if pkgLoading || pkgInitialPending {
				return nil
			}
			if hasFilteredRef.Current {
				target = "pkg-list"
			} else {
				target = "pkg-filter"
			}
		}
		if (target == "pkg-inst-all" || target == "pkg-upd-all" || target == "pkg-chk-all" || target == "pkg-ver-all") && pkgBusy {
			return nil
		}
		if target == "pkg-inst-all" && missingCnt == 0 {
			if hasFilteredRef.Current {
				target = "pkg-list"
			} else {
				target = "pkg-upd-all"
			}
		}
		if target == "pkg-list" && !hasFilteredRef.Current {
			target = "pkg-filter"
		}
		clickGuard.clearOrigin()
		setPendingFocusID("")
		if appHandle.Blur != nil {
			appHandle.Blur()
		}
		appHandle.SetFocus(target)
		return nil
	}, pendingFocusID, offline, pkgBusy, pkgLoading, pkgInitialPending, pkgLoaded, missingCnt == 0, len(filteredPrograms), uiModalOpen, localModal, scopePendingReset, pkgModalClosing, pkgPostModalTick)

	pkgTitle := "Programs"
	if len(programs) > 0 {
		if pq != "" {
			pkgTitle = fmt.Sprintf("Programs (%d of %d)", len(filteredPrograms), len(programs))
		} else {
			pkgTitle = fmt.Sprintf("Programs (%d/%d)", installedCnt, len(programs))
		}
	}

	onPkgFilter := func(v string) {
		focusPromRef.Current.cancel()
		setPkgFilter(v)
		setPkgSelectedIdx(0)
	}

	pkgSelIdx := pkgSelectedIdx
	if len(filteredPrograms) == 0 {
		pkgSelIdx = 0
	} else if pkgSelIdx >= len(filteredPrograms) {
		pkgSelIdx = len(filteredPrograms) - 1
	} else if pkgSelIdx < 0 {
		pkgSelIdx = 0
	}

	type progActionSpec struct {
		verb    string
		label   string
		role    m.ColorRole
		confirm string
	}
	programActionsFor := func(prog *packagesv1.Program) []progActionSpec {
		if prog == nil {
			return nil
		}
		isAbsent := prog.GetState() == packagesv1.State_STATE_ABSENT
		var out []progActionSpec
		seen := make(map[string]bool)
		for _, a := range prog.GetActions() {
			verb := strings.ToLower(strings.TrimSpace(a.GetVerb()))
			if seen[verb] {
				continue
			}
			confirm := cleanProgramText(a.GetConfirm(), false, false)
			switch verb {
			case "install":
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Install", role: m.RolePrimary, confirm: confirm})
			case "update":
				if isAbsent {
					continue
				}
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Update", role: m.RoleWarning, confirm: confirm})
			case "check":
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Check", role: m.RoleDefault, confirm: confirm})
			case "remove":
				seen[verb] = true
				if isAbsent {
					if !prog.GetDefault() {
						continue
					}
					out = append(out, progActionSpec{verb: verb, label: "Skip", role: m.RoleDefault, confirm: confirm})
					continue
				}
				out = append(out, progActionSpec{verb: verb, label: "Remove", role: m.RoleDanger, confirm: confirm})
			case "reset":
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Reset", role: m.RoleDefault, confirm: confirm})
			}
		}
		if len(out) > 0 || prog.GetState() == packagesv1.State_STATE_UNSUPPORTED {
			return out
		}
		if len(prog.GetActions()) == 0 {
			switch prog.GetState() {
			case packagesv1.State_STATE_ABSENT:
				out = append(out, progActionSpec{verb: "install", label: "Install", role: m.RolePrimary})
			case packagesv1.State_STATE_BROKEN:
				out = append(out,
					progActionSpec{verb: "install", label: "Install", role: m.RolePrimary},
					progActionSpec{verb: "check", label: "Check", role: m.RoleDefault},
				)
			case packagesv1.State_STATE_OUTDATED:
				out = append(out,
					progActionSpec{verb: "update", label: "Update", role: m.RoleWarning},
					progActionSpec{verb: "check", label: "Check", role: m.RoleDefault},
				)
			case packagesv1.State_STATE_CURRENT:
				out = append(out, progActionSpec{verb: "check", label: "Check", role: m.RoleDefault})
			}
		}
		return out
	}

	m.UseEffect(c, func() m.Cleanup {
		if len(filteredPrograms) == 0 && (pkgListFocused || pkgListFocusedRef.Current) {
			pkgListFocusedRef.Current = false
			setPkgListFocused(false)
		}
		return nil
	}, len(filteredPrograms) == 0, pkgListFocused)

	pkgSubCtx := "programs"
	switch {
	case pkgFilterFocused:
		pkgSubCtx = "programs:filter"
	case pkgListFocused:
		if !pkgControlsDisabled && len(filteredPrograms) > 0 && pkgSelIdx >= 0 && pkgSelIdx < len(filteredPrograms) {
			acts := programActionsFor(filteredPrograms[pkgSelIdx])
			if len(acts) > 0 {
				switch acts[0].verb {
				case "install":
					pkgSubCtx = "programs:install"
				case "update":
					pkgSubCtx = "programs:update"
				case "check":
					pkgSubCtx = "programs:check"
				case "remove":
					if acts[0].label == "Skip" {
						pkgSubCtx = "programs:skip"
					} else {
						pkgSubCtx = "programs:remove"
					}
				case "reset":
					pkgSubCtx = "programs:reset"
				}
			}
		}
	}
	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext(pkgSubCtx)
		}
		return nil
	}, pkgSubCtx)

	pkgInstAllDisabled := (!pkgBusy && missingCnt == 0) || offline
	pkgInstAllDisabledRef.Current = pkgInstAllDisabled
	prevPkgInstAllDisabledRef := m.UseRef(c, pkgInstAllDisabled)
	m.UseLayoutEffect(c, func() m.Cleanup {
		becameDisabled := !prevPkgInstAllDisabledRef.Current && pkgInstAllDisabled
		prevPkgInstAllDisabledRef.Current = pkgInstAllDisabled
		if !becameDisabled {
			return nil
		}
		wasFocused := pkgInstAllFocusedRef.Current || installAllTriggeredRef.Current
		pkgInstAllFocusedRef.Current = false
		installAllTriggeredRef.Current = false
		if !wasFocused {
			return nil
		}
		target := "pkg-filter"
		if offline {
			target = "pkg-refresh"
		} else if hasFilteredRef.Current {
			target = "pkg-list"
		} else if !pkgBusy {
			target = "pkg-upd-all"
		}
		if !pkgModalOpen && !pkgModalClosing && appHandle.SetFocus != nil {
			clickGuard.clearOrigin()
			setPendingFocusID("")
			appHandle.SetFocus(target)
		} else {
			setPendingFocusID(target)
		}
		return nil
	}, pkgInstAllDisabled, offline, pkgBusy, len(filteredPrograms) > 0, uiModalOpen, localModal, pkgModalClosing)

	prevPkgOfflineRef := m.UseRef(c, offline)
	m.UseLayoutEffect(c, func() m.Cleanup {
		wentOffline := !prevPkgOfflineRef.Current && offline
		prevPkgOfflineRef.Current = offline
		if !wentOffline {
			return nil
		}
		wasToolbarFocused := pkgToolbarFocusedRef.Current
		pkgToolbarFocusedRef.Current = false
		if !wasToolbarFocused || pkgBusy {
			return nil
		}
		if !pkgModalOpen && !pkgModalClosing && appHandle.SetFocus != nil {
			clickGuard.clearOrigin()
			setPendingFocusID("")
			appHandle.SetFocus("pkg-refresh")
		} else {
			setPendingFocusID("pkg-refresh")
		}
		return nil
	}, offline, pkgBusy, uiModalOpen, localModal, pkgModalClosing)

	executeProgramVerb := func(verb, pname string) {
		if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return
		}
		if p.app.Client() == nil {
			p.app.Notify("error", "Programs", "Not connected to server.")
			return
		}
		if pkgBusy || pname == "" {
			return
		}
		switch verb {
		case "install":
			installPkgs([]string{pname})
		case "update":
			updatePkgs([]string{pname})
		case "check":
			checkPkgs([]string{pname})
		case "remove":
			removePkgs([]string{pname})
		case "reset":
			resetPkgPin(pname)
		}
	}

	triggerProgramAction := func(prog *packagesv1.Program, act progActionSpec) {
		if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return
		}
		if prog == nil || pkgBusy {
			return
		}
		if p.app.Client() == nil {
			p.app.Notify("error", cmp.Or(act.label, "Programs"), "Not connected to server.")
			return
		}
		if act.confirm != "" {
			setPendingPkgConfirm(&pendingPkgAction{
				verb:    act.verb,
				label:   act.label,
				role:    act.role,
				name:    prog.GetName(),
				title:   cmp.Or(state.CleanText(prog.GetTitle()), prog.GetName()),
				confirm: act.confirm,
			})
			return
		}
		executeProgramVerb(act.verb, prog.GetName())
	}

	runProgramPrimary := func(prog *packagesv1.Program) {
		acts := programActionsFor(prog)
		if len(acts) == 0 {
			return
		}
		triggerProgramAction(prog, acts[0])
	}

	runProgramVerbKey := func(prog *packagesv1.Program, wantVerb string) bool {
		for _, act := range programActionsFor(prog) {
			if act.verb == wantVerb {
				triggerProgramAction(prog, act)
				return true
			}
		}
		return false
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	tightVertical := winH <= 26
	pkgFilterPadTop := 1
	pkgToolbarPadTop := 1
	pkgToolbarPadBot := 1
	pkgBodyPadY := 1
	if tightVertical {
		pkgFilterPadTop = 0
		pkgToolbarPadBot = 0
		pkgBodyPadY = 0
	}

	pkgFilterRow := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) {
				pkgFilterFocusedRef.Current = true
				setPkgFilterFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				pkgFilterFocusedRef.Current = false
				setPkgFilterFocused(false)
			},
		}, m.Input(m.InputProps{
			ID:          "pkg-filter",
			Value:       &pkgFilter,
			Placeholder: "Filter programs…",
			Rounded:     m.RadiusNone,
			OnChange:    onPkgFilter,
			OnSubmit: func(string) {
				if len(filteredPrograms) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("pkg-list")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filteredPrograms) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("pkg-list")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if pkgFilter != "" {
						onPkgFilter("")
					} else if len(filteredPrograms) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("pkg-list")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if pkgFilter != "" {
		pkgFilterRow = append(pkgFilterRow, uiBtn("pkg-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			onPkgFilter("")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("pkg-filter")
			}
		}))
	}

	instAllLabel := "Install Missing"
	if contentW < 46 {
		instAllLabel = "Install"
	}
	pkgToolbarWrap := contentW < 54
	pkgToolbarGapX := max(L.GapInline, L.GapTextBtn)
	pkgToolbarStyle := m.NewStyle().WPct(100).H(1+pkgToolbarPadTop+pkgToolbarPadBot).Fixed().Align(m.AlignCenter).GapXY(pkgToolbarGapX, L.GapWrapY).PadTRBL(pkgToolbarPadTop, L.PaneX, pkgToolbarPadBot, L.PaneX).Clip()
	if pkgToolbarWrap {
		pkgToolbarStyle = m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).GapXY(pkgToolbarGapX, L.GapWrapY).WrapItems().PadTRBL(pkgToolbarPadTop, L.PaneX, pkgToolbarPadBot, L.PaneX)
	}
	wrapPkgToolbarBtn := func(btn m.Node) m.Node {
		return m.Box(m.Props{
			Style: m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) {
				pkgToolbarFocusedRef.Current = true
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if !anyUIModalOpen() {
					pkgToolbarFocusedRef.Current = false
				}
			},
		}, btn)
	}
	pkgToolbar := m.HStack(
		m.Box(m.Props{
			Style: m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) {
				pkgInstAllFocusedRef.Current = true
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if !anyUIModalOpen() {
					pkgInstAllFocusedRef.Current = false
					if !pkgInstAllDisabledRef.Current {
						installAllTriggeredRef.Current = false
					}
				}
			},
		}, uiBtnLoading("pkg-inst-all", instAllLabel, m.ButtonSolid, m.RolePrimary, pkgControlsDisabled || missingCnt == 0, pkgBusy && pkgAction == "install-all", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("pkg-inst-all")
			paneFocusedRef.Current.Store(true)
			installAllTriggeredRef.Current = true
			if paneFocusedRef.Current.Load() {
				setPendingFocusID("pkg-inst-all")
			}
			installPkgs(nil)
		})),
		wrapPkgToolbarBtn(uiBtnLoading("pkg-upd-all", "Update", m.ButtonText, m.RoleDefault, pkgControlsDisabled, pkgBusy && pkgAction == "update-all", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("pkg-upd-all")
			paneFocusedRef.Current.Store(true)
			if paneFocusedRef.Current.Load() {
				setPendingFocusID("pkg-upd-all")
			}
			updatePkgs(nil)
		})),
		wrapPkgToolbarBtn(uiBtnLoading("pkg-chk-all", "Check", m.ButtonText, m.RoleDefault, pkgControlsDisabled, pkgBusy && pkgAction == "check-all", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("pkg-chk-all")
			paneFocusedRef.Current.Store(true)
			if paneFocusedRef.Current.Load() {
				setPendingFocusID("pkg-chk-all")
			}
			checkPkgs(nil)
		})),
		wrapPkgToolbarBtn(uiBtnLoading("pkg-ver-all", "Verify", m.ButtonText, m.RoleDefault, pkgControlsDisabled, pkgBusy && pkgAction == "verify", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("pkg-ver-all")
			paneFocusedRef.Current.Store(true)
			if paneFocusedRef.Current.Load() {
				setPendingFocusID("pkg-ver-all")
			}
			verifyPkgs()
		})),
	).Gap(0).Style(pkgToolbarStyle)

	var pkgBanners []m.Node
	if offline && len(programs) > 0 {
		pkgBanners = append(pkgBanners, m.Box(m.Props{
			Key:   "pkg-banner-offline",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 0, L.PaneX),
		}, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
	}
	if !offline && pkgErr != "" {
		pkgBanners = append(pkgBanners, m.Box(m.Props{
			Key:   "pkg-banner-err",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 0, L.PaneX),
		}, m.Text("Failed to load programs: "+pkgErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))))
	}
	if pkgStatus != "" {
		stCol := th.FGSecondary
		switch pkgStatusCol {
		case "success":
			stCol = th.Success
		case "warning":
			stCol = th.Warning
		case "error":
			stCol = th.Error
		case "info":
			stCol = th.Primary
		}
		pkgBanners = append(pkgBanners, m.Box(m.Props{
			Key:   "pkg-banner-status",
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 0, L.PaneX),
		}, m.Text(pkgStatus, m.NewStyle().FGColor(stCol).WrapMode(m.WrapWord))))
	}

	pkgVisRows := max(3, winH-11-pkgFilterPadTop-pkgToolbarPadTop-pkgToolbarPadBot-2*pkgBodyPadY-2*len(pkgBanners))
	pkgScrolls := len(filteredPrograms) > max(1, pkgVisRows/3)
	pkgRowRightPad := max(0, L.PaneX-1)
	if pkgScrolls {
		pkgRowRightPad = L.ScrollGap
	}
	pkgRowLeftPad := max(0, L.PaneX-2)
	pkgSelBG := unfocusedSelBG(th)

	var pkgBody m.Node
	switch {
	case offline && len(programs) == 0:
		pkgBody = m.Box(m.Props{Key: "pkg-body", Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	case !offline && pkgPending && len(programs) == 0:
		pkgBody = m.Box(m.Props{Key: "pkg-body", Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Spinner(m.SpinnerProps{Label: "Loading programs…"}),
		)
	case !offline && pkgErr != "" && len(filteredPrograms) == 0:
		pkgBody = m.Box(m.Props{Key: "pkg-body", Style: m.NewStyle().WPct(100).Grow(1)})
	case !pkgPending && (offline || pkgErr == "") && len(filteredPrograms) == 0:
		emptyMsg := "No managed programs registered."
		if pq != "" {
			emptyMsg = "No programs match the current filter."
		}
		pkgBody = m.Box(m.Props{Key: "pkg-body", Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary)),
		)
	default:
		pkgBody = m.Box(m.Props{
			Key:   "pkg-body",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(pkgBodyPadY, 0, pkgBodyPadY, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				pkgListFocusedRef.Current = true
				setPkgListFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if !anyUIModalOpen() {
					pkgListFocusedRef.Current = false
					setPkgListFocused(false)
				}
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !pkgListFocusedRef.Current || ev.Mod != m.ModNone || len(filteredPrograms) == 0 {
					return
				}
				curProg := filteredPrograms[pkgSelIdx]
				switch {
				case ev.Key == m.KeyEnter:
					ev.StopPropagation()
					ev.PreventDefault()
					runProgramPrimary(curProg)
				case ev.Key == m.KeyRune && (ev.Rune == 'c' || ev.Rune == 'C'):
					if runProgramVerbKey(curProg, "check") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				case ev.Key == m.KeyRune && (ev.Rune == 'u' || ev.Rune == 'U'):
					if runProgramVerbKey(curProg, "update") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				case ev.Key == m.KeyRune && (ev.Rune == 'r' || ev.Rune == 'R'):
					if runProgramVerbKey(curProg, "reset") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				case (ev.Key == m.KeyRune && (ev.Rune == 'x' || ev.Rune == 'X')) || ev.Key == m.KeyDelete:
					if runProgramVerbKey(curProg, "remove") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				}
			},
		}, m.VirtualList(m.VirtualListProps[*packagesv1.Program]{
			ID:         "pkg-list",
			Items:      filteredPrograms,
			Selected:   &pkgSelIdx,
			ItemHeight: 3,
			ItemKey:    func(pr *packagesv1.Program) string { return pr.GetName() },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect:   func(i int, _ *packagesv1.Program) { setPkgSelectedIdx(i) },
			RenderItem: func(prog *packagesv1.Program, idx int, selected, focused bool) m.Node {
				pname := prog.GetName()
				title := cmp.Or(state.CleanText(prog.GetTitle()), pname)
				stLbl, stCol := "Unknown", th.FGSecondary
				switch prog.GetState() {
				case packagesv1.State_STATE_CURRENT:
					stLbl, stCol = "Installed", th.Success
				case packagesv1.State_STATE_OUTDATED:
					stLbl, stCol = "Outdated", th.Warning
				case packagesv1.State_STATE_ABSENT:
					stLbl, stCol = "Missing", th.FGSecondary
				case packagesv1.State_STATE_BROKEN:
					stLbl, stCol = "Broken", th.Error
				case packagesv1.State_STATE_UNSUPPORTED:
					stLbl, stCol = "Unsupported", th.FGSecondary
				}

				actionSpecs := programActionsFor(prog)
				compactChips := len(actionSpecs) >= 3 || contentW < 58
				pActs := make([]m.Node, 0, len(actionSpecs))
				hasInstallBtn := false
				hasCheckBtn := false
				for _, spec := range actionSpecs {
					act := spec
					if act.verb == "install" || act.verb == "update" {
						hasInstallBtn = true
					}
					if act.verb == "check" {
						hasCheckBtn = true
					}
					pActs = append(pActs, keyedNode("pkg-act-"+act.verb, pkgActionChip(act.label, act.role, selected, focused, pkgControlsDisabled, compactChips, func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						paneFocusedRef.Current.Store(true)
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("pkg-list")
						}
						setPkgSelectedIdx(idx)
						triggerProgramAction(prog, act)
					})))
				}

				var metaParts []string
				if prog.GetState() == packagesv1.State_STATE_UNSUPPORTED {
					if unsup := trimMetaPeriod(oneLineSummary(cleanProgramText(prog.GetUnsupported(), false, false))); unsup != "" {
						metaParts = appendMetaUnique(metaParts, unsup)
					}
				}
				if ver := cmp.Or(prog.GetVersion(), prog.GetPinned()); ver != "" {
					metaParts = appendMetaUnique(metaParts, ver)
				}
				if note := trimMetaPeriod(cleanProgramNote(prog.GetNote(), hasInstallBtn, hasCheckBtn)); note != "" {
					metaParts = appendMetaUnique(metaParts, note)
				}
				if feat := trimMetaPeriod(state.CleanText(prog.GetFeature())); feat != "" {
					metaParts = appendMetaUnique(metaParts, feat)
				}
				if about := trimMetaPeriod(oneLineSummary(cleanProgramText(prog.GetAbout(), false, false))); about != "" {
					metaParts = appendMetaUnique(metaParts, about)
				}

				var rowBG m.Color
				var rail m.Node
				bodySt := m.NewStyle().WPct(100).H(2).Fixed().Row().PadTRBL(0, 1, 0, 0)
				if selected && focused {
					rowBG = th.FGHighlightBG
					railSt := m.NewStyle().W(2).H(1).Fixed().FGColor(th.Primary).BGColor(rowBG).NoWrapText()
					rail = m.VStack(m.Text("▎ ", railSt), m.Text("▎ ", railSt)).Gap(0).
						Style(m.NewStyle().W(2).H(2).Fixed().BGColor(rowBG))
					bodySt = bodySt.BGColor(rowBG)
				} else if selected {
					rowBG = pkgSelBG
					railSt := m.NewStyle().W(2).H(1).Fixed().FGColor(th.FGSecondary).BGColor(rowBG).NoWrapText()
					rail = m.VStack(m.Text("▎ ", railSt), m.Text("▎ ", railSt)).Gap(0).
						Style(m.NewStyle().W(2).H(2).Fixed().BGColor(rowBG))
					bodySt = bodySt.BGColor(rowBG)
				} else {
					rail = m.Box(m.Props{Style: m.NewStyle().W(2).H(2).Fixed()})
				}

				titleSt := m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()
				tagFG := stCol
				if selected && focused {
					titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(rowBG).Bold()
					if tagFG == th.FGSecondary {
						tagFG = th.FGHighlight
					} else {
						tagFG = selectedAccentFG(th, tagFG, true)
					}
				} else if selected {
					titleSt = titleSt.FGColor(th.FG).BGColor(rowBG)
					if tagFG == th.FGSecondary {
						tagFG = th.FGSecondaryHover
					} else {
						tagFG = selectedAccentFG(th, tagFG, true)
					}
				}
				tagSt := m.NewStyle().FGColor(tagFG).Bold().NoWrapText().Fixed()
				if rowBG.IsSet() {
					tagSt = tagSt.BGColor(rowBG)
				}
				row1St := m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)
				if rowBG.IsSet() {
					row1St = row1St.BGColor(rowBG)
				}
				row1Parts := []m.Node{
					m.Text(title, titleSt),
					m.Text(stLbl, tagSt),
				}
				if len(pActs) > 0 {
					actsSt := m.NewStyle().H(1).Fixed().Align(m.AlignCenter).Justify(m.JustifyEnd)
					if rowBG.IsSet() {
						actsSt = actsSt.BGColor(rowBG)
					}
					row1Parts = append(row1Parts, m.HStack(pActs...).Gap(L.GapInline).Style(actsSt))
				}
				row1 := m.HStack(row1Parts...).Gap(L.GapInline).Style(row1St)

				var row2 m.Node
				if len(metaParts) > 0 {
					metaSt := m.NewStyle().WPct(100).H(1).Fixed().FGColor(th.FGSecondary).Truncate()
					if selected && focused {
						metaSt = metaSt.FGColor(th.FGHighlight).BGColor(rowBG)
					} else if selected {
						metaSt = metaSt.FGColor(th.FGSecondaryHover).BGColor(rowBG)
					}
					row2 = m.Text(strings.Join(metaParts, " · "), metaSt)
				} else {
					emptySt := m.NewStyle().WPct(100).H(1).Fixed()
					if rowBG.IsSet() {
						emptySt = emptySt.BGColor(rowBG)
					}
					row2 = m.Box(m.Props{Style: emptySt})
				}

				contentSt := m.NewStyle().Grow(1).MinW(0).H(2).Clip()
				if rowBG.IsSet() {
					contentSt = contentSt.BGColor(rowBG)
				}
				itemBlock := m.Box(m.Props{
					Style: m.NewStyle().WPct(100).H(2).Fixed().PadTRBL(0, pkgRowRightPad, 0, pkgRowLeftPad),
				}, m.Box(m.Props{Style: bodySt},
					rail,
					m.VStack(row1, row2).Gap(0).Style(contentSt),
				))
				sepRow := m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed()})
				return m.VStack(itemBlock, sepRow).Gap(0).Style(m.NewStyle().WPct(100).H(3).Fixed())
			},
		}).Key("pkg-list-"+pq))
	}

	var pkgConfirmModal m.Node
	if pendingPkgConfirm != nil {
		act := pendingPkgConfirm
		actionLabel := cmp.Or(act.label, humanLabel(act.verb))
		pkgModalW, pkgHint := confirmModalMetrics(L, win.W, "Cancel", actionLabel)
		confirmFooter := modalFooter(L, th, pkgHint,
			uiBtnAutoFocus("pkg-confirm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() {
				setPendingPkgConfirm(nil)
			}),
			uiBtn("pkg-confirm-ok", actionLabel, m.ButtonSolid, act.role, offline, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setPendingPkgConfirm(nil)
					return
				}
				setPendingPkgConfirm(nil)
				executeProgramVerb(act.verb, act.name)
			}),
		)
		pkgConfirmModal = keyedNode("pkg-confirm-modal", uiModal(
			true,
			actionLabel+" "+act.title+"?",
			"",
			pkgModalW,
			win.W,
			win.H,
			confirmFooter,
			func() { setPendingPkgConfirm(nil) },
			m.Text(act.confirm, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		))
	}

	pkgFilterPadLeft := max(0, L.PaneX-1)
	pkgBodyCols := []m.Node{
		m.HStack(pkgFilterRow...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(pkgFilterPadTop, L.PaneX, 0, pkgFilterPadLeft)).Key("pkg-filter-row"),
		pkgToolbar.Key("pkg-toolbar"),
		m.Divider().Key("pkg-div"),
	}
	pkgBodyCols = append(pkgBodyCols, pkgBanners...)
	pkgBodyCols = append(pkgBodyCols, pkgBody)

	var hdrRight m.Node = refreshBtn("pkg-refresh", "Refresh", func() { reloadPkgs(true) })
	if offline {
		hdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("pkg-refresh", "Refresh", func() { reloadPkgs(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				paneFocusedRef.Current.Store(true)
				focusPromRef.Current.onFocusCapture(ev)
				if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
					setPendingFocusID("")
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				focusPromRef.Current.onBlurOutside(ev)
				clickGuard.onBlurOutside(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
						clickGuard.clearOrigin()
						setPendingFocusID("")
					}
				}
			},
		},
			paneHeader(L, th, paneTitleText(th, pkgTitle), hdrRight),
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
			}, pkgBodyCols...),
		),
		pkgConfirmModal,
	)
})

// isDaemonBusyRefusal reports whether a Stop or Restart refusal specifically means active server
// work would be interrupted (LiveWork), rather than ServerUnmanaged, ServiceAbsent, or a conflict.
func isDaemonBusyRefusal(err error) bool {
	if err == nil {
		return false
	}
	if r, ok := icebath.RefusalOf(err); ok {
		if r.Code != connect.CodeFailedPrecondition {
			return false
		}
		if r.Marked("live_work") {
			return true
		}
		msg := strings.ToLower(state.CleanText(r.Message))
		return strings.Contains(msg, "would interrupt its work under way") ||
			(strings.Contains(msg, "would interrupt") && strings.Contains(msg, "which interrupts it"))
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		return false
	}
	msg := strings.ToLower(state.ErrorMessage(err))
	return strings.Contains(msg, "would interrupt its work under way") ||
		(strings.Contains(msg, "would interrupt") && strings.Contains(msg, "which interrupts it"))
}

// Service (DaemonService: Report, Install, Start, Stop, Restart, Remove)
var sysServiceComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type pendingDaemonInterrupt struct {
		action string
		title  string
		reason string
	}

	type sysDaemonState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		rep            *installv1.ReportResponse
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		action         string
		interrupt      *pendingDaemonInterrupt
		pendingFocus   string
	}

	daemonState, updateDaemonState := m.UseUpdater(c, sysDaemonState{})
	daemonRep := daemonState.rep
	daemonLoading := daemonState.loading
	daemonLoaded := daemonState.loaded
	daemonRollbackResync := daemonState.rollbackResync
	daemonErr := daemonState.err
	daemonAction := daemonState.action
	daemonBusy := daemonAction != ""
	confirmDaemonRemove, setConfirmDaemonRemove := m.UseState(c, false)
	daemonInterrupt := daemonState.interrupt
	pendingFocus := daemonState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	localModal := confirmDaemonRemove || daemonInterrupt != nil
	setPendingFocus := func(id string) {
		updateDaemonState(func(prev sysDaemonState) sysDaemonState {
			prev.pendingFocus = id
			return prev
		})
	}
	setDaemonInterrupt := func(in *pendingDaemonInterrupt) {
		updateDaemonState(func(prev sysDaemonState) sysDaemonState {
			prev.interrupt = in
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	daemonRemoteHost := daemonRep != nil && !daemonRep.GetHere()

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
		}
	}, m.OnMount)

	primaryFocusTarget := func() string {
		if !offline && daemonRep != nil && !daemonRemoteHost && daemonErr == "" && !daemonBusy {
			u := daemonRep.GetUnit()
			if u != nil && u.GetName() != "" {
				st := cmp.Or(u.GetState(), daemonRep.GetRuntime().GetState(), "installed")
				if strings.EqualFold(st, "active") || strings.EqualFold(st, "running") {
					return "svc-restart"
				}
				return "svc-start"
			}
			if daemonRep.GetAvailable() && state.CleanText(daemonRep.GetManagedBy()) == "" {
				return "svc-install"
			}
		}
		return "svc-refresh"
	}

	daemonInitialPending := !daemonLoaded && daemonRep == nil && daemonErr == "" && !offline
	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || localModal || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if daemonInitialPending {
				prom.pending = true
				prom.autoFallbackID = "svc-refresh"
				appHandle.SetFocus("svc-refresh")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(primaryFocusTarget())
			return nil
		}
		if prom.pending && !daemonInitialPending {
			prom.cancel()
			appHandle.SetFocus(primaryFocusTarget())
		}
		return nil
	}, p.focusSeq, offline, daemonInitialPending, daemonLoaded, daemonRep, daemonBusy, uiModalOpen, localModal)

	loadDaemon := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateDaemonState(func(prev sysDaemonState) sysDaemonState {
					if prev.gen != gen || prev.seq > seq {
						return prev
					}
					if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateDaemonState(func(prev sysDaemonState) sysDaemonState {
						if prev.gen != gen || prev.seq > seq {
							return prev
						}
						if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			updateDaemonState(func(prev sysDaemonState) sysDaemonState {
				if prev.gen != gen || prev.seq > seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.seq = seq
						prev.rollbackResync = true
					}
					return prev
				}
				prev.seq = seq
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Background Service", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updateDaemonState(func(prev sysDaemonState) sysDaemonState {
			if prev.gen != gen || prev.seq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.seq = seq
					prev.rollbackResync = true
				}
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.rollbackResync = false
			prev.err = ""
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if committed || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
					return
				}
				updateDaemonState(func(prev sysDaemonState) sysDaemonState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				})
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := installv1connect.NewDaemonServiceClient(cli.Conn()).Report(ctx, &installv1.ReportRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "__svc_primary__"
				}
				committed = true
				updateDaemonState(func(prev sysDaemonState) sysDaemonState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.err = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			committed = true
			updateDaemonState(func(prev sysDaemonState) sysDaemonState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.err = ""
				prev.rep = r
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		hadModal := confirmDaemonRemove || daemonInterrupt != nil
		wasFocused := paneFocusedRef.Current.Load()
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		setConfirmDaemonRemove(false)
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			if wasFocused || hadModal {
				if isOfflineNow {
					nextPendingFocus = "svc-refresh"
				} else {
					nextPendingFocus = "__svc_primary__"
				}
			}
		} else if linkChanged && isOfflineNow && (wasFocused || hadModal) {
			nextPendingFocus = "svc-refresh"
		} else if linkChanged && hadModal && wasFocused {
			nextPendingFocus = "__svc_primary__"
		}
		updateDaemonState(func(prev sysDaemonState) sysDaemonState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.action = ""
			next.interrupt = nil
			next.rollbackResync = false
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.rep = nil
				next.loading = false
				next.loaded = false
				next.err = ""
			}
			return next
		})
		loadDaemon(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !daemonState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !daemonState.loaded || daemonState.rollbackResync || (rollbackChanged && daemonState.loading) {
			if daemonState.rollbackResync {
				gen := genRef.Current.Load()
				updateDaemonState(func(prev sysDaemonState) sysDaemonState {
					if prev.gen != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			loadDaemon(false)
		}
		return nil
	}, rollbackSeq, daemonState.rollbackResync)

	svcModalOpen := uiModalOpen || anyUIModalOpen() || localModal
	svcModalClosing, svcPostModalTick := useSysModalCloseDelay(c, svcModalOpen)
	useSysOfflineRefreshFocus(c, offline, svcModalOpen || svcModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "svc-refresh")
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || svcModalOpen || svcModalClosing || pendingFocus == "" || daemonBusy || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "svc-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("svc-refresh")
			}
			return nil
		}
		if daemonRollbackResync || daemonLoading {
			return nil
		}
		if daemonRemoteHost {
			target = "svc-refresh"
		} else if target == "__svc_primary__" {
			target = primaryFocusTarget()
		} else if target == "svc-stop" || target == "svc-restart" {
			running := false
			if daemonRep != nil && daemonErr == "" {
				if u := daemonRep.GetUnit(); u != nil && u.GetName() != "" {
					st := cmp.Or(u.GetState(), daemonRep.GetRuntime().GetState(), "installed")
					running = strings.EqualFold(st, "active") || strings.EqualFold(st, "running")
				}
			}
			if !running {
				target = primaryFocusTarget()
			}
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, daemonBusy, daemonLoading, daemonRollbackResync, daemonRep, daemonErr, uiModalOpen, localModal, scopePendingReset, svcModalClosing, svcPostModalTick)

	runDaemonAction := func(actionKey, title string, fn func(context.Context, installv1connect.DaemonServiceClient) error) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", title, "Not connected to server.")
			return
		}
		if daemonBusy {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		updateDaemonState(func(prev sysDaemonState) sysDaemonState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var dseq uint64
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := dseq != 0 && seqRef.Current.Load() == dseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateDaemonState(func(prev sysDaemonState) sysDaemonState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
									prev.pendingFocus = "__svc_primary__"
								}
								changed = true
							}
							if listMatch && prev.seq <= dseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
			defer cancel()
			svc := installv1connect.NewDaemonServiceClient(cli.Conn())
			if err := fn(ctx, svc); err != nil {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
					return
				}
				p.app.Notify("error", title, rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			p.app.Notify("success", "Background Service", title+" completed.")
			dseq = seqRef.Current.Add(1)
			repCtx, repCancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			r, rerr := svc.Report(repCtx, &installv1.ReportRequest{})
			repCancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			wantFocus := ""
			if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				wantFocus = "__svc_primary__"
			}
			dseqMatch := seqRef.Current.Load() == dseq
			if dseqMatch {
				errMsg := ""
				if rerr != nil {
					errMsg = rewriteSlashFindingText(state.ErrorMessage(rerr), nil)
				}
				committed = true
				updateDaemonState(func(prev sysDaemonState) sysDaemonState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.actSeq == actSeq {
							next.action = ""
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() && next.pendingFocus == "" {
								next.pendingFocus = "__svc_primary__"
							}
						}
						if prev.seq <= dseq {
							next.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							next.rollbackResync = true
						}
						return next
					}
					if prev.actSeq == actSeq {
						next.action = ""
						if wantFocus != "" {
							next.pendingFocus = wantFocus
						}
					}
					if prev.seq <= dseq {
						next.seq = dseq
						next.loading = false
						next.loaded = true
						next.rollbackResync = false
						if rerr != nil {
							next.err = errMsg
						} else {
							next.err = ""
							next.rep = r
						}
					}
					return next
				})
				return
			}
			committed = true
			updateDaemonState(func(prev sysDaemonState) sysDaemonState {
				if prev.gen != gen || prev.actSeq != actSeq {
					return prev
				}
				prev.action = ""
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
						if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
							prev.pendingFocus = "__svc_primary__"
						}
					}
					return prev
				}
				if wantFocus != "" {
					prev.pendingFocus = wantFocus
				}
				return prev
			})
		}()
	}

	runDaemonStopOrRestart := func(action string, interrupt bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		title := "Restart service"
		if action == "stop" {
			title = "Stop service"
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", title, "Not connected to server.")
			return
		}
		if daemonBusy {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		initFocus := ""
		if paneFocusedRef.Current.Load() {
			if action == "stop" {
				initFocus = "svc-stop"
			} else {
				initFocus = "svc-restart"
			}
		}
		updateDaemonState(func(prev sysDaemonState) sysDaemonState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = action
			if initFocus != "" {
				prev.pendingFocus = initFocus
			}
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var dseq uint64
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := dseq != 0 && seqRef.Current.Load() == dseq
					rollbackAbort := !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq)
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateDaemonState(func(prev sysDaemonState) sysDaemonState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() {
									if rollbackAbort || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
										prev.pendingFocus = "__svc_primary__"
									} else if prev.pendingFocus == "" {
										prev.pendingFocus = "__svc_primary__"
									}
								}
								changed = true
							}
							if listMatch && prev.seq <= dseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
			defer cancel()
			svc := installv1connect.NewDaemonServiceClient(cli.Conn())
			var err error
			if action == "stop" {
				_, err = svc.Stop(ctx, &installv1.StopRequest{Interrupt: interrupt})
			} else {
				_, err = svc.Restart(ctx, &installv1.RestartRequest{Interrupt: interrupt})
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if err == nil && !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if err != nil {
				if !interrupt && isDaemonBusyRefusal(err) {
					intr := &pendingDaemonInterrupt{
						action: action,
						title:  title,
						reason: rewriteSlashFindingText(state.ErrorMessage(err), nil),
					}
					committed = true
					updateDaemonState(func(prev sysDaemonState) sysDaemonState {
						if prev.gen != gen || prev.actSeq != actSeq {
							return prev
						}
						prev.action = ""
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								if paneFocusedRef.Current.Load() {
									prev.pendingFocus = "__svc_primary__"
								}
							}
							return prev
						}
						prev.interrupt = intr
						return prev
					})
					return
				}
				p.app.Notify("error", title, rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			p.app.Notify("success", "Background Service", title+" completed.")
			dseq = seqRef.Current.Add(1)
			repCtx, repCancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			r, rerr := svc.Report(repCtx, &installv1.ReportRequest{})
			repCancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			swapped := action == "stop"
			if !swapped && r != nil {
				st := cmp.Or(r.GetUnit().GetState(), r.GetRuntime().GetState(), "installed")
				swapped = !strings.EqualFold(st, "active") && !strings.EqualFold(st, "running")
			}
			dseqMatch := seqRef.Current.Load() == dseq
			wantFocus := ""
			if (swapped || (dseqMatch && rerr != nil)) && actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				wantFocus = "__svc_primary__"
			}
			if dseqMatch {
				errMsg := ""
				if rerr != nil {
					errMsg = rewriteSlashFindingText(state.ErrorMessage(rerr), nil)
				}
				committed = true
				updateDaemonState(func(prev sysDaemonState) sysDaemonState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.actSeq == actSeq {
							next.action = ""
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() {
								next.pendingFocus = "__svc_primary__"
							}
						}
						if prev.seq <= dseq {
							next.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							next.rollbackResync = true
						}
						return next
					}
					if prev.actSeq == actSeq {
						next.action = ""
						if wantFocus != "" {
							next.pendingFocus = wantFocus
						}
					}
					if prev.seq <= dseq {
						next.seq = dseq
						next.loading = false
						next.loaded = true
						next.rollbackResync = false
						if rerr != nil {
							next.err = errMsg
						} else {
							next.err = ""
							next.rep = r
						}
					}
					return next
				})
				return
			}
			committed = true
			updateDaemonState(func(prev sysDaemonState) sysDaemonState {
				if prev.gen != gen || prev.actSeq != actSeq {
					return prev
				}
				prev.action = ""
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
						if paneFocusedRef.Current.Load() {
							prev.pendingFocus = "__svc_primary__"
						}
					}
					return prev
				}
				if wantFocus != "" {
					prev.pendingFocus = wantFocus
				}
				return prev
			})
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)

	daemonControlsDisabled := daemonBusy || offline || daemonRemoteHost
	daemonPending := daemonLoading || daemonInitialPending
	daemonTagLbl, daemonTagCol := "Checking", th.FGSecondary
	daemonInstalled := false
	var daemonUnitName string
	var daemonWorking string
	var daemonBtns []m.Node
	var daemonBtnWidths []int
	var daemonDetail string
	var daemonMetaRows []struct{ k, v string }

	if !offline && daemonErr != "" {
		daemonTagLbl, daemonTagCol = "Unavailable", th.Error
		daemonDetail = daemonErr
	} else if daemonRep != nil {
		daemonWorking = state.CleanText(daemonRep.GetWorking())
		u := daemonRep.GetUnit()
		daemonInstalled = u != nil && u.GetName() != ""
		managedBy := state.CleanText(daemonRep.GetManagedBy())
		switch {
		case daemonInstalled:
			daemonUnitName = u.GetName()
			st := cmp.Or(u.GetState(), daemonRep.GetRuntime().GetState(), "installed")
			daemonTagLbl = humanLabel(st)
			daemonRunning := strings.EqualFold(st, "active") || strings.EqualFold(st, "running")
			if daemonRunning {
				daemonTagCol = th.Success
			} else {
				daemonTagCol = th.Warning
			}
			if managedBy != "" {
				daemonMetaRows = append(daemonMetaRows, struct{ k, v string }{"Manager", managedBy})
			} else if b := state.CleanText(daemonRep.GetBackend()); b != "" {
				daemonMetaRows = append(daemonMetaRows, struct{ k, v string }{"Manager", b})
			}
			daemonMetaRows = append(daemonMetaRows, struct{ k, v string }{"Unit", u.GetName()})
			if addr := state.CleanText(daemonRep.GetRuntime().GetAddress()); addr != "" {
				daemonMetaRows = append(daemonMetaRows, struct{ k, v string }{"Address", addr})
			}
			if daemonRunning {
				restartW := m.StringWidth("Restart") + 4
				if daemonAction == "restart" {
					restartW += 2
				}
				stopW := m.StringWidth("Stop") + 4
				if daemonAction == "stop" {
					stopW += 2
				}
				daemonBtnWidths = append(daemonBtnWidths, restartW, stopW)
				daemonBtns = append(daemonBtns,
					keyedNode("svc-restart", uiBtnLoading("svc-restart", "Restart", m.ButtonFlat, m.RolePrimary, daemonControlsDisabled, daemonAction == "restart", func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						clickGuard.markClickOrigin("svc-restart")
						runDaemonStopOrRestart("restart", false)
					})),
					keyedNode("svc-stop", uiBtnLoading("svc-stop", "Stop", m.ButtonFlat, m.RoleDanger, daemonControlsDisabled, daemonAction == "stop", func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						clickGuard.markClickOrigin("svc-stop")
						runDaemonStopOrRestart("stop", false)
					})),
				)
			} else {
				startW := m.StringWidth("Start") + 4
				if daemonAction == "start" {
					startW += 2
				}
				daemonBtnWidths = append(daemonBtnWidths, startW)
				daemonBtns = append(daemonBtns,
					keyedNode("svc-start", uiBtnLoading("svc-start", "Start", m.ButtonSolid, m.RolePrimary, daemonControlsDisabled, daemonAction == "start", func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						clickGuard.markClickOrigin("svc-start")
						runDaemonAction("start", "Start service", func(ctx context.Context, svc installv1connect.DaemonServiceClient) error {
							_, err := svc.Start(ctx, &installv1.StartRequest{})
							return err
						})
					})),
				)
			}
			if u.GetOwned() && managedBy == "" {
				uninstW := m.StringWidth("Uninstall")
				if daemonAction == "uninstall" {
					uninstW += 2
				}
				daemonBtnWidths = append(daemonBtnWidths, uninstW)
				daemonBtns = append(daemonBtns, keyedNode("svc-uninstall", uiBtnLoading("svc-uninstall", "Uninstall", m.ButtonText, m.RoleDanger, daemonControlsDisabled, daemonAction == "uninstall", func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if p.app.Client() == nil {
						p.app.Notify("error", "Uninstall service", "Not connected to server.")
						return
					}
					clickGuard.markClickOrigin("svc-uninstall")
					setConfirmDaemonRemove(true)
				})))
			}
		case daemonRep.GetAvailable() && managedBy == "":
			daemonTagLbl, daemonTagCol = "Not installed", th.FGSecondary
			if b := state.CleanText(daemonRep.GetBackend()); b != "" {
				daemonMetaRows = append(daemonMetaRows, struct{ k, v string }{"Manager", b})
			}
			daemonDetail = "Install icebath as a managed background daemon so it starts automatically and stays running between sessions."
			instW := m.StringWidth("Install Service") + 4
			if daemonAction == "install" {
				instW += 2
			}
			daemonBtnWidths = append(daemonBtnWidths, instW)
			daemonBtns = append(daemonBtns, keyedNode("svc-install", uiBtnLoading("svc-install", "Install Service", m.ButtonSolid, m.RolePrimary, daemonControlsDisabled, daemonAction == "install", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				clickGuard.markClickOrigin("svc-install")
				runDaemonAction("install", "Install service", func(ctx context.Context, svc installv1connect.DaemonServiceClient) error {
					_, err := svc.Install(ctx, &installv1.InstallRequest{Start: true})
					return err
				})
			})))
		default:
			if managedBy != "" {
				daemonTagLbl, daemonTagCol = "Managed", th.FGSecondary
				daemonDetail = "Managed by " + managedBy + "."
			} else {
				daemonTagLbl, daemonTagCol = "Unavailable", th.FGSecondary
				daemonDetail = cmp.Or(rewriteSlashFindingText(daemonRep.GetUnavailable(), nil), rewriteSlashFindingText(daemonRep.GetRefusal(), nil), "No background service manager detected.")
			}
		}
	} else if !daemonPending && !offline {
		daemonTagLbl, daemonTagCol = "Unavailable", th.FGSecondary
		daemonDetail = "No background service status available."
	}
	if offline {
		daemonTagLbl, daemonTagCol = "Disconnected", th.FGSecondary
		if daemonRep == nil {
			daemonDetail = "Not connected to server."
		}
	}

	var statusBody []m.Node
	estH := 2*padY + 2
	if !offline && daemonRep == nil && daemonErr == "" && daemonPending {
		statusBody = append(statusBody, m.Spinner(m.SpinnerProps{Label: "Checking service manager…"}).Key("svc-spinner"))
		estH++
	}
	if len(daemonMetaRows) > 0 {
		for idx, kv := range daemonMetaRows {
			statusBody = append(statusBody, m.HStack(
				m.Text(kv.k, m.NewStyle().W(L.StatusLabelW).Fixed().FGColor(th.FGSecondary).NoWrapText()),
				m.Text(kv.v, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key(fmt.Sprintf("svc-kv-%d", idx)))
			estH += max(1, settingsWrappedLines(kv.v, max(12, contentW-L.StatusLabelW-L.GapInline)))
		}
	}
	if daemonDetail != "" {
		detCol := th.FGSecondary
		if !offline && daemonErr != "" {
			detCol = th.Error
		}
		detSt := m.NewStyle().FGColor(detCol).WrapMode(m.WrapWord)
		if len(daemonMetaRows) > 0 {
			detSt = detSt.PadTRBL(1, 0, 0, 0)
			estH++
		}
		statusBody = append(statusBody, m.Text(daemonDetail, detSt).Key("svc-detail"))
		estH += settingsWrappedLines(daemonDetail, contentW)
	}
	if offline && daemonRep != nil {
		offlineMsg := "Not connected to server."
		offSt := m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)
		if len(statusBody) > 0 {
			offSt = offSt.PadTRBL(1, 0, 0, 0)
			estH++
		}
		statusBody = append(statusBody, m.Text(offlineMsg, offSt).Key("svc-offline"))
		estH += settingsWrappedLines(offlineMsg, contentW)
	}
	if daemonRemoteHost {
		hostMsg := "The background service can only be changed from the computer running it."
		hostSt := m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)
		if len(statusBody) > 0 {
			hostSt = hostSt.PadTRBL(1, 0, 0, 0)
			estH++
		}
		statusBody = append(statusBody, m.Text(hostMsg, hostSt).Key("svc-remote"))
		estH += settingsWrappedLines(hostMsg, contentW)
	}
	if daemonWorking != "" {
		workLine := "Active work: " + daemonWorking
		statusBody = append(statusBody, m.Box(m.Props{Key: "svc-working", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text(workLine, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)),
		))
		estH += 1 + settingsWrappedLines(workLine, contentW)
	}
	if len(daemonBtns) > 0 {
		btnGap := max(L.GapInline, L.GapTextBtn)
		statusBody = append(statusBody, m.Box(m.Props{Key: "svc-actions", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.HStack(daemonBtns...).Gap(0).Style(
				m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(btnGap, L.GapWrapY).WrapItems(),
			),
		))
		btnLines := settingsWrapRowLines(daemonBtnWidths, btnGap, contentW)
		estH += 1 + btnLines + max(0, btnLines-1)*L.GapWrapY
	}

	nodes := []m.Node{
		editorialSection(L, microLabel(th, "Background Service"), statusBody...),
	}
	scrolls := estH > availH

	var daemonRemoveModal m.Node
	if confirmDaemonRemove {
		rmModalW, rmHint := confirmModalMetrics(L, win.W, "Cancel", "Uninstall")
		rmFooter := modalFooter(L, th, rmHint,
			uiBtnAutoFocus("svc-rm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirmDaemonRemove(false) }),
			uiBtn("svc-rm-confirm", "Uninstall", m.ButtonSolid, m.RoleDanger, false, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setConfirmDaemonRemove(false)
					return
				}
				paneFocusedRef.Current.Store(true)
				setConfirmDaemonRemove(false)
				runDaemonAction("uninstall", "Uninstall service", func(ctx context.Context, svc installv1connect.DaemonServiceClient) error {
					_, err := svc.Remove(ctx, &installv1.RemoveRequest{})
					return err
				})
			}),
		)
		unitDesc := cmp.Or(daemonUnitName, "the background service")
		daemonRemoveModal = keyedNode("svc-remove-modal", uiModal(
			true,
			"Uninstall background service?",
			"",
			rmModalW,
			win.W,
			win.H,
			rmFooter,
			func() { setConfirmDaemonRemove(false) },
			m.Text("This stops "+unitDesc+" and removes the service definition written by icebath.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		))
	}

	var daemonInterruptModal m.Node
	if daemonInterrupt != nil {
		pend := *daemonInterrupt
		confirmLbl := "Interrupt and Restart"
		if pend.action == "stop" {
			confirmLbl = "Interrupt and Stop"
		}
		intBody := []m.Node{
			m.Text(pend.reason, m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)),
		}
		if daemonWorking != "" && !strings.Contains(pend.reason, daemonWorking) {
			intBody = append(intBody, m.Text("Active work: "+daemonWorking, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))
		}
		closeInterrupt := func() {
			opener := "svc-restart"
			if pend.action == "stop" {
				opener = "svc-stop"
			}
			paneFocusedRef.Current.Store(true)
			updateDaemonState(func(prev sysDaemonState) sysDaemonState {
				prev.pendingFocus = opener
				prev.interrupt = nil
				return prev
			})
		}
		intModalW, intHint := confirmModalMetrics(L, win.W, "Cancel", confirmLbl)
		intFooter := modalFooter(L, th, intHint,
			uiBtnAutoFocus("svc-int-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeInterrupt),
			uiBtn("svc-int-confirm", confirmLbl, m.ButtonSolid, m.RoleDanger, daemonBusy, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setDaemonInterrupt(nil)
					return
				}
				paneFocusedRef.Current.Store(true)
				act := pend.action
				setDaemonInterrupt(nil)
				runDaemonStopOrRestart(act, true)
			}),
		)
		daemonInterruptModal = keyedNode("svc-interrupt-modal", uiModal(
			true,
			pend.title+" while busy?",
			"",
			intModalW,
			win.W,
			win.H,
			intFooter,
			closeInterrupt,
			intBody...,
		))
	}

	hdrRight := m.HStack(
		statusTag(th, daemonTagLbl, daemonTagCol),
		m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
		refreshBtn("svc-refresh", "Refresh", func() { loadDaemon(true) }),
	).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	svcScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, svcScrollRef, p.profile, profileSwitchSeq)
	svcScrollRescue := useSysScrollFocusRescue(c, "svc-scroll", scrolls, primaryFocusTarget)

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				svcScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
				focusPromRef.Current.onFocusCapture(ev)
				if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
					setPendingFocus("")
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				svcScrollRescue.onBlurCapture(ev)
				focusPromRef.Current.onBlurOutside(ev)
				clickGuard.onBlurOutside(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
						clickGuard.clearOrigin()
						setPendingFocus("")
					}
				}
			},
		},
			paneHeader(L, th, paneTitleText(th, "Service"), hdrRight),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("svc-scroll", scrolls),
				Focusable: scrolls,
				HandleRef: svcScrollRef,
				Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
		),
		daemonRemoveModal,
		daemonInterruptModal,
	)
})

// Updates (UpdateService: Status, Check, Apply)
var sysUpdatesComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysUpdatesState struct {
		gen             uint64
		seq             uint64
		actSeq          uint64
		status          *updatev1.StatusResponse
		loading         bool
		loaded          bool
		rollbackResync  bool
		err             string
		checking        bool
		applying        bool
		applyStatus     string
		confirmQuestion string
		pendingFocus    string
	}

	updState, updateUpdState := m.UseUpdater(c, sysUpdatesState{})
	updStatus := updState.status
	updLoading := updState.loading
	updLoaded := updState.loaded
	updRollbackResync := updState.rollbackResync
	updErr := updState.err
	updChecking := updState.checking
	updApplying := updState.applying
	updApplyStatus := updState.applyStatus
	updConfirmQuestion := updState.confirmQuestion
	pendingFocus := updState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	localModal := updConfirmQuestion != ""
	setPendingFocus := func(id string) {
		updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
			prev.pendingFocus = id
			return prev
		})
	}
	setUpdConfirmQuestion := func(q string) {
		updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
			prev.confirmQuestion = q
			return prev
		})
	}

	updCancelRef := m.UseRef(c, &streamCancelBox{})
	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	clickGuard := useSysClickFocusGuard(c)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
			actSeqRef.Current.Add(1)
			updCancelRef.Current.stop()
		}
	}, m.OnMount)

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || localModal || appHandle.SetFocus == nil {
			return nil
		}
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		lastFocusSeqRef.Current = p.focusSeq
		if !offline && !updChecking && !updApplying {
			appHandle.SetFocus("upd-check-btn")
		} else {
			appHandle.SetFocus("upd-refresh")
		}
		return nil
	}, p.focusSeq, offline, updChecking, updApplying, uiModalOpen, localModal)

	loadUpdate := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.seq > seq {
						return prev
					}
					if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
						if prev.gen != gen || prev.seq > seq {
							return prev
						}
						if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
				if prev.gen != gen || prev.seq > seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.seq = seq
						prev.rollbackResync = true
					}
					return prev
				}
				prev.seq = seq
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Updates", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
			if prev.gen != gen || prev.seq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.seq = seq
					prev.rollbackResync = true
				}
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.rollbackResync = false
			prev.err = ""
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if committed || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
					return
				}
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				})
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := updatev1connect.NewUpdateServiceClient(cli.Conn()).Status(ctx, &updatev1.StatusRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "upd-check-btn"
				}
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.err = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			committed = true
			updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.err = ""
				prev.status = r
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		hadModal := updConfirmQuestion != ""
		wasFocused := paneFocusedRef.Current.Load()
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		updCancelRef.Current.stop()
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			if wasFocused || hadModal {
				if isOfflineNow {
					nextPendingFocus = "upd-refresh"
				} else {
					nextPendingFocus = "upd-check-btn"
				}
			}
		} else if linkChanged && isOfflineNow && (wasFocused || hadModal) {
			nextPendingFocus = "upd-refresh"
		} else if linkChanged && hadModal && wasFocused {
			nextPendingFocus = "upd-check-btn"
		}
		updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.checking = false
			next.applying = false
			next.applyStatus = ""
			next.confirmQuestion = ""
			next.rollbackResync = false
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.status = nil
				next.loading = false
				next.loaded = false
				next.err = ""
			}
			return next
		})
		loadUpdate(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !updState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !updState.loaded || updState.rollbackResync || (rollbackChanged && updState.loading) {
			if updState.rollbackResync {
				gen := genRef.Current.Load()
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			loadUpdate(false)
		}
		return nil
	}, rollbackSeq, updState.rollbackResync)

	checkUpdates := func() {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Updates", "Not connected to server.")
			return
		}
		if updChecking || updApplying {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		paneFocusedRef.Current.Store(true)
		updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.checking = true
			prev.pendingFocus = "upd-check-btn"
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.checking = false
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
			defer cancel()
			svc := updatev1connect.NewUpdateServiceClient(cli.Conn())
			r, err := svc.Check(ctx, &updatev1.CheckRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if err == nil && !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if err != nil {
				p.app.Notify("error", "Updates", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			msg := "Checked for updates."
			if r != nil && r.GetOffer() != nil {
				off := r.GetOffer()
				if off.GetNewer() && off.GetVersion() != "" {
					msg = "Update available: " + off.GetVersion()
				} else if said := cmp.Or(rewriteSlashFindingText(off.GetSaid(), nil), rewriteSlashFindingText(off.GetWaits(), nil)); said != "" {
					msg = said
				} else {
					msg = "Already up to date."
				}
			}
			p.app.Notify("info", "Updates", msg)
			rseq = seqRef.Current.Add(1)
			sctx, scancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			nextStatus, serr := svc.Status(sctx, &updatev1.StatusRequest{})
			scancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.checking = false
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					return prev
				})
				return
			}
			if serr == nil {
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.checking = false
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.err = ""
						prev.status = nextStatus
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
			} else {
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.checking = false
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					loadUpdate(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						return prev
					})
				}
			}
		}()
	}

	applyUpdate := func(yes bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			setUpdConfirmQuestion("")
			return
		}
		cli := p.app.Client()
		if cli == nil {
			setUpdConfirmQuestion("")
			p.app.Notify("error", "Updates", "Not connected to server.")
			return
		}
		if updChecking || updApplying {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 5*time.Minute)
		updCancelRef.Current.replace(cancel)
		updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.applying = true
			prev.confirmQuestion = ""
			prev.applyStatus = "Applying update…"
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.applying = false
								prev.applyStatus = ""
								if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
									prev.pendingFocus = "upd-check-btn"
								}
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			svc := updatev1connect.NewUpdateServiceClient(cli.Conn())
			stream, err := svc.Apply(ctx, &updatev1.ApplyRequest{
				Options: &updatev1.Options{Yes: yes},
			})
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					return
				}
				msg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "upd-apply-btn"
				}
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.applyStatus = ""
						prev.applying = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "upd-check-btn"
							}
						}
						return prev
					}
					prev.applyStatus = msg
					prev.applying = false
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				p.app.Notify("error", "Updates", msg)
				return
			}
			defer func() { _ = stream.Close() }()
			var receipt *updatev1.Receipt
			var question string
			for {
				ev, rerr := stream.Receive()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						abortedAfterMutate = true
					}
					return
				}
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						msg := rewriteSlashFindingText(state.ErrorMessage(rerr), nil)
						updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
							if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								return prev
							}
							prev.applyStatus = msg
							return prev
						})
						p.app.Notify("error", "Updates", msg)
					}
					break
				}
				switch {
				case ev.GetStatus() != "":
					stMsg := rewriteSlashFindingText(ev.GetStatus(), nil)
					updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						prev.applyStatus = stMsg
						return prev
					})
				case ev.GetLine() != "":
					lineMsg := rewriteSlashFindingText(ev.GetLine(), nil)
					updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						prev.applyStatus = lineMsg
						return prev
					})
				case ev.GetQuestion() != "":
					question = rewriteSlashFindingText(ev.GetQuestion(), nil)
				case ev.GetReceipt() != nil:
					receipt = ev.GetReceipt()
				}
			}
			if ctx.Err() == context.Canceled || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if question != "" {
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.applyStatus = ""
					prev.applying = false
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "upd-check-btn"
							}
						}
						return prev
					}
					prev.confirmQuestion = question
					return prev
				})
				return
			}
			finalStatus := ""
			hasFinalStatus := false
			if receipt != nil {
				out := strings.ToLower(strings.TrimSpace(receipt.GetOutcome()))
				reason := rewriteSlashFindingText(receipt.GetReason(), nil)
				switch out {
				case "success", "current":
					finalStatus = cmp.Or(reason, "Update applied.")
					hasFinalStatus = true
					p.app.Notify("success", "Updates", finalStatus)
				case "partial", "held":
					finalStatus = cmp.Or(reason, "Update "+out+".")
					hasFinalStatus = true
					p.app.Notify("warning", "Updates", finalStatus)
				default:
					finalStatus = cmp.Or(reason, "Update "+cmp.Or(out, "failed")+".")
					hasFinalStatus = true
					p.app.Notify("error", "Updates", finalStatus)
				}
			}
			wantFocus := ""
			if paneFocusedRef.Current.Load() {
				wantFocus = "upd-check-btn"
			}
			rseq = seqRef.Current.Add(1)
			sctx, scancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			updCancelRef.Current.replace(scancel)
			nextStatus, serr := svc.Status(sctx, &updatev1.StatusRequest{})
			scancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.applying = false
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.applyStatus = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "upd-check-btn"
							}
						}
						return prev
					}
					if hasFinalStatus {
						prev.applyStatus = finalStatus
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			if serr == nil {
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.applying = false
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.applyStatus = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "upd-check-btn"
							}
						}
						return prev
					}
					if hasFinalStatus {
						prev.applyStatus = finalStatus
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.err = ""
						prev.status = nextStatus
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
			} else {
				committed = true
				updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.applying = false
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.applyStatus = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = "upd-check-btn"
							}
						}
						return prev
					}
					if hasFinalStatus {
						prev.applyStatus = finalStatus
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					loadUpdate(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						if prev.actSeq == actSeq && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
							prev.pendingFocus = "upd-check-btn"
						}
						return prev
					})
				}
			}
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)

	updInitialPending := !updLoaded && updStatus == nil && updErr == "" && !offline
	updPending := updLoading || updInitialPending
	updTagLbl, updTagCol := "Checking", th.FGSecondary
	updCanApply := false
	var updMetaRows []struct{ k, v string }
	var updNotices []struct {
		text string
		col  m.Color
	}

	if offline && updStatus != nil {
		updNotices = append(updNotices, struct {
			text string
			col  m.Color
		}{text: "Not connected to server.", col: th.FGSecondary})
	}
	if !offline && updErr != "" {
		updTagLbl, updTagCol = "Error", th.Error
	} else if updStatus != nil {
		ver := cmp.Or(state.CleanText(updStatus.GetBuild().GetShown()), state.CleanText(updStatus.GetBuild().GetVersion()), "unknown")
		ch := cmp.Or(state.CleanText(updStatus.GetChannel()), "default")
		updMetaRows = append(updMetaRows,
			struct{ k, v string }{"Version", ver},
			struct{ k, v string }{"Channel", ch},
		)
		off := updStatus.GetOffer()
		checked := off != nil && ((off.GetChecked() != nil && off.GetChecked().IsValid()) || off.GetNewer() || off.GetFailure() != "")
		switch {
		case !checked:
			updTagLbl, updTagCol = "Not checked", th.FGSecondary
		case off.GetFailure() != "":
			updTagLbl, updTagCol = "Check failed", th.Error
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: "Update check failed: " + rewriteSlashFindingText(off.GetFailure(), nil), col: th.Error})
		case off.GetNewer() && off.GetVersion() != "":
			updTagLbl, updTagCol = "Update "+off.GetVersion(), th.Warning
			updCanApply = updStatus.GetRefusal() == ""
			updMetaRows = append(updMetaRows, struct{ k, v string }{"Available", off.GetVersion()})
		case off.GetNewer():
			updTagLbl, updTagCol = "Update available", th.Warning
			updCanApply = updStatus.GetRefusal() == ""
		default:
			updTagLbl, updTagCol = "Up to date", th.Success
		}
		said := ""
		if off != nil {
			said = rewriteSlashFindingText(off.GetSaid(), nil)
			if said != "" {
				updNotices = append(updNotices, struct {
					text string
					col  m.Color
				}{text: said, col: th.FGSecondary})
			}
			if waits := rewriteSlashFindingText(off.GetWaits(), nil); waits != "" && !strings.EqualFold(waits, said) && !strings.Contains(said, waits) {
				updNotices = append(updNotices, struct {
					text string
					col  m.Color
				}{text: waits, col: th.FGSecondary})
			}
		}
		if ref := rewriteSlashFindingText(updStatus.GetRefusal(), nil); ref != "" {
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: ref, col: th.Warning})
		}
		if owed := updStatus.GetOwed(); len(owed) > 0 {
			fails := updStatus.GetFailures()
			var parts []string
			for _, item := range owed {
				if ferr := rewriteSlashFindingText(fails[item], nil); ferr != "" {
					parts = append(parts, item+" ("+ferr+")")
				} else {
					parts = append(parts, item)
				}
			}
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: "Pending update tasks: " + strings.Join(parts, ", "), col: th.Warning})
		}
		if stale := updStatus.GetStale(); len(stale) > 0 {
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: "Restart needed: " + rewriteSlashFindingText(strings.Join(stale, ", "), nil), col: th.Warning})
		}
	} else if !updPending && !offline {
		updTagLbl, updTagCol = "Unavailable", th.FGSecondary
	}
	if offline {
		updTagLbl, updTagCol = "Disconnected", th.FGSecondary
	}

	updControlsDisabled := offline || updChecking || updApplying
	checkBtnW := m.StringWidth("Check for Updates") + 4
	if updChecking {
		checkBtnW += 2
	}
	updBtnWidths := []int{checkBtnW}
	updBtns := []m.Node{
		keyedNode("upd-check", uiBtnLoading("upd-check-btn", "Check for Updates", m.ButtonFlat, m.RolePrimary, updControlsDisabled, updChecking, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("upd-check-btn")
			checkUpdates()
		})),
	}
	if updCanApply {
		applyBtnW := m.StringWidth("Apply Update") + 4
		if updApplying {
			applyBtnW += 2
		}
		updBtnWidths = append(updBtnWidths, applyBtnW)
		updBtns = append(updBtns, keyedNode("upd-apply", uiBtnLoading("upd-apply-btn", "Apply Update", m.ButtonSolid, m.RoleWarning, updControlsDisabled, updApplying, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("upd-apply-btn")
			applyUpdate(false)
		})))
	}

	updModalOpen := uiModalOpen || anyUIModalOpen() || localModal
	updModalClosing, updPostModalTick := useSysModalCloseDelay(c, updModalOpen)
	useSysOfflineRefreshFocus(c, offline, updModalOpen || updModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "upd-refresh")
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || updModalOpen || updModalClosing || pendingFocus == "" || updApplying || updChecking || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "upd-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("upd-refresh")
			}
			return nil
		}
		if updRollbackResync || updLoading {
			return nil
		}
		if target == "upd-apply-btn" && !updCanApply {
			target = "upd-check-btn"
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, updApplying, updChecking, updLoading, updRollbackResync, updCanApply, uiModalOpen, localModal, scopePendingReset, updModalClosing, updPostModalTick)

	var updBody []m.Node
	estH := 2*padY + 2
	switch {
	case offline && updStatus == nil:
		emptyMsg := "Not connected to server."
		updBody = append(updBody, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("upd-status"))
		estH += settingsWrappedLines(emptyMsg, contentW)
	case !offline && updErr != "":
		updBody = append(updBody, m.Text("Failed to read update status: "+updErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("upd-status"))
		estH += settingsWrappedLines("Failed to read update status: "+updErr, contentW)
	case updStatus == nil && updPending:
		updBody = append(updBody, m.Spinner(m.SpinnerProps{Label: "Loading build info…"}).Key("upd-status"))
		estH++
	case updStatus == nil:
		emptyMsg := "Update status unavailable."
		updBody = append(updBody, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("upd-status"))
		estH += settingsWrappedLines(emptyMsg, contentW)
	default:
		for idx, kv := range updMetaRows {
			updBody = append(updBody, m.HStack(
				m.Text(kv.k, m.NewStyle().W(L.StatusLabelW).Fixed().FGColor(th.FGSecondary).NoWrapText()),
				m.Text(kv.v, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key(fmt.Sprintf("upd-kv-%d", idx)))
			estH += max(1, settingsWrappedLines(kv.v, max(12, contentW-L.StatusLabelW-L.GapInline)))
		}
	}
	updBody = append(updBody, m.Box(m.Props{Key: "upd-actions", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)}, wrapActionRow(L, updBtns...)))
	updBtnLines := settingsWrapRowLines(updBtnWidths, L.GapInline, contentW)
	estH += 1 + updBtnLines + max(0, updBtnLines-1)*L.GapWrapY
	for idx, un := range updNotices {
		updBody = append(updBody, m.Box(m.Props{Key: fmt.Sprintf("upd-n-%d", idx), Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text(un.text, m.NewStyle().FGColor(un.col).WrapMode(m.WrapWord)),
		))
		estH += 1 + settingsWrappedLines(un.text, contentW)
	}
	if updApplyStatus != "" {
		updBody = append(updBody, m.Box(m.Props{Key: "upd-apply-status", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text(updApplyStatus, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)),
		))
		estH += 1 + settingsWrappedLines(updApplyStatus, contentW)
	}

	nodes := []m.Node{
		editorialSection(L, microLabel(th, "Build"), updBody...),
	}
	scrolls := estH > availH

	var updConfirmModal m.Node
	if updConfirmQuestion != "" {
		qText := updConfirmQuestion
		closeUpdConfirm := func() {
			paneFocusedRef.Current.Store(true)
			target := "upd-check-btn"
			if updCanApply {
				target = "upd-apply-btn"
			}
			updateUpdState(func(prev sysUpdatesState) sysUpdatesState {
				prev.pendingFocus = target
				prev.confirmQuestion = ""
				return prev
			})
		}
		updModalW, updHint := confirmModalMetrics(L, win.W, "Cancel", "Confirm and Apply")
		updFooter := modalFooter(L, th, updHint,
			uiBtnAutoFocus("upd-confirm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeUpdConfirm),
			uiBtn("upd-confirm-yes", "Confirm and Apply", m.ButtonSolid, m.RoleWarning, false, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setUpdConfirmQuestion("")
					return
				}
				paneFocusedRef.Current.Store(true)
				applyUpdate(true)
			}),
		)
		updConfirmModal = keyedNode("upd-confirm-modal", uiModal(
			true,
			"Confirm update",
			"",
			updModalW,
			win.W,
			win.H,
			updFooter,
			closeUpdConfirm,
			m.Text(qText, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		))
	}

	hdrRight := m.HStack(
		statusTag(th, updTagLbl, updTagCol),
		m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
		refreshBtn("upd-refresh", "Refresh", func() { loadUpdate(true) }),
	).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	updScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, updScrollRef, p.profile, profileSwitchSeq)
	updScrollRescue := useSysScrollFocusRescue(c, "upd-scroll", scrolls, func() string {
		if !offline && !updChecking && !updApplying {
			return "upd-check-btn"
		}
		return "upd-refresh"
	})

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				updScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
				if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
					setPendingFocus("")
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				updScrollRescue.onBlurCapture(ev)
				clickGuard.onBlurOutside(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
						clickGuard.clearOrigin()
						setPendingFocus("")
					}
				}
			},
		},
			paneHeader(L, th, paneTitleText(th, "Updates"), hdrRight),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("upd-scroll", scrolls),
				Focusable: scrolls,
				HandleRef: updScrollRef,
				Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
		),
		updConfirmModal,
	)
})

// Backups (BackupService: Archives, Snapshots, Snapshot, Create, Restore)
var sysBackupsComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysBackupsState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		archResp       *backupv1.ArchivesResponse
		snapResp       *backupv1.SnapshotsResponse
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		action         string
		status         string
		pendingRestore *pendingBackupRestore
		pendingFocus   string
	}

	bkpState, updateBkpState := m.UseUpdater(c, sysBackupsState{})
	archResp := bkpState.archResp
	snapResp := bkpState.snapResp
	loading := bkpState.loading
	loaded := bkpState.loaded
	bkpRollbackResync := bkpState.rollbackResync
	backupErr := bkpState.err
	bkpAction := bkpState.action
	snapBusy := bkpAction == "snapshot"
	bkpStreamBusy := bkpAction != "" && bkpAction != "snapshot"
	bkpStatus := bkpState.status
	pendingRestore := bkpState.pendingRestore
	pendingFocus := bkpState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	localModal := pendingRestore != nil
	setPendingRestore := func(req *pendingBackupRestore) {
		updateBkpState(func(prev sysBackupsState) sysBackupsState {
			prev.pendingRestore = req
			return prev
		})
	}
	setPendingFocus := func(id string) {
		updateBkpState(func(prev sysBackupsState) sysBackupsState {
			prev.pendingFocus = id
			return prev
		})
	}

	bkpCancelRef := m.UseRef(c, &streamCancelBox{})
	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	clickGuard := useSysClickFocusGuard(c)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
			actSeqRef.Current.Add(1)
			bkpCancelRef.Current.stop()
		}
	}, m.OnMount)

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev
	bkpInitialPending := !loaded && snapResp == nil && archResp == nil && backupErr == "" && !offline
	bkpPending := loading || bkpInitialPending

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || localModal || appHandle.SetFocus == nil {
			return nil
		}
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		lastFocusSeqRef.Current = p.focusSeq
		if !offline && !snapBusy && !bkpStreamBusy {
			appHandle.SetFocus("bkp-snap-btn")
		} else {
			appHandle.SetFocus("bkp-refresh")
		}
		return nil
	}, p.focusSeq, offline, snapBusy, bkpStreamBusy, uiModalOpen, localModal)

	loadBackup := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.seq > seq {
						return prev
					}
					if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || prev.seq > seq {
							return prev
						}
						if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			updateBkpState(func(prev sysBackupsState) sysBackupsState {
				if prev.gen != gen || prev.seq > seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.seq = seq
						prev.rollbackResync = true
					}
					return prev
				}
				prev.seq = seq
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Backups", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		updateBkpState(func(prev sysBackupsState) sysBackupsState {
			if prev.gen != gen || prev.seq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.seq = seq
					prev.rollbackResync = true
				}
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.rollbackResync = false
			prev.err = ""
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if committed || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
					return
				}
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				})
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := backupv1connect.NewBackupServiceClient(cli.Conn())
			ar, aerr := svc.Archives(ctx, &backupv1.ArchivesRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			sr, serr := svc.Snapshots(ctx, &backupv1.SnapshotsRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			errMsg := ""
			if aerr != nil {
				errMsg = rewriteSlashFindingText(state.ErrorMessage(aerr), nil)
			} else if serr != nil {
				errMsg = rewriteSlashFindingText(state.ErrorMessage(serr), nil)
			}
			committed = true
			updateBkpState(func(prev sysBackupsState) sysBackupsState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.err = errMsg
				if aerr == nil {
					prev.archResp = ar
				}
				if serr == nil {
					prev.snapResp = sr
				}
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		hadModal := pendingRestore != nil
		wasFocused := paneFocusedRef.Current.Load()
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		bkpCancelRef.Current.stop()
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			if wasFocused || hadModal {
				if isOfflineNow {
					nextPendingFocus = "bkp-refresh"
				} else {
					nextPendingFocus = "bkp-snap-btn"
				}
			}
		} else if linkChanged && isOfflineNow && (wasFocused || hadModal) {
			nextPendingFocus = "bkp-refresh"
		} else if linkChanged && hadModal && wasFocused {
			nextPendingFocus = "bkp-snap-btn"
		}
		updateBkpState(func(prev sysBackupsState) sysBackupsState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.action = ""
			next.status = ""
			next.rollbackResync = false
			next.pendingRestore = nil
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.archResp = nil
				next.snapResp = nil
				next.loading = false
				next.loaded = false
				next.err = ""
			}
			return next
		})
		loadBackup(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !bkpState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !bkpState.loaded || bkpState.rollbackResync || (rollbackChanged && bkpState.loading) {
			if bkpState.rollbackResync {
				gen := genRef.Current.Load()
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			loadBackup(false)
		}
		return nil
	}, rollbackSeq, bkpState.rollbackResync)

	takeSnapshot := func() {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Backups", "Not connected to server.")
			return
		}
		if snapBusy || bkpStreamBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		paneFocusedRef.Current.Store(true)
		updateBkpState(func(prev sysBackupsState) sysBackupsState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "snapshot"
			prev.pendingFocus = "bkp-snap-btn"
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateBkpState(func(prev sysBackupsState) sysBackupsState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			svc := backupv1connect.NewBackupServiceClient(cli.Conn())
			r, err := svc.Snapshot(ctx, &backupv1.SnapshotRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if err == nil && !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if err != nil {
				p.app.Notify("error", "Snapshot", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			msg := "Created snapshot."
			if r != nil && r.GetSnapshot() != nil {
				if lbl := formatSnapshotRowLabel(r.GetSnapshot()); lbl != "" {
					msg = "Created snapshot " + lbl + "."
				}
			}
			p.app.Notify("success", "Backups", msg)
			rseq = seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			ar, aerr := svc.Archives(lctx, &backupv1.ArchivesRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				lcancel()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			sr, serr := svc.Snapshots(lctx, &backupv1.SnapshotsRequest{})
			lcancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					return prev
				})
				return
			}
			if aerr == nil && serr == nil {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.err = ""
						prev.archResp = ar
						prev.snapResp = sr
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
			} else {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					loadBackup(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						return prev
					})
				}
			}
		}()
	}

	createBackupArchive := func() {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Backups", "Not connected to server.")
			return
		}
		if snapBusy || bkpStreamBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
		bkpCancelRef.Current.replace(cancel)
		paneFocusedRef.Current.Store(true)
		updateBkpState(func(prev sysBackupsState) sysBackupsState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "create"
			prev.status = "Creating backup archive…"
			prev.pendingFocus = "bkp-create-btn"
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateBkpState(func(prev sysBackupsState) sysBackupsState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								prev.status = ""
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			svc := backupv1connect.NewBackupServiceClient(cli.Conn())
			stream, err := svc.Create(ctx, &backupv1.CreateRequest{})
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					return
				}
				msg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.status = msg
					prev.action = ""
					return prev
				})
				p.app.Notify("error", "Backup Archive", msg)
				return
			}
			defer func() { _ = stream.Close() }()
			var done *backupv1.Done
			for {
				ev, rerr := stream.Receive()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						abortedAfterMutate = true
					}
					return
				}
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						msg := rewriteSlashFindingText(state.ErrorMessage(rerr), nil)
						updateBkpState(func(prev sysBackupsState) sysBackupsState {
							if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								return prev
							}
							prev.status = msg
							return prev
						})
						p.app.Notify("error", "Backup Archive", msg)
					}
					break
				}
				if line := rewriteSlashFindingText(ev.GetLine(), nil); line != "" {
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						prev.status = line
						return prev
					})
				} else if pr := ev.GetProgress(); pr != nil && pr.GetTotal() > 0 {
					progMsg := fmt.Sprintf("Archiving files (%d/%d)…", pr.GetDone(), pr.GetTotal())
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						prev.status = progMsg
						return prev
					})
				} else if d := ev.GetDone(); d != nil {
					done = d
				}
			}
			if ctx.Err() == context.Canceled || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			finalStatus := ""
			hasFinalStatus := false
			if done != nil {
				if len(done.GetProblems()) > 0 {
					finalStatus = rewriteSlashFindingText(strings.Join(done.GetProblems(), "; "), nil)
					hasFinalStatus = true
					p.app.Notify("warning", "Backup Archive", finalStatus)
				} else {
					name := ""
					if done.GetArchive() != nil {
						name = state.CleanText(done.GetArchive().GetName())
					}
					finalStatus = "Created backup archive."
					if name != "" {
						finalStatus = "Created archive " + name + "."
					}
					hasFinalStatus = true
					p.app.Notify("success", "Backups", finalStatus)
				}
			}
			rseq = seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			bkpCancelRef.Current.replace(lcancel)
			ar, aerr := svc.Archives(lctx, &backupv1.ArchivesRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				lcancel()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			sr, serr := svc.Snapshots(lctx, &backupv1.SnapshotsRequest{})
			lcancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if hasFinalStatus {
						prev.status = finalStatus
					}
					return prev
				})
				return
			}
			if aerr == nil && serr == nil {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if hasFinalStatus {
						prev.status = finalStatus
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.err = ""
						prev.archResp = ar
						prev.snapResp = sr
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
			} else {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					if hasFinalStatus {
						prev.status = finalStatus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					loadBackup(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						return prev
					})
				}
			}
		}()
	}

	runBackupRestore := func(req pendingBackupRestore) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			setPendingRestore(nil)
			return
		}
		cli := p.app.Client()
		if cli == nil {
			setPendingRestore(nil)
			p.app.Notify("error", "Backups", "Not connected to server.")
			return
		}
		if snapBusy || bkpStreamBusy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
		bkpCancelRef.Current.replace(cancel)
		updateBkpState(func(prev sysBackupsState) sysBackupsState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "restore:" + req.kind + ":" + req.target
			prev.status = "Restoring " + req.label + "…"
			prev.pendingRestore = nil
			return prev
		})
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateBkpState(func(prev sysBackupsState) sysBackupsState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								prev.status = ""
								if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
									prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
								}
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			rreq := &backupv1.RestoreRequest{
				Trust:  req.trust,
				Others: req.others,
			}
			if req.kind == "snapshot" {
				rreq.Snapshot = req.target
			} else {
				rreq.Path = req.target
			}
			svc := backupv1connect.NewBackupServiceClient(cli.Conn())
			stream, err := svc.Restore(ctx, rreq)
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					return
				}
				msg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = cmp.Or(req.openerID, "bkp-snap-btn")
				}
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
							}
						}
						return prev
					}
					prev.status = msg
					prev.action = ""
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				p.app.Notify("error", "Restore", msg)
				return
			}
			defer func() { _ = stream.Close() }()
			var done *backupv1.Done
			streamFailed := false
			for {
				ev, rerr := stream.Receive()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						abortedAfterMutate = true
					}
					return
				}
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						streamFailed = true
						msg := rewriteSlashFindingText(state.ErrorMessage(rerr), nil)
						updateBkpState(func(prev sysBackupsState) sysBackupsState {
							if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								return prev
							}
							prev.status = msg
							return prev
						})
						p.app.Notify("error", "Restore", msg)
					}
					break
				}
				if line := rewriteSlashFindingText(ev.GetLine(), nil); line != "" {
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						prev.status = line
						return prev
					})
				} else if pr := ev.GetProgress(); pr != nil && pr.GetTotal() > 0 {
					progMsg := fmt.Sprintf("Restoring files (%d/%d)…", pr.GetDone(), pr.GetTotal())
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						prev.status = progMsg
						return prev
					})
				} else if d := ev.GetDone(); d != nil {
					done = d
				}
			}
			if ctx.Err() == context.Canceled || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			finalStatus := ""
			hasFinalStatus := false
			if done != nil {
				if done.GetUntrusted() {
					next := req
					next.untrusted = true
					next.key = state.CleanText(done.GetKey())
					committed = true
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || prev.actSeq != actSeq {
							return prev
						}
						prev.status = ""
						prev.action = ""
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
									prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
								}
							}
							return prev
						}
						prev.pendingRestore = &next
						return prev
					})
					return
				}
				if done.GetWindows() > 0 {
					next := req
					next.windows = done.GetWindows()
					committed = true
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || prev.actSeq != actSeq {
							return prev
						}
						prev.status = ""
						prev.action = ""
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
									prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
								}
							}
							return prev
						}
						prev.pendingRestore = &next
						return prev
					})
					return
				}
				var detailParts []string
				if len(done.GetProblems()) > 0 {
					detailParts = append(detailParts, rewriteSlashFindingText(strings.Join(done.GetProblems(), "; "), nil))
				} else {
					detailParts = append(detailParts, fmt.Sprintf("Restored %s.", pluralCount(int(done.GetWritten()), "file", "files")))
				}
				if undo := state.CleanText(done.GetUndo()); undo != "" {
					detailParts = append(detailParts, "Safety snapshot: "+undo+".")
				}
				if staging := state.CleanText(done.GetStaging()); staging != "" {
					detailParts = append(detailParts, "Staging: "+staging+".")
				}
				if parked := done.GetParked(); len(parked) > 0 {
					var parkedDesc []string
					for _, pk := range parked {
						if s := cmp.Or(rewriteSlashFindingText(pk.GetSaid(), nil), state.CleanText(pk.GetPath()), rewriteSlashFindingText(pk.GetReason(), nil)); s != "" {
							parkedDesc = append(parkedDesc, s)
						}
					}
					if len(parkedDesc) > 0 {
						detailParts = append(detailParts, fmt.Sprintf("Kept aside (%d): %s.", len(parked), strings.Join(parkedDesc, "; ")))
					} else {
						detailParts = append(detailParts, fmt.Sprintf("Kept %s aside.", pluralCount(len(parked), "item", "items")))
					}
				}
				if relinked := rewriteSlashFindingText(done.GetRelinked(), nil); relinked != "" {
					detailParts = append(detailParts, relinked)
				}
				finalStatus = strings.Join(detailParts, " ")
				hasFinalStatus = true
				if len(done.GetProblems()) > 0 || len(done.GetParked()) > 0 {
					p.app.Notify("warning", "Restore", finalStatus)
				} else {
					p.app.Notify("success", "Backups", finalStatus)
				}
			}
			wantFocus := ""
			if paneFocusedRef.Current.Load() {
				if streamFailed {
					wantFocus = cmp.Or(req.openerID, "bkp-snap-btn")
				} else {
					wantFocus = "bkp-snap-btn"
				}
			}
			rseq = seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			bkpCancelRef.Current.replace(lcancel)
			ar, aerr := svc.Archives(lctx, &backupv1.ArchivesRequest{})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				lcancel()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			sr, serr := svc.Snapshots(lctx, &backupv1.SnapshotsRequest{})
			lcancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
							}
						}
						return prev
					}
					if hasFinalStatus {
						prev.status = finalStatus
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			if aerr == nil && serr == nil {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
							}
						}
						return prev
					}
					if hasFinalStatus {
						prev.status = finalStatus
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.err = ""
						prev.archResp = ar
						prev.snapResp = sr
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
					}
					return prev
				})
			} else {
				committed = true
				updateBkpState(func(prev sysBackupsState) sysBackupsState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.status = ""
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
								prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
							}
						}
						return prev
					}
					if hasFinalStatus {
						prev.status = finalStatus
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					loadBackup(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateBkpState(func(prev sysBackupsState) sysBackupsState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						if prev.actSeq == actSeq && paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
							prev.pendingFocus = cmp.Or(req.openerID, "bkp-snap-btn")
						}
						return prev
					})
				}
			}
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)

	snaps := snapResp.GetSnapshots()
	archs := archResp.GetArchives()
	archCnt := len(archs)
	snapCnt := len(snaps)

	bkpModalOpen := uiModalOpen || anyUIModalOpen() || localModal
	bkpModalClosing, bkpPostModalTick := useSysModalCloseDelay(c, bkpModalOpen)
	useSysOfflineRefreshFocus(c, offline, bkpModalOpen || bkpModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "bkp-refresh")
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || bkpModalOpen || bkpModalClosing || pendingFocus == "" || bkpStreamBusy || snapBusy || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "bkp-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("bkp-refresh")
			}
			return nil
		}
		if bkpRollbackResync || loading {
			return nil
		}
		if strings.HasPrefix(target, "bkp-rest-sn-") {
			valid := false
			for i := range snaps {
				if target == fmt.Sprintf("bkp-rest-sn-%d", i) {
					valid = true
					break
				}
			}
			if !valid {
				target = "bkp-snap-btn"
			}
		} else if strings.HasPrefix(target, "bkp-rest-ar-") {
			valid := false
			for i := range archs {
				if target == fmt.Sprintf("bkp-rest-ar-%d", i) {
					valid = true
					break
				}
			}
			if !valid {
				target = "bkp-snap-btn"
			}
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, bkpStreamBusy, snapBusy, loading, bkpRollbackResync, snapCnt, archCnt, uiModalOpen, localModal, scopePendingReset, bkpModalClosing, bkpPostModalTick)

	bkpTag, bkpTagCol := "Checking", th.FGSecondary
	switch {
	case offline:
		bkpTag, bkpTagCol = "Disconnected", th.FGSecondary
	case backupErr != "":
		bkpTag, bkpTagCol = "Error", th.Error
	case archResp == nil && snapResp == nil && bkpPending:
		bkpTag, bkpTagCol = "Checking", th.FGSecondary
	case archResp != nil:
		bkpTag = formatBackupScheduleCompact(archResp.GetSchedule())
	default:
		bkpTag = "Manual"
	}
	bkpBusyAny := snapBusy || bkpStreamBusy
	bkpControlsDisabled := bkpBusyAny || offline

	var actionBody []m.Node
	estH := 2*padY + 2
	snapBtnW := m.StringWidth("Create Snapshot") + 4
	if snapBusy {
		snapBtnW += 2
	}
	archBtnW := m.StringWidth("Create Archive") + 4
	if bkpAction == "create" {
		archBtnW += 2
	}
	actionBody = append(actionBody, wrapActionRow(L,
		uiBtnLoading("bkp-snap-btn", "Create Snapshot", m.ButtonSolid, m.RolePrimary, bkpControlsDisabled, snapBusy, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("bkp-snap-btn")
			takeSnapshot()
		}),
		uiBtnLoading("bkp-create-btn", "Create Archive", m.ButtonFlat, m.RoleDefault, bkpControlsDisabled, bkpAction == "create", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			clickGuard.markClickOrigin("bkp-create-btn")
			createBackupArchive()
		}),
	))
	bkpBtnLines := settingsWrapRowLines([]int{snapBtnW, archBtnW}, L.GapInline, contentW)
	estH += bkpBtnLines + max(0, bkpBtnLines-1)*L.GapWrapY
	if offline {
		offlineMsg := "Not connected to server."
		actionBody = append(actionBody, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text(offlineMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		))
		estH += 1 + settingsWrappedLines(offlineMsg, contentW)
	} else if backupErr != "" {
		errMsg := "Failed to load backups: " + backupErr
		actionBody = append(actionBody, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text(errMsg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
		))
		estH += 1 + settingsWrappedLines(errMsg, contentW)
	}
	if bkpStatus != "" {
		actionBody = append(actionBody, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.Text(bkpStatus, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)),
		))
		estH += 1 + settingsWrappedLines(bkpStatus, contentW)
	}

	var nodes []m.Node
	switch {
	case bkpPending && snapResp == nil && archResp == nil:
		nodes = []m.Node{
			editorialSection(L, microLabel(th, "Create Backup"), actionBody...),
			m.Divider(),
			m.Spinner(m.SpinnerProps{Label: "Loading backups…"}),
		}
		estH += 2 + max(0, len(nodes)-1)*L.GapBlock
	case offline && snapCnt == 0 && archCnt == 0:
		nodes = []m.Node{
			editorialSection(L, microLabel(th, "Create Backup"), actionBody...),
		}
		estH += max(0, len(nodes)-1) * L.GapBlock
	default:
		// Snapshots section (expanded by default).
		var snapRows []m.Node
		if len(snaps) == 0 {
			emptySnap := "No snapshots recorded yet."
			snapRows = append(snapRows, m.Text(emptySnap, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			estH += settingsWrappedLines(emptySnap, contentW)
		} else {
			for i, sn := range snaps {
				snID := sn.GetId()
				rowLabel := formatSnapshotRowLabel(sn)
				openerID := fmt.Sprintf("bkp-rest-sn-%d", i)
				snapRows = append(snapRows, m.HStack(
					m.Text(rowLabel, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					uiBtnLoading(openerID, "Restore", m.ButtonText, m.RoleWarning, bkpControlsDisabled, bkpAction == "restore:snapshot:"+snID, func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						if p.app.Client() == nil {
							p.app.Notify("error", "Backups", "Not connected to server.")
							return
						}
						setPendingRestore(&pendingBackupRestore{
							kind:     "snapshot",
							target:   snID,
							label:    "snapshot " + rowLabel,
							openerID: openerID,
						})
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("sn-"+snID))
				estH++
			}
		}

		// Archives section (expanded by default).
		var archRows []m.Node
		if len(archs) == 0 {
			emptyArch := "No archives recorded yet."
			archRows = append(archRows, m.Text(emptyArch, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			estH += settingsWrappedLines(emptyArch, contentW)
		} else {
			for i, ar := range archs {
				arPath := ar.GetPath()
				arName := cmp.Or(state.CleanText(ar.GetName()), arPath)
				meta := []string{arName}
				if sz := sysFormatBytes(ar.GetSize()); sz != "" {
					meta = append(meta, sz)
				}
				if ts := ar.GetMade(); ts != nil && ts.IsValid() {
					meta = append(meta, ts.AsTime().Local().Format("2006-01-02 15:04"))
				}
				if sg := state.CleanText(ar.GetSigner()); sg != "" && sg != "own" {
					meta = append(meta, sg)
				}
				rowLabel := strings.Join(meta, " · ")
				openerID := fmt.Sprintf("bkp-rest-ar-%d", i)
				archRows = append(archRows, m.HStack(
					m.Text(rowLabel, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					uiBtnLoading(openerID, "Restore", m.ButtonText, m.RoleWarning, bkpControlsDisabled, bkpAction == "restore:archive:"+arPath, func() {
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						if p.app.Client() == nil {
							p.app.Notify("error", "Backups", "Not connected to server.")
							return
						}
						setPendingRestore(&pendingBackupRestore{
							kind:     "archive",
							target:   arPath,
							label:    "archive " + arName,
							openerID: openerID,
						})
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("ar-%d-%s", i, arPath)))
				estH++
			}
		}

		snapsHdr := fmt.Sprintf("Snapshots (%d)", snapCnt)
		archsHdr := fmt.Sprintf("Archives (%d)", archCnt)
		nodes = []m.Node{
			editorialSection(L, microLabel(th, "Create Backup"), actionBody...),
			m.Divider(),
			editorialSection(L, microLabel(th, snapsHdr), snapRows...),
			m.Divider(),
			editorialSection(L, microLabel(th, archsHdr), archRows...),
		}
		estH += 6 + max(0, len(nodes)-1)*L.GapBlock
	}
	scrolls := estH > availH

	var restoreModal m.Node
	if pendingRestore != nil {
		req := *pendingRestore
		bodyLines := []m.Node{
			m.Text("Restore "+req.label+" into this installation? A safety snapshot of overwritten files will be taken first.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		}
		confirmLbl := "Restore"
		if req.untrusted {
			warnMsg := "This backup is unsigned or signed by an untrusted key."
			if req.key != "" {
				warnMsg += " Key: " + req.key
			}
			bodyLines = append(bodyLines, m.Text(warnMsg, m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)))
			confirmLbl = "Trust and Restore"
		}
		if req.windows > 0 {
			bodyLines = append(bodyLines, m.Text(fmt.Sprintf("%s currently hold affected profiles open.", pluralCount(int(req.windows), "other window", "other windows")), m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)))
			confirmLbl = "Restore Anyway"
		}
		closeRestore := func() {
			opener := cmp.Or(req.openerID, "bkp-snap-btn")
			paneFocusedRef.Current.Store(true)
			updateBkpState(func(prev sysBackupsState) sysBackupsState {
				prev.pendingFocus = opener
				prev.pendingRestore = nil
				return prev
			})
		}
		restModalW, restHint := confirmModalMetrics(L, win.W, "Cancel", confirmLbl)
		restFooter := modalFooter(L, th, restHint,
			uiBtnAutoFocus("bkp-rest-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeRestore),
			uiBtn("bkp-rest-confirm", confirmLbl, m.ButtonSolid, m.RoleWarning, false, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setPendingRestore(nil)
					return
				}
				next := req
				if req.untrusted {
					next.trust = true
					next.untrusted = false
					next.key = ""
				}
				if req.windows > 0 {
					next.others = true
					next.windows = 0
				}
				paneFocusedRef.Current.Store(true)
				runBackupRestore(next)
			}),
		)
		restoreModal = keyedNode("bkp-restore-modal", uiModal(
			true,
			"Restore "+req.label+"?",
			"",
			restModalW,
			win.W,
			win.H,
			restFooter,
			closeRestore,
			bodyLines...,
		))
	}

	hdrRight := m.HStack(
		statusTag(th, bkpTag, bkpTagCol),
		m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
		refreshBtn("bkp-refresh", "Refresh", func() { loadBackup(true) }),
	).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	bkpScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, bkpScrollRef, p.profile, profileSwitchSeq)
	bkpScrollRescue := useSysScrollFocusRescue(c, "bkp-scroll", scrolls, func() string {
		if !offline && !snapBusy && !bkpStreamBusy {
			return "bkp-snap-btn"
		}
		return "bkp-refresh"
	})

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				bkpScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
				if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
					setPendingFocus("")
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				bkpScrollRescue.onBlurCapture(ev)
				clickGuard.onBlurOutside(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
						clickGuard.clearOrigin()
						setPendingFocus("")
					}
				}
			},
		},
			paneHeader(L, th, paneTitleText(th, "Backups"), hdrRight),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("bkp-scroll", scrolls),
				Focusable: scrolls,
				HandleRef: bkpScrollRef,
				Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
		),
		restoreModal,
	)
})

// Sandbox (BackendService: Backends, Use, Prepare)
var sysSandboxComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysSandboxState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		resp           *terminalv1.BackendsResponse
		loading        bool
		loaded         bool
		rollbackResync bool
		loadErr        string
		action         string
		prepTarget     string
		prepLine       string
		prepIsErr      bool
		pendingFocus   string
	}

	sbState, updateSbState := m.UseUpdater(c, sysSandboxState{})
	resp := sbState.resp
	loading := sbState.loading
	loaded := sbState.loaded
	sbRollbackResync := sbState.rollbackResync
	loadErr := sbState.loadErr
	sbAction := sbState.action
	sbActionRef := m.UseRef(c, "")
	sbActionRef.Current = sbAction
	sbBusy := sbAction != ""
	isPreparing := strings.HasPrefix(sbAction, "prep:")
	prepTarget := sbState.prepTarget
	prepLine := sbState.prepLine
	prepIsErr := sbState.prepIsErr
	pendingFocus := sbState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	setPendingFocus := func(id string) {
		updateSbState(func(prev sysSandboxState) sysSandboxState {
			prev.pendingFocus = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	prepCancelRef := m.UseRef(c, &streamCancelBox{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	prevLayoutProfileRef := m.UseRef(c, p.profile)
	prevLayoutProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLayoutLinkRevRef := m.UseRef(c, p.linkRev)
	linkWasFocusedRef := m.UseRef(c, false)

	offline := p.app.Client() == nil
	sbControlsDisabled := sbBusy || offline
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	curFolder := func() string {
		if p.app != nil && p.app.Active != nil {
			return strings.TrimSpace(p.app.Active.Get().State.GetDirectory())
		}
		return ""
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			genRef.Current.Add(1)
			actSeqRef.Current.Add(1)
			prepCancelRef.Current.stop()
		}
	}, m.OnMount)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			if isPreparing {
				p.onSubContext("sandbox:preparing")
			} else {
				p.onSubContext("")
			}
		}
		return nil
	}, isPreparing)

	cancelPrepare := func(name string, fromClick bool) {
		cur := sbActionRef.Current
		if !strings.HasPrefix(cur, "prep:") {
			return
		}
		if name == "" {
			name = strings.TrimPrefix(cur, "prep:")
		}
		if fromClick {
			paneFocusedRef.Current.Store(true)
		}
		newActSeq := actSeqRef.Current.Add(1)
		prepCancelRef.Current.stop()
		wantFocus := ""
		if (fromClick || paneFocusedRef.Current.Load()) && name != "" {
			wantFocus = "sb-prep-" + name
		}
		updateSbState(func(prev sysSandboxState) sysSandboxState {
			prev.actSeq = newActSeq
			prev.action = ""
			if name != "" {
				prev.prepTarget = name
			}
			prev.prepIsErr = false
			prev.prepLine = "Preparation canceled."
			if wantFocus != "" {
				prev.pendingFocus = wantFocus
			}
			return prev
		})
	}

	m.UseKey(c, func(ev *m.KeyEvent) {
		if ev.PropagationStopped() || ev.DefaultPrevented() || anyUIModalOpen() {
			return
		}
		cur := sbActionRef.Current
		if strings.HasPrefix(cur, "prep:") && ev.Matches("escape") {
			ev.StopPropagation()
			ev.PreventDefault()
			cancelPrepare(strings.TrimPrefix(cur, "prep:"), false)
		}
	})

	reload := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.seq > seq {
						return prev
					}
					if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						return prev
					}
					prev.seq = seq
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		cli := p.app.Client()
		if cli == nil {
			gen := genRef.Current.Load()
			seq := seqRef.Current.Add(1)
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateSbState(func(prev sysSandboxState) sysSandboxState {
						if prev.gen != gen || prev.seq > seq {
							return prev
						}
						if !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.seq = seq
						prev.loading = false
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			updateSbState(func(prev sysSandboxState) sysSandboxState {
				if prev.gen != gen || prev.seq > seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.seq = seq
						prev.rollbackResync = true
					}
					return prev
				}
				prev.seq = seq
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
			if notifyOffline {
				p.app.Notify("error", "Sandbox", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		seq := seqRef.Current.Add(1)
		folder := curFolder()
		updateSbState(func(prev sysSandboxState) sysSandboxState {
			if prev.gen != gen || prev.seq > seq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.seq = seq
					prev.rollbackResync = true
				}
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.rollbackResync = false
			prev.loadErr = ""
			if prev.action == "" {
				prev.prepTarget = ""
				prev.prepLine = ""
				prev.prepIsErr = false
			}
			return prev
		})
		go func() {
			committed := false
			defer func() {
				if committed || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
					return
				}
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				})
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			r, err := terminalv1connect.NewBackendServiceClient(cli.Conn()).Backends(ctx, &terminalv1.BackendsRequest{
				Profile: p.profile,
				Folder:  folder,
			})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				errMsg := scrubSlashError(err)
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.seq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.loadErr = errMsg
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
				return
			}
			committed = true
			updateSbState(func(prev sysSandboxState) sysSandboxState {
				if prev.gen != gen || prev.seq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.loadErr = ""
				prev.resp = r
				prev.loading = false
				prev.loaded = true
				prev.rollbackResync = false
				return prev
			})
		}()
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if prevLayoutProfileRef.Current != p.profile || prevLayoutProfileSwitchSeqRef.Current != profileSwitchSeq || prevLayoutLinkRevRef.Current != p.linkRev {
			prevLayoutProfileRef.Current = p.profile
			prevLayoutProfileSwitchSeqRef.Current = profileSwitchSeq
			prevLayoutLinkRevRef.Current = p.linkRev
			linkWasFocusedRef.Current = linkWasFocusedRef.Current || paneFocusedRef.Current.Load()
		}
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLinkRevRef.Current != p.linkRev
		prevProfileRef.Current = p.profile
		prevProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLinkRevRef.Current = p.linkRev
		wasFocused := paneFocusedRef.Current.Load() || linkWasFocusedRef.Current
		linkWasFocusedRef.Current = false
		wasAction := sbAction != ""
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		prepCancelRef.Current.stop()
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "sb-refresh"
				} else {
					nextPendingFocus = "__sb_primary__"
				}
			}
		} else if linkChanged && wasFocused && (wasAction || isOfflineNow) {
			if isOfflineNow {
				nextPendingFocus = "sb-refresh"
			} else {
				nextPendingFocus = "__sb_primary__"
			}
		}
		updateSbState(func(prev sysSandboxState) sysSandboxState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.action = ""
			next.prepTarget = ""
			next.prepLine = ""
			next.prepIsErr = false
			next.loadErr = ""
			next.rollbackResync = false
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.resp = nil
				next.loading = false
				next.loaded = false
			}
			return next
		})
		reload(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		if (!rollbackChanged && !sbState.rollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !sbState.loaded || sbState.rollbackResync || (rollbackChanged && sbState.loading) {
			if sbState.rollbackResync {
				gen := genRef.Current.Load()
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen {
						return prev
					}
					prev.rollbackResync = false
					return prev
				})
			}
			reload(false)
		}
		return nil
	}, rollbackSeq, sbState.rollbackResync)

	useBackend := func(name, title string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(title, name, "Sandbox"), "Not connected to server.")
			return
		}
		if sbBusy || name == "" {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		folder := curFolder()
		label := cmp.Or(title, name)
		updateSbState(func(prev sysSandboxState) sysSandboxState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "use:" + name
			return prev
		})
		rescueUseFocus := func(prev *sysSandboxState) {
			if paneFocusedRef.Current.Load() && prev.pendingFocus == "" {
				prev.pendingFocus = "sb-use-" + name
			}
		}
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateSbState(func(prev sysSandboxState) sysSandboxState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
									rescueUseFocus(&prev)
								}
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			svc := terminalv1connect.NewBackendServiceClient(cli.Conn())
			r, err := svc.Use(ctx, &terminalv1.UseRequest{
				Backend: name,
				Profile: p.profile,
				Folder:  folder,
			})
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if err == nil && !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if err != nil {
				p.app.Notify("error", label, scrubSlashError(err))
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "sb-use-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescueUseFocus(&prev)
						}
						return prev
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			updateSbState(func(prev sysSandboxState) sysSandboxState {
				if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					return prev
				}
				prev.prepTarget = ""
				prev.prepLine = ""
				prev.prepIsErr = false
				return prev
			})
			note := scrubSlashText(r.GetNote())
			if note == "" {
				note = label + " is now selected."
			}
			level := "success"
			if r != nil && r.GetHeld() {
				level = "warning"
			}
			p.app.Notify(level, label, note)
			rseq = seqRef.Current.Add(1)
			rctx, rcancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			nextResp, rerr := svc.Backends(rctx, &terminalv1.BackendsRequest{
				Profile: p.profile,
				Folder:  folder,
			})
			rcancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				wantFocus := ""
				if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					wantFocus = "__sb_primary__"
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescueUseFocus(&prev)
						}
						return prev
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			if rerr == nil {
				wantFocus := ""
				if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					wantFocus = "sb-cfg-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.actSeq == actSeq {
							next.action = ""
						}
						if prev.seq <= rseq {
							next.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							next.rollbackResync = true
							if prev.actSeq == actSeq {
								rescueUseFocus(&next)
							}
						}
						return next
					}
					if prev.actSeq == actSeq {
						next.action = ""
						if wantFocus != "" {
							next.pendingFocus = wantFocus
						}
					}
					if prev.seq <= rseq {
						next.seq = rseq
						next.loadErr = ""
						next.resp = nextResp
						next.loading = false
						next.loaded = true
						next.rollbackResync = false
					}
					return next
				})
			} else {
				wantFocus := ""
				if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					wantFocus = "__sb_primary__"
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescueUseFocus(&prev)
						}
						return prev
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateSbState(func(prev sysSandboxState) sysSandboxState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						if prev.actSeq == actSeq {
							rescueUseFocus(&prev)
						}
						return prev
					})
				}
			}
		}()
	}

	prepareBackend := func(name, title string) {
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, tokOK := sysProfileLoadToken(p.app, reqSwitchSeq)
		if scopePendingReset || !tokOK {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(title, name, "Sandbox"), "Not connected to server.")
			return
		}
		if sbBusy || name == "" {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		folder := curFolder()
		label := cmp.Or(title, name)
		ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Minute)
		prepCancelRef.Current.replace(cancel)
		paneFocusedRef.Current.Store(true)
		initFocus := ""
		if paneFocusedRef.Current.Load() {
			initFocus = "sb-prep-cancel-" + name
		}
		updateSbState(func(prev sysSandboxState) sysSandboxState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "prep:" + name
			prev.prepTarget = name
			prev.prepIsErr = false
			prev.prepLine = "Preparing " + label + "…"
			if initFocus != "" {
				prev.pendingFocus = initFocus
			}
			return prev
		})
		rescuePrepFocus := func(prev *sysSandboxState) {
			if paneFocusedRef.Current.Load() && (prev.pendingFocus == "" || prev.pendingFocus == "sb-prep-cancel-"+name) {
				prev.pendingFocus = "sb-prep-" + name
			}
		}
		go func() {
			committed := false
			abortedAfterMutate := false
			var rseq uint64
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					listMatch := rseq != 0 && seqRef.Current.Load() == rseq
					markResync := abortedAfterMutate && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || listMatch || markResync {
						updateSbState(func(prev sysSandboxState) sysSandboxState {
							if prev.gen != gen {
								return prev
							}
							changed := false
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								prev.prepTarget = ""
								prev.prepLine = ""
								prev.prepIsErr = false
								if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
									rescuePrepFocus(&prev)
								}
								changed = true
							}
							if listMatch && prev.seq <= rseq {
								prev.loading = false
								changed = true
							}
							if markResync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								changed = true
							}
							if !changed {
								return prev
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			svc := terminalv1connect.NewBackendServiceClient(cli.Conn())
			stream, err := svc.Prepare(ctx, &terminalv1.PrepareRequest{
				Backend: name,
				Profile: p.profile,
				Folder:  folder,
			})
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					return
				}
				msg := scrubSlashError(err)
				p.app.Notify("error", label, msg)
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "sb-prep-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						prev.prepTarget = ""
						prev.prepLine = ""
						prev.prepIsErr = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescuePrepFocus(&prev)
						}
						return prev
					}
					prev.action = ""
					prev.prepIsErr = true
					prev.prepLine = msg
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			defer func() { _ = stream.Close() }()
			var lastLine, doneErr, streamErr string
			for {
				ev, rerr := stream.Receive()
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						abortedAfterMutate = true
					}
					return
				}
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						streamErr = scrubSlashError(rerr)
						p.app.Notify("error", label, streamErr)
					}
					break
				}
				if line := scrubSlashText(ev.GetLine()); line != "" {
					lastLine = line
					updateSbState(func(prev sysSandboxState) sysSandboxState {
						if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							return prev
						}
						prev.prepIsErr = false
						prev.prepLine = line
						return prev
					})
				}
				if ev.GetDone() {
					doneErr = scrubSlashText(ev.GetError())
				}
			}
			if ctx.Err() == context.Canceled || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if streamErr != "" {
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "sb-prep-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						prev.prepTarget = ""
						prev.prepLine = ""
						prev.prepIsErr = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescuePrepFocus(&prev)
						}
						return prev
					}
					prev.action = ""
					prev.prepIsErr = true
					prev.prepLine = streamErr
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			if doneErr != "" {
				p.app.Notify("error", label, doneErr)
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "sb-prep-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						prev.prepTarget = ""
						prev.prepLine = ""
						prev.prepIsErr = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescuePrepFocus(&prev)
						}
						return prev
					}
					prev.action = ""
					prev.prepIsErr = true
					prev.prepLine = doneErr
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			msg := cmp.Or(lastLine, label+" is prepared.")
			updateSbState(func(prev sysSandboxState) sysSandboxState {
				if prev.gen != gen || prev.actSeq != actSeq || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					return prev
				}
				prev.prepIsErr = false
				prev.prepLine = msg
				return prev
			})
			p.app.Notify("success", label, msg)
			rseq = seqRef.Current.Add(1)
			rctx, rcancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			nextResp, rerr := svc.Backends(rctx, &terminalv1.BackendsRequest{
				Profile: p.profile,
				Folder:  folder,
			})
			rcancel()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedAfterMutate = true
				}
				return
			}
			if seqRef.Current.Load() != rseq {
				wantFocus := ""
				if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					wantFocus = "sb-use-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.prepTarget = ""
						prev.prepLine = ""
						prev.prepIsErr = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescuePrepFocus(&prev)
						}
						return prev
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				return
			}
			if rerr == nil {
				wantFocus := ""
				if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					wantFocus = "sb-use-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen {
						return prev
					}
					next := prev
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.actSeq == actSeq {
							next.action = ""
							next.prepTarget = ""
							next.prepLine = ""
							next.prepIsErr = false
						}
						if prev.seq <= rseq {
							next.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							next.rollbackResync = true
							if prev.actSeq == actSeq {
								rescuePrepFocus(&next)
							}
						}
						return next
					}
					if prev.actSeq == actSeq {
						next.action = ""
						if wantFocus != "" {
							next.pendingFocus = wantFocus
						}
					}
					if prev.seq <= rseq {
						next.seq = rseq
						next.loadErr = ""
						next.resp = nextResp
						next.loading = false
						next.loaded = true
						next.rollbackResync = false
					}
					return next
				})
			} else {
				wantFocus := ""
				if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
					wantFocus = "sb-use-" + name
				}
				committed = true
				updateSbState(func(prev sysSandboxState) sysSandboxState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					prev.action = ""
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.prepTarget = ""
						prev.prepLine = ""
						prev.prepIsErr = false
						if prev.seq <= rseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							rescuePrepFocus(&prev)
						}
						return prev
					}
					if wantFocus != "" {
						prev.pendingFocus = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateSbState(func(prev sysSandboxState) sysSandboxState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						return prev
					})
				}
			}
		}()
	}

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	cardInnerW := max(16, contentW-2*L.CardX-2)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)
	actGap := max(L.GapInline, L.GapTextBtn)

	sbInitialPending := !offline && !loaded && resp == nil && loadErr == ""
	sbPending := loading || sbInitialPending

	var nodes []m.Node
	estH := 2 * padY

	if !offline && loadErr != "" {
		errMsg := "Failed to load sandbox backends: " + loadErr
		nodes = append(nodes, m.Text(errMsg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("sb-err"))
		estH += settingsWrappedLines(errMsg, contentW)
	}

	backends := resp.GetBackends()
	switch {
	case offline && len(backends) == 0:
		offMsg := "Not connected to server."
		nodes = append(nodes, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("sb-offline"))
		estH += settingsWrappedLines(offMsg, contentW)
	case !offline && sbPending && resp == nil:
		nodes = append(nodes, m.Spinner(m.SpinnerProps{Label: "Checking sandbox backends…"}).Key("sb-loading"))
		estH++
	case !offline && !sbPending && loadErr == "" && len(backends) == 0:
		nodes = append(nodes, m.Text("No sandbox backends reported.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("sb-empty"))
		estH++
	default:
		if offline {
			offMsg := "Not connected to server."
			nodes = append(nodes, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("sb-offline"))
			estH += settingsWrappedLines(offMsg, contentW)
		}
		if envVar := state.CleanText(resp.GetVariable()); envVar != "" {
			envMsg := fmt.Sprintf("Environment variable %s overrides the configured sandbox backend while set.", envVar)
			nodes = append(nodes, keyedNode("sb-env-override", cardBoxColored(L, th, th.Warning, true,
				m.HStack(
					m.Text("!", m.NewStyle().W(2).Fixed().FGColor(th.Warning).Bold().NoWrapText()),
					m.Text(envMsg, m.NewStyle().FGColor(th.Warning).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignStart)),
			)))
			estH += 2 + max(1, settingsWrappedLines(envMsg, max(12, cardInnerW-2)))
		}

		for idx, b := range backends {
			bk := b
			name := bk.GetName()
			if name == "" {
				name = fmt.Sprintf("backend-%d", idx)
			}
			title := cmp.Or(state.CleanText(bk.GetTitle()), name)
			selected := bk.GetSelected()
			ready := bk.GetReady()
			missing := bk.GetMissing()
			stateLbl := state.CleanText(bk.GetState())
			if stateLbl == "" {
				switch {
				case ready:
					stateLbl = "Ready"
				case missing:
					stateLbl = "Can't run"
				default:
					stateLbl = "Needs setup"
				}
			}
			stateCol := th.Warning
			switch {
			case ready || strings.EqualFold(stateLbl, "Ready"):
				stateCol = th.Success
			case missing || strings.EqualFold(stateLbl, "Can't run"):
				stateCol = th.Error
			}

			var tagNodes []m.Node
			tagsW := 0
			if selected {
				tagNodes = append(tagNodes, statusTag(th, "Active", th.Success))
				tagsW += m.StringWidth("Active")
				if stateLbl != "" {
					tagNodes = append(tagNodes,
						m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						statusTag(th, stateLbl, stateCol),
					)
					tagsW += 2*L.GapInline + 1 + m.StringWidth(stateLbl)
				}
			} else if stateLbl != "" {
				tagNodes = append(tagNodes, statusTag(th, stateLbl, stateCol))
				tagsW += m.StringWidth(stateLbl)
			}

			cardH := 2
			var cardRows []m.Node
			tagsRow := m.HStack(tagNodes...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
			if len(tagNodes) > 0 && m.StringWidth(title)+L.GapInline+tagsW <= cardInnerW {
				cardRows = append(cardRows, m.HStack(
					m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
					tagsRow,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)).Key("sb-hdr-"+name))
				cardH++
			} else {
				cardRows = append(cardRows, m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)).Key("sb-hdr-"+name))
				cardH += max(1, settingsWrappedLines(title, cardInnerW))
				if len(tagNodes) > 0 {
					cardRows = append(cardRows, tagsRow.Key("sb-hdr-tags-"+name))
					cardH++
				}
			}

			if about := state.CleanText(bk.GetAbout()); about != "" {
				cardRows = append(cardRows, m.Text(about, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("sb-about-"+name))
				cardH += max(1, settingsWrappedLines(about, cardInnerW))
			}

			cardSection := strings.TrimSpace(bk.GetSection())
			type sbCheckItem struct {
				ok      bool
				label   string
				state   string
				detail  string
				fix     string
				setting string
				setSec  string
				setKey  string
				actions []docNavAction
			}
			rawChecks := bk.GetChecks()
			parsedChecks := make([]sbCheckItem, 0, len(rawChecks))
			for j, ch := range rawChecks {
				chOk := ch.GetOk()
				fixRaw := ch.GetFix()
				if chOk {
					fixRaw = ""
				}
				cf := cleanDoctorFinding(ch.GetDetail(), fixRaw)
				chSet := strings.TrimSpace(ch.GetSetting())
				chSec, chKey := "", chSet
				if before, _, hasDot := strings.Cut(chSet, "."); hasDot {
					chSec = strings.ToLower(before)
				} else if chSet != "" {
					chSec = strings.ToLower(chSet)
					chKey = ""
				}
				parsedChecks = append(parsedChecks, sbCheckItem{
					ok:      chOk,
					label:   cmp.Or(state.CleanText(ch.GetLabel()), fmt.Sprintf("Check %d", j+1)),
					state:   state.CleanText(ch.GetState()),
					detail:  cf.detail,
					fix:     cf.fix,
					setting: chSet,
					setSec:  chSec,
					setKey:  chKey,
					actions: cf.actions,
				})
			}

			actionCovered := func(act docNavAction, setSec, setKey string) bool {
				if act.kind == "system" && act.target == "sandbox" {
					return true
				}
				if act.kind == "settings" {
					if cardSection != "" && p.openSettings != nil && act.key == "" &&
						(act.section == "" || strings.EqualFold(act.section, cardSection)) {
						return true
					}
					if setSec != "" || setKey != "" {
						if setKey != "" && act.key == setKey {
							return true
						}
						if act.key == "" && (act.section == "" || strings.EqualFold(act.section, setSec)) {
							return true
						}
					}
				}
				return false
			}

			var whyActions []docNavAction
			why := rewriteSlashFindingText(bk.GetWhy(), func(act docNavAction) {
				addDocNavAction(&whyActions, act)
			})
			showWhy := why != ""
			if showWhy {
				for _, item := range parsedChecks {
					if !item.ok && (item.detail == why || item.fix == why) {
						showWhy = false
						break
					}
				}
			}
			if showWhy {
				whyCol := th.Warning
				if missing {
					whyCol = th.Error
				}
				cardRows = append(cardRows, m.Box(m.Props{Key: "sb-why-" + name, Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
					m.Text(why, m.NewStyle().FGColor(whyCol).WrapMode(m.WrapWord)),
				))
				cardH += 1 + max(1, settingsWrappedLines(why, cardInnerW))

				var whyBtns []m.Node
				var whyWidths []int
				for k, act := range whyActions {
					covered := actionCovered(act, "", "")
					if !covered {
						for _, item := range parsedChecks {
							if item.setting != "" && actionCovered(act, item.setSec, item.setKey) {
								covered = true
								break
							}
						}
					}
					if covered {
						continue
					}
					whyBtnID := fmt.Sprintf("sb-why-nav-%s-%d", name, k)
					if btn := buildDocNavBtn(whyBtnID, act, p, th); btn != nil {
						whyBtns = append(whyBtns, keyedNode(whyBtnID, btn))
						whyWidths = append(whyWidths, m.StringWidth(act.label))
					}
				}
				if len(whyBtns) > 0 {
					cardRows = append(cardRows, keyedNode("sb-why-btns-"+name, wrapTextActionRow(L, whyBtns...)))
					btnLines := settingsWrapRowLines(whyWidths, L.GapTextBtn, cardInnerW)
					cardH += btnLines + max(0, btnLines-1)*L.GapWrapY
				}
			}

			if bk.GetPrepares() && !missing {
				if readies := scrubSlashText(bk.GetReadies()); readies != "" {
					cardRows = append(cardRows, m.Box(m.Props{Key: "sb-readies-" + name, Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
						m.RichText(m.Props{
							Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord),
						},
							m.S("Prepare: ", m.NewStyle().FGColor(th.FGSecondary).Bold()),
							m.S(readies, m.NewStyle().FGColor(th.FGSecondary)),
						),
					))
					cardH += 1 + max(1, settingsWrappedLines("Prepare: "+readies, cardInnerW))
				}
			}

			if prepTarget == name && prepLine != "" {
				if sbAction == "prep:"+name {
					cardRows = append(cardRows, m.Box(m.Props{
						Key:   "sb-prep-live-" + name,
						Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
					}, m.HStack(
						m.Spinner(m.SpinnerProps{}),
						m.Text(prepLine, m.NewStyle().FGColor(th.Primary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart))))
					cardH += 1 + max(1, settingsWrappedLines(prepLine, max(12, cardInnerW-2)))
				} else {
					pCol := th.Primary
					if prepIsErr {
						pCol = th.Error
					}
					cardRows = append(cardRows, m.Box(m.Props{
						Key:   "sb-prep-live-" + name,
						Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
					}, m.Text(prepLine, m.NewStyle().FGColor(pCol).WrapMode(m.WrapWord))))
					cardH += 1 + max(1, settingsWrappedLines(prepLine, cardInnerW))
				}
			}

			var actBtns []m.Node
			var actWidths []int
			if !selected {
				useCanUse := !selected && !missing
				useRole := m.RoleDefault
				if ready && useCanUse {
					useRole = m.RolePrimary
				}
				useLoading := sbAction == "use:"+name
				useW := m.StringWidth("Use") + 4
				if useLoading {
					useW += 2
				}
				actBtns = append(actBtns, keyedNode("sb-use-"+name, uiBtnLoading("sb-use-"+name, "Use", m.ButtonFlat, useRole, !useCanUse || sbControlsDisabled, useLoading, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin("sb-use-" + name)
					paneFocusedRef.Current.Store(true)
					useBackend(name, title)
				})))
				actWidths = append(actWidths, useW)
			}

			prepLoading := sbAction == "prep:"+name
			if bk.GetPrepares() {
				prepRole := m.RoleDefault
				if !ready && !missing {
					prepRole = m.RolePrimary
				}
				prepW := m.StringWidth("Prepare") + 4
				if prepLoading {
					prepW += 2
				}
				actBtns = append(actBtns, keyedNode("sb-prep-"+name, uiBtnLoading("sb-prep-"+name, "Prepare", m.ButtonFlat, prepRole, sbControlsDisabled || missing, prepLoading, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin("sb-prep-" + name)
					paneFocusedRef.Current.Store(true)
					prepareBackend(name, title)
				})))
				actWidths = append(actWidths, prepW)
			}
			if prepLoading {
				actBtns = append(actBtns, keyedNode("sb-prep-cancel-"+name, uiBtn("sb-prep-cancel-"+name, "Cancel", m.ButtonFlat, m.RoleDanger, false, func() {
					clickGuard.markClickOrigin("sb-prep-cancel-" + name)
					paneFocusedRef.Current.Store(true)
					cancelPrepare(name, true)
				})))
				actWidths = append(actWidths, m.StringWidth("Cancel")+4)
			}

			if cardSection != "" && p.openSettings != nil {
				targetSec := cardSection
				actBtns = append(actBtns, keyedNode("sb-cfg-"+name, flushTextBtn("sb-cfg-"+name, "Configure", th.Primary, func() {
					p.openSettings(targetSec, "")
				})))
				actWidths = append(actWidths, m.StringWidth("Configure"))
			}

			if len(actBtns) > 0 {
				cardRows = append(cardRows, m.Box(m.Props{Key: "sb-acts-" + name, Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
					m.HStack(actBtns...).Gap(0).Style(
						m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(actGap, L.GapWrapY).WrapItems(),
					),
				))
				actLines := settingsWrapRowLines(actWidths, actGap, cardInnerW)
				cardH += 1 + actLines + max(0, actLines-1)*L.GapWrapY
			}

			if len(parsedChecks) > 0 {
				cardRows = append(cardRows, m.Box(m.Props{Key: "sb-div-" + name, Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)}, m.Divider()))
				cardH += 2
				for j, item := range parsedChecks {
					chOk := item.ok
					glyph := "✓"
					gCol := th.Success
					stCol := th.FGSecondary
					if !chOk {
						glyph = "!"
						gCol = th.Warning
						stCol = th.Warning
						if missing {
							gCol = th.Error
							stCol = th.Error
						}
					}
					chLabel := item.label
					chState := item.state
					chDetail := item.detail
					chFix := item.fix

					var chkRows []m.Node
					var hdrNode m.Node
					hdrText := chLabel
					if chState != "" {
						hdrText = chLabel + " · " + chState
						hdrNode = m.RichText(m.Props{
							Style: m.NewStyle().Grow(1).MinW(0).WrapMode(m.WrapWord),
						},
							m.S(chLabel, m.NewStyle().FGColor(th.FG)),
							m.S(" · ", m.NewStyle().FGColor(th.FGSecondary)),
							m.S(chState, m.NewStyle().FGColor(stCol)),
						)
					} else {
						hdrNode = m.Text(chLabel, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord))
					}
					chkRows = append(chkRows, m.HStack(
						m.Text(glyph, m.NewStyle().W(2).Fixed().FGColor(gCol).Bold().NoWrapText()),
						hdrNode,
					).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("chk-hdr"))
					cardH += max(1, settingsWrappedLines(hdrText, max(12, cardInnerW-2)))

					if chDetail != "" {
						chkRows = append(chkRows, m.Text(chDetail, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord)).Key("chk-detail"))
						cardH += max(1, settingsWrappedLines(chDetail, max(12, cardInnerW-2)))
					}
					if chFix != "" && !chOk {
						chkRows = append(chkRows, m.RichText(m.Props{
							Key:   "chk-fix",
							Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord),
						},
							m.S("Fix: ", m.NewStyle().FGColor(th.FGSecondary).Bold()),
							m.S(chFix, m.NewStyle().FGColor(th.FG)),
						))
						cardH += max(1, settingsWrappedLines("Fix: "+chFix, max(12, cardInnerW-2)))
					}
					var chkNavBtns []m.Node
					var chkNavWidths []int
					if item.setting != "" && p.openSettings != nil {
						targetSec, targetKey := item.setSec, item.setKey
						setLbl := settingsNavLabel(targetSec, targetKey)
						setBtnID := fmt.Sprintf("sb-chk-set-%s-%d", name, j)
						chkNavBtns = append(chkNavBtns, keyedNode(setBtnID, flushTextBtn(setBtnID, setLbl, th.Primary, func() {
							p.openSettings(targetSec, targetKey)
						})))
						chkNavWidths = append(chkNavWidths, m.StringWidth(setLbl))
					}
					for k, act := range item.actions {
						if actionCovered(act, item.setSec, item.setKey) {
							continue
						}
						chkNavID := fmt.Sprintf("sb-chk-nav-%s-%d-%d", name, j, k)
						if btn := buildDocNavBtn(chkNavID, act, p, th); btn != nil {
							chkNavBtns = append(chkNavBtns, keyedNode(chkNavID, btn))
							chkNavWidths = append(chkNavWidths, m.StringWidth(act.label))
						}
					}
					if len(chkNavBtns) > 0 {
						chkRows = append(chkRows, m.Box(m.Props{
							Key:   "chk-nav",
							Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2),
						}, wrapTextActionRow(L, chkNavBtns...)))
						btnLines := settingsWrapRowLines(chkNavWidths, L.GapTextBtn, max(12, cardInnerW-2))
						cardH += btnLines + max(0, btnLines-1)*L.GapWrapY
					}
					chkSt := m.NewStyle().WPct(100)
					if j > 0 {
						chkSt = chkSt.PadTRBL(1, 0, 0, 0)
						cardH++
					}
					cardRows = append(cardRows, m.VStack(chkRows...).Gap(0).Style(chkSt).Key(fmt.Sprintf("sb-chk-%s-%d", name, j)))
				}
			}

			borderCol := th.Border
			if selected {
				borderCol = m.Mix(th.Border, th.Success, 0.45)
			}
			nodes = append(nodes, keyedNode("sb-card-"+name, cardBoxColored(L, th, borderCol, true, cardRows...)))
			estH += cardH
		}
	}

	estH += max(0, len(nodes)-1) * L.GapBlock
	scrolls := estH > availH

	focusTargetValid := func(id string) bool {
		if id == "sb-refresh" {
			return true
		}
		if id == "sb-scroll" {
			return scrolls
		}
		if offline {
			return false
		}
		if strings.HasPrefix(sbAction, "prep:") && id == "sb-prep-cancel-"+strings.TrimPrefix(sbAction, "prep:") {
			return true
		}
		if resp == nil || len(backends) == 0 || sbBusy {
			return false
		}
		for idx, b := range backends {
			name := b.GetName()
			if name == "" {
				name = fmt.Sprintf("backend-%d", idx)
			}
			if id == "sb-use-"+name {
				return !b.GetSelected() && !b.GetMissing()
			}
			if id == "sb-prep-"+name {
				return b.GetPrepares() && !b.GetMissing()
			}
			if id == "sb-cfg-"+name {
				return strings.TrimSpace(b.GetSection()) != "" && p.openSettings != nil
			}
			if p.openSettings != nil {
				for j, ch := range b.GetChecks() {
					if strings.TrimSpace(ch.GetSetting()) != "" && id == fmt.Sprintf("sb-chk-set-%s-%d", name, j) {
						return true
					}
				}
			}
		}
		return false
	}

	primaryFocusTarget := func() string {
		if offline {
			return "sb-refresh"
		}
		if strings.HasPrefix(sbAction, "prep:") {
			return "sb-prep-cancel-" + strings.TrimPrefix(sbAction, "prep:")
		}
		if resp != nil && len(backends) > 0 && !sbBusy {
			for idx, b := range backends {
				name := b.GetName()
				if name == "" {
					name = fmt.Sprintf("backend-%d", idx)
				}
				if !b.GetSelected() && !b.GetMissing() {
					return "sb-use-" + name
				}
				if b.GetPrepares() && !b.GetMissing() {
					return "sb-prep-" + name
				}
				if strings.TrimSpace(b.GetSection()) != "" && p.openSettings != nil {
					return "sb-cfg-" + name
				}
				if p.openSettings != nil {
					for j, ch := range b.GetChecks() {
						if strings.TrimSpace(ch.GetSetting()) != "" {
							return fmt.Sprintf("sb-chk-set-%s-%d", name, j)
						}
					}
				}
			}
		}
		if scrolls {
			return "sb-scroll"
		}
		return "sb-refresh"
	}

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if sbInitialPending {
				prom.pending = true
				prom.autoFallbackID = "sb-refresh"
				appHandle.SetFocus("sb-refresh")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(primaryFocusTarget())
			return nil
		}
		if prom.pending && !sbInitialPending {
			prom.cancel()
			appHandle.SetFocus(primaryFocusTarget())
		}
		return nil
	}, p.focusSeq, offline, sbInitialPending, loaded, resp, sbAction, sbBusy, scrolls, uiModalOpen)

	prevSbActionRef := m.UseRef(c, "")
	sbModalOpen := uiModalOpen || anyUIModalOpen()
	sbModalClosing, sbPostModalTick := useSysModalCloseDelay(c, sbModalOpen)
	useSysOfflineRefreshFocus(c, offline, sbModalOpen || sbModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocus("") }, "sb-refresh")
	m.UseLayoutEffect(c, func() m.Cleanup {
		wasPrepCancelUnmount := strings.HasPrefix(prevSbActionRef.Current, "prep:") && !strings.HasPrefix(sbAction, "prep:")
		prevSbActionRef.Current = sbAction
		isPrepCancelTarget := strings.HasPrefix(sbAction, "prep:") && pendingFocus == "sb-prep-cancel-"+strings.TrimPrefix(sbAction, "prep:")
		if resetPendingThisCommit || scopePendingReset || sbModalOpen || sbModalClosing || pendingFocus == "" || (!isPrepCancelTarget && sbBusy) || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "sb-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("sb-refresh")
			}
			return nil
		}
		immediatePrepRescue := !isPrepCancelTarget && target != "__sb_primary__" &&
			((strings.HasPrefix(target, "sb-prep-") && focusTargetValid(target)) ||
				(wasPrepCancelUnmount && resp != nil && len(backends) > 0))
		if !isPrepCancelTarget && !immediatePrepRescue && (sbRollbackResync || loading) {
			return nil
		}
		if target == "__sb_primary__" || !focusTargetValid(target) {
			if strings.HasPrefix(target, "sb-use-") {
				name := strings.TrimPrefix(target, "sb-use-")
				if focusTargetValid("sb-prep-" + name) {
					target = "sb-prep-" + name
				} else if focusTargetValid("sb-cfg-" + name) {
					target = "sb-cfg-" + name
				} else {
					target = primaryFocusTarget()
				}
			} else {
				target = primaryFocusTarget()
			}
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, sbAction, sbBusy, loading, sbRollbackResync, resp, loadErr, scrolls, uiModalOpen, scopePendingReset, sbModalClosing, sbPostModalTick)

	var hdrRight m.Node = refreshBtn("sb-refresh", "Refresh", func() { reload(true) })
	if offline {
		hdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			refreshBtn("sb-refresh", "Refresh", func() { reload(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	sbScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, sbScrollRef, p.profile, profileSwitchSeq)
	sbScrollRescue := useSysScrollFocusRescue(c, "sb-scroll", scrolls, func() string {
		t := primaryFocusTarget()
		if t == "sb-scroll" || (strings.HasPrefix(t, "sb-prep-cancel-") && (resp == nil || len(backends) == 0)) {
			return "sb-refresh"
		}
		return t
	})

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			sbScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocus("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			sbScrollRescue.onBlurCapture(ev)
			focusPromRef.Current.onBlurOutside(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingFocus("")
				}
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, "Sandbox"), hdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("sb-scroll", scrolls),
			Focusable: scrolls,
			HandleRef: sbScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(nodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, scrolls))),
	)
})
