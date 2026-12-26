package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	logsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

type systemProps struct {
	app           *state.App
	layout        Layout
	activeID      string
	onSelect      func(string)
	showRail      bool
	drawerOpen    bool
	onCloseDrawer func()
	activateSeq   uint64
	setupDue      bool
	onSubContext  func(string)
	services      []state.RPCService
	selectedSvc   string
	onSelectSvc   func(string)
	setRPCEscape  func(func() bool)
	openWorkspace func(id string)
	openSettings  func(sec, key string)
	openChat      func()
	linkRev       uint64
	profile       string
}

type sysActivateReq struct {
	id  string
	seq uint64
}

var systemComp = m.Component(func(c *m.Ctx, p systemProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	L := p.layout
	activeID := findNavDef(systemNavDefs, cmp.Or(p.activeID, "setup")).ID
	wideRail := (win.W <= 0 || win.W >= navRailBreakpoint) && p.showRail

	activateReq, updateActivateReq := m.UseUpdater(c, sysActivateReq{})
	lastActivateSeqRef := m.UseRef(c, uint64(0))

	dots := map[string]m.Color{}
	if p.setupDue {
		dots["setup"] = th.Warning
	}

	handleSelect := func(id string) {
		updateActivateReq(func(prev sysActivateReq) sysActivateReq {
			return sysActivateReq{id: "", seq: prev.seq}
		})
		if p.onSelect != nil {
			p.onSelect(id)
		}
	}
	handleActivate := func(id string) {
		target := findNavDef(systemNavDefs, id).ID
		updateActivateReq(func(prev sysActivateReq) sysActivateReq {
			return sysActivateReq{id: target, seq: prev.seq + 1}
		})
	}
	var openSubSystem func(string)
	if p.onSelect != nil {
		openSubSystem = func(id string) {
			target := findNavDef(systemNavDefs, id).ID
			p.onSelect(target)
			handleActivate(target)
		}
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.activateSeq > 0 && p.activateSeq != lastActivateSeqRef.Current {
			lastActivateSeqRef.Current = p.activateSeq
			handleActivate(activeID)
		}
		return nil
	}, p.activateSeq, activeID)

	destFocusSeq := uint64(0)
	if !p.drawerOpen && activateReq.id == activeID {
		destFocusSeq = activateReq.seq
	}

	return navShellComp(navShellProps{
		idPrefix:              "sys",
		title:                 "System",
		defs:                  systemNavDefs,
		activeID:              activeID,
		dots:                  dots,
		layout:                L,
		showRail:              p.showRail,
		drawerOpen:            p.drawerOpen,
		suppressRailAutoFocus: p.activateSeq > 0,
		onCloseDrawer:         p.onCloseDrawer,
		onSelect:              handleSelect,
		onActivate:            handleActivate,
		renderBody: func(paneW int) m.Node {
			sub := sysSubProps{
				app:           p.app,
				layout:        L,
				paneW:         paneW,
				focusSeq:      destFocusSeq,
				linkRev:       p.linkRev,
				profile:       p.profile,
				onSelect:      openSubSystem,
				openWorkspace: p.openWorkspace,
				openSettings:  p.openSettings,
				openChat:      p.openChat,
				onSubContext:  p.onSubContext,
			}
			switch activeID {
			case "status":
				return sysStatusComp(sub).Key("sys-dest-status")
			case "doctor":
				return sysDoctorOnlyComp(sub).Key("sys-dest-doctor")
			case "profiles":
				return sysProfilesOnlyComp(sub).Key("sys-dest-profiles")
			case "pause":
				return sysEmergencyStopComp(sub).Key("sys-dest-pause")
			case "approvals":
				return sysApprovalsComp(sub).Key("sys-dest-approvals")
			case "audit":
				return sysAuditComp(sub).Key("sys-dest-audit")
			case "vault":
				return sysVaultComp(sub).Key("sys-dest-vault")
			case "secrets":
				return sysSecretsComp(sub).Key("sys-dest-secrets")
			case "sandbox":
				return sysSandboxComp(sub).Key("sys-dest-sandbox")
			case "tools":
				return sysToolsOnlyComp(sub).Key("sys-dest-tools")
			case "programs":
				return sysProgramsComp(sub).Key("sys-dest-programs")
			case "service":
				return sysServiceComp(sub).Key("sys-dest-service")
			case "updates":
				return sysUpdatesComp(sub).Key("sys-dest-updates")
			case "backups":
				return sysBackupsComp(sub).Key("sys-dest-backups")
			case "server":
				return sysServerComp(sub).Key("sys-dest-server")
			case "peers":
				return sysPeersComp(sub).Key("sys-dest-peers")
			case "logs":
				return sysLogsComp(sub).Key("sys-dest-logs")
			case "rpc":
				return servicesComp(servicesProps{
					app:          p.app,
					layout:       L,
					paneW:        paneW,
					embedded:     wideRail,
					focusSeq:     destFocusSeq,
					linkRev:      p.linkRev,
					profile:      p.profile,
					services:     p.services,
					selected:     p.selectedSvc,
					onSelect:     p.onSelectSvc,
					setRPCEscape: p.setRPCEscape,
					onSubContext: p.onSubContext,
				}).Key("sys-dest-rpc")
			default:
				return sysSetupComp(sub).Key("sys-dest-setup")
			}
		},
	})
})

type sysSubProps struct {
	app           *state.App
	layout        Layout
	paneW         int
	focusSeq      uint64
	linkRev       uint64
	profile       string
	onSelect      func(string)
	openWorkspace func(string)
	openSettings  func(sec, key string)
	openChat      func()
	onSubContext  func(string)
}

// sysFocusPromoter tracks destination focus activation across async initial loads so focus
// lands on the primary content target once data arrives unless the user moves focus manually.
type sysFocusPromoter struct {
	lastSeq        uint64
	pending        bool
	autoFallbackID string
}

func (f *sysFocusPromoter) cancel() {
	f.pending = false
	f.autoFallbackID = ""
}

func (f *sysFocusPromoter) onFocusCapture(ev *m.FocusEvent) {
	if !f.pending {
		return
	}
	id := ""
	if ev != nil && ev.Target != nil {
		id = ev.Target.ID()
	}
	if f.autoFallbackID != "" && id == f.autoFallbackID {
		f.autoFallbackID = ""
		return
	}
	if ev == nil || ev.RelatedTarget == nil {
		return
	}
	f.cancel()
}

func (f *sysFocusPromoter) onBlurOutside(ev *m.FocusEvent) {
	if anyUIModalOpen() {
		return
	}
	if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
		f.cancel()
	}
}

// sysClickFocusGuard tracks the focused control inside a system pane so
// Matrix's post-OnClick drainFocus() does not cancel pendingFocus queued by
// clicking an unfocused control.
type sysClickFocusGuard struct {
	focusedID     string
	pendingOrigin string
}

func useSysClickFocusGuard(c *m.Ctx) *sysClickFocusGuard {
	return m.UseRef(c, &sysClickFocusGuard{}).Current
}

func (g *sysClickFocusGuard) markClickOrigin(originID string) {
	if originID != "" && g.focusedID != originID {
		g.pendingOrigin = originID
	} else {
		g.pendingOrigin = ""
	}
}

func (g *sysClickFocusGuard) clearOrigin() {
	g.pendingOrigin = ""
}

func (g *sysClickFocusGuard) onBlurOutside(ev *m.FocusEvent) {
	if ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
		g.focusedID = ""
		g.pendingOrigin = ""
	}
}

func (g *sysClickFocusGuard) shouldCancelPending(ev *m.FocusEvent, hasPending bool) bool {
	id := ""
	if ev != nil && ev.Target != nil {
		id = ev.Target.ID()
	}
	if id != "" {
		g.focusedID = id
	}
	if ev != nil && ev.RelatedTarget != nil && hasPending {
		if id != "" && ev.RelatedTarget.ID() == id {
			if g.pendingOrigin == id {
				g.pendingOrigin = ""
			}
			return false
		}
		if id != "" && g.pendingOrigin != "" && id == g.pendingOrigin {
			g.pendingOrigin = ""
			return false
		}
		g.pendingOrigin = ""
		return true
	}
	if id != "" {
		g.pendingOrigin = ""
	}
	return false
}

const (
	toolsColNameW          = 26
	toolsColNameWideW      = 32
	toolsColNameCompactW   = 20
	toolsColGroupW         = 14
	toggleChipColW         = 3
	toolsSplitBreakpoint   = 124
	profCardInnerBreak     = 76
	remCardInnerBreak      = 42
	logsInlineBreakpoint   = 100
	logsMergedBreakpoint   = 120
	logsMaxLines           = 500
	logsSearchInputW       = 34
	logsMergedSearchInputW = 20
	setupPickerTallMaxH    = 10
)

// sysEffectiveW returns the effective content pane width, falling back to winW when paneW is unset.
func sysEffectiveW(paneW, winW int) int {
	effW := paneW
	if effW <= 0 {
		effW = winW
	}
	if effW <= 0 {
		effW = 180
	}
	return effW
}

// sysEditorialContentW returns the usable text and control width inside a MaxFormW-constrained body.
func sysEditorialContentW(l Layout, effW int) int {
	bodyW := effW
	if l.MaxFormW > 0 && bodyW > l.MaxFormW {
		bodyW = l.MaxFormW
	}
	return max(20, bodyW-2*l.PaneX)
}

func focusableID(id string, focusable bool) string {
	if focusable {
		return id
	}
	return ""
}

// sysScrollFocusRescue tracks whether a conditional ScrollView directly holds
// focus and moves focus to a valid fallback target in UseLayoutEffect when
// Focusable flips from true to false, preventing focus.repair() from wrapping
// to the Top Bar.
type sysScrollFocusRescue struct {
	scrollID      string
	focused       bool
	pendingRescue bool
	prevScrollID  string
	prevScrolls   bool
}

func (r *sysScrollFocusRescue) onFocusCapture(ev *m.FocusEvent) {
	if ev == nil || ev.Target == nil {
		return
	}
	id := ev.Target.ID()
	if r.scrollID != "" && id == r.scrollID {
		r.focused = true
		r.pendingRescue = false
	} else if id != "" {
		r.focused = false
		r.pendingRescue = false
	}
}

func (r *sysScrollFocusRescue) onBlurCapture(ev *m.FocusEvent) {
	if anyUIModalOpen() {
		return
	}
	if ev == nil || ev.Target == nil {
		return
	}
	if r.scrollID != "" && ev.Target.ID() == r.scrollID {
		r.focused = false
		r.pendingRescue = false
	}
}

func useSysScrollFocusRescue(c *m.Ctx, scrollID string, scrolls bool, fallback func() string) *sysScrollFocusRescue {
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	ref := m.UseRef(c, &sysScrollFocusRescue{})
	r := ref.Current
	r.scrollID = scrollID
	m.UseLayoutEffect(c, func() m.Cleanup {
		prevID := r.prevScrollID
		prevScrolls := r.prevScrolls
		r.prevScrollID = scrollID
		r.prevScrolls = scrolls
		sameID := prevID != "" && prevID == scrollID
		if !sameID {
			r.focused = false
			r.pendingRescue = false
			return nil
		}
		if prevScrolls && !scrolls && r.focused {
			if anyUIModalOpen() {
				r.pendingRescue = true
				return nil
			}
			r.focused = false
			r.pendingRescue = false
			if appHandle.SetFocus != nil && fallback != nil {
				if fb := fallback(); fb != "" {
					appHandle.SetFocus(fb)
				}
			}
			return nil
		}
		if r.pendingRescue {
			if scrolls {
				r.pendingRescue = false
				return nil
			}
			if !anyUIModalOpen() {
				r.focused = false
				r.pendingRescue = false
				if appHandle.SetFocus != nil && fallback != nil {
					if fb := fallback(); fb != "" {
						appHandle.SetFocus(fb)
					}
				}
			}
		}
		return nil
	}, scrollID, scrolls, uiModalOpen)
	return r
}

func useSysProfileSwitchSeq(c *m.Ctx, app *state.App) uint64 {
	if app == nil {
		return 0
	}
	return m.UseStoreSelect(c, app.Link, func(l state.Link) uint64 { return l.ProfileSwitchSeq })
}

func useSysSwitchRollbackSeq(c *m.Ctx, app *state.App) uint64 {
	if app == nil {
		return 0
	}
	return m.UseStoreSelect(c, app.Link, func(l state.Link) uint64 { return l.SwitchRollbackSeq })
}

func sysProfileSwitchCurrent(app *state.App, expectedSeq uint64) bool {
	return app != nil && app.CheckProfileSeq(expectedSeq)
}

func sysCommittedProfileSeqMatches(app *state.App, expectedSeq uint64) bool {
	return app == nil || app.Link == nil || app.Link.Get().ProfileSwitchSeq == expectedSeq
}

func sysProfileLoadToken(app *state.App, expectedSwitchSeq uint64) (uint64, bool) {
	if app == nil {
		return 0, false
	}
	tokSwitchSeq, rollbackSeq, ok := app.ProfileSwitchToken()
	if !ok || tokSwitchSeq != expectedSwitchSeq {
		return 0, false
	}
	if app.Link != nil && app.Link.Get().ProfileSwitchSeq != expectedSwitchSeq {
		return 0, false
	}
	return rollbackSeq, true
}

func sysProfileLoadStable(app *state.App, expectedSwitchSeq, startRollbackSeq uint64) bool {
	if app == nil || !app.CheckProfileStable(expectedSwitchSeq, startRollbackSeq) {
		return false
	}
	return app.Link == nil || app.Link.Get().ProfileSwitchSeq == expectedSwitchSeq
}

func useSysScrollReset(c *m.Ctx, ref *m.Ref[*m.ScrollHandle], deps ...any) {
	mountedRef := m.UseRef(c, false)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if !mountedRef.Current {
			mountedRef.Current = true
			return nil
		}
		if h := ref.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		return nil
	}, deps...)
}

// useSysModalCloseDelay reports true on the exact commit a modal closes and
// schedules a follow-up foreground pass so pending focus handoffs run after
// Matrix FocusTrap's post-commit focus.repair().
func useSysModalCloseDelay(c *m.Ctx, modalOpen bool) (bool, uint64) {
	prevOpenRef := m.UseRef(c, modalOpen)
	tick, bumpTick := m.UseUpdater(c, uint64(0))
	closingNow := prevOpenRef.Current && !modalOpen
	m.UseLayoutEffect(c, func() m.Cleanup {
		wasOpen := prevOpenRef.Current
		prevOpenRef.Current = modalOpen
		if wasOpen && !modalOpen {
			bumpTick(func(n uint64) uint64 { return n + 1 })
		}
		return nil
	}, modalOpen)
	return closingNow, tick
}

// useSysOfflineRefreshFocus moves focus synchronously to refreshID in UseLayoutEffect
// when a pane transitions online to offline while focused, preventing focus.repair()
// from flashing the Top Bar before passive effects run.
func useSysOfflineRefreshFocus(c *m.Ctx, offline, modalBlocked bool, paneFocusedRef *m.Ref[*atomic.Bool], clickGuard *sysClickFocusGuard, clearPending func(), refreshID string) {
	appHandle := m.UseApp(c)
	prevOfflineRef := m.UseRef(c, offline)
	m.UseLayoutEffect(c, func() m.Cleanup {
		wentOffline := !prevOfflineRef.Current && offline
		prevOfflineRef.Current = offline
		if !wentOffline || !paneFocusedRef.Current.Load() || modalBlocked || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		if clickGuard != nil {
			clickGuard.clearOrigin()
		}
		if clearPending != nil {
			clearPending()
		}
		appHandle.SetFocus(refreshID)
		return nil
	}, offline, modalBlocked)
}

// sysEditorialPad constrains single-column editorial scroll bodies to MaxFormW with clean padding.
func sysEditorialPad(l Layout, scrolling bool) m.Style {
	py := max(1, l.PaneY)
	rightPad := l.PaneX
	if scrolling {
		rightPad = l.ScrollGap
	}
	return m.NewStyle().WPct(100).MaxW(l.MaxFormW).PadTRBL(py, rightPad, py, l.PaneX)
}

// cardScrollPad keeps at least 1 row of top and bottom breathing room around card columns,
// using ScrollGap on the right when a vertical scrollbar is shown and PaneX when static.
func cardScrollPad(l Layout, scrolling bool) m.Style {
	py := max(1, l.PaneY)
	rightPad := l.PaneX
	if scrolling {
		rightPad = l.ScrollGap
	}
	return m.NewStyle().WPct(100).PadTRBL(py, rightPad, py, l.PaneX)
}

// trimMetaPeriod strips a redundant single trailing period from dot-separated metadata fragments
// while preserving multi-dot ellipses.
func trimMetaPeriod(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "...") {
		s = strings.TrimRight(s, ".")
	}
	return strings.TrimSpace(s)
}

// cleanProgramNote removes redundant /programs slash hints when inline action buttons handle them
// and rewrites any remaining /programs commands into natural TUI guidance.
func cleanProgramNote(raw string, stripInstall, stripCheck bool) string {
	note := oneLineSummary(raw)
	if note == "" {
		return ""
	}
	return trimMetaPeriod(cleanProgramLine(note, stripInstall, stripCheck))
}

// cleanProgramText rewrites /programs and other CLI slash commands in package stream status,
// errors, warnings, and refusals into natural TUI guidance.
func cleanProgramText(raw string, stripInstall, stripCheck bool) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "/") {
		return s
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if cleaned := cleanProgramLine(trimmed, stripInstall, stripCheck); cleaned != "" {
			out = append(out, cleaned)
		}
	}
	return strings.Join(out, "\n")
}

func cleanProgramLine(line string, stripInstall, stripCheck bool) string {
	line = strings.TrimSpace(line)
	if line == "" || !strings.Contains(line, "/") {
		return line
	}
	hadDot := strings.HasSuffix(line, ".") && !strings.HasSuffix(line, "...")
	parts := strings.Split(line, ". ")
	var kept []string
	for _, part := range parts {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		lower := strings.ToLower(s)
		if stripInstall && strings.Contains(lower, "/programs install") {
			continue
		}
		if stripCheck && strings.Contains(lower, "/programs check") {
			continue
		}
		if strings.Contains(s, "/") {
			s = rewriteProgramSlashSpan(s)
		}
		s = trimMetaPeriod(s)
		if s != "" {
			kept = append(kept, s)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	out := strings.Join(kept, ". ")
	if hadDot && !strings.HasSuffix(out, ".") && !strings.HasSuffix(out, "!") && !strings.HasSuffix(out, "?") {
		out += "."
	}
	return out
}

func rewriteProgramSlashSpan(s string) string {
	progSubcmds := []string{
		"install", "check", "update", "pin", "unpin", "remove", "reset",
		"verify", "history", "log", "show", "list", "env", "environment", "resolve",
	}
	progClauseStop := []string{
		"to", "or", "and", "then", "so", "before", "after", "when", "if",
		"for", "with", "in", "on", "from", "again", "once", "until", "which",
	}
	progActionVerbs := []string{
		"pins", "installs", "reinstalls", "repairs", "uses", "updates",
		"retries", "deletes", "lists", "shows", "says", "succeeds", "takes", "would",
	}

	for scanFrom := 0; scanFrom < len(s); {
		rel := strings.IndexByte(s[scanFrom:], '/')
		if rel < 0 {
			break
		}
		i := scanFrom + rel
		if i > 0 && !isSlashStartBoundary(s[i-1]) {
			scanFrom = i + 1
			continue
		}
		cmdEnd := i + 1
		for cmdEnd < len(s) && ((s[cmdEnd] >= 'a' && s[cmdEnd] <= 'z') || (s[cmdEnd] >= 'A' && s[cmdEnd] <= 'Z')) {
			cmdEnd++
		}
		if cmdEnd == i+1 || (cmdEnd < len(s) && !isSlashEndBoundary(s[cmdEnd])) {
			scanFrom = cmdEnd
			continue
		}
		cmd := strings.ToLower(s[i+1 : cmdEnd])
		if cmd != "programs" && cmd != "packages" {
			scanFrom = cmdEnd
			continue
		}

		cmdStart := i
		argsEnd := cmdEnd
		hasBacktick := cmdStart > 0 && s[cmdStart-1] == '`'
		if hasBacktick {
			cmdStart--
		}

		subcmd := ""
		hp := false
		if tok, np, thp, ok := readNextToken(s, argsEnd); ok && slices.Contains(progSubcmds, strings.ToLower(tok)) {
			subcmd = strings.ToLower(tok)
			argsEnd = np
			hp = thp
			for !hp {
				nt, nnp, nhp, nok := readNextToken(s, argsEnd)
				if !nok {
					break
				}
				lowNT := strings.ToLower(nt)
				if slices.Contains(progClauseStop, lowNT) || slices.Contains(progActionVerbs, lowNT) {
					break
				}
				argsEnd = nnp
				hp = nhp
			}
		}
		if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
			argsEnd++
		}

		leadWord, leadStart := findPrecedingLead(s[:cmdStart])
		spanStart := cmdStart
		includeLead := func() {
			if leadWord != "" {
				spanStart = leadStart
			}
		}
		isPrepLead := leadWord == "with" || leadWord == "via" || leadWord == "using" ||
			leadWord == "in" || leadWord == "under" || leadWord == "from" || leadWord == "at"
		isVerbLead := leadWord == "run" || leadWord == "use" || leadWord == "try" ||
			leadWord == "send" || leadWord == "open"
		afterUntil := false
		if leadWord == "" {
			prevTrim := strings.TrimRight(s[:cmdStart], " \t")
			if strings.HasSuffix(strings.ToLower(prevTrim), "until") {
				cut := len(prevTrim) - len("until")
				if cut == 0 || isSlashStartBoundary(prevTrim[cut-1]) {
					afterUntil = true
				}
			}
		}

		afterTok, afterPos, afterHP, hasAfter := "", argsEnd, false, false
		if !hp {
			afterTok, afterPos, afterHP, hasAfter = readNextToken(s, argsEnd)
		}
		lowAfter := strings.ToLower(afterTok)

		var repl string
		switch {
		case afterUntil:
			switch subcmd {
			case "install":
				repl = "installing it"
			case "update":
				repl = "updating it"
			case "check":
				repl = "running Check"
			default:
				repl = "Programs"
			}
		case isVerbLead:
			includeLead()
			switch subcmd {
			case "check":
				repl = "run Check"
			case "install":
				repl = "run Install"
			case "update":
				repl = "run Update"
			case "verify":
				repl = "run Verify"
			case "pin":
				repl = "pin a version"
			case "history", "log":
				repl = "open Logs"
			default:
				repl = "open Programs"
			}
		case isPrepLead:
			includeLead()
			switch subcmd {
			case "check":
				repl = "with Check"
			case "install":
				if strings.Contains(strings.ToLower(s[:spanStart]), "install") {
					repl = "in Programs"
				} else {
					repl = "using Install"
				}
			case "update":
				if strings.Contains(strings.ToLower(s[:spanStart]), "update") {
					repl = "in Programs"
				} else {
					repl = "using Update"
				}
			case "pin":
				repl = "by pinning a version"
			default:
				if leadWord == "from" {
					repl = "from Programs"
				} else {
					repl = "in Programs"
				}
			}
		case subcmd == "pin" && hasAfter && lowAfter == "pins":
			argsEnd = afterPos
			repl = "pin"
			if !afterHP {
				if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
					lowNT := strings.ToLower(nt)
					if lowNT == "one" {
						argsEnd = nnp
						repl = "pin a version before installing"
					} else if lowNT == "another" && !nhp {
						if vt, vnp, _, vok := readNextToken(s, nnp); vok && strings.EqualFold(vt, "version") {
							argsEnd = vnp
							repl = "pin another version to switch"
						}
					}
				}
			}
		case subcmd == "check" && hasAfter && (lowAfter == "repairs" || lowAfter == "reinstalls" || lowAfter == "retries"):
			argsEnd = afterPos
			switch lowAfter {
			case "repairs":
				repl = "run Check to repair"
			case "reinstalls":
				repl = "run Check to reinstall"
			default:
				repl = "run Check to retry"
			}
		case subcmd == "install" && hasAfter && (lowAfter == "installs" || lowAfter == "reinstalls" || lowAfter == "uses"):
			argsEnd = afterPos
			switch lowAfter {
			case "installs":
				repl = "use Install to install"
			case "reinstalls":
				repl = "use Install to reinstall"
			default:
				repl = "use Install to use"
			}
		case subcmd == "update" && hasAfter && (lowAfter == "updates" || lowAfter == "reinstalls"):
			argsEnd = afterPos
			if lowAfter == "updates" {
				repl = "use Update to update"
			} else {
				repl = "use Update to reinstall"
			}
		case subcmd == "verify" && hasAfter && lowAfter == "deletes":
			argsEnd = afterPos
			repl = "run Verify to delete"
		case subcmd == "history":
			if hasAfter && lowAfter == "says" {
				argsEnd = afterPos
				repl = "Logs shows"
			} else {
				repl = "Logs"
			}
		case subcmd == "log":
			repl = "Logs"
		case subcmd == "" && hasAfter && lowAfter == "lists":
			repl = "Programs"
			if !afterHP {
				if nt, nnp, nhp, nok := readNextToken(s, afterPos); nok && strings.EqualFold(nt, "the") && !nhp {
					if pt, pnp, _, pok := readNextToken(s, nnp); pok && strings.EqualFold(pt, "programs") {
						argsEnd = pnp
						repl = "see the Programs list"
					}
				}
			}
		default:
			switch subcmd {
			case "check":
				repl = "Check"
			case "install":
				repl = "Install"
			case "update":
				repl = "Update"
			case "verify":
				repl = "Verify"
			case "pin":
				repl = "pin a version"
			default:
				repl = "Programs"
			}
		}

		if isSentenceStart(s[:spanStart]) {
			repl = capitalizeFirst(repl)
		}
		s = s[:spanStart] + repl + s[argsEnd:]
		scanFrom = spanStart + len(repl)
	}

	if strings.Contains(s, "/") {
		return rewriteSlashFindingText(s, nil)
	}
	return cleanFindingPunctuation(s)
}

// formatBackupScheduleCompact returns concise schedule tags for Backups headers.
func formatBackupScheduleCompact(raw string) string {
	sched := strings.TrimSpace(state.CleanText(raw))
	switch strings.ToLower(sched) {
	case "", "off":
		return "Manual"
	case "snapshot":
		return "Auto"
	case "full":
		return "Auto full"
	default:
		return humanLabel(sched)
	}
}

func cleanSetupCopy(s string) string {
	s = state.CleanText(s)
	if s == "" || !strings.Contains(s, "/") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.Contains(line, "/") {
			lines[i] = rewriteSlashFindingText(line, nil)
		}
	}
	return strings.Join(lines, "\n")
}

func isCJKRune(r rune) bool {
	return (r >= 0x2E80 && r <= 0x9FFF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFF00 && r <= 0xFFEF)
}

// stripCJKGlosses drops parenthetical non-Latin CJK glosses and stray CJK runs
// so table summaries render cleanly in terminal monospace fonts.
func stripCJKGlosses(s string) string {
	runes := []rune(s)
	var out []rune
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == '(' || r == '（' {
			closeR := ')'
			if r == '（' {
				closeR = '）'
			}
			depth := 1
			j := i + 1
			hasCJK := false
			for j < len(runes) && depth > 0 {
				cr := runes[j]
				if isCJKRune(cr) {
					hasCJK = true
				}
				if cr == '(' || cr == '（' {
					depth++
				} else if cr == closeR || cr == ')' || cr == '）' {
					depth--
				}
				j++
			}
			if depth == 0 && hasCJK {
				out = append(out, ' ')
				i = j
				continue
			}
		}
		if isCJKRune(r) {
			out = append(out, ' ')
			i++
			continue
		}
		out = append(out, r)
		i++
	}
	res := string(out)
	res = strings.ReplaceAll(res, "()", "")
	res = strings.Join(strings.Fields(res), " ")
	res = strings.ReplaceAll(res, " ,", ",")
	res = strings.ReplaceAll(res, " .", ".")
	res = strings.ReplaceAll(res, " ;", ";")
	res = strings.ReplaceAll(res, " :", ":")
	for strings.Contains(res, ",,") {
		res = strings.ReplaceAll(res, ",,", ",")
	}
	res = strings.ReplaceAll(res, ", ,", ",")
	res = strings.TrimLeft(res, " ,;/·-")
	res = strings.TrimRight(res, " ,;/·-")
	return strings.TrimSpace(res)
}

// oneLineSummary returns the first non-empty line with basic Markdown markers
// removed, CJK glosses stripped, and whitespace collapsed to one line.
func oneLineSummary(s string) string {
	s = state.CleanText(s)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		trimmed := strings.TrimLeft(line, "#")
		if len(trimmed) < len(line) && strings.HasPrefix(trimmed, " ") {
			line = strings.TrimSpace(trimmed)
		}
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			line = strings.TrimSpace(line[2:])
		}
		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "__", "")
		line = strings.ReplaceAll(line, "`", "")
		line = stripCJKGlosses(line)
		if fields := strings.Fields(line); len(fields) > 0 {
			return strings.Join(fields, " ")
		}
	}
	return ""
}

func humanLogTitle(name, title string) string {
	label := strings.TrimSpace(cmp.Or(title, name))
	switch strings.ToLower(label) {
	case "icebath", "icebath.log":
		return "Server log"
	case "warnings and errors":
		return "Warnings and errors"
	}
	return cmp.Or(label, name)
}

func normalizeLogLevel(tok string) string {
	clean := strings.Trim(tok, "[]():,")
	switch strings.ToUpper(clean) {
	case "INFO":
		return "INFO"
	case "WARN", "WARNING":
		return "WARN"
	case "ERROR", "ERR":
		return "ERROR"
	case "FATAL":
		return "FATAL"
	case "DEBUG":
		return "DEBUG"
	case "TRACE":
		return "TRACE"
	}
	return ""
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func looksLikeLogTime(tok string) bool {
	return len(tok) >= 8 && tok[2] == ':' && tok[5] == ':' &&
		isASCIIDigits(tok[0:2]) && isASCIIDigits(tok[3:5]) && isASCIIDigits(tok[6:8])
}

func looksLikeLogDate(tok string) bool {
	if looksLikeLogTime(tok) {
		return true
	}
	return len(tok) >= 10 && isASCIIDigits(tok[0:4]) && (tok[4] == '-' || tok[4] == '/') &&
		isASCIIDigits(tok[5:7]) && (tok[7] == '-' || tok[7] == '/') && isASCIIDigits(tok[8:10])
}

// parseLogLine splits a log line into optional timestamp, normalized severity level, and message body.
func parseLogLine(line string) (ts, level, body string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", "", ""
	}
	if strings.HasPrefix(trimmed, "time=") {
		var bodyParts []string
		rest := trimmed
		for rest != "" {
			tok := rest
			if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
				tok = rest[:sp]
				rest = strings.TrimLeft(rest[sp:], " \t")
			} else {
				rest = ""
			}
			if strings.HasPrefix(tok, "time=") && ts == "" {
				ts = strings.TrimPrefix(tok, "time=")
				continue
			}
			if strings.HasPrefix(tok, "level=") && level == "" {
				if lv := normalizeLogLevel(strings.TrimPrefix(tok, "level=")); lv != "" {
					level = lv
					continue
				}
			}
			if strings.HasPrefix(tok, "msg=\"") && !strings.HasSuffix(tok, "\"") {
				msgParts := []string{tok}
				for rest != "" {
					if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
						next := rest[:sp]
						rest = strings.TrimLeft(rest[sp:], " \t")
						msgParts = append(msgParts, next)
						if strings.HasSuffix(next, "\"") && !strings.HasSuffix(next, "\\\"") {
							break
						}
					} else {
						msgParts = append(msgParts, rest)
						rest = ""
						break
					}
				}
				bodyParts = append(bodyParts, strings.Join(msgParts, " "))
				continue
			}
			bodyParts = append(bodyParts, tok)
		}
		return ts, level, strings.Join(bodyParts, " ")
	}

	rest := trimmed
	nextTok := func() (tok, rem string) {
		if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
			return rest[:sp], strings.TrimLeft(rest[sp:], " \t")
		}
		return rest, ""
	}

	tok, rem := nextTok()
	if looksLikeLogDate(tok) {
		ts = tok
		rest = rem
		if rest != "" {
			t2, r2 := nextTok()
			if looksLikeLogTime(t2) {
				ts += " " + t2
				rest = r2
			}
		}
	}
	if rest != "" {
		tok, rem = nextTok()
		if lv := normalizeLogLevel(tok); lv != "" {
			level = lv
			rest = rem
		}
	}
	return ts, level, rest
}

func formatLogRecord(rec *logsv1.Record) string {
	if rec == nil {
		return ""
	}
	if line := cmp.Or(rec.GetLine(), rec.GetText()); line != "" {
		return state.CleanText(line)
	}
	var parts []string
	if t := rec.GetTime(); t != nil && t.IsValid() {
		parts = append(parts, t.AsTime().Local().Format("15:04:05"))
	}
	if lv := normalizeLogLevel(rec.GetLevel()); lv != "" {
		parts = append(parts, lv)
	}
	if comp := strings.TrimSpace(rec.GetComponent()); comp != "" {
		parts = append(parts, "["+comp+"]")
	}
	if msg := strings.TrimSpace(rec.GetMessage()); msg != "" {
		parts = append(parts, msg)
	}
	return state.CleanText(strings.Join(parts, " "))
}

type logDisplayRow struct {
	key    string
	recIdx int
	ts     string
	level  string
	body   string
	cont   bool
}

func buildLogDisplayRows(lines []string, availW int) (rows []logDisplayRow, tsW int, hasLevel bool, prefixW int) {
	type parsedLog struct {
		ts    string
		level string
		body  string
	}
	parsed := make([]parsedLog, 0, len(lines))
	sharedDate := ""
	allSameDate := true
	hasTimestamp := false
	for _, line := range lines {
		ts, level, body := parseLogLine(line)
		if ts != "" {
			hasTimestamp = true
			if len(ts) >= 11 && ts[4] == '-' && ts[7] == '-' && (ts[10] == ' ' || ts[10] == 'T') {
				d := ts[:10]
				if sharedDate == "" {
					sharedDate = d
				} else if sharedDate != d {
					allSameDate = false
				}
			} else {
				allSameDate = false
			}
		}
		if level != "" {
			hasLevel = true
		}
		parsed = append(parsed, parsedLog{ts: ts, level: level, body: body})
	}
	elideDate := hasTimestamp && allSameDate && sharedDate != ""
	for i := range parsed {
		if elideDate && len(parsed[i].ts) >= 11 {
			parsed[i].ts = strings.TrimSpace(parsed[i].ts[11:])
		}
		if w := m.StringWidth(parsed[i].ts); w > tsW {
			tsW = w
		}
	}
	if tsW > 0 {
		prefixW += tsW + 1
	}
	if hasLevel {
		prefixW += 6
	}
	bodyW := max(20, availW-prefixW)
	rows = make([]logDisplayRow, 0, len(parsed))
	for i, pl := range parsed {
		wrapped := m.WrapText(pl.body, bodyW, m.WrapWord)
		if len(wrapped) == 0 {
			wrapped = []string{""}
		}
		for j, part := range wrapped {
			rows = append(rows, logDisplayRow{
				key:    fmt.Sprintf("lr-%d-%d", i, j),
				recIdx: i,
				ts:     pl.ts,
				level:  pl.level,
				body:   part,
				cont:   j > 0,
			})
		}
	}
	return rows, tsW, hasLevel, prefixW
}

// splitDetectedLine separates any "Detected: ..." summary onto its own line
// so setup inspection cards keep the status sentence readable and highlight detected options.
func splitDetectedLine(said string, offers []string) (body, detected string) {
	body = said
	if idx := strings.Index(said, "Detected: "); idx >= 0 {
		body = strings.TrimSpace(said[:idx])
		rest := strings.TrimSpace(said[idx+len("Detected: "):])
		if rest != "" {
			detected = "Detected: " + rest
		}
	}
	if detected == "" && len(offers) > 0 {
		detected = "Detected: " + strings.Join(offers, ", ")
	}
	return body, detected
}

func cleanStatusSectionTitle(raw string) string {
	title := state.CleanText(raw)
	if strings.EqualFold(title, "icebath") {
		return "icebath"
	}
	return title
}

func condenseStatusValue(val string) string {
	val = state.CleanText(val)
	if l, r, ok := strings.Cut(val, " → "); ok && strings.TrimSpace(l) == strings.TrimSpace(r) {
		val = strings.TrimSpace(l)
	}
	if strings.EqualFold(val, "0 shares") || strings.EqualFold(val, "0 peers") {
		return "0"
	}
	if strings.Contains(strings.ToLower(val), "embeds an icebath server at ") {
		if _, rest, ok := strings.Cut(val, "embeds an icebath server at "); ok {
			if addr, dur, hasDur := strings.Cut(rest, " for "); hasDur {
				addr = strings.TrimSpace(addr)
				dur = strings.TrimRight(strings.TrimSpace(dur), ".")
				if addr != "" && dur != "" {
					return fmt.Sprintf("Embedded server at %s (%s)", addr, dur)
				}
			}
			addr := strings.TrimRight(strings.TrimSpace(rest), ".")
			if addr != "" {
				return "Embedded server at " + addr
			}
		}
	}
	return val
}

// isSettingsCTAPhrase reports whether a clause before/after "/settings <key>" exists solely
// to direct the user to run that slash command.
func isSettingsCTAPhrase(before, after string) bool {
	b := strings.ToLower(strings.TrimSpace(before))
	for range 2 {
		trimmed := false
		for _, lead := range []string{"with", "in", "via", "under", "from", "at", "using", "run", "use", "open", "see", "send"} {
			if strings.HasSuffix(b, " "+lead) {
				b = strings.TrimSpace(b[:len(b)-len(lead)-1])
				trimmed = true
				break
			}
			if b == lead {
				b = ""
				trimmed = true
				break
			}
		}
		if !trimmed {
			break
		}
	}
	b = strings.TrimRight(b, " \t,;:-")
	a := strings.ToLower(strings.Trim(strings.TrimSpace(after), ".,;:!?"))
	validBefore := false
	switch b {
	case "", "turn on", "turn it on", "turn this on", "turn them on",
		"switch on", "switch it on", "switch this on",
		"enable", "enable it", "enable this", "enable them",
		"configure", "configure it", "configure this",
		"set", "set it", "set this", "change", "change it", "change this",
		"adjust", "adjust it", "update", "update it", "check", "check it",
		"edit", "edit it",
		"you can turn it on", "you can enable it", "you can configure it",
		"you can set it", "you can change it",
		"to turn it on", "to enable it", "to configure it":
		validBefore = true
	}
	if !validBefore {
		return false
	}
	switch a {
	case "", "to continue", "to enable", "to enable it", "to turn it on",
		"to use it", "to use this", "to configure", "to configure it", "first":
		return true
	}
	return false
}

// extractSettingsSlashHint parses an inline "/settings <key>" hint out of descriptive copy,
// strips pure CTA sentences whose sole purpose is invoking that command, and returns cleaned prose
// along with the setting key for a direct Settings link.
func extractSettingsSlashHint(raw string) (cleaned, settingKey string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", ""
	}
	low := strings.ToLower(text)
	idx := strings.Index(low, "/settings ")
	if idx < 0 {
		return text, ""
	}
	after := text[idx+len("/settings "):]
	end := 0
	for end < len(after) && !unicode.IsSpace(rune(after[end])) {
		end++
	}
	token := after[:end]
	key := strings.Trim(token, ".,;:!?()[]'\"`")
	if key == "" {
		return text, ""
	}
	origEndedDot := strings.HasSuffix(text, ".")
	trailingPunct := ""
	if p := strings.TrimLeft(token[len(key):], ")]'\"`"); len(p) > 0 && strings.ContainsRune(".!?", rune(p[0])) {
		trailingPunct = p[:1]
	}

	// Drop parenthetical hints such as "(see /settings foo.bar)".
	if openIdx := strings.LastIndex(text[:idx], "("); openIdx >= 0 && !strings.Contains(text[openIdx:idx], ")") {
		closeRel := strings.Index(text[idx+len("/settings "):], ")")
		if closeRel >= 0 {
			closeIdx := idx + len("/settings ") + closeRel
			beforeParen := strings.TrimRight(text[:openIdx], " \t")
			afterParen := strings.TrimLeft(text[closeIdx+1:], " \t")
			if strings.HasPrefix(afterParen, ".") || strings.HasPrefix(afterParen, ",") || strings.HasPrefix(afterParen, ";") {
				cleaned = beforeParen + afterParen
			} else if beforeParen != "" && afterParen != "" {
				cleaned = beforeParen + " " + afterParen
			} else {
				cleaned = beforeParen + afterParen
			}
			cleaned = strings.TrimSpace(strings.Join(strings.Fields(cleaned), " "))
			return cleaned, key
		}
	}

	// Isolate the sentence or semicolon clause containing "/settings <key>".
	clauseStart := 0
	for _, sep := range []string{". ", "! ", "? ", "; "} {
		if pos := strings.LastIndex(text[:idx], sep); pos >= 0 && pos+len(sep) > clauseStart {
			clauseStart = pos + len(sep)
		}
	}
	afterPos := idx + len("/settings ") + end
	clauseEnd := len(text)
	if trailingPunct != "" {
		clauseEnd = afterPos
	} else {
		for _, sep := range []string{". ", "! ", "? ", "; "} {
			if rel := strings.Index(text[afterPos:], sep); rel >= 0 && afterPos+rel+1 < clauseEnd {
				clauseEnd = afterPos + rel + 1
			}
		}
	}

	prefix := strings.TrimSpace(text[:clauseStart])
	sentBefore := strings.TrimSpace(text[clauseStart:idx])
	sentAfter := strings.TrimSpace(text[afterPos:clauseEnd])
	suffix := strings.TrimSpace(text[clauseEnd:])

	if isSettingsCTAPhrase(sentBefore, sentAfter) {
		if strings.HasSuffix(prefix, ";") {
			prefix = strings.TrimRight(prefix, "; ")
			if suffix == "" && origEndedDot {
				prefix += "."
			}
		}
		switch {
		case prefix != "" && suffix != "":
			cleaned = prefix + " " + suffix
		case prefix != "":
			cleaned = prefix
		default:
			cleaned = suffix
		}
		cleaned = strings.TrimSpace(strings.Join(strings.Fields(cleaned), " "))
		return cleaned, key
	}

	// Keep informative sentences intact by replacing the raw slash command with "Settings".
	bLow := strings.ToLower(sentBefore)
	repl := "Settings"
	if strings.HasSuffix(bLow, " with") {
		sentBefore = strings.TrimRight(sentBefore[:len(sentBefore)-len(" with")], " \t")
		repl = "in Settings"
	} else if bLow == "with" {
		sentBefore = ""
		repl = "In Settings"
	}
	rebuilt := strings.TrimSpace(sentBefore + " " + repl)
	if trailingPunct != "" {
		rebuilt += trailingPunct
	}
	if sentAfter != "" {
		if strings.HasPrefix(sentAfter, ".") || strings.HasPrefix(sentAfter, ",") || strings.HasPrefix(sentAfter, ";") {
			rebuilt += sentAfter
		} else {
			rebuilt += " " + sentAfter
		}
	}
	parts := make([]string, 0, 3)
	if prefix != "" {
		parts = append(parts, prefix)
	}
	if rebuilt != "" {
		parts = append(parts, rebuilt)
	}
	if suffix != "" {
		parts = append(parts, suffix)
	}
	cleaned = strings.TrimSpace(strings.Join(parts, " "))
	return cleaned, key
}

// capitalizeFirst uppercases the first rune of s when it starts with a lowercase letter.
func capitalizeFirst(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	runes := []rune(s)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// extractSetupSlashHint parses an inline "/setup" or "/setup <subcmd>" command out of status copy
// so status rows render clean prose alongside a direct Setup link.
func extractSetupSlashHint(raw string) (cleaned, setupArg string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", ""
	}
	low := strings.ToLower(text)
	idx := strings.Index(low, "/setup")
	if idx < 0 {
		return text, ""
	}
	endCmd := idx + len("/setup")
	if endCmd < len(text) && !unicode.IsSpace(rune(text[endCmd])) && !strings.ContainsRune(".,;:!?()[]'\"`", rune(text[endCmd])) {
		return text, ""
	}

	subcmds := []string{"start", "model", "resume", "rerun", "skip", "blank", "status", "reset", "finish", "continue", "again", "modes", "next", "test", "reviewed", "unskip"}
	stopWords := []string{"to", "from", "for", "in", "on", "with", "and", "or", "at", "by", "as", "if", "when", "then"}

	after := text[endCmd:]
	arg := ""
	restAfter := after
	trimmedAfter := strings.TrimLeft(after, " \t")
	if trimmedAfter != "" && !strings.ContainsRune(".,;:!?()[]'\"`", rune(trimmedAfter[0])) {
		tokEnd := 0
		for tokEnd < len(trimmedAfter) && !unicode.IsSpace(rune(trimmedAfter[tokEnd])) && !strings.ContainsRune(".,;:!?()[]'\"`", rune(trimmedAfter[tokEnd])) {
			tokEnd++
		}
		tok := trimmedAfter[:tokEnd]
		lowTok := strings.ToLower(tok)
		rem := trimmedAfter[tokEnd:]
		remTrim := strings.TrimSpace(rem)
		atBoundary := remTrim == "" || strings.ContainsRune(".,;:!?)", rune(remTrim[0]))
		if slices.Contains(subcmds, lowTok) || (atBoundary && !slices.Contains(stopWords, lowTok)) {
			arg = lowTok
			restAfter = rem
		}
	}

	// Drop parenthetical hints such as "(run /setup start)".
	if openIdx := strings.LastIndex(text[:idx], "("); openIdx >= 0 && !strings.Contains(text[openIdx:idx], ")") {
		if closeRel := strings.Index(restAfter, ")"); closeRel >= 0 {
			beforeParen := strings.TrimRight(text[:openIdx], " \t")
			afterParen := strings.TrimSpace(restAfter[closeRel+1:])
			cleaned = strings.TrimSpace(strings.Join(strings.Fields(beforeParen+" "+afterParen), " "))
			return cleaned, cmp.Or(arg, "setup")
		}
	}

	before := strings.TrimRight(text[:idx], " \t")
	for _, lead := range []string{"run", "use", "try", "open", "via", "in", "with", "send"} {
		bLow := strings.ToLower(before)
		if strings.HasSuffix(bLow, " "+lead) {
			before = strings.TrimRight(before[:len(before)-len(lead)-1], " \t")
			break
		}
		if bLow == lead {
			before = ""
			break
		}
	}
	rest := strings.TrimSpace(strings.TrimLeft(restAfter, " \t.,;:"))
	before = strings.TrimRight(before, " \t,;:-(")

	restLow := strings.ToLower(strings.TrimRight(rest, ".!?"))
	if strings.Contains(restLow, "/setup") {
		rest = ""
		restLow = ""
	}
	beforeComplete := strings.HasSuffix(before, ".") || strings.HasSuffix(before, "!") || strings.HasSuffix(before, "?")
	switch {
	case before != "" && beforeComplete && (rest == "" || strings.HasPrefix(restLow, "to ")):
		cleaned = before
	case before != "" && rest != "":
		cleaned = before + " " + rest
	case before != "":
		cleaned = before
	case restLow == "" || restLow == "to continue" || restLow == "to finish" || restLow == "to get started":
		if arg == "model" {
			cleaned = "Configure a model in Setup."
		} else {
			cleaned = "Finish setup to continue."
		}
	case strings.HasPrefix(restLow, "to "):
		if arg == "model" {
			cleaned = "Configure a model in Setup."
		} else {
			cleaned = "Finish setup " + rest
		}
	default:
		cleaned = capitalizeFirst(rest)
	}
	cleaned = strings.TrimSpace(strings.Join(strings.Fields(cleaned), " "))
	return cleaned, cmp.Or(arg, "setup")
}

// cleanPauseNotice strips raw /unpause slash syntax from Emergency Stop notices and status copy.
func cleanPauseNotice(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" || !strings.Contains(strings.ToLower(s), "/unpause") {
		return s
	}
	for _, drop := range []string{
		" Run /unpause to resume.",
		"Run /unpause to resume.",
		" /unpause lifts it.",
		"/unpause lifts it.",
		" Run /unpause from your icebath client.",
		"Run /unpause from your icebath client.",
	} {
		s = strings.ReplaceAll(s, drop, "")
	}
	s = strings.ReplaceAll(s, "until /unpause", "while paused")
	s = strings.ReplaceAll(s, "after /unpause", "once resumed")
	s = strings.ReplaceAll(s, "Resume it with /unpause", "Resume in Emergency Stop")
	s = strings.ReplaceAll(s, "with /unpause", "in Emergency Stop")
	s = strings.ReplaceAll(s, "/unpause", "Resume")
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	return s
}

// cleanStatusCopy strips raw /setup, /unpause, /path setup, and other known slash commands
// from Status report copy and returns clean text plus an optional inline navigation action.
func cleanStatusCopy(raw string) (cleaned string, action docNavAction) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", docNavAction{}
	}
	var act docNavAction
	if cleanedSetup, arg := extractSetupSlashHint(s); arg != "" {
		s = cleanedSetup
		if arg == "model" {
			act = docNavAction{kind: "workspace", label: "Open Providers", target: "providers"}
		} else {
			act = docNavAction{kind: "system", label: "Open Setup", target: "setup"}
		}
	} else if strings.Contains(strings.ToLower(s), "/unpause") {
		s = cleanPauseNotice(s)
		if s == "" {
			s = "Emergency stop is active."
		}
		act = docNavAction{kind: "system", label: "Open Emergency Stop", target: "pause"}
	} else if low := strings.ToLower(s); strings.Contains(low, "/path setup") || strings.Contains(low, "icebath path setup") {
		act = docNavAction{kind: "system", label: "Open Doctor", target: "doctor"}
		if strings.EqualFold(s, "/path setup configures your shells.") || strings.EqualFold(s, "run icebath path setup to configure your shells.") {
			return "Run Fix in Doctor to configure your shells.", act
		}
		if strings.Contains(low, "icebath path setup") {
			for _, pair := range [][2]string{
				{"Run icebath path setup to configure your shells.", "Run Fix in Doctor to configure your shells."},
				{"run icebath path setup to configure your shells.", "Run Fix in Doctor to configure your shells."},
				{"Run icebath path setup", "Run Fix in Doctor"},
				{"run icebath path setup", "run Fix in Doctor"},
				{"icebath path setup", "Fix in Doctor"},
			} {
				s = strings.ReplaceAll(s, pair[0], pair[1])
			}
			s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
		}
	}
	if strings.Contains(s, "/") {
		s = rewriteSlashFindingText(s, func(found docNavAction) {
			if act.kind == "" && !(found.kind == "system" && found.target == "status") {
				act = found
			}
		})
	}
	return s, act
}

type slashNavDest struct {
	kind     string // "system", "workspace", "settings"
	target   string
	viewName string
}

// slashNavTable is the single shared routing table mapping slash commands to native TUI views,
// used by both rewriteSlashFindingText and resolveSlashNavAction.
var slashNavTable = map[string]slashNavDest{
	"settings": {kind: "settings", viewName: "Settings"},

	// System views
	"setup":             {kind: "system", target: "setup", viewName: "Setup"},
	"status":            {kind: "system", target: "status", viewName: "Status"},
	"system":            {kind: "system", target: "status", viewName: "Status"},
	"autoprune":         {kind: "system", target: "status", viewName: "Status"},
	"doctor":            {kind: "system", target: "doctor", viewName: "Doctor"},
	"path":              {kind: "system", target: "doctor", viewName: "Doctor"},
	"profiles":          {kind: "system", target: "profiles", viewName: "Profiles"},
	"profile":           {kind: "system", target: "profiles", viewName: "Profiles"},
	"pause":             {kind: "system", target: "pause", viewName: "Emergency Stop"},
	"unpause":           {kind: "system", target: "pause", viewName: "Emergency Stop"},
	"approvals":         {kind: "system", target: "approvals", viewName: "Approvals"},
	"yolo":              {kind: "system", target: "approvals", viewName: "Approvals"},
	"audit":             {kind: "system", target: "audit", viewName: "Audit"},
	"security":          {kind: "system", target: "audit", viewName: "Audit"},
	"security-guidance": {kind: "system", target: "audit", viewName: "Audit"},
	"vault":             {kind: "system", target: "vault", viewName: "Vault"},
	"secrets":           {kind: "system", target: "secrets", viewName: "Secrets"},
	"secret":            {kind: "system", target: "secrets", viewName: "Secrets"},
	"bitwarden":         {kind: "system", target: "secrets", viewName: "Secrets"},
	"onepassword":       {kind: "system", target: "secrets", viewName: "Secrets"},
	"sandbox":           {kind: "system", target: "sandbox", viewName: "Sandbox"},
	"terminal":          {kind: "system", target: "sandbox", viewName: "Sandbox"},
	"backends":          {kind: "system", target: "sandbox", viewName: "Sandbox"},
	"tools":             {kind: "system", target: "tools", viewName: "Tools"},
	"programs":          {kind: "system", target: "programs", viewName: "Programs"},
	"packages":          {kind: "system", target: "programs", viewName: "Programs"},
	"service":           {kind: "system", target: "service", viewName: "Service"},
	"daemon":            {kind: "system", target: "service", viewName: "Service"},
	"restart":           {kind: "system", target: "service", viewName: "Service"},
	"update":            {kind: "system", target: "updates", viewName: "Updates"},
	"updates":           {kind: "system", target: "updates", viewName: "Updates"},
	"backup":            {kind: "system", target: "backups", viewName: "Backups"},
	"backups":           {kind: "system", target: "backups", viewName: "Backups"},
	"snapshot":          {kind: "system", target: "backups", viewName: "Backups"},
	"server":            {kind: "system", target: "server", viewName: "Server"},
	"remote":            {kind: "system", target: "server", viewName: "Server"},
	"peers":             {kind: "system", target: "peers", viewName: "Peers"},
	"peer":              {kind: "system", target: "peers", viewName: "Peers"},
	"logs":              {kind: "system", target: "logs", viewName: "Logs"},
	"rpc":               {kind: "system", target: "rpc", viewName: "RPC Explorer"},

	// Settings sections
	"disk-cleanup":          {kind: "settings", target: "disk_cleanup", viewName: "Disk Cleanup"},
	"storage":               {kind: "settings", target: "sessions.sqlite", viewName: "Session Storage"},
	"monitoring":            {kind: "settings", target: "monitoring", viewName: "Monitoring"},
	"debug":                 {kind: "settings", target: "debug", viewName: "Debug Report"},
	"codex":                 {kind: "settings", target: "codex_app", viewName: "Codex App"},
	"codexapp":              {kind: "settings", target: "codex_app", viewName: "Codex App"},
	"web":                   {kind: "settings", target: "web", viewName: "Web Search"},
	"language":              {kind: "settings", target: "languages", viewName: "Language Settings"},
	"desktop":               {kind: "settings", target: "bot_desktop", viewName: "Desktop"},
	"heapdump":              {kind: "settings", target: "diagnostics", viewName: "Diagnostics"},
	"trajectory":            {kind: "settings", target: "trajectories", viewName: "Trajectories"},
	"pet":                   {kind: "workspace", target: "widgets", viewName: "Widgets"},
	"pets":                  {kind: "workspace", target: "widgets", viewName: "Widgets"},
	"hatch":                 {kind: "workspace", target: "widgets", viewName: "Widgets"},
	"langfuse":              {kind: "settings", target: "langfuse", viewName: "Langfuse"},
	"nemorelay":             {kind: "settings", target: "nemo_relay", viewName: "NeMo Relay"},
	"teams-pipeline":        {kind: "settings", target: "teams_pipeline", viewName: "Teams Meetings"},
	"spotify":               {kind: "settings", target: "tools.spotify", viewName: "Spotify"},
	"computer":              {kind: "settings", target: "tools.computer_use", viewName: "Computer Use"},
	"design":                {kind: "settings", target: "skills.design", viewName: "Design Skills"},
	"hallmark-install":      {kind: "settings", target: "skills.design", viewName: "Design Skills"},
	"hallmark-install-hook": {kind: "settings", target: "skills.design", viewName: "Design Skills"},

	// Workspace views
	"providers":   {kind: "workspace", target: "providers", viewName: "Providers"},
	"provider":    {kind: "workspace", target: "providers", viewName: "Providers"},
	"model":       {kind: "workspace", target: "providers", viewName: "Providers"},
	"models":      {kind: "workspace", target: "providers", viewName: "Providers"},
	"local":       {kind: "workspace", target: "local", viewName: "Local Models"},
	"llamacpp":    {kind: "workspace", target: "local", viewName: "Local Models"},
	"voice":       {kind: "workspace", target: "voice", viewName: "Voice"},
	"speech":      {kind: "workspace", target: "voice", viewName: "Voice"},
	"recognition": {kind: "workspace", target: "voice", viewName: "Voice"},
	"wake":        {kind: "workspace", target: "voice", viewName: "Voice"},
	"cron":        {kind: "workspace", target: "cron", viewName: "Cron"},
	"loops":       {kind: "workspace", target: "loops", viewName: "Loops"},
	"loop":        {kind: "workspace", target: "loops", viewName: "Loops"},
	"batch":       {kind: "workspace", target: "batches", viewName: "Batches"},
	"batches":     {kind: "workspace", target: "batches", viewName: "Batches"},
	"kanban":      {kind: "workspace", target: "kanban", viewName: "Kanban"},
	"tasks":       {kind: "workspace", target: "kanban", viewName: "Kanban"},
	"webhooks":    {kind: "workspace", target: "webhooks", viewName: "Webhooks"},
	"webhook":     {kind: "workspace", target: "webhooks", viewName: "Webhooks"},
	"runs":        {kind: "workspace", target: "runs", viewName: "Runs"},
	"runner":      {kind: "workspace", target: "runs", viewName: "Runs"},
	"services":    {kind: "workspace", target: "runs", viewName: "Runs"},
	"channels":    {kind: "workspace", target: "chatapps", viewName: "Chat Apps"},
	"channel":     {kind: "workspace", target: "chatapps", viewName: "Chat Apps"},
	"chatapps":    {kind: "workspace", target: "chatapps", viewName: "Chat Apps"},
	"gateways":    {kind: "workspace", target: "chatapps", viewName: "Chat Apps"},
	"gateway":     {kind: "workspace", target: "chatapps", viewName: "Chat Apps"},
	"pairing":     {kind: "workspace", target: "pairing", viewName: "Pairing"},
	"pair":        {kind: "workspace", target: "pairing", viewName: "Pairing"},
	"rooms":       {kind: "workspace", target: "rooms", viewName: "Rooms"},
	"room":        {kind: "workspace", target: "rooms", viewName: "Rooms"},
	"bots":        {kind: "workspace", target: "bots", viewName: "Bots"},
	"bot":         {kind: "workspace", target: "bots", viewName: "Bots"},
	"mcp":         {kind: "workspace", target: "mcp", viewName: "MCP"},
	"mcp-events":  {kind: "workspace", target: "mcp", viewName: "MCP"},
	"reload-mcp":  {kind: "workspace", target: "mcp", viewName: "MCP"},
	"skills":      {kind: "workspace", target: "skills", viewName: "Skills"},
	"skill":       {kind: "workspace", target: "skills", viewName: "Skills"},
	"extensions":  {kind: "workspace", target: "extensions", viewName: "Extensions"},
	"extension":   {kind: "workspace", target: "extensions", viewName: "Extensions"},
	"plugins":     {kind: "workspace", target: "extensions", viewName: "Extensions"},
	"plugin":      {kind: "workspace", target: "extensions", viewName: "Extensions"},
	"widgets":     {kind: "workspace", target: "widgets", viewName: "Widgets"},
	"widget":      {kind: "workspace", target: "widgets", viewName: "Widgets"},
	"weather":     {kind: "workspace", target: "widgets", viewName: "Widgets"},
	"ticker":      {kind: "workspace", target: "widgets", viewName: "Widgets"},
	"hooks":       {kind: "workspace", target: "hooks", viewName: "Hooks"},
	"hook":        {kind: "workspace", target: "hooks", viewName: "Hooks"},
	"lsp":         {kind: "workspace", target: "lsp", viewName: "LSP"},
	"projects":    {kind: "workspace", target: "projects", viewName: "Projects"},
	"project":     {kind: "workspace", target: "projects", viewName: "Projects"},
	"worktrees":   {kind: "workspace", target: "projects", viewName: "Projects"},
	"worktree":    {kind: "workspace", target: "projects", viewName: "Projects"},
	"memory":      {kind: "workspace", target: "memory", viewName: "Memory"},
	"notes":       {kind: "workspace", target: "memory", viewName: "Memory"},
	"browser":     {kind: "workspace", target: "browser", viewName: "Browser"},
	"media":       {kind: "workspace", target: "media", viewName: "Media"},
	"image":       {kind: "workspace", target: "media", viewName: "Media"},
	"images":      {kind: "workspace", target: "media", viewName: "Media"},
	"video":       {kind: "workspace", target: "media", viewName: "Media"},
	"videos":      {kind: "workspace", target: "media", viewName: "Media"},

	// Prose-only mappings (kind empty avoids dead Doctor nav buttons where no dedicated view exists)
	"goal":        {viewName: "Tasks"},
	"egress":      {viewName: "Key Proxy"},
	"relay":       {viewName: "Relay"},
	"rollback":    {viewName: "Checkpoints"},
	"checkpoints": {viewName: "Checkpoints"},
	"migrate":     {viewName: "Migration"},
	"meet":        {viewName: "Google Meet"},
}

func settingsNavLabel(sec, key string) string {
	if key != "" {
		return "Open Setting"
	}
	if lbl := humanLabel(sec); lbl != "" {
		return "Open " + lbl
	}
	return "Open Settings"
}

type docNavAction struct {
	kind    string // "workspace", "settings", "system"
	label   string
	section string
	key     string
	target  string
}

type cleanedFinding struct {
	detail  string
	fix     string
	actions []docNavAction
}

func addDocNavAction(dst *[]docNavAction, act docNavAction) {
	if act.kind == "" {
		return
	}
	for i, cur := range *dst {
		if cur.kind != act.kind {
			continue
		}
		if act.kind == "settings" {
			if cur.section == "" && cur.key == "" && (act.section != "" || act.key != "") {
				(*dst)[i] = act
				return
			}
			if cur.key == "" && act.key != "" && (cur.section == "" || cur.section == act.section) {
				(*dst)[i] = act
				return
			}
			if act.section == "" && act.key == "" {
				return
			}
			if act.key == "" && cur.section == act.section {
				return
			}
			if cur.section == act.section && cur.key == act.key {
				return
			}
			continue
		}
		if cur.target != act.target {
			continue
		}
		return
	}
	*dst = append(*dst, act)
}

func isSlashStartBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '(' || b == '[' || b == '\'' || b == '"' || b == '`'
}

func isSlashEndBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || strings.ContainsRune(".,;:!?)]'\"`", rune(b))
}

func isSentenceStart(prefix string) bool {
	t := strings.TrimRight(prefix, " \t\n")
	if t == "" {
		return true
	}
	last := t[len(t)-1]
	return last == '.' || last == '!' || last == '?' || last == ':'
}

func findPrecedingLead(prefix string) (leadWord string, leadStart int) {
	trimmedEnd := len(prefix)
	for trimmedEnd > 0 && (prefix[trimmedEnd-1] == ' ' || prefix[trimmedEnd-1] == '\t') {
		trimmedEnd--
	}
	if trimmedEnd == 0 {
		return "", len(prefix)
	}
	wordStart := trimmedEnd
	for wordStart > 0 && ((prefix[wordStart-1] >= 'a' && prefix[wordStart-1] <= 'z') || (prefix[wordStart-1] >= 'A' && prefix[wordStart-1] <= 'Z')) {
		wordStart--
	}
	if wordStart == trimmedEnd {
		return "", len(prefix)
	}
	if wordStart > 0 && !isSlashStartBoundary(prefix[wordStart-1]) {
		return "", len(prefix)
	}
	w := strings.ToLower(prefix[wordStart:trimmedEnd])
	switch w {
	case "in", "under", "from", "at", "via", "with", "using", "run", "use", "try", "send", "open", "let":
		return w, wordStart
	}
	return "", len(prefix)
}

func hasPrecedingHTTPMethod(prefix string) bool {
	trimmedEnd := len(prefix)
	for trimmedEnd > 0 && (prefix[trimmedEnd-1] == ' ' || prefix[trimmedEnd-1] == '\t' || prefix[trimmedEnd-1] == '`' || prefix[trimmedEnd-1] == '\'' || prefix[trimmedEnd-1] == '"') {
		trimmedEnd--
	}
	if trimmedEnd == 0 {
		return false
	}
	wordStart := trimmedEnd
	for wordStart > 0 && ((prefix[wordStart-1] >= 'a' && prefix[wordStart-1] <= 'z') || (prefix[wordStart-1] >= 'A' && prefix[wordStart-1] <= 'Z')) {
		wordStart--
	}
	if wordStart == trimmedEnd {
		return false
	}
	if wordStart > 0 && !isSlashStartBoundary(prefix[wordStart-1]) {
		return false
	}
	switch prefix[wordStart:trimmedEnd] {
	case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD":
		return true
	}
	return false
}

func prevWordBefore(prefix string) string {
	trimmedEnd := len(prefix)
	for trimmedEnd > 0 && (prefix[trimmedEnd-1] == ' ' || prefix[trimmedEnd-1] == '\t' || prefix[trimmedEnd-1] == '`' || prefix[trimmedEnd-1] == '\'' || prefix[trimmedEnd-1] == '"') {
		trimmedEnd--
	}
	if trimmedEnd == 0 {
		return ""
	}
	wordStart := trimmedEnd
	for wordStart > 0 && ((prefix[wordStart-1] >= 'a' && prefix[wordStart-1] <= 'z') || (prefix[wordStart-1] >= 'A' && prefix[wordStart-1] <= 'Z')) {
		wordStart--
	}
	if wordStart == trimmedEnd {
		return ""
	}
	if wordStart > 0 && !isSlashStartBoundary(prefix[wordStart-1]) {
		return ""
	}
	return strings.ToLower(prefix[wordStart:trimmedEnd])
}

func isLiteralURLPathSlash(s string, slashIdx, cmdEnd int, cmd string) bool {
	if tok, _, _, ok := readNextToken(s, cmdEnd); ok {
		switch strings.ToLower(tok) {
		case "path", "endpoint", "prefix", "suffix":
			return true
		}
	}
	switch prevWordBefore(s[:slashIdx]) {
	case "path", "endpoint", "prefix", "suffix":
		return true
	}
	sentStart := slashIdx
	for sentStart > 0 {
		ch := s[sentStart-1]
		if ch == '.' || ch == '!' || ch == '?' || ch == '\n' {
			break
		}
		sentStart--
	}
	sentEnd := cmdEnd
	for sentEnd < len(s) {
		ch := s[sentEnd]
		if ch == '.' || ch == '!' || ch == '?' || ch == '\n' {
			break
		}
		sentEnd++
	}
	sentLow := strings.ToLower(s[sentStart:sentEnd])
	if strings.Contains(sentLow, "{token}") || strings.Contains(sentLow, "token will be appended") || strings.Contains(sentLow, "will be appended") {
		return true
	}
	if cmd == "bot" && (strings.Contains(sentLow, "bot api") || strings.Contains(sentLow, "base url") || strings.Contains(sentLow, "endpoint") || strings.Contains(sentLow, "url") || strings.Contains(sentLow, "appended")) {
		return true
	}
	return false
}

func readAnglePlaceholder(s string, pos int) (nextPos int, hadPunct bool, ok bool) {
	start := pos
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	if start >= len(s) || s[start] != '<' {
		return pos, false, false
	}
	closeRel := strings.IndexByte(s[start:], '>')
	if closeRel <= 1 {
		return pos, false, false
	}
	end := start + closeRel + 1
	if strings.ContainsAny(s[start:end], "\n") {
		return pos, false, false
	}
	if end < len(s) && strings.ContainsRune(",;!?)]'\"`.", rune(s[end])) {
		hadPunct = true
	}
	return end, hadPunct, true
}

func isSlashExtraArg(tok string) bool {
	if strings.HasPrefix(tok, "--") && len(tok) > 2 {
		return true
	}
	if strings.HasPrefix(tok, "<") && strings.HasSuffix(tok, ">") && len(tok) > 2 {
		return true
	}
	if eq := strings.IndexByte(tok, '='); eq > 0 && eq < len(tok)-1 {
		for i := 0; i < eq; i++ {
			b := tok[i]
			if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-') {
				return false
			}
		}
		return true
	}
	return false
}

func readNextToken(s string, pos int) (tok string, nextPos int, hadPunct bool, ok bool) {
	start := pos
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	if start >= len(s) || strings.ContainsRune(".,;:!?)]", rune(s[start])) {
		return "", pos, false, false
	}
	end := start
	for end < len(s) && s[end] != ' ' && s[end] != '\t' && s[end] != '\n' {
		end++
	}
	raw := s[start:end]
	trimEnd := len(raw)
	for trimEnd > 0 {
		ch := raw[trimEnd-1]
		if strings.ContainsRune(",;!?)]'\"`", rune(ch)) {
			trimEnd--
			hadPunct = true
			continue
		}
		if ch == '.' && (trimEnd < 2 || raw[trimEnd-2] != '.') {
			trimEnd--
			hadPunct = true
			continue
		}
		break
	}
	if trimEnd == 0 {
		return "", pos, false, false
	}
	tok = strings.TrimLeft(raw[:trimEnd], "'\"`")
	if tok == "" {
		return "", pos, false, false
	}
	return tok, start + trimEnd, hadPunct, true
}

func isLowerIdentToken(tok string) bool {
	if tok == "" || tok[0] < 'a' || tok[0] > 'z' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func isSettingKeyToken(tok string) bool {
	if !strings.Contains(tok, ".") || strings.HasPrefix(tok, ".") || strings.HasSuffix(tok, ".") {
		return false
	}
	if strings.Contains(tok, "://") || strings.Contains(tok, "..") {
		return false
	}
	if !((tok[0] >= 'a' && tok[0] <= 'z') || (tok[0] >= 'A' && tok[0] <= 'Z')) {
		return false
	}
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func isDotfileIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func cleanFindingPunctuation(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for _, pair := range [][2]string{
		{" ,", ","},
		{" ;", ";"},
		{" :", ":"},
		{" !", "!"},
		{" ?", "?"},
		{" )", ")"},
		{"( ", "("},
	} {
		s = strings.ReplaceAll(s, pair[0], pair[1])
	}
	var dotBuf strings.Builder
	dotBuf.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' && i+1 < len(s) && s[i+1] == '.' {
			if i+2 >= len(s) || !isDotfileIdentByte(s[i+2]) {
				continue
			}
		}
		dotBuf.WriteByte(s[i])
	}
	s = dotBuf.String()
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '.' {
			j := i
			for j < len(s) && s[j] == '.' {
				j++
			}
			if j-i == 2 {
				b.WriteByte('.')
			} else {
				b.WriteString(s[i:j])
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return strings.TrimSpace(b.String())
}

func scrubSlashText(raw string) string {
	cleaned := strings.TrimSpace(state.CleanText(raw))
	if cleaned == "" {
		return ""
	}
	return cmp.Or(rewriteSlashFindingText(cleaned, nil), cleaned)
}

func scrubSlashError(err error) string {
	raw := state.ErrorMessage(err)
	return cmp.Or(rewriteSlashFindingText(raw, nil), raw)
}

func rewriteSlashFindingText(raw string, onAction func(docNavAction)) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" || !strings.Contains(s, "/") {
		return s
	}
	proseStop := []string{
		"to", "for", "from", "in", "on", "at", "by", "as", "if", "or", "and", "with",
		"when", "then", "so", "that", "which", "where", "is", "are", "was", "be",
		"can", "cannot", "may", "will", "should", "before", "after", "but", "not", "into",
		"onto", "about", "here", "there", "first", "instead", "check", "valid", "all",
		"under", "says", "say", "shows", "uses", "does", "have", "has", "lists", "keeps",
		"takes", "shares", "refers", "searches", "opening", "other", "allows",
		"adds", "counts", "removes", "sets", "runs", "starts", "stops", "clears",
		"opens", "closes", "restores", "dismisses", "checks", "toggles", "enables",
		"disables", "updates", "deletes", "creates", "prints", "writes", "reads",
		"returns", "gives", "lets", "makes", "needs", "requires", "puts", "drops",
		"sends", "marks", "hides", "resets", "reloads", "cancels", "restarts",
		"applies", "installs", "uninstalls", "changes", "brings", "finds", "found",
		"modifies", "rebuilds", "reclaims",
	}
	settingsSecondWords := []string{
		"chat", "apps", "app", "models", "list", "cache", "report",
		"lifecycle", "agents", "cleanup", "battery", "exit",
		"assistant", "business", "sessions", "titles", "mode",
		"loops", "headers", "output", "window", "kept", "allow",
		"storage", "tools", "server", "relay", "proxy", "voice",
	}
	clauseStop := []string{"to", "or", "and", "then", "so", "before", "after", "when", "if", "for", "with", "in", "on", "from"}
	providerSubcmds := []string{
		"add", "connect", "enable", "disable", "address", "timeouts", "limits",
		"remove", "list", "login", "logout", "signout", "auth", "key", "keys",
		"refresh", "test", "check", "status", "set", "edit", "show",
	}
	setupSubcmds := []string{
		"start", "finish", "again", "resume", "rerun", "model", "skip", "unskip",
		"blank", "status", "reset", "continue", "modes", "next", "test", "reviewed",
	}
	voiceSubcmds := []string{"on", "off", "tts", "stt", "wake", "status", "list", "set", "test", "live", "here", "provider", "install", "key", "phrase"}
	approvalSubcmds := []string{"list", "status", "allow", "deny", "ask", "clear", "reset", "set", "channel", "rules"}
	toolSubcmds := []string{"install", "update", "check", "verify", "remove", "reset", "list", "enable", "disable", "status", "info", "all", "pin", "unpin", "show", "history", "log"}
	toolActionVerbs := []string{"pins", "installs", "reinstalls", "repairs", "uses", "updates", "retries", "deletes", "lists", "shows", "says", "succeeds"}
	serverSubcmds := []string{"connect", "disconnect", "link", "check", "status", "clear", "show", "set"}
	peersSubcmds := []string{"list", "ls", "add", "set", "remove", "rm", "check", "run", "runs", "status", "stop", "forget", "help"}
	peersValueFlags := []string{"--key", "--address", "--url", "--profile", "--note", "--session"}
	updateSubcmds := []string{"check", "apply", "restart", "settle", "status", "channel", "channels", "history", "plan", "fleet", "show"}
	profileSubcmds := []string{"list", "ls", "create", "new", "switch", "use", "rename", "delete", "rm", "remove", "show", "status", "default", "opening", "start"}
	backupSubcmds := []string{"list", "ls", "create", "restore", "remove", "rm", "verify", "mend", "show", "status", "snapshots", "archives", "schedule"}
	modelSubcmds := []string{"list", "set", "reset", "status", "show", "switch", "default", "clear", "pick", "choose"}
	toggleBareCmds := []string{"autoprune", "videos", "video", "images", "image", "langfuse", "nemorelay", "teams-pipeline"}
	toggleNamedCmds := []string{"secrets", "secret", "chatapps", "channels", "channel", "vault", "extensions", "extension", "design"}
	onProseTargets := []string{
		"this", "the", "your", "a", "an", "that", "profile", "profiles",
		"each", "every", "local", "remote", "my", "our", "its", "their",
		"these", "those", "another", "other", "startup", "boot", "disk",
		"host", "port", "demand",
	}
	viewSubcmds := []string{
		"list", "status", "check", "install", "start", "stop", "restart", "remove",
		"reload", "unlock", "lock", "create", "snapshot", "restore", "add", "edit",
		"set", "clear", "enable", "disable", "switch", "tail", "show", "open",
		"configure", "apply", "update", "pull", "download", "connect", "disconnect",
		"models", "files", "read", "follow", "verify", "reset",
		"use", "prepare", "scan", "repair", "run", "fix", "dismiss", "pause", "resume",
		"settle", "continue", "order", "ack", "drop", "resend", "crash", "validate",
		"value", "sign-in", "test", "sign", "rotate", "unpause", "messages",
	}

	for scanFrom := 0; scanFrom < len(s); {
		rel := strings.IndexByte(s[scanFrom:], '/')
		if rel < 0 {
			break
		}
		i := scanFrom + rel
		if i > 0 && !isSlashStartBoundary(s[i-1]) {
			scanFrom = i + 1
			continue
		}
		if hasPrecedingHTTPMethod(s[:i]) {
			scanFrom = i + 1
			continue
		}
		cmdEnd := i + 1
		for cmdEnd < len(s) && ((s[cmdEnd] >= 'a' && s[cmdEnd] <= 'z') || (s[cmdEnd] >= 'A' && s[cmdEnd] <= 'Z') || s[cmdEnd] == '-') {
			cmdEnd++
		}
		for cmdEnd > i+1 && s[cmdEnd-1] == '-' {
			cmdEnd--
		}
		if cmdEnd == i+1 || (cmdEnd < len(s) && !isSlashEndBoundary(s[cmdEnd])) {
			scanFrom = max(cmdEnd, i+1)
			continue
		}
		cmd := strings.ToLower(s[i+1 : cmdEnd])
		if isLiteralURLPathSlash(s, i, cmdEnd, cmd) {
			scanFrom = cmdEnd
			continue
		}
		dest, ok := slashNavTable[cmd]
		if !ok {
			scanFrom = cmdEnd
			continue
		}

		cmdStart := i
		argsEnd := cmdEnd
		hasBacktick := cmdStart > 0 && s[cmdStart-1] == '`'
		if hasBacktick {
			cmdStart--
		}

		var act docNavAction
		var repl string
		leadWord, leadStart := findPrecedingLead(s[:cmdStart])
		spanStart := cmdStart
		includeLead := func() {
			if leadWord != "" {
				spanStart = leadStart
			}
		}
		isPrepLead := leadWord == "with" || leadWord == "via" || leadWord == "using" ||
			leadWord == "in" || leadWord == "under" || leadWord == "from" || leadWord == "at"
		isVerbLead := leadWord == "run" || leadWord == "use" || leadWord == "try" ||
			leadWord == "send" || leadWord == "open"

		switch cmd {
		case "providers", "provider":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(providerSubcmds, strings.ToLower(tok)) {
					argsEnd = np
					if !hp {
						if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
							lowNT := strings.ToLower(nt)
							if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
								argsEnd = nnp
								hp = nhp
								if lowNT == "key" && !hp {
									if vt, vnp, vhp, vok := readNextToken(s, argsEnd); vok {
										lowVT := strings.ToLower(vt)
										if !slices.Contains(clauseStop, lowVT) && !slices.Contains(proseStop, lowVT) {
											argsEnd = vnp
											hp = vhp
										}
									}
								}
								for !hp {
									et, enp, ehp, eok := readNextToken(s, argsEnd)
									if !eok {
										break
									}
									lowET := strings.ToLower(et)
									if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
										break
									}
									if lowET == "key" {
										argsEnd = enp
										hp = ehp
										if !hp {
											if vt, vnp, vhp, vok := readNextToken(s, argsEnd); vok {
												lowVT := strings.ToLower(vt)
												if !slices.Contains(clauseStop, lowVT) && !slices.Contains(proseStop, lowVT) {
													argsEnd = vnp
													hp = vhp
												}
											}
										}
										continue
									}
									if isSlashExtraArg(et) || strings.Contains(et, "://") {
										argsEnd = enp
										hp = ehp
										continue
									}
									break
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			tail := strings.ToLower(strings.TrimLeft(s[argsEnd:], " \t"))
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Providers"
				} else {
					repl = "in Providers"
				}
			case isVerbLead:
				includeLead()
				if strings.HasPrefix(tail, "to ") {
					repl = "open Providers"
				} else if tail == "" || strings.ContainsRune(".,;:!?)", rune(tail[0])) {
					repl = "connect a provider in Providers"
				} else {
					repl = "use Providers"
				}
			default:
				repl = "Providers"
			}

		case "settings":
			sec, key := "", ""
			if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
				lowTok := strings.ToLower(tok)
				if isSettingKeyToken(tok) {
					key = tok
					if before, _, hasDot := strings.Cut(tok, "."); hasDot {
						sec = strings.ToLower(before)
					}
					argsEnd = np
				} else if isLowerIdentToken(tok) && !slices.Contains(proseStop, lowTok) {
					sec = lowTok
					argsEnd = np
					if !hp {
						if nt, nnp, _, nok := readNextToken(s, argsEnd); nok && isLowerIdentToken(nt) {
							lowNT := strings.ToLower(nt)
							if !slices.Contains(proseStop, lowNT) && !slices.Contains(clauseStop, lowNT) && slices.Contains(settingsSecondWords, lowNT) {
								sec = lowTok + "_" + lowNT
								argsEnd = nnp
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: settingsNavLabel(sec, key), section: sec, key: key}
			secTitle := ""
			if key == "" && sec != "" {
				secTitle = humanLabel(sec)
			}
			switch {
			case leadWord == "with" || leadWord == "via" || leadWord == "using":
				includeLead()
				if key != "" {
					repl = "in Settings (" + key + ")"
				} else if secTitle != "" {
					repl = "in Settings › " + secTitle
				} else {
					repl = "in Settings"
				}
			case leadWord == "in" || leadWord == "under" || leadWord == "from" || leadWord == "at":
				if key != "" {
					repl = "Settings (" + key + ")"
				} else if secTitle != "" {
					repl = "Settings › " + secTitle
				} else {
					repl = "Settings"
				}
			case isVerbLead:
				includeLead()
				if key != "" {
					repl = "update " + key + " in Settings"
				} else if secTitle != "" {
					repl = "open Settings › " + secTitle
				} else {
					repl = "open Settings"
				}
			default:
				if key != "" {
					repl = key + " in Settings"
				} else if secTitle != "" {
					repl = "Settings › " + secTitle
				} else {
					repl = "Settings"
				}
			}

		case "model", "models":
			consumedModelArgs := false
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					isSub := slices.Contains(modelSubcmds, lowTok)
					isFlagOrID := strings.HasPrefix(tok, "--") || strings.ContainsAny(tok, "/:") || (strings.HasPrefix(tok, "<") && strings.HasSuffix(tok, ">"))
					if isSub || isFlagOrID {
						consumedModelArgs = true
						argsEnd = np
						for !hp {
							nt, nnp, nhp, nok := readNextToken(s, argsEnd)
							if !nok {
								break
							}
							lowNT := strings.ToLower(nt)
							ntFlagOrID := strings.HasPrefix(nt, "--") || strings.ContainsAny(nt, "/:") || (strings.HasPrefix(nt, "<") && strings.HasSuffix(nt, ">"))
							if ntFlagOrID || (isSub && (lowTok == "set" || lowTok == "switch" || lowTok == "default") && !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT)) {
								argsEnd = nnp
								hp = nhp
								isSub = false
								continue
							}
							break
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			tail := strings.ToLower(strings.TrimLeft(s[argsEnd:], " \t"))
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Providers"
				} else {
					repl = "in Providers"
				}
			case isVerbLead:
				includeLead()
				if strings.HasPrefix(tail, "to ") {
					repl = "open Providers"
				} else {
					repl = "choose a model in Providers"
				}
			default:
				if !consumedModelArgs && cmd == "model" {
					preTrim := strings.TrimRight(s[:spanStart], " \t")
					if len(preTrim) >= 5 && strings.EqualFold(preTrim[len(preTrim)-5:], "after") &&
						(len(preTrim) == 5 || isSlashStartBoundary(preTrim[len(preTrim)-6])) {
						spanStart = len(preTrim) - 5
						repl = "in Providers"
					} else {
						repl = "Providers"
					}
				} else {
					repl = "Providers"
				}
			}

		case "path":
			subcmd := ""
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && strings.EqualFold(tok, "setup") {
					subcmd = "setup"
					argsEnd = np
					for !hp {
						et, enp, ehp, eok := readNextToken(s, argsEnd)
						if !eok {
							break
						}
						lowET := strings.ToLower(et)
						if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) || !isSlashExtraArg(et) {
							break
						}
						argsEnd = enp
						hp = ehp
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			tailTrim := strings.TrimLeft(s[argsEnd:], " \t")
			tailLow := strings.ToLower(tailTrim)
			if isVerbLead {
				for _, phrase := range []string{"from an icebath client", "in your icebath client"} {
					if strings.HasPrefix(tailLow, phrase) {
						afterPhrase := len(s) - len(tailTrim) + len(phrase)
						if afterPhrase == len(s) || isSlashEndBoundary(s[afterPhrase]) {
							argsEnd = afterPhrase
							tailTrim = strings.TrimLeft(s[argsEnd:], " \t")
							tailLow = strings.ToLower(tailTrim)
							break
						}
					}
				}
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Doctor"
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via Doctor"
				} else {
					repl = "in Doctor"
				}
			case isVerbLead:
				includeLead()
				if subcmd == "setup" {
					consumedRepairClause := false
					for _, phrase := range []string{", or repair this finding", "or repair this finding"} {
						if strings.HasPrefix(tailLow, phrase) {
							afterPhrase := len(s) - len(tailTrim) + len(phrase)
							if afterPhrase == len(s) || isSlashEndBoundary(s[afterPhrase]) {
								argsEnd = afterPhrase
								consumedRepairClause = true
								break
							}
						}
					}
					if consumedRepairClause {
						repl = "run Fix in Doctor to repair this finding"
					} else {
						repl = "run Fix in Doctor"
					}
				} else {
					repl = "open Doctor"
				}
			case subcmd == "setup":
				if strings.HasPrefix(tailLow, "configures") {
					afterWord := len(s) - len(tailTrim) + len("configures")
					if afterWord == len(s) || isSlashEndBoundary(s[afterWord]) {
						argsEnd = afterWord
						repl = "run Fix in Doctor to configure"
						break
					}
				}
				if tailLow == "" || strings.ContainsRune(".,;:!?)", rune(tailLow[0])) || strings.HasPrefix(tailLow, "to ") {
					repl = "run Fix in Doctor"
				} else {
					repl = "shell PATH setup in Doctor"
				}
			default:
				repl = "Doctor"
			}

		case "setup":
			subcmd := ""
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(setupSubcmds, strings.ToLower(tok)) {
					subcmd = strings.ToLower(tok)
					argsEnd = np
					if !hp && (subcmd == "blank" || subcmd == "reset" || subcmd == "skip" || subcmd == "unskip" || subcmd == "test") {
						if nt, nnp, _, nok := readNextToken(s, argsEnd); nok && !slices.Contains(clauseStop, strings.ToLower(nt)) {
							argsEnd = nnp
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			tailTrim := strings.TrimLeft(s[argsEnd:], " \t")
			tailLow := strings.ToLower(tailTrim)
			if subcmd == "finish" {
				for _, phrase := range []string{"to complete it", "to complete setup", "to finish it", "to finish"} {
					if strings.HasPrefix(tailLow, phrase) {
						afterPhrase := len(s) - len(tailTrim) + len(phrase)
						if afterPhrase == len(s) || isSlashEndBoundary(s[afterPhrase]) {
							argsEnd = afterPhrase
							break
						}
					}
				}
				if isVerbLead {
					includeLead()
				}
				sentPrefix := s[:spanStart]
				if lastEnd := strings.LastIndexAny(sentPrefix, ".!?"); lastEnd >= 0 {
					sentPrefix = sentPrefix[lastEnd+1:]
				}
				if strings.Contains(strings.ToLower(sentPrefix), "setup") {
					repl = "mark setup finished"
				} else {
					repl = "finish in Setup"
				}
			} else {
				switch {
				case isPrepLead:
					includeLead()
					if leadWord == "from" {
						repl = "from Setup"
					} else {
						repl = "in Setup"
					}
				case isVerbLead:
					includeLead()
					if strings.HasPrefix(tailLow, "to ") {
						repl = "open Setup"
					} else {
						repl = "open Setup to finish configuring"
					}
				default:
					if subcmd == "start" && strings.HasPrefix(tailLow, "to ") {
						repl = "open Setup"
					} else if subcmd == "start" && (tailLow == "" || strings.ContainsRune(".,;:!?)", rune(tailLow[0]))) {
						repl = "open Setup to finish configuring"
					} else {
						repl = "Setup"
					}
				}
			}

		case "recognition", "voice", "speech", "wake":
			if cmd == "voice" {
				if tok, np, _, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					if lowTok == "join" || lowTok == "leave" {
						scanFrom = np
						continue
					}
				}
			}
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					isVoiceSub := slices.Contains(voiceSubcmds, lowTok)
					if isVoiceSub && lowTok == "on" && !hp {
						if nt, _, _, nok := readNextToken(s, np); nok && slices.Contains(onProseTargets, strings.ToLower(nt)) {
							isVoiceSub = false
						}
					}
					if isVoiceSub || (strings.HasPrefix(tok, "<") && strings.HasSuffix(tok, ">")) {
						argsEnd = np
						if isVoiceSub && !hp {
							if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								isPlaceholder := strings.HasPrefix(nt, "<") && strings.HasSuffix(nt, ">")
								if isPlaceholder || (lowTok != "on" && lowTok != "off" && lowTok != "status" && lowTok != "list" &&
									(lowNT == "on" || lowNT == "off" || (!slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT)))) {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Voice"
				} else {
					repl = "in Voice"
				}
			case isVerbLead:
				includeLead()
				if cmd == "recognition" {
					repl = "configure voice recognition in Voice"
				} else {
					repl = "configure voice in Voice"
				}
			default:
				repl = "Voice"
			}

		case "approvals":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(approvalSubcmds, strings.ToLower(tok)) {
					argsEnd = np
					if !hp {
						if nt, nnp, _, nok := readNextToken(s, argsEnd); nok && !slices.Contains(clauseStop, strings.ToLower(nt)) {
							argsEnd = nnp
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Approvals"
				} else {
					repl = "in Approvals"
				}
			case isVerbLead:
				includeLead()
				repl = "open Approvals"
			default:
				repl = "Approvals"
			}

		case "programs", "packages", "tools":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(toolSubcmds, strings.ToLower(tok)) {
					argsEnd = np
					for !hp {
						nt, nnp, nhp, nok := readNextToken(s, argsEnd)
						if !nok {
							break
						}
						lowNT := strings.ToLower(nt)
						if slices.Contains(clauseStop, lowNT) || slices.Contains(proseStop, lowNT) || slices.Contains(toolActionVerbs, lowNT) {
							break
						}
						argsEnd = nnp
						hp = nhp
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "server", "remote":
			subcmd := ""
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(serverSubcmds, strings.ToLower(tok)) {
					subcmd = strings.ToLower(tok)
					argsEnd = np
					if !hp && (subcmd == "connect" || subcmd == "set") {
						for !hp {
							et, enp, ehp, eok := readNextToken(s, argsEnd)
							if !eok {
								break
							}
							lowET := strings.ToLower(et)
							if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
								break
							}
							if strings.HasPrefix(et, "[") && enp < len(s) && s[enp] == ']' {
								enp++
								if enp < len(s) && (s[enp] == ' ' || s[enp] == '\t') {
									ehp = false
								}
								argsEnd = enp
								hp = ehp
								continue
							}
							if isSlashExtraArg(et) || strings.Contains(et, "://") {
								argsEnd = enp
								hp = ehp
								continue
							}
							break
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Server"
				} else {
					repl = "in Server"
				}
			case isVerbLead:
				includeLead()
				repl = "open Server"
			case subcmd == "connect":
				tailLow := strings.ToLower(strings.TrimLeft(s[argsEnd:], " \t"))
				if strings.HasPrefix(tailLow, "saves") {
					repl = "Configure in Server"
				} else {
					repl = "Server"
				}
			case subcmd == "disconnect":
				tailLow := strings.ToLower(strings.TrimLeft(s[argsEnd:], " \t"))
				if strings.HasPrefix(tailLow, "brings") {
					repl = "Use Local in Server"
				} else {
					repl = "Server"
				}
			default:
				repl = "Server"
			}

		case "peers", "peer":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(peersSubcmds, strings.ToLower(tok)) {
					subcmd := strings.ToLower(tok)
					argsEnd = np
					maxPos := 0
					switch subcmd {
					case "set", "remove", "rm", "check", "runs", "help":
						maxPos = 1
					case "add", "status", "stop", "forget", "run":
						maxPos = 2
					}
					posUsed := 0
					for !hp {
						et, enp, ehp, eok := readNextToken(s, argsEnd)
						if !eok {
							break
						}
						lowET := strings.ToLower(et)
						if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
							break
						}
						if slices.Contains(peersValueFlags, lowET) {
							argsEnd = enp
							hp = ehp
							if !hp {
								if vt, vnp, vhp, vok := readNextToken(s, argsEnd); vok {
									lowVT := strings.ToLower(vt)
									if !strings.HasPrefix(vt, "--") && !slices.Contains(clauseStop, lowVT) && !slices.Contains(proseStop, lowVT) {
										if strings.HasPrefix(vt, "[") && vnp < len(s) && s[vnp] == ']' {
											vnp++
											if vnp < len(s) && (s[vnp] == ' ' || s[vnp] == '\t') {
												vhp = false
											}
										}
										argsEnd = vnp
										hp = vhp
									}
								}
							}
							continue
						}
						if strings.HasPrefix(et, "[") && enp < len(s) && s[enp] == ']' {
							enp++
							if enp < len(s) && (s[enp] == ' ' || s[enp] == '\t') {
								ehp = false
							}
							argsEnd = enp
							hp = ehp
							continue
						}
						if isSlashExtraArg(et) || strings.Contains(et, "://") {
							argsEnd = enp
							hp = ehp
							continue
						}
						if posUsed < maxPos {
							posUsed++
							argsEnd = enp
							hp = ehp
							continue
						}
						break
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			if isPrepLead {
				tailTrim := strings.TrimLeft(s[argsEnd:], " \t")
				tailLow := strings.ToLower(tailTrim)
				const clientPhrase = "in your icebath client"
				if strings.HasPrefix(tailLow, clientPhrase) {
					afterPhrase := len(s) - len(tailTrim) + len(clientPhrase)
					if afterPhrase == len(s) || isSlashEndBoundary(s[afterPhrase]) {
						argsEnd = afterPhrase
					}
				}
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Peers"
				} else {
					repl = "in Peers"
				}
			case isVerbLead:
				includeLead()
				repl = "open Peers"
			default:
				repl = "Peers"
			}

		case "update", "updates":
			subcmd := ""
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					if slices.Contains(updateSubcmds, lowTok) {
						subcmd = lowTok
						argsEnd = np
						if !hp && (subcmd == "channel" || subcmd == "show") {
							if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
									hp = nhp
								}
							}
						}
						for !hp {
							et, enp, ehp, eok := readNextToken(s, argsEnd)
							if !eok {
								break
							}
							lowET := strings.ToLower(et)
							if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) || !isSlashExtraArg(et) {
								break
							}
							argsEnd = enp
							hp = ehp
						}
					} else if isSlashExtraArg(tok) {
						argsEnd = np
						for !hp {
							et, enp, ehp, eok := readNextToken(s, argsEnd)
							if !eok {
								break
							}
							lowET := strings.ToLower(et)
							if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) || !isSlashExtraArg(et) {
								break
							}
							argsEnd = enp
							hp = ehp
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			tail := strings.ToLower(strings.TrimLeft(s[argsEnd:], " \t"))
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Updates"
				} else {
					repl = "in Updates"
				}
			case isVerbLead:
				includeLead()
				switch subcmd {
				case "check":
					repl = "check for updates in Updates"
				case "restart":
					repl = "restart in Updates"
				case "apply":
					repl = "apply the update in Updates"
				case "channel":
					if strings.HasPrefix(tail, "to switch") {
						repl = "open Updates"
					} else {
						repl = "change the channel in Updates"
					}
				default:
					repl = "open Updates"
				}
			default:
				if subcmd == "restart" && (strings.HasPrefix(tail, "rewrites") || strings.HasPrefix(tail, "tries")) {
					repl = "restarting in Updates"
				} else {
					repl = "Updates"
				}
			}

		case "profiles", "profile":
			subcmd := ""
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(profileSubcmds, strings.ToLower(tok)) {
					subcmd = strings.ToLower(tok)
					argsEnd = np
					maxPos := 0
					switch subcmd {
					case "rename":
						maxPos = 2
					case "create", "new", "switch", "use", "delete", "rm", "remove", "show", "default", "opening", "start":
						maxPos = 1
					}
					posUsed := 0
					for !hp {
						et, enp, ehp, eok := readNextToken(s, argsEnd)
						if !eok {
							break
						}
						lowET := strings.ToLower(et)
						if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
							break
						}
						if isSlashExtraArg(et) {
							argsEnd = enp
							hp = ehp
							continue
						}
						if posUsed < maxPos {
							posUsed++
							argsEnd = enp
							hp = ehp
							continue
						}
						break
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			tail := strings.ToLower(strings.TrimLeft(s[argsEnd:], " \t"))
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Profiles"
				} else {
					repl = "in Profiles"
				}
			case isVerbLead:
				includeLead()
				if strings.HasPrefix(tail, "to ") {
					repl = "open Profiles"
				} else {
					switch subcmd {
					case "create", "new":
						repl = "create a profile in Profiles"
					case "switch", "use":
						repl = "switch profiles in Profiles"
					case "rename":
						repl = "rename it in Profiles"
					case "delete", "rm", "remove":
						repl = "delete it in Profiles"
					default:
						repl = "open Profiles"
					}
				}
			default:
				repl = "Profiles"
			}

		case "backup", "backups", "snapshot":
			subcmd := ""
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok && slices.Contains(backupSubcmds, strings.ToLower(tok)) {
					subcmd = strings.ToLower(tok)
					argsEnd = np
					maxPos := 0
					switch subcmd {
					case "restore", "remove", "rm", "verify", "show", "create":
						maxPos = 1
					}
					posUsed := 0
					for !hp {
						et, enp, ehp, eok := readNextToken(s, argsEnd)
						if !eok {
							break
						}
						lowET := strings.ToLower(et)
						if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
							break
						}
						if isSlashExtraArg(et) {
							argsEnd = enp
							hp = ehp
							continue
						}
						if posUsed < maxPos {
							posUsed++
							argsEnd = enp
							hp = ehp
							continue
						}
						break
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			tail := strings.ToLower(strings.TrimLeft(s[argsEnd:], " \t"))
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Backups"
				} else {
					repl = "in Backups"
				}
			case isVerbLead:
				includeLead()
				if strings.HasPrefix(tail, "to ") {
					repl = "open Backups"
				} else {
					switch subcmd {
					case "restore":
						repl = "restore it in Backups"
					case "create":
						repl = "create a backup in Backups"
					default:
						repl = "open Backups"
					}
				}
			default:
				repl = "Backups"
			}

		case "system":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "deep", "all", "full", "brief":
						argsEnd = np
					case "dump":
						argsEnd = np
						if !hp {
							if nt, nnp, _, nok := readNextToken(s, argsEnd); nok && strings.EqualFold(nt, "keys") {
								argsEnd = nnp
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Status"
				} else {
					repl = "in Status"
				}
			case isVerbLead:
				includeLead()
				repl = "open Status"
			default:
				repl = "Status"
			}

		case "goal":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "resume", "pause", "clear", "status", "show", "set":
						argsEnd = np
						for !hp {
							et, enp, ehp, eok := readNextToken(s, argsEnd)
							if !eok {
								break
							}
							lowET := strings.ToLower(et)
							if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) || !isSlashExtraArg(et) {
								break
							}
							argsEnd = enp
							hp = ehp
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from Tasks"
				} else {
					repl = "in Tasks"
				}
			case isVerbLead:
				includeLead()
				repl = "open Tasks"
			default:
				repl = "Tasks"
			}

		case "restart":
			if leadWord != "let" {
				if tok, np, _, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					if lowTok == "now" || lowTok == "cancel" {
						argsEnd = np
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "reload-mcp":
			if leadWord != "let" {
				if tok, np, _, ok := readNextToken(s, argsEnd); ok && strings.EqualFold(tok, "now") {
					argsEnd = np
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "security-guidance":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "off", "status", "rules", "help":
						argsEnd = np
					case "on":
						if hp {
							argsEnd = np
						} else if nt, _, _, nok := readNextToken(s, np); !nok || !slices.Contains(onProseTargets, strings.ToLower(nt)) {
							argsEnd = np
						}
					case "rule":
						argsEnd = np
						if !hp {
							if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
									hp = nhp
									if !hp {
										if mt, mnp, _, mok := readNextToken(s, argsEnd); mok && (strings.EqualFold(mt, "on") || strings.EqualFold(mt, "off")) {
											argsEnd = mnp
										}
									}
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "disk-cleanup":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "run", "status", "list", "help", "off":
						argsEnd = np
					case "on":
						if hp {
							argsEnd = np
						} else if nt, _, _, nok := readNextToken(s, np); !nok || !slices.Contains(onProseTargets, strings.ToLower(nt)) {
							argsEnd = np
						}
					case "track", "delete", "forget":
						argsEnd = np
						if !hp {
							if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
									hp = nhp
									if lowTok == "forget" && !hp {
										if mt, mnp, _, mok := readNextToken(s, argsEnd); mok && strings.EqualFold(mt, "now") {
											argsEnd = mnp
										}
									}
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "storage":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "repair", "rescue", "rebuild", "optimize", "status", "check", "verify", "export":
						argsEnd = np
					case "journal":
						argsEnd = np
						if !hp {
							if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if lowNT == "delete" || lowNT == "wal" {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "llamacpp":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "install", "models", "start", "stop", "restart", "catalog", "search", "servers", "status", "jobs", "list":
						argsEnd = np
					case "download", "delete", "engine", "use", "load", "unload", "check", "remove":
						argsEnd = np
						if !hp {
							if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "egress":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "setup", "start", "stop", "restart", "off", "status", "reload":
						argsEnd = np
					case "on":
						if hp {
							argsEnd = np
						} else if nt, _, _, nok := readNextToken(s, np); !nok || !slices.Contains(onProseTargets, strings.ToLower(nt)) {
							argsEnd = np
						}
					case "source":
						argsEnd = np
						if !hp {
							if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "relay":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "off", "list", "models", "status", "help":
						argsEnd = np
					case "on":
						if hp {
							argsEnd = np
						} else if nt, nnp, _, nok := readNextToken(s, np); !nok || !slices.Contains(onProseTargets, strings.ToLower(nt)) {
							argsEnd = np
							if nok && strings.EqualFold(nt, "confirm") {
								argsEnd = nnp
							}
						}
					case "add", "remove", "rm", "limit":
						argsEnd = np
						maxPos := 1
						if lowTok == "limit" {
							maxPos = 2
						}
						for posUsed := 0; !hp && posUsed < maxPos; posUsed++ {
							if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
								hp = ahp
								continue
							}
							nt, nnp, nhp, nok := readNextToken(s, argsEnd)
							if !nok {
								break
							}
							lowNT := strings.ToLower(nt)
							if slices.Contains(clauseStop, lowNT) || slices.Contains(proseStop, lowNT) {
								break
							}
							argsEnd = nnp
							hp = nhp
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "rollback":
			if leadWord != "let" {
				hp := false
				if tok, np, thp, ok := readNextToken(s, argsEnd); ok && (strings.EqualFold(tok, "diff") || isSlashExtraArg(tok)) {
					argsEnd = np
					hp = thp
					for !hp {
						et, enp, ehp, eok := readNextToken(s, argsEnd)
						if !eok || !isSlashExtraArg(et) {
							break
						}
						argsEnd = enp
						hp = ehp
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "migrate":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					maxPos := -1
					switch lowTok {
					case "list", "status", "help":
						maxPos = 0
					case "plan", "run", "again", "undo", "clean", "prompt":
						maxPos = 1
					case "paste":
						maxPos = 2
					}
					if maxPos >= 0 {
						argsEnd = np
						posUsed := 0
						for !hp {
							et, enp, ehp, eok := readNextToken(s, argsEnd)
							if !eok {
								break
							}
							lowET := strings.ToLower(et)
							if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
								break
							}
							if isSlashExtraArg(et) {
								argsEnd = enp
								hp = ehp
								continue
							}
							if posUsed < maxPos {
								posUsed++
								argsEnd = enp
								hp = ehp
								continue
							}
							break
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "meet":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					switch strings.ToLower(tok) {
					case "signin", "signed", "signout", "status", "join", "leave", "say", "transcript":
						argsEnd = np
						for !hp {
							et, enp, ehp, eok := readNextToken(s, argsEnd)
							if !eok || !isSlashExtraArg(et) {
								break
							}
							argsEnd = enp
							hp = ehp
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "services":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "list", "status", "help":
						argsEnd = np
					case "up", "down", "once", "restart":
						argsEnd = np
						if !hp {
							if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
								hp = ahp
							} else if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
									hp = nhp
								}
							}
						}
						if !hp {
							if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
							} else if pt, pnp, _, pok := readNextToken(s, argsEnd); pok {
								isDigits := len(pt) > 0
								for k := 0; k < len(pt); k++ {
									if pt[k] < '0' || pt[k] > '9' {
										isDigits = false
										break
									}
								}
								if isDigits || isSlashExtraArg(pt) {
									argsEnd = pnp
								}
							}
						}
					case "wait":
						argsEnd = np
						for posUsed := 0; !hp && posUsed < 3; posUsed++ {
							if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
								hp = ahp
								continue
							}
							nt, nnp, nhp, nok := readNextToken(s, argsEnd)
							if !nok {
								break
							}
							lowNT := strings.ToLower(nt)
							if slices.Contains(clauseStop, lowNT) || slices.Contains(proseStop, lowNT) {
								break
							}
							argsEnd = nnp
							hp = nhp
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "monitoring":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "status", "events", "test", "token", "help":
						argsEnd = np
					case "measures":
						argsEnd = np
						if !hp {
							if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
							} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "debug":
			if leadWord != "let" {
				hp := false
				if tok, np, thp, ok := readNextToken(s, argsEnd); ok {
					if strings.HasPrefix(tok, "@") && len(tok) > 1 {
						argsEnd = np
						hp = thp
						if !hp {
							tok, np, thp, ok = readNextToken(s, argsEnd)
						} else {
							ok = false
						}
					}
					if ok {
						lowTok := strings.ToLower(tok)
						switch lowTok {
						case "full", "local":
							argsEnd = np
							hp = thp
							if !hp {
								if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
									isDigits := len(nt) > 0
									for k := 0; k < len(nt); k++ {
										if nt[k] < '0' || nt[k] > '9' {
											isDigits = false
											break
										}
									}
									if isDigits {
										argsEnd = nnp
									}
								}
							}
						case "share", "pending", "pastes", "help":
							argsEnd = np
						case "delete":
							argsEnd = np
							hp = thp
							for !hp {
								if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
									argsEnd = anp
									hp = ahp
									continue
								}
								nt, nnp, nhp, nok := readNextToken(s, argsEnd)
								if !nok {
									break
								}
								lowNT := strings.ToLower(nt)
								if slices.Contains(clauseStop, lowNT) || slices.Contains(proseStop, lowNT) {
									break
								}
								argsEnd = nnp
								hp = nhp
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "bitwarden":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "status", "projects", "help":
						argsEnd = np
					case "setup", "token":
						argsEnd = np
						if !hp {
							if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
							} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "onepassword":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "status", "accounts", "token", "help":
						argsEnd = np
					case "setup":
						argsEnd = np
						if !hp {
							if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
							} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "codex", "codexapp":
			if leadWord != "let" {
				if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					switch lowTok {
					case "status", "account", "extras", "install", "signout", "help":
						argsEnd = np
					case "signin":
						argsEnd = np
						if !hp {
							if nt, nnp, _, nok := readNextToken(s, argsEnd); nok && strings.EqualFold(nt, "device") {
								argsEnd = nnp
							}
						}
					case "on", "off":
						matchedToggle := lowTok == "off"
						if lowTok == "on" {
							if hp {
								matchedToggle = true
							} else if nt, _, _, nok := readNextToken(s, np); !nok || !slices.Contains(onProseTargets, strings.ToLower(nt)) {
								matchedToggle = true
							}
						}
						if matchedToggle {
							argsEnd = np
							if !hp {
								if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
									argsEnd = anp
									hp = ahp
									if !hp {
										if mt, mnp, _, mok := readNextToken(s, argsEnd); mok && strings.EqualFold(mt, "here") {
											argsEnd = mnp
										}
									}
								} else if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
									lowNT := strings.ToLower(nt)
									if lowNT == "here" {
										argsEnd = nnp
									} else if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
										argsEnd = nnp
										hp = nhp
										if !hp {
											if mt, mnp, _, mok := readNextToken(s, argsEnd); mok && strings.EqualFold(mt, "here") {
												argsEnd = mnp
											}
										}
									}
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "web":
			if leadWord != "let" {
				hp := false
				if tok, np, thp, ok := readNextToken(s, argsEnd); ok {
					if strings.HasPrefix(tok, "@") && len(tok) > 1 {
						argsEnd = np
						hp = thp
						if !hp {
							tok, np, thp, ok = readNextToken(s, argsEnd)
						} else {
							ok = false
						}
					}
					if ok {
						lowTok := strings.ToLower(tok)
						switch {
						case lowTok == "status" || lowTok == "list" || lowTok == "free" || lowTok == "auto":
							argsEnd = np
						case strings.HasPrefix(tok, "<") && strings.HasSuffix(tok, ">"):
							argsEnd = np
							hp = thp
							if !hp {
								if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
									switch strings.ToLower(nt) {
									case "both", "search", "pages":
										argsEnd = nnp
									}
								}
							}
						case !thp && !slices.Contains(clauseStop, lowTok) && !slices.Contains(proseStop, lowTok):
							if nt, nnp, _, nok := readNextToken(s, np); nok {
								switch strings.ToLower(nt) {
								case "both", "search", "pages":
									argsEnd = nnp
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "language":
			if leadWord != "let" {
				if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
					argsEnd = anp
				} else if tok, np, _, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					if lowTok == "auto" || lowTok == "automatic" {
						argsEnd = np
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target, key: "language.use"}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "checkpoints":
			if leadWord != "let" {
				hp := false
				if tok, np, thp, ok := readNextToken(s, argsEnd); ok {
					if strings.HasPrefix(tok, "@") && len(tok) > 1 {
						argsEnd = np
						hp = thp
						if !hp {
							tok, np, thp, ok = readNextToken(s, argsEnd)
						} else {
							ok = false
						}
					}
					if ok {
						lowTok := strings.ToLower(tok)
						switch lowTok {
						case "status", "help":
							argsEnd = np
						case "clear", "clear-legacy":
							argsEnd = np
							hp = thp
							for !hp {
								et, enp, ehp, eok := readNextToken(s, argsEnd)
								if !eok || !isSlashExtraArg(et) {
									break
								}
								argsEnd = enp
								hp = ehp
							}
						case "prune":
							argsEnd = np
							hp = thp
							for !hp {
								et, enp, ehp, eok := readNextToken(s, argsEnd)
								if !eok {
									break
								}
								lowET := strings.ToLower(et)
								if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
									break
								}
								if lowET == "--retention-days" || lowET == "--max-size-mb" {
									argsEnd = enp
									hp = ehp
									if !hp {
										if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
											argsEnd = anp
											hp = ahp
										} else if vt, vnp, vhp, vok := readNextToken(s, argsEnd); vok {
											lowVT := strings.ToLower(vt)
											if !slices.Contains(clauseStop, lowVT) && !slices.Contains(proseStop, lowVT) {
												argsEnd = vnp
												hp = vhp
											}
										}
									}
									continue
								}
								if lowET == "orphans" {
									argsEnd = enp
									hp = ehp
									for !hp {
										if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
											if strings.HasPrefix(s[anp:], "...") {
												anp += 3
												ahp = anp < len(s) && strings.ContainsRune(",;!?)]'\"`.", rune(s[anp]))
											}
											argsEnd = anp
											hp = ahp
											continue
										}
										vt, vnp, vhp, vok := readNextToken(s, argsEnd)
										if !vok {
											break
										}
										lowVT := strings.ToLower(vt)
										if slices.Contains(clauseStop, lowVT) || slices.Contains(proseStop, lowVT) {
											break
										}
										argsEnd = vnp
										hp = vhp
									}
									continue
								}
								if isSlashExtraArg(et) {
									argsEnd = enp
									hp = ehp
									continue
								}
								break
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "desktop":
			if leadWord != "let" {
				hp := false
				if tok, np, thp, ok := readNextToken(s, argsEnd); ok {
					if strings.HasPrefix(tok, "@") && len(tok) > 1 {
						argsEnd = np
						hp = thp
						if !hp {
							tok, np, thp, ok = readNextToken(s, argsEnd)
						} else {
							ok = false
						}
					}
					if ok {
						lowTok := strings.ToLower(tok)
						switch lowTok {
						case "status", "start", "shot", "install", "switch", "keep", "help":
							argsEnd = np
						case "stop", "release":
							argsEnd = np
							hp = thp
							if !hp {
								if nt, nnp, _, nok := readNextToken(s, argsEnd); nok && strings.EqualFold(nt, "force") {
									argsEnd = nnp
								}
							}
						case "take":
							argsEnd = np
							hp = thp
							if !hp {
								if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
									argsEnd = anp
								} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok && strings.HasPrefix(nt, "[") && nnp < len(s) && s[nnp] == ']' {
									argsEnd = nnp + 1
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		case "heapdump":
			if leadWord != "let" {
				if tok, np, _, ok := readNextToken(s, argsEnd); ok {
					lowTok := strings.ToLower(tok)
					if lowTok == "list" || lowTok == "help" {
						argsEnd = np
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}

		default:
			if leadWord == "let" {
				if cmd == "doctor" {
					if tok, np, hp, ok := readNextToken(s, argsEnd); ok && strings.EqualFold(tok, "fix") && !hp {
						if nt, _, _, nok := readNextToken(s, np); nok {
							lowNT := strings.ToLower(nt)
							switch lowNT {
							case "it", "them", "this", "that", "the", "a", "an", "your", "its", "my", "our", "these", "those":
							default:
								if !slices.Contains(clauseStop, lowNT) {
									argsEnd = np
								}
							}
						}
					}
				}
			} else if tok, np, hp, ok := readNextToken(s, argsEnd); ok {
				lowTok := strings.ToLower(tok)
				if cmd == "vault" && lowTok == "key" {
					argsEnd = np
					if !hp {
						if mt, mnp, mhp, mok := readNextToken(s, argsEnd); mok && strings.EqualFold(mt, "move") {
							argsEnd = mnp
							hp = mhp
							if !hp {
								if tt, tnp, thp, tok2 := readNextToken(s, argsEnd); tok2 {
									lowTT := strings.ToLower(tt)
									if lowTT == "keychain" || lowTT == "file" || (strings.HasPrefix(tt, "<") && strings.HasSuffix(tt, ">")) {
										argsEnd = tnp
										hp = thp
									}
								}
							}
						}
					}
				} else if cmd == "mcp" && lowTok == "tools" {
					argsEnd = np
					if !hp {
						if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
							lowNT := strings.ToLower(nt)
							if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
								argsEnd = nnp
								hp = nhp
								if !hp {
									if mt, mnp, mhp, mok := readNextToken(s, argsEnd); mok {
										lowMT := strings.ToLower(mt)
										if lowMT == "on" || lowMT == "off" || lowMT == "on|off" {
											argsEnd = mnp
											hp = mhp
											for !hp {
												et, enp, ehp, eok := readNextToken(s, argsEnd)
												if !eok {
													break
												}
												lowET := strings.ToLower(et)
												if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) {
													break
												}
												argsEnd = enp
												hp = ehp
											}
										}
									}
								}
							}
						}
					}
				} else if (cmd == "extensions" || cmd == "extension") && (lowTok == "project" || lowTok == "pack") && !hp {
					if mt, mnp, mhp, mok := readNextToken(s, np); mok {
						lowMT := strings.ToLower(mt)
						matchedMulti := (lowTok == "project" && (lowMT == "off" || lowMT == "allow" || lowMT == "on")) ||
							(lowTok == "pack" && (lowMT == "install" || lowMT == "update" || lowMT == "remove"))
						if matchedMulti {
							argsEnd = mnp
							hp = mhp
							if !hp {
								if tt, tnp, thp, tok2 := readNextToken(s, argsEnd); tok2 {
									lowTT := strings.ToLower(tt)
									allowAllArg := lowTok == "pack" && lowTT == "all"
									if allowAllArg || (!slices.Contains(clauseStop, lowTT) && !slices.Contains(proseStop, lowTT)) {
										argsEnd = tnp
										hp = thp
										for !hp {
											et, enp, ehp, eok := readNextToken(s, argsEnd)
											if !eok {
												break
											}
											lowET := strings.ToLower(et)
											if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) || !isSlashExtraArg(et) {
												break
											}
											argsEnd = enp
											hp = ehp
										}
									}
								}
							}
						}
					}
				} else if (cmd == "skills" || cmd == "skill") && lowTok == "pending" {
					argsEnd = np
				} else if cmd == "mcp" && lowTok == "serve" {
					argsEnd = np
				} else if cmd == "mcp-events" && lowTok == "forget" {
					argsEnd = np
					if !hp {
						if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
							argsEnd = anp
						} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
							lowNT := strings.ToLower(nt)
							if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
								argsEnd = nnp
							}
						}
					}
				} else if cmd == "trajectory" && (lowTok == "jobs" || lowTok == "compress" || lowTok == "save") {
					argsEnd = np
					if !hp && (lowTok == "save" || lowTok == "compress") {
						if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
							lowNT := strings.ToLower(nt)
							if (lowTok == "save" && (lowNT == "on" || lowNT == "off")) ||
								(lowTok == "compress" && !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT)) {
								argsEnd = nnp
							}
						}
					}
				} else if cmd == "hatch" && (lowTok == "discard" || lowTok == "keep" || lowTok == "another" || lowTok == "pick") {
					argsEnd = np
					if !hp && lowTok == "pick" {
						if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
							argsEnd = anp
						} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
							lowNT := strings.ToLower(nt)
							if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
								argsEnd = nnp
							}
						}
					}
				} else if (cmd == "pet" || cmd == "pets") && (lowTok == "index" || lowTok == "info" || lowTok == "rename" || lowTok == "export") {
					argsEnd = np
					if !hp {
						for !hp {
							if anp, ahp, aok := readAnglePlaceholder(s, argsEnd); aok {
								argsEnd = anp
								hp = ahp
								continue
							}
							nt, nnp, nhp, nok := readNextToken(s, argsEnd)
							if !nok {
								break
							}
							lowNT := strings.ToLower(nt)
							if slices.Contains(clauseStop, lowNT) || slices.Contains(proseStop, lowNT) {
								break
							}
							argsEnd = nnp
							hp = nhp
							if lowTok == "index" || lowTok == "info" {
								break
							}
						}
					}
				} else if cmd == "langfuse" && lowTok == "flush" {
					argsEnd = np
				} else if cmd == "nemorelay" && (lowTok == "reinstall" || lowTok == "log" || lowTok == "plugins" || lowTok == "keep") {
					argsEnd = np
					if !hp && (lowTok == "keep" || lowTok == "log") {
						if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
							argsEnd = anp
						} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
							lowNT := strings.ToLower(nt)
							if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
								argsEnd = nnp
							}
						}
					}
				} else if cmd == "teams-pipeline" && (lowTok == "jobs" || lowTok == "job" || lowTok == "maintain" || lowTok == "token" || lowTok == "ask" || lowTok == "unsubscribe") {
					argsEnd = np
					if !hp && lowTok != "unsubscribe" {
						if anp, _, aok := readAnglePlaceholder(s, argsEnd); aok {
							argsEnd = anp
						} else if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
							lowNT := strings.ToLower(nt)
							if !slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT) {
								argsEnd = nnp
							}
						}
					}
				} else if cmd == "spotify" && (lowTok == "signin" || lowTok == "signout" || lowTok == "devices") {
					argsEnd = np
				} else if cmd == "computer" && (lowTok == "health" || lowTok == "grant" || lowTok == "permissions") {
					argsEnd = np
				} else if cmd == "design" && lowTok == "engine" {
					argsEnd = np
					if !hp {
						if nt, nnp, _, nok := readNextToken(s, argsEnd); nok {
							switch strings.ToLower(nt) {
							case "install", "status", "remove", "update":
								argsEnd = nnp
							}
						}
					}
				} else if (cmd == "hallmark-install" || cmd == "hallmark-install-hook") && isSlashExtraArg(tok) {
					argsEnd = np
					for !hp {
						nt, nnp, nhp, nok := readNextToken(s, argsEnd)
						if !nok || !isSlashExtraArg(nt) {
							break
						}
						argsEnd = nnp
						hp = nhp
					}
				} else if cmd == "kanban" && (lowTok == "specify" || lowTok == "decompose") {
					argsEnd = np
				} else if (cmd == "rooms" || cmd == "room") && lowTok == "continue" {
					argsEnd = np
				} else {
					isViewSub := slices.Contains(viewSubcmds, lowTok)
					isToggleBare := false
					isToggleNamed := false
					if !isViewSub {
						isBareCmd := slices.Contains(toggleBareCmds, cmd)
						isNamedCmd := !isBareCmd && slices.Contains(toggleNamedCmds, cmd)
						if isBareCmd || isNamedCmd {
							matchedToggle := false
							switch lowTok {
							case "off", "later":
								matchedToggle = true
							case "on":
								// Avoid consuming prose "on this/the/your/profile..." prepositional phrases.
								if hp {
									matchedToggle = true
								} else if nt, _, _, nok := readNextToken(s, np); !nok || !slices.Contains(onProseTargets, strings.ToLower(nt)) {
									matchedToggle = true
								}
							}
							if matchedToggle {
								isToggleBare = isBareCmd
								isToggleNamed = isNamedCmd
							}
						}
					}
					if isViewSub || isToggleBare || isToggleNamed {
						argsEnd = np
						if !hp && (isViewSub || isToggleNamed) {
							if nt, nnp, nhp, nok := readNextToken(s, argsEnd); nok {
								lowNT := strings.ToLower(nt)
								allowAllArg := isViewSub && lowNT == "all" && (lowTok == "update" || lowTok == "check" || lowTok == "install" || lowTok == "remove" || lowTok == "repair")
								if allowAllArg || (!slices.Contains(clauseStop, lowNT) && !slices.Contains(proseStop, lowNT)) {
									argsEnd = nnp
									hp = nhp
									for !hp {
										et, enp, ehp, eok := readNextToken(s, argsEnd)
										if !eok {
											break
										}
										lowET := strings.ToLower(et)
										if slices.Contains(clauseStop, lowET) || slices.Contains(proseStop, lowET) || !isSlashExtraArg(et) {
											break
										}
										argsEnd = enp
										hp = ehp
									}
								}
							}
						}
					}
				}
			}
			if hasBacktick && argsEnd < len(s) && s[argsEnd] == '`' {
				argsEnd++
			}
			if dest.kind == "settings" {
				act = docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}
			} else if dest.kind != "" {
				act = docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}
			}
			switch {
			case isPrepLead:
				includeLead()
				if leadWord == "from" {
					repl = "from " + dest.viewName
				} else if prevWordBefore(s[:spanStart]) == "in" {
					repl = "via " + dest.viewName
				} else {
					repl = "in " + dest.viewName
				}
			case isVerbLead:
				includeLead()
				repl = "open " + dest.viewName
			default:
				repl = dest.viewName
			}
		}

		if onAction != nil && act.kind != "" {
			onAction(act)
		}
		if isSentenceStart(s[:spanStart]) {
			repl = capitalizeFirst(repl)
		}
		s = s[:spanStart] + repl + s[argsEnd:]
		scanFrom = spanStart + len(repl)
	}

	return cleanFindingPunctuation(s)
}

// cleanDoctorFinding rewrites raw CLI slash commands in Doctor and Security Audit findings into
// plain TUI prose and extracts deduplicated inline navigation actions.
func cleanDoctorFinding(detail, fix string) cleanedFinding {
	var out cleanedFinding
	addAct := func(act docNavAction) {
		addDocNavAction(&out.actions, act)
	}
	out.detail = rewriteSlashFindingText(detail, addAct)
	out.fix = rewriteSlashFindingText(fix, addAct)
	return out
}

func cleanDoctorFindingWithHeading(text, detail, fix string) (string, cleanedFinding) {
	cf := cleanDoctorFinding(detail, fix)
	heading := cmp.Or(rewriteSlashFindingText(text, func(act docNavAction) {
		addDocNavAction(&cf.actions, act)
	}), state.CleanText(text))
	return heading, cf
}

func formatDoctorRepairMsg(rep *doctorv1.Repair) (string, bool) {
	if errText := scrubSlashText(rep.GetError()); errText != "" {
		lbl := cmp.Or(scrubSlashText(rep.GetSaid()), rep.GetRef())
		if lbl != "" {
			return "Repair failed (" + lbl + "): " + errText, true
		}
		return "Repair failed: " + errText, true
	}
	return "Repaired: " + cmp.Or(scrubSlashText(rep.GetSaid()), rep.GetRef(), "completed"), false
}

func appendFindingMetaActions(actions []docNavAction, setting, slash string) []docNavAction {
	if setting = strings.TrimSpace(setting); setting != "" {
		sec, key := "", setting
		if before, _, hasDot := strings.Cut(setting, "."); hasDot {
			sec = strings.ToLower(before)
		} else {
			sec = strings.ToLower(setting)
			key = ""
		}
		addDocNavAction(&actions, docNavAction{
			kind:    "settings",
			label:   settingsNavLabel(sec, key),
			section: sec,
			key:     key,
		})
	}
	if slash = strings.TrimSpace(slash); slash != "" {
		_ = rewriteSlashFindingText(slash, func(act docNavAction) {
			addDocNavAction(&actions, act)
		})
	}
	return actions
}

func docNavActionEnabled(act docNavAction, p sysSubProps) bool {
	switch act.kind {
	case "workspace":
		return p.openWorkspace != nil
	case "settings":
		return p.openSettings != nil
	case "system":
		return p.onSelect != nil
	}
	return false
}

func buildDocNavBtn(id string, act docNavAction, p sysSubProps, th m.Theme) m.Node {
	if !docNavActionEnabled(act, p) {
		return nil
	}
	return flushTextBtn(id, act.label, th.Primary, func() {
		runDocNavAction(act, p)
	})
}

func runDocNavAction(act docNavAction, p sysSubProps) bool {
	if !docNavActionEnabled(act, p) {
		return false
	}
	switch act.kind {
	case "workspace":
		p.openWorkspace(cmp.Or(act.target, "providers"))
		return true
	case "settings":
		p.openSettings(act.section, act.key)
		return true
	case "system":
		p.onSelect(act.target)
		return true
	}
	return false
}

// resolveSlashNavAction maps a slash command to a dedicated Workspace, System, or Settings view.
func resolveSlashNavAction(raw string) (docNavAction, bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "/") {
		return docNavAction{}, false
	}
	var matched docNavAction
	found := false
	_ = rewriteSlashFindingText(s, func(act docNavAction) {
		if !found && act.kind != "" {
			matched = act
			found = true
		}
	})
	if found && matched.kind != "" {
		return matched, true
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return docNavAction{}, false
	}
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	dest, ok := slashNavTable[cmd]
	if !ok || dest.kind == "" {
		return docNavAction{}, false
	}
	if dest.kind == "settings" {
		if dest.target != "" {
			return docNavAction{kind: "settings", label: "Open " + dest.viewName, section: dest.target}, true
		}
		return docNavAction{kind: "settings", label: "Open Settings"}, true
	}
	return docNavAction{kind: dest.kind, label: "Open " + dest.viewName, target: dest.target}, true
}

// condenseAdvisoryAbout shortens long "Also known as ..." CVE alias walls to 2 aliases plus "(+N more)".
func condenseAdvisoryAbout(raw string) string {
	s := state.CleanText(raw)
	const marker = "Also known as "
	idx := strings.Index(s, marker)
	if idx < 0 {
		return s
	}
	rest := s[idx+len(marker):]
	endRel := strings.IndexByte(rest, '.')
	aliasPart := rest
	tail := ""
	if endRel >= 0 {
		aliasPart = rest[:endRel]
		tail = rest[endRel+1:]
	}
	normalized := strings.ReplaceAll(aliasPart, ", and ", ", ")
	rawParts := strings.Split(normalized, ",")
	var aliases []string
	for _, part := range rawParts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if len(rawParts) == 1 && strings.Contains(part, " and ") {
			for _, sub := range strings.Split(part, " and ") {
				if sub = strings.TrimSpace(sub); sub != "" {
					aliases = append(aliases, sub)
				}
			}
			continue
		}
		part = strings.TrimPrefix(part, "and ")
		if part != "" {
			aliases = append(aliases, part)
		}
	}
	if len(aliases) <= 2 {
		return s
	}
	condensed := fmt.Sprintf("Also known as %s, %s (+%d more).", aliases[0], aliases[1], len(aliases)-2)
	prefix := strings.TrimRight(s[:idx], " ")
	tail = strings.TrimLeft(tail, " ")
	parts := make([]string, 0, 3)
	if prefix != "" {
		parts = append(parts, prefix)
	}
	parts = append(parts, condensed)
	if tail != "" {
		parts = append(parts, tail)
	}
	return strings.Join(parts, " ")
}

// appendMetaUnique appends cand to parts unless an equivalent segment already exists
// (ignoring case and trailing punctuation).
func appendMetaUnique(parts []string, cand string) []string {
	cand = strings.TrimSpace(cand)
	norm := strings.TrimRight(strings.ToLower(cand), ".!? ")
	if norm == "" {
		return parts
	}
	for _, existing := range parts {
		if strings.TrimRight(strings.ToLower(strings.TrimSpace(existing)), ".!? ") == norm {
			return parts
		}
	}
	return append(parts, cand)
}

// formatSnapshotRowLabel formats a backup snapshot row cleanly without repeating schedule/label tags
// or appending the redundant UTC timestamp slug when a valid timestamp is already shown.
func formatSnapshotRowLabel(sn *backupv1.Snapshot) string {
	if sn == nil {
		return ""
	}
	var parts []string
	hasMade := false
	if ts := sn.GetMade(); ts != nil && ts.IsValid() {
		parts = append(parts, ts.AsTime().Local().Format("2006-01-02 15:04"))
		hasMade = true
	}
	lbl := state.CleanText(sn.GetLabel())
	rsn := state.CleanText(sn.GetReason())
	similarTag := func(a, b string) bool {
		la := strings.ToLower(strings.TrimSpace(a))
		lb := strings.ToLower(strings.TrimSpace(b))
		if la == "" || lb == "" {
			return false
		}
		if la == lb {
			return true
		}
		shorter, longer := la, lb
		if len(lb) < len(la) {
			shorter, longer = lb, la
		}
		return len(shorter) >= 4 && strings.HasPrefix(longer, shorter)
	}
	if lbl != "" {
		parts = append(parts, humanLabel(lbl))
	}
	if rsn != "" && !similarTag(lbl, rsn) {
		parts = append(parts, humanLabel(rsn))
	}
	if !hasMade {
		if id := strings.TrimSpace(sn.GetId()); id != "" {
			parts = append(parts, id)
		}
	}
	return strings.Join(parts, " · ")
}

// doctorResultRank returns the severity sort key for a doctor check result:
// FAIL (0), WARN (1), NOTE (2), PASS (3), DISMISSED (4).
func doctorResultRank(res *doctorv1.Result) int {
	if res == nil {
		return 3
	}
	rank := 4
	hasAny := false
	for _, rep := range res.GetRepairs() {
		hasAny = true
		if state.CleanText(rep.GetError()) != "" {
			return 0
		}
		if rank > 3 {
			rank = 3
		}
	}
	for _, f := range res.GetFindings() {
		hasAny = true
		if f.GetDismissed() {
			continue
		}
		switch f.GetStatus() {
		case doctorv1.Status_STATUS_FAIL:
			return 0
		case doctorv1.Status_STATUS_WARN:
			if rank > 1 {
				rank = 1
			}
		case doctorv1.Status_STATUS_NOTE:
			if rank > 2 {
				rank = 2
			}
		default:
			if rank > 3 {
				rank = 3
			}
		}
	}
	if !hasAny {
		return 3
	}
	return rank
}

var humanLabelBrands = map[string]string{
	"imessage": "iMessage",
	"macos":    "macOS",
	"ios":      "iOS",
	"whatsapp": "WhatsApp",
	"github":   "GitHub",
	"openai":   "OpenAI",
	"oauth":    "OAuth",
	"api":      "API",
	"mcp":      "MCP",
	"lsp":      "LSP",
	"tui":      "TUI",
	"ssh":      "SSH",
	"http":     "HTTP",
	"sql":      "SQL",
	"url":      "URL",
	"tts":      "TTS",
	"stt":      "STT",
}

func humanLabel(raw string) string {
	parts := strings.FieldsFunc(strings.TrimSpace(raw), func(r rune) bool {
		return r == '-' || r == '_' || r == '/' || unicode.IsSpace(r)
	})
	for i, part := range parts {
		if branded, ok := humanLabelBrands[strings.ToLower(part)]; ok {
			parts[i] = branded
			continue
		}
		runes := []rune(part)
		if len(runes) > 0 {
			runes[0] = unicode.ToUpper(runes[0])
			parts[i] = string(runes)
		}
	}
	return strings.Join(parts, " ")
}

func paneTitleText(th m.Theme, text string) m.Node {
	return m.Text(text, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate().PadTRBL(0, 1, 0, 0))
}

func pluralCount(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func keyedNode(key string, node m.Node) m.Node {
	switch v := node.(type) {
	case *m.Element:
		return v.Key(key)
	case m.Stack:
		return v.Key(key)
	default:
		return m.Box(m.Props{Style: m.NewStyle().WPct(100)}, node).Key(key)
	}
}

func severityColor(th m.Theme, severity string) m.Color {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical", "high", "error", "fail":
		return th.Error
	case "medium", "warn", "warning":
		return th.Warning
	case "low", "info", "advisory":
		return th.Primary
	default:
		return th.FGSecondary
	}
}

type streamCancelBox struct {
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (b *streamCancelBox) replace(fn context.CancelFunc) {
	b.mu.Lock()
	prev := b.cancel
	b.cancel = fn
	b.mu.Unlock()
	if prev != nil {
		prev()
	}
}

func (b *streamCancelBox) stop() {
	b.replace(nil)
}

type inFlightSet struct {
	mu     sync.Mutex
	seq    uint64
	active map[string]uint64
}

func (s *inFlightSet) tryEnter(key string) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		if _, exists := s.active[key]; exists {
			return 0, false
		}
	} else {
		s.active = make(map[string]uint64)
	}
	s.seq++
	s.active[key] = s.seq
	return s.seq, true
}

func (s *inFlightSet) leave(key string, tok uint64) {
	s.mu.Lock()
	if s.active != nil && s.active[key] == tok {
		delete(s.active, key)
	}
	s.mu.Unlock()
}

func (s *inFlightSet) reset() {
	s.mu.Lock()
	s.active = nil
	s.mu.Unlock()
}

// stripURLPassword removes any embedded userinfo credentials from a server URL before displaying or pre-filling inputs.
func stripURLPassword(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = nil
		return u.String()
	}
	if !strings.Contains(raw, "://") {
		if u, err := url.Parse("http://" + raw); err == nil && u.User != nil {
			u.User = nil
			return strings.TrimPrefix(u.String(), "http://")
		}
	}
	return raw
}

// sysFormatBytes formats a byte count into a short human-readable size label.
func sysFormatBytes(n int64) string {
	if n < 0 {
		return ""
	}
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

type pendingProfRetry struct {
	kind    string // "rename" or "delete"
	oldName string
	newName string
	windows int32
}

type setupPendingFocus struct {
	id     string
	stepID string
	seq    uint64
	force  bool
}

func setupStepsHasID(steps []*setupv1.Step, id string) bool {
	if id == "" {
		return false
	}
	for _, st := range steps {
		if st.GetId() == id {
			return true
		}
	}
	return false
}

func visibleSetupSteps(plan *setupv1.PlanResponse) []*setupv1.Step {
	if plan == nil {
		return nil
	}
	var steps []*setupv1.Step
	for _, st := range plan.GetSteps() {
		if st.GetState() != setupv1.StepState_STEP_STATE_HIDDEN && !st.GetFound().GetAbsent() {
			steps = append(steps, st)
		}
	}
	return steps
}

func resolveSetupStep(steps []*setupv1.Step, selectedID string) (int, *setupv1.Step) {
	for i, st := range steps {
		if st.GetId() == selectedID {
			return i, st
		}
	}
	if len(steps) == 0 {
		return 0, nil
	}
	for i, st := range steps {
		if st.GetNeeded() && !st.GetFound().GetDone() && st.GetState() != setupv1.StepState_STEP_STATE_DONE && st.GetState() != setupv1.StepState_STEP_STATE_GONE && st.GetState() != setupv1.StepState_STEP_STATE_SKIPPED {
			return i, st
		}
	}
	return 0, steps[0]
}

func resolveSetupCurID(plan *setupv1.PlanResponse, selectedID string) string {
	_, cur := resolveSetupStep(visibleSetupSteps(plan), selectedID)
	if cur == nil {
		return ""
	}
	return cur.GetId()
}

func setupPickOptionMatches(o *configv1.Option, pq string) bool {
	if pq == "" {
		return true
	}
	rawTitle := state.CleanText(o.GetTitle())
	rawDesc := oneLineSummary(o.GetDescription())
	safeTitle := safePickerTitle(rawTitle, rawDesc, o.GetValue())
	hay := strings.ToLower(safeTitle + " " + rawTitle + " " + o.GetValue() + " " + rawDesc + " " + o.GetGroup() + " " + o.GetBadge())
	return strings.Contains(hay, pq)
}

// 1. Setup Wizard (SetupService: Start, Plan, Mark, Prove, Skip, PreviewBlank, ApplyBlank + inline ConfigService.Options picker)
var sysSetupComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysSetupState struct {
		gen                 uint64
		planSeq             uint64
		actSeq              uint64
		blankSeq            uint64
		blankApplySeq       uint64
		proveSeq            uint64
		plan                *setupv1.PlanResponse
		selectedID          string
		proving             bool
		proveRes            *setupv1.ProveResponse
		action              string
		loading             bool
		loaded              bool
		rollbackResync      bool
		err                 string
		blankOpen           bool
		blankLoading        bool
		blankApplying       bool
		blankRollbackResync bool
		blankResp           *setupv1.BlankResponse
		blankErr            string
		narrowPane          string
		pendingFocus        setupPendingFocus
	}

	type sysSetupPickState struct {
		gen            uint64
		seq            uint64
		saveSeq        uint64
		opts           []*configv1.Option
		optKey         string
		loading        bool
		rollbackResync bool
		err            string
		note           string
		idx            int
		setting        *configv1.Setting
		saving         bool
		rev            uint64
	}

	setupState, updateSetupState := m.UseUpdater(c, sysSetupState{narrowPane: "steps"})
	plan := setupState.plan
	selectedID := setupState.selectedID
	proving := setupState.proving
	proveRes := setupState.proveRes
	setupAction := setupState.action
	busy := setupAction != ""
	loading := setupState.loading
	planLoaded := setupState.loaded
	setupRollbackResync := setupState.rollbackResync
	loadErr := setupState.err
	blankOpen := setupState.blankOpen
	blankLoading := setupState.blankLoading
	blankApplying := setupState.blankApplying
	blankRollbackResync := setupState.blankRollbackResync
	blankResp := setupState.blankResp
	blankErr := setupState.blankErr
	narrowPane := setupState.narrowPane
	pendingFocus := setupState.pendingFocus
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})

	// Inline setting option picker state for steps with Step.Setting != "" (such as language.use).
	pickState, updatePickState := m.UseUpdater(c, sysSetupPickState{})
	pickOpts := pickState.opts
	pickOptKey := pickState.optKey
	pickLoading := pickState.loading
	pickRollbackResync := pickState.rollbackResync
	pickErr := pickState.err
	pickNote := pickState.note
	pickIdx := pickState.idx
	pickSaving := pickState.saving
	pickRev := pickState.rev
	pickSetting := pickState.setting
	pickFilter, setPickFilter := m.UseState(c, "")
	pickFilterRef := m.UseRef(c, &atomic.Value{})
	pickFilterRef.Current.Store(pickFilter)
	pickFilterFocused, setPickFilterFocused := m.UseState(c, false)
	pickFilterFocusedRef := m.UseRef(c, false)
	pickListFocused, setPickListFocused := m.UseState(c, false)
	pickListFocusedRef := m.UseRef(c, false)
	stepsListFocusedRef := m.UseRef(c, false)
	stepsPaneFocusedRef := m.UseRef(c, &atomic.Bool{})
	detailFocusedRef := m.UseRef(c, &atomic.Bool{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	setupScopeRef := m.UseRef(c, &atomic.Uint64{})
	planSeqRef := m.UseRef(c, &atomic.Uint64{})
	blankSeqRef := m.UseRef(c, &atomic.Uint64{})
	blankApplySeqRef := m.UseRef(c, &atomic.Uint64{})
	pickSeqRef := m.UseRef(c, &atomic.Uint64{})
	pickSaveSeqRef := m.UseRef(c, &atomic.Uint64{})
	proveSeqRef := m.UseRef(c, &atomic.Uint64{})
	setupActSeqRef := m.UseRef(c, &atomic.Uint64{})
	prevPickScopeRef := m.UseRef(c, "")
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	prevLayoutProfileRef := m.UseRef(c, p.profile)
	prevLayoutProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLayoutLinkRevRef := m.UseRef(c, p.linkRev)
	linkStepsFocusedRef := m.UseRef(c, false)
	linkDetailFocusedRef := m.UseRef(c, false)
	hasInlinePickerRef := m.UseRef(c, false)
	const setupDetailFocusSentinel = "__setup_detail_focus__"
	curIDRef := m.UseRef(c, &atomic.Value{})
	selectedIDRef := m.UseRef(c, &atomic.Value{})
	selectedIDRef.Current.Store(selectedID)
	m.UseEffect(c, func() m.Cleanup {
		return func() {
			setupScopeRef.Current.Add(1)
			planSeqRef.Current.Add(1)
			blankSeqRef.Current.Add(1)
			blankApplySeqRef.Current.Add(1)
			pickSeqRef.Current.Add(1)
			pickSaveSeqRef.Current.Add(1)
			proveSeqRef.Current.Add(1)
			setupActSeqRef.Current.Add(1)
		}
	}, m.OnMount)

	blankLoadingRef := m.UseRef(c, &atomic.Bool{})
	blankRequestedRef := m.UseRef(c, &atomic.Bool{})
	pendingFocusIDRef := m.UseRef(c, "")
	pendingFocusIDRef.Current = pendingFocus.id
	applyPendingFocus := func(prev setupPendingFocus, id, stepID string, force bool) setupPendingFocus {
		if id == "" {
			return setupPendingFocus{seq: prev.seq}
		}
		return setupPendingFocus{id: id, stepID: stepID, seq: prev.seq + 1, force: force}
	}
	setPendingFocusWithForce := func(id, stepID string, force bool) {
		updateSetupState(func(prev sysSetupState) sysSetupState {
			prev.pendingFocus = applyPendingFocus(prev.pendingFocus, id, stepID, force)
			return prev
		})
	}
	setPendingFocus := func(id, stepID string) {
		setPendingFocusWithForce(id, stepID, false)
	}
	clearPendingFocusSeq := func(seq uint64) {
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.pendingFocus.seq == seq {
				prev.pendingFocus = setupPendingFocus{seq: prev.pendingFocus.seq}
			}
			return prev
		})
	}
	setPickIdx := func(i int) {
		updatePickState(func(prev sysSetupPickState) sysSetupPickState {
			prev.idx = i
			return prev
		})
	}

	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	effW := sysEffectiveW(p.paneW, win.W)
	shortH := win.H > 0 && win.H <= 32
	narrowSingle := effW < 92
	prevNarrowSingleRef := m.UseRef(c, narrowSingle)
	narrowSingleRef := m.UseRef(c, &atomic.Bool{})
	narrowSingleRef.Current.Store(narrowSingle)
	narrowPaneRef := m.UseRef(c, &atomic.Value{})
	narrowPaneRef.Current.Store(narrowPane)
	getNarrowPane := func() string {
		if v, ok := narrowPaneRef.Current.Load().(string); ok {
			return v
		}
		return "steps"
	}

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	isBlankStepID := func(id string) bool {
		low := strings.ToLower(strings.TrimSpace(id))
		return low == "blank" || low == "blank-slate" || low == "blank_slate"
	}

	reload := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		cli := p.app.Client()
		if cli == nil {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				scope := setupScopeRef.Current.Load()
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope {
						return prev
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
			}
			if notifyOffline {
				p.app.Notify("error", "Setup", "Not connected to server.")
			}
			return
		}
		scope := setupScopeRef.Current.Load()
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope {
						return prev
					}
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		seq := planSeqRef.Current.Add(1)
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.gen != scope {
				return prev
			}
			prev.planSeq = seq
			prev.loading = true
			prev.err = ""
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				if !committed && setupScopeRef.Current.Load() == scope && planSeqRef.Current.Load() == seq {
					if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							updateSetupState(func(prev sysSetupState) sysSetupState {
								if prev.gen != scope || prev.planSeq != seq {
									return prev
								}
								prev.loading = false
								prev.rollbackResync = true
								return prev
							})
						}
						return
					}
					updateSetupState(func(prev sysSetupState) sysSetupState {
						if prev.gen != scope || prev.planSeq != seq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.loading = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
							}
							return prev
						}
						prev.loading = false
						prev.loaded = true
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Plan(ctx, &setupv1.PlanRequest{})
			if setupScopeRef.Current.Load() != scope || planSeqRef.Current.Load() != seq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.planSeq != seq {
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
			if r != nil {
				liveCurID, _ := curIDRef.Current.Load().(string)
				curSelectedID, _ := selectedIDRef.Current.Load().(string)
				nextCurID := resolveSetupCurID(r, curSelectedID)
				closeBlank := false
				if nextCurID == liveCurID {
					blankRequestedRef.Current.Store(false)
				} else if !isBlankStepID(nextCurID) && !blankRequestedRef.Current.Load() {
					closeBlank = true
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.planSeq != seq {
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
					prev.plan = r
					if closeBlank {
						prev.blankOpen = false
						prev.blankRollbackResync = false
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
			}
		}()
	}

	m.UseLayoutEffect(c, func() m.Cleanup {
		if prevLayoutProfileRef.Current != p.profile || prevLayoutProfileSwitchSeqRef.Current != profileSwitchSeq || prevLayoutLinkRevRef.Current != p.linkRev {
			prevLayoutProfileRef.Current = p.profile
			prevLayoutProfileSwitchSeqRef.Current = profileSwitchSeq
			prevLayoutLinkRevRef.Current = p.linkRev
			linkStepsFocusedRef.Current = linkStepsFocusedRef.Current || stepsPaneFocusedRef.Current.Load() || stepsListFocusedRef.Current
			linkDetailFocusedRef.Current = linkDetailFocusedRef.Current || detailFocusedRef.Current.Load() || pickFilterFocusedRef.Current || pickListFocusedRef.Current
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
		wasStepsFocused := stepsPaneFocusedRef.Current.Load() || stepsListFocusedRef.Current || linkStepsFocusedRef.Current
		wasDetailFocused := detailFocusedRef.Current.Load() || pickFilterFocusedRef.Current || pickListFocusedRef.Current || linkDetailFocusedRef.Current
		linkStepsFocusedRef.Current = false
		linkDetailFocusedRef.Current = false
		wasFocused := wasStepsFocused || wasDetailFocused
		isOfflineNow := p.app.Client() == nil
		newGen := setupScopeRef.Current.Add(1)
		newPlanSeq := planSeqRef.Current.Add(1)
		newBlankSeq := blankSeqRef.Current.Add(1)
		newBlankApplySeq := blankApplySeqRef.Current.Add(1)
		newProveSeq := proveSeqRef.Current.Add(1)
		newActSeq := setupActSeqRef.Current.Add(1)
		newPickSeq := pickSeqRef.Current.Add(1)
		newPickSaveSeq := pickSaveSeqRef.Current.Add(1)
		blankRequestedRef.Current.Store(false)
		blankLoadingRef.Current.Store(false)
		resetPendingThisCommit = true
		pendingFocusIDRef.Current = ""
		var nextFocusID, nextFocusStepID string
		nextFocusForce := false
		if profileChanged {
			stepsPaneFocusedRef.Current.Store(false)
			detailFocusedRef.Current.Store(false)
			focusPromRef.Current.cancel()
			pickFilterRef.Current.Store("")
			setPickFilter("")
			if wasFocused {
				nextFocusForce = true
				if isOfflineNow {
					nextFocusID = "setup-refresh"
				} else {
					nextFocusID = "setup-steps-list"
				}
			}
		} else if linkChanged && isOfflineNow && wasFocused {
			nextFocusID = "setup-refresh"
			nextFocusForce = true
		} else if linkChanged && wasDetailFocused && (blankOpen || hasInlinePickerRef.Current) && (!narrowSingle || narrowPane == "detail") {
			curIDVal, _ := curIDRef.Current.Load().(string)
			nextFocusID = setupDetailFocusSentinel
			nextFocusStepID = curIDVal
			nextFocusForce = true
		}
		updateSetupState(func(prev sysSetupState) sysSetupState {
			next := prev
			next.gen = newGen
			next.planSeq = newPlanSeq
			next.actSeq = newActSeq
			next.blankSeq = newBlankSeq
			next.blankApplySeq = newBlankApplySeq
			next.proveSeq = newProveSeq
			next.blankResp = nil
			next.blankErr = ""
			next.blankLoading = false
			next.blankApplying = false
			next.rollbackResync = false
			next.blankRollbackResync = false
			if isOfflineNow {
				next.blankOpen = false
			}
			next.action = ""
			next.proving = false
			next.proveRes = nil
			next.pendingFocus = applyPendingFocus(prev.pendingFocus, nextFocusID, nextFocusStepID, nextFocusForce)
			if profileChanged {
				next.plan = nil
				next.loading = false
				next.loaded = false
				next.err = ""
				next.selectedID = ""
				next.narrowPane = "steps"
				next.blankOpen = false
			}
			return next
		})
		updatePickState(func(prev sysSetupPickState) sysSetupPickState {
			next := prev
			next.gen = newGen
			next.seq = newPickSeq
			next.saveSeq = newPickSaveSeq
			next.saving = false
			next.rollbackResync = false
			if profileChanged {
				next.opts = nil
				next.optKey = ""
				next.loading = false
				next.err = ""
				next.note = ""
				next.idx = 0
				next.setting = nil
			}
			return next
		})
		reload(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	steps := visibleSetupSteps(plan)

	doneCount := 0
	reqUndone := 0
	for _, st := range steps {
		done := st.GetProved() || st.GetFound().GetDone() || st.GetState() == setupv1.StepState_STEP_STATE_DONE || st.GetState() == setupv1.StepState_STEP_STATE_GONE
		if done {
			doneCount++
		} else if st.GetNeeded() && st.GetState() != setupv1.StepState_STEP_STATE_SKIPPED {
			reqUndone++
		}
	}
	hasRequiredUndone := reqUndone > 0

	selIdx, cur := resolveSetupStep(steps, selectedID)

	curID := ""
	curSetting := ""
	if cur != nil {
		curID = cur.GetId()
		curSetting = strings.TrimSpace(cur.GetSetting())
	}
	curIDRef.Current.Store(curID)
	pickKeyMatches := curSetting != "" && pickOptKey == curSetting
	var curPickOpts []*configv1.Option
	curPickNote := ""
	var curPickSetting *configv1.Setting
	curPickErr := ""
	if pickKeyMatches {
		curPickOpts = pickOpts
		curPickNote = pickNote
		curPickSetting = pickSetting
		curPickErr = pickErr
	}
	pickHasErrorOnly := curPickErr != "" && len(curPickOpts) == 0
	hasInlinePicker := curSetting != "" && ((pickLoading && (pickOptKey == "" || pickOptKey == curSetting)) || (pickKeyMatches && (len(curPickOpts) > 0 || curPickErr != "")))
	hasInlinePickerRef.Current = hasInlinePicker

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() {
			return
		}
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			if !paneFocusedRef.Current.Load() {
				return
			}
			if narrowSingle && narrowPane == "detail" && !(pickFilterFocusedRef.Current && pickFilter != "") {
				ev.StopPropagation()
				ev.PreventDefault()
				updateSetupState(func(prev sysSetupState) sysSetupState {
					prev.narrowPane = "steps"
					prev.pendingFocus = applyPendingFocus(prev.pendingFocus, "setup-steps-list", "", false)
					return prev
				})
			}
			return
		}
		if (!narrowSingle || narrowPane == "detail") && hasInlinePicker && !pickHasErrorOnly && !pickFilterFocusedRef.Current && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("setup-pick-filter")
			}
		}
	})

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			switch {
			case narrowSingle && narrowPane == "detail" && hasInlinePicker && !pickHasErrorOnly && !pickFilterFocused:
				p.onSubContext("setup:detail:picker")
			case !narrowSingle && hasInlinePicker && !pickHasErrorOnly && !pickFilterFocused:
				p.onSubContext("setup:picker")
			case narrowSingle && narrowPane == "detail":
				p.onSubContext("setup:detail")
			default:
				p.onSubContext("")
			}
		}
		return nil
	}, narrowSingle, narrowPane, hasInlinePicker, pickHasErrorOnly, pickFilterFocused)

	// Load inline ConfigService.Options and setting metadata whenever the active Setup step targets a setting key.
	pickReloadedThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		scope := fmt.Sprintf("%d\x00%s\x00%d\x00%s", p.linkRev, p.profile, profileSwitchSeq, curSetting)
		scopeChanged := prevPickScopeRef.Current != scope
		prevPickScopeRef.Current = scope
		gen := setupScopeRef.Current.Load()
		seq := pickSeqRef.Current.Add(1)
		if curSetting == "" {
			updatePickState(func(prev sysSetupPickState) sysSetupPickState {
				if prev.gen != gen {
					return prev
				}
				prev.seq = seq
				prev.opts = nil
				prev.optKey = ""
				prev.setting = nil
				prev.note = ""
				prev.err = ""
				prev.loading = false
				prev.rollbackResync = false
				return prev
			})
			return nil
		}
		reqSwitchSeq := profileSwitchSeq
		cli := p.app.Client()
		if cli == nil {
			key := curSetting
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updatePickState(func(prev sysSetupPickState) sysSetupPickState {
					if prev.gen != gen {
						return prev
					}
					prev.seq = seq
					if scopeChanged {
						prev.opts = nil
						prev.setting = nil
						prev.note = ""
						prev.err = ""
					}
					prev.optKey = key
					prev.loading = false
					prev.rollbackResync = false
					return prev
				})
			}
			return nil
		}
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updatePickState(func(prev sysSetupPickState) sysSetupPickState {
					if prev.gen != gen {
						return prev
					}
					prev.seq = seq
					if scopeChanged {
						prev.opts = nil
						prev.optKey = ""
						prev.setting = nil
						prev.note = ""
						prev.err = ""
					}
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return nil
		}
		key := curSetting
		pickReloadedThisCommit = true
		updatePickState(func(prev sysSetupPickState) sysSetupPickState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			if scopeChanged {
				prev.opts = nil
				prev.optKey = ""
				prev.setting = nil
				prev.note = ""
			}
			prev.err = ""
			prev.loading = true
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				if !committed && setupScopeRef.Current.Load() == gen && pickSeqRef.Current.Load() == seq {
					if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							updatePickState(func(prev sysSetupPickState) sysSetupPickState {
								if prev.gen != gen || prev.seq != seq {
									return prev
								}
								prev.loading = false
								prev.rollbackResync = true
								return prev
							})
						}
						return
					}
					updatePickState(func(prev sysSetupPickState) sysSetupPickState {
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
						prev.loading = false
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			cfgSvc := configv1connect.NewConfigServiceClient(cli.Conn())
			getResp, _ := cfgSvc.Get(ctx, &configv1.GetRequest{Key: key})
			if setupScopeRef.Current.Load() != gen || pickSeqRef.Current.Load() != seq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			resp, err := cfgSvc.Options(ctx, &configv1.OptionsRequest{Key: key})
			if setupScopeRef.Current.Load() != gen || pickSeqRef.Current.Load() != seq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			var nextSetting *configv1.Setting
			if getResp != nil {
				nextSetting = getResp.GetSetting()
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updatePickState(func(prev sysSetupPickState) sysSetupPickState {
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
					prev.setting = nextSetting
					prev.err = errMsg
					prev.opts = nil
					prev.note = ""
					prev.optKey = key
					prev.loading = false
					prev.rollbackResync = false
					return prev
				})
				return
			}
			var nextOpts []*configv1.Option
			nextNote := ""
			nextIdx := -1
			if resp != nil {
				nextOpts = resp.GetOptions()
				nextNote = rewriteSlashFindingText(resp.GetNote(), nil)
				pq := ""
				if v, ok := pickFilterRef.Current.Load().(string); ok {
					pq = strings.ToLower(strings.TrimSpace(v))
				}
				filteredIdx := 0
				for _, o := range nextOpts {
					if !setupPickOptionMatches(o, pq) {
						continue
					}
					if o.GetCurrent() {
						nextIdx = filteredIdx
						break
					}
					filteredIdx++
				}
			}
			committed = true
			updatePickState(func(prev sysSetupPickState) sysSetupPickState {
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
				prev.setting = nextSetting
				prev.err = ""
				prev.opts = nextOpts
				prev.note = nextNote
				prev.optKey = key
				if nextIdx >= 0 {
					prev.idx = nextIdx
				}
				prev.loading = false
				prev.rollbackResync = false
				return prev
			})
		}()
		return nil
	}, curSetting, p.linkRev, p.profile, profileSwitchSeq, pickRev)

	loadBlankPreview := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		cli := p.app.Client()
		if cli == nil {
			if notifyOffline {
				p.app.Notify("error", "Blank Slate", "Not connected to server.")
			}
			return
		}
		scope := setupScopeRef.Current.Load()
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				blankLoadingRef.Current.Store(false)
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope {
						return prev
					}
					prev.blankLoading = false
					prev.blankRollbackResync = true
					return prev
				})
			}
			return
		}
		seq := blankSeqRef.Current.Add(1)
		blankLoadingRef.Current.Store(true)
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.gen != scope {
				return prev
			}
			prev.blankSeq = seq
			prev.blankOpen = true
			prev.blankLoading = true
			prev.blankErr = ""
			prev.blankRollbackResync = false
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				if blankSeqRef.Current.Load() == seq {
					blankLoadingRef.Current.Store(false)
				}
				if !committed && setupScopeRef.Current.Load() == scope && blankSeqRef.Current.Load() == seq {
					if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							updateSetupState(func(prev sysSetupState) sysSetupState {
								if prev.gen != scope || prev.blankSeq != seq {
									return prev
								}
								prev.blankLoading = false
								prev.blankRollbackResync = true
								return prev
							})
						}
						return
					}
					updateSetupState(func(prev sysSetupState) sysSetupState {
						if prev.gen != scope || prev.blankSeq != seq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.blankLoading = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.blankRollbackResync = true
							}
							return prev
						}
						prev.blankLoading = false
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).PreviewBlank(ctx, &setupv1.PreviewBlankRequest{})
			if setupScopeRef.Current.Load() != scope || blankSeqRef.Current.Load() != seq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			if blankSeqRef.Current.Load() == seq {
				blankLoadingRef.Current.Store(false)
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.blankSeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.blankLoading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.blankRollbackResync = true
						}
						return prev
					}
					prev.blankErr = errMsg
					prev.blankLoading = false
					prev.blankRollbackResync = false
					return prev
				})
				return
			}
			committed = true
			updateSetupState(func(prev sysSetupState) sysSetupState {
				if prev.gen != scope || prev.blankSeq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.blankLoading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.blankRollbackResync = true
					}
					return prev
				}
				prev.blankErr = ""
				prev.blankResp = r
				prev.blankLoading = false
				prev.blankRollbackResync = false
				return prev
			})
		}()
	}

	computePostSetupFocus := func(stepID string, fromLeftPane bool) (string, string) {
		if !paneFocusedRef.Current.Load() {
			return "", ""
		}
		if fromLeftPane {
			if !stepsPaneFocusedRef.Current.Load() {
				return "", ""
			}
			if narrowSingleRef.Current.Load() && getNarrowPane() == "detail" {
				return "", ""
			}
			return "setup-steps-list", ""
		}
		if !detailFocusedRef.Current.Load() {
			return "", ""
		}
		if narrowSingleRef.Current.Load() && getNarrowPane() != "detail" {
			return "", ""
		}
		return setupDetailFocusSentinel, stepID
	}

	queueFallbackFocus := func(prev *sysSetupState, stepID string, fromLeftPane bool) {
		if prev.pendingFocus.id != "" {
			return
		}
		if focusID, focusStepID := computePostSetupFocus(stepID, fromLeftPane); focusID != "" {
			prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
		}
	}

	applyBlankSlate := func() {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Blank Slate", "Not connected to server.")
			return
		}
		if blankApplying {
			return
		}
		paneFocusedRef.Current.Store(true)
		detailFocusedRef.Current.Store(true)
		scope := setupScopeRef.Current.Load()
		seq := blankApplySeqRef.Current.Add(1)
		bseq := blankSeqRef.Current.Add(1)
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.gen != scope {
				return prev
			}
			prev.blankApplySeq = seq
			prev.blankSeq = bseq
			prev.blankApplying = true
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			defer func() {
				if !committed && setupScopeRef.Current.Load() == scope {
					applyMatch := blankApplySeqRef.Current.Load() == seq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if applyMatch || resync {
						updateSetupState(func(prev sysSetupState) sysSetupState {
							if prev.gen != scope {
								return prev
							}
							if applyMatch && prev.blankApplySeq == seq {
								prev.blankApplying = false
								if !resync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
									queueFallbackFocus(&prev, "", false)
								}
							}
							if resync {
								prev.rollbackResync = true
								if prev.blankOpen {
									prev.blankRollbackResync = true
								}
								queueFallbackFocus(&prev, "", false)
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || setupScopeRef.Current.Load() != scope || blankApplySeqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			svc := setupv1connect.NewSetupServiceClient(cli.Conn())
			r, err := svc.ApplyBlank(ctx, &setupv1.ApplyBlankRequest{})
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if blankApplySeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Blank Slate", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			note := "Applied blank slate."
			if r != nil && r.GetSaid() != "" {
				note = cleanSetupCopy(r.GetSaid())
			}
			p.app.Notify("success", "Blank Slate", note)
			focusID, focusStepID := computePostSetupFocus("", false)
			pseq := planSeqRef.Current.Add(1)
			pctx, pcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			planResp, perr := svc.Plan(pctx, &setupv1.PlanRequest{})
			pcancel()
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if blankApplySeqRef.Current.Load() != seq {
				return
			}
			if perr == nil && planResp != nil && planSeqRef.Current.Load() == pseq {
				liveCurID, _ := curIDRef.Current.Load().(string)
				curSelectedID, _ := selectedIDRef.Current.Load().(string)
				nextCurID := resolveSetupCurID(planResp, curSelectedID)
				closeBlank := false
				if nextCurID == liveCurID {
					blankRequestedRef.Current.Store(false)
				} else if !isBlankStepID(nextCurID) && !blankRequestedRef.Current.Load() {
					closeBlank = true
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.blankApplySeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.blankApplying = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							queueFallbackFocus(&prev, "", false)
						}
						return prev
					}
					prev.blankApplying = false
					if prev.blankSeq == bseq {
						prev.blankResp = r
						prev.blankErr = ""
						prev.blankRollbackResync = false
					}
					if prev.planSeq <= pseq {
						prev.planSeq = pseq
						prev.plan = planResp
						prev.err = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						if closeBlank {
							prev.blankOpen = false
							prev.blankRollbackResync = false
						}
					}
					if focusID != "" {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			} else {
				if (perr != nil || planResp == nil) && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.blankApplySeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.blankApplying = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							queueFallbackFocus(&prev, "", false)
						}
						return prev
					}
					prev.blankApplying = false
					if prev.blankSeq == bseq {
						prev.blankResp = r
						prev.blankErr = ""
						prev.blankRollbackResync = false
					}
					if focusID != "" {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			}
		}()
	}

	// Reset step-scoped state and manage Blank Slate preview open/close in one effect on curID.
	blankClosedThisCommit := false
	blankReloadedThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		newProveSeq := proveSeqRef.Current.Add(1)
		setPickFilter("")
		pickFilterRef.Current.Store("")
		setPickIdx(0)
		pickListFocusedRef.Current = false
		setPickListFocused(false)
		closeBlank := false
		if isBlankStepID(curID) {
			blankRequestedRef.Current.Store(false)
			blankReloadedThisCommit = true
			loadBlankPreview(false)
		} else if blankRequestedRef.Current.Swap(false) {
			// Keep an explicit Blank way preview open across an immediate curID shift.
		} else {
			closeBlank = true
			blankClosedThisCommit = true
		}
		updateSetupState(func(prev sysSetupState) sysSetupState {
			prev.proveSeq = newProveSeq
			prev.proving = false
			prev.proveRes = nil
			if closeBlank {
				prev.blankOpen = false
				prev.blankRollbackResync = false
			}
			return prev
		})
		return nil
	}, curID, p.linkRev, p.profile, profileSwitchSeq)

	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		anyResync := setupRollbackResync || blankRollbackResync || pickRollbackResync
		if (!rollbackChanged && !anyResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !planLoaded || setupRollbackResync || (rollbackChanged && loading) {
			reload(false)
		}
		if !pickReloadedThisCommit && curSetting != "" && (pickRollbackResync || pickOptKey != curSetting || (rollbackChanged && pickLoading)) {
			updatePickState(func(prev sysSetupPickState) sysSetupPickState {
				if prev.gen != setupScopeRef.Current.Load() {
					return prev
				}
				prev.rollbackResync = false
				prev.rev++
				return prev
			})
		}
		if !blankClosedThisCommit && !blankReloadedThisCommit && (blankRollbackResync || (blankOpen && ((blankResp == nil && blankErr == "") || (rollbackChanged && blankLoading)))) {
			loadBlankPreview(false)
		}
		return nil
	}, rollbackSeq, setupRollbackResync, blankRollbackResync, pickRollbackResync)

	prevPickStepRef := m.UseRef(c, curID)
	m.UseEffect(c, func() m.Cleanup {
		stepChanged := prevPickStepRef.Current != curID
		prevPickStepRef.Current = curID
		if stepChanged || !hasInlinePicker || (narrowSingle && narrowPane != "detail") {
			pickFilterFocusedRef.Current = false
			setPickFilterFocused(false)
			pickListFocusedRef.Current = false
			setPickListFocused(false)
		}
		return nil
	}, curID, hasInlinePicker, narrowSingle, narrowPane)

	clearPendingDetailFocus := func() {
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.pendingFocus.id == setupDetailFocusSentinel || strings.HasPrefix(prev.pendingFocus.id, "setup-way-") {
				prev.pendingFocus = setupPendingFocus{seq: prev.pendingFocus.seq}
			}
			return prev
		})
	}

	markStep := func(actionKey, about string, action setupv1.MarkAction, okNote string) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Setup", "Not connected to server.")
			return
		}
		if busy {
			return
		}
		scope := setupScopeRef.Current.Load()
		actSeq := setupActSeqRef.Current.Add(1)
		pseq := planSeqRef.Current.Add(1)
		targetStep := curID
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.gen != scope {
				return prev
			}
			prev.actSeq = actSeq
			prev.planSeq = pseq
			prev.action = actionKey
			return prev
		})
		fallbackStep := targetStep
		if action == setupv1.MarkAction_MARK_ACTION_WAY || action == setupv1.MarkAction_MARK_ACTION_FINISH {
			fallbackStep = ""
		}
		go func() {
			committed := false
			abortedPostMutation := false
			defer func() {
				if !committed && setupScopeRef.Current.Load() == scope {
					actMatch := setupActSeqRef.Current.Load() == actSeq
					planMatch := planSeqRef.Current.Load() == pseq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || planMatch || resync {
						updateSetupState(func(prev sysSetupState) sysSetupState {
							if prev.gen != scope {
								return prev
							}
							canFocus := action == setupv1.MarkAction_MARK_ACTION_WAY || action == setupv1.MarkAction_MARK_ACTION_FINISH || prev.selectedID == "" || prev.selectedID == targetStep
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if !resync && canFocus && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
									queueFallbackFocus(&prev, fallbackStep, false)
								}
							}
							if planMatch && prev.planSeq == pseq {
								prev.loading = false
							}
							if resync {
								prev.rollbackResync = true
								if prev.blankOpen || (action == setupv1.MarkAction_MARK_ACTION_WAY && strings.EqualFold(about, "blank")) {
									prev.blankRollbackResync = true
								}
								if canFocus {
									queueFallbackFocus(&prev, fallbackStep, false)
								}
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || setupScopeRef.Current.Load() != scope || setupActSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Mark(ctx, &setupv1.MarkRequest{
				About:  about,
				Action: action,
			})
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if setupActSeqRef.Current.Load() != actSeq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Setup", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			focusStep := ""
			ws := ""
			nextSelected := ""
			applyPlan := r != nil && planSeqRef.Current.Load() == pseq
			curSelected := ""
			if action != setupv1.MarkAction_MARK_ACTION_WAY {
				curSelected, _ = selectedIDRef.Current.Load().(string)
			}
			sameStepLive := action == setupv1.MarkAction_MARK_ACTION_WAY || curSelected == "" || curSelected == targetStep
			if applyPlan {
				nextSteps := visibleSetupSteps(r)
				if action == setupv1.MarkAction_MARK_ACTION_WAY {
					if cand := strings.TrimSpace(r.GetWayStep()); setupStepsHasID(nextSteps, cand) {
						ws = cand
						focusStep = cand
						nextSelected = cand
					}
				} else if action != setupv1.MarkAction_MARK_ACTION_FINISH && sameStepLive {
					if setupStepsHasID(nextSteps, targetStep) {
						focusStep = targetStep
						nextSelected = targetStep
					}
				}
			}
			var focusID, focusStepID string
			if sameStepLive {
				focusID, focusStepID = computePostSetupFocus(focusStep, false)
			}
			if applyPlan {
				closeBlank := false
				if action == setupv1.MarkAction_MARK_ACTION_WAY {
					liveCurID, _ := curIDRef.Current.Load().(string)
					curSelectedID, _ := selectedIDRef.Current.Load().(string)
					nextCurID := resolveSetupCurID(r, cmp.Or(ws, curSelectedID))
					if strings.EqualFold(about, "blank") {
						if isBlankStepID(nextCurID) {
							blankRequestedRef.Current.Store(false)
							if nextCurID == liveCurID && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								loadBlankPreview(false)
							}
						} else {
							blankRequestedRef.Current.Store(nextCurID != liveCurID)
							if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
								loadBlankPreview(false)
							}
						}
					} else {
						blankRequestedRef.Current.Store(false)
						if !isBlankStepID(nextCurID) {
							closeBlank = true
						}
					}
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if prev.planSeq == pseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen || (action == setupv1.MarkAction_MARK_ACTION_WAY && strings.EqualFold(about, "blank")) {
								prev.blankRollbackResync = true
							}
							if action == setupv1.MarkAction_MARK_ACTION_WAY || action == setupv1.MarkAction_MARK_ACTION_FINISH || prev.selectedID == "" || prev.selectedID == targetStep {
								queueFallbackFocus(&prev, fallbackStep, false)
							}
						}
						return prev
					}
					prev.action = ""
					canFocus := action == setupv1.MarkAction_MARK_ACTION_WAY || prev.selectedID == "" || prev.selectedID == targetStep
					if focusID != "" && canFocus {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					if prev.planSeq == pseq {
						prev.plan = r
						prev.err = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						if nextSelected != "" && canFocus {
							prev.selectedID = nextSelected
						}
						if closeBlank {
							prev.blankOpen = false
							prev.blankRollbackResync = false
						}
					}
					return prev
				})
			} else {
				closeBlank := false
				if action == setupv1.MarkAction_MARK_ACTION_WAY {
					if strings.EqualFold(about, "blank") {
						blankRequestedRef.Current.Store(true)
						if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							loadBlankPreview(false)
						}
					} else {
						blankRequestedRef.Current.Store(false)
						liveCurID, _ := curIDRef.Current.Load().(string)
						if !isBlankStepID(liveCurID) {
							closeBlank = true
						}
					}
				}
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if prev.planSeq == pseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen || (action == setupv1.MarkAction_MARK_ACTION_WAY && strings.EqualFold(about, "blank")) {
								prev.blankRollbackResync = true
							}
							if action == setupv1.MarkAction_MARK_ACTION_WAY || action == setupv1.MarkAction_MARK_ACTION_FINISH || prev.selectedID == "" || prev.selectedID == targetStep {
								queueFallbackFocus(&prev, fallbackStep, false)
							}
						}
						return prev
					}
					prev.action = ""
					if closeBlank {
						prev.blankOpen = false
						prev.blankRollbackResync = false
					}
					canFocus := action == setupv1.MarkAction_MARK_ACTION_WAY || prev.selectedID == "" || prev.selectedID == targetStep
					if focusID != "" && canFocus {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			}
			if okNote != "" && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("success", "Setup", okNote)
			}
		}()
	}

	startSetup := func(actionKey string, rerun bool, way string) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Setup", "Not connected to server.")
			return
		}
		if busy {
			return
		}
		scope := setupScopeRef.Current.Load()
		actSeq := setupActSeqRef.Current.Add(1)
		pseq := planSeqRef.Current.Add(1)
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.gen != scope {
				return prev
			}
			prev.actSeq = actSeq
			prev.planSeq = pseq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			defer func() {
				if !committed && setupScopeRef.Current.Load() == scope {
					actMatch := setupActSeqRef.Current.Load() == actSeq
					planMatch := planSeqRef.Current.Load() == pseq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || planMatch || resync {
						updateSetupState(func(prev sysSetupState) sysSetupState {
							if prev.gen != scope {
								return prev
							}
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if !resync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
									queueFallbackFocus(&prev, "", way == "")
								}
							}
							if planMatch && prev.planSeq == pseq {
								prev.loading = false
							}
							if resync {
								prev.rollbackResync = true
								if prev.blankOpen || strings.EqualFold(way, "blank") {
									prev.blankRollbackResync = true
								}
								queueFallbackFocus(&prev, "", way == "")
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || setupScopeRef.Current.Load() != scope || setupActSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Start(ctx, &setupv1.StartRequest{
				Rerun: rerun,
				Way:   way,
			})
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if setupActSeqRef.Current.Load() != actSeq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Setup", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			focusStep := ""
			ws := ""
			applyPlan := r != nil && planSeqRef.Current.Load() == pseq
			if applyPlan {
				if cand := strings.TrimSpace(r.GetWayStep()); setupStepsHasID(visibleSetupSteps(r), cand) {
					ws = cand
					focusStep = cand
				}
			}
			focusID, focusStepID := computePostSetupFocus(focusStep, way == "")
			if applyPlan {
				liveCurID, _ := curIDRef.Current.Load().(string)
				curSelectedID, _ := selectedIDRef.Current.Load().(string)
				nextCurID := resolveSetupCurID(r, cmp.Or(ws, curSelectedID))
				closeBlank := false
				if strings.EqualFold(way, "blank") {
					if isBlankStepID(nextCurID) {
						blankRequestedRef.Current.Store(false)
						if nextCurID == liveCurID && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							loadBlankPreview(false)
						}
					} else {
						blankRequestedRef.Current.Store(nextCurID != liveCurID)
						if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							loadBlankPreview(false)
						}
					}
				} else {
					blankRequestedRef.Current.Store(false)
					if !isBlankStepID(nextCurID) {
						closeBlank = true
					}
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if prev.planSeq == pseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen || strings.EqualFold(way, "blank") {
								prev.blankRollbackResync = true
							}
							queueFallbackFocus(&prev, "", way == "")
						}
						return prev
					}
					prev.action = ""
					if focusID != "" {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					if prev.planSeq == pseq {
						prev.plan = r
						prev.err = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						if ws != "" {
							prev.selectedID = ws
						}
						if closeBlank {
							prev.blankOpen = false
							prev.blankRollbackResync = false
						}
					}
					return prev
				})
			} else {
				closeBlank := false
				if strings.EqualFold(way, "blank") {
					blankRequestedRef.Current.Store(true)
					if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						loadBlankPreview(false)
					}
				} else {
					blankRequestedRef.Current.Store(false)
					liveCurID, _ := curIDRef.Current.Load().(string)
					if !isBlankStepID(liveCurID) {
						closeBlank = true
					}
				}
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if prev.planSeq == pseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen || strings.EqualFold(way, "blank") {
								prev.blankRollbackResync = true
							}
							queueFallbackFocus(&prev, "", way == "")
						}
						return prev
					}
					prev.action = ""
					if closeBlank {
						prev.blankOpen = false
						prev.blankRollbackResync = false
					}
					if focusID != "" {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			}
		}()
	}

	skipAll := func() {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Setup", "Not connected to server.")
			return
		}
		if busy {
			return
		}
		scope := setupScopeRef.Current.Load()
		actSeq := setupActSeqRef.Current.Add(1)
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.gen != scope {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "skip-all"
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			var pseq uint64
			defer func() {
				if !committed && setupScopeRef.Current.Load() == scope {
					actMatch := setupActSeqRef.Current.Load() == actSeq
					planMatch := pseq != 0 && planSeqRef.Current.Load() == pseq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || planMatch || resync {
						updateSetupState(func(prev sysSetupState) sysSetupState {
							if prev.gen != scope {
								return prev
							}
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if !resync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
									queueFallbackFocus(&prev, "", true)
								}
							}
							if planMatch && prev.planSeq <= pseq {
								prev.loading = false
							}
							if resync {
								prev.rollbackResync = true
								if prev.blankOpen {
									prev.blankRollbackResync = true
								}
								queueFallbackFocus(&prev, "", true)
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || setupScopeRef.Current.Load() != scope || setupActSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := setupv1connect.NewSetupServiceClient(cli.Conn())
			if _, err := svc.Skip(ctx, &setupv1.SkipRequest{}); err != nil {
				if setupScopeRef.Current.Load() != scope {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedPostMutation = true
					return
				}
				if setupActSeqRef.Current.Load() != actSeq {
					return
				}
				p.app.Notify("error", "Setup", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if setupActSeqRef.Current.Load() != actSeq {
				return
			}
			p.app.Notify("info", "Setup", "Skipped remaining setup steps.")
			pseq = planSeqRef.Current.Add(1)
			r, perr := svc.Plan(ctx, &setupv1.PlanRequest{})
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			focusID, focusStepID := computePostSetupFocus("", true)
			if perr == nil && r != nil && planSeqRef.Current.Load() == pseq {
				liveCurID, _ := curIDRef.Current.Load().(string)
				curSelectedID, _ := selectedIDRef.Current.Load().(string)
				nextCurID := resolveSetupCurID(r, curSelectedID)
				closeBlank := nextCurID != liveCurID && !isBlankStepID(nextCurID) && !blankRequestedRef.Current.Load()
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if prev.actSeq == actSeq {
							prev.action = ""
						}
						if prev.planSeq <= pseq {
							prev.loading = false
						}
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							queueFallbackFocus(&prev, "", true)
						}
						return prev
					}
					if prev.actSeq == actSeq {
						prev.action = ""
						if focusID != "" {
							prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
						}
					}
					if prev.planSeq <= pseq {
						prev.planSeq = pseq
						prev.plan = r
						prev.err = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						if closeBlank {
							prev.blankOpen = false
							prev.blankRollbackResync = false
						}
					}
					return prev
				})
			} else {
				if (perr != nil || r == nil) && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							queueFallbackFocus(&prev, "", true)
						}
						return prev
					}
					prev.action = ""
					if focusID != "" {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			}
		}()
	}

	proveStep := func(id string) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Verify step", "Not connected to server.")
			return
		}
		if id == "" || proving {
			return
		}
		scope := setupScopeRef.Current.Load()
		seq := proveSeqRef.Current.Add(1)
		updateSetupState(func(prev sysSetupState) sysSetupState {
			if prev.gen != scope {
				return prev
			}
			prev.proveSeq = seq
			prev.proving = true
			prev.proveRes = nil
			if prev.selectedID == "" {
				prev.selectedID = id
			}
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			defer func() {
				if !committed && setupScopeRef.Current.Load() == scope {
					proveMatch := proveSeqRef.Current.Load() == seq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if proveMatch || resync {
						updateSetupState(func(prev sysSetupState) sysSetupState {
							if prev.gen != scope {
								return prev
							}
							if proveMatch && prev.proveSeq == seq {
								prev.proving = false
								if !resync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && (prev.selectedID == "" || prev.selectedID == id) {
									queueFallbackFocus(&prev, id, false)
								}
							}
							if resync {
								prev.rollbackResync = true
								if prev.blankOpen {
									prev.blankRollbackResync = true
								}
								if prev.selectedID == "" || prev.selectedID == id {
									queueFallbackFocus(&prev, id, false)
								}
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || setupScopeRef.Current.Load() != scope || proveSeqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			svc := setupv1connect.NewSetupServiceClient(cli.Conn())
			r, err := svc.Prove(ctx, &setupv1.ProveRequest{Step: id})
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if proveSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Verify step", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			pseq := planSeqRef.Current.Add(1)
			pctx, pcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			planResp, perr := svc.Plan(pctx, &setupv1.PlanRequest{})
			pcancel()
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if proveSeqRef.Current.Load() != seq {
				return
			}
			focusID, focusStepID := computePostSetupFocus(id, false)
			if perr == nil && planResp != nil && planSeqRef.Current.Load() == pseq {
				liveCurID, _ := curIDRef.Current.Load().(string)
				curSelectedID, _ := selectedIDRef.Current.Load().(string)
				effSelectedID := cmp.Or(curSelectedID, id)
				nextCurID := resolveSetupCurID(planResp, effSelectedID)
				closeBlank := false
				if nextCurID == liveCurID {
					blankRequestedRef.Current.Store(false)
				} else if !isBlankStepID(nextCurID) && !blankRequestedRef.Current.Load() {
					closeBlank = true
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.proveSeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.proving = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							if prev.selectedID == "" || prev.selectedID == id {
								queueFallbackFocus(&prev, id, false)
							}
						}
						return prev
					}
					prev.proving = false
					prev.proveRes = r
					if prev.selectedID == "" {
						prev.selectedID = id
					}
					if prev.planSeq <= pseq {
						prev.planSeq = pseq
						prev.plan = planResp
						prev.err = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						if closeBlank {
							prev.blankOpen = false
							prev.blankRollbackResync = false
						}
					}
					if focusID != "" {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			} else {
				if (perr != nil || planResp == nil) && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				}
				committed = true
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope || prev.proveSeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.proving = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							if prev.selectedID == "" || prev.selectedID == id {
								queueFallbackFocus(&prev, id, false)
							}
						}
						return prev
					}
					prev.proving = false
					prev.proveRes = r
					if prev.selectedID == "" {
						prev.selectedID = id
					}
					if focusID != "" {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			}
		}()
	}

	applyPickOption := func(key string, opt *configv1.Option) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(key, "Setup"), "Not connected to server.")
			return
		}
		if key == "" || opt == nil || pickSaving || key != curSetting || pickOptKey != key {
			return
		}
		if opt.GetUnavailable() {
			p.app.Notify("warning", key, "This option is currently unavailable.")
			return
		}
		var enc string
		var err error
		if curPickSetting != nil && curPickSetting.GetKey() == key {
			enc, err = encodeEditValue(curPickSetting, opt.GetValue())
		} else {
			enc, err = icebath.EncodeValue(opt.GetValue())
		}
		if err != nil {
			p.app.Notify("error", key, err.Error())
			return
		}
		title := safePickerTitle(state.CleanText(opt.GetTitle()), oneLineSummary(rewriteSlashFindingText(opt.GetDescription(), nil)), opt.GetValue())
		sets := opt.GetSets()
		stepID := curID
		scope := setupScopeRef.Current.Load()
		seq := pickSaveSeqRef.Current.Add(1)
		updatePickState(func(prev sysSetupPickState) sysSetupPickState {
			if prev.gen != scope {
				return prev
			}
			prev.saveSeq = seq
			prev.saving = true
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			defer func() {
				if !committed && setupScopeRef.Current.Load() == scope {
					saveMatch := pickSaveSeqRef.Current.Load() == seq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if saveMatch || resync {
						updatePickState(func(prev sysSetupPickState) sysSetupPickState {
							if prev.gen != scope {
								return prev
							}
							if saveMatch && prev.saveSeq == seq {
								prev.saving = false
							}
							if resync {
								prev.rollbackResync = true
							}
							return prev
						})
					}
					if resync || (saveMatch && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)) {
						updateSetupState(func(prev sysSetupState) sysSetupState {
							if prev.gen != scope {
								return prev
							}
							if resync {
								prev.rollbackResync = true
								if prev.blankOpen {
									prev.blankRollbackResync = true
								}
							}
							if prev.selectedID == "" || prev.selectedID == stepID {
								queueFallbackFocus(&prev, stepID, false)
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || setupScopeRef.Current.Load() != scope || pickSaveSeqRef.Current.Load() != seq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			cfgSvc := configv1connect.NewConfigServiceClient(cli.Conn())
			var note string
			if len(sets) > 0 {
				vals := buildOptionSetAll(key, enc, "", sets)
				resp, serr := cfgSvc.SetAll(ctx, &configv1.SetAllRequest{Values: vals})
				if setupScopeRef.Current.Load() != scope {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedPostMutation = true
					return
				}
				if pickSaveSeqRef.Current.Load() != seq {
					return
				}
				if serr != nil {
					p.app.Notify("error", key, rewriteSlashFindingText(state.ErrorMessage(serr), nil))
					return
				}
				if resp != nil {
					note = rewriteSlashFindingText(resp.GetNote(), nil)
				}
			} else {
				resp, serr := cfgSvc.Set(ctx, &configv1.SetRequest{Key: key, Value: enc})
				if setupScopeRef.Current.Load() != scope {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedPostMutation = true
					return
				}
				if pickSaveSeqRef.Current.Load() != seq {
					return
				}
				if serr != nil {
					p.app.Notify("error", key, rewriteSlashFindingText(state.ErrorMessage(serr), nil))
					return
				}
				if resp != nil {
					note = rewriteSlashFindingText(resp.GetNote(), nil)
				}
			}
			p.app.Notify("success", title, cmp.Or(note, "Saved "+key+"."))
			setupSvc := setupv1connect.NewSetupServiceClient(cli.Conn())
			pseq := planSeqRef.Current.Add(1)
			pctx, pcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			planResp, perr := setupSvc.Plan(pctx, &setupv1.PlanRequest{})
			pcancel()
			if setupScopeRef.Current.Load() != scope {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if pickSaveSeqRef.Current.Load() != seq {
				return
			}
			liveCurID, _ := curIDRef.Current.Load().(string)
			var focusID, focusStepID string
			if liveCurID == "" || liveCurID == stepID {
				focusID, focusStepID = computePostSetupFocus(stepID, false)
			}
			if perr == nil && planResp != nil && planSeqRef.Current.Load() == pseq {
				curSelectedID, _ := selectedIDRef.Current.Load().(string)
				effSelectedID := cmp.Or(curSelectedID, stepID)
				nextCurID := resolveSetupCurID(planResp, effSelectedID)
				closeBlank := false
				if nextCurID == liveCurID {
					blankRequestedRef.Current.Store(false)
				} else if !isBlankStepID(nextCurID) && !blankRequestedRef.Current.Load() {
					closeBlank = true
				}
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							if prev.selectedID == "" || prev.selectedID == stepID {
								queueFallbackFocus(&prev, stepID, false)
							}
						}
						return prev
					}
					if prev.selectedID == "" && stepID != "" {
						prev.selectedID = stepID
					}
					if prev.planSeq <= pseq {
						prev.planSeq = pseq
						prev.plan = planResp
						prev.err = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						if closeBlank {
							prev.blankOpen = false
							prev.blankRollbackResync = false
						}
					}
					if focusID != "" && (prev.selectedID == "" || prev.selectedID == stepID) {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			} else {
				if (perr != nil || planResp == nil) && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reload(false)
				}
				updateSetupState(func(prev sysSetupState) sysSetupState {
					if prev.gen != scope {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.blankOpen {
								prev.blankRollbackResync = true
							}
							if prev.selectedID == "" || prev.selectedID == stepID {
								queueFallbackFocus(&prev, stepID, false)
							}
						}
						return prev
					}
					if prev.selectedID == "" && stepID != "" {
						prev.selectedID = stepID
					}
					if focusID != "" && (prev.selectedID == "" || prev.selectedID == stepID) {
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
					}
					return prev
				})
			}
			committed = true
			updatePickState(func(prev sysSetupPickState) sysSetupPickState {
				if prev.gen != scope || prev.saveSeq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.saving = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				prev.saving = false
				prev.rev++
				return prev
			})
		}()
	}

	py := max(1, L.PaneY)

	detailFocusTarget := func(step *setupv1.Step) string {
		if step == nil {
			if narrowSingle {
				return "setup-pane-detail"
			}
			if !offline && !busy && plan != nil && len(plan.GetWays()) > 0 {
				return "setup-way-" + plan.GetWays()[0].GetId()
			}
			if !offline && !busy && plan != nil && !hasRequiredUndone {
				return "setup-finish"
			}
			if len(steps) > 0 {
				return "setup-steps-list"
			}
			return "setup-refresh"
		}
		stepID := step.GetId()
		setting := strings.TrimSpace(step.GetSetting())
		switch {
		case blankOpen:
			if !offline && !blankLoading && blankResp != nil {
				return "setup-blank-apply"
			}
			return "setup-blank-close"
		case stepID == curID && hasInlinePicker && !pickHasErrorOnly:
			hasMatch := false
			if len(curPickOpts) > 0 {
				pq := strings.ToLower(strings.TrimSpace(pickFilter))
				hasMatch = pq == ""
				if !hasMatch {
					for _, o := range curPickOpts {
						if setupPickOptionMatches(o, pq) {
							hasMatch = true
							break
						}
					}
				}
			}
			if hasMatch {
				return "setup-pick-list-" + setting
			}
			return "setup-pick-filter"
		case stepID == "model" || strings.HasPrefix(step.GetSlash(), "/provider"):
			return "setup-open-prov"
		case setting != "" || step.GetArea() != "":
			return "setup-open-settings"
		case step.GetSlash() != "":
			cmd := strings.TrimSpace(step.GetSlash())
			if act, ok := resolveSlashNavAction(cmd); (ok && docNavActionEnabled(act, p) && !(act.kind == "system" && act.target == "setup")) || !offline {
				return "setup-run-slash"
			}
			if narrowSingle {
				return "setup-pane-detail"
			}
			if len(steps) > 0 {
				return "setup-steps-list"
			}
			return "setup-refresh"
		case !offline && isBlankStepID(stepID) && !blankOpen:
			return "setup-blank-preview"
		case !offline && step.GetState() == setupv1.StepState_STEP_STATE_SKIPPED && (!busy || setupAction == "unskip"):
			return "setup-unskip"
		case !offline && step.GetState() != setupv1.StepState_STEP_STATE_DONE && step.GetState() != setupv1.StepState_STEP_STATE_GONE && !step.GetFound().GetDone() && !step.GetProved() && (!busy || setupAction == "reviewed"):
			return "setup-reviewed"
		default:
			if !offline && !busy && plan != nil && !hasRequiredUndone {
				return "setup-finish"
			}
			if !offline && !busy && plan != nil && len(plan.GetWays()) > 0 {
				return "setup-way-" + plan.GetWays()[0].GetId()
			}
			if narrowSingle {
				return "setup-pane-detail"
			}
			if len(steps) > 0 {
				return "setup-steps-list"
			}
			return "setup-refresh"
		}
	}

	setupInitialPending := !planLoaded && plan == nil && loadErr == "" && !offline
	setupPending := loading || setupInitialPending
	setupPrimaryTarget := func() string {
		if narrowSingle && narrowPane == "detail" {
			return detailFocusTarget(cur)
		}
		if len(steps) > 0 {
			return "setup-steps-list"
		}
		return "setup-refresh"
	}

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if narrowSingle && narrowPane == "detail" {
				prom.cancel()
				setPendingFocus(setupDetailFocusSentinel, curID)
				return nil
			}
			if setupInitialPending {
				prom.pending = true
				prom.autoFallbackID = "setup-refresh"
				appHandle.SetFocus("setup-refresh")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(setupPrimaryTarget())
			return nil
		}
		if prom.pending && !setupInitialPending {
			prom.cancel()
			if narrowSingle && narrowPane == "detail" {
				setPendingFocus(setupDetailFocusSentinel, curID)
				return nil
			}
			appHandle.SetFocus(setupPrimaryTarget())
		}
		return nil
	}, p.focusSeq, setupInitialPending, planLoaded, len(steps), narrowSingle, narrowPane, uiModalOpen)

	// Clear picker focus state and queue active-pane focus when narrowSingle restructures Setup.
	m.UseLayoutEffect(c, func() m.Cleanup {
		prevNarrow := prevNarrowSingleRef.Current
		if prevNarrow == narrowSingle {
			return nil
		}
		prevNarrowSingleRef.Current = narrowSingle
		wasDetail := detailFocusedRef.Current.Load() || pickFilterFocusedRef.Current || pickListFocusedRef.Current
		if prevNarrow && narrowPane == "detail" {
			wasDetail = paneFocusedRef.Current.Load() || wasDetail
		}
		wasSteps := stepsPaneFocusedRef.Current.Load() || stepsListFocusedRef.Current
		detailFocusedRef.Current.Store(false)
		stepsPaneFocusedRef.Current.Store(false)
		pickFilterFocusedRef.Current = false
		setPickFilterFocused(false)
		pickListFocusedRef.Current = false
		setPickListFocused(false)
		stepsListFocusedRef.Current = false
		nextPane := narrowPane
		if narrowSingle && wasDetail && narrowPane != "detail" {
			nextPane = "detail"
		} else if narrowSingle && !wasDetail && wasSteps && narrowPane == "detail" {
			nextPane = "steps"
		}
		if !wasDetail && !wasSteps {
			if nextPane != narrowPane {
				updateSetupState(func(prev sysSetupState) sysSetupState {
					prev.narrowPane = nextPane
					return prev
				})
			}
			return nil
		}
		targetDetail := (narrowSingle && (wasDetail || (!wasSteps && narrowPane == "detail"))) || (!narrowSingle && wasDetail)
		var focusID, focusStepID string
		if targetDetail {
			focusID, focusStepID = setupDetailFocusSentinel, curID
		} else if narrowSingle || len(steps) > 0 {
			focusID = "setup-steps-list"
		} else {
			focusID, focusStepID = setupDetailFocusSentinel, curID
		}
		updateSetupState(func(prev sysSetupState) sysSetupState {
			prev.narrowPane = nextPane
			prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, true)
			return prev
		})
		return nil
	}, narrowSingle)

	// Resolve deferred focus targets after narrow Setup pane, step, or blank preview transitions settle.
	setupModalOpen := uiModalOpen || anyUIModalOpen()
	setupModalClosing, setupPostModalTick := useSysModalCloseDelay(c, setupModalOpen)
	setupOfflineTarget := "setup-refresh"
	if narrowSingle && narrowPane == "detail" {
		setupOfflineTarget = "setup-pane-detail"
	}
	useSysOfflineRefreshFocus(c, offline, setupModalOpen || setupModalClosing, paneFocusedRef, nil, func() { setPendingFocus("", "") }, setupOfflineTarget)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || setupModalOpen || setupModalClosing {
			return nil
		}
		target := pendingFocus.id
		if target == "" || appHandle.SetFocus == nil {
			return nil
		}
		if !offline && (setupRollbackResync || blankRollbackResync || pickRollbackResync) {
			return nil
		}
		if narrowSingle {
			if target == "setup-steps-list" && narrowPane == "detail" {
				clearPendingFocusSeq(pendingFocus.seq)
				return nil
			}
			if target == "setup-refresh" && narrowPane == "detail" {
				target = detailFocusTarget(cur)
			} else if target != "setup-steps-list" && target != "setup-refresh" && narrowPane != "detail" {
				clearPendingFocusSeq(pendingFocus.seq)
				return nil
			}
		}
		if target == setupDetailFocusSentinel {
			if setupAction != "" || blankApplying || proving || pickSaving || (!offline && loading) {
				return nil
			}
			if wantStep := pendingFocus.stepID; wantStep != "" && curID != wantStep {
				if setupStepsHasID(steps, wantStep) && selectedID == wantStep {
					return nil
				}
			}
			if (isBlankStepID(curID) || blankOpen) && (blankLoading || blankLoadingRef.Current.Load()) {
				return nil
			}
			if curSetting != "" && p.app.Client() != nil && (pickLoading || pickOptKey != curSetting) {
				return nil
			}
			target = detailFocusTarget(cur)
		}
		if strings.HasPrefix(target, "setup-way-") {
			if setupAction != "" || (!offline && loading) {
				return nil
			}
			wayID := strings.TrimPrefix(target, "setup-way-")
			hasWay := false
			if !offline && plan != nil {
				for _, w := range plan.GetWays() {
					if w.GetId() == wayID {
						hasWay = true
						break
					}
				}
			}
			if !hasWay {
				target = detailFocusTarget(cur)
			}
		}
		if target == "setup-steps-list" {
			if setupAction != "" || (!offline && loading) {
				return nil
			}
			if len(steps) == 0 {
				if !offline && !planLoaded {
					return nil
				}
				if narrowSingle {
					target = "setup-pane-steps"
				} else {
					target = "setup-refresh"
				}
			}
		}
		clearPendingFocusSeq(pendingFocus.seq)
		if pendingFocus.force && appHandle.Blur != nil {
			appHandle.Blur()
		}
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, loading, planLoaded, setupRollbackResync, blankRollbackResync, pickRollbackResync, narrowSingle, narrowPane, selectedID, curID, blankOpen, blankLoading, blankApplying, blankResp != nil, hasInlinePicker, pickLoading, pickOptKey, curPickErr, len(curPickOpts), len(steps), plan, setupAction, proving, pickSaving, uiModalOpen, scopePendingReset, setupModalClosing, setupPostModalTick)

	var leftBody m.Node
	switch {
	case setupPending && len(steps) == 0:
		leftBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, py)},
			m.Spinner(m.SpinnerProps{Label: "Loading steps…"}),
		)
	case len(steps) == 0:
		emptyMsg := "No setup steps available."
		if offline {
			emptyMsg = "Not connected to server."
		} else if loadErr != "" {
			emptyMsg = "Could not load setup steps."
		}
		leftBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, py)},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	default:
		stepsVisH := max(1, winH-16)
		rowRightPad := max(0, L.PaneX-1)
		if len(steps) > stepsVisH {
			rowRightPad = L.ScrollGap
		}
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(py, 0, py, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				stepsListFocusedRef.Current = true
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if !anyUIModalOpen() {
					stepsListFocusedRef.Current = false
				}
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !stepsListFocusedRef.Current || ev.Mod != m.ModNone || (ev.Key != m.KeyEnter && ev.Key != m.KeyRight) {
					return
				}
				if appHandle.SetFocus == nil || cur == nil {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				targetID := cur.GetId()
				if narrowSingle && narrowPane != "detail" {
					updateSetupState(func(prev sysSetupState) sysSetupState {
						prev.selectedID = targetID
						prev.narrowPane = "detail"
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, setupDetailFocusSentinel, targetID, false)
						return prev
					})
					return
				}
				if curSetting != "" && p.app.Client() != nil && (pickLoading || pickOptKey != curSetting) {
					updateSetupState(func(prev sysSetupState) sysSetupState {
						prev.selectedID = targetID
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, setupDetailFocusSentinel, targetID, false)
						return prev
					})
					return
				}
				updateSetupState(func(prev sysSetupState) sysSetupState {
					prev.selectedID = targetID
					return prev
				})
				appHandle.SetFocus(detailFocusTarget(cur))
			},
		}, m.VirtualList(m.VirtualListProps[*setupv1.Step]{
			ID:         "setup-steps-list",
			Items:      steps,
			Selected:   &selIdx,
			ItemHeight: 1,
			ItemKey:    func(s *setupv1.Step) string { return s.GetId() },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect: func(_ int, s *setupv1.Step) {
				blankRequestedRef.Current.Store(false)
				sid := s.GetId()
				clearDetail := sid != curID
				updateSetupState(func(prev sysSetupState) sysSetupState {
					prev.selectedID = sid
					if clearDetail && (prev.pendingFocus.id == setupDetailFocusSentinel || strings.HasPrefix(prev.pendingFocus.id, "setup-way-")) {
						prev.pendingFocus = setupPendingFocus{seq: prev.pendingFocus.seq}
					}
					return prev
				})
			},
			OnActivate: func(_ int, s *setupv1.Step) {
				blankRequestedRef.Current.Store(false)
				sid := s.GetId()
				updateSetupState(func(prev sysSetupState) sysSetupState {
					prev.selectedID = sid
					if narrowSingle {
						prev.narrowPane = "detail"
						prev.pendingFocus = applyPendingFocus(prev.pendingFocus, setupDetailFocusSentinel, sid, false)
					}
					return prev
				})
			},
			RenderItem: func(s *setupv1.Step, _ int, selected, focused bool) m.Node {
				mark := "◦"
				markCol := th.FGSecondary
				titleCol := th.FG
				neutralMark := true
				switch {
				case s.GetProved() || s.GetFound().GetDone() || s.GetState() == setupv1.StepState_STEP_STATE_DONE:
					mark, markCol, neutralMark = "✓", th.Success, false
				case s.GetState() == setupv1.StepState_STEP_STATE_GONE:
					mark, markCol, titleCol = "✓", th.FGSecondary, th.FGSecondary
				case s.GetState() == setupv1.StepState_STEP_STATE_SKIPPED:
					mark, markCol, titleCol = "-", th.FGSecondary, th.FGSecondary
				case s.GetNeeded():
					mark, markCol, neutralMark = "●", th.Warning, false
				}
				if selected {
					if neutralMark {
						markCol = th.FG
						if focused {
							markCol = th.FGHighlightStrong
						}
					} else {
						markCol = selectedAccentFG(th, markCol, true)
					}
				}
				markStyle := m.NewStyle().W(2).Fixed().FGColor(markCol).NoWrapText()
				titleStyle := m.NewStyle().Grow(1).MinW(0).FGColor(titleCol).Truncate()
				if selected {
					if focused {
						titleStyle = titleStyle.FGColor(th.FGHighlightStrong).Bold()
					} else {
						titleStyle = titleStyle.FGColor(th.FG)
					}
				}
				rowParts := []m.Node{
					m.Text(mark, markStyle),
					m.Text(state.CleanText(s.GetTitle()), titleStyle),
				}
				if narrowSingle {
					chevCol := th.FGSecondary
					if selected && focused {
						chevCol = th.FGHighlight
					} else if selected {
						chevCol = th.FGSecondaryHover
					}
					rowParts = append(rowParts, m.Text("›", m.NewStyle().Fixed().NoWrapText().FGColor(chevCol).PadTRBL(0, 0, 0, 1)))
				}
				content := m.HStack(rowParts...).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter))
				return listRowFocus(L, th, selected, focused, rowRightPad, content)
			},
		}))
	}

	footerText := "Waiting for setup plan"
	if offline && len(steps) == 0 {
		footerText = "Not connected to server."
	} else if len(steps) > 0 {
		footerText = fmt.Sprintf("%d/%d done", doneCount, len(steps))
		if reqUndone > 0 {
			footerText += fmt.Sprintf(" · %d required", reqUndone)
		} else {
			footerText += " · ready"
		}
	}

	started := plan != nil && (plan.GetResumed() || plan.GetProgress().GetStarted() != nil)
	startLabel := "Start Setup"
	if !narrowSingle && L.ListColW <= 28 {
		startLabel = "Start"
	}
	startVariant, startRole := m.ButtonSolid, m.RolePrimary
	if started {
		startLabel = "Restart"
		startVariant, startRole = m.ButtonFlat, m.RoleDefault
	}

	setupControlsDisabled := busy || offline
	footerActions := wrapActionRow(L,
		uiBtnLoading("setup-start", startLabel, startVariant, startRole, setupControlsDisabled, setupAction == "start", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			paneFocusedRef.Current.Store(true)
			stepsPaneFocusedRef.Current.Store(true)
			detailFocusedRef.Current.Store(false)
			startSetup("start", started, "")
		}),
		uiBtnLoading("setup-skip-all", "Skip All", m.ButtonText, m.RoleDefault, setupControlsDisabled, setupAction == "skip-all", func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			paneFocusedRef.Current.Store(true)
			stepsPaneFocusedRef.Current.Store(true)
			detailFocusedRef.Current.Store(false)
			skipAll()
		}),
	)

	leftFooter := m.VStack(
		m.Text(footerText, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		footerActions,
	).Gap(1).Style(m.NewStyle().WPct(100).Fixed().PadTRBL(py, L.PaneX, py, L.PaneX))

	leftCol := m.Box(m.Props{
		Style: L.listColStyle(th),
		OnFocusCapture: func(ev *m.FocusEvent) {
			if ev != nil && ev.RelatedTarget == nil && (pendingFocusIDRef.Current == setupDetailFocusSentinel || strings.HasPrefix(pendingFocusIDRef.Current, "setup-way-")) {
				return
			}
			stepsPaneFocusedRef.Current.Store(true)
			detailFocusedRef.Current.Store(false)
			if ev != nil && ev.RelatedTarget != nil && (ev.Target == nil || ev.Target.ID() != "setup-steps-list") {
				clearPendingDetailFocus()
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				stepsPaneFocusedRef.Current.Store(false)
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, "Setup Steps"), refreshBtn("setup-refresh", "Refresh", func() { reload(true) })),
		leftBody,
		m.Divider(),
		leftFooter,
	)

	rightHeaderTitle := "Setup"
	var rightHeaderTag m.Node
	if cur != nil {
		rightHeaderTitle = state.CleanText(cur.GetTitle())
		stLabel, stCol := "Optional", th.FGSecondary
		switch {
		case cur.GetProved():
			stLabel, stCol = "Verified", th.Success
		case cur.GetFound().GetDone() || cur.GetState() == setupv1.StepState_STEP_STATE_DONE:
			stLabel, stCol = "Configured", th.Success
		case cur.GetState() == setupv1.StepState_STEP_STATE_GONE:
			stLabel, stCol = "Reviewed", th.FGSecondary
		case cur.GetState() == setupv1.StepState_STEP_STATE_SKIPPED:
			stLabel, stCol = "Skipped", th.FGSecondary
		case cur.GetNeeded():
			stLabel, stCol = "Required", th.Warning
		}
		rightHeaderTag = statusTag(th, stLabel, stCol)
	}
	if offline {
		rightHeaderTag = statusTag(th, "Disconnected", th.FGSecondary)
	}

	finishDisabled := setupControlsDisabled || plan == nil || hasRequiredUndone
	finishVariant, finishRole := m.ButtonSolid, m.RoleSuccess
	if finishDisabled {
		finishVariant, finishRole = m.ButtonFlat, m.RoleDefault
	}
	stepPos := ""
	if len(steps) > 0 {
		if narrowSingle && cur != nil {
			stepPos = fmt.Sprintf("%s · Step %d of %d", rightHeaderTitle, selIdx+1, len(steps))
		} else {
			stepPos = fmt.Sprintf("Step %d of %d", selIdx+1, len(steps))
		}
	}

	rightPaneW := max(20, effW-L.ListColW)
	if narrowSingle {
		rightPaneW = effW
	}
	rightContentW := sysEditorialContentW(L, rightPaneW)

	var topRightControls []m.Node
	var topRightWidths []int
	finishW := m.StringWidth("Finish") + 4
	if setupAction == "finish" {
		finishW += 2
	}
	if plan != nil && len(plan.GetWays()) > 0 {
		activeWay := plan.GetWay()
		for _, w := range plan.GetWays() {
			wayID := w.GetId()
			wayTitle := cmp.Or(state.CleanText(w.GetTitle()), humanLabel(wayID))
			isWay := wayID == activeWay
			topRightWidths = append(topRightWidths, m.StringWidth(wayTitle)+2)
			topRightControls = append(topRightControls, keyedNode("way-"+wayID, segmentedChipLoading("setup-way-"+wayID, wayTitle, m.Color{}, isWay, setupControlsDisabled, setupAction == "way:"+wayID, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				if p.app.Client() == nil {
					p.app.Notify("error", "Setup", "Not connected to server.")
					return
				}
				if busy {
					return
				}
				if started && isWay && !strings.EqualFold(wayID, "blank") {
					return
				}
				paneFocusedRef.Current.Store(true)
				detailFocusedRef.Current.Store(true)
				setPendingFocus("setup-way-"+wayID, "")
				if started {
					markStep("way:"+wayID, wayID, setupv1.MarkAction_MARK_ACTION_WAY, "Switched setup mode to "+wayTitle+".")
				} else {
					startSetup("way:"+wayID, false, wayID)
				}
			})))
		}
		withPipeWidths := make([]int, 0, len(topRightWidths)+2)
		withPipeWidths = append(withPipeWidths, topRightWidths...)
		withPipeWidths = append(withPipeWidths, 1, finishW)
		if rightContentW >= 78 || settingsWrapRowLines(withPipeWidths, L.GapInline, rightContentW) <= 1 {
			topRightWidths = append(topRightWidths, 1)
			topRightControls = append(topRightControls, m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()).Key("sep"))
		}
	}
	topRightWidths = append(topRightWidths, finishW)
	topRightControls = append(topRightControls, keyedNode("finish", uiBtnLoading("setup-finish", "Finish", finishVariant, finishRole, finishDisabled, setupAction == "finish", func() {
		if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return
		}
		paneFocusedRef.Current.Store(true)
		detailFocusedRef.Current.Store(true)
		markStep("finish", "", setupv1.MarkAction_MARK_ACTION_FINISH, "Setup finished.")
	})))

	var headerBlock []m.Node
	headerBlockH := 0
	if rightContentW < 78 {
		if narrowSingle && cur != nil && len(steps) > 0 {
			headerBlock = append(headerBlock, m.RichText(m.Props{
				Key:   "step-pos",
				Style: m.NewStyle().WPct(100).Truncate().PadTRBL(0, 0, 1, 0),
			},
				m.S(rightHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold()),
				m.S(fmt.Sprintf(" · Step %d of %d", selIdx+1, len(steps)), m.NewStyle().FGColor(th.FGSecondary)),
			))
			headerBlockH += 2
		} else if stepPos != "" {
			headerBlock = append(headerBlock, m.Text(stepPos, m.NewStyle().FGColor(th.FGSecondary).Truncate().PadTRBL(0, 0, 1, 0)).Key("step-pos"))
			headerBlockH += 2
		}
		headerBlock = append(headerBlock, keyedNode("controls", wrapActionRow(L, topRightControls...)))
		topLines := settingsWrapRowLines(topRightWidths, L.GapInline, rightContentW)
		headerBlockH += topLines + max(0, topLines-1)*L.GapWrapY
	} else {
		var stepNode m.Node
		if narrowSingle && cur != nil && len(steps) > 0 {
			stepNode = m.RichText(m.Props{
				Key:   "step-pos",
				Style: m.NewStyle().Grow(1).MinW(0).Truncate(),
			},
				m.S(rightHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold()),
				m.S(fmt.Sprintf(" · Step %d of %d", selIdx+1, len(steps)), m.NewStyle().FGColor(th.FGSecondary)),
			)
		} else {
			stepNode = m.Text(stepPos, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()).Key("step-pos")
		}
		headerBlock = append(headerBlock, m.HStack(
			stepNode,
			m.HStack(topRightControls...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()).Key("controls"),
		).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter)).Key("top-row"))
		headerBlockH++
	}

	if offline {
		offText := "Not connected to server."
		headerBlock = append(headerBlock, m.Text(offText, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("offline"))
		headerBlockH += settingsWrappedLines(offText, rightContentW)
	} else if loadErr != "" {
		errText := "Failed to load setup plan: " + loadErr
		headerBlock = append(headerBlock, m.Text(errText, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("load-err"))
		headerBlockH += settingsWrappedLines(errText, rightContentW)
	}
	if setupPending && plan == nil {
		headerBlock = append(headerBlock, m.Spinner(m.SpinnerProps{Label: "Loading setup plan…"}).Key("loading"))
		headerBlockH++
	}
	if plan != nil && plan.GetSaid() != "" {
		planSaid := cleanSetupCopy(plan.GetSaid())
		headerBlock = append(headerBlock, m.Text(planSaid, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("plan-said"))
		headerBlockH += settingsWrappedLines(planSaid, rightContentW)
	}

	detail := []m.Node{
		m.VStack(headerBlock...).Gap(0).Style(m.NewStyle().WPct(100)).Key("setup-hdr"),
	}
	estDetailH := 2*py + headerBlockH
	if cur != nil {
		about := cleanSetupCopy(cur.GetAbout())
		aboutLines := settingsWrappedLines(about, rightContentW)
		if !shortH {
			detail = append(detail, m.Divider().Key("setup-div-top"))
			estDetailH++
		}
		if about != "" {
			detail = append(detail, m.Text(about, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)).Key("setup-about"))
			estDetailH += aboutLines
		}
	}

	availH := max(1, winH-6)

	var blankCard m.Node
	blankH := 0
	if blankOpen {
		var blankItems []m.Node
		blankApplyBtn := keyedNode("apply", uiBtnLoading("setup-blank-apply", "Apply Blank Slate", m.ButtonSolid, m.RoleWarning, offline || blankLoading || blankApplying || blankResp == nil, blankApplying, applyBlankSlate))
		blankHideBtn := keyedNode("hide", uiBtn("setup-blank-close", "Hide", m.ButtonFlat, m.RoleDefault, false, func() {
			newBlankSeq := blankSeqRef.Current.Add(1)
			blankLoadingRef.Current.Store(false)
			blankRequestedRef.Current.Store(false)
			focusID, focusStepID := setupDetailFocusSentinel, curID
			if isBlankStepID(curID) {
				focusID, focusStepID = "setup-blank-preview", ""
			}
			updateSetupState(func(prev sysSetupState) sysSetupState {
				prev.blankSeq = newBlankSeq
				prev.blankLoading = false
				prev.blankOpen = false
				prev.blankRollbackResync = false
				prev.pendingFocus = applyPendingFocus(prev.pendingFocus, focusID, focusStepID, false)
				return prev
			})
		}))
		blankHeaderStacked := rightContentW < 60
		if blankHeaderStacked {
			blankItems = append(blankItems,
				m.Text("Blank Slate Preview", m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()).Key("hdr-title"),
				keyedNode("hdr-acts", wrapActionRow(L, blankApplyBtn, blankHideBtn)),
			)
		} else {
			blankItems = append(blankItems, m.HStack(
				m.Text("Blank Slate Preview", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()).Key("hdr-title"),
				blankApplyBtn,
				blankHideBtn,
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("hdr"))
		}
		blankCardW := max(16, rightContentW-2*L.CardX-2)
		blankBodyH := 0
		if blankErr != "" {
			errMsg := "Preview failed: " + blankErr
			blankItems = append(blankItems, m.Text(errMsg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("err"))
			blankBodyH += settingsWrappedLines(errMsg, blankCardW)
		} else if blankLoading && blankResp == nil {
			blankItems = append(blankItems, m.Spinner(m.SpinnerProps{Label: "Loading blank slate preview…"}).Key("loading"))
			blankBodyH++
		} else if blankResp != nil {
			if said := cleanSetupCopy(blankResp.GetSaid()); said != "" {
				blankItems = append(blankItems, m.Text(said, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("said"))
				blankBodyH += settingsWrappedLines(said, blankCardW)
			}
			if len(blankResp.GetBlanks()) == 0 {
				blankItems = append(blankItems, m.Text("No optional features to disable.", m.NewStyle().FGColor(th.FGSecondary)).Key("empty"))
				blankBodyH++
			} else {
				var rows []m.Node
				for i, b := range blankResp.GetBlanks() {
					tagLbl, tagCol := "Will disable", th.Warning
					if b.GetAlready() {
						tagLbl, tagCol = "Already off", th.FGSecondary
					}
					rows = append(rows, m.HStack(
						m.Text(cmp.Or(state.CleanText(b.GetTitle()), b.GetKey()), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
						statusTag(th, tagLbl, tagCol),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("bl-%d", i)))
				}
				blankItems = append(blankItems, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("list"))
				blankBodyH += len(rows)
			}
		}
		blankHeaderH := 1
		if blankHeaderStacked {
			blankActLines := settingsWrapRowLines([]int{m.StringWidth("Apply Blank Slate") + 4, m.StringWidth("Hide") + 4}, L.GapInline, blankCardW)
			blankHeaderH = 1 + blankActLines + max(0, blankActLines-1)*L.GapWrapY
		}
		blankH = 2 + blankHeaderH + blankBodyH
		blankCard = cardBox(L, th, true, blankItems...)
	}

	if cur != nil {
		stepID := cur.GetId()

		if f := cur.GetFound(); f != nil && (f.GetSaid() != "" || len(f.GetOffers()) > 0) {
			insStatusLabel := ""
			var insStatusCol m.Color
			if f.GetDone() {
				insStatusLabel = "Ready"
				insStatusCol = th.Success
			} else if f.GetLacks() || cur.GetNeeded() {
				insStatusLabel = "Needs setup"
				insStatusCol = th.Warning
			}
			bodyText, detectedText := splitDetectedLine(cleanSetupCopy(f.GetSaid()), f.GetOffers())
			rest := strings.TrimPrefix(detectedText, "Detected: ")

			if hasInlinePicker && rest != "" {
				var spans []m.Span
				fullText := ""
				if insStatusLabel != "" {
					spans = append(spans,
						m.S(insStatusLabel, m.NewStyle().FGColor(insStatusCol).Bold()),
						m.S(" · ", m.NewStyle().FGColor(th.FGSecondary)),
					)
					fullText = insStatusLabel + " · "
				}
				spans = append(spans,
					m.S("Detected: ", m.NewStyle().FGColor(th.FGSecondary)),
					m.S(rest, m.NewStyle().FGColor(th.FG)),
				)
				fullText += "Detected: " + rest
				estDetailH += settingsWrappedLines(fullText, rightContentW)
				detail = append(detail, m.RichText(m.Props{
					Key:   "setup-found",
					Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord),
				}, spans...))
			} else {
				var summaryLines []m.Node
				estInspectH := 0
				if insStatusLabel != "" || bodyText != "" {
					var spans []m.Span
					fullText := ""
					if insStatusLabel != "" {
						spans = append(spans, m.S(insStatusLabel, m.NewStyle().FGColor(insStatusCol).Bold()))
						fullText = insStatusLabel
					}
					if bodyText != "" {
						if len(spans) > 0 {
							spans = append(spans, m.S(" · ", m.NewStyle().FGColor(th.FGSecondary)))
							fullText += " · "
						}
						spans = append(spans, m.S(bodyText, m.NewStyle().FGColor(th.FG)))
						fullText += bodyText
					}
					estInspectH += settingsWrappedLines(fullText, rightContentW)
					summaryLines = append(summaryLines, m.RichText(m.Props{
						Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord),
					}, spans...))
				}
				if rest != "" {
					summaryLines = append(summaryLines, m.RichText(m.Props{
						Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord),
					},
						m.S("Detected: ", m.NewStyle().FGColor(th.FGSecondary)),
						m.S(rest, m.NewStyle().FGColor(th.FG)),
					))
					estInspectH += settingsWrappedLines("Detected: "+rest, rightContentW)
				}
				if len(summaryLines) > 0 {
					if len(summaryLines) > 1 {
						estInspectH += len(summaryLines) - 1
					}
					estDetailH += estInspectH
					detail = append(detail, m.VStack(summaryLines...).Gap(1).Style(m.NewStyle().WPct(100)).Key("setup-found"))
				}
			}
		}

		var actBtns []m.Node
		var actBtnWidths []int
		addActBtn := func(key, lbl string, textVariant, loadingSpin bool, btn m.Node) {
			padW := 4
			if textVariant {
				padW = 0
			}
			w := m.StringWidth(lbl) + padW
			if loadingSpin {
				w += 2
			}
			actBtns = append(actBtns, keyedNode(key, btn))
			actBtnWidths = append(actBtnWidths, w)
		}
		if stepID == "model" || strings.HasPrefix(cur.GetSlash(), "/provider") {
			addActBtn("setup-open-prov", "Open Providers", false, false, uiBtn("setup-open-prov", "Open Providers", m.ButtonSolid, m.RolePrimary, false, func() {
				if p.openWorkspace != nil {
					p.openWorkspace("providers")
				}
			}))
		} else if curSetting != "" || cur.GetArea() != "" {
			sec, key := cur.GetArea(), curSetting
			v, r := m.ButtonSolid, m.RolePrimary
			lbl := "Configure in Settings"
			isText := false
			if hasInlinePicker && len(curPickOpts) > 0 {
				v, r = m.ButtonText, m.RoleDefault
				lbl = "Open in Settings"
				isText = true
			}
			addActBtn("setup-open-settings", lbl, isText, false, uiBtn("setup-open-settings", lbl, v, r, false, func() {
				if p.openSettings != nil {
					p.openSettings(sec, key)
				}
			}))
		} else if cur.GetSlash() != "" {
			cmd := strings.TrimSpace(cur.GetSlash())
			if act, ok := resolveSlashNavAction(cmd); ok && docNavActionEnabled(act, p) && !(act.kind == "system" && act.target == "setup") {
				targetAct := act
				addActBtn("setup-run-slash", targetAct.label, false, false, uiBtn("setup-run-slash", targetAct.label, m.ButtonSolid, m.RolePrimary, false, func() {
					runDocNavAction(targetAct, p)
				}))
			} else {
				lbl := "Continue in Chat"
				if fields := strings.Fields(cmd); len(fields) > 0 {
					cmdName := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
					if dest, ok := slashNavTable[cmdName]; ok && dest.viewName != "" {
						lbl = "Start " + dest.viewName + " in Chat"
					}
				}
				addActBtn("setup-run-slash", lbl, false, false, uiBtn("setup-run-slash", lbl, m.ButtonSolid, m.RolePrimary, offline, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					if p.app.Client() == nil {
						p.app.Notify("error", "Setup", "Not connected to server.")
						return
					}
					p.app.Send(cmd)
					if p.openChat != nil {
						p.openChat()
					}
				}))
			}
		}
		if isBlankStepID(stepID) && !blankOpen {
			addActBtn("setup-blank-preview", "Preview Blank Slate", false, blankLoading, uiBtnLoading("setup-blank-preview", "Preview Blank Slate", m.ButtonFlat, m.RolePrimary, offline || blankLoading, blankLoading, func() {
				paneFocusedRef.Current.Store(true)
				detailFocusedRef.Current.Store(true)
				setPendingFocus(setupDetailFocusSentinel, stepID)
				loadBlankPreview(true)
			}))
		}
		if cur.GetProves() {
			addActBtn("setup-verify", "Verify", true, proving, uiBtnLoading("setup-verify", "Verify", m.ButtonText, m.RoleDefault, offline || proving, proving, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				paneFocusedRef.Current.Store(true)
				detailFocusedRef.Current.Store(true)
				proveStep(stepID)
			}))
		}
		stepAlreadyDone := cur.GetProved() || cur.GetFound().GetDone() || cur.GetState() == setupv1.StepState_STEP_STATE_DONE || cur.GetState() == setupv1.StepState_STEP_STATE_GONE
		if !stepAlreadyDone {
			addActBtn("setup-reviewed", "Mark Reviewed", true, setupAction == "reviewed", uiBtnLoading("setup-reviewed", "Mark Reviewed", m.ButtonText, m.RoleDefault, setupControlsDisabled, setupAction == "reviewed", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				paneFocusedRef.Current.Store(true)
				detailFocusedRef.Current.Store(true)
				markStep("reviewed", stepID, setupv1.MarkAction_MARK_ACTION_GONE, "Step marked reviewed.")
			}))
		}
		if cur.GetState() == setupv1.StepState_STEP_STATE_SKIPPED {
			addActBtn("setup-unskip", "Unskip", true, setupAction == "unskip", uiBtnLoading("setup-unskip", "Unskip", m.ButtonText, m.RoleDefault, setupControlsDisabled, setupAction == "unskip", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				paneFocusedRef.Current.Store(true)
				detailFocusedRef.Current.Store(true)
				markStep("unskip", stepID, setupv1.MarkAction_MARK_ACTION_UNSKIP, "")
			}))
		} else if !stepAlreadyDone {
			addActBtn("setup-skip-step", "Skip Step", true, setupAction == "skip-step", uiBtnLoading("setup-skip-step", "Skip Step", m.ButtonText, m.RoleDefault, setupControlsDisabled, setupAction == "skip-step", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				paneFocusedRef.Current.Store(true)
				detailFocusedRef.Current.Store(true)
				markStep("skip-step", stepID, setupv1.MarkAction_MARK_ACTION_SKIP, "")
			}))
		}
		actGapX := max(L.GapInline, L.GapTextBtn)
		actBtnLines := settingsWrapRowLines(actBtnWidths, actGapX, rightContentW)

		var proveCard m.Node
		proveH := 0
		if proveRes != nil {
			proveText := cleanSetupCopy(proveRes.GetSaid())
			proveCardW := max(16, rightContentW-2*L.CardX-2)
			provePadY := 0
			if !shortH {
				provePadY = 2 * L.CardY
			}
			proveH = 2 + provePadY + 1 + max(1, settingsWrappedLines(proveText, proveCardW))
			col := th.Error
			title := "Check failed"
			if proveRes.GetWorked() {
				col = th.Success
				title = "Check passed"
			}
			proveCard = cardBox(L, th, shortH, m.VStack(
				m.Text(title, m.NewStyle().FGColor(col).Bold()),
				m.Text(proveText, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100)))
		}

		if hasInlinePicker {
			pq := strings.ToLower(strings.TrimSpace(pickFilter))
			filteredOpts := make([]*configv1.Option, 0, len(curPickOpts))
			for _, o := range curPickOpts {
				if !setupPickOptionMatches(o, pq) {
					continue
				}
				filteredOpts = append(filteredOpts, o)
			}
			effPickIdx := pickIdx
			if len(filteredOpts) == 0 {
				effPickIdx = 0
			} else if effPickIdx >= len(filteredOpts) {
				effPickIdx = len(filteredOpts) - 1
			} else if effPickIdx < 0 {
				effPickIdx = 0
			}

			var selectedOpt *configv1.Option
			if len(filteredOpts) > 0 {
				selectedOpt = filteredOpts[effPickIdx]
			}

			pickTopStacked := rightContentW < 60
			pickHeaderH := 1
			if !pickHasErrorOnly && pickTopStacked {
				pickHeaderH++
			}
			if curPickNote != "" {
				pickHeaderH++
			}
			pickListPadTop := 1
			showActDivider := len(actBtns) > 0 && winH > 26
			totalDetailElems := len(detail) + 2
			if len(actBtns) > 0 {
				totalDetailElems++
				if showActDivider {
					totalDetailElems++
				}
			}
			if proveCard != nil {
				totalDetailElems++
			}
			if blankCard != nil {
				totalDetailElems++
			}
			actDivH := 0
			if showActDivider {
				actDivH = 1
			}
			nonPickerDetailH := estDetailH + 1 + pickHeaderH + pickListPadTop + actDivH + actBtnLines + max(0, actBtnLines-1)*L.GapWrapY + proveH + blankH + max(0, totalDetailElems-1)*L.GapBlock
			if availH-nonPickerDetailH < 3 && pickListPadTop > 0 {
				pickListPadTop = 0
				nonPickerDetailH--
			}
			pickMaxH := max(3, min(setupPickerTallMaxH, availH-nonPickerDetailH))
			pickListH := min(pickMaxH, len(filteredOpts))

			pickerTitle := fmt.Sprintf("Select %s", curSetting)
			if len(curPickOpts) > 0 {
				if pq != "" {
					pickerTitle = fmt.Sprintf("Options (%d of %d)", len(filteredOpts), len(curPickOpts))
				} else {
					pickerTitle = fmt.Sprintf("Options (%d)", len(curPickOpts))
				}
			}

			pickFilterBoxStyle := m.NewStyle().Grow(1).MinW(16)
			if pickTopStacked {
				pickFilterBoxStyle = m.NewStyle().WPct(100)
			}
			pickFilterNode := m.Box(m.Props{
				Key:   "setup-pick-filter-wrap",
				Style: pickFilterBoxStyle,
				OnFocusCapture: func(*m.FocusEvent) {
					pickFilterFocusedRef.Current = true
					setPickFilterFocused(true)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					pickFilterFocusedRef.Current = false
					setPickFilterFocused(false)
				},
			}, m.Input(m.InputProps{
				ID:          "setup-pick-filter",
				Value:       &pickFilter,
				Placeholder: "Filter choices…",
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					focusPromRef.Current.cancel()
					pickFilterRef.Current.Store(v)
					setPickFilter(v)
					setPickIdx(0)
				},
				OnSubmit: func(string) {
					if len(filteredOpts) > 0 {
						applyPickOption(curSetting, filteredOpts[effPickIdx])
					}
				},
				OnKeyDown: func(ev *m.KeyEvent) {
					if ev.Mod != m.ModNone {
						return
					}
					switch ev.Key {
					case m.KeyDown:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(min(len(filteredOpts)-1, effPickIdx+1))
						}
					case m.KeyUp:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(max(0, effPickIdx-1))
						}
					case m.KeyPageDown:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(min(len(filteredOpts)-1, effPickIdx+max(1, pickListH)))
						}
					case m.KeyPageUp:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(max(0, effPickIdx-max(1, pickListH)))
						}
					case m.KeyEscape:
						if pickFilter != "" {
							ev.StopPropagation()
							ev.PreventDefault()
							pickFilterRef.Current.Store("")
							setPickFilter("")
							setPickIdx(0)
						}
					}
				},
				Style: formInputStyle(th).WPct(100),
			}))
			var pickActionNodes []m.Node
			if pickFilter != "" {
				pickActionNodes = append(pickActionNodes, keyedNode("clear", uiBtn("setup-pick-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
					pickFilterRef.Current.Store("")
					setPickFilter("")
					setPickIdx(0)
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("setup-pick-filter")
					}
				})))
			}
			pickApplyVariant, pickApplyRole := m.ButtonFlat, m.RoleDefault
			if pickFilterFocused || pickListFocused {
				pickApplyVariant, pickApplyRole = m.ButtonSolid, m.RolePrimary
			}
			pickActionNodes = append(pickActionNodes, keyedNode("apply", uiBtnLoading(
				"setup-pick-apply",
				"Apply",
				pickApplyVariant,
				pickApplyRole,
				offline || selectedOpt == nil || selectedOpt.GetUnavailable() || pickSaving,
				pickSaving,
				func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					paneFocusedRef.Current.Store(true)
					detailFocusedRef.Current.Store(true)
					applyPickOption(curSetting, selectedOpt)
				},
			)))

			var pickChildren []m.Node
			if pickHasErrorOnly {
				pickChildren = append(pickChildren, m.Box(m.Props{Key: "setup-pick-hdr", Style: m.NewStyle().WPct(100)}, microLabel(th, pickerTitle)))
			} else if pickTopStacked {
				pickChildren = append(pickChildren,
					m.HStack(
						m.Box(m.Props{Key: "title", Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, pickerTitle)),
						m.HStack(pickActionNodes...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()).Key("acts"),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("setup-pick-hdr"),
					pickFilterNode,
				)
			} else {
				pickTopItems := append([]m.Node{
					m.Box(m.Props{Key: "title", Style: m.NewStyle().Fixed()}, microLabel(th, pickerTitle)),
					pickFilterNode,
				}, pickActionNodes...)
				pickChildren = append(pickChildren, m.HStack(pickTopItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("setup-pick-hdr"))
			}
			if curPickNote != "" {
				pickChildren = append(pickChildren, m.Text(curPickNote, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key("setup-pick-note"))
			}

			pickBodyH := pickListH + pickListPadTop
			switch {
			case pickLoading && len(curPickOpts) == 0:
				pickChildren = append(pickChildren, m.Spinner(m.SpinnerProps{Label: "Loading options…"}).Key("setup-pick-body"))
				pickBodyH = 1
			case curPickErr != "" && len(curPickOpts) == 0:
				errText := "Could not load options: " + curPickErr
				pickChildren = append(pickChildren, m.Text(errText, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("setup-pick-body"))
				pickBodyH = settingsWrappedLines(errText, rightContentW)
			case len(filteredOpts) == 0:
				pickChildren = append(pickChildren, m.Text("No choices match your filter.", m.NewStyle().FGColor(th.FGSecondary)).Key("setup-pick-empty"))
				pickBodyH = 1
			default:
				pickScrolls := len(filteredOpts) > pickListH
				pickRowRightPad := 0
				if pickScrolls {
					pickRowRightPad = L.ScrollGap
				}
				titleColW := 0
				for _, o := range filteredOpts {
					rawTitle := state.CleanText(o.GetTitle())
					rawDesc := oneLineSummary(rewriteSlashFindingText(o.GetDescription(), nil))
					t := safePickerTitle(rawTitle, rawDesc, o.GetValue())
					if w := m.StringWidth(t); w > titleColW {
						titleColW = w
					}
				}
				pickerInnerW := max(16, rightContentW)
				maxTitleW := min(26, max(12, pickerInnerW*45/100))
				titleColW = min(maxTitleW, max(12, titleColW))
				settingKey := curSetting
				pickChildren = append(pickChildren, m.Box(m.Props{
					Key:   "setup-pick-list-wrap",
					Style: m.NewStyle().WPct(100).H(pickListH+pickListPadTop).Fixed().PadTRBL(pickListPadTop, 0, 0, 0),
					OnFocusCapture: func(*m.FocusEvent) {
						pickListFocusedRef.Current = true
						setPickListFocused(true)
					},
					OnBlurCapture: func(*m.FocusEvent) {
						if !anyUIModalOpen() {
							pickListFocusedRef.Current = false
							setPickListFocused(false)
						}
					},
				}, m.VirtualList(m.VirtualListProps[*configv1.Option]{
					ID:         "setup-pick-list-" + settingKey,
					Items:      filteredOpts,
					Selected:   &effPickIdx,
					ItemHeight: 1,
					ItemKey:    func(o *configv1.Option) string { return o.GetValue() + "\x00" + o.GetTitle() },
					Style:      m.NewStyle().WPct(100).HPct(100),
					OnSelect:   func(i int, _ *configv1.Option) { setPickIdx(i) },
					OnActivate: func(i int, o *configv1.Option) {
						setPickIdx(i)
						if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
							return
						}
						paneFocusedRef.Current.Store(true)
						detailFocusedRef.Current.Store(true)
						applyPickOption(settingKey, o)
					},
					RenderItem: func(o *configv1.Option, _ int, selected, focused bool) m.Node {
						rawTitle := state.CleanText(o.GetTitle())
						rawDesc := oneLineSummary(rewriteSlashFindingText(o.GetDescription(), nil))
						title := safePickerTitle(rawTitle, rawDesc, o.GetValue())
						var metaParts []string
						if o.GetValue() != "" && !strings.EqualFold(o.GetValue(), title) {
							metaParts = append(metaParts, o.GetValue())
						}
						if b := state.CleanText(o.GetBadge()); b != "" && !strings.EqualFold(b, title) {
							metaParts = append(metaParts, b)
						}
						if rawDesc != "" && !strings.EqualFold(rawDesc, title) && !strings.EqualFold(rawDesc, o.GetValue()) && !hasUnsupportedTerminalScript(rawDesc) {
							metaParts = append(metaParts, rawDesc)
						}
						if o.GetUnavailable() {
							metaParts = append(metaParts, "unavailable")
						}
						pickerActive := focused || pickFilterFocused
						titleSt := m.NewStyle().W(titleColW).Fixed().FGColor(th.FG).Truncate()
						if o.GetUnavailable() {
							titleSt = titleSt.FGColor(th.FGDisabled)
						}
						metaSt := m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Truncate()
						if selected && !o.GetUnavailable() {
							if pickerActive {
								titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
								metaSt = metaSt.FGColor(th.FGHighlight)
							} else {
								titleSt = titleSt.FGColor(th.FG)
								metaSt = metaSt.FGColor(th.FGSecondaryHover)
							}
						}
						rowParts := []m.Node{
							m.Text(title, titleSt),
						}
						if len(metaParts) > 0 {
							rowParts = append(rowParts, m.Text(strings.Join(metaParts, " · "), metaSt))
						} else {
							rowParts = append(rowParts, m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}))
						}
						if o.GetCurrent() {
							curCol := selectedAccentFG(th, th.Success, selected)
							if selected && pickerActive {
								curCol = th.FGHighlightStrong
							}
							rowParts = append(rowParts, m.Text("✓ Current", m.NewStyle().FGColor(curCol).Bold().NoWrapText().Fixed()))
						}
						content := m.HStack(rowParts...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter))
						return listRowFocusPad(L, th, selected, pickerActive, 0, pickRowRightPad, content)
					},
				}).Key("setup-pick-list-"+settingKey+"\x00"+pq)))
			}
			estDetailH += 1 + pickHeaderH + pickBodyH
			detail = append(detail, m.Divider().Key("setup-pick-div"), m.VStack(pickChildren...).Gap(0).Style(m.NewStyle().WPct(100)).Key("setup-pick"))
		}

		if len(actBtns) > 0 {
			actRow := m.HStack(actBtns...).Gap(0).Style(
				m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(actGapX, L.GapWrapY).WrapItems(),
			).Key("setup-act")
			estDetailH += actBtnLines + max(0, actBtnLines-1)*L.GapWrapY
			if winH > 26 {
				estDetailH++
				detail = append(detail, m.Divider().Key("setup-act-div"), actRow)
			} else {
				detail = append(detail, actRow)
			}
		}

		if proveCard != nil {
			estDetailH += proveH
			detail = append(detail, keyedNode("setup-prove", proveCard))
		}
	}

	if blankCard != nil {
		estDetailH += blankH
		detail = append(detail, keyedNode("setup-blank", blankCard))
	}

	estDetailH += max(0, len(detail)-1) * L.GapBlock
	setupDetailScrolls := estDetailH > availH

	detailScroll := m.ScrollView(m.ScrollViewProps{
		ID:        focusableID("setup-detail-scroll", setupDetailScrolls),
		Focusable: setupDetailScrolls,
		Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(detail...).Gap(L.GapBlock).Style(sysEditorialPad(L, setupDetailScrolls))).Key("setup-detail-scroll-" + curID)

	detailScrollID := ""
	detailScrollActive := false
	if !narrowSingle || narrowPane == "detail" {
		detailScrollID = "setup-detail-scroll"
		detailScrollActive = setupDetailScrolls
	}
	detailScrollRescue := useSysScrollFocusRescue(c, detailScrollID, detailScrollActive, func() string {
		target := detailFocusTarget(cur)
		if target == "setup-pane-detail" || target == "setup-steps-list" || target == "setup-refresh" {
			detailFocusedRef.Current.Store(false)
		}
		return target
	})

	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("setup-pane-steps", "Setup Steps", m.Color{}, narrowPane != "detail", func() {
				if narrowPane != "detail" {
					if appHandle.SetFocus != nil && len(steps) > 0 {
						appHandle.SetFocus("setup-steps-list")
					}
					return
				}
				updateSetupState(func(prev sysSetupState) sysSetupState {
					prev.narrowPane = "steps"
					prev.pendingFocus = applyPendingFocus(prev.pendingFocus, "setup-steps-list", "", false)
					return prev
				})
			}),
			segmentedChip("setup-pane-detail", "Step Details", m.Color{}, narrowPane == "detail", func() {
				if narrowPane == "detail" {
					if appHandle.SetFocus != nil {
						appHandle.SetFocus(detailFocusTarget(cur))
					}
					return
				}
				targetID := curID
				updateSetupState(func(prev sysSetupState) sysSetupState {
					prev.narrowPane = "detail"
					prev.pendingFocus = applyPendingFocus(prev.pendingFocus, setupDetailFocusSentinel, targetID, false)
					return prev
				})
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
		if narrowPane == "detail" {
			return m.Box(m.Props{
				Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					detailScrollRescue.onFocusCapture(ev)
					paneFocusedRef.Current.Store(true)
					focusPromRef.Current.onFocusCapture(ev)
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					detailScrollRescue.onBlurCapture(ev)
					focusPromRef.Current.onBlurOutside(ev)
					if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
						paneFocusedRef.Current.Store(false)
						detailFocusedRef.Current.Store(false)
						if ev != nil && ev.RelatedTarget != nil && pendingFocusIDRef.Current != "" {
							setPendingFocus("", "")
						}
					}
				},
			},
				paneHeader(L, th, switcher, rightHeaderTag),
				m.Box(m.Props{
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
					OnFocusCapture: func(*m.FocusEvent) {
						detailFocusedRef.Current.Store(true)
						stepsPaneFocusedRef.Current.Store(false)
					},
					OnBlurCapture: func(ev *m.FocusEvent) {
						if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
							detailFocusedRef.Current.Store(false)
							if ev != nil && ev.RelatedTarget != nil && pendingFocusIDRef.Current != "" {
								clearPendingDetailFocus()
							}
						}
					},
				}, detailScroll),
			)
		}
		var narrowStepsHdrRight m.Node = refreshBtn("setup-refresh", "Refresh", func() { reload(true) })
		if offline {
			narrowStepsHdrRight = m.HStack(
				statusTag(th, "Disconnected", th.FGSecondary),
				m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
				refreshBtn("setup-refresh", "Refresh", func() { reload(true) }),
			).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		}
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				paneFocusedRef.Current.Store(true)
				focusPromRef.Current.onFocusCapture(ev)
				stepsPaneFocusedRef.Current.Store(true)
				detailFocusedRef.Current.Store(false)
				id := ""
				if ev != nil && ev.Target != nil {
					id = ev.Target.ID()
				}
				if ev != nil && ev.RelatedTarget != nil && id != "setup-steps-list" && id != "setup-pane-detail" {
					clearPendingDetailFocus()
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				focusPromRef.Current.onBlurOutside(ev)
				if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					stepsPaneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil && pendingFocusIDRef.Current != "" {
						setPendingFocus("", "")
					}
				}
			},
		},
			paneHeader(L, th, switcher, narrowStepsHdrRight),
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
			},
				leftBody,
				m.Divider(),
				leftFooter,
			),
		)
	}

	rightCol := m.Box(m.Props{
		Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col(),
		OnFocusCapture: func(*m.FocusEvent) {
			detailFocusedRef.Current.Store(true)
			stepsPaneFocusedRef.Current.Store(false)
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				detailFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusIDRef.Current != "" {
					clearPendingDetailFocus()
				}
			}
		},
		OnKeyDownCapture: func(ev *m.KeyEvent) {
			if anyUIModalOpen() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
				return
			}
			if pickFilterFocusedRef.Current && pickFilter != "" {
				return
			}
			ev.StopPropagation()
			ev.PreventDefault()
			clearPendingDetailFocus()
			if len(steps) > 0 && appHandle.SetFocus != nil {
				appHandle.SetFocus("setup-steps-list")
			}
		},
	},
		paneHeader(L, th, paneTitleText(th, rightHeaderTitle), rightHeaderTag),
		detailScroll,
	)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Row(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			detailScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			detailScrollRescue.onBlurCapture(ev)
			focusPromRef.Current.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingFocusIDRef.Current != "" {
					setPendingFocus("", "")
				}
			}
		},
	},
		leftCol,
		rightCol,
	)
})

// 2. Status (StatusService: Report)
var sysStatusComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysStatusState struct {
		gen            uint64
		seq            uint64
		report         *statusv1.ReportResponse
		loading        bool
		loaded         bool
		rollbackResync bool
		err            string
		pendingFocus   string
	}

	statState, updateStatState := m.UseUpdater(c, sysStatusState{})
	statusRep := statState.report
	statLoading := statState.loading
	statLoaded := statState.loaded
	statRollbackResync := statState.rollbackResync
	statErr := statState.err
	pendingFocus := statState.pendingFocus
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocus
	setPendingFocus := func(id string) {
		updateStatState(func(prev sysStatusState) sysStatusState {
			prev.pendingFocus = id
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	prevLayoutProfileRef := m.UseRef(c, p.profile)
	prevLayoutProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLayoutLinkRevRef := m.UseRef(c, p.linkRev)
	linkWasFocusedRef := m.UseRef(c, false)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
		}
	}, m.OnMount)

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	loadStatus := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		cli := p.app.Client()
		if cli == nil {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				updateStatState(func(prev sysStatusState) sysStatusState {
					if prev.gen != gen {
						return prev
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
			}
			if notifyOffline {
				p.app.Notify("error", "Status", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateStatState(func(prev sysStatusState) sysStatusState {
					if prev.gen != gen {
						return prev
					}
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		seq := seqRef.Current.Add(1)
		updateStatState(func(prev sysStatusState) sysStatusState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.err = ""
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && seqRef.Current.Load() == seq {
					if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							updateStatState(func(prev sysStatusState) sysStatusState {
								if prev.gen != gen || prev.seq != seq {
									return prev
								}
								prev.loading = false
								prev.rollbackResync = true
								return prev
							})
						}
						return
					}
					updateStatState(func(prev sysStatusState) sysStatusState {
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
						prev.loading = false
						prev.loaded = true
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := statusv1connect.NewStatusServiceClient(cli.Conn()).Report(ctx, &statusv1.ReportRequest{})
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateStatState(func(prev sysStatusState) sysStatusState {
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
			committed = true
			updateStatState(func(prev sysStatusState) sysStatusState {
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
				if r != nil {
					prev.report = r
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
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "stat-refresh"
				} else {
					nextPendingFocus = "__stat_primary__"
				}
			}
		} else if linkChanged && isOfflineNow && wasFocused {
			nextPendingFocus = "stat-refresh"
		}
		updateStatState(func(prev sysStatusState) sysStatusState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.pendingFocus = nextPendingFocus
			next.rollbackResync = false
			if profileChanged {
				next.report = nil
				next.loaded = false
				next.err = ""
				next.loading = false
			}
			return next
		})
		loadStatus(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if (!rollbackChanged && !statRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !statLoaded || statRollbackResync || (rollbackChanged && statLoading) {
			loadStatus(false)
		}
		return nil
	}, rollbackSeq, statRollbackResync)

	effW := sysEffectiveW(p.paneW, win.W)
	contentW := sysEditorialContentW(L, effW)
	cardInnerW := max(16, contentW-2*L.CardX-2)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)

	statusMarkColor := func(mk statusv1.Mark) m.Color {
		switch mk {
		case statusv1.Mark_MARK_GOOD:
			return th.Success
		case statusv1.Mark_MARK_OFF:
			return th.FGSecondary
		case statusv1.Mark_MARK_WARN:
			return th.Warning
		case statusv1.Mark_MARK_BAD:
			return th.Error
		default:
			return th.FG
		}
	}

	statInitialPending := !statLoaded && statusRep == nil && statErr == "" && !offline
	statPending := statLoading || statInitialPending

	var statNodes []m.Node
	estH := 2 * padY

	if offline && statusRep != nil {
		offMsg := "Not connected to server."
		statNodes = append(statNodes, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		estH += settingsWrappedLines(offMsg, contentW)
	}
	if !offline && statErr != "" {
		msg := "Failed to load status: " + statErr
		statNodes = append(statNodes, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		estH += settingsWrappedLines(msg, contentW)
	}
	if statPending && statusRep == nil {
		statNodes = append(statNodes, m.Spinner(m.SpinnerProps{Label: "Loading status…"}))
		estH++
	} else if offline && statusRep == nil {
		offMsg := "Not connected to server."
		statNodes = append(statNodes, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		estH += settingsWrappedLines(offMsg, contentW)
	} else if !statPending && statErr == "" && (statusRep == nil || len(statusRep.GetSections()) == 0) {
		statNodes = append(statNodes, m.Text("No status report available.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		estH++
	}

	if statusRep != nil {
		if left, leftAct := cleanStatusCopy(state.CleanText(statusRep.GetLeft())); left != "" {
			var leftBtn m.Node
			leftActW := 0
			if leftAct.kind != "" && !(leftAct.kind == "system" && leftAct.target == "status") {
				targetAct := leftAct
				if targetAct.kind == "workspace" && targetAct.target == "providers" && p.openWorkspace == nil && p.onSelect != nil {
					targetAct = docNavAction{kind: "system", label: "Open Setup", target: "setup"}
				}
				if btn := buildDocNavBtn("stat-left-act", targetAct, p, th); btn != nil {
					leftBtn = btn
					leftActW = m.StringWidth(targetAct.label) + L.GapInline
				}
			}
			if leftBtn != nil {
				statNodes = append(statNodes, m.HStack(
					m.Text(left, m.NewStyle().FGColor(th.Warning).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					leftBtn,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignStart)).Key("stat-left"))
				estH += max(1, settingsWrappedLines(left, max(12, contentW-leftActW)))
			} else {
				statNodes = append(statNodes, m.Text(left, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("stat-left"))
				estH += max(1, settingsWrappedLines(left, contentW))
			}
		}
		valAvailW := max(12, cardInnerW-L.StatusLabelW-L.GapInline)
		var appendStatusRows func(dst *[]m.Node, secLines *int, secTitle string, rows []*statusv1.Row, depth int, keyPrefix string)
		appendStatusRows = func(dst *[]m.Node, secLines *int, secTitle string, rows []*statusv1.Row, depth int, keyPrefix string) {
			indent := strings.Repeat("  ", depth)
			noteIndent := 2 + depth*2
			if cardInnerW >= 56 {
				noteIndent = L.StatusLabelW + L.GapInline + depth*2
			}
			noteAvailW := max(12, cardInnerW-noteIndent)
			for j, row := range rows {
				lbl := state.CleanText(row.GetLabel())
				if depth == 0 && strings.EqualFold(secTitle, "Server") && strings.EqualFold(lbl, "Server") {
					lbl = "Runtime"
				}
				val, rowAct := cleanStatusCopy(condenseStatusValue(row.GetValue()))
				cleanedNotes := make([]string, 0, len(row.GetNotes()))
				for _, noteRaw := range row.GetNotes() {
					note, noteAct := cleanStatusCopy(strings.TrimRight(state.CleanText(noteRaw), "\n"))
					if rowAct.kind == "" && noteAct.kind != "" {
						rowAct = noteAct
					}
					if note != "" {
						cleanedNotes = append(cleanedNotes, note)
					}
				}
				valCol := statusMarkColor(row.GetMark())
				rowKey := fmt.Sprintf("%s-%d", keyPrefix, j)
				rowItems := []m.Node{
					m.Text(indent+lbl, m.NewStyle().W(L.StatusLabelW).Fixed().FGColor(th.FGSecondary).Truncate()),
					m.Text(val, m.NewStyle().FGColor(valCol).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				}
				actionW := 0
				if rowAct.kind != "" && !(rowAct.kind == "system" && rowAct.target == "status") {
					targetAct := rowAct
					if targetAct.kind == "workspace" && targetAct.target == "providers" && p.openWorkspace == nil && p.onSelect != nil {
						targetAct = docNavAction{kind: "system", label: "Open Setup", target: "setup"}
					}
					if btn := buildDocNavBtn("stat-act-"+rowKey, targetAct, p, th); btn != nil {
						actionW = m.StringWidth(targetAct.label) + L.GapInline
						rowItems = append(rowItems, btn)
					}
				}
				*dst = append(*dst, m.HStack(rowItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignStart)).Key(rowKey))
				*secLines += max(1, settingsWrappedLines(val, max(12, valAvailW-actionW)))
				for k, note := range cleanedNotes {
					noteCol := th.FGSecondary
					if row.GetMark() == statusv1.Mark_MARK_WARN {
						noteCol = th.Warning
					} else if row.GetMark() == statusv1.Mark_MARK_BAD {
						noteCol = th.Error
					}
					noteKey := fmt.Sprintf("%s-n%d", rowKey, k)
					*dst = append(*dst, m.Box(m.Props{
						Key:   noteKey,
						Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, noteIndent),
					}, m.Text(note, m.NewStyle().FGColor(noteCol).WrapMode(m.WrapWord))))
					*secLines += max(1, settingsWrappedLines(note, noteAvailW))
				}
				if sub := row.GetRows(); len(sub) > 0 {
					appendStatusRows(dst, secLines, secTitle, sub, depth+1, rowKey+"-c")
				}
			}
		}
		for i, sec := range statusRep.GetSections() {
			secTitle := cleanStatusSectionTitle(sec.GetTitle())
			var rows []m.Node
			secLines := 0
			appendStatusRows(&rows, &secLines, secTitle, sec.GetRows(), 0, fmt.Sprintf("sr-%d", i))
			estH += 2 + max(1, settingsWrappedLines(secTitle, cardInnerW)) + secLines
			statNodes = append(statNodes, keyedNode(fmt.Sprintf("ss-%d", i), cardBox(L, th, true,
				m.Text(secTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)),
				m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)),
			)))
		}
	}

	estH += max(0, len(statNodes)-1) * L.GapBlock
	statScrolls := estH > availH
	statPrimaryTarget := func() string {
		if statScrolls {
			return "stat-scroll"
		}
		return "stat-refresh"
	}

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if statInitialPending {
				prom.pending = true
				prom.autoFallbackID = "stat-refresh"
				appHandle.SetFocus("stat-refresh")
				return nil
			}
			prom.cancel()
			appHandle.SetFocus(statPrimaryTarget())
			return nil
		}
		if prom.pending && !statInitialPending {
			prom.cancel()
			appHandle.SetFocus(statPrimaryTarget())
		}
		return nil
	}, p.focusSeq, statInitialPending, statLoaded, statScrolls, uiModalOpen)

	statModalOpen := uiModalOpen || anyUIModalOpen()
	statModalClosing, statPostModalTick := useSysModalCloseDelay(c, statModalOpen)
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || statModalOpen || statModalClosing || pendingFocus == "" || statPending || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingFocus("")
			if target == "stat-refresh" || target == "__stat_primary__" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("stat-refresh")
			}
			return nil
		}
		if target == "__stat_primary__" {
			target = statPrimaryTarget()
		}
		clickGuard.clearOrigin()
		setPendingFocus("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocus, offline, statPending, statLoaded, statScrolls, uiModalOpen, statModalOpen, scopePendingReset, statModalClosing, statPostModalTick)

	statHdrRight := refreshBtn("stat-refresh", "Refresh", func() { loadStatus(true) })
	if offline {
		statHdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			statHdrRight,
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	statScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, statScrollRef, p.profile, profileSwitchSeq)
	statScrollRescue := useSysScrollFocusRescue(c, "stat-scroll", statScrolls, func() string {
		return "stat-refresh"
	})

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			statScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
			if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
				setPendingFocus("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			statScrollRescue.onBlurCapture(ev)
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
		paneHeader(L, th, paneTitleText(th, "Status"), statHdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("stat-scroll", statScrolls),
			Focusable: statScrolls,
			HandleRef: statScrollRef,
			Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, m.VStack(statNodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, statScrolls))),
	)
})

// 3. Doctor (DoctorService: Checks, Run, Dismiss)
var sysDoctorOnlyComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysDoctorState struct {
		gen                   uint64
		runSeq                uint64
		actSeq                uint64
		checksSeq             uint64
		results               []*doctorv1.Result
		checks                *doctorv1.ChecksResponse
		checksLoading         bool
		checksLoaded          bool
		rollbackResync        bool
		resultsRollbackResync bool
		runMode               string
		action                string
		err                   string
		pendingFocus          string
	}

	docState, updateDocState := m.UseUpdater(c, sysDoctorState{})
	results := docState.results
	docChecks := docState.checks
	checksLoading := docState.checksLoading
	checksLoaded := docState.checksLoaded
	docRollbackResync := docState.rollbackResync
	docResultsRollbackResync := docState.resultsRollbackResync
	runMode := docState.runMode
	running := runMode != ""
	docAction := docState.action
	docBusy := docAction != ""
	docErr := docState.err
	docFilter, setDocFilter := m.UseState(c, "auto")
	pendingDocFocus := docState.pendingFocus
	pendingDocFocusRef := m.UseRef(c, "")
	pendingDocFocusRef.Current = pendingDocFocus
	setPendingDoc := func(id string) {
		updateDocState(func(prev sysDoctorState) sysDoctorState {
			prev.pendingFocus = id
			return prev
		})
	}

	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	clickGuard := useSysClickFocusGuard(c)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	docCancelRef := m.UseRef(c, &streamCancelBox{})
	docRepairCancelRef := m.UseRef(c, &streamCancelBox{})
	genRef := m.UseRef(c, &atomic.Uint64{})
	runSeqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	checksSeqRef := m.UseRef(c, &atomic.Uint64{})
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			p.onSubContext("")
		}
		return func() {
			genRef.Current.Add(1)
			checksSeqRef.Current.Add(1)
			docCancelRef.Current.stop()
			docRepairCancelRef.Current.stop()
		}
	}, m.OnMount)

	offline := p.app.Client() == nil
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	loadDoctorChecks := func(notifyOffline, notifyErr bool) {
		reqSwitchSeq := profileSwitchSeq
		cli := p.app.Client()
		if cli == nil {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				updateDocState(func(prev sysDoctorState) sysDoctorState {
					if prev.gen != gen {
						return prev
					}
					prev.checksLoading = false
					prev.checksLoaded = true
					prev.rollbackResync = false
					return prev
				})
			}
			if notifyOffline {
				p.app.Notify("error", "Doctor", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateDocState(func(prev sysDoctorState) sysDoctorState {
					if prev.gen != gen {
						return prev
					}
					prev.checksLoading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		seq := checksSeqRef.Current.Add(1)
		updateDocState(func(prev sysDoctorState) sysDoctorState {
			if prev.gen != gen {
				return prev
			}
			prev.checksSeq = seq
			prev.checksLoading = true
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && checksSeqRef.Current.Load() == seq {
					if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							updateDocState(func(prev sysDoctorState) sysDoctorState {
								if prev.gen != gen || prev.checksSeq != seq {
									return prev
								}
								prev.checksLoading = false
								prev.rollbackResync = true
								return prev
							})
						}
						return
					}
					updateDocState(func(prev sysDoctorState) sysDoctorState {
						if prev.gen != gen || prev.checksSeq != seq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.checksLoading = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
							}
							return prev
						}
						prev.checksLoading = false
						prev.checksLoaded = true
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Checks(ctx, &doctorv1.ChecksRequest{})
			if genRef.Current.Load() != gen || checksSeqRef.Current.Load() != seq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			if err != nil {
				committed = true
				updateDocState(func(prev sysDoctorState) sysDoctorState {
					if prev.gen != gen || prev.checksSeq != seq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.checksLoading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.checksLoading = false
					prev.checksLoaded = true
					prev.rollbackResync = false
					return prev
				})
				if notifyErr && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Doctor", scrubSlashError(err))
				}
				return
			}
			committed = true
			updateDocState(func(prev sysDoctorState) sysDoctorState {
				if prev.gen != gen || prev.checksSeq != seq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.checksLoading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
					}
					return prev
				}
				if r != nil {
					prev.checks = r
				}
				prev.checksLoading = false
				prev.checksLoaded = true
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
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newRunSeq := runSeqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		newChecksSeq := checksSeqRef.Current.Add(1)
		docCancelRef.Current.stop()
		docRepairCancelRef.Current.stop()
		resetPendingThisCommit = true
		pendingDocFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			setDocFilter("auto")
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "doc-refresh"
				} else {
					nextPendingFocus = "doc-run-btn"
				}
			}
		} else if linkChanged && isOfflineNow && wasFocused {
			nextPendingFocus = "doc-refresh"
		}
		updateDocState(func(prev sysDoctorState) sysDoctorState {
			next := prev
			next.gen = newGen
			next.runSeq = newRunSeq
			next.actSeq = newActSeq
			next.checksSeq = newChecksSeq
			next.runMode = ""
			next.action = ""
			next.checksLoading = false
			next.rollbackResync = false
			next.resultsRollbackResync = false
			next.pendingFocus = nextPendingFocus
			if profileChanged {
				next.results = nil
				next.checks = nil
				next.checksLoaded = false
				next.err = ""
			}
			return next
		})
		loadDoctorChecks(false, false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	var runDoctor func(repair, notifyOffline bool)
	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		anyResync := docRollbackResync || docResultsRollbackResync
		if (!rollbackChanged && !anyResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !checksLoaded || docRollbackResync || (rollbackChanged && checksLoading) {
			loadDoctorChecks(false, false)
		}
		if docResultsRollbackResync && !running && !docBusy {
			runDoctor(false, false)
		}
		return nil
	}, rollbackSeq, docRollbackResync, docResultsRollbackResync, running, docBusy)

	dismissDoctorFinding := func(actionKey, ref string, restore bool) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Doctor", "Not connected to server.")
			return
		}
		if docBusy || running || ref == "" {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		runSeq := runSeqRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		updateDocState(func(prev sysDoctorState) sysDoctorState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || resync {
						updateDocState(func(prev sysDoctorState) sysDoctorState {
							if prev.gen != gen {
								return prev
							}
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
							}
							if resync {
								prev.rollbackResync = true
								prev.resultsRollbackResync = true
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if _, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Dismiss(ctx, &doctorv1.DismissRequest{
				Ref:     ref,
				Restore: restore,
			}); err != nil {
				if genRef.Current.Load() != gen {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedPostMutation = true
					return
				}
				p.app.Notify("error", "Doctor", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if runSeqRef.Current.Load() != runSeq {
				return
			}
			wantFocus := ""
			if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				wantFocus = "doc-run-btn"
			}
			committed = true
			updateDocState(func(prev sysDoctorState) sysDoctorState {
				if prev.gen != gen {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if prev.actSeq == actSeq {
						prev.action = ""
					}
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
						prev.resultsRollbackResync = true
					}
					return prev
				}
				next := prev
				if prev.actSeq == actSeq {
					next.action = ""
					if wantFocus != "" {
						next.pendingFocus = wantFocus
					}
				}
				if prev.runSeq == runSeq {
					updated := make([]*doctorv1.Result, 0, len(prev.results))
					for _, res := range prev.results {
						cloned, _ := proto.Clone(res).(*doctorv1.Result)
						if cloned == nil {
							continue
						}
						for _, f := range cloned.GetFindings() {
							if f.GetRef() == ref {
								f.Dismissed = !restore
							}
						}
						updated = append(updated, cloned)
					}
					next.results = updated
				}
				return next
			})
		}()
	}

	repairDoctorFinding := func(actionKey, ref string) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Doctor Repair", "Not connected to server.")
			return
		}
		if docBusy || running || ref == "" {
			return
		}
		paneFocusedRef.Current.Store(true)
		gen := genRef.Current.Load()
		runSeq := runSeqRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 45*time.Second)
		docRepairCancelRef.Current.replace(cancel)
		updateDocState(func(prev sysDoctorState) sysDoctorState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || resync {
						updateDocState(func(prev sysDoctorState) sysDoctorState {
							if prev.gen != gen {
								return prev
							}
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
							}
							if resync {
								prev.rollbackResync = true
								prev.resultsRollbackResync = true
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			stream, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Run(ctx, &doctorv1.RunRequest{
				Repair:  true,
				Finding: ref,
			})
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedPostMutation = true
					return
				}
				p.app.Notify("error", "Doctor Repair", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				return
			}
			var updated []*doctorv1.Result
			for {
				msg, rerr := stream.Receive()
				if genRef.Current.Load() != gen {
					_ = stream.Close()
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					_ = stream.Close()
					abortedPostMutation = true
					return
				}
				if runSeqRef.Current.Load() != runSeq {
					_ = stream.Close()
					return
				}
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						p.app.Notify("error", "Doctor Repair", rewriteSlashFindingText(state.ErrorMessage(rerr), nil))
					}
					break
				}
				if res := msg.GetResult(); res != nil {
					updated = append(updated, res)
				}
			}
			_ = stream.Close()
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if ctx.Err() == context.Canceled || len(updated) == 0 || runSeqRef.Current.Load() != runSeq {
				return
			}
			wantFocus := ""
			if actSeqRef.Current.Load() == actSeq && paneFocusedRef.Current.Load() {
				wantFocus = "doc-run-btn"
			}
			committed = true
			updateDocState(func(prev sysDoctorState) sysDoctorState {
				if prev.gen != gen {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					if prev.actSeq == actSeq {
						prev.action = ""
					}
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
						prev.resultsRollbackResync = true
					}
					return prev
				}
				next := prev
				if prev.actSeq == actSeq {
					next.action = ""
					if wantFocus != "" {
						next.pendingFocus = wantFocus
					}
				}
				if prev.runSeq == runSeq {
					merged := slices.Clone(prev.results)
					for _, u := range updated {
						name := u.GetCheck().GetName()
						replaced := false
						for idx, existing := range merged {
							if name != "" && existing.GetCheck().GetName() == name {
								merged[idx] = u
								replaced = true
								break
							}
						}
						if !replaced {
							merged = append(merged, u)
						}
					}
					next.results = merged
				}
				return next
			})
		}()
	}

	runDoctor = func(repair, notifyOffline bool) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if notifyOffline && sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Doctor", "Not connected to server.")
			}
			return
		}
		if running || docBusy {
			return
		}
		gen := genRef.Current.Load()
		runSeq := runSeqRef.Current.Add(1)
		ctx, cancel := context.WithTimeout(p.app.Context(), 60*time.Second)
		docCancelRef.Current.replace(cancel)
		mode := "run"
		if repair {
			mode = "fix"
		}
		wantFocus := ""
		if paneFocusedRef.Current.Load() {
			wantFocus = "doc-run-btn"
		}
		setDocFilter("auto")
		updateDocState(func(prev sysDoctorState) sysDoctorState {
			if prev.gen != gen {
				return prev
			}
			prev.runSeq = runSeq
			prev.runMode = mode
			prev.err = ""
			prev.results = nil
			prev.resultsRollbackResync = false
			if wantFocus != "" {
				prev.pendingFocus = wantFocus
			}
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				cancel()
				if !committed && genRef.Current.Load() == gen {
					runMatch := runSeqRef.Current.Load() == runSeq
					resync := abortedSwitch && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if runMatch || resync {
						updateDocState(func(prev sysDoctorState) sysDoctorState {
							if prev.gen != gen {
								return prev
							}
							if runMatch && prev.runSeq == runSeq {
								prev.runMode = ""
							}
							if resync {
								prev.rollbackResync = true
								prev.resultsRollbackResync = true
							}
							return prev
						})
					}
				}
			}()
			if genRef.Current.Load() != gen || runSeqRef.Current.Load() != runSeq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			stream, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Run(ctx, &doctorv1.RunRequest{Repair: repair})
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				if genRef.Current.Load() != gen {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedSwitch = true
					return
				}
				if runSeqRef.Current.Load() != runSeq {
					return
				}
				msg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateDocState(func(prev sysDoctorState) sysDoctorState {
					if prev.gen != gen || prev.runSeq != runSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.runMode = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							prev.resultsRollbackResync = true
						}
						return prev
					}
					prev.err = msg
					prev.runMode = ""
					prev.resultsRollbackResync = false
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Doctor", msg)
				}
				return
			}
			var acc []*doctorv1.Result
			var streamErrMsg string
			for {
				msg, rerr := stream.Receive()
				if genRef.Current.Load() != gen {
					_ = stream.Close()
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					_ = stream.Close()
					abortedSwitch = true
					return
				}
				if runSeqRef.Current.Load() != runSeq {
					_ = stream.Close()
					return
				}
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						streamErrMsg = rewriteSlashFindingText(state.ErrorMessage(rerr), nil)
						p.app.Notify("error", "Doctor", streamErrMsg)
					}
					break
				}
				if res := msg.GetResult(); res != nil {
					acc = append(acc, res)
					snap := append([]*doctorv1.Result(nil), acc...)
					updateDocState(func(prev sysDoctorState) sysDoctorState {
						if prev.gen != gen || prev.runSeq != runSeq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.runMode = ""
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
								prev.resultsRollbackResync = true
							}
							return prev
						}
						prev.results = snap
						return prev
					})
				}
			}
			_ = stream.Close()
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			if runSeqRef.Current.Load() != runSeq {
				return
			}
			committed = true
			updateDocState(func(prev sysDoctorState) sysDoctorState {
				if prev.gen != gen || prev.runSeq != runSeq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.runMode = ""
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.rollbackResync = true
						prev.resultsRollbackResync = true
					}
					return prev
				}
				if streamErrMsg != "" {
					prev.err = streamErrMsg
				}
				prev.runMode = ""
				prev.resultsRollbackResync = false
				return prev
			})
		}()
	}

	warnCheckCount, failCheckCount, dismissedCount := 0, 0, 0
	hasFixable := false
	sortedResults := slices.Clone(results)
	slices.SortStableFunc(sortedResults, func(a, b *doctorv1.Result) int {
		return cmp.Compare(doctorResultRank(a), doctorResultRank(b))
	})
	issueCheckCount, totalCheckCount := 0, 0
	for _, res := range sortedResults {
		if len(res.GetFindings()) == 0 && len(res.GetRepairs()) == 0 {
			continue
		}
		totalCheckCount++
		switch doctorResultRank(res) {
		case 0:
			failCheckCount++
			issueCheckCount++
		case 1:
			warnCheckCount++
			issueCheckCount++
		}
		for _, f := range res.GetFindings() {
			if f.GetDismissed() {
				dismissedCount++
				continue
			}
			if f.GetRepairable() {
				hasFixable = true
			}
		}
	}
	effectiveDocFilter := docFilter
	if effectiveDocFilter == "auto" {
		if issueCheckCount > 0 {
			effectiveDocFilter = "issues"
		} else {
			effectiveDocFilter = "all"
		}
	}
	if effectiveDocFilter == "issues" && issueCheckCount == 0 {
		effectiveDocFilter = "all"
	}
	displayResults := make([]*doctorv1.Result, 0, len(sortedResults))
	for _, res := range sortedResults {
		if len(res.GetFindings()) == 0 && len(res.GetRepairs()) == 0 {
			continue
		}
		if effectiveDocFilter == "issues" && doctorResultRank(res) > 1 {
			continue
		}
		displayResults = append(displayResults, res)
	}

	effW := sysEffectiveW(p.paneW, win.W)
	docContentW := sysEditorialContentW(L, effW)
	docCardContentW := max(16, docContentW-2*L.CardX-2)
	wrapDocFindingHdr := docCardContentW < 50
	docActGap := max(L.GapInline, L.GapTextBtn)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}

	docControlsDisabled := offline || running || docBusy

	var docNodes []m.Node
	docEmpty := !running && docErr == "" && len(results) == 0
	if offline && !docEmpty {
		docNodes = append(docNodes, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("doc-offline"))
	}
	if running {
		docNodes = append(docNodes, m.Spinner(m.SpinnerProps{Label: "Running health checks…"}).Key("doc-spinner"))
	}
	if !offline && docErr != "" {
		docNodes = append(docNodes, m.Text("Doctor error: "+docErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("doc-err"))
	}
	for i, res := range displayResults {
		checkKey := cmp.Or(res.GetCheck().GetName(), fmt.Sprintf("%d", i))
		title := cmp.Or(res.GetCheck().GetTitle(), res.GetCheck().GetName())
		var lines []m.Node
		for j, f := range res.GetFindings() {
			dismissed := f.GetDismissed()
			col, mark := th.Success, "✓"
			if dismissed {
				col, mark = th.FGSecondary, "-"
			} else {
				switch f.GetStatus() {
				case doctorv1.Status_STATUS_WARN:
					col, mark = th.Warning, "!"
				case doctorv1.Status_STATUS_FAIL:
					col, mark = th.Error, "✕"
				case doctorv1.Status_STATUS_NOTE:
					col, mark = th.FGSecondary, "·"
				}
			}
			fixInput := f.GetFix()
			if dismissed {
				fixInput = ""
			}
			fBodyText, cf := cleanDoctorFindingWithHeading(f.GetText(), f.GetDetail(), fixInput)
			if dismissed {
				fBodyText += " (dismissed)"
			}
			fRef := f.GetRef()
			var fBtns []m.Node
			var repairBtn m.Node
			if !dismissed && f.GetRepairable() && fRef != "" {
				repKey := "repair:" + fRef
				repBtnID := fmt.Sprintf("doc-rep-%s-%d", checkKey, j)
				repairBtn = keyedNode(repBtnID, uiBtnLoading(repBtnID, "Repair", m.ButtonFlat, m.RoleWarning, docControlsDisabled, docAction == repKey, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin(repBtnID)
					repairDoctorFinding(repKey, fRef)
				}))
				fBtns = append(fBtns, repairBtn)
			}
			var dismissBtn m.Node
			if fRef != "" && (dismissed || f.GetStatus() == doctorv1.Status_STATUS_WARN || f.GetStatus() == doctorv1.Status_STATUS_FAIL) {
				actLbl, actRole := "Dismiss", m.RoleDefault
				if dismissed {
					actLbl, actRole = "Restore", m.RolePrimary
				}
				disKey := "dismiss:" + fRef
				disBtnID := fmt.Sprintf("doc-dis-%s-%d", checkKey, j)
				dismissBtn = keyedNode(disBtnID, uiBtnLoading(disBtnID, actLbl, m.ButtonText, actRole, docControlsDisabled, docAction == disKey, func() {
					if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
						return
					}
					clickGuard.markClickOrigin(disBtnID)
					dismissDoctorFinding(disKey, fRef, dismissed)
				}))
				fBtns = append(fBtns, dismissBtn)
			}
			markSt := m.NewStyle().W(2).Fixed().FGColor(col).NoWrapText()
			if !dismissed && (f.GetStatus() == doctorv1.Status_STATUS_FAIL || f.GetStatus() == doctorv1.Status_STATUS_WARN) {
				markSt = markSt.Bold()
			}
			var fHeader m.Node
			if !wrapDocFindingHdr && len(fBtns) > 0 {
				leadRow := m.HStack(
					m.Text(mark, markSt),
					m.Text(fBodyText, m.NewStyle().FGColor(col).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignStart))
				fHeader = m.HStack(
					leadRow.Key("f-lead"),
					m.HStack(fBtns...).Gap(docActGap).Style(m.NewStyle().Fixed().Align(m.AlignCenter)).Key("f-btns"),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("f-hdr")
			} else {
				fHeader = m.HStack(
					m.Text(mark, markSt),
					m.Text(fBodyText, m.NewStyle().FGColor(col).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("f-hdr")
			}
			findingRows := []m.Node{fHeader}
			if cf.detail != "" {
				findingRows = append(findingRows, m.Text(cf.detail, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord)).Key("f-detail"))
			}
			if cf.fix != "" && !dismissed {
				findingRows = append(findingRows, m.RichText(m.Props{
					Key:   "f-fix",
					Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord),
				},
					m.S("Fix: ", m.NewStyle().FGColor(th.FGSecondary).Bold()),
					m.S(cf.fix, m.NewStyle().FGColor(th.FG)),
				))
			}
			var navBtns []m.Node
			if !dismissed && len(cf.actions) > 0 {
				for k, act := range cf.actions {
					if act.kind == "system" && act.target == "doctor" {
						continue
					}
					navBtnID := fmt.Sprintf("doc-nav-%s-%d-%d", checkKey, j, k)
					if btn := buildDocNavBtn(navBtnID, act, p, th); btn != nil {
						navBtns = append(navBtns, keyedNode(navBtnID, btn))
					}
				}
			}
			if wrapDocFindingHdr {
				mergedBtns := make([]m.Node, 0, len(fBtns)+len(navBtns))
				if repairBtn != nil {
					mergedBtns = append(mergedBtns, repairBtn)
				}
				mergedBtns = append(mergedBtns, navBtns...)
				if dismissBtn != nil {
					mergedBtns = append(mergedBtns, dismissBtn)
				}
				if len(mergedBtns) > 0 {
					findingRows = append(findingRows, m.Box(m.Props{
						Key:   "f-acts",
						Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2),
					}, m.HStack(mergedBtns...).Gap(0).Style(
						m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(docActGap, L.GapWrapY).WrapItems(),
					)))
				}
			} else if len(navBtns) > 0 {
				findingRows = append(findingRows, m.Box(m.Props{
					Key:   "f-nav",
					Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2),
				}, wrapTextActionRow(L, navBtns...)))
			}
			findingSt := m.NewStyle().WPct(100)
			if j > 0 {
				findingSt = findingSt.PadTRBL(1, 0, 0, 0)
			}
			lines = append(lines, m.VStack(findingRows...).Gap(0).Style(findingSt).Key(fmt.Sprintf("f-%s-%d", checkKey, j)))
		}
		for j, rep := range res.GetRepairs() {
			repSt := m.NewStyle().WPct(100).Align(m.AlignStart)
			if j > 0 || len(res.GetFindings()) > 0 {
				repSt = repSt.PadTRBL(1, 0, 0, 0)
			}
			if msg, isErr := formatDoctorRepairMsg(rep); isErr {
				lines = append(lines, m.HStack(
					m.Text("✕", m.NewStyle().W(2).Fixed().FGColor(th.Error).Bold().NoWrapText()),
					m.Text(msg, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(0).Style(repSt).Key(fmt.Sprintf("rp-%s-%d", checkKey, j)))
			} else {
				lines = append(lines, m.HStack(
					m.Text("✓", m.NewStyle().W(2).Fixed().FGColor(th.Success).NoWrapText()),
					m.Text(msg, m.NewStyle().FGColor(th.Success).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(0).Style(repSt).Key(fmt.Sprintf("rp-%s-%d", checkKey, j)))
			}
		}
		if len(lines) > 0 {
			docNodes = append(docNodes, keyedNode("dr-"+checkKey, cardBox(L, th, true,
				m.Text(state.CleanText(title), m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)),
				m.VStack(lines...).Gap(0).Style(m.NewStyle().WPct(100)),
			)))
		}
	}

	docActions := func() m.Node {
		btns := []m.Node{
			keyedNode("doc-run-btn", uiBtnLoading("doc-run-btn", "Run Doctor", m.ButtonSolid, m.RolePrimary, docControlsDisabled, runMode == "run", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				clickGuard.markClickOrigin("doc-run-btn")
				paneFocusedRef.Current.Store(true)
				runDoctor(false, true)
			})),
		}
		if hasFixable || runMode == "fix" {
			btns = append(btns, keyedNode("doc-fix-btn", uiBtnLoading("doc-fix-btn", "Run Fix", m.ButtonFlat, m.RoleWarning, docControlsDisabled, runMode == "fix", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				clickGuard.markClickOrigin("doc-fix-btn")
				paneFocusedRef.Current.Store(true)
				runDoctor(true, true)
			})))
		}
		return m.HStack(btns...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	var scheduledAreaRows []string
	docLeadMsg := "Checks providers, config, tools, and runtime."
	if offline && docChecks == nil {
		docLeadMsg = "Not connected to server."
	}
	if docEmpty {
		emptyTop := []m.Node{
			m.Text(docLeadMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("doc-empty-lead"),
			keyedNode("doc-empty-actions", docActions()),
		}
		if offline && docChecks != nil {
			emptyTop = append(emptyTop, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("doc-empty-offline"))
		}
		docNodes = append(docNodes, m.VStack(emptyTop...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("doc-empty"))
		if docChecks != nil && len(docChecks.GetChecks()) > 0 {
			areaTitles := make(map[string]string, len(docChecks.GetAreas()))
			var areaOrder []string
			for _, a := range docChecks.GetAreas() {
				aid := a.GetId()
				areaTitles[aid] = cmp.Or(state.CleanText(a.GetTitle()), humanLabel(aid))
				areaOrder = append(areaOrder, aid)
			}
			byArea := make(map[string][]string)
			for _, chk := range docChecks.GetChecks() {
				aname := cmp.Or(chk.GetArea(), "general")
				if _, ok := areaTitles[aname]; !ok {
					areaTitles[aname] = humanLabel(aname)
					areaOrder = append(areaOrder, aname)
				}
				byArea[aname] = append(byArea[aname], cmp.Or(state.CleanText(chk.GetTitle()), chk.GetName()))
			}
			var previewRows []m.Node
			previewHdr := fmt.Sprintf("Scheduled Checks (%d)", len(docChecks.GetChecks()))
			previewRows = append(previewRows, keyedNode("chk-area-hdr", microLabel(th, previewHdr)))
			for idx, aname := range areaOrder {
				names := byArea[aname]
				if len(names) == 0 {
					continue
				}
				line := fmt.Sprintf("%s: %s", areaTitles[aname], strings.Join(names, ", "))
				scheduledAreaRows = append(scheduledAreaRows, line)
				previewRows = append(previewRows, m.RichText(m.Props{
					Key:   fmt.Sprintf("chk-area-%d", idx),
					Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord),
				},
					m.S(areaTitles[aname]+": ", m.NewStyle().FGColor(th.FGHighlight).Bold()),
					m.S(strings.Join(names, ", "), m.NewStyle().FGColor(th.FGSecondary)),
				))
			}
			if len(previewRows) > 1 {
				docNodes = append(docNodes,
					m.Divider().Key("doc-sched-div"),
					m.VStack(previewRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("doc-sched-list"),
				)
			}
		}
	}

	var docSummary m.Node
	if len(results) > 0 {
		summaryChecks := totalCheckCount
		if summaryChecks == 0 {
			summaryChecks = len(results)
		}
		sepSpan := m.S(" · ", m.NewStyle().FGColor(th.FGSecondary))
		spans := []m.Span{
			m.S(pluralCount(summaryChecks, "check", "checks"), m.NewStyle().FGColor(th.FGSecondary)),
		}
		if failCheckCount == 0 && warnCheckCount == 0 {
			spans = append(spans, sepSpan, m.S("All clear", m.NewStyle().FGColor(th.Success).Bold()))
		} else {
			if failCheckCount > 0 {
				spans = append(spans, sepSpan, m.S(fmt.Sprintf("%d failed", failCheckCount), m.NewStyle().FGColor(th.Error).Bold()))
			}
			if warnCheckCount > 0 {
				spans = append(spans, sepSpan, m.S(fmt.Sprintf("%d warn", warnCheckCount), m.NewStyle().FGColor(th.Warning).Bold()))
			}
		}
		if dismissedCount > 0 {
			spans = append(spans, sepSpan, m.S(fmt.Sprintf("%d dismissed", dismissedCount), m.NewStyle().FGColor(th.FGSecondary)))
		}
		docSummary = m.RichText(m.Props{
			Style: m.NewStyle().NoWrapText().MinW(0).Truncate(),
		}, spans...)
	}

	var docToolbar m.Node
	docToolbarH := 0
	if !docEmpty {
		toolbarItems := []m.Node{keyedNode("doc-toolbar-actions", docActions())}
		actionsW := m.StringWidth("Run Doctor") + 4
		if runMode == "run" {
			actionsW += 2
		}
		if hasFixable || runMode == "fix" {
			actionsW += L.GapInline + m.StringWidth("Run Fix") + 4
			if runMode == "fix" {
				actionsW += 2
			}
		}
		toolbarWidths := []int{actionsW}
		if totalCheckCount > 0 && issueCheckCount > 0 {
			issuesLbl := fmt.Sprintf("Issues (%d)", issueCheckCount)
			allLbl := fmt.Sprintf("All (%d)", totalCheckCount)
			chipsW := (m.StringWidth(issuesLbl) + 2) + L.GapInline + (m.StringWidth(allLbl) + 2)
			toolbarWidths = append(toolbarWidths, chipsW)
			toolbarItems = append(toolbarItems, m.HStack(
				keyedNode("doc-filter-issues", segmentedChip("doc-filter-issues", issuesLbl, m.Color{}, effectiveDocFilter == "issues", func() {
					setDocFilter("issues")
				})),
				keyedNode("doc-filter-all", segmentedChip("doc-filter-all", allLbl, m.Color{}, effectiveDocFilter == "all", func() {
					setDocFilter("all")
				})),
			).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()).Key("doc-toolbar-filter"))
		}
		toolbarLines := settingsWrapRowLines(toolbarWidths, L.GapInline, docContentW)
		docToolbarH = 2*L.PaneY + toolbarLines + max(0, toolbarLines-1)*L.GapWrapY + 1
		docToolbar = m.Box(m.Props{Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Fixed().Col()},
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().Row().
					Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
					GapXY(L.GapInline, L.GapWrapY).WrapItems().
					PadXY(L.PaneX, L.PaneY),
			}, toolbarItems...),
			m.Divider(),
		)
	}

	docAvailH := max(1, winH-6-docToolbarH)
	docPadY := max(1, L.PaneY)
	estDocH := 2*docPadY + max(0, len(docNodes)-1)*L.GapBlock
	if docEmpty {
		estDocH += settingsWrappedLines(docLeadMsg, docContentW) + L.GapBlock + 1
		if offline && docChecks != nil {
			estDocH += L.GapBlock + settingsWrappedLines("Not connected to server.", docContentW)
		}
		if len(scheduledAreaRows) > 0 {
			estDocH += 2
			for _, line := range scheduledAreaRows {
				estDocH += max(1, settingsWrappedLines(line, docContentW))
			}
		}
	} else {
		if offline {
			estDocH += settingsWrappedLines("Not connected to server.", docContentW)
		}
		if running {
			estDocH++
		}
		if !offline && docErr != "" {
			estDocH += settingsWrappedLines("Doctor error: "+docErr, docContentW)
		}
		for _, res := range displayResults {
			findings := res.GetFindings()
			repairs := res.GetRepairs()
			if len(findings) == 0 && len(repairs) == 0 {
				continue
			}
			title := state.CleanText(cmp.Or(res.GetCheck().GetTitle(), res.GetCheck().GetName()))
			cardH := 2 + max(1, settingsWrappedLines(title, docCardContentW))
			for j, f := range findings {
				if j > 0 {
					cardH++
				}
				dismissed := f.GetDismissed()
				fixInput := f.GetFix()
				if dismissed {
					fixInput = ""
				}
				fBodyText, cf := cleanDoctorFindingWithHeading(f.GetText(), f.GetDetail(), fixInput)
				if dismissed {
					fBodyText += " (dismissed)"
				}
				hasRepair := f.GetRef() != "" && !dismissed && f.GetRepairable()
				hasDismiss := f.GetRef() != "" && (dismissed || f.GetStatus() == doctorv1.Status_STATUS_WARN || f.GetStatus() == doctorv1.Status_STATUS_FAIL)
				if wrapDocFindingHdr {
					cardH += max(1, settingsWrappedLines(fBodyText, max(12, docCardContentW-2)))
				} else {
					btnW := 0
					if hasRepair {
						btnW += m.StringWidth("Repair") + 4
					}
					if hasDismiss {
						if btnW > 0 {
							btnW += docActGap
						}
						if dismissed {
							btnW += m.StringWidth("Restore")
						} else {
							btnW += m.StringWidth("Dismiss")
						}
					}
					if btnW > 0 {
						btnW += L.GapInline
					}
					cardH += max(1, settingsWrappedLines(fBodyText, max(12, docCardContentW-2-btnW)))
				}
				if cf.detail != "" {
					cardH += max(1, settingsWrappedLines(cf.detail, max(10, docCardContentW-2)))
				}
				if cf.fix != "" && !dismissed {
					cardH += max(1, settingsWrappedLines("Fix: "+cf.fix, max(10, docCardContentW-2)))
				}
				var navWidths []int
				if !dismissed && len(cf.actions) > 0 {
					for _, act := range cf.actions {
						if (act.kind == "system" && act.target == "doctor") || !docNavActionEnabled(act, p) {
							continue
						}
						navWidths = append(navWidths, m.StringWidth(act.label))
					}
				}
				if wrapDocFindingHdr {
					mergedWidths := make([]int, 0, 2+len(navWidths))
					if hasRepair {
						mergedWidths = append(mergedWidths, m.StringWidth("Repair")+4)
					}
					mergedWidths = append(mergedWidths, navWidths...)
					if hasDismiss {
						if dismissed {
							mergedWidths = append(mergedWidths, m.StringWidth("Restore"))
						} else {
							mergedWidths = append(mergedWidths, m.StringWidth("Dismiss"))
						}
					}
					if len(mergedWidths) > 0 {
						actLines := settingsWrapRowLines(mergedWidths, docActGap, max(10, docCardContentW-2))
						cardH += actLines + max(0, actLines-1)*L.GapWrapY
					}
				} else if len(navWidths) > 0 {
					navLines := settingsWrapRowLines(navWidths, L.GapTextBtn, max(10, docCardContentW-2))
					cardH += navLines + max(0, navLines-1)*L.GapWrapY
				}
			}
			for j, rep := range repairs {
				if j > 0 || len(findings) > 0 {
					cardH++
				}
				msg, _ := formatDoctorRepairMsg(rep)
				cardH += max(1, settingsWrappedLines(msg, max(10, docCardContentW-2)))
			}
			estDocH += cardH
		}
	}
	docScrolls := estDocH > docAvailH

	doctorFocusTarget := func() string {
		if offline {
			return "doc-refresh"
		}
		if running || docBusy {
			if docScrolls {
				return "doc-scroll"
			}
			if totalCheckCount > 0 && issueCheckCount > 0 {
				return "doc-filter-issues"
			}
			return "doc-refresh"
		}
		return "doc-run-btn"
	}

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		lastFocusSeqRef.Current = p.focusSeq
		target := doctorFocusTarget()
		if !offline && target == "doc-run-btn" && (running || docBusy) {
			setPendingDoc("doc-run-btn")
			return nil
		}
		appHandle.SetFocus(target)
		return nil
	}, p.focusSeq, offline, running, docBusy, docScrolls, totalCheckCount, issueCheckCount, uiModalOpen)

	prevDocEmptyRef := m.UseRef(c, docEmpty)
	prevRunModeRef := m.UseRef(c, runMode)
	docModalOpen := uiModalOpen || anyUIModalOpen()
	docModalClosing, docPostModalTick := useSysModalCloseDelay(c, docModalOpen)
	useSysOfflineRefreshFocus(c, offline, docModalOpen || docModalClosing, paneFocusedRef, clickGuard, func() { setPendingDoc("") }, "doc-refresh")
	m.UseLayoutEffect(c, func() m.Cleanup {
		if docModalOpen || docModalClosing {
			return nil
		}
		if resetPendingThisCommit || scopePendingReset {
			prevDocEmptyRef.Current = docEmpty
			prevRunModeRef.Current = runMode
			return nil
		}
		emptyChanged := prevDocEmptyRef.Current != docEmpty
		prevDocEmptyRef.Current = docEmpty
		fixFinished := prevRunModeRef.Current == "fix" && runMode == ""
		prevRunModeRef.Current = runMode

		target := pendingDocFocus
		if target == "" {
			if emptyChanged && paneFocusedRef.Current.Load() {
				target = doctorFocusTarget()
			} else if fixFinished && !hasFixable && paneFocusedRef.Current.Load() {
				target = doctorFocusTarget()
			}
		}
		if target == "" || appHandle.SetFocus == nil {
			return nil
		}
		if offline {
			if pendingDocFocus != "" {
				clickGuard.clearOrigin()
				setPendingDoc("")
			}
			if target == "doc-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("doc-refresh")
			}
			return nil
		}
		if (target == "doc-fix-btn" && !hasFixable && runMode != "fix") ||
			(target == "doc-scroll" && !docScrolls) ||
			(target == "doc-filter-issues" && !(totalCheckCount > 0 && issueCheckCount > 0)) {
			target = doctorFocusTarget()
		}
		if !offline && target == "doc-run-btn" && (docBusy || running) {
			if pendingDocFocus != "doc-run-btn" {
				setPendingDoc("doc-run-btn")
			}
			return nil
		}
		if pendingDocFocus != "" {
			clickGuard.clearOrigin()
			setPendingDoc("")
		}
		appHandle.SetFocus(target)
		return nil
	}, docEmpty, offline, runMode, hasFixable, pendingDocFocus, docBusy, docScrolls, totalCheckCount > 0 && issueCheckCount > 0, uiModalOpen, scopePendingReset, docModalClosing, docPostModalTick)

	var docHdrParts []m.Node
	if offline {
		docHdrParts = append(docHdrParts, keyedNode("doc-hdr-offline", statusTag(th, "Disconnected", th.FGSecondary)))
	} else if docSummary != nil {
		docHdrParts = append(docHdrParts, keyedNode("doc-hdr-summary", docSummary))
	}
	if len(docHdrParts) > 0 {
		docHdrParts = append(docHdrParts, m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()).Key("doc-hdr-sep"))
	}
	docHdrParts = append(docHdrParts, keyedNode("doc-hdr-refresh", refreshBtn("doc-refresh", "Refresh", func() { loadDoctorChecks(true, true) })))
	docHdrRight := m.HStack(docHdrParts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	parts := []m.Node{
		keyedNode("doc-hdr", paneHeader(L, th, paneTitleText(th, "Doctor"), docHdrRight)),
	}
	if docToolbar != nil {
		parts = append(parts, keyedNode("doc-toolbar", docToolbar))
	}
	docScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, docScrollRef, p.profile, profileSwitchSeq, effectiveDocFilter, docState.runSeq)
	parts = append(parts, keyedNode("doc-scroll-wrap-"+effectiveDocFilter, m.ScrollView(m.ScrollViewProps{
		ID:        focusableID("doc-scroll", docScrolls),
		Focusable: docScrolls,
		HandleRef: docScrollRef,
		Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(docNodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, docScrolls)))))

	docScrollRescue := useSysScrollFocusRescue(c, "doc-scroll", docScrolls, func() string {
		return doctorFocusTarget()
	})

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			docScrollRescue.onFocusCapture(ev)
			paneFocusedRef.Current.Store(true)
			if clickGuard.shouldCancelPending(ev, pendingDocFocusRef.Current != "") {
				setPendingDoc("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			docScrollRescue.onBlurCapture(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingDocFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingDoc("")
				}
			}
		},
	}, parts...)
})

// 4. Profiles (ProfileService: List, Create, Rename, Delete, SetOpening + SwitchProfile)
var sysProfilesOnlyComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysProfState struct {
		gen            uint64
		seq            uint64
		actSeq         uint64
		profiles       []*profilev1.Profile
		newName        string
		renaming       string
		renameBuf      string
		pendingRetry   *pendingProfRetry
		loading        bool
		loaded         bool
		rollbackResync bool
		loadErr        string
		action         string
		pendingFocusID string
	}

	profState, updateProfState := m.UseUpdater(c, sysProfState{})
	profiles := profState.profiles
	newName := profState.newName
	setNewName := func(v string) {
		updateProfState(func(prev sysProfState) sysProfState {
			prev.newName = v
			return prev
		})
	}
	renaming := profState.renaming
	renameBuf := profState.renameBuf
	setRenameBuf := func(v string) {
		updateProfState(func(prev sysProfState) sysProfState {
			prev.renameBuf = v
			return prev
		})
	}
	confirmDel, setConfirmDel := m.UseState(c, "")
	pendingRetry := profState.pendingRetry
	loading := profState.loading
	profLoaded := profState.loaded
	profRollbackResync := profState.rollbackResync
	loadErr := profState.loadErr
	profAction := profState.action
	busy := profAction != ""
	pendingFocusID := profState.pendingFocusID
	pendingFocusRef := m.UseRef(c, "")
	pendingFocusRef.Current = pendingFocusID
	localModal := confirmDel != "" || pendingRetry != nil
	offline := p.app.Client() == nil
	profControlsDisabled := busy || offline
	setPendingFocusID := func(id string) {
		updateProfState(func(prev sysProfState) sysProfState {
			prev.pendingFocusID = id
			return prev
		})
	}
	setPendingRetry := func(pr *pendingProfRetry) {
		updateProfState(func(prev sysProfState) sysProfState {
			prev.pendingRetry = pr
			return prev
		})
	}

	genRef := m.UseRef(c, &atomic.Uint64{})
	seqRef := m.UseRef(c, &atomic.Uint64{})
	actSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	clickGuard := useSysClickFocusGuard(c)
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	prevLayoutProfileRef := m.UseRef(c, p.profile)
	prevLayoutProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLayoutLinkRevRef := m.UseRef(c, p.linkRev)
	linkWasFocusedRef := m.UseRef(c, false)
	switchStartNoticeRef := m.UseRef(c, uint64(0))
	switchCancelRef := m.UseRef(c, &streamCancelBox{})
	scopePendingReset := prevProfileRef.Current != p.profile || prevProfileSwitchSeqRef.Current != profileSwitchSeq || prevLinkRevRef.Current != p.linkRev

	latestProfNoticeID := m.UseStoreSelect(c, p.app.Notices, func(list []state.Notice) uint64 {
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Title == "Profile" {
				return list[i].ID
			}
		}
		return 0
	})

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			genRef.Current.Add(1)
			seqRef.Current.Add(1)
			actSeqRef.Current.Add(1)
			switchCancelRef.Current.stop()
		}
	}, m.OnMount)

	hasProfile := func(name string) bool {
		if name == "" {
			return false
		}
		for _, pr := range profiles {
			if pr.GetName() == name {
				return true
			}
		}
		return false
	}
	renamingExists := hasProfile(renaming)

	m.UseEffect(c, func() m.Cleanup {
		if renaming != "" && !renamingExists {
			stale := renaming
			nextFocus := ""
			if paneFocusedRef.Current.Load() && (pendingFocusID == "" || pendingFocusID == "ren-"+stale) {
				if offline {
					nextFocus = "prof-refresh"
				} else {
					nextFocus = "prof-create-input"
				}
			}
			updateProfState(func(prev sysProfState) sysProfState {
				prev.renaming = ""
				prev.renameBuf = ""
				if nextFocus != "" {
					prev.pendingFocusID = nextFocus
				}
				return prev
			})
		}
		return nil
	}, renaming, renamingExists, offline, pendingFocusID)

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || localModal || appHandle.SetFocus == nil {
			return nil
		}
		if p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current {
			return nil
		}
		lastFocusSeqRef.Current = p.focusSeq
		if offline {
			appHandle.SetFocus("prof-refresh")
		} else if renaming != "" && renamingExists {
			appHandle.SetFocus("ren-" + renaming)
		} else {
			appHandle.SetFocus("prof-create-input")
		}
		return nil
	}, p.focusSeq, offline, renaming, renamingExists, uiModalOpen, localModal)

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			if renaming != "" && renamingExists {
				p.onSubContext("form")
			} else {
				p.onSubContext("")
			}
		}
		return nil
	}, renaming != "" && renamingExists)

	m.UseEffect(c, func() m.Cleanup {
		if strings.HasPrefix(profAction, "switch:") && latestProfNoticeID > switchStartNoticeRef.Current {
			switchCancelRef.Current.stop()
			updateProfState(func(prev sysProfState) sysProfState {
				if strings.HasPrefix(prev.action, "switch:") {
					prev.action = ""
				}
				return prev
			})
		}
		return nil
	}, latestProfNoticeID, profAction)

	reloadProfiles := func(notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		cli := p.app.Client()
		if cli == nil {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := genRef.Current.Load()
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen {
						return prev
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					return prev
				})
			}
			if notifyOffline {
				p.app.Notify("error", "Profiles", "Not connected to server.")
			}
			return
		}
		gen := genRef.Current.Load()
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen {
						return prev
					}
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		seq := seqRef.Current.Add(1)
		updateProfState(func(prev sysProfState) sysProfState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.loading = true
			prev.loadErr = ""
			prev.rollbackResync = false
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				if !committed && genRef.Current.Load() == gen && seqRef.Current.Load() == seq {
					if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							updateProfState(func(prev sysProfState) sysProfState {
								if prev.gen != gen || prev.seq != seq {
									return prev
								}
								prev.loading = false
								prev.rollbackResync = true
								return prev
							})
						}
						return
					}
					updateProfState(func(prev sysProfState) sysProfState {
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
						prev.loading = false
						prev.loaded = true
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := profilev1connect.NewProfileServiceClient(cli.Conn()).List(ctx, &profilev1.ListRequest{})
			if genRef.Current.Load() != gen || seqRef.Current.Load() != seq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			if err != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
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
			var nextProfs []*profilev1.Profile
			hasResp := r != nil
			if hasResp {
				nextProfs = r.GetProfiles()
			}
			committed = true
			updateProfState(func(prev sysProfState) sysProfState {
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
					prev.profiles = nextProfs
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
		hadModal := confirmDel != "" || pendingRetry != nil
		wasRenaming := renaming != ""
		isOfflineNow := p.app.Client() == nil
		newGen := genRef.Current.Add(1)
		newSeq := seqRef.Current.Add(1)
		newActSeq := actSeqRef.Current.Add(1)
		switchCancelRef.Current.stop()
		setConfirmDel("")
		resetPendingThisCommit = true
		pendingFocusRef.Current = ""
		clickGuard.clearOrigin()
		nextPendingFocus := ""
		if profileChanged {
			if wasFocused || hadModal {
				if isOfflineNow {
					nextPendingFocus = "prof-refresh"
				} else {
					nextPendingFocus = "prof-create-input"
				}
			}
		} else if linkChanged && (hadModal || (isOfflineNow && wasFocused)) {
			if isOfflineNow {
				nextPendingFocus = "prof-refresh"
			} else if wasFocused || hadModal {
				if renaming != "" && renamingExists {
					nextPendingFocus = "ren-" + renaming
				} else {
					nextPendingFocus = "prof-create-input"
				}
			}
		}
		clearRename := (isOfflineNow && wasRenaming) || profileChanged
		updateProfState(func(prev sysProfState) sysProfState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.actSeq = newActSeq
			next.action = ""
			next.pendingRetry = nil
			next.pendingFocusID = nextPendingFocus
			next.rollbackResync = false
			if clearRename {
				next.renaming = ""
				next.renameBuf = ""
			}
			if profileChanged {
				next.profiles = nil
				next.newName = ""
				next.loadErr = ""
				next.loading = false
				next.loaded = false
			}
			return next
		})
		reloadProfiles(false)
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if (!rollbackChanged && !profRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if !profLoaded || profRollbackResync || (rollbackChanged && loading) {
			reloadProfiles(false)
		}
		return nil
	}, rollbackSeq, profRollbackResync)

	runProf := func(actionKey, title, okMsg, successFocus, errFocus string, clearNewName bool, fn func(context.Context, profilev1connect.ProfileServiceClient) error) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", title, "Not connected to server.")
			return
		}
		if busy {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		updateProfState(func(prev sysProfState) sysProfState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = actionKey
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			mutated := false
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || resync {
						updateProfState(func(prev sysProfState) sysProfState {
							if prev.gen != gen {
								return prev
							}
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if !resync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
									prev.pendingFocusID = cmp.Or(errFocus, "prof-create-input")
								}
							}
							if resync {
								prev.rollbackResync = true
								if mutated && clearNewName {
									prev.newName = ""
								}
								if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
									if mutated {
										prev.pendingFocusID = cmp.Or(successFocus, errFocus, "prof-create-input")
									} else {
										prev.pendingFocusID = cmp.Or(errFocus, "prof-create-input")
									}
								}
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := profilev1connect.NewProfileServiceClient(cli.Conn())
			if err := fn(ctx, svc); err != nil {
				if genRef.Current.Load() != gen {
					return
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedPostMutation = true
					return
				}
				if actSeqRef.Current.Load() != actSeq {
					return
				}
				p.app.Notify("error", title, rewriteSlashFindingText(state.ErrorMessage(err), nil))
				wantFocus := ""
				if errFocus != "" && paneFocusedRef.Current.Load() {
					wantFocus = errFocus
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = cmp.Or(errFocus, "prof-create-input")
							}
						}
						return prev
					}
					prev.action = ""
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				return
			}
			mutated = true
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if actSeqRef.Current.Load() != actSeq {
				return
			}
			if okMsg != "" {
				p.app.Notify("success", title, okMsg)
			}
			rseq := seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			listResp, lerr := svc.List(lctx, &profilev1.ListRequest{})
			lcancel()
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if actSeqRef.Current.Load() != actSeq {
				return
			}
			wantFocus := ""
			if successFocus != "" && paneFocusedRef.Current.Load() {
				wantFocus = successFocus
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if clearNewName {
								prev.newName = ""
							}
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = cmp.Or(successFocus, errFocus, "prof-create-input")
							}
						}
						return prev
					}
					prev.action = ""
					if clearNewName {
						prev.newName = ""
					}
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				return
			}
			if lerr == nil && listResp != nil {
				nextProfs := listResp.GetProfiles()
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if clearNewName {
								prev.newName = ""
							}
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = cmp.Or(successFocus, errFocus, "prof-create-input")
							}
						}
						return prev
					}
					prev.action = ""
					if clearNewName {
						prev.newName = ""
					}
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.loadErr = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						prev.profiles = nextProfs
					}
					return prev
				})
			} else {
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if clearNewName {
								prev.newName = ""
							}
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = cmp.Or(successFocus, errFocus, "prof-create-input")
							}
						}
						return prev
					}
					prev.action = ""
					if clearNewName {
						prev.newName = ""
					}
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reloadProfiles(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateProfState(func(prev sysProfState) sysProfState {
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

	trimmedNew := strings.TrimSpace(newName)
	createProfile := func(v string) {
		if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return
		}
		n := strings.TrimSpace(v)
		if n == "" {
			return
		}
		if p.app.Client() == nil {
			p.app.Notify("error", "Profile", "Not connected to server.")
			return
		}
		if busy {
			return
		}
		paneFocusedRef.Current.Store(true)
		runProf("create", "Profile", "Created "+n+".", "prof-create-input", "prof-create-input", true, func(ctx context.Context, svc profilev1connect.ProfileServiceClient) error {
			_, err := svc.Create(ctx, &profilev1.CreateRequest{Name: n})
			return err
		})
	}

	doRenameProfile := func(oldName, target string, others bool) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Rename", "Not connected to server.")
			return
		}
		if busy || oldName == "" || target == "" {
			return
		}
		paneFocusedRef.Current.Store(true)
		isDefault := false
		for _, pr := range profiles {
			if pr.GetName() == oldName && pr.GetDefault() {
				isDefault = true
				break
			}
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		updateProfState(func(prev sysProfState) sysProfState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "rename:" + oldName
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			renamed := false
			renamedFocus := "prof-create-input"
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || resync {
						updateProfState(func(prev sysProfState) sysProfState {
							if prev.gen != gen {
								return prev
							}
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if !resync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
									prev.pendingFocusID = "ren-" + oldName
								}
							}
							if resync {
								prev.rollbackResync = true
								if renamed {
									prev.renaming = ""
									prev.renameBuf = ""
									if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
										prev.pendingFocusID = renamedFocus
									}
								} else if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
									prev.pendingFocusID = "ren-" + oldName
								}
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := profilev1connect.NewProfileServiceClient(cli.Conn())
			resp, err := svc.Rename(ctx, &profilev1.RenameRequest{
				Old:    oldName,
				New:    target,
				Others: others,
			})
			if err == nil && (resp == nil || resp.GetWindows() == 0 || others) {
				renamed = true
				fn := target
				if resp != nil && resp.GetName() != "" {
					fn = resp.GetName()
				}
				if isDefault {
					fn = oldName
				}
				renamedFocus = "prof-ren-" + fn
			}
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if actSeqRef.Current.Load() != actSeq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Rename", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				wantFocus := ""
				if paneFocusedRef.Current.Load() && actSeqRef.Current.Load() == actSeq {
					wantFocus = "ren-" + oldName
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "ren-" + oldName
							}
						}
						return prev
					}
					prev.action = ""
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				return
			}
			if resp != nil && resp.GetWindows() > 0 && !others {
				retry := &pendingProfRetry{
					kind:    "rename",
					oldName: oldName,
					newName: target,
					windows: resp.GetWindows(),
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "ren-" + oldName
							}
						}
						return prev
					}
					prev.action = ""
					prev.pendingRetry = retry
					return prev
				})
				return
			}
			finalName := target
			if resp != nil && resp.GetName() != "" {
				finalName = resp.GetName()
			}
			focusName := finalName
			if isDefault {
				focusName = oldName
			}
			if resp != nil && len(resp.GetFailed()) > 0 {
				p.app.Notify("warning", "Rename", "Renamed to "+finalName+", with unfinished cleanup: "+rewriteSlashFindingText(strings.Join(resp.GetFailed(), "; "), nil))
			} else {
				p.app.Notify("success", "Rename", "Renamed to "+finalName+".")
			}
			rseq := seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			listResp, lerr := svc.List(lctx, &profilev1.ListRequest{})
			lcancel()
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if actSeqRef.Current.Load() != actSeq {
				return
			}
			if seqRef.Current.Load() != rseq {
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "prof-create-input"
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							prev.renaming = ""
							prev.renameBuf = ""
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = renamedFocus
							}
						}
						return prev
					}
					prev.action = ""
					prev.renaming = ""
					prev.renameBuf = ""
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				return
			}
			if lerr == nil && listResp != nil {
				nextProfs := listResp.GetProfiles()
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "prof-ren-" + focusName
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							prev.renaming = ""
							prev.renameBuf = ""
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = renamedFocus
							}
						}
						return prev
					}
					prev.action = ""
					prev.renaming = ""
					prev.renameBuf = ""
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.loadErr = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						prev.profiles = nextProfs
					}
					return prev
				})
			} else {
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "prof-create-input"
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							prev.renaming = ""
							prev.renameBuf = ""
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = renamedFocus
							}
						}
						return prev
					}
					prev.action = ""
					prev.renaming = ""
					prev.renameBuf = ""
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reloadProfiles(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateProfState(func(prev sysProfState) sysProfState {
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

	doDeleteProfile := func(target string, others bool) {
		if scopePendingReset {
			return
		}
		reqSwitchSeq := profileSwitchSeq
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Delete profile", "Not connected to server.")
			return
		}
		if busy || target == "" {
			return
		}
		gen := genRef.Current.Load()
		actSeq := actSeqRef.Current.Add(1)
		updateProfState(func(prev sysProfState) sysProfState {
			if prev.gen != gen {
				return prev
			}
			prev.actSeq = actSeq
			prev.action = "delete:" + target
			return prev
		})
		go func() {
			committed := false
			abortedPostMutation := false
			deleted := false
			defer func() {
				if !committed && genRef.Current.Load() == gen {
					actMatch := actSeqRef.Current.Load() == actSeq
					resync := abortedPostMutation && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq)
					if actMatch || resync {
						updateProfState(func(prev sysProfState) sysProfState {
							if prev.gen != gen {
								return prev
							}
							if actMatch && prev.actSeq == actSeq {
								prev.action = ""
								if !resync && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) && paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
									prev.pendingFocusID = "prof-create-input"
								}
							}
							if resync {
								prev.rollbackResync = true
								if deleted && prev.renaming == target {
									prev.renaming = ""
									prev.renameBuf = ""
								}
								if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
									prev.pendingFocusID = "prof-create-input"
								}
							}
							return prev
						})
					}
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) || genRef.Current.Load() != gen || actSeqRef.Current.Load() != actSeq {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := profilev1connect.NewProfileServiceClient(cli.Conn())
			resp, err := svc.Delete(ctx, &profilev1.DeleteRequest{
				Name:   target,
				Others: others,
			})
			if err == nil && (resp == nil || ((resp.GetWindows() == 0 || others) && state.CleanText(resp.GetFailure()) == "")) {
				deleted = true
			}
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if actSeqRef.Current.Load() != actSeq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Delete profile", rewriteSlashFindingText(state.ErrorMessage(err), nil))
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "prof-create-input"
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "prof-create-input"
							}
						}
						return prev
					}
					prev.action = ""
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				return
			}
			if resp != nil && resp.GetWindows() > 0 && !others {
				retry := &pendingProfRetry{
					kind:    "delete",
					oldName: target,
					windows: resp.GetWindows(),
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "prof-create-input"
							}
						}
						return prev
					}
					prev.action = ""
					prev.pendingRetry = retry
					return prev
				})
				return
			}
			if resp != nil && state.CleanText(resp.GetFailure()) != "" {
				p.app.Notify("error", "Delete profile", rewriteSlashFindingText(resp.GetFailure(), nil))
				wantFocus := ""
				if paneFocusedRef.Current.Load() {
					wantFocus = "prof-create-input"
				}
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "prof-create-input"
							}
						}
						return prev
					}
					prev.action = ""
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reloadProfiles(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateProfState(func(prev sysProfState) sysProfState {
						if prev.gen != gen || !sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							return prev
						}
						prev.rollbackResync = true
						return prev
					})
				}
				return
			}
			if resp != nil && len(resp.GetFailed()) > 0 {
				p.app.Notify("warning", "Delete profile", "Deleted "+target+", with unfinished cleanup: "+rewriteSlashFindingText(strings.Join(resp.GetFailed(), "; "), nil))
			} else {
				p.app.Notify("success", "Delete profile", "Deleted "+target+".")
			}
			rseq := seqRef.Current.Add(1)
			lctx, lcancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			listResp, lerr := svc.List(lctx, &profilev1.ListRequest{})
			lcancel()
			if genRef.Current.Load() != gen {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedPostMutation = true
				return
			}
			if actSeqRef.Current.Load() != actSeq {
				return
			}
			wantFocus := ""
			if paneFocusedRef.Current.Load() {
				wantFocus = "prof-create-input"
			}
			if seqRef.Current.Load() != rseq {
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.renaming == target {
								prev.renaming = ""
								prev.renameBuf = ""
							}
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "prof-create-input"
							}
						}
						return prev
					}
					prev.action = ""
					if prev.renaming == target {
						prev.renaming = ""
						prev.renameBuf = ""
					}
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				return
			}
			if lerr == nil && listResp != nil {
				nextProfs := listResp.GetProfiles()
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.renaming == target {
								prev.renaming = ""
								prev.renameBuf = ""
							}
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "prof-create-input"
							}
						}
						return prev
					}
					prev.action = ""
					if prev.renaming == target {
						prev.renaming = ""
						prev.renameBuf = ""
					}
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					if prev.seq <= rseq {
						prev.seq = rseq
						prev.loadErr = ""
						prev.loading = false
						prev.loaded = true
						prev.rollbackResync = false
						prev.profiles = nextProfs
					}
					return prev
				})
			} else {
				committed = true
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen || prev.actSeq != actSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.action = ""
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
							if prev.renaming == target {
								prev.renaming = ""
								prev.renameBuf = ""
							}
							if paneFocusedRef.Current.Load() && prev.pendingFocusID == "" {
								prev.pendingFocusID = "prof-create-input"
							}
						}
						return prev
					}
					prev.action = ""
					if prev.renaming == target {
						prev.renaming = ""
						prev.renameBuf = ""
					}
					if wantFocus != "" {
						prev.pendingFocusID = wantFocus
					}
					return prev
				})
				if sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					reloadProfiles(false)
				} else if genRef.Current.Load() == gen && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					updateProfState(func(prev sysProfState) sysProfState {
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

	m.UseKey(c, func(ev *m.KeyEvent) {
		if ev.PropagationStopped() || ev.DefaultPrevented() || anyUIModalOpen() || confirmDel != "" || pendingRetry != nil {
			return
		}
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone && renaming != "" {
			ev.StopPropagation()
			ev.PreventDefault()
			if busy {
				return
			}
			renTarget := renaming
			wantFocus := ""
			if paneFocusedRef.Current.Load() {
				wantFocus = "prof-ren-" + renTarget
			}
			updateProfState(func(prev sysProfState) sysProfState {
				prev.renaming = ""
				prev.renameBuf = ""
				if wantFocus != "" {
					prev.pendingFocusID = wantFocus
				}
				return prev
			})
		}
	})

	pendingRenameFound := false
	pendingDeleteFound := false
	pendingOpenFound := false
	pendingOpenProfileFound := false
	pendingRenInputFound := false
	if strings.HasPrefix(pendingFocusID, "prof-ren-") {
		wantName := strings.TrimPrefix(pendingFocusID, "prof-ren-")
		pendingRenameFound = hasProfile(wantName)
	} else if strings.HasPrefix(pendingFocusID, "prof-del-") {
		wantName := strings.TrimPrefix(pendingFocusID, "prof-del-")
		for _, pr := range profiles {
			if pr.GetName() == wantName && !pr.GetDefault() && !pr.GetActive() {
				pendingDeleteFound = true
				break
			}
		}
	} else if strings.HasPrefix(pendingFocusID, "prof-open-") {
		wantName := strings.TrimPrefix(pendingFocusID, "prof-open-")
		for _, pr := range profiles {
			if pr.GetName() == wantName {
				pendingOpenProfileFound = true
				if !pr.GetSticky() && rewriteSlashFindingText(pr.GetUnusable(), nil) == "" {
					pendingOpenFound = true
				}
				break
			}
		}
	} else if strings.HasPrefix(pendingFocusID, "ren-") {
		wantName := strings.TrimPrefix(pendingFocusID, "ren-")
		pendingRenInputFound = hasProfile(wantName)
	}

	profModalOpen := uiModalOpen || anyUIModalOpen() || localModal
	profModalClosing, profPostModalTick := useSysModalCloseDelay(c, profModalOpen)
	useSysOfflineRefreshFocus(c, offline, profModalOpen || profModalClosing, paneFocusedRef, clickGuard, func() { setPendingFocusID("") }, "prof-refresh")
	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || profModalOpen || profModalClosing || pendingFocusID == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingFocusID
		if offline {
			clickGuard.clearOrigin()
			setPendingFocusID("")
			if target == "prof-refresh" || paneFocusedRef.Current.Load() {
				appHandle.SetFocus("prof-refresh")
			}
			return nil
		}
		if profRollbackResync || loading {
			return nil
		}
		if strings.HasPrefix(target, "prof-ren-") {
			if busy {
				return nil
			}
			if !pendingRenameFound {
				target = "prof-create-input"
			}
		} else if strings.HasPrefix(target, "prof-del-") {
			if busy {
				return nil
			}
			if !pendingDeleteFound {
				target = "prof-create-input"
			}
		} else if strings.HasPrefix(target, "prof-open-") {
			if busy {
				return nil
			}
			if !pendingOpenFound {
				if pendingOpenProfileFound {
					target = "prof-ren-" + strings.TrimPrefix(target, "prof-open-")
				} else {
					target = "prof-create-input"
				}
			}
		} else if strings.HasPrefix(target, "ren-") {
			wantName := strings.TrimPrefix(target, "ren-")
			if renaming != wantName || !pendingRenInputFound {
				target = "prof-create-input"
			}
		}
		clickGuard.clearOrigin()
		setPendingFocusID("")
		appHandle.SetFocus(target)
		return nil
	}, pendingFocusID, offline, renaming, pendingRenameFound, pendingDeleteFound, pendingOpenFound, pendingOpenProfileFound, pendingRenInputFound, loading, profRollbackResync, busy, uiModalOpen, localModal, scopePendingReset, profModalClosing, profPostModalTick)

	effW := sysEffectiveW(p.paneW, win.W)
	profContentW := sysEditorialContentW(L, effW)
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	availH := max(1, winH-6)
	padY := max(1, L.PaneY)
	narrowCard := profContentW < profCardInnerBreak
	narrowCreate := profContentW < 42

	createDisabled := profControlsDisabled || trimmedNew == ""
	createVariant, createRole := m.ButtonSolid, m.RolePrimary
	if createDisabled {
		createVariant, createRole = m.ButtonFlat, m.RoleDefault
	}
	createInputStyle := formInputStyle(th).Grow(1).MinW(0)
	if narrowCreate {
		createInputStyle = formInputStyle(th).WPct(100)
	}
	createInput := m.Input(m.InputProps{
		ID:          "prof-create-input",
		Value:       &newName,
		ReadOnly:    profControlsDisabled,
		Placeholder: "New profile name…",
		Rounded:     m.RadiusNone,
		OnChange: func(v string) {
			if profControlsDisabled {
				return
			}
			setNewName(v)
		},
		OnSubmit: createProfile,
		Style:    createInputStyle,
	})
	createBtn := uiBtnLoading("prof-create-btn", "Create Profile", createVariant, createRole, createDisabled, profAction == "create", func() {
		if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return
		}
		clickGuard.markClickOrigin("prof-create-btn")
		createProfile(newName)
	})
	var createRow m.Node
	if narrowCreate {
		createRow = editorialSection(L, microLabel(th, "New Profile"),
			m.VStack(createInput, createBtn).Gap(1).Style(m.NewStyle().WPct(100)),
		)
	} else {
		createRow = editorialSection(L, microLabel(th, "New Profile"),
			m.HStack(createInput, createBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)
	}

	estProfH := 2*padY + 6
	if narrowCreate {
		estProfH += 2
	}

	profInitialPending := !offline && !profLoaded && len(profiles) == 0 && loadErr == ""
	profPending := loading || profInitialPending

	var profSectionRows []m.Node
	if offline && len(profiles) > 0 {
		offMsg := "Not connected to server."
		profSectionRows = append(profSectionRows, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("prof-offline"))
		estProfH += settingsWrappedLines(offMsg, profContentW)
	}
	if !offline && loadErr != "" {
		msg := "Failed to load profiles: " + loadErr
		profSectionRows = append(profSectionRows, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("prof-err"))
		estProfH += settingsWrappedLines(msg, profContentW)
	}
	if profPending && len(profiles) == 0 {
		profSectionRows = append(profSectionRows, m.Spinner(m.SpinnerProps{Label: "Loading profiles…"}).Key("prof-loading"))
		estProfH++
	} else if offline && len(profiles) == 0 {
		offMsg := "Not connected to server."
		profSectionRows = append(profSectionRows, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("prof-offline-empty"))
		estProfH += settingsWrappedLines(offMsg, profContentW)
	} else if !profPending && loadErr == "" && len(profiles) == 0 {
		profSectionRows = append(profSectionRows, m.Text("No profiles", m.NewStyle().FGColor(th.FGSecondary)).Key("prof-empty"))
		estProfH++
	}

	for idx, pr := range profiles {
		prof := pr
		name := prof.GetName()
		dispName := cmp.Or(prof.GetDisplayName(), name)
		unusable := rewriteSlashFindingText(prof.GetUnusable(), nil)
		badges := []m.Node{
			m.Text(dispName, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()),
		}
		if prof.GetActive() {
			badges = append(badges,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				statusTag(th, "Active", th.Success),
			)
		}
		if prof.GetSticky() {
			badges = append(badges,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				statusTag(th, "Startup", th.FGSecondary),
			)
		}
		if unusable != "" {
			badges = append(badges,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				statusTag(th, "Unusable", th.Error),
			)
		}

		var metaParts []string
		if prof.GetDefault() {
			metaParts = append(metaParts, "Built-in")
		}
		if prof.GetModel() != "" {
			if prov := state.CleanText(prof.GetProvider()); prov != "" {
				metaParts = append(metaParts, fmt.Sprintf("%s (%s)", prof.GetModel(), prov))
			} else {
				metaParts = append(metaParts, prof.GetModel())
			}
		} else {
			metaParts = append(metaParts, "No primary model")
		}
		if prof.GetSkills() > 0 {
			metaParts = append(metaParts, pluralCount(int(prof.GetSkills()), "skill", "skills"))
		}

		var acts []m.Node
		var actWidths []int
		if !prof.GetActive() {
			swKey := "switch:" + name
			swLoading := profAction == swKey && unusable == ""
			swW := m.StringWidth("Switch") + 4
			if swLoading {
				swW += 2
			}
			actWidths = append(actWidths, swW)
			acts = append(acts, keyedNode("sw", uiBtnLoading("prof-sw-"+name, "Switch", m.ButtonFlat, m.RolePrimary, profControlsDisabled || unusable != "", swLoading, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				if p.app.Client() == nil {
					p.app.Notify("error", "Profile", "Not connected to server.")
					return
				}
				if busy || unusable != "" {
					return
				}
				gen := genRef.Current.Load()
				actSeq := actSeqRef.Current.Add(1)
				switchStartNoticeRef.Current = latestProfNoticeID
				updateProfState(func(prev sysProfState) sysProfState {
					if prev.gen != gen {
						return prev
					}
					prev.actSeq = actSeq
					prev.action = swKey
					return prev
				})
				swCtx, swCancel := context.WithCancel(p.app.Context())
				switchCancelRef.Current.replace(swCancel)
				go func() {
					t := time.NewTimer(16 * time.Second)
					defer t.Stop()
					select {
					case <-swCtx.Done():
					case <-t.C:
						if actSeqRef.Current.Load() == actSeq {
							updateProfState(func(prev sysProfState) sysProfState {
								if prev.gen != gen || prev.actSeq != actSeq {
									return prev
								}
								prev.action = ""
								return prev
							})
						}
					}
				}()
				p.app.SwitchProfile(name)
			})))
		}
		if !prof.GetSticky() {
			openKey := "open:" + name
			openLoading := profAction == openKey && unusable == ""
			openW := m.StringWidth("Startup")
			if openLoading {
				openW += 2
			}
			actWidths = append(actWidths, openW)
			acts = append(acts, keyedNode("open", uiBtnLoading("prof-open-"+name, "Startup", m.ButtonText, m.RoleDefault, profControlsDisabled || unusable != "", openLoading, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				clickGuard.markClickOrigin("prof-open-" + name)
				paneFocusedRef.Current.Store(true)
				runProf(openKey, "Profile", "Startup profile set to "+name+".", "prof-ren-"+name, "prof-open-"+name, false, func(ctx context.Context, svc profilev1connect.ProfileServiceClient) error {
					_, err := svc.SetOpening(ctx, &profilev1.SetOpeningRequest{Name: name})
					return err
				})
			})))
		}
		actWidths = append(actWidths, m.StringWidth("Rename")+4)
		acts = append(acts, keyedNode("ren", uiBtn("prof-ren-"+name, "Rename", m.ButtonFlat, m.RoleDefault, profControlsDisabled, func() {
			if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
				return
			}
			if p.app.Client() == nil {
				p.app.Notify("error", "Rename", "Not connected to server.")
				return
			}
			clickGuard.markClickOrigin("prof-ren-" + name)
			updateProfState(func(prev sysProfState) sysProfState {
				prev.renaming = name
				prev.renameBuf = dispName
				prev.pendingFocusID = "ren-" + name
				return prev
			})
		})))
		if !prof.GetDefault() && !prof.GetActive() {
			delLoading := profAction == "delete:"+name
			delW := m.StringWidth("Delete")
			if delLoading {
				delW += 2
			}
			actWidths = append(actWidths, delW)
			acts = append(acts, keyedNode("del", uiBtnLoading("prof-del-"+name, "Delete", m.ButtonText, m.RoleDanger, profControlsDisabled, delLoading, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				if p.app.Client() == nil {
					p.app.Notify("error", "Delete profile", "Not connected to server.")
					return
				}
				setConfirmDel(name)
			})))
		}

		summaryStack := m.VStack(
			m.HStack(badges...).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).GapXY(1, 0).WrapItems()),
			m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		).Gap(0)
		var headerRow m.Node
		rowH := 2
		if narrowCard {
			actLines := settingsWrapRowLines(actWidths, L.GapInline, profContentW)
			rowH = 2 + L.GapBlock + actLines + max(0, actLines-1)*L.GapWrapY
			headerRow = m.VStack(
				summaryStack.Style(m.NewStyle().WPct(100)),
				wrapActionRow(L, acts...),
			).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		} else {
			headerRow = m.HStack(
				summaryStack.Style(m.NewStyle().Grow(1).MinW(0)),
				m.HStack(acts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		}
		itemRows := []m.Node{keyedNode("hdr", headerRow)}
		if unusable != "" {
			itemRows = append(itemRows, m.Text(unusable, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("unusable"))
			rowH += settingsWrappedLines(unusable, profContentW)
		}
		if desc := state.CleanText(prof.GetDescription()); desc != "" {
			itemRows = append(itemRows, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("desc"))
			rowH += settingsWrappedLines(desc, profContentW)
		}
		if renaming == name {
			saveRename := func(v string) {
				target := strings.TrimSpace(v)
				if target == "" || busy {
					return
				}
				doRenameProfile(name, target, false)
			}
			cancelRename := func() {
				updateProfState(func(prev sysProfState) sysProfState {
					prev.renaming = ""
					prev.renameBuf = ""
					prev.pendingFocusID = "prof-ren-" + name
					return prev
				})
			}
			renCancelOnEsc := func(ev *m.KeyEvent) {
				if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
					ev.StopPropagation()
					ev.PreventDefault()
					if busy {
						return
					}
					cancelRename()
				}
			}
			saveDisabled := profControlsDisabled || strings.TrimSpace(renameBuf) == ""
			saveVariant, saveRole := m.ButtonSolid, m.RolePrimary
			if saveDisabled {
				saveVariant, saveRole = m.ButtonFlat, m.RoleDefault
			}
			renInputStyle := formInputStyle(th).Grow(1).MinW(0)
			if narrowCard {
				renInputStyle = formInputStyle(th).WPct(100)
			}
			renInput := m.Input(m.InputProps{
				ID: "ren-" + name, Value: &renameBuf, ReadOnly: profControlsDisabled, Rounded: m.RadiusNone,
				OnChange: func(v string) {
					if profControlsDisabled {
						return
					}
					setRenameBuf(v)
				}, OnSubmit: saveRename,
				OnKeyDown: renCancelOnEsc,
				Style:     renInputStyle,
			})
			renSaveBtn := uiBtnLoading("ren-save-"+name, "Save", saveVariant, saveRole, saveDisabled, profAction == "rename:"+name && strings.TrimSpace(renameBuf) != "", func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					return
				}
				clickGuard.markClickOrigin("ren-save-" + name)
				saveRename(renameBuf)
			})
			renCancelBtn := uiBtn("ren-cancel-"+name, "Cancel", m.ButtonText, m.RoleDefault, busy, func() {
				clickGuard.markClickOrigin("ren-cancel-" + name)
				cancelRename()
			})
			var renRow m.Node
			if narrowCard {
				renRow = m.VStack(
					renInput,
					m.HStack(renSaveBtn, renCancelBtn).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter)),
				).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
				rowH += 2 + L.GapBlock
			} else {
				renRow = m.HStack(renInput, renSaveBtn, renCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
				rowH++
			}
			itemRows = append(itemRows, m.Box(m.Props{
				Key:       "ren",
				Style:     m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
				OnKeyDown: renCancelOnEsc,
			}, renRow))
			rowH++
		}

		if idx > 0 {
			profSectionRows = append(profSectionRows, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadXY(0, 1)}, m.Divider()).Key("prof-div-"+name))
			estProfH += 3
		}
		estProfH += rowH
		profSectionRows = append(profSectionRows, keyedNode("prof-card-"+name, m.VStack(itemRows...).Gap(0).Style(m.NewStyle().WPct(100))))
	}

	profNodes := []m.Node{
		createRow,
		m.Divider(),
		editorialSection(L, microLabel(th, "Profiles"), profSectionRows...),
	}
	estProfH += max(0, len(profNodes)-1) * L.GapBlock
	profScrolls := estProfH > availH

	var delModal m.Node
	if confirmDel != "" {
		target := confirmDel
		closeDel := func() {
			paneFocusedRef.Current.Store(true)
			setPendingFocusID("prof-del-" + target)
			setConfirmDel("")
		}
		delModalW, delHint := confirmModalMetrics(L, win.W, "Cancel", "Delete")
		delFooter := modalFooter(L, th, delHint,
			uiBtnAutoFocus("prof-del-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeDel),
			uiBtn("prof-del-confirm", "Delete", m.ButtonSolid, m.RoleDanger, false, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setConfirmDel("")
					return
				}
				paneFocusedRef.Current.Store(true)
				setConfirmDel("")
				doDeleteProfile(target, false)
			}),
		)
		delModal = keyedNode("prof-del-modal", uiModal(
			true,
			"Delete profile "+target+"?",
			"",
			delModalW,
			win.W,
			win.H,
			delFooter,
			closeDel,
			m.Text("This deletes the profile folder and its settings permanently.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		))
	}

	var retryModal m.Node
	if pendingRetry != nil {
		pr := *pendingRetry
		title := "Confirm profile action"
		bodyMsg := fmt.Sprintf("%s currently hold %s open.", pluralCount(int(pr.windows), "other window", "other windows"), pr.oldName)
		actionLbl := "Continue"
		actionRole := m.RoleWarning
		if pr.kind == "rename" {
			title = "Rename " + pr.oldName + " while open?"
			bodyMsg += " Confirm to move those windows to " + pr.newName + " and rename the profile."
			actionLbl = "Move Windows and Rename"
		} else {
			title = "Delete " + pr.oldName + " while open?"
			bodyMsg += " Confirm to move those windows to the default profile and delete " + pr.oldName + "."
			actionLbl = "Move Windows and Delete"
			actionRole = m.RoleDanger
		}
		closeRetry := func() {
			opener := "prof-create-input"
			if pr.kind == "rename" {
				if renaming == pr.oldName {
					opener = "ren-" + pr.oldName
				} else {
					opener = "prof-ren-" + pr.oldName
				}
			} else if pr.kind == "delete" {
				opener = "prof-del-" + pr.oldName
			}
			paneFocusedRef.Current.Store(true)
			updateProfState(func(prev sysProfState) sysProfState {
				prev.pendingFocusID = opener
				prev.pendingRetry = nil
				return prev
			})
		}
		retryModalW, retryHint := confirmModalMetrics(L, win.W, "Cancel", actionLbl)
		retryFooter := modalFooter(L, th, retryHint,
			uiBtnAutoFocus("prof-retry-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeRetry),
			uiBtn("prof-retry-confirm", actionLbl, m.ButtonSolid, actionRole, false, func() {
				if scopePendingReset || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
					setPendingRetry(nil)
					return
				}
				paneFocusedRef.Current.Store(true)
				setPendingRetry(nil)
				if pr.kind == "rename" {
					doRenameProfile(pr.oldName, pr.newName, true)
				} else {
					doDeleteProfile(pr.oldName, true)
				}
			}),
		)
		retryModal = keyedNode("prof-retry-modal", uiModal(
			true,
			title,
			"",
			retryModalW,
			win.W,
			win.H,
			retryFooter,
			closeRetry,
			m.Text(bodyMsg, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		))
	}

	profHdrRight := refreshBtn("prof-refresh", "Refresh", func() { reloadProfiles(true) })
	if offline {
		profHdrRight = m.HStack(
			statusTag(th, "Disconnected", th.FGSecondary),
			m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
			profHdrRight,
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	profScrollRef := m.UseRef[*m.ScrollHandle](c, nil)
	useSysScrollReset(c, profScrollRef, p.profile, profileSwitchSeq)
	profScrollRescue := useSysScrollFocusRescue(c, "profiles-scroll", profScrolls, func() string {
		if offline {
			return "prof-refresh"
		}
		return "prof-create-input"
	})

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)},
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				profScrollRescue.onFocusCapture(ev)
				paneFocusedRef.Current.Store(true)
				if clickGuard.shouldCancelPending(ev, pendingFocusRef.Current != "") {
					setPendingFocusID("")
				}
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				profScrollRescue.onBlurCapture(ev)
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
			paneHeader(L, th, paneTitleText(th, "Profiles"), profHdrRight),
			m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("profiles-scroll", profScrolls),
				Focusable: profScrolls,
				HandleRef: profScrollRef,
				Style:     m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, m.VStack(profNodes...).Gap(L.GapBlock).Style(sysEditorialPad(L, profScrolls))),
		),
		delModal,
		retryModal,
	)
})

// 5. Logs (LogsService: Files, Read, Follow)
var sysLogsComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	clip := m.UseClipboard(c)
	uiModalOpen := useAnyUIModalOpen(c)
	profileSwitchSeq := useSysProfileSwitchSeq(c, p.app)
	rollbackSeq := useSysSwitchRollbackSeq(c, p.app)
	L := p.layout

	type sysLogsState struct {
		gen                  uint64
		seq                  uint64
		streamSeq            uint64
		profileGen           uint64
		searchSeq            uint64
		tailJumpSeq          uint64
		files                []*logsv1.File
		selectedLog          string
		levelFilter          string
		lines                []string
		searchQuery          string
		sel                  int
		follow               bool
		liveStream           bool
		streamActive         bool
		streamStatus         string
		streamErr            string
		loading              bool
		loaded               bool
		rollbackResync       bool
		streamRollbackResync bool
		err                  string
		pendingFocus         string
	}

	logsState, updateLogsState := m.UseUpdater(c, sysLogsState{follow: true})
	logFiles := logsState.files
	selectedLog := logsState.selectedLog
	levelFilter := logsState.levelFilter
	logLines := logsState.lines
	logFilter, setLogFilter := m.UseState(c, "")
	searchQuery := logsState.searchQuery
	logSel := logsState.sel
	logFollow := logsState.follow
	tailJumpSeq := logsState.tailJumpSeq
	liveStream := logsState.liveStream
	streamActive := logsState.streamActive
	streamStatus := logsState.streamStatus
	streamErr := logsState.streamErr
	logsLoading := logsState.loading
	logsLoaded := logsState.loaded
	logsRollbackResync := logsState.rollbackResync
	streamRollbackResync := logsState.streamRollbackResync
	logsErr := logsState.err
	pendingLogsFocus := logsState.pendingFocus
	pendingLogsFocusRef := m.UseRef(c, "")
	pendingLogsFocusRef.Current = pendingLogsFocus
	setPendingLogsFocus := func(id string) {
		updateLogsState(func(prev sysLogsState) sysLogsState {
			prev.pendingFocus = id
			return prev
		})
	}
	logsFilterFocused, setLogsFilterFocused := m.UseState(c, false)
	offline := p.app.Client() == nil

	selectedLogRef := m.UseRef(c, &atomic.Value{})
	selectedLogRef.Current.Store(selectedLog)
	levelRef := m.UseRef(c, &atomic.Value{})
	levelRef.Current.Store(levelFilter)
	searchRef := m.UseRef(c, &atomic.Value{})
	searchRef.Current.Store(searchQuery)
	logGenRef := m.UseRef(c, &atomic.Uint64{})
	logSeqRef := m.UseRef(c, &atomic.Uint64{})
	streamSeqRef := m.UseRef(c, &atomic.Uint64{})
	logProfileGenRef := m.UseRef(c, &atomic.Uint64{})
	searchSeqRef := m.UseRef(c, &atomic.Uint64{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusPromRef := m.UseRef(c, &sysFocusPromoter{})
	clickGuard := useSysClickFocusGuard(c)
	logsFilterFocusedRef := m.UseRef(c, false)
	logsListFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusedTopIDRef := m.UseRef(c, "")
	hasFilteredLogsRef := m.UseRef(c, false)
	prevLogsProfileRef := m.UseRef(c, p.profile)
	prevLogsProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLogsLinkRevRef := m.UseRef(c, p.linkRev)
	scopePendingReset := prevLogsProfileRef.Current != p.profile || prevLogsProfileSwitchSeqRef.Current != profileSwitchSeq || prevLogsLinkRevRef.Current != p.linkRev
	prevLayoutLogsProfileRef := m.UseRef(c, p.profile)
	prevLayoutLogsProfileSwitchSeqRef := m.UseRef(c, profileSwitchSeq)
	prevLayoutLogsLinkRevRef := m.UseRef(c, p.linkRev)
	type logsLinkFocusSnap struct {
		wasFocused bool
		wasTopID   string
	}
	logsLinkFocusSnapRef := m.UseRef(c, logsLinkFocusSnap{})
	skipSearchReloadRef := m.UseRef(c, false)
	followCancelRef := m.UseRef(c, &streamCancelBox{})
	searchDebounceCancelRef := m.UseRef(c, &streamCancelBox{})
	scrollbarDragRef := m.UseRef(c, false)
	scrollbarGrabRef := m.UseRef(c, 0)
	renderedTopRef := m.UseRef(c, -1)
	renderedLastIdxRef := m.UseRef(c, -2)
	renderedPassCountRef := m.UseRef(c, 0)
	logBodyRef, logBodyRect := m.UseMeasure(c)

	setLogSelFollow := func(sel int, follow bool) {
		wantListFocus := logsListFocusedRef.Current.Load() || focusedTopIDRef.Current == "logs-tail-btn"
		updateLogsState(func(prev sysLogsState) sysLogsState {
			prev.sel = sel
			if !prev.follow && follow {
				prev.tailJumpSeq++
				if wantListFocus {
					prev.pendingFocus = "logs-list"
				}
			}
			prev.follow = follow
			return prev
		})
	}

	enableFollow := func(focusList bool) {
		scrollbarDragRef.Current = false
		renderedTopRef.Current = -1
		wantListFocus := focusList || logsListFocusedRef.Current.Load() || focusedTopIDRef.Current == "logs-tail-btn"
		if !logFollow {
			updateLogsState(func(prev sysLogsState) sysLogsState {
				prev.follow = true
				prev.tailJumpSeq++
				if wantListFocus {
					prev.pendingFocus = "logs-list"
				}
				return prev
			})
			return
		}
		if focusList && appHandle.SetFocus != nil {
			if hasFilteredLogsRef.Current {
				appHandle.SetFocus("logs-list")
			} else {
				appHandle.SetFocus("logs-filter")
			}
		}
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			logGenRef.Current.Add(1)
			logSeqRef.Current.Add(1)
			streamSeqRef.Current.Add(1)
			logProfileGenRef.Current.Add(1)
			searchSeqRef.Current.Add(1)
			followCancelRef.Current.stop()
			searchDebounceCancelRef.Current.stop()
		}
	}, m.OnMount)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if !logsFilterFocusedRef.Current && !anyUIModalOpen() && !ev.PropagationStopped() && !ev.DefaultPrevented() && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			focusPromRef.Current.cancel()
			clickGuard.clearOrigin()
			setPendingLogsFocus("")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("logs-filter")
			}
		}
	})

	getSelectedLog := func() string {
		if v, ok := selectedLogRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}
	getLevel := func() string {
		if v, ok := levelRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}
	getSearch := func() string {
		if v, ok := searchRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}

	readAndFollow := func(streamCtx context.Context, svc logsv1connect.LogsServiceClient, name, lv, search string, gen, seq, streamSeq, reqSwitchSeq, startRollbackSeq uint64) {
		isSeqCurrent := func() bool {
			return logGenRef.Current.Load() == gen && logSeqRef.Current.Load() == seq && streamSeqRef.Current.Load() == streamSeq
		}
		if !isSeqCurrent() {
			return
		}
		if streamCtx.Err() != nil {
			updateLogsState(func(prev sysLogsState) sysLogsState {
				if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq || (!prev.streamActive && !prev.liveStream) {
					return prev
				}
				prev.liveStream = false
				prev.streamActive = false
				return prev
			})
			return
		}
		markStreamSwitchAbort := func() {
			if isSeqCurrent() && sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
						return prev
					}
					prev.liveStream = false
					prev.streamActive = false
					prev.loading = false
					prev.streamRollbackResync = true
					return prev
				})
			}
		}
		if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			markStreamSwitchAbort()
			return
		}
		snapshotCommitted := false
		abortedSwitch := false
		defer func() {
			if !isSeqCurrent() {
				return
			}
			if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				markStreamSwitchAbort()
				return
			}
			updateLogsState(func(prev sysLogsState) sysLogsState {
				if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.liveStream = false
					prev.streamActive = false
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.streamRollbackResync = true
					}
					return prev
				}
				changed := false
				if prev.liveStream {
					prev.liveStream = false
					changed = true
				}
				if prev.streamActive {
					prev.streamActive = false
					changed = true
				}
				if !snapshotCommitted && (prev.loading || !prev.loaded) {
					prev.loading = false
					prev.loaded = true
					changed = true
				}
				if !changed {
					return prev
				}
				return prev
			})
		}()

		var filt *logsv1.Filter
		if lv != "" || search != "" {
			filt = &logsv1.Filter{
				Level:  strings.ToLower(lv),
				Search: search,
			}
		}

		readSnapshot := func() (acc []string, offsets []int64, marks []string, err error) {
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return nil, nil, nil, context.Canceled
			}
			readCtx, readCancel := context.WithTimeout(streamCtx, 12*time.Second)
			r, rerr := svc.Read(readCtx, &logsv1.ReadRequest{
				File:   name,
				Filter: filt,
				Count:  500,
			})
			readCancel()
			if rerr != nil {
				return nil, nil, nil, rerr
			}
			acc = make([]string, 0, len(r.GetRecords()))
			if r != nil {
				for _, rec := range r.GetRecords() {
					if line := formatLogRecord(rec); line != "" {
						acc = append(acc, line)
					}
				}
				offsets = r.GetOffsets()
				marks = r.GetMarks()
			}
			return acc, offsets, marks, nil
		}

		acc, offsets, marks, err := readSnapshot()
		if streamCtx.Err() != nil || !isSeqCurrent() {
			return
		}
		if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
			abortedSwitch = true
			return
		}
		if err != nil {
			errMsg := rewriteSlashFindingText(state.ErrorMessage(err), nil)
			snapshotCommitted = true
			updateLogsState(func(prev sysLogsState) sysLogsState {
				if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.loading = false
					prev.liveStream = false
					prev.streamActive = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.streamRollbackResync = true
					}
					return prev
				}
				prev.err = errMsg
				prev.loading = false
				prev.loaded = true
				prev.liveStream = false
				prev.streamActive = false
				prev.streamStatus = ""
				prev.streamErr = ""
				prev.rollbackResync = false
				prev.streamRollbackResync = false
				if prev.pendingFocus == "" && logsListFocusedRef.Current.Load() {
					prev.pendingFocus = "logs-list"
				}
				return prev
			})
			return
		}
		initialLines := append([]string(nil), acc...)
		snapshotCommitted = true
		updateLogsState(func(prev sysLogsState) sysLogsState {
			if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
				return prev
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				prev.loading = false
				prev.liveStream = false
				prev.streamActive = false
				if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
					prev.streamRollbackResync = true
				}
				return prev
			}
			prev.lines = initialLines
			prev.loading = false
			prev.loaded = true
			prev.err = ""
			prev.streamErr = ""
			prev.rollbackResync = false
			prev.streamRollbackResync = false
			if prev.follow {
				prev.tailJumpSeq++
				if prev.pendingFocus == "" && logsListFocusedRef.Current.Load() {
					prev.pendingFocus = "logs-list"
				}
			}
			return prev
		})

		backoff := time.Second
		const maxBackoff = 15 * time.Second
		for streamCtx.Err() == nil && isSeqCurrent() {
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			stream, ferr := svc.Follow(streamCtx, &logsv1.FollowRequest{
				File:    name,
				Filter:  filt,
				Offsets: offsets,
				Marks:   marks,
			})
			if streamCtx.Err() != nil || !isSeqCurrent() {
				if ferr == nil {
					_ = stream.Close()
				}
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				if ferr == nil {
					_ = stream.Close()
				}
				abortedSwitch = true
				return
			}
			if ferr == nil {
				for {
					resp, rerr := stream.Receive()
					if streamCtx.Err() != nil || !isSeqCurrent() {
						_ = stream.Close()
						return
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						_ = stream.Close()
						abortedSwitch = true
						return
					}
					if rerr != nil {
						ferr = rerr
						break
					}
					backoff = time.Second
					if len(resp.GetOffsets()) > 0 {
						offsets = resp.GetOffsets()
						marks = resp.GetMarks()
					}
					var nextLines []string
					hasNewLines := false
					if recs := resp.GetRecords(); len(recs) > 0 {
						for _, rec := range recs {
							if line := formatLogRecord(rec); line != "" {
								acc = append(acc, line)
							}
						}
						if len(acc) > logsMaxLines {
							acc = acc[len(acc)-logsMaxLines:]
						}
						nextLines = append([]string(nil), acc...)
						hasNewLines = true
					}
					updateLogsState(func(prev sysLogsState) sysLogsState {
						if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.liveStream = false
							prev.streamActive = false
							prev.loading = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.streamRollbackResync = true
							}
							return prev
						}
						prev.liveStream = true
						prev.streamActive = true
						prev.streamStatus = "live"
						prev.streamErr = ""
						prev.streamRollbackResync = false
						if hasNewLines {
							prev.lines = nextLines
						}
						return prev
					})
				}
				_ = stream.Close()
			}
			if streamCtx.Err() != nil || !isSeqCurrent() {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			code := connect.CodeOf(ferr)
			if code == connect.CodeNotFound || code == connect.CodeUnimplemented {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(ferr), nil)
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.liveStream = false
						prev.streamActive = false
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.streamRollbackResync = true
						}
						return prev
					}
					prev.liveStream = false
					prev.streamActive = false
					prev.streamStatus = "disconnected"
					prev.streamErr = errMsg
					return prev
				})
				return
			}
			if code == connect.CodeInvalidArgument {
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedSwitch = true
					return
				}
				nextAcc, nextOffsets, nextMarks, rerr := readSnapshot()
				if streamCtx.Err() != nil || !isSeqCurrent() {
					return
				}
				if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedSwitch = true
					return
				}
				if rerr == nil {
					acc = nextAcc
					offsets = nextOffsets
					marks = nextMarks
					snapLines := append([]string(nil), acc...)
					updateLogsState(func(prev sysLogsState) sysLogsState {
						if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.liveStream = false
							prev.streamActive = false
							prev.loading = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.streamRollbackResync = true
							}
							return prev
						}
						prev.liveStream = false
						prev.lines = snapLines
						prev.streamRollbackResync = false
						if prev.follow {
							prev.tailJumpSeq++
							if prev.pendingFocus == "" && logsListFocusedRef.Current.Load() {
								prev.pendingFocus = "logs-list"
							}
						}
						return prev
					})
					backoff = time.Second
					continue
				}
				if connect.CodeOf(rerr) == connect.CodeInvalidArgument || connect.CodeOf(rerr) == connect.CodeNotFound {
					errMsg := rewriteSlashFindingText(state.ErrorMessage(rerr), nil)
					updateLogsState(func(prev sysLogsState) sysLogsState {
						if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.liveStream = false
							prev.streamActive = false
							prev.loading = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.streamRollbackResync = true
							}
							return prev
						}
						prev.liveStream = false
						prev.streamActive = false
						prev.streamStatus = "disconnected"
						prev.streamErr = errMsg
						return prev
					})
					return
				}
				ferr = rerr
			}
			reconnMsg := "Log stream closed, reconnecting…"
			if ferr != nil && !errors.Is(ferr, io.EOF) {
				reconnMsg = "Log stream interrupted (" + rewriteSlashFindingText(state.ErrorMessage(ferr), nil) + "), reconnecting…"
			}
			updateLogsState(func(prev sysLogsState) sysLogsState {
				if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
					return prev
				}
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					prev.liveStream = false
					prev.streamActive = false
					prev.loading = false
					if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
						prev.streamRollbackResync = true
					}
					return prev
				}
				prev.liveStream = false
				prev.streamStatus = "reconnecting"
				prev.streamErr = reconnMsg
				return prev
			})
			waitTimer := time.NewTimer(backoff)
			select {
			case <-streamCtx.Done():
				waitTimer.Stop()
				return
			case <-waitTimer.C:
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}

	loadLog := func(name, lv, search string, notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		cli := p.app.Client()
		if cli == nil {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := logGenRef.Current.Load()
				newSeq := logSeqRef.Current.Add(1)
				newStreamSeq := streamSeqRef.Current.Add(1)
				followCancelRef.Current.stop()
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen {
						return prev
					}
					prev.seq = newSeq
					prev.streamSeq = newStreamSeq
					prev.liveStream = false
					prev.streamActive = false
					prev.loading = false
					prev.loaded = true
					prev.err = ""
					prev.streamStatus = ""
					prev.streamErr = ""
					prev.rollbackResync = false
					prev.streamRollbackResync = false
					return prev
				})
			}
			if notifyOffline {
				p.app.Notify("error", "Logs", "Not connected to server.")
			}
			return
		}
		if name == "" {
			return
		}
		gen := logGenRef.Current.Load()
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen {
						return prev
					}
					prev.loading = false
					prev.streamRollbackResync = true
					return prev
				})
			}
			return
		}
		scrollbarDragRef.Current = false
		renderedTopRef.Current = -1
		wantFocus := ""
		if logsListFocusedRef.Current.Load() || focusedTopIDRef.Current == "logs-tail-btn" {
			wantFocus = "logs-list"
		}
		clearLines := name != getSelectedLog() || lv != getLevel()
		selectedLogRef.Current.Store(name)
		levelRef.Current.Store(lv)
		searchRef.Current.Store(search)
		seq := logSeqRef.Current.Add(1)
		streamSeq := streamSeqRef.Current.Add(1)
		streamCtx, cancel := context.WithCancel(p.app.Context())
		followCancelRef.Current.replace(cancel)
		updateLogsState(func(prev sysLogsState) sysLogsState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.streamSeq = streamSeq
			if clearLines {
				prev.lines = nil
			}
			prev.follow = true
			prev.sel = 0
			prev.streamStatus = ""
			prev.streamErr = ""
			prev.selectedLog = name
			prev.levelFilter = lv
			prev.liveStream = false
			prev.streamActive = true
			prev.loading = true
			prev.err = ""
			prev.streamRollbackResync = false
			if wantFocus != "" {
				prev.pendingFocus = wantFocus
			}
			return prev
		})
		go func() {
			defer cancel()
			readAndFollow(streamCtx, logsv1connect.NewLogsServiceClient(cli.Conn()), name, lv, search, gen, seq, streamSeq, reqSwitchSeq, startRollbackSeq)
		}()
	}

	reloadLogs := func(isReconnect, notifyOffline bool) {
		reqSwitchSeq := profileSwitchSeq
		scrollbarDragRef.Current = false
		renderedTopRef.Current = -1
		cli := p.app.Client()
		if cli == nil {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				gen := logGenRef.Current.Load()
				newSeq := logSeqRef.Current.Add(1)
				newStreamSeq := streamSeqRef.Current.Add(1)
				followCancelRef.Current.stop()
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen {
						return prev
					}
					prev.seq = newSeq
					prev.streamSeq = newStreamSeq
					prev.liveStream = false
					prev.streamActive = false
					prev.loading = false
					prev.loaded = true
					prev.err = ""
					prev.streamStatus = ""
					prev.streamErr = ""
					prev.rollbackResync = false
					prev.streamRollbackResync = false
					return prev
				})
			}
			if notifyOffline {
				p.app.Notify("error", "Logs", "Not connected to server.")
			}
			return
		}
		gen := logGenRef.Current.Load()
		startRollbackSeq, ok := sysProfileLoadToken(p.app, reqSwitchSeq)
		if !ok {
			if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen {
						return prev
					}
					prev.loading = false
					prev.rollbackResync = true
					return prev
				})
			}
			return
		}
		wantFocus := ""
		if logsListFocusedRef.Current.Load() || focusedTopIDRef.Current == "logs-tail-btn" {
			wantFocus = "logs-list"
		} else if isReconnect && focusedTopIDRef.Current != "" {
			wantFocus = focusedTopIDRef.Current
		}
		if (wantFocus == "logs-list" || wantFocus == "logs-copy") && !anyUIModalOpen() && appHandle.SetFocus != nil {
			clickGuard.markClickOrigin("logs-filter")
			appHandle.SetFocus("logs-filter")
		}
		seq := logSeqRef.Current.Add(1)
		streamSeq := streamSeqRef.Current.Add(1)
		streamCtx, cancel := context.WithCancel(p.app.Context())
		followCancelRef.Current.replace(cancel)
		updateLogsState(func(prev sysLogsState) sysLogsState {
			if prev.gen != gen {
				return prev
			}
			prev.seq = seq
			prev.streamSeq = streamSeq
			prev.liveStream = false
			prev.streamActive = false
			prev.lines = nil
			prev.follow = true
			prev.sel = 0
			prev.loading = true
			prev.err = ""
			prev.streamStatus = ""
			prev.streamErr = ""
			prev.rollbackResync = false
			prev.streamRollbackResync = false
			if wantFocus != "" {
				prev.pendingFocus = wantFocus
			}
			return prev
		})
		go func() {
			committed := false
			abortedSwitch := false
			defer func() {
				cancel()
				if !committed && logGenRef.Current.Load() == gen && logSeqRef.Current.Load() == seq && streamSeqRef.Current.Load() == streamSeq {
					if abortedSwitch || !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							updateLogsState(func(prev sysLogsState) sysLogsState {
								if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
									return prev
								}
								prev.liveStream = false
								prev.streamActive = false
								prev.loading = false
								prev.rollbackResync = true
								return prev
							})
						}
						return
					}
					updateLogsState(func(prev sysLogsState) sysLogsState {
						if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
							return prev
						}
						if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
							prev.liveStream = false
							prev.streamActive = false
							prev.loading = false
							if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
								prev.rollbackResync = true
							}
							return prev
						}
						prev.liveStream = false
						prev.streamActive = false
						prev.loading = false
						prev.loaded = true
						return prev
					})
				}
			}()
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			filesCtx, filesCancel := context.WithTimeout(streamCtx, 12*time.Second)
			logsSvc := logsv1connect.NewLogsServiceClient(cli.Conn())
			rf, ferr := logsSvc.Files(filesCtx, &logsv1.FilesRequest{})
			filesCancel()
			if streamCtx.Err() != nil || logGenRef.Current.Load() != gen || logSeqRef.Current.Load() != seq || streamSeqRef.Current.Load() != streamSeq {
				return
			}
			if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
				abortedSwitch = true
				return
			}
			if ferr != nil {
				errMsg := rewriteSlashFindingText(state.ErrorMessage(ferr), nil)
				committed = true
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.liveStream = false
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
					prev.streamRollbackResync = false
					return prev
				})
				return
			}
			if rf == nil {
				committed = true
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.liveStream = false
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					prev.streamRollbackResync = false
					return prev
				})
				return
			}
			files := rf.GetFiles()
			target := getSelectedLog()
			found := false
			for _, f := range files {
				if f.GetName() == target {
					found = true
					break
				}
			}
			if len(files) == 0 {
				committed = true
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.liveStream = false
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.files = files
					prev.selectedLog = ""
					prev.lines = nil
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					prev.streamRollbackResync = false
					return prev
				})
				return
			}
			clearLines := false
			if !found {
				next := files[0].GetName()
				if next != target {
					clearLines = true
				}
				target = next
			}
			if target != "" {
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.liveStream = false
						prev.streamActive = false
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.files = files
					prev.selectedLog = target
					prev.streamActive = true
					prev.rollbackResync = false
					if clearLines {
						prev.lines = nil
					}
					return prev
				})
				if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
					abortedSwitch = true
					return
				}
				committed = true
				readAndFollow(streamCtx, logsSvc, target, getLevel(), getSearch(), gen, seq, streamSeq, reqSwitchSeq, startRollbackSeq)
			} else {
				committed = true
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.gen != gen || prev.seq != seq || prev.streamSeq != streamSeq {
						return prev
					}
					if !sysProfileLoadStable(p.app, reqSwitchSeq, startRollbackSeq) {
						prev.liveStream = false
						prev.loading = false
						if sysCommittedProfileSeqMatches(p.app, reqSwitchSeq) {
							prev.rollbackResync = true
						}
						return prev
					}
					prev.files = files
					prev.loading = false
					prev.loaded = true
					prev.rollbackResync = false
					prev.streamRollbackResync = false
					return prev
				})
			}
		}()
	}

	m.UseEffect(c, func() m.Cleanup {
		if prevLogsProfileRef.Current != p.profile || prevLogsProfileSwitchSeqRef.Current != profileSwitchSeq {
			searchDebounceCancelRef.Current.stop()
			return nil
		}
		trimmed := strings.TrimSpace(logFilter)
		if trimmed == getSearch() {
			searchDebounceCancelRef.Current.stop()
			return nil
		}
		pgen := logProfileGenRef.Current.Load()
		sseq := searchSeqRef.Current.Add(1)
		updateLogsState(func(prev sysLogsState) sysLogsState {
			if prev.profileGen != pgen {
				return prev
			}
			prev.searchSeq = sseq
			return prev
		})
		ctx, cancel := context.WithCancel(p.app.Context())
		searchDebounceCancelRef.Current.replace(cancel)
		go func() {
			t := time.NewTimer(220 * time.Millisecond)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if ctx.Err() != nil || logProfileGenRef.Current.Load() != pgen || searchSeqRef.Current.Load() != sseq {
					return
				}
				updateLogsState(func(prev sysLogsState) sysLogsState {
					if prev.profileGen != pgen || prev.searchSeq != sseq {
						return prev
					}
					prev.searchQuery = trimmed
					return prev
				})
			}
		}()
		return cancel
	}, logFilter, p.profile, profileSwitchSeq)

	m.UseEffect(c, func() m.Cleanup {
		searchRef.Current.Store(searchQuery)
		if skipSearchReloadRef.Current {
			skipSearchReloadRef.Current = false
			return nil
		}
		if cur := getSelectedLog(); cur != "" {
			loadLog(cur, getLevel(), searchQuery, false)
		}
		return nil
	}, searchQuery)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if prevLayoutLogsProfileRef.Current != p.profile || prevLayoutLogsProfileSwitchSeqRef.Current != profileSwitchSeq || prevLayoutLogsLinkRevRef.Current != p.linkRev {
			prevLayoutLogsProfileRef.Current = p.profile
			prevLayoutLogsProfileSwitchSeqRef.Current = profileSwitchSeq
			prevLayoutLogsLinkRevRef.Current = p.linkRev
			snap := logsLinkFocusSnapRef.Current
			curTop := focusedTopIDRef.Current
			if snap.wasTopID == "" && curTop != "" {
				snap.wasTopID = curTop
			}
			snap.wasFocused = snap.wasFocused || paneFocusedRef.Current.Load() || logsFilterFocusedRef.Current || logsListFocusedRef.Current.Load() || curTop != ""
			logsLinkFocusSnapRef.Current = snap
		}
		return nil
	}, p.linkRev, p.profile, profileSwitchSeq)

	resetPendingThisCommit := false
	m.UseEffect(c, func() m.Cleanup {
		profileChanged := prevLogsProfileRef.Current != p.profile || prevLogsProfileSwitchSeqRef.Current != profileSwitchSeq
		linkChanged := !profileChanged && prevLogsLinkRevRef.Current != p.linkRev
		prevLogsProfileRef.Current = p.profile
		prevLogsProfileSwitchSeqRef.Current = profileSwitchSeq
		prevLogsLinkRevRef.Current = p.linkRev
		snap := logsLinkFocusSnapRef.Current
		logsLinkFocusSnapRef.Current = logsLinkFocusSnap{}
		wasTopID := cmp.Or(snap.wasTopID, focusedTopIDRef.Current)
		wasFocused := snap.wasFocused || paneFocusedRef.Current.Load() || logsFilterFocusedRef.Current || logsListFocusedRef.Current.Load() || wasTopID != ""
		isOfflineNow := p.app.Client() == nil
		newGen := logGenRef.Current.Add(1)
		newSeq := logSeqRef.Current.Add(1)
		newStreamSeq := streamSeqRef.Current.Add(1)
		followCancelRef.Current.stop()
		scrollbarDragRef.Current = false
		renderedTopRef.Current = -1
		var newProfileGen, newSearchSeq uint64
		setFocus := false
		nextPendingFocus := ""
		if profileChanged {
			focusPromRef.Current.cancel()
			logsFilterFocusedRef.Current = false
			setLogsFilterFocused(false)
			logsListFocusedRef.Current.Store(false)
			focusedTopIDRef.Current = ""
			newProfileGen = logProfileGenRef.Current.Add(1)
			newSearchSeq = searchSeqRef.Current.Add(1)
			searchDebounceCancelRef.Current.stop()
			if searchQuery != "" {
				skipSearchReloadRef.Current = true
			}
			searchRef.Current.Store("")
			selectedLogRef.Current.Store("")
			levelRef.Current.Store("")
			setLogFilter("")
			resetPendingThisCommit = true
			pendingLogsFocusRef.Current = ""
			clickGuard.clearOrigin()
			setFocus = true
			if wasFocused {
				if isOfflineNow {
					nextPendingFocus = "logs-refresh"
				} else {
					nextPendingFocus = "logs-list"
				}
			}
		} else if linkChanged && isOfflineNow && (strings.HasPrefix(wasTopID, "log-tab-") || strings.HasPrefix(wasTopID, "log-lv-")) {
			focusedTopIDRef.Current = ""
			resetPendingThisCommit = true
			pendingLogsFocusRef.Current = ""
			clickGuard.clearOrigin()
			setFocus = true
			nextPendingFocus = "logs-refresh"
		} else if linkChanged && isOfflineNow && wasTopID == "logs-copy" && !hasFilteredLogsRef.Current {
			focusedTopIDRef.Current = ""
			resetPendingThisCommit = true
			pendingLogsFocusRef.Current = ""
			clickGuard.clearOrigin()
			setFocus = true
			nextPendingFocus = "logs-refresh"
		} else if linkChanged {
			resetPendingThisCommit = true
			pendingLogsFocusRef.Current = ""
			clickGuard.clearOrigin()
			setFocus = true
			nextPendingFocus = ""
		}
		updateLogsState(func(prev sysLogsState) sysLogsState {
			next := prev
			next.gen = newGen
			next.seq = newSeq
			next.streamSeq = newStreamSeq
			next.liveStream = false
			next.streamActive = false
			next.rollbackResync = false
			next.streamRollbackResync = false
			if setFocus {
				next.pendingFocus = nextPendingFocus
			}
			if profileChanged {
				next.profileGen = newProfileGen
				next.searchSeq = newSearchSeq
				next.loaded = false
				next.loading = false
				next.files = nil
				next.selectedLog = ""
				next.levelFilter = ""
				next.lines = nil
				next.searchQuery = ""
				next.sel = 0
				next.follow = true
				next.err = ""
				next.streamStatus = ""
				next.streamErr = ""
			}
			return next
		})
		if profileChanged && wasFocused && !isOfflineNow && !anyUIModalOpen() && appHandle.SetFocus != nil {
			clickGuard.markClickOrigin("logs-filter")
			appHandle.SetFocus("logs-filter")
		}
		reloadLogs(linkChanged, false)
		return func() {
			logGenRef.Current.Add(1)
			logSeqRef.Current.Add(1)
			streamSeqRef.Current.Add(1)
			followCancelRef.Current.stop()
			searchDebounceCancelRef.Current.stop()
		}
	}, p.linkRev, p.profile, profileSwitchSeq)

	lastRollbackSeqRef := m.UseRef(c, rollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset {
			lastRollbackSeqRef.Current = rollbackSeq
			return nil
		}
		rollbackChanged := rollbackSeq != lastRollbackSeqRef.Current
		if (!rollbackChanged && !logsRollbackResync && !streamRollbackResync) || p.app.Client() == nil || !sysProfileSwitchCurrent(p.app, profileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = rollbackSeq
		if logsRollbackResync || (!logsLoaded && len(logFiles) == 0) || (rollbackChanged && logsLoading) {
			reloadLogs(false, false)
			return nil
		}
		if !logsLoaded || streamRollbackResync || (rollbackChanged && (liveStream || streamActive)) {
			if cur := cmp.Or(selectedLog, getSelectedLog()); cur != "" {
				loadLog(cur, levelFilter, getSearch(), false)
			} else {
				reloadLogs(false, false)
			}
		}
		return nil
	}, rollbackSeq, logsRollbackResync, streamRollbackResync)

	lq := strings.ToLower(strings.TrimSpace(logFilter))
	lqWords := strings.Fields(lq)
	filteredLogs := logLines
	if len(lqWords) > 0 {
		filteredLogs = make([]string, 0, len(logLines))
		for _, line := range logLines {
			low := strings.ToLower(line)
			match := true
			for _, w := range lqWords {
				if !strings.Contains(low, w) {
					match = false
					break
				}
			}
			if match {
				filteredLogs = append(filteredLogs, line)
			}
		}
	}

	logsListRendered := (offline || logsErr == "") && len(logFiles) > 0 && len(filteredLogs) > 0
	hasFilteredLogsRef.Current = logsListRendered
	logsInitialPending := !logsLoaded && !logsListRendered && logsErr == "" && !offline
	logsPending := logsLoading || logsInitialPending

	m.UseEffect(c, func() m.Cleanup {
		if p.onSubContext != nil {
			if logsFilterFocused {
				p.onSubContext("logs:filter")
			} else {
				p.onSubContext("logs")
			}
		}
		return nil
	}, logsFilterFocused)

	m.UseEffect(c, func() m.Cleanup {
		if uiModalOpen || anyUIModalOpen() || appHandle.SetFocus == nil {
			return nil
		}
		prom := focusPromRef.Current
		if p.focusSeq > 0 && p.focusSeq != prom.lastSeq {
			prom.lastSeq = p.focusSeq
			if logsInitialPending {
				prom.pending = true
				prom.autoFallbackID = "logs-filter"
				appHandle.SetFocus("logs-filter")
				return nil
			}
			prom.cancel()
			if logsListRendered {
				appHandle.SetFocus("logs-list")
			} else {
				appHandle.SetFocus("logs-filter")
			}
			return nil
		}
		if prom.pending && !logsInitialPending {
			prom.cancel()
			if logsListRendered {
				appHandle.SetFocus("logs-list")
			} else {
				appHandle.SetFocus("logs-filter")
			}
		}
		return nil
	}, p.focusSeq, logsInitialPending, logsLoaded, logsListRendered, uiModalOpen)
	lineCountLabel := ""
	if (offline || logsErr == "") && len(logFiles) > 0 && len(logLines) > 0 {
		if lq != "" && len(filteredLogs) != len(logLines) {
			lineCountLabel = fmt.Sprintf("%d of %d entries", len(filteredLogs), len(logLines))
		} else if len(filteredLogs) == 1 {
			lineCountLabel = "1 entry"
		} else {
			lineCountLabel = fmt.Sprintf("%d entries", len(filteredLogs))
		}
	}

	fullW := sysEffectiveW(p.paneW, win.W)
	logWinH := win.H
	if logWinH <= 0 {
		logWinH = 28
	}
	logPadY := L.PaneY
	if logWinH > 26 {
		logPadY = max(1, L.PaneY)
	}
	levelGap := 1
	sepGap := L.GapInline
	fileTabGap := max(L.GapInline, L.GapTextBtn)
	compactFileLabels := fullW < 96

	activeLogLabel := humanLogTitle(selectedLog, "")
	totalTabW := 0
	var fileBtns []m.Node
	for i, f := range logFiles {
		fname := f.GetName()
		flabel := humanLogTitle(fname, f.GetTitle())
		if fname == selectedLog {
			activeLogLabel = flabel
		}
		tabLabel := flabel
		if compactFileLabels {
			switch flabel {
			case "Server log":
				tabLabel = "Server"
			case "Warnings and errors":
				tabLabel = "Errors"
			}
		}
		if i > 0 {
			totalTabW += fileTabGap
		}
		totalTabW += m.StringWidth(tabLabel)
		fileBtns = append(fileBtns, keyedNode("log-tab-"+fname, flushTabBtn("log-tab-"+fname, tabLabel, fname == selectedLog, offline, func() {
			clickGuard.markClickOrigin("log-tab-" + fname)
			loadLog(fname, levelFilter, getSearch(), true)
		})))
	}

	copyLogs := func() {
		if !logsListRendered {
			return
		}
		clip.Copy(strings.Join(filteredLogs, "\n"))
		p.app.Notify("success", "Logs", fmt.Sprintf("Copied %s.", pluralCount(len(filteredLogs), "entry", "entries")))
	}
	logsCopyBtn := uiBtn("logs-copy", "Copy", m.ButtonText, m.RoleDefault, !logsListRendered, copyLogs)
	logsRefresh := refreshBtn("logs-refresh", "Refresh", func() {
		clickGuard.markClickOrigin("logs-refresh")
		reloadLogs(false, true)
	})
	logsRightActW := m.StringWidth("Copy") + L.GapTextBtn + m.StringWidth("Refresh")
	logsRightActs := m.HStack(logsCopyBtn, logsRefresh).Gap(L.GapTextBtn).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	statusLbl := ""
	var statusCol m.Color
	switch {
	case offline:
		statusLbl, statusCol = "Disconnected", th.FGSecondary
	case streamStatus == "reconnecting":
		statusLbl, statusCol = "Reconnecting", th.Warning
	case streamStatus == "disconnected":
		statusLbl, statusCol = "Offline", th.Error
	case liveStream && logFollow && logsErr == "" && len(logFiles) > 0 && !logsLoading:
		statusLbl, statusCol = "Live", th.Success
	case !logFollow && logsListRendered:
		statusLbl, statusCol = "Scrolled", th.FGSecondary
	}
	actualCountW := 0
	if lineCountLabel != "" {
		actualCountW = 3 + m.StringWidth(lineCountLabel)
	}
	actualStatusW := 0
	if statusLbl != "" {
		actualStatusW = 3 + m.StringWidth(statusLbl)
	}
	neededInlineW := m.StringWidth("Logs") + actualCountW + actualStatusW + L.GapCol + totalTabW + sepGap + 1 + sepGap + logsRightActW + 2*L.PaneX
	narrowInlineFiles := len(fileBtns) > 0 && len(fileBtns) <= 2 && neededInlineW <= fullW
	inlineSelector := len(fileBtns) > 0 && ((len(fileBtns) <= 4 && (fullW >= logsInlineBreakpoint && neededInlineW <= fullW)) || narrowInlineFiles)

	worstCountW := 3 + m.StringWidth("999 of 999 entries")
	worstStatusW := 3 + max(m.StringWidth("Scrolled"), m.StringWidth("Reconnecting"))

	mergedSearchW := logsMergedSearchInputW
	if fullW >= 150 {
		mergedSearchW = 28
	}
	worstTitleMetaW := m.StringWidth("Logs") + worstCountW + worstStatusW
	worstExtraSearchW := (L.GapInline + m.StringWidth("Clear")) + (L.GapInline + m.StringWidth("Tail") + 4)
	sepW := 1 + 2*sepGap
	rightGroupW := logsRightActW
	if len(fileBtns) > 0 {
		rightGroupW += totalTabW + sepW
	}
	levelTabsW := 34 + 4*levelGap
	neededMergedW := worstTitleMetaW + sepW + levelTabsW + sepW + mergedSearchW + worstExtraSearchW + L.GapCol + rightGroupW + 2*L.PaneX
	mergedHeader := fullW >= logsMergedBreakpoint && len(fileBtns) <= 4 && neededMergedW <= fullW
	headerLayout := "split-none"
	switch {
	case mergedHeader:
		headerLayout = "merged"
	case inlineSelector:
		headerLayout = "split-inline"
	case len(fileBtns) > 1:
		headerLayout = "split-wrapped"
	}
	isLogsTopIDRendered := func(id string) bool {
		switch id {
		case "logs-filter", "logs-refresh":
			return true
		case "log-lv-all", "log-lv-DEBUG", "log-lv-INFO", "log-lv-WARN", "log-lv-ERROR":
			return !offline
		case "logs-copy":
			return logsListRendered
		case "logs-filter-clear":
			return logFilter != ""
		case "logs-tail-btn":
			return !logFollow && logsListRendered
		}
		if strings.HasPrefix(id, "log-tab-") {
			if offline || !(mergedHeader || inlineSelector || len(fileBtns) > 1) {
				return false
			}
			want := strings.TrimPrefix(id, "log-tab-")
			for _, f := range logFiles {
				if f.GetName() == want {
					return true
				}
			}
		}
		return false
	}

	prevHeaderLayoutRef := m.UseRef(c, headerLayout)
	prevEffWRef := m.UseRef(c, fullW)
	m.UseLayoutEffect(c, func() m.Cleanup {
		prevLayout := prevHeaderLayoutRef.Current
		prevW := prevEffWRef.Current
		prevHeaderLayoutRef.Current = headerLayout
		prevEffWRef.Current = fullW
		if prevLayout == headerLayout || prevW == 0 || fullW == 0 {
			return nil
		}
		wasFilter := logsFilterFocusedRef.Current
		wasList := logsListFocusedRef.Current.Load()
		wasTopID := focusedTopIDRef.Current
		if wasList || (!wasFilter && wasTopID == "") {
			return nil
		}
		logsFilterFocusedRef.Current = false
		setLogsFilterFocused(false)
		focusedTopIDRef.Current = ""
		if wasFilter {
			setPendingLogsFocus("logs-filter")
		} else {
			setPendingLogsFocus(wasTopID)
		}
		return nil
	}, headerLayout, fullW)

	logsModalOpen := uiModalOpen || anyUIModalOpen()
	logsModalClosing, logsPostModalTick := useSysModalCloseDelay(c, logsModalOpen)
	prevLogsOfflineRef := m.UseRef(c, offline)
	m.UseLayoutEffect(c, func() m.Cleanup {
		wentOffline := !prevLogsOfflineRef.Current && offline
		prevLogsOfflineRef.Current = offline
		if !wentOffline || logsModalOpen || logsModalClosing || appHandle.SetFocus == nil {
			return nil
		}
		curTop := cmp.Or(focusedTopIDRef.Current, logsLinkFocusSnapRef.Current.wasTopID)
		if !paneFocusedRef.Current.Load() && !logsLinkFocusSnapRef.Current.wasFocused && curTop == "" {
			return nil
		}
		if strings.HasPrefix(curTop, "log-tab-") || strings.HasPrefix(curTop, "log-lv-") || (curTop == "logs-copy" && !logsListRendered) {
			focusedTopIDRef.Current = ""
			clickGuard.clearOrigin()
			setPendingLogsFocus("")
			appHandle.SetFocus("logs-refresh")
		}
		return nil
	}, offline, uiModalOpen, logsModalOpen, logsModalClosing, logsListRendered)

	m.UseLayoutEffect(c, func() m.Cleanup {
		if resetPendingThisCommit || scopePendingReset || logsModalOpen || logsModalClosing || pendingLogsFocus == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pendingLogsFocus
		if offline {
			clickGuard.clearOrigin()
			setPendingLogsFocus("")
			if target == "logs-refresh" || target == "logs-filter" || paneFocusedRef.Current.Load() {
				if target == "logs-list" && !logsListRendered {
					target = "logs-refresh"
				} else if target != "logs-list" && !isLogsTopIDRendered(target) {
					target = "logs-refresh"
				}
				if appHandle.Blur != nil {
					appHandle.Blur()
				}
				appHandle.SetFocus(target)
			}
			return nil
		}
		if target == "logs-list" {
			if logsLoading && !logsListRendered {
				return nil
			}
			if !logsListRendered {
				target = "logs-filter"
			}
		} else if target == "logs-copy" {
			if logsLoading {
				return nil
			}
			if !isLogsTopIDRendered(target) {
				target = "logs-filter"
			}
		} else if !isLogsTopIDRendered(target) {
			if logsListRendered && !logsLoading {
				target = "logs-list"
			} else {
				target = "logs-filter"
			}
		}
		clickGuard.clearOrigin()
		setPendingLogsFocus("")
		if appHandle.Blur != nil {
			appHandle.Blur()
		}
		appHandle.SetFocus(target)
		return nil
	}, pendingLogsFocus, offline, headerLayout, uiModalOpen, logsModalOpen, logsLoading, logsListRendered, logFilter != "", logFollow, len(logFiles), scopePendingReset, tailJumpSeq, logsModalClosing, logsPostModalTick)

	logsHeaderTitle := "Logs"
	if !mergedHeader && !inlineSelector && len(fileBtns) == 1 && activeLogLabel != "" {
		logsHeaderTitle = "Logs · " + activeLogLabel
	}
	headerLeftParts := []m.Node{
		m.Text(logsHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Truncate()),
	}
	if lineCountLabel != "" {
		headerLeftParts = append(headerLeftParts,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(lineCountLabel, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
		)
	}
	if statusLbl != "" {
		headerLeftParts = append(headerLeftParts,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			statusTag(th, statusLbl, statusCol),
		)
	}

	levels := []struct {
		id    string
		label string
	}{
		{id: "", label: "All"},
		{id: "DEBUG", label: "Debug+"},
		{id: "INFO", label: "Info+"},
		{id: "WARN", label: "Warn+"},
		{id: "ERROR", label: "Error"},
	}
	levelTabBtns := make([]m.Node, 0, len(levels))
	for _, lv := range levels {
		id := lv.id
		chipID := "log-lv-" + cmp.Or(id, "all")
		levelTabBtns = append(levelTabBtns, keyedNode(chipID, segmentedChipDisabled(chipID, lv.label, m.Color{}, strings.EqualFold(levelFilter, id), offline, func() {
			if p.app.Client() == nil {
				p.app.Notify("error", "Logs", "Not connected to server.")
				return
			}
			if cur := getSelectedLog(); cur != "" {
				clickGuard.markClickOrigin(chipID)
				loadLog(cur, id, getSearch(), true)
			} else {
				levelRef.Current.Store(id)
				updateLogsState(func(prev sysLogsState) sysLogsState {
					prev.levelFilter = id
					return prev
				})
			}
		})))
	}

	narrowToolbar := !mergedHeader && fullW < 96
	searchWrapSt := m.NewStyle().W(logsSearchInputW).Fixed()
	if mergedHeader {
		searchWrapSt = m.NewStyle().W(mergedSearchW).Fixed()
	} else if narrowToolbar {
		searchWrapSt = m.NewStyle().Grow(1).MinW(12)
	} else if fullW < 115 {
		searchWrapSt = m.NewStyle().W(20).Fixed()
	}
	clearLogFilter := func(focusList bool) {
		searchDebounceCancelRef.Current.stop()
		scrollbarDragRef.Current = false
		renderedTopRef.Current = -1
		newSearchSeq := searchSeqRef.Current.Add(1)
		searchRef.Current.Store("")
		setLogFilter("")
		wantListFocus := focusList
		willRemount := !logFollow
		updateLogsState(func(prev sysLogsState) sysLogsState {
			prev.searchSeq = newSearchSeq
			prev.searchQuery = ""
			if !prev.follow {
				prev.tailJumpSeq++
				if wantListFocus {
					prev.pendingFocus = "logs-list"
				} else if prev.pendingFocus == "logs-list" {
					prev.pendingFocus = ""
				}
			}
			prev.follow = true
			return prev
		})
		if focusList && !willRemount && appHandle.SetFocus != nil {
			if hasFilteredLogsRef.Current {
				appHandle.SetFocus("logs-list")
			} else {
				appHandle.SetFocus("logs-filter")
			}
		}
	}
	searchRight := []m.Node{
		m.Box(m.Props{
			Key:   "logs-filter-wrap",
			Style: searchWrapSt,
			OnFocusCapture: func(*m.FocusEvent) {
				logsFilterFocusedRef.Current = true
				setLogsFilterFocused(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				logsFilterFocusedRef.Current = false
				setLogsFilterFocused(false)
			},
		}, m.Input(m.InputProps{
			ID:          "logs-filter",
			Value:       &logFilter,
			Placeholder: "Search logs…",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				focusPromRef.Current.cancel()
				setLogFilter(v)
				enableFollow(false)
			},
			OnSubmit: func(string) {
				if logsListRendered && appHandle.SetFocus != nil {
					appHandle.SetFocus("logs-list")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					if logsListRendered && appHandle.SetFocus != nil {
						ev.StopPropagation()
						ev.PreventDefault()
						appHandle.SetFocus("logs-list")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if logFilter != "" {
						clearLogFilter(false)
					} else if logsListRendered && appHandle.SetFocus != nil {
						appHandle.SetFocus("logs-list")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if logFilter != "" {
		searchRight = append(searchRight, keyedNode("logs-filter-clear", uiBtn("logs-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			clearLogFilter(false)
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("logs-filter")
			}
		})))
	}
	if !logFollow && logsListRendered {
		tailLabel := "Jump to End"
		if mergedHeader || narrowToolbar {
			tailLabel = "Tail"
		}
		searchRight = append(searchRight, keyedNode("logs-tail-btn", uiBtn("logs-tail-btn", tailLabel, m.ButtonFlat, m.RolePrimary, false, func() {
			enableFollow(true)
		})))
	}

	stackToolbar := !mergedHeader && fullW < 74
	var topBars []m.Node
	if mergedHeader {
		barSep := func() m.Node { return m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()) }
		mergedLeft := m.HStack(
			m.HStack(headerLeftParts...).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			barSep(),
			m.HStack(levelTabBtns...).Gap(levelGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			barSep(),
			m.HStack(searchRight...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
		).Gap(sepGap).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
		var mergedRight m.Node = logsRightActs
		if len(fileBtns) > 0 {
			mergedRight = m.HStack(
				m.HStack(fileBtns...).Gap(fileTabGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
				barSep(),
				logsRightActs,
			).Gap(sepGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		}
		topBars = append(topBars, keyedNode("logs-hdr", paneHeader(L, th, mergedLeft, mergedRight)))
	} else {
		headerLeft := m.HStack(headerLeftParts...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
		var headerRight m.Node
		var wrappedSelector m.Node
		if inlineSelector {
			headerRight = m.HStack(
				m.HStack(fileBtns...).Gap(fileTabGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
				m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
				logsRightActs,
			).Gap(sepGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		} else {
			headerRight = logsRightActs
			if len(fileBtns) > 1 {
				selStyle := m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).GapXY(fileTabGap, 0).PadXY(L.PaneX, 0).Clip()
				if totalTabW+2*L.PaneX > fullW {
					selStyle = m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).GapXY(fileTabGap, L.GapWrapY).PadXY(L.PaneX, 0).WrapItems()
				}
				wrappedSelector = m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().Col()},
					m.HStack(fileBtns...).Gap(0).Style(selStyle),
					m.Divider(),
				)
			}
		}
		levelBtns := make([]m.Node, 0, len(levelTabBtns)+1)
		if !narrowToolbar {
			levelBtns = append(levelBtns, m.Text("Level:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()).Key("log-lv-lbl"))
		}
		levelBtns = append(levelBtns, levelTabBtns...)
		levelRowSt := m.NewStyle().Align(m.AlignCenter).GapXY(levelGap, 0).MinW(0).Clip()
		searchRowSt := m.NewStyle().Align(m.AlignCenter).Fixed()
		toolbarBoxSt := m.NewStyle().WPct(100).Fixed().Row().
			Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
			GapAll(L.GapCol).PadTRBL(L.PaneY, L.PaneX, L.PaneY, L.PaneX).Clip()
		if stackToolbar {
			levelRowSt = m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(levelGap, L.GapWrapY).WrapItems()
			searchRowSt = m.NewStyle().WPct(100).Align(m.AlignCenter)
			toolbarBoxSt = m.NewStyle().WPct(100).Fixed().Col().
				GapAll(L.GapWrapY).PadTRBL(L.PaneY, L.PaneX, L.PaneY, L.PaneX)
		} else if narrowToolbar {
			levelRowSt = m.NewStyle().Align(m.AlignCenter).GapXY(levelGap, 0).Fixed()
			searchRowSt = m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Justify(m.JustifyEnd)
		}
		toolbar := m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().Col()},
			m.Box(m.Props{Style: toolbarBoxSt},
				m.HStack(levelBtns...).Gap(0).Style(levelRowSt),
				m.HStack(searchRight...).Gap(L.GapInline).Style(searchRowSt),
			),
			m.Divider(),
		)
		topBars = append(topBars, keyedNode("logs-hdr", paneHeader(L, th, headerLeft, headerRight)))
		if wrappedSelector != nil {
			topBars = append(topBars, keyedNode("logs-wrapped-sel", wrappedSelector))
		}
		topBars = append(topBars, keyedNode("logs-toolbar", toolbar))
	}

	var logBody m.Node
	switch {
	case !offline && logsErr != "":
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text("Failed to load logs: "+logsErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
		)
	case logsPending && len(logLines) == 0:
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Spinner(m.SpinnerProps{Label: "Loading logs…"}),
		)
	case offline && len(logLines) == 0:
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	case len(logFiles) == 0:
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text("No log files", m.NewStyle().FGColor(th.FGSecondary)),
		)
	case len(logLines) == 0:
		emptyMsg := "No log entries in " + cmp.Or(activeLogLabel, selectedLog) + "."
		if levelFilter != "" {
			emptyMsg = fmt.Sprintf("No %s log entries in %s.", levelFilter, cmp.Or(activeLogLabel, selectedLog))
		}
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary)),
		)
	case len(filteredLogs) == 0:
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text("No matching log entries", m.NewStyle().FGColor(th.FGSecondary)),
		)
	default:
		availW := max(20, fullW-(max(0, L.PaneX-2)+2+1+max(max(0, L.PaneX-1), L.ScrollGap+1)))
		displayRows, tsW, hasLevel, prefixW := buildLogDisplayRows(filteredLogs, availW)
		logViewH := max(0, logBodyRect.H-2*logPadY)
		if logViewH <= 0 {
			chromeH := 7 + 2*logPadY
			if !mergedHeader {
				chromeH = 9 + 2*logPadY
				if stackToolbar {
					chromeH += 1 + L.GapWrapY
				}
			}
			logViewH = max(1, logWinH-chromeH)
		}
		logRightPad := max(0, L.PaneX-1)
		if len(displayRows) > logViewH {
			logRightPad = L.ScrollGap
		}
		effLogSel := 0
		if len(displayRows) > 0 {
			if logFollow {
				effLogSel = len(displayRows) - 1
			} else {
				effLogSel = min(max(0, logSel), len(displayRows)-1)
			}
		}
		selectedRecIdx := -1
		if len(displayRows) > 0 && effLogSel >= 0 && effLogSel < len(displayRows) {
			selectedRecIdx = displayRows[effLogSel].recIdx
		}
		scrollbarMetrics := func(viewH int) (size, limit, travel int) {
			size = min(viewH-1, max(1, int(math.Round(float64(viewH)*float64(viewH)/float64(len(displayRows))))))
			limit = len(displayRows) - viewH
			travel = viewH - size
			return size, limit, travel
		}
		scrollbarSeekTop := func(viewH, localY, grab int) int {
			if viewH < 2 || len(displayRows) <= viewH {
				return effLogSel
			}
			_, limit, travel := scrollbarMetrics(viewH)
			if travel <= 0 {
				return effLogSel
			}
			offset := max(0, min(travel, localY-grab))
			return max(0, min(limit, int(math.Round(float64(offset)*float64(limit)/float64(travel)))))
		}
		renderedPassCountRef.Current = 0
		renderedLastIdxRef.Current = -2
		logBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100),
			OnFocusCapture: func(*m.FocusEvent) {
				logsListFocusedRef.Current.Store(true)
			},
			OnBlurCapture: func(*m.FocusEvent) {
				if !anyUIModalOpen() {
					logsListFocusedRef.Current.Store(false)
				}
			},
			OnMouseDownCapture: func(ev *m.MouseEvent) {
				if ev == nil || ev.Button != m.MouseLeft {
					return
				}
				listW := logBodyRect.W
				viewH := logViewH
				if ev.CurrentTarget != nil {
					if cr := ev.CurrentTarget.ContentRect(); cr.W > 0 {
						listW = cr.W
					}
					if cr := ev.CurrentTarget.ContentRect(); cr.H > 0 {
						viewH = cr.H
					}
				}
				if viewH < 2 || len(displayRows) <= viewH || listW <= 0 || ev.LocalX < listW-1 {
					scrollbarDragRef.Current = false
					return
				}
				size, limit, travel := scrollbarMetrics(viewH)
				scrollbarDragRef.Current = true
				grab := size / 2
				knownTop := -1
				if renderedTopRef.Current >= 0 {
					knownTop = max(0, min(renderedTopRef.Current, limit))
				} else if logFollow {
					knownTop = limit
				}
				if knownTop >= 0 && limit > 0 {
					start := int(math.Round(float64(knownTop) * float64(travel) / float64(limit)))
					if g := ev.LocalY - start; g >= 0 && g < size {
						scrollbarGrabRef.Current = g
						renderedTopRef.Current = knownTop
						if logFollow {
							setLogSelFollow(effLogSel, false)
						}
						return
					}
				}
				scrollbarGrabRef.Current = grab
				nextSel := scrollbarSeekTop(viewH, ev.LocalY, grab)
				renderedTopRef.Current = nextSel
				setLogSelFollow(nextSel, false)
			},
			OnMouseMoveCapture: func(ev *m.MouseEvent) {
				if ev == nil || !scrollbarDragRef.Current {
					return
				}
				if ev.Action != m.MouseDrag {
					scrollbarDragRef.Current = false
					return
				}
				viewH := logViewH
				if ev.CurrentTarget != nil && ev.CurrentTarget.ContentRect().H > 0 {
					viewH = ev.CurrentTarget.ContentRect().H
				}
				if viewH < 2 || len(displayRows) <= viewH {
					return
				}
				nextSel := scrollbarSeekTop(viewH, ev.LocalY, scrollbarGrabRef.Current)
				renderedTopRef.Current = nextSel
				setLogSelFollow(nextSel, false)
			},
			OnMouseUpCapture: func(*m.MouseEvent) {
				scrollbarDragRef.Current = false
			},
			OnWheelCapture: func(ev *m.MouseEvent) {
				if ev.Action == m.MouseWheelUp && logFollow && len(displayRows) > logViewH {
					setLogSelFollow(max(0, len(displayRows)-1-3), false)
				}
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone || len(displayRows) == 0 || selectedRecIdx < 0 {
					return
				}
				isUp := ev.Key == m.KeyUp || (ev.Key == m.KeyRune && ev.Rune == 'k')
				isDown := ev.Key == m.KeyDown || (ev.Key == m.KeyRune && ev.Rune == 'j')
				if !isUp && !isDown {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				recStart := effLogSel
				for recStart > 0 && displayRows[recStart-1].recIdx == selectedRecIdx {
					recStart--
				}
				recEnd := effLogSel
				for recEnd < len(displayRows)-1 && displayRows[recEnd+1].recIdx == selectedRecIdx {
					recEnd++
				}
				recOversize := (recEnd - recStart + 1) > logViewH
				target := effLogSel
				if isUp {
					if recOversize && effLogSel > recStart {
						target = effLogSel - 1
					} else if recStart == 0 {
						target = 0
					} else {
						prevEnd := recStart - 1
						prevRec := displayRows[prevEnd].recIdx
						prevStart := prevEnd
						for prevStart > 0 && displayRows[prevStart-1].recIdx == prevRec {
							prevStart--
						}
						if (prevEnd - prevStart + 1) > logViewH {
							target = prevEnd
						} else {
							target = prevStart
						}
					}
					nextFollow := logFollow
					if logFollow && (target < len(displayRows)-1 || len(displayRows) > logViewH) {
						nextFollow = false
					}
					setLogSelFollow(target, nextFollow)
					return
				}
				if recOversize && effLogSel < recEnd {
					target = effLogSel + 1
				} else if recEnd == len(displayRows)-1 {
					target = len(displayRows) - 1
				} else {
					nextStart := recEnd + 1
					nextRec := displayRows[nextStart].recIdx
					nextEnd := nextStart
					for nextEnd < len(displayRows)-1 && displayRows[nextEnd+1].recIdx == nextRec {
						nextEnd++
					}
					if (nextEnd - nextStart + 1) > logViewH {
						target = nextStart
					} else {
						target = nextEnd
					}
				}
				lastIdx := len(displayRows) - 1
				lastRecIdx := displayRows[lastIdx].recIdx
				lastRecStart := lastIdx
				for lastRecStart > 0 && displayRows[lastRecStart-1].recIdx == lastRecIdx {
					lastRecStart--
				}
				lastRecFits := (len(displayRows) - lastRecStart) <= logViewH
				atTail := target == lastIdx || (displayRows[target].recIdx == lastRecIdx && lastRecFits)
				setLogSelFollow(target, atTail)
			},
		}, m.VirtualList(m.VirtualListProps[logDisplayRow]{
			ID:              "logs-list",
			DefaultSelected: max(0, len(displayRows)-1),
			Items:           displayRows,
			Selected:        &effLogSel,
			ItemHeight:      1,
			ItemKey:         func(r logDisplayRow) string { return r.key },
			Style:           m.NewStyle().WPct(100).HPct(100),
			OnSelect: func(i int, _ logDisplayRow) {
				if len(displayRows) == 0 {
					return
				}
				target := min(max(0, i), len(displayRows)-1)
				lastIdx := len(displayRows) - 1
				lastRecIdx := displayRows[lastIdx].recIdx
				lastRecStart := lastIdx
				for lastRecStart > 0 && displayRows[lastRecStart-1].recIdx == lastRecIdx {
					lastRecStart--
				}
				lastRecFits := (len(displayRows) - lastRecStart) <= logViewH
				atTail := target == lastIdx || (displayRows[target].recIdx == lastRecIdx && lastRecFits)
				if atTail {
					target = lastIdx
				}
				setLogSelFollow(target, atTail)
			},
			RenderItem: func(row logDisplayRow, idx int, selected, focused bool) m.Node {
				page := max(1, logViewH)
				if logBodyRect.H-2*logPadY <= 0 {
					page = 12
				}
				if idx != renderedLastIdxRef.Current+1 || renderedPassCountRef.Current >= page {
					renderedTopRef.Current = idx
					renderedPassCountRef.Current = 1
				} else {
					renderedPassCountRef.Current++
				}
				renderedLastIdxRef.Current = idx
				rowSelected := selected || (selectedRecIdx >= 0 && row.recIdx == selectedRecIdx)
				var parts []m.Node
				if row.cont {
					if prefixW > 0 {
						parts = append(parts, m.Box(m.Props{Style: m.NewStyle().W(prefixW).Fixed()}))
					}
				} else {
					if tsW > 0 {
						tsFG := th.FGSecondary
						if rowSelected {
							tsFG = th.FGHighlight
						}
						tsSt := m.NewStyle().W(tsW + 1).Fixed().FGColor(tsFG).NoWrapText()
						parts = append(parts, m.Text(row.ts, tsSt))
					}
					if hasLevel {
						lvSt := m.NewStyle().W(6).Fixed().NoWrapText()
						switch row.level {
						case "INFO":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(th.FGHighlightStrong).Bold()
							} else {
								lvSt = lvSt.FGColor(selectedAccentFG(th, m.Mix(th.FGSecondary, th.Primary, 0.65), rowSelected))
							}
						case "WARN":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(m.Mix(th.Warning, th.FGHighlightStrong, 0.35)).Bold()
							} else {
								lvSt = lvSt.FGColor(selectedAccentFG(th, th.Warning, rowSelected)).Bold()
							}
						case "ERROR", "FATAL":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(m.Mix(th.Error, th.FGHighlightStrong, 0.35)).Bold()
							} else {
								lvSt = lvSt.FGColor(selectedAccentFG(th, th.Error, rowSelected)).Bold()
							}
						case "DEBUG", "TRACE":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(th.FGHighlightStrong)
							} else if rowSelected {
								lvSt = lvSt.FGColor(th.FGHighlight)
							} else {
								lvSt = lvSt.FGColor(th.FGSecondary).Dim()
							}
						default:
							if rowSelected && focused {
								lvSt = lvSt.FGColor(th.FGHighlightStrong)
							} else if rowSelected {
								lvSt = lvSt.FGColor(th.FGHighlight)
							} else {
								lvSt = lvSt.FGColor(th.FGSecondary)
							}
						}
						parts = append(parts, m.Text(fmt.Sprintf("%-5s", row.level), lvSt))
					}
				}
				bodySt := m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).NoWrapText().Truncate()
				if rowSelected {
					if focused {
						bodySt = bodySt.FGColor(th.FGHighlightStrong).Bold()
					} else {
						bodySt = bodySt.FGColor(th.FGHighlight)
					}
				}
				parts = append(parts, m.Text(row.body, bodySt))
				content := m.HStack(parts...).Gap(0).Style(
					m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
				)
				return listRowFocus(L, th, rowSelected, focused, logRightPad, content)
			},
		}).Key(fmt.Sprintf("logs-list-%d", tailJumpSeq)))
	}

	var cols []m.Node
	cols = append(cols, m.Box(m.Props{
		Key:   "logs-top",
		Style: m.NewStyle().WPct(100).Fixed().Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			if ev != nil && ev.Target != nil {
				focusedTopIDRef.Current = ev.Target.ID()
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				focusedTopIDRef.Current = ""
			}
		},
	}, topBars...))
	if offline && len(logLines) > 0 {
		cols = append(cols, m.Box(m.Props{
			Key:   "logs-offline-note",
			Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0),
		}, m.Text("Not connected to server.", m.NewStyle().FGColor(th.FGSecondary).Truncate())))
	} else if !offline && streamErr != "" && logsErr == "" {
		bannerCol := th.Warning
		if streamStatus == "disconnected" {
			bannerCol = th.Error
		}
		cols = append(cols, m.Box(m.Props{
			Key:   "logs-stream-err",
			Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0),
		}, m.Text(streamErr, m.NewStyle().FGColor(bannerCol).Truncate())))
	}
	cols = append(cols, m.Box(m.Props{
		Key:   "logs-body",
		Ref:   logBodyRef,
		Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(logPadY, 0, logPadY, 0),
	}, logBody))

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			paneFocusedRef.Current.Store(true)
			focusPromRef.Current.onFocusCapture(ev)
			if clickGuard.shouldCancelPending(ev, pendingLogsFocusRef.Current != "") {
				setPendingLogsFocus("")
			}
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			focusPromRef.Current.onBlurOutside(ev)
			clickGuard.onBlurOutside(ev)
			if !anyUIModalOpen() && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil && pendingLogsFocusRef.Current != "" {
					clickGuard.clearOrigin()
					setPendingLogsFocus("")
				}
			}
		},
	}, cols...)
})
