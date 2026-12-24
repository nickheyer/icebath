package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	accessv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/access/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/access/v1/accessv1connect"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
	memoryv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	batchv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
	botsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
	lspv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	projectsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1/projectsv1connect"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
	runnerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

const (
	wsProjSplitBreakpoint   = 150
	wsWide3PaneBreakpoint   = 148
	wsInnerSplitBreakpoint  = 150
	wsWideGridBreakpoint    = 145
	wsProjNarrowBreakpoint  = 144
	wsWide2PaneBreakpoint   = 105
	wsSkillNameColW         = 30
	wsSkillNameCompactW     = 22
	wsSkillTrustColW        = 12
	wsToggleColW            = 3
	wsKanbanStatusColW      = 12
	wsKanbanPrioColW        = 4
	wsKanbanAssigneeColW    = 14
	wsKanbanPrioInputW      = 11
	wsBatchWorkersW         = 12
	wsBatchRowIdxW          = 5
	wsBatchRowStateW        = 12
	wsBatchRowToolsW        = 9
	wsBatchRowToolsCompactW = 5
	wsCronNameInputW        = 26
	wsMcpToolNameColW       = 24
	wsLspStatusMaxW         = 18
	wsBrowserStatusColW     = 13
	wsBrowserActionColW     = 9
	wsCompactLabelColW      = 14
	wsProviderLabelColW     = 12
	wsProviderLabelWideColW = 14
	wsGenStatusColW         = 13
	wsGenActionColW         = wsBrowserActionColW
	wsChatTurnColW          = 6
	wsChatCfgColW           = wsBrowserActionColW
	wsFormStackBreakpoint   = 92
	wsCompactInnerPaneW     = 68
	wsExtTitleCompactW      = 176
	wsWhHdrCompactW         = 172
	wsWhBtnCompactW         = 182
	wsMemStackRightW        = 84
	wsProvLabelWideRightW   = 90
)

type workspaceProps struct {
	app                *state.App
	layout             Layout
	activeTab          string // "automation", "channels", "extensions", "projects"
	onTab              func(string)
	onAutoSection      func(string)
	onExtSection       func(string)
	onChannelsSection  func(string)
	initialAutoSection string
	initialExtSection  string
	navSeq             uint64
	linkRev            uint64
	profile            string
	openChat           func()
	openWidget         func()
	openSettings       func(sec, key string)
}

type wsSubProps struct {
	app               *state.App
	layout            Layout
	linkRev           uint64
	profile           string
	openChat          func()
	openWidget        func()
	openSettings      func(sec, key string)
	onAutoSection     func(string)
	onExtSection      func(string)
	onChannelsSection func(string)
	initialSection    string
	navSeq            uint64
}

var workspaceComp = m.Component(func(c *m.Ctx, p workspaceProps) m.Node {
	th := m.UseTheme(c)
	L := p.layout
	tab := cmp.Or(p.activeTab, "automation")

	appliedNavSeqRef := m.UseRef(c, uint64(0))
	forwardNavSeq := uint64(0)
	if p.navSeq != 0 && p.navSeq != appliedNavSeqRef.Current {
		forwardNavSeq = p.navSeq
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.navSeq != 0 && appliedNavSeqRef.Current != p.navSeq {
			appliedNavSeqRef.Current = p.navSeq
		}
		return nil
	}, p.navSeq)

	subTabs := []subTab{
		{ID: "automation", Label: "Automation"},
		{ID: "channels", Label: "Channels"},
		{ID: "extensions", Label: "Extensions"},
		{ID: "projects", Label: "Projects & Media"},
	}

	sub := wsSubProps{
		app:               p.app,
		layout:            L,
		linkRev:           p.linkRev,
		profile:           p.profile,
		openChat:          p.openChat,
		openWidget:        p.openWidget,
		openSettings:      p.openSettings,
		onAutoSection:     p.onAutoSection,
		onExtSection:      p.onExtSection,
		onChannelsSection: p.onChannelsSection,
		navSeq:            forwardNavSeq,
	}

	var body m.Node
	switch tab {
	case "channels":
		body = wsChannelsComp(sub)
	case "extensions":
		if forwardNavSeq != 0 {
			sub.initialSection = p.initialExtSection
		}
		body = wsExtensionsComp(sub)
	case "projects":
		body = wsProjectsComp(sub)
	default:
		if forwardNavSeq != 0 {
			sub.initialSection = p.initialAutoSection
		}
		body = wsAutomationComp(sub)
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
		renderSubNav(L, th, "work-sub", tab, subTabs, p.onTab),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Clip()}, body),
	)
})

// -----------------------------------------------------------------------------
// Shared workspace helpers
// -----------------------------------------------------------------------------

// wsBusyTracker serializes per-scope async mutations so rapid clicks or key repeats
// cannot fire duplicate RPCs before a re-render disables the triggering button.
type wsBusyTracker struct {
	mu  sync.Mutex
	ops map[string]string
}

func newWsBusyTracker() *wsBusyTracker {
	return &wsBusyTracker{ops: make(map[string]string)}
}

func (b *wsBusyTracker) acquire(scope, op string) (map[string]string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ops[scope] != "" {
		return nil, false
	}
	b.ops[scope] = op
	snap := make(map[string]string, len(b.ops))
	for k, v := range b.ops {
		snap[k] = v
	}
	return snap, true
}

func (b *wsBusyTracker) release(scope string) map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.ops, scope)
	snap := make(map[string]string, len(b.ops))
	for k, v := range b.ops {
		snap[k] = v
	}
	return snap
}

type wsBusyHandle struct {
	tracker *wsBusyTracker
	active  map[string]string
	update  func(map[string]string)
}

func useWsBusy(c *m.Ctx) wsBusyHandle {
	ref := m.UseRef(c, (*wsBusyTracker)(nil))
	if ref.Current == nil {
		ref.Current = newWsBusyTracker()
	}
	active, setActive := m.UseState(c, map[string]string(nil))
	return wsBusyHandle{tracker: ref.Current, active: active, update: setActive}
}

func (h wsBusyHandle) has(scope string) bool {
	return h.active[scope] != ""
}

func (h wsBusyHandle) is(scope, op string) bool {
	return h.active[scope] == op
}

func (h wsBusyHandle) tryLock(scope, op string) (func(), bool) {
	snap, ok := h.tracker.acquire(scope, op)
	if !ok {
		return nil, false
	}
	h.update(snap)
	return func() {
		h.update(h.tracker.release(scope))
	}, true
}

// wsParseUntilTime parses relative durations (such as "+2h", "30m", "1d", "in 45m")
// or absolute dates/times into a future timestamp for scheduled kanban moves.
func wsParseUntilTime(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("Enter a future time (e.g. +2h, +1d, or 2026-05-01 09:00).")
	}
	low := strings.ToLower(s)
	rel := low
	if strings.HasPrefix(rel, "in ") {
		rel = strings.TrimSpace(strings.TrimPrefix(rel, "in "))
	}
	rel = strings.TrimPrefix(rel, "+")
	if strings.HasSuffix(rel, "d") && len(rel) > 1 {
		if days, err := strconv.Atoi(strings.TrimSuffix(rel, "d")); err == nil && days > 0 {
			return now.Add(time.Duration(days) * 24 * time.Hour), nil
		}
	}
	if strings.HasSuffix(rel, "w") && len(rel) > 1 {
		if weeks, err := strconv.Atoi(strings.TrimSuffix(rel, "w")); err == nil && weeks > 0 {
			return now.Add(time.Duration(weeks) * 7 * 24 * time.Hour), nil
		}
	}
	if dur, err := time.ParseDuration(rel); err == nil && dur > 0 {
		return now.Add(dur), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		if !t.After(now) {
			return time.Time{}, errors.New("Scheduled time must be in the future.")
		}
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			if layout == "2006-01-02" {
				t = time.Date(t.Year(), t.Month(), t.Day(), 9, 0, 0, 0, now.Location())
			}
			if !t.After(now) {
				return time.Time{}, errors.New("Scheduled time must be in the future.")
			}
			return t, nil
		}
	}
	if t, err := time.ParseInLocation("15:04", s, now.Location()); err == nil {
		cand := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
		if !cand.After(now) {
			cand = cand.Add(24 * time.Hour)
		}
		return cand, nil
	}
	return time.Time{}, errors.New("Use a relative duration (+30m, +2h, +1d) or date/time (2026-05-01 09:00).")
}

type wsNavItem struct {
	ID         string
	Label      string
	ShortLabel string
	Count      string
}

func wsPaneTitle(th m.Theme, title string) m.Node {
	return m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate().PadTRBL(0, 1, 0, 0))
}

func wsScrollRightPad(L Layout, scrolling bool) int {
	if scrolling {
		return L.ScrollGap
	}
	return L.PaneX
}

func wsWillScroll(winH, chrome, estRows int) bool {
	if winH <= 0 {
		return estRows > 20
	}
	return estRows > max(1, winH-chrome)
}

func wsPaneWrapScroll(L Layout, scrolling bool, children ...m.Node) m.Node {
	return m.VStack(children...).Gap(L.GapBlock).Style(
		m.NewStyle().WPct(100).PadTRBL(1, wsScrollRightPad(L, scrolling), 1, L.PaneX),
	)
}

func wsCompactCardWrap(L Layout, scrolling, flushBottom bool, children ...m.Node) m.Node {
	bottomPad := 1
	if flushBottom {
		bottomPad = 0
	}
	return m.VStack(children...).Gap(0).Style(
		m.NewStyle().WPct(100).PadTRBL(0, wsScrollRightPad(L, scrolling), bottomPad, L.PaneX),
	)
}

func wsStatusCell(th m.Theme, label string, fg m.Color, width int) m.Node {
	if !fg.IsSet() {
		fg = th.FGSecondary
	}
	return m.Text(label, m.NewStyle().FGColor(fg).Bold().W(width).Fixed().Truncate())
}

func wsHeaderWithRefresh(L Layout, th m.Theme, refresh m.Node, leading ...m.Node) m.Node {
	parts := make([]m.Node, 0, len(leading)+2)
	for _, n := range leading {
		if n != nil {
			parts = append(parts, n)
		}
	}
	if len(parts) > 0 && refresh != nil {
		parts = append(parts, m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()))
	}
	if refresh != nil {
		parts = append(parts, refresh)
	}
	return m.HStack(parts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
}

func wsMicroCountLabel(title string, count int) string {
	if count > 0 {
		return fmt.Sprintf("%s (%d)", title, count)
	}
	return title
}

func wsMicroHeaderRow(L Layout, th m.Theme, label string, trailing ...m.Node) m.Node {
	parts := make([]m.Node, 0, 1+len(trailing))
	parts = append(parts, m.Box(m.Props{
		Style: m.NewStyle().Grow(1).MinW(0).Row().Align(m.AlignCenter).Clip(),
	}, microLabel(th, label)))
	for _, n := range trailing {
		if n != nil {
			parts = append(parts, n)
		}
	}
	return m.HStack(parts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter))
}

func wsIsTrailingStopWord(w string) bool {
	switch w {
	case "and", "or", "with", "your", "the", "a", "an", "of", "to", "for", "in", "on", "by", "its", "via", "from", "requires", "needs":
		return true
	default:
		return false
	}
}

func wsTruncateClean(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if maxRunes <= 0 || len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 2 {
		return string(r[:maxRunes])
	}
	cut := string(r[:maxRunes-1])
	snappedClause := false
	// Prefer a clause boundary (comma or semicolon) in the second half before the cutoff.
	for i := maxRunes - 1; i >= maxRunes/2; i-- {
		if (r[i] == ',' || r[i] == ';') && (i+1 >= len(r) || !unicode.IsDigit(r[i+1])) {
			cut = string(r[:i])
			snappedClause = true
			break
		}
	}
	// Otherwise snap back to the prior word boundary when the cutoff splits a word.
	if !snappedClause && !unicode.IsSpace(r[maxRunes-1]) {
		if sp := strings.LastIndexFunc(cut, unicode.IsSpace); sp > 0 && len([]rune(cut[:sp])) >= maxRunes/2 {
			cut = cut[:sp]
		}
	}
	// Strip trailing punctuation and dangling stop words so descriptions never end mid-phrase.
	for {
		cut = strings.TrimRight(cut, " \t,.;:-/")
		sp := strings.LastIndexFunc(cut, unicode.IsSpace)
		if sp <= 0 {
			break
		}
		lastWord := strings.ToLower(strings.Trim(cut[sp+1:], ",.;:-/"))
		if !wsIsTrailingStopWord(lastWord) {
			break
		}
		cut = cut[:sp]
	}
	cut = strings.TrimRight(cut, " \t,.;:-/")
	if cut == "" {
		return string(r[:maxRunes-1]) + "…"
	}
	return cut + "…"
}

func wsKeyed(key string, node m.Node) m.Node {
	if el, ok := node.(*m.Element); ok {
		return el.Key(key)
	}
	return m.Box(m.Props{Style: m.NewStyle().WPct(100)}, node).Key(key)
}

func wsPlural(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func wsIsUnimplemented(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "unimplemented") || strings.Contains(low, "not implemented")
}

func wsIsFailedPrecondition(err error) bool {
	if err == nil {
		return false
	}
	var ce *connect.Error
	return errors.As(err, &ce) && ce.Code() == connect.CodeFailedPrecondition
}

func wsEscapeKey(fn func()) func(*m.KeyEvent) {
	return func(ev *m.KeyEvent) {
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if fn != nil {
				fn()
			}
		}
	}
}

func wsLastNonEmptyLine(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if clean := state.CleanText(lines[i]); clean != "" {
			return clean
		}
	}
	return ""
}

func wsErrMessage(err error) (msg string, unimpl bool) {
	if err == nil {
		return "", false
	}
	if wsIsUnimplemented(err) {
		return "Not enabled on this server.", true
	}
	return state.ErrorMessage(err), false
}

func wsEmptyOrErr(th m.Theme, loading bool, loadLabel, errMsg string, unimpl bool, emptyMsg string) m.Node {
	if loading {
		return m.Spinner(m.SpinnerProps{Label: loadLabel})
	}
	if errMsg != "" {
		col := th.Error
		if unimpl {
			col = th.FGSecondary
		}
		return m.Text(errMsg, m.NewStyle().FGColor(col).WrapMode(m.WrapWord))
	}
	return m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
}

func wsCleanLabel(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	s = strings.NewReplacer("_", " ", "-", " ").Replace(s)
	fields := strings.Fields(s)
	for i, f := range fields {
		r := []rune(f)
		if len(r) > 0 {
			r[0] = unicode.ToUpper(r[0])
			fields[i] = string(r)
		}
	}
	return strings.Join(fields, " ")
}

func wsSkillDisplayName(raw string) string {
	if pfx, rest, ok := strings.Cut(raw, ":"); ok && strings.HasPrefix(rest, pfx+"-") {
		return pfx + ":" + strings.TrimPrefix(rest, pfx+"-")
	}
	return raw
}

func wsOneLineSummary(s string) string {
	s = state.CleanText(s)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		line = strings.TrimLeft(line, "# ")
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			line = strings.TrimSpace(line[2:])
		}
		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "__", "")
		line = strings.ReplaceAll(line, "`", "")
		if fields := strings.Fields(line); len(fields) > 0 {
			return strings.Join(fields, " ")
		}
	}
	return ""
}

// wsCleanCatalogSummary strips trailing parenthetical glosses containing scripts
// that render as tofu boxes in monospace fonts when readable text precedes them.
// It is used only for built-in Skills catalog table summaries.
func wsCleanCatalogSummary(s string) string {
	s = wsOneLineSummary(s)
	if s == "" || !hasUnsupportedTerminalScript(s) {
		return s
	}
	trail := ""
	body := strings.TrimSpace(s)
	if n := len(body); n > 0 && (body[n-1] == '.' || body[n-1] == '!' || body[n-1] == '?') {
		trail = body[n-1:]
		body = strings.TrimSpace(body[:n-1])
	}
	for {
		var openTok, closeTok string
		switch {
		case strings.HasSuffix(body, ")"):
			openTok, closeTok = "(", ")"
		case strings.HasSuffix(body, "）"):
			openTok, closeTok = "（", "）"
		default:
			goto done
		}
		openIdx := strings.LastIndex(body, openTok)
		if openIdx <= 0 {
			break
		}
		inner := body[openIdx+len(openTok) : len(body)-len(closeTok)]
		if !hasUnsupportedTerminalScript(inner) {
			break
		}
		prefix := strings.TrimSpace(body[:openIdx])
		if prefix == "" {
			break
		}
		body = prefix
	}
done:
	if trail != "" && body != "" {
		last := body[len(body)-1]
		if last != '.' && last != '!' && last != '?' {
			body += trail
		}
	}
	return body
}

func wsSkillDisplayPath(rawPath, skillsDir string) string {
	cleanPath := wsCleanPath(rawPath)
	if cleanPath == "" {
		return ""
	}
	if cleanBase := wsCleanPath(skillsDir); cleanBase != "" {
		if rel, err := filepath.Rel(cleanBase, cleanPath); err == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return wsMiddleTruncatePath(wsShortHomePath(cleanPath), 48)
}

func wsMiddleTruncatePath(path string, maxRunes int) string {
	r := []rune(path)
	if maxRunes <= 0 || len(r) <= maxRunes {
		return path
	}
	parts := strings.Split(path, "/")
	if len(parts) >= 4 {
		tail := strings.Join(parts[len(parts)-2:], "/")
		head := parts[0]
		if head == "" && len(parts) > 1 {
			head = "/" + parts[1]
		}
		cand := head + "/…/" + tail
		if len([]rune(cand)) <= maxRunes {
			return cand
		}
		shortTail := "…/" + tail
		if len([]rune(shortTail)) <= maxRunes {
			return shortTail
		}
	}
	if maxRunes <= 4 {
		return string(r[len(r)-maxRunes:])
	}
	keepHead := (maxRunes - 1) / 3
	keepTail := maxRunes - 1 - keepHead
	return string(r[:keepHead]) + "…" + string(r[len(r)-keepTail:])
}

func wsEnsurePeriod(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	last := s[len(s)-1]
	if last == '.' || last == '!' || last == '?' {
		return s
	}
	return s + "."
}

func wsFormatTime(ts interface {
	IsValid() bool
	AsTime() time.Time
}) string {
	if ts == nil || !ts.IsValid() {
		return ""
	}
	t := ts.AsTime()
	if t.IsZero() {
		return ""
	}
	now := time.Now()
	d := t.Sub(now)
	if d < 0 {
		ago := -d
		switch {
		case ago < time.Minute:
			return "just now"
		case ago < time.Hour:
			return fmt.Sprintf("%dm ago", int(ago.Minutes()))
		case ago < 24*time.Hour:
			return fmt.Sprintf("%dh ago", int(ago.Hours()))
		default:
			return t.Local().Format("Jan 2 15:04")
		}
	}
	switch {
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("in %dh", int(d.Hours()))
	default:
		return t.Local().Format("Jan 2 15:04")
	}
}

func wsStateColor(th m.Theme, st string) m.Color {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "ok", "scheduled", "active", "connected", "running", "ready", "complete", "completed", "done", "allowed", "on", "delivered", "succeeded", "installed", "accepted", "received":
		return th.Success
	case "paused", "pending", "waiting", "connecting", "starting", "queued", "deferred", "blocked", "warning", "changed", "held", "stale", "outdated", "interrupted", "unknown", "left":
		return th.Warning
	case "error", "failed", "failing", "broken", "denied", "refused", "stopped", "dead", "missing":
		return th.Error
	case "working", "in_progress", "in progress", "live", "sending", "coalesced":
		return th.Primary
	default:
		return th.FGSecondary
	}
}

func wsRenderMasterNav(L Layout, th m.Theme, id string, items []wsNavItem, selectedID string, onSelect func(string)) m.Node {
	selIdx := 0
	for i, it := range items {
		if it.ID == selectedID {
			selIdx = i
			break
		}
	}
	return m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, 0, 1, 0)},
		m.VirtualList(m.VirtualListProps[wsNavItem]{
			ID:         id,
			Items:      items,
			Selected:   &selIdx,
			AutoFocus:  true,
			ItemHeight: 1,
			ItemKey:    func(it wsNavItem) string { return it.ID },
			Style:      m.NewStyle().WPct(100).H(len(items)).Fixed(),
			OnSelect: func(_ int, it wsNavItem) {
				if onSelect != nil {
					onSelect(it.ID)
				}
			},
			OnActivate: func(_ int, it wsNavItem) {
				if onSelect != nil {
					onSelect(it.ID)
				}
			},
			RenderItem: func(it wsNavItem, _ int, selected, focused bool) m.Node {
				lblSt := m.NewStyle().Grow(1).MinW(0).NoWrapText().Truncate()
				cntSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()
				if selected {
					if focused {
						lblSt = lblSt.FGColor(th.FGHighlightStrong).Bold()
						cntSt = cntSt.FGColor(th.FGHighlight)
					} else {
						lblSt = lblSt.FGColor(th.FGHighlight).Bold()
						cntSt = cntSt.FGColor(th.FGSecondary)
					}
				}
				parts := []m.Node{m.Text(it.Label, lblSt)}
				if it.Count != "" {
					parts = append(parts, m.Text(it.Count, cntSt))
				}
				return listRowFocus(L, th, selected, focused, max(0, L.PaneX-1),
					m.HStack(parts...).Gap(L.GapInline).Style(
						m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
					),
				)
			},
		}),
	)
}

// wsHumanizeCron converts common 5-field cron expressions into short readable labels
// and returns the cleaned raw expression for complex schedules.
func wsHumanizeCron(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	switch strings.ToLower(s) {
	case "@hourly":
		return "Hourly"
	case "@daily", "@midnight":
		return "Daily 00:00"
	case "@weekly":
		return "Weekly"
	case "@monthly":
		return "Monthly"
	case "@yearly", "@annually":
		return "Yearly"
	}
	fields := strings.Fields(s)
	if len(fields) != 5 {
		return s
	}
	minF, hourF, domF, monF, dowF := fields[0], fields[1], fields[2], fields[3], fields[4]

	if minF == "*" && hourF == "*" && domF == "*" && monF == "*" && dowF == "*" {
		return "Every minute"
	}
	if strings.HasPrefix(minF, "*/") && hourF == "*" && domF == "*" && monF == "*" && dowF == "*" {
		if n, err := strconv.Atoi(strings.TrimPrefix(minF, "*/")); err == nil && n > 0 {
			if n == 1 {
				return "Every minute"
			}
			return fmt.Sprintf("Every %dm", n)
		}
	}
	if strings.HasPrefix(hourF, "*/") && domF == "*" && monF == "*" && dowF == "*" {
		if mVal, merr := strconv.Atoi(minF); merr == nil && mVal == 0 {
			if hVal, herr := strconv.Atoi(strings.TrimPrefix(hourF, "*/")); herr == nil && hVal > 0 {
				if hVal == 1 {
					return "Hourly"
				}
				return fmt.Sprintf("Every %dh", hVal)
			}
		}
	}
	if hourF == "*" && domF == "*" && monF == "*" && dowF == "*" {
		if mVal, err := strconv.Atoi(minF); err == nil && mVal >= 0 && mVal <= 59 {
			if mVal == 0 {
				return "Hourly"
			}
			return fmt.Sprintf("Hourly :%02d", mVal)
		}
	}

	mVal, merr := strconv.Atoi(minF)
	hVal, herr := strconv.Atoi(hourF)
	if merr != nil || herr != nil || mVal < 0 || mVal > 59 || hVal < 0 || hVal > 23 {
		return s
	}
	hm := fmt.Sprintf("%02d:%02d", hVal, mVal)

	if domF == "*" && monF == "*" {
		lowDow := strings.ToLower(dowF)
		switch lowDow {
		case "*":
			return "Daily " + hm
		case "1-5", "mon-fri":
			return "Weekdays " + hm
		case "0,6", "6,0", "sat,sun", "sun,sat":
			return "Weekends " + hm
		}
		if day, ok := wsCronDayName(lowDow); ok {
			return day + " " + hm
		}
		if parts := strings.Split(lowDow, ","); len(parts) >= 2 && len(parts) <= 3 {
			days := make([]string, 0, len(parts))
			allOK := true
			for _, pt := range parts {
				if d, ok := wsCronDayName(strings.TrimSpace(pt)); ok {
					days = append(days, d)
				} else {
					allOK = false
					break
				}
			}
			if allOK {
				return strings.Join(days, "/") + " " + hm
			}
		}
	}
	if domF != "*" && monF == "*" && dowF == "*" {
		if dom, err := strconv.Atoi(domF); err == nil && dom >= 1 && dom <= 31 {
			return fmt.Sprintf("Day %d %s", dom, hm)
		}
	}
	return s
}

func wsCronDayName(tok string) (string, bool) {
	switch tok {
	case "0", "7", "sun":
		return "Sun", true
	case "1", "mon":
		return "Mon", true
	case "2", "tue":
		return "Tue", true
	case "3", "wed":
		return "Wed", true
	case "4", "thu":
		return "Thu", true
	case "5", "fri":
		return "Fri", true
	case "6", "sat":
		return "Sat", true
	default:
		return "", false
	}
}

func wsLooksLikeHexSHA(s string) bool {
	if len(s) < 6 || len(s) > 40 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// wsParseWorktreeLine parses one line of git worktree list output into path, short commit, and branch.
func wsParseWorktreeLine(raw string) (path, commit, branch string) {
	line := strings.TrimSpace(state.CleanText(raw))
	if line == "" {
		return "", "", ""
	}
	splitPrefix := func(prefix string) (string, string) {
		prefix = strings.TrimSpace(prefix)
		if sp := strings.LastIndexAny(prefix, " \t"); sp > 0 {
			cand := strings.TrimSpace(prefix[sp+1:])
			if wsLooksLikeHexSHA(cand) {
				if len(cand) > 8 {
					cand = cand[:8]
				}
				return strings.TrimSpace(prefix[:sp]), cand
			}
		}
		return prefix, ""
	}
	if lb, rb := strings.LastIndexByte(line, '['), strings.LastIndexByte(line, ']'); lb > 0 && rb > lb {
		branch = strings.TrimSpace(line[lb+1 : rb])
		path, commit = splitPrefix(line[:lb])
		return path, commit, branch
	}
	if lp, rp := strings.LastIndexByte(line, '('), strings.LastIndexByte(line, ')'); lp > 0 && rp > lp {
		tag := strings.TrimSpace(line[lp+1 : rp])
		if strings.EqualFold(tag, "detached head") {
			branch = "detached"
		} else {
			branch = tag
		}
		path, commit = splitPrefix(line[:lp])
		return path, commit, branch
	}
	fields := strings.Fields(line)
	if len(fields) >= 3 && wsLooksLikeHexSHA(fields[1]) {
		sha := fields[1]
		if len(sha) > 8 {
			sha = sha[:8]
		}
		return fields[0], sha, strings.Trim(strings.Join(fields[2:], " "), "[]()")
	}
	if len(fields) == 2 && wsLooksLikeHexSHA(fields[1]) {
		sha := fields[1]
		if len(sha) > 8 {
			sha = sha[:8]
		}
		return fields[0], sha, ""
	}
	return line, "", ""
}

// wsShortHomePath replaces the current user's home directory prefix with "~".
func wsShortHomePath(path string) string {
	cleanPath := strings.TrimRight(strings.TrimSpace(path), "/")
	if cleanPath == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		home = strings.TrimRight(home, "/")
		if cleanPath == home {
			return "~"
		}
		if strings.HasPrefix(cleanPath, home+"/") {
			return "~" + strings.TrimPrefix(cleanPath, home)
		}
	}
	return cleanPath
}

// wsShortWorktreePath returns "Main" when path matches repo, a relative path inside repo,
// or a home-shortened path.
func wsShortWorktreePath(path, repo string) string {
	cleanPath := strings.TrimRight(strings.TrimSpace(path), "/")
	cleanRepo := strings.TrimRight(strings.TrimSpace(repo), "/")
	if cleanPath == "" {
		return ""
	}
	if cleanRepo != "" {
		if cleanPath == cleanRepo {
			return "Main"
		}
		if strings.HasPrefix(cleanPath, cleanRepo+"/") {
			return "./" + strings.TrimPrefix(cleanPath, cleanRepo+"/")
		}
	}
	return wsShortHomePath(cleanPath)
}

func wsSummaryRow(L Layout, th m.Theme, label, val string, valFG m.Color) m.Node {
	if !valFG.IsSet() {
		valFG = th.FG
	}
	return m.HStack(
		m.Text(label, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
		m.Text(val, m.NewStyle().FGColor(valFG).Bold().NoWrapText().Fixed()),
	).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
}

func wsCleanPath(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	return filepath.Clean(s)
}

func wsWorktreeState(th m.Theme, raw string) (string, m.Color) {
	low := strings.ToLower(strings.TrimSpace(state.CleanText(raw)))
	switch {
	case low == "keep":
		return "Keep", th.Success
	case strings.HasPrefix(low, "reap"):
		return wsCleanLabel(low), th.Warning
	case low == "dirty":
		return "Dirty", th.Warning
	case low == "unpushed":
		return "Unpushed", th.Warning
	case low == "archived", low == "discarded", low == "removed":
		return wsCleanLabel(low), th.FGSecondary
	case low == "missing":
		return "Missing", th.Error
	case low == "locked":
		return "Locked", th.Warning
	case low == "":
		return "Active", th.FGSecondary
	default:
		return wsCleanLabel(low), wsStateColor(th, low)
	}
}

func wsSectionBar(L Layout, th m.Theme, idPrefix, active string, items []subTab, onSelect func(string)) m.Node {
	btns := make([]m.Node, 0, len(items))
	for _, it := range items {
		item := it
		lbl := item.Label
		if item.Badge != "" {
			lbl += " " + item.Badge
		}
		btns = append(btns, flushTabBtn(idPrefix+"-"+item.ID, lbl, item.ID == active, false, func() {
			onSelect(item.ID)
		}))
	}
	gap := L.GapCol
	if len(items) >= 5 {
		gap = L.GapInline
	}
	return m.VStack(
		m.HStack(btns...).Gap(gap).Style(
			m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadXY(L.PaneX, 0).Clip(),
		),
		m.Divider(),
	).Style(m.NewStyle().WPct(100).Fixed())
}

// =============================================================================
// Sub-tab 1: Automation (Cron, Loops, Batches, Kanban, Webhooks, Runner)
// =============================================================================

var wsAutomationComp = m.Component(func(c *m.Ctx, p wsSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	initSec := "cron"
	if p.navSeq != 0 && p.initialSection != "" {
		initSec = p.initialSection
	}
	section, setSection := m.UseState(c, initSec)
	appliedNavSeqRef := m.UseRef(c, uint64(0))
	autoBusy := useWsBusy(c)

	// Cron state + New/Edit Job form + server-populated delivery target picker.
	cronResp, setCronResp := m.UseState(c, (*cronv1.ListResponse)(nil))
	cronLoading, setCronLoading := m.UseState(c, false)
	cronErr, setCronErr := m.UseState(c, "")
	cronUnimpl, setCronUnimpl := m.UseState(c, false)
	confirmDelCron, setConfirmDelCron := m.UseState(c, "")

	newJobOpen, setNewJobOpen := m.UseState(c, false)
	editingJobID, setEditingJobID := m.UseState(c, "")
	newJobName, setNewJobName := m.UseState(c, "")
	newJobSched, setNewJobSched := m.UseState(c, "")
	newJobPrompt, setNewJobPrompt := m.UseState(c, "")
	newJobDeliver, setNewJobDeliver := m.UseState(c, "")
	newJobSaving, setNewJobSaving := m.UseState(c, false)
	schedPreview, setSchedPreview := m.UseState(c, "")
	schedPreviewErr, setSchedPreviewErr := m.UseState(c, "")
	cronPreviewSeqRef := m.UseRef(c, &atomic.Uint64{})
	deliverOpts, setDeliverOpts := m.UseState(c, []*configv1.Option(nil))
	deliverLoading, setDeliverLoading := m.UseState(c, false)
	deliverNote, setDeliverNote := m.UseState(c, "")

	// Loops state.
	loopsResp, setLoopsResp := m.UseState(c, (*loopsv1.ListResponse)(nil))
	loopsLoading, setLoopsLoading := m.UseState(c, false)
	loopsErr, setLoopsErr := m.UseState(c, "")
	loopsUnimpl, setLoopsUnimpl := m.UseState(c, false)
	editLoopKey, setEditLoopKey := m.UseState(c, "")
	editLoopWritable, setEditLoopWritable := m.UseState(c, "")
	editLoopSaving, setEditLoopSaving := m.UseState(c, false)
	loopOpBusyRef := m.UseRef(c, &atomic.Bool{})
	loopOpBusyKey, setLoopOpBusyKey := m.UseState(c, "")

	// Batches state.
	batchResp, setBatchResp := m.UseState(c, (*batchv1.ListResponse)(nil))
	batchLoading, setBatchLoading := m.UseState(c, false)
	batchErr, setBatchErr := m.UseState(c, "")
	batchUnimpl, setBatchUnimpl := m.UseState(c, false)
	selBatch, setSelBatch := m.UseState(c, "")
	selBatchRef := m.UseRef(c, "")
	selBatchRef.Current = selBatch
	batchDetail, setBatchDetail := m.UseState(c, (*batchv1.GetResponse)(nil))
	batchRows, setBatchRows := m.UseState(c, []*batchv1.Row(nil))
	batchRowsLoading, setBatchRowsLoading := m.UseState(c, false)
	batchSeqRef := m.UseRef(c, &atomic.Uint64{})
	batchOpBusyRef := m.UseRef(c, &atomic.Bool{})
	batchOpBusyKey, setBatchOpBusyKey := m.UseState(c, "")
	newBatchOpen, setNewBatchOpen := m.UseState(c, false)
	newBatchName, setNewBatchName := m.UseState(c, "")
	newBatchDataset, setNewBatchDataset := m.UseState(c, "")
	newBatchWorkers, setNewBatchWorkers := m.UseState(c, "")
	newBatchDist, setNewBatchDist := m.UseState(c, "")
	newBatchStarting, setNewBatchStarting := m.UseState(c, false)
	confirmDelBatch, setConfirmDelBatch := m.UseState(c, "")

	// Kanban state.
	boardsResp, setBoardsResp := m.UseState(c, (*kanbanv1.BoardsResponse)(nil))
	kanbanLoading, setKanbanLoading := m.UseState(c, false)
	kanbanErr, setKanbanErr := m.UseState(c, "")
	kanbanUnimpl, setKanbanUnimpl := m.UseState(c, false)
	selBoard, setSelBoard := m.UseState(c, "")
	selBoardRef := m.UseRef(c, "")
	selBoardRef.Current = selBoard
	tasksResp, setTasksResp := m.UseState(c, (*kanbanv1.TasksResponse)(nil))
	tasksLoading, setTasksLoading := m.UseState(c, false)
	selTaskIdx, setSelTaskIdx := m.UseState(c, 0)
	selTaskIDRef := m.UseRef(c, "")
	kbStatusFilter, setKbStatusFilter := m.UseState(c, "")
	kbStatusFilterRef := m.UseRef(c, "")
	kbStatusFilterRef.Current = kbStatusFilter
	kanbanSeqRef := m.UseRef(c, &atomic.Uint64{})
	kbMoveBusyRef := m.UseRef(c, &atomic.Bool{})
	kbMoveBusyKey, setKbMoveBusyKey := m.UseState(c, "")
	kbShowArchived, setKbShowArchived := m.UseState(c, false)
	kbShowArchivedRef := m.UseRef(c, false)
	kbShowArchivedRef.Current = kbShowArchived
	kbReasonTaskID, setKbReasonTaskID := m.UseState(c, "")
	kbReasonVerb, setKbReasonVerb := m.UseState(c, "")
	kbReasonLabel, setKbReasonLabel := m.UseState(c, "")
	kbReasonText, setKbReasonText := m.UseState(c, "")
	kbReasonReq, setKbReasonReq := m.UseState(c, false)
	kbReasonAsks, setKbReasonAsks := m.UseState(c, false)
	kbReasonNeedsUntil, setKbReasonNeedsUntil := m.UseState(c, false)
	kbReasonUntil, setKbReasonUntil := m.UseState(c, "")
	kbConfirmDelTask, setKbConfirmDelTask := m.UseState(c, "")
	newTaskOpen, setNewTaskOpen := m.UseState(c, false)
	newTaskTitle, setNewTaskTitle := m.UseState(c, "")
	newTaskPrio, setNewTaskPrio := m.UseState(c, "0")
	newTaskSaving, setNewTaskSaving := m.UseState(c, false)

	// Kanban task inspect, edit, assign, and comment modal state.
	kbModalOpen, setKbModalOpen := m.UseState(c, false)
	kbModalTaskID, setKbModalTaskID := m.UseState(c, "")
	kbModalBoard, setKbModalBoard := m.UseState(c, "")
	kbModalLoading, setKbModalLoading := m.UseState(c, false)
	kbModalResp, setKbModalResp := m.UseState(c, (*kanbanv1.TaskResponse)(nil))
	kbModalErr, setKbModalErr := m.UseState(c, "")
	kbEditTitle, setKbEditTitle := m.UseState(c, "")
	kbEditPrio, setKbEditPrio := m.UseState(c, "0")
	kbEditBody, setKbEditBody := m.UseState(c, "")
	kbEditBodyFocused, setKbEditBodyFocused := m.UseState(c, false)
	kbEditAssignee, setKbEditAssignee := m.UseState(c, "")
	kbCommentText, setKbCommentText := m.UseState(c, "")
	kbModalSeqRef := m.UseRef(c, &atomic.Uint64{})

	// Webhooks state.
	hooksResp, setHooksResp := m.UseState(c, (*webhooksv1.ListResponse)(nil))
	hooksLoading, setHooksLoading := m.UseState(c, false)
	hooksErr, setHooksErr := m.UseState(c, "")
	hooksUnimpl, setHooksUnimpl := m.UseState(c, false)
	whDeliveries, setWhDeliveries := m.UseState(c, []*webhooksv1.Delivery(nil))
	selWebhook, setSelWebhook := m.UseState(c, "")
	selWebhookRef := m.UseRef(c, "")
	selWebhookRef.Current = selWebhook
	whSeqRef := m.UseRef(c, &atomic.Uint64{})
	newWhOpen, setNewWhOpen := m.UseState(c, false)
	newWhName, setNewWhName := m.UseState(c, "")
	newWhEvents, setNewWhEvents := m.UseState(c, "")
	newWhPrompt, setNewWhPrompt := m.UseState(c, "")
	newWhDeliver, setNewWhDeliver := m.UseState(c, "")
	newWhSaving, setNewWhSaving := m.UseState(c, false)
	whRotatedName, setWhRotatedName := m.UseState(c, "")
	whRotatedSecret, setWhRotatedSecret := m.UseState(c, "")
	confirmDelWh, setConfirmDelWh := m.UseState(c, "")

	// Runner state.
	runnerRuns, setRunnerRuns := m.UseState(c, (*runnerv1.ListResponse)(nil))
	runnerSvcs, setRunnerSvcs := m.UseState(c, []*runnerv1.Service(nil))
	runnerDelivs, setRunnerDelivs := m.UseState(c, []*runnerv1.Queued(nil))
	runnerLoading, setRunnerLoading := m.UseState(c, false)
	runnerErr, setRunnerErr := m.UseState(c, "")
	runnerUnimpl, setRunnerUnimpl := m.UseState(c, false)
	confirmDropDeliv, setConfirmDropDeliv := m.UseState(c, "")

	clearKbTaskPrompts := func() {
		setKbReasonVerb("")
		setKbReasonTaskID("")
		setKbReasonLabel("")
		setKbReasonText("")
		setKbReasonReq(false)
		setKbReasonAsks(false)
		setKbReasonNeedsUntil(false)
		setKbReasonUntil("")
		setKbConfirmDelTask("")
	}

	switchSection := func(next string) {
		setConfirmDelCron("")
		setConfirmDelBatch("")
		setConfirmDelWh("")
		setConfirmDropDeliv("")
		clearKbTaskPrompts()
		setSection(next)
	}

	reloadDeliverOpts := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setDeliverLoading(true)
		go func() {
			defer setDeliverLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Options(ctx, &configv1.OptionsRequest{
				Profile: p.profile,
				Picks:   "deliver",
			})
			if err != nil {
				return
			}
			if resp != nil {
				setDeliverOpts(resp.GetOptions())
				setDeliverNote(state.CleanText(resp.GetNote()))
			}
		}()
	}

	reloadCron := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setCronLoading(true)
		setCronErr("")
		setCronUnimpl(false)
		go func() {
			defer setCronLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).List(ctx, &cronv1.ListRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setCronErr(msg)
				setCronUnimpl(unimpl)
				return
			}
			setCronResp(resp)
		}()
	}

	reloadLoops := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setLoopsLoading(true)
		setLoopsErr("")
		setLoopsUnimpl(false)
		go func() {
			defer setLoopsLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := loopsv1connect.NewLoopsServiceClient(cli.Conn()).List(ctx, &loopsv1.ListRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setLoopsErr(msg)
				setLoopsUnimpl(unimpl)
				return
			}
			setLoopsResp(resp)
		}()
	}

	loadBatchDetail := func(name string) {
		cli := p.app.Client()
		if cli == nil || name == "" {
			return
		}
		seq := batchSeqRef.Current.Add(1)
		setBatchRowsLoading(true)
		go func() {
			defer func() {
				if batchSeqRef.Current.Load() == seq {
					setBatchRowsLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := batchv1connect.NewBatchServiceClient(cli.Conn())
			if det, err := svc.Get(ctx, &batchv1.NameRequest{Profile: p.profile, Name: name}); err == nil && batchSeqRef.Current.Load() == seq {
				setBatchDetail(det)
			}
			if rows, err := svc.Rows(ctx, &batchv1.RowsRequest{Profile: p.profile, Name: name, Limit: 60}); err == nil && rows != nil && batchSeqRef.Current.Load() == seq {
				setBatchRows(rows.GetRows())
			}
		}()
	}

	reloadBatches := func(prefer string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setBatchLoading(true)
		setBatchErr("")
		setBatchUnimpl(false)
		go func() {
			defer setBatchLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := batchv1connect.NewBatchServiceClient(cli.Conn()).List(ctx, &batchv1.ListRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setBatchErr(msg)
				setBatchUnimpl(unimpl)
				return
			}
			setBatchResp(resp)
			list := resp.GetBatches()
			if len(list) == 0 {
				batchSeqRef.Current.Add(1)
				setBatchRowsLoading(false)
				selBatchRef.Current = ""
				setSelBatch("")
				setBatchDetail(nil)
				setBatchRows(nil)
				return
			}
			curBatch := selBatchRef.Current
			want := prefer
			if want == "" {
				want = curBatch
			}
			next := ""
			if want != "" {
				for _, b := range list {
					if b.GetOptions().GetName() == want {
						next = want
						break
					}
				}
			}
			if next == "" {
				next = list[0].GetOptions().GetName()
			}
			if next == "" {
				batchSeqRef.Current.Add(1)
				setBatchRowsLoading(false)
				selBatchRef.Current = ""
				setSelBatch("")
				setBatchDetail(nil)
				setBatchRows(nil)
				return
			}
			if next != curBatch {
				setBatchDetail(nil)
				setBatchRows(nil)
			}
			selBatchRef.Current = next
			setSelBatch(next)
			loadBatchDetail(next)
		}()
	}

	closeNewBatch := func() {
		setNewBatchOpen(false)
		setNewBatchName("")
		setNewBatchDataset("")
		setNewBatchWorkers("")
		setNewBatchDist("")
	}

	loadKanbanTasks := func(board string, includeArchived bool) {
		clearKbTaskPrompts()
		cli := p.app.Client()
		if cli == nil || board == "" {
			return
		}
		seq := kanbanSeqRef.Current.Add(1)
		setTasksLoading(true)
		go func() {
			defer func() {
				if kanbanSeqRef.Current.Load() == seq {
					setTasksLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Tasks(ctx, &kanbanv1.TasksRequest{
				Profile:  p.profile,
				Board:    board,
				Archived: includeArchived,
			})
			if kanbanSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Kanban", state.ErrorMessage(err))
				return
			}
			setTasksResp(resp)
			statusFlt := kbStatusFilterRef.Current
			wantID := selTaskIDRef.Current
			restoredIdx := 0
			visIdx := 0
			for _, rw := range resp.GetTasks() {
				if statusFlt != "" && !strings.EqualFold(rw.GetStatus(), statusFlt) {
					continue
				}
				if wantID != "" && rw.GetId() == wantID {
					restoredIdx = visIdx
					break
				}
				visIdx++
			}
			setSelTaskIdx(restoredIdx)
		}()
	}

	reloadKanban := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setKanbanLoading(true)
		setKanbanErr("")
		setKanbanUnimpl(false)
		go func() {
			defer setKanbanLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Boards(ctx, &kanbanv1.BoardsRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setKanbanErr(msg)
				setKanbanUnimpl(unimpl)
				return
			}
			setBoardsResp(resp)
			boards := resp.GetBoards()
			if len(boards) == 0 {
				kanbanSeqRef.Current.Add(1)
				setTasksLoading(false)
				selBoardRef.Current = ""
				setSelBoard("")
				selTaskIDRef.Current = ""
				kbStatusFilterRef.Current = ""
				setKbStatusFilter("")
				setTasksResp(nil)
				setSelTaskIdx(0)
				clearKbTaskPrompts()
				return
			}
			hasBoard := func(slug string) bool {
				if slug == "" {
					return false
				}
				for _, bd := range boards {
					if bd.GetSlug() == slug {
						return true
					}
				}
				return false
			}
			curSel := selBoardRef.Current
			target := ""
			switch {
			case hasBoard(curSel):
				target = curSel
			case hasBoard(resp.GetCurrent()):
				target = resp.GetCurrent()
			default:
				target = boards[0].GetSlug()
			}
			if target == "" {
				kanbanSeqRef.Current.Add(1)
				setTasksLoading(false)
				selBoardRef.Current = ""
				setSelBoard("")
				selTaskIDRef.Current = ""
				kbStatusFilterRef.Current = ""
				setKbStatusFilter("")
				setTasksResp(nil)
				setSelTaskIdx(0)
				clearKbTaskPrompts()
				return
			}
			if target != curSel {
				selTaskIDRef.Current = ""
				kbStatusFilterRef.Current = ""
				setKbStatusFilter("")
				setTasksResp(nil)
				setSelTaskIdx(0)
			}
			selBoardRef.Current = target
			setSelBoard(target)
			loadKanbanTasks(target, kbShowArchivedRef.Current)
		}()
	}

	loadWebhookDeliveries := func(hookName string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := whSeqRef.Current.Add(1)
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Deliveries(ctx, &webhooksv1.DeliveriesRequest{
				Profile: p.profile,
				Name:    hookName,
			})
			if err == nil && resp != nil && whSeqRef.Current.Load() == seq {
				setWhDeliveries(resp.GetDeliveries())
			}
		}()
	}

	reloadWebhooks := func(wantSel string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setHooksLoading(true)
		setHooksErr("")
		setHooksUnimpl(false)
		go func() {
			defer setHooksLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).List(ctx, &webhooksv1.ListRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setHooksErr(msg)
				setHooksUnimpl(unimpl)
				return
			}
			setHooksResp(resp)
			targetSel := wantSel
			if targetSel != "" {
				found := false
				for _, hk := range resp.GetHooks() {
					if hk.GetName() == targetSel {
						found = true
						break
					}
				}
				if !found {
					targetSel = ""
					selWebhookRef.Current = ""
					setSelWebhook("")
				}
			}
			loadWebhookDeliveries(targetSel)
		}()
	}

	reloadRunner := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setRunnerLoading(true)
		setRunnerErr("")
		setRunnerUnimpl(false)
		go func() {
			defer setRunnerLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := runnerv1connect.NewRunnerServiceClient(cli.Conn())
			runsResp, err := svc.List(ctx, &runnerv1.ListRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setRunnerErr(msg)
				setRunnerUnimpl(unimpl)
				return
			}
			setRunnerRuns(runsResp)
			if sResp, serr := svc.Services(ctx, &runnerv1.ServicesRequest{}); serr == nil && sResp != nil {
				setRunnerSvcs(sResp.GetServices())
			}
			if dResp, derr := svc.Deliveries(ctx, &runnerv1.DeliveriesRequest{Profile: p.profile, Limit: 30}); derr == nil && dResp != nil {
				setRunnerDelivs(dResp.GetDeliveries())
			}
		}()
	}

	reloadAll := func() {
		reloadCron()
		reloadDeliverOpts()
		reloadLoops()
		reloadBatches("")
		reloadKanban()
		reloadWebhooks(selWebhookRef.Current)
		reloadRunner()
	}

	m.UseEffect(c, func() m.Cleanup {
		reloadAll()
		return nil
	}, p.linkRev, p.profile)

	m.UseEffect(c, func() m.Cleanup {
		if p.navSeq != 0 && p.navSeq != appliedNavSeqRef.Current && p.initialSection != "" {
			appliedNavSeqRef.Current = p.navSeq
			switchSection(p.initialSection)
		}
		return nil
	}, p.navSeq, p.initialSection)

	m.UseEffect(c, func() m.Cleanup {
		if p.onAutoSection != nil {
			p.onAutoSection(section)
		}
		return nil
	}, section)

	// Dismiss active inline forms and confirmations on Escape for the visible section only.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		dismissed := false
		switch section {
		case "loops":
			if editLoopKey != "" {
				setEditLoopKey("")
				dismissed = true
			}
		case "batch":
			switch {
			case confirmDelBatch != "":
				setConfirmDelBatch("")
				dismissed = true
			case newBatchOpen:
				closeNewBatch()
				dismissed = true
			}
		case "kanban":
			switch {
			case kbReasonVerb != "":
				clearKbTaskPrompts()
				dismissed = true
			case kbConfirmDelTask != "":
				setKbConfirmDelTask("")
				dismissed = true
			case newTaskOpen:
				setNewTaskOpen(false)
				dismissed = true
			}
		case "webhooks":
			switch {
			case confirmDelWh != "":
				setConfirmDelWh("")
				dismissed = true
			case newWhOpen:
				setNewWhOpen(false)
				dismissed = true
			}
		case "runner":
			if confirmDropDeliv != "" {
				setConfirmDropDeliv("")
				dismissed = true
			}
		default:
			switch {
			case confirmDelCron != "":
				setConfirmDelCron("")
				dismissed = true
			case newJobOpen:
				cronPreviewSeqRef.Current.Add(1)
				setSchedPreviewErr("")
				setEditingJobID("")
				setNewJobOpen(false)
				dismissed = true
			}
		}
		if dismissed {
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	jobs := cronResp.GetJobs()
	loops := loopsResp.GetLoops()
	batches := batchResp.GetBatches()
	boards := boardsResp.GetBoards()
	webhooks := hooksResp.GetHooks()
	liveRuns := runnerRuns.GetLive()
	recentRuns := runnerRuns.GetRecent()

	upSvcs := 0
	for _, s := range runnerSvcs {
		if s.GetUp() {
			upSvcs++
		}
	}

	navItems := []wsNavItem{
		{ID: "cron", Label: "Cron Jobs", ShortLabel: "Cron", Count: strconv.Itoa(len(jobs))},
		{ID: "loops", Label: "Loops & Heartbeats", ShortLabel: "Loops", Count: strconv.Itoa(len(loops))},
		{ID: "batch", Label: "Batches", ShortLabel: "Batches", Count: strconv.Itoa(len(batches))},
		{ID: "kanban", Label: "Kanban Boards", ShortLabel: "Kanban", Count: strconv.Itoa(len(boards))},
		{ID: "webhooks", Label: "Webhooks", ShortLabel: "Webhooks", Count: strconv.Itoa(len(webhooks))},
		{ID: "runner", Label: "Unattended Runs", ShortLabel: "Runs", Count: strconv.Itoa(len(liveRuns))},
	}

	autoDetailW := win.W
	if win.W >= wsWide2PaneBreakpoint {
		autoDetailW = win.W - L.ListColW
	}

	renderDeliverPicker := func(idPrefix, curVal, inputID string, setVal func(string), onPick func()) m.Node {
		var targetBtns []m.Node
		hasEmptyOpt := false
		for _, opt := range deliverOpts {
			if opt.GetValue() == "" {
				hasEmptyOpt = true
				break
			}
		}
		if !hasEmptyOpt {
			targetBtns = append(targetBtns, uiBtn(idPrefix+"-default", "Default",
				wsSelectBtnVariant(curVal == ""), wsSelectBtnRole(curVal == ""), false,
				func() {
					setVal("")
					if onPick != nil {
						onPick()
					}
				}))
		}
		for i, opt := range deliverOpts {
			o := opt
			val := o.GetValue()
			title := cmp.Or(state.CleanText(o.GetTitle()), val, "Default")
			if b := state.CleanText(o.GetBadge()); b != "" {
				title += " (" + b + ")"
			}
			sel := curVal == val || (strings.HasSuffix(val, ":") && strings.HasPrefix(curVal, val))
			targetBtns = append(targetBtns, uiBtn(fmt.Sprintf("%s-%d", idPrefix, i), title,
				wsSelectBtnVariant(sel), wsSelectBtnRole(sel), o.GetUnavailable(),
				func() {
					setVal(val)
					if onPick != nil {
						onPick()
					}
					if strings.HasSuffix(val, ":") && appHandle.SetFocus != nil {
						appHandle.SetFocus(inputID)
					}
				}))
		}
		return m.HStack(append([]m.Node{
			m.Text("Delivery target:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
		}, targetBtns...)...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter))
	}

	// Build active right detail pane.
	var detailPane m.Node
	var kbTaskModal m.Node
	switch section {
	case "loops":
		var rows []m.Node
		if prob := state.CleanText(loopsResp.GetProblem()); prob != "" {
			rows = append(rows, m.Text(prob, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
		}
		if len(loops) == 0 {
			rows = append(rows, wsEmptyOrErr(th, loopsLoading, "Loading loops…", loopsErr, loopsUnimpl,
				"No loops"))
		}
		for _, item := range loops {
			lp := item
			sessID := lp.GetSession()
			kind := lp.GetKind()
			loopKey := sessID + "-" + kind
			st := lp.GetState()
			isPaused := strings.EqualFold(st, "paused")
			isEnded := strings.EqualFold(st, "stopped") || strings.EqualFold(st, "done") || strings.EqualFold(st, "ended")
			lpActs := lp.GetActions()
			canPause := !isPaused && !isEnded
			canResume := isPaused || isEnded
			canStop := !strings.EqualFold(st, "stopped")
			canWritable := true
			if len(lpActs) > 0 {
				canPause = slices.Contains(lpActs, "pause")
				canResume = slices.Contains(lpActs, "resume")
				canStop = slices.Contains(lpActs, "stop")
				canWritable = slices.Contains(lpActs, "writable")
			}

			writable := lp.GetWritable()
			writableText := "Session folder only"
			if len(writable) > 0 {
				writableText = strings.Join(writable, ", ")
			}
			runMeta := wsPlural(int(lp.GetRuns()), "run", "runs")
			if lp.GetTimes() > 0 {
				runMeta = fmt.Sprintf("%d/%d runs", lp.GetRuns(), lp.GetTimes())
			}
			if nxt := wsFormatTime(lp.GetNext()); nxt != "" {
				runMeta += " · next " + nxt
			}
			if lst := wsFormatTime(lp.GetLast()); lst != "" {
				runMeta += " · last " + lst
			}
			if until := state.CleanText(lp.GetUntil()); until != "" {
				runMeta += " · until " + until
			}
			if by := state.CleanText(lp.GetSetBy()); by != "" {
				runMeta += " · by " + by
			}

			var actions []m.Node
			runLoopAction := func(op string) {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				if !loopOpBusyRef.Current.CompareAndSwap(false, true) {
					return
				}
				setLoopOpBusyKey(loopKey + ":" + op)
				go func() {
					defer func() {
						loopOpBusyRef.Current.Store(false)
						setLoopOpBusyKey("")
					}()
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					svc := loopsv1connect.NewLoopsServiceClient(cli.Conn())
					req := &loopsv1.LoopRequest{Profile: p.profile, Session: sessID, Kind: kind}
					var resp *loopsv1.ChangeResponse
					var err error
					switch op {
					case "pause":
						resp, err = svc.Pause(ctx, req)
					case "resume":
						resp, err = svc.Resume(ctx, req)
					case "stop":
						resp, err = svc.Stop(ctx, req)
					}
					if err != nil {
						p.app.Notify("error", "Loops", state.ErrorMessage(err))
						return
					}
					p.app.Notify("success", "Loops", cmp.Or(state.CleanText(resp.GetMessage()), wsCleanLabel(op)+" completed."))
					reloadLoops()
				}()
			}
			anyLoopBusy := loopOpBusyKey != ""
			if canResume {
				actions = append(actions, uiBtnLoading("ws-loop-res-"+loopKey, "Resume", m.ButtonFlat, m.RolePrimary, anyLoopBusy, loopOpBusyKey == loopKey+":resume", func() { runLoopAction("resume") }))
			}
			if canPause {
				actions = append(actions, uiBtnLoading("ws-loop-pause-"+loopKey, "Pause", m.ButtonFlat, m.RoleWarning, anyLoopBusy, loopOpBusyKey == loopKey+":pause", func() { runLoopAction("pause") }))
			}
			if canStop {
				actions = append(actions, uiBtnLoading("ws-loop-stop-"+loopKey, "Stop", m.ButtonFlat, m.RoleDanger, anyLoopBusy, loopOpBusyKey == loopKey+":stop", func() { runLoopAction("stop") }))
			}
			isEditingWr := loopKey != "" && editLoopKey == loopKey
			if canWritable {
				wrBtnLbl := "Edit Writable"
				if isEditingWr {
					wrBtnLbl = "Close Writable"
				}
				actions = append(actions, uiBtn("ws-loop-wr-"+loopKey, wrBtnLbl, m.ButtonFlat, m.RoleDefault, false, func() {
					if editLoopKey == loopKey {
						setEditLoopKey("")
						return
					}
					setEditLoopKey(loopKey)
					setEditLoopWritable(strings.Join(writable, "; "))
				}))
			}

			hdrParts := []m.Node{
				m.Text(cmp.Or(state.CleanText(lp.GetTitle()), sessID), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, cmp.Or(wsCleanLabel(kind), "Loop"), th.Primary),
				statusTag(th, cmp.Or(wsCleanLabel(st), "Idle"), wsStateColor(th, st)),
			}
			if lp.GetRunning() {
				hdrParts = append(hdrParts, statusTag(th, "Running", th.Primary))
			}
			if lp.GetDeferred() {
				hdrParts = append(hdrParts, statusTag(th, "Deferred", th.Warning))
			}
			if cad := state.CleanText(lp.GetCadence()); cad != "" {
				hdrParts = append(hdrParts, m.Text(cad, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
			}

			cardItems := []m.Node{
				m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(runMeta, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				m.HStack(
					m.Text("Writable:", m.NewStyle().FGColor(th.FGSecondary).Bold().NoWrapText().Fixed()),
					m.Text(state.CleanText(writableText), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			}
			if isEditingWr {
				saveWritable := func() {
					cli := p.app.Client()
					if cli == nil || editLoopSaving {
						return
					}
					var dirs []string
					for _, part := range strings.FieldsFunc(editLoopWritable, func(r rune) bool { return r == ';' || r == '\n' }) {
						if trimmed := strings.TrimSpace(part); trimmed != "" {
							dirs = append(dirs, trimmed)
						}
					}
					setEditLoopSaving(true)
					go func() {
						defer setEditLoopSaving(false)
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := loopsv1connect.NewLoopsServiceClient(cli.Conn()).SetWritable(ctx, &loopsv1.SetWritableRequest{
							Profile:  p.profile,
							Session:  sessID,
							Kind:     kind,
							Writable: dirs,
						})
						if err != nil {
							p.app.Notify("error", "Loops", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "Loops", cmp.Or(state.CleanText(resp.GetMessage()), "Writable folders updated."))
						setEditLoopKey("")
						reloadLoops()
					}()
				}
				cardItems = append(cardItems, m.HStack(
					m.Input(m.InputProps{
						ID:          "ws-loop-wr-in-" + loopKey,
						Value:       &editLoopWritable,
						Placeholder: "Semicolon-separated absolute folders (blank = session folder only)",
						AutoFocus:   true,
						Rounded:     m.RadiusNone,
						OnChange:    setEditLoopWritable,
						OnSubmit:    func(string) { saveWritable() },
						OnKeyDown:   wsEscapeKey(func() { setEditLoopKey("") }),
						Style:       formInputStyle(th).Grow(1).MinW(0),
					}),
					uiBtnLoading("ws-loop-wr-save-"+loopKey, "Save", m.ButtonSolid, m.RolePrimary, editLoopSaving, editLoopSaving, saveWritable),
					uiBtn("ws-loop-wr-cancel-"+loopKey, "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setEditLoopKey("") }),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
			}
			if pr := wsOneLineSummary(lp.GetPrompt()); pr != "" {
				cardItems = append(cardItems, m.Text(pr, m.NewStyle().FGColor(th.FG).Truncate()))
			}
			if rsn := state.CleanText(lp.GetReason()); rsn != "" {
				cardItems = append(cardItems, m.Text(rsn, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
			cardItems = append(cardItems, m.HStack(actions...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)))
			rows = append(rows, wsKeyed("loop-"+loopKey, cardBox(L, th, true, cardItems...)))
		}
		loopsChrome := 8
		if win.W > 0 && win.W < wsWide2PaneBreakpoint {
			loopsChrome = 10
		}
		loopsEst := 2
		if len(loops) == 0 {
			loopsEst++
		} else {
			loopsEst += len(loops)*6 + max(0, len(loops)-1)*L.GapBlock
		}
		loopsScrolls := wsWillScroll(win.H, loopsChrome, loopsEst)
		detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Loops & Heartbeats (%d)", len(loops))), refreshBtn("ws-loops-ref", "Refresh", reloadLoops)),
			m.ScrollView(m.ScrollViewProps{
				ID:        "ws-loops-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsPaneWrapScroll(L, loopsScrolls, rows...)),
		)

	case "batch":
		dists := batchResp.GetDistributions()
		startBatch := func() {
			cli := p.app.Client()
			if cli == nil || newBatchStarting {
				return
			}
			ds := strings.TrimSpace(newBatchDataset)
			if ds == "" {
				p.app.Notify("warning", "Batch", "Dataset path is required.")
				return
			}
			workers := int32(0)
			if wStr := strings.TrimSpace(newBatchWorkers); wStr != "" {
				v, err := strconv.Atoi(wStr)
				if err != nil || v <= 0 {
					p.app.Notify("warning", "Batch", "Workers must be a positive whole number.")
					return
				}
				workers = int32(v)
			}
			setNewBatchStarting(true)
			go func() {
				defer setNewBatchStarting(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := batchv1connect.NewBatchServiceClient(cli.Conn()).Start(ctx, &batchv1.StartRequest{
					Profile: p.profile,
					Options: &batchv1.Options{
						Name:         strings.TrimSpace(newBatchName),
						Dataset:      ds,
						Workers:      workers,
						Distribution: newBatchDist,
					},
				})
				if err != nil {
					p.app.Notify("error", "Batch", state.ErrorMessage(err))
					return
				}
				p.app.Notify("success", "Batch", "Batch started.")
				closeNewBatch()
				bn := ""
				if resp != nil && resp.GetBatch() != nil {
					bn = resp.GetBatch().GetOptions().GetName()
					if bn != "" {
						if bn != selBatchRef.Current {
							setBatchDetail(nil)
							setBatchRows(nil)
						}
						selBatchRef.Current = bn
						setSelBatch(bn)
					}
				}
				reloadBatches(bn)
			}()
		}

		var leftItems []m.Node
		if newBatchOpen {
			var distBtns []m.Node
			distBtns = append(distBtns, uiBtn("ws-bdist-default", "Default",
				wsSelectBtnVariant(newBatchDist == ""), wsSelectBtnRole(newBatchDist == ""), false,
				func() { setNewBatchDist("") }))
			for _, d := range dists {
				dn := d.GetName()
				sel := newBatchDist == dn
				distBtns = append(distBtns, uiBtn("ws-bdist-"+dn, dn, wsSelectBtnVariant(sel), wsSelectBtnRole(sel), false, func() {
					setNewBatchDist(dn)
				}))
			}
			leftItems = append(leftItems, cardBoxColored(L, th, th.Primary, false,
				m.Text("Start New Batch", m.NewStyle().FGColor(th.FGHighlight).Bold()),
				m.HStack(
					m.Input(m.InputProps{
						ID: "ws-batch-name", Value: &newBatchName, Placeholder: "Batch name (optional)",
						AutoFocus: true, Rounded: m.RadiusNone, OnChange: setNewBatchName,
						OnKeyDown: wsEscapeKey(closeNewBatch),
						Style:     formInputStyle(th).Grow(1).MinW(0),
					}),
					m.Input(m.InputProps{
						ID: "ws-batch-workers", Value: &newBatchWorkers, Placeholder: "Workers",
						Rounded: m.RadiusNone, OnChange: setNewBatchWorkers,
						OnKeyDown: wsEscapeKey(closeNewBatch),
						Style:     formInputStyle(th).W(wsBatchWorkersW).Fixed(),
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100)),
				m.Input(m.InputProps{
					ID: "ws-batch-dataset", Value: &newBatchDataset, Placeholder: "Dataset file path (JSONL)",
					Rounded: m.RadiusNone, OnChange: setNewBatchDataset, OnSubmit: func(string) { startBatch() },
					OnKeyDown: wsEscapeKey(closeNewBatch),
					Style:     formInputStyle(th).WPct(100),
				}),
				m.HStack(append([]m.Node{
					m.Text("Distribution:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				}, distBtns...)...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)),
				m.HStack(
					uiBtnLoading("ws-batch-start-go", "Start Batch", m.ButtonSolid, m.RolePrimary, newBatchStarting, newBatchStarting, startBatch),
					uiBtn("ws-batch-start-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeNewBatch),
				).Gap(L.GapInline),
			))
		}
		if len(batches) == 0 {
			leftItems = append(leftItems, wsEmptyOrErr(th, batchLoading, "Loading batches…", batchErr, batchUnimpl,
				"No batches"))
		}
		for bIdx, item := range batches {
			b := item
			rawName := strings.TrimSpace(b.GetOptions().GetName())
			hasName := rawName != ""
			bDisplay := cmp.Or(rawName, "unnamed")
			bKey := cmp.Or(rawName, fmt.Sprintf("idx-%d", bIdx))
			selected := hasName && rawName == selBatch
			bState := b.GetState()
			prog := fmt.Sprintf("%d/%d done", b.GetDone(), b.GetTotal())
			if b.GetRunning() > 0 {
				prog += fmt.Sprintf(" · %d running", b.GetRunning())
			}
			if b.GetFailed() > 0 {
				prog += fmt.Sprintf(" · %d failed", b.GetFailed())
			}
			if u := b.GetUsage(); u != nil && u.GetCost() > 0 {
				prog += fmt.Sprintf(" · $%.4f", u.GetCost())
			}
			bActions := b.GetActions()
			canStop := slices.Contains(bActions, "stop")
			if len(bActions) == 0 {
				canStop = b.GetHere() && strings.EqualFold(bState, "running")
			}
			canCont := slices.Contains(bActions, "continue")
			canRem := slices.Contains(bActions, "remove")

			runBatchOp := func(op string) {
				cli := p.app.Client()
				if cli == nil || rawName == "" {
					return
				}
				if !batchOpBusyRef.Current.CompareAndSwap(false, true) {
					return
				}
				setBatchOpBusyKey(rawName + ":" + op)
				go func() {
					defer func() {
						batchOpBusyRef.Current.Store(false)
						setBatchOpBusyKey("")
					}()
					timeout := 20 * time.Second
					if op == "stop" || op == "remove" {
						timeout = 55 * time.Second
					}
					ctx, cancel := context.WithTimeout(p.app.Context(), timeout)
					defer cancel()
					svc := batchv1connect.NewBatchServiceClient(cli.Conn())
					req := &batchv1.ChangeRequest{Profile: p.profile, Name: rawName}
					var err error
					switch op {
					case "stop":
						_, err = svc.Stop(ctx, req)
					case "continue":
						_, err = svc.Continue(ctx, req)
					case "remove":
						_, err = svc.Remove(ctx, req)
					}
					if err != nil {
						p.app.Notify("error", rawName, state.ErrorMessage(err))
						return
					}
					if op == "remove" {
						setConfirmDelBatch("")
					}
					p.app.Notify("success", rawName, wsCleanLabel(op)+" completed.")
					reloadBatches("")
				}()
			}

			anyBatchBusy := batchOpBusyKey != ""
			var bActs []m.Node
			bActs = append(bActs, uiBtn("ws-batch-insp-"+bKey, "Inspect Rows", m.ButtonFlat, m.RolePrimary, !hasName, func() {
				if !hasName {
					return
				}
				if selBatchRef.Current != rawName {
					setBatchDetail(nil)
					setBatchRows(nil)
				}
				selBatchRef.Current = rawName
				setSelBatch(rawName)
				loadBatchDetail(rawName)
			}))
			if canStop {
				bActs = append(bActs, uiBtnLoading("ws-batch-stop-"+bKey, "Stop", m.ButtonFlat, m.RoleDanger, !hasName || anyBatchBusy, hasName && batchOpBusyKey == rawName+":stop", func() { runBatchOp("stop") }))
			}
			if canCont {
				bActs = append(bActs, uiBtnLoading("ws-batch-cont-"+bKey, "Continue", m.ButtonFlat, m.RolePrimary, !hasName || anyBatchBusy, hasName && batchOpBusyKey == rawName+":continue", func() { runBatchOp("continue") }))
			}
			if canRem {
				if hasName && confirmDelBatch == rawName {
					bActs = append(bActs,
						uiBtnLoading("ws-batch-remok-"+bKey, "Confirm Delete", m.ButtonSolid, m.RoleDanger, anyBatchBusy, batchOpBusyKey == rawName+":remove", func() { runBatchOp("remove") }),
						uiBtn("ws-batch-remno-"+bKey, "Cancel", m.ButtonFlat, m.RoleDefault, anyBatchBusy, func() { setConfirmDelBatch("") }),
					)
				} else {
					bActs = append(bActs, uiBtn("ws-batch-rem-"+bKey, "Delete", m.ButtonFlat, m.RoleDanger, !hasName || anyBatchBusy, func() { setConfirmDelBatch(rawName) }))
				}
			}
			borderCol := th.Border
			if selected {
				borderCol = th.Primary
			}
			leftItems = append(leftItems, wsKeyed("batch-"+bKey, cardBoxColored(L, th, borderCol, true,
				m.HStack(
					m.Text(bDisplay, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, cmp.Or(wsCleanLabel(bState), "Idle"), wsStateColor(th, bState)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(prog, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				m.HStack(bActs...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()),
			)))
		}
		if len(dists) > 0 {
			leftItems = append(leftItems, m.Divider(), microLabel(th, fmt.Sprintf("Distributions (%d)", len(dists))))
			for _, d := range dists {
				var chParts []string
				for _, ch := range d.GetChances() {
					chParts = append(chParts, fmt.Sprintf("%s %d%%", ch.GetToolsets(), ch.GetPercent()))
				}
				leftItems = append(leftItems, m.VStack(
					m.HStack(
						m.Text(d.GetName(), m.NewStyle().FGColor(th.FG).Bold().NoWrapText().Fixed()),
						m.Text(strings.Join(chParts, ", "), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					).Gap(L.GapInline),
					m.Text(wsOneLineSummary(d.GetDescription()), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				).Gap(0).Key("dist-"+d.GetName()))
			}
		}

		// Right half: selected batch rows & stats inspector.
		var rightItems []m.Node
		if selBatch == "" {
			emptyBatchMsg := "Select a batch"
			if len(batches) == 0 {
				emptyBatchMsg = "No batches"
			}
			rightItems = append(rightItems, m.Text(emptyBatchMsg, m.NewStyle().FGColor(th.FGSecondary)))
		} else {
			if det := batchDetail; det != nil && det.GetBatch() != nil && det.GetBatch().GetOptions().GetName() == selBatch {
				opts := det.GetBatch().GetOptions()
				meta := fmt.Sprintf("Dataset: %s", cmp.Or(state.CleanText(opts.GetDataset()), "none"))
				if opts.GetDistribution() != "" {
					meta += " · Dist: " + opts.GetDistribution()
				}
				if opts.GetWorkers() > 0 {
					meta += fmt.Sprintf(" · Workers: %d", opts.GetWorkers())
				}
				rightItems = append(rightItems, m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				if st := det.GetStatistics(); st != nil {
					rightItems = append(rightItems, m.Text(
						fmt.Sprintf("Turns: %d · With reasoning: %d · Duration: %.1fs",
							st.GetAssistantTurns(), st.GetWithReasoning(), st.GetDurationSeconds()),
						m.NewStyle().FGColor(th.FGSecondary).Truncate(),
					))
				}
			}
			if batchRowsLoading && len(batchRows) == 0 {
				rightItems = append(rightItems, m.Spinner(m.SpinnerProps{Label: "Loading rows…"}))
			} else if len(batchRows) == 0 {
				rightItems = append(rightItems, m.Text("No rows yet", m.NewStyle().FGColor(th.FGSecondary)))
			}
			batchDetailW := win.W
			if win.W >= wsWide2PaneBreakpoint {
				batchDetailW -= L.ListColW
			}
			if (win.W == 0 || win.W >= wsInnerSplitBreakpoint) && batchDetailW > 0 {
				batchDetailW /= 2
			}
			batchRightInnerW := 0
			if batchDetailW > 0 {
				batchRightInnerW = max(0, batchDetailW-2*L.PaneX)
			}
			compactBatchTools := batchRightInnerW > 0 && batchRightInnerW < wsCompactInnerPaneW
			for _, rw := range batchRows {
				summary := cmp.Or(wsOneLineSummary(rw.GetError()), wsOneLineSummary(rw.GetPrompt()), "Row")
				sumFG := th.FGSecondary
				if rw.GetError() != "" {
					sumFG = th.Error
				}
				toolsLbl := fmt.Sprintf("%d tools", rw.GetToolCalls())
				toolsW := wsBatchRowToolsW
				if compactBatchTools {
					toolsLbl = fmt.Sprintf("%dt", rw.GetToolCalls())
					toolsW = wsBatchRowToolsCompactW
				}
				rightItems = append(rightItems, m.HStack(
					m.Text(fmt.Sprintf("#%d", rw.GetIndex()), m.NewStyle().W(wsBatchRowIdxW).Fixed().FGColor(th.FGHighlight).Bold().NoWrapText()),
					wsStatusCell(th, cmp.Or(wsCleanLabel(rw.GetState()), "Idle"), wsStateColor(th, rw.GetState()), wsBatchRowStateW),
					m.Text(toolsLbl, m.NewStyle().W(toolsW).Fixed().FGColor(th.FGSecondary).NoWrapText()),
					m.Text(summary, m.NewStyle().FGColor(sumFG).Grow(1).MinW(0).Truncate()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key(fmt.Sprintf("brow-%d", rw.GetIndex())))
			}
		}

		toggleLabel := "+ Start Batch"
		toggleVariant := m.ButtonSolid
		toggleRole := m.RolePrimary
		if newBatchOpen {
			toggleLabel = "Close Form"
			toggleVariant = m.ButtonFlat
			toggleRole = m.RoleDefault
		}
		headerRight := wsHeaderWithRefresh(L, th,
			refreshBtn("ws-batch-ref", "Refresh", func() { reloadBatches("") }),
			uiBtn("ws-batch-toggle", toggleLabel, toggleVariant, toggleRole, false, func() {
				if newBatchOpen {
					closeNewBatch()
				} else {
					setNewBatchOpen(true)
				}
			}),
		)

		batchDetailTitle := "Batch Details"
		if selBatch != "" {
			batchDetailTitle = "Batch Details: " + selBatch
		}
		batchLeftEst := 2
		if newBatchOpen {
			batchLeftEst += 11
		}
		if len(batches) == 0 {
			batchLeftEst++
		} else {
			batchLeftEst += len(batches)*5 + max(0, len(batches)-1)*L.GapBlock
		}
		if len(dists) > 0 {
			batchLeftEst += 2 + L.GapBlock*2 + len(dists)*(2+L.GapBlock)
		}
		batchRightEst := 2
		if selBatch == "" {
			batchRightEst++
		} else {
			batchRightEst += 2 + max(1, len(batchRows)*(1+L.GapBlock))
		}
		if win.W > 0 && win.W < wsInnerSplitBreakpoint {
			all := append(leftItems, m.Divider(), sectionHeading(th, batchDetailTitle, ""))
			all = append(all, rightItems...)
			batchChrome := 8
			if win.W < wsWide2PaneBreakpoint {
				batchChrome = 10
			}
			batchAllScrolls := wsWillScroll(win.H, batchChrome, batchLeftEst+batchRightEst+2)
			detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Batches (%d)", len(batches))), headerRight),
				m.ScrollView(m.ScrollViewProps{
					ID: "ws-batch-scroll", Focusable: true,
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, batchAllScrolls, all...)),
			)
		} else {
			batchLeftScrolls := wsWillScroll(win.H, 8, batchLeftEst)
			batchRightScrolls := wsWillScroll(win.H, 8, batchRightEst)
			detailPane = m.HStack(
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
					paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Batches (%d)", len(batches))), headerRight),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-batch-left", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, batchLeftScrolls, leftItems...)),
				),
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
					paneHeader(L, th, wsPaneTitle(th, batchDetailTitle), nil),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-batch-right", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, batchRightScrolls, rightItems...)),
				),
			).Style(m.NewStyle().Flex(1).MinW(0).HPct(100).Clip())
		}

	case "kanban":
		createTask := func() {
			cli := p.app.Client()
			if cli == nil || newTaskSaving || selBoard == "" {
				return
			}
			title := strings.TrimSpace(newTaskTitle)
			if title == "" {
				p.app.Notify("warning", "Kanban", "Task title is required.")
				return
			}
			prio := int32(0)
			if rawPrio := strings.TrimSpace(newTaskPrio); rawPrio != "" {
				v, err := strconv.Atoi(rawPrio)
				if err != nil {
					p.app.Notify("warning", "Kanban", "Priority must be a whole number (higher goes first).")
					return
				}
				prio = int32(v)
			}
			unlock, ok := autoBusy.tryLock("kb:create", "create")
			if !ok {
				return
			}
			board := selBoard
			setNewTaskSaving(true)
			go func() {
				defer unlock()
				defer setNewTaskSaving(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Save(ctx, &kanbanv1.SaveRequest{
					Profile:  p.profile,
					Board:    board,
					Title:    &title,
					Priority: &prio,
				})
				if err != nil {
					p.app.Notify("error", "Kanban", state.ErrorMessage(err))
					return
				}
				if resp != nil && resp.GetTask() != nil && resp.GetTask().GetId() != "" {
					selTaskIDRef.Current = resp.GetTask().GetId()
				}
				p.app.Notify("success", "Kanban", "Task created.")
				setNewTaskTitle("")
				setNewTaskPrio("0")
				setNewTaskOpen(false)
				reloadKanban()
			}()
		}

		runTaskMove := func(tid, verb, reason string, until *timestamppb.Timestamp) {
			cli := p.app.Client()
			if cli == nil || selBoard == "" || tid == "" {
				return
			}
			if !kbMoveBusyRef.Current.CompareAndSwap(false, true) {
				return
			}
			board := selBoard
			setKbMoveBusyKey(tid + ":" + verb)
			go func() {
				defer func() {
					kbMoveBusyRef.Current.Store(false)
					setKbMoveBusyKey("")
				}()
				ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
				defer cancel()
				resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Move(ctx, &kanbanv1.MoveRequest{
					Profile: p.profile,
					Board:   board,
					Id:      tid,
					Verb:    verb,
					Reason:  reason,
					Until:   until,
				})
				if err != nil {
					p.app.Notify("error", "Kanban", state.ErrorMessage(err))
					return
				}
				p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), wsCleanLabel(verb)+" completed."))
				reloadKanban()
			}()
		}

		closeKbModal := func() {
			kbModalSeqRef.Current.Add(1)
			setKbModalOpen(false)
			setKbModalLoading(false)
			setKbModalErr("")
			setKbEditBodyFocused(false)
			setKbCommentText("")
		}

		loadKbTaskDetail := func(board, tid string) {
			cli := p.app.Client()
			if cli == nil || board == "" || tid == "" {
				return
			}
			seq := kbModalSeqRef.Current.Add(1)
			setKbModalLoading(true)
			setKbModalErr("")
			go func() {
				defer func() {
					if kbModalSeqRef.Current.Load() == seq {
						setKbModalLoading(false)
					}
				}()
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Task(ctx, &kanbanv1.TaskRequest{
					Profile: p.profile,
					Board:   board,
					Id:      tid,
				})
				if kbModalSeqRef.Current.Load() != seq {
					return
				}
				if err != nil {
					setKbModalErr(state.ErrorMessage(err))
					return
				}
				setKbModalResp(resp)
				if tk := resp.GetTask(); tk != nil {
					setKbEditTitle(tk.GetTitle())
					setKbEditPrio(strconv.Itoa(int(tk.GetPriority())))
					setKbEditBody(tk.GetBody())
					setKbEditAssignee(tk.GetAssignee())
				}
			}()
		}

		openKbTaskModal := func(row *kanbanv1.Row) {
			if row == nil || row.GetId() == "" || selBoard == "" {
				return
			}
			tid := row.GetId()
			board := selBoard
			selTaskIDRef.Current = tid
			setKbModalBoard(board)
			setKbModalTaskID(tid)
			setKbModalResp(&kanbanv1.TaskResponse{Board: board, Task: row})
			setKbModalErr("")
			setKbEditTitle(row.GetTitle())
			setKbEditPrio(strconv.Itoa(int(row.GetPriority())))
			setKbEditBody(row.GetBody())
			setKbEditBodyFocused(false)
			setKbEditAssignee(row.GetAssignee())
			setKbCommentText("")
			setKbModalOpen(true)
			loadKbTaskDetail(board, tid)
		}

		var boardTabs []subTab
		for _, bd := range boards {
			boardTabs = append(boardTabs, subTab{
				ID:    bd.GetSlug(),
				Label: cmp.Or(state.CleanText(bd.GetName()), bd.GetSlug()),
				Badge: fmt.Sprintf("(%d)", bd.GetTotal()),
			})
		}

		allTasks := tasksResp.GetTasks()
		var tasks []*kanbanv1.Row
		if kbStatusFilter == "" {
			tasks = allTasks
		} else {
			for _, rw := range allTasks {
				if strings.EqualFold(rw.GetStatus(), kbStatusFilter) {
					tasks = append(tasks, rw)
				}
			}
		}
		curTaskIdx := selTaskIdx
		if len(tasks) == 0 {
			curTaskIdx = 0
		} else if curTaskIdx >= len(tasks) {
			curTaskIdx = len(tasks) - 1
		}
		if len(tasks) > 0 && curTaskIdx < len(tasks) {
			selTaskIDRef.Current = tasks[curTaskIdx].GetId()
		}

		var colSummary []m.Node
		for i, item := range tasksResp.GetColumns() {
			col := item
			colKey := col.GetKey()
			colLbl := cmp.Or(state.CleanText(col.GetLabel()), colKey)
			activeCol := kbStatusFilter != "" && strings.EqualFold(kbStatusFilter, colKey)
			if i > 0 {
				colSummary = append(colSummary, m.Text("·", m.NewStyle().FGColor(th.BorderHighlight).NoWrapText().Fixed()))
			}
			colSummary = append(colSummary, flushTabBtn(
				"ws-kb-col-"+colKey,
				fmt.Sprintf("%s %d", colLbl, col.GetCount()),
				activeCol,
				false,
				func() {
					nextFilter := colKey
					if activeCol {
						nextFilter = ""
					}
					kbStatusFilterRef.Current = nextFilter
					setKbStatusFilter(nextFilter)
					clearKbTaskPrompts()
					wantID := selTaskIDRef.Current
					nextIdx := 0
					vis := 0
					for _, rw := range allTasks {
						if nextFilter != "" && !strings.EqualFold(rw.GetStatus(), nextFilter) {
							continue
						}
						if wantID != "" && rw.GetId() == wantID {
							nextIdx = vis
							break
						}
						vis++
					}
					setSelTaskIdx(nextIdx)
				},
			))
		}

		kbDetailCols := autoDetailW
		kbCompactDetail := kbDetailCols > 0 && kbDetailCols < wsFormStackBreakpoint

		// Action footer for the selected task (built first so kbChrome tracks footer stacking).
		var taskFooter m.Node
		stackFooter := false
		kbPromptOpen := false
		kbPromptStacked := false
		if len(tasks) > 0 && curTaskIdx < len(tasks) {
			sel := tasks[curTaskIdx]
			tid := sel.GetId()
			isArchived := strings.EqualFold(sel.GetStatus(), "archived")
			anyMoveBusy := kbMoveBusyKey != ""
			taskBusy := autoBusy.has("kb:task:" + tid)
			var moveBtns []m.Node
			moveBtns = append(moveBtns, uiBtn("ws-kb-inspect-"+tid, "Inspect", m.ButtonText, m.RoleDefault, false, func() {
				openKbTaskModal(sel)
			}))
			for _, item := range sel.GetMoves() {
				mv := item
				verb := mv.GetVerb()
				needsReason := mv.GetReasonRequired()
				asksReason := mv.GetAsks()
				needsUntil := mv.GetUntil()
				rsnLabel := cmp.Or(state.CleanText(mv.GetReason()), "Reason")
				needsPrompt := needsReason || needsUntil
				btnVar := m.ButtonText
				btnRole := m.RolePrimary
				if needsPrompt && kbReasonTaskID == tid && kbReasonVerb == verb {
					btnVar = m.ButtonSolid
				}
				moveBtns = append(moveBtns, uiBtnLoading("ws-kb-mv-"+tid+"-"+verb, wsCleanLabel(verb), btnVar, btnRole, anyMoveBusy || taskBusy, kbMoveBusyKey == tid+":"+verb, func() {
					setKbConfirmDelTask("")
					if needsPrompt {
						if kbReasonTaskID == tid && kbReasonVerb == verb {
							clearKbTaskPrompts()
							return
						}
						setKbReasonTaskID(tid)
						setKbReasonVerb(verb)
						setKbReasonLabel(rsnLabel)
						setKbReasonText("")
						setKbReasonReq(needsReason)
						setKbReasonAsks(asksReason)
						setKbReasonNeedsUntil(needsUntil)
						setKbReasonUntil("")
						return
					}
					runTaskMove(tid, verb, "", nil)
				}))
			}
			if sel.GetLive() {
				moveBtns = append(moveBtns, uiBtnLoading("ws-kb-reclaim-"+tid, "Reclaim", m.ButtonText, m.RoleWarning, anyMoveBusy || taskBusy, autoBusy.is("kb:task:"+tid, "reclaim"), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					unlock, ok := autoBusy.tryLock("kb:task:"+tid, "reclaim")
					if !ok {
						return
					}
					board := selBoard
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Reclaim(ctx, &kanbanv1.ReclaimRequest{
							Profile: p.profile, Board: board, Id: tid,
						})
						if err != nil {
							p.app.Notify("error", "Kanban", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Task reclaimed."))
						reloadKanban()
					}()
				}))
			}
			if isArchived {
				if tid != "" && kbConfirmDelTask == tid {
					moveBtns = append(moveBtns,
						uiBtnLoading("ws-kb-delok-"+tid, "Confirm Delete", m.ButtonSolid, m.RoleDanger, anyMoveBusy || taskBusy, autoBusy.is("kb:task:"+tid, "delete"), func() {
							cli := p.app.Client()
							if cli == nil {
								return
							}
							unlock, ok := autoBusy.tryLock("kb:task:"+tid, "delete")
							if !ok {
								return
							}
							board := selBoard
							go func() {
								defer unlock()
								ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
								defer cancel()
								resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Remove(ctx, &kanbanv1.RemoveRequest{
									Profile: p.profile, Board: board, Id: tid, Delete: true,
								})
								if err != nil {
									p.app.Notify("error", "Kanban", state.ErrorMessage(err))
									return
								}
								setKbConfirmDelTask("")
								p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Archived task deleted."))
								reloadKanban()
							}()
						}),
						uiBtn("ws-kb-delno-"+tid, "Cancel", m.ButtonText, m.RoleDefault, taskBusy, func() { setKbConfirmDelTask("") }),
					)
				} else {
					moveBtns = append(moveBtns, uiBtn("ws-kb-del-"+tid, "Delete", m.ButtonText, m.RoleDanger, anyMoveBusy || taskBusy, func() {
						clearKbTaskPrompts()
						setKbConfirmDelTask(tid)
					}))
				}
			}

			var footLines []m.Node
			footLines = append(footLines, m.Divider())
			info := fmt.Sprintf("#%s · %s", tid, cmp.Or(state.CleanText(sel.GetTitle()), tid))
			if errTxt := state.CleanText(sel.GetLastError()); errTxt != "" {
				info += " · Error: " + wsOneLineSummary(errTxt)
			}
			stackFooter = kbCompactDetail || (len(moveBtns) >= 4 && kbDetailCols > 0 && kbDetailCols < 120)
			if stackFooter {
				footRows := []m.Node{
					m.Text(info, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				}
				if len(moveBtns) > 0 {
					footRows = append(footRows, m.HStack(moveBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)))
				}
				footLines = append(footLines, m.VStack(footRows...).Gap(0).Style(m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)))
			} else {
				footLines = append(footLines, m.HStack(
					m.Text(info, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					m.HStack(moveBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadXY(L.PaneX, 0)))
			}
			if kbReasonTaskID == tid && kbReasonVerb != "" {
				kbPromptOpen = true
				submitPromptMove := func() {
					rsn := strings.TrimSpace(kbReasonText)
					if kbReasonReq && rsn == "" {
						p.app.Notify("warning", "Kanban", cmp.Or(kbReasonLabel, "Reason")+" is required.")
						return
					}
					var untilTS *timestamppb.Timestamp
					if kbReasonNeedsUntil {
						if rawUntil := strings.TrimSpace(kbReasonUntil); rawUntil != "" {
							parsed, err := wsParseUntilTime(rawUntil, time.Now())
							if err != nil {
								p.app.Notify("warning", "Kanban", err.Error())
								return
							}
							untilTS = timestamppb.New(parsed)
						} else if !kbReasonReq {
							p.app.Notify("warning", "Kanban", "Enter a future time (e.g. +2h, +1d, or 2026-05-01 09:00).")
							return
						}
					}
					v := kbReasonVerb
					sendRsn := ""
					if kbReasonAsks || kbReasonReq {
						sendRsn = rsn
					}
					clearKbTaskPrompts()
					runTaskMove(tid, v, sendRsn, untilTS)
				}
				canSubmit := !anyMoveBusy && (!kbReasonReq || strings.TrimSpace(kbReasonText) != "") && (!kbReasonNeedsUntil || kbReasonReq || strings.TrimSpace(kbReasonUntil) != "")
				goBtn := uiBtnLoading("ws-kb-mv-reason-go", wsCleanLabel(kbReasonVerb), m.ButtonSolid, m.RolePrimary, !canSubmit, kbMoveBusyKey == tid+":"+kbReasonVerb, submitPromptMove)
				cancelBtn := uiBtn("ws-kb-mv-reason-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, clearKbTaskPrompts)

				var promptNode m.Node
				switch {
				case kbReasonNeedsUntil && (kbReasonAsks || kbReasonReq):
					untilPlaceholder := "Until (e.g. +2h, +1d, 2026-05-01 09:00)…"
					if kbReasonReq {
						untilPlaceholder = "Until (optional, e.g. +2h, +1d)…"
					}
					rsnPlaceholder := cmp.Or(kbReasonLabel, "Reason") + " (optional)…"
					if kbReasonReq {
						rsnPlaceholder = cmp.Or(kbReasonLabel, "Reason") + " (required)…"
					}
					untilIn := m.Input(m.InputProps{
						ID:          "ws-kb-mv-until",
						Value:       &kbReasonUntil,
						Placeholder: untilPlaceholder,
						AutoFocus:   true,
						Rounded:     m.RadiusNone,
						OnChange:    setKbReasonUntil,
						OnSubmit:    func(string) { submitPromptMove() },
						OnKeyDown:   wsEscapeKey(clearKbTaskPrompts),
						Style:       formInputStyle(th).Grow(1).MinW(0),
					})
					rsnIn := m.Input(m.InputProps{
						ID:          "ws-kb-mv-reason",
						Value:       &kbReasonText,
						Placeholder: rsnPlaceholder,
						Rounded:     m.RadiusNone,
						OnChange:    setKbReasonText,
						OnSubmit:    func(string) { submitPromptMove() },
						OnKeyDown:   wsEscapeKey(clearKbTaskPrompts),
						Style:       formInputStyle(th).Grow(1).MinW(0),
					})
					if kbCompactDetail {
						kbPromptStacked = true
						promptNode = m.VStack(
							untilIn,
							m.HStack(rsnIn, goBtn, cancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
						).Gap(0).Style(m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 1, L.PaneX))
					} else {
						promptNode = m.HStack(untilIn, rsnIn, goBtn, cancelBtn).Gap(L.GapInline).Style(
							m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX),
						)
					}
				case kbReasonNeedsUntil:
					promptNode = m.HStack(
						m.Input(m.InputProps{
							ID:          "ws-kb-mv-until",
							Value:       &kbReasonUntil,
							Placeholder: "Until (e.g. +30m, +2h, +1d, 2026-05-01 09:00)…",
							AutoFocus:   true,
							Rounded:     m.RadiusNone,
							OnChange:    setKbReasonUntil,
							OnSubmit:    func(string) { submitPromptMove() },
							OnKeyDown:   wsEscapeKey(clearKbTaskPrompts),
							Style:       formInputStyle(th).Grow(1).MinW(0),
						}),
						goBtn,
						cancelBtn,
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX))
				default:
					promptNode = m.HStack(
						m.Input(m.InputProps{
							ID:          "ws-kb-mv-reason",
							Value:       &kbReasonText,
							Placeholder: cmp.Or(kbReasonLabel, "Reason") + " (required)…",
							AutoFocus:   true,
							Rounded:     m.RadiusNone,
							OnChange:    setKbReasonText,
							OnSubmit:    func(string) { submitPromptMove() },
							OnKeyDown:   wsEscapeKey(clearKbTaskPrompts),
							Style:       formInputStyle(th).Grow(1).MinW(0),
						}),
						goBtn,
						cancelBtn,
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX))
				}
				footLines = append(footLines, promptNode)
			}
			taskFooter = m.VStack(footLines...).Gap(0).Style(m.NewStyle().WPct(100).Fixed())
		}

		kbChrome := 12
		if win.W > 0 && win.W < wsWide2PaneBreakpoint {
			kbChrome += 2
		}
		if len(boardTabs) > 1 {
			kbChrome += 2
		}
		if len(colSummary) > 0 {
			kbChrome += 2
			if kbCompactDetail {
				kbChrome++
			}
		}
		if newTaskOpen {
			kbChrome += 2 + 2*L.PaneY
		}
		if stackFooter {
			kbChrome++
		}
		if kbPromptOpen {
			kbChrome += 3
			if kbPromptStacked {
				kbChrome++
			}
		}
		kbScrolls := (win.H == 0 && len(tasks) > 10) || (win.H > 0 && len(tasks) > max(1, win.H-kbChrome))
		kbRightPad := max(0, L.PaneX-1)
		kbHdrRightPad := L.PaneX
		if kbScrolls {
			kbRightPad = L.ScrollGap
			kbHdrRightPad = L.ScrollGap + 2
		}

		var kanbanBody m.Node
		switch {
		case kanbanErr != "" && len(boards) == 0:
			kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
				wsEmptyOrErr(th, false, "", kanbanErr, kanbanUnimpl, ""))
		case (kanbanLoading || tasksLoading) && len(allTasks) == 0:
			kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
				m.Spinner(m.SpinnerProps{Label: "Loading board tasks…"}))
		case len(boards) == 0:
			kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
				m.Text("No boards", m.NewStyle().FGColor(th.FGSecondary)))
		case len(tasks) == 0 && kbStatusFilter != "":
			kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
				m.HStack(
					m.Text("No tasks in "+wsCleanLabel(kbStatusFilter), m.NewStyle().FGColor(th.FGSecondary)),
					flushTextBtn("ws-kb-col-clr", "Show all", th.Primary, func() {
						kbStatusFilterRef.Current = ""
						setKbStatusFilter("")
						setSelTaskIdx(0)
					}),
				).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter)),
			)
		case len(tasks) == 0:
			kanbanBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
				m.Text("No tasks", m.NewStyle().FGColor(th.FGSecondary)))
		default:
			kanbanBody = m.VirtualList(m.VirtualListProps[*kanbanv1.Row]{
				ID:         "ws-kanban-list",
				Items:      tasks,
				Selected:   &curTaskIdx,
				ItemHeight: 1,
				ItemKey:    func(r *kanbanv1.Row) string { return r.GetId() },
				Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				OnSelect: func(i int, r *kanbanv1.Row) {
					setSelTaskIdx(i)
					if r != nil {
						selTaskIDRef.Current = r.GetId()
					}
					clearKbTaskPrompts()
				},
				OnActivate: func(i int, r *kanbanv1.Row) {
					setSelTaskIdx(i)
					openKbTaskModal(r)
				},
				RenderItem: func(r *kanbanv1.Row, _ int, selected, focused bool) m.Node {
					stFG := wsStateColor(th, r.GetStatus())
					titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					asgnSt := m.NewStyle().W(wsKanbanAssigneeColW).Fixed().FGColor(th.FGSecondary).Truncate()
					prioSt := m.NewStyle().W(wsKanbanPrioColW).Fixed().FGColor(th.FGSecondary).NoWrapText()
					if selected {
						if focused {
							if stFG == th.Primary || stFG == th.FGSecondary {
								stFG = th.FGHighlightStrong
							} else {
								stFG = m.Mix(stFG, th.FGHighlightStrong, 0.55)
							}
							titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
							asgnSt = asgnSt.FGColor(th.FGHighlight)
							prioSt = prioSt.FGColor(th.FGHighlight)
						} else {
							titleSt = titleSt.FGColor(th.FGHighlight).Bold()
						}
					} else {
						switch {
						case r.GetPriority() >= 3:
							prioSt = prioSt.FGColor(th.Error).Bold()
						case r.GetPriority() >= 1:
							prioSt = prioSt.FGColor(th.Warning).Bold()
						}
					}
					stText := cmp.Or(wsCleanLabel(r.GetStatus()), "Open")
					if r.GetLive() {
						stText = "● " + stText
					}
					return listRowFocus(L, th, selected, focused, kbRightPad, m.HStack(
						m.Text(stText, m.NewStyle().W(wsKanbanStatusColW).Fixed().FGColor(stFG).Bold().NoWrapText().Truncate()),
						m.Text(fmt.Sprintf("P%d", r.GetPriority()), prioSt),
						m.Text(cmp.Or(state.CleanText(r.GetTitle()), r.GetId()), titleSt),
						m.Text(cmp.Or(state.CleanText(r.GetAssignee()), "-"), asgnSt),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)))
				},
			})
		}

		if kbModalOpen && kbModalTaskID != "" {
			curModalTask := kbModalResp.GetTask()
			modalBoard := cmp.Or(kbModalBoard, selBoard)
			modalTID := kbModalTaskID
			saveEditTask := func() {
				cli := p.app.Client()
				if cli == nil || modalBoard == "" || modalTID == "" {
					return
				}
				title := strings.TrimSpace(kbEditTitle)
				if title == "" {
					p.app.Notify("warning", "Kanban", "Task title is required.")
					return
				}
				prio := int32(0)
				if rawP := strings.TrimSpace(kbEditPrio); rawP != "" {
					v, err := strconv.Atoi(rawP)
					if err != nil {
						p.app.Notify("warning", "Kanban", "Priority must be a whole number.")
						return
					}
					prio = int32(v)
				}
				unlock, ok := autoBusy.tryLock("kb:modal:"+modalTID, "save")
				if !ok {
					return
				}
				bodyVal := kbEditBody
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Save(ctx, &kanbanv1.SaveRequest{
						Profile:  p.profile,
						Board:    modalBoard,
						Id:       modalTID,
						Title:    &title,
						Body:     &bodyVal,
						Priority: &prio,
					})
					if err != nil {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
						return
					}
					if resp != nil {
						setKbModalResp(resp)
					}
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Task saved."))
					reloadKanban()
				}()
			}
			assignModalTask := func() {
				cli := p.app.Client()
				if cli == nil || modalBoard == "" || modalTID == "" {
					return
				}
				unlock, ok := autoBusy.tryLock("kb:modal:"+modalTID, "assign")
				if !ok {
					return
				}
				assignee := strings.TrimSpace(kbEditAssignee)
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Assign(ctx, &kanbanv1.AssignRequest{
						Profile:  p.profile,
						Board:    modalBoard,
						Id:       modalTID,
						Assignee: assignee,
					})
					if err != nil {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
						return
					}
					if resp != nil {
						setKbModalResp(resp)
						if tk := resp.GetTask(); tk != nil {
							setKbEditAssignee(tk.GetAssignee())
						}
					}
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Assignee updated."))
					reloadKanban()
				}()
			}
			postModalComment := func() {
				cli := p.app.Client()
				txt := strings.TrimSpace(kbCommentText)
				if cli == nil || modalBoard == "" || modalTID == "" || txt == "" {
					return
				}
				unlock, ok := autoBusy.tryLock("kb:modal:"+modalTID, "comment")
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Comment(ctx, &kanbanv1.CommentRequest{
						Profile: p.profile,
						Board:   modalBoard,
						Id:      modalTID,
						Text:    txt,
					})
					if err != nil {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
						return
					}
					if resp != nil {
						setKbModalResp(resp)
					}
					setKbCommentText("")
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Comment added."))
				}()
			}

			modBusy := autoBusy.has("kb:modal:" + modalTID)
			var modLines []m.Node
			if kbModalLoading && kbModalResp == nil {
				modLines = append(modLines, m.Spinner(m.SpinnerProps{Label: "Loading task…"}))
			}
			if kbModalErr != "" {
				modLines = append(modLines, m.Text(kbModalErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			if curModalTask != nil {
				metaParts := []string{
					cmp.Or(wsCleanLabel(curModalTask.GetStatus()), "Open"),
					fmt.Sprintf("P%d", curModalTask.GetPriority()),
				}
				if cr := wsFormatTime(curModalTask.GetCreated()); cr != "" {
					metaParts = append(metaParts, "created "+cr)
				}
				if unt := wsFormatTime(curModalTask.GetUntil()); unt != "" {
					metaParts = append(metaParts, "until "+unt)
				}
				if ws := state.CleanText(curModalTask.GetWorkspace()); ws != "" {
					metaParts = append(metaParts, ws)
				}
				if br := state.CleanText(curModalTask.GetBranch()); br != "" {
					metaParts = append(metaParts, "branch "+br)
				}
				modLines = append(modLines, m.HStack(
					statusTag(th, cmp.Or(wsCleanLabel(curModalTask.GetStatus()), "Open"), wsStateColor(th, curModalTask.GetStatus())),
					m.Text(strings.Join(metaParts[1:], " · "), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				if errTxt := state.CleanText(curModalTask.GetLastError()); errTxt != "" {
					modLines = append(modLines, m.Text("Error: "+errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
				}
				if resTxt := state.CleanText(curModalTask.GetResult()); resTxt != "" {
					modLines = append(modLines, m.Text("Result: "+wsOneLineSummary(resTxt), m.NewStyle().FGColor(th.Success).WrapMode(m.WrapWord)))
				}
			}

			modLines = append(modLines,
				microLabel(th, "Details"),
				m.HStack(
					m.Input(m.InputProps{
						ID: "ws-kb-mod-title", Value: &kbEditTitle, Placeholder: "Task title…",
						AutoFocus: true, Rounded: m.RadiusNone, OnChange: setKbEditTitle,
						OnSubmit: func(string) { saveEditTask() },
						Style:    formInputStyle(th).Grow(1).MinW(0),
					}),
					m.Input(m.InputProps{
						ID: "ws-kb-mod-prio", Value: &kbEditPrio, Placeholder: "Prio",
						Rounded: m.RadiusNone, OnChange: setKbEditPrio,
						OnSubmit: func(string) { saveEditTask() },
						Style:    formInputStyle(th).W(wsKanbanPrioInputW).Fixed(),
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Box(m.Props{
					Style:          m.NewStyle().WPct(100).Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setKbEditBodyFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setKbEditBodyFocused(false) },
				}, framedTextArea(th, kbEditBodyFocused, 3, m.TextAreaProps{
					ID:          "ws-kb-mod-body",
					Value:       &kbEditBody,
					Placeholder: "Task details and acceptance criteria…",
					MinRows:     3,
					MaxRows:     3,
					SoftWrap:    true,
					OnChange:    setKbEditBody,
				})),
				m.HStack(
					uiBtnLoading("ws-kb-mod-save", "Save Task", m.ButtonSolid, m.RolePrimary, modBusy || strings.TrimSpace(kbEditTitle) == "", autoBusy.is("kb:modal:"+modalTID, "save"), saveEditTask),
				).Gap(L.GapInline),
				m.Divider(),
				microLabel(th, "Assignment"),
				m.HStack(
					m.Input(m.InputProps{
						ID: "ws-kb-mod-assign-in", Value: &kbEditAssignee, Placeholder: "Assignee profile (blank to unassign)",
						Rounded: m.RadiusNone, OnChange: setKbEditAssignee,
						OnSubmit: func(string) { assignModalTask() },
						Style:    formInputStyle(th).Grow(1).MinW(0),
					}),
					uiBtnLoading("ws-kb-mod-assign-go", "Assign", m.ButtonFlat, m.RolePrimary, modBusy, autoBusy.is("kb:modal:"+modalTID, "assign"), assignModalTask),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Divider(),
			)

			comments := kbModalResp.GetComments()
			modLines = append(modLines, microLabel(th, fmt.Sprintf("Comments (%d)", len(comments))))
			if len(comments) == 0 {
				modLines = append(modLines, m.Text("No comments yet", m.NewStyle().FGColor(th.FGSecondary)))
			}
			for _, cm := range comments {
				who := cmp.Or(state.CleanText(cm.GetAuthor()), "Note")
				when := wsFormatTime(cm.GetAt())
				hdr := who
				if when != "" {
					hdr += " · " + when
				}
				modLines = append(modLines, m.VStack(
					m.Text(hdr, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
					m.Text(state.CleanText(cm.GetBody()), m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
				).Gap(0).Key(fmt.Sprintf("kbcm-%d", cm.GetId())))
			}
			modLines = append(modLines, m.HStack(
				m.Input(m.InputProps{
					ID: "ws-kb-mod-cm-in", Value: &kbCommentText, Placeholder: "Add a comment…",
					Rounded: m.RadiusNone, OnChange: setKbCommentText,
					OnSubmit: func(string) { postModalComment() },
					Style:    formInputStyle(th).Grow(1).MinW(0),
				}),
				uiBtnLoading("ws-kb-mod-cm-go", "Comment", m.ButtonFlat, m.RolePrimary, modBusy || strings.TrimSpace(kbCommentText) == "", autoBusy.is("kb:modal:"+modalTID, "comment"), postModalComment),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))

			modScrollH := max(10, min(20, win.H-10))
			if win.H <= 0 {
				modScrollH = 16
			}
			modBody := m.ScrollView(m.ScrollViewProps{
				ID:        "ws-kb-mod-scroll",
				Focusable: false,
				Style:     m.NewStyle().WPct(100).MaxH(modScrollH).Grow(1).MinH(0),
			}, m.VStack(modLines...).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(1, L.ScrollGap, 1, 0)))

			modFooter := m.HStack(
				uiBtn("ws-kb-mod-close", "Close", m.ButtonFlat, m.RoleDefault, false, closeKbModal),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))

			modTitle := "Task #" + modalTID
			if curModalTask != nil && state.CleanText(curModalTask.GetTitle()) != "" {
				modTitle = "#" + modalTID + " · " + state.CleanText(curModalTask.GetTitle())
			}
			kbTaskModal = uiModal(true, modTitle, "Board: "+modalBoard, L.DialogAuthW, win.W, win.H, modFooter, closeKbModal, modBody)
		}

		var kbChildren []m.Node
		kbNewLbl := "+ Task"
		kbNewVar := m.ButtonSolid
		kbNewRole := m.RolePrimary
		if newTaskOpen {
			kbNewLbl = "Close"
			kbNewVar = m.ButtonFlat
			kbNewRole = m.RoleDefault
		}
		kbTitle := fmt.Sprintf("Kanban Boards (%d)", len(boards))
		if len(boards) == 1 {
			bTitle := cmp.Or(state.CleanText(boards[0].GetName()), boards[0].GetSlug())
			bCount := boards[0].GetTotal()
			if kbCompactDetail {
				kbTitle = fmt.Sprintf("%s (%d)", bTitle, bCount)
			} else {
				kbTitle = fmt.Sprintf("Kanban · %s (%d)", bTitle, bCount)
			}
		} else if kbCompactDetail {
			kbTitle = fmt.Sprintf("Kanban (%d)", len(boards))
		}
		kbArchVar := m.ButtonText
		kbArchRole := m.RoleDefault
		if kbShowArchived {
			kbArchVar = m.ButtonFlat
			kbArchRole = m.RolePrimary
		}
		kbDispatchBusy := autoBusy.has("kb:dispatch")
		kbRight := wsHeaderWithRefresh(L, th,
			refreshBtn("ws-kb-ref", "Refresh", reloadKanban),
			uiBtn("ws-kb-arch-tog", "Archived", kbArchVar, kbArchRole, selBoard == "", func() {
				next := !kbShowArchived
				setKbShowArchived(next)
				kbShowArchivedRef.Current = next
				clearKbTaskPrompts()
				loadKanbanTasks(selBoard, next)
			}),
			uiBtnLoading("ws-kb-dispatch", "Dispatch", m.ButtonText, m.RoleDefault, selBoard == "" || kbDispatchBusy, kbDispatchBusy, func() {
				cli := p.app.Client()
				if cli == nil || selBoard == "" {
					return
				}
				unlock, ok := autoBusy.tryLock("kb:dispatch", "dispatch")
				if !ok {
					return
				}
				board := selBoard
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					resp, err := kanbanv1connect.NewKanbanServiceClient(cli.Conn()).Dispatch(ctx, &kanbanv1.DispatchRequest{
						Profile: p.profile, Board: board,
					})
					if err != nil {
						p.app.Notify("error", "Kanban", state.ErrorMessage(err))
						return
					}
					p.app.Notify("success", "Kanban", cmp.Or(state.CleanText(resp.GetMessage()), "Dispatch completed."))
					reloadKanban()
				}()
			}),
			uiBtn("ws-kb-new", kbNewLbl, kbNewVar, kbNewRole, selBoard == "", func() { setNewTaskOpen(!newTaskOpen) }),
		)

		kbChildren = append(kbChildren, paneHeader(L, th, wsPaneTitle(th, kbTitle), kbRight))
		if len(boardTabs) > 1 {
			kbChildren = append(kbChildren, wsSectionBar(L, th, "ws-kb-bd", selBoard, boardTabs, func(slug string) {
				selBoardRef.Current = slug
				setSelBoard(slug)
				selTaskIDRef.Current = ""
				kbStatusFilterRef.Current = ""
				setKbStatusFilter("")
				setTasksResp(nil)
				setSelTaskIdx(0)
				clearKbTaskPrompts()
				loadKanbanTasks(slug, kbShowArchivedRef.Current)
			}))
		}
		if len(colSummary) > 0 {
			kbChildren = append(kbChildren,
				m.HStack(colSummary...).Gap(0).Style(m.NewStyle().WPct(100).Fixed().GapXY(1, 0).WrapItems().Align(m.AlignCenter).PadXY(L.PaneX, 0)),
				m.Divider(),
			)
		}
		if newTaskOpen {
			kbChildren = append(kbChildren,
				m.HStack(
					m.Input(m.InputProps{
						ID: "ws-kb-new-title", Value: &newTaskTitle, Placeholder: "New task title…",
						Rounded: m.RadiusNone, AutoFocus: true, OnChange: setNewTaskTitle,
						OnSubmit:  func(string) { createTask() },
						OnKeyDown: wsEscapeKey(func() { setNewTaskOpen(false) }),
						Style:     formInputStyle(th).Grow(1).MinW(0),
					}),
					m.Input(m.InputProps{
						ID: "ws-kb-new-prio", Value: &newTaskPrio, Placeholder: "Prio (0+)",
						Rounded: m.RadiusNone, OnChange: setNewTaskPrio,
						OnSubmit:  func(string) { createTask() },
						OnKeyDown: wsEscapeKey(func() { setNewTaskOpen(false) }),
						Style:     formInputStyle(th).W(wsKanbanPrioInputW).Fixed(),
					}),
					uiBtnLoading("ws-kb-new-go", "Create", m.ButtonSolid, m.RolePrimary, newTaskSaving, newTaskSaving, createTask),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadXY(L.PaneX, L.PaneY)),
				m.Divider(),
			)
		}
		if len(tasks) > 0 {
			kbChildren = append(kbChildren,
				m.HStack(
					m.Text("Status", m.NewStyle().W(wsKanbanStatusColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
					m.Text("Prio", m.NewStyle().W(wsKanbanPrioColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
					m.Text("Task", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
					m.Text("Assignee", m.NewStyle().W(wsKanbanAssigneeColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, kbHdrRightPad, 0, L.PaneX)),
				m.Divider(),
			)
		}
		kbChildren = append(kbChildren, kanbanBody)
		if taskFooter != nil {
			kbChildren = append(kbChildren, taskFooter)
		}
		detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()}, kbChildren...)

	case "webhooks":
		listener := hooksResp.GetListener()
		compactWhHdr := win.W > 0 && win.W < wsWhHdrCompactW
		listDotFG := th.FGSecondary
		listDotLabel := "Listener off"
		if compactWhHdr {
			listDotLabel = "Off"
		}
		listAddr := ""
		if listener != nil {
			base := state.CleanText(listener.GetBase())
			addr := state.CleanText(listener.GetAddress())
			listAddr = cmp.Or(base, addr)
			if base != "" && addr != "" && base != addr {
				listAddr = base + " (" + addr + ")"
			}
			switch {
			case listener.GetProblem() != "":
				listDotFG = th.Error
				listDotLabel = "Error"
			case listener.GetListening():
				listDotFG = th.Success
				if compactWhHdr {
					listDotLabel = "Live"
				} else {
					listDotLabel = "Listening"
				}
			case listener.GetEnabled():
				listDotFG = th.Warning
				if compactWhHdr {
					listDotLabel = "Down"
				} else {
					listDotLabel = "Not listening"
				}
			}
		}

		renewKinds := make(map[string]bool)
		postedKinds := make(map[string]bool)
		for _, k := range hooksResp.GetKinds() {
			if k.GetRenews() {
				renewKinds[k.GetName()] = true
			}
			if k.GetPosted() {
				postedKinds[k.GetName()] = true
			}
		}

		createWebhook := func() {
			cli := p.app.Client()
			if cli == nil || newWhSaving {
				return
			}
			name := strings.TrimSpace(newWhName)
			if name == "" {
				p.app.Notify("warning", "Webhooks", "Webhook name is required.")
				return
			}
			unlock, ok := autoBusy.tryLock("wh:create", "create")
			if !ok {
				return
			}
			var evList []string
			for _, part := range strings.Split(newWhEvents, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					evList = append(evList, trimmed)
				}
			}
			setNewWhSaving(true)
			go func() {
				defer unlock()
				defer setNewWhSaving(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Save(ctx, &webhooksv1.SaveRequest{
					Profile: p.profile,
					Hook: &webhooksv1.Hook{
						Name:    name,
						Events:  evList,
						Prompt:  strings.TrimSpace(newWhPrompt),
						Deliver: strings.TrimSpace(newWhDeliver),
					},
				})
				if err != nil {
					p.app.Notify("error", "Webhooks", state.ErrorMessage(err))
					return
				}
				if resp != nil && resp.GetSecret() != "" {
					setWhRotatedName(name)
					setWhRotatedSecret(resp.GetSecret())
				}
				p.app.Notify("success", "Webhooks", "Webhook "+name+" created.")
				setNewWhOpen(false)
				setNewWhName("")
				setNewWhEvents("")
				setNewWhPrompt("")
				setNewWhDeliver("")
				reloadWebhooks(selWebhookRef.Current)
			}()
		}

		whFormW := autoDetailW
		if (win.W == 0 || win.W >= wsInnerSplitBreakpoint) && autoDetailW > 0 {
			whFormW = autoDetailW / 2
		}
		stackWhInputs := whFormW > 0 && whFormW < wsFormStackBreakpoint

		var hookNodes []m.Node
		if listAddr != "" {
			hookNodes = append(hookNodes, m.Text("Listener: "+listAddr, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		}
		if listener != nil && listener.GetProblem() != "" {
			hookNodes = append(hookNodes, m.Text(state.CleanText(listener.GetProblem()), m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		}
		if whRotatedSecret != "" {
			hookNodes = append(hookNodes, cardBoxColored(L, th, th.Success, true,
				m.HStack(
					m.Text("Webhook secret for "+cmp.Or(whRotatedName, "webhook")+" (shown once)", m.NewStyle().FGColor(th.Success).Bold().Grow(1).MinW(0).Truncate()),
					flushTextBtn("ws-wh-sec-dismiss", "Dismiss", th.FGSecondary, func() {
						setWhRotatedSecret("")
						setWhRotatedName("")
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(whRotatedSecret, m.NewStyle().FGColor(th.FGHighlight).WrapMode(m.WrapWord)),
			))
		}
		if newWhOpen {
			whNameIn := m.Input(m.InputProps{
				ID: "ws-wh-new-name", Value: &newWhName, Placeholder: "Name (e.g. github-pr)",
				AutoFocus: true, Rounded: m.RadiusNone, OnChange: setNewWhName,
				OnKeyDown: wsEscapeKey(func() { setNewWhOpen(false) }),
				Style:     formInputStyle(th).Grow(1).MinW(0),
			})
			whEventsIn := m.Input(m.InputProps{
				ID: "ws-wh-new-events", Value: &newWhEvents, Placeholder: "Events (optional, comma-separated)",
				Rounded: m.RadiusNone, OnChange: setNewWhEvents,
				OnKeyDown: wsEscapeKey(func() { setNewWhOpen(false) }),
				Style:     formInputStyle(th).Grow(1).MinW(0),
			})
			var whTopFields m.Node
			if stackWhInputs {
				whNameIn = m.Input(m.InputProps{
					ID: "ws-wh-new-name", Value: &newWhName, Placeholder: "Name (e.g. github-pr)",
					AutoFocus: true, Rounded: m.RadiusNone, OnChange: setNewWhName,
					OnKeyDown: wsEscapeKey(func() { setNewWhOpen(false) }),
					Style:     formInputStyle(th).WPct(100),
				})
				whEventsIn = m.Input(m.InputProps{
					ID: "ws-wh-new-events", Value: &newWhEvents, Placeholder: "Events (optional, comma-separated)",
					Rounded: m.RadiusNone, OnChange: setNewWhEvents,
					OnKeyDown: wsEscapeKey(func() { setNewWhOpen(false) }),
					Style:     formInputStyle(th).WPct(100),
				})
				whTopFields = m.VStack(whNameIn, whEventsIn).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
			} else {
				whTopFields = m.HStack(whNameIn, whEventsIn).Gap(L.GapInline).Style(m.NewStyle().WPct(100))
			}
			hookNodes = append(hookNodes, cardBoxColored(L, th, th.Primary, false,
				m.Text("New Webhook", m.NewStyle().FGColor(th.FGHighlight).Bold()),
				whTopFields,
				m.Input(m.InputProps{
					ID: "ws-wh-new-prompt", Value: &newWhPrompt, Placeholder: "Prompt template (optional; blank uses full payload)",
					Rounded: m.RadiusNone, OnChange: setNewWhPrompt,
					OnKeyDown: wsEscapeKey(func() { setNewWhOpen(false) }),
					Style:     formInputStyle(th).WPct(100),
				}),
				renderDeliverPicker("ws-wh-deliv", newWhDeliver, "ws-wh-new-deliver", setNewWhDeliver, nil),
				m.Input(m.InputProps{
					ID: "ws-wh-new-deliver", Value: &newWhDeliver, Placeholder: "Deliver target (optional, e.g. notice, local)",
					Rounded: m.RadiusNone, OnChange: setNewWhDeliver, OnSubmit: func(string) { createWebhook() },
					OnKeyDown: wsEscapeKey(func() { setNewWhOpen(false) }),
					Style:     formInputStyle(th).WPct(100),
				}),
				m.HStack(
					uiBtnLoading("ws-wh-new-go", "Create Webhook", m.ButtonSolid, m.RolePrimary, newWhSaving, newWhSaving, createWebhook),
					uiBtn("ws-wh-new-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setNewWhOpen(false) }),
				).Gap(L.GapInline),
			))
		}
		if len(webhooks) == 0 {
			hookNodes = append(hookNodes, wsEmptyOrErr(th, hooksLoading, "Loading webhooks…", hooksErr, hooksUnimpl,
				"No webhooks"))
		}
		for _, item := range webhooks {
			hk := item
			hName := hk.GetName()
			selected := selWebhook == hName
			disabled := hk.GetDisabled()
			declared := hk.GetDeclared()
			whScope := "wh:" + hName
			whBusy := autoBusy.has(whScope)
			stLabel, stCol := "Active", th.Success
			if disabled {
				stLabel, stCol = "Disabled", th.FGSecondary
			} else if hk.GetProblem() != "" {
				stLabel, stCol = "Problem", th.Error
			}
			metaParts := []string{}
			if hk.GetKind() != "" {
				metaParts = append(metaParts, hk.GetKind())
			}
			if len(hk.GetEvents()) > 0 {
				metaParts = append(metaParts, strings.Join(hk.GetEvents(), ", "))
			}
			if del := state.CleanText(cmp.Or(hk.GetDeliverShown(), hk.GetDeliver())); del != "" {
				metaParts = append(metaParts, "-> "+del)
			}

			var hBtns []m.Node
			hBtns = append(hBtns, uiBtn("ws-wh-deliv-"+hName, "Deliveries", wsSelectBtnVariant(selected), wsSelectBtnRole(selected), false, func() {
				next := hName
				if selWebhookRef.Current == hName {
					next = ""
				}
				selWebhookRef.Current = next
				setSelWebhook(next)
				loadWebhookDeliveries(next)
			}))
			hBtns = append(hBtns, uiBtnLoading("ws-wh-test-"+hName, "Test", m.ButtonFlat, m.RoleDefault, disabled || whBusy, autoBusy.is(whScope, "test"), func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				unlock, ok := autoBusy.tryLock(whScope, "test")
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Test(ctx, &webhooksv1.TestRequest{
						Profile: p.profile, Name: hName,
					})
					if err != nil {
						p.app.Notify("error", hName, state.ErrorMessage(err))
						return
					}
					status := resp.GetStatus()
					detail := state.CleanText(cmp.Or(resp.GetNote(), resp.GetAnswer()))
					msg := detail
					if status > 0 {
						msg = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", status, detail))
					} else if msg == "" {
						msg = "Webhook test failed."
					}
					level := "error"
					if status >= 200 && status < 300 {
						level = "success"
					} else if status >= 300 && status < 400 {
						level = "warning"
					}
					p.app.Notify(level, hName, msg)
					loadWebhookDeliveries(selWebhookRef.Current)
				}()
			}))
			if renewKinds[hk.GetKind()] {
				hBtns = append(hBtns, uiBtnLoading("ws-wh-renew-"+hName, "Renew", m.ButtonFlat, m.RoleDefault, whBusy, autoBusy.is(whScope, "renew"), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					unlock, ok := autoBusy.tryLock(whScope, "renew")
					if !ok {
						return
					}
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Renew(ctx, &webhooksv1.NameRequest{
							Profile: p.profile, Name: hName,
						})
						if err != nil {
							p.app.Notify("error", hName, state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", hName, cmp.Or(state.CleanText(resp.GetSaid()), "Subscription renewed."))
						reloadWebhooks(selWebhookRef.Current)
					}()
				}))
			}
			if !declared {
				togLbl := "Disable"
				togRole := m.RoleWarning
				if disabled {
					togLbl = "Enable"
					togRole = m.RolePrimary
				}
				hBtns = append(hBtns, uiBtnLoading("ws-wh-tog-"+hName, togLbl, m.ButtonFlat, togRole, whBusy, autoBusy.is(whScope, "toggle"), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					cloned, ok := proto.Clone(hk).(*webhooksv1.Hook)
					if !ok {
						return
					}
					unlock, ok := autoBusy.tryLock(whScope, "toggle")
					if !ok {
						return
					}
					cloned.Disabled = !disabled
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						if _, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Save(ctx, &webhooksv1.SaveRequest{
							Profile:  p.profile,
							Original: hName,
							Hook:     cloned,
							Revision: hk.GetRevision(),
						}); err != nil {
							p.app.Notify("error", hName, state.ErrorMessage(err))
							return
						}
						if disabled {
							p.app.Notify("success", hName, "Webhook enabled.")
						} else {
							p.app.Notify("success", hName, "Webhook disabled.")
						}
						reloadWebhooks(selWebhookRef.Current)
					}()
				}))
				rotateDisabled := hk.GetUnsigned() || (hk.GetKind() != "" && !postedKinds[hk.GetKind()])
				hBtns = append(hBtns, uiBtnLoading("ws-wh-rot-"+hName, "Rotate", m.ButtonFlat, m.RoleDefault, rotateDisabled || whBusy, autoBusy.is(whScope, "rotate"), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					unlock, ok := autoBusy.tryLock(whScope, "rotate")
					if !ok {
						return
					}
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						resp, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Rotate(ctx, &webhooksv1.NameRequest{
							Profile: p.profile, Name: hName,
						})
						if err != nil {
							p.app.Notify("error", hName, state.ErrorMessage(err))
							return
						}
						if resp != nil && resp.GetSecret() != "" {
							setWhRotatedName(hName)
							setWhRotatedSecret(resp.GetSecret())
						}
						p.app.Notify("success", hName, "Webhook secret rotated.")
						reloadWebhooks(selWebhookRef.Current)
					}()
				}))
				if hName != "" && confirmDelWh == hName {
					hBtns = append(hBtns,
						uiBtnLoading("ws-wh-delok-"+hName, "Confirm Delete", m.ButtonSolid, m.RoleDanger, whBusy, autoBusy.is(whScope, "delete"), func() {
							cli := p.app.Client()
							if cli == nil {
								return
							}
							unlock, ok := autoBusy.tryLock(whScope, "delete")
							if !ok {
								return
							}
							go func() {
								defer unlock()
								ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
								defer cancel()
								if _, err := webhooksv1connect.NewWebhooksServiceClient(cli.Conn()).Remove(ctx, &webhooksv1.NameRequest{
									Profile: p.profile, Name: hName,
								}); err != nil {
									p.app.Notify("error", hName, state.ErrorMessage(err))
									return
								}
								setConfirmDelWh("")
								nextSel := selWebhookRef.Current
								if nextSel == hName {
									selWebhookRef.Current = ""
									setSelWebhook("")
									nextSel = ""
								}
								p.app.Notify("success", hName, "Webhook deleted.")
								reloadWebhooks(nextSel)
							}()
						}),
						uiBtn("ws-wh-delno-"+hName, "Cancel", m.ButtonFlat, m.RoleDefault, whBusy, func() { setConfirmDelWh("") }),
					)
				} else {
					hBtns = append(hBtns, uiBtn("ws-wh-del-"+hName, "Delete", m.ButtonFlat, m.RoleDanger, whBusy, func() { setConfirmDelWh(hName) }))
				}
			}

			bCol := th.Border
			if selected {
				bCol = th.Primary
			}
			cardItems := []m.Node{
				m.HStack(
					m.Text(hName, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, stLabel, stCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			}
			if len(metaParts) > 0 {
				cardItems = append(cardItems, m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
			}
			if hk.GetUrl() != "" {
				cardItems = append(cardItems, m.Text(state.CleanText(hk.GetUrl()), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
			}
			if declared {
				if mgd := state.CleanText(hk.GetManaged()); mgd != "" {
					cardItems = append(cardItems, m.Text(mgd, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
			}
			if hk.GetProblem() != "" {
				cardItems = append(cardItems, m.Text(state.CleanText(hk.GetProblem()), m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			cardItems = append(cardItems, m.HStack(hBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
			hookNodes = append(hookNodes, wsKeyed("wh-"+hName, cardBoxColored(L, th, bCol, true, cardItems...)))
		}

		var delivNodes []m.Node
		if len(whDeliveries) == 0 {
			delivNodes = append(delivNodes, m.Text("No deliveries", m.NewStyle().FGColor(th.FGSecondary)))
		}
		for _, dv := range whDeliveries {
			codeText := ""
			if dv.GetCode() > 0 {
				codeText = fmt.Sprintf("%d", dv.GetCode())
			}
			line := fmt.Sprintf("%s · %s", cmp.Or(dv.GetHook(), "hook"), cmp.Or(dv.GetEvent(), "event"))
			delivNodes = append(delivNodes, m.VStack(
				m.HStack(
					m.Text(line, m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, strings.TrimSpace(cmp.Or(wsCleanLabel(dv.GetStatus()), "Done")+" "+codeText), wsStateColor(th, dv.GetStatus())),
					m.Text(wsFormatTime(dv.GetAt()), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				func() m.Node {
					if rsn := state.CleanText(dv.GetReason()); rsn != "" {
						return m.Text(rsn, m.NewStyle().FGColor(th.FGSecondary).Truncate())
					}
					return nil
				}(),
			).Gap(0).Key("whd-"+dv.GetId()))
		}

		listDotGlyph := "●"
		if listDotFG == th.FGSecondary {
			listDotGlyph = "◦"
		}
		whNewLbl := "+ New Webhook"
		if win.W > 0 && win.W < wsWhBtnCompactW {
			whNewLbl = "+ New"
		}
		whNewVar := m.ButtonSolid
		whNewRole := m.RolePrimary
		if newWhOpen {
			whNewLbl = "Close"
			whNewVar = m.ButtonFlat
			whNewRole = m.RoleDefault
		}
		whHeaderRight := wsHeaderWithRefresh(L, th,
			refreshBtn("ws-wh-ref", "Refresh", func() { reloadWebhooks(selWebhookRef.Current) }),
			statusDot(th, listDotGlyph, listDotLabel, listDotFG, th.FGSecondary, m.Color{}),
			uiBtn("ws-wh-new-toggle", whNewLbl, whNewVar, whNewRole, false, func() {
				next := !newWhOpen
				setNewWhOpen(next)
				if next && len(deliverOpts) == 0 && !deliverLoading {
					reloadDeliverOpts()
				}
			}),
		)

		delivTitle := "Recent Deliveries"
		if selWebhook != "" {
			delivTitle = "Deliveries: " + selWebhook
		}
		whLeftEst := 2
		if listAddr != "" {
			whLeftEst += 2
		}
		if listener != nil && listener.GetProblem() != "" {
			whLeftEst += 2
		}
		if whRotatedSecret != "" {
			whLeftEst += 4
		}
		if newWhOpen {
			whLeftEst += 15
		}
		if len(webhooks) == 0 {
			whLeftEst++
		} else {
			whLeftEst += len(webhooks)*6 + max(0, len(webhooks)-1)*L.GapBlock
		}
		whRightEst := 2
		if len(whDeliveries) == 0 {
			whRightEst++
		} else {
			whRightEst += len(whDeliveries) * (2 + L.GapBlock)
		}
		if win.W > 0 && win.W < wsInnerSplitBreakpoint {
			delivHdr := m.HStack(
				m.Text(delivTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				func() m.Node {
					if selWebhook != "" {
						return flushTextBtn("ws-wh-all", "Show all", th.Primary, func() {
							selWebhookRef.Current = ""
							setSelWebhook("")
							loadWebhookDeliveries("")
						})
					}
					return nil
				}(),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
			combined := append(hookNodes, m.Divider(), delivHdr)
			combined = append(combined, delivNodes...)
			whChrome := 8
			if win.W < wsWide2PaneBreakpoint {
				whChrome = 10
			}
			whAllScrolls := wsWillScroll(win.H, whChrome, whLeftEst+whRightEst+2)
			detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Webhooks (%d)", len(webhooks))), whHeaderRight),
				m.ScrollView(m.ScrollViewProps{
					ID: "ws-wh-scroll", Focusable: true,
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, whAllScrolls, combined...)),
			)
		} else {
			whLeftScrolls := wsWillScroll(win.H, 8, whLeftEst)
			whRightScrolls := wsWillScroll(win.H, 8, whRightEst)
			detailPane = m.HStack(
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
					paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Webhooks (%d)", len(webhooks))), whHeaderRight),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-wh-left", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, whLeftScrolls, hookNodes...)),
				),
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
					paneHeader(L, th, wsPaneTitle(th, delivTitle), func() m.Node {
						if selWebhook != "" {
							return flushTextBtn("ws-wh-all", "Show all", th.Primary, func() {
								selWebhookRef.Current = ""
								setSelWebhook("")
								loadWebhookDeliveries("")
							})
						}
						return nil
					}()),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-wh-right", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, whRightScrolls, delivNodes...)),
				),
			).Style(m.NewStyle().Flex(1).MinW(0).HPct(100).Clip())
		}

	case "runner":
		var svcNodes []m.Node
		if len(runnerSvcs) == 0 {
			svcNodes = append(svcNodes, wsEmptyOrErr(th, runnerLoading, "Loading services…", runnerErr, runnerUnimpl,
				"No services"))
		}
		for _, item := range runnerSvcs {
			sv := item
			sName := sv.GetName()
			sPid := sv.GetPid()
			dotFG := th.FGSecondary
			stLbl := cmp.Or(wsCleanLabel(sv.GetHealth()), "Stopped")
			switch {
			case sv.GetGone() != "" || strings.EqualFold(sv.GetHealth(), "failed"):
				dotFG = th.Error
				stLbl = "Failed"
			case sv.GetUnwell() != "" || sv.GetFailing() > 0:
				dotFG = th.Error
				stLbl = "Unwell"
			case sv.GetUp() && sv.GetReady():
				dotFG = th.Success
				stLbl = "Running"
			case sv.GetUp():
				dotFG = th.Warning
				stLbl = "Starting"
			case sv.GetStopping():
				dotFG = th.Warning
				stLbl = "Stopping"
			}

			var vBtns []m.Node
			svcScope := fmt.Sprintf("rsvc:%s:%d", sName, sPid)
			svcBusy := autoBusy.has(svcScope)
			for _, verb := range sv.GetVerbs() {
				v := verb
				vLbl := wsCleanLabel(v)
				role := m.RoleDefault
				switch strings.ToLower(v) {
				case "down", "stop":
					vLbl = "Stop"
					role = m.RoleDanger
				case "up", "start":
					vLbl = "Start"
					role = m.RolePrimary
				case "restart":
					vLbl = "Restart"
					role = m.RolePrimary
				case "once":
					vLbl = "Run Once"
					role = m.RoleDefault
				}
				vBtns = append(vBtns, uiBtnLoading(fmt.Sprintf("ws-svc-%s-%d-%s", sName, sPid, v), vLbl, m.ButtonFlat, role, svcBusy, autoBusy.is(svcScope, v), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					unlock, ok := autoBusy.tryLock(svcScope, v)
					if !ok {
						return
					}
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Control(ctx, &runnerv1.ControlRequest{
							Name: sName, Verb: v, Pid: sPid,
						})
						if err != nil {
							p.app.Notify("error", sName, state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", sName, cmp.Or(state.CleanText(resp.GetDone()), vLbl+" sent."))
						reloadRunner()
					}()
				}))
			}

			info := fmt.Sprintf("Starts: %d", sv.GetStarts())
			if sv.GetDeaths() > 0 {
				info += fmt.Sprintf(" · Deaths: %d", sv.GetDeaths())
			}
			if sv.GetPid() > 0 {
				info += fmt.Sprintf(" · PID %d", sv.GetPid())
			}
			svcDotGlyph := "●"
			if dotFG == th.FGSecondary {
				svcDotGlyph = "◦"
			}
			cardItems := []m.Node{
				m.HStack(
					m.Text(cmp.Or(state.CleanText(sv.GetTitle()), sName), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusDot(th, svcDotGlyph, stLbl, dotFG, dotFG, m.Color{}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(info, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
			if txt := state.CleanText(cmp.Or(sv.GetGone(), sv.GetUnwell(), sv.GetUnready(), sv.GetSaid())); txt != "" {
				col := th.FGSecondary
				if sv.GetGone() != "" || sv.GetUnwell() != "" {
					col = th.Error
				}
				cardItems = append(cardItems, m.Text(txt, m.NewStyle().FGColor(col).WrapMode(m.WrapWord)))
			}
			if len(vBtns) > 0 {
				cardItems = append(cardItems, m.HStack(vBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
			}
			svcNodes = append(svcNodes, wsKeyed(fmt.Sprintf("rsvc-%s-%d", sName, sPid), cardBox(L, th, true, cardItems...)))
		}

		var runNodes []m.Node
		if len(liveRuns) > 0 {
			runNodes = append(runNodes, microLabel(th, fmt.Sprintf("Active runs (%d)", len(liveRuns))))
			for _, item := range liveRuns {
				rn := item
				rid := rn.GetId()
				hdrParts := []m.Node{
					m.Text(cmp.Or(state.CleanText(rn.GetTitle()), rid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				}
				if rn.GetElsewhere() {
					hdrParts = append(hdrParts, statusTag(th, "Elsewhere", th.Warning))
				}
				runScope := "lrun:" + rid
				hdrParts = append(hdrParts,
					statusTag(th, cmp.Or(wsCleanLabel(rn.GetState()), "Running"), th.Primary),
					uiBtnLoading("ws-run-cancel-"+rid, "Cancel", m.ButtonFlat, m.RoleDanger, autoBusy.has(runScope), autoBusy.is(runScope, "cancel"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := autoBusy.tryLock(runScope, "cancel")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Cancel(ctx, &runnerv1.CancelRequest{
								Profile: p.profile, Id: rid,
							})
							if err != nil {
								p.app.Notify("error", "Runner", state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", "Runner", cmp.Or(state.CleanText(resp.GetMessage()), "Run cancellation requested."))
							reloadRunner()
						}()
					}),
				)
				runNodes = append(runNodes, wsKeyed("lrun-"+rid, cardBoxColored(L, th, th.Primary, true,
					m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					m.Text(fmt.Sprintf("%s · started %s · deliver: %s",
						cmp.Or(state.CleanText(rn.GetSourceTitle()), rn.GetSource()),
						cmp.Or(wsFormatTime(rn.GetStarted()), "now"),
						cmp.Or(state.CleanText(rn.GetDeliverShown()), rn.GetDeliver(), "local"),
					), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				)))
			}
		}

		if len(runnerDelivs) > 0 {
			runNodes = append(runNodes, microLabel(th, fmt.Sprintf("Pending deliveries (%d)", len(runnerDelivs))))
			for _, item := range runnerDelivs {
				qd := item
				qid := qd.GetId()
				qScope := "qdel:" + qid
				qBusy := autoBusy.has(qScope)
				var dBtns []m.Node
				if qd.GetResendable() {
					dBtns = append(dBtns, uiBtnLoading("ws-del-res-"+qid, "Resend", m.ButtonFlat, m.RolePrimary, qBusy, autoBusy.is(qScope, "resend"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := autoBusy.tryLock(qScope, "resend")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Resend(ctx, &runnerv1.ResendRequest{
								Profile: p.profile, Id: qid,
							})
							if err != nil {
								p.app.Notify("error", "Delivery", state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", "Delivery", cmp.Or(state.CleanText(resp.GetDone()), "Delivery queued for resend."))
							reloadRunner()
						}()
					}))
				}
				if qd.GetDroppable() {
					if qid != "" && confirmDropDeliv == qid {
						dBtns = append(dBtns,
							uiBtnLoading("ws-del-dropok-"+qid, "Confirm Drop", m.ButtonSolid, m.RoleDanger, qBusy, autoBusy.is(qScope, "drop"), func() {
								cli := p.app.Client()
								if cli == nil {
									return
								}
								unlock, ok := autoBusy.tryLock(qScope, "drop")
								if !ok {
									return
								}
								go func() {
									defer unlock()
									ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
									defer cancel()
									resp, err := runnerv1connect.NewRunnerServiceClient(cli.Conn()).Drop(ctx, &runnerv1.DropRequest{
										Profile: p.profile, Id: qid,
									})
									if err != nil {
										p.app.Notify("error", "Delivery", state.ErrorMessage(err))
										return
									}
									setConfirmDropDeliv("")
									p.app.Notify("success", "Delivery", cmp.Or(state.CleanText(resp.GetDone()), "Pending delivery dropped."))
									reloadRunner()
								}()
							}),
							uiBtn("ws-del-dropno-"+qid, "Cancel", m.ButtonFlat, m.RoleDefault, qBusy, func() { setConfirmDropDeliv("") }),
						)
					} else {
						dBtns = append(dBtns, uiBtn("ws-del-drop-"+qid, "Drop", m.ButtonFlat, m.RoleDanger, qBusy, func() { setConfirmDropDeliv(qid) }))
					}
				}
				runNodes = append(runNodes, wsKeyed("qdel-"+qid, cardBox(L, th, true,
					m.HStack(
						m.Text(cmp.Or(state.CleanText(qd.GetTitle()), qid), m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).Truncate()),
						statusTag(th, cmp.Or(wsCleanLabel(qd.GetState()), "Queued"), wsStateColor(th, qd.GetState())),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					m.Text(fmt.Sprintf("Target: %s · %d tries", cmp.Or(state.CleanText(qd.GetShown()), qd.GetAddress()), qd.GetTries()),
						m.NewStyle().FGColor(th.FGSecondary).Truncate()),
					func() m.Node {
						if errTxt := state.CleanText(qd.GetError()); errTxt != "" {
							return m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))
						}
						return nil
					}(),
					func() m.Node {
						if len(dBtns) > 0 {
							return m.HStack(dBtns...).Gap(L.GapInline)
						}
						return nil
					}(),
				)))
			}
		}

		runNodes = append(runNodes, microLabel(th, wsMicroCountLabel("Recent runs", len(recentRuns))))
		if len(recentRuns) == 0 && len(liveRuns) == 0 {
			runNodes = append(runNodes, m.Text("No runs", m.NewStyle().FGColor(th.FGSecondary)))
		}
		for _, rn := range recentRuns {
			summary := cmp.Or(wsOneLineSummary(rn.GetFailure()), wsOneLineSummary(rn.GetReply()))
			sumCol := th.FGSecondary
			if rn.GetFailure() != "" {
				sumCol = th.Error
			}
			runNodes = append(runNodes, m.VStack(
				m.HStack(
					m.Text(cmp.Or(state.CleanText(rn.GetTitle()), rn.GetId()), m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, cmp.Or(wsCleanLabel(rn.GetState()), "Done"), wsStateColor(th, rn.GetState())),
					m.Text(wsFormatTime(rn.GetEnded()), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				func() m.Node {
					if summary != "" {
						return m.Text(summary, m.NewStyle().FGColor(sumCol).Truncate())
					}
					return nil
				}(),
			).Gap(0).Key("rrun-"+rn.GetId()))
		}

		runSvcEst := 2
		if len(runnerSvcs) == 0 {
			runSvcEst++
		} else {
			runSvcEst += len(runnerSvcs)*5 + max(0, len(runnerSvcs)-1)*L.GapBlock
		}
		runListEst := 3
		if len(liveRuns) > 0 {
			runListEst += 1 + len(liveRuns)*(4+L.GapBlock)
		}
		if len(runnerDelivs) > 0 {
			runListEst += 1 + len(runnerDelivs)*(5+L.GapBlock)
		}
		if len(recentRuns) > 0 {
			runListEst += len(recentRuns) * (2 + L.GapBlock)
		}
		if win.W > 0 && win.W < wsInnerSplitBreakpoint {
			combined := append([]m.Node{sectionHeading(th, fmt.Sprintf("Background Services (%d)", len(runnerSvcs)), "")}, svcNodes...)
			combined = append(combined, m.Divider())
			combined = append(combined, runNodes...)
			runChrome := 8
			if win.W < wsWide2PaneBreakpoint {
				runChrome = 10
			}
			runAllScrolls := wsWillScroll(win.H, runChrome, runSvcEst+runListEst+2)
			detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, "Unattended Runs & Services"), refreshBtn("ws-run-ref", "Refresh", reloadRunner)),
				m.ScrollView(m.ScrollViewProps{
					ID: "ws-run-scroll", Focusable: true,
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, runAllScrolls, combined...)),
			)
		} else {
			runSvcScrolls := wsWillScroll(win.H, 8, runSvcEst)
			runListScrolls := wsWillScroll(win.H, 8, runListEst)
			detailPane = m.HStack(
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
					paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Background Services (%d/%d up)", upSvcs, len(runnerSvcs))), nil),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-run-svcs", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, runSvcScrolls, svcNodes...)),
				),
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
					paneHeader(L, th, wsPaneTitle(th, "Runs & Deliveries"), refreshBtn("ws-run-ref", "Refresh", reloadRunner)),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-run-list", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, runListScrolls, runNodes...)),
				),
			).Style(m.NewStyle().Flex(1).MinW(0).HPct(100).Clip())
		}

	default:
		// Cron Jobs (default automation section).
		previewSchedFor := func(raw string) {
			cli := p.app.Client()
			s := strings.TrimSpace(raw)
			if cli == nil || s == "" {
				return
			}
			seq := cronPreviewSeqRef.Current.Add(1)
			setSchedPreviewErr("")
			go func() {
				ctx, cancel := context.WithTimeout(p.app.Context(), 8*time.Second)
				defer cancel()
				resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).Preview(ctx, &cronv1.PreviewRequest{
					Profile: p.profile, Schedule: s,
				})
				if cronPreviewSeqRef.Current.Load() != seq {
					return
				}
				if err != nil {
					setSchedPreview("")
					setSchedPreviewErr(state.ErrorMessage(err))
					return
				}
				if resp.GetProblem() != "" {
					setSchedPreviewErr(state.CleanText(resp.GetProblem()))
					setSchedPreview("")
					return
				}
				txt := cmp.Or(state.CleanText(resp.GetMeaning()), state.CleanText(resp.GetDisplay()))
				if len(resp.GetNext()) > 0 {
					if nt := wsFormatTime(resp.GetNext()[0]); nt != "" {
						txt += " (next " + nt + ")"
					}
				}
				setSchedPreview(txt)
			}()
		}
		previewSched := func() { previewSchedFor(newJobSched) }

		saveJob := func() {
			cli := p.app.Client()
			if cli == nil || newJobSaving {
				return
			}
			sched := strings.TrimSpace(newJobSched)
			prompt := strings.TrimSpace(newJobPrompt)
			if sched == "" || prompt == "" {
				setSchedPreview("")
				setSchedPreviewErr("Schedule and prompt are both required.")
				return
			}
			unlock, ok := autoBusy.tryLock("cron:save", "save")
			if !ok {
				return
			}
			editID := editingJobID
			name := strings.TrimSpace(newJobName)
			deliver := strings.TrimSpace(newJobDeliver)
			changes := &cronv1.Changes{
				Schedule: &sched,
				Prompt:   &prompt,
			}
			if editID != "" || name != "" {
				changes.Name = &name
			}
			if editID != "" || deliver != "" {
				changes.Deliver = &deliver
			}
			setNewJobSaving(true)
			setSchedPreviewErr("")
			go func() {
				defer unlock()
				defer setNewJobSaving(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).Save(ctx, &cronv1.SaveRequest{
					Profile: p.profile,
					Id:      editID,
					Changes: changes,
				})
				if err != nil {
					setSchedPreview("")
					setSchedPreviewErr(state.ErrorMessage(err))
					return
				}
				var cleanNotices []string
				for _, n := range resp.GetNotices() {
					if cn := state.CleanText(n); cn != "" {
						cleanNotices = append(cleanNotices, cn)
					}
				}
				doneMsg := "Scheduled job created."
				if editID != "" {
					doneMsg = "Scheduled job updated."
				}
				if len(cleanNotices) > 0 {
					p.app.Notify("warning", "Cron", doneMsg+" "+strings.Join(cleanNotices, " "))
				} else {
					p.app.Notify("success", "Cron", doneMsg)
				}
				cronPreviewSeqRef.Current.Add(1)
				setNewJobOpen(false)
				setEditingJobID("")
				setNewJobName("")
				setNewJobSched("")
				setNewJobPrompt("")
				setNewJobDeliver("")
				setSchedPreview("")
				setSchedPreviewErr("")
				reloadCron()
			}()
		}

		var cronItems []m.Node
		if prob := state.CleanText(cronResp.GetSchedulerProblem()); prob != "" {
			cronItems = append(cronItems, m.Text("Scheduler notice: "+prob, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
		}
		if notice := state.CleanText(cronResp.GetNotice()); notice != "" {
			cronItems = append(cronItems, m.Text(notice, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		}

		// Inline New/Edit Job form panel with schedule presets and server-populated delivery target quick-picks.
		if newJobOpen {
			closeNewJob := func() {
				cronPreviewSeqRef.Current.Add(1)
				setSchedPreviewErr("")
				setEditingJobID("")
				setNewJobOpen(false)
			}
			cronPresets := []struct {
				id    string
				label string
				expr  string
			}{
				{id: "1h", label: "Every 1h", expr: "every 1h"},
				{id: "daily", label: "Daily 9am", expr: "every day at 9am"},
				{id: "weekdays", label: "Weekdays 9am", expr: "weekdays at 9am"},
				{id: "weekly", label: "Weekly Mon", expr: "every monday 9am"},
			}
			var presetBtns []m.Node
			curSchedLow := strings.ToLower(strings.TrimSpace(newJobSched))
			for _, pr := range cronPresets {
				preset := pr
				sel := curSchedLow == preset.expr
				presetBtns = append(presetBtns, uiBtn("ws-cron-pre-"+preset.id, preset.label,
					wsSelectBtnVariant(sel), wsSelectBtnRole(sel), false,
					func() {
						setNewJobSched(preset.expr)
						setSchedPreview("")
						setSchedPreviewErr("")
						previewSchedFor(preset.expr)
					}))
			}
			stackCronInputs := autoDetailW > 0 && autoDetailW < wsFormStackBreakpoint
			schedInput := m.Input(m.InputProps{
				ID: "ws-cron-new-sched", Value: &newJobSched, Placeholder: "Schedule (e.g. every 1h, every day at 9am, 0 9 * * 1-5)",
				Rounded: m.RadiusNone,
				OnChange: func(v string) {
					cronPreviewSeqRef.Current.Add(1)
					setNewJobSched(v)
					setSchedPreview("")
					setSchedPreviewErr("")
				},
				OnSubmit:  func(string) { previewSched() },
				OnKeyDown: wsEscapeKey(closeNewJob),
				Style:     formInputStyle(th).Grow(1).MinW(0),
			})
			prevBtn := uiBtn("ws-cron-preview", "Preview", m.ButtonFlat, m.RoleDefault, strings.TrimSpace(newJobSched) == "", previewSched)
			var cronTopRow m.Node
			if stackCronInputs {
				cronTopRow = m.VStack(
					m.Input(m.InputProps{
						ID: "ws-cron-new-name", Value: &newJobName, Placeholder: "Job name (optional)",
						AutoFocus: true, Rounded: m.RadiusNone, OnChange: setNewJobName,
						OnKeyDown: wsEscapeKey(closeNewJob),
						Style:     formInputStyle(th).WPct(100),
					}),
					m.HStack(schedInput, prevBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
			} else {
				cronTopRow = m.HStack(
					m.Input(m.InputProps{
						ID: "ws-cron-new-name", Value: &newJobName, Placeholder: "Job name (optional)",
						AutoFocus: true, Rounded: m.RadiusNone, OnChange: setNewJobName,
						OnKeyDown: wsEscapeKey(closeNewJob),
						Style:     formInputStyle(th).W(wsCronNameInputW).Fixed(),
					}),
					schedInput,
					prevBtn,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
			}

			formTitle := "New Scheduled Job"
			submitLbl := "Create Job"
			if editingJobID != "" {
				formTitle = "Edit Scheduled Job"
				submitLbl = "Save Changes"
			}
			formLines := []m.Node{
				m.Text(formTitle, m.NewStyle().FGColor(th.FGHighlight).Bold()),
				cronTopRow,
				m.HStack(append([]m.Node{
					m.Text("Presets:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				}, presetBtns...)...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)),
				m.Input(m.InputProps{
					ID: "ws-cron-new-prompt", Value: &newJobPrompt, Placeholder: "Prompt to run on each schedule tick…",
					Rounded: m.RadiusNone,
					OnChange: func(v string) {
						setNewJobPrompt(v)
						setSchedPreviewErr("")
					},
					OnSubmit:  func(string) { saveJob() },
					OnKeyDown: wsEscapeKey(closeNewJob),
					Style:     formInputStyle(th).WPct(100),
				}),
				renderDeliverPicker("ws-cron-deliv", newJobDeliver, "ws-cron-new-deliver", setNewJobDeliver, func() { setSchedPreviewErr("") }),
				m.Input(m.InputProps{
					ID:          "ws-cron-new-deliver",
					Value:       &newJobDeliver,
					Placeholder: "e.g. session:<id>, file:<path>, or chat target...",
					Rounded:     m.RadiusNone,
					OnChange: func(v string) {
						setNewJobDeliver(v)
						setSchedPreviewErr("")
					},
					OnSubmit:  func(string) { saveJob() },
					OnKeyDown: wsEscapeKey(closeNewJob),
					Style:     formInputStyle(th).WPct(100),
				}),
			}
			if deliverLoading {
				formLines = append(formLines, m.Text("Loading delivery targets from server…", m.NewStyle().FGColor(th.FGSecondary)))
			} else if deliverNote != "" {
				formLines = append(formLines, m.Text(deliverNote, m.NewStyle().FGColor(th.FGSecondary).Truncate()))
			}
			if schedPreview != "" {
				formLines = append(formLines, m.Text("Schedule: "+schedPreview, m.NewStyle().FGColor(th.Success).Truncate()))
			}
			if schedPreviewErr != "" {
				formLines = append(formLines, m.Text(schedPreviewErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			formLines = append(formLines, m.HStack(
				uiBtnLoading("ws-cron-create", submitLbl, m.ButtonSolid, m.RolePrimary, newJobSaving, newJobSaving, saveJob),
				uiBtn("ws-cron-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, closeNewJob),
			).Gap(L.GapInline))
			cronItems = append(cronItems, cardBoxColored(L, th, th.Primary, false, formLines...))
		}

		if len(jobs) == 0 {
			cronItems = append(cronItems, wsEmptyOrErr(th, cronLoading, "Loading scheduled jobs…", cronErr, cronUnimpl,
				"No jobs"))
		}
		for _, item := range jobs {
			j := item
			jid := j.GetId()
			cronScope := "cron:" + jid
			jobBusy := autoBusy.has(cronScope)
			st := strings.ToLower(j.GetState())
			isPaused := st == "paused"
			isCompleted := st == "completed"
			isRunning := j.GetRunning()

			stLabel := cmp.Or(wsCleanLabel(st), "Idle")
			stCol := wsStateColor(th, st)
			if isRunning {
				stLabel = "Running"
				stCol = th.Primary
			}
			schedTxt := cmp.Or(state.CleanText(j.GetMeaning()), wsHumanizeCron(j.GetSchedule()), "Manual")
			delivTxt := cmp.Or(state.CleanText(j.GetDeliverShown()), state.CleanText(j.GetDeliver()), "Origin")
			meta := schedTxt + " · deliver: " + delivTxt
			if nxt := wsFormatTime(j.GetNextRun()); nxt != "" {
				meta += " · next " + nxt
			}
			if lst := wsFormatTime(j.GetLastRun()); lst != "" {
				meta += " · last " + lst
				if j.GetLastStatus() != "" {
					meta += " (" + j.GetLastStatus() + ")"
				}
			}

			runCronOp := func(op string) {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				unlock, ok := autoBusy.tryLock(cronScope, op)
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					svc := cronv1connect.NewCronServiceClient(cli.Conn())
					var resp *cronv1.JobResponse
					var err error
					switch op {
					case "run":
						resp, err = svc.Run(ctx, &cronv1.RunRequest{Profile: p.profile, Id: jid})
					case "cancel":
						resp, err = svc.Cancel(ctx, &cronv1.JobRequest{Profile: p.profile, Id: jid})
					case "pause":
						resp, err = svc.Pause(ctx, &cronv1.JobRequest{Profile: p.profile, Id: jid})
					case "resume", "rearm":
						resp, err = svc.Resume(ctx, &cronv1.ResumeRequest{Profile: p.profile, Id: jid})
					case "delete":
						resp, err = svc.Remove(ctx, &cronv1.RemoveRequest{Profile: p.profile, Id: jid})
					}
					if err != nil {
						p.app.Notify("error", "Cron", state.ErrorMessage(err))
						return
					}
					setConfirmDelCron("")
					fallback := "Job updated."
					switch op {
					case "run":
						fallback = "Triggered job run."
					case "cancel":
						fallback = "Cancelled job run."
					case "pause":
						fallback = "Paused job."
					case "resume":
						fallback = "Resumed job."
					case "rearm":
						fallback = "Rearmed job."
					case "delete":
						fallback = "Deleted job."
					}
					p.app.Notify("success", "Cron", cmp.Or(state.CleanText(resp.GetMessage()), fallback))
					reloadCron()
				}()
			}

			jobActs := j.GetActions()
			hasJobActs := len(jobActs) > 0
			canCancel := isRunning && (!hasJobActs || slices.Contains(jobActs, "cancel"))
			canRun := !isRunning && (!hasJobActs || slices.Contains(jobActs, "run"))
			canResume := (!hasJobActs && isPaused) || (hasJobActs && slices.Contains(jobActs, "resume"))
			canRearm := (!hasJobActs && isCompleted) || (hasJobActs && slices.Contains(jobActs, "rearm"))
			canPause := (!hasJobActs && !isPaused && !isCompleted) || (hasJobActs && slices.Contains(jobActs, "pause"))
			canRemove := !hasJobActs || slices.Contains(jobActs, "remove")

			var acts []m.Node
			if canCancel {
				acts = append(acts, uiBtnLoading("ws-cron-stop-"+jid, "Cancel Run", m.ButtonText, m.RoleDanger, jobBusy, autoBusy.is(cronScope, "cancel"), func() { runCronOp("cancel") }))
			} else if canRun {
				acts = append(acts, uiBtnLoading("ws-cron-run-"+jid, "Run now", m.ButtonText, m.RolePrimary, jobBusy, autoBusy.is(cronScope, "run"), func() { runCronOp("run") }))
			}
			acts = append(acts, uiBtn("ws-cron-edit-"+jid, "Edit", m.ButtonText, m.RoleDefault, jobBusy, func() {
				setConfirmDelCron("")
				cronPreviewSeqRef.Current.Add(1)
				setEditingJobID(jid)
				setNewJobName(j.GetName())
				setNewJobSched(j.GetSchedule())
				setNewJobPrompt(j.GetPrompt())
				setNewJobDeliver(j.GetDeliver())
				setSchedPreview("")
				setSchedPreviewErr("")
				setNewJobOpen(true)
				if len(deliverOpts) == 0 && !deliverLoading {
					reloadDeliverOpts()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("ws-cron-new-name")
				}
			}))
			switch {
			case canResume:
				acts = append(acts, uiBtnLoading("ws-cron-res-"+jid, "Resume", m.ButtonText, m.RolePrimary, jobBusy, autoBusy.is(cronScope, "resume"), func() { runCronOp("resume") }))
			case canRearm:
				acts = append(acts, uiBtnLoading("ws-cron-rearm-"+jid, "Rearm", m.ButtonText, m.RolePrimary, jobBusy, autoBusy.is(cronScope, "rearm"), func() { runCronOp("rearm") }))
			case canPause:
				acts = append(acts, uiBtnLoading("ws-cron-pause-"+jid, "Pause", m.ButtonText, m.RoleWarning, jobBusy, autoBusy.is(cronScope, "pause"), func() { runCronOp("pause") }))
			}
			if canRemove {
				if confirmDelCron == jid {
					acts = append(acts,
						uiBtnLoading("ws-cron-delok-"+jid, "Confirm Delete", m.ButtonSolid, m.RoleDanger, jobBusy, autoBusy.is(cronScope, "delete"), func() { runCronOp("delete") }),
						uiBtn("ws-cron-delno-"+jid, "Cancel", m.ButtonText, m.RoleDefault, jobBusy, func() { setConfirmDelCron("") }),
					)
				} else {
					acts = append(acts, uiBtn("ws-cron-del-"+jid, "Delete", m.ButtonText, m.RoleDanger, jobBusy, func() { setConfirmDelCron(jid) }))
				}
			}

			cardLines := []m.Node{
				m.HStack(
					m.Text(cmp.Or(state.CleanText(j.GetTitle()), j.GetName(), jid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, stLabel, stCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
			if pr := wsOneLineSummary(j.GetPrompt()); pr != "" {
				cardLines = append(cardLines, m.Text(pr, m.NewStyle().FGColor(th.FG).Truncate()))
			}
			if errTxt := state.CleanText(cmp.Or(j.GetLastError(), j.GetLastDeliveryError())); errTxt != "" {
				cardLines = append(cardLines, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			cardLines = append(cardLines, m.HStack(acts...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
			cronItems = append(cronItems, wsKeyed("cron-"+jid, cardBox(L, th, true, cardLines...)))
		}

		if suggs := cronResp.GetSuggestions(); len(suggs) > 0 {
			makeSuggCard := func(sg *cronv1.Suggestion, gridCell bool) m.Node {
				s := sg
				sid := s.GetId()
				suggScope := "csug:" + sid
				suggBusy := autoBusy.has(suggScope)
				headerRow := m.HStack(
					m.Text(cmp.Or(state.CleanText(s.GetTitle()), sid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					m.Text(wsHumanizeCron(s.GetSchedule()), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
				descNode := m.Text(wsOneLineSummary(s.GetDescription()), m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord).Grow(1))
				actionRow := m.HStack(
					uiBtnLoading("ws-csug-acc-"+sid, "Accept", m.ButtonText, m.RolePrimary, suggBusy, autoBusy.is(suggScope, "accept"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := autoBusy.tryLock(suggScope, "accept")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := cronv1connect.NewCronServiceClient(cli.Conn()).Accept(ctx, &cronv1.SuggestionRequest{
								Profile: p.profile, Id: sid,
							})
							if err != nil {
								p.app.Notify("error", "Suggestion", state.ErrorMessage(err))
								return
							}
							var cleanNotices []string
							for _, n := range resp.GetNotices() {
								if cn := state.CleanText(n); cn != "" {
									cleanNotices = append(cleanNotices, cn)
								}
							}
							if len(cleanNotices) > 0 {
								p.app.Notify("warning", "Suggestion", "Scheduled job created. "+strings.Join(cleanNotices, " "))
							} else {
								p.app.Notify("success", "Suggestion", "Scheduled job created.")
							}
							reloadCron()
						}()
					}),
					uiBtnLoading("ws-csug-dis-"+sid, "Dismiss", m.ButtonText, m.RoleDefault, suggBusy, autoBusy.is(suggScope, "dismiss"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := autoBusy.tryLock(suggScope, "dismiss")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							if _, err := cronv1connect.NewCronServiceClient(cli.Conn()).Dismiss(ctx, &cronv1.SuggestionRequest{
								Profile: p.profile, Id: sid,
							}); err != nil {
								p.app.Notify("error", "Suggestion", state.ErrorMessage(err))
								return
							}
							p.app.Notify("info", "Suggestion", "Suggestion dismissed.")
							reloadCron()
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, 0, 0, 0))

				if gridCell {
					return m.Box(m.Props{
						Key: "csug-" + sid,
						Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).Col().GapAll(0).
							WithBorder(m.BorderRounded).WithBorderColor(th.Border).
							PadXY(L.CardX, 0),
					}, headerRow, descNode, actionRow)
				}
				return wsKeyed("csug-"+sid, cardBox(L, th, true, headerRow, descNode, actionRow))
			}

			var suggBody m.Node
			if (win.W == 0 || win.W >= wsWideGridBreakpoint) && len(suggs) > 1 {
				gridRows := make([]m.Node, 0, (len(suggs)+1)/2)
				for i := 0; i < len(suggs); i += 2 {
					leftCard := makeSuggCard(suggs[i], true)
					var rightCard m.Node
					if i+1 < len(suggs) {
						rightCard = makeSuggCard(suggs[i+1], true)
					} else {
						rightCard = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0))})
					}
					gridRows = append(gridRows, m.HStack(leftCard, rightCard).Gap(L.GapCol).Style(
						m.NewStyle().WPct(100).Align(m.AlignStretch),
					).Key(fmt.Sprintf("csug-row-%d", i/2)))
				}
				suggBody = m.VStack(gridRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
			} else {
				stacked := make([]m.Node, 0, len(suggs))
				for _, sg := range suggs {
					stacked = append(stacked, makeSuggCard(sg, false))
				}
				suggBody = m.VStack(stacked...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
			}
			cronItems = append(cronItems, m.Divider(), m.VStack(
				microLabel(th, fmt.Sprintf("Suggestions (%d)", len(suggs))),
				suggBody,
			).Gap(1).Style(m.NewStyle().WPct(100)))
		}

		newBtnLabel := "+ New Job"
		newBtnVariant := m.ButtonSolid
		newBtnRole := m.RolePrimary
		if newJobOpen {
			newBtnLabel = "Close Form"
			newBtnVariant = m.ButtonFlat
			newBtnRole = m.RoleDefault
		}
		cronHeaderRight := wsHeaderWithRefresh(L, th,
			refreshBtn("ws-cron-ref", "Refresh", reloadCron),
			uiBtn("ws-cron-new-toggle", newBtnLabel, newBtnVariant, newBtnRole, false, func() {
				next := !newJobOpen
				cronPreviewSeqRef.Current.Add(1)
				setSchedPreview("")
				setSchedPreviewErr("")
				if !next {
					setEditingJobID("")
				} else {
					setEditingJobID("")
					setNewJobName("")
					setNewJobSched("")
					setNewJobPrompt("")
					setNewJobDeliver("")
				}
				setNewJobOpen(next)
				if next && len(deliverOpts) == 0 && !deliverLoading {
					reloadDeliverOpts()
				}
			}),
		)

		cronEst := 2 // top and bottom padding
		if newJobOpen {
			cronEst += 16
		}
		if len(jobs) == 0 {
			cronEst += 1
		} else {
			cronEst += len(jobs)*5 + max(0, len(jobs)-1)*L.GapBlock
		}
		if suggs := cronResp.GetSuggestions(); len(suggs) > 0 {
			cardH := 7
			suggRows := len(suggs)
			if (win.W == 0 || win.W >= wsWideGridBreakpoint) && len(suggs) > 1 {
				suggRows = (len(suggs) + 1) / 2
			}
			cronEst += 1 + L.GapBlock*2 + 1 + 1 + suggRows*cardH + max(0, suggRows-1)*L.GapBlock
		}
		cronChrome := 8
		if win.W > 0 && win.W < wsWide2PaneBreakpoint {
			cronChrome = 10
		}
		cronScrolls := (win.H == 0 && cronEst > 20) || (win.H > 0 && cronEst > max(1, win.H-cronChrome))

		detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Cron Jobs (%d)", len(jobs))), cronHeaderRight),
			m.ScrollView(m.ScrollViewProps{
				ID:        "ws-cron-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, wsPaneWrapScroll(L, cronScrolls, cronItems...)),
		)
	}

	// Narrow fallback: section tabs on top instead of left master rail.
	if win.W > 0 && win.W < wsWide2PaneBreakpoint {
		var tabs []subTab
		for _, it := range navItems {
			tabs = append(tabs, subTab{ID: it.ID, Label: cmp.Or(it.ShortLabel, it.Label), Badge: "(" + it.Count + ")"})
		}
		narrowChildren := []m.Node{
			wsSectionBar(L, th, "ws-auto-sec", section, tabs, switchSection),
			detailPane,
		}
		if kbTaskModal != nil {
			narrowChildren = append(narrowChildren, kbTaskModal)
		}
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()}, narrowChildren...)
	}

	schedStatus := cmp.Or(state.CleanText(cronResp.GetScheduler()), "Idle")
	schedCol := wsStateColor(th, schedStatus)
	if cronResp != nil && cronResp.GetSchedulerProblem() != "" {
		schedStatus = "Attention"
		schedCol = th.Warning
	}

	leftRail := m.Box(m.Props{Style: L.listColStyle(th)},
		paneHeader(L, th, wsPaneTitle(th, "Automation"), refreshBtn("ws-auto-refresh", "Refresh All", reloadAll)),
		wsRenderMasterNav(L, th, "ws-auto-nav", navItems, section, switchSection),
		m.Divider(),
		m.VStack(
			microLabel(th, "Summary"),
			m.VStack(
				wsSummaryRow(L, th, "Scheduler", schedStatus, schedCol),
				wsSummaryRow(L, th, "Services up", fmt.Sprintf("%d/%d", upSvcs, len(runnerSvcs)), func() m.Color {
					switch {
					case len(runnerSvcs) == 0:
						return th.FGSecondary
					case upSvcs == len(runnerSvcs):
						return th.Success
					case upSvcs > 0:
						return th.Warning
					default:
						return th.Error
					}
				}()),
				wsSummaryRow(L, th, "Active runs", strconv.Itoa(len(liveRuns)), func() m.Color {
					if len(liveRuns) > 0 {
						return th.Primary
					}
					return th.FGSecondary
				}()),
				wsSummaryRow(L, th, "Pending deliveries", strconv.Itoa(len(runnerDelivs)), func() m.Color {
					if len(runnerDelivs) > 0 {
						return th.Warning
					}
					return th.FGSecondary
				}()),
			).Gap(0).Style(m.NewStyle().WPct(100)),
		).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(1, L.PaneX, 1, L.PaneX)),
	)

	wideChildren := []m.Node{leftRail, detailPane}
	if kbTaskModal != nil {
		wideChildren = append(wideChildren, kbTaskModal)
	}
	return m.HStack(wideChildren...).Style(m.NewStyle().WPct(100).HPct(100).Clip())
})

func wsSelectBtnVariant(selected bool) m.ButtonVariant {
	if selected {
		return m.ButtonSolid
	}
	return m.ButtonFlat
}

func wsSelectBtnRole(selected bool) m.ColorRole {
	if selected {
		return m.RolePrimary
	}
	return m.RoleDefault
}

type wsRowLinkProps struct {
	id       string
	label    string
	fg       m.Color
	disabled bool
	onClick  func()
}

// wsRowLinkComp renders a mouse-clickable non-focusable text action for use inside VirtualList rows
// so pressing Tab exits the list cleanly while keyboard shortcuts and mouse clicks both operate on rows.
var wsRowLinkComp = m.Component(func(c *m.Ctx, p wsRowLinkProps) m.Node {
	th := m.UseTheme(c)
	hovered, setHovered := m.UseState(c, false)
	fg := p.fg
	if p.disabled {
		fg = th.FGDisabled
	} else {
		if !fg.IsSet() {
			fg = th.FGSecondary
		}
		if hovered {
			fg = th.FGHighlightStrong
		}
	}
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(0, 0).FGColor(fg)
	if !p.disabled {
		st.MouseShape = m.MouseShapePointer
	}
	lblSt := m.NewStyle().FGColor(fg).NoWrapText()
	if hovered && !p.disabled {
		lblSt = lblSt.Underline()
	}
	return m.Box(m.Props{
		ID:        p.id,
		Focusable: false,
		Style:     st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			if !p.disabled && p.onClick != nil {
				p.onClick()
			}
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
	}, m.Text(p.label, lblSt))
})

func wsRowLink(id, label string, fg m.Color, disabled bool, onClick func()) m.Node {
	return wsRowLinkComp(wsRowLinkProps{
		id:       id,
		label:    label,
		fg:       fg,
		disabled: disabled,
		onClick:  onClick,
	}).Key(id)
}

// =============================================================================
// Sub-tab 2: Channels (Chat Apps & Gateways, Pairing & Access, Rooms & Bots)
// =============================================================================

var wsChannelsComp = m.Component(func(c *m.Ctx, p wsSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	narrowSec, setNarrowSec := m.UseState(c, "apps")
	chBusy := useWsBusy(c)

	// Chat apps & gateway state.
	gwResp, setGwResp := m.UseState(c, (*gatewayv1.ListResponse)(nil))
	appsResp, setAppsResp := m.UseState(c, (*setupv1.ChatAppsResponse)(nil))
	gwLoading, setGwLoading := m.UseState(c, false)
	gwErr, setGwErr := m.UseState(c, "")
	gwUnimpl, setGwUnimpl := m.UseState(c, false)
	appFilter, setAppFilter := m.UseState(c, "")
	inactiveAppIdx, setInactiveAppIdx := m.UseState(c, 0)
	selApp, setSelApp := m.UseState(c, "")
	selAppRef := m.UseRef(c, "")
	selAppRef.Current = selApp
	lastProfileRef := m.UseRef(c, p.profile)
	appChats, setAppChats := m.UseState(c, []*gatewayv1.Chat(nil))
	chatsLoading, setChatsLoading := m.UseState(c, false)
	chatsSeqRef := m.UseRef(c, &atomic.Uint64{})
	confirmFixApp, setConfirmFixApp := m.UseState(c, "")
	fixingApp, setFixingApp := m.UseState(c, "")
	fixAppBusyRef := m.UseRef(c, &atomic.Bool{})
	fixProgress, setFixProgress := m.UseState(c, "")

	// Focus chat apps filter on '/' when the Chat Apps column is visible, and dismiss Fix confirm on Escape.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() {
			return
		}
		if ev.Key == m.KeyEscape && ev.Mod == m.ModNone && confirmFixApp != "" {
			ev.StopPropagation()
			ev.PreventDefault()
			setConfirmFixApp("")
			return
		}
		if ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			if (win.W == 0 || win.W >= wsWide3PaneBreakpoint || narrowSec == "apps") && appHandle.SetFocus != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				appHandle.SetFocus("ws-gw-filter")
			}
		}
	})

	// Access & pairing state.
	accResp, setAccResp := m.UseState(c, (*accessv1.ListResponse)(nil))
	accLoading, setAccLoading := m.UseState(c, false)
	accErr, setAccErr := m.UseState(c, "")
	accUnimpl, setAccUnimpl := m.UseState(c, false)
	pairCode, setPairCode := m.UseState(c, "")

	// Rooms & bots state.
	roomsResp, setRoomsResp := m.UseState(c, (*roomsv1.ListResponse)(nil))
	botsResp, setBotsResp := m.UseState(c, (*botsv1.RosterResponse)(nil))
	rbLoading, setRbLoading := m.UseState(c, false)
	roomsErr, setRoomsErr := m.UseState(c, "")
	roomsUnimpl, setRoomsUnimpl := m.UseState(c, false)
	botsErr, setBotsErr := m.UseState(c, "")
	botsUnimpl, setBotsUnimpl := m.UseState(c, false)

	loadChats := func(appName string) {
		cli := p.app.Client()
		if cli == nil || appName == "" {
			return
		}
		seq := chatsSeqRef.Current.Add(1)
		setChatsLoading(true)
		go func() {
			defer func() {
				if chatsSeqRef.Current.Load() == seq {
					setChatsLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Chats(ctx, &gatewayv1.ChatsRequest{
				Profile: p.profile, App: appName,
			})
			if err == nil && resp != nil && chatsSeqRef.Current.Load() == seq {
				setAppChats(resp.GetChats())
			}
		}()
	}

	reloadGateways := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setGwLoading(true)
		setGwErr("")
		setGwUnimpl(false)
		go func() {
			defer setGwLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			gwOK := false
			var listedApps []*gatewayv1.App
			if r, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).List(ctx, &gatewayv1.ListRequest{Profile: p.profile}); err != nil {
				msg, unimpl := wsErrMessage(err)
				setGwErr(msg)
				setGwUnimpl(unimpl)
			} else {
				gwOK = true
				listedApps = r.GetApps()
				setGwResp(r)
			}
			if cr, cerr := setupv1connect.NewChatAppsServiceClient(cli.Conn()).List(ctx, &setupv1.ChatAppsRequest{Profile: p.profile}); cerr == nil {
				setAppsResp(cr)
			}
			curApp := selAppRef.Current
			if curApp != "" {
				if gwOK {
					found := false
					for _, ap := range listedApps {
						if ap.GetName() == curApp {
							found = true
							break
						}
					}
					if !found {
						chatsSeqRef.Current.Add(1)
						selAppRef.Current = ""
						setSelApp("")
						setAppChats(nil)
						setChatsLoading(false)
						return
					}
				}
				loadChats(curApp)
			}
		}()
	}

	reloadAccess := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setAccLoading(true)
		setAccErr("")
		setAccUnimpl(false)
		go func() {
			defer setAccLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := accessv1connect.NewAccessServiceClient(cli.Conn()).List(ctx, &accessv1.ListRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setAccErr(msg)
				setAccUnimpl(unimpl)
				return
			}
			setAccResp(resp)
		}()
	}

	reloadRoomsBots := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setRbLoading(true)
		setRoomsErr("")
		setRoomsUnimpl(false)
		setBotsErr("")
		setBotsUnimpl(false)
		go func() {
			defer setRbLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if rr, err := roomsv1connect.NewRoomsServiceClient(cli.Conn()).List(ctx, &roomsv1.ListRequest{Profile: p.profile, Limit: 40}); err != nil {
				msg, unimpl := wsErrMessage(err)
				setRoomsErr(msg)
				setRoomsUnimpl(unimpl)
			} else {
				setRoomsResp(rr)
			}
			if br, err := botsv1connect.NewBotsServiceClient(cli.Conn()).Roster(ctx, &botsv1.RosterRequest{Profile: p.profile}); err != nil {
				msg, unimpl := wsErrMessage(err)
				setBotsErr(msg)
				setBotsUnimpl(unimpl)
			} else {
				setBotsResp(br)
			}
		}()
	}

	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile {
			lastProfileRef.Current = p.profile
			chatsSeqRef.Current.Add(1)
			selAppRef.Current = ""
			setSelApp("")
			setAppChats(nil)
			setChatsLoading(false)
			setConfirmFixApp("")
		}
		reloadGateways()
		reloadAccess()
		reloadRoomsBots()
		return nil
	}, p.linkRev, p.profile)

	m.UseEffect(c, func() m.Cleanup {
		if p.onChannelsSection != nil {
			p.onChannelsSection(narrowSec)
		}
		return nil
	}, narrowSec)

	// ---- Pane 1: Chat Apps & Gateways ----
	runFixApp := func(appName, appTitle string, consented bool) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		if !fixAppBusyRef.Current.CompareAndSwap(false, true) {
			return
		}
		setConfirmFixApp("")
		setFixingApp(appName)
		setFixProgress("Applying fix…")
		go func() {
			defer func() {
				fixAppBusyRef.Current.Store(false)
				setFixingApp("")
				setFixProgress("")
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
			defer cancel()
			stream, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Fix(ctx, &gatewayv1.FixRequest{
				Profile:   p.profile,
				App:       appName,
				Consented: consented,
			})
			if err != nil {
				p.app.Notify("error", appTitle, state.ErrorMessage(err))
				return
			}
			defer stream.Close()
			lastSaid := ""
			for {
				msg, rerr := stream.Receive()
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						break
					}
					p.app.Notify("error", appTitle, state.ErrorMessage(rerr))
					reloadGateways()
					return
				}
				if prog := state.CleanText(msg.GetProgress()); prog != "" {
					setFixProgress(prog)
				}
				if said := state.CleanText(msg.GetSaid()); said != "" {
					lastSaid = said
				}
			}
			p.app.Notify("success", appTitle, cmp.Or(lastSaid, "Fix applied."))
			reloadGateways()
		}()
	}

	gwApps := gwResp.GetApps()
	aq := strings.ToLower(strings.TrimSpace(appFilter))
	anyAppHasCfg := false
	if p.openSettings != nil {
		for _, ap := range gwApps {
			if ap.GetSection() != "" {
				anyAppHasCfg = true
				break
			}
		}
	}
	appsPaneW := win.W
	if win.W >= wsWide3PaneBreakpoint {
		appsPaneW = win.W * 4 / 10
	}
	compactAppHint := appsPaneW > 0 && appsPaneW < 54
	matchedApps := 0
	activeCardRows := 0
	var activeCards []m.Node
	var inactiveApps []*gatewayv1.App

	turnChatApp := func(ap *gatewayv1.App, on bool) {
		cli := p.app.Client()
		if cli == nil || ap == nil {
			return
		}
		name := ap.GetName()
		title := cmp.Or(state.CleanText(ap.GetTitle()), name)
		sec := ap.GetSection()
		unlock, ok := chBusy.tryLock("gw:"+name, "turn")
		if !ok {
			return
		}
		go func() {
			defer unlock()
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Turn(ctx, &gatewayv1.TurnRequest{
				Profile: p.profile, App: name, On: on,
			}); err != nil {
				if on && sec != "" && p.openSettings != nil && wsIsFailedPrecondition(err) {
					p.app.Notify("warning", title, state.ErrorMessage(err))
					p.openSettings(sec, "")
					return
				}
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			reloadGateways()
		}()
	}

	if len(gwApps) == 0 && len(appsResp.GetCatalog()) == 0 {
		activeCards = append(activeCards, wsEmptyOrErr(th, gwLoading, "Loading chat apps…", gwErr, gwUnimpl, "No chat apps"))
		activeCardRows++
	}
	for _, item := range gwApps {
		ap := item
		name := ap.GetName()
		title := cmp.Or(state.CleanText(ap.GetTitle()), name)
		stLbl, stCol := wsGatewayState(th, ap.GetState())
		if aq != "" {
			hay := strings.ToLower(title + " " + name + " " + ap.GetAccount() + " " + ap.GetNote() + " " + ap.GetAbout() + " " + stLbl)
			if !strings.Contains(hay, aq) {
				continue
			}
		}
		matchedApps++
		isOff := ap.GetState() == gatewayv1.State_STATE_OFF
		isPaused := ap.GetPaused()
		isSel := selApp == name

		gwActs := ap.GetActions()
		hasActs := len(gwActs) > 0
		canTurnOn := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_ON) || (!hasActs && isOff)
		canTurnOff := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_OFF) || (!hasActs && !isOff)
		canReconnect := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_RECONNECT) ||
			(!hasActs && !isOff && ap.GetState() != gatewayv1.State_STATE_INCOMPLETE && ap.GetState() != gatewayv1.State_STATE_ELSEWHERE)
		canFix := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_FIX)

		sub := state.CleanText(cmp.Or(ap.GetAccount(), ap.GetNote()))
		if sub == "" {
			if standing := state.CleanText(ap.GetStanding()); standing != "" && !strings.EqualFold(standing, stLbl) {
				sub = standing
			}
		}
		if strings.EqualFold(sub, stLbl) {
			sub = ""
		}
		prob := state.CleanText(ap.GetProblem())

		// Collect simple inactive apps for the keyboard-operable VirtualList below.
		if isOff && !isPaused && !isSel && !canFix && confirmFixApp != name && fixingApp != name && sub == "" && prob == "" {
			inactiveApps = append(inactiveApps, ap)
			continue
		}

		if len(activeCards) > 0 {
			activeCards = append(activeCards, m.Divider().Key("gw-div-"+name))
			activeCardRows++
		}

		turnOn := canTurnOn && (!canTurnOff || isOff)
		turnLbl := "Turn Off"
		turnRole := m.RoleDefault
		if turnOn {
			turnLbl = "Enable"
			if !isOff || sub != "" {
				turnRole = m.RolePrimary
			}
		}
		sec := ap.GetSection()
		gwScope := "gw:" + name
		gwOpBusy := chBusy.has(gwScope)

		var acts []m.Node
		if canReconnect {
			acts = append(acts, uiBtnLoading("ws-gw-rec-"+name, "Reconnect", m.ButtonText, m.RolePrimary, gwOpBusy, chBusy.is(gwScope, "reconnect"), func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				unlock, ok := chBusy.tryLock(gwScope, "reconnect")
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Reconnect(ctx, &gatewayv1.ReconnectRequest{
						Profile: p.profile, App: name,
					}); err != nil {
						p.app.Notify("error", title, state.ErrorMessage(err))
						return
					}
					p.app.Notify("success", title, "Reconnect requested.")
					reloadGateways()
				}()
			}))
		}
		if canFix || fixingApp == name {
			if fixingApp == name {
				acts = append(acts, uiBtnLoading("ws-gw-fix-"+name, "Fixing…", m.ButtonText, m.RolePrimary, true, true, nil))
			} else if confirmFixApp == name {
				acts = append(acts,
					uiBtn("ws-gw-fixok-"+name, "Confirm Fix", m.ButtonSolid, m.RolePrimary, fixingApp != "", func() {
						runFixApp(name, title, true)
					}),
					uiBtn("ws-gw-fixno-"+name, "Cancel", m.ButtonText, m.RoleDefault, false, func() {
						setConfirmFixApp("")
					}),
				)
			} else {
				acts = append(acts, uiBtn("ws-gw-fix-"+name, "Fix", m.ButtonText, m.RolePrimary, fixingApp != "", func() {
					setConfirmFixApp(name)
				}))
			}
		}
		if ap.GetState() == gatewayv1.State_STATE_FAILED || isPaused {
			pLbl := "Pause"
			if isPaused {
				pLbl = "Resume"
			}
			acts = append(acts, uiBtnLoading("ws-gw-pause-"+name, pLbl, m.ButtonText, m.RoleWarning, gwOpBusy, chBusy.is(gwScope, "pause"), func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				unlock, ok := chBusy.tryLock(gwScope, "pause")
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Pause(ctx, &gatewayv1.PauseRequest{
						Profile: p.profile, App: name, Paused: !isPaused,
					}); err != nil {
						p.app.Notify("error", title, state.ErrorMessage(err))
						return
					}
					reloadGateways()
				}()
			}))
		}
		if canTurnOn || canTurnOff {
			acts = append(acts, uiBtnLoading("ws-gw-turn-"+name, turnLbl, m.ButtonText, turnRole, gwOpBusy, chBusy.is(gwScope, "turn"), func() {
				turnChatApp(ap, turnOn)
			}))
		}
		acts = append(acts, uiBtn("ws-gw-chats-"+name, func() string {
			if isSel {
				return "Hide Chats"
			}
			return "Chats"
		}(), m.ButtonText, m.RoleDefault, false, func() {
			if selApp == name {
				chatsSeqRef.Current.Add(1)
				selAppRef.Current = ""
				setSelApp("")
				setAppChats(nil)
				setChatsLoading(false)
				return
			}
			selAppRef.Current = name
			setSelApp(name)
			setAppChats(nil)
			loadChats(name)
		}))
		if sec != "" && p.openSettings != nil {
			acts = append(acts, uiBtn("ws-gw-set-"+name, "Configure", m.ButtonText, m.RoleDefault, false, func() {
				p.openSettings(sec, "")
			}))
		}

		gwDotGlyph := "●"
		if isOff {
			gwDotGlyph = "◦"
		}
		titleFG := th.FGHighlight
		if isSel {
			titleFG = th.Primary
		}
		rowLines := []m.Node{
			m.HStack(
				m.Text(title, m.NewStyle().FGColor(titleFG).Bold().Grow(1).MinW(0).Truncate()),
				statusDot(th, gwDotGlyph, stLbl, stCol, stCol, m.Color{}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		}
		if sub != "" {
			rowLines = append(rowLines, m.Text(sub, m.NewStyle().FGColor(th.FGSecondary).Truncate()))
		}
		if prob != "" {
			rowLines = append(rowLines, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		}
		if fixingApp == name && fixProgress != "" {
			rowLines = append(rowLines, m.Text(fixProgress, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)))
		} else if confirmFixApp == name {
			askText := cmp.Or(state.CleanText(ap.GetFixAsk()), state.CleanText(ap.GetRemedy().GetAsk()), "Apply fix and reconnect "+title+"?")
			rowLines = append(rowLines, m.Text(askText, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
		}
		rowLines = append(rowLines, m.HStack(acts...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)))

		if isSel {
			if chatsLoading && len(appChats) == 0 {
				rowLines = append(rowLines, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2)},
					m.Spinner(m.SpinnerProps{Label: "Loading chats…"})))
			} else if len(appChats) == 0 {
				rowLines = append(rowLines, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, 2)},
					m.Text("No known chats", m.NewStyle().FGColor(th.FGSecondary))))
			}
			for _, chItem := range appChats {
				ch := chItem
				addr := ch.GetAddress()
				muted := ch.GetMuted()
				chTitle := cmp.Or(state.CleanText(ch.GetTitle()), addr)
				if ch.GetHome() {
					chTitle += " (Home)"
				}
				mLbl := "Mute"
				if muted {
					mLbl = "Unmute"
				}
				chatScope := "gch:" + name + ":" + addr
				rowLines = append(rowLines, m.HStack(
					m.Text(chTitle, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					func() m.Node {
						if muted {
							return statusTag(th, "Muted", th.Warning)
						}
						return nil
					}(),
					uiBtnLoading("ws-chat-mute-"+name+"-"+addr, mLbl, m.ButtonText, m.RolePrimary, chBusy.has(chatScope), chBusy.is(chatScope, "mute"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := chBusy.tryLock(chatScope, "mute")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							if _, err := gatewayv1connect.NewGatewayServiceClient(cli.Conn()).Mute(ctx, &gatewayv1.MuteRequest{
								Profile: p.profile, App: name, Chat: addr, Off: muted,
							}); err != nil {
								p.app.Notify("error", name, state.ErrorMessage(err))
								return
							}
							loadChats(name)
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).PadTRBL(0, 0, 0, 2)).Key("gch-"+addr))
			}
		}

		activeCards = append(activeCards, m.VStack(rowLines...).Gap(0).Style(m.NewStyle().WPct(100)).Key("gw-"+name))
		activeCardRows += len(rowLines)
	}

	var availCatalog []*setupv1.CatalogApp
	for _, ca := range appsResp.GetCatalog() {
		if aq != "" {
			hay := strings.ToLower(ca.GetTitle() + " " + ca.GetName() + " " + ca.GetSummary())
			if !strings.Contains(hay, aq) {
				continue
			}
		}
		availCatalog = append(availCatalog, ca)
	}
	if aq != "" && matchedApps == 0 && len(availCatalog) == 0 && (len(gwApps) > 0 || len(appsResp.GetCatalog()) > 0) {
		activeCards = append(activeCards, m.Text("No matching apps", m.NewStyle().FGColor(th.FGSecondary)))
		activeCardRows++
	}
	if len(availCatalog) > 0 {
		hasAbove := len(activeCards) > 0
		var catRows []m.Node
		if hasAbove {
			catRows = append(catRows, m.Divider())
		}
		catRows = append(catRows, microLabel(th, fmt.Sprintf("Available (%d)", len(availCatalog))))
		for i, item := range availCatalog {
			ca := item
			cName := ca.GetName()
			if i > 0 {
				catRows = append(catRows, m.Divider().Key("catdiv-"+cName))
			}
			blocked := state.CleanText(ca.GetBlocked())
			actLbl := "Install"
			doneMsg := "Installed."
			if ca.GetInstalled() {
				actLbl = "Enable"
				doneMsg = "Enabled."
			}
			catScope := "catapp:" + cName
			catRows = append(catRows, m.VStack(
				m.HStack(
					m.Text(cmp.Or(state.CleanText(ca.GetTitle()), cName), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					uiBtnLoading("ws-catapp-inst-"+cName, actLbl, m.ButtonText, m.RolePrimary, blocked != "" || chBusy.has(catScope), chBusy.is(catScope, "install"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := chBusy.tryLock(catScope, "install")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
							defer cancel()
							resp, err := setupv1connect.NewChatAppsServiceClient(cli.Conn()).Install(ctx, &setupv1.InstallAppRequest{
								Profile: p.profile, Name: cName,
							})
							if err != nil {
								p.app.Notify("error", cName, state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", cName, cmp.Or(state.CleanText(resp.GetSaid()), doneMsg))
							reloadGateways()
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(cmp.Or(blocked, wsOneLineSummary(ca.GetSummary())), m.NewStyle().FGColor(func() m.Color {
					if blocked != "" {
						return th.Warning
					}
					return th.FGSecondary
				}()).Truncate()),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("catapp-"+cName))
		}
		catTopPad := 0
		if hasAbove {
			catTopPad = 1
		}
		activeCards = append(activeCards, m.VStack(catRows...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(catTopPad, 0, 0, 0)))
		activeCardRows += catTopPad + 1 + len(availCatalog)*3
		if hasAbove {
			activeCardRows++
		}
	}

	curInactiveIdx := inactiveAppIdx
	if len(inactiveApps) == 0 {
		curInactiveIdx = 0
	} else if curInactiveIdx >= len(inactiveApps) {
		curInactiveIdx = len(inactiveApps) - 1
	} else if curInactiveIdx < 0 {
		curInactiveIdx = 0
	}

	gwTitle := "Chat Apps & Gateways"
	if gwResp != nil && len(gwApps) > 0 {
		if aq != "" {
			gwTitle = fmt.Sprintf("Chat Apps (%d of %d)", matchedApps, len(gwApps))
		} else if gwResp.GetEnabled() > 0 {
			gwTitle = fmt.Sprintf("Chat Apps (%d/%d connected)", gwResp.GetConnected(), gwResp.GetEnabled())
		} else {
			gwTitle = fmt.Sprintf("Chat Apps (%d/%d on)", gwResp.GetEnabled(), len(gwApps))
		}
	}
	appFilterParts := []m.Node{
		m.Input(m.InputProps{
			ID:          "ws-gw-filter",
			Value:       &appFilter,
			Placeholder: "Filter chat apps…",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				setAppFilter(v)
				setInactiveAppIdx(0)
			},
			OnSubmit: func(string) {
				if len(inactiveApps) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("ws-gw-list")
				}
			},
			OnKeyDown: wsEscapeKey(func() {
				if appFilter != "" {
					setAppFilter("")
					setInactiveAppIdx(0)
					return
				}
				if appHandle.SetFocus != nil {
					if len(inactiveApps) > 0 {
						appHandle.SetFocus("ws-gw-list")
					} else {
						appHandle.SetFocus("ws-gw-scroll")
					}
				} else if appHandle.Blur != nil {
					appHandle.Blur()
				}
			}),
			Style: formInputStyle(th).Grow(1).MinW(0),
		}),
	}
	if appFilter != "" {
		appFilterParts = append(appFilterParts, flushTextBtn("ws-gw-filter-clr", "Clear", th.FGSecondary, func() {
			setAppFilter("")
			setInactiveAppIdx(0)
		}))
	}

	// Always reserve 1 bottom breathing row above the bottom footer hairline at every viewport height.
	const appsBottomPad = 1
	appsChrome := 11 + L.PaneY
	if win.W > 0 && win.W < wsWide3PaneBreakpoint {
		appsChrome += 2
	}
	var appsPaneChildren []m.Node
	appsPaneChildren = append(appsPaneChildren,
		paneHeader(L, th, wsPaneTitle(th, gwTitle), refreshBtn("ws-gw-ref", "Refresh", reloadGateways)),
		m.HStack(appFilterParts...).Gap(L.GapInline).Style(
			m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(L.PaneY, L.PaneX, 1, L.PaneX),
		),
	)

	if len(inactiveApps) == 0 {
		appsScrolls := wsWillScroll(win.H, appsChrome+appsBottomPad, activeCardRows+1)
		appsPaneChildren = append(appsPaneChildren,
			m.ScrollView(m.ScrollViewProps{
				ID: "ws-gw-scroll", Focusable: true, AutoFocus: true,
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(0, 0, appsBottomPad, 0),
			}, wsCompactCardWrap(L, appsScrolls, false, activeCards...)),
		)
	} else {
		activeUsedH := 0
		if len(activeCards) > 0 {
			maxActiveH := max(5, (win.H-appsChrome)/2)
			if win.H <= 0 {
				maxActiveH = 8
			}
			activeBoxH := min(maxActiveH, activeCardRows+1)
			activeScrolls := activeCardRows+1 > activeBoxH
			activeUsedH = activeBoxH + 1
			appsPaneChildren = append(appsPaneChildren,
				m.ScrollView(m.ScrollViewProps{
					ID: "ws-gw-scroll", Focusable: true,
					Style: m.NewStyle().WPct(100).H(activeBoxH).Fixed(),
				}, wsCompactCardWrap(L, activeScrolls, false, activeCards...)),
				m.Divider(),
			)
		}

		gwListChrome := appsChrome + activeUsedH + 2 + appsBottomPad
		gwListScrolls := (win.H == 0 && len(inactiveApps) > 12) || (win.H > 0 && len(inactiveApps) > max(1, win.H-gwListChrome))
		gwListRightPad := max(0, L.PaneX-1)
		gwHdrRightPad := L.PaneX
		if gwListScrolls {
			gwListRightPad = L.ScrollGap
			gwHdrRightPad = L.ScrollGap + 2
		}
		keyHint := "Enter/e Enable · c Configure"
		if compactAppHint {
			keyHint = "e Enable · c Config"
		}
		appsPaneChildren = append(appsPaneChildren,
			m.HStack(
				m.Text("App", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
				m.Text(keyHint, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, gwHdrRightPad, 0, L.PaneX)),
			m.Divider(),
		)

		triggerInactiveTurn := func(ap *gatewayv1.App) {
			if ap == nil {
				return
			}
			gwActs := ap.GetActions()
			hasActs := len(gwActs) > 0
			isOff := ap.GetState() == gatewayv1.State_STATE_OFF
			canTurnOn := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_ON) || (!hasActs && isOff)
			canTurnOff := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_OFF) || (!hasActs && !isOff)
			if !canTurnOn && !canTurnOff {
				return
			}
			turnOn := canTurnOn && (!canTurnOff || isOff)
			turnChatApp(ap, turnOn)
		}
		triggerInactiveCfg := func(ap *gatewayv1.App) {
			if ap == nil || p.openSettings == nil {
				return
			}
			if sec := ap.GetSection(); sec != "" {
				p.openSettings(sec, "")
			}
		}

		listNode := m.VirtualList(m.VirtualListProps[*gatewayv1.App]{
			ID:         "ws-gw-list",
			Items:      inactiveApps,
			Selected:   &curInactiveIdx,
			AutoFocus:  len(activeCards) == 0,
			ItemHeight: 1,
			ItemKey:    func(ap *gatewayv1.App) string { return ap.GetName() },
			Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnSelect:   func(i int, _ *gatewayv1.App) { setInactiveAppIdx(i) },
			OnActivate: func(i int, ap *gatewayv1.App) {
				setInactiveAppIdx(i)
				triggerInactiveTurn(ap)
			},
			RenderItem: func(ap *gatewayv1.App, idx int, selected, focused bool) m.Node {
				name := ap.GetName()
				title := cmp.Or(state.CleanText(ap.GetTitle()), name)
				stLbl, stCol := wsGatewayState(th, ap.GetState())
				gwActs := ap.GetActions()
				hasActs := len(gwActs) > 0
				isOff := ap.GetState() == gatewayv1.State_STATE_OFF
				canTurnOn := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_ON) || (!hasActs && isOff)
				canTurnOff := slices.Contains(gwActs, gatewayv1.AppAction_APP_ACTION_TURN_OFF) || (!hasActs && !isOff)
				turnOn := canTurnOn && (!canTurnOff || isOff)
				turnLbl := "Turn Off"
				if turnOn {
					turnLbl = "Enable"
				}
				gwBusy := chBusy.has("gw:" + name)
				if gwBusy {
					turnLbl = "…"
				}
				sec := ap.GetSection()
				titleSt := m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()
				dotCol := stCol
				turnFG := th.FGSecondary
				cfgFG := th.Primary
				if selected && focused {
					titleSt = titleSt.FGColor(th.FGHighlightStrong)
					dotCol = th.FGHighlight
					turnFG = th.FGHighlightStrong
					cfgFG = th.FGHighlightStrong
				} else if selected {
					titleSt = titleSt.FGColor(th.FGHighlight)
				}
				var actParts []m.Node
				if canTurnOn || canTurnOff {
					actParts = append(actParts, m.Box(m.Props{
						Style: m.NewStyle().W(wsChatTurnColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd),
					}, wsRowLink("ws-gw-turn-"+name, turnLbl, turnFG, gwBusy, func() {
						setInactiveAppIdx(idx)
						turnChatApp(ap, turnOn)
					})))
				}
				if anyAppHasCfg {
					cfgSlotSt := m.NewStyle().W(wsChatCfgColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
					if sec != "" && p.openSettings != nil {
						actParts = append(actParts, m.Box(m.Props{Style: cfgSlotSt}, wsRowLink("ws-gw-set-"+name, "Configure", cfgFG, false, func() {
							setInactiveAppIdx(idx)
							p.openSettings(sec, "")
						})))
					} else {
						actParts = append(actParts, m.Box(m.Props{Style: cfgSlotSt}))
					}
				}
				rowParts := []m.Node{
					m.Text(title, titleSt),
					statusDot(th, "◦", stLbl, dotCol, dotCol, m.Color{}),
				}
				if len(actParts) > 0 {
					rowParts = append(rowParts, m.HStack(actParts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()))
				}
				rowGap := L.GapInline
				if appsPaneW == 0 || appsPaneW >= 62 {
					rowGap = L.GapCol
				}
				return listRowFocus(L, th, selected, focused, gwListRightPad, m.HStack(rowParts...).Gap(rowGap).Style(
					m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
				))
			},
		})
		appsPaneChildren = append(appsPaneChildren, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(0, 0, appsBottomPad, 0),
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone || len(inactiveApps) == 0 || curInactiveIdx >= len(inactiveApps) {
					return
				}
				cur := inactiveApps[curInactiveIdx]
				switch {
				case ev.Key == m.KeySpace || (ev.Key == m.KeyRune && (ev.Rune == 'e' || ev.Rune == 'E')):
					ev.StopPropagation()
					ev.PreventDefault()
					triggerInactiveTurn(cur)
				case ev.Key == m.KeyRune && (ev.Rune == 'c' || ev.Rune == 'C'):
					if cur.GetSection() != "" && p.openSettings != nil {
						ev.StopPropagation()
						ev.PreventDefault()
						triggerInactiveCfg(cur)
					}
				}
			},
		}, listNode))
	}
	appsPane := m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()}, appsPaneChildren...)

	// ---- Pane 2: Pairing & Access ----
	approveCode := func() {
		cli := p.app.Client()
		code := strings.TrimSpace(pairCode)
		if cli == nil || code == "" {
			return
		}
		unlock, ok := chBusy.tryLock("pair:code", "approve")
		if !ok {
			return
		}
		go func() {
			defer unlock()
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Approve(ctx, &accessv1.ApproveRequest{
				Profile: p.profile, Code: code,
			}); err != nil {
				p.app.Notify("error", "Pairing", state.ErrorMessage(err))
				return
			}
			p.app.Notify("success", "Pairing", "Approved pairing code.")
			setPairCode("")
			reloadAccess()
		}()
	}

	var accItems []m.Node
	pairCodeBusy := chBusy.has("pair:code")
	accItems = append(accItems, m.HStack(
		m.Input(m.InputProps{
			ID: "ws-pair-code", Value: &pairCode, Placeholder: "Pairing code…",
			Rounded: m.RadiusNone, OnChange: setPairCode, OnSubmit: func(string) { approveCode() },
			Style: formInputStyle(th).Grow(1).MinW(0),
		}),
		uiBtnLoading("ws-pair-go", "Approve", m.ButtonSolid, m.RolePrimary, pairCodeBusy || strings.TrimSpace(pairCode) == "", pairCodeBusy, approveCode),
	).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))

	pending := accResp.GetPending()
	approved := accResp.GetApproved()
	blocked := accResp.GetBlocked()

	if accErr != "" {
		accItems = append(accItems, wsEmptyOrErr(th, false, "", accErr, accUnimpl, ""))
	} else if accLoading && accResp == nil {
		accItems = append(accItems, m.Spinner(m.SpinnerProps{Label: "Loading access lists…"}))
	} else {
		waitRows := []m.Node{microLabel(th, wsMicroCountLabel("Waiting approval", len(pending)))}
		if len(pending) == 0 {
			waitRows = append(waitRows, m.Text("None pending", m.NewStyle().FGColor(th.FGSecondary)))
		}
		for _, item := range pending {
			pr := item
			pid, plat := pr.GetId(), pr.GetPlatform()
			who := cmp.Or(state.CleanText(pr.GetName()), pr.GetUser(), pid)
			asked := wsFormatTime(pr.GetAsked())
			pairMeta := "ID: " + pr.GetUser()
			if asked != "" {
				pairMeta += " · " + asked
			}
			pairScope := "pair:" + plat + ":" + pid
			pairBusy := chBusy.has(pairScope)
			waitRows = append(waitRows, wsKeyed("pair-"+plat+"-"+pid, cardBoxColored(L, th, th.Warning, true,
				m.HStack(
					m.Text(who, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, cmp.Or(wsCleanLabel(plat), "Shared"), th.Primary),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(pairMeta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				m.HStack(
					uiBtnLoading("ws-p-app-"+plat+"-"+pid, "Approve", m.ButtonSolid, m.RolePrimary, pairBusy, chBusy.is(pairScope, "approve"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := chBusy.tryLock(pairScope, "approve")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Approve(ctx, &accessv1.ApproveRequest{
								Profile: p.profile, Platform: plat, Id: pid,
							}); err != nil {
								p.app.Notify("error", "Access", state.ErrorMessage(err))
								return
							}
							reloadAccess()
						}()
					}),
					uiBtnLoading("ws-p-deny-"+plat+"-"+pid, "Deny", m.ButtonText, m.RoleDefault, pairBusy, chBusy.is(pairScope, "deny"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := chBusy.tryLock(pairScope, "deny")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Deny(ctx, &accessv1.DenyRequest{
								Profile: p.profile, Platform: plat, Id: pid, Block: false,
							}); err != nil {
								p.app.Notify("error", "Access", state.ErrorMessage(err))
								return
							}
							reloadAccess()
						}()
					}),
					uiBtnLoading("ws-p-blk-"+plat+"-"+pid, "Block", m.ButtonText, m.RoleDanger, pairBusy, chBusy.is(pairScope, "block"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := chBusy.tryLock(pairScope, "block")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Deny(ctx, &accessv1.DenyRequest{
								Profile: p.profile, Platform: plat, Id: pid, Block: true,
							}); err != nil {
								p.app.Notify("error", "Access", state.ErrorMessage(err))
								return
							}
							reloadAccess()
						}()
					}),
				).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()),
			)))
		}
		accItems = append(accItems, m.VStack(waitRows...).Gap(0).Style(m.NewStyle().WPct(100)))

		apprRows := []m.Node{microLabel(th, wsMicroCountLabel("Approved", len(approved)))}
		if len(approved) == 0 {
			apprRows = append(apprRows, m.Text("No approved users", m.NewStyle().FGColor(th.FGSecondary)))
		}
		for _, item := range approved {
			u := item
			plat, uid := u.GetPlatform(), u.GetUser()
			platLbl := cmp.Or(wsCleanLabel(plat), "Shared")
			who := cmp.Or(state.CleanText(u.GetName()), uid)
			uScope := "acc:" + plat + ":" + uid
			uBusy := chBusy.has(uScope)
			apprRows = append(apprRows, m.HStack(
				m.VStack(
					m.Text(who, m.NewStyle().FGColor(th.FG).Bold().Truncate()),
					m.Text(platLbl+" · "+uid, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				).Gap(0).Style(m.NewStyle().Grow(1).MinW(0)),
				m.HStack(
					uiBtnLoading("ws-u-rev-"+plat+"-"+uid, "Revoke", m.ButtonText, m.RolePrimary, uBusy, chBusy.is(uScope, "revoke"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := chBusy.tryLock(uScope, "revoke")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Revoke(ctx, &accessv1.PersonRequest{
								Profile: p.profile, Platform: plat, User: uid,
							})
							if err != nil {
								p.app.Notify("error", "Access", state.ErrorMessage(err))
								return
							}
							if still := state.CleanText(resp.GetStill()); still != "" {
								p.app.Notify("warning", "Access", still)
							} else {
								p.app.Notify("success", "Access", "Access revoked for "+who+".")
							}
							reloadAccess()
						}()
					}),
					uiBtnLoading("ws-u-blk-"+plat+"-"+uid, "Block", m.ButtonText, m.RoleDanger, uBusy, chBusy.is(uScope, "block"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := chBusy.tryLock(uScope, "block")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Block(ctx, &accessv1.PersonRequest{
								Profile: p.profile, Platform: plat, User: uid, Name: u.GetName(),
							}); err != nil {
								p.app.Notify("error", "Access", state.ErrorMessage(err))
								return
							}
							reloadAccess()
						}()
					}),
				).Gap(L.GapCol).Style(m.NewStyle().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("appr-"+plat+"-"+uid))
		}
		accItems = append(accItems, m.Divider(), m.VStack(apprRows...).Gap(0).Style(m.NewStyle().WPct(100)))

		blkRows := []m.Node{microLabel(th, wsMicroCountLabel("Blocked", len(blocked)))}
		if len(blocked) == 0 {
			blkRows = append(blkRows, m.Text("No blocked users", m.NewStyle().FGColor(th.FGSecondary)))
		}
		for _, item := range blocked {
			u := item
			plat, uid := u.GetPlatform(), u.GetUser()
			platLbl := cmp.Or(wsCleanLabel(plat), "Shared")
			who := cmp.Or(state.CleanText(u.GetName()), uid)
			bScope := "acc:" + plat + ":" + uid
			blkRows = append(blkRows, m.HStack(
				m.Text(who+" ("+platLbl+")", m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				uiBtnLoading("ws-u-unb-"+plat+"-"+uid, "Unblock", m.ButtonText, m.RolePrimary, chBusy.has(bScope), chBusy.is(bScope, "unblock"), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					unlock, ok := chBusy.tryLock(bScope, "unblock")
					if !ok {
						return
					}
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						if _, err := accessv1connect.NewAccessServiceClient(cli.Conn()).Unblock(ctx, &accessv1.PersonRequest{
							Profile: p.profile, Platform: plat, User: uid,
						}); err != nil {
							p.app.Notify("error", "Access", state.ErrorMessage(err))
							return
						}
						reloadAccess()
					}()
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("blk-"+plat+"-"+uid))
		}
		accItems = append(accItems, m.Divider(), m.VStack(blkRows...).Gap(0).Style(m.NewStyle().WPct(100)))
	}

	chPaneChrome := 8
	if win.W > 0 && win.W < wsWide3PaneBreakpoint {
		chPaneChrome = 10
	}
	accEst := 3 + L.GapBlock
	if accErr != "" || (accLoading && accResp == nil) {
		accEst++
	} else {
		accEst += 1 + max(1, len(pending)*5)
		accEst += 2 + L.GapBlock*2 + max(1, len(approved)*2)
		accEst += 2 + L.GapBlock*2 + max(1, len(blocked))
	}
	accScrolls := wsWillScroll(win.H, chPaneChrome, accEst)
	accessPane := m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
		paneHeader(L, th, wsPaneTitle(th, "Pairing & Access"), refreshBtn("ws-acc-ref", "Refresh", reloadAccess)),
		m.ScrollView(m.ScrollViewProps{
			ID: "ws-acc-scroll", Focusable: true,
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsPaneWrapScroll(L, accScrolls, accItems...)),
	)

	// ---- Pane 3: Rooms & Bots ----
	rooms := roomsResp.GetRooms()
	bots := botsResp.GetBots()
	var rbItems []m.Node
	roomRows := []m.Node{microLabel(th, wsMicroCountLabel("Rooms", len(rooms)))}
	if len(rooms) == 0 {
		roomRows = append(roomRows, wsEmptyOrErr(th, rbLoading, "Loading rooms…", roomsErr, roomsUnimpl,
			"No rooms"))
	}
	for _, item := range rooms {
		rm := item
		rid := rm.GetId()
		st := rm.GetStatus()
		var memNames []string
		for _, mem := range rm.GetMembers() {
			lbl := cmp.Or(mem.GetHandle(), mem.GetName(), mem.GetProfile())
			if lbl != "" {
				memNames = append(memNames, "@"+strings.TrimPrefix(lbl, "@"))
			}
		}
		stLbl, stCol := "Idle", th.FGSecondary
		if st != nil {
			switch {
			case st.GetError() != "":
				stLbl, stCol = "Error", th.Error
			case st.GetBlocked() || st.GetStalled():
				stLbl, stCol = "Blocked", th.Warning
			case st.GetWaiting() > 0:
				stLbl, stCol = "Waiting", th.Warning
			case st.GetRunning() || st.GetWorking():
				stLbl, stCol = "Running", th.Primary
			}
		}
		if rm.GetReplica() {
			stLbl += " · Replica"
		}
		lines := []m.Node{
			m.HStack(
				m.Text(cmp.Or(state.CleanText(rm.GetName()), rid), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, stLbl, stCol),
				func() m.Node {
					if st != nil && (st.GetRunning() || st.GetWorking()) {
						rmScope := "room:" + rid
						return uiBtnLoading("ws-rm-stop-"+rid, "Stop", m.ButtonText, m.RoleDanger, chBusy.has(rmScope), chBusy.is(rmScope, "stop"), func() {
							cli := p.app.Client()
							if cli == nil {
								return
							}
							unlock, ok := chBusy.tryLock(rmScope, "stop")
							if !ok {
								return
							}
							go func() {
								defer unlock()
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								if _, err := roomsv1connect.NewRoomsServiceClient(cli.Conn()).Stop(ctx, &roomsv1.StopRequest{
									Profile: p.profile, Room: rid,
								}); err != nil {
									p.app.Notify("error", "Rooms", state.ErrorMessage(err))
									return
								}
								reloadRoomsBots()
							}()
						})
					}
					return nil
				}(),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text("Members: "+cmp.Or(strings.Join(memNames, ", "), "none"), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		}
		if len(rm.GetShares()) > 0 {
			lines = append(lines, m.Text("Shared with "+wsPlural(len(rm.GetShares()), "peer", "peers"), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
		}
		if st != nil {
			if errTxt := state.CleanText(st.GetError()); errTxt != "" {
				lines = append(lines, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			if wait := st.GetWaiting(); wait > 0 {
				lines = append(lines, m.Text(wsPlural(int(wait), "item waiting", "items waiting"), m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
		}
		roomRows = append(roomRows, wsKeyed("room-"+rid, cardBox(L, th, true, lines...)))
	}
	rbItems = append(rbItems, m.VStack(roomRows...).Gap(0).Style(m.NewStyle().WPct(100)))

	botRows := []m.Node{microLabel(th, wsMicroCountLabel("Bots", len(bots)))}
	if len(bots) == 0 {
		botRows = append(botRows, wsEmptyOrErr(th, rbLoading, "Loading bot roster…", botsErr, botsUnimpl,
			"No bots"))
	}
	for _, item := range bots {
		bt := item
		handle := cmp.Or(bt.GetHandle(), bt.GetName(), bt.GetProfile())
		cleanHandle := strings.TrimPrefix(strings.TrimSpace(handle), "@")
		title := cmp.Or(state.CleanText(bt.GetTitle()), state.CleanText(bt.GetName()), "@"+cleanHandle)
		dotFG := th.FGSecondary
		stLbl := "Ready"
		pausedTS := bt.GetStanding().GetPaused()
		paused := pausedTS != nil && pausedTS.IsValid() && pausedTS.AsTime().After(time.Now())
		chatState := strings.ToLower(strings.TrimSpace(bt.GetChat().GetState()))
		switch {
		case paused:
			dotFG, stLbl = th.Warning, "Paused"
		case chatState == "waiting_approval":
			dotFG, stLbl = th.Warning, "Waiting approval"
		case chatState == "waiting_clarify":
			dotFG, stLbl = th.Warning, "Waiting reply"
		case chatState == "paused":
			dotFG, stLbl = th.Warning, "Paused"
		case chatState == "working" || bt.GetChat().GetBusy() || bt.GetStanding().GetRunning() > 0:
			dotFG, stLbl = th.Primary, "Busy"
		case bt.Online != nil && !*bt.Online:
			dotFG, stLbl = th.FGSecondary, "Offline"
		case bt.Online != nil && *bt.Online:
			dotFG, stLbl = th.Success, "Online"
		case bt.GetPeer() != "":
			dotFG, stLbl = th.Primary, "Peer"
		case bt.GetLink() != "":
			dotFG, stLbl = th.FGSecondary, "Relayed"
		default:
			dotFG, stLbl = th.Success, "Local"
		}
		meta := "@" + cleanHandle
		if role := state.CleanText(bt.GetRole()); role != "" {
			meta += " · " + role
		}
		if lk := state.CleanText(cmp.Or(bt.GetLinkLabel(), bt.GetPeer())); lk != "" {
			meta += " · " + lk
		}
		if q := bt.GetStanding().GetQueued(); q > 0 {
			meta += fmt.Sprintf(" · %d queued", q)
		}
		if paused && chatState != "" && chatState != "idle" && chatState != "paused" {
			meta += " · " + wsCleanLabel(chatState)
		}
		botDotGlyph := "●"
		if dotFG == th.FGSecondary {
			botDotGlyph = "◦"
		}
		botKey := fmt.Sprintf("%s-%s-%s", handle, bt.GetPeer(), bt.GetLink())
		bLines := []m.Node{
			m.HStack(
				m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusDot(th, botDotGlyph, stLbl, dotFG, dotFG, m.Color{}),
				func() m.Node {
					if paused {
						botScope := "bot:" + botKey
						return uiBtnLoading("ws-bot-unp-"+botKey, "Unpause", m.ButtonText, m.RolePrimary, chBusy.has(botScope), chBusy.is(botScope, "unpause"), func() {
							cli := p.app.Client()
							if cli == nil {
								return
							}
							unlock, ok := chBusy.tryLock(botScope, "unpause")
							if !ok {
								return
							}
							go func() {
								defer unlock()
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								if _, err := botsv1connect.NewBotsServiceClient(cli.Conn()).Unpause(ctx, &botsv1.UnpauseRequest{
									Profile: p.profile, Bot: handle,
								}); err != nil {
									p.app.Notify("error", "Bots", state.ErrorMessage(err))
									return
								}
								reloadRoomsBots()
							}()
						})
					}
					return nil
				}(),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		}
		if paused {
			if untilTxt := wsFormatTime(pausedTS); untilTxt != "" {
				bLines = append(bLines, m.Text("Paused until "+untilTxt, m.NewStyle().FGColor(th.Warning).Truncate()))
			}
		}
		if work := wsOneLineSummary(cmp.Or(bt.GetStanding().GetWorking(), bt.GetChat().GetPreview(), bt.GetDescription())); work != "" {
			bLines = append(bLines, m.Text(work, m.NewStyle().FGColor(th.FG).Truncate()))
		}
		botRows = append(botRows, wsKeyed("bot-"+botKey, cardBox(L, th, true, bLines...)))
	}
	if un := botsResp.GetUnreached(); len(un) > 0 {
		var peers []string
		for _, u := range un {
			entry := state.CleanText(u.GetPeer())
			if why := state.CleanText(u.GetWhy()); why != "" {
				entry += " (" + why + ")"
			}
			if entry != "" {
				peers = append(peers, entry)
			}
		}
		if len(peers) > 0 {
			botRows = append(botRows, m.Text("Unreached peers: "+strings.Join(peers, "; "), m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
		}
	}
	rbItems = append(rbItems, m.Divider(), m.VStack(botRows...).Gap(0).Style(m.NewStyle().WPct(100)))

	rbEst := 2 + 1 + max(1, len(rooms)*4) + 1 + L.GapBlock*2 + 1 + max(1, len(bots)*5)
	if len(botsResp.GetUnreached()) > 0 {
		rbEst++
	}
	rbScrolls := wsWillScroll(win.H, chPaneChrome, rbEst)
	roomsBotsPane := m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
		paneHeader(L, th, wsPaneTitle(th, "Rooms & Bots"), refreshBtn("ws-rb-ref", "Refresh", reloadRoomsBots)),
		m.ScrollView(m.ScrollViewProps{
			ID: "ws-rb-scroll", Focusable: true,
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, wsPaneWrapScroll(L, rbScrolls, rbItems...)),
	)

	// Responsive layout: 3-pane horizontal on wide terminals (180x28), tabbed on narrow.
	if win.W > 0 && win.W < wsWide3PaneBreakpoint {
		var activePane m.Node
		switch narrowSec {
		case "access":
			activePane = accessPane
		case "rooms":
			activePane = roomsBotsPane
		default:
			activePane = appsPane
		}
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			wsSectionBar(L, th, "ws-ch-sec", narrowSec, []subTab{
				{ID: "apps", Label: "Chat Apps", Badge: fmt.Sprintf("(%d)", len(gwApps))},
				{ID: "access", Label: "Pairing & Access", Badge: fmt.Sprintf("(%d)", len(pending))},
				{ID: "rooms", Label: "Rooms & Bots", Badge: fmt.Sprintf("(%d)", len(rooms)+len(bots))},
			}, setNarrowSec),
			activePane,
		)
	}

	col1 := m.Box(m.Props{Style: m.NewStyle().Flex(4).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)}, appsPane)
	col2 := m.Box(m.Props{Style: m.NewStyle().Flex(3).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)}, accessPane)
	col3 := m.Box(m.Props{Style: m.NewStyle().Flex(3).MinW(0).HPct(100).Col()}, roomsBotsPane)
	return m.HStack(col1, col2, col3).Style(m.NewStyle().WPct(100).HPct(100).Clip())
})

func wsGatewayState(th m.Theme, st gatewayv1.State) (string, m.Color) {
	switch st {
	case gatewayv1.State_STATE_CONNECTED:
		return "connected", th.Success
	case gatewayv1.State_STATE_CONNECTING:
		return "connecting", th.Warning
	case gatewayv1.State_STATE_FAILED:
		return "failed", th.Error
	case gatewayv1.State_STATE_INCOMPLETE:
		return "incomplete", th.Warning
	case gatewayv1.State_STATE_ELSEWHERE:
		return "elsewhere", th.Primary
	default:
		return "off", th.FGSecondary
	}
}

// =============================================================================
// Sub-tab 3: Extensions (MCP Servers, Skills, Extensions & Widgets, Hooks & LSP)
// =============================================================================

type wsMcpLoginState struct {
	Open     bool
	Server   string
	LoginID  string
	Link     string
	Code     string
	Redirect string
	Note     string
	Status   string
	Err      string
	Done     bool
}

var wsExtensionsComp = m.Component(func(c *m.Ctx, p wsSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout
	extBusy := useWsBusy(c)

	storeWidgets := m.UseStore(c, p.app.Widgets)
	openWids := m.UseStore(c, p.app.OpenWids)
	openWidKeys := make(map[string]bool, len(openWids))
	for _, ow := range openWids {
		if ow != nil && ow.Key != "" {
			openWidKeys[ow.Key] = true
		}
	}

	initSec := "mcp"
	initExtMode := "installed"
	if p.navSeq != 0 && p.initialSection != "" {
		if p.initialSection == "ext:catalog" {
			initSec = "ext"
			initExtMode = "catalog"
		} else {
			initSec = p.initialSection
		}
	}
	section, setSection := m.UseState(c, initSec)
	appliedNavSeqRef := m.UseRef(c, uint64(0))

	// MCP state.
	mcpServers, setMcpServers := m.UseState(c, []*mcpv1.Server(nil))
	mcpLoading, setMcpLoading := m.UseState(c, false)
	mcpErr, setMcpErr := m.UseState(c, "")
	mcpUnimpl, setMcpUnimpl := m.UseState(c, false)
	selMcp, setSelMcp := m.UseState(c, "")
	selMcpRef := m.UseRef(c, "")
	selMcpRef.Current = selMcp
	lastProfileRef := m.UseRef(c, p.profile)
	mcpProbe, setMcpProbe := m.UseState(c, (*mcpv1.ProbeResponse)(nil))
	mcpProbeLoading, setMcpProbeLoading := m.UseState(c, false)
	mcpSeqRef := m.UseRef(c, &atomic.Uint64{})
	mcpLogin, setMcpLogin := m.UseState(c, wsMcpLoginState{})
	mcpLoginPaste, setMcpLoginPaste := m.UseState(c, "")
	mcpLoginCancelRef := m.UseRef(c, context.CancelFunc(nil))
	mcpLoginSeqRef := m.UseRef(c, &atomic.Uint64{})

	// Skills state.
	skillsResp, setSkillsResp := m.UseState(c, (*skillsv1.ListResponse)(nil))
	skills := skillsResp.GetSkills()
	skillLoading, setSkillLoading := m.UseState(c, false)
	skillErr, setSkillErr := m.UseState(c, "")
	skillUnimpl, setSkillUnimpl := m.UseState(c, false)
	skillFilter, setSkillFilter := m.UseState(c, "")
	skillIdx, setSkillIdx := m.UseState(c, 0)
	skillSpaceToggleRef := m.UseRef(c, (func())(nil))
	skillSpaceToggleRef.Current = nil

	// Extensions, Catalog, and Widgets state.
	exts, setExts := m.UseState(c, []*extensionsv1.Extension(nil))
	extLoading, setExtLoading := m.UseState(c, false)
	extErr, setExtErr := m.UseState(c, "")
	extUnimpl, setExtUnimpl := m.UseState(c, false)
	extMode, setExtMode := m.UseState(c, initExtMode) // "installed" or "catalog"
	catEntries, setCatEntries := m.UseState(c, []*extensionsv1.Entry(nil))
	catLoading, setCatLoading := m.UseState(c, false)
	catErr, setCatErr := m.UseState(c, "")
	catFilter, setCatFilter := m.UseState(c, "")
	confirmRemExt, setConfirmRemExt := m.UseState(c, "")
	pendingExtReview, setPendingExtReview := m.UseState(c, (*extensionsv1.Review)(nil))
	rpcWidgets, setRpcWidgets := m.UseState(c, []*extensionsv1.Widget(nil))

	switchExtSection := func(next string) {
		setConfirmRemExt("")
		setSection(next)
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			if cancel := mcpLoginCancelRef.Current; cancel != nil {
				cancel()
				mcpLoginCancelRef.Current = nil
			}
		}
	})

	// Hooks & LSP state.
	hooksResp, setHooksResp := m.UseState(c, (*hooksv1.ListResponse)(nil))
	hooksLoading, setHooksLoading := m.UseState(c, false)
	hooksErr, setHooksErr := m.UseState(c, "")
	hooksUnimpl, setHooksUnimpl := m.UseState(c, false)
	lspResp, setLspResp := m.UseState(c, (*lspv1.StatusResponse)(nil))
	lspLoading, setLspLoading := m.UseState(c, false)
	lspErr, setLspErr := m.UseState(c, "")
	lspUnimpl, setLspUnimpl := m.UseState(c, false)

	// Focus ws-skills-list when entering Skills on narrow screens so Space toggle works immediately.
	narrowExt := win.W > 0 && win.W < wsWide2PaneBreakpoint
	needSkillFocusRef := m.UseRef(c, false)
	m.UseEffect(c, func() m.Cleanup {
		needSkillFocusRef.Current = section == "skills" && narrowExt
		return nil
	}, section, narrowExt)
	hasSkills := len(skills) > 0
	m.UseEffect(c, func() m.Cleanup {
		if section == "skills" && narrowExt && hasSkills && needSkillFocusRef.Current {
			needSkillFocusRef.Current = false
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("ws-skills-list")
			}
		}
		return nil
	}, section, narrowExt, hasSkills)

	// Focus filter on '/' when browsing skills or extension catalog, and allow Space to toggle
	// the selected skill immediately on landing on Skills.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Mod != m.ModNone {
			return
		}
		if ev.Key == m.KeyEscape && confirmRemExt != "" && section == "ext" {
			ev.StopPropagation()
			ev.PreventDefault()
			setConfirmRemExt("")
			return
		}
		if ev.Key == m.KeyRune && ev.Rune == '/' {
			if section == "skills" && appHandle.SetFocus != nil {
				needSkillFocusRef.Current = false
				ev.StopPropagation()
				ev.PreventDefault()
				appHandle.SetFocus("ws-skills-filter")
			} else if section == "ext" && extMode == "catalog" && appHandle.SetFocus != nil {
				ev.StopPropagation()
				ev.PreventDefault()
				appHandle.SetFocus("ws-cat-filter")
			}
			return
		}
		if ev.Key == m.KeySpace && section == "skills" && skillSpaceToggleRef.Current != nil {
			targetID := ""
			if ev.Target != nil {
				targetID = ev.Target.ID()
			}
			if targetID == "" || targetID == "ws-ext-nav" || targetID == "ws-skills-list" {
				ev.StopPropagation()
				ev.PreventDefault()
				skillSpaceToggleRef.Current()
			}
		}
	})

	probeMcp := func(name string) {
		cli := p.app.Client()
		if cli == nil || name == "" {
			return
		}
		seq := mcpSeqRef.Current.Add(1)
		setMcpProbeLoading(true)
		go func() {
			defer func() {
				if mcpSeqRef.Current.Load() == seq {
					setMcpProbeLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Probe(ctx, &mcpv1.ProbeRequest{
				Profile: p.profile, Name: name, Live: true,
			})
			if mcpSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				setMcpProbe(&mcpv1.ProbeResponse{Error: state.ErrorMessage(err)})
				return
			}
			setMcpProbe(resp)
		}()
	}

	reloadMcp := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setMcpLoading(true)
		setMcpErr("")
		setMcpUnimpl(false)
		go func() {
			defer setMcpLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).List(ctx, &mcpv1.ListRequest{Profile: p.profile})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setMcpErr(msg)
				setMcpUnimpl(unimpl)
				return
			}
			if resp != nil {
				servers := resp.GetServers()
				setMcpServers(servers)
				curSel := selMcpRef.Current
				if curSel != "" {
					found := false
					for _, s := range servers {
						if s.GetName() == curSel {
							found = true
							break
						}
					}
					if !found {
						mcpSeqRef.Current.Add(1)
						selMcpRef.Current = ""
						setSelMcp("")
						setMcpProbe(nil)
						setMcpProbeLoading(false)
					}
				}
			}
		}()
	}

	reloadSkills := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setSkillLoading(true)
		setSkillErr("")
		setSkillUnimpl(false)
		go func() {
			defer setSkillLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			resp, err := skillsv1connect.NewSkillsServiceClient(cli.Conn()).List(ctx, &skillsv1.ListRequest{
				Scope: &skillsv1.Scope{Profile: p.profile},
			})
			if err != nil {
				msg, unimpl := wsErrMessage(err)
				setSkillErr(msg)
				setSkillUnimpl(unimpl)
				return
			}
			if resp != nil {
				setSkillsResp(resp)
			}
		}()
	}

	reloadCatalog := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setCatLoading(true)
		setCatErr("")
		go func() {
			defer setCatLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Catalog(ctx, &extensionsv1.CatalogRequest{
				Profile: p.profile,
			})
			if err != nil {
				setCatErr(state.ErrorMessage(err))
				return
			}
			if resp != nil {
				if resp.GetError() != "" {
					setCatErr(state.CleanText(resp.GetError()))
				}
				setCatEntries(resp.GetEntries())
			}
		}()
	}

	reloadExts := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setExtLoading(true)
		setExtErr("")
		setExtUnimpl(false)
		go func() {
			defer setExtLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if r, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).List(ctx, &extensionsv1.ListRequest{Profile: p.profile}); err != nil {
				msg, unimpl := wsErrMessage(err)
				setExtErr(msg)
				setExtUnimpl(unimpl)
			} else if r != nil {
				setExts(r.GetExtensions())
			}
			if wr, werr := extensionsv1connect.NewWidgetServiceClient(cli.Conn()).List(ctx, &extensionsv1.WidgetsRequest{Profile: p.profile}); werr == nil && wr != nil {
				setRpcWidgets(wr.GetWidgets())
			}
		}()
	}

	reloadHooksLsp := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setHooksLoading(true)
		setHooksErr("")
		setHooksUnimpl(false)
		setLspLoading(true)
		setLspErr("")
		setLspUnimpl(false)
		go func() {
			defer setHooksLoading(false)
			defer setLspLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if hr, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).List(ctx, &hooksv1.ListRequest{Profile: p.profile}); err != nil {
				msg, unimpl := wsErrMessage(err)
				setHooksErr(msg)
				setHooksUnimpl(unimpl)
			} else {
				setHooksResp(hr)
			}
			if lr, err := lspv1connect.NewLspServiceClient(cli.Conn()).Status(ctx, &lspv1.StatusRequest{Profile: p.profile}); err != nil {
				msg, unimpl := wsErrMessage(err)
				setLspErr(msg)
				setLspUnimpl(unimpl)
			} else {
				setLspResp(lr)
			}
		}()
	}

	reloadAll := func() {
		reloadMcp()
		reloadSkills()
		reloadExts()
		reloadHooksLsp()
	}

	m.UseEffect(c, func() m.Cleanup {
		if lastProfileRef.Current != p.profile {
			lastProfileRef.Current = p.profile
			mcpSeqRef.Current.Add(1)
			selMcpRef.Current = ""
			setSelMcp("")
			setMcpProbe(nil)
			setMcpProbeLoading(false)
		}
		reloadAll()
		return nil
	}, p.linkRev, p.profile)

	m.UseEffect(c, func() m.Cleanup {
		if p.navSeq != 0 && p.navSeq != appliedNavSeqRef.Current && p.initialSection != "" {
			appliedNavSeqRef.Current = p.navSeq
			if p.initialSection == "ext:catalog" {
				switchExtSection("ext")
				setExtMode("catalog")
				if len(catEntries) == 0 && !catLoading {
					reloadCatalog()
				}
			} else {
				switchExtSection(p.initialSection)
				if p.initialSection == "ext" {
					setExtMode("installed")
				}
			}
		}
		return nil
	}, p.navSeq, p.initialSection)

	m.UseEffect(c, func() m.Cleanup {
		if p.onExtSection != nil {
			active := section
			if section == "ext" && extMode == "catalog" {
				active = "ext:catalog"
			}
			p.onExtSection(active)
		}
		return nil
	}, section, extMode)

	widgets := storeWidgets
	if len(widgets) == 0 && len(rpcWidgets) > 0 {
		widgets = rpcWidgets
	}

	connMcp := 0
	for _, s := range mcpServers {
		if strings.EqualFold(s.GetState(), "connected") {
			connMcp++
		}
	}
	onSkills := 0
	for _, sk := range skills {
		if sk.GetEnabled() {
			onSkills++
		}
	}
	hooksCount := len(hooksResp.GetHooks()) + len(hooksResp.GetFolders()) + len(hooksResp.GetWebhooks())
	lspCount := len(lspResp.GetServers())

	navItems := []wsNavItem{
		{ID: "mcp", Label: "MCP Servers", ShortLabel: "MCP", Count: strconv.Itoa(len(mcpServers))},
		{ID: "skills", Label: "Skills", ShortLabel: "Skills", Count: strconv.Itoa(len(skills))},
		{ID: "ext", Label: "Extensions & Widgets", ShortLabel: "Extensions", Count: strconv.Itoa(len(exts) + len(widgets))},
		{ID: "hooks_lsp", Label: "Hooks & LSP", ShortLabel: "Hooks/LSP", Count: strconv.Itoa(hooksCount + lspCount)},
	}

	var detailPane m.Node
	var extModal m.Node
	switch section {
	case "skills":
		toggleSkill := func(name string, on bool) {
			cli := p.app.Client()
			if cli == nil {
				return
			}
			unlock, ok := extBusy.tryLock("skill:"+name, "toggle")
			if !ok {
				return
			}
			go func() {
				defer unlock()
				ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
				defer cancel()
				if _, err := skillsv1connect.NewSkillsServiceClient(cli.Conn()).Toggle(ctx, &skillsv1.ToggleRequest{
					Scope:   &skillsv1.Scope{Profile: p.profile},
					Names:   []string{name},
					Enabled: on,
				}); err != nil {
					p.app.Notify("error", wsSkillDisplayName(name), state.ErrorMessage(err))
					return
				}
				reloadSkills()
			}()
		}

		sortedSkills := slices.Clone(skills)
		slices.SortFunc(sortedSkills, func(a, b *skillsv1.Skill) int {
			if d := strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName())); d != 0 {
				return d
			}
			return strings.Compare(a.GetName(), b.GetName())
		})
		sq := strings.ToLower(strings.TrimSpace(skillFilter))
		var filtered []*skillsv1.Skill
		for _, sk := range sortedSkills {
			disp := wsSkillDisplayName(sk.GetName())
			if sq != "" && !strings.Contains(strings.ToLower(sk.GetName()+" "+disp+" "+sk.GetDescription()+" "+sk.GetTrust()+" "+sk.GetSource()), sq) {
				continue
			}
			filtered = append(filtered, sk)
		}

		selIdx := skillIdx
		if len(filtered) == 0 {
			selIdx = 0
		} else if selIdx >= len(filtered) {
			selIdx = len(filtered) - 1
		} else if selIdx < 0 {
			selIdx = 0
		}
		if len(filtered) > 0 && selIdx < len(filtered) {
			curSk := filtered[selIdx]
			skillSpaceToggleRef.Current = func() {
				if !curSk.GetEssential() {
					toggleSkill(curSk.GetName(), !curSk.GetEnabled())
				}
			}
		}

		skDetailCols := win.W
		if win.W >= wsWide2PaneBreakpoint {
			skDetailCols -= L.ListColW
		}
		nameColW := wsSkillNameColW
		skColGap := L.GapCol
		if skDetailCols > 0 && skDetailCols < 96 {
			nameColW = wsSkillNameCompactW
			skColGap = L.GapInline
		}
		togLeadW := wsToggleColW + L.GapInline

		filterParts := []m.Node{
			m.Input(m.InputProps{
				ID:          "ws-skills-filter",
				Value:       &skillFilter,
				Placeholder: "Filter skills by name, trust, or description…",
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					needSkillFocusRef.Current = false
					setSkillFilter(v)
					setSkillIdx(0)
				},
				OnSubmit: func(string) {
					if len(filtered) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("ws-skills-list")
					}
				},
				OnKeyDown: wsEscapeKey(func() {
					if skillFilter != "" {
						setSkillFilter("")
						setSkillIdx(0)
						return
					}
					if len(filtered) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("ws-skills-list")
					} else if appHandle.Blur != nil {
						appHandle.Blur()
					}
				}),
				Style: formInputStyle(th).Grow(1).MinW(0),
			}),
		}
		if skillFilter != "" {
			filterParts = append(filterParts, flushTextBtn("ws-skills-clear", "Clear", th.FGSecondary, func() {
				setSkillFilter("")
				setSkillIdx(0)
			}))
		}

		skChrome := 14 + L.PaneY
		if win.W > 0 && win.W < wsWide2PaneBreakpoint {
			skChrome += 2
		}
		skScrolls := (win.H == 0 && len(filtered) > 12) || (win.H > 0 && len(filtered) > max(1, win.H-skChrome))
		skRightPad := max(0, L.PaneX-1)
		skHdrRightPad := L.PaneX
		if skScrolls {
			skRightPad = L.ScrollGap
			skHdrRightPad = L.ScrollGap + 2
		}

		var skBody m.Node
		if len(filtered) == 0 {
			emptyMsg := "No skills"
			if sq != "" {
				emptyMsg = "No matching skills"
			}
			skBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(1, L.PaneX, 1, L.PaneX)},
				wsEmptyOrErr(th, skillLoading, "Loading skills…", skillErr, skillUnimpl, emptyMsg))
		} else {
			listNode := m.VirtualList(m.VirtualListProps[*skillsv1.Skill]{
				ID:         "ws-skills-list",
				Items:      filtered,
				Selected:   &selIdx,
				ItemHeight: 1,
				ItemKey:    func(sk *skillsv1.Skill) string { return sk.GetName() },
				Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				OnSelect:   func(i int, _ *skillsv1.Skill) { setSkillIdx(i) },
				OnActivate: func(_ int, sk *skillsv1.Skill) {
					if !sk.GetEssential() {
						toggleSkill(sk.GetName(), !sk.GetEnabled())
					}
				},
				RenderItem: func(sk *skillsv1.Skill, _ int, selected, focused bool) m.Node {
					raw := sk.GetName()
					disp := wsSkillDisplayName(raw)
					on := sk.GetEnabled()
					essential := sk.GetEssential()
					trustLbl := cmp.Or(wsCleanLabel(sk.GetTrust()), wsCleanLabel(sk.GetSource()), "Local")
					if sk.GetEssential() {
						trustLbl = "Essential"
					}
					nameSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					trustSt := m.NewStyle().W(wsSkillTrustColW).Fixed().FGColor(th.FGSecondary).NoWrapText().Truncate()
					descSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()
					if strings.EqualFold(sk.GetTrust(), "official") || strings.EqualFold(sk.GetTrust(), "builtin") {
						trustSt = trustSt.FGColor(th.Success)
					} else if strings.EqualFold(sk.GetTrust(), "untrusted") {
						trustSt = trustSt.FGColor(th.Warning)
					}
					if selected {
						if focused {
							nameSt = nameSt.FGColor(th.FGHighlightStrong).Bold()
							trustSt = trustSt.FGColor(th.FGHighlight)
							descSt = descSt.FGColor(th.FG)
						} else {
							nameSt = nameSt.FGColor(th.FGHighlight).Bold()
						}
					}
					lead := m.HStack(
						toggleChipRow("ws-skill-tog-"+raw, on, selected, focused, essential || extBusy.has("skill:"+raw), func(v bool) { toggleSkill(raw, v) }),
						m.Text(disp, nameSt),
					).Gap(L.GapInline).Style(m.NewStyle().W(togLeadW + nameColW).Fixed().Align(m.AlignCenter).Clip())
					skDesc := wsOneLineSummary(sk.GetDescription())
					if strings.EqualFold(sk.GetTrust(), "builtin") || strings.EqualFold(sk.GetTrust(), "official") ||
						strings.EqualFold(sk.GetSource(), "builtin") || strings.EqualFold(sk.GetSource(), "official") {
						skDesc = wsCleanCatalogSummary(sk.GetDescription())
					}
					return listRowFocus(L, th, selected, focused, skRightPad, m.HStack(
						lead,
						m.Text(trustLbl, trustSt),
						m.Text(skDesc, descSt),
					).Gap(skColGap).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)))
				},
			})
			skBody = m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				OnKeyDown: func(ev *m.KeyEvent) {
					if ev.Key == m.KeySpace && ev.Mod == m.ModNone && len(filtered) > 0 {
						ev.StopPropagation()
						ev.PreventDefault()
						sk := filtered[selIdx]
						if !sk.GetEssential() {
							toggleSkill(sk.GetName(), !sk.GetEnabled())
						}
					}
				},
			}, listNode)
		}

		var skFooter m.Node
		if len(filtered) > 0 && selIdx < len(filtered) {
			cur := filtered[selIdx]
			trustLbl := cmp.Or(wsCleanLabel(cur.GetTrust()), "Local")
			sourceLbl := cmp.Or(wsCleanLabel(cur.GetSource()), "Profile")
			parts := []string{
				wsSkillDisplayName(cur.GetName()),
				"Trust: " + trustLbl,
			}
			if !strings.EqualFold(trustLbl, sourceLbl) {
				parts = append(parts, "Source: "+sourceLbl)
			}
			parts = append(parts, fmt.Sprintf("Uses: %d", cur.GetUseCount()))
			if cur.GetEssential() {
				parts = append(parts, "Essential")
			}
			if cur.GetModified() {
				parts = append(parts, "Modified")
			}
			if cur.GetLocked() {
				parts = append(parts, "Locked")
			}
			if rawPath := state.CleanText(cur.GetPath()); rawPath != "" {
				if dispPath := wsSkillDisplayPath(rawPath, skillsResp.GetSkillsDir()); dispPath != "" {
					parts = append(parts, dispPath)
				}
			}
			meta := strings.Join(parts, " · ")
			skFooter = m.VStack(
				m.Divider(),
				m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadXY(L.PaneX, 0).Clip()},
					m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
				),
			).Gap(0).Style(m.NewStyle().WPct(100).Fixed())
		}

		skTitle := fmt.Sprintf("Skills (%d enabled / %d)", onSkills, len(skills))
		if sq != "" {
			skTitle = fmt.Sprintf("Skills (%d of %d)", len(filtered), len(skills))
		}
		rescanBusy := extBusy.has("skills:rescan")
		skHeaderRight := wsHeaderWithRefresh(L, th,
			refreshBtn("ws-skills-ref", "Refresh", reloadSkills),
			uiBtnLoading("ws-skills-rescan", "Rescan", m.ButtonText, m.RoleDefault, rescanBusy, rescanBusy, func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				unlock, ok := extBusy.tryLock("skills:rescan", "rescan")
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := skillsv1connect.NewSkillsServiceClient(cli.Conn()).Reload(ctx, &skillsv1.ReloadRequest{
						Scope: &skillsv1.Scope{Profile: p.profile},
					})
					if err != nil {
						p.app.Notify("error", "Skills", state.ErrorMessage(err))
						return
					}
					p.app.Notify("success", "Skills", fmt.Sprintf("Rescanned (%d total).", resp.GetTotal()))
					reloadSkills()
				}()
			}),
		)

		colHdr := m.HStack(
			m.Text("Skill", m.NewStyle().W(nameColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
			m.Text("Trust", m.NewStyle().W(wsSkillTrustColW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
			m.Text("Description", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
		).Gap(skColGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, skHdrRightPad, 0, L.PaneX+togLeadW))

		skChildren := []m.Node{
			paneHeader(L, th, wsPaneTitle(th, skTitle), skHeaderRight),
			m.HStack(filterParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(L.PaneY, L.PaneX, 1, L.PaneX)),
			colHdr,
			m.Divider(),
			skBody,
		}
		if skFooter != nil {
			skChildren = append(skChildren, skFooter)
		}
		detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()}, skChildren...)

	case "ext":
		catTabLabel := "Catalog"
		if len(catEntries) > 0 {
			catTabLabel = fmt.Sprintf("Catalog (%d)", len(catEntries))
		}
		extModeTabs := m.HStack(
			flushTabBtn("ws-ext-m-inst", "Installed", extMode == "installed", false, func() {
				setExtMode("installed")
			}),
			flushTabBtn("ws-ext-m-cat", catTabLabel, extMode == "catalog", false, func() {
				setExtMode("catalog")
				if len(catEntries) == 0 && !catLoading {
					reloadCatalog()
				}
			}),
		).Gap(L.GapCol).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		extRefreshBtn := refreshBtn("ws-ext-subref", "Refresh", func() {
			if extMode == "catalog" {
				reloadCatalog()
			} else {
				reloadExts()
			}
		})
		extModeBar := wsHeaderWithRefresh(L, th, extRefreshBtn, extModeTabs)

		if extMode == "catalog" {
			installReviewedExt := func(rev *extensionsv1.Review, anyway bool) {
				cli := p.app.Client()
				if cli == nil || rev == nil || rev.GetToken() == "" {
					return
				}
				eName := cmp.Or(rev.GetName(), "extension")
				eTitle := cmp.Or(state.CleanText(rev.GetTitle()), eName)
				unlock, ok := extBusy.tryLock("cat:"+eName, "install")
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 2*time.Minute)
					defer cancel()
					resp, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Install(ctx, &extensionsv1.InstallRequest{
						Profile: p.profile,
						Token:   rev.GetToken(),
						Anyway:  anyway,
					})
					if err != nil {
						p.app.Notify("error", eTitle, state.ErrorMessage(err))
						return
					}
					setPendingExtReview(nil)
					msg := "Installed " + eTitle + "."
					if resp != nil && resp.GetExtension() != nil && len(resp.GetExtension().GetMissing()) > 0 {
						msg += " Configure required settings: " + strings.Join(resp.GetExtension().GetMissing(), ", ") + "."
					}
					p.app.Notify("success", eTitle, msg)
					reloadCatalog()
					reloadExts()
				}()
			}

			cancelPendingExtReview := func() {
				rev := pendingExtReview
				setPendingExtReview(nil)
				cli := p.app.Client()
				if cli == nil || rev == nil || rev.GetToken() == "" {
					return
				}
				go func() {
					ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
					defer cancel()
					_, _ = extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Cancel(ctx, &extensionsv1.CancelRequest{
						Profile: p.profile,
						Token:   rev.GetToken(),
					})
				}()
			}

			if rev := pendingExtReview; rev != nil {
				rTitle := cmp.Or(state.CleanText(rev.GetTitle()), rev.GetName(), "Extension")
				rBusy := extBusy.has("cat:" + cmp.Or(rev.GetName(), "extension"))
				var rLines []m.Node
				if rep := state.CleanText(rev.GetReport()); rep != "" {
					rLines = append(rLines, m.Text(rep, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				} else {
					rLines = append(rLines, m.Text("Security scan flagged dangerous findings in this extension.", m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				}
				if len(rev.GetGrants()) > 0 {
					rLines = append(rLines, microLabel(th, "Requested permissions"))
					for i, gr := range rev.GetGrants() {
						rLines = append(rLines, m.Text("· "+state.CleanText(gr), m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key(fmt.Sprintf("extgr-%d", i)))
					}
				}
				rFooter := m.HStack(
					uiBtn("ws-cat-rev-can", "Cancel", m.ButtonFlat, m.RoleDefault, rBusy, cancelPendingExtReview),
					uiBtnLoading("ws-cat-rev-go", "Install Anyway", m.ButtonSolid, m.RoleDanger, rBusy, rBusy, func() {
						installReviewedExt(rev, true)
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
				extModal = uiModal(true, "Review "+rTitle, "Security findings require confirmation before install.", L.DialogFormW, win.W, win.H, rFooter, cancelPendingExtReview, rLines...)
			}

			cq := strings.ToLower(strings.TrimSpace(catFilter))
			var catNodes []m.Node
			if catErr != "" {
				catNodes = append(catNodes, m.Text("Catalog error: "+catErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			if catLoading && len(catEntries) == 0 {
				catNodes = append(catNodes, m.Spinner(m.SpinnerProps{Label: "Loading extension catalog…"}))
			}
			shown := 0
			lastCat := ""
			for _, item := range catEntries {
				ent := item
				eName := ent.GetName()
				eTitle := cmp.Or(state.CleanText(ent.GetTitle()), eName)
				hay := strings.ToLower(eName + " " + ent.GetTitle() + " " + ent.GetCategory() + " " + ent.GetDescription())
				if cq != "" && !strings.Contains(hay, cq) {
					continue
				}
				shown++
				if cat := cmp.Or(wsCleanLabel(ent.GetCategory()), "General"); cat != lastCat {
					lastCat = cat
					catNodes = append(catNodes, microLabel(th, cat))
				}
				stLbl, stCol := "Available", th.FGSecondary
				if ent.GetInstalled() {
					stLbl, stCol = "Installed", th.Success
				} else if ent.GetProblem() != "" {
					stLbl, stCol = "Unavailable", th.Warning
				}
				metaParts := []string{}
				if ent.GetVersion() != "" {
					metaParts = append(metaParts, "v"+strings.TrimPrefix(ent.GetVersion(), "v"))
				}
				if ent.GetTier() != "" {
					metaParts = append(metaParts, wsCleanLabel(ent.GetTier()))
				}
				if len(ent.GetTools()) > 0 {
					metaParts = append(metaParts, wsPlural(len(ent.GetTools()), "tool", "tools"))
				}
				if len(ent.GetHooks()) > 0 {
					metaParts = append(metaParts, wsPlural(len(ent.GetHooks()), "hook", "hooks"))
				}
				cLines := []m.Node{
					m.HStack(
						m.Text(eTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
						m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						statusTag(th, stLbl, stCol),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				}
				if desc := wsOneLineSummary(ent.GetDescription()); desc != "" {
					cLines = append(cLines, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
				if prob := state.CleanText(cmp.Or(ent.GetProblem(), ent.GetDisclosure())); prob != "" {
					cLines = append(cLines, m.Text(prob, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				}
				if !ent.GetInstalled() {
					catScope := "cat:" + eName
					catBusy := extBusy.has(catScope)
					instDisabled := ent.GetProblem() != "" || catBusy || pendingExtReview != nil
					cLines = append(cLines, m.HStack(
						uiBtnLoading("ws-cat-inst-"+eName, "Install", m.ButtonFlat, m.RolePrimary, instDisabled, extBusy.is(catScope, "install"), func() {
							cli := p.app.Client()
							if cli == nil {
								return
							}
							unlock, ok := extBusy.tryLock(catScope, "install")
							if !ok {
								return
							}
							go func() {
								defer unlock()
								ctx, cancel := context.WithTimeout(p.app.Context(), 2*time.Minute)
								defer cancel()
								svc := extensionsv1connect.NewExtensionServiceClient(cli.Conn())
								rev, err := svc.Inspect(ctx, &extensionsv1.InspectRequest{
									Profile: p.profile,
									Source:  eName,
								})
								if err != nil {
									p.app.Notify("error", eTitle, state.ErrorMessage(err))
									return
								}
								if rev == nil || rev.GetToken() == "" {
									p.app.Notify("error", eTitle, "Extension inspection returned no review token.")
									return
								}
								if rev.GetDangerous() {
									setPendingExtReview(rev)
									return
								}
								resp, err := svc.Install(ctx, &extensionsv1.InstallRequest{
									Profile: p.profile,
									Token:   rev.GetToken(),
								})
								if err != nil {
									p.app.Notify("error", eTitle, state.ErrorMessage(err))
									return
								}
								msg := "Installed " + eTitle + "."
								if resp != nil && resp.GetExtension() != nil && len(resp.GetExtension().GetMissing()) > 0 {
									msg += " Configure required settings: " + strings.Join(resp.GetExtension().GetMissing(), ", ") + "."
								}
								p.app.Notify("success", eTitle, msg)
								reloadCatalog()
								reloadExts()
							}()
						}),
					).Gap(L.GapInline))
				}
				catNodes = append(catNodes, wsKeyed("cat-"+eName, cardBox(L, th, true, cLines...)))
			}
			if !catLoading && catErr == "" && shown == 0 {
				catNodes = append(catNodes, m.Text("No matching extensions", m.NewStyle().FGColor(th.FGSecondary)))
			}
			catChrome := 12
			if win.W > 0 && win.W < wsWide2PaneBreakpoint {
				catChrome = 14
			}
			catEst := 2 + max(1, shown*5+max(0, shown-1)*L.GapBlock)
			catScrolls := wsWillScroll(win.H, catChrome, catEst)
			detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, "Extension Catalog"), extModeBar),
				m.HStack(
					m.Input(m.InputProps{
						ID: "ws-cat-filter", Value: &catFilter, Placeholder: "Filter catalog extensions…",
						Rounded: m.RadiusNone, OnChange: setCatFilter,
						OnKeyDown: wsEscapeKey(func() {
							if catFilter != "" {
								setCatFilter("")
								return
							}
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("ws-cat-scroll")
							} else if appHandle.Blur != nil {
								appHandle.Blur()
							}
						}),
						Style: formInputStyle(th).Grow(1).MinW(0),
					}),
					func() m.Node {
						if catFilter != "" {
							return flushTextBtn("ws-cat-clr", "Clear", th.FGSecondary, func() { setCatFilter("") })
						}
						return nil
					}(),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(1, L.PaneX, 1, L.PaneX)),
				m.Divider(),
				m.ScrollView(m.ScrollViewProps{
					ID: "ws-cat-scroll", Focusable: true,
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, catScrolls, catNodes...)),
			)
		} else {
			// Installed Extensions + Widgets side by side.
			var extNodes []m.Node
			if len(exts) == 0 {
				extNodes = append(extNodes, wsEmptyOrErr(th, extLoading, "Loading extensions…", extErr, extUnimpl,
					"No extensions"))
			}
			for _, item := range exts {
				ex := item
				eName := ex.GetName()
				eTitle := cmp.Or(state.CleanText(ex.GetTitle()), eName)
				exScope := "ext:" + eName
				exBusy := extBusy.has(exScope)
				stLbl, stCol := wsExtStanding(th, ex)
				meta := strings.TrimSpace(fmt.Sprintf("%s %s", ex.GetVersion(), ex.GetRuntime()))
				var eBtns []m.Node
				turnLbl := "Disable"
				turnRole := m.RoleDefault
				if !ex.GetOn() {
					turnLbl = "Enable"
					turnRole = m.RolePrimary
				}
				eBtns = append(eBtns, uiBtnLoading("ws-ex-turn-"+eName, turnLbl, m.ButtonFlat, turnRole, exBusy, extBusy.is(exScope, "turn"), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					unlock, ok := extBusy.tryLock(exScope, "turn")
					if !ok {
						return
					}
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						if _, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Turn(ctx, &extensionsv1.TurnRequest{
							Profile: p.profile, Name: eName, On: !ex.GetOn(),
						}); err != nil {
							p.app.Notify("error", eTitle, state.ErrorMessage(err))
							return
						}
						reloadExts()
					}()
				}))
				if ex.GetRunning() || ex.GetFailed() != "" {
					eBtns = append(eBtns, uiBtnLoading("ws-ex-rst-"+eName, "Restart", m.ButtonFlat, m.RoleDefault, exBusy, extBusy.is(exScope, "restart"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := extBusy.tryLock(exScope, "restart")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
							defer cancel()
							if _, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Restart(ctx, &extensionsv1.RestartRequest{
								Profile: p.profile, Name: eName,
							}); err != nil {
								p.app.Notify("error", eTitle, state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", eTitle, "Restarted.")
							reloadExts()
						}()
					}))
				}
				if sec := ex.GetSettings(); sec != "" && p.openSettings != nil {
					eBtns = append(eBtns, uiBtn("ws-ex-set-"+eName, "Settings", m.ButtonFlat, m.RoleDefault, exBusy, func() {
						p.openSettings(sec, "")
					}))
				}
				if !strings.EqualFold(strings.TrimSpace(ex.GetSource()), "builtin") {
					if eName != "" && confirmRemExt == eName {
						eBtns = append(eBtns,
							uiBtnLoading("ws-ex-remok-"+eName, "Confirm Remove", m.ButtonSolid, m.RoleDanger, exBusy, extBusy.is(exScope, "remove"), func() {
								cli := p.app.Client()
								if cli == nil {
									return
								}
								unlock, ok := extBusy.tryLock(exScope, "remove")
								if !ok {
									return
								}
								go func() {
									defer unlock()
									ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
									defer cancel()
									if _, err := extensionsv1connect.NewExtensionServiceClient(cli.Conn()).Remove(ctx, &extensionsv1.RemoveRequest{
										Profile: p.profile, Name: eName,
									}); err != nil {
										p.app.Notify("error", eTitle, state.ErrorMessage(err))
										return
									}
									setConfirmRemExt("")
									p.app.Notify("success", eTitle, "Extension removed.")
									reloadExts()
									if len(catEntries) > 0 {
										reloadCatalog()
									}
								}()
							}),
							uiBtn("ws-ex-remno-"+eName, "Cancel", m.ButtonFlat, m.RoleDefault, exBusy, func() { setConfirmRemExt("") }),
						)
					} else {
						eBtns = append(eBtns, uiBtn("ws-ex-rem-"+eName, "Remove", m.ButtonFlat, m.RoleDanger, exBusy, func() { setConfirmRemExt(eName) }))
					}
				}

				lines := []m.Node{
					m.HStack(
						m.Text(eTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
						m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						statusTag(th, stLbl, stCol),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				}
				if desc := wsOneLineSummary(ex.GetDescription()); desc != "" {
					lines = append(lines, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
				if len(ex.GetMissing()) > 0 {
					lines = append(lines, m.Text("Missing settings: "+strings.Join(ex.GetMissing(), ", "), m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				}
				if prob := state.CleanText(cmp.Or(ex.GetFailed(), ex.GetProblem())); prob != "" {
					lines = append(lines, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
				}
				lines = append(lines, m.HStack(eBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
				extNodes = append(extNodes, wsKeyed("ex-"+eName, cardBox(L, th, true, lines...)))
			}

			var widNodes []m.Node
			if len(widgets) == 0 {
				widNodes = append(widNodes, m.Text("No widgets", m.NewStyle().FGColor(th.FGSecondary)))
			}
			for _, item := range widgets {
				wid := item
				wKey := wid.GetKey()
				isOpen := openWidKeys[wKey]
				rawID := cmp.Or(state.CleanText(wid.GetSpec().GetId()), wKey)
				wTitle := cmp.Or(wsCleanLabel(rawID), rawID)
				wHdr := []m.Node{
					m.Text(wTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				}
				if isOpen {
					wHdr = append(wHdr,
						statusTag(th, "Open", th.Success),
						uiBtn("ws-wid-focus-"+wKey, "Focus", m.ButtonFlat, m.RolePrimary, false, func() {
							if p.openWidget != nil {
								p.openWidget()
							}
						}),
						uiBtn("ws-wid-close-"+wKey, "Close", m.ButtonFlat, m.RoleDanger, false, func() {
							p.app.CloseWidget(wKey)
						}),
					)
				} else {
					wHdr = append(wHdr,
						statusTag(th, "Widget", th.Primary),
						uiBtn("ws-wid-open-"+wKey, "Open", m.ButtonSolid, m.RolePrimary, false, func() {
							p.app.OpenWidget(wid, "")
							if p.openWidget != nil {
								p.openWidget()
							}
						}),
					)
				}
				wLines := []m.Node{
					m.HStack(wHdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				}
				if help := wsEnsurePeriod(state.CleanText(wid.GetSpec().GetHelp())); help != "" {
					wLines = append(wLines, m.Text(help, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				}
				widNodes = append(widNodes, wsKeyed("wid-"+wKey, cardBox(L, th, true, wLines...)))
			}

			extEst := 2 + max(1, len(exts)*5+max(0, len(exts)-1)*L.GapBlock)
			widEst := 2 + max(1, len(widgets)*4+max(0, len(widgets)-1)*L.GapBlock)
			if win.W > 0 && win.W < wsInnerSplitBreakpoint {
				all := append(extNodes, m.Divider(), sectionHeading(th, fmt.Sprintf("Widgets (%d)", len(widgets)), ""))
				all = append(all, widNodes...)
				extChrome := 8
				if win.W < wsWide2PaneBreakpoint {
					extChrome = 10
				}
				extAllScrolls := wsWillScroll(win.H, extChrome, extEst+widEst+2)
				detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
					paneHeader(L, th, wsPaneTitle(th, "Extensions & Widgets"), extModeBar),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-ext-stack", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, extAllScrolls, all...)),
				)
			} else {
				extLeftScrolls := wsWillScroll(win.H, 8, extEst)
				widRightScrolls := wsWillScroll(win.H, 8, widEst)
				extLeftTitle := fmt.Sprintf("Installed Extensions (%d)", len(exts))
				if win.W > 0 && win.W < wsExtTitleCompactW {
					extLeftTitle = fmt.Sprintf("Extensions (%d)", len(exts))
				}
				detailPane = m.HStack(
					m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
						paneHeader(L, th, wsPaneTitle(th, extLeftTitle), extModeTabs),
						m.ScrollView(m.ScrollViewProps{
							ID: "ws-ext-left", Focusable: true,
							Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
						}, wsPaneWrapScroll(L, extLeftScrolls, extNodes...)),
					),
					m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
						paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Widgets (%d)", len(widgets))), extRefreshBtn),
						m.ScrollView(m.ScrollViewProps{
							ID: "ws-wid-right", Focusable: true,
							Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
						}, wsPaneWrapScroll(L, widRightScrolls, widNodes...)),
					),
				).Style(m.NewStyle().Flex(1).MinW(0).HPct(100).Clip())
			}
		}

	case "hooks_lsp":
		var hookNodes []m.Node
		if hooksResp != nil && hooksResp.GetPending() > 0 {
			hookNodes = append(hookNodes, cardBoxColored(L, th, th.Warning, true,
				m.HStack(
					m.Text(fmt.Sprintf("%s awaiting approval.", wsPlural(int(hooksResp.GetPending()), "hook", "hooks")),
						m.NewStyle().FGColor(th.Warning).Bold().Grow(1).MinW(0)),
					uiBtn("ws-hk-accall", "Approve All", m.ButtonSolid, m.RolePrimary, false, func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						go func() {
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Accept(ctx, &hooksv1.AcceptRequest{Profile: p.profile})
							if err != nil {
								p.app.Notify("error", "Hooks", state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", "Hooks", cmp.Or(state.CleanText(resp.GetSaid()), "Hooks approved."))
							reloadHooksLsp()
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			))
		}
		if hooksCount == 0 {
			hookNodes = append(hookNodes, wsEmptyOrErr(th, hooksLoading, "Loading hooks…", hooksErr, hooksUnimpl,
				"No hooks"))
		}
		for i, item := range hooksResp.GetHooks() {
			hk := item
			ev, cmd := hk.GetEvent(), hk.GetCommand()
			stLbl, stCol := wsHookApproval(th, hk.GetApproval(), hk.GetState(), hk.GetAllowed())
			allowHook := func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				go func() {
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Allow(ctx, &hooksv1.AllowRequest{
						Profile: p.profile, Event: ev, Command: cmd,
					})
					if err != nil {
						p.app.Notify("error", "Hooks", state.ErrorMessage(err))
						return
					}
					wsNotifyHookChange(p.app, "Hooks", resp)
					reloadHooksLsp()
				}()
			}
			var hBtns []m.Node
			if hk.GetChanged() {
				hBtns = append(hBtns, uiBtn(fmt.Sprintf("ws-hk-reap-%d", i), "Re-approve", m.ButtonFlat, m.RolePrimary, false, allowHook))
			}
			if hk.GetAllowed() {
				hBtns = append(hBtns, uiBtn(fmt.Sprintf("ws-hk-rev-%d", i), "Revoke", m.ButtonFlat, m.RoleWarning, false, func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					go func() {
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Revoke(ctx, &hooksv1.RevokeRequest{
							Profile: p.profile, Event: ev, Command: cmd,
						})
						if err != nil {
							p.app.Notify("error", "Hooks", state.ErrorMessage(err))
							return
						}
						wsNotifyHookChange(p.app, "Hooks", resp)
						reloadHooksLsp()
					}()
				}))
			} else if !hk.GetChanged() {
				hBtns = append(hBtns, uiBtn(fmt.Sprintf("ws-hk-alw-%d", i), "Allow", m.ButtonFlat, m.RolePrimary, false, allowHook))
			}
			hBtns = append(hBtns, uiBtn(fmt.Sprintf("ws-hk-tst-%d", i), "Test", m.ButtonFlat, m.RoleDefault, false, func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				go func() {
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).Test(ctx, &hooksv1.TestRequest{
						Profile: p.profile, Event: ev, Command: cmd,
					})
					if err != nil {
						p.app.Notify("error", "Hooks", state.ErrorMessage(err))
						return
					}
					wsNotifyHookTest(p.app, "Hook Test", resp)
				}()
			}))
			hookNodes = append(hookNodes, wsKeyed(fmt.Sprintf("hk-%d-%s", i, ev), cardBox(L, th, true,
				m.HStack(
					m.Text(ev, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, stLbl, stCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(state.CleanText(cmd), m.NewStyle().FGColor(th.FG).Truncate()),
				m.HStack(hBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()),
			)))
		}
		for _, item := range hooksResp.GetFolders() {
			fd := item
			fName := fd.GetName()
			on := !fd.GetOff()
			unreadable := fd.GetApproval() == hooksv1.Approval_APPROVAL_UNREADABLE
			stLbl, stCol := wsHookApproval(th, fd.GetApproval(), fd.GetState(), fd.GetAllowed())
			allowFolder := func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				go func() {
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).AllowFolder(ctx, &hooksv1.FolderRequest{
						Profile: p.profile, Name: fName,
					})
					if err != nil {
						p.app.Notify("error", fName, state.ErrorMessage(err))
						return
					}
					wsNotifyHookChange(p.app, fName, resp)
					reloadHooksLsp()
				}()
			}
			var fBtns []m.Node
			if !unreadable {
				if fd.GetChanged() {
					fBtns = append(fBtns, uiBtn("ws-hkf-reap-"+fName, "Re-approve", m.ButtonFlat, m.RolePrimary, false, allowFolder))
				} else if !fd.GetAllowed() {
					fBtns = append(fBtns, uiBtn("ws-hkf-alw-"+fName, "Allow", m.ButtonFlat, m.RolePrimary, false, allowFolder))
				}
			}
			if fd.GetAllowed() {
				fBtns = append(fBtns, uiBtn("ws-hkf-rev-"+fName, "Revoke", m.ButtonFlat, m.RoleWarning, false, func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					go func() {
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).RevokeFolder(ctx, &hooksv1.FolderRequest{
							Profile: p.profile, Name: fName,
						})
						if err != nil {
							p.app.Notify("error", fName, state.ErrorMessage(err))
							return
						}
						wsNotifyHookChange(p.app, fName, resp)
						reloadHooksLsp()
					}()
				}))
			}
			if !unreadable {
				fBtns = append(fBtns, uiBtn("ws-hkf-tst-"+fName, "Test", m.ButtonFlat, m.RoleDefault, false, func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					go func() {
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).TestFolder(ctx, &hooksv1.TestFolderRequest{
							Profile: p.profile, Name: fName,
						})
						if err != nil {
							p.app.Notify("error", fName, state.ErrorMessage(err))
							return
						}
						wsNotifyHookTest(p.app, fName, resp)
					}()
				}))
			}
			fLines := []m.Node{
				m.HStack(
					toggleChipSelected("ws-hkf-sw-"+fName, on, false, unreadable, func(next bool) {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						go func() {
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).SwitchFolder(ctx, &hooksv1.SwitchFolderRequest{
								Profile: p.profile, Name: fName, On: next,
							})
							if err != nil {
								p.app.Notify("error", fName, state.ErrorMessage(err))
								return
							}
							wsNotifyHookChange(p.app, fName, resp)
							reloadHooksLsp()
						}()
					}),
					m.Text(cmp.Or(state.CleanText(fd.GetTitle()), fName), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, stLbl, stCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(cmp.Or(wsShortHomePath(state.CleanText(fd.GetPath())), strings.Join(fd.GetEvents(), ", ")), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
			if prob := state.CleanText(fd.GetProblem()); prob != "" {
				fLines = append(fLines, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			if len(fBtns) > 0 {
				fLines = append(fLines, m.HStack(fBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
			}
			hookNodes = append(hookNodes, wsKeyed("hkf-"+fName, cardBox(L, th, true, fLines...)))
		}
		for _, item := range hooksResp.GetWebhooks() {
			wh := item
			key := wh.GetKey()
			whCol := wsStateColor(th, wh.GetState())
			if wh.GetPaused() {
				whCol = th.Warning
			} else if wh.GetSigned() && whCol == th.FGSecondary {
				whCol = th.Success
			}
			whLines := []m.Node{
				m.HStack(
					m.Text(cmp.Or(state.CleanText(wh.GetLabel()), wh.GetUrl()), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, cmp.Or(wsCleanLabel(wh.GetState()), "Active"), whCol),
					uiBtn("ws-hkw-tst-"+key, "Test", m.ButtonFlat, m.RoleDefault, false, func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						go func() {
							ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
							defer cancel()
							resp, err := hooksv1connect.NewHooksServiceClient(cli.Conn()).TestWebhook(ctx, &hooksv1.TestWebhookRequest{
								Profile: p.profile, Key: key,
							})
							if err != nil {
								p.app.Notify("error", "Hook Webhook", state.ErrorMessage(err))
								return
							}
							said := state.CleanText(resp.GetSaid())
							switch {
							case resp.GetPaused():
								p.app.Notify("warning", "Hook Webhook", cmp.Or(said, "Webhook is paused."))
							case !resp.GetOk():
								msg := said
								if st := resp.GetStatus(); st > 0 {
									msg = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", st, said))
								}
								p.app.Notify("error", "Hook Webhook", cmp.Or(msg, "Webhook test failed."))
							default:
								msg := said
								if st := resp.GetStatus(); st > 0 {
									msg = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", st, said))
								}
								p.app.Notify("success", "Hook Webhook", cmp.Or(msg, "Webhook test succeeded."))
							}
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(strings.Join(wh.GetEvents(), ", "), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
			if pausedBy := state.CleanText(wh.GetPausedBy()); pausedBy != "" {
				whLines = append(whLines, m.Text(pausedBy, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
			hookNodes = append(hookNodes, wsKeyed("hkw-"+key, cardBox(L, th, true, whLines...)))
		}

		// LSP servers & active clients.
		var lspNodes []m.Node
		if lspResp == nil {
			lspNodes = append(lspNodes, wsEmptyOrErr(th, lspLoading, "Loading language servers…", lspErr, lspUnimpl,
				"No language servers"))
		} else {
			clients := lspResp.GetClients()
			disabledSet := make(map[string]bool, len(lspResp.GetDisabled()))
			for _, d := range lspResp.GetDisabled() {
				disabledSet[d] = true
			}
			var lspTopBtns []m.Node
			if len(clients) > 0 {
				lspTopBtns = append(lspTopBtns, uiBtn("ws-lsp-stop", "Stop All", m.ButtonFlat, m.RoleDanger, false, func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					go func() {
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := lspv1connect.NewLspServiceClient(cli.Conn()).Stop(ctx, &lspv1.StopRequest{Profile: p.profile})
						if err != nil {
							p.app.Notify("error", "LSP", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "LSP", fmt.Sprintf("Stopped %s.", wsPlural(int(resp.GetStopped()), "server", "servers")))
						reloadHooksLsp()
					}()
				}))
			}
			if len(lspResp.GetUntrustedSkipped()) > 0 {
				lspTopBtns = append(lspTopBtns, uiBtn("ws-lsp-trust", "Trust Skipped", m.ButtonFlat, m.RolePrimary, false, func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					go func() {
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						if _, err := lspv1connect.NewLspServiceClient(cli.Conn()).Trust(ctx, &lspv1.TrustRequest{Profile: p.profile}); err != nil {
							p.app.Notify("error", "LSP", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "LSP", "Trusted skipped folders.")
						reloadHooksLsp()
					}()
				}))
			}
			chkLbl := "Checking off"
			chkCol := th.FGSecondary
			chkGlyph := "◦"
			if lspResp.GetChecking() {
				chkLbl = "Checking on"
				chkCol = th.Success
				chkGlyph = "●"
			}
			lspNodes = append(lspNodes, m.HStack(
				statusDot(th, chkGlyph, chkLbl, chkCol, th.FG, m.Color{}),
				m.Text(fmt.Sprintf("%s running", wsPlural(len(clients), "client", "clients")), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				m.HStack(lspTopBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))

			if len(clients) > 0 {
				lspNodes = append(lspNodes, microLabel(th, fmt.Sprintf("Active clients (%d)", len(clients))))
				for i, cl := range clients {
					cCol := wsStateColor(th, cl.GetState())
					if cl.GetState() == "" && cl.GetRunning() {
						cCol = th.Success
					}
					cGlyph := "●"
					if cCol == th.FGSecondary {
						cGlyph = "◦"
					}
					lspNodes = append(lspNodes, m.HStack(
						statusDot(th, cGlyph, cl.GetServer(), cCol, th.FGHighlight, m.Color{}),
						m.Text(wsShortHomePath(state.CleanText(cl.GetRoot())), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
						statusTag(th, cmp.Or(wsCleanLabel(cl.GetState()), "Active"), cCol),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("lspc-%d-%s", i, cl.GetServer())))
				}
			}

			servers := lspResp.GetServers()
			if len(servers) > 0 {
				srvRows := []m.Node{microLabel(th, fmt.Sprintf("Language servers (%d)", len(servers)))}
				for _, item := range servers {
					sv := item
					sid := sv.GetId()
					standsInFor := sv.GetStandsInFor()
					blockedByPrimary := !disabledSet[sid] && standsInFor != "" && disabledSet[standsInFor]
					on := !disabledSet[sid] && !blockedByPrimary && !strings.EqualFold(sv.GetState(), "off")
					stLbl := cmp.Or(wsCleanLabel(sv.GetState()), "Idle")
					stCol := wsStateColor(th, stLbl)
					if blockedByPrimary {
						stLbl = "Blocked"
						stCol = th.FGSecondary
					} else if len(sv.GetRunning()) > 0 {
						stLbl = "Running"
						stCol = wsStateColor(th, stLbl)
					}
					lspScope := "lsp:" + sid
					extList := strings.Join(sv.GetExtensions(), " ")
					srvRows = append(srvRows, m.HStack(
						toggleChipSelected("ws-lsp-tog-"+sid, on, false, blockedByPrimary || extBusy.has(lspScope), func(next bool) {
							cli := p.app.Client()
							if cli == nil {
								return
							}
							unlock, ok := extBusy.tryLock(lspScope, "turn")
							if !ok {
								return
							}
							go func() {
								defer unlock()
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								if _, err := lspv1connect.NewLspServiceClient(cli.Conn()).Turn(ctx, &lspv1.TurnRequest{
									Profile: p.profile, Server: sid, On: next,
								}); err != nil {
									p.app.Notify("error", sid, state.ErrorMessage(err))
									return
								}
								reloadHooksLsp()
							}()
						}),
						m.Text(sid, m.NewStyle().W(L.StatusLabelW).Fixed().FGColor(th.FGHighlight).Bold().NoWrapText().Truncate()),
						m.Text(cmp.Or(extList, state.CleanText(sv.GetDescription())), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
						m.Text(stLbl, m.NewStyle().FGColor(stCol).Bold().MaxW(wsLspStatusMaxW).Fixed().NoWrapText().Truncate()),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("lsps-"+sid))
				}
				lspNodes = append(lspNodes, m.Divider(), m.VStack(srvRows...).Gap(0).Style(m.NewStyle().WPct(100)))
			}
		}

		hookEst := 2
		if hooksResp != nil && hooksResp.GetPending() > 0 {
			hookEst += 4
		}
		if hooksCount == 0 {
			hookEst++
		} else {
			hookEst += hooksCount*5 + max(0, hooksCount-1)*L.GapBlock
		}
		lspEst := 2
		if lspResp == nil {
			lspEst++
		} else {
			lspEst++
			if n := len(lspResp.GetClients()); n > 0 {
				lspEst += 1 + n*(1+L.GapBlock)
			}
			if n := len(lspResp.GetServers()); n > 0 {
				lspEst += 2 + L.GapBlock*2 + n
			}
		}
		if win.W > 0 && win.W < wsInnerSplitBreakpoint {
			all := append([]m.Node{sectionHeading(th, fmt.Sprintf("Hooks (%d)", hooksCount), "")}, hookNodes...)
			all = append(all, m.Divider(), sectionHeading(th, "Language Servers", ""))
			all = append(all, lspNodes...)
			hlChrome := 8
			if win.W < wsWide2PaneBreakpoint {
				hlChrome = 10
			}
			hlAllScrolls := wsWillScroll(win.H, hlChrome, hookEst+lspEst+3)
			detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, "Hooks & Language Servers"), refreshBtn("ws-hl-ref", "Refresh", reloadHooksLsp)),
				m.ScrollView(m.ScrollViewProps{
					ID: "ws-hl-scroll", Focusable: true,
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, hlAllScrolls, all...)),
			)
		} else {
			hookScrolls := wsWillScroll(win.H, 8, hookEst)
			lspScrolls := wsWillScroll(win.H, 8, lspEst)
			detailPane = m.HStack(
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
					paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Hooks & Folders (%d)", hooksCount)), nil),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-hooks-left", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, hookScrolls, hookNodes...)),
				),
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
					paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("Language Servers (%d)", lspCount)), refreshBtn("ws-hl-ref", "Refresh", reloadHooksLsp)),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-lsp-right", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, lspScrolls, lspNodes...)),
				),
			).Style(m.NewStyle().Flex(1).MinW(0).HPct(100).Clip())
		}

	default:
		// MCP Servers (default extensions section).
		openMcpBrowserLink := func(link string) {
			if strings.TrimSpace(link) == "" {
				return
			}
			go func() {
				ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
				defer cancel()
				_, _ = icebath.OpenAction(ctx, &slashv1.UiAction{
					Kind:     slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION,
					Target:   icebath.ActionOpen,
					Argument: link,
				}, nil)
			}()
		}

		cancelMcpLogin := func() {
			mcpLoginSeqRef.Current.Add(1)
			loginID := mcpLogin.LoginID
			if cancel := mcpLoginCancelRef.Current; cancel != nil {
				cancel()
				mcpLoginCancelRef.Current = nil
			}
			setMcpLogin(wsMcpLoginState{})
			setMcpLoginPaste("")
			if loginID != "" {
				if cli := p.app.Client(); cli != nil {
					go func() {
						ctx, cancel := context.WithTimeout(p.app.Context(), 8*time.Second)
						defer cancel()
						_, _ = mcpv1connect.NewMcpServiceClient(cli.Conn()).CancelLogin(ctx, &mcpv1.CancelLoginRequest{
							Profile: p.profile,
							Id:      loginID,
						})
					}()
				}
			}
		}

		startMcpLogin := func(serverName string) {
			cli := p.app.Client()
			if cli == nil || serverName == "" || mcpLogin.Open {
				return
			}
			unlock, ok := extBusy.tryLock("mcp:login", serverName)
			if !ok {
				return
			}
			seq := mcpLoginSeqRef.Current.Add(1)
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Minute)
			mcpLoginCancelRef.Current = cancel
			setMcpLoginPaste("")
			setMcpLogin(wsMcpLoginState{
				Open:   true,
				Server: serverName,
				Status: "Starting OAuth sign-in…",
			})
			go func() {
				defer unlock()
				defer cancel()
				stream, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Login(ctx, &mcpv1.LoginRequest{
					Profile: p.profile,
					Name:    serverName,
				})
				if err != nil {
					if mcpLoginSeqRef.Current.Load() == seq {
						setMcpLogin(wsMcpLoginState{
							Open:   true,
							Server: serverName,
							Err:    state.ErrorMessage(err),
							Done:   true,
						})
					}
					p.app.Notify("error", serverName, state.ErrorMessage(err))
					return
				}
				defer stream.Close()
				cur := wsMcpLoginState{
					Open:   true,
					Server: serverName,
					Status: "Waiting for authorization…",
				}
				openedLink := false
				for {
					ev, rerr := stream.Receive()
					if mcpLoginSeqRef.Current.Load() != seq {
						return
					}
					if rerr != nil {
						if errors.Is(rerr, io.EOF) {
							break
						}
						if errors.Is(rerr, context.Canceled) {
							return
						}
						cur.Err = state.ErrorMessage(rerr)
						cur.Done = true
						setMcpLogin(cur)
						p.app.Notify("error", serverName, cur.Err)
						return
					}
					if ev.GetId() != "" {
						cur.LoginID = ev.GetId()
					}
					if ev.GetLink() != "" {
						cur.Link = ev.GetLink()
						cur.Status = "Finish sign-in in your browser, or paste the callback URL below."
						if !openedLink {
							openedLink = true
							openMcpBrowserLink(cur.Link)
						}
					}
					if ev.GetCode() != "" {
						cur.Code = ev.GetCode()
					}
					if ev.GetRedirect() != "" {
						cur.Redirect = ev.GetRedirect()
					}
					if ev.GetNote() != "" {
						cur.Note = state.CleanText(ev.GetNote())
					}
					if ev.GetDone() {
						cur.Done = true
						if errTxt := state.CleanText(ev.GetError()); errTxt != "" {
							cur.Err = errTxt
							setMcpLogin(cur)
							p.app.Notify("error", serverName, errTxt)
							return
						}
						mcpLoginCancelRef.Current = nil
						setMcpLogin(wsMcpLoginState{})
						setMcpLoginPaste("")
						if disc := state.CleanText(ev.GetDiscoveryError()); disc != "" {
							p.app.Notify("warning", serverName, "Signed in, but tool discovery failed: "+disc)
						} else if ev.GetTools() > 0 {
							p.app.Notify("success", serverName, fmt.Sprintf("Signed in (%s available).", wsPlural(int(ev.GetTools()), "tool", "tools")))
						} else {
							p.app.Notify("success", serverName, "Signed in to "+serverName+".")
						}
						reloadMcp()
						if selMcpRef.Current == serverName {
							probeMcp(serverName)
						}
						return
					}
					setMcpLogin(cur)
				}
			}()
		}

		submitMcpCallback := func() {
			cli := p.app.Client()
			pasted := strings.TrimSpace(mcpLoginPaste)
			loginID := mcpLogin.LoginID
			if cli == nil || loginID == "" || pasted == "" {
				return
			}
			unlock, ok := extBusy.tryLock("mcp:callback", loginID)
			if !ok {
				return
			}
			go func() {
				defer unlock()
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				if _, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Callback(ctx, &mcpv1.CallbackRequest{
					Profile: p.profile,
					Id:      loginID,
					Pasted:  pasted,
				}); err != nil {
					p.app.Notify("error", cmp.Or(mcpLogin.Server, "MCP"), state.ErrorMessage(err))
					return
				}
				setMcpLoginPaste("")
			}()
		}

		if mcpLogin.Open {
			cbBusy := extBusy.has("mcp:callback")
			var loginLines []m.Node
			if mcpLogin.Err != "" {
				loginLines = append(loginLines, m.Text(mcpLogin.Err, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			} else if mcpLogin.Link == "" {
				loginLines = append(loginLines, m.Spinner(m.SpinnerProps{Label: cmp.Or(mcpLogin.Status, "Starting sign-in…")}))
			} else {
				loginLines = append(loginLines, m.Text(mcpLogin.Status, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			}
			if mcpLogin.Code != "" {
				loginLines = append(loginLines, m.HStack(
					m.Text("Device code:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
					m.Text(mcpLogin.Code, m.NewStyle().FGColor(th.Primary).Bold().NoWrapText()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
			}
			if mcpLogin.Link != "" {
				linkURL := mcpLogin.Link
				loginLines = append(loginLines,
					m.Text(linkURL, m.NewStyle().FGColor(th.FGHighlight).WrapMode(m.WrapChar)),
					m.HStack(
						uiBtn("ws-mcp-login-open", "Open Browser", m.ButtonFlat, m.RolePrimary, false, func() {
							openMcpBrowserLink(linkURL)
						}),
					).Gap(L.GapInline),
				)
			}
			if mcpLogin.Note != "" {
				loginLines = append(loginLines, m.Text(mcpLogin.Note, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			}
			if mcpLogin.LoginID != "" && !mcpLogin.Done {
				loginLines = append(loginLines,
					m.Divider(),
					m.HStack(
						m.Input(m.InputProps{
							ID:          "ws-mcp-login-paste",
							Value:       &mcpLoginPaste,
							Placeholder: "Paste callback URL if browser cannot reach loopback…",
							Rounded:     m.RadiusNone,
							OnChange:    setMcpLoginPaste,
							OnSubmit:    func(string) { submitMcpCallback() },
							Style:       formInputStyle(th).Grow(1).MinW(0),
						}),
						uiBtnLoading("ws-mcp-login-send", "Submit", m.ButtonSolid, m.RolePrimary, cbBusy || strings.TrimSpace(mcpLoginPaste) == "", cbBusy, submitMcpCallback),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				)
			}
			closeLbl := "Cancel"
			if mcpLogin.Done {
				closeLbl = "Close"
			}
			loginFooter := m.HStack(
				uiBtn("ws-mcp-login-cancel", closeLbl, m.ButtonFlat, m.RoleDefault, false, cancelMcpLogin),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
			extModal = uiModal(true, "Sign in to "+mcpLogin.Server, "MCP server OAuth authentication", L.DialogAuthW, win.W, win.H, loginFooter, cancelMcpLogin, loginLines...)
		}

		reconnectAllMcp := func() {
			cli := p.app.Client()
			if cli == nil {
				return
			}
			unlock, ok := extBusy.tryLock("mcp:reconnect", "all")
			if !ok {
				return
			}
			go func() {
				defer unlock()
				ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
				defer cancel()
				resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Reload(ctx, &mcpv1.ReloadRequest{Profile: p.profile})
				if err != nil {
					p.app.Notify("error", "MCP", state.ErrorMessage(err))
					return
				}
				p.app.Notify("success", "MCP", cmp.Or(state.CleanText(resp.GetMessage()), "MCP servers reconnected."))
				reloadMcp()
				if curSel := selMcpRef.Current; curSel != "" {
					probeMcp(curSel)
				}
			}()
		}

		var mcpNodes []m.Node
		if len(mcpServers) == 0 {
			mcpNodes = append(mcpNodes, wsEmptyOrErr(th, mcpLoading, "Loading MCP servers…", mcpErr, mcpUnimpl,
				"No MCP servers"))
		}
		for _, item := range mcpServers {
			srv := item
			name := srv.GetName()
			selected := selMcp == name
			mcpEnScope := "mcp:en:" + name
			dotCol := wsStateColor(th, srv.GetState())
			if srv.GetError() != "" {
				dotCol = th.Error
			}
			stLbl := cmp.Or(wsCleanLabel(srv.GetState()), "Idle")
			meta := fmt.Sprintf("%s · %s", wsPlural(int(srv.GetTools()), "tool", "tools"), cmp.Or(srv.GetTransport(), "stdio"))
			if srv.GetNeedsAuth() {
				meta += " · Sign-in required"
			} else if srv.GetOauth() && srv.GetSignedIn() {
				meta += " · Signed in"
			}

			lines := []m.Node{
				m.HStack(
					toggleChipSelected("ws-mcp-en-"+name, srv.GetEnabled(), false, extBusy.has(mcpEnScope), func(next bool) {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := extBusy.tryLock(mcpEnScope, "toggle")
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							if _, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).Enable(ctx, &mcpv1.EnableRequest{
								Profile: p.profile, Name: name, Enabled: next,
							}); err != nil {
								p.app.Notify("error", name, state.ErrorMessage(err))
								return
							}
							reloadMcp()
						}()
					}),
					m.Text(name, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusDot(th, func() string {
						if !srv.GetEnabled() || dotCol == th.FGSecondary {
							return "◦"
						}
						return "●"
					}(), stLbl, dotCol, dotCol, m.Color{}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			}
			if errTxt := state.CleanText(srv.GetError()); errTxt != "" {
				lines = append(lines, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			mcpCardActs := []m.Node{
				uiBtn("ws-mcp-tools-"+name, "Tools", m.ButtonText, m.RolePrimary, false, func() {
					selMcpRef.Current = name
					setSelMcp(name)
					setMcpProbe(nil)
					probeMcp(name)
				}),
			}
			if srv.GetNeedsAuth() {
				mcpCardActs = append(mcpCardActs, uiBtnLoading("ws-mcp-signin-"+name, "Sign In", m.ButtonFlat, m.RolePrimary, mcpLogin.Open || extBusy.has("mcp:login"), mcpLogin.Open && mcpLogin.Server == name, func() {
					startMcpLogin(name)
				}))
			}
			lines = append(lines, m.HStack(mcpCardActs...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter)))
			bCol := th.Border
			if selected {
				bCol = th.Primary
			}
			mcpNodes = append(mcpNodes, wsKeyed("mcp-"+name, cardBoxColored(L, th, bCol, true, lines...)))
		}

		// Right half: probed tools list with live toggle switches.
		mcpTools := mcpProbe.GetTools()
		var toolNodes []m.Node
		if selMcp == "" {
			emptyToolMsg := "Select a server"
			if len(mcpServers) == 0 {
				emptyToolMsg = "No tools"
			}
			toolNodes = append(toolNodes, m.Text(emptyToolMsg, m.NewStyle().FGColor(th.FGSecondary)))
		} else if mcpProbeLoading && mcpProbe == nil {
			toolNodes = append(toolNodes, m.Spinner(m.SpinnerProps{Label: "Probing " + selMcp + "…"}))
		} else if mcpProbe != nil {
			if errTxt := state.CleanText(mcpProbe.GetError()); errTxt != "" {
				toolNodes = append(toolNodes, m.Text(errTxt, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			if nxt := state.CleanText(mcpProbe.GetNextStep()); nxt != "" {
				toolNodes = append(toolNodes, m.Text(nxt, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
			if len(mcpTools) == 0 && mcpProbe.GetError() == "" {
				toolNodes = append(toolNodes, m.Text("No tools", m.NewStyle().FGColor(th.FGSecondary)))
			}
			for _, item := range mcpTools {
				tl := item
				tName := tl.GetName()
				tOn := tl.GetEnabled()
				toolScope := "mcpt:" + selMcp + ":" + tName
				toolNodes = append(toolNodes, m.HStack(
					toggleChipSelected("ws-mcpt-"+selMcp+"-"+tName, tOn, false, extBusy.has(toolScope), func(next bool) {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := extBusy.tryLock(toolScope, "toggle")
						if !ok {
							return
						}
						curMcp := selMcp
						prevProbe := mcpProbe
						seq := mcpSeqRef.Current.Add(1)
						if mcpProbeLoading {
							setMcpProbeLoading(false)
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := mcpv1connect.NewMcpServiceClient(cli.Conn()).SetTools(ctx, &mcpv1.SetToolsRequest{
								Profile: p.profile,
								Name:    curMcp,
								Tools:   map[string]bool{tName: next},
							})
							if err != nil {
								p.app.Notify("error", curMcp, state.ErrorMessage(err))
								return
							}
							if resp != nil && prevProbe != nil && mcpSeqRef.Current.Load() == seq {
								if cloned, ok := proto.Clone(prevProbe).(*mcpv1.ProbeResponse); ok {
									cloned.Tools = resp.GetTools()
									setMcpProbe(cloned)
								}
							}
							reloadMcp()
						}()
					}),
					m.Text(tName, m.NewStyle().W(wsMcpToolNameColW).Fixed().FGColor(th.FGHighlight).Bold().NoWrapText().Truncate()),
					m.Text(wsOneLineSummary(tl.GetDescription()), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("mcpt-"+tName))
			}
		}

		mcpInnerW := 0
		if win.W > 0 {
			paneW := win.W
			if win.W >= wsWide2PaneBreakpoint {
				paneW -= L.ListColW
			}
			if win.W >= wsInnerSplitBreakpoint {
				paneW /= 2
			}
			mcpInnerW = max(0, paneW-2*L.PaneX)
		}
		reconnectLbl := "Reconnect All"
		if mcpInnerW > 0 && mcpInnerW < wsCompactInnerPaneW {
			reconnectLbl = "Reconnect"
		}
		reconnectBusy := extBusy.has("mcp:reconnect")
		var mcpLeading []m.Node
		if len(mcpServers) > 0 {
			mcpLeading = append(mcpLeading, uiBtnLoading("ws-mcp-rec-all", reconnectLbl, m.ButtonText, m.RolePrimary, reconnectBusy, reconnectBusy, reconnectAllMcp))
		}
		if p.openSettings != nil {
			if len(mcpServers) == 0 {
				mcpLeading = append(mcpLeading, uiBtn("ws-mcp-cfg", "Configure", m.ButtonSolid, m.RolePrimary, false, func() {
					p.openSettings("tools.mcp", "")
				}))
			} else {
				mcpLeading = append(mcpLeading, flushTextBtn("ws-mcp-cfg", "Configure", th.FGSecondary, func() {
					p.openSettings("tools.mcp", "")
				}))
			}
		}
		mcpHdrRight := wsHeaderWithRefresh(L, th,
			refreshBtn("ws-mcp-ref", "Refresh", reloadMcp),
			mcpLeading...,
		)

		toolsTitle := fmt.Sprintf("MCP Tools (%d)", len(mcpTools))
		if selMcp != "" {
			if mcpProbe != nil {
				toolsTitle = fmt.Sprintf("MCP Tools: %s (%d)", selMcp, len(mcpTools))
			} else {
				toolsTitle = "MCP Tools: " + selMcp
			}
		}
		mcpEst := 2
		if len(mcpServers) == 0 {
			mcpEst += 1
		} else {
			mcpEst += len(mcpServers)*5 + max(0, len(mcpServers)-1)*L.GapBlock
		}
		toolEst := 2
		if len(mcpTools) == 0 {
			toolEst += 1
		} else {
			toolEst += len(mcpTools) * (1 + L.GapBlock)
		}
		if win.W > 0 && win.W < wsInnerSplitBreakpoint {
			all := append(mcpNodes, m.Divider(), sectionHeading(th, toolsTitle, ""))
			all = append(all, toolNodes...)
			mcpChrome := 8
			if win.W < wsWide2PaneBreakpoint {
				mcpChrome = 10
			}
			mcpAllScrolls := wsWillScroll(win.H, mcpChrome, mcpEst+toolEst+2)
			detailPane = m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
				paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("MCP Servers (%d)", len(mcpServers))), mcpHdrRight),
				m.ScrollView(m.ScrollViewProps{
					ID: "ws-mcp-scroll", Focusable: true,
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
				}, wsPaneWrapScroll(L, mcpAllScrolls, all...)),
			)
		} else {
			mcpLeftScrolls := wsWillScroll(win.H, 8, mcpEst)
			mcpRightScrolls := wsWillScroll(win.H, 8, toolEst)
			detailPane = m.HStack(
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)},
					paneHeader(L, th, wsPaneTitle(th, fmt.Sprintf("MCP Servers (%d)", len(mcpServers))), mcpHdrRight),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-mcp-left", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, mcpLeftScrolls, mcpNodes...)),
				),
				m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
					paneHeader(L, th, wsPaneTitle(th, toolsTitle), nil),
					m.ScrollView(m.ScrollViewProps{
						ID: "ws-mcp-right", Focusable: true,
						Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
					}, wsPaneWrapScroll(L, mcpRightScrolls, toolNodes...)),
				),
			).Style(m.NewStyle().Flex(1).MinW(0).HPct(100).Clip())
		}
	}

	if narrowExt {
		var tabs []subTab
		for _, it := range navItems {
			tabs = append(tabs, subTab{ID: it.ID, Label: cmp.Or(it.ShortLabel, it.Label), Badge: "(" + it.Count + ")"})
		}
		narrowChildren := []m.Node{
			wsSectionBar(L, th, "ws-ext-sec", section, tabs, func(next string) {
				if next == "skills" {
					if section == "skills" && appHandle.SetFocus != nil && len(skills) > 0 {
						appHandle.SetFocus("ws-skills-list")
					} else {
						needSkillFocusRef.Current = true
					}
				}
				switchExtSection(next)
			}),
			detailPane,
		}
		if extModal != nil {
			narrowChildren = append(narrowChildren, extModal)
		}
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()}, narrowChildren...)
	}

	leftRail := m.Box(m.Props{Style: L.listColStyle(th)},
		paneHeader(L, th, wsPaneTitle(th, "Extensions"), refreshBtn("ws-ext-allref", "Refresh All", reloadAll)),
		wsRenderMasterNav(L, th, "ws-ext-nav", navItems, section, switchExtSection),
		m.Divider(),
		m.VStack(
			microLabel(th, "Summary"),
			m.VStack(
				wsSummaryRow(L, th, "MCP connected", func() string {
					if len(mcpServers) == 0 {
						return "None"
					}
					return fmt.Sprintf("%d/%d", connMcp, len(mcpServers))
				}(), func() m.Color {
					switch {
					case len(mcpServers) == 0:
						return th.FGSecondary
					case connMcp == len(mcpServers):
						return th.Success
					case connMcp > 0:
						return th.Warning
					default:
						return th.Error
					}
				}()),
				wsSummaryRow(L, th, "Skills enabled", fmt.Sprintf("%d/%d", onSkills, len(skills)), func() m.Color {
					if onSkills > 0 {
						return th.FG
					}
					return th.FGSecondary
				}()),
				wsSummaryRow(L, th, "Widgets", strconv.Itoa(len(widgets)), func() m.Color {
					if len(widgets) > 0 {
						return th.FG
					}
					return th.FGSecondary
				}()),
				wsSummaryRow(L, th, "LSP clients", strconv.Itoa(len(lspResp.GetClients())), func() m.Color {
					if len(lspResp.GetClients()) > 0 {
						return th.FG
					}
					return th.FGSecondary
				}()),
			).Gap(0).Style(m.NewStyle().WPct(100)),
		).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(1, L.PaneX, 1, L.PaneX)),
	)

	wideExtChildren := []m.Node{leftRail, detailPane}
	if extModal != nil {
		wideExtChildren = append(wideExtChildren, extModal)
	}
	return m.HStack(wideExtChildren...).Style(m.NewStyle().WPct(100).HPct(100).Clip())
})

func wsNotifyHookChange(app *state.App, title string, resp *hooksv1.ChangeResponse) {
	if resp == nil {
		return
	}
	said := state.CleanText(resp.GetSaid())
	if resp.GetRuns() || resp.GetUnsaved() {
		fallback := "Hook setting updated with warnings."
		if resp.GetRuns() {
			fallback = "Hook still runs because automatic approval is enabled."
		} else if resp.GetUnsaved() {
			fallback = "Approval applies only until restart because the allowlist could not be saved."
		}
		app.Notify("warning", title, cmp.Or(said, fallback))
	} else if said != "" {
		app.Notify("success", title, said)
	}
}

func wsNotifyHookTest(app *state.App, title string, resp *hooksv1.TestResponse) {
	runs := resp.GetRuns()
	if len(runs) == 0 {
		app.Notify("warning", title, "No hooks ran.")
		return
	}
	var ran, skipped, failed int
	var firstFail, firstSkip string
	for _, t := range runs {
		if sk := state.CleanText(t.GetSkipped()); sk != "" {
			skipped++
			if firstSkip == "" {
				firstSkip = sk
			}
			continue
		}
		ran++
		r := t.GetRun()
		if r == nil {
			continue
		}
		switch {
		case r.GetError() != "":
			failed++
			if firstFail == "" {
				firstFail = state.CleanText(r.GetError())
			}
		case r.GetTimedOut():
			failed++
			if firstFail == "" {
				firstFail = "Hook timed out."
			}
		case r.GetExited() && r.GetExitCode() != 0:
			failed++
			if firstFail == "" {
				msg := fmt.Sprintf("Exited with code %d", r.GetExitCode())
				if se := wsOneLineSummary(r.GetStderr()); se != "" {
					msg += ": " + se
				}
				firstFail = msg
			}
		}
	}
	switch {
	case failed > 0:
		msg := fmt.Sprintf("%d/%d failed: %s", failed, ran, firstFail)
		if ran == 1 {
			msg = firstFail
		}
		app.Notify("error", title, msg)
	case ran == 0 && skipped > 0:
		app.Notify("warning", title, "Skipped: "+firstSkip)
	case skipped > 0:
		app.Notify("warning", title, fmt.Sprintf("Ran %s (%d skipped: %s).", wsPlural(ran, "hook", "hooks"), skipped, firstSkip))
	default:
		app.Notify("success", title, fmt.Sprintf("Ran %s successfully.", wsPlural(ran, "hook", "hooks")))
	}
}

func wsHookApproval(th m.Theme, ap hooksv1.Approval, fallbackState string, allowed bool) (string, m.Color) {
	switch ap {
	case hooksv1.Approval_APPROVAL_ALLOWED:
		return "Allowed", th.Success
	case hooksv1.Approval_APPROVAL_AUTOMATIC:
		return "Auto", th.Success
	case hooksv1.Approval_APPROVAL_NOT_ALLOWED:
		return "Pending", th.Warning
	case hooksv1.Approval_APPROVAL_CHANGED:
		return "Changed", th.Warning
	case hooksv1.Approval_APPROVAL_OFF:
		return "Off", th.FGSecondary
	case hooksv1.Approval_APPROVAL_UNREADABLE:
		return "Unreadable", th.Error
	default:
		lbl := wsCleanLabel(fallbackState)
		if lbl == "" {
			if allowed {
				return "Allowed", th.Success
			}
			return "Pending", th.Warning
		}
		return lbl, wsStateColor(th, lbl)
	}
}

func wsExtStanding(th m.Theme, ex *extensionsv1.Extension) (string, m.Color) {
	lbl := state.CleanText(ex.GetStandingLabel())
	switch ex.GetSeverity() {
	case extensionsv1.Severity_SEVERITY_FINE:
		return cmp.Or(lbl, "Running"), th.Success
	case extensionsv1.Severity_SEVERITY_HEED:
		return cmp.Or(lbl, "Needs setup"), th.Warning
	case extensionsv1.Severity_SEVERITY_BROKEN:
		return cmp.Or(lbl, "Broken"), th.Error
	default:
		if ex.GetOn() {
			return cmp.Or(lbl, "On"), th.Success
		}
		return cmp.Or(lbl, "Off"), th.FGSecondary
	}
}

// =============================================================================
// Sub-tab 4: Projects & Media (Projects, Worktrees, Memory, Browser, Generate)
// =============================================================================

var wsProjectsComp = m.Component(func(c *m.Ctx, p wsSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	L := p.layout

	activeSess := m.UseStore(c, p.app.Active)
	pmBusy := useWsBusy(c)

	// Projects & worktrees state.
	projList, setProjList := m.UseState(c, (*projectsv1.ListResponse)(nil))
	projTree, setProjTree := m.UseState(c, (*projectsv1.TreeResponse)(nil))
	projLoading, setProjLoading := m.UseState(c, false)
	projErr, setProjErr := m.UseState(c, "")
	projUnimpl, setProjUnimpl := m.UseState(c, false)

	cwd := ""
	if wd, err := os.Getwd(); err == nil {
		cwd = wd
	}
	wtDir, setWtDir := m.UseState(c, "")
	wtDirRef := m.UseRef(c, "")
	wtManualDirRef := m.UseRef(c, false)
	wtLastProfileRef := m.UseRef(c, p.profile)
	wtAudit, setWtAudit := m.UseState(c, (*worktreesv1.AuditResponse)(nil))
	wtList, setWtList := m.UseState(c, (*worktreesv1.ListResponse)(nil))
	wtOwned, setWtOwned := m.UseState(c, []*worktreesv1.OwnedTree(nil))
	wtLoading, setWtLoading := m.UseState(c, false)
	wtAuditLoading, setWtAuditLoading := m.UseState(c, false)
	wtErr, setWtErr := m.UseState(c, "")
	wtAuditErr, setWtAuditErr := m.UseState(c, "")
	wtUnimpl, setWtUnimpl := m.UseState(c, false)
	wtSeqRef := m.UseRef(c, &atomic.Uint64{})
	wtOwnedSeqRef := m.UseRef(c, &atomic.Uint64{})
	newWtOpen, setNewWtOpen := m.UseState(c, false)
	newWtName, setNewWtName := m.UseState(c, "")
	newWtCreating, setNewWtCreating := m.UseState(c, false)
	confirmDiscardWt, setConfirmDiscardWt := m.UseState(c, "")

	// Memory, Browser, and Media Generation state.
	memState, setMemState := m.UseState(c, (*memoryv1.StateResponse)(nil))
	memLoading, setMemLoading := m.UseState(c, false)
	memErr, setMemErr := m.UseState(c, "")
	memUnimpl, setMemUnimpl := m.UseState(c, false)
	expMemTarget, setExpMemTarget := m.UseState(c, "")
	memAddOpen, setMemAddOpen := m.UseState(c, false)
	memAddText, setMemAddText := m.UseState(c, "")
	memEditTarget, setMemEditTarget := m.UseState(c, "")
	memEditOrig, setMemEditOrig := m.UseState(c, "")
	memEditText, setMemEditText := m.UseState(c, "")
	memDelTarget, setMemDelTarget := m.UseState(c, "")
	memDelEntry, setMemDelEntry := m.UseState(c, "")
	memResetConfirm, setMemResetConfirm := m.UseState(c, "")
	memBusy, setMemBusy := m.UseState(c, false)
	memBusyRef := m.UseRef(c, &atomic.Bool{})
	memPendBusy, setMemPendBusy := m.UseState(c, "")
	memPendBusyRef := m.UseRef(c, &atomic.Bool{})
	memPendExpand, setMemPendExpand := m.UseState(c, "")

	// Dismiss active inline forms and confirmations on Escape.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || ev.PropagationStopped() || ev.DefaultPrevented() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
			return
		}
		dismissed := false
		switch {
		case confirmDiscardWt != "":
			setConfirmDiscardWt("")
			dismissed = true
		case newWtOpen:
			setNewWtOpen(false)
			dismissed = true
		case memDelEntry != "":
			setMemDelTarget("")
			setMemDelEntry("")
			dismissed = true
		case memResetConfirm != "":
			setMemResetConfirm("")
			dismissed = true
		case memEditOrig != "":
			setMemEditTarget("")
			setMemEditOrig("")
			setMemEditText("")
			dismissed = true
		case memAddOpen:
			setMemAddOpen(false)
			setMemAddText("")
			dismissed = true
		}
		if dismissed {
			ev.StopPropagation()
			ev.PreventDefault()
		}
	})

	brStatus, setBrStatus := m.UseState(c, (*browserv1.StatusResponse)(nil))
	brServices, setBrServices := m.UseState(c, (*browserv1.ServicesResponse)(nil))
	brLoading, setBrLoading := m.UseState(c, false)
	brErr, setBrErr := m.UseState(c, "")
	brUnimpl, setBrUnimpl := m.UseState(c, false)

	imgGen, setImgGen := m.UseState(c, (*generatev1.ListResponse)(nil))
	imgLoading, setImgLoading := m.UseState(c, false)
	imgGenErr, setImgGenErr := m.UseState(c, "")
	imgGenUnimpl, setImgGenUnimpl := m.UseState(c, false)
	vidGen, setVidGen := m.UseState(c, (*generatev1.ListResponse)(nil))
	vidLoading, setVidLoading := m.UseState(c, false)
	vidGenErr, setVidGenErr := m.UseState(c, "")
	vidGenUnimpl, setVidGenUnimpl := m.UseState(c, false)
	mmSeqRef := m.UseRef(c, &atomic.Uint64{})

	reloadOwnedWorktrees := func(sessID string) {
		seq := wtOwnedSeqRef.Current.Add(1)
		if sessID == "" {
			setWtOwned(nil)
			return
		}
		cli := p.app.Client()
		if cli == nil {
			setWtOwned(nil)
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			or, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Owned(ctx, &worktreesv1.OwnedRequest{
				SessionId: sessID, Profile: p.profile,
			})
			if wtOwnedSeqRef.Current.Load() != seq {
				return
			}
			if err != nil || or == nil {
				setWtOwned(nil)
				return
			}
			setWtOwned(or.GetTrees())
		}()
	}

	loadWorktrees := func(dir string) {
		reloadOwnedWorktrees(activeSess.ID)
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := wtSeqRef.Current.Add(1)
		setWtLoading(true)
		setWtAuditLoading(true)
		setWtErr("")
		setWtAuditErr("")
		setWtUnimpl(false)

		conn := cli.Conn()
		appCtx := p.app.Context()

		// Commit WorktreeService.List immediately so worktrees render in milliseconds.
		go func() {
			defer func() {
				if wtSeqRef.Current.Load() == seq {
					setWtLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(appCtx, 12*time.Second)
			defer cancel()
			listResp, listErr := worktreesv1connect.NewWorktreeServiceClient(conn).List(ctx, &worktreesv1.ListRequest{Directory: dir})
			if wtSeqRef.Current.Load() != seq {
				return
			}
			if listErr != nil {
				msg, unimpl := wsErrMessage(listErr)
				setWtErr(msg)
				setWtUnimpl(unimpl)
				return
			}
			setWtList(listResp)
		}()

		// Run slower WorktreeService.Audit independently without blocking List.
		go func() {
			defer func() {
				if wtSeqRef.Current.Load() == seq {
					setWtAuditLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(appCtx, 25*time.Second)
			defer cancel()
			auditResp, auditErr := worktreesv1connect.NewWorktreeServiceClient(conn).Audit(ctx, &worktreesv1.AuditRequest{
				Directory: dir,
				Profile:   p.profile,
			})
			if wtSeqRef.Current.Load() != seq {
				return
			}
			if auditErr != nil {
				msg, unimpl := wsErrMessage(auditErr)
				setWtAuditErr(msg)
				if unimpl {
					setWtUnimpl(true)
				}
				return
			}
			setWtAudit(auditResp)
		}()
	}

	switchWtDir := func(dir string, manual bool) {
		if manual {
			wtManualDirRef.Current = true
		}
		wtDirRef.Current = dir
		setWtDir(dir)
		setWtAudit(nil)
		setWtList(nil)
		setWtOwned(nil)
		setWtAuditErr("")
		setConfirmDiscardWt("")
		loadWorktrees(dir)
	}

	reloadProjects := func(triggerWorktrees bool) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setProjLoading(true)
		setProjErr("")
		setProjUnimpl(false)
		go func() {
			defer setProjLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := projectsv1connect.NewProjectServiceClient(cli.Conn())
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				lr, err := svc.List(ctx, &projectsv1.ListRequest{Profile: p.profile, Session: activeSess.ID})
				if err != nil {
					msg, unimpl := wsErrMessage(err)
					setProjErr(msg)
					setProjUnimpl(unimpl)
					if triggerWorktrees {
						curDir := wtDirRef.Current
						dir := cmp.Or(curDir, cwd)
						if dir != "" {
							if dir != curDir {
								switchWtDir(dir, false)
							} else {
								loadWorktrees(dir)
							}
						}
					}
					return
				}
				setProjList(lr)
				curDir := wtDirRef.Current
				dir := curDir
				if curDir == "" || !wtManualDirRef.Current {
					if lr != nil {
						if folder := lr.GetFolder(); folder != "" {
							dir = folder
						} else if curDir == "" && len(lr.GetProjects()) > 0 && len(lr.GetProjects()[0].GetFolders()) > 0 {
							dir = lr.GetProjects()[0].GetFolders()[0].GetPath()
						}
					}
					if dir == "" {
						dir = cwd
					}
				}
				if dir != "" {
					if dir != curDir {
						switchWtDir(dir, false)
					} else if triggerWorktrees {
						loadWorktrees(dir)
					}
				}
			}()
			go func() {
				defer wg.Done()
				if tr, terr := svc.Tree(ctx, &projectsv1.TreeRequest{Profile: p.profile}); terr == nil {
					setProjTree(tr)
				}
			}()
			wg.Wait()
		}()
	}

	reloadMemoryMedia := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := mmSeqRef.Current.Add(1)
		setMemLoading(true)
		setMemErr("")
		setMemUnimpl(false)
		setBrLoading(true)
		setBrErr("")
		setBrUnimpl(false)
		setImgLoading(true)
		setImgGenErr("")
		setImgGenUnimpl(false)
		setVidLoading(true)
		setVidGenErr("")
		setVidGenUnimpl(false)

		conn := cli.Conn()
		appCtx := p.app.Context()

		go func() {
			defer func() {
				if mmSeqRef.Current.Load() == seq {
					setMemLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(appCtx, 12*time.Second)
			defer cancel()
			if mr, err := memoryv1connect.NewMemoryServiceClient(conn).State(ctx, &memoryv1.StateRequest{Profile: p.profile}); err != nil {
				if mmSeqRef.Current.Load() == seq {
					msg, unimpl := wsErrMessage(err)
					setMemErr(msg)
					setMemUnimpl(unimpl)
				}
			} else if mmSeqRef.Current.Load() == seq {
				setMemState(mr)
			}
		}()

		go func() {
			defer func() {
				if mmSeqRef.Current.Load() == seq {
					setBrLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(appCtx, 12*time.Second)
			defer cancel()
			brSvc := browserv1connect.NewBrowserServiceClient(conn)
			var bwg sync.WaitGroup
			bwg.Add(2)
			go func() {
				defer bwg.Done()
				if bs, err := brSvc.Status(ctx, &browserv1.StatusRequest{Profile: p.profile}); err != nil {
					if mmSeqRef.Current.Load() == seq {
						msg, unimpl := wsErrMessage(err)
						setBrErr(msg)
						setBrUnimpl(unimpl)
					}
				} else if mmSeqRef.Current.Load() == seq {
					setBrStatus(bs)
				}
			}()
			go func() {
				defer bwg.Done()
				if bsv, serr := brSvc.Services(ctx, &browserv1.ServicesRequest{Profile: p.profile}); serr == nil && mmSeqRef.Current.Load() == seq {
					setBrServices(bsv)
				}
			}()
			bwg.Wait()
		}()

		go func() {
			defer func() {
				if mmSeqRef.Current.Load() == seq {
					setImgLoading(false)
					setVidLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(appCtx, 12*time.Second)
			defer cancel()
			genSvc := generatev1connect.NewGenerateServiceClient(conn)
			statusSvc := statusv1connect.NewStatusServiceClient(conn)
			cfgSvc := configv1connect.NewConfigServiceClient(conn)

			var (
				gwg       sync.WaitGroup
				imgRes    *generatev1.ListResponse
				imgErr    error
				vidRes    *generatev1.ListResponse
				vidErr    error
				medRep    *statusv1.ReportResponse
				imgCfgRes *configv1.GetResponse
				vidCfgRes *configv1.GetResponse
			)
			gwg.Add(5)
			go func() {
				defer gwg.Done()
				imgRes, imgErr = genSvc.List(ctx, &generatev1.ListRequest{
					Profile: p.profile,
					Kind:    generatev1.Kind_KIND_IMAGE,
					Bare:    true,
				})
			}()
			go func() {
				defer gwg.Done()
				vidRes, vidErr = genSvc.List(ctx, &generatev1.ListRequest{
					Profile: p.profile,
					Kind:    generatev1.Kind_KIND_VIDEO,
					Bare:    true,
				})
			}()
			go func() {
				defer gwg.Done()
				if rep, err := statusSvc.Report(ctx, &statusv1.ReportRequest{
					Profile: p.profile,
					Depth:   statusv1.Depth_DEPTH_FULL,
					Section: "media",
				}); err == nil {
					medRep = rep
				}
			}()
			go func() {
				defer gwg.Done()
				if res, err := cfgSvc.Get(ctx, &configv1.GetRequest{
					Profile: p.profile,
					Key:     "image_gen.provider",
				}); err == nil {
					imgCfgRes = res
				}
			}()
			go func() {
				defer gwg.Done()
				if res, err := cfgSvc.Get(ctx, &configv1.GetRequest{
					Profile: p.profile,
					Key:     "video_gen.provider",
				}); err == nil {
					vidCfgRes = res
				}
			}()
			gwg.Wait()

			if mmSeqRef.Current.Load() != seq {
				return
			}
			imgRow, vidRow := wsMediaStatusRows(medRep)
			imgChosen := wsExtractChosenProvider(imgCfgRes)
			vidChosen := wsExtractChosenProvider(vidCfgRes)
			if imgErr != nil {
				msg, unimpl := wsErrMessage(imgErr)
				setImgGenErr(msg)
				setImgGenUnimpl(unimpl)
			} else {
				setImgGen(wsMergeGenStatus(imgRes, generatev1.Kind_KIND_IMAGE, imgRow, imgChosen))
			}
			if vidErr != nil {
				msg, unimpl := wsErrMessage(vidErr)
				setVidGenErr(msg)
				setVidGenUnimpl(unimpl)
			} else {
				setVidGen(wsMergeGenStatus(vidRes, generatev1.Kind_KIND_VIDEO, vidRow, vidChosen))
			}
		}()
	}

	m.UseEffect(c, func() m.Cleanup {
		if wtLastProfileRef.Current != p.profile {
			wtLastProfileRef.Current = p.profile
			wtManualDirRef.Current = false
			setExpMemTarget("")
			setMemAddOpen(false)
			setMemAddText("")
			setMemEditTarget("")
			setMemEditOrig("")
			setMemEditText("")
			setMemDelTarget("")
			setMemDelEntry("")
			setMemResetConfirm("")
			setMemPendExpand("")
		}
		reloadProjects(true)
		reloadMemoryMedia()
		return nil
	}, p.linkRev, p.profile)

	m.UseEffect(c, func() m.Cleanup {
		reloadOwnedWorktrees(activeSess.ID)
		return nil
	}, activeSess.ID)

	// Map session counts from ProjectService.Tree by ID, label, and path.
	sessCounts := make(map[string]int32)
	listedIDs := make(map[string]bool)
	for _, tn := range projTree.GetProjects() {
		if tn.GetId() != "" {
			sessCounts[tn.GetId()] = tn.GetCount()
		}
		if tn.GetPath() != "" {
			sessCounts[tn.GetPath()] = tn.GetCount()
		}
		if tn.GetLabel() != "" {
			sessCounts[strings.ToLower(tn.GetLabel())] = tn.GetCount()
		}
	}

	// ---- Left Pane: Projects & Worktrees ----
	mmNarrow := win.W > 0 && win.W < wsProjNarrowBreakpoint
	projWideSplit := win.W >= wsProjSplitBreakpoint
	leftPaneW := 0
	if win.W > 0 {
		if mmNarrow {
			leftPaneW = win.W
		} else if projWideSplit {
			leftPaneW = win.W * 2 / 5
		} else {
			leftPaneW = win.W / 2
		}
	}
	wsRowGap := L.GapCol
	if leftPaneW > 0 && leftPaneW < 60 {
		wsRowGap = L.GapInline
	}

	projects := projList.GetProjects()
	activeProj := projList.GetActive()
	var leftNodes []m.Node
	var projCards []m.Node
	for _, item := range projects {
		pr := item
		slug := cmp.Or(pr.GetSlug(), pr.GetId())
		listedIDs[pr.GetId()] = true
		listedIDs[slug] = true
		isActive := activeProj != "" && (activeProj == slug || activeProj == pr.GetId())
		cnt := sessCounts[pr.GetId()]
		if cnt == 0 {
			cnt = sessCounts[slug]
		}
		if cnt == 0 {
			cnt = sessCounts[strings.ToLower(pr.GetName())]
		}
		mainPath := ""
		var folderLines []m.Node
		for idx, fd := range pr.GetFolders() {
			if idx == 0 {
				mainPath = fd.GetPath()
			}
			if cnt == 0 && fd.GetPath() != "" {
				cnt = sessCounts[fd.GetPath()]
			}
			fTxt := wsShortHomePath(state.CleanText(fd.GetPath()))
			if fd.GetLabel() != "" {
				fTxt = state.CleanText(fd.GetLabel()) + ": " + fTxt
			}
			fCol := th.FGSecondary
			if fd.GetMissing() {
				fTxt += " (missing)"
				fCol = th.Warning
			}
			folderLines = append(folderLines, m.Text(fTxt, m.NewStyle().FGColor(fCol).Truncate()))
		}

		var pActs []m.Node
		if !isActive {
			projScope := "proj:" + slug
			projBusy := pmBusy.has(projScope)
			pActs = append(pActs, uiBtnLoading("ws-proj-use-"+slug, "Use", m.ButtonFlat, m.RolePrimary, projBusy, pmBusy.is(projScope, "use"), func() {
				cli := p.app.Client()
				if cli == nil {
					return
				}
				unlock, ok := pmBusy.tryLock(projScope, "use")
				if !ok {
					return
				}
				go func() {
					defer unlock()
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					resp, err := projectsv1connect.NewProjectServiceClient(cli.Conn()).Use(ctx, &projectsv1.UseRequest{
						Profile: p.profile, Project: slug, Session: activeSess.ID,
					})
					if err != nil {
						p.app.Notify("error", "Projects", state.ErrorMessage(err))
						return
					}
					p.app.Notify("success", "Projects", cmp.Or(state.CleanText(resp.GetMessage()), "Active project updated."))
					reloadProjects(true)
				}()
			}))
		}
		if mainPath != "" {
			mp := mainPath
			pActs = append(pActs, uiBtn("ws-proj-wt-"+slug, "Worktrees", m.ButtonFlat, m.RoleDefault, false, func() {
				switchWtDir(mp, true)
			}))
		}

		pLines := []m.Node{
			m.HStack(
				m.Text(cmp.Or(state.CleanText(pr.GetName()), slug), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				m.Text(wsPlural(int(cnt), "session", "sessions"), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				func() m.Node {
					if isActive {
						return statusTag(th, "Active", th.Success)
					}
					return nil
				}(),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		}
		pLines = append(pLines, folderLines...)
		if len(pr.GetBoards()) > 0 {
			pLines = append(pLines, m.Text("Boards: "+strings.Join(pr.GetBoards(), ", "), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
		}
		if len(pActs) > 0 {
			pLines = append(pLines, m.HStack(pActs...).Gap(L.GapInline))
		}
		bCol := th.Border
		if isActive {
			bCol = th.Success
		}
		projCards = append(projCards, wsKeyed("proj-"+slug, cardBoxColored(L, th, bCol, true, pLines...)))
	}

	// Discovered workspace folders from ProjectService.Tree not explicitly listed above.
	var autoNodes []*projectsv1.TreeNode
	for _, tn := range projTree.GetProjects() {
		if !listedIDs[tn.GetId()] && tn.GetPath() != "" {
			autoNodes = append(autoNodes, tn)
		}
	}

	if len(projCards) > 0 {
		projRows := append([]m.Node{microLabel(th, wsMicroCountLabel("Projects", len(projects)))}, projCards...)
		leftNodes = append(leftNodes, m.VStack(projRows...).Gap(0).Style(m.NewStyle().WPct(100)))
	} else if len(autoNodes) == 0 {
		leftNodes = append(leftNodes, m.VStack(
			microLabel(th, "Folders"),
			wsEmptyOrErr(th, projLoading, "Loading projects…", projErr, projUnimpl, "No folders"),
		).Gap(0).Style(m.NewStyle().WPct(100)))
	} else if projErr != "" {
		leftNodes = append(leftNodes, wsEmptyOrErr(th, false, "", projErr, projUnimpl, ""))
	}

	wtRepo := cmp.Or(state.CleanText(wtAudit.GetRepo()), state.CleanText(wtList.GetRepo()), state.CleanText(wtDir))
	if len(autoNodes) > 0 {
		if len(leftNodes) > 0 {
			leftNodes = append(leftNodes, m.Divider())
		}
		wsRows := []m.Node{microLabel(th, wsMicroCountLabel("Folders", len(autoNodes)))}
		for _, item := range autoNodes {
			tn := item
			path := tn.GetPath()
			shortPath := wsShortHomePath(state.CleanText(path))
			var wtAction m.Node
			if wtRepo != "" && strings.TrimRight(state.CleanText(path), "/") == strings.TrimRight(wtRepo, "/") {
				wtAction = m.Text("Showing", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
			} else {
				wtAction = flushTextBtn("ws-auto-wt-"+tn.GetId(), "Worktrees", th.Primary, func() {
					switchWtDir(path, true)
				})
			}
			wsRows = append(wsRows, m.HStack(
				m.Text(cmp.Or(state.CleanText(tn.GetLabel()), shortPath), m.NewStyle().FGColor(th.FG).Bold().W(wsCompactLabelColW).Fixed().NoWrapText().Truncate()),
				m.Text(shortPath, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				m.Text(wsPlural(int(tn.GetCount()), "session", "sessions"), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				wtAction,
			).Gap(wsRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("tn-"+tn.GetId()))
		}
		leftNodes = append(leftNodes, m.VStack(wsRows...).Gap(0).Style(m.NewStyle().WPct(100)))
	}

	// Git Worktrees section.
	wtTrees := wtAudit.GetTrees()
	wtExt := wtAudit.GetExternal()
	wtArchives := wtAudit.GetArchives()

	ownedByPath := make(map[string]*worktreesv1.OwnedTree, len(wtOwned))
	for _, ow := range wtOwned {
		if tr := ow.GetTree(); tr != nil {
			if cp := wsCleanPath(tr.GetPath()); cp != "" {
				ownedByPath[cp] = ow
			}
		}
	}
	seenWtPaths := make(map[string]bool)
	for _, tr := range wtTrees {
		if cp := wsCleanPath(tr.GetPath()); cp != "" {
			seenWtPaths[cp] = true
		}
	}
	for _, ex := range wtExt {
		if cp := wsCleanPath(ex.GetPath()); cp != "" {
			seenWtPaths[cp] = true
		}
	}
	cleanWtRepo := wsCleanPath(wtRepo)
	var extraOwned []*worktreesv1.OwnedTree
	for _, ow := range wtOwned {
		tr := ow.GetTree()
		if tr == nil {
			continue
		}
		if cleanWtRepo != "" && wsCleanPath(tr.GetRepo()) != cleanWtRepo {
			continue
		}
		cp := wsCleanPath(tr.GetPath())
		if cp != "" && seenWtPaths[cp] {
			continue
		}
		if cp != "" {
			seenWtPaths[cp] = true
		}
		extraOwned = append(extraOwned, ow)
	}
	var parsedWtLines [][3]string
	for _, ln := range wtList.GetLines() {
		wPath, wCommit, wBranch := wsParseWorktreeLine(ln)
		if wPath == "" && wCommit == "" && wBranch == "" {
			continue
		}
		if cp := wsCleanPath(wPath); cp != "" {
			if seenWtPaths[cp] {
				continue
			}
			seenWtPaths[cp] = true
		}
		parsedWtLines = append(parsedWtLines, [3]string{wPath, wCommit, wBranch})
	}
	wtCount := len(wtTrees) + len(wtExt) + len(extraOwned) + len(parsedWtLines)

	createWorktree := func() {
		cli := p.app.Client()
		if cli == nil || newWtCreating {
			return
		}
		dir := strings.TrimSpace(cmp.Or(wtDirRef.Current, wtDir))
		if dir == "" {
			p.app.Notify("warning", "Worktrees", "Select a repository folder first.")
			return
		}
		unlock, ok := pmBusy.tryLock("wt:create", dir)
		if !ok {
			return
		}
		name := strings.TrimSpace(newWtName)
		setNewWtCreating(true)
		go func() {
			defer unlock()
			defer setNewWtCreating(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Create(ctx, &worktreesv1.CreateRequest{
				Directory: dir,
				Name:      name,
				Profile:   p.profile,
				SessionId: activeSess.ID,
			})
			if err != nil {
				p.app.Notify("error", "Worktrees", state.ErrorMessage(err))
				return
			}
			finalLine := wsLastNonEmptyLine(resp.GetLines())
			if resp.GetTree() == nil {
				p.app.Notify("error", "Worktrees", cmp.Or(finalLine, "Could not create worktree."))
				return
			}
			p.app.Notify("success", "Worktrees", cmp.Or(finalLine, "Worktree created."))
			setNewWtName("")
			setNewWtOpen(false)
			loadWorktrees(dir)
		}()
	}

	enterWorktree := func(tree *worktreesv1.Tree) {
		cli := p.app.Client()
		if cli == nil || tree == nil {
			return
		}
		sessID := activeSess.ID
		if sessID == "" {
			p.app.Notify("warning", "Worktree", "Open or create a chat session first.")
			return
		}
		cp := cmp.Or(wsCleanPath(tree.GetPath()), tree.GetBranch())
		unlock, ok := pmBusy.tryLock("wt:"+cp, "enter")
		if !ok {
			return
		}
		go func() {
			defer unlock()
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Enter(ctx, &worktreesv1.EnterRequest{
				SessionId: sessID,
				Tree:      tree,
				Profile:   p.profile,
			})
			if err != nil {
				p.app.Notify("error", "Worktree", state.ErrorMessage(err))
				return
			}
			finalLine := wsLastNonEmptyLine(resp.GetLines())
			p.app.Notify("success", "Worktree", cmp.Or(finalLine, "Switched chat session to worktree."))
			loadWorktrees(cmp.Or(wtDirRef.Current, wtDir))
			if p.openChat != nil {
				p.openChat()
			}
		}()
	}

	settleWorktree := func(tree *worktreesv1.Tree, choice string) {
		cli := p.app.Client()
		if cli == nil || tree == nil {
			return
		}
		cp := cmp.Or(wsCleanPath(tree.GetPath()), tree.GetBranch())
		unlock, ok := pmBusy.tryLock("wt:"+cp, choice)
		if !ok {
			return
		}
		go func() {
			defer unlock()
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Settle(ctx, &worktreesv1.SettleRequest{
				Tree:      tree,
				Choice:    choice,
				Profile:   p.profile,
				SessionId: activeSess.ID,
			})
			if err != nil {
				p.app.Notify("error", "Worktree", state.ErrorMessage(err))
				return
			}
			finalLine := wsLastNonEmptyLine(resp.GetLines())
			if strings.HasPrefix(strings.ToLower(finalLine), "archiving ") && strings.Contains(strings.ToLower(finalLine), "may take a moment") {
				finalLine = ""
			}
			gone := resp.GetGone()
			outcome := strings.ToLower(strings.TrimSpace(resp.GetSettled().GetOutcome()))
			reason := state.CleanText(resp.GetSettled().GetReason())
			setConfirmDiscardWt("")
			if (choice == "archive" || choice == "discard") && (!gone || outcome == "kept") {
				level := "error"
				if outcome == "kept" {
					level = "warning"
				}
				fallback := "Worktree could not be removed."
				if choice == "archive" {
					fallback = "Worktree could not be archived."
				}
				p.app.Notify(level, "Worktree", cmp.Or(reason, finalLine, fallback))
			} else {
				p.app.Notify("success", "Worktree", cmp.Or(finalLine, reason, "Worktree settled ("+choice+")."))
			}
			loadWorktrees(cmp.Or(wtDirRef.Current, wtDir))
		}()
	}

	wtNewLbl := "+ New Worktree"
	if leftPaneW > 0 && leftPaneW < wsCompactInnerPaneW {
		wtNewLbl = "+ New"
	} else if leftPaneW > 0 && len(wtTrees) > 0 && leftPaneW < 78 {
		wtNewLbl = "+ Worktree"
	}
	wtNewVar := m.ButtonSolid
	wtNewRole := m.RolePrimary
	if newWtOpen {
		wtNewLbl = "Close"
		wtNewVar = m.ButtonFlat
		wtNewRole = m.RoleDefault
	}
	var wtHdrBtns []m.Node
	if len(wtTrees) > 0 {
		pruneLbl := "Prune Stale"
		if leftPaneW > 0 && leftPaneW < wsCompactInnerPaneW {
			pruneLbl = "Prune"
		}
		pruneBusy := pmBusy.has("wt:prune")
		wtHdrBtns = append(wtHdrBtns, uiBtnLoading("ws-wt-prune", pruneLbl, m.ButtonText, m.RoleWarning, pruneBusy, pmBusy.is("wt:prune", "prune"), func() {
			cli := p.app.Client()
			if cli == nil {
				return
			}
			unlock, ok := pmBusy.tryLock("wt:prune", "prune")
			if !ok {
				return
			}
			dir := cmp.Or(wtDirRef.Current, wtDir)
			go func() {
				defer unlock()
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Prune(ctx, &worktreesv1.PruneRequest{
					Directory: dir, Profile: p.profile, Sweep: true,
				})
				if err != nil {
					p.app.Notify("error", "Worktrees", state.ErrorMessage(err))
					return
				}
				msg := "Prune complete."
				if len(resp.GetActions()) > 0 {
					msg = state.CleanText(resp.GetActions()[0])
				}
				p.app.Notify("success", "Worktrees", msg)
				loadWorktrees(dir)
			}()
		}))
	}
	wtHdrBtns = append(wtHdrBtns, uiBtn("ws-wt-new-toggle", wtNewLbl, wtNewVar, wtNewRole, strings.TrimSpace(wtDir) == "", func() {
		setNewWtOpen(!newWtOpen)
	}))
	var wtAuditNode m.Node
	if wtAuditLoading && !wtLoading {
		wtAuditNode = m.Spinner(m.SpinnerProps{Label: "Auditing…"})
	}
	wtRows := []m.Node{
		wsMicroHeaderRow(L, th, wsMicroCountLabel("Worktrees", wtCount), wtAuditNode),
	}
	showWtRepo := wtRepo != ""
	if showWtRepo && len(projCards) == 0 && len(autoNodes) == 1 {
		if singlePath := wsCleanPath(autoNodes[0].GetPath()); singlePath != "" && singlePath == cleanWtRepo {
			showWtRepo = false
		}
	}
	if showWtRepo {
		wtRows = append(wtRows, m.Text("Repository: "+wsShortHomePath(wtRepo), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
	}
	if newWtOpen {
		wtRows = append(wtRows, cardBoxColored(L, th, th.Primary, true,
			m.HStack(
				m.Input(m.InputProps{
					ID:          "ws-wt-new-name",
					Value:       &newWtName,
					Placeholder: "Worktree name (optional, auto-generated if blank)",
					AutoFocus:   true,
					Rounded:     m.RadiusNone,
					OnChange:    setNewWtName,
					OnKeyDown:   wsEscapeKey(func() { setNewWtOpen(false) }),
					OnSubmit:    func(string) { createWorktree() },
					Style:       formInputStyle(th).Grow(1).MinW(0),
				}),
				uiBtnLoading("ws-wt-new-go", "Create", m.ButtonSolid, m.RolePrimary, newWtCreating || strings.TrimSpace(wtDir) == "", newWtCreating, createWorktree),
				uiBtn("ws-wt-new-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setNewWtOpen(false) }),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		))
	}
	if wtCount == 0 && len(wtArchives) == 0 {
		wtRows = append(wtRows, wsEmptyOrErr(th, wtLoading, "Inspecting worktrees…", cmp.Or(wtErr, wtAuditErr), wtUnimpl,
			"No worktrees"))
	} else if wtErr != "" {
		wtRows = append(wtRows, wsEmptyOrErr(th, false, "", wtErr, wtUnimpl, ""))
	} else if wtAuditErr != "" {
		wtRows = append(wtRows, m.Text("Audit unavailable ("+wtAuditErr+"); showing git worktree list.", m.NewStyle().FGColor(th.FGSecondary).Truncate()))
	}
	for _, item := range wtTrees {
		tr := item
		cp := wsCleanPath(tr.GetPath())
		ow := ownedByPath[cp]
		verdictLbl, verdictCol := wsWorktreeState(th, tr.GetVerdict())
		treeObj := &worktreesv1.Tree{Path: tr.GetPath(), Branch: tr.GetBranch(), Repo: wtRepo}
		if ow != nil && ow.GetTree() != nil {
			treeObj = ow.GetTree()
		}
		var tTags []m.Node
		tTags = append(tTags, m.Text(cmp.Or(tr.GetName(), tr.GetBranch()), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()))
		if ow != nil {
			tTags = append(tTags, statusTag(th, "Session", th.Primary))
			if owSt := state.CleanText(ow.GetState()); owSt != "" {
				owLbl, owCol := wsWorktreeState(th, owSt)
				tTags = append(tTags, statusTag(th, owLbl, owCol))
			}
		}
		tTags = append(tTags, statusTag(th, verdictLbl, verdictCol))

		wtScope := "wt:" + cmp.Or(cp, tr.GetBranch())
		wtBusy := pmBusy.has(wtScope)
		var tActs []m.Node
		tActs = append(tActs, uiBtnLoading("ws-wt-chat-"+cp, "Open in Chat", m.ButtonText, m.RolePrimary, wtBusy || activeSess.ID == "", pmBusy.is(wtScope, "enter"), func() {
			enterWorktree(treeObj)
		}))
		if ow != nil {
			tActs = append(tActs, uiBtnLoading("ws-wt-keep-"+cp, "Keep", m.ButtonText, m.RolePrimary, wtBusy, pmBusy.is(wtScope, "keep"), func() {
				settleWorktree(treeObj, "keep")
			}))
		}
		tActs = append(tActs, uiBtnLoading("ws-wt-arch-"+cp, "Archive", m.ButtonText, m.RoleDefault, wtBusy, pmBusy.is(wtScope, "archive"), func() {
			settleWorktree(treeObj, "archive")
		}))
		if confirmDiscardWt != "" && confirmDiscardWt == cp {
			tActs = append(tActs,
				uiBtnLoading("ws-wt-discok-"+cp, "Confirm Discard", m.ButtonSolid, m.RoleDanger, wtBusy, pmBusy.is(wtScope, "discard"), func() {
					settleWorktree(treeObj, "discard")
				}),
				uiBtn("ws-wt-discno-"+cp, "Cancel", m.ButtonText, m.RoleDefault, wtBusy, func() {
					setConfirmDiscardWt("")
				}),
			)
		} else {
			tActs = append(tActs, uiBtn("ws-wt-disc-"+cp, "Discard", m.ButtonText, m.RoleDanger, wtBusy, func() {
				setConfirmDiscardWt(cp)
			}))
		}

		tCardLines := []m.Node{
			m.HStack(tTags...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(fmt.Sprintf("%s · branch %s · %.1fd old", wsShortWorktreePath(state.CleanText(tr.GetPath()), wtRepo), cmp.Or(tr.GetBranch(), "detached"), tr.GetAgeDays()),
				m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		}
		if rsn := state.CleanText(tr.GetReason()); rsn != "" {
			tCardLines = append(tCardLines, m.Text(rsn, m.NewStyle().FGColor(th.FGSecondary).Truncate()))
		}
		tCardLines = append(tCardLines, m.HStack(tActs...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
		wtRows = append(wtRows, wsKeyed("wt-"+cp, cardBox(L, th, true, tCardLines...)))
	}
	for _, item := range wtExt {
		ex := item
		st := "External"
		if ex.GetMissing() {
			st = "Missing"
		} else if ex.GetLocked() {
			st = "Locked"
		}
		stLbl, stCol := wsWorktreeState(th, st)
		cp := cmp.Or(wsCleanPath(ex.GetPath()), ex.GetBranch())
		exScope := "wt:" + cp
		exRow := []m.Node{
			m.Text(cmp.Or(ex.GetBranch(), "detached"), m.NewStyle().W(wsCompactLabelColW).Fixed().FGColor(th.FG).Bold().NoWrapText().Truncate()),
			m.Text(wsShortWorktreePath(ex.GetPath(), wtRepo), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
			statusTag(th, stLbl, stCol),
		}
		if !ex.GetMissing() && ex.GetPath() != "" {
			exTree := &worktreesv1.Tree{Path: ex.GetPath(), Branch: ex.GetBranch(), Repo: wtRepo}
			exRow = append(exRow, uiBtnLoading("ws-wte-chat-"+cp, "Open in Chat", m.ButtonText, m.RolePrimary, pmBusy.has(exScope) || activeSess.ID == "", pmBusy.is(exScope, "enter"), func() {
				enterWorktree(exTree)
			}))
		}
		wtRows = append(wtRows, m.HStack(exRow...).Gap(wsRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("wte-"+ex.GetPath()))
	}
	for _, item := range extraOwned {
		ow := item
		tr := ow.GetTree()
		if tr == nil {
			continue
		}
		cp := wsCleanPath(tr.GetPath())
		owScope := "wt:" + cmp.Or(cp, tr.GetBranch())
		owBusy := pmBusy.has(owScope)
		stLbl, stCol := "Owned", th.Success
		if owSt := state.CleanText(ow.GetState()); owSt != "" {
			stLbl, stCol = wsWorktreeState(th, owSt)
		} else if !ow.GetPresent() && ow.GetSettled() != nil && ow.GetSettled().GetOutcome() != "" {
			stLbl, stCol = wsWorktreeState(th, ow.GetSettled().GetOutcome())
		}
		oLines := []m.Node{
			m.HStack(
				m.Text("Session worktree: "+cmp.Or(tr.GetBranch(), tr.GetPath()), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, stLbl, stCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(wsShortWorktreePath(state.CleanText(tr.GetPath()), wtRepo), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		}
		if ow.GetPresent() {
			var oActs []m.Node
			oActs = append(oActs,
				uiBtnLoading("ws-wto-chat-"+cp, "Open in Chat", m.ButtonText, m.RolePrimary, owBusy || activeSess.ID == "", pmBusy.is(owScope, "enter"), func() { enterWorktree(tr) }),
				uiBtnLoading("ws-wto-keep-"+cp, "Keep", m.ButtonText, m.RolePrimary, owBusy, pmBusy.is(owScope, "keep"), func() { settleWorktree(tr, "keep") }),
				uiBtnLoading("ws-wto-arch-"+cp, "Archive", m.ButtonText, m.RoleDefault, owBusy, pmBusy.is(owScope, "archive"), func() { settleWorktree(tr, "archive") }),
			)
			if confirmDiscardWt != "" && confirmDiscardWt == cp {
				oActs = append(oActs,
					uiBtnLoading("ws-wto-discok-"+cp, "Confirm Discard", m.ButtonSolid, m.RoleDanger, owBusy, pmBusy.is(owScope, "discard"), func() { settleWorktree(tr, "discard") }),
					uiBtn("ws-wto-discno-"+cp, "Cancel", m.ButtonText, m.RoleDefault, owBusy, func() { setConfirmDiscardWt("") }),
				)
			} else {
				oActs = append(oActs, uiBtn("ws-wto-disc-"+cp, "Discard", m.ButtonText, m.RoleDanger, owBusy, func() { setConfirmDiscardWt(cp) }))
			}
			oLines = append(oLines, m.HStack(oActs...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
		} else if stld := ow.GetSettled(); stld != nil && state.CleanText(stld.GetReason()) != "" {
			oLines = append(oLines, m.Text(state.CleanText(stld.GetReason()), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
		}
		wtRows = append(wtRows, wsKeyed("wto-"+cp, cardBox(L, th, true, oLines...)))
	}
	for i, entry := range parsedWtLines {
		wPath, wCommit, wBranch := entry[0], entry[1], entry[2]
		branchLbl := cmp.Or(wBranch, "detached")
		detail := wsShortWorktreePath(wPath, wtRepo)
		if wCommit != "" {
			if detail != "" {
				detail += " · " + wCommit
			} else {
				detail = wCommit
			}
		}
		lnRow := []m.Node{
			m.Text(branchLbl, m.NewStyle().W(wsCompactLabelColW).Fixed().FGColor(th.FG).Bold().NoWrapText().Truncate()),
			m.Text(detail, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
		}
		if wPath != "" {
			cp := cmp.Or(wsCleanPath(wPath), wBranch)
			lnScope := "wt:" + cp
			lnTree := &worktreesv1.Tree{Path: wPath, Branch: wBranch, Repo: wtRepo}
			lnRow = append(lnRow, uiBtnLoading(fmt.Sprintf("ws-wtl-chat-%d", i), "Open in Chat", m.ButtonText, m.RolePrimary, pmBusy.has(lnScope) || activeSess.ID == "", pmBusy.is(lnScope, "enter"), func() {
				enterWorktree(lnTree)
			}))
		}
		wtRows = append(wtRows, m.HStack(lnRow...).Gap(wsRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key(fmt.Sprintf("wtl-%d", i)))
	}
	if len(wtArchives) > 0 {
		wtRows = append(wtRows, microLabel(th, fmt.Sprintf("Archived worktrees (%d)", len(wtArchives))))
		for _, item := range wtArchives {
			ar := item
			aName := ar.GetName()
			if aName == "" {
				ref := strings.TrimRight(ar.GetRef(), "/")
				if slash := strings.LastIndexByte(ref, '/'); slash >= 0 {
					aName = ref[slash+1:]
				} else {
					aName = ref
				}
			}
			var metaParts []string
			if br := state.CleanText(ar.GetBranch()); br != "" {
				metaParts = append(metaParts, "branch "+br)
			}
			if cr := wsFormatTime(ar.GetCreated()); cr != "" {
				metaParts = append(metaParts, cr)
			}
			if rsn := state.CleanText(ar.GetReason()); rsn != "" {
				metaParts = append(metaParts, rsn)
			}
			if ap := wsShortWorktreePath(ar.GetPath(), wtRepo); ap != "" {
				metaParts = append(metaParts, ap)
			}
			if len(ar.GetSkipped()) > 0 {
				metaParts = append(metaParts, fmt.Sprintf("%d skipped", len(ar.GetSkipped())))
			}
			wtaScope := "wta:" + aName
			wtaBusy := pmBusy.has(wtaScope)
			wtRows = append(wtRows, wsKeyed("wta-"+cmp.Or(ar.GetRef(), aName), cardBox(L, th, true,
				m.HStack(
					m.Text(cmp.Or(aName, "archive"), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					uiBtnLoading("ws-wta-rest-"+aName, "Restore", m.ButtonText, m.RolePrimary, aName == "" || wtaBusy, pmBusy.is(wtaScope, "restore"), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := pmBusy.tryLock(wtaScope, "restore")
						if !ok {
							return
						}
						dir := cmp.Or(wtDirRef.Current, wtDir)
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
							defer cancel()
							resp, err := worktreesv1connect.NewWorktreeServiceClient(cli.Conn()).Restore(ctx, &worktreesv1.RestoreRequest{
								Directory: dir,
								Name:      aName,
								Profile:   p.profile,
							})
							if err != nil {
								p.app.Notify("error", "Worktrees", state.ErrorMessage(err))
								return
							}
							if resp != nil && state.CleanText(resp.GetError()) != "" {
								p.app.Notify("error", "Worktrees", state.CleanText(resp.GetError()))
								return
							}
							msg := "Restored " + aName + "."
							if resp != nil && resp.GetPath() != "" {
								msg = "Restored to " + wsShortWorktreePath(resp.GetPath(), wtRepo)
								if resp.GetDetached() {
									msg += " (detached HEAD)"
								}
							}
							p.app.Notify("success", "Worktrees", msg)
							loadWorktrees(dir)
						}()
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(cmp.Or(strings.Join(metaParts, " · "), state.CleanText(ar.GetRef())), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
			)))
		}
	}
	if len(leftNodes) > 0 {
		leftNodes = append(leftNodes, m.Divider())
	}
	leftNodes = append(leftNodes, m.VStack(wtRows...).Gap(0).Style(m.NewStyle().WPct(100)))

	leftEst := 2 // top and bottom padding
	if len(projCards) > 0 {
		leftEst += 1 + len(projCards)*4
	} else if len(autoNodes) == 0 {
		leftEst += 2
	}
	if len(autoNodes) > 0 {
		leftEst += 1 + len(autoNodes)
		if len(projCards) > 0 {
			leftEst += 1 + L.GapBlock*2
		}
	}
	leftEst += 1 + L.GapBlock*2 + 1 // divider + worktrees header
	if showWtRepo {
		leftEst++
	}
	if newWtOpen {
		leftEst += 3
	}
	if wtCount == 0 && len(wtArchives) == 0 {
		leftEst++
	} else {
		leftEst += len(wtTrees)*5 + len(wtExt) + len(extraOwned)*5 + len(parsedWtLines)
		if wtErr != "" || wtAuditErr != "" {
			leftEst++
		}
	}
	if len(wtArchives) > 0 {
		leftEst += 1 + len(wtArchives)*4
	}
	leftScrolls := wsWillScroll(win.H, 9, leftEst)

	leftHdrRight := wsHeaderWithRefresh(L, th,
		refreshBtn("ws-proj-ref", "Refresh", func() {
			reloadProjects(true)
		}),
		wtHdrBtns...,
	)
	leftPane := m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
		paneHeader(L, th, wsPaneTitle(th, "Projects & Worktrees"), leftHdrRight),
		m.ScrollView(m.ScrollViewProps{
			ID: "ws-proj-scroll", Focusable: true,
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(0, 0, 1, 0),
		}, wsPaneWrapScroll(L, leftScrolls, leftNodes...)),
	)

	// ---- Right Pane: Memory, Browser & Media ----
	brConnected := brStatus != nil && brStatus.GetConnected()
	mmGap := L.GapBlock
	mmBottomPad := max(1, L.PaneY)
	mmEst := 2 // top and bottom padding keep section dividers breathing cleanly
	if memState == nil {
		mmEst += 2
	} else {
		mmEst += 1 + len(memState.GetTargets())
		if expMemTarget != "" {
			for _, t := range memState.GetTargets() {
				if t.GetName() == expMemTarget {
					mmEst += 4 + max(1, len(t.GetEntries())*2)
					if memAddOpen {
						mmEst += 2
					}
					break
				}
			}
		}
		if n := len(memState.GetPending()); n > 0 {
			mmEst += 1 + n*5
		} else if memState.GetApproval() {
			mmEst++
		}
	}
	mmEst++ // browser header
	if brErr != "" {
		mmEst++
	} else {
		if brConnected && brStatus.GetUrl() != "" {
			mmEst++
		}
		if n := len(brServices.GetServices()); n > 0 {
			mmEst += n
		} else if brLoading || !brConnected {
			mmEst++
		}
	}
	mmEst++ // image gen header
	if imgGen == nil {
		mmEst++
	} else {
		if wsVisibleGenHindrance(imgGen) != "" {
			mmEst++
		}
		mmEst += max(1, len(imgGen.GetServices()))
	}
	mmEst++ // video gen header
	if vidGen == nil {
		mmEst++
	} else {
		if wsVisibleGenHindrance(vidGen) != "" {
			mmEst++
		}
		mmEst += max(1, len(vidGen.GetServices()))
	}
	mmEst += 3 + 6*mmGap // 3 dividers + gaps across 7 VStack children
	stackedEst := leftEst + mmEst + 2*L.GapBlock - 1
	mmScrolls := wsWillScroll(win.H, 9, mmEst)
	if mmNarrow {
		mmScrolls = wsWillScroll(win.H, 9, stackedEst)
	}
	mmRightPad := wsScrollRightPad(L, mmScrolls)

	rightPaneW := 0
	if win.W > 0 {
		if mmNarrow {
			rightPaneW = win.W
		} else if projWideSplit {
			rightPaneW = win.W * 3 / 5
		} else {
			rightPaneW = win.W / 2
		}
	}
	rightInnerW := 0
	if rightPaneW > 0 {
		mmRightOuter := mmRightPad
		if mmScrolls {
			mmRightOuter++ // ScrollView reserves 1 column for its vertical scrollbar.
		}
		rightInnerW = rightPaneW - L.PaneX - mmRightOuter
	}
	mmRowGap := L.GapCol
	if rightInnerW > 0 && rightInnerW < wsMemStackRightW {
		mmRowGap = L.GapInline
	}
	provLabelColW := wsProviderLabelColW
	if rightInnerW >= wsProvLabelWideRightW {
		provLabelColW = wsProviderLabelWideColW
	}
	brDescBudget := 0
	genDescBudget := 0
	if rightInnerW > 0 {
		brDescBudget = rightInnerW - provLabelColW - wsBrowserStatusColW - wsBrowserActionColW - (mmRowGap * 3)
		genDescBudget = rightInnerW - provLabelColW - wsGenStatusColW - wsGenActionColW - (mmRowGap * 3)
	}

	var rightNodes []m.Node

	// 1. Memory section
	memSvcName := cmp.Or(state.CleanText(memState.GetService()), "Built-in notes")
	memMode := "Auto-save"
	if memState != nil && memState.GetApproval() {
		memMode = "Approval required"
	}
	memRows := []m.Node{
		wsMicroHeaderRow(L, th, "Memory",
			m.Text(memSvcName+" · "+memMode, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
		),
	}
	if memState == nil {
		memRows = append(memRows, wsEmptyOrErr(th, memLoading, "Loading memory state…", memErr, memUnimpl,
			"No memory state"))
	} else {
		for _, item := range memState.GetTargets() {
			t := item
			tName := t.GetName()
			tTitle := cmp.Or(state.CleanText(t.GetTitle()), tName)
			tCol := th.FGSecondary
			tLbl := "Off"
			tDot := "◦"
			if t.GetEnabled() {
				tCol = th.Success
				tLbl = "On"
				tDot = "●"
			}
			entries := t.GetEntries()
			usage := wsPlural(len(entries), "entry", "entries")
			if t.GetLimit() > 0 {
				usage += fmt.Sprintf(" · %d/%d chars", t.GetUsed(), t.GetLimit())
			}
			expanded := expMemTarget == tName
			manageLbl := "Manage"
			if expanded {
				manageLbl = "Close"
			}
			actionSt := m.NewStyle().W(wsBrowserActionColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
			memRows = append(memRows, m.HStack(
				m.HStack(
					m.Text(tDot, m.NewStyle().W(2).H(1).Fixed().FGColor(tCol).NoWrapText()),
					m.Text(tTitle, m.NewStyle().FGColor(th.FG).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
				).Gap(0).Style(m.NewStyle().W(provLabelColW).H(1).Fixed().Align(m.AlignCenter).Clip()),
				m.Text(usage, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				wsStatusCell(th, tLbl, tCol, wsBrowserStatusColW),
				m.Box(m.Props{Style: actionSt}, flushTextBtn("ws-mem-mng-"+tName, manageLbl, th.Primary, func() {
					if expMemTarget == tName {
						setExpMemTarget("")
					} else {
						setExpMemTarget(tName)
					}
					setMemAddOpen(false)
					setMemAddText("")
					setMemEditTarget("")
					setMemEditOrig("")
					setMemEditText("")
					setMemDelTarget("")
					setMemDelEntry("")
					setMemResetConfirm("")
				})),
			).Gap(mmRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("memt-"+tName))

			if expanded {
				addNote := func() {
					cli := p.app.Client()
					txt := strings.TrimSpace(memAddText)
					if cli == nil || memBusy {
						return
					}
					if txt == "" {
						p.app.Notify("warning", "Memory", "Note text is required.")
						return
					}
					if !memBusyRef.Current.CompareAndSwap(false, true) {
						return
					}
					setMemBusy(true)
					go func() {
						defer func() {
							memBusyRef.Current.Store(false)
							setMemBusy(false)
						}()
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Add(ctx, &memoryv1.AddRequest{
							Profile: p.profile,
							Target:  tName,
							Text:    txt,
						})
						if err != nil {
							p.app.Notify("error", "Memory", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Note added."))
						setMemAddText("")
						setMemAddOpen(false)
						reloadMemoryMedia()
					}()
				}

				var topBtns []m.Node
				addBtnLbl := "+ Add note"
				addBtnVar := m.ButtonSolid
				addBtnRole := m.RolePrimary
				if memAddOpen {
					addBtnLbl = "Close"
					addBtnVar = m.ButtonFlat
					addBtnRole = m.RoleDefault
				}
				topBtns = append(topBtns, uiBtn("ws-mem-add-tog-"+tName, addBtnLbl, addBtnVar, addBtnRole, memBusy, func() {
					setMemAddOpen(!memAddOpen)
					setMemResetConfirm("")
				}))
				if tName != "" && memResetConfirm == tName {
					topBtns = append(topBtns,
						uiBtnLoading("ws-mem-rstok-"+tName, "Confirm Reset", m.ButtonSolid, m.RoleDanger, memBusy, memBusy, func() {
							cli := p.app.Client()
							if cli == nil || memBusy || !memBusyRef.Current.CompareAndSwap(false, true) {
								return
							}
							setMemBusy(true)
							go func() {
								defer func() {
									memBusyRef.Current.Store(false)
									setMemBusy(false)
								}()
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Reset(ctx, &memoryv1.ResetRequest{
									Profile: p.profile,
									Target:  tName,
								})
								if err != nil {
									p.app.Notify("error", "Memory", state.ErrorMessage(err))
									return
								}
								setMemResetConfirm("")
								p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), tTitle+" reset."))
								reloadMemoryMedia()
							}()
						}),
						uiBtn("ws-mem-rstno-"+tName, "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setMemResetConfirm("") }),
					)
				} else {
					topBtns = append(topBtns, uiBtn("ws-mem-rst-"+tName, "Reset", m.ButtonFlat, m.RoleDanger, memBusy || len(entries) == 0, func() {
						setMemResetConfirm(tName)
						setMemAddOpen(false)
					}))
				}

				stackMemActs := rightInnerW > 0 && rightInnerW < wsMemStackRightW
				memPathLbl := cmp.Or(wsShortHomePath(state.CleanText(t.GetPath())), tTitle)
				var mgrLines []m.Node
				if stackMemActs || memResetConfirm == tName {
					mgrLines = append(mgrLines,
						m.Text(memPathLbl, m.NewStyle().WPct(100).FGColor(th.FGSecondary).Truncate()),
						m.HStack(topBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)),
					)
				} else {
					mgrLines = append(mgrLines, m.HStack(
						m.Text(memPathLbl, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
						m.HStack(topBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed()),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				}
				if memAddOpen {
					mgrLines = append(mgrLines, m.HStack(
						m.Input(m.InputProps{
							ID:          "ws-mem-add-in-" + tName,
							Value:       &memAddText,
							Placeholder: "Add a note entry…",
							AutoFocus:   true,
							Rounded:     m.RadiusNone,
							OnChange:    setMemAddText,
							OnKeyDown: wsEscapeKey(func() {
								setMemAddOpen(false)
								setMemAddText("")
							}),
							OnSubmit: func(string) { addNote() },
							Style:    formInputStyle(th).Grow(1).MinW(0),
						}),
						uiBtnLoading("ws-mem-add-go-"+tName, "Save", m.ButtonSolid, m.RolePrimary, memBusy || strings.TrimSpace(memAddText) == "", memBusy, addNote),
						uiBtn("ws-mem-add-can-"+tName, "Cancel", m.ButtonFlat, m.RoleDefault, false, func() {
							setMemAddOpen(false)
							setMemAddText("")
						}),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				}
				if len(entries) == 0 {
					mgrLines = append(mgrLines, m.Text("No entries", m.NewStyle().FGColor(th.FGSecondary)))
				}
				for idx, rawEntry := range entries {
					ent := rawEntry
					entIdx := idx
					isEditing := tName != "" && memEditTarget == tName && memEditOrig == ent
					isConfirmDel := tName != "" && memDelTarget == tName && memDelEntry == ent
					if isEditing {
						saveEdit := func() {
							cli := p.app.Client()
							nextTxt := strings.TrimSpace(memEditText)
							if cli == nil || memBusy {
								return
							}
							if nextTxt == "" {
								p.app.Notify("warning", "Memory", "Entry text cannot be empty; use Delete to remove it.")
								return
							}
							if !memBusyRef.Current.CompareAndSwap(false, true) {
								return
							}
							setMemBusy(true)
							go func() {
								defer func() {
									memBusyRef.Current.Store(false)
									setMemBusy(false)
								}()
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Edit(ctx, &memoryv1.EditRequest{
									Profile: p.profile,
									Target:  tName,
									Entry:   ent,
									Text:    nextTxt,
								})
								if err != nil {
									p.app.Notify("error", "Memory", state.ErrorMessage(err))
									return
								}
								p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Entry updated."))
								setMemEditTarget("")
								setMemEditOrig("")
								setMemEditText("")
								reloadMemoryMedia()
							}()
						}
						mgrLines = append(mgrLines, m.HStack(
							m.Input(m.InputProps{
								ID:        fmt.Sprintf("ws-mem-edit-in-%s-%d", tName, entIdx),
								Value:     &memEditText,
								AutoFocus: true,
								Rounded:   m.RadiusNone,
								OnChange:  setMemEditText,
								OnKeyDown: wsEscapeKey(func() {
									setMemEditTarget("")
									setMemEditOrig("")
									setMemEditText("")
								}),
								OnSubmit: func(string) { saveEdit() },
								Style:    formInputStyle(th).Grow(1).MinW(0),
							}),
							uiBtnLoading(fmt.Sprintf("ws-mem-edit-sv-%s-%d", tName, entIdx), "Save", m.ButtonSolid, m.RolePrimary, memBusy, memBusy, saveEdit),
							uiBtn(fmt.Sprintf("ws-mem-edit-no-%s-%d", tName, entIdx), "Cancel", m.ButtonFlat, m.RoleDefault, false, func() {
								setMemEditTarget("")
								setMemEditOrig("")
								setMemEditText("")
							}),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("meme-%s-%d", tName, entIdx)))
						continue
					}
					var entActs []m.Node
					if isConfirmDel {
						entActs = append(entActs,
							uiBtnLoading(fmt.Sprintf("ws-mem-delok-%s-%d", tName, entIdx), "Confirm Delete", m.ButtonSolid, m.RoleDanger, memBusy, memBusy, func() {
								cli := p.app.Client()
								if cli == nil || memBusy || !memBusyRef.Current.CompareAndSwap(false, true) {
									return
								}
								setMemBusy(true)
								go func() {
									defer func() {
										memBusyRef.Current.Store(false)
										setMemBusy(false)
									}()
									ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
									defer cancel()
									resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Remove(ctx, &memoryv1.RemoveRequest{
										Profile: p.profile,
										Target:  tName,
										Entry:   ent,
									})
									if err != nil {
										p.app.Notify("error", "Memory", state.ErrorMessage(err))
										return
									}
									p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Entry deleted."))
									setMemDelTarget("")
									setMemDelEntry("")
									reloadMemoryMedia()
								}()
							}),
							uiBtn(fmt.Sprintf("ws-mem-delno-%s-%d", tName, entIdx), "Cancel", m.ButtonFlat, m.RoleDefault, false, func() {
								setMemDelTarget("")
								setMemDelEntry("")
							}),
						)
					} else {
						entActs = append(entActs,
							uiBtn(fmt.Sprintf("ws-mem-ed-%s-%d", tName, entIdx), "Edit", m.ButtonText, m.RolePrimary, memBusy, func() {
								if memBusy {
									return
								}
								setMemEditTarget(tName)
								setMemEditOrig(ent)
								setMemEditText(ent)
								setMemDelTarget("")
								setMemDelEntry("")
							}),
							uiBtn(fmt.Sprintf("ws-mem-del-%s-%d", tName, entIdx), "Delete", m.ButtonText, m.RoleDanger, memBusy, func() {
								if memBusy {
									return
								}
								setMemDelTarget(tName)
								setMemDelEntry(ent)
								setMemEditTarget("")
								setMemEditOrig("")
							}),
						)
					}
					entSummary := "· " + wsOneLineSummary(ent)
					if stackMemActs || isConfirmDel {
						mgrLines = append(mgrLines, m.VStack(
							m.Text(entSummary, m.NewStyle().WPct(100).FGColor(th.FG).WrapMode(m.WrapWord)),
							m.HStack(entActs...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)),
						).Gap(0).Style(m.NewStyle().WPct(100)).Key(fmt.Sprintf("meme-%s-%d", tName, entIdx)))
					} else {
						mgrLines = append(mgrLines, m.HStack(
							m.Text(entSummary, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
							m.HStack(entActs...).Gap(L.GapInline).Style(m.NewStyle().Fixed()),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("meme-%s-%d", tName, entIdx)))
					}
				}
				memRows = append(memRows, wsKeyed("memm-"+tName, cardBoxColored(L, th, th.Primary, true, mgrLines...)))
			}
		}

		pendingMem := memState.GetPending()
		if len(pendingMem) > 0 {
			anyPendBusy := memPendBusy != ""
			memRows = append(memRows, microLabel(th, fmt.Sprintf("Pending approvals (%d)", len(pendingMem))))
			for _, item := range pendingMem {
				st := item
				sid := st.GetId()
				appLoading := sid != "" && memPendBusy == "app:"+sid
				rejLoading := sid != "" && memPendBusy == "rej:"+sid
				hdrParts := []m.Node{
					m.Text(cmp.Or(wsCleanLabel(st.GetTarget()), "Notes"), m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				}
				if orig := wsCleanLabel(st.GetOrigin()); orig != "" {
					hdrParts = append(hdrParts, statusTag(th, orig, th.Primary))
				}
				if created := wsFormatTime(st.GetCreated()); created != "" {
					hdrParts = append(hdrParts, m.Text(created, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
				}
				var diffLines []m.Node
				diffLines = append(diffLines, m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				changes := st.GetChanges()
				showAll := sid != "" && memPendExpand == sid
				limit := len(changes)
				if !showAll && limit > 3 {
					limit = 3
				}
				for idx := 0; idx < limit; idx++ {
					ch := changes[idx]
					if bef := wsOneLineSummary(ch.GetBefore()); bef != "" {
						diffLines = append(diffLines, m.Text("- "+bef, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
					}
					if aft := wsOneLineSummary(ch.GetAfter()); aft != "" {
						diffLines = append(diffLines, m.Text("+ "+aft, m.NewStyle().FGColor(th.Success).WrapMode(m.WrapWord)))
					}
				}
				if len(changes) > 3 {
					moreLbl := fmt.Sprintf("+%d more %s", len(changes)-3, func() string {
						if len(changes)-3 == 1 {
							return "change"
						}
						return "changes"
					}())
					if showAll {
						moreLbl = "Show fewer changes"
					}
					diffLines = append(diffLines, flushTextBtn("ws-mem-more-"+sid, moreLbl, th.Primary, func() {
						if memPendExpand == sid {
							setMemPendExpand("")
						} else {
							setMemPendExpand(sid)
						}
					}))
				}
				diffLines = append(diffLines, m.HStack(
					uiBtnLoading("ws-mem-app-"+sid, "Approve", m.ButtonSolid, m.RolePrimary, anyPendBusy, appLoading, func() {
						cli := p.app.Client()
						if cli == nil || anyPendBusy || !memPendBusyRef.Current.CompareAndSwap(false, true) {
							return
						}
						setMemPendBusy("app:" + sid)
						go func() {
							defer func() {
								memPendBusyRef.Current.Store(false)
								setMemPendBusy("")
							}()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Approve(ctx, &memoryv1.PendingRequest{
								Profile: p.profile, Id: sid,
							})
							if err != nil {
								p.app.Notify("error", "Memory", state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Memory change approved."))
							reloadMemoryMedia()
						}()
					}),
					uiBtnLoading("ws-mem-rej-"+sid, "Reject", m.ButtonFlat, m.RoleDanger, anyPendBusy, rejLoading, func() {
						cli := p.app.Client()
						if cli == nil || anyPendBusy || !memPendBusyRef.Current.CompareAndSwap(false, true) {
							return
						}
						setMemPendBusy("rej:" + sid)
						go func() {
							defer func() {
								memPendBusyRef.Current.Store(false)
								setMemPendBusy("")
							}()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := memoryv1connect.NewMemoryServiceClient(cli.Conn()).Reject(ctx, &memoryv1.PendingRequest{
								Profile: p.profile, Id: sid,
							})
							if err != nil {
								p.app.Notify("error", "Memory", state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", "Memory", cmp.Or(state.CleanText(resp.GetMessage()), "Memory change rejected."))
							reloadMemoryMedia()
						}()
					}),
				).Gap(L.GapInline))
				memRows = append(memRows, wsKeyed("memp-"+sid, cardBoxColored(L, th, th.Warning, true, diffLines...)))
			}
		} else if memState.GetApproval() {
			memRows = append(memRows, m.Text("None pending", m.NewStyle().FGColor(th.FGSecondary)))
		}
	}
	rightNodes = append(rightNodes, m.VStack(memRows...).Gap(0).Style(m.NewStyle().WPct(100)))

	// 2. Browser section
	brDotGlyph, brDotCol, brDotLbl := "◦", th.FGSecondary, "Disconnected"
	if brConnected {
		brDotGlyph, brDotCol, brDotLbl = "●", th.Success, "Connected"
	}
	var brDiscBtn m.Node
	if brConnected {
		brDiscBusy := pmBusy.has("br:disc")
		brDiscBtn = uiBtnLoading("ws-br-disc", "Disconnect", m.ButtonText, m.RoleDanger, brDiscBusy, pmBusy.is("br:disc", "disconnect"), func() {
			cli := p.app.Client()
			if cli == nil {
				return
			}
			unlock, ok := pmBusy.tryLock("br:disc", "disconnect")
			if !ok {
				return
			}
			go func() {
				defer unlock()
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				resp, err := browserv1connect.NewBrowserServiceClient(cli.Conn()).Disconnect(ctx, &browserv1.DisconnectRequest{
					Profile: p.profile,
				})
				if err != nil {
					p.app.Notify("error", "Browser", state.ErrorMessage(err))
					return
				}
				if resp.GetHeld() {
					p.app.Notify("warning", "Browser", cmp.Or(state.CleanText(resp.GetNote()), "Browser remains attached via environment variable."))
				} else {
					p.app.Notify("success", "Browser", cmp.Or(state.CleanText(resp.GetNote()), "Browser disconnected."))
				}
				reloadMemoryMedia()
			}()
		})
	}
	brRows := []m.Node{
		wsMicroHeaderRow(L, th, "Browser",
			statusDot(th, brDotGlyph, brDotLbl, brDotCol, brDotCol, m.Color{}),
			brDiscBtn,
		),
	}
	if brErr != "" {
		brRows = append(brRows, wsEmptyOrErr(th, false, "", brErr, brUnimpl, ""))
	} else {
		if brConnected && brStatus.GetUrl() != "" {
			brRows = append(brRows, m.Text("Endpoint: "+state.CleanText(brStatus.GetUrl()), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
		}
		if len(brServices.GetServices()) == 0 {
			if brLoading {
				brRows = append(brRows, m.Spinner(m.SpinnerProps{Label: "Loading browser providers…"}))
			} else if !brConnected {
				brRows = append(brRows, m.Text("No browser providers", m.NewStyle().FGColor(th.FGSecondary)))
			}
		}
		for _, item := range brServices.GetServices() {
			bs := item
			bName := bs.GetName()
			bKey := cmp.Or(bName, "local")
			bTitle := cmp.Or(state.CleanText(bs.GetTitle()), bName, "Local")
			stLbl, stCol, needsCfg := wsBrowserState(th, bs, brConnected)
			var actBtn m.Node
			if !needsCfg && bs.GetReady() && !bs.GetChosen() {
				brUseBusy := pmBusy.has("br:use")
				setVal := bName
				if strings.EqualFold(strings.TrimSpace(bName), "local") {
					setVal = ""
				}
				actBtn = uiBtnLoading("ws-br-use-"+bKey, "Use", m.ButtonText, m.RolePrimary, brUseBusy, pmBusy.is("br:use", bKey), func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					unlock, ok := pmBusy.tryLock("br:use", bKey)
					if !ok {
						return
					}
					go func() {
						defer unlock()
						ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
						defer cancel()
						resp, err := configv1connect.NewConfigServiceClient(cli.Conn()).Set(ctx, &configv1.SetRequest{
							Profile: p.profile,
							Key:     "browser.cloud_provider",
							Value:   setVal,
						})
						if err != nil {
							p.app.Notify("error", "Browser", state.ErrorMessage(err))
							return
						}
						p.app.Notify("success", "Browser", cmp.Or(state.CleanText(resp.GetNote()), "Browser set to "+bTitle+"."))
						reloadMemoryMedia()
					}()
				})
			} else if needsCfg && p.openSettings != nil {
				sec := cmp.Or(bs.GetSection(), "browser")
				firstKey := ""
				if keys := bs.GetKeys(); len(keys) > 0 {
					firstKey = keys[0]
				}
				actBtn = flushTextBtn("ws-br-cfg-"+bKey, "Configure", th.Primary, func() {
					p.openSettings(sec, firstKey)
				})
			}
			about := wsOneLineSummary(cmp.Or(bs.GetAbout(), bs.GetGroup()))
			if brDescBudget > 0 {
				about = wsTruncateClean(about, brDescBudget)
			}
			actionSt := m.NewStyle().W(wsBrowserActionColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
			var actionSlot m.Node
			if actBtn != nil {
				actionSlot = m.Box(m.Props{Style: actionSt}, actBtn)
			} else {
				actionSlot = m.Box(m.Props{Style: actionSt})
			}
			brRows = append(brRows, m.HStack(
				m.Text(bTitle, m.NewStyle().FGColor(th.FG).Bold().W(provLabelColW).Fixed().NoWrapText().Truncate()),
				m.Text(about, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
				wsStatusCell(th, stLbl, stCol, wsBrowserStatusColW),
				actionSlot,
			).Gap(mmRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key("brs-"+bKey))
		}
	}
	rightNodes = append(rightNodes, m.Divider(), m.VStack(brRows...).Gap(0).Style(m.NewStyle().WPct(100)))

	// 3. Image & Video Generation sections
	renderGenGroup := func(title string, kind generatev1.Kind, resp *generatev1.ListResponse, loading bool, errMsg string, unimpl bool, emptyMsg string, extraBtn m.Node) m.Node {
		var hdrTrailing []m.Node
		if resp != nil {
			anyReady := false
			for _, sv := range resp.GetServices() {
				switch sv.GetState() {
				case generatev1.State_STATE_IN_USE, generatev1.State_STATE_READY, generatev1.State_STATE_FREE:
					anyReady = true
				}
				if anyReady {
					break
				}
			}
			if !resp.GetOn() && kind == generatev1.Kind_KIND_VIDEO {
				hdrTrailing = append(hdrTrailing, m.Text("Disabled", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
			} else if serving := state.CleanText(resp.GetServing()); serving != "" {
				hdrTrailing = append(hdrTrailing, m.Text("Serving: "+serving, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
			} else if chosen := state.CleanText(resp.GetChosen()); chosen != "" {
				hdrTrailing = append(hdrTrailing, m.Text("Selected: "+chosen+" (not ready)", m.NewStyle().FGColor(th.Warning).NoWrapText().Fixed()))
			} else if len(resp.GetServices()) > 0 {
				if anyReady && state.CleanText(resp.GetHindrance()) == "" {
					hdrTrailing = append(hdrTrailing, m.Text("Serving: Auto", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
				} else if !anyReady {
					hdrTrailing = append(hdrTrailing, m.Text("None ready", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
				}
			}
		}
		if extraBtn != nil {
			hdrTrailing = append(hdrTrailing, extraBtn)
		}
		grpRows := []m.Node{
			wsMicroHeaderRow(L, th, title, hdrTrailing...),
		}
		if resp == nil {
			grpRows = append(grpRows, wsEmptyOrErr(th, loading, "Loading "+strings.ToLower(title)+"…", errMsg, unimpl, emptyMsg))
		} else {
			if h := wsVisibleGenHindrance(resp); h != "" {
				grpRows = append(grpRows, m.Text(h, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
			services := resp.GetServices()
			if len(services) == 0 {
				grpRows = append(grpRows, wsEmptyOrErr(th, false, "", errMsg, unimpl, emptyMsg))
			}
			for _, item := range services {
				sv := item
				sName := sv.GetName()
				chosen := sv.GetChosen() || (resp.GetChosen() != "" && strings.EqualFold(resp.GetChosen(), sName))
				stLbl, stCol, ready := wsGenState(th, sv.GetState(), sv.GetWords(), chosen)
				canChoose := ready && !chosen && sv.GetState() != generatev1.State_STATE_IN_USE
				genDesc := wsOneLineSummary(cmp.Or(sv.GetDescription(), sv.GetProviderTitle()))
				if genDescBudget > 0 {
					genDesc = wsTruncateClean(genDesc, genDescBudget)
				}
				var actBtn m.Node
				if canChoose {
					genScope := fmt.Sprintf("gen:%d", kind)
					genBusy := pmBusy.has(genScope)
					actBtn = uiBtnLoading(fmt.Sprintf("ws-gen-%d-%s", kind, sName), "Use", m.ButtonText, m.RolePrimary, genBusy, pmBusy.is(genScope, sName), func() {
						cli := p.app.Client()
						if cli == nil {
							return
						}
						unlock, ok := pmBusy.tryLock(genScope, sName)
						if !ok {
							return
						}
						go func() {
							defer unlock()
							ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
							defer cancel()
							resp, err := generatev1connect.NewGenerateServiceClient(cli.Conn()).Choose(ctx, &generatev1.ChooseRequest{
								Profile: p.profile, Kind: kind, Service: sName,
							})
							if err != nil {
								p.app.Notify("error", title, state.ErrorMessage(err))
								return
							}
							p.app.Notify("success", title, cmp.Or(state.CleanText(resp.GetNote()), "Selected "+sName+"."))
							reloadMemoryMedia()
						}()
					})
				} else if !ready && sv.GetSection() != "" && p.openSettings != nil {
					sec, key := sv.GetSection(), sv.GetKey()
					actBtn = flushTextBtn(fmt.Sprintf("ws-gen-cfg-%d-%s", kind, sName), "Configure", th.Primary, func() {
						p.openSettings(sec, key)
					})
				}
				actionSt := m.NewStyle().W(wsGenActionColW).Fixed().Row().Align(m.AlignCenter).Justify(m.JustifyEnd)
				var actionSlot m.Node
				if actBtn != nil {
					actionSlot = m.Box(m.Props{Style: actionSt}, actBtn)
				} else {
					actionSlot = m.Box(m.Props{Style: actionSt})
				}
				grpRows = append(grpRows, m.HStack(
					m.Text(cmp.Or(state.CleanText(sv.GetTitle()), sName), m.NewStyle().FGColor(th.FG).Bold().W(provLabelColW).Fixed().NoWrapText().Truncate()),
					m.Text(genDesc, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					wsStatusCell(th, stLbl, stCol, wsGenStatusColW),
					actionSlot,
				).Gap(mmRowGap).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)).Key(fmt.Sprintf("gen-%d-%s", kind, sName)))
			}
		}
		return m.VStack(grpRows...).Gap(0).Style(m.NewStyle().WPct(100))
	}

	rightNodes = append(rightNodes, m.Divider(), renderGenGroup(
		"Image",
		generatev1.Kind_KIND_IMAGE,
		imgGen,
		imgLoading,
		imgGenErr,
		imgGenUnimpl,
		"No image providers",
		nil,
	))
	var vidToggle m.Node
	if vidGen != nil {
		vOn := vidGen.GetOn()
		vLbl := "Enable"
		vRole := m.RolePrimary
		if vOn {
			vLbl = "Disable"
			vRole = m.RoleDefault
		}
		vidBusy := pmBusy.has("gen:vid-tog")
		vidToggle = uiBtnLoading("ws-vid-tog", vLbl, m.ButtonText, vRole, vidBusy, pmBusy.is("gen:vid-tog", "toggle"), func() {
			cli := p.app.Client()
			if cli == nil {
				return
			}
			unlock, ok := pmBusy.tryLock("gen:vid-tog", "toggle")
			if !ok {
				return
			}
			go func() {
				defer unlock()
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				if _, err := generatev1connect.NewGenerateServiceClient(cli.Conn()).Videos(ctx, &generatev1.VideosRequest{
					Profile: p.profile, On: !vOn,
				}); err != nil {
					p.app.Notify("error", "Video Generation", state.ErrorMessage(err))
					return
				}
				reloadMemoryMedia()
			}()
		})
	}
	rightNodes = append(rightNodes, m.Divider(), renderGenGroup(
		"Video",
		generatev1.Kind_KIND_VIDEO,
		vidGen,
		vidLoading,
		vidGenErr,
		vidGenUnimpl,
		"No video providers",
		vidToggle,
	))

	rightBody := m.VStack(rightNodes...).Gap(mmGap).Style(
		m.NewStyle().WPct(100).PadTRBL(1, mmRightPad, mmBottomPad, L.PaneX),
	)

	rightPane := m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
		paneHeader(L, th, wsPaneTitle(th, "Memory, Browser & Media"), refreshBtn("ws-mm-ref", "Refresh", reloadMemoryMedia)),
		m.ScrollView(m.ScrollViewProps{
			ID: "ws-mm-scroll", Focusable: true, AutoFocus: true,
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(0, 0, 1, 0),
		}, rightBody),
	)

	if mmNarrow {
		stackedNodes := make([]m.Node, 0, len(leftNodes)+1+len(rightNodes))
		stackedNodes = append(stackedNodes, leftNodes...)
		stackedNodes = append(stackedNodes, m.Divider())
		stackedNodes = append(stackedNodes, rightNodes...)
		narrowHdrRight := wsHeaderWithRefresh(L, th,
			refreshBtn("ws-pm-ref", "Refresh", func() {
				reloadProjects(true)
				reloadMemoryMedia()
			}),
			wtHdrBtns...,
		)
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, wsPaneTitle(th, "Projects, Memory & Media"), narrowHdrRight),
			m.ScrollView(m.ScrollViewProps{
				ID: "ws-pm-stack", Focusable: true, AutoFocus: true,
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(0, 0, 1, 0),
			}, wsPaneWrapScroll(L, mmScrolls, stackedNodes...)),
		)
	}

	leftFlex, rightFlex := 1.0, 1.0
	if projWideSplit {
		leftFlex, rightFlex = 2.0, 3.0
	}
	colL := m.Box(m.Props{Style: m.NewStyle().Flex(leftFlex).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)}, leftPane)
	colR := m.Box(m.Props{Style: m.NewStyle().Flex(rightFlex).MinW(0).HPct(100).Col()}, rightPane)
	return m.HStack(colL, colR).Style(m.NewStyle().WPct(100).HPct(100).Clip())
})

// wsVisibleGenHindrance filters out redundant "none ready" boilerplate already shown in the section header.
func wsVisibleGenHindrance(resp *generatev1.ListResponse) string {
	if resp == nil {
		return ""
	}
	h := state.CleanText(resp.GetHindrance())
	if h == "" {
		return ""
	}
	low := strings.ToLower(h)
	if strings.Contains(low, "no image service is ready") ||
		strings.Contains(low, "no video service is ready") ||
		(strings.Contains(low, "not ready") && strings.Contains(low, "pick one below")) {
		return ""
	}
	return h
}

func wsMediaStatusRows(rep *statusv1.ReportResponse) (imgRow, vidRow *statusv1.Row) {
	if rep == nil {
		return nil, nil
	}
	secs := rep.GetSections()
	for _, sec := range secs {
		name := strings.ToLower(strings.TrimSpace(sec.GetName()))
		title := strings.ToLower(strings.TrimSpace(sec.GetTitle()))
		if len(secs) > 1 && name != "" && name != "media" && title != "media" {
			continue
		}
		for _, row := range sec.GetRows() {
			switch strings.ToLower(strings.TrimSpace(state.CleanText(row.GetLabel()))) {
			case "images":
				imgRow = row
			case "videos":
				vidRow = row
			}
		}
	}
	return imgRow, vidRow
}

func wsExtractChosenProvider(resp *configv1.GetResponse) string {
	st := resp.GetSetting()
	if st == nil {
		return ""
	}
	for _, opt := range st.GetOptions() {
		if opt.GetCurrent() {
			val := strings.TrimSpace(opt.GetValue())
			if val == "" || strings.EqualFold(val, "auto") || strings.EqualFold(val, "null") {
				return ""
			}
			return val
		}
	}
	raw := strings.TrimSpace(st.GetValue())
	if unq, err := strconv.Unquote(raw); err == nil {
		raw = strings.TrimSpace(unq)
	} else {
		raw = strings.Trim(raw, `"'`)
	}
	if raw == "" || strings.EqualFold(raw, "auto") || strings.EqualFold(raw, "null") {
		return ""
	}
	return raw
}

func wsMergeGenStatus(resp *generatev1.ListResponse, kind generatev1.Kind, statusRow *statusv1.Row, chosen string) *generatev1.ListResponse {
	if resp == nil {
		return nil
	}
	resp.On = kind != generatev1.Kind_KIND_VIDEO
	if chosen != "" {
		resp.Chosen = chosen
	}
	byLabel := make(map[string]*statusv1.Row)
	if statusRow != nil {
		val := strings.TrimSpace(state.CleanText(statusRow.GetValue()))
		low := strings.ToLower(val)
		switch {
		case low == "disabled":
			resp.On = false
			resp.Serving = ""
		case strings.HasPrefix(low, "using "):
			resp.On = true
			title := strings.TrimSpace(val[len("using "):])
			if !strings.EqualFold(title, "none") {
				resp.Serving = title
			}
		case low == "no service available":
			resp.On = true
			resp.Serving = ""
		default:
			resp.On = statusRow.GetMark() != statusv1.Mark_MARK_OFF
		}
		var notes []string
		for _, n := range statusRow.GetNotes() {
			if clean := strings.TrimSpace(state.CleanText(n)); clean != "" {
				notes = append(notes, clean)
			}
		}
		if len(notes) > 0 {
			resp.Hindrance = strings.Join(notes, " ")
		}
		for _, cr := range statusRow.GetRows() {
			if lbl := strings.ToLower(strings.TrimSpace(state.CleanText(cr.GetLabel()))); lbl != "" {
				byLabel[lbl] = cr
			}
		}
	}
	for _, sv := range resp.GetServices() {
		if chosen != "" && (strings.EqualFold(sv.GetName(), chosen) || strings.EqualFold(state.CleanText(sv.GetTitle()), chosen)) {
			sv.Chosen = true
		}
		var cr *statusv1.Row
		if titleKey := strings.ToLower(strings.TrimSpace(state.CleanText(sv.GetTitle()))); titleKey != "" {
			cr = byLabel[titleKey]
		}
		if cr == nil {
			if nameKey := strings.ToLower(strings.TrimSpace(sv.GetName())); nameKey != "" {
				cr = byLabel[nameKey]
			}
		}
		if cr != nil {
			raw := strings.TrimSpace(state.CleanText(cr.GetValue()))
			sv.Words = raw
			sv.State = wsParseGenState(raw, cr.GetMark(), sv.GetKey() != "")
			if sv.State == generatev1.State_STATE_IN_USE && resp.Serving == "" {
				resp.Serving = cmp.Or(state.CleanText(sv.GetTitle()), sv.GetName())
			}
			continue
		}
		if sv.GetKey() != "" {
			sv.State = generatev1.State_STATE_NEEDS_KEY
		} else {
			sv.State = generatev1.State_STATE_NOT_CONNECTED
		}
	}
	return resp
}

func wsParseGenState(raw string, mark statusv1.Mark, hasKey bool) generatev1.State {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "in use":
		return generatev1.State_STATE_IN_USE
	case "ready":
		return generatev1.State_STATE_READY
	case "free":
		return generatev1.State_STATE_FREE
	case "needs an api key", "needs api key", "needs key":
		return generatev1.State_STATE_NEEDS_KEY
	case "not connected":
		return generatev1.State_STATE_NOT_CONNECTED
	case "needs setup":
		return generatev1.State_STATE_NEEDS_SETUP
	}
	if mark == statusv1.Mark_MARK_GOOD {
		return generatev1.State_STATE_IN_USE
	}
	if hasKey {
		return generatev1.State_STATE_NEEDS_KEY
	}
	return generatev1.State_STATE_NOT_CONNECTED
}

func wsBrowserState(th m.Theme, bs *browserv1.Service, connected bool) (label string, col m.Color, needsCfg bool) {
	raw := strings.ToLower(strings.TrimSpace(state.CleanText(bs.GetState())))
	chosen := bs.GetChosen()
	unreadyRaw := false
	switch raw {
	case "needs_api_key", "needs an api key", "needs api key", "needs_key",
		"needs_setup", "needs setup",
		"not_answering", "not answering", "silent",
		"not_ready", "not ready":
		unreadyRaw = true
	}
	if chosen && bs.GetReady() && !unreadyRaw {
		if connected {
			return "In use", th.Success, false
		}
		return "Selected", m.Mix(th.FG, th.Success, 0.55), false
	}
	optCol := th.FGSecondary
	if chosen {
		optCol = th.Warning
	}
	switch raw {
	case "needs_api_key", "needs an api key", "needs api key", "needs_key":
		return "Needs API key", optCol, true
	case "needs_setup", "needs setup":
		return "Needs setup", optCol, true
	case "not_answering", "not answering", "silent":
		return "Not answering", th.Warning, chosen
	case "ready":
		if chosen {
			if connected {
				return "In use", th.Success, false
			}
			return "Selected", m.Mix(th.FG, th.Success, 0.55), false
		}
		return "Ready", th.Success, false
	case "":
		if bs.GetReady() {
			return "Ready", th.Success, false
		}
		return "Not ready", optCol, true
	default:
		if chosen && !bs.GetReady() {
			return cmp.Or(wsCleanLabel(raw), "Not ready"), th.Warning, true
		}
		return wsCleanLabel(raw), wsStateColor(th, raw), false
	}
}

func wsGenState(th m.Theme, st generatev1.State, words string, chosen bool) (label string, col m.Color, ready bool) {
	optCol := th.FGSecondary
	if chosen {
		optCol = th.Warning
	}
	switch st {
	case generatev1.State_STATE_IN_USE:
		return "In use", th.Success, true
	case generatev1.State_STATE_READY:
		if chosen {
			return "Selected", m.Mix(th.FG, th.Success, 0.55), true
		}
		return "Ready", th.Success, true
	case generatev1.State_STATE_FREE:
		if chosen {
			return "Selected", m.Mix(th.FG, th.Success, 0.55), true
		}
		return "Free", th.Success, true
	case generatev1.State_STATE_NEEDS_KEY:
		return "Needs API key", optCol, false
	case generatev1.State_STATE_NOT_CONNECTED:
		return "Not connected", optCol, false
	case generatev1.State_STATE_NEEDS_SETUP:
		return "Needs setup", optCol, false
	default:
		return cmp.Or(state.CleanText(words), "Unknown"), th.FGSecondary, false
	}
}
