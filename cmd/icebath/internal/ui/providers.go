package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	llamacppv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
)

const (
	provInputMaxW           = 64  // Caps form inputs so fields stay readable on wide terminals.
	provTwoColBreakpoint    = 150 // Minimum pane width for 2-column sign-in method cards.
	provTwoColMaxW          = 152 // Maximum width for 2-column sign-in method grids.
	provSplitBreakpoint     = 110 // Minimum pane width for side-by-side Local Models and Voice panes.
	provNarrowBreakpoint    = 96  // Below this width, Providers uses a Providers/Details switcher.
	voiceHeaderCompactBreak = 62  // Below this inner card width, move TTS/STT/Wake secondary metadata or buttons to line 2.
)

type provSubProps struct {
	app          *state.App
	layout       Layout
	paneW        int
	embedded     bool
	focusSeq     uint64
	linkRev      uint64
	profile      string
	openChat     func()
	onSubContext func(string)
}

type provEntry struct {
	Key      string
	Prov     *providerv1.Provider
	Spec     *providerv1.Spec
	Header   string
	IsHeader bool
	IsSpacer bool
}

type signInAskPrompt struct {
	Seq     uint64
	Kind    string // "ask", "file", or "paste"
	Text    string
	Secret  bool
	File    bool
	Refused string
	ReplyCh chan signInReply
}

type signInReply struct {
	Value string
	Err   error
}

type signInFlowState struct {
	Active       bool
	Title        string
	ProviderName string
	MethodTitle  string
	KeyEnvs      []string
	Lines        []string
	Link         string
	Code         string
	Stage        string
	Prompts      []*signInAskPrompt
	DoneMsg      string
	ErrorMsg     string
	Advice       []string
}

// uiAtomicString stores a string safely across render and async RPC goroutines.
type uiAtomicString struct {
	p atomic.Pointer[string]
}

func (s *uiAtomicString) Load() string {
	if s == nil {
		return ""
	}
	if v := s.p.Load(); v != nil {
		return *v
	}
	return ""
}

func (s *uiAtomicString) Store(v string) {
	if s == nil {
		return
	}
	if v == "" {
		s.p.Store(nil)
		return
	}
	val := v
	s.p.Store(&val)
}

func (s *uiAtomicString) Swap(v string) string {
	if s == nil {
		return ""
	}
	var next *string
	if v != "" {
		val := v
		next = &val
	}
	if prev := s.p.Swap(next); prev != nil {
		return *prev
	}
	return ""
}

func (s *uiAtomicString) ClearIf(match ...string) bool {
	if s == nil || len(match) == 0 {
		return false
	}
	for {
		cur := s.p.Load()
		if cur == nil {
			return false
		}
		matched := false
		for _, want := range match {
			if *cur == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
		if s.p.CompareAndSwap(cur, nil) {
			return true
		}
	}
}

// provPendingFocus tracks a deferred focus target along with its triggering source
// control and optional park control so transient click or park focus events do not clear it.
type provPendingFocus struct {
	target string
	source string
	park   string
}

func (pf *provPendingFocus) allows(id string) bool {
	if pf == nil || id == "" {
		return false
	}
	return id == pf.target ||
		(pf.source != "" && id == pf.source) ||
		(pf.park != "" && id == pf.park)
}

// uiPendingFocus stores a provPendingFocus safely across render and async RPC goroutines.
type uiPendingFocus struct {
	p atomic.Pointer[provPendingFocus]
}

func (f *uiPendingFocus) Load() *provPendingFocus {
	if f == nil {
		return nil
	}
	return f.p.Load()
}

func (f *uiPendingFocus) Target() string {
	if pf := f.Load(); pf != nil {
		return pf.target
	}
	return ""
}

func (f *uiPendingFocus) Set(target, source, park string) {
	if f == nil {
		return
	}
	if target == "" {
		f.p.Store(nil)
		return
	}
	f.p.Store(&provPendingFocus{
		target: target,
		source: source,
		park:   park,
	})
}

func (f *uiPendingFocus) Clear() {
	if f == nil {
		return
	}
	f.p.Store(nil)
}

func (f *uiPendingFocus) ClearIf(match ...string) bool {
	if f == nil || len(match) == 0 {
		return false
	}
	for {
		cur := f.p.Load()
		if cur == nil {
			return false
		}
		matched := false
		for _, want := range match {
			if cur.target == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
		if f.p.CompareAndSwap(cur, nil) {
			return true
		}
	}
}

// seqBusyGate synchronizes single-flight async actions and invalidates stale responses across selection or profile changes.
type seqBusyGate struct {
	mu        sync.Mutex
	seq       atomic.Uint64
	activeSeq atomic.Uint64
}

func (g *seqBusyGate) tryStart() (uint64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeSeq.Load() != 0 {
		return 0, false
	}
	next := g.seq.Add(1)
	g.activeSeq.Store(next)
	return next, true
}

func (g *seqBusyGate) finish(seq uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeSeq.Load() == seq {
		g.activeSeq.Store(0)
	}
	return g.seq.Load() == seq
}

func (g *seqBusyGate) isCurrent(seq uint64) bool {
	return g.seq.Load() == seq
}

func (g *seqBusyGate) invalidate() {
	g.mu.Lock()
	g.seq.Add(1)
	g.activeSeq.Store(0)
	g.mu.Unlock()
}

func (g *seqBusyGate) isActive() bool {
	return g.activeSeq.Load() != 0
}

func (g *seqBusyGate) activeSeqValue() uint64 {
	return g.activeSeq.Load()
}

type busyToken struct {
	gen     uint64
	keySeq  uint64
	keyAtom *atomic.Uint64
}

func (t busyToken) keyCurrent() bool {
	return t.keyAtom != nil && t.keyAtom.Load() == t.keySeq
}

type confirmAction struct {
	Title   string
	Message string
	Confirm string
	Role    m.ColorRole
	Run     func()
}

type methodPickerState struct {
	ProvName    string
	ProvDisplay string
	AcctName    string
	AcctAuth    string
	Methods     []*providerv1.SignInMethod
}

type pendingReSignInStart struct {
	seq         uint64
	gen         uint64
	profile     string
	switchSeq   uint64
	rollbackSeq uint64
	provName    string
	provDisplay string
	acctName    string
	method      *providerv1.SignInMethod
}

type pendingMethodPickerOpen struct {
	seq         uint64
	gen         uint64
	profile     string
	switchSeq   uint64
	rollbackSeq uint64
	picker      *methodPickerState
}

type pendingPrimaryConfirmOpen struct {
	seq         uint64
	gen         uint64
	profile     string
	switchSeq   uint64
	rollbackSeq uint64
	provName    string
	confirm     *confirmAction
}

type pendingNarrowListReq struct {
	gen         uint64
	seq         uint64
	navSeq      uint64
	profile     string
	switchSeq   uint64
	rollbackSeq uint64
	claimFocus  bool
}

type primaryBusyState struct {
	guardSeq uint64
	saveSeq  uint64
}

type cloudListState struct {
	profile          string
	profileSwitchSeq uint64
	resp             *providerv1.ListResponse
	specs            []*providerv1.Spec
	loaded           bool
	loading          bool
	err              string
	detailRefresh    uint64
	resync           bool
}

type cloudDetailState struct {
	forKey         string
	methods        []*providerv1.SignInMethod
	methodsLoaded  bool
	methodsLoading bool
	methodsErr     string
	models         []string
	modelsLoaded   bool
	modelsErr      string
	resync         bool
}

type renameAccountState struct {
	ProvName    string
	ProvDisplay string
	AcctName    string
	Current     string
}

type cloudAddrState struct {
	editProv string
	draft    string
	keyDraft string
	needsKey bool
	err      string
	saving   bool
}

type cloudRenameState struct {
	acct   *renameAccountState
	saving bool
	err    string
}

// specGroupLabel returns a concise neutral category label for an unconfigured provider spec.
func specGroupLabel(sp *providerv1.Spec) string {
	switch sp.GetGroup() {
	case providerv1.SpecGroup_SPEC_GROUP_FOUND:
		return "Found locally"
	case providerv1.SpecGroup_SPEC_GROUP_ONLINE:
		return "Cloud"
	case providerv1.SpecGroup_SPEC_GROUP_GATEWAYS:
		return "Gateway"
	case providerv1.SpecGroup_SPEC_GROUP_SELF_HOSTED:
		return "Self-hosted"
	}
	if sp.GetLocal() {
		return "Local"
	}
	return cmp.Or(state.CleanText(sp.GetGroupTitle()), "Available")
}

// specGroupRank returns a canonical display order for provider spec groups.
func specGroupRank(sp *providerv1.Spec) int {
	switch sp.GetGroup() {
	case providerv1.SpecGroup_SPEC_GROUP_FOUND:
		return 0
	case providerv1.SpecGroup_SPEC_GROUP_ONLINE:
		return 1
	case providerv1.SpecGroup_SPEC_GROUP_GATEWAYS:
		return 2
	case providerv1.SpecGroup_SPEC_GROUP_SELF_HOSTED:
		return 3
	}
	if sp.GetLocal() {
		return 4
	}
	return 5
}

// containsWord reports whether word appears as a standalone alphanumeric token in s.
func containsWord(s, word string) bool {
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if tok == word {
			return true
		}
	}
	return false
}

// tagRedundantWithTitle reports whether a short method tag duplicates or repeats the method title.
func tagRedundantWithTitle(tag, title string) bool {
	nt := strings.ToLower(strings.TrimSpace(tag))
	nw := strings.ToLower(strings.TrimSpace(title))
	if nt == "" || nw == "" {
		return true
	}
	if nt == nw || strings.Contains(nw, nt) {
		return true
	}
	if nt == "env var" && strings.Contains(nw, "environment") {
		return true
	}
	if nt == "cli" && strings.Contains(nw, "command line") {
		return true
	}
	if nt == "auth" && (strings.Contains(nw, "sign in") || strings.Contains(nw, "sign-in")) {
		return true
	}
	if nt == "local" && (strings.Contains(nw, "computer") || strings.Contains(nw, "this machine")) {
		return true
	}
	return false
}

// methodTagAndAction maps a sign-in method to a neutral non-action tag and a concise action verb.
func methodTagAndAction(mt *providerv1.SignInMethod) (string, string) {
	low := strings.ToLower(mt.GetType() + " " + mt.GetName() + " " + mt.GetTitle())
	if mt.GetOutside() {
		if strings.Contains(low, "cli") {
			return "CLI", "Guide"
		}
		return "External", "Guide"
	}
	switch mt.GetKind() {
	case providerv1.SignInKind_SIGN_IN_KIND_API_KEY:
		if mt.GetAsksFile() {
			return "File", "Choose file"
		}
		return "API key", "Enter"
	case providerv1.SignInKind_SIGN_IN_KIND_KEY_ENV:
		return "Env var", "Use env"
	case providerv1.SignInKind_SIGN_IN_KIND_SIGN_IN:
		switch {
		case strings.Contains(low, "token"):
			if containsWord(low, "run") {
				return "Token", "Run"
			}
			return "Token", "Paste"
		case strings.Contains(low, "oauth") || mt.GetLoopback() || mt.GetBrowser() != "":
			return "OAuth", "Continue"
		case strings.Contains(low, "cli"):
			if containsWord(low, "run") {
				return "CLI", "Run"
			}
			return "CLI", "Start"
		case mt.GetReadsComputer():
			return "Local", "Use local"
		case mt.GetAsksFile():
			return "File", "Choose file"
		case strings.Contains(low, "device") || strings.Contains(low, "code"):
			return "Device code", "Start"
		case containsWord(low, "run"):
			return "CLI", "Run"
		default:
			return "Auth", "Continue"
		}
	default:
		return "Auth", "Connect"
	}
}

// methodMatchesAuth reports whether a sign-in method matches an existing account's auth kind.
func methodMatchesAuth(mt *providerv1.SignInMethod, auth string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.ReplaceAll(s, "-", "_")
		return s
	}
	a := norm(auth)
	if a == "" {
		return false
	}
	t := norm(mt.GetType())
	if t != "" && (t == a || strings.Contains(t, a) || strings.Contains(a, t)) {
		return true
	}
	switch a {
	case "api_key":
		return mt.GetKind() == providerv1.SignInKind_SIGN_IN_KIND_API_KEY
	case "key_env":
		return mt.GetKind() == providerv1.SignInKind_SIGN_IN_KIND_KEY_ENV
	default:
		return strings.Contains(a, "oauth") && mt.GetKind() == providerv1.SignInKind_SIGN_IN_KIND_SIGN_IN
	}
}

// primaryMethodIndex picks the single recommended method index to style as the solid primary CTA.
func primaryMethodIndex(methods []*providerv1.SignInMethod, preferAuth string) int {
	if preferAuth != "" {
		for i, mt := range methods {
			if !mt.GetOutside() && methodMatchesAuth(mt, preferAuth) {
				return i
			}
		}
	}
	for i, mt := range methods {
		if !mt.GetOutside() {
			return i
		}
	}
	return -1
}

// humanizeAccountState formats raw backend status identifiers into readable labels.
func humanizeAccountState(stateLabel, status string) string {
	raw := cmp.Or(strings.TrimSpace(stateLabel), strings.TrimSpace(status), "configured")
	if !strings.Contains(raw, "_") && raw != strings.ToLower(raw) {
		return state.CleanText(raw)
	}
	switch strings.ToLower(raw) {
	case "ready":
		return "Ready"
	case "limited":
		return "Rate limited"
	case "needs_sign_in":
		return "Needs sign-in"
	case "dead":
		return "Expired"
	case "unavailable":
		return "Unavailable"
	case "configured":
		return "Configured"
	case "signed_in":
		return "Signed in"
	case "not_signed_in":
		return "Not signed in"
	case "not_connected":
		return "Not connected"
	case "connected":
		return "Connected"
	default:
		out := strings.ReplaceAll(raw, "_", " ")
		runes := []rune(out)
		if len(runes) > 0 {
			runes[0] = unicode.ToUpper(runes[0])
		}
		return string(runes)
	}
}

// isEnvVarPromptText reports whether a sign-in prompt asks for an environment variable name.
func isEnvVarPromptText(text string) bool {
	low := strings.ToLower(text)
	return strings.Contains(low, "environment variable") || strings.Contains(low, "env var")
}

// promptPlaceholder selects a contextual input placeholder for a sign-in prompt.
func promptPlaceholder(pr *signInAskPrompt, keyEnvs []string) string {
	if pr.Kind == "paste" {
		return "Paste browser URL…"
	}
	if pr.Kind == "file" {
		return "Enter local file path…"
	}
	if pr.Kind == "ask" && pr.File {
		return "Paste contents or enter server file path…"
	}
	if pr.File {
		return "Enter file path…"
	}
	low := strings.ToLower(pr.Text)
	switch {
	case isEnvVarPromptText(pr.Text):
		for _, k := range keyEnvs {
			if trimmed := strings.TrimSpace(k); trimmed != "" {
				return "e.g. " + trimmed
			}
		}
		return "Enter environment variable name…"
	case strings.Contains(low, "token"):
		return "Paste setup token…"
	case strings.Contains(low, "api key") || strings.Contains(low, "key"):
		return "Enter API key…"
	case strings.Contains(low, "url") || strings.Contains(low, "redirect"):
		return "Paste browser URL…"
	case strings.Contains(low, "code"):
		return "Enter verification code…"
	default:
		return "Enter value…"
	}
}

// renderKeyEnvLine displays provider environment variable names, highlighting set local variables.
func renderKeyEnvLine(th m.Theme, keys []string, checkLocalEnv bool) m.Node {
	if len(keys) == 0 {
		return nil
	}
	spans := make([]m.Span, 0, len(keys)*2+2)
	spans = append(spans, m.S("Env: ", m.NewStyle().FGColor(th.FGSecondary)))
	for i, k := range keys {
		if i > 0 {
			spans = append(spans, m.S(", ", m.NewStyle().FGColor(th.FGSecondary)))
		}
		st := m.NewStyle().FGColor(th.FGSecondary)
		label := k
		if checkLocalEnv && os.Getenv(k) != "" {
			st = m.NewStyle().FGColor(th.Success).Bold()
			label = k + " (set)"
		}
		spans = append(spans, m.S(label, st))
	}
	return m.RichText(m.Props{Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord)}, spans...)
}

// estimateWrappedLines computes wrapped line counts for text nodes inside a container width.
func estimateWrappedLines(width int, texts ...string) int {
	w := max(16, width)
	total := 0
	for _, txt := range texts {
		if txt == "" {
			continue
		}
		lines := m.WrapText(txt, w, m.WrapWord)
		if len(lines) == 0 {
			total++
		} else {
			total += len(lines)
		}
	}
	return total
}

// provDetailWrap pads the provider detail column, reserving ScrollGap only when scrolling.
// Wide 2-column method grids expand up to provTwoColMaxW columns so paired cards stay balanced and roomy.
func provDetailWrap(l Layout, scrolls, fullWidth bool, children ...m.Node) m.Node {
	topPad := l.PaneY
	if l.PaneX >= 2 {
		topPad = max(1, l.PaneY)
	}
	botPad := max(1, l.PaneY)
	maxW := l.MaxFormW
	if fullWidth {
		maxW = provTwoColMaxW
	}
	padR := l.PaneX
	if scrolls {
		padR = l.ScrollGap
	}
	return m.VStack(children...).Gap(l.GapBlock).Style(
		m.NewStyle().WPct(100).MaxW(maxW).PadTRBL(topPad, padR, botPad, l.PaneX),
	)
}

// estimateMethodCardH estimates the rendered row height of one compact sign-in method card.
func estimateMethodCardH(l Layout, cardW int, mt *providerv1.SignInMethod) int {
	innerW := max(16, cardW-l.CardX*2-2)
	rows := 1
	if about := cleanLocalGuidance(mt.GetAbout()); about != "" {
		rows += estimateWrappedLines(innerW, about)
	}
	if mt.GetOutside() && mt.GetElsewhere() != "" {
		rows += estimateWrappedLines(innerW, cleanLocalGuidance(mt.GetElsewhere()))
	}
	return rows + 2
}

// estimateMethodCardsH estimates the rendered row height of sign-in method cards or compact narrow rows.
func estimateMethodCardsH(l Layout, areaW int, list []*providerv1.SignInMethod, twoCol, compactRows bool) int {
	if len(list) == 0 {
		return 1
	}
	if compactRows {
		total := 0
		for i, mt := range list {
			if i > 0 {
				total++
			}
			rows := 1
			if about := cleanLocalGuidance(mt.GetAbout()); about != "" {
				rows += estimateWrappedLines(areaW, about)
			}
			if mt.GetOutside() && mt.GetElsewhere() != "" {
				rows += estimateWrappedLines(areaW, cleanLocalGuidance(mt.GetElsewhere()))
			}
			total += rows
		}
		return total
	}
	rowGap := l.GapBlock
	if twoCol && len(list) > 1 {
		gridW := min(provTwoColMaxW, areaW)
		colW := max(24, (gridW-l.GapCol)/2)
		total := 0
		for i := 0; i < len(list); i += 2 {
			if i > 0 {
				total += rowGap
			}
			h := estimateMethodCardH(l, colW, list[i])
			if i+1 < len(list) {
				h = max(h, estimateMethodCardH(l, colW, list[i+1]))
			}
			total += h
		}
		return total
	}
	total := 0
	for i, mt := range list {
		if i > 0 {
			total += rowGap
		}
		total += estimateMethodCardH(l, areaW, mt)
	}
	return total
}

type providersListProps struct {
	id           string
	items        []provEntry
	selectedIdx  int
	selectedKey  string
	resetKey     string
	layout       Layout
	autoFocus    bool
	listFocused  bool
	narrowSingle bool
	visH         int
	onSelect     func(int, provEntry)
	onActivate   func(int, provEntry)
}

var providersListComp = m.Component(func(c *m.Ctx, p providersListProps) m.Node {
	th := m.UseTheme(c)
	appHandle := m.UseApp(c)
	focus := m.UseFocus(c, m.FocusOpts{ID: p.id})
	measureRef, vpRect := m.UseMeasure(c)
	L := p.layout

	scrollTop, setScrollTop := m.UseState(c, 0)
	revealSeq, setRevealSeq := m.UseUpdater(c, uint64(0))
	prevSelIdxRef := m.UseRef(c, -1)
	prevSelKeyRef := m.UseRef(c, "")
	prevVisHRef := m.UseRef(c, -1)
	prevRevealSeqRef := m.UseRef(c, uint64(0))
	prevResetKeyRef := m.UseRef(c, p.resetKey)
	barHover, setBarHover := m.UseState(c, false)
	barGrabRef := m.UseRef(c, 0)

	// Claim one-shot mount focus in UseLayoutEffect to avoid a 1-frame focus flash.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if p.autoFocus && !anyUIModalOpen() && !topBarFocused.Load() && !isNavRailFocused() && appHandle.SetFocus != nil {
			appHandle.SetFocus(focus.ID)
		}
		return nil
	}, m.OnMount)

	isNonSel := func(e provEntry) bool { return e.IsHeader || e.IsSpacer }
	firstSel := -1
	lastSel := -1
	for i, e := range p.items {
		if isNonSel(e) {
			continue
		}
		if firstSel < 0 {
			firstSel = i
		}
		lastSel = i
	}
	selIdx := p.selectedIdx
	if selIdx < 0 || selIdx >= len(p.items) || isNonSel(p.items[selIdx]) {
		selIdx = firstSel
	}
	selKey := p.selectedKey
	if selKey == "" && selIdx >= 0 && selIdx < len(p.items) {
		selKey = p.items[selIdx].Key
	}

	visH := max(1, p.visH)
	if vpRect.H > 0 {
		visH = vpRect.H
	}
	maxScroll := max(0, len(p.items)-visH)
	scrolls := maxScroll > 0
	showBar := scrolls && visH >= 2

	m.UseEffect(c, func() m.Cleanup {
		if !showBar && barHover {
			setBarHover(false)
		}
		return nil
	}, showBar, barHover)

	// Always reveal the group header directly above the selected item on mount, selection
	// movement, filter/mode/profile reset, keyboard reveal, or viewport resize - never fighting OnWheel scrolling.
	revealIdx := selIdx
	if visH >= 2 && selIdx > 0 && p.items[selIdx-1].IsHeader {
		revealIdx = selIdx - 1
	}
	resetChanged := p.resetKey != prevResetKeyRef.Current
	shouldReveal := resetChanged ||
		selIdx != prevSelIdxRef.Current ||
		selKey != prevSelKeyRef.Current ||
		visH != prevVisHRef.Current ||
		revealSeq != prevRevealSeqRef.Current
	effTop := min(max(0, scrollTop), maxScroll)
	if resetChanged {
		effTop = 0
	}
	if shouldReveal && selIdx >= 0 {
		if revealIdx < effTop {
			effTop = revealIdx
		} else if selIdx >= effTop+visH {
			effTop = min(maxScroll, selIdx-visH+1)
		}
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		prevSelIdxRef.Current = selIdx
		prevSelKeyRef.Current = selKey
		prevVisHRef.Current = visH
		prevRevealSeqRef.Current = revealSeq
		prevResetKeyRef.Current = p.resetKey
		if scrollTop != effTop {
			setScrollTop(effTop)
		}
		return nil
	}, selIdx, selKey, visH, maxScroll, effTop, revealSeq, p.resetKey)

	selectRow := func(idx int) {
		if idx < 0 || idx >= len(p.items) || isNonSel(p.items[idx]) {
			return
		}
		if idx != selIdx && p.onSelect != nil {
			p.onSelect(idx, p.items[idx])
		}
	}

	stepSel := func(delta int) {
		if selIdx < 0 {
			return
		}
		step := 1
		if delta < 0 {
			step = -1
		}
		for j := selIdx + step; j >= 0 && j < len(p.items); j += step {
			if !isNonSel(p.items[j]) {
				selectRow(j)
				return
			}
		}
	}

	jumpSel := func(target int) {
		if len(p.items) == 0 {
			return
		}
		target = min(max(0, target), len(p.items)-1)
		if !isNonSel(p.items[target]) {
			selectRow(target)
			return
		}
		step := 1
		if target < selIdx {
			step = -1
		}
		for j := target + step; j >= 0 && j < len(p.items); j += step {
			if !isNonSel(p.items[j]) {
				selectRow(j)
				return
			}
		}
		for j := target - step; j >= 0 && j < len(p.items); j -= step {
			if !isNonSel(p.items[j]) {
				selectRow(j)
				return
			}
		}
	}

	rowRightPad := max(0, L.PaneX-1)
	if showBar {
		rowRightPad = L.ScrollGap
	}
	focused := p.listFocused || focus.Focused
	rowStyle := m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)
	selBG := unfocusedSelBG(th)

	endIdx := min(len(p.items), effTop+visH)
	visibleNodes := make([]m.Node, 0, max(0, endIdx-effTop))
	for i := effTop; i < endIdx; i++ {
		e := p.items[i]
		if e.IsSpacer {
			visibleNodes = append(visibleNodes, m.Box(m.Props{
				Key:   e.Key,
				Style: m.NewStyle().WPct(100).H(1).Fixed(),
			}))
			continue
		}
		if e.IsHeader {
			visibleNodes = append(visibleNodes, m.Box(m.Props{
				Key:   e.Key,
				Style: m.NewStyle().WPct(100).H(1).Fixed().Clip(),
			}, listGroupHeader(L, th, e.Header)))
			continue
		}

		selected := i == selIdx
		disclosureNode := func() m.Node {
			chevSt := m.NewStyle().Fixed().FGColor(th.FGSecondary).NoWrapText()
			if selected && focused {
				chevSt = chevSt.FGColor(th.FGHighlight).BGColor(th.FGHighlightBG)
			} else if selected {
				chevSt = chevSt.FGColor(th.FGSecondaryHover).BGColor(selBG)
			}
			return m.Text("›", chevSt)
		}

		var rowContent m.Node
		if e.Prov != nil {
			mark, markColor := "!", th.Warning
			if e.Prov.GetDisabled() {
				mark, markColor = "◦", th.FGSecondary
			} else if e.Prov.GetReady() {
				mark, markColor = "●", th.Success
			}
			markStyle := m.NewStyle().W(2).Fixed().FGColor(markColor)
			nameStyle := m.NewStyle().Grow(1).MinW(0).Truncate()
			if selected && focused {
				if e.Prov.GetDisabled() {
					markStyle = markStyle.FGColor(th.FGHighlight)
				} else {
					markStyle = markStyle.FGColor(selectedAccentFG(th, markColor, true))
				}
				markStyle = markStyle.BGColor(th.FGHighlightBG)
				nameStyle = nameStyle.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
			} else if selected {
				if e.Prov.GetDisabled() {
					markStyle = markStyle.FGColor(th.FGSecondaryHover)
				} else {
					markStyle = markStyle.FGColor(selectedAccentFG(th, markColor, true))
				}
				markStyle = markStyle.BGColor(selBG)
				nameStyle = nameStyle.FGColor(th.FGHighlight).BGColor(selBG)
			}
			name := cmp.Or(state.CleanText(e.Prov.GetDisplayName()), e.Prov.GetName())
			leftPart := m.HStack(
				m.Text(mark, markStyle),
				m.Text(name, nameStyle),
			).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
			parts := []m.Node{leftPart}
			if p.narrowSingle {
				parts = append(parts, disclosureNode())
			}
			rowContent = listRowFocus(L, th, selected, focused, rowRightPad, m.HStack(parts...).Gap(L.GapInline).Style(rowStyle))
		} else {
			name := cmp.Or(state.CleanText(e.Spec.GetDisplayName()), e.Spec.GetName())
			nameStyle := m.NewStyle().Grow(1).MinW(0).Truncate()
			if selected && focused {
				nameStyle = nameStyle.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
			} else if selected {
				nameStyle = nameStyle.FGColor(th.FGHighlight).BGColor(selBG)
			}
			parts := []m.Node{m.Text(name, nameStyle)}
			if e.Spec.GetDetectedSource() != "" || e.Spec.GetSkipsCredentials() {
				detStyle := m.NewStyle().Fixed().FGColor(th.Success).Bold().NoWrapText()
				if selected && focused {
					detStyle = detStyle.FGColor(m.Mix(th.Success, th.FGHighlightStrong, 0.35)).BGColor(th.FGHighlightBG)
				} else if selected {
					detStyle = detStyle.FGColor(selectedAccentFG(th, th.Success, true)).BGColor(selBG)
				}
				parts = append(parts, m.Text("●", detStyle))
			}
			if p.narrowSingle {
				parts = append(parts, disclosureNode())
			}
			rowContent = listRowFocus(L, th, selected, focused, rowRightPad, m.HStack(parts...).Gap(L.GapInline).Style(rowStyle))
		}

		rowIdx := i
		rowEntry := e
		rowWrapSt := m.NewStyle().WPct(100).H(1).Fixed().Clip()
		rowWrapSt.MouseShape = m.MouseShapePointer
		visibleNodes = append(visibleNodes, m.Box(m.Props{
			Key:   e.Key,
			Style: rowWrapSt,
			OnClick: func(ev *m.MouseEvent) {
				ev.StopPropagation()
				if focus.Focus != nil {
					focus.Focus()
				}
				if p.onSelect != nil {
					p.onSelect(rowIdx, rowEntry)
				}
				if p.onActivate != nil {
					p.onActivate(rowIdx, rowEntry)
				}
			},
		}, rowContent))
	}

	var barNode m.Node
	if showBar {
		thumbH := min(visH-1, max(1, (visH*visH+len(p.items)/2)/max(1, len(p.items))))
		travel := visH - thumbH
		thumbStart := 0
		if maxScroll > 0 && travel > 0 {
			thumbStart = max(0, min(travel, (effTop*travel+maxScroll/2)/maxScroll))
			if travel >= 2 && effTop > 0 && effTop < maxScroll {
				thumbStart = max(1, min(travel-1, thumbStart))
			}
		}
		seek := func(y int) {
			if travel <= 0 {
				return
			}
			offset := max(0, min(travel, y-barGrabRef.Current))
			next := max(0, min(maxScroll, (offset*maxScroll+travel/2)/travel))
			if next != scrollTop {
				setScrollTop(next)
			}
		}
		colMarks := func(glyph string, rows int) string {
			if rows <= 1 {
				return glyph
			}
			return strings.Repeat(glyph+"\n", rows-1) + glyph
		}
		thumbGlyph := "▎"
		if barHover {
			thumbGlyph = "▌"
		}
		runSt := m.NewStyle().W(1).NoWrapText().IgnorePointer().Fixed()
		barNode = m.Box(m.Props{
			Style:        m.NewStyle().W(1).H(visH).Fixed().CursorShape(m.MouseShapeGrab).Clip(),
			OnMouseEnter: func(*m.MouseEvent) { setBarHover(true) },
			OnMouseLeave: func(*m.MouseEvent) { setBarHover(false) },
			OnMouseDown: func(ev *m.MouseEvent) {
				if ev.Button != m.MouseLeft {
					return
				}
				ev.StopPropagation()
				barGrabRef.Current = ev.LocalY - thumbStart
				if barGrabRef.Current < 0 || barGrabRef.Current >= thumbH {
					barGrabRef.Current = thumbH / 2
					seek(ev.LocalY)
				}
			},
			OnClick: func(ev *m.MouseEvent) { ev.StopPropagation() },
			OnMouseMove: func(ev *m.MouseEvent) {
				if ev.Action == m.MouseDrag {
					ev.StopPropagation()
					seek(ev.LocalY)
				}
			},
		},
			m.Text(colMarks("▎", visH), runSt.H(visH).FGColor(th.BorderDisabled)),
			m.Text(colMarks(thumbGlyph, thumbH), runSt.H(thumbH).Absolute().TopOffset(thumbStart).LeftOffset(0).FGColor(th.Primary)),
		)
	}

	listCol := m.VStack(visibleNodes...).Gap(0).Style(m.NewStyle().Grow(1).MinW(0).HPct(100).Clip())
	children := []m.Node{listCol}
	if barNode != nil {
		children = append(children, barNode)
	}

	return m.Box(m.Props{
		ID:        focus.ID,
		Ref:       measureRef,
		Focusable: true,
		Style:     m.NewStyle().WPct(100).HPct(100).Row().Clip(),
		OnKeyDown: func(ev *m.KeyEvent) {
			if ev.Matches("shift+g") {
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				if lastSel >= 0 {
					selectRow(lastSel)
				}
				return
			}
			if ev.Mod != m.ModNone {
				return
			}
			switch ev.Key {
			case m.KeyDown:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				stepSel(1)
			case m.KeyUp:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				stepSel(-1)
			case m.KeyHome:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				if firstSel >= 0 {
					selectRow(firstSel)
				}
			case m.KeyEnd:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				if lastSel >= 0 {
					selectRow(lastSel)
				}
			case m.KeyPageDown:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				jumpSel(selIdx + max(1, visH/2))
			case m.KeyPageUp:
				ev.StopPropagation()
				ev.PreventDefault()
				setRevealSeq(func(n uint64) uint64 { return n + 1 })
				jumpSel(selIdx - max(1, visH/2))
			case m.KeyEnter, m.KeySpace:
				if selIdx >= 0 && selIdx < len(p.items) && !isNonSel(p.items[selIdx]) {
					ev.StopPropagation()
					ev.PreventDefault()
					if p.onActivate != nil {
						p.onActivate(selIdx, p.items[selIdx])
					}
				}
			case m.KeyRune:
				switch ev.Rune {
				case 'j':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					stepSel(1)
				case 'k':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					stepSel(-1)
				case 'g':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					if firstSel >= 0 {
						selectRow(firstSel)
					}
				case 'G':
					ev.StopPropagation()
					ev.PreventDefault()
					setRevealSeq(func(n uint64) uint64 { return n + 1 })
					if lastSel >= 0 {
						selectRow(lastSel)
					}
				}
			}
		},
		OnWheel: func(ev *m.MouseEvent) {
			if !scrolls {
				return
			}
			delta := 3
			switch ev.Action {
			case m.MouseWheelUp:
				delta = -3
			case m.MouseWheelDown:
			default:
				return
			}
			ev.StopPropagation()
			ev.PreventDefault()
			next := min(max(0, effTop+delta), maxScroll)
			if next != scrollTop {
				setScrollTop(next)
			}
		},
	}, children...)
})

// cloudProvidersComp renders the Providers configuration and sign-in management view.
var cloudProvidersComp = m.Component(func(c *m.Ctx, p provSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	clip := m.UseClipboard(c)
	link := m.UseStore(c, p.app.Link)
	connecting := link.Phase == state.PhaseConnecting && p.app.Client() == nil
	offline := p.app.Client() == nil && link.Phase != state.PhaseConnecting
	globalModalOpen := useAnyUIModalOpen(c)
	L := p.layout
	checkLocalEnv := link.Local || link.Server == ""

	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	effW := p.paneW
	if effW <= 0 {
		effW = winW
	}
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	narrowSingle := effW < provNarrowBreakpoint
	layoutMode := "wide"
	if narrowSingle {
		layoutMode = "narrow"
	}

	listMode, setListMode := m.UseState(c, "configured") // "configured" or "add"
	narrowPane, setNarrowPane := m.UseState(c, "list")   // "list" or "detail"
	provFilter, updateProvFilter := m.UseUpdater(c, "")
	setProvFilter := func(v string) { updateProvFilter(func(string) string { return v }) }
	listState, updateListState := m.UseUpdater(c, cloudListState{
		profile:          p.profile,
		profileSwitchSeq: link.ProfileSwitchSeq,
		loading:          !offline,
	})
	resp := listState.resp
	specs := listState.specs
	loading := listState.loading
	loadErr := listState.err

	selectedKey, updateSelectedKey := m.UseUpdater(c, "")
	setSelectedKey := func(v string) { updateSelectedKey(func(string) string { return v }) }
	selectedModel, setSelectedModel := m.UseState(c, "")
	detailState, updateDetailState := m.UseUpdater(c, cloudDetailState{})
	modelsFilter, setModelsFilter := m.UseState(c, "")
	modelsFilterEditing, setModelsFilterEditing := m.UseState(c, false)
	baseURL, setBaseURL := m.UseState(c, "")
	baseURLEdited, updateBaseURLEdited := m.UseUpdater(c, false)
	setBaseURLEdited := func(v bool) { updateBaseURLEdited(func(bool) bool { return v }) }
	accountTitle, updateAccountTitle := m.UseUpdater(c, "")
	setAccountTitle := func(v string) { updateAccountTitle(func(string) string { return v }) }

	addrState, updateAddrState := m.UseUpdater(c, cloudAddrState{})
	addrEditProv := addrState.editProv
	addrDraft := addrState.draft
	addrKeyDraft := addrState.keyDraft
	addrNeedsKey := addrState.needsKey
	addrErr := addrState.err
	addrSaving := addrState.saving

	confirm, updateConfirm := m.UseUpdater(c, (*confirmAction)(nil))
	setConfirm := func(v *confirmAction) {
		updateConfirm(func(*confirmAction) *confirmAction { return v })
	}
	methodPicker, updateMethodPicker := m.UseUpdater(c, (*methodPickerState)(nil))
	setMethodPicker := func(v *methodPickerState) {
		updateMethodPicker(func(*methodPickerState) *methodPickerState { return v })
	}
	renameState, updateRenameState := m.UseUpdater(c, cloudRenameState{})
	renameAcct := renameState.acct
	renameSaving := renameState.saving
	renameErr := renameState.err
	setRenameAcct := func(v *renameAccountState) {
		updateRenameState(func(prev cloudRenameState) cloudRenameState {
			prev.acct = v
			prev.err = ""
			return prev
		})
	}
	setRenameSaving := func(v bool) {
		updateRenameState(func(prev cloudRenameState) cloudRenameState {
			prev.saving = v
			return prev
		})
	}
	renameDraft, setRenameDraft := m.UseState(c, "")
	confirmScrollFocused, setConfirmScrollFocused := m.UseState(c, false)
	renameCancelFocused, setRenameCancelFocused := m.UseState(c, false)
	renameScrollFocused, setRenameScrollFocused := m.UseState(c, false)
	pickerCancelFocused, setPickerCancelFocused := m.UseState(c, false)
	pickerScrollFocused, setPickerScrollFocused := m.UseState(c, false)
	primaryBusy, updatePrimaryBusy := m.UseUpdater(c, primaryBusyState{})
	primarySaving := primaryBusy.guardSeq != 0 || primaryBusy.saveSeq != 0
	reSignInLoadingKey, updateReSignInLoadingKey := m.UseUpdater(c, "")
	setReSignInLoadingKey := func(v string) {
		updateReSignInLoadingKey(func(string) string { return v })
	}
	pendingReSignIn, updatePendingReSignIn := m.UseUpdater(c, (*pendingReSignInStart)(nil))
	setPendingReSignIn := func(v *pendingReSignInStart) {
		updatePendingReSignIn(func(*pendingReSignInStart) *pendingReSignInStart { return v })
	}
	pendingMethodPicker, updatePendingMethodPicker := m.UseUpdater(c, (*pendingMethodPickerOpen)(nil))
	setPendingMethodPicker := func(v *pendingMethodPickerOpen) {
		updatePendingMethodPicker(func(*pendingMethodPickerOpen) *pendingMethodPickerOpen { return v })
	}
	pendingPrimaryConfirm, updatePendingPrimaryConfirm := m.UseUpdater(c, (*pendingPrimaryConfirmOpen)(nil))
	setPendingPrimaryConfirm := func(v *pendingPrimaryConfirmOpen) {
		updatePendingPrimaryConfirm(func(*pendingPrimaryConfirmOpen) *pendingPrimaryConfirmOpen { return v })
	}
	pendingNarrowList, updatePendingNarrowList := m.UseUpdater(c, pendingNarrowListReq{})
	setPendingNarrowList := func(v pendingNarrowListReq) {
		updatePendingNarrowList(func(pendingNarrowListReq) pendingNarrowListReq { return v })
	}
	detailRefreshSeq, bumpDetailRefresh := m.UseUpdater(c, uint64(0))
	focusTick, bumpFocusTick := m.UseUpdater(c, uint64(0))

	busyActions, updateBusyActions := m.UseUpdater(c, map[string]bool{})
	busyMuRef := m.UseRef(c, &sync.Mutex{})
	busyRef := m.UseRef(c, map[string]bool{})
	busyKeySeqRef := m.UseRef(c, map[string]*atomic.Uint64{})
	rpcGenRef := m.UseRef(c, &atomic.Uint64{})
	mountedRef := m.UseRef(c, &atomic.Bool{})
	pendingSelectKeyRef := m.UseRef(c, "")
	setPendingSelectKey := func(key string) {
		busyMuRef.Current.Lock()
		pendingSelectKeyRef.Current = key
		busyMuRef.Current.Unlock()
	}
	peekPendingSelectKey := func() string {
		busyMuRef.Current.Lock()
		key := pendingSelectKeyRef.Current
		busyMuRef.Current.Unlock()
		return key
	}
	clearPendingSelectKeyIf := func(want string) bool {
		busyMuRef.Current.Lock()
		defer busyMuRef.Current.Unlock()
		if pendingSelectKeyRef.Current != want {
			return false
		}
		pendingSelectKeyRef.Current = ""
		return true
	}
	setActionBusy := func(key string, tok busyToken) {
		if !mountedRef.Current.Load() {
			return
		}
		updateBusyActions(func(prev map[string]bool) map[string]bool {
			if !mountedRef.Current.Load() || rpcGenRef.Current.Load() != tok.gen || !tok.keyCurrent() {
				return prev
			}
			if prev[key] {
				return prev
			}
			next := make(map[string]bool, len(prev)+1)
			for k, v := range prev {
				if v {
					next[k] = true
				}
			}
			next[key] = true
			return next
		})
	}
	tryAcquireBusy := func(key string) (busyToken, bool) {
		busyMuRef.Current.Lock()
		defer busyMuRef.Current.Unlock()
		if busyRef.Current[key] {
			return busyToken{}, false
		}
		busyRef.Current[key] = true
		keyAtom := busyKeySeqRef.Current[key]
		if keyAtom == nil {
			keyAtom = &atomic.Uint64{}
			busyKeySeqRef.Current[key] = keyAtom
		}
		return busyToken{
			gen:     rpcGenRef.Current.Load(),
			keySeq:  keyAtom.Add(1),
			keyAtom: keyAtom,
		}, true
	}
	releaseActionBusy := func(key string, tok busyToken) {
		busyMuRef.Current.Lock()
		stillCurrent := rpcGenRef.Current.Load() == tok.gen && tok.keyCurrent()
		if stillCurrent {
			delete(busyRef.Current, key)
		}
		busyMuRef.Current.Unlock()
		if stillCurrent && mountedRef.Current.Load() {
			updateBusyActions(func(prev map[string]bool) map[string]bool {
				if !mountedRef.Current.Load() || rpcGenRef.Current.Load() != tok.gen || !tok.keyCurrent() {
					return prev
				}
				if !prev[key] {
					return prev
				}
				next := make(map[string]bool, len(prev))
				for k, v := range prev {
					if v && k != key {
						next[k] = true
					}
				}
				return next
			})
		}
	}
	isBusy := func(key string) bool { return busyActions[key] }

	listSeqRef := m.UseRef(c, &atomic.Uint64{})
	detailSeqRef := m.UseRef(c, &atomic.Uint64{})
	detailCancelRef := m.UseRef(c, (context.CancelFunc)(nil))
	forceModelsRefreshKeyRef := m.UseRef(c, &uiAtomicString{})
	prevDetailKeyRef := m.UseRef(c, "")
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	reSignInSeqRef := m.UseRef(c, &atomic.Uint64{})
	reSignInMuRef := m.UseRef(c, &sync.Mutex{})
	reSignInBusyKeyRef := m.UseRef(c, "")
	addrGateRef := m.UseRef(c, &seqBusyGate{})
	renameGateRef := m.UseRef(c, &seqBusyGate{})
	primaryGuardSeqRef := m.UseRef(c, &atomic.Uint64{})
	primaryGuardActiveSeqRef := m.UseRef(c, &atomic.Uint64{})
	primarySaveGateRef := m.UseRef(c, &seqBusyGate{})
	pendingNarrowListSeqRef := m.UseRef(c, &atomic.Uint64{})
	provNavSeqRef := m.UseRef(c, &atomic.Uint64{})
	anyModalOpenRef := m.UseRef(c, &atomic.Bool{})
	provFilterFocusedRef := m.UseRef(c, &atomic.Bool{})
	provModeCfgFocusedRef := m.UseRef(c, &atomic.Bool{})
	provFilterClearFocusedRef := m.UseRef(c, &atomic.Bool{})
	provListFocusedRef := m.UseRef(c, &atomic.Bool{})
	detailScrollFocusedRef := m.UseRef(c, &atomic.Bool{})
	detailScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	prevDetailScrollsRef := m.UseRef(c, false)
	acctLabelFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusedBaseURLIDRef := m.UseRef(c, &uiAtomicString{})
	focusedDetailCtrlRef := m.UseRef(c, &uiAtomicString{})
	modelsFocusedRef := m.UseRef(c, &atomic.Bool{})
	setPrimaryFocusedRef := m.UseRef(c, &atomic.Bool{})
	initListFocused := &atomic.Bool{}
	initListFocused.Store(p.embedded)
	listInitFocusedRef := m.UseRef(c, initListFocused)
	prevInitEmbeddedRef := m.UseRef(c, p.embedded)
	narrowSingleRef := m.UseRef(c, &atomic.Bool{})
	narrowSingleRef.Current.Store(narrowSingle)
	prevLayoutModeRef := m.UseRef(c, layoutMode)
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	userFocusMovedRef := m.UseRef(c, &atomic.Bool{})
	pendingFocusRef := m.UseRef(c, &uiPendingFocus{})
	postModalPendingRef := m.UseRef(c, false)
	lastTopBarSeqRef := m.UseRef(c, &atomic.Uint64{})
	m.UseLayoutEffect(c, func() m.Cleanup {
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		return nil
	}, m.OnMount)
	curKeyRef := m.UseRef(c, &uiAtomicString{})
	curProfileRef := m.UseRef(c, &uiAtomicString{})
	curProfileRef.Current.Store(p.profile)
	curProfileSwitchSeqRef := m.UseRef(c, &atomic.Uint64{})
	curProfileSwitchSeqRef.Current.Store(link.ProfileSwitchSeq)
	provListAutoFocus, setProvListAutoFocus := m.UseState(c, !p.embedded && !globalModalOpen && !anyUIModalOpen() && !topBarFocused.Load() && !isNavRailFocused())
	markPaneFocus := func() {
		topBarFocused.Store(false)
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		paneFocusedRef.Current.Store(true)
	}
	provListFocused, setProvListFocused := m.UseState(c, false)
	provFilterFocused, setProvFilterFocused := m.UseState(c, false)
	provToggleFocus, updateProvToggleFocus := m.UseUpdater(c, "")
	setProvToggleFocus := func(id string) {
		updateProvToggleFocus(func(string) string { return id })
	}
	clearProvToggleFocus := func(id string) {
		updateProvToggleFocus(func(cur string) string {
			if cur == id {
				return ""
			}
			return cur
		})
	}
	detailInputFocused, updateDetailInputFocused := m.UseUpdater(c, false)
	modelsFocused, updateModelsFocused := m.UseUpdater(c, false)
	syncDetailInputFocused := func() {
		updateDetailInputFocused(func(bool) bool {
			return acctLabelFocusedRef.Current.Load() || focusedBaseURLIDRef.Current.Load() != ""
		})
		updateModelsFocused(func(bool) bool {
			return modelsFocusedRef.Current.Load()
		})
	}
	clearModalPreservedFocusRefs := func() {
		if modelsFocusedRef.Current.Swap(false) || modelsFocused {
			updateModelsFocused(func(bool) bool { return false })
		}
		if modelsFilterEditing {
			setModelsFilterEditing(false)
		}
		wasAcctLabel := acctLabelFocusedRef.Current.Swap(false)
		wasBaseURL := focusedBaseURLIDRef.Current.Swap("") != ""
		if wasAcctLabel || wasBaseURL || detailInputFocused {
			updateDetailInputFocused(func(bool) bool { return false })
		}
		if provFilterFocusedRef.Current.Swap(false) || provFilterFocused {
			setProvFilterFocused(false)
		}
		provModeCfgFocusedRef.Current.Store(false)
		provFilterClearFocusedRef.Current.Store(false)
		focusedDetailCtrlRef.Current.Store("")
		setPrimaryFocusedRef.Current.Store(false)
		detailScrollFocusedRef.Current.Store(false)
		if provListFocusedRef.Current.Swap(false) || provListFocused {
			setProvListFocused(false)
		}
	}
	syncTopBarFocus := func(wasModalOpen bool) {
		cur := topBarFocusSeq.Load()
		navFocused := isNavRailFocused()
		topFocused := topBarFocused.Load()
		if topFocused || cur != lastTopBarSeqRef.Current.Load() || navFocused {
			lastTopBarSeqRef.Current.Store(cur)
			paneFocusedRef.Current.Store(false)
			pendingFocusRef.Current.Clear()
			listInitFocusedRef.Current.Store(true)
			userFocusMovedRef.Current.Store(true)
			setProvListAutoFocus(false)
			if navFocused || (!wasModalOpen && topFocused) {
				clearModalPreservedFocusRefs()
			}
		}
	}
	canQueueFocusFromAsync := func() bool {
		return paneFocusedRef.Current.Load() &&
			!topBarFocused.Load() &&
			!isNavRailFocused() &&
			topBarFocusSeq.Load() == lastTopBarSeqRef.Current.Load()
	}

	// Active server-driven Client.SignIn session state.
	flow, updateFlowState := m.UseUpdater(c, signInFlowState{})
	setFlow := func(next signInFlowState) { updateFlowState(func(signInFlowState) signInFlowState { return next }) }
	flowInput, setFlowInput := m.UseState(c, "")
	flowFocusKind, updateFlowFocusKind := m.UseUpdater(c, "")
	setFlowFocusKind := func(kind string) {
		updateFlowFocusKind(func(string) string { return kind })
	}
	clearFlowFocusKind := func(kind string) {
		updateFlowFocusKind(func(cur string) string {
			if cur == kind {
				return ""
			}
			return cur
		})
	}
	flowCancelRef := m.UseRef(c, (context.CancelFunc)(nil))
	flowSeqRef := m.UseRef(c, &atomic.Uint64{})
	flowPromptSeqRef := m.UseRef(c, &atomic.Uint64{})
	flowActivePromptSeqRef := m.UseRef(c, &atomic.Uint64{})
	flowPromptsRef := m.UseRef(c, ([]*signInAskPrompt)(nil))
	flowMuRef := m.UseRef(c, &sync.Mutex{})

	updateFlowIf := func(check func() bool, fn func(*signInFlowState)) bool {
		if check != nil && !check() {
			return false
		}
		updateFlowState(func(prev signInFlowState) signInFlowState {
			if check != nil && !check() {
				return prev
			}
			next := prev
			next.KeyEnvs = append([]string(nil), prev.KeyEnvs...)
			next.Lines = append([]string(nil), prev.Lines...)
			next.Advice = append([]string(nil), prev.Advice...)
			next.Prompts = append([]*signInAskPrompt(nil), prev.Prompts...)
			fn(&next)
			return next
		})
		return check == nil || check()
	}
	updateFlowFor := func(seq uint64, fn func(*signInFlowState)) bool {
		if seq == 0 {
			return updateFlowIf(nil, fn)
		}
		return updateFlowIf(func() bool {
			return flowSeqRef.Current.Load() == seq && mountedRef.Current.Load()
		}, fn)
	}

	cancelPendingReSignInLookup := func() {
		reSignInMuRef.Current.Lock()
		reSignInSeqRef.Current.Add(1)
		reSignInBusyKeyRef.Current = ""
		reSignInMuRef.Current.Unlock()
		setReSignInLoadingKey("")
		setPendingReSignIn(nil)
		setPendingMethodPicker(nil)
	}

	readPrimaryBusy := func() primaryBusyState {
		return primaryBusyState{
			guardSeq: primaryGuardActiveSeqRef.Current.Load(),
			saveSeq:  primarySaveGateRef.Current.activeSeqValue(),
		}
	}
	syncPrimarySaving := func() {
		if !mountedRef.Current.Load() {
			return
		}
		updatePrimaryBusy(func(primaryBusyState) primaryBusyState {
			return readPrimaryBusy()
		})
	}
	tryStartPrimaryGuard := func() (uint64, uint64, bool) {
		reSignInMuRef.Current.Lock()
		defer reSignInMuRef.Current.Unlock()
		if primaryGuardActiveSeqRef.Current.Load() != 0 || primarySaveGateRef.Current.isActive() {
			return 0, 0, false
		}
		seq := primaryGuardSeqRef.Current.Add(1)
		primaryGuardActiveSeqRef.Current.Store(seq)
		return seq, rpcGenRef.Current.Load(), true
	}

	cancelPendingPrimaryModel := func() {
		reSignInMuRef.Current.Lock()
		primaryGuardSeqRef.Current.Add(1)
		primaryGuardActiveSeqRef.Current.Store(0)
		reSignInMuRef.Current.Unlock()
		setPendingPrimaryConfirm(nil)
		syncPrimarySaving()
	}

	invalidatePendingReSignIn := func() {
		cancelPendingReSignInLookup()
		setMethodPicker(nil)
	}

	cancelSignInPrompts := func(prompts []*signInAskPrompt) {
		for _, pr := range prompts {
			if pr != nil {
				select {
				case pr.ReplyCh <- signInReply{Err: context.Canceled}:
				default:
				}
			}
		}
	}

	cancelSignIn := func() {
		invalidatePendingReSignIn()
		flowMuRef.Current.Lock()
		flowSeqRef.Current.Add(1)
		flowActivePromptSeqRef.Current.Swap(0)
		cancel := flowCancelRef.Current
		flowCancelRef.Current = nil
		prompts := flowPromptsRef.Current
		flowPromptsRef.Current = nil
		flowMuRef.Current.Unlock()
		if cancel != nil {
			cancel()
		}
		cancelSignInPrompts(prompts)
		updateFlowFor(0, func(f *signInFlowState) {
			f.Prompts = nil
			f.Active = false
		})
	}

	updateAddrIfCurrent := func(gen, seq uint64, reqProfile string, reqSwitchSeq, startRollbackSeq uint64, fn func(*cloudAddrState)) {
		if !mountedRef.Current.Load() ||
			rpcGenRef.Current.Load() != gen ||
			!addrGateRef.Current.isCurrent(seq) ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		updateAddrState(func(prev cloudAddrState) cloudAddrState {
			if !mountedRef.Current.Load() ||
				rpcGenRef.Current.Load() != gen ||
				!addrGateRef.Current.isCurrent(seq) ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	finishAddrIfCurrent := func(gen, seq uint64, reqProfile string, reqSwitchSeq, startRollbackSeq uint64, fn func(*cloudAddrState)) {
		sameScope := func() bool {
			return mountedRef.Current.Load() &&
				rpcGenRef.Current.Load() == gen &&
				addrGateRef.Current.isCurrent(seq) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !sameScope() {
			return
		}
		updateAddrState(func(prev cloudAddrState) cloudAddrState {
			if !sameScope() {
				return prev
			}
			if !p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				prev.saving = false
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	updateListIfCurrent := func(seq uint64, fn func(*cloudListState)) {
		if listSeqRef.Current.Load() != seq || !mountedRef.Current.Load() {
			return
		}
		updateListState(func(prev cloudListState) cloudListState {
			if listSeqRef.Current.Load() != seq || !mountedRef.Current.Load() {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	updateDetailIfCurrent := func(seq uint64, fn func(*cloudDetailState)) {
		if detailSeqRef.Current.Load() != seq || !mountedRef.Current.Load() {
			return
		}
		updateDetailState(func(prev cloudDetailState) cloudDetailState {
			if detailSeqRef.Current.Load() != seq || !mountedRef.Current.Load() {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	markListResync := func(expectedGen uint64, reqProfile string, reqSwitchSeq uint64) {
		same := func() bool {
			return mountedRef.Current.Load() &&
				(expectedGen == 0 || rpcGenRef.Current.Load() == expectedGen) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !same() {
			return
		}
		updateListState(func(prev cloudListState) cloudListState {
			if !same() || prev.resync {
				return prev
			}
			prev.resync = true
			return prev
		})
	}

	reloadIfGen := func(expectedGen uint64) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		cli := p.app.Client()
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || tokSeq != reqSwitchSeq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			if cli != nil {
				markListResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		busyMuRef.Current.Lock()
		tokSeq, startRollbackSeq, ok = p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			(expectedGen != 0 && rpcGenRef.Current.Load() != expectedGen) ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			busyMuRef.Current.Unlock()
			return
		}
		if !ok || tokSeq != reqSwitchSeq {
			busyMuRef.Current.Unlock()
			if cli != nil {
				markListResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		if cli == nil {
			pendingSelectKeyRef.Current = ""
		}
		seq := listSeqRef.Current.Add(1)
		busyMuRef.Current.Unlock()
		listSameScope := func() bool {
			return mountedRef.Current.Load() &&
				listSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		listStillCurrent := func() bool {
			return listSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		clearListLoading := func(markResync bool) {
			if !listSameScope() {
				return
			}
			updateListIfCurrent(seq, func(st *cloudListState) {
				if !listSameScope() {
					return
				}
				st.loading = false
				if markResync {
					st.resync = true
				}
			})
		}
		if cli == nil {
			if !listStillCurrent() {
				clearListLoading(false)
				return
			}
			updateListIfCurrent(seq, func(st *cloudListState) {
				if !listStillCurrent() {
					if listSameScope() {
						st.loading = false
					}
					return
				}
				st.profile = reqProfile
				st.profileSwitchSeq = reqSwitchSeq
				st.loading = false
				st.resync = false
			})
			return
		}
		if !listStillCurrent() {
			clearListLoading(true)
			return
		}
		updateListIfCurrent(seq, func(st *cloudListState) {
			if !listStillCurrent() {
				if listSameScope() {
					st.loading = false
					st.resync = true
				}
				return
			}
			st.profile = reqProfile
			st.profileSwitchSeq = reqSwitchSeq
			st.loading = true
			st.err = ""
			st.resync = false
		})
		go func() {
			committed := false
			defer func() {
				if !committed && listSameScope() {
					updateListIfCurrent(seq, func(st *cloudListState) {
						if !listSameScope() {
							return
						}
						st.loading = false
						st.resync = true
					})
				}
			}()
			if !listStillCurrent() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			var (
				wg   sync.WaitGroup
				r    *providerv1.ListResponse
				err  error
				sr   *providerv1.SpecsResponse
				serr error
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				r, err = svc.List(ctx, &providerv1.ListRequest{})
			}()
			go func() {
				defer wg.Done()
				sr, serr = svc.Specs(ctx, &providerv1.SpecsRequest{})
			}()
			wg.Wait()

			if !listStillCurrent() {
				return
			}
			var errMsg string
			if err != nil {
				errMsg = cleanLocalGuidance(state.ErrorMessage(err))
			} else if serr != nil {
				errMsg = cleanLocalGuidance(state.ErrorMessage(serr))
			}
			var nextSpecs []*providerv1.Spec
			hasSpecs := serr == nil && sr != nil
			if hasSpecs {
				nextSpecs = sr.GetSpecs()
			}
			if !listStillCurrent() {
				return
			}
			committed = true
			updateListIfCurrent(seq, func(st *cloudListState) {
				if !listStillCurrent() {
					if listSameScope() {
						st.loading = false
						st.resync = true
					}
					return
				}
				st.profile = reqProfile
				st.profileSwitchSeq = reqSwitchSeq
				st.loaded = true
				st.loading = false
				st.err = errMsg
				st.resync = false
				st.detailRefresh++
				if err == nil && r != nil {
					st.resp = r
				}
				if hasSpecs {
					st.specs = nextSpecs
				}
			})
		}()
	}
	reload := func() {
		reloadIfGen(0)
	}

	// Track component mount state and cancel in-flight requests on unmount.
	// Declared before the link/profile reload effect so mountedRef is true before initial reload runs.
	m.UseEffect(c, func() m.Cleanup {
		mountedRef.Current.Store(true)
		return func() {
			mountedRef.Current.Store(false)
			focusedBaseURLIDRef.Current.Store("")
			focusedDetailCtrlRef.Current.Store("")
			provModeCfgFocusedRef.Current.Store(false)
			provFilterClearFocusedRef.Current.Store(false)
			busyMuRef.Current.Lock()
			rpcGenRef.Current.Add(1)
			listSeqRef.Current.Add(1)
			clear(busyRef.Current)
			pendingSelectKeyRef.Current = ""
			busyMuRef.Current.Unlock()
			reSignInMuRef.Current.Lock()
			reSignInSeqRef.Current.Add(1)
			reSignInBusyKeyRef.Current = ""
			primaryGuardSeqRef.Current.Add(1)
			primaryGuardActiveSeqRef.Current.Store(0)
			primarySaveGateRef.Current.invalidate()
			reSignInMuRef.Current.Unlock()
			addrGateRef.Current.invalidate()
			renameGateRef.Current.invalidate()
			detailSeqRef.Current.Add(1)
			if detailCancelRef.Current != nil {
				detailCancelRef.Current()
				detailCancelRef.Current = nil
			}
			flowMuRef.Current.Lock()
			flowSeqRef.Current.Add(1)
			flowActivePromptSeqRef.Current.Swap(0)
			cancel := flowCancelRef.Current
			flowCancelRef.Current = nil
			prompts := flowPromptsRef.Current
			flowPromptsRef.Current = nil
			flowMuRef.Current.Unlock()
			if cancel != nil {
				cancel()
			}
			cancelSignInPrompts(prompts)
		}
	}, m.OnMount)

	flowModalOpen := flow.Active || flow.DoneMsg != "" || flow.ErrorMsg != ""
	localModalCount := int32(0)
	if flowModalOpen {
		localModalCount++
	}
	if confirm != nil {
		localModalCount++
	}
	if methodPicker != nil {
		localModalCount++
	}
	if renameAcct != nil {
		localModalCount++
	}
	modalOpen := localModalCount > 0
	anyModalOpen := modalOpen || globalModalOpen || anyUIModalOpen()
	anyModalOpenRef.Current.Store(anyModalOpen)
	otherModalOpen := flowModalOpen || methodPicker != nil || renameAcct != nil || globalModalOpen || uiModalCount() > localModalCount

	// Cancel any in-flight account re-sign-in lookup or primary-model Guard check when a modal opens.
	m.UseEffect(c, func() m.Cleanup {
		if anyModalOpen {
			cancelPendingReSignInLookup()
			cancelPendingPrimaryModel()
		}
		return nil
	}, anyModalOpen, otherModalOpen)

	m.UseEffect(c, func() m.Cleanup {
		busyMuRef.Current.Lock()
		rpcGenRef.Current.Add(1)
		listSeqRef.Current.Add(1)
		clear(busyRef.Current)
		busyMuRef.Current.Unlock()
		addrGateRef.Current.invalidate()
		renameGateRef.Current.invalidate()
		updateBusyActions(func(map[string]bool) map[string]bool { return map[string]bool{} })
		linkChanged := prevLinkRevRef.Current != p.linkRev
		prevLinkRevRef.Current = p.linkRev
		profileSwitched := prevProfileSwitchSeqRef.Current != link.ProfileSwitchSeq
		prevProfileSwitchSeqRef.Current = link.ProfileSwitchSeq
		profileChanged := prevProfileRef.Current != p.profile || profileSwitched
		if profileChanged {
			prevProfileRef.Current = p.profile
			provNavSeqRef.Current.Add(1)
			forceModelsRefreshKeyRef.Current.Store("")
			setPendingSelectKey("")
			setPendingNarrowList(pendingNarrowListReq{})
			pendingFocusRef.Current.Clear()
			setProvToggleFocus("")
			updateListState(func(cloudListState) cloudListState {
				return cloudListState{
					profile:          p.profile,
					profileSwitchSeq: link.ProfileSwitchSeq,
				}
			})
			setListMode("configured")
			setSelectedKey("")
			setProvFilter("")
			updateDetailState(func(cloudDetailState) cloudDetailState { return cloudDetailState{} })
			setModelsFilter("")
			updateAddrState(func(cloudAddrState) cloudAddrState { return cloudAddrState{} })
			setAccountTitle("")
			setSelectedModel("")
			setBaseURL("")
			setBaseURLEdited(false)
			prevDetailKeyRef.Current = ""
			externalModalOpen := uiModalCount() > localModalCount || (localModalCount == 0 && globalModalOpen)
			clearModalPreservedFocusRefs()
			syncTopBarFocus(anyModalOpen || anyUIModalOpen())
			if paneFocusedRef.Current.Load() {
				if externalModalOpen {
					pendingFocusRef.Current.Set("providers-list", "", "")
				} else {
					parkID := "prov-refresh"
					if narrowSingle {
						setNarrowPane("list")
						parkID = "prov-pane-list"
					}
					pendingFocusRef.Current.Set("providers-list", "", parkID)
					if !anyModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
						appHandle.SetFocus(parkID)
					}
					bumpFocusTick(func(n uint64) uint64 { return n + 1 })
				}
			}
		} else {
			updateListState(func(prev cloudListState) cloudListState {
				prev.profile = p.profile
				prev.profileSwitchSeq = link.ProfileSwitchSeq
				if linkChanged {
					prev.loaded = false
				}
				prev.loading = false
				prev.resync = false
				return prev
			})
			if linkChanged {
				updateDetailState(func(prev cloudDetailState) cloudDetailState {
					prev.resync = false
					return prev
				})
			}
		}
		if profileChanged || linkChanged {
			cancelSignIn()
			setFlow(signInFlowState{})
			setFlowInput("")
			setRenameAcct(nil)
			setConfirm(nil)
			setPendingPrimaryConfirm(nil)
			setMethodPicker(nil)
		}
		reSignInMuRef.Current.Lock()
		primaryGuardSeqRef.Current.Add(1)
		primaryGuardActiveSeqRef.Current.Store(0)
		primarySaveGateRef.Current.invalidate()
		reSignInMuRef.Current.Unlock()
		syncPrimarySaving()
		setRenameSaving(false)
		reload()
		return nil
	}, p.linkRev, p.profile, link.ProfileSwitchSeq)

	pendingSelectAppliedRef := m.UseRef(c, "")
	m.UseEffect(c, func() m.Cleanup {
		if resp == nil {
			if !loading {
				if pendingKey := peekPendingSelectKey(); pendingKey != "" {
					clearPendingSelectKeyIf(pendingKey)
				}
			}
			return nil
		}
		if pendingKey := peekPendingSelectKey(); pendingKey != "" {
			matched := false
			if provName, ok := strings.CutPrefix(pendingKey, "p:"); ok {
				for _, pr := range resp.GetProviders() {
					if pr.GetName() == provName {
						matched = true
						if clearPendingSelectKeyIf(pendingKey) {
							provNavSeqRef.Current.Add(1)
							pendingSelectAppliedRef.Current = pendingKey
							setProvFilter("")
							setListMode("configured")
							setSelectedKey(pendingKey)
						}
						break
					}
				}
			}
			if !matched && !loading {
				clearPendingSelectKeyIf(pendingKey)
			}
		}
		return nil
	}, resp, loading)

	configured := m.UseMemo(c, func() []provEntry {
		if resp == nil {
			return nil
		}
		out := make([]provEntry, 0, len(resp.GetProviders()))
		for _, pr := range resp.GetProviders() {
			out = append(out, provEntry{Key: "p:" + pr.GetName(), Prov: pr})
		}
		return out
	}, resp)

	addable := m.UseMemo(c, func() []provEntry {
		out := make([]provEntry, 0, len(specs))
		for _, sp := range specs {
			out = append(out, provEntry{Key: "s:" + sp.GetName(), Spec: sp})
		}
		return out
	}, specs)
	noProvidersLoaded := len(configured) == 0 && len(addable) == 0

	filterQuery := strings.ToLower(strings.TrimSpace(provFilter))

	configuredRows := m.UseMemo(c, func() []provEntry {
		if filterQuery == "" {
			return configured
		}
		out := make([]provEntry, 0, len(configured))
		for _, e := range configured {
			hay := strings.ToLower(e.Prov.GetName() + " " + e.Prov.GetDisplayName())
			if strings.Contains(hay, filterQuery) {
				out = append(out, e)
			}
		}
		return out
	}, configured, filterQuery)

	addableRows := m.UseMemo(c, func() []provEntry {
		type groupBucket struct {
			label string
			rank  int
			items []provEntry
		}
		var buckets []*groupBucket
		byLabel := make(map[string]*groupBucket)
		for _, sp := range specs {
			label := specGroupLabel(sp)
			if filterQuery != "" {
				hay := strings.ToLower(sp.GetName() + " " + sp.GetDisplayName() + " " + label)
				if !strings.Contains(hay, filterQuery) {
					continue
				}
			}
			rank := specGroupRank(sp)
			b, ok := byLabel[label]
			if !ok {
				b = &groupBucket{label: label, rank: rank}
				byLabel[label] = b
				buckets = append(buckets, b)
			} else if rank < b.rank {
				b.rank = rank
			}
			b.items = append(b.items, provEntry{Key: "s:" + sp.GetName(), Spec: sp})
		}
		sort.SliceStable(buckets, func(i, j int) bool {
			return buckets[i].rank < buckets[j].rank
		})
		var rows []provEntry
		for gi, b := range buckets {
			if gi > 0 {
				rows = append(rows, provEntry{
					Key:      "__spc__:" + b.label,
					IsSpacer: true,
				})
			}
			rows = append(rows, provEntry{
				Key:      "__grp__:" + b.label,
				Header:   b.label,
				IsHeader: true,
			})
			rows = append(rows, b.items...)
		}
		return rows
	}, specs, filterQuery)

	// Derive one authoritative mode so both tabs can never appear active together.
	effectiveMode := listMode
	if len(configured) == 0 {
		effectiveMode = "add"
	}
	m.UseEffect(c, func() m.Cleanup {
		if resp != nil && !loading && listMode == "configured" && len(configured) == 0 {
			setListMode("add")
		}
		return nil
	}, resp, loading, listMode)
	activeRows := configuredRows
	if effectiveMode == "add" {
		activeRows = addableRows
	}

	pIdx := -1
	firstSelectable := -1
	var cur *provEntry
	for i := range activeRows {
		if activeRows[i].IsHeader || activeRows[i].IsSpacer {
			continue
		}
		if firstSelectable < 0 {
			firstSelectable = i
		}
		if activeRows[i].Key == selectedKey {
			pIdx = i
			cur = &activeRows[i]
			break
		}
	}
	if cur == nil && firstSelectable >= 0 {
		pIdx = firstSelectable
		cur = &activeRows[firstSelectable]
	}
	curKey := ""
	if cur != nil {
		curKey = cur.Key
	}
	curKeyRef.Current.Store(curKey)
	var (
		methods        []*providerv1.SignInMethod
		methodsLoading bool
		methodsErr     string
		models         []string
		modelsErr      string
	)
	if curKey != "" {
		if detailState.forKey == curKey {
			methods = detailState.methods
			methodsLoading = detailState.methodsLoading
			methodsErr = detailState.methodsErr
			models = detailState.models
			modelsErr = detailState.modelsErr
		} else {
			if p.app.Client() != nil {
				methodsLoading = true
			}
			if cur != nil && cur.Prov != nil {
				models = cur.Prov.GetModels()
			}
		}
	}

	resetPending := prevLinkRevRef.Current != p.linkRev ||
		prevProfileRef.Current != p.profile ||
		prevProfileSwitchSeqRef.Current != link.ProfileSwitchSeq
	lastRollbackSeqRef := m.UseRef(c, link.SwitchRollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPending {
			lastRollbackSeqRef.Current = link.SwitchRollbackSeq
			return nil
		}
		rollbackChanged := link.SwitchRollbackSeq != lastRollbackSeqRef.Current
		anyResync := listState.resync || detailState.resync
		if (!rollbackChanged && !anyResync) ||
			!p.app.CheckProfileSeq(link.ProfileSwitchSeq) ||
			(p.app.Link != nil && p.app.Link.Get().ProfileSwitchSeq != link.ProfileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = link.SwitchRollbackSeq
		if p.app.Client() == nil {
			return nil
		}
		provLoaded := listState.loaded && listState.profile == p.profile && listState.profileSwitchSeq == link.ProfileSwitchSeq
		if (rollbackChanged && !provLoaded) || listState.resync {
			if listState.resync {
				updateListState(func(prev cloudListState) cloudListState {
					if !prev.resync {
						return prev
					}
					prev.resync = false
					return prev
				})
			}
			if detailState.resync {
				updateDetailState(func(prev cloudDetailState) cloudDetailState {
					if !prev.resync {
						return prev
					}
					prev.resync = false
					return prev
				})
			}
			reload()
		} else if curKey != "" && (detailState.resync || (rollbackChanged && (detailState.forKey != curKey || !detailState.methodsLoaded || (cur != nil && cur.Prov != nil && !detailState.modelsLoaded)))) {
			if detailState.resync {
				updateDetailState(func(prev cloudDetailState) cloudDetailState {
					if !prev.resync {
						return prev
					}
					prev.resync = false
					return prev
				})
			}
			bumpDetailRefresh(func(n uint64) uint64 { return n + 1 })
		} else if detailState.resync {
			updateDetailState(func(prev cloudDetailState) cloudDetailState {
				if !prev.resync {
					return prev
				}
				prev.resync = false
				return prev
			})
		}
		return nil
	}, link.SwitchRollbackSeq, listState.resync, detailState.resync)

	selectEntryAt := func(idx int) {
		if idx < 0 || idx >= len(activeRows) {
			return
		}
		if activeRows[idx].IsHeader || activeRows[idx].IsSpacer {
			return
		}
		key := activeRows[idx].Key
		if key != selectedKey || key != curKey {
			provNavSeqRef.Current.Add(1)
			pendingFocusRef.Current.Clear()
			setPendingSelectKey("")
		}
		setSelectedKey(key)
	}

	detailVisible := !narrowSingle || narrowPane == "detail"
	addrEditorVisible := addrEditProv != "" && cur != nil && cur.Prov != nil && cur.Prov.GetOwn() && cur.Prov.GetName() == addrEditProv && detailVisible
	acctLabelVisible := detailVisible && cur != nil && cur.Prov != nil
	specBaseURLVisible := detailVisible && cur != nil && cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal())
	isBaseURLIDPresent := func(id string) bool {
		if !detailVisible || id == "" {
			return false
		}
		switch {
		case specBaseURLVisible && id == "spec-baseurl":
			return true
		case addrEditorVisible && id == "prov-addr-input-"+cur.Prov.GetName():
			return true
		case addrEditorVisible && addrNeedsKey && id == "prov-addr-key-"+cur.Prov.GetName():
			return true
		default:
			return false
		}
	}
	focusedBaseURLID := focusedBaseURLIDRef.Current.Load()
	focusedBaseURLPresent := isBaseURLIDPresent(focusedBaseURLID)
	focusedTogglePresent := false
	if provToggleFocus != "" && cur != nil && cur.Prov != nil && (!narrowSingle || narrowPane == "detail") {
		provName := cur.Prov.GetName()
		if provToggleFocus == "prov-en-"+provName || provToggleFocus == "prov-off-"+provName {
			focusedTogglePresent = true
		} else {
			for _, ac := range cur.Prov.GetAccounts() {
				rotKey := "acct-rot-" + provName + "-" + ac.GetName()
				if provToggleFocus != rotKey {
					continue
				}
				for _, act := range ac.GetActions() {
					if act == providerv1.AccountAction_ACCOUNT_ACTION_ROTATION {
						focusedTogglePresent = true
						break
					}
				}
				if focusedTogglePresent {
					break
				}
			}
		}
	}
	provToggleFocused := provToggleFocus != "" && focusedTogglePresent
	mIdx := -1
	selModelID := ""
	modelsDisplayCount := 0
	if cur != nil && cur.Prov != nil && len(models) > 0 {
		matchedSelected := false
		for i, mid := range models {
			if modelsFilter != "" {
				if _, _, ok := m.FuzzyMatch(modelsFilter, mid); !ok {
					continue
				}
			}
			modelsDisplayCount++
			if mIdx < 0 {
				mIdx = i
				selModelID = mid
			}
			if !matchedSelected && mid == selectedModel {
				mIdx = i
				selModelID = mid
				matchedSelected = true
			}
		}
	}
	selIsPrimary := cur != nil && cur.Prov != nil && resp != nil &&
		resp.GetPrimaryProvider() == cur.Prov.GetName() &&
		resp.GetPrimaryModel() == selModelID && selModelID != ""
	modelsActive := modelsFocused && cur != nil && cur.Prov != nil && len(models) > 0 && (!narrowSingle || narrowPane == "detail")

	onSubContextRef := m.UseRef(c, p.onSubContext)
	onSubContextRef.Current = p.onSubContext
	cloudSubCtx := "cloud:list"
	if addrEditorVisible {
		cloudSubCtx = "cloud:addr"
	} else if provFilterFocused || detailInputFocused || (modelsActive && modelsFilterEditing) {
		cloudSubCtx = "cloud:filter"
	} else if modelsActive {
		canSetPrimary := selModelID != "" && !selIsPrimary
		switch {
		case narrowSingle && narrowPane == "detail" && modelsFilter != "":
			if canSetPrimary {
				cloudSubCtx = "cloud:detail:models:filtered"
			} else {
				cloudSubCtx = "cloud:detail:models:filtered:primary"
			}
		case narrowSingle && narrowPane == "detail":
			if canSetPrimary {
				cloudSubCtx = "cloud:detail:models"
			} else {
				cloudSubCtx = "cloud:detail:models:primary"
			}
		case modelsFilter != "":
			if canSetPrimary {
				cloudSubCtx = "cloud:models:filtered"
			} else {
				cloudSubCtx = "cloud:models:filtered:primary"
			}
		default:
			if canSetPrimary {
				cloudSubCtx = "cloud:models"
			} else {
				cloudSubCtx = "cloud:models:primary"
			}
		}
	} else if narrowSingle && narrowPane == "detail" {
		if provToggleFocused {
			cloudSubCtx = "cloud:detail:toggle"
		} else {
			cloudSubCtx = "cloud:detail"
		}
	} else if narrowSingle && narrowPane != "detail" && provListFocused && len(activeRows) > 0 {
		cloudSubCtx = "cloud:narrow:list"
	} else if !narrowSingle && provToggleFocused {
		cloudSubCtx = "cloud:toggle"
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if onSubContextRef.Current != nil {
			onSubContextRef.Current(cloudSubCtx)
		}
		return nil
	}, cloudSubCtx, p.onSubContext != nil)

	prevAddrEditProvRef := m.UseRef(c, addrEditProv)
	// Clear stale input, toggle, and list focus state when narrow panes, address editor, removed toggles, or empty models unmount controls.
	m.UseEffect(c, func() m.Cleanup {
		if narrowSingle && narrowPane == "detail" {
			if !anyModalOpen && !anyUIModalOpen() {
				provFilterFocusedRef.Current.Store(false)
				provListFocusedRef.Current.Store(false)
				provModeCfgFocusedRef.Current.Store(false)
				provFilterClearFocusedRef.Current.Store(false)
			}
			setProvFilterFocused(false)
			setProvListFocused(false)
		}
		if narrowSingle && narrowPane != "detail" {
			if !anyModalOpen && !anyUIModalOpen() {
				acctLabelFocusedRef.Current.Store(false)
				focusedBaseURLIDRef.Current.Store("")
				modelsFocusedRef.Current.Store(false)
				setPrimaryFocusedRef.Current.Store(false)
				focusedDetailCtrlRef.Current.Store("")
			}
			setModelsFilterEditing(false)
			setProvToggleFocus("")
		}
		if provToggleFocus != "" && !focusedTogglePresent {
			setProvToggleFocus("")
		}
		if len(models) == 0 && !anyModalOpen && !anyUIModalOpen() {
			modelsFocusedRef.Current.Store(false)
			setPrimaryFocusedRef.Current.Store(false)
			setModelsFilterEditing(false)
		}
		if prevAddrEditProvRef.Current != "" && addrEditProv == "" && !anyModalOpen && !anyUIModalOpen() {
			focusedBaseURLIDRef.Current.Store("")
		}
		prevAddrEditProvRef.Current = addrEditProv
		if !anyModalOpen && !anyUIModalOpen() {
			if !acctLabelVisible {
				acctLabelFocusedRef.Current.Store(false)
			}
			if !isBaseURLIDPresent(focusedBaseURLIDRef.Current.Load()) {
				focusedBaseURLIDRef.Current.Store("")
			}
			syncDetailInputFocused()
		} else if narrowSingle && narrowPane != "detail" {
			updateDetailInputFocused(func(bool) bool { return false })
			updateModelsFocused(func(bool) bool { return false })
		}
		return nil
	}, narrowSingle, narrowPane, addrEditProv, addrEditorVisible, acctLabelVisible, focusedBaseURLPresent, len(models) == 0, anyModalOpen, provToggleFocus != "" && !focusedTogglePresent)

	clearUnrelatedPendingFocus := func(ev *m.FocusEvent) {
		if ev == nil || ev.Target == nil || ev.RelatedTarget == nil || anyModalOpen || anyUIModalOpen() || postModalPendingRef.Current {
			return
		}
		pf := pendingFocusRef.Current.Load()
		if pf == nil || pf.target == "" {
			return
		}
		id := ev.Target.ID()
		if id == "" || pf.allows(id) ||
			id == "prov-pane-list" || id == "prov-pane-detail" {
			return
		}
		pendingFocusRef.Current.Clear()
	}
	closeAddrEditor := func(refocus bool, source string) {
		if addrSaving || addrGateRef.Current.isActive() {
			return
		}
		addrGateRef.Current.invalidate()
		prov := addrEditProv
		if refocus && prov != "" {
			pendingFocusRef.Current.Set("prov-edit-addr-"+prov, source, "")
		}
		focusedBaseURLIDRef.Current.Store("")
		syncDetailInputFocused()
		updateAddrState(func(prev cloudAddrState) cloudAddrState {
			prev.editProv = ""
			prev.draft = ""
			prev.needsKey = false
			prev.keyDraft = ""
			prev.saving = false
			prev.err = ""
			return prev
		})
	}
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyModalOpen || anyUIModalOpen() || ev.DefaultPrevented() || ev.PropagationStopped() {
			return
		}
		syncTopBarFocus(false)
		if addrEditorVisible && ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			closeAddrEditor(paneFocusedRef.Current.Load(), "")
			return
		}
		if paneFocusedRef.Current.Load() && narrowSingle && narrowPane == "detail" && !addrEditorVisible &&
			!acctLabelFocusedRef.Current.Load() && focusedBaseURLIDRef.Current.Load() == "" && !modelsFocusedRef.Current.Load() &&
			ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			provNavSeqRef.Current.Add(1)
			pendingFocusRef.Current.Set("providers-list", "", "prov-pane-list")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("prov-pane-list")
			}
			setNarrowPane("list")
			return
		}
		if addrEditorVisible || provFilterFocusedRef.Current.Load() || acctLabelFocusedRef.Current.Load() || focusedBaseURLIDRef.Current.Load() != "" || modelsFocusedRef.Current.Load() {
			return
		}
		if ev.Matches("/") {
			ev.StopPropagation()
			ev.PreventDefault()
			if narrowSingle && narrowPane == "detail" {
				provNavSeqRef.Current.Add(1)
				pendingFocusRef.Current.Set("prov-filter", "", "prov-pane-list")
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("prov-pane-list")
				}
				setNarrowPane("list")
				return
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("prov-filter")
			}
		}
	})

	hasRows := len(activeRows) > 0

	detailEntryFocusID := func(entry *provEntry) string {
		switch {
		case entry != nil && entry.Prov != nil:
			if addrEditProv != "" && entry.Prov.GetName() == addrEditProv && entry.Prov.GetOwn() {
				if addrNeedsKey {
					return "prov-addr-key-" + addrEditProv
				}
				return "prov-addr-input-" + addrEditProv
			}
			return "prov-en-" + entry.Prov.GetName()
		case entry != nil && entry.Spec != nil && entry.Spec.GetSkipsCredentials():
			return "spec-add-" + entry.Spec.GetName()
		case entry != nil && entry.Spec != nil && (methodsLoading || (methodsErr == "" && len(methods) > 0) || entry.Key != curKey):
			return "signin-meth-0"
		case entry != nil && entry.Spec != nil && (entry.Spec.GetOwn() || entry.Spec.GetNeedsAddress() || entry.Spec.GetLocal()):
			return "spec-baseurl"
		default:
			return "prov-refresh"
		}
	}

	// Synchronously resolve breakpoint layout transitions, empty-list handoffs, and mounted
	// pending focus targets before focus.repair() so focus never bounces to the top bar.
	layoutFocusClaimed := false
	listVisible := !narrowSingle || narrowPane != "detail"
	provModeCfgHandoff := listVisible && len(configured) == 0 && provModeCfgFocusedRef.Current.Load()
	provFilterClearHandoff := listVisible && provFilter == "" && provFilterClearFocusedRef.Current.Load()
	prevAnyModalOpenRef := m.UseRef(c, anyModalOpen)
	curProvOwnsAddr := cur != nil && cur.Prov != nil && cur.Prov.GetOwn()
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevAnyModalOpenRef.Current
		prevAnyModalOpenRef.Current = modalNow
		if modalNow {
			postModalPendingRef.Current = false
			return nil
		}
		layoutChanged := layoutMode != prevLayoutModeRef.Current
		prevLayoutModeRef.Current = layoutMode
		if isNavRailFocused() {
			postModalPendingRef.Current = false
			syncTopBarFocus(wasModalOpen)
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		preservePostModal := (wasModalOpen || postModalPendingRef.Current) && !isNavRailFocused() && (pendingFocusRef.Current.Target() != "" || (layoutChanged && paneFocusedRef.Current.Load()))
		if !preservePostModal {
			syncTopBarFocus(wasModalOpen)
			if !wasModalOpen && topBarFocused.Load() {
				return nil
			}
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		if !listVisible {
			provModeCfgFocusedRef.Current.Store(false)
			provFilterClearFocusedRef.Current.Store(false)
		}
		if layoutChanged && paneFocusedRef.Current.Load() && pendingFocusRef.Current.Target() == "" {
			provModeCfgFocusedRef.Current.Store(false)
			provFilterClearFocusedRef.Current.Store(false)
			if narrowSingle && narrowPane == "detail" && cur == nil {
				listInitFocusedRef.Current.Store(true)
				userFocusMovedRef.Current.Store(true)
				if provListAutoFocus {
					setProvListAutoFocus(false)
				}
				layoutFocusClaimed = true
				if wasModalOpen {
					pendingFocusRef.Current.Set("prov-refresh", "", "")
					postModalPendingRef.Current = true
					markPaneFocus()
					return nil
				}
				appHandle.SetFocus("prov-refresh")
				return nil
			}
			if narrowPane == "detail" && cur != nil {
				target := detailEntryFocusID(cur)
				if addrEditorVisible {
					if curBaseID := focusedBaseURLIDRef.Current.Load(); isBaseURLIDPresent(curBaseID) {
						target = curBaseID
					}
				} else if addrEditProv == "" {
					if cur.Prov != nil && acctLabelFocusedRef.Current.Load() {
						target = "prov-account-label"
					} else if cur.Prov != nil && modelsFocusedRef.Current.Load() && len(models) > 0 {
						// VirtualList remounts across narrowSingle with filter editing reset to false,
						// so focus prov-models-<prov> directly to keep focus in-pane with modelsFilter intact.
						target = "prov-models-" + cur.Prov.GetName()
						if modelsFilterEditing {
							setModelsFilterEditing(false)
						}
					} else if specBaseURLVisible && focusedBaseURLIDRef.Current.Load() == "spec-baseurl" {
						target = "spec-baseurl"
					}
				}
				if target == "signin-meth-0" {
					if methodsLoading || prevDetailKeyRef.Current != curKey {
						parkID := "prov-refresh"
						if narrowSingle {
							parkID = "prov-pane-detail"
						}
						pendingFocusRef.Current.Set(target, "", parkID)
						layoutFocusClaimed = true
						if wasModalOpen {
							postModalPendingRef.Current = true
							markPaneFocus()
							return nil
						}
						appHandle.SetFocus(parkID)
						return nil
					}
					if methodsErr != "" || len(methods) == 0 {
						if cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()) {
							target = "spec-baseurl"
						} else {
							target = "prov-refresh"
						}
					}
				}
				listInitFocusedRef.Current.Store(true)
				userFocusMovedRef.Current.Store(true)
				if provListAutoFocus {
					setProvListAutoFocus(false)
				}
				layoutFocusClaimed = true
				if wasModalOpen {
					pendingFocusRef.Current.Set(target, "", "")
					postModalPendingRef.Current = true
					markPaneFocus()
					return nil
				}
				appHandle.SetFocus(target)
				return nil
			}
			if provFilterFocusedRef.Current.Load() {
				listInitFocusedRef.Current.Store(true)
				userFocusMovedRef.Current.Store(true)
				if provListAutoFocus {
					setProvListAutoFocus(false)
				}
				layoutFocusClaimed = true
				if wasModalOpen {
					pendingFocusRef.Current.Set("prov-filter", "", "")
					postModalPendingRef.Current = true
					markPaneFocus()
					return nil
				}
				appHandle.SetFocus("prov-filter")
				return nil
			}
			if hasRows {
				listInitFocusedRef.Current.Store(true)
				if provListAutoFocus {
					setProvListAutoFocus(false)
				}
				layoutFocusClaimed = true
				if wasModalOpen {
					pendingFocusRef.Current.Set("providers-list", "", "")
					postModalPendingRef.Current = true
					markPaneFocus()
					return nil
				}
				appHandle.SetFocus("providers-list")
				return nil
			}
			if loading || (connecting && noProvidersLoaded) {
				parkID := "prov-refresh"
				if narrowSingle {
					parkID = "prov-pane-list"
				}
				pendingFocusRef.Current.Set("providers-list", "", parkID)
				layoutFocusClaimed = true
				if wasModalOpen {
					postModalPendingRef.Current = true
					markPaneFocus()
					return nil
				}
				appHandle.SetFocus(parkID)
				return nil
			}
			listInitFocusedRef.Current.Store(true)
			if provListAutoFocus {
				setProvListAutoFocus(false)
			}
			layoutFocusClaimed = true
			if wasModalOpen {
				pendingFocusRef.Current.Set("prov-filter", "", "")
				postModalPendingRef.Current = true
				markPaneFocus()
				return nil
			}
			appHandle.SetFocus("prov-filter")
			return nil
		}
		if !hasRows && (provListFocused || provListFocusedRef.Current.Load()) && (!narrowSingle || narrowPane != "detail") &&
			(!topBarFocused.Load() || wasModalOpen) && pendingFocusRef.Current.Target() == "" {
			provListFocusedRef.Current.Store(false)
			setProvListFocused(false)
			if wasModalOpen {
				markPaneFocus()
			}
			layoutFocusClaimed = true
			appHandle.SetFocus("prov-filter")
			return nil
		}
		if provModeCfgHandoff {
			provModeCfgFocusedRef.Current.Store(false)
			if (!topBarFocused.Load() || wasModalOpen) && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				layoutFocusClaimed = true
				appHandle.SetFocus("prov-mode-add")
				return nil
			}
		}
		if provFilterClearHandoff {
			provFilterClearFocusedRef.Current.Store(false)
			if (!topBarFocused.Load() || wasModalOpen) && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				layoutFocusClaimed = true
				appHandle.SetFocus("prov-filter")
				return nil
			}
		}
		// On modal-close commits, focus.repair() pops the trap return target after UseLayoutEffect,
		// so keep pendingFocusRef for passive UseEffect to apply after focus.repair().
		if wasModalOpen || postModalPendingRef.Current {
			if preservePostModal && pendingFocusRef.Current.Target() != "" && topBarFocused.Load() {
				topBarFocused.Store(false)
				lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
			}
			return nil
		}
		pf := pendingFocusRef.Current.Load()
		if pf == nil || pf.target == "" {
			return nil
		}
		target := pf.target
		if narrowSingle {
			if (target == "providers-list" || target == "prov-filter") && narrowPane != "list" {
				return nil
			}
			if target != "providers-list" && target != "prov-filter" && narrowPane != "detail" {
				return nil
			}
		}
		origTarget := target
		switch {
		case target == "providers-list":
			if (loading || (connecting && noProvidersLoaded)) && !hasRows {
				return nil
			}
			if !hasRows {
				target = "prov-filter"
			}
		case target == "prov-filter":
		case target == "signin-meth-0":
			if methodsLoading || prevDetailKeyRef.Current != curKey {
				return nil
			}
			if methodsErr != "" || len(methods) == 0 {
				if cur != nil && cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()) {
					target = "spec-baseurl"
				} else {
					target = "prov-refresh"
				}
			}
		case strings.HasPrefix(target, "prov-addr-input-"):
			provName, _ := strings.CutPrefix(target, "prov-addr-input-")
			if addrEditProv != provName || curKey != "p:"+provName || !curProvOwnsAddr {
				return nil
			}
		case strings.HasPrefix(target, "prov-addr-key-"):
			provName, _ := strings.CutPrefix(target, "prov-addr-key-")
			if addrEditProv != provName || !addrNeedsKey || curKey != "p:"+provName || !curProvOwnsAddr {
				return nil
			}
		case strings.HasPrefix(target, "prov-edit-addr-"):
			provName, _ := strings.CutPrefix(target, "prov-edit-addr-")
			if addrEditProv != "" || curKey != "p:"+provName || !curProvOwnsAddr {
				return nil
			}
		case strings.HasPrefix(target, "prov-en-"):
			provName, _ := strings.CutPrefix(target, "prov-en-")
			if curKey != "p:"+provName {
				return nil
			}
		case target == "prov-account-label":
			if cur == nil || cur.Prov == nil {
				return nil
			}
		case strings.HasPrefix(target, "prov-models-"):
			provName, _ := strings.CutPrefix(target, "prov-models-")
			if curKey != "p:"+provName || len(models) == 0 {
				return nil
			}
		case strings.HasPrefix(target, "acct-rename-"):
			provName, hasProv := strings.CutPrefix(pf.park, "prov-en-")
			if !hasProv && cur != nil && cur.Prov != nil {
				provName = cur.Prov.GetName()
			}
			foundRenameBtn := false
			if provName != "" && cur != nil && cur.Prov != nil && cur.Prov.GetName() == provName {
				if wantAcct, ok := strings.CutPrefix(target, "acct-rename-"+provName+"-"); ok && wantAcct != "" {
					for _, ac := range cur.Prov.GetAccounts() {
						if ac.GetName() == wantAcct && slices.Contains(ac.GetActions(), providerv1.AccountAction_ACCOUNT_ACTION_RENAME) {
							foundRenameBtn = true
							break
						}
					}
				}
			}
			if !foundRenameBtn {
				if loading {
					return nil
				}
				if provName != "" && cur != nil && cur.Prov != nil && cur.Prov.GetName() == provName {
					target = "prov-en-" + provName
				} else {
					target = detailEntryFocusID(cur)
					if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
						target = "prov-refresh"
					}
				}
			}
		case strings.HasPrefix(target, "spec-add-"):
			specName, _ := strings.CutPrefix(target, "spec-add-")
			if cur == nil || cur.Spec == nil || cur.Spec.GetName() != specName || !cur.Spec.GetSkipsCredentials() {
				return nil
			}
		case target == "spec-baseurl":
			if cur == nil || cur.Spec == nil || !(cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()) {
				return nil
			}
		case target == "prov-refresh":
		default:
			return nil
		}
		pendingFocusRef.Current.ClearIf(origTarget)
		layoutFocusClaimed = true
		appHandle.SetFocus(target)
		return nil
	}, layoutMode, narrowSingle, narrowPane, anyModalOpen, curKey, curProvOwnsAddr, hasRows, len(configured) == 0, provFilter == "", provModeCfgHandoff, provFilterClearHandoff, loading, connecting, noProvidersLoaded, methodsLoading, methodsErr != "", len(methods), len(models), addrEditProv, addrNeedsKey, resp, focusTick, provListFocused, p.focusSeq)

	// Return narrow view to the provider list on the UI thread after removing the selected provider.
	// Declared before the post-modal focus recovery effect so a same-batch confirm-close and reload
	// clears any momentary top-bar bounce before syncTopBarFocus() runs there.
	prevNarrowModalOpenRef := m.UseRef(c, anyModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevNarrowModalOpenRef.Current
		prevNarrowModalOpenRef.Current = modalNow
		req := pendingNarrowList
		if req.seq == 0 {
			return nil
		}
		setPendingNarrowList(pendingNarrowListReq{})
		if !mountedRef.Current.Load() ||
			rpcGenRef.Current.Load() != req.gen ||
			provNavSeqRef.Current.Load() != req.navSeq ||
			p.profile != req.profile ||
			link.ProfileSwitchSeq != req.switchSeq ||
			!p.app.CheckProfileStable(req.switchSeq, req.rollbackSeq) ||
			p.app.Link.Get().ProfileSwitchSeq != req.switchSeq {
			return nil
		}
		preservePostModal := wasModalOpen && !modalNow && req.claimFocus && !isNavRailFocused()
		canClaimFocus := req.claimFocus && (preservePostModal || canQueueFocusFromAsync())
		if narrowSingle {
			if canClaimFocus {
				if !modalNow {
					if preservePostModal {
						markPaneFocus()
					}
					pendingFocusRef.Current.Set("providers-list", "", "prov-pane-list")
					if narrowPane == "detail" {
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("prov-pane-list")
						}
					} else {
						bumpFocusTick(func(n uint64) uint64 { return n + 1 })
					}
				} else {
					pendingFocusRef.Current.Set("providers-list", "", "")
				}
			}
			setNarrowPane("list")
			return nil
		}
		setNarrowPane("list")
		if canClaimFocus {
			if preservePostModal {
				markPaneFocus()
			}
			pendingFocusRef.Current.Set("providers-list", "", "")
			if !modalNow {
				bumpFocusTick(func(n uint64) uint64 { return n + 1 })
			}
		}
		return nil
	}, pendingNarrowList, narrowSingle, narrowPane, anyModalOpen)

	// Resolve post-modal deferred focus (after focus.repair() pops trap return targets)
	// and handle live focus activation from the workspace navigation rail or drawer.
	// Declared before the initial-focus effect so post-modal focus recovery clears any
	// momentary top-bar bounce before syncTopBarFocus() runs there.
	prevUseEffectModalOpenRef := m.UseRef(c, anyModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		justSelectedKey := pendingSelectAppliedRef.Current
		pendingSelectAppliedRef.Current = ""
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevUseEffectModalOpenRef.Current
		prevUseEffectModalOpenRef.Current = modalNow
		if modalNow {
			postModalPendingRef.Current = false
			return nil
		}
		wasPostModalPending := postModalPendingRef.Current
		postModalPendingRef.Current = false
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			lastFocusSeqRef.Current = p.focusSeq
			clearModalPreservedFocusRefs()
			topBarFocused.Store(false)
			lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
			listInitFocusedRef.Current.Store(true)
			userFocusMovedRef.Current.Store(true)
			if provListAutoFocus {
				setProvListAutoFocus(false)
			}
			pendingFocusRef.Current.Clear()
			if narrowSingle && narrowPane == "detail" {
				target := detailEntryFocusID(cur)
				if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
					pendingFocusRef.Current.Set(target, "", "prov-pane-detail")
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("prov-pane-detail")
					}
					return nil
				}
				if target == "signin-meth-0" && (methodsErr != "" || len(methods) == 0) {
					if cur != nil && cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()) {
						target = "spec-baseurl"
					} else {
						target = "prov-refresh"
					}
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(target)
				}
				return nil
			}
			if len(activeRows) > 0 {
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("providers-list")
				}
				return nil
			}
			if loading || (connecting && noProvidersLoaded) {
				parkID := "prov-refresh"
				if narrowSingle {
					parkID = "prov-pane-list"
				}
				pendingFocusRef.Current.Set("providers-list", "", parkID)
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(parkID)
				}
				return nil
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("prov-filter")
			}
			return nil
		}
		preservePostModal := (wasModalOpen || wasPostModalPending) && pendingFocusRef.Current.Target() != "" && !isNavRailFocused()
		if !preservePostModal {
			syncTopBarFocus(wasModalOpen)
		}
		pf := pendingFocusRef.Current.Load()
		if pf == nil || pf.target == "" || appHandle.SetFocus == nil {
			return nil
		}
		parkPostModalWait := func() {
			if !preservePostModal {
				return
			}
			parkID := "prov-refresh"
			if narrowSingle {
				if narrowPane == "detail" {
					parkID = "prov-pane-detail"
				} else {
					parkID = "prov-pane-list"
				}
			} else if cur != nil && cur.Prov != nil && pf.park == "prov-en-"+cur.Prov.GetName() {
				parkID = pf.park
			}
			pendingFocusRef.Current.Set(pf.target, pf.source, parkID)
			markPaneFocus()
			appHandle.SetFocus(parkID)
		}
		isValidDetailPending := func(t string) bool {
			switch {
			case t == "prov-refresh":
				return true
			case t == "signin-meth-0":
				return cur != nil && cur.Spec != nil
			case t == "spec-baseurl":
				return cur != nil && cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal())
			case strings.HasPrefix(t, "spec-add-"):
				specName, _ := strings.CutPrefix(t, "spec-add-")
				return cur != nil && cur.Spec != nil && cur.Spec.GetName() == specName && cur.Spec.GetSkipsCredentials()
			case strings.HasPrefix(t, "prov-en-"):
				provName, _ := strings.CutPrefix(t, "prov-en-")
				return curKey == "p:"+provName || peekPendingSelectKey() == "p:"+provName || justSelectedKey == "p:"+provName || loading
			case strings.HasPrefix(t, "acct-rename-"):
				return loading || cur != nil
			case t == "prov-account-label":
				return cur != nil && cur.Prov != nil
			case strings.HasPrefix(t, "prov-models-"):
				provName, _ := strings.CutPrefix(t, "prov-models-")
				return curKey == "p:"+provName && len(models) > 0
			case strings.HasPrefix(t, "prov-edit-addr-"):
				provName, _ := strings.CutPrefix(t, "prov-edit-addr-")
				return addrEditProv == "" && curKey == "p:"+provName && curProvOwnsAddr
			case strings.HasPrefix(t, "prov-addr-input-"):
				provName, _ := strings.CutPrefix(t, "prov-addr-input-")
				return addrEditProv == provName && curKey == "p:"+provName && curProvOwnsAddr
			case strings.HasPrefix(t, "prov-addr-key-"):
				provName, _ := strings.CutPrefix(t, "prov-addr-key-")
				return addrEditProv == provName && addrNeedsKey && curKey == "p:"+provName && curProvOwnsAddr
			default:
				return false
			}
		}
		target := pf.target
		if narrowSingle {
			if (target == "providers-list" || target == "prov-filter") && narrowPane != "list" {
				if preservePostModal {
					pendingFocusRef.Current.Set(target, pf.source, "prov-pane-list")
					markPaneFocus()
					appHandle.SetFocus("prov-pane-list")
					setNarrowPane("list")
				}
				return nil
			}
			if target != "providers-list" && target != "prov-filter" && narrowPane != "detail" {
				if preservePostModal {
					if isValidDetailPending(target) {
						pendingFocusRef.Current.Set(target, pf.source, "prov-pane-detail")
						markPaneFocus()
						appHandle.SetFocus("prov-pane-detail")
						setNarrowPane("detail")
					} else {
						pendingFocusRef.Current.ClearIf(target)
						markPaneFocus()
						if len(activeRows) > 0 {
							appHandle.SetFocus("providers-list")
						} else if loading || (connecting && noProvidersLoaded) {
							pendingFocusRef.Current.Set("providers-list", "", "prov-pane-list")
							appHandle.SetFocus("prov-pane-list")
						} else {
							appHandle.SetFocus("prov-filter")
						}
					}
				}
				return nil
			}
		}
		if target == "providers-list" && (loading || (connecting && noProvidersLoaded)) && len(activeRows) == 0 {
			parkPostModalWait()
			return nil
		}
		if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
			parkPostModalWait()
			return nil
		}
		origTarget := target
		if provName, ok := strings.CutPrefix(target, "prov-edit-addr-"); ok && (addrEditProv != "" || curKey != "p:"+provName || !curProvOwnsAddr) {
			if loading {
				parkPostModalWait()
				return nil
			}
			target = detailEntryFocusID(cur)
			if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
				target = "prov-refresh"
			}
		} else if provName, ok := strings.CutPrefix(target, "prov-addr-input-"); ok && (addrEditProv != provName || curKey != "p:"+provName || !curProvOwnsAddr) {
			if loading {
				parkPostModalWait()
				return nil
			}
			target = detailEntryFocusID(cur)
			if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
				target = "prov-refresh"
			}
		} else if provName, ok := strings.CutPrefix(target, "prov-addr-key-"); ok && (addrEditProv != provName || !addrNeedsKey || curKey != "p:"+provName || !curProvOwnsAddr) {
			if loading {
				parkPostModalWait()
				return nil
			}
			target = detailEntryFocusID(cur)
			if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
				target = "prov-refresh"
			}
		} else if provName, ok := strings.CutPrefix(target, "prov-en-"); ok && curKey != "p:"+provName {
			if loading || justSelectedKey == "p:"+provName || peekPendingSelectKey() == "p:"+provName {
				parkPostModalWait()
				return nil
			}
			target = detailEntryFocusID(cur)
			if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
				target = "prov-refresh"
			}
		} else if target == "prov-account-label" && (cur == nil || cur.Prov == nil) {
			if loading {
				parkPostModalWait()
				return nil
			}
			target = detailEntryFocusID(cur)
			if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
				target = "prov-refresh"
			}
		} else if provName, ok := strings.CutPrefix(target, "prov-models-"); ok && (curKey != "p:"+provName || len(models) == 0) {
			if loading {
				parkPostModalWait()
				return nil
			}
			if curKey == "p:"+provName {
				target = "prov-en-" + provName
			} else {
				target = detailEntryFocusID(cur)
				if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
					target = "prov-refresh"
				}
			}
		}
		if strings.HasPrefix(target, "acct-rename-") {
			provName, hasProv := strings.CutPrefix(pf.park, "prov-en-")
			if !hasProv && cur != nil && cur.Prov != nil {
				provName = cur.Prov.GetName()
			}
			foundRenameBtn := false
			if provName != "" && cur != nil && cur.Prov != nil && cur.Prov.GetName() == provName {
				if wantAcct, ok := strings.CutPrefix(target, "acct-rename-"+provName+"-"); ok && wantAcct != "" {
					for _, ac := range cur.Prov.GetAccounts() {
						if ac.GetName() == wantAcct && slices.Contains(ac.GetActions(), providerv1.AccountAction_ACCOUNT_ACTION_RENAME) {
							foundRenameBtn = true
							break
						}
					}
				}
			}
			if !foundRenameBtn {
				if loading {
					parkPostModalWait()
					return nil
				}
				if provName != "" && cur != nil && cur.Prov != nil && cur.Prov.GetName() == provName {
					target = "prov-en-" + provName
				} else {
					target = detailEntryFocusID(cur)
					if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
						target = "prov-refresh"
					}
				}
			}
		}
		if target == "providers-list" && len(activeRows) == 0 {
			target = "prov-filter"
		}
		if specName, ok := strings.CutPrefix(target, "spec-add-"); ok {
			if cur == nil || cur.Spec == nil || cur.Spec.GetName() != specName || !cur.Spec.GetSkipsCredentials() {
				if loading {
					parkPostModalWait()
					return nil
				}
				target = detailEntryFocusID(cur)
				if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
					target = "prov-refresh"
				}
			}
		}
		if target == "spec-baseurl" {
			if cur == nil || cur.Spec == nil || !(cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()) {
				if loading {
					parkPostModalWait()
					return nil
				}
				target = detailEntryFocusID(cur)
				if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
					target = "prov-refresh"
				}
			}
		}
		if target == "signin-meth-0" && (methodsErr != "" || len(methods) == 0) {
			if cur != nil && cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()) {
				target = "spec-baseurl"
			} else {
				target = "prov-refresh"
			}
		}
		pendingFocusRef.Current.ClearIf(origTarget)
		if preservePostModal {
			listInitFocusedRef.Current.Store(true)
			markPaneFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, narrowSingle, narrowPane, anyModalOpen, curKey, curProvOwnsAddr, loading, connecting, methodsLoading, methodsErr != "", len(methods), len(models), len(activeRows), addrEditProv, addrNeedsKey, resp, focusTick, p.embedded, p.focusSeq)

	// Ensure the providers master list receives active focus once populated, unless the user
	// explicitly focused elsewhere or opened the detail pane.
	prevInitModalOpenRef := m.UseRef(c, anyModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevInitModalOpenRef.Current
		prevInitModalOpenRef.Current = modalNow
		if modalNow {
			if provListAutoFocus {
				setProvListAutoFocus(false)
			}
			return nil
		}
		syncTopBarFocus(wasModalOpen)
		enteredEmbedded := p.embedded && !prevInitEmbeddedRef.Current
		prevInitEmbeddedRef.Current = p.embedded
		if enteredEmbedded {
			listInitFocusedRef.Current.Store(true)
			if provListAutoFocus {
				setProvListAutoFocus(false)
			}
			return nil
		}
		if !hasRows {
			setProvListFocused(false)
			return nil
		}
		if pendingFocusRef.Current.Target() != "" {
			return nil
		}
		if narrowSingle && narrowPane == "detail" {
			return nil
		}
		if provFilterFocusedRef.Current.Load() {
			return nil
		}
		if userFocusMovedRef.Current.Load() {
			return nil
		}
		if !listInitFocusedRef.Current.Load() && appHandle.SetFocus != nil {
			listInitFocusedRef.Current.Store(true)
			if provListAutoFocus {
				setProvListAutoFocus(false)
			}
			appHandle.SetFocus("providers-list")
		}
		return nil
	}, hasRows, effectiveMode, anyModalOpen, narrowSingle, narrowPane, p.embedded)

	// Reset detail ScrollView offset whenever the selected provider or profile changes.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if h := detailScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		return nil
	}, curKey, p.profile, link.ProfileSwitchSeq)

	// Invalidate pending primary-model, re-sign-in, and address requests when selection or profile changes.
	m.UseEffect(c, func() m.Cleanup {
		cancelPendingPrimaryModel()
		setConfirm(nil)
		addrGateRef.Current.invalidate()
		updateAddrState(func(prev cloudAddrState) cloudAddrState {
			prev.saving = false
			return prev
		})
		invalidatePendingReSignIn()
		return nil
	}, curKey, p.profile, link.ProfileSwitchSeq, p.linkRev)

	// Fetch SignInMethods and Models whenever selection or refresh changes, cancelling stale requests.
	m.UseEffect(c, func() m.Cleanup {
		if detailCancelRef.Current != nil {
			detailCancelRef.Current()
			detailCancelRef.Current = nil
		}
		seq := detailSeqRef.Current.Add(1)
		forceKey := forceModelsRefreshKeyRef.Current.Swap("")
		if listState.profile != p.profile || listState.profileSwitchSeq != link.ProfileSwitchSeq {
			prevDetailKeyRef.Current = ""
			return nil
		}
		keyChanged := prevDetailKeyRef.Current != curKey
		if keyChanged {
			prevDetailKeyRef.Current = curKey
			if !anyModalOpen && !anyUIModalOpen() {
				acctLabelFocusedRef.Current.Store(false)
				if !isBaseURLIDPresent(focusedBaseURLIDRef.Current.Load()) {
					focusedBaseURLIDRef.Current.Store("")
				}
				modelsFocusedRef.Current.Store(false)
				setPrimaryFocusedRef.Current.Store(false)
				setModelsFilterEditing(false)
				syncDetailInputFocused()
			}
			setModelsFilter("")
			setProvToggleFocus("")
			setAccountTitle("")
			setSelectedModel("")
			setBaseURL("")
			setBaseURLEdited(false)
			updateAddrState(func(cloudAddrState) cloudAddrState { return cloudAddrState{} })
		}
		if cur == nil {
			if !anyModalOpen && !anyUIModalOpen() {
				acctLabelFocusedRef.Current.Store(false)
				focusedBaseURLIDRef.Current.Store("")
				focusedDetailCtrlRef.Current.Store("")
				modelsFocusedRef.Current.Store(false)
				setPrimaryFocusedRef.Current.Store(false)
				setModelsFilterEditing(false)
				syncDetailInputFocused()
			}
			setModelsFilter("")
			setProvToggleFocus("")
			setBaseURL("")
			updateDetailState(func(cloudDetailState) cloudDetailState { return cloudDetailState{} })
			return nil
		}
		targetKey := curKey
		var provModels []string
		if cur.Prov != nil {
			provModels = cur.Prov.GetModels()
		}
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		detailSameScope := func() bool {
			return mountedRef.Current.Load() &&
				detailSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		detailStillCurrent := func() bool {
			return detailSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		if !detailSameScope() {
			return nil
		}
		cli := p.app.Client()
		if cli == nil {
			updateDetailIfCurrent(seq, func(st *cloudDetailState) {
				if !detailSameScope() {
					return
				}
				if keyChanged || st.forKey != targetKey {
					*st = cloudDetailState{
						forKey:         targetKey,
						methodsLoading: false,
						models:         provModels,
					}
					return
				}
				st.forKey = targetKey
				st.methodsLoaded = false
				st.methodsLoading = false
				st.methodsErr = ""
				st.modelsLoaded = false
				st.modelsErr = ""
				st.resync = false
				if cur.Prov != nil {
					if len(st.models) == 0 && len(provModels) > 0 {
						st.models = provModels
					}
				} else {
					st.models = nil
				}
			})
			if pendingFocusRef.Current.Target() == "signin-meth-0" {
				bumpFocusTick(func(n uint64) uint64 { return n + 1 })
			}
			return nil
		}
		forceRefresh := forceKey != "" && forceKey == curKey
		var req *providerv1.SignInMethodsRequest
		var provName string
		var provDisplay string
		if cur.Prov != nil {
			provName = cur.Prov.GetName()
			provDisplay = cmp.Or(state.CleanText(cur.Prov.GetDisplayName()), provName)
			setBaseURL(cur.Prov.GetBaseUrl())
			setBaseURLEdited(false)
			req = &providerv1.SignInMethodsRequest{Provider: provName}
		} else {
			req = &providerv1.SignInMethodsRequest{Spec: cur.Spec.GetName()}
		}
		ctx, cancel := context.WithCancel(p.app.Context())
		detailCancelRef.Current = cancel
		updateDetailIfCurrent(seq, func(st *cloudDetailState) {
			if !detailSameScope() {
				return
			}
			if keyChanged || st.forKey != targetKey {
				*st = cloudDetailState{
					forKey:         targetKey,
					methodsLoading: true,
					models:         provModels,
				}
				return
			}
			st.forKey = targetKey
			st.methodsLoaded = false
			st.methodsLoading = true
			st.methodsErr = ""
			st.modelsLoaded = false
			st.modelsErr = ""
			st.resync = false
			if cur.Prov != nil {
				if len(st.models) == 0 && len(provModels) > 0 {
					st.models = provModels
				}
			} else {
				st.models = nil
			}
		})
		go func() {
			defer cancel()
			methodsStarted := false
			defer func() {
				if !methodsStarted && ctx.Err() == nil && detailSameScope() {
					updateDetailIfCurrent(seq, func(st *cloudDetailState) {
						if !detailSameScope() {
							return
						}
						st.methodsLoading = false
						st.resync = true
					})
				}
			}()
			for detailSameScope() && !detailStillCurrent() {
				t := time.NewTimer(100 * time.Millisecond)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
			tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
			if !ok || tokSeq != reqSwitchSeq || !detailSameScope() {
				return
			}
			detailStable := func() bool {
				return detailSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
			}
			rpcCtx, rpcCancel := context.WithTimeout(ctx, 12*time.Second)
			defer rpcCancel()
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			var wg sync.WaitGroup
			methodsStarted = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				committed := false
				defer func() {
					if !committed && ctx.Err() == nil && detailSameScope() {
						updateDetailIfCurrent(seq, func(st *cloudDetailState) {
							if !detailSameScope() {
								return
							}
							st.methodsLoading = false
							st.resync = true
						})
					}
				}()
				if !detailStable() {
					return
				}
				mr, err := svc.SignInMethods(rpcCtx, req)
				if !detailStable() {
					return
				}
				if err != nil {
					if errors.Is(rpcCtx.Err(), context.Canceled) {
						return
					}
					errMsg := cleanLocalGuidance(state.ErrorMessage(err))
					if !detailStable() {
						return
					}
					committed = true
					updateDetailIfCurrent(seq, func(st *cloudDetailState) {
						if !detailStable() {
							if detailSameScope() {
								st.methodsLoading = false
								st.resync = true
							}
							return
						}
						st.methodsLoaded = true
						st.methodsLoading = false
						st.methodsErr = errMsg
						st.resync = false
					})
					return
				}
				var nextMethods []*providerv1.SignInMethod
				hasMethods := mr != nil
				if hasMethods {
					nextMethods = mr.GetMethods()
				}
				if !detailStable() {
					return
				}
				committed = true
				updateDetailIfCurrent(seq, func(st *cloudDetailState) {
					if !detailStable() {
						if detailSameScope() {
							st.methodsLoading = false
							st.resync = true
						}
						return
					}
					st.methodsLoaded = true
					st.methodsLoading = false
					st.methodsErr = ""
					st.resync = false
					if hasMethods {
						st.methods = nextMethods
					}
				})
			}()
			if provName != "" {
				wg.Add(1)
				go func() {
					defer wg.Done()
					committed := false
					defer func() {
						if !committed && ctx.Err() == nil && detailSameScope() {
							updateDetailIfCurrent(seq, func(st *cloudDetailState) {
								if !detailSameScope() {
									return
								}
								st.resync = true
							})
						}
					}()
					if !detailStable() {
						return
					}
					modelsReq := &providerv1.ModelsRequest{Provider: provName, Cached: true}
					if forceRefresh {
						modelsReq = &providerv1.ModelsRequest{Provider: provName, Refresh: true}
					}
					ml, err := svc.Models(rpcCtx, modelsReq)
					if !detailStable() {
						return
					}
					if err != nil {
						if errors.Is(rpcCtx.Err(), context.Canceled) {
							return
						}
						clearModels := connect.CodeOf(err) == connect.CodeFailedPrecondition
						errMsg := cleanLocalGuidance(state.ErrorMessage(err))
						if !detailStable() {
							return
						}
						committed = true
						updateDetailIfCurrent(seq, func(st *cloudDetailState) {
							if !detailStable() {
								if detailSameScope() {
									st.resync = true
								}
								return
							}
							st.modelsLoaded = true
							if clearModels {
								st.models = nil
							}
							st.modelsErr = errMsg
							st.resync = false
						})
						if forceRefresh && detailStable() {
							p.app.Notify("error", provDisplay, errMsg)
						}
						return
					}
					if ml != nil {
						nextModels := ml.GetModels()
						unlisted := cleanLocalGuidance(ml.GetUnlisted())
						replaceModels := forceRefresh || len(nextModels) > 0 || !ml.GetFallback() || unlisted != ""
						if !detailStable() {
							return
						}
						committed = true
						updateDetailIfCurrent(seq, func(st *cloudDetailState) {
							if !detailStable() {
								if detailSameScope() {
									st.resync = true
								}
								return
							}
							st.modelsLoaded = true
							if replaceModels {
								st.models = nextModels
							}
							st.modelsErr = unlisted
							st.resync = false
						})
						if unlisted != "" && forceRefresh && detailStable() {
							level := "error"
							if len(nextModels) > 0 {
								level = "warning"
							}
							p.app.Notify(level, provDisplay, unlisted)
						}
						return
					}
					committed = true
					updateDetailIfCurrent(seq, func(st *cloudDetailState) {
						if !detailStable() {
							if detailSameScope() {
								st.resync = true
							}
							return
						}
						st.modelsLoaded = true
						st.resync = false
					})
				}()
			}
			wg.Wait()
		}()
		return func() {
			detailSeqRef.Current.CompareAndSwap(seq, seq+1)
			cancel()
		}
	}, curKey, p.profile, link.ProfileSwitchSeq, listState.profile, listState.profileSwitchSeq, p.linkRev, listState.detailRefresh, detailRefreshSeq)

	var curPrompt *signInAskPrompt
	if len(flow.Prompts) > 0 {
		curPrompt = flow.Prompts[0]
	}
	curPromptSeq := uint64(0)
	if curPrompt != nil {
		curPromptSeq = curPrompt.Seq
	}
	m.UseEffect(c, func() m.Cleanup {
		if flowActivePromptSeqRef.Current.Load() != curPromptSeq {
			flowActivePromptSeqRef.Current.Store(curPromptSeq)
			setFlowInput("")
			setFlowFocusKind("")
		}
		return nil
	}, curPromptSeq)

	signInOpen := flow.Active || flow.DoneMsg != "" || flow.ErrorMsg != ""
	m.UseEffect(c, func() m.Cleanup {
		if !signInOpen || flow.DoneMsg != "" || flow.ErrorMsg != "" {
			setFlowFocusKind("")
		}
		return nil
	}, signInOpen, flow.DoneMsg != "", flow.ErrorMsg != "")

	m.UseEffect(c, func() m.Cleanup {
		setConfirmScrollFocused(false)
		return nil
	}, confirm != nil)
	m.UseEffect(c, func() m.Cleanup {
		setRenameCancelFocused(false)
		setRenameScrollFocused(false)
		return nil
	}, renameAcct != nil)
	m.UseEffect(c, func() m.Cleanup {
		setPickerCancelFocused(false)
		setPickerScrollFocused(false)
		return nil
	}, methodPicker != nil)

	// startSignIn launches the server-driven icebath.Client.SignIn flow.
	startSignIn := func(provName, displayName, specName, accountName string, method *providerv1.SignInMethod) {
		if method == nil {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		title := cmp.Or(state.CleanText(displayName), provName, specName, "Providers")
		cli := p.app.Client()
		if cli == nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", title, "Not connected to server.")
			}
			return
		}
		mTitle := cmp.Or(state.CleanText(method.GetTitle()), method.GetName(), "Sign in")
		if method.GetOutside() {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("info", title, cmp.Or(cleanLocalGuidance(method.GetElsewhere()), "This sign-in method runs outside icebath."))
			}
			return
		}

		startKey := curKey
		startGen := rpcGenRef.Current.Load()
		flowMuRef.Current.Lock()
		if !mountedRef.Current.Load() ||
			rpcGenRef.Current.Load() != startGen ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			flowMuRef.Current.Unlock()
			return
		}
		prevCancel := flowCancelRef.Current
		prevPrompts := flowPromptsRef.Current
		flowPromptsRef.Current = nil
		mySeq := flowSeqRef.Current.Add(1)
		flowActivePromptSeqRef.Current.Swap(0)
		sctx, cancel := context.WithCancel(p.app.Context())
		flowCancelRef.Current = cancel
		flowMuRef.Current.Unlock()
		signInSameScope := func() bool {
			return mountedRef.Current.Load() &&
				flowSeqRef.Current.Load() == mySeq &&
				rpcGenRef.Current.Load() == startGen &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		signInStillCurrent := func() bool {
			return signInSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		signInStable := func() bool {
			return signInSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		abortSignInStart := func() {
			cancel()
			flowMuRef.Current.Lock()
			if flowSeqRef.Current.Load() == mySeq {
				flowCancelRef.Current = nil
				flowPromptsRef.Current = nil
			}
			flowMuRef.Current.Unlock()
		}
		if prevCancel != nil {
			prevCancel()
		}
		cancelSignInPrompts(prevPrompts)
		if !signInStable() {
			abortSignInStart()
			return
		}
		invalidatePendingReSignIn()
		cancelPendingPrimaryModel()
		setConfirm(nil)
		setRenameAcct(nil)

		targetSpec := specName
		if targetSpec == "" && provName != "" {
			for _, pr := range resp.GetProviders() {
				if pr.GetName() == provName {
					targetSpec = pr.GetSpec()
					break
				}
			}
		}
		var keyEnvs []string
		if targetSpec != "" {
			for _, sp := range specs {
				if sp.GetName() == targetSpec {
					keyEnvs = append([]string(nil), sp.GetKeyEnv()...)
					break
				}
			}
		}

		if !signInStable() {
			abortSignInStart()
			return
		}
		setFlowInput("")
		nextFlow := signInFlowState{
			Active:       true,
			Title:        fmt.Sprintf("%s · %s", title, mTitle),
			ProviderName: title,
			MethodTitle:  mTitle,
			KeyEnvs:      keyEnvs,
			Stage:        "Starting sign-in…",
		}
		if !updateFlowIf(signInStable, func(f *signInFlowState) {
			*f = nextFlow
		}) {
			updateFlowFor(mySeq, func(f *signInFlowState) {
				*f = signInFlowState{}
			})
			abortSignInStart()
			return
		}

		settings := map[string]string{}
		if trimmedURL := strings.TrimSpace(baseURL); trimmedURL != "" && (provName == "" || baseURLEdited) {
			settings["base_url"] = trimmedURL
		}
		acctTitle := ""
		if accountName == "" {
			acctTitle = strings.TrimSpace(accountTitle)
		}

		go func() {
			signInCommitted := false
			defer func() {
				cancel()
				flowMuRef.Current.Lock()
				if flowSeqRef.Current.Load() == mySeq {
					flowCancelRef.Current = nil
					flowPromptsRef.Current = nil
				}
				flowMuRef.Current.Unlock()
				if !signInCommitted && signInSameScope() {
					updateFlowIf(signInSameScope, func(f *signInFlowState) {
						wasActive := f.Active
						f.Active = false
						f.Prompts = nil
						f.Stage = ""
						if wasActive && f.DoneMsg == "" && f.ErrorMsg == "" {
							f.ErrorMsg = "Sign-in interrupted by a profile switch. Try again."
							f.Advice = nil
						}
					})
				}
			}()
			askUser := func(qctx context.Context, kind, text string, secret, isFile bool, refused string) (string, error) {
				ch := make(chan signInReply, 1)
				flowMuRef.Current.Lock()
				if !signInStable() {
					flowMuRef.Current.Unlock()
					return "", context.Canceled
				}
				promptSeq := flowPromptSeqRef.Current.Add(1)
				entry := &signInAskPrompt{
					Seq:     promptSeq,
					Kind:    kind,
					Text:    text,
					Secret:  secret,
					File:    isFile,
					Refused: refused,
					ReplyCh: ch,
				}
				flowPromptsRef.Current = append(flowPromptsRef.Current, entry)
				flowMuRef.Current.Unlock()
				defer func() {
					flowMuRef.Current.Lock()
					if len(flowPromptsRef.Current) > 0 {
						out := make([]*signInAskPrompt, 0, len(flowPromptsRef.Current)-1)
						for _, existing := range flowPromptsRef.Current {
							if existing != nil && existing.Seq != promptSeq {
								out = append(out, existing)
							}
						}
						if len(out) == 0 {
							flowPromptsRef.Current = nil
						} else {
							flowPromptsRef.Current = out
						}
					}
					flowMuRef.Current.Unlock()
					updateFlowIf(signInSameScope, func(f *signInFlowState) {
						out := f.Prompts[:0]
						for _, existing := range f.Prompts {
							if existing != nil && existing.Seq != promptSeq {
								out = append(out, existing)
							}
						}
						if len(out) == 0 {
							f.Prompts = nil
						} else {
							f.Prompts = out
						}
					})
				}()
				if !updateFlowIf(signInStable, func(f *signInFlowState) {
					f.Prompts = append(f.Prompts, entry)
				}) || !signInStable() {
					return "", context.Canceled
				}
				select {
				case <-qctx.Done():
					return "", qctx.Err()
				case ans := <-ch:
					if !signInStable() {
						return "", context.Canceled
					}
					return ans.Value, ans.Err
				}
			}
			opts := icebath.SignInOptions{
				Profile:  reqProfile,
				Provider: provName,
				Spec:     specName,
				Method:   cmp.Or(method.GetName(), method.GetType(), method.GetTitle()),
				Account:  accountName,
				Title:    acctTitle,
				Settings: settings,
				Say: func(line string) {
					clean := cleanLocalGuidance(line)
					if clean == "" {
						return
					}
					updateFlowIf(signInStable, func(f *signInFlowState) {
						f.Lines = append(f.Lines, clean)
						if len(f.Lines) > 12 {
							f.Lines = f.Lines[len(f.Lines)-12:]
						}
					})
				},
				Show: func(linkURL, code string) {
					updateFlowIf(signInStable, func(f *signInFlowState) {
						if linkURL != "" {
							f.Link = linkURL
						}
						if code != "" {
							f.Code = code
						}
					})
				},
				Progress: func(pr icebath.SignInProgress) {
					msg := ""
					recordLine := false
					switch pr.Stage {
					case icebath.SignInStarted:
						msg = "Waiting for sign-in details…"
					case icebath.SignInOpened:
						msg = "Opened sign-in link in your browser."
					case icebath.SignInOpenFailed:
						msg = "Could not open browser automatically. Open the link below manually."
						recordLine = true
					case icebath.SignInListening:
						msg = "Waiting for browser return on " + pr.Redirect + "…"
					case icebath.SignInListenFailed:
						msg = "Could not listen locally. Paste the final browser URL below."
						recordLine = true
					case icebath.SignInListenEnded:
						msg = "Local callback listener stopped waiting. Paste the final browser URL below."
						recordLine = true
					case icebath.SignInReturned:
						if pr.Accepted {
							msg = "Browser callback accepted. Completing sign-in…"
						} else {
							recordLine = true
							if pr.Err != nil {
								msg = "Browser callback was not accepted: " + cleanLocalGuidance(state.ErrorMessage(pr.Err))
							} else {
								msg = "Browser callback was not accepted. Complete sign-in in your browser or paste the final URL below."
							}
						}
					case icebath.SignInPasted:
						msg = "Submitted pasted address. Completing sign-in…"
					}
					if msg != "" {
						updateFlowIf(signInStable, func(f *signInFlowState) {
							f.Stage = msg
							if recordLine && (len(f.Lines) == 0 || f.Lines[len(f.Lines)-1] != msg) {
								f.Lines = append(f.Lines, msg)
								if len(f.Lines) > 12 {
									f.Lines = f.Lines[len(f.Lines)-12:]
								}
							}
						})
					}
				},
				Ask: func(qctx context.Context, q icebath.SignInQuestion) (string, error) {
					return askUser(qctx, "ask", cleanLocalGuidance(q.Text), q.Secret, q.File, "")
				},
				File: func(fctx context.Context, q icebath.SignInQuestion) (string, error) {
					promptText := cmp.Or(cleanLocalGuidance(q.Text), "Enter the path to the credential file:")
					val, err := askUser(fctx, "file", promptText, false, true, "")
					if err != nil {
						return "", err
					}
					path := strings.TrimSpace(val)
					if path == "~" || strings.HasPrefix(path, "~/") {
						if home, herr := os.UserHomeDir(); herr == nil && home != "" {
							if path == "~" {
								path = home
							} else {
								path = filepath.Join(home, path[2:])
							}
						}
					}
					if !signInStable() {
						return "", context.Canceled
					}
					return path, nil
				},
				Paste: func(pctx context.Context, ps icebath.SignInPaste) (string, error) {
					promptText := "Paste the final URL your browser landed on:"
					if ps.Redirect != "" {
						promptText = fmt.Sprintf("Paste the final URL (redirect: %s):", ps.Redirect)
					}
					return askUser(pctx, "paste", promptText, false, false, cleanLocalGuidance(ps.Refused))
				},
			}

			if !signInStable() {
				return
			}
			signed, err := cli.SignIn(sctx, opts)
			flowMuRef.Current.Lock()
			sameScope := signInSameScope()
			stable := signInStable()
			flowMuRef.Current.Unlock()
			if err != nil {
				if !stable {
					return
				}
				reason := cleanLocalGuidance(state.ErrorMessage(err))
				var advice []string
				var se *icebath.SignInError
				if errors.As(err, &se) && se != nil {
					if cleaned := cleanLocalGuidance(se.Reason); cleaned != "" {
						reason = cleaned
					}
					for _, a := range se.Advice {
						if cleaned := cleanLocalGuidance(a); cleaned != "" {
							advice = append(advice, cleaned)
						}
					}
				}
				if !signInStable() {
					return
				}
				signInCommitted = true
				updateFlowIf(signInSameScope, func(f *signInFlowState) {
					wasActive := f.Active
					f.Active = false
					f.Prompts = nil
					f.Stage = ""
					if !signInStable() {
						if wasActive && f.DoneMsg == "" && f.ErrorMsg == "" {
							f.ErrorMsg = "Sign-in interrupted by a profile switch. Try again."
							f.Advice = nil
						}
						return
					}
					if f.Title == "" {
						f.Title = nextFlow.Title
						f.ProviderName = nextFlow.ProviderName
						f.MethodTitle = nextFlow.MethodTitle
					}
					f.ErrorMsg = reason
					f.Advice = advice
				})
				return
			}
			if !sameScope {
				markListResync(startGen, reqProfile, reqSwitchSeq)
				return
			}
			who := "Account saved."
			var signedProvName string
			if signed != nil {
				if signed.Identity != "" {
					who = "Signed in as " + state.CleanText(signed.Identity) + "."
				} else if signed.Account != nil && signed.Account.GetTitle() != "" {
					who = "Connected " + state.CleanText(signed.Account.GetTitle()) + "."
				}
				if signed.Provider != nil {
					signedProvName = signed.Provider.GetName()
				}
			}
			if !signInSameScope() {
				markListResync(startGen, reqProfile, reqSwitchSeq)
				return
			}
			signInCommitted = true
			if !updateFlowIf(signInSameScope, func(f *signInFlowState) {
				f.Active = false
				f.Prompts = nil
				f.Stage = ""
				f.ErrorMsg = ""
				f.Advice = nil
				if f.Title == "" {
					f.Title = nextFlow.Title
					f.ProviderName = nextFlow.ProviderName
					f.MethodTitle = nextFlow.MethodTitle
				}
				f.DoneMsg = who
			}) {
				markListResync(startGen, reqProfile, reqSwitchSeq)
				return
			}
			postCommitSameScope := func() bool {
				return mountedRef.Current.Load() &&
					rpcGenRef.Current.Load() == startGen &&
					curProfileRef.Current.Load() == reqProfile &&
					curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
					(p.app.Link == nil || p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq)
			}
			waitPostCommitReload := func() {
				for postCommitSameScope() && !p.app.CheckProfileSeq(reqSwitchSeq) {
					t := time.NewTimer(100 * time.Millisecond)
					select {
					case <-p.app.Context().Done():
						t.Stop()
						return
					case <-t.C:
					}
				}
				if postCommitSameScope() && p.app.CheckProfileSeq(reqSwitchSeq) {
					reloadIfGen(startGen)
				}
			}
			clearSignedSelect := func() {
				if signedProvName == "" {
					return
				}
				key := "p:" + signedProvName
				busyMuRef.Current.Lock()
				if pendingSelectKeyRef.Current == key {
					pendingSelectKeyRef.Current = ""
				}
				busyMuRef.Current.Unlock()
				pendingFocusRef.Current.ClearIf("prov-en-" + signedProvName)
			}
			if !signInStable() {
				waitPostCommitReload()
				return
			}
			if signedProvName != "" {
				busyMuRef.Current.Lock()
				selectOK := signInStable()
				if selectOK {
					pendingSelectKeyRef.Current = "p:" + signedProvName
				}
				busyMuRef.Current.Unlock()
				if !selectOK {
					waitPostCommitReload()
					return
				}
				if !signInStable() {
					clearSignedSelect()
					waitPostCommitReload()
					return
				}
				focusID := "prov-en-" + signedProvName
				pendingFocusRef.Current.Set(focusID, "", "")
				if !signInStable() {
					clearSignedSelect()
					waitPostCommitReload()
					return
				}
			}
			if accountName == "" && signInStable() {
				updateAccountTitle(func(prev string) string {
					if !signInStable() || curKeyRef.Current.Load() != startKey {
						return prev
					}
					return ""
				})
			}
			if !signInStable() {
				clearSignedSelect()
				waitPostCommitReload()
				return
			}
			p.app.Notify("success", title, who)
			if !signInStillCurrent() {
				waitPostCommitReload()
				return
			}
			prevListSeq := listSeqRef.Current.Load()
			reloadIfGen(startGen)
			if listSeqRef.Current.Load() == prevListSeq && postCommitSameScope() {
				waitPostCommitReload()
			}
		}()
	}

	// openAccountReSignIn fetches methods valid for a specific account instead of blindly calling methods[0].
	openAccountReSignIn := func(provName, provDisplay, acctName, acctAuth string) {
		if anyModalOpen || anyUIModalOpen() {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", cmp.Or(provDisplay, provName, "Providers"), "Not connected to server.")
			return
		}
		key := provName + ":" + acctName
		reSignInMuRef.Current.Lock()
		if reSignInBusyKeyRef.Current == key {
			reSignInMuRef.Current.Unlock()
			return
		}
		gen := rpcGenRef.Current.Load()
		seq := reSignInSeqRef.Current.Add(1)
		reSignInBusyKeyRef.Current = key
		reSignInMuRef.Current.Unlock()
		reSignInStillCurrent := func() bool {
			return mountedRef.Current.Load() &&
				rpcGenRef.Current.Load() == gen &&
				reSignInSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !reSignInStillCurrent() {
			reSignInMuRef.Current.Lock()
			stillCurrent := reSignInSeqRef.Current.Load() == seq
			if stillCurrent && reSignInBusyKeyRef.Current == key {
				reSignInBusyKeyRef.Current = ""
			}
			reSignInMuRef.Current.Unlock()
			if stillCurrent && mountedRef.Current.Load() {
				updateReSignInLoadingKey(func(prev string) string {
					if reSignInSeqRef.Current.Load() != seq || !mountedRef.Current.Load() {
						return prev
					}
					return ""
				})
			}
			return
		}
		setPendingReSignIn(nil)
		setPendingMethodPicker(nil)
		updateReSignInLoadingKey(func(prev string) string {
			if !reSignInStillCurrent() {
				return prev
			}
			return key
		})
		go func() {
			defer func() {
				reSignInMuRef.Current.Lock()
				stillCurrent := reSignInSeqRef.Current.Load() == seq
				if stillCurrent && reSignInBusyKeyRef.Current == key {
					reSignInBusyKeyRef.Current = ""
				}
				reSignInMuRef.Current.Unlock()
				if stillCurrent && mountedRef.Current.Load() {
					updateReSignInLoadingKey(func(prev string) string {
						if reSignInSeqRef.Current.Load() != seq || !mountedRef.Current.Load() {
							return prev
						}
						return ""
					})
				}
			}()
			if !reSignInStillCurrent() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			if !reSignInStillCurrent() {
				return
			}
			mr, err := svc.SignInMethods(ctx, &providerv1.SignInMethodsRequest{
				Provider: provName,
				Account:  acctName,
			})
			if !reSignInStillCurrent() {
				return
			}
			if err != nil {
				p.app.Notify("error", provDisplay, cleanLocalGuidance(state.ErrorMessage(err)))
				return
			}
			list := mr.GetMethods()
			switch len(list) {
			case 0:
				if !reSignInStillCurrent() {
					return
				}
				p.app.Notify("warning", provDisplay, "No sign-in methods available for this account.")
			case 1:
				if reSignInStillCurrent() && curKeyRef.Current.Load() == "p:"+provName && !anyModalOpenRef.Current.Load() && !anyUIModalOpen() {
					pending := &pendingReSignInStart{
						seq:         seq,
						gen:         gen,
						profile:     reqProfile,
						switchSeq:   reqSwitchSeq,
						rollbackSeq: startRollbackSeq,
						provName:    provName,
						provDisplay: provDisplay,
						acctName:    acctName,
						method:      list[0],
					}
					updatePendingReSignIn(func(prev *pendingReSignInStart) *pendingReSignInStart {
						if !reSignInStillCurrent() || curKeyRef.Current.Load() != "p:"+provName || anyModalOpenRef.Current.Load() || anyUIModalOpen() {
							return prev
						}
						return pending
					})
				}
			default:
				if reSignInStillCurrent() && curKeyRef.Current.Load() == "p:"+provName && !anyModalOpenRef.Current.Load() && !anyUIModalOpen() {
					pending := &pendingMethodPickerOpen{
						seq:         seq,
						gen:         gen,
						profile:     reqProfile,
						switchSeq:   reqSwitchSeq,
						rollbackSeq: startRollbackSeq,
						picker: &methodPickerState{
							ProvName:    provName,
							ProvDisplay: provDisplay,
							AcctName:    acctName,
							AcctAuth:    acctAuth,
							Methods:     list,
						},
					}
					updatePendingMethodPicker(func(prev *pendingMethodPickerOpen) *pendingMethodPickerOpen {
						if !reSignInStillCurrent() || curKeyRef.Current.Load() != "p:"+provName || anyModalOpenRef.Current.Load() || anyUIModalOpen() {
							return prev
						}
						return pending
					})
				}
			}
		}()
	}

	// Launch single-method account re-sign-in on the UI thread after SignInMethods completes.
	m.UseEffect(c, func() m.Cleanup {
		pending := pendingReSignIn
		if pending == nil {
			return nil
		}
		setPendingReSignIn(nil)
		reSignInMuRef.Current.Lock()
		ok := mountedRef.Current.Load() &&
			rpcGenRef.Current.Load() == pending.gen &&
			reSignInSeqRef.Current.Load() == pending.seq &&
			p.profile == pending.profile &&
			link.ProfileSwitchSeq == pending.switchSeq &&
			p.app.CheckProfileStable(pending.switchSeq, pending.rollbackSeq) &&
			p.app.Link.Get().ProfileSwitchSeq == pending.switchSeq &&
			curKey == "p:"+pending.provName &&
			!anyModalOpen && !anyUIModalOpen()
		if ok {
			primaryGuardSeqRef.Current.Add(1)
			primaryGuardActiveSeqRef.Current.Store(0)
		}
		reSignInMuRef.Current.Unlock()
		if !ok {
			return nil
		}
		setPendingPrimaryConfirm(nil)
		syncPrimarySaving()
		setConfirm(nil)
		startSignIn(pending.provName, pending.provDisplay, "", pending.acctName, pending.method)
		return nil
	}, pendingReSignIn, anyModalOpen, curKey)

	// Open multi-method account re-sign-in picker on the UI thread after SignInMethods completes.
	m.UseEffect(c, func() m.Cleanup {
		pending := pendingMethodPicker
		if pending == nil {
			return nil
		}
		setPendingMethodPicker(nil)
		reSignInMuRef.Current.Lock()
		ok := mountedRef.Current.Load() &&
			rpcGenRef.Current.Load() == pending.gen &&
			reSignInSeqRef.Current.Load() == pending.seq &&
			p.profile == pending.profile &&
			link.ProfileSwitchSeq == pending.switchSeq &&
			p.app.CheckProfileStable(pending.switchSeq, pending.rollbackSeq) &&
			p.app.Link.Get().ProfileSwitchSeq == pending.switchSeq &&
			pending.picker != nil &&
			curKey == "p:"+pending.picker.ProvName &&
			!anyModalOpen && !anyUIModalOpen()
		if ok {
			primaryGuardSeqRef.Current.Add(1)
			primaryGuardActiveSeqRef.Current.Store(0)
		}
		reSignInMuRef.Current.Unlock()
		if !ok {
			return nil
		}
		setPendingPrimaryConfirm(nil)
		syncPrimarySaving()
		setConfirm(nil)
		setMethodPicker(pending.picker)
		return nil
	}, pendingMethodPicker, anyModalOpen, curKey)

	// Open primary-model Guard warning confirmation on the UI thread after Guard completes.
	m.UseEffect(c, func() m.Cleanup {
		pending := pendingPrimaryConfirm
		if pending == nil {
			return nil
		}
		setPendingPrimaryConfirm(nil)
		reSignInMuRef.Current.Lock()
		ok := mountedRef.Current.Load() &&
			rpcGenRef.Current.Load() == pending.gen &&
			primaryGuardSeqRef.Current.Load() == pending.seq &&
			p.profile == pending.profile &&
			link.ProfileSwitchSeq == pending.switchSeq &&
			p.app.CheckProfileStable(pending.switchSeq, pending.rollbackSeq) &&
			p.app.Link.Get().ProfileSwitchSeq == pending.switchSeq &&
			pending.confirm != nil &&
			curKey == "p:"+pending.provName &&
			!anyModalOpen && !anyUIModalOpen()
		if ok {
			reSignInSeqRef.Current.Add(1)
			reSignInBusyKeyRef.Current = ""
		}
		reSignInMuRef.Current.Unlock()
		if !ok {
			return nil
		}
		setReSignInLoadingKey("")
		setPendingReSignIn(nil)
		setPendingMethodPicker(nil)
		setMethodPicker(nil)
		setConfirm(pending.confirm)
		return nil
	}, pendingPrimaryConfirm, anyModalOpen, curKey)

	// runProvRPC executes a provider RPC with single-flight per-key locking, notifies on error or success, and refreshes lists.
	runProvRPC := func(actionKey, title, okMsg string, fn func(context.Context, providerv1connect.ProviderServiceClient) error, onSuccess ...func(uint64, uint64)) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", cmp.Or(title, "Providers"), "Not connected to server.")
			}
			return
		}
		var (
			gen uint64
			tok busyToken
		)
		if actionKey != "" {
			var ok bool
			tok, ok = tryAcquireBusy(actionKey)
			if !ok {
				return
			}
			gen = tok.gen
		} else {
			gen = rpcGenRef.Current.Load()
		}
		rpcSameScope := func() bool {
			return mountedRef.Current.Load() &&
				rpcGenRef.Current.Load() == gen &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		rpcStillCurrent := func() bool {
			return rpcSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		rpcStable := func() bool {
			return rpcSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		if !rpcStable() {
			if actionKey != "" {
				releaseActionBusy(actionKey, tok)
			}
			return
		}
		if actionKey != "" {
			setActionBusy(actionKey, tok)
		}
		go func() {
			defer func() {
				if actionKey != "" {
					releaseActionBusy(actionKey, tok)
				}
			}()
			if !rpcStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			if !rpcStable() {
				return
			}
			if err := fn(ctx, svc); err != nil {
				if rpcStable() {
					p.app.Notify("error", title, cleanLocalGuidance(state.ErrorMessage(err)))
				}
				return
			}
			if !rpcStable() {
				if rpcStillCurrent() {
					reloadIfGen(gen)
				} else if rpcSameScope() {
					markListResync(gen, reqProfile, reqSwitchSeq)
				}
				return
			}
			for _, cb := range onSuccess {
				if cb != nil {
					if !rpcStable() {
						if rpcStillCurrent() {
							reloadIfGen(gen)
						} else if rpcSameScope() {
							markListResync(gen, reqProfile, reqSwitchSeq)
						}
						return
					}
					cb(gen, startRollbackSeq)
				}
			}
			if rpcStable() && okMsg != "" {
				p.app.Notify("success", title, okMsg)
			}
			if rpcStillCurrent() {
				reloadIfGen(gen)
			} else if rpcSameScope() {
				markListResync(gen, reqProfile, reqSwitchSeq)
			}
		}()
	}

	// Left master column header tabs. Only effectiveMode is ever highlighted as active.
	modeTabs := m.HStack(
		m.Box(m.Props{
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { provModeCfgFocusedRef.Current.Store(true) },
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				provModeCfgFocusedRef.Current.Store(false)
			},
		}, flushTabBtn("prov-mode-configured", fmt.Sprintf("Active (%d)", len(configured)), effectiveMode == "configured", len(configured) == 0, func() {
			provNavSeqRef.Current.Add(1)
			pendingFocusRef.Current.Clear()
			setPendingSelectKey("")
			setListMode("configured")
			setSelectedKey("")
		})),
		flushTabBtn("prov-mode-add", fmt.Sprintf("All (%d)", len(addable)), effectiveMode == "add", false, func() {
			provNavSeqRef.Current.Add(1)
			pendingFocusRef.Current.Clear()
			setPendingSelectKey("")
			setListMode("add")
			setSelectedKey("")
		}),
	).Gap(L.GapCol).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())

	filterControls := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) {
				provFilterFocusedRef.Current.Store(true)
				setProvFilterFocused(true)
				userFocusMovedRef.Current.Store(true)
				pendingFocusRef.Current.Clear()
				if provListAutoFocus {
					setProvListAutoFocus(false)
				}
			},
			OnBlurCapture: func(*m.FocusEvent) {
				setProvFilterFocused(false)
				if anyUIModalOpen() {
					return
				}
				provFilterFocusedRef.Current.Store(false)
			},
		}, m.Input(m.InputProps{
			ID:          "prov-filter",
			Value:       &provFilter,
			Placeholder: "Filter providers…",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				if v != provFilter {
					provNavSeqRef.Current.Add(1)
				}
				setProvFilter(v)
			},
			OnSubmit: func(string) {
				if len(activeRows) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("providers-list")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				switch {
				case ev.Key == m.KeyDown && ev.Mod == m.ModNone:
					if len(activeRows) > 0 && appHandle.SetFocus != nil {
						ev.StopPropagation()
						ev.PreventDefault()
						appHandle.SetFocus("providers-list")
					}
				case ev.Key == m.KeyEscape && ev.Mod == m.ModNone:
					ev.StopPropagation()
					ev.PreventDefault()
					if provFilter != "" {
						provNavSeqRef.Current.Add(1)
						setProvFilter("")
					} else if len(activeRows) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("providers-list")
					} else if appHandle.SetFocus != nil {
						appHandle.SetFocus("prov-mode-add")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if provFilter != "" {
		filterControls = append(filterControls, m.Box(m.Props{
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { provFilterClearFocusedRef.Current.Store(true) },
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				provFilterClearFocusedRef.Current.Store(false)
			},
		}, uiBtn(
			"prov-filter-clear",
			"Clear",
			m.ButtonText,
			m.RoleDefault,
			false,
			func() {
				provFilterClearFocusedRef.Current.Store(false)
				provNavSeqRef.Current.Add(1)
				setProvFilter("")
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("prov-filter")
				}
			},
		)))
	}

	leftTopPad := L.PaneY
	if L.PaneX >= 2 {
		leftTopPad = max(1, L.PaneY)
	}
	leftBotPad := max(1, L.PaneY)
	// Account for top bar (2), pane header (2), and footer bar (2).
	availDetailH := max(6, winH-6)
	if narrowSingle && cur != nil {
		// Narrow detail pins a 2-row non-scrolling provider header above the ScrollView.
		availDetailH = max(4, availDetailH-2)
	}
	// Filter input takes leftTopPad top pad, 1 input row, and 1 bottom pad; leftBody adds leftBotPad bottom pad.
	// Narrow list view also pins a 2-row Active/All sub-tab strip with hairline divider above the filter input.
	narrowListChrome := 0
	if narrowSingle {
		narrowListChrome = 2
	}
	leftListAvailH := max(1, max(6, winH-6)-narrowListChrome-2-leftTopPad-leftBotPad)
	leftListScrolls := len(activeRows) > leftListAvailH
	leftBodyRightPad := 1
	if narrowSingle {
		leftBodyRightPad = 0
	}
	filterRightPad := max(0, L.PaneX-1) + leftBodyRightPad
	if leftListScrolls {
		filterRightPad = L.ScrollGap + 1 + leftBodyRightPad
	}

	openNarrowDetail := func(entry *provEntry, source string) {
		markPaneFocus()
		setProvListAutoFocus(false)
		if narrowPane != "detail" {
			provNavSeqRef.Current.Add(1)
		}
		target := detailEntryFocusID(entry)
		if narrowPane == "detail" && appHandle.SetFocus != nil {
			if target == "signin-meth-0" && (methodsLoading || prevDetailKeyRef.Current != curKey) {
				pendingFocusRef.Current.Set(target, source, "")
				return
			}
			if target == "signin-meth-0" && (methodsErr != "" || len(methods) == 0) {
				if entry != nil && entry.Spec != nil && (entry.Spec.GetOwn() || entry.Spec.GetNeedsAddress() || entry.Spec.GetLocal()) {
					target = "spec-baseurl"
				} else {
					target = "prov-refresh"
				}
			}
			pendingFocusRef.Current.Clear()
			appHandle.SetFocus(target)
			return
		}
		pendingFocusRef.Current.Set(target, source, "prov-pane-detail")
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("prov-pane-detail")
		}
		setNarrowPane("detail")
	}
	openNarrowList := func(source string) {
		markPaneFocus()
		provNavSeqRef.Current.Add(1)
		target := "providers-list"
		if len(activeRows) == 0 {
			target = "prov-filter"
		}
		if narrowPane != "detail" && appHandle.SetFocus != nil {
			pendingFocusRef.Current.Clear()
			appHandle.SetFocus(target)
			return
		}
		pendingFocusRef.Current.Set(target, source, "prov-pane-list")
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("prov-pane-list")
		}
		setNarrowPane("list")
	}

	detailScrolls := false
	var leftBody m.Node
	if connecting && noProvidersLoaded && len(activeRows) == 0 {
		var connNode m.Node = m.Text("Connecting…", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
		if narrowSingle {
			connNode = m.Spinner(m.SpinnerProps{Label: "Connecting to server…"})
		}
		leftBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(0, L.PaneX, leftBotPad, L.PaneX)}, connNode)
	} else if (!loading || offline) && len(activeRows) == 0 {
		emptyMsg := "No providers found."
		if offline && noProvidersLoaded {
			emptyMsg = "Not connected to server."
		} else if loadErr != "" {
			emptyMsg = "Failed to load providers."
		} else if filterQuery != "" {
			emptyMsg = fmt.Sprintf("No providers match %q.", strings.TrimSpace(provFilter))
		}
		leftBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(0, L.PaneX, leftBotPad, L.PaneX)},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	} else {
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(0, leftBodyRightPad, leftBotPad, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				provListFocusedRef.Current.Store(true)
				setProvListFocused(true)
				listInitFocusedRef.Current.Store(true)
				if provListAutoFocus {
					setProvListAutoFocus(false)
				}
			},
			OnBlurCapture: func(*m.FocusEvent) {
				setProvListFocused(false)
				if anyUIModalOpen() {
					return
				}
				provListFocusedRef.Current.Store(false)
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if ev.Key != m.KeyEnter || ev.Mod != m.ModNone || !provListFocused || provFilterFocusedRef.Current.Load() || anyModalOpen || anyUIModalOpen() {
					return
				}
				if cur == nil || cur.IsHeader || cur.IsSpacer {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				if narrowSingle {
					openNarrowDetail(cur, "providers-list")
					return
				}
				if appHandle.SetFocus == nil {
					return
				}
				target := "prov-refresh"
				switch {
				case cur.Prov != nil:
					target = "prov-en-" + cur.Prov.GetName()
				case cur.Spec != nil && cur.Spec.GetSkipsCredentials():
					target = "spec-add-" + cur.Spec.GetName()
				case cur.Spec != nil && (methodsLoading || prevDetailKeyRef.Current != curKey):
					// Wait for sign-in methods to finish loading instead of jumping to Refresh.
					pendingFocusRef.Current.Set("signin-meth-0", "providers-list", "")
					return
				case methodsErr == "" && len(methods) > 0:
					target = "signin-meth-0"
				case cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()):
					target = "spec-baseurl"
				case methodsErr == "" && detailScrolls:
					target = "providers-detail-scroll"
				}
				if target == "providers-detail-scroll" {
					detailScrollFocusedRef.Current.Store(true)
				}
				appHandle.SetFocus(target)
			},
		}, providersListComp(providersListProps{
			id:           "providers-list",
			items:        activeRows,
			selectedIdx:  pIdx,
			selectedKey:  curKey,
			resetKey:     fmt.Sprintf("%s\x00%d\x00%s\x00%s", p.profile, link.ProfileSwitchSeq, effectiveMode, filterQuery),
			layout:       L,
			autoFocus:    provListAutoFocus,
			listFocused:  provListFocused,
			narrowSingle: narrowSingle,
			visH:         leftListAvailH,
			onSelect:     func(i int, _ provEntry) { selectEntryAt(i) },
			onActivate: func(i int, e provEntry) {
				if e.IsHeader || e.IsSpacer {
					return
				}
				selectEntryAt(i)
				if narrowSingle {
					entry := e
					openNarrowDetail(&entry, "providers-list")
				}
			},
		}))
	}

	provFilterRow := m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(leftTopPad, filterRightPad, 1, max(0, L.PaneX-1))},
		m.HStack(filterControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	)
	leftCol := m.Box(m.Props{
		Style: L.listColStyle(th),
		OnFocusCapture: func(ev *m.FocusEvent) {
			clearUnrelatedPendingFocus(ev)
			if modelsFocusedRef.Current.Swap(false) || modelsFocused {
				updateModelsFocused(func(bool) bool { return false })
			}
			if modelsFilterEditing {
				setModelsFilterEditing(false)
			}
			wasAcctLabel := acctLabelFocusedRef.Current.Swap(false)
			wasBaseURL := focusedBaseURLIDRef.Current.Swap("") != ""
			if wasAcctLabel || wasBaseURL || detailInputFocused {
				updateDetailInputFocused(func(bool) bool { return false })
			}
			focusedDetailCtrlRef.Current.Store("")
			setPrimaryFocusedRef.Current.Store(false)
			detailScrollFocusedRef.Current.Store(false)
			if provToggleFocus != "" {
				setProvToggleFocus("")
			}
		},
	},
		paneHeader(L, th, modeTabs, nil),
		provFilterRow,
		leftBody,
	)

	// Right detail pane header aligned seam-to-seam with leftCol.
	var detailHdrLeft m.Node
	if cur != nil && cur.Prov != nil {
		pr := cur.Prov
		provName := pr.GetName()
		provDisplay := cmp.Or(state.CleanText(pr.GetDisplayName()), provName)
		statusGlyph, statusText, statusFG := "!", "Needs sign-in", th.Warning
		if pr.GetDisabled() {
			statusGlyph, statusText, statusFG = "◦", "Disabled", th.Error
		} else if pr.GetReady() {
			statusGlyph, statusText, statusFG = "●", "Connected", th.Success
		}
		hdrParts := []m.Node{
			m.Text(provDisplay, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()),
			statusDot(th, statusGlyph, statusText, statusFG, statusFG, m.Color{}),
		}
		if resp != nil && resp.GetPrimaryProvider() == provName && resp.GetPrimaryModel() != "" {
			hdrParts = append(hdrParts, m.Text("· Primary: "+resp.GetPrimaryModel(), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()))
		}
		detailHdrLeft = m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
	} else if cur != nil && cur.Spec != nil {
		sp := cur.Spec
		specDisplay := cmp.Or(state.CleanText(sp.GetDisplayName()), sp.GetName())
		detailHdrLeft = m.HStack(
			m.Text(specDisplay, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()),
			m.Text("· "+specGroupLabel(sp), m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
		).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
	} else if connecting && noProvidersLoaded {
		detailHdrLeft = m.HStack(
			m.Text("Providers", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText().Fixed()),
			statusDot(th, "◦", "Connecting", th.FGSecondary, th.FGSecondary, m.Color{}),
		).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
	} else if offline && noProvidersLoaded {
		detailHdrLeft = m.HStack(
			m.Text("Providers", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText().Fixed()),
			statusDot(th, "◦", "Disconnected", th.FGSecondary, th.FGSecondary, m.Color{}),
		).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
	} else {
		detailHdrLeft = m.Text("Providers", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText())
	}

	// Right detail geometry: use a 2-column method grid when pane width >= 150
	// for unconfigured specs, while configured providers stack cards at full MaxFormW width.
	wideMethods := effW >= provTwoColBreakpoint
	twoColMethods := wideMethods && cur != nil && cur.Spec != nil
	compactMethods := narrowSingle && winH <= 28
	fullWidthDetail := twoColMethods && len(methods) > 1
	detailPaneW := max(24, effW-L.ListColW)
	if narrowSingle {
		detailPaneW = effW
	}
	detailFormW := min(L.MaxFormW, detailPaneW)
	if fullWidthDetail {
		detailFormW = min(provTwoColMaxW, detailPaneW)
	}
	detailTextW := max(20, detailFormW-L.PaneX*2)
	detailTopPad := L.PaneY
	if L.PaneX >= 2 {
		detailTopPad = max(1, L.PaneY)
	}
	detailBotPad := max(1, L.PaneY)
	if compactMethods {
		detailTopPad = 1
		detailBotPad = 1
	}
	estDetailH := detailTopPad + detailBotPad
	var detailNodes []m.Node
	if connecting && noProvidersLoaded && len(activeRows) == 0 {
		detailNodes = append(detailNodes, m.Spinner(m.SpinnerProps{Label: "Connecting to server…"}).Key("prov-detail-spin"))
		estDetailH++
	} else if !offline && loading && len(activeRows) == 0 {
		detailNodes = append(detailNodes, m.Spinner(m.SpinnerProps{Label: "Loading providers…"}).Key("prov-detail-spin"))
		estDetailH++
	}
	if loadErr != "" && !((offline || connecting) && noProvidersLoaded) {
		msg := "Failed to load providers: " + loadErr
		detailNodes = append(detailNodes, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("prov-detail-err"))
		estDetailH += estimateWrappedLines(detailTextW, msg)
	}

	detailCtrlPresent := make(map[string]bool)
	markDetailCtrlPresent := func(id string, focusable bool) {
		if detailVisible && focusable && id != "" {
			detailCtrlPresent[id] = true
		}
	}
	trackDetailCtrl := func(id string, focusable bool, child m.Node) m.Node {
		markDetailCtrlPresent(id, focusable)
		return m.Box(m.Props{
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { focusedDetailCtrlRef.Current.Store(id) },
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				focusedDetailCtrlRef.Current.ClearIf(id)
			},
		}, child)
	}

	// Renders sign-in method cards (or compact 2-line borderless rows on narrow short screens)
	// with a single frosted-ice primary CTA and flat secondary actions.
	renderMethodCards := func(provName, displayName, specName, acctName, preferAuth, idPrefix string, list []*providerv1.SignInMethod, twoCol, compactRows, autoFocusFirst bool, onPicked func()) m.Node {
		cardBodies := make([][]m.Node, 0, len(list))
		keys := make([]string, 0, len(list))
		primaryIdx := primaryMethodIndex(list, preferAuth)
		for i, meth := range list {
			mt := meth
			tag, btnLabel := methodTagAndAction(mt)
			title := cmp.Or(state.CleanText(mt.GetTitle()), mt.GetName())
			isPrimary := i == primaryIdx
			btnVariant := m.ButtonFlat
			btnRole := m.RoleDefault
			if isPrimary {
				btnVariant = m.ButtonSolid
				btnRole = m.RolePrimary
			}
			headerNodes := []m.Node{
				m.Text(title, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()),
			}
			if !tagRedundantWithTitle(tag, title) {
				headerNodes = append(headerNodes,
					m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
					m.Text(tag, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				)
			}
			btnID := fmt.Sprintf("%s-%d", idPrefix, i)
			btnClick := func() {
				if onPicked == nil {
					if anyModalOpen || anyUIModalOpen() {
						return
					}
				} else {
					if flowModalOpen || confirm != nil || renameAcct != nil || uiModalCount() > localModalCount {
						return
					}
					onPicked()
				}
				startSignIn(provName, displayName, specName, acctName, mt)
			}
			var actionBtn m.Node
			if autoFocusFirst && i == 0 {
				actionBtn = uiBtnAutoFocus(btnID, btnLabel, btnVariant, btnRole, false, btnClick)
			} else {
				actionBtn = uiBtn(btnID, btnLabel, btnVariant, btnRole, false, btnClick)
			}
			if idPrefix == "signin-meth" {
				actionBtn = trackDetailCtrl(btnID, true, actionBtn)
			}
			bodyLines := []m.Node{
				m.HStack(
					m.HStack(headerNodes...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					actionBtn,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			}
			if about := cleanLocalGuidance(mt.GetAbout()); about != "" {
				bodyLines = append(bodyLines, m.Text(about, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			}
			if mt.GetOutside() && mt.GetElsewhere() != "" {
				bodyLines = append(bodyLines, m.Text(cleanLocalGuidance(mt.GetElsewhere()), m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
			cardBodies = append(cardBodies, bodyLines)
			keys = append(keys, fmt.Sprintf("%s-card-%d-%s", idPrefix, i, mt.GetName()))
		}

		if compactRows {
			rows := make([]m.Node, 0, len(cardBodies))
			for i, bodyLines := range cardBodies {
				rows = append(rows, m.VStack(bodyLines...).Gap(0).Style(
					m.NewStyle().WPct(100),
				).Key(keys[i]))
			}
			return m.VStack(rows...).Gap(1).Style(m.NewStyle().WPct(100))
		}

		rowGap := L.GapBlock
		if twoCol && len(cardBodies) > 1 {
			gridRows := make([]m.Node, 0, (len(cardBodies)+1)/2)
			for i := 0; i < len(cardBodies); i += 2 {
				leftCard := m.Box(m.Props{
					Key: keys[i],
					Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).Col().
						WithBorder(m.BorderRounded).WithBorderColor(th.Border).
						PadXY(L.CardX, 0),
				}, cardBodies[i]...)
				var rightCard m.Node
				if i+1 < len(cardBodies) {
					rightCard = m.Box(m.Props{
						Key: keys[i+1],
						Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).Col().
							WithBorder(m.BorderRounded).WithBorderColor(th.Border).
							PadXY(L.CardX, 0),
					}, cardBodies[i+1]...)
				} else {
					rightCard = m.Box(m.Props{
						Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)),
					})
				}
				gridRows = append(gridRows, m.HStack(leftCard, rightCard).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignStretch)))
			}
			return m.VStack(gridRows...).Gap(rowGap).Style(m.NewStyle().WPct(100).MaxW(provTwoColMaxW))
		}

		stacked := make([]m.Node, 0, len(cardBodies))
		for i, bodyLines := range cardBodies {
			stacked = append(stacked, m.Box(m.Props{
				Key:   keys[i],
				Style: m.NewStyle().WPct(100),
			}, cardBox(L, th, true, bodyLines...)))
		}
		return m.VStack(stacked...).Gap(rowGap).Style(m.NewStyle().WPct(100))
	}

	estimateMethodsH := func() int {
		if methodsErr != "" {
			return estimateWrappedLines(detailTextW, methodsErr)
		}
		if methodsLoading && len(methods) == 0 {
			return 1
		}
		if len(methods) == 0 {
			return 1
		}
		return estimateMethodCardsH(L, detailTextW, methods, twoColMethods, compactMethods)
	}

	renderSignInMethods := func(provName, displayName, specName, acctName string) m.Node {
		if methodsErr != "" {
			return m.Text(methodsErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))
		}
		if methodsLoading && len(methods) == 0 {
			return m.Spinner(m.SpinnerProps{Label: "Loading sign-in methods…"})
		}
		if len(methods) == 0 {
			return m.Text("No sign-in methods", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
		}
		return renderMethodCards(provName, displayName, specName, acctName, "", "signin-meth", methods, twoColMethods, compactMethods, false, nil)
	}

	if cur != nil && cur.Prov != nil {
		pr := cur.Prov
		provName := pr.GetName()
		provDisplay := cmp.Or(state.CleanText(pr.GetDisplayName()), provName)
		enabled := !pr.GetDisabled()
		offered := !pr.GetHidden()

		var metaLines []m.Node
		if desc := state.CleanText(pr.GetDescription()); desc != "" {
			metaLines = append(metaLines, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			estDetailH += estimateWrappedLines(detailTextW, desc)
		}
		if why := cleanLocalGuidance(pr.GetWhy()); why != "" {
			metaLines = append(metaLines, m.Text(why, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			estDetailH += estimateWrappedLines(detailTextW, why)
		}
		if len(metaLines) > 0 {
			detailNodes = append(detailNodes, m.VStack(metaLines...).Gap(0).Style(m.NewStyle().WPct(100)).Key("prov-detail-meta"))
		}

		// Provider controls row separating safe toggles from danger actions.
		enKey := "prov-en-" + provName
		offKey := "prov-off-" + provName
		markDetailCtrlPresent(enKey, true)
		markDetailCtrlPresent(offKey, true)
		safeToggles := m.HStack(
			m.Box(m.Props{
				Style: m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) {
					setProvToggleFocus(enKey)
					focusedDetailCtrlRef.Current.Store(enKey)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					clearProvToggleFocus(enKey)
					if anyUIModalOpen() {
						return
					}
					focusedDetailCtrlRef.Current.ClearIf(enKey)
				},
			}, uiSwitchBusy("prov-en-"+provName, enabled, false, isBusy(enKey), "Enabled", func(v bool) {
				runProvRPC(enKey, provDisplay, "", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
					_, err := svc.SetEnabled(ctx, &providerv1.SetEnabledRequest{Provider: provName, On: v})
					return err
				})
			})),
			m.Box(m.Props{
				Style: m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) {
					setProvToggleFocus(offKey)
					focusedDetailCtrlRef.Current.Store(offKey)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					clearProvToggleFocus(offKey)
					if anyUIModalOpen() {
						return
					}
					focusedDetailCtrlRef.Current.ClearIf(offKey)
				},
			}, uiSwitchBusy("prov-off-"+provName, offered, false, isBusy(offKey), "Show in model picker", func(v bool) {
				runProvRPC(offKey, provDisplay, "", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
					_, err := svc.SetOffered(ctx, &providerv1.SetOfferedRequest{Provider: provName, On: v})
					return err
				})
			})),
		).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, 0).WrapItems().Align(m.AlignCenter))

		signOutKey := "prov-signout-" + provName
		removeKey := "prov-remove-" + provName
		dangerActions := m.HStack(
			trackDetailCtrl(signOutKey, true, uiBtnLoading(signOutKey, "Sign out", m.ButtonText, m.RoleWarning, isBusy(signOutKey), isBusy(signOutKey), func() {
				if anyModalOpen || anyUIModalOpen() {
					return
				}
				invalidatePendingReSignIn()
				cancelPendingPrimaryModel()
				nAccts := len(pr.GetAccounts())
				multiAcct := pr.GetRotate() || nAccts > 1
				signOutMsg := fmt.Sprintf("Sign out of saved and external credentials for %s in profile %s?", provDisplay, cmp.Or(p.profile, "default"))
				confirmLabel := "Sign out"
				if multiAcct {
					confirmLabel = "Sign out all"
					if nAccts > 1 {
						signOutMsg = fmt.Sprintf("Sign out of all %d accounts and credentials for %s in profile %s?", nAccts, provDisplay, cmp.Or(p.profile, "default"))
					} else {
						signOutMsg = fmt.Sprintf("Sign out of all accounts and credentials for %s in profile %s?", provDisplay, cmp.Or(p.profile, "default"))
					}
				}
				setConfirm(&confirmAction{
					Title:   "Sign out of " + provDisplay,
					Message: signOutMsg,
					Confirm: confirmLabel,
					Role:    m.RoleWarning,
					Run: func() {
						reqProfile := p.profile
						reqSwitchSeq := link.ProfileSwitchSeq
						var said string
						runProvRPC(signOutKey, provDisplay, "", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
							res, err := svc.SignOut(ctx, &providerv1.SignOutRequest{Provider: provName, All: true})
							if err != nil {
								return err
							}
							said = cmp.Or(cleanLocalGuidance(res.GetSaid()), "Signed out.")
							return nil
						}, func(gen, startRollbackSeq uint64) {
							if !mountedRef.Current.Load() ||
								rpcGenRef.Current.Load() != gen ||
								curProfileRef.Current.Load() != reqProfile ||
								curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
								!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
								p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
								return
							}
							p.app.Notify("success", provDisplay, said)
						})
					},
				})
			})),
			trackDetailCtrl(removeKey, true, uiBtnLoading(removeKey, "Remove", m.ButtonText, m.RoleDanger, isBusy(removeKey), isBusy(removeKey), func() {
				if anyModalOpen || anyUIModalOpen() {
					return
				}
				invalidatePendingReSignIn()
				cancelPendingPrimaryModel()
				setConfirm(&confirmAction{
					Title:   "Remove " + provDisplay,
					Message: fmt.Sprintf("Remove %s and its settings from profile %s?", provDisplay, cmp.Or(p.profile, "default")),
					Confirm: "Remove provider",
					Role:    m.RoleDanger,
					Run: func() {
						reqProfile := p.profile
						reqSwitchSeq := link.ProfileSwitchSeq
						navSeq := provNavSeqRef.Current.Load()
						runProvRPC(removeKey, provDisplay, "Removed provider.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
							_, err := svc.Remove(ctx, &providerv1.RemoveRequest{Provider: provName})
							return err
						}, func(gen, startRollbackSeq uint64) {
							removeStillCurrent := func() bool {
								return mountedRef.Current.Load() &&
									rpcGenRef.Current.Load() == gen &&
									provNavSeqRef.Current.Load() == navSeq &&
									curProfileRef.Current.Load() == reqProfile &&
									curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
									p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) &&
									p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
							}
							if !removeStillCurrent() {
								return
							}
							claimFocus := canQueueFocusFromAsync()
							queueNarrowList := func() {
								req := pendingNarrowListReq{
									gen:         gen,
									seq:         pendingNarrowListSeqRef.Current.Add(1),
									navSeq:      navSeq,
									profile:     reqProfile,
									switchSeq:   reqSwitchSeq,
									rollbackSeq: startRollbackSeq,
									claimFocus:  claimFocus,
								}
								if !removeStillCurrent() {
									return
								}
								updatePendingNarrowList(func(prev pendingNarrowListReq) pendingNarrowListReq {
									if !removeStillCurrent() {
										return prev
									}
									return req
								})
							}
							if narrowSingleRef.Current.Load() {
								queueNarrowList()
								return
							}
							if claimFocus {
								pendingFocusRef.Current.Set("providers-list", "", "")
								if !removeStillCurrent() {
									pendingFocusRef.Current.ClearIf("providers-list")
									return
								}
								if narrowSingleRef.Current.Load() {
									pendingFocusRef.Current.ClearIf("providers-list")
									queueNarrowList()
									return
								}
								bumpFocusTick(func(n uint64) uint64 {
									if !removeStillCurrent() {
										pendingFocusRef.Current.ClearIf("providers-list")
										return n
									}
									return n + 1
								})
							}
						})
					},
				})
			})),
		).Gap(L.GapTextBtn).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

		detailNodes = append(detailNodes, m.HStack(
			safeToggles,
			dangerActions,
		).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapCol, 0).Justify(m.JustifySpaceBetween).WrapItems().Align(m.AlignCenter)).Key("prov-detail-ctrls"))
		if detailTextW < 58 {
			estDetailH += 2
		} else {
			estDetailH++
		}

		if pr.GetOwn() {
			submitAddress := func(source string) {
				reqProfile := p.profile
				reqSwitchSeq := link.ProfileSwitchSeq
				tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
				if !mountedRef.Current.Load() ||
					curProfileRef.Current.Load() != reqProfile ||
					curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
					!tokOK || tokSeq != reqSwitchSeq ||
					p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
					return
				}
				markPaneFocus()
				if addrSaving {
					return
				}
				cli := p.app.Client()
				if cli == nil {
					updateAddrState(func(prev cloudAddrState) cloudAddrState {
						if !mountedRef.Current.Load() ||
							curProfileRef.Current.Load() != reqProfile ||
							curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
							!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
							p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
							return prev
						}
						prev.err = "Not connected to server."
						return prev
					})
					return
				}
				gen := rpcGenRef.Current.Load()
				seq, ok := addrGateRef.Current.tryStart()
				if !ok {
					return
				}
				addrSameScope := func() bool {
					return mountedRef.Current.Load() &&
						rpcGenRef.Current.Load() == gen &&
						addrGateRef.Current.isCurrent(seq) &&
						curProfileRef.Current.Load() == reqProfile &&
						curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
						p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
				}
				addrStillCurrent := func() bool {
					return addrSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
				}
				addrStable := func() bool {
					return addrSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
				}
				if !addrStable() {
					addrGateRef.Current.finish(seq)
					return
				}
				nextAddr := strings.TrimSpace(addrDraft)
				var keyPtr *string
				if addrNeedsKey {
					k := strings.TrimSpace(addrKeyDraft)
					keyPtr = &k
				}
				updateAddrIfCurrent(gen, seq, reqProfile, reqSwitchSeq, startRollbackSeq, func(st *cloudAddrState) {
					st.saving = true
					st.err = ""
				})
				go func() {
					committed := false
					defer func() {
						if !committed && addrGateRef.Current.finish(seq) && addrSameScope() {
							updateAddrState(func(prev cloudAddrState) cloudAddrState {
								if !addrSameScope() {
									return prev
								}
								prev.saving = false
								return prev
							})
						}
					}()
					if !addrStable() {
						return
					}
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					svc := providerv1connect.NewProviderServiceClient(cli.Conn())
					if !addrStable() {
						return
					}
					res, err := svc.SetAddress(ctx, &providerv1.SetAddressRequest{
						Provider: provName,
						Address:  nextAddr,
						Key:      keyPtr,
					})
					if err != nil {
						if !addrStable() {
							return
						}
						errMsg := cleanLocalGuidance(state.ErrorMessage(err))
						if !addrStable() || !addrGateRef.Current.finish(seq) {
							return
						}
						committed = true
						finishAddrIfCurrent(gen, seq, reqProfile, reqSwitchSeq, startRollbackSeq, func(st *cloudAddrState) {
							st.saving = false
							st.err = errMsg
						})
						return
					}
					if res != nil && res.GetNeedsKey() {
						if !addrStable() {
							return
						}
						needKeyMsg := cmp.Or(cleanLocalGuidance(res.GetSaid()), "Changing server origin requires an API key for the new address.")
						if !addrStable() || !addrGateRef.Current.finish(seq) {
							return
						}
						if !addrStable() {
							return
						}
						claimFocus := canQueueFocusFromAsync()
						focusID := "prov-addr-key-" + provName
						if claimFocus {
							pendingFocusRef.Current.Set(focusID, source, "")
							if !addrStable() {
								pendingFocusRef.Current.ClearIf(focusID)
								return
							}
							if curKeyRef.Current.Load() != "p:"+provName {
								pendingFocusRef.Current.ClearIf(focusID)
								claimFocus = false
							}
						}
						if !addrStable() {
							if claimFocus {
								pendingFocusRef.Current.ClearIf(focusID)
							}
							return
						}
						committed = true
						finishAddrIfCurrent(gen, seq, reqProfile, reqSwitchSeq, startRollbackSeq, func(st *cloudAddrState) {
							st.saving = false
							st.needsKey = true
							st.err = needKeyMsg
						})
						if claimFocus && addrStable() {
							bumpFocusTick(func(n uint64) uint64 {
								if !addrStable() {
									pendingFocusRef.Current.ClearIf(focusID)
									return n
								}
								return n + 1
							})
						} else if claimFocus {
							pendingFocusRef.Current.ClearIf(focusID)
						}
						return
					}
					if !addrSameScope() || !addrGateRef.Current.finish(seq) {
						if !addrStillCurrent() {
							markListResync(gen, reqProfile, reqSwitchSeq)
						}
						return
					}
					focusID := "prov-edit-addr-" + provName
					if addrStillCurrent() && canQueueFocusFromAsync() {
						pendingFocusRef.Current.Set(focusID, source, "")
						if !addrStillCurrent() || curKeyRef.Current.Load() != "p:"+provName {
							pendingFocusRef.Current.ClearIf(focusID)
						}
					}
					committed = true
					updateAddrState(func(prev cloudAddrState) cloudAddrState {
						if !addrSameScope() {
							return prev
						}
						prev.saving = false
						prev.editProv = ""
						prev.needsKey = false
						prev.keyDraft = ""
						prev.err = ""
						return prev
					})
					updateBaseURLEdited(func(prev bool) bool {
						if !addrSameScope() {
							return prev
						}
						return false
					})
					if !addrStillCurrent() {
						pendingFocusRef.Current.ClearIf(focusID)
						if addrSameScope() {
							markListResync(gen, reqProfile, reqSwitchSeq)
						}
						return
					}
					if addrStable() {
						p.app.Notify("success", provDisplay, cmp.Or(cleanLocalGuidance(res.GetSaid()), "Updated server address."))
					}
					if !addrStillCurrent() {
						if addrSameScope() {
							markListResync(gen, reqProfile, reqSwitchSeq)
						}
						return
					}
					forceKey := "p:" + provName
					forceModelsRefreshKeyRef.Current.Store(forceKey)
					if !addrStillCurrent() {
						forceModelsRefreshKeyRef.Current.ClearIf(forceKey)
						if addrSameScope() {
							markListResync(gen, reqProfile, reqSwitchSeq)
						}
						return
					}
					reloadIfGen(gen)
				}()
			}

			if addrEditProv == provName {
				addrInnerW := max(16, detailTextW-L.CardX*2-2)
				addrLabel := "Server address (leave blank for default)"
				addrInputID := "prov-addr-input-" + provName
				addrRows := []m.Node{
					m.Text(addrLabel, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("prov-addr-label"),
					m.Box(m.Props{
						Key:            "prov-addr-input",
						Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
						OnFocusCapture: func(*m.FocusEvent) { focusedBaseURLIDRef.Current.Store(addrInputID); syncDetailInputFocused() },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								updateDetailInputFocused(func(bool) bool { return false })
								return
							}
							focusedBaseURLIDRef.Current.ClearIf(addrInputID)
							syncDetailInputFocused()
						},
					}, m.Input(m.InputProps{
						ID:          addrInputID,
						Value:       &addrDraft,
						Placeholder: "https://…",
						ReadOnly:    addrSaving,
						Rounded:     m.RadiusNone,
						OnChange: func(v string) {
							if addrNeedsKey {
								pendingFocusRef.Current.ClearIf("prov-addr-key-" + provName)
							}
							updateAddrState(func(prev cloudAddrState) cloudAddrState {
								prev.draft = v
								prev.err = ""
								if prev.needsKey {
									prev.needsKey = false
									prev.keyDraft = ""
								}
								return prev
							})
						},
						OnSubmit: func(string) { submitAddress(addrInputID) },
						OnKeyDown: func(ev *m.KeyEvent) {
							if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
								ev.StopPropagation()
								ev.PreventDefault()
								closeAddrEditor(true, "")
							}
						},
						Style: formInputStyle(th).WPct(100),
					})),
				}
				addrCardH := 4 + estimateWrappedLines(addrInnerW, addrLabel)
				if addrErr != "" {
					errColor := th.Error
					if addrNeedsKey {
						errColor = th.Warning
					}
					addrRows = append(addrRows, m.Text(addrErr, m.NewStyle().FGColor(errColor).WrapMode(m.WrapWord)).Key("prov-addr-err"))
					addrCardH += estimateWrappedLines(addrInnerW, addrErr)
				}
				if addrNeedsKey {
					keyLabel := "API key for new address (leave blank to clear stored key)"
					addrKeyID := "prov-addr-key-" + provName
					addrRows = append(addrRows,
						m.Text(keyLabel, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("prov-addr-key-label"),
						m.Box(m.Props{
							Key:            "prov-addr-key",
							Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
							OnFocusCapture: func(*m.FocusEvent) { focusedBaseURLIDRef.Current.Store(addrKeyID); syncDetailInputFocused() },
							OnBlurCapture: func(*m.FocusEvent) {
								if anyUIModalOpen() {
									updateDetailInputFocused(func(bool) bool { return false })
									return
								}
								focusedBaseURLIDRef.Current.ClearIf(addrKeyID)
								syncDetailInputFocused()
							},
						}, m.Input(m.InputProps{
							ID:          addrKeyID,
							Value:       &addrKeyDraft,
							Password:    true,
							Placeholder: "Enter API key…",
							ReadOnly:    addrSaving,
							Rounded:     m.RadiusNone,
							OnChange: func(v string) {
								updateAddrState(func(prev cloudAddrState) cloudAddrState {
									prev.keyDraft = v
									return prev
								})
							},
							OnSubmit: func(string) { submitAddress(addrKeyID) },
							OnKeyDown: func(ev *m.KeyEvent) {
								if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
									ev.StopPropagation()
									ev.PreventDefault()
									closeAddrEditor(true, "")
								}
							},
							Style: formInputStyle(th).WPct(100),
						})),
					)
					addrCardH += 1 + estimateWrappedLines(addrInnerW, keyLabel)
				}
				addrSaveID := "prov-addr-save-" + provName
				addrCancelID := "prov-addr-cancel-" + provName
				addrRows = append(addrRows, m.HStack(
					trackDetailCtrl(addrSaveID, true, uiBtnLoading(addrSaveID, "Save", m.ButtonSolid, m.RolePrimary, addrSaving, addrSaving, func() {
						submitAddress(addrSaveID)
					})),
					trackDetailCtrl(addrCancelID, !addrSaving, uiBtn(addrCancelID, "Cancel", m.ButtonText, m.RoleDefault, addrSaving, func() {
						closeAddrEditor(true, addrCancelID)
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0).Align(m.AlignCenter)).Key("prov-addr-actions"))
				detailNodes = append(detailNodes, keyedNode("prov-detail-addr", cardBox(L, th, true, addrRows...)))
				estDetailH += addrCardH + 1
			} else {
				shownAddr := cmp.Or(strings.TrimSpace(pr.GetBaseUrl()), "Default")
				editAddrID := "prov-edit-addr-" + provName
				detailNodes = append(detailNodes, m.HStack(
					m.HStack(
						m.Text("Address:", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
						m.Text(shownAddr, m.NewStyle().FGColor(th.FG).MinW(0).Truncate()),
					).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					trackDetailCtrl(editAddrID, true, uiBtn(editAddrID, "Edit", m.ButtonText, m.RoleDefault, false, func() {
						pendingFocusRef.Current.Set("prov-addr-input-"+provName, editAddrID, "")
						updateAddrState(func(cloudAddrState) cloudAddrState {
							return cloudAddrState{
								editProv: provName,
								draft:    pr.GetBaseUrl(),
							}
						})
						bumpFocusTick(func(n uint64) uint64 { return n + 1 })
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)).Key("prov-detail-addr"))
				estDetailH++
			}
		}

		// Accounts list with flat status indicators and confirmation-gated removal.
		if accts := pr.GetAccounts(); len(accts) > 0 {
			acctCards := make([]m.Node, 0, len(accts))
			estDetailH++
			for _, ac := range accts {
				acct := ac
				acctName := acct.GetName()
				acctDisplay := cmp.Or(state.CleanText(acct.GetTitle()), acctName)
				acctFG := th.FGSecondary
				switch acct.GetStatus() {
				case "ready":
					acctFG = th.Success
				case "limited":
					acctFG = th.Warning
				case "needs_sign_in", "dead":
					acctFG = th.Error
				}
				stateText := humanizeAccountState(acct.GetState(), acct.GetStatus())
				hdrBadges := []m.Node{
					m.Text(acctDisplay, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()),
				}
				if acct.GetActive() {
					hdrBadges = append(hdrBadges, statusDot(th, "●", "Active", th.Success, th.Success, m.Color{}))
				}
				hdrBadges = append(hdrBadges,
					m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
					statusTag(th, stateText, acctFG),
				)

				var actControls []m.Node
				usedActKeys := make(map[string]int, len(acct.GetActions())+1)
				uniqueActKey := func(base string) string {
					n := usedActKeys[base]
					usedActKeys[base] = n + 1
					if n == 0 {
						return base
					}
					return fmt.Sprintf("%s-%d", base, n)
				}
				if !acct.GetActive() {
					useKey := "acct-use-" + provName + "-" + acctName
					actControls = append(actControls, keyedNode(uniqueActKey(useKey), trackDetailCtrl(useKey, true, uiBtnLoading(useKey, "Use", m.ButtonFlat, m.RolePrimary, isBusy(useKey), isBusy(useKey), func() {
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("prov-en-" + provName)
						}
						runProvRPC(useKey, provDisplay, "Pinned account "+acctDisplay+".", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
							_, err := svc.UseAccount(ctx, &providerv1.UseAccountRequest{Provider: provName, Account: acctName})
							return err
						})
					}))))
				}
				reSignInBusy := reSignInLoadingKey == provName+":"+acctName
				for _, act := range acct.GetActions() {
					switch act {
					case providerv1.AccountAction_ACCOUNT_ACTION_SIGN_IN:
						signInID := "acct-signin-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(signInID), trackDetailCtrl(signInID, true, uiBtnLoading(signInID, "Re-sign in", m.ButtonText, m.RoleDefault, reSignInBusy, reSignInBusy, func() {
							openAccountReSignIn(provName, provDisplay, acctName, acct.GetAuth())
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_EDIT_KEY:
						editKeyID := "acct-editkey-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(editKeyID), trackDetailCtrl(editKeyID, true, uiBtnLoading(editKeyID, "Update key", m.ButtonText, m.RoleDefault, reSignInBusy, reSignInBusy, func() {
							openAccountReSignIn(provName, provDisplay, acctName, acct.GetAuth())
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_RENEW:
						renewKey := "acct-renew-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(renewKey), trackDetailCtrl(renewKey, true, uiBtnLoading(renewKey, "Renew", m.ButtonText, m.RoleDefault, isBusy(renewKey), isBusy(renewKey), func() {
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("prov-en-" + provName)
							}
							runProvRPC(renewKey, acctDisplay, "Renewed token.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.Renew(ctx, &providerv1.RenewRequest{Provider: provName, Account: acctName})
								return err
							})
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_CLEAR_LIMIT:
						resetKey := "acct-reset-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(resetKey), trackDetailCtrl(resetKey, true, uiBtnLoading(resetKey, "Reset limit", m.ButtonText, m.RoleDefault, isBusy(resetKey), isBusy(resetKey), func() {
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("prov-en-" + provName)
							}
							runProvRPC(resetKey, acctDisplay, "Cleared rate limit.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.Reset(ctx, &providerv1.ResetRequest{Provider: provName, Account: acctName})
								return err
							})
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_ROTATION:
						rotOn := acct.GetRotate()
						rotKey := "acct-rot-" + provName + "-" + acctName
						markDetailCtrlPresent(rotKey, true)
						actControls = append(actControls, m.Box(m.Props{
							Key:   uniqueActKey(rotKey),
							Style: m.NewStyle().Fixed(),
							OnFocusCapture: func(*m.FocusEvent) {
								setProvToggleFocus(rotKey)
								focusedDetailCtrlRef.Current.Store(rotKey)
							},
							OnBlurCapture: func(*m.FocusEvent) {
								clearProvToggleFocus(rotKey)
								if anyUIModalOpen() {
									return
								}
								focusedDetailCtrlRef.Current.ClearIf(rotKey)
							},
						}, uiSwitchBusy(
							"acct-rot-"+provName+"-"+acctName,
							rotOn,
							false,
							isBusy(rotKey),
							"Rotation",
							func(v bool) {
								runProvRPC(rotKey, acctDisplay, "", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
									_, err := svc.SetTurns(ctx, &providerv1.SetTurnsRequest{Provider: provName, Account: acctName, On: v})
									return err
								})
							},
						)))
					case providerv1.AccountAction_ACCOUNT_ACTION_MOVE_UP:
						targetPlace := max(int32(0), acct.GetPlace()-1)
						upKey := "acct-up-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(upKey), trackDetailCtrl(upKey, true, uiBtnLoading(upKey, "Move up", m.ButtonText, m.RoleDefault, isBusy(upKey), isBusy(upKey), func() {
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("prov-en-" + provName)
							}
							runProvRPC(upKey, acctDisplay, "Moved account up.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.MoveAccount(ctx, &providerv1.MoveAccountRequest{Provider: provName, Account: acctName, Priority: targetPlace})
								return err
							})
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_MOVE_DOWN:
						targetPlace := acct.GetPlace() + 1
						downKey := "acct-down-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(downKey), trackDetailCtrl(downKey, true, uiBtnLoading(downKey, "Move down", m.ButtonText, m.RoleDefault, isBusy(downKey), isBusy(downKey), func() {
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("prov-en-" + provName)
							}
							runProvRPC(downKey, acctDisplay, "Moved account down.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.MoveAccount(ctx, &providerv1.MoveAccountRequest{Provider: provName, Account: acctName, Priority: targetPlace})
								return err
							})
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_STORE_KEY:
						storeKey := "acct-store-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(storeKey), trackDetailCtrl(storeKey, true, uiBtnLoading(storeKey, "Save key", m.ButtonText, m.RoleDefault, isBusy(storeKey), isBusy(storeKey), func() {
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("prov-en-" + provName)
							}
							runProvRPC(storeKey, acctDisplay, "Stored API key in profile.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.KeepKey(ctx, &providerv1.KeepKeyRequest{Provider: provName, Account: acctName})
								return err
							})
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_RENAME:
						renameID := "acct-rename-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(renameID), trackDetailCtrl(renameID, true, uiBtn(renameID, "Rename", m.ButtonText, m.RoleDefault, false, func() {
							if anyModalOpen || anyUIModalOpen() {
								return
							}
							invalidatePendingReSignIn()
							cancelPendingPrimaryModel()
							setConfirm(nil)
							renameGateRef.Current.invalidate()
							setRenameDraft(acctDisplay)
							updateRenameState(func(cloudRenameState) cloudRenameState {
								return cloudRenameState{
									acct: &renameAccountState{
										ProvName:    provName,
										ProvDisplay: provDisplay,
										AcctName:    acctName,
										Current:     acctDisplay,
									},
								}
							})
						}))))
					case providerv1.AccountAction_ACCOUNT_ACTION_REMOVE:
						rmKey := "acct-rm-" + provName + "-" + acctName
						actControls = append(actControls, keyedNode(uniqueActKey(rmKey), trackDetailCtrl(rmKey, true, uiBtnLoading(rmKey, "Remove", m.ButtonText, m.RoleDanger, isBusy(rmKey), isBusy(rmKey), func() {
							if anyModalOpen || anyUIModalOpen() {
								return
							}
							invalidatePendingReSignIn()
							cancelPendingPrimaryModel()
							setConfirm(&confirmAction{
								Title:   "Remove account",
								Message: fmt.Sprintf("Remove account %s from %s?", acctDisplay, provDisplay),
								Confirm: "Remove account",
								Role:    m.RoleDanger,
								Run: func() {
									reqProfile := p.profile
									reqSwitchSeq := link.ProfileSwitchSeq
									runProvRPC(rmKey, acctDisplay, "Removed account.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
										_, err := svc.RemoveAccount(ctx, &providerv1.RemoveAccountRequest{Provider: provName, Account: acctName})
										return err
									}, func(gen, startRollbackSeq uint64) {
										rmAcctStillCurrent := func() bool {
											return mountedRef.Current.Load() &&
												rpcGenRef.Current.Load() == gen &&
												curKeyRef.Current.Load() == "p:"+provName &&
												curProfileRef.Current.Load() == reqProfile &&
												curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
												p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) &&
												p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
										}
										if !rmAcctStillCurrent() {
											return
										}
										if canQueueFocusFromAsync() {
											focusID := "prov-en-" + provName
											pendingFocusRef.Current.Set(focusID, "", "")
											if !rmAcctStillCurrent() {
												pendingFocusRef.Current.ClearIf(focusID)
												return
											}
											bumpFocusTick(func(n uint64) uint64 {
												if !rmAcctStillCurrent() {
													pendingFocusRef.Current.ClearIf(focusID)
													return n
												}
												return n + 1
											})
										}
									})
								},
							})
						}))))
					}
				}

				cardRows := []m.Node{
					m.HStack(hdrBadges...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()).Key("acct-hdr"),
				}
				acctInnerW := max(16, detailTextW-L.CardX*2-2)
				acctH := 1
				sub := cmp.Or(state.CleanText(acct.GetIdentity()), cleanLocalGuidance(acct.GetStanding()), state.CleanText(acct.GetCredentialSource()))
				if sub != "" {
					cardRows = append(cardRows, m.Text(sub, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("acct-sub"))
					acctH += estimateWrappedLines(acctInnerW, sub)
				}
				if tr := cleanLocalGuidance(acct.GetTrouble()); tr != "" {
					cardRows = append(cardRows, m.Text(tr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("acct-trouble"))
					acctH += estimateWrappedLines(acctInnerW, tr)
				}
				if len(actControls) > 0 {
					cardRows = append(cardRows, m.HStack(actControls...).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, L.GapWrapY).WrapItems().Align(m.AlignCenter)).Key("acct-actions"))
					acctH++
					if len(actControls) > 4 && acctInnerW < 76 {
						acctH += 1 + L.GapWrapY
					}
				}
				estDetailH += 2 + acctH
				acctCards = append(acctCards, m.Box(m.Props{
					Key:   "acct-" + acctName,
					Style: m.NewStyle().WPct(100),
				}, cardBox(L, th, true, cardRows...)))
			}
			estDetailH += 1 + max(0, len(acctCards)-1)*L.GapBlock
			detailNodes = append(detailNodes, keyedNode("prov-detail-accts", editorialSection(L,
				microLabel(th, fmt.Sprintf("Accounts (%d)", len(accts))),
				m.VStack(acctCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			)))
		}

		// Connect / Add another account section with optional account label input.
		detailNodes = append(detailNodes,
			m.Divider().Key("prov-detail-div-add"),
			keyedNode("prov-detail-add", editorialSection(L,
				microLabel(th, "Add account"),
				m.VStack(
					m.Text("Label (optional)", m.NewStyle().FGColor(th.FGSecondary)),
					m.Box(m.Props{
						Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
						OnFocusCapture: func(*m.FocusEvent) { acctLabelFocusedRef.Current.Store(true); syncDetailInputFocused() },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								updateDetailInputFocused(func(bool) bool { return false })
								return
							}
							acctLabelFocusedRef.Current.Store(false)
							syncDetailInputFocused()
						},
					}, m.Input(m.InputProps{
						ID:          "prov-account-label",
						Value:       &accountTitle,
						Placeholder: "e.g., Work, Personal…",
						Rounded:     m.RadiusNone,
						OnChange:    setAccountTitle,
						OnKeyDown: func(ev *m.KeyEvent) {
							if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
								ev.StopPropagation()
								ev.PreventDefault()
								if accountTitle != "" {
									setAccountTitle("")
									return
								}
								acctLabelFocusedRef.Current.Store(false)
								syncDetailInputFocused()
								if appHandle.SetFocus != nil {
									if narrowSingle {
										appHandle.SetFocus("prov-pane-detail")
									} else {
										appHandle.SetFocus("prov-en-" + provName)
									}
								}
							}
						},
						Style: formInputStyle(th).WPct(100),
					})),
				).Gap(0).Style(m.NewStyle().WPct(100)),
			)),
			keyedNode("prov-detail-methods", renderSignInMethods(provName, provDisplay, "", "")),
		)
		estDetailH += 5 + estimateMethodsH()

		// Models section with explicit Set primary button and active primary indicator.
		executeSetPrimary := func(ctx context.Context, cli *icebath.Client, gen, saveSeq, startRollbackSeq uint64, mid, token string) {
			reqProfile := p.profile
			reqSwitchSeq := link.ProfileSwitchSeq
			isSameScope := func() bool {
				return mountedRef.Current.Load() &&
					rpcGenRef.Current.Load() == gen &&
					primarySaveGateRef.Current.isCurrent(saveSeq) &&
					curProfileRef.Current.Load() == reqProfile &&
					curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
					p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
			}
			isStillCurrent := func() bool {
				return isSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
			}
			isStable := func() bool {
				return isSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
			}
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			if !isStable() {
				return
			}
			if _, err := svc.SetPrimary(ctx, &providerv1.SetPrimaryRequest{Provider: provName, Model: mid, Token: token}); err != nil {
				if isStable() {
					p.app.Notify("error", "Primary model", cleanLocalGuidance(state.ErrorMessage(err)))
				}
				return
			}
			if !isStable() {
				if isStillCurrent() {
					reloadIfGen(gen)
				} else if isSameScope() {
					markListResync(gen, reqProfile, reqSwitchSeq)
				}
				return
			}
			if sid := p.app.Active.Get().ID; sid != "" {
				if !isStable() {
					if isStillCurrent() {
						reloadIfGen(gen)
					} else if isSameScope() {
						markListResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
				if _, err := agentv1connect.NewAgentServiceClient(cli.Conn()).SetModel(ctx, &agentv1.SetModelRequest{
					SessionId: sid,
					Provider:  provName,
					Model:     mid,
					Confirm:   token,
				}); err != nil {
					if isStable() {
						p.app.Notify("warning", "Primary model", fmt.Sprintf("Primary model set to %s, but switching the active session failed: %s", mid, cleanLocalGuidance(state.ErrorMessage(err))))
					}
					if isStillCurrent() {
						reloadIfGen(gen)
					} else if isSameScope() {
						markListResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
			}
			if isStable() {
				p.app.Notify("success", "Primary model", fmt.Sprintf("Primary model set to %s.", mid))
			}
			if isStillCurrent() {
				reloadIfGen(gen)
			} else if isSameScope() {
				markListResync(gen, reqProfile, reqSwitchSeq)
			}
		}
		applyPrimaryModel := func(mid, token string) {
			reqProfile := p.profile
			reqSwitchSeq := link.ProfileSwitchSeq
			tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
			if !mountedRef.Current.Load() ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!tokOK || tokSeq != reqSwitchSeq ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Primary model", "Not connected to server.")
				}
				return
			}
			reSignInMuRef.Current.Lock()
			if !mountedRef.Current.Load() ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				reSignInMuRef.Current.Unlock()
				return
			}
			primaryGuardSeqRef.Current.Add(1)
			primaryGuardActiveSeqRef.Current.Store(0)
			saveSeq, ok := primarySaveGateRef.Current.tryStart()
			gen := rpcGenRef.Current.Load()
			reSignInMuRef.Current.Unlock()
			if !ok {
				return
			}
			if !mountedRef.Current.Load() ||
				rpcGenRef.Current.Load() != gen ||
				!primarySaveGateRef.Current.isCurrent(saveSeq) ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				primarySaveGateRef.Current.finish(saveSeq)
				syncPrimarySaving()
				return
			}
			syncPrimarySaving()
			go func() {
				defer func() {
					if primarySaveGateRef.Current.finish(saveSeq) {
						syncPrimarySaving()
					}
				}()
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				executeSetPrimary(ctx, cli, gen, saveSeq, startRollbackSeq, mid, token)
			}()
		}
		setPrimaryModel := func(mid string) {
			if mid == "" || primarySaving || anyModalOpen || anyUIModalOpen() {
				return
			}
			reqProfile := p.profile
			reqSwitchSeq := link.ProfileSwitchSeq
			tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
			if !mountedRef.Current.Load() ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!tokOK || tokSeq != reqSwitchSeq ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
					p.app.Notify("error", "Primary model", "Not connected to server.")
				}
				return
			}
			guardSeq, gen, ok := tryStartPrimaryGuard()
			if !ok {
				return
			}
			guardStillCurrent := func() bool {
				return mountedRef.Current.Load() &&
					rpcGenRef.Current.Load() == gen &&
					primaryGuardSeqRef.Current.Load() == guardSeq &&
					curKeyRef.Current.Load() == "p:"+provName &&
					curProfileRef.Current.Load() == reqProfile &&
					curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
					p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) &&
					p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq &&
					!anyModalOpenRef.Current.Load() &&
					!anyUIModalOpen()
			}
			if !guardStillCurrent() {
				reSignInMuRef.Current.Lock()
				if primaryGuardActiveSeqRef.Current.Load() == guardSeq {
					primaryGuardActiveSeqRef.Current.Store(0)
				}
				reSignInMuRef.Current.Unlock()
				syncPrimarySaving()
				return
			}
			setPendingPrimaryConfirm(nil)
			syncPrimarySaving()
			go func() {
				var saveSeq uint64
				defer func() {
					reSignInMuRef.Current.Lock()
					guardCleared := primaryGuardActiveSeqRef.Current.Load() == guardSeq
					if guardCleared {
						primaryGuardActiveSeqRef.Current.Store(0)
					}
					reSignInMuRef.Current.Unlock()
					saveFinished := saveSeq != 0 && primarySaveGateRef.Current.finish(saveSeq)
					if guardCleared || saveFinished {
						syncPrimarySaving()
					}
				}()
				if !guardStillCurrent() {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				svc := providerv1connect.NewProviderServiceClient(cli.Conn())
				if !guardStillCurrent() {
					return
				}
				gr, err := svc.Guard(ctx, &providerv1.GuardRequest{
					Provider: provName,
					Model:    mid,
					Setting:  "model",
				})
				if !guardStillCurrent() {
					return
				}
				if err != nil {
					p.app.Notify("error", "Primary model", cleanLocalGuidance(state.ErrorMessage(err)))
					return
				}
				if gr != nil && gr.GetNever() {
					refusal := cmp.Or(cleanLocalGuidance(gr.GetText()), fmt.Sprintf("%s cannot be set as the primary model.", mid))
					p.app.Notify("error", cmp.Or(state.CleanText(gr.GetTitle()), "Model blocked"), refusal)
					return
				}
				if gr != nil && len(gr.GetWarnings()) > 0 {
					warnMsg := cleanLocalGuidance(gr.GetText())
					if warnMsg == "" {
						var lines []string
						for _, w := range gr.GetWarnings() {
							if txt := cleanLocalGuidance(w.GetText()); txt != "" {
								lines = append(lines, txt)
							}
						}
						warnMsg = cmp.Or(strings.Join(lines, "\n"), fmt.Sprintf("Allow %s as the primary model?", mid))
					}
					token := gr.GetToken()
					if guardStillCurrent() {
						pending := &pendingPrimaryConfirmOpen{
							seq:         guardSeq,
							gen:         gen,
							profile:     reqProfile,
							switchSeq:   reqSwitchSeq,
							rollbackSeq: startRollbackSeq,
							provName:    provName,
							confirm: &confirmAction{
								Title:   cmp.Or(state.CleanText(gr.GetTitle()), "Confirm primary model"),
								Message: warnMsg,
								Confirm: "Allow and set primary",
								Role:    m.RoleWarning,
								Run: func() {
									applyPrimaryModel(mid, token)
								},
							},
						}
						updatePendingPrimaryConfirm(func(prev *pendingPrimaryConfirmOpen) *pendingPrimaryConfirmOpen {
							if !guardStillCurrent() {
								return prev
							}
							return pending
						})
					}
					return
				}
				token := ""
				if gr != nil {
					token = gr.GetToken()
				}
				// Guard passed without warnings: transition from modal-cancellable Guard
				// gating into unmount/profile/link-only SetPrimary save gating.
				reSignInMuRef.Current.Lock()
				canProceed := guardStillCurrent()
				if canProceed {
					var started bool
					saveSeq, started = primarySaveGateRef.Current.tryStart()
					if started && primaryGuardActiveSeqRef.Current.Load() == guardSeq {
						primaryGuardActiveSeqRef.Current.Store(0)
					}
					canProceed = started
				}
				reSignInMuRef.Current.Unlock()
				if !canProceed {
					return
				}
				syncPrimarySaving()
				executeSetPrimary(ctx, cli, gen, saveSeq, startRollbackSeq, mid, token)
			}()
		}

		if len(models) == 0 {
			modelsEmptyNode := m.Text("No models", m.NewStyle().FGColor(th.FGSecondary))
			modelsEmptyLines := 1
			if modelsErr != "" {
				modelsEmptyNode = m.Text(modelsErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))
				modelsEmptyLines = estimateWrappedLines(detailTextW, modelsErr)
			}
			detailNodes = append(detailNodes,
				m.Divider().Key("prov-detail-div-models"),
				keyedNode("prov-detail-models", editorialSection(L,
					microLabel(th, "Models"),
					modelsEmptyNode,
				)),
			)
			estDetailH += 3 + modelsEmptyLines
		} else {
			listH := min(10, max(5, len(models)+2))
			estDetailH += 3 + listH
			modelsFilterInputID := "prov-models-" + provName + "-filter"
			modelsFilterBarActive := modelsFilterEditing || modelsFilter != ""
			modelsVisH := listH
			if modelsFilterBarActive {
				modelsVisH = max(1, listH-1)
			}
			modelsRowRightPad := 0
			if modelsVisH >= 2 && modelsDisplayCount > modelsVisH {
				modelsRowRightPad = L.ScrollGap
			}
			var modelsSectionBody []m.Node
			if modelsErr != "" {
				modelsSectionBody = append(modelsSectionBody, m.Box(m.Props{
					Key:   "prov-models-err",
					Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 1, 0),
				}, m.Text(modelsErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))))
				estDetailH += estimateWrappedLines(detailTextW, modelsErr) + 1
			}
			modelsSectionBody = append(modelsSectionBody, m.Box(m.Props{
				Key:   "prov-models-" + provName,
				Style: m.NewStyle().WPct(100).H(listH),
				OnFocusCapture: func(ev *m.FocusEvent) {
					modelsFocusedRef.Current.Store(true)
					isFilter := ev != nil && ev.Target != nil && ev.Target.ID() == modelsFilterInputID
					setModelsFilterEditing(isFilter)
					syncDetailInputFocused()
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if anyUIModalOpen() {
						updateModelsFocused(func(bool) bool { return false })
						return
					}
					if ev != nil && wsNodeContains(ev.CurrentTarget, ev.RelatedTarget) {
						return
					}
					modelsFocusedRef.Current.Store(false)
					setModelsFilterEditing(false)
					syncDetailInputFocused()
				},
				OnKeyDown: func(ev *m.KeyEvent) {
					if !ev.DefaultPrevented() && ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
						ev.StopPropagation()
						ev.PreventDefault()
						modelsFocusedRef.Current.Store(false)
						setModelsFilterEditing(false)
						syncDetailInputFocused()
						if narrowSingle {
							openNarrowList("")
						} else if appHandle.SetFocus != nil {
							appHandle.SetFocus("prov-en-" + provName)
						}
					}
				},
			}, m.VirtualList(m.VirtualListProps[string]{
				ID:             "prov-models-" + provName,
				Items:          models,
				Selected:       &mIdx,
				ItemHeight:     1,
				Filterable:     true,
				FilterText:     &modelsFilter,
				OnFilterChange: setModelsFilter,
				ItemKey:        func(s string) string { return s },
				FilterKey:      func(s string) string { return s },
				Style:          m.NewStyle().WPct(100).HPct(100),
				OnSelect:       func(_ int, mid string) { setSelectedModel(mid) },
				OnActivate: func(_ int, mid string) {
					setSelectedModel(mid)
					if resp != nil && resp.GetPrimaryProvider() == provName && resp.GetPrimaryModel() == mid {
						return
					}
					setPrimaryModel(mid)
				},
				RenderItem: func(mid string, _ int, selected, focused bool) m.Node {
					isPrimary := resp != nil && resp.GetPrimaryProvider() == provName && resp.GetPrimaryModel() == mid
					selBG := unfocusedSelBG(th)
					midSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					if selected && focused {
						midSt = midSt.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
					} else if selected {
						midSt = midSt.FGColor(th.FGHighlight).BGColor(selBG)
					}
					parts := []m.Node{
						m.Text(mid, midSt),
					}
					if isPrimary {
						pSt := m.NewStyle().FGColor(th.Success).Bold().Fixed().NoWrapText()
						if selected && focused {
							pSt = pSt.FGColor(m.Mix(th.Success, th.FGHighlightStrong, 0.35)).BGColor(th.FGHighlightBG)
						} else if selected {
							pSt = pSt.FGColor(selectedAccentFG(th, th.Success, true)).BGColor(selBG)
						}
						parts = append(parts, m.Text("Primary", pSt))
					}
					return listRowFocusPad(L, th, selected, focused, 0, modelsRowRightPad, m.HStack(parts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)))
				},
			})))
			detailNodes = append(detailNodes,
				m.Divider().Key("prov-detail-div-models"),
				keyedNode("prov-detail-models", editorialSection(L,
					m.HStack(
						microLabel(th, fmt.Sprintf("Models (%d)", len(models))),
						m.Box(m.Props{
							Style:          m.NewStyle().Fixed(),
							OnFocusCapture: func(*m.FocusEvent) { setPrimaryFocusedRef.Current.Store(true) },
							OnBlurCapture: func(*m.FocusEvent) {
								if anyUIModalOpen() {
									return
								}
								setPrimaryFocusedRef.Current.Store(false)
							},
						}, uiBtnLoading("prov-set-primary-"+provName, "Set primary", m.ButtonText, m.RolePrimary, selModelID == "" || selIsPrimary || primarySaving, primarySaving, func() {
							setPrimaryFocusedRef.Current.Store(false)
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("prov-models-" + provName)
							}
							setPrimaryModel(selModelID)
						})),
					).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
					modelsSectionBody...,
				)),
			)
		}
	} else if cur != nil && cur.Spec != nil {
		sp := cur.Spec
		specName := sp.GetName()
		specDisplay := cmp.Or(state.CleanText(sp.GetDisplayName()), specName)

		var metaLines []m.Node
		if desc := state.CleanText(sp.GetDescription()); desc != "" {
			metaLines = append(metaLines, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			estDetailH += estimateWrappedLines(detailTextW, desc)
		}
		if src := state.CleanText(sp.GetDetectedSource()); src != "" {
			srcLine := "Detected: " + src
			metaLines = append(metaLines, m.Text(srcLine, m.NewStyle().FGColor(th.Success).WrapMode(m.WrapWord)))
			estDetailH += estimateWrappedLines(detailTextW, srcLine)
		}
		if envLine := renderKeyEnvLine(th, sp.GetKeyEnv(), checkLocalEnv); envLine != nil {
			metaLines = append(metaLines, envLine)
			parts := make([]string, 0, len(sp.GetKeyEnv()))
			for _, k := range sp.GetKeyEnv() {
				if checkLocalEnv && os.Getenv(k) != "" {
					parts = append(parts, k+" (set)")
				} else {
					parts = append(parts, k)
				}
			}
			estDetailH += estimateWrappedLines(detailTextW, "Env: "+strings.Join(parts, ", "))
		}
		if sp.GetSignupUrl() != "" {
			urlLine := "Keys: " + sp.GetSignupUrl()
			metaLines = append(metaLines, m.Text(urlLine, m.NewStyle().FGColor(th.Primary).Underline().Link(sp.GetSignupUrl()).WrapMode(m.WrapWord)))
			estDetailH += estimateWrappedLines(detailTextW, urlLine)
		}
		if len(metaLines) > 0 {
			detailNodes = append(detailNodes, m.VStack(metaLines...).Gap(0).Style(m.NewStyle().WPct(100)).Key("spec-detail-meta"))
		}
		if sp.GetOwn() || sp.GetNeedsAddress() || sp.GetLocal() {
			detailNodes = append(detailNodes, m.VStack(
				m.Text("Base URL", m.NewStyle().FGColor(th.FGSecondary)),
				m.Box(m.Props{
					Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
					OnFocusCapture: func(*m.FocusEvent) { focusedBaseURLIDRef.Current.Store("spec-baseurl"); syncDetailInputFocused() },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							updateDetailInputFocused(func(bool) bool { return false })
							return
						}
						focusedBaseURLIDRef.Current.ClearIf("spec-baseurl")
						syncDetailInputFocused()
					},
				}, m.Input(m.InputProps{
					ID:          "spec-baseurl",
					Value:       &baseURL,
					Placeholder: "Server base URL…",
					Rounded:     m.RadiusNone,
					OnChange: func(v string) {
						setBaseURL(v)
						setBaseURLEdited(true)
					},
					OnKeyDown: func(ev *m.KeyEvent) {
						if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
							ev.StopPropagation()
							ev.PreventDefault()
							if baseURL != "" {
								setBaseURL("")
								setBaseURLEdited(false)
								return
							}
							focusedBaseURLIDRef.Current.ClearIf("spec-baseurl")
							syncDetailInputFocused()
							if appHandle.SetFocus != nil {
								switch {
								case narrowSingle:
									appHandle.SetFocus("prov-pane-detail")
								case sp.GetSkipsCredentials():
									appHandle.SetFocus("spec-add-" + specName)
								case methodsErr == "" && len(methods) > 0:
									appHandle.SetFocus("signin-meth-0")
								default:
									appHandle.SetFocus("prov-refresh")
								}
							}
						}
					},
					Style: formInputStyle(th).WPct(100),
				})),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("spec-detail-baseurl"))
			estDetailH += 2
		}
		if sp.GetSkipsCredentials() {
			addKey := "spec-add-" + specName
			detailNodes = append(detailNodes, m.HStack(
				trackDetailCtrl(addKey, true, uiBtnLoading(addKey, "Add Provider", m.ButtonSolid, m.RolePrimary, isBusy(addKey), isBusy(addKey), func() {
					markPaneFocus()
					reqProfile := p.profile
					reqSwitchSeq := link.ProfileSwitchSeq
					var addedProv string
					runProvRPC(addKey, specDisplay, "Provider added.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
						res, err := svc.Add(ctx, &providerv1.AddRequest{Spec: specName, BaseUrl: strings.TrimSpace(baseURL)})
						if err != nil {
							return err
						}
						if res != nil && res.GetProvider() != nil {
							addedProv = res.GetProvider().GetName()
						}
						return nil
					}, func(gen, startRollbackSeq uint64) {
						addStillCurrent := func() bool {
							return mountedRef.Current.Load() &&
								rpcGenRef.Current.Load() == gen &&
								curProfileRef.Current.Load() == reqProfile &&
								curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
								p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) &&
								p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
						}
						if !addStillCurrent() {
							return
						}
						if addedProv != "" {
							selectKey := "p:" + addedProv
							busyMuRef.Current.Lock()
							selectOK := addStillCurrent()
							if selectOK {
								pendingSelectKeyRef.Current = selectKey
							}
							busyMuRef.Current.Unlock()
							if !selectOK {
								return
							}
							if !addStillCurrent() {
								busyMuRef.Current.Lock()
								if pendingSelectKeyRef.Current == selectKey {
									pendingSelectKeyRef.Current = ""
								}
								busyMuRef.Current.Unlock()
								return
							}
							if canQueueFocusFromAsync() {
								focusID := "prov-en-" + addedProv
								pendingFocusRef.Current.Set(focusID, "spec-add-"+specName, "")
								if !addStillCurrent() {
									pendingFocusRef.Current.ClearIf(focusID)
									busyMuRef.Current.Lock()
									if pendingSelectKeyRef.Current == selectKey {
										pendingSelectKeyRef.Current = ""
									}
									busyMuRef.Current.Unlock()
									return
								}
							}
						}
					})
				})),
			).Key("spec-detail-add"))
			estDetailH++
		}
		if !(sp.GetSkipsCredentials() && !methodsLoading && methodsErr == "" && len(methods) == 0) {
			signInHdrPadBot := 1
			signInSection := m.VStack(
				m.Box(m.Props{
					Style: m.NewStyle().WPct(100).PadTRBL(0, 0, signInHdrPadBot, 0),
				}, microLabel(th, "Sign in")),
				renderSignInMethods("", specDisplay, specName, ""),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("spec-detail-signin")
			detailNodes = append(detailNodes, signInSection)
			estDetailH += 1 + signInHdrPadBot + estimateMethodsH()
		}
	} else if offline && noProvidersLoaded {
		offMsg := "Not connected to server."
		detailNodes = append(detailNodes, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("prov-detail-offline"))
		estDetailH += estimateWrappedLines(detailTextW, offMsg)
	}

	// Interactive Sign-In Modal driven by (*icebath.Client).SignIn.
	var signInModal m.Node
	signInInfoScrolls := false
	if flow.Active || flow.DoneMsg != "" || flow.ErrorMsg != "" {
		textWFull := modalInnerW(L.DialogAuthW, winW)
		textWScroll := max(16, textWFull-L.ScrollGap-1)

		var infoNodes []m.Node
		var estTexts []string
		extraLinesFull := 0
		extraLinesScroll := 0
		showStage := curPrompt == nil && flow.Stage != ""
		if showStage {
			infoNodes = append(infoNodes, m.HStack(
				m.Spinner(m.SpinnerProps{Role: m.RolePrimary, Style: m.NewStyle().BGColor(th.BG).Fixed()}),
				m.Text(flow.Stage, m.NewStyle().FGColor(th.FG).BGColor(th.BG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			).Gap(1).Style(m.NewStyle().WPct(100).BGColor(th.BG).Align(m.AlignStart)).Key("signin-stage"))
			extraLinesFull += max(1, len(m.WrapText(flow.Stage, max(8, textWFull-2), m.WrapWord)))
			extraLinesScroll += max(1, len(m.WrapText(flow.Stage, max(8, textWScroll-2), m.WrapWord)))
		}
		for i, ln := range flow.Lines {
			if showStage && i == len(flow.Lines)-1 && ln == flow.Stage {
				continue
			}
			infoNodes = append(infoNodes, m.Text(ln, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key(fmt.Sprintf("sl-%d", i)))
			estTexts = append(estTexts, ln)
		}
		if flow.Code != "" {
			codeVal := flow.Code
			codeLine := "Code: " + codeVal
			infoNodes = append(infoNodes, keyedNode("signin-code", cardBox(L, th, true,
				m.HStack(
					m.Text(codeLine, m.NewStyle().FGColor(th.Primary).Bold().Grow(1).MinW(0).WrapMode(m.WrapWord)),
					m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("copy") },
						OnBlurCapture:  func(*m.FocusEvent) { clearFlowFocusKind("copy") },
					}, uiBtn("signin-copy-code", "Copy code", m.ButtonFlat, m.RoleDefault, false, func() {
						clip.Copy(codeVal)
						p.app.Notify("success", cmp.Or(flow.ProviderName, "Sign-In"), "Copied verification code.")
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			)))
			codeBtnReserve := 2 + 2*L.CardX + m.StringWidth("Copy code") + 4 + L.GapInline
			extraLinesFull += 2 + estimateWrappedLines(max(12, textWFull-codeBtnReserve), codeLine)
			extraLinesScroll += 2 + estimateWrappedLines(max(12, textWScroll-codeBtnReserve), codeLine)
		}
		if flow.Link != "" {
			linkVal := flow.Link
			urlLine := "URL: " + linkVal
			infoNodes = append(infoNodes, m.HStack(
				m.Text(urlLine, m.NewStyle().FGColor(th.Primary).Underline().Link(linkVal).Grow(1).MinW(0).WrapMode(m.WrapChar)),
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("copy") },
					OnBlurCapture:  func(*m.FocusEvent) { clearFlowFocusKind("copy") },
				}, uiBtn("signin-copy-url", "Copy URL", m.ButtonFlat, m.RoleDefault, false, func() {
					clip.Copy(linkVal)
					p.app.Notify("success", cmp.Or(flow.ProviderName, "Sign-In"), "Copied sign-in URL.")
				})),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key("signin-link"))
			urlBtnReserve := m.StringWidth("Copy URL") + 4 + L.GapInline
			extraLinesFull += max(1, len(m.WrapText(urlLine, max(16, textWFull-urlBtnReserve), m.WrapChar)))
			extraLinesScroll += max(1, len(m.WrapText(urlLine, max(16, textWScroll-urlBtnReserve), m.WrapChar)))
		}
		if flow.DoneMsg != "" {
			infoNodes = append(infoNodes, m.Text(flow.DoneMsg, m.NewStyle().FGColor(th.Success).Bold().WrapMode(m.WrapWord)).Key("signin-done"))
			estTexts = append(estTexts, flow.DoneMsg)
		}
		if flow.ErrorMsg != "" {
			infoNodes = append(infoNodes, m.Text(flow.ErrorMsg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("signin-err"))
			estTexts = append(estTexts, flow.ErrorMsg)
			for i, adv := range flow.Advice {
				line := "· " + adv
				infoNodes = append(infoNodes, m.Text(line, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key(fmt.Sprintf("adv-%d", i)))
				estTexts = append(estTexts, line)
			}
		}

		promptKeyEnvs := flow.KeyEnvs

		isEnvVarPrompt := curPrompt != nil && curPrompt.Kind != "paste" && curPrompt.Kind != "file" && !curPrompt.File && !curPrompt.Secret && isEnvVarPromptText(curPrompt.Text)
		allowEmptyPrompt := false
		emptyUsesSkip := false
		if curPrompt != nil {
			lowPrompt := strings.ToLower(curPrompt.Text)
			hasDefaultCue := strings.Contains(lowPrompt, "default") ||
				strings.Contains(lowPrompt, "leave empty") ||
				strings.Contains(lowPrompt, "leave blank")
			hasOptionalCue := strings.Contains(lowPrompt, "optional")
			allowEmptyPrompt = strings.Contains(lowPrompt, "leave empty") ||
				strings.Contains(lowPrompt, "leave blank") ||
				hasOptionalCue ||
				(isEnvVarPrompt && len(promptKeyEnvs) > 0)
			emptyUsesSkip = hasOptionalCue && !hasDefaultCue
		}

		var submitPrompt func(string, bool)
		var promptNode m.Node
		canEnterManually := false
		promptH := 0
		promptHScroll := 0
		if curPrompt != nil {
			pr := curPrompt
			canEnterManually = pr.Kind == "file"
			submitPrompt = func(val string, allowEmpty bool) {
				if !allowEmpty && strings.TrimSpace(val) == "" {
					return
				}
				if !pr.Secret {
					val = strings.TrimSpace(val)
				}
				curSeq := flowSeqRef.Current.Load()
				select {
				case pr.ReplyCh <- signInReply{Value: val}:
					updateFlowFor(curSeq, func(f *signInFlowState) {
						out := f.Prompts[:0]
						for _, existing := range f.Prompts {
							if existing != nil && existing.Seq != pr.Seq {
								out = append(out, existing)
							}
						}
						if len(out) == 0 {
							f.Prompts = nil
						} else {
							f.Prompts = out
						}
						if f.Active && f.DoneMsg == "" && f.ErrorMsg == "" {
							f.Stage = "Completing sign-in…"
						}
					})
				default:
				}
				setFlowInput("")
			}
			var promptLabel m.Node = m.Text(pr.Text, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord))
			if pr.Secret {
				promptLabel = m.HStack(
					m.Text(pr.Text, m.NewStyle().FGColor(th.FG).MinW(0).WrapMode(m.WrapWord)),
					m.Text("(hidden)", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				).Gap(0).Style(m.NewStyle().WPct(100).GapXY(1, 0).WrapItems().Align(m.AlignCenter))
			}
			promptHeader := []m.Node{promptLabel}
			if pr.Refused != "" {
				promptHeader = append(promptHeader, m.Text(pr.Refused, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			}
			promptGap := 1
			promptParts := []m.Node{
				m.VStack(promptHeader...).Gap(0).Style(m.NewStyle().WPct(100)),
			}
			if isEnvVarPrompt && len(promptKeyEnvs) > 0 {
				envChips := make([]m.Node, 0, len(promptKeyEnvs))
				for i, rawKey := range promptKeyEnvs {
					envName := strings.TrimSpace(rawKey)
					if envName == "" {
						continue
					}
					chipLabel := envName
					chipRole := m.RolePrimary
					if checkLocalEnv && os.Getenv(envName) != "" {
						chipLabel = "● " + envName
						chipRole = m.RoleSuccess
					}
					envChips = append(envChips, m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("env") },
						OnBlurCapture:  func(*m.FocusEvent) { clearFlowFocusKind("env") },
					}, uiBtn(
						fmt.Sprintf("signin-env-pick-%d", i),
						chipLabel,
						m.ButtonFlat,
						chipRole,
						false,
						func() { submitPrompt(envName, false) },
					)))
				}
				if len(envChips) > 0 {
					promptParts = append(promptParts, wrapActionRow(L, envChips...))
				}
			}
			inputNode := m.Box(m.Props{
				Key:            fmt.Sprintf("signin-prompt-%s-%d", pr.Kind, pr.Seq),
				Style:          m.NewStyle().WPct(100),
				OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("") },
			}, m.Input(m.InputProps{
				ID:          "signin-prompt-input",
				Value:       &flowInput,
				Password:    pr.Secret,
				Placeholder: promptPlaceholder(pr, promptKeyEnvs),
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange:    setFlowInput,
				OnSubmit:    func(val string) { submitPrompt(val, allowEmptyPrompt) },
				Style:       formInputStyle(th).WPct(100),
			}))
			promptParts = append(promptParts, inputNode)
			promptNode = m.VStack(promptParts...).Gap(promptGap).Style(m.NewStyle().WPct(100))

			calcPromptH := func(w int) int {
				promptText := pr.Text
				if pr.Secret {
					promptText += " (hidden)"
				}
				h := max(1, estimateWrappedLines(w, promptText))
				if pr.Refused != "" {
					h += estimateWrappedLines(w, pr.Refused)
				}
				h += 1 + 1 // gap + input
				if isEnvVarPrompt && len(promptKeyEnvs) > 0 {
					chipRows := 0
					lineW := 0
					for _, rawKey := range promptKeyEnvs {
						envName := strings.TrimSpace(rawKey)
						if envName == "" {
							continue
						}
						chipLabel := envName
						if checkLocalEnv && os.Getenv(envName) != "" {
							chipLabel = "● " + envName
						}
						cw := m.StringWidth(chipLabel) + 4
						if chipRows == 0 {
							chipRows = 1
							lineW = cw
						} else if lineW+L.GapInline+cw > w {
							chipRows++
							lineW = cw
						} else {
							lineW += L.GapInline + cw
						}
					}
					if chipRows > 0 {
						h += 1 + chipRows + max(0, chipRows-1)*L.GapWrapY
					}
				}
				return h
			}
			promptH = calcPromptH(textWFull)
			promptHScroll = calcPromptH(textWScroll)
		}

		modalBodyH := modalMaxBodyH(winH, false, true)
		promptReserve := 0
		if promptNode != nil {
			promptReserve = promptH
			if len(infoNodes) > 0 {
				promptReserve++ // plus 1-row body gap between infoNodes and prompt block
			}
		}
		estInfoHFull := 0
		estInfoHScroll := 0
		if len(infoNodes) > 0 {
			estInfoHFull = estimateWrappedLines(textWFull, estTexts...) + extraLinesFull + max(0, len(infoNodes)-1)*L.GapBlock
			estInfoHScroll = estimateWrappedLines(textWScroll, estTexts...) + extraLinesScroll + max(0, len(infoNodes)-1)*L.GapBlock
		}
		wrapSignInScroll := func(key string, scrollH, maxH int, content m.Node) m.Node {
			return m.Box(m.Props{
				Key:   key,
				Style: m.NewStyle().WPct(100),
				OnFocusCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "signin-modal-scroll" {
						setFlowFocusKind("scroll")
					}
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "signin-modal-scroll" {
						clearFlowFocusKind("scroll")
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "signin-modal-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(scrollH).MaxH(maxH),
			}, content))
		}

		var modalChildren []m.Node
		if promptNode != nil && modalBodyH-promptReserve < 3 {
			combinedNodes := make([]m.Node, 0, 2)
			if len(infoNodes) > 0 {
				combinedNodes = append(combinedNodes, m.VStack(infoNodes...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("signin-info"))
			}
			combinedNodes = append(combinedNodes, keyedNode("signin-prompt", promptNode))
			totalHFull := estInfoHFull + promptReserve
			if totalHFull <= modalBodyH {
				modalChildren = append(modalChildren, combinedNodes...)
			} else {
				signInInfoScrolls = true
				totalHScroll := estInfoHScroll + promptHScroll
				if len(infoNodes) > 0 {
					totalHScroll++
				}
				scrollH := max(1, min(modalBodyH, totalHScroll))
				modalChildren = append(modalChildren, wrapSignInScroll(
					"signin-scroll-combined",
					scrollH,
					modalBodyH,
					m.VStack(combinedNodes...).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)),
				))
			}
		} else {
			if len(infoNodes) > 0 {
				scrollCap := max(1, modalBodyH-promptReserve)
				signInInfoScrolls = estInfoHFull > scrollCap
				if !signInInfoScrolls {
					modalChildren = append(modalChildren, m.VStack(infoNodes...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("signin-info"))
				} else {
					scrollH := max(1, min(scrollCap, estInfoHScroll))
					modalChildren = append(modalChildren, wrapSignInScroll(
						"signin-scroll-info",
						scrollH,
						scrollCap,
						m.VStack(infoNodes...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)),
					))
				}
			}
			if promptNode != nil {
				modalChildren = append(modalChildren, keyedNode("signin-prompt", promptNode))
			}
		}

		effFlowFocusKind := flowFocusKind
		if effFlowFocusKind == "scroll" && !signInInfoScrolls {
			effFlowFocusKind = ""
		}

		var footer m.Node
		if flow.DoneMsg != "" || flow.ErrorMsg != "" {
			closeHintBudget := textWFull - L.GapCol - (m.StringWidth("Close") + 4)
			var closeHint string
			switch effFlowFocusKind {
			case "copy":
				closeHint = pickFitHint(closeHintBudget, "⏎ copy · esc close", "⏎ copy · esc", "esc close", "esc", "")
			case "scroll":
				closeHint = pickFitHint(closeHintBudget, "↑↓ scroll · esc close", "↑↓ scroll · esc", "esc close", "esc", "")
			default:
				closeHint = pickFitHint(closeHintBudget, "⏎ close · esc", "esc close", "esc", "")
			}
			footer = modalFooter(L, th, closeHint,
				m.Box(m.Props{
					Key:            "signin-btn-close",
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("") },
				}, uiBtnAutoFocus("signin-modal-close", "Close", m.ButtonSolid, m.RolePrimary, false, func() {
					flowMuRef.Current.Lock()
					flowSeqRef.Current.Add(1)
					flowActivePromptSeqRef.Current.Swap(0)
					cancel := flowCancelRef.Current
					flowCancelRef.Current = nil
					prompts := flowPromptsRef.Current
					flowPromptsRef.Current = nil
					flowMuRef.Current.Unlock()
					if cancel != nil {
						cancel()
					}
					cancelSignInPrompts(prompts)
					setFlow(signInFlowState{})
					setFlowInput("")
				})),
			)
		} else {
			btns := []m.Node{
				m.Box(m.Props{
					Key:            "signin-btn-cancel",
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("cancel") },
					OnBlurCapture:  func(*m.FocusEvent) { clearFlowFocusKind("cancel") },
				}, uiBtn("signin-modal-cancel", "Cancel", m.ButtonText, m.RoleDefault, false, func() {
					cancelSignIn()
					setFlow(signInFlowState{})
					setFlowInput("")
				})),
			}
			btnsW := m.StringWidth("Cancel")
			var footerHint string
			if submitPrompt != nil {
				if canEnterManually {
					btns = append(btns, m.Box(m.Props{
						Key:            "signin-btn-manual",
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("manual") },
						OnBlurCapture:  func(*m.FocusEvent) { clearFlowFocusKind("manual") },
					}, uiBtn("signin-modal-manual", "Enter manually", m.ButtonFlat, m.RoleDefault, false, func() {
						submitPrompt("", true)
					})))
					btnsW += L.GapInline + m.StringWidth("Enter manually") + 4
				}
				hasValue := strings.TrimSpace(flowInput) != ""
				canSubmit := hasValue || allowEmptyPrompt
				submitLabel := "Submit"
				if allowEmptyPrompt && !hasValue {
					if emptyUsesSkip {
						submitLabel = "Skip"
					} else {
						submitLabel = "Use default"
					}
				}
				btnsW += L.GapInline + m.StringWidth(submitLabel) + 4
				availHintW := textWFull - L.GapCol - btnsW
				switch {
				case effFlowFocusKind == "cancel":
					footerHint = pickFitHint(availHintW, "⏎ cancel · esc", "esc cancel", "esc", "")
				case effFlowFocusKind == "env":
					footerHint = pickFitHint(availHintW, "⏎ select · esc cancel", "⏎ select · esc", "esc cancel", "esc", "")
				case effFlowFocusKind == "copy":
					footerHint = pickFitHint(availHintW, "⏎ copy · esc cancel", "⏎ copy · esc", "esc cancel", "esc", "")
				case effFlowFocusKind == "scroll":
					footerHint = pickFitHint(availHintW, "↑↓ scroll · esc cancel", "↑↓ scroll · esc", "esc cancel", "esc", "")
				case effFlowFocusKind == "manual":
					footerHint = pickFitHint(availHintW, "⏎ enter manually · esc cancel", "⏎ manual · esc", "esc cancel", "esc", "")
				case allowEmptyPrompt && !hasValue && emptyUsesSkip:
					footerHint = pickFitHint(availHintW, "⏎ skip · esc cancel", "⏎ skip · esc", "esc cancel", "esc", "")
				case allowEmptyPrompt && !hasValue:
					footerHint = pickFitHint(availHintW, "⏎ use default · esc cancel", "⏎ default · esc", "esc cancel", "esc", "")
				case canSubmit:
					footerHint = pickFitHint(availHintW, "⏎ submit · esc cancel", "⏎ submit · esc", "esc cancel", "esc", "")
				default:
					footerHint = pickFitHint(availHintW, "esc cancel", "esc", "")
				}
				btns = append(btns, m.Box(m.Props{
					Key:            "signin-btn-submit",
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setFlowFocusKind("") },
				}, uiBtn("signin-modal-submit", submitLabel, m.ButtonSolid, m.RolePrimary, !canSubmit, func() {
					if canSubmit {
						submitPrompt(flowInput, allowEmptyPrompt)
					}
				})))
			} else {
				availHintW := textWFull - L.GapCol - btnsW
				switch effFlowFocusKind {
				case "cancel":
					footerHint = pickFitHint(availHintW, "⏎ cancel · esc", "esc cancel", "esc", "")
				case "copy":
					footerHint = pickFitHint(availHintW, "⏎ copy · esc cancel", "⏎ copy · esc", "esc cancel", "esc", "")
				case "scroll":
					footerHint = pickFitHint(availHintW, "↑↓ scroll · esc cancel", "↑↓ scroll · esc", "esc cancel", "esc", "")
				default:
					footerHint = pickFitHint(availHintW, "esc cancel", "esc", "")
				}
			}
			footer = modalFooter(L, th, footerHint, btns...)
		}

		signInModal = keyedNode("prov-signin-modal", uiModal(
			true,
			cmp.Or(flow.Title, "Provider Sign-In"),
			"",
			L.DialogAuthW,
			winW,
			winH,
			footer,
			func() { cancelSignIn(); setFlow(signInFlowState{}); setFlowInput("") },
			modalChildren...,
		))
	}
	m.UseEffect(c, func() m.Cleanup {
		if !signInInfoScrolls && flowFocusKind == "scroll" {
			clearFlowFocusKind("scroll")
		}
		return nil
	}, signInInfoScrolls, flowFocusKind == "scroll")

	// Confirmation modal for destructive Sign out and Remove actions.
	var confirmModal m.Node
	confirmModalScrolls := false
	if confirm != nil {
		ca := confirm
		confirmW, confirmHint := confirmModalMetrics(L, winW, "Cancel", ca.Confirm)
		confirmInnerW := modalInnerW(confirmW, winW)
		modalBodyH := modalMaxBodyH(winH, false, true)
		estH := estimateWrappedLines(confirmInnerW, ca.Message)
		confirmScrolls := estH > modalBodyH
		confirmModalScrolls = confirmScrolls
		confirmBody := m.Text(ca.Message, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
		if confirmScrolls {
			scrollH := max(1, modalBodyH)
			rightPad := 0
			if scrollH >= 2 {
				rightPad = L.ScrollGap
			}
			confirmBody = m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "prov-confirm-scroll" {
						setConfirmScrollFocused(true)
					} else {
						setConfirmScrollFocused(false)
					}
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "prov-confirm-scroll" {
						setConfirmScrollFocused(false)
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "prov-confirm-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(scrollH).MaxH(scrollH).Fixed(),
			}, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, rightPad, 0, 0)}, confirmBody)))
		}
		if confirmScrolls && confirmScrollFocused {
			confirmBtnsW := m.StringWidth("Cancel") + 4 + L.GapInline + m.StringWidth(ca.Confirm) + 4
			confirmHintBudget := confirmInnerW - L.GapCol - confirmBtnsW
			confirmHint = pickFitHint(confirmHintBudget, "↑↓ scroll · esc close", "↑↓ scroll · esc", "esc close", "esc", "")
		}
		confirmModal = keyedNode("prov-confirm-modal", uiModal(
			true,
			ca.Title,
			"",
			confirmW,
			winW,
			winH,
			modalFooter(L, th, confirmHint,
				uiBtnAutoFocus("prov-confirm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirm(nil) }),
				uiBtn("prov-confirm-ok", ca.Confirm, m.ButtonSolid, ca.Role, false, func() {
					setConfirm(nil)
					ca.Run()
				}),
			),
			func() { setConfirm(nil) },
			confirmBody,
		))
	}
	m.UseEffect(c, func() m.Cleanup {
		if !confirmModalScrolls && confirmScrollFocused {
			setConfirmScrollFocused(false)
		}
		return nil
	}, confirmModalScrolls, confirmScrollFocused)

	// Method chooser modal when re-signing in an account with multiple valid methods.
	var pickerModal m.Node
	pickerModalScrolls := false
	if methodPicker != nil {
		mp := methodPicker
		pickerIntro := "Choose how to reconnect this account:"
		pickerInnerW := modalInnerW(L.DialogFormW, winW)
		estH := estimateMethodCardsH(L, pickerInnerW, mp.Methods, false, false)
		introH := estimateWrappedLines(pickerInnerW, pickerIntro)
		modalBodyH := modalMaxBodyH(winH, false, true)
		avail := modalBodyH - introH - 1
		combinedScroll := avail < 4
		combinedGap := 1
		if modalBodyH <= 2 {
			combinedGap = 0
		}
		maxListH := max(1, avail)
		var pickerScrolls bool
		var pickerScrollPad bool
		if combinedScroll {
			combinedEstH := introH + combinedGap + estH
			combinedH := max(1, min(modalBodyH, combinedEstH))
			pickerScrolls = combinedEstH > combinedH
			pickerScrollPad = combinedH >= 2 && combinedEstH > combinedH
		} else {
			listH := max(1, min(maxListH, estH))
			pickerScrolls = estH > listH
			pickerScrollPad = listH >= 2 && estH > listH
		}
		if pickerScrollPad {
			scrollInnerW := max(16, pickerInnerW-(L.ScrollGap+1))
			estH = estimateMethodCardsH(L, scrollInnerW, mp.Methods, false, false)
			if combinedScroll {
				introH = estimateWrappedLines(scrollInnerW, pickerIntro)
			}
		}
		cards := renderMethodCards(mp.ProvName, mp.ProvDisplay, "", mp.AcctName, mp.AcctAuth, "resignin-meth", mp.Methods, false, false, true, func() { setMethodPicker(nil) })
		wrapPickerScroll := func(key string, h, maxH int, focusable bool, content m.Node) m.Node {
			return m.Box(m.Props{
				Key:   key,
				Style: m.NewStyle().WPct(100).Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "prov-picker-scroll" {
						setPickerScrollFocused(true)
					} else {
						setPickerScrollFocused(false)
					}
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "prov-picker-scroll" {
						setPickerScrollFocused(false)
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("prov-picker-scroll", focusable),
				Focusable: focusable,
				Style:     m.NewStyle().WPct(100).H(h).MaxH(maxH).Fixed(),
			}, content))
		}
		var pickerBody []m.Node
		if combinedScroll {
			combinedEstH := introH + combinedGap + estH
			combinedH := max(1, min(modalBodyH, combinedEstH))
			pickerScrolls = combinedEstH > combinedH
			pickerScrollPad = combinedH >= 2 && combinedEstH > combinedH
			rightPad := 0
			if pickerScrollPad {
				rightPad = L.ScrollGap
			}
			scrollBody := m.VStack(
				m.Text(pickerIntro, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				cards,
			).Gap(combinedGap).Style(m.NewStyle().WPct(100).PadTRBL(0, rightPad, 0, 0))
			pickerBody = []m.Node{
				wrapPickerScroll("prov-picker-scroll-combined", combinedH, modalBodyH, pickerScrolls, scrollBody),
			}
		} else {
			listH := max(1, min(maxListH, estH))
			pickerScrolls = estH > listH
			pickerScrollPad = listH >= 2 && estH > listH
			if pickerScrollPad {
				cards = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)}, cards)
			}
			pickerBody = []m.Node{
				m.Text(pickerIntro, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				wrapPickerScroll("prov-picker-scroll-list", listH, maxListH, pickerScrolls, cards),
			}
		}
		pickerModalScrolls = pickerScrolls
		pickerHintBudget := pickerInnerW - L.GapCol - m.StringWidth("Cancel")
		var pickerFooterHint string
		switch {
		case pickerCancelFocused:
			pickerFooterHint = pickFitHint(pickerHintBudget, "⏎ cancel · esc", "esc cancel", "esc", "")
		case pickerScrolls && pickerScrollFocused:
			pickerFooterHint = pickFitHint(
				pickerHintBudget,
				"↑↓ scroll · tab focus · esc cancel",
				"↑↓ scroll · esc cancel",
				"↑↓ scroll · esc",
				"esc cancel",
				"esc",
				"",
			)
		default:
			pickerFooterHint = pickFitHint(
				pickerHintBudget,
				"tab focus · ⏎ select · esc cancel",
				"⏎ select · esc cancel",
				"⏎ select · esc",
				"esc cancel",
				"esc",
				"",
			)
		}
		pickerModal = keyedNode("prov-picker-modal", uiModal(
			true,
			fmt.Sprintf("Re-sign in · %s", mp.ProvDisplay),
			"",
			L.DialogFormW,
			winW,
			winH,
			modalFooter(L, th, pickerFooterHint,
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setPickerCancelFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setPickerCancelFocused(false) },
				}, uiBtn("prov-picker-cancel", "Cancel", m.ButtonText, m.RoleDefault, false, func() { setMethodPicker(nil) })),
			),
			func() { setMethodPicker(nil) },
			pickerBody...,
		))
	}
	m.UseEffect(c, func() m.Cleanup {
		if !pickerModalScrolls && pickerScrollFocused {
			setPickerScrollFocused(false)
		}
		return nil
	}, pickerModalScrolls, pickerScrollFocused)

	// Rename account modal backed by ProviderService.RenameAccount.
	var renameModal m.Node
	renameModalScrolls := false
	if renameAcct != nil {
		ra := renameAcct
		trimmedRename := strings.TrimSpace(renameDraft)
		renameDisabled := trimmedRename == "" || trimmedRename == ra.Current || renameSaving
		submitRename := func(val string) {
			reqProfile := p.profile
			reqSwitchSeq := link.ProfileSwitchSeq
			tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
			if !mountedRef.Current.Load() ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!tokOK || tokSeq != reqSwitchSeq ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				return
			}
			nextName := strings.TrimSpace(val)
			if nextName == "" || nextName == ra.Current || renameSaving {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				updateRenameState(func(prev cloudRenameState) cloudRenameState {
					if !mountedRef.Current.Load() ||
						curProfileRef.Current.Load() != reqProfile ||
						curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
						!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
						p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
						return prev
					}
					prev.err = "Not connected to server."
					return prev
				})
				return
			}
			gen := rpcGenRef.Current.Load()
			seq, ok := renameGateRef.Current.tryStart()
			if !ok {
				return
			}
			renameSameScope := func() bool {
				return mountedRef.Current.Load() &&
					rpcGenRef.Current.Load() == gen &&
					renameGateRef.Current.isCurrent(seq) &&
					curProfileRef.Current.Load() == reqProfile &&
					curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
					p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
			}
			renameStillCurrent := func() bool {
				return renameSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
			}
			renameStable := func() bool {
				return renameSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
			}
			if !renameStable() {
				renameGateRef.Current.finish(seq)
				return
			}
			updateRenameIfCurrent := func(fn func(*cloudRenameState)) {
				if !renameStable() {
					return
				}
				updateRenameState(func(prev cloudRenameState) cloudRenameState {
					if !renameStable() {
						return prev
					}
					next := prev
					fn(&next)
					return next
				})
			}
			finishRenameIfCurrent := func(fn func(*cloudRenameState)) {
				if !renameSameScope() {
					return
				}
				updateRenameState(func(prev cloudRenameState) cloudRenameState {
					if !renameSameScope() {
						return prev
					}
					if !renameStable() {
						prev.saving = false
						return prev
					}
					next := prev
					fn(&next)
					return next
				})
			}
			updateRenameIfCurrent(func(st *cloudRenameState) {
				st.saving = true
				st.err = ""
			})
			go func() {
				committed := false
				defer func() {
					if !committed && renameGateRef.Current.finish(seq) && renameSameScope() {
						updateRenameState(func(prev cloudRenameState) cloudRenameState {
							if !renameSameScope() {
								return prev
							}
							prev.saving = false
							return prev
						})
					}
				}()
				if !renameStable() {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				svc := providerv1connect.NewProviderServiceClient(cli.Conn())
				if !renameStable() {
					return
				}
				res, err := svc.RenameAccount(ctx, &providerv1.RenameAccountRequest{
					Provider: ra.ProvName,
					Account:  ra.AcctName,
					Name:     nextName,
				})
				if err != nil {
					if !renameStable() {
						return
					}
					errMsg := cleanLocalGuidance(state.ErrorMessage(err))
					if !renameStable() || !renameGateRef.Current.finish(seq) {
						return
					}
					committed = true
					finishRenameIfCurrent(func(st *cloudRenameState) {
						st.saving = false
						st.err = errMsg
					})
					return
				}
				nextAcctName := cmp.Or(res.GetAccount().GetName(), ra.AcctName)
				nextFocusID := "acct-rename-" + ra.ProvName + "-" + nextAcctName
				oldFocusID := "acct-rename-" + ra.ProvName + "-" + ra.AcctName
				parkFocusID := "prov-en-" + ra.ProvName
				if !renameSameScope() || !renameGateRef.Current.finish(seq) {
					if !renameStillCurrent() {
						markListResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
				if renameStable() && curKeyRef.Current.Load() == "p:"+ra.ProvName {
					pendingFocusRef.Current.Set(nextFocusID, oldFocusID, parkFocusID)
					if !renameStable() || curKeyRef.Current.Load() != "p:"+ra.ProvName {
						pendingFocusRef.Current.ClearIf(nextFocusID)
					}
				}
				committed = true
				updateRenameState(func(prev cloudRenameState) cloudRenameState {
					if !renameSameScope() {
						return prev
					}
					prev.acct = nil
					prev.saving = false
					prev.err = ""
					return prev
				})
				if !renameStillCurrent() {
					pendingFocusRef.Current.ClearIf(nextFocusID)
					if renameSameScope() {
						markListResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
				reloadIfGen(gen)
				if !renameStable() {
					pendingFocusRef.Current.ClearIf(nextFocusID)
					return
				}
				bumpFocusTick(func(n uint64) uint64 {
					if !renameStable() {
						pendingFocusRef.Current.ClearIf(nextFocusID)
						return n
					}
					return n + 1
				})
				if !renameStable() {
					return
				}
				p.app.Notify("success", ra.ProvDisplay, "Renamed account to "+nextName+".")
			}()
		}
		renamePrompt := "New display name for this account:"
		renameInnerW := modalInnerW(L.DialogFormW, winW)
		modalBodyH := modalMaxBodyH(winH, false, true)
		renameBody := []m.Node{
			m.Text(renamePrompt, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			m.Input(m.InputProps{
				ID:          "prov-acct-rename-input",
				Value:       &renameDraft,
				Placeholder: "Account name…",
				ReadOnly:    renameSaving,
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					setRenameDraft(v)
					if renameErr != "" {
						updateRenameState(func(prev cloudRenameState) cloudRenameState {
							prev.err = ""
							return prev
						})
					}
				},
				OnSubmit: submitRename,
				Style:    formInputStyle(th).WPct(100),
			}),
		}
		estH := estimateWrappedLines(renameInnerW, renamePrompt) + 1
		if renameErr != "" {
			renameBody = append(renameBody, m.Text(renameErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estH += estimateWrappedLines(renameInnerW, renameErr)
		}
		estH += max(0, len(renameBody)-1) * L.GapBlock
		renameScrolls := estH > modalBodyH
		renameModalScrolls = renameScrolls
		var renameBodyNode m.Node
		if renameScrolls {
			scrollH := max(1, modalBodyH)
			rightPad := 0
			if scrollH >= 2 {
				rightPad = L.ScrollGap
			}
			renameBodyNode = m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "prov-rename-scroll" {
						setRenameScrollFocused(true)
					} else {
						setRenameScrollFocused(false)
					}
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "prov-rename-scroll" {
						setRenameScrollFocused(false)
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "prov-rename-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(scrollH).MaxH(scrollH).Fixed(),
			}, m.VStack(renameBody...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, rightPad, 0, 0))))
		} else {
			renameBodyNode = m.VStack(renameBody...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		}
		renameBtnsW := m.StringWidth("Cancel") + L.GapInline + m.StringWidth("Rename") + 4
		if renameSaving {
			renameBtnsW += 2
		}
		renameHintBudget := renameInnerW - L.GapCol - renameBtnsW
		var renameFooterHint string
		switch {
		case renameSaving:
			renameFooterHint = pickFitHint(renameHintBudget, "saving…", "")
		case renameCancelFocused:
			renameFooterHint = pickFitHint(renameHintBudget, "⏎ cancel · esc", "esc cancel", "esc", "")
		case renameScrolls && renameScrollFocused:
			renameFooterHint = pickFitHint(renameHintBudget, "↑↓ scroll · esc cancel", "↑↓ scroll · esc", "esc cancel", "esc", "")
		case !renameDisabled:
			renameFooterHint = pickFitHint(renameHintBudget, "⏎ rename · esc cancel", "⏎ rename · esc", "esc cancel", "esc", "")
		default:
			renameFooterHint = pickFitHint(renameHintBudget, "esc cancel", "esc", "")
		}
		closeRenameModal := func() {
			if renameSaving || renameGateRef.Current.isActive() {
				return
			}
			renameGateRef.Current.invalidate()
			setRenameAcct(nil)
		}
		renameModal = keyedNode("prov-rename-modal", uiModal(
			true,
			fmt.Sprintf("Rename account · %s", ra.ProvDisplay),
			"",
			L.DialogFormW,
			winW,
			winH,
			modalFooter(L, th, renameFooterHint,
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { setRenameCancelFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setRenameCancelFocused(false) },
				}, uiBtn("prov-rename-cancel", "Cancel", m.ButtonText, m.RoleDefault, renameSaving, closeRenameModal)),
				uiBtnLoading("prov-rename-save", "Rename", m.ButtonSolid, m.RolePrimary, renameDisabled, renameSaving, func() {
					submitRename(renameDraft)
				}),
			),
			closeRenameModal,
			renameBodyNode,
		))
	}
	m.UseEffect(c, func() m.Cleanup {
		if !renameModalScrolls && renameScrollFocused {
			setRenameScrollFocused(false)
		}
		return nil
	}, renameModalScrolls, renameScrollFocused)

	estDetailH += max(0, len(detailNodes)-1) * L.GapBlock
	detailScrolls = estDetailH > availDetailH
	// Hand off focus before focus repair if detail inputs/controls/models unmount or prov-set-primary-* becomes hard-disabled/unmounts while focused.
	curProvName := ""
	if cur != nil && cur.Prov != nil {
		curProvName = cur.Prov.GetName()
	}
	setPrimaryHardDisabled := len(models) == 0 || ((selModelID == "" || selIsPrimary) && !primarySaving)
	isDetailCtrlPresent := func(id string) bool {
		return detailVisible && id != "" && detailCtrlPresent[id]
	}
	focusedDetailCtrlID := focusedDetailCtrlRef.Current.Load()
	focusedDetailCtrlPresent := isDetailCtrlPresent(focusedDetailCtrlID)
	focusedDetailCtrlHandoff := detailVisible && focusedDetailCtrlID != "" && !focusedDetailCtrlPresent
	focusedBaseURLHandoff := detailVisible && focusedBaseURLID != "" && !focusedBaseURLPresent
	resolveDetailRescueTarget := func() string {
		target := detailEntryFocusID(cur)
		if target == "signin-meth-0" && (methodsLoading || methodsErr != "" || len(methods) == 0 || prevDetailKeyRef.Current != curKey) {
			if cur != nil && cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()) {
				return "spec-baseurl"
			}
			return "prov-refresh"
		}
		return target
	}
	prevModelsModalOpenRef := m.UseRef(c, anyModalOpen)
	prevModelsProvRef := m.UseRef(c, "")
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevModelsModalOpenRef.Current
		prevModelsModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		prevProv := prevModelsProvRef.Current
		if detailVisible {
			prevModelsProvRef.Current = curProvName
		} else {
			prevModelsProvRef.Current = ""
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !detailVisible {
			wasAcct := acctLabelFocusedRef.Current.Swap(false)
			wasBase := focusedBaseURLIDRef.Current.Swap("") != ""
			wasMod := modelsFocusedRef.Current.Swap(false)
			if wasMod {
				setModelsFilterEditing(false)
			}
			if wasAcct || wasBase || wasMod {
				syncDetailInputFocused()
			}
			setPrimaryFocusedRef.Current.Store(false)
			focusedDetailCtrlRef.Current.Store("")
			return nil
		}
		curBaseURLID := focusedBaseURLIDRef.Current.Load()
		wasUnmountedAcctLabel := acctLabelFocusedRef.Current.Load() && !acctLabelVisible
		wasUnmountedBaseURL := curBaseURLID != "" && !isBaseURLIDPresent(curBaseURLID)
		if wasUnmountedAcctLabel || wasUnmountedBaseURL {
			if wasUnmountedAcctLabel {
				acctLabelFocusedRef.Current.Store(false)
			}
			if wasUnmountedBaseURL {
				focusedBaseURLIDRef.Current.Store("")
			}
			syncDetailInputFocused()
			if !layoutFocusClaimed && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					layoutFocusClaimed = true
					appHandle.SetFocus(resolveDetailRescueTarget())
				}
				return nil
			}
		}
		if curDetailCtrl := focusedDetailCtrlRef.Current.Load(); curDetailCtrl != "" && !isDetailCtrlPresent(curDetailCtrl) {
			focusedDetailCtrlRef.Current.Store("")
			if !layoutFocusClaimed && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					layoutFocusClaimed = true
					appHandle.SetFocus(resolveDetailRescueTarget())
				}
				return nil
			}
		}
		wasModels := modelsFocusedRef.Current.Load()
		wasPrimary := setPrimaryFocusedRef.Current.Load()
		if (wasModels || wasPrimary) && (curProvName == "" || (prevProv != "" && curProvName != prevProv)) {
			modelsFocusedRef.Current.Store(false)
			setPrimaryFocusedRef.Current.Store(false)
			setModelsFilterEditing(false)
			syncDetailInputFocused()
			if !layoutFocusClaimed && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					layoutFocusClaimed = true
					appHandle.SetFocus(resolveDetailRescueTarget())
				}
			}
			return nil
		}
		if curProvName == "" {
			if modelsFocusedRef.Current.Swap(false) {
				setModelsFilterEditing(false)
				syncDetailInputFocused()
			}
			setPrimaryFocusedRef.Current.Store(false)
			return nil
		}
		if modelsFocusedRef.Current.Load() && len(models) == 0 {
			modelsFocusedRef.Current.Store(false)
			setModelsFilterEditing(false)
			syncDetailInputFocused()
			if !layoutFocusClaimed && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					layoutFocusClaimed = true
					appHandle.SetFocus("prov-en-" + curProvName)
				}
			}
			return nil
		}
		if wasModalOpen && modelsFocusedRef.Current.Load() && modelsFilterEditing && len(models) > 0 {
			setModelsFilterEditing(false)
			if !layoutFocusClaimed && pendingFocusRef.Current.Target() == "" {
				markPaneFocus()
				if appHandle.SetFocus != nil {
					layoutFocusClaimed = true
					appHandle.SetFocus("prov-models-" + curProvName)
				}
			}
			return nil
		}
		if setPrimaryFocusedRef.Current.Load() && setPrimaryHardDisabled {
			setPrimaryFocusedRef.Current.Store(false)
			if !layoutFocusClaimed && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					layoutFocusClaimed = true
					if len(models) > 0 {
						appHandle.SetFocus("prov-models-" + curProvName)
					} else {
						appHandle.SetFocus("prov-en-" + curProvName)
					}
				}
			}
			return nil
		}
		if setPrimaryHardDisabled {
			setPrimaryFocusedRef.Current.Store(false)
		}
		return nil
	}, detailVisible, acctLabelVisible, focusedBaseURLID, focusedBaseURLPresent, focusedBaseURLHandoff, addrEditorVisible, focusedDetailCtrlID, focusedDetailCtrlPresent, focusedDetailCtrlHandoff, anyModalOpen, curKey, curProvName, addrEditProv, addrNeedsKey, methodsLoading, methodsErr != "", len(methods), len(models) == 0, modelsFilterEditing, setPrimaryHardDisabled, p.focusSeq)
	// Hand off focus before focus repair if providers-detail-scroll stops being focusable while focused.
	prevDetailScrollModalOpenRef := m.UseRef(c, anyModalOpen)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevDetailScrollModalOpenRef.Current
		prevDetailScrollModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		wasScrolls := prevDetailScrollsRef.Current
		prevDetailScrollsRef.Current = detailScrolls && detailVisible
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !detailVisible {
			detailScrollFocusedRef.Current.Store(false)
			return nil
		}
		if wasScrolls && !detailScrolls && detailScrollFocusedRef.Current.Load() {
			detailScrollFocusedRef.Current.Store(false)
			if !layoutFocusClaimed && pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					layoutFocusClaimed = true
					appHandle.SetFocus(resolveDetailRescueTarget())
				}
			}
			return nil
		}
		if !detailScrolls {
			detailScrollFocusedRef.Current.Store(false)
		}
		return nil
	}, detailScrolls, detailVisible, anyModalOpen, curKey, addrEditProv, addrNeedsKey, methodsLoading, methodsErr != "", len(methods) > 0, p.focusSeq)
	explicitRefresh := func() {
		if p.app.Client() == nil {
			p.app.Notify("error", "Providers", "Not connected to server.")
			return
		}
		forceModelsRefreshKeyRef.Current.Store(curKey)
		reload()
	}
	detailHeader := paneHeader(L, th, detailHdrLeft, refreshBtn("prov-refresh", "Refresh", explicitRefresh))

	var detailContent m.Node
	if compactMethods {
		padR := L.PaneX
		if detailScrolls {
			padR = L.ScrollGap
		}
		detailContent = m.VStack(detailNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).PadTRBL(detailTopPad, padR, detailBotPad, L.PaneX),
		)
	} else {
		detailContent = provDetailWrap(L, detailScrolls, fullWidthDetail, detailNodes...)
	}
	detailScrollStyle := m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0))
	if !narrowSingle && !compactMethods {
		detailScrollMaxW := L.MaxFormW
		if fullWidthDetail {
			detailScrollMaxW = provTwoColMaxW
		}
		detailScrollStyle = detailScrollStyle.MaxW(detailScrollMaxW)
	}
	detailScroll := m.Box(m.Props{
		Style: detailScrollStyle.Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			detailScrollFocusedRef.Current.Store(ev != nil && ev.Target != nil && ev.Target.ID() == "providers-detail-scroll")
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if anyUIModalOpen() {
				return
			}
			if ev != nil && ev.Target != nil && ev.Target.ID() == "providers-detail-scroll" {
				detailScrollFocusedRef.Current.Store(false)
			}
		},
	}, m.ScrollView(m.ScrollViewProps{
		ID:        focusableID("providers-detail-scroll", detailScrolls),
		Focusable: detailScrolls,
		HandleRef: detailScrollRef,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, detailContent))

	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("prov-pane-list", "Providers", m.Color{}, narrowPane != "detail", func() {
				openNarrowList("prov-pane-list")
			}),
			segmentedChip("prov-pane-detail", "Details", m.Color{}, narrowPane == "detail", func() {
				openNarrowDetail(cur, "prov-pane-detail")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

		if narrowPane == "detail" {
			detailPaneChildren := make([]m.Node, 0, 2)
			if cur != nil {
				detailPaneChildren = append(detailPaneChildren, m.VStack(
					m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed().PadXY(L.PaneX, 0).Clip()}, detailHdrLeft),
					m.Divider(),
				).Gap(0).Style(m.NewStyle().WPct(100).Fixed()).Key("prov-narrow-hdr"))
			}
			detailPaneChildren = append(detailPaneChildren, keyedNode("prov-narrow-scroll", detailScroll))
			return m.Box(m.Props{
				Style: m.NewStyle().WPct(100).HPct(100).Col(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					markPaneFocus()
					clearUnrelatedPendingFocus(ev)
					userFocusMovedRef.Current.Store(true)
					if provListAutoFocus {
						setProvListAutoFocus(false)
					}
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
						paneFocusedRef.Current.Store(false)
						if ev != nil && ev.RelatedTarget != nil {
							pendingFocusRef.Current.Clear()
						}
					}
				},
			},
				paneHeader(L, th, switcher, refreshBtn("prov-refresh", "Refresh", explicitRefresh)),
				m.Box(m.Props{Key: "prov-narrow-detail", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()}, detailPaneChildren...),
				signInModal,
				confirmModal,
				pickerModal,
				renameModal,
			)
		}
		narrowModeStrip := m.VStack(
			m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed().PadXY(L.PaneX, 0).Clip()}, modeTabs),
			m.Divider(),
		).Gap(0).Style(m.NewStyle().WPct(100).Fixed())
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				markPaneFocus()
				clearUnrelatedPendingFocus(ev)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil {
						pendingFocusRef.Current.Clear()
					}
				}
			},
		},
			paneHeader(L, th, switcher, refreshBtn("prov-refresh", "Refresh", explicitRefresh)),
			m.Box(m.Props{Key: "prov-narrow-list", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()}, narrowModeStrip, provFilterRow, leftBody),
			signInModal,
			confirmModal,
			pickerModal,
			renameModal,
		)
	}

	rightCol := m.Box(m.Props{
		Style: m.NewStyle().Grow(1).MinW(0).HPct(100).Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			clearUnrelatedPendingFocus(ev)
			userFocusMovedRef.Current.Store(true)
			if provListAutoFocus {
				setProvListAutoFocus(false)
			}
			if provFilterFocusedRef.Current.Swap(false) || provFilterFocused {
				setProvFilterFocused(false)
			}
			if provListFocusedRef.Current.Swap(false) || provListFocused {
				setProvListFocused(false)
			}
			provModeCfgFocusedRef.Current.Store(false)
			provFilterClearFocusedRef.Current.Store(false)
		},
	},
		detailHeader,
		detailScroll,
	)

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Row(),
		OnFocusCapture: func(*m.FocusEvent) {
			markPaneFocus()
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil {
					pendingFocusRef.Current.Clear()
				}
			}
		},
	},
		leftCol,
		rightCol,
		signInModal,
		confirmModal,
		pickerModal,
		renameModal,
	)
})

// localFormatBytes formats a byte count into a compact human-readable size string.
func localFormatBytes(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const (
		kib = 1024
		mib = kib * 1024
		gib = mib * 1024
		tib = gib * 1024
	)
	switch {
	case b >= tib:
		return fmt.Sprintf("%.1f TiB", float64(b)/float64(tib))
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.0f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.0f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// localFormatCount formats a download or like count concisely (e.g. 12.4k, 1.2M).
func localFormatCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return strconv.FormatInt(n, 10)
	}
}

// localFormatContext formats a context window token count without rounding small values to 0k.
func localFormatContext(tokens int32) string {
	if tokens < 1024 {
		return fmt.Sprintf("%d ctx", tokens)
	}
	return fmt.Sprintf("%dk ctx", tokens/1024)
}

// localFormatDurationLeft formats remaining seconds concisely as Xs or Xm Ys left.
func localFormatDurationLeft(secs int64) string {
	if secs >= 60 {
		return fmt.Sprintf("%dm %ds left", secs/60, secs%60)
	}
	return fmt.Sprintf("%ds left", secs)
}

// localJobStateLabel and localJobStateColor map raw job states to readable labels and colors.
func localJobStateLabel(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "running":
		return "Running"
	case "paused":
		return "Paused"
	case "done":
		return "Done"
	case "failed":
		return "Failed"
	default:
		return cmp.Or(state.CleanText(st), "Active")
	}
}

func localJobStateColor(th m.Theme, st string) m.Color {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "running":
		return th.Primary
	case "done":
		return th.Success
	case "paused":
		return th.Warning
	case "failed":
		return th.Error
	default:
		return th.FGSecondary
	}
}

// localHardwareLine produces a concise 1-line hardware summary from OverviewResponse.
func localHardwareLine(ov *llamacppv1.OverviewResponse) string {
	if ov == nil {
		return ""
	}
	var parts []string
	if gpus := ov.GetGpus(); len(gpus) > 0 {
		g := gpus[0]
		gName := cmp.Or(state.CleanText(g.GetName()), state.CleanText(g.GetVendor()), "GPU")
		gpuText := gName
		if g.GetShared() || ov.GetUnified() {
			if ov.GetBudgetGpu() > 0 {
				gpuText = fmt.Sprintf("%s · %s unified", gName, localFormatBytes(ov.GetBudgetGpu()))
			} else {
				gpuText = gName + " · unified"
			}
		} else if g.GetMemory() > 0 {
			gpuText = fmt.Sprintf("%s · %s", gName, localFormatBytes(g.GetMemory()))
		}
		if len(gpus) > 1 {
			extra := len(gpus) - 1
			if extra == 1 {
				gpuText += " (+1 GPU)"
			} else {
				gpuText += fmt.Sprintf(" (+%d GPUs)", extra)
			}
		}
		parts = append(parts, gpuText)
	} else if ov.GetMemoryTotal() > 0 {
		parts = append(parts, fmt.Sprintf("CPU · %s RAM", localFormatBytes(ov.GetMemoryTotal())))
	}
	if ov.GetFree() > 0 {
		parts = append(parts, fmt.Sprintf("%s free", localFormatBytes(ov.GetFree())))
	}
	if ov.GetFolderSize() > 0 {
		parts = append(parts, fmt.Sprintf("%s stored", localFormatBytes(ov.GetFolderSize())))
	}
	return strings.Join(parts, " · ")
}

// parseLocalServerPort extracts a valid TCP port from a bare port (8080, :8080)
// or a plain HTTP loopback URL (localhost:8080, 127.0.0.1:8080, [::1]:8080, http://localhost:8080).
func parseLocalServerPort(raw string) (int32, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if port, err := strconv.Atoi(strings.TrimPrefix(s, ":")); err == nil && port >= 1 && port <= 65535 {
		return int32(port), true
	}
	cand := s
	if !strings.Contains(cand, "://") {
		cand = "http://" + cand
	}
	u, err := url.Parse(cand)
	if err != nil {
		return 0, false
	}
	if u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return 0, false
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return 0, false
	}
	portStr := u.Port()
	if portStr == "" {
		return 0, false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	return int32(port), true
}

// isPermanentLocalOverviewError reports whether a Connect error from WatchOverview is permanent
// and should stop reconnecting rather than retrying with backoff.
func isPermanentLocalOverviewError(err error) bool {
	if err == nil {
		return false
	}
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied,
		connect.CodeUnauthenticated,
		connect.CodeFailedPrecondition,
		connect.CodeInvalidArgument,
		connect.CodeNotFound:
		return true
	default:
		return false
	}
}

type localOverviewState struct {
	resp    *llamacppv1.OverviewResponse
	loading bool
	err     string
	resync  bool
}

type localServersState struct {
	servers []*llamacppv1.Other
	custom  []*providerv1.Provider
	loaded  bool
	loading bool
	err     string
	resync  bool
}

type localHFState struct {
	searchedQuery string
	repos         []*llamacppv1.Repo
	searching     bool
	err           string
}

type localAddServerState struct {
	input  string
	adding bool
}

type lmPendingCatalogRefresh struct {
	seq       uint64
	gen       uint64
	profile   string
	switchSeq uint64
}

type localActionOpts struct {
	resyncServers bool
	resyncCatalog bool
	onSuccess     func(uint64)
}

// localModelsComp renders the Local Models (llama.cpp) view backed by LocalModelsService.
var localModelsComp = m.Component(func(c *m.Ctx, p provSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	link := m.UseStore(c, p.app.Link)
	catState := m.UseStore(c, p.app.LocalCatalog)
	globalModalOpen := useAnyUIModalOpen(c)
	connecting := link.Phase == state.PhaseConnecting && p.app.Client() == nil
	offline := p.app.Client() == nil && link.Phase != state.PhaseConnecting
	L := p.layout
	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	effW := p.paneW
	if effW <= 0 {
		effW = winW
	}
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	sideBySide := effW >= provSplitBreakpoint

	overviewState, updateOverviewState := m.UseUpdater(c, localOverviewState{
		loading: !offline,
	})
	overview := overviewState.resp
	overviewLoading := overviewState.loading
	overviewErr := overviewState.err

	serversState, updateServersState := m.UseUpdater(c, localServersState{})
	servers := serversState.servers
	customServers := serversState.custom
	serversLoading := serversState.loading
	serversErr := serversState.err
	catalogResync, updateCatalogResync := m.UseUpdater(c, false)

	var catalog []*llamacppv1.Fit
	var catalogLoading bool
	var catalogErr string
	if !offline && link.Revision > 0 && catState.Profile == p.profile && catState.LinkRev == link.Revision {
		catalog = catState.Resp.GetFits()
		catalogLoading = catState.Loading
		catalogErr = cleanLocalGuidance(catState.Error)
		if !catState.Loaded && !catState.Loading && catState.Error == "" && p.app.Client() != nil {
			catalogLoading = true
		}
	} else if p.app.Client() != nil {
		catalogLoading = true
	}

	rightTab, setRightTab := m.UseState(c, "")           // "", "downloaded", "catalog", "search"
	narrowPane, setNarrowPane := m.UseState(c, "models") // "server" or "models"
	dlFilter, setDlFilter := m.UseState(c, "")
	catFilter, setCatFilter := m.UseState(c, "")
	addSrvState, updateAddSrvState := m.UseUpdater(c, localAddServerState{})
	addServerInput := addSrvState.input
	addingServer := addSrvState.adding
	setAddServerInput := func(v string) {
		updateAddSrvState(func(prev localAddServerState) localAddServerState {
			prev.input = v
			return prev
		})
	}
	setAddingServer := func(v bool) {
		updateAddSrvState(func(prev localAddServerState) localAddServerState {
			prev.adding = v
			return prev
		})
	}

	hfQuery, setHfQuery := m.UseState(c, "")
	hfState, updateHFState := m.UseUpdater(c, localHFState{})
	hfSearchedQuery := hfState.searchedQuery
	hfRepos := hfState.repos
	hfSearching := hfState.searching
	hfErr := hfState.err

	busyActions, updateBusyActions := m.UseUpdater(c, map[string]bool{})
	busyMuRef := m.UseRef(c, &sync.Mutex{})
	busyRef := m.UseRef(c, map[string]bool{})
	busyKeySeqRef := m.UseRef(c, map[string]*atomic.Uint64{})
	localGenRef := m.UseRef(c, &atomic.Uint64{})
	mountedRef := m.UseRef(c, &atomic.Bool{})
	setActionBusy := func(key string, tok busyToken) {
		if !mountedRef.Current.Load() {
			return
		}
		updateBusyActions(func(prev map[string]bool) map[string]bool {
			if !mountedRef.Current.Load() || localGenRef.Current.Load() != tok.gen || !tok.keyCurrent() {
				return prev
			}
			if prev[key] {
				return prev
			}
			next := make(map[string]bool, len(prev)+1)
			for k, v := range prev {
				if v {
					next[k] = true
				}
			}
			next[key] = true
			return next
		})
	}
	tryAcquireBusy := func(key string) (busyToken, bool) {
		busyMuRef.Current.Lock()
		defer busyMuRef.Current.Unlock()
		if busyRef.Current[key] {
			return busyToken{}, false
		}
		busyRef.Current[key] = true
		keyAtom := busyKeySeqRef.Current[key]
		if keyAtom == nil {
			keyAtom = &atomic.Uint64{}
			busyKeySeqRef.Current[key] = keyAtom
		}
		return busyToken{
			gen:     localGenRef.Current.Load(),
			keySeq:  keyAtom.Add(1),
			keyAtom: keyAtom,
		}, true
	}
	releaseActionBusy := func(key string, tok busyToken) {
		busyMuRef.Current.Lock()
		stillCurrent := localGenRef.Current.Load() == tok.gen && tok.keyCurrent()
		if stillCurrent {
			delete(busyRef.Current, key)
		}
		busyMuRef.Current.Unlock()
		if stillCurrent && mountedRef.Current.Load() {
			updateBusyActions(func(prev map[string]bool) map[string]bool {
				if !mountedRef.Current.Load() || localGenRef.Current.Load() != tok.gen || !tok.keyCurrent() {
					return prev
				}
				if !prev[key] {
					return prev
				}
				next := make(map[string]bool, len(prev))
				for k, v := range prev {
					if v && k != key {
						next[k] = true
					}
				}
				return next
			})
		}
	}
	isBusy := func(key string) bool { return busyActions[key] }
	engineBusy := isBusy("install") || isBusy("start") || isBusy("stop")
	confirmDel, setConfirmDel := m.UseState(c, (*confirmAction)(nil))
	confirmDelScrollFocused, setConfirmDelScrollFocused := m.UseState(c, false)
	localModalCount := int32(0)
	if confirmDel != nil {
		localModalCount++
	}
	anyModalOpen := confirmDel != nil || globalModalOpen || anyUIModalOpen()

	ovSeqRef := m.UseRef(c, &atomic.Uint64{})
	watchSeqRef := m.UseRef(c, &atomic.Uint64{})
	overviewWatchStoppedRef := m.UseRef(c, &atomic.Bool{})
	srvSeqRef := m.UseRef(c, &atomic.Uint64{})
	addSrvGateRef := m.UseRef(c, &seqBusyGate{})
	hfSeqRef := m.UseRef(c, &atomic.Uint64{})
	hfCancelRef := m.UseRef(c, &atomic.Pointer[context.CancelFunc]{})
	cancelHFSearch := func() {
		if prev := hfCancelRef.Current.Swap(nil); prev != nil && *prev != nil {
			(*prev)()
		}
	}
	watchRetryTick, bumpWatchRetryTick := m.UseUpdater(c, uint64(0))
	focusTick, bumpFocusTick := m.UseUpdater(c, uint64(0))
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	curProfileRef := m.UseRef(c, &uiAtomicString{})
	curProfileRef.Current.Store(p.profile)
	curProfileSwitchSeqRef := m.UseRef(c, &atomic.Uint64{})
	curProfileSwitchSeqRef.Current.Store(link.ProfileSwitchSeq)
	pendingCatalogRefreshSeqRef := m.UseRef(c, &atomic.Uint64{})
	pendingCatalogRefresh, updatePendingCatalogRefresh := m.UseUpdater(c, lmPendingCatalogRefresh{})
	lastHandledCatalogRefreshSeqRef := m.UseRef(c, uint64(0))
	addSrvFocusedRef := m.UseRef(c, false)
	addSrvFocused, setAddSrvFocused := m.UseState(c, false)
	addSrvBtnFocusedRef := m.UseRef(c, &atomic.Bool{})
	addDiscoveredSrvFocusedRef := m.UseRef(c, &atomic.Int32{})
	dlFilterFocusedRef := m.UseRef(c, false)
	dlFilterFocused, setDlFilterFocused := m.UseState(c, false)
	catFilterFocusedRef := m.UseRef(c, false)
	catFilterFocused, setCatFilterFocused := m.UseState(c, false)
	hfQueryFocusedRef := m.UseRef(c, false)
	hfQueryFocused, setHfQueryFocused := m.UseState(c, false)
	hfSearchBtnFocusedRef := m.UseRef(c, &atomic.Bool{})
	hfClearFocusedRef := m.UseRef(c, &atomic.Bool{})
	focusedHFBtnRef := m.UseRef(c, &uiAtomicString{})
	catLoadingSearchFocusedRef := m.UseRef(c, false)
	engineActionFocusedRef := m.UseRef(c, false)
	retryOvFocusedRef := m.UseRef(c, false)
	catRetryFocusedRef := m.UseRef(c, false)
	catSyncEmptyFocusedRef := m.UseRef(c, false)
	syncCatFocusedRef := m.UseRef(c, false)
	narrowModelsRefreshFocusedRef := m.UseRef(c, false)
	leftScrollFocusedRef := m.UseRef(c, false)
	prevLeftScrollsRef := m.UseRef(c, false)
	rightScrollFocusedRef := m.UseRef(c, false)
	prevRightScrollsRef := m.UseRef(c, false)
	narrowServerScrollFocusedRef := m.UseRef(c, false)
	prevNarrowServerScrollsRef := m.UseRef(c, false)
	narrowModelsScrollFocusedRef := m.UseRef(c, false)
	prevNarrowModelsScrollsRef := m.UseRef(c, false)
	leftScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	rightScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	narrowServerScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	narrowModelsScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	focusedRetryBackendRef := m.UseRef(c, "")
	focusedJobToggleRef := m.UseRef(c, "")
	focusedDlUseRef := m.UseRef(c, "")
	focusedDlChooseRef := m.UseRef(c, "")
	focusedDlLoadRef := m.UseRef(c, "")
	focusedDlCheckRef := m.UseRef(c, "")
	focusedDlClearRef := m.UseRef(c, "")
	focusedDlDelRef := m.UseRef(c, &uiAtomicString{})
	focusedCatUseRef := m.UseRef(c, "")
	focusedCatActRef := m.UseRef(c, "")
	focusedCatClearRef := m.UseRef(c, "")
	emptyDlActionFocusedRef := m.UseRef(c, false)
	emptyInstallFocusedRef := m.UseRef(c, false)
	prevCatalogSyncingRef := m.UseRef(c, false)
	pendingSearchFocusRef := m.UseRef(c, false)
	pendingFocusRef := m.UseRef(c, &uiPendingFocus{})
	postModalPendingRef := m.UseRef(c, false)
	deletingMidRef := m.UseRef(c, &uiAtomicString{})
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	modelsPaneFocusedRef := m.UseRef(c, &atomic.Bool{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	lastTopBarSeqRef := m.UseRef(c, &atomic.Uint64{})
	m.UseLayoutEffect(c, func() m.Cleanup {
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		return nil
	}, m.OnMount)
	initFocusStage := 0
	if p.embedded || topBarFocused.Load() || isNavRailFocused() {
		initFocusStage = 2
	}
	initFocusStageRef := m.UseRef(c, initFocusStage) // 0=unfocused, 1=fallback focused, 2=settled or user interacted
	lastFallbackFocusRef := m.UseRef(c, "")
	openNarrowModelsRef := m.UseRef(c, (func())(nil))
	markPaneFocus := func() {
		topBarFocused.Store(false)
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		paneFocusedRef.Current.Store(true)
	}
	clearModalPreservedFocusRefs := func() {
		if addSrvFocusedRef.Current || addSrvFocused {
			addSrvFocusedRef.Current = false
			setAddSrvFocused(false)
		}
		if dlFilterFocusedRef.Current || dlFilterFocused {
			dlFilterFocusedRef.Current = false
			setDlFilterFocused(false)
		}
		if catFilterFocusedRef.Current || catFilterFocused {
			catFilterFocusedRef.Current = false
			setCatFilterFocused(false)
		}
		if hfQueryFocusedRef.Current || hfQueryFocused {
			hfQueryFocusedRef.Current = false
			setHfQueryFocused(false)
		}
		hfSearchBtnFocusedRef.Current.Store(false)
		hfClearFocusedRef.Current.Store(false)
		focusedHFBtnRef.Current.Store("")
		engineActionFocusedRef.Current = false
		retryOvFocusedRef.Current = false
		focusedRetryBackendRef.Current = ""
		focusedJobToggleRef.Current = ""
		addDiscoveredSrvFocusedRef.Current.Store(0)
		addSrvBtnFocusedRef.Current.Store(false)
		syncCatFocusedRef.Current = false
		narrowModelsRefreshFocusedRef.Current = false
		emptyDlActionFocusedRef.Current = false
		emptyInstallFocusedRef.Current = false
		focusedDlUseRef.Current = ""
		focusedDlChooseRef.Current = ""
		focusedDlLoadRef.Current = ""
		focusedDlCheckRef.Current = ""
		focusedDlClearRef.Current = ""
		focusedDlDelRef.Current.Store("")
		catLoadingSearchFocusedRef.Current = false
		catRetryFocusedRef.Current = false
		focusedCatActRef.Current = ""
		focusedCatUseRef.Current = ""
		focusedCatClearRef.Current = ""
		catSyncEmptyFocusedRef.Current = false
		leftScrollFocusedRef.Current = false
		rightScrollFocusedRef.Current = false
		narrowServerScrollFocusedRef.Current = false
		narrowModelsScrollFocusedRef.Current = false
	}
	syncTopBarFocus := func(wasModalOpen bool) {
		cur := topBarFocusSeq.Load()
		navFocused := isNavRailFocused()
		topFocused := topBarFocused.Load()
		if topFocused || cur != lastTopBarSeqRef.Current.Load() || navFocused {
			lastTopBarSeqRef.Current.Store(cur)
			paneFocusedRef.Current.Store(false)
			modelsPaneFocusedRef.Current.Store(false)
			pendingFocusRef.Current.Clear()
			pendingSearchFocusRef.Current = false
			initFocusStageRef.Current = 2
			if navFocused || (!wasModalOpen && topFocused) {
				clearModalPreservedFocusRefs()
			}
		}
	}
	clearUnrelatedPendingFocus := func(ev *m.FocusEvent) {
		if ev == nil || ev.Target == nil || ev.RelatedTarget == nil || anyModalOpen || anyUIModalOpen() || postModalPendingRef.Current {
			return
		}
		targetID := ev.Target.ID()
		if targetID == "" {
			return
		}
		pf := pendingFocusRef.Current.Load()
		pending := ""
		if pf != nil {
			pending = pf.target
		}
		isServerPending := pending == "lm-engine-action" ||
			pending == "lm-add-server-input" || pending == "lm-scan-servers" || pending == "lm-refresh-sm"
		if pendingSearchFocusRef.Current && targetID != "lm-hf-query" &&
			targetID != "lm-pane-models" && targetID != "lm-tab-hf" {
			pendingSearchFocusRef.Current = false
		}
		if pf == nil || pf.target == "" {
			return
		}
		if pf.allows(targetID) ||
			(targetID == "lm-pane-server" && isServerPending) ||
			((targetID == "lm-pane-models" || targetID == "lm-tab-dl" || targetID == "lm-tab-cat" || targetID == "lm-tab-hf") && !isServerPending) {
			return
		}
		if pf.target == "__lm-dl-after-del__" && deletingMidRef.Current.Load() != "" && targetID == "lm-del-"+deletingMidRef.Current.Load() {
			return
		}
		pendingFocusRef.Current.Clear()
	}

	m.UseEffect(c, func() m.Cleanup {
		mountedRef.Current.Store(true)
		return func() {
			mountedRef.Current.Store(false)
			busyMuRef.Current.Lock()
			localGenRef.Current.Add(1)
			ovSeqRef.Current.Add(1)
			watchSeqRef.Current.Add(1)
			srvSeqRef.Current.Add(1)
			clear(busyRef.Current)
			busyMuRef.Current.Unlock()
			addSrvGateRef.Current.invalidate()
			hfSeqRef.Current.Add(1)
			cancelHFSearch()
		}
	}, m.OnMount)

	updateOverviewForOnce := func(seq uint64, fn func(*localOverviewState)) {
		if !mountedRef.Current.Load() || ovSeqRef.Current.Load() != seq {
			return
		}
		updateOverviewState(func(prev localOverviewState) localOverviewState {
			if !mountedRef.Current.Load() || ovSeqRef.Current.Load() != seq {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	updateOverviewForWatch := func(wseq uint64, fn func(*localOverviewState)) {
		if !mountedRef.Current.Load() || watchSeqRef.Current.Load() != wseq {
			return
		}
		updateOverviewState(func(prev localOverviewState) localOverviewState {
			if !mountedRef.Current.Load() || watchSeqRef.Current.Load() != wseq {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	updateServersIfCurrent := func(seq uint64, fn func(*localServersState)) {
		if !mountedRef.Current.Load() || srvSeqRef.Current.Load() != seq {
			return
		}
		updateServersState(func(prev localServersState) localServersState {
			if !mountedRef.Current.Load() || srvSeqRef.Current.Load() != seq {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	updateHFIfCurrent := func(seq uint64, fn func(*localHFState)) {
		if !mountedRef.Current.Load() || hfSeqRef.Current.Load() != seq {
			return
		}
		updateHFState(func(prev localHFState) localHFState {
			if !mountedRef.Current.Load() || hfSeqRef.Current.Load() != seq {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	markOverviewResync := func(expectedGen uint64, reqProfile string, reqSwitchSeq uint64) {
		same := func() bool {
			return mountedRef.Current.Load() &&
				(expectedGen == 0 || localGenRef.Current.Load() == expectedGen) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !same() {
			return
		}
		updateOverviewState(func(prev localOverviewState) localOverviewState {
			if !same() || prev.resync {
				return prev
			}
			prev.resync = true
			return prev
		})
	}

	markServersResync := func(expectedGen uint64, reqProfile string, reqSwitchSeq uint64) {
		same := func() bool {
			return mountedRef.Current.Load() &&
				(expectedGen == 0 || localGenRef.Current.Load() == expectedGen) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !same() {
			return
		}
		updateServersState(func(prev localServersState) localServersState {
			if !same() || prev.resync {
				return prev
			}
			prev.resync = true
			return prev
		})
	}

	markCatalogResync := func(expectedGen uint64, reqProfile string, reqSwitchSeq uint64) {
		same := func() bool {
			return mountedRef.Current.Load() &&
				(expectedGen == 0 || localGenRef.Current.Load() == expectedGen) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !same() {
			return
		}
		updateCatalogResync(func(prev bool) bool {
			if !same() || prev {
				return prev
			}
			return true
		})
	}

	loadOverviewOnceIfGen := func(expectedGen uint64) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		cli := p.app.Client()
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || tokSeq != reqSwitchSeq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			if cli != nil {
				markOverviewResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		busyMuRef.Current.Lock()
		tokSeq, startRollbackSeq, ok = p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			(expectedGen != 0 && localGenRef.Current.Load() != expectedGen) ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			busyMuRef.Current.Unlock()
			return
		}
		if !ok || tokSeq != reqSwitchSeq {
			busyMuRef.Current.Unlock()
			if cli != nil {
				markOverviewResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		seq := ovSeqRef.Current.Add(1)
		busyMuRef.Current.Unlock()
		ovSameScope := func() bool {
			return mountedRef.Current.Load() &&
				ovSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		ovStillCurrent := func() bool {
			return ovSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		clearOverviewLoading := func(markResync bool) {
			if !ovSameScope() {
				return
			}
			updateOverviewForOnce(seq, func(st *localOverviewState) {
				if !ovSameScope() {
					return
				}
				st.loading = false
				if markResync {
					st.resync = true
				}
			})
		}
		if cli == nil {
			if !ovStillCurrent() {
				clearOverviewLoading(false)
				return
			}
			updateOverviewForOnce(seq, func(st *localOverviewState) {
				if !ovStillCurrent() {
					if ovSameScope() {
						st.loading = false
					}
					return
				}
				st.loading = false
				st.resync = false
			})
			return
		}
		if !ovStillCurrent() {
			clearOverviewLoading(true)
			return
		}
		updateOverviewForOnce(seq, func(st *localOverviewState) {
			if !ovStillCurrent() {
				if ovSameScope() {
					st.loading = false
					st.resync = true
				}
				return
			}
			st.loading = true
			st.err = ""
			st.resync = false
		})
		go func() {
			committed := false
			defer func() {
				if !committed && ovSameScope() {
					updateOverviewForOnce(seq, func(st *localOverviewState) {
						if !ovSameScope() {
							return
						}
						st.loading = false
						st.resync = true
					})
				}
			}()
			if !ovStillCurrent() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			res, err := svc.Overview(ctx, &llamacppv1.OverviewRequest{})
			if !ovStillCurrent() {
				return
			}
			if err != nil {
				errMsg := cleanLocalGuidance(state.ErrorMessage(err))
				if !ovStillCurrent() {
					return
				}
				committed = true
				updateOverviewForOnce(seq, func(st *localOverviewState) {
					if !ovStillCurrent() {
						if ovSameScope() {
							st.loading = false
							st.resync = true
						}
						return
					}
					st.loading = false
					st.err = errMsg
					st.resync = false
				})
				return
			}
			if !ovStillCurrent() {
				return
			}
			committed = true
			updateOverviewForOnce(seq, func(st *localOverviewState) {
				if !ovStillCurrent() {
					if ovSameScope() {
						st.loading = false
						st.resync = true
					}
					return
				}
				st.loading = false
				st.resync = false
				if res != nil {
					st.resp = res
				}
			})
		}()
	}
	loadOverviewOnce := func() {
		loadOverviewOnceIfGen(0)
	}

	loadServersIfGen := func(expectedGen uint64) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		cli := p.app.Client()
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || tokSeq != reqSwitchSeq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			if cli != nil {
				markServersResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		busyMuRef.Current.Lock()
		tokSeq, startRollbackSeq, ok = p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			(expectedGen != 0 && localGenRef.Current.Load() != expectedGen) ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			busyMuRef.Current.Unlock()
			return
		}
		if !ok || tokSeq != reqSwitchSeq {
			busyMuRef.Current.Unlock()
			if cli != nil {
				markServersResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		seq := srvSeqRef.Current.Add(1)
		busyMuRef.Current.Unlock()
		srvSameScope := func() bool {
			return mountedRef.Current.Load() &&
				srvSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		srvStillCurrent := func() bool {
			return srvSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		clearServersLoading := func(markResync bool) {
			if !srvSameScope() {
				return
			}
			updateServersIfCurrent(seq, func(st *localServersState) {
				if !srvSameScope() {
					return
				}
				st.loading = false
				if markResync {
					st.resync = true
				}
			})
		}
		if cli == nil {
			if !srvStillCurrent() {
				clearServersLoading(false)
				return
			}
			updateServersIfCurrent(seq, func(st *localServersState) {
				if !srvStillCurrent() {
					if srvSameScope() {
						st.loading = false
					}
					return
				}
				st.loading = false
				st.resync = false
			})
			return
		}
		if !srvStillCurrent() {
			clearServersLoading(true)
			return
		}
		updateServersIfCurrent(seq, func(st *localServersState) {
			if !srvStillCurrent() {
				if srvSameScope() {
					st.loading = false
					st.resync = true
				}
				return
			}
			st.loading = true
			st.err = ""
			st.resync = false
		})
		go func() {
			committed := false
			defer func() {
				if !committed && srvSameScope() {
					updateServersIfCurrent(seq, func(st *localServersState) {
						if !srvSameScope() {
							return
						}
						st.loading = false
						st.resync = true
					})
				}
			}()
			if !srvStillCurrent() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			provSvc := providerv1connect.NewProviderServiceClient(cli.Conn())

			var (
				wg      sync.WaitGroup
				res     *llamacppv1.ServersResponse
				err     error
				provRes *providerv1.ListResponse
				provErr error
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				res, err = svc.Servers(ctx, &llamacppv1.ServersRequest{})
			}()
			go func() {
				defer wg.Done()
				provRes, provErr = provSvc.List(ctx, &providerv1.ListRequest{})
			}()
			wg.Wait()

			if !srvStillCurrent() {
				return
			}
			var errMsg string
			switch {
			case err != nil && provErr != nil:
				m1 := cleanLocalGuidance(state.ErrorMessage(err))
				m2 := cleanLocalGuidance(state.ErrorMessage(provErr))
				if m1 == m2 {
					errMsg = m1
				} else {
					errMsg = m1 + " · Custom servers: " + m2
				}
			case err != nil:
				errMsg = cleanLocalGuidance(state.ErrorMessage(err))
			case provErr != nil:
				errMsg = "Custom servers: " + cleanLocalGuidance(state.ErrorMessage(provErr))
			}
			if !srvStillCurrent() {
				return
			}
			committed = true
			updateServersIfCurrent(seq, func(st *localServersState) {
				if !srvStillCurrent() {
					if srvSameScope() {
						st.loading = false
						st.resync = true
					}
					return
				}
				st.loaded = true
				st.loading = false
				st.err = errMsg
				st.resync = false
				if err == nil && res != nil {
					st.servers = res.GetServers()
				}
				var src []*providerv1.Provider
				if provErr == nil && provRes != nil {
					src = provRes.GetProviders()
				} else if err == nil && res != nil && len(st.custom) > 0 {
					src = st.custom
				} else {
					return
				}
				normAddr := func(raw string) string {
					return strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), "/")
				}
				seen := make(map[string]bool)
				seenProv := make(map[string]bool)
				for _, sv := range st.servers {
					if pName := sv.GetProvider(); pName != "" {
						seenProv[pName] = true
					}
					if a := normAddr(sv.GetAddress()); a != "" {
						seen[a] = true
						seen[a+"/v1"] = true
					}
				}
				var custom []*providerv1.Provider
				for _, pr := range src {
					if pr.GetSpec() != "llamacpp" {
						continue
					}
					rawURL := strings.TrimSpace(pr.GetBaseUrl())
					if rawURL == "" || seenProv[pr.GetName()] {
						continue
					}
					if seen[normAddr(rawURL)] {
						continue
					}
					custom = append(custom, pr)
				}
				st.custom = custom
			})
		}()
	}
	loadServers := func() {
		loadServersIfGen(0)
	}

	// Reset link/profile-scoped state and refresh servers and catalog on link or profile change.
	// Catalog sync lives on state.App so switching views never cancels an in-flight Hugging Face sync.
	m.UseEffect(c, func() m.Cleanup {
		busyMuRef.Current.Lock()
		localGenRef.Current.Add(1)
		ovSeqRef.Current.Add(1)
		srvSeqRef.Current.Add(1)
		clear(busyRef.Current)
		busyMuRef.Current.Unlock()
		updateBusyActions(func(map[string]bool) map[string]bool { return map[string]bool{} })
		updateCatalogResync(func(bool) bool { return false })
		linkChanged := prevLinkRevRef.Current != p.linkRev
		prevLinkRevRef.Current = p.linkRev
		profileSwitched := prevProfileSwitchSeqRef.Current != link.ProfileSwitchSeq
		prevProfileSwitchSeqRef.Current = link.ProfileSwitchSeq
		profileChanged := prevProfileRef.Current != p.profile || profileSwitched
		if profileChanged {
			prevProfileRef.Current = p.profile
			updatePendingCatalogRefresh(func(lmPendingCatalogRefresh) lmPendingCatalogRefresh { return lmPendingCatalogRefresh{} })
			pendingFocusRef.Current.Clear()
			pendingSearchFocusRef.Current = false
			updateOverviewState(func(localOverviewState) localOverviewState { return localOverviewState{} })
			updateServersState(func(localServersState) localServersState { return localServersState{} })
			setRightTab("")
			setHfQuery("")
			updateHFState(func(localHFState) localHFState { return localHFState{} })
			setDlFilter("")
			setCatFilter("")
			setAddServerInput("")
			externalModalOpen := uiModalCount() > localModalCount || (localModalCount == 0 && globalModalOpen)
			clearModalPreservedFocusRefs()
			hfQueryFocusedRef.Current = false
			setHfQueryFocused(false)
			deletingMidRef.Current.Store("")
			syncTopBarFocus(anyModalOpen || anyUIModalOpen())
			if paneFocusedRef.Current.Load() {
				if externalModalOpen {
					if !sideBySide && narrowPane == "server" {
						pendingFocusRef.Current.Set("lm-engine-action", "", "")
					} else {
						pendingFocusRef.Current.Set("__lm-models-auto__", "", "")
					}
				} else {
					if !sideBySide && narrowPane == "server" {
						pendingFocusRef.Current.Set("lm-engine-action", "", "lm-pane-server")
						if !anyModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-pane-server")
						}
					} else {
						parkTabID := "lm-tab-cat"
						pendingFocusRef.Current.Set("__lm-models-auto__", "", parkTabID)
						if !anyModalOpen && !anyUIModalOpen() && appHandle.SetFocus != nil {
							appHandle.SetFocus(parkTabID)
						}
					}
					bumpFocusTick(func(n uint64) uint64 { return n + 1 })
				}
			}
		} else {
			updateOverviewState(func(prev localOverviewState) localOverviewState {
				prev.resync = false
				return prev
			})
			updateServersState(func(prev localServersState) localServersState {
				if linkChanged {
					prev.loaded = false
				}
				prev.loading = false
				prev.resync = false
				return prev
			})
			updateHFState(func(prev localHFState) localHFState {
				prev.searching = false
				return prev
			})
		}
		if profileChanged || linkChanged {
			setConfirmDel(nil)
		}
		addSrvGateRef.Current.invalidate()
		setAddingServer(false)
		hfSeqRef.Current.Add(1)
		cancelHFSearch()
		cli := p.app.Client()
		if cli == nil {
			updateServersState(func(prev localServersState) localServersState {
				prev.loading = false
				prev.resync = false
				return prev
			})
			return nil
		}
		loadServers()
		if p.app.CheckProfileSeq(link.ProfileSwitchSeq) && p.app.Link.Get().ProfileSwitchSeq == link.ProfileSwitchSeq {
			p.app.EnsureLocalCatalog(p.profile, false)
		}

		return func() {
			busyMuRef.Current.Lock()
			srvSeqRef.Current.Add(1)
			busyMuRef.Current.Unlock()
			addSrvGateRef.Current.invalidate()
			hfSeqRef.Current.Add(1)
			cancelHFSearch()
		}
	}, p.linkRev, p.profile, link.ProfileSwitchSeq)

	resetPending := prevLinkRevRef.Current != p.linkRev ||
		prevProfileRef.Current != p.profile ||
		prevProfileSwitchSeqRef.Current != link.ProfileSwitchSeq
	lastRollbackSeqRef := m.UseRef(c, link.SwitchRollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPending {
			lastRollbackSeqRef.Current = link.SwitchRollbackSeq
			return nil
		}
		rollbackChanged := link.SwitchRollbackSeq != lastRollbackSeqRef.Current
		anyResync := overviewState.resync || serversState.resync || catalogResync
		if (!rollbackChanged && !anyResync) ||
			!p.app.CheckProfileSeq(link.ProfileSwitchSeq) ||
			(p.app.Link != nil && p.app.Link.Get().ProfileSwitchSeq != link.ProfileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = link.SwitchRollbackSeq
		if p.app.Client() == nil {
			return nil
		}
		if catalogResync {
			if p.app.CheckProfileSeq(link.ProfileSwitchSeq) && p.app.Link.Get().ProfileSwitchSeq == link.ProfileSwitchSeq {
				updateCatalogResync(func(prev bool) bool {
					if !prev {
						return prev
					}
					return false
				})
				p.app.EnsureLocalCatalog(p.profile, false)
			}
		} else if rollbackChanged {
			catMatches := link.Revision > 0 && catState.Profile == p.profile && catState.LinkRev == link.Revision
			if p.profile == "" || !catMatches || (!catState.Loaded && !catState.Loading && catState.Error == "") {
				if p.app.CheckProfileSeq(link.ProfileSwitchSeq) && p.app.Link.Get().ProfileSwitchSeq == link.ProfileSwitchSeq {
					p.app.EnsureLocalCatalog(p.profile, false)
				}
			}
		}
		if (rollbackChanged && !serversState.loaded) || serversState.resync {
			if serversState.resync {
				updateServersState(func(prev localServersState) localServersState {
					if !prev.resync {
						return prev
					}
					prev.resync = false
					return prev
				})
			}
			loadServers()
		}
		if (rollbackChanged && overviewState.resp == nil && overviewState.err == "") || overviewState.resync {
			if overviewState.resync {
				updateOverviewState(func(prev localOverviewState) localOverviewState {
					if !prev.resync {
						return prev
					}
					prev.resync = false
					return prev
				})
			}
			bumpWatchRetryTick(func(v uint64) uint64 { return v + 1 })
		}
		return nil
	}, link.SwitchRollbackSeq, overviewState.resync, serversState.resync, catalogResync)

	// Run queued local catalog refreshes on the UI thread after async model deletion completes.
	m.UseEffect(c, func() m.Cleanup {
		req := pendingCatalogRefresh
		if req.seq == 0 || req.seq == lastHandledCatalogRefreshSeqRef.Current {
			return nil
		}
		lastHandledCatalogRefreshSeqRef.Current = req.seq
		updatePendingCatalogRefresh(func(prev lmPendingCatalogRefresh) lmPendingCatalogRefresh {
			if prev.seq == req.seq {
				return lmPendingCatalogRefresh{}
			}
			return prev
		})
		if !mountedRef.Current.Load() ||
			localGenRef.Current.Load() != req.gen ||
			p.profile != req.profile ||
			link.ProfileSwitchSeq != req.switchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != req.switchSeq {
			return nil
		}
		if !p.app.CheckProfileSeq(req.switchSeq) {
			markCatalogResync(req.gen, req.profile, req.switchSeq)
			return nil
		}
		p.app.EnsureLocalCatalog(p.profile, false)
		return nil
	}, pendingCatalogRefresh, p.profile, link.ProfileSwitchSeq)

	// Stream live overview updates from LocalModelsService.WatchOverview with automatic cleanup.
	// Kept independent from server/catalog resets so explicit Retry restarts the stream cleanly.
	m.UseEffect(c, func() m.Cleanup {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return nil
		}
		busyMuRef.Current.Lock()
		overviewWatchStoppedRef.Current.Store(false)
		ovSeqRef.Current.Add(1)
		busyMuRef.Current.Unlock()
		cli := p.app.Client()
		if cli == nil {
			updateOverviewState(func(prev localOverviewState) localOverviewState {
				if !mountedRef.Current.Load() ||
					curProfileRef.Current.Load() != reqProfile ||
					curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
					p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
					return prev
				}
				prev.loading = false
				prev.resync = false
				return prev
			})
			return nil
		}
		streamCtx, cancel := context.WithCancel(p.app.Context())
		busyMuRef.Current.Lock()
		wseq := watchSeqRef.Current.Add(1)
		busyMuRef.Current.Unlock()
		watchSameScope := func() bool {
			return mountedRef.Current.Load() &&
				streamCtx.Err() == nil &&
				watchSeqRef.Current.Load() == wseq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !watchSameScope() {
			cancel()
			return nil
		}
		initSeq, initRollbackSeq, initOK := p.app.ProfileSwitchToken()
		if initOK && initSeq == reqSwitchSeq && watchSameScope() && p.app.CheckProfileStable(reqSwitchSeq, initRollbackSeq) {
			updateOverviewForWatch(wseq, func(st *localOverviewState) {
				if !watchSameScope() || !p.app.CheckProfileStable(reqSwitchSeq, initRollbackSeq) {
					return
				}
				st.loading = true
				st.err = ""
				st.resync = false
			})
		}
		go func() {
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			bumpOvSeqIfStable := func(stable func() bool) bool {
				busyMuRef.Current.Lock()
				defer busyMuRef.Current.Unlock()
				if !stable() {
					return false
				}
				ovSeqRef.Current.Add(1)
				return true
			}
			markWatchResync := func() {
				if !watchSameScope() {
					return
				}
				updateOverviewForWatch(wseq, func(st *localOverviewState) {
					if !watchSameScope() {
						return
					}
					st.loading = false
					st.resync = true
				})
			}
			fallbackOnce := func() bool {
				fbSeq, fbRollbackSeq, fbOK := p.app.ProfileSwitchToken()
				if !fbOK || fbSeq != reqSwitchSeq || !watchSameScope() {
					return false
				}
				fbStable := func() bool {
					return watchSameScope() && p.app.CheckProfileStable(reqSwitchSeq, fbRollbackSeq)
				}
				if !fbStable() {
					return false
				}
				ovCtx, ovCancel := context.WithTimeout(streamCtx, 20*time.Second)
				defer ovCancel()
				res, oerr := svc.Overview(ovCtx, &llamacppv1.OverviewRequest{})
				if !bumpOvSeqIfStable(fbStable) {
					markWatchResync()
					return false
				}
				if oerr != nil {
					errMsg := cleanLocalGuidance(state.ErrorMessage(oerr))
					if !fbStable() {
						markWatchResync()
						return false
					}
					updateOverviewForWatch(wseq, func(st *localOverviewState) {
						if !fbStable() {
							if watchSameScope() {
								st.loading = false
								st.resync = true
							}
							return
						}
						st.loading = false
						st.err = errMsg
						st.resync = false
					})
					return true
				} else if res != nil {
					if !fbStable() {
						markWatchResync()
						return false
					}
					updateOverviewForWatch(wseq, func(st *localOverviewState) {
						if !fbStable() {
							if watchSameScope() {
								st.loading = false
								st.resync = true
							}
							return
						}
						st.loading = false
						st.err = ""
						st.resp = res
						st.resync = false
					})
					return true
				} else {
					if !fbStable() {
						markWatchResync()
						return false
					}
					updateOverviewForWatch(wseq, func(st *localOverviewState) {
						if !fbStable() {
							if watchSameScope() {
								st.loading = false
								st.resync = true
							}
							return
						}
						st.loading = false
						st.resync = false
					})
					return true
				}
			}
			waitBackoff := func(d time.Duration) bool {
				t := time.NewTimer(d)
				defer t.Stop()
				select {
				case <-streamCtx.Done():
					return false
				case <-t.C:
					return watchSameScope()
				}
			}

			recordOverviewErr := func(oerr error, stable func() bool) bool {
				if !bumpOvSeqIfStable(stable) {
					return false
				}
				errMsg := cleanLocalGuidance(state.ErrorMessage(oerr))
				if !stable() {
					return false
				}
				updateOverviewForWatch(wseq, func(st *localOverviewState) {
					if !stable() {
						if watchSameScope() {
							st.loading = false
							st.resync = true
						}
						return
					}
					st.loading = false
					st.err = errMsg
					st.resync = false
				})
				return true
			}

			backoff := time.Second
			for {
				if !watchSameScope() {
					return
				}
				iterSeq, iterRollbackSeq, iterOK := p.app.ProfileSwitchToken()
				if !iterOK || iterSeq != reqSwitchSeq {
					if !waitBackoff(100 * time.Millisecond) {
						return
					}
					continue
				}
				iterStable := func() bool {
					return watchSameScope() && p.app.CheckProfileStable(reqSwitchSeq, iterRollbackSeq)
				}
				stream, err := svc.WatchOverview(streamCtx, &llamacppv1.OverviewRequest{})
				if err != nil {
					if !watchSameScope() {
						return
					}
					if !iterStable() {
						if !waitBackoff(100 * time.Millisecond) {
							return
						}
						continue
					}
					if connect.CodeOf(err) == connect.CodeUnimplemented {
						if !fallbackOnce() && watchSameScope() {
							if !waitBackoff(100 * time.Millisecond) {
								return
							}
							continue
						}
						return
					}
					if isPermanentLocalOverviewError(err) {
						busyMuRef.Current.Lock()
						stillCurrent := iterStable()
						if stillCurrent {
							overviewWatchStoppedRef.Current.Store(true)
						}
						busyMuRef.Current.Unlock()
						if !stillCurrent {
							if !watchSameScope() {
								return
							}
							if !waitBackoff(100 * time.Millisecond) {
								return
							}
							continue
						}
						if !recordOverviewErr(err, iterStable) && watchSameScope() {
							busyMuRef.Current.Lock()
							if watchSameScope() {
								overviewWatchStoppedRef.Current.Store(false)
							}
							busyMuRef.Current.Unlock()
							if !waitBackoff(100 * time.Millisecond) {
								return
							}
							continue
						}
						return
					}
					fallbackOnce()
					if !waitBackoff(backoff) {
						return
					}
					backoff = min(15*time.Second, backoff*2)
					continue
				}

				gotMsg := false
				retrySoon := false
				rerr := func() error {
					defer func() { _ = stream.Close() }()
					for {
						msg, recvErr := stream.Receive()
						if recvErr != nil {
							return recvErr
						}
						if !watchSameScope() {
							return context.Canceled
						}
						if !bumpOvSeqIfStable(iterStable) {
							if !watchSameScope() {
								return context.Canceled
							}
							retrySoon = true
							return nil
						}
						nextMsg := msg
						if !iterStable() {
							if !watchSameScope() {
								return context.Canceled
							}
							retrySoon = true
							return nil
						}
						gotMsg = true
						updateOverviewForWatch(wseq, func(st *localOverviewState) {
							if !iterStable() {
								if watchSameScope() {
									st.loading = false
									st.resync = true
								}
								return
							}
							st.loading = false
							st.err = ""
							if nextMsg != nil {
								st.resp = nextMsg
							}
							st.resync = false
						})
						if !iterStable() {
							if !watchSameScope() {
								return context.Canceled
							}
							retrySoon = true
							return nil
						}
					}
				}()

				if !watchSameScope() {
					return
				}
				if retrySoon || !iterStable() {
					if !waitBackoff(100 * time.Millisecond) {
						return
					}
					continue
				}
				if connect.CodeOf(rerr) == connect.CodeUnimplemented {
					if !fallbackOnce() && watchSameScope() {
						if !waitBackoff(100 * time.Millisecond) {
							return
						}
						continue
					}
					return
				}
				if isPermanentLocalOverviewError(rerr) {
					busyMuRef.Current.Lock()
					stillCurrent := iterStable()
					if stillCurrent {
						overviewWatchStoppedRef.Current.Store(true)
					}
					busyMuRef.Current.Unlock()
					if !stillCurrent {
						if !watchSameScope() {
							return
						}
						if !waitBackoff(100 * time.Millisecond) {
							return
						}
						continue
					}
					if !recordOverviewErr(rerr, iterStable) && watchSameScope() {
						busyMuRef.Current.Lock()
						if watchSameScope() {
							overviewWatchStoppedRef.Current.Store(false)
						}
						busyMuRef.Current.Unlock()
						if !waitBackoff(100 * time.Millisecond) {
							return
						}
						continue
					}
					return
				}
				if rerr != nil {
					fallbackOnce()
				}
				if gotMsg {
					backoff = time.Second
				}
				if !waitBackoff(backoff) {
					return
				}
				backoff = min(15*time.Second, backoff*2)
			}
		}()

		return func() {
			cancel()
			busyMuRef.Current.Lock()
			watchSeqRef.Current.CompareAndSwap(wseq, wseq+1)
			ovSeqRef.Current.Add(1)
			busyMuRef.Current.Unlock()
		}
	}, p.linkRev, p.profile, link.ProfileSwitchSeq, watchRetryTick)

	runLocalAction := func(actionKey, title string, fn func(context.Context, llamacppv1connect.LocalModelsServiceClient) (string, error), opts ...localActionOpts) {
		var resyncServers, resyncCatalog bool
		for _, opt := range opts {
			if opt.resyncServers {
				resyncServers = true
			}
			if opt.resyncCatalog {
				resyncCatalog = true
			}
		}
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Local Models", "Not connected to server.")
			}
			return
		}
		tok, ok := tryAcquireBusy(actionKey)
		if !ok {
			return
		}
		gen := tok.gen
		actionSameScope := func() bool {
			return mountedRef.Current.Load() &&
				localGenRef.Current.Load() == gen &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		actionStillCurrent := func() bool {
			return actionSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		actionStable := func() bool {
			return actionSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		if !actionStable() {
			releaseActionBusy(actionKey, tok)
			return
		}
		setActionBusy(actionKey, tok)
		go func() {
			defer releaseActionBusy(actionKey, tok)
			if !actionStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			if !actionStable() {
				return
			}
			said, err := fn(ctx, svc)
			if err != nil {
				if actionStable() {
					p.app.Notify("error", title, cleanLocalGuidance(state.ErrorMessage(err)))
				}
				return
			}
			markLocalResync := func() {
				if !actionSameScope() {
					return
				}
				markOverviewResync(gen, reqProfile, reqSwitchSeq)
				if resyncServers {
					markServersResync(gen, reqProfile, reqSwitchSeq)
				}
				if resyncCatalog {
					markCatalogResync(gen, reqProfile, reqSwitchSeq)
				}
			}
			if !actionStillCurrent() {
				markLocalResync()
				return
			}
			loadOverviewOnceIfGen(gen)
			for _, opt := range opts {
				if opt.onSuccess != nil {
					if !actionStillCurrent() {
						markLocalResync()
						return
					}
					opt.onSuccess(gen)
				}
			}
			if !actionStable() {
				return
			}
			if msg := cleanLocalGuidance(said); msg != "" {
				p.app.Notify("success", title, msg)
			}
		}()
	}

	submitAddServer := func() {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		raw := strings.TrimSpace(addServerInput)
		if raw == "" || addingServer {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Local Models", "Not connected to server.")
			}
			return
		}
		gen := localGenRef.Current.Load()
		seq, ok := addSrvGateRef.Current.tryStart()
		if !ok {
			return
		}
		addSrvSameScope := func() bool {
			return mountedRef.Current.Load() &&
				localGenRef.Current.Load() == gen &&
				addSrvGateRef.Current.isCurrent(seq) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		addSrvStillCurrent := func() bool {
			return addSrvSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		addSrvStable := func() bool {
			return addSrvSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		if !addSrvStable() {
			addSrvGateRef.Current.finish(seq)
			return
		}
		updateAddSrvIfCurrent := func(fn func(*localAddServerState)) {
			if !addSrvStable() {
				return
			}
			updateAddSrvState(func(prev localAddServerState) localAddServerState {
				if !addSrvStable() {
					return prev
				}
				next := prev
				fn(&next)
				return next
			})
		}
		updateAddSrvIfCurrent(func(st *localAddServerState) {
			st.adding = true
		})
		finishAddState := func(clearInput bool) {
			if !addSrvSameScope() {
				return
			}
			updateAddSrvState(func(prev localAddServerState) localAddServerState {
				if !addSrvSameScope() {
					return prev
				}
				prev.adding = false
				if clearInput && strings.TrimSpace(prev.input) == raw {
					prev.input = ""
				}
				return prev
			})
		}
		go func() {
			committed := false
			defer func() {
				if !committed && addSrvGateRef.Current.finish(seq) && addSrvSameScope() {
					updateAddSrvState(func(prev localAddServerState) localAddServerState {
						if !addSrvSameScope() {
							return prev
						}
						prev.adding = false
						return prev
					})
				}
			}()
			if !addSrvStable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			if port, ok := parseLocalServerPort(raw); ok {
				svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
				if !addSrvStable() {
					return
				}
				res, err := svc.AddServer(ctx, &llamacppv1.AddServerRequest{Port: port})
				if err != nil {
					if !addSrvStable() || !addSrvGateRef.Current.finish(seq) {
						return
					}
					committed = true
					finishAddState(false)
					if !addSrvStable() {
						return
					}
					p.app.Notify("error", "Add server", cleanLocalGuidance(state.ErrorMessage(err)))
					return
				}
				if !addSrvSameScope() || !addSrvGateRef.Current.finish(seq) {
					if !addSrvStillCurrent() {
						markServersResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
				committed = true
				finishAddState(true)
				if !addSrvStillCurrent() {
					markServersResync(gen, reqProfile, reqSwitchSeq)
					return
				}
				if addSrvStable() {
					p.app.Notify("success", "Add server", cmp.Or(cleanLocalGuidance(res.GetSaid()), fmt.Sprintf("Added local server on port %d.", port)))
				}
				if !addSrvStillCurrent() {
					markServersResync(gen, reqProfile, reqSwitchSeq)
					return
				}
				loadServersIfGen(gen)
				return
			}
			provSvc := providerv1connect.NewProviderServiceClient(cli.Conn())
			if !addSrvStable() {
				return
			}
			res, err := provSvc.Add(ctx, &providerv1.AddRequest{Spec: "llamacpp", BaseUrl: raw})
			if err != nil {
				if !addSrvStable() || !addSrvGateRef.Current.finish(seq) {
					return
				}
				committed = true
				finishAddState(false)
				if !addSrvStable() {
					return
				}
				p.app.Notify("error", "Add server", cleanLocalGuidance(state.ErrorMessage(err)))
				return
			}
			if !addSrvSameScope() || !addSrvGateRef.Current.finish(seq) {
				if !addSrvStillCurrent() {
					markServersResync(gen, reqProfile, reqSwitchSeq)
				}
				return
			}
			committed = true
			finishAddState(true)
			addedName := raw
			if res != nil && res.GetProvider() != nil {
				addedName = cmp.Or(state.CleanText(res.GetProvider().GetDisplayName()), res.GetProvider().GetName(), raw)
			}
			if !addSrvStillCurrent() {
				markServersResync(gen, reqProfile, reqSwitchSeq)
				return
			}
			if addSrvStable() {
				p.app.Notify("success", "Add server", fmt.Sprintf("Added %s (%s). Custom remote URLs are managed in Providers.", addedName, raw))
			}
			if !addSrvStillCurrent() {
				markServersResync(gen, reqProfile, reqSwitchSeq)
				return
			}
			loadServersIfGen(gen)
		}()
	}

	runHFSearch := func() {
		q := strings.TrimSpace(hfQuery)
		if q == "" {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!ok || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		seq := hfSeqRef.Current.Add(1)
		hfSameScope := func() bool {
			return mountedRef.Current.Load() &&
				hfSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		hfStillCurrent := func() bool {
			return hfSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		clearHFSearching := func() {
			if !hfSameScope() {
				return
			}
			updateHFIfCurrent(seq, func(st *localHFState) {
				if !hfSameScope() {
					return
				}
				st.searching = false
			})
		}
		if cli == nil {
			cancelHFSearch()
			if !hfStillCurrent() {
				clearHFSearching()
				return
			}
			updateHFIfCurrent(seq, func(st *localHFState) {
				if !hfStillCurrent() {
					if hfSameScope() {
						st.searching = false
					}
					return
				}
				st.searching = false
			})
			p.app.Notify("error", "Local Models", "Not connected to server.")
			return
		}
		if !hfStillCurrent() {
			cancelHFSearch()
			clearHFSearching()
			return
		}
		ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
		cancelFn := cancel
		if prev := hfCancelRef.Current.Swap(&cancelFn); prev != nil && *prev != nil {
			(*prev)()
		}
		if !hfStillCurrent() {
			hfCancelRef.Current.CompareAndSwap(&cancelFn, nil)
			cancel()
			clearHFSearching()
			return
		}
		updateHFIfCurrent(seq, func(st *localHFState) {
			if !hfStillCurrent() {
				if hfSameScope() {
					st.searching = false
				}
				return
			}
			st.searching = true
			st.err = ""
		})
		go func() {
			committed := false
			defer func() {
				hfCancelRef.Current.CompareAndSwap(&cancelFn, nil)
				cancel()
				if !committed && hfSameScope() {
					updateHFIfCurrent(seq, func(st *localHFState) {
						if !hfSameScope() {
							return
						}
						st.searching = false
					})
				}
			}()
			if !hfStillCurrent() {
				return
			}
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			res, err := svc.Search(ctx, &llamacppv1.SearchRequest{Words: q})
			if !hfStillCurrent() {
				return
			}
			if err != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					return
				}
				errMsg := cleanLocalGuidance(state.ErrorMessage(err))
				if !hfStillCurrent() {
					return
				}
				committed = true
				updateHFIfCurrent(seq, func(st *localHFState) {
					if !hfStillCurrent() {
						if hfSameScope() {
							st.searching = false
						}
						return
					}
					st.searching = false
					st.err = errMsg
				})
				return
			}
			var repos []*llamacppv1.Repo
			if res != nil {
				repos = res.GetRepos()
			}
			if !hfStillCurrent() {
				return
			}
			committed = true
			updateHFIfCurrent(seq, func(st *localHFState) {
				if !hfStillCurrent() {
					if hfSameScope() {
						st.searching = false
					}
					return
				}
				st.searching = false
				st.searchedQuery = q
				st.repos = repos
			})
		}()
	}

	refreshCatalogFromHF := func(fromRetry bool, source string) {
		if !p.app.CheckProfileSeq(link.ProfileSwitchSeq) || p.app.Link.Get().ProfileSwitchSeq != link.ProfileSwitchSeq {
			return
		}
		if p.app.Client() != nil && (len(catalog) == 0 || (fromRetry && catalogErr != "")) {
			target := "lm-cat-filter"
			if len(catalog) == 0 {
				target = "lm-cat-loading-search"
			}
			pendingFocusRef.Current.Set(target, source, "lm-tab-cat")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("lm-tab-cat")
			}
		}
		p.app.EnsureLocalCatalog(p.profile, true)
	}

	reloadAll := func() {
		loadOverviewOnce()
		loadServers()
		if !p.app.CheckProfileSeq(link.ProfileSwitchSeq) || p.app.Link.Get().ProfileSwitchSeq != link.ProfileSwitchSeq {
			return
		}
		p.app.EnsureLocalCatalog(p.profile, false)
	}
	explicitReloadAll := func() {
		if p.app.Client() == nil {
			p.app.Notify("error", "Local Models", "Not connected to server.")
			return
		}
		if overviewWatchStoppedRef.Current.Load() {
			if !p.app.CheckProfileSeq(link.ProfileSwitchSeq) || p.app.Link.Get().ProfileSwitchSeq != link.ProfileSwitchSeq {
				return
			}
			bumpWatchRetryTick(func(v uint64) uint64 { return v + 1 })
			loadServers()
			if !p.app.CheckProfileSeq(link.ProfileSwitchSeq) || p.app.Link.Get().ProfileSwitchSeq != link.ProfileSwitchSeq {
				return
			}
			p.app.EnsureLocalCatalog(p.profile, false)
			return
		}
		reloadAll()
	}
	explicitScanServers := func() {
		if p.app.Client() == nil {
			p.app.Notify("error", "Local Models", "Not connected to server.")
			return
		}
		loadServers()
	}
	explicitRetryOverview := func() {
		if p.app.Client() == nil {
			p.app.Notify("error", "Local Models", "Not connected to server.")
			return
		}
		if overviewWatchStoppedRef.Current.Load() {
			bumpWatchRetryTick(func(v uint64) uint64 { return v + 1 })
			return
		}
		loadOverviewOnce()
	}

	downloaded := overview.GetModels()
	deletingMid := deletingMidRef.Current.Load()
	deletingMidPresent := false
	if deletingMid != "" {
		for _, dm := range downloaded {
			if dm.GetId() == deletingMid {
				deletingMidPresent = true
				break
			}
		}
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if deletingMid != "" && !deletingMidPresent {
			deletingMidRef.Current.ClearIf(deletingMid)
		}
		return nil
	}, deletingMid, deletingMidPresent)
	jobs := overview.GetJobs()
	loadedByID := make(map[string]*llamacppv1.Loaded, len(overview.GetLoaded()))
	for _, ld := range overview.GetLoaded() {
		if ld != nil && ld.GetId() != "" {
			loadedByID[ld.GetId()] = ld
		}
	}

	layoutMode := "narrow"
	if sideBySide {
		layoutMode = "wide"
	}
	prevLayoutModeRef := m.UseRef(c, layoutMode)
	prevLayoutEmbeddedRef := m.UseRef(c, p.embedded)
	wideLeftCap := sideBySide && effW >= 140
	leftPaneCapW := min(54, max(40, effW/3))
	availH := max(6, winH-6)
	leftPaneW := max(24, effW*2/5-1)
	if wideLeftCap {
		leftPaneW = leftPaneCapW
	} else if !sideBySide {
		leftPaneW = effW
	}
	leftBorderW := 0
	if sideBySide {
		leftBorderW = 2 // 1 col for BorderRight + 1 col scrollbar clearance before the divider.
	}
	leftTextW := max(16, leftPaneW-leftBorderW-L.PaneX*2)
	rightPaneW := max(24, effW-leftPaneW)
	if !sideBySide {
		rightPaneW = effW
	}
	rightFormW := min(rightPaneW, L.MaxFormW)
	rightTextW := max(16, rightFormW-L.PaneX*2)
	paneTopPad := L.PaneY
	if L.PaneX >= 2 {
		paneTopPad = max(1, L.PaneY)
	}

	serverPaneFocusID := func() string {
		if overview != nil && !engineBusy {
			return "lm-engine-action"
		}
		return "lm-add-server-input"
	}

	// Build left column: hairline-separated Engine, Jobs, and Servers editorial sections.
	var leftNodes []m.Node
	focusedRetryBackendPresent := false
	focusedJobTogglePresent := false
	focusedDiscoveredSrvPort := addDiscoveredSrvFocusedRef.Current.Load()
	focusedDiscoveredSrvPresent := false
	estLeftH := paneTopPad + max(1, L.PaneY)
	if connecting && overview == nil {
		leftNodes = append(leftNodes, keyedNode("lm-status-spin", m.Spinner(m.SpinnerProps{Label: "Connecting to server…", Role: m.RolePrimary})))
		estLeftH++
	} else if !offline && overviewLoading && overview == nil {
		leftNodes = append(leftNodes, keyedNode("lm-status-spin", m.Spinner(m.SpinnerProps{Label: "Checking llama.cpp status…", Role: m.RolePrimary})))
		estLeftH++
	}
	retryOvVisible := overviewErr != "" && !((offline || connecting) && overview == nil)
	if retryOvVisible {
		leftNodes = append(leftNodes, m.HStack(
			m.Text(overviewErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			m.Box(m.Props{
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { retryOvFocusedRef.Current = true },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					retryOvFocusedRef.Current = false
				},
			}, uiBtn("lm-retry-ov", "Retry", m.ButtonFlat, m.RolePrimary, false, func() {
				if p.app.Client() != nil && appHandle.SetFocus != nil {
					retryOvFocusedRef.Current = false
					appHandle.SetFocus(serverPaneFocusID())
				}
				explicitRetryOverview()
			})),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("lm-ov-err"))
		estLeftH += max(1, estimateWrappedLines(max(16, leftTextW-m.StringWidth("Retry")-4-L.GapInline), overviewErr))
	}

	// Managed engine and server editorial section.
	{
		srv := overview.GetServer()
		engName := state.CleanText(overview.GetEngine())
		engVer := state.CleanText(overview.GetEngineVersion())
		var srvStatus m.Node
		switch {
		case overview == nil && connecting:
			srvStatus = statusDotTrunc(th, "◦", "Connecting", th.FGSecondary, th.FGSecondary, m.Color{})
		case overview == nil && offline:
			srvStatus = statusDotTrunc(th, "◦", "Disconnected", th.FGSecondary, th.FGSecondary, m.Color{})
		case overview == nil && overviewErr != "" && !overviewLoading:
			srvStatus = statusDotTrunc(th, "!", "Unavailable", th.Error, th.Error, m.Color{})
		case overview == nil:
			srvStatus = statusDotTrunc(th, "◦", "Connecting", th.FGSecondary, th.FGSecondary, m.Color{})
		case srv != nil && srv.GetRunning():
			label := "Running"
			if srv.GetPort() > 0 {
				label = fmt.Sprintf("Running :%d", srv.GetPort())
			}
			srvStatus = statusDotTrunc(th, "●", label, th.Success, th.Success, m.Color{})
		case engName != "":
			srvStatus = statusDotTrunc(th, "◦", "Stopped", th.FGSecondary, th.FGSecondary, m.Color{})
		default:
			srvStatus = statusDotTrunc(th, "!", "Not installed", th.Warning, th.Warning, m.Color{})
		}

		srvStatusGroup := srvStatus
		if engName != "" {
			engInfo := engName
			if engVer != "" {
				engInfo += " " + engVer
			}
			srvStatusGroup = m.HStack(
				srvStatus,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				m.Text(engInfo, m.NewStyle().FGColor(th.FGSecondary).MinW(0).Truncate()),
			).Gap(1).Style(m.NewStyle().MinW(0).Align(m.AlignCenter).Clip())
		}
		hdrItems := []m.Node{
			m.Text("llama.cpp", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText().Fixed()),
			srvStatusGroup,
		}

		secRows := []m.Node{
			m.HStack(hdrItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()).Key("lm-eng-hdr"),
		}
		engSecH := 3
		if overview == nil && offline {
			offMsg := "Not connected to server."
			secRows = append(secRows, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("lm-eng-offline"))
			engSecH += estimateWrappedLines(leftTextW, offMsg)
		}
		if hw := localHardwareLine(overview); hw != "" {
			secRows = append(secRows, m.Text(hw, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("lm-eng-hw"))
			engSecH += estimateWrappedLines(leftTextW, hw)
		}
		if prim := state.CleanText(overview.GetPrimary()); prim != "" {
			secRows = append(secRows, m.HStack(
				m.Text("Default:", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				m.Text(prim, m.NewStyle().FGColor(th.Success).Bold().Grow(1).MinW(0).NoWrapText().Truncate()),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()).Key("lm-eng-default"))
			engSecH++
		}
		if len(overview.GetLoaded()) > 0 {
			var loadedLabels []string
			for _, ld := range overview.GetLoaded() {
				lbl := ld.GetId()
				if ld.GetStatus() == "loading" && ld.GetPercent() > 0 {
					lbl += fmt.Sprintf(" (%d%%)", ld.GetPercent())
				} else if ld.GetMemory() > 0 {
					lbl += fmt.Sprintf(" (%s)", localFormatBytes(ld.GetMemory()))
				}
				loadedLabels = append(loadedLabels, lbl)
			}
			loadedLine := "Loaded: " + strings.Join(loadedLabels, ", ")
			secRows = append(secRows, m.Text(loadedLine, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)).Key("lm-eng-loaded"))
			engSecH += estimateWrappedLines(leftTextW, loadedLine)
		}
		if unready := cleanLocalGuidance(overview.GetUnready()); unready != "" {
			secRows = append(secRows, m.Text(unready, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("lm-eng-unready"))
			engSecH += estimateWrappedLines(leftTextW, unready)
		}

		var srvBtns []m.Node
		if overview != nil {
			var engineActionBtn m.Node
			if engName == "" {
				engineActionBtn = uiBtnLoading("lm-engine-action", "Install Engine", m.ButtonSolid, m.RolePrimary, engineBusy, engineBusy, func() {
					runLocalAction("install", "Install engine", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Install(ctx, &llamacppv1.InstallRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Started llama.cpp engine install."), nil
					})
				})
			} else if srv != nil && srv.GetRunning() {
				engineActionBtn = uiBtnLoading("lm-engine-action", "Stop Server", m.ButtonFlat, m.RoleDanger, engineBusy, engineBusy, func() {
					runLocalAction("stop", "Stop server", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Stop(ctx, &llamacppv1.StopRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetSaid(), "Stopped local llama.cpp server."), nil
					})
				})
			} else {
				engineActionBtn = uiBtnLoading("lm-engine-action", "Start Server", m.ButtonSolid, m.RolePrimary, engineBusy, engineBusy, func() {
					runLocalAction("start", "Start server", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Start(ctx, &llamacppv1.StartRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Starting local llama.cpp server."), nil
					})
				})
			}
			srvBtns = append(srvBtns, m.Box(m.Props{
				Key:            "lm-eng-btn-action",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { engineActionFocusedRef.Current = true },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					engineActionFocusedRef.Current = false
				},
			}, engineActionBtn))
			usedRetryKeys := make(map[string]int)
			for _, rung := range overview.GetLadder() {
				if rung.GetFailed() != "" {
					backend := rung.GetBackend()
					label := cmp.Or(state.CleanText(rung.GetTitle()), backend)
					retryKey := "retry-" + backend
					if focusedRetryBackendRef.Current == backend {
						focusedRetryBackendPresent = true
					}
					retryBtnBase := "lm-eng-btn-retry-" + backend
					retryBtnKey := retryBtnBase
					if n := usedRetryKeys[retryBtnBase]; n > 0 {
						retryBtnKey = fmt.Sprintf("%s-%d", retryBtnBase, n)
					}
					usedRetryKeys[retryBtnBase]++
					srvBtns = append(srvBtns, m.Box(m.Props{
						Key:            retryBtnKey,
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedRetryBackendRef.Current = backend },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedRetryBackendRef.Current == backend {
								focusedRetryBackendRef.Current = ""
							}
						},
					}, uiBtnLoading("lm-retry-"+backend, "Retry "+label, m.ButtonText, m.RoleWarning, isBusy(retryKey), isBusy(retryKey), func() {
						focusedRetryBackendRef.Current = ""
						if appHandle.SetFocus != nil {
							appHandle.SetFocus(serverPaneFocusID())
						}
						runLocalAction(retryKey, "Retry "+label, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Retry(ctx, &llamacppv1.RetryRequest{Backend: backend})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Cleared engine startup failure."), nil
						})
					})))
				}
			}
		}
		if len(srvBtns) > 0 {
			secRows = append(secRows, m.Box(
				m.Props{Key: "lm-eng-actions", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
				wrapActionRow(L, srvBtns...),
			))
			engSecH += 2
		}
		leftNodes = append(leftNodes, keyedNode("lm-sec-engine", editorialSection(L,
			microLabel(th, "Engine"),
			m.VStack(secRows...).Gap(0).Style(m.NewStyle().WPct(100)),
		)))
		estLeftH += engSecH
	}

	// Background jobs (downloads, installs, loads, checksums) shown newest first.
	if len(jobs) > 0 {
		leftNodes = append(leftNodes, m.Divider().Key("lm-div-jobs"))
		estLeftH++
		jobItems := make([]m.Node, 0, len(jobs)*2)
		usedJobKeys := make(map[string]int, len(jobs))
		estLeftH++
		for i := len(jobs) - 1; i >= 0; i-- {
			jb := jobs[i]
			jid := jb.GetId()
			jobKey := jid
			if n := usedJobKeys[jid]; n > 0 {
				jobKey = fmt.Sprintf("%s-%d", jid, n)
			}
			usedJobKeys[jid]++
			jTitle := cmp.Or(state.CleanText(jb.GetTitle()), state.CleanText(jb.GetModel()), jb.GetKind())
			jState := jb.GetState()
			jRows := []m.Node{
				m.HStack(
					m.Text(jTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, localJobStateLabel(jState), localJobStateColor(th, jState)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("lm-job-hdr"),
			}
			jobH := 1
			if (jState == "running" || jState == "paused") && jb.GetTotal() > 0 {
				progRole := m.RolePrimary
				if jState == "paused" {
					progRole = m.RoleWarning
				}
				jRows = append(jRows, m.Progress(m.ProgressProps{
					ID:          "lm-job-prog-" + jid,
					Value:       float64(jb.GetDone()),
					Max:         float64(jb.GetTotal()),
					ShowPercent: true,
					Role:        progRole,
					Style:       m.NewStyle().WPct(100),
				}).Key("lm-job-prog"))
				var stats []string
				phase := state.CleanText(jb.GetPhase())
				if phase != "" {
					stats = append(stats, phase)
				}
				switch strings.ToLower(strings.TrimSpace(jb.GetKind())) {
				case "download", "install", "use", "check":
					stats = append(stats, fmt.Sprintf("%s / %s", localFormatBytes(jb.GetDone()), localFormatBytes(jb.GetTotal())))
					if jState == "running" {
						if jb.GetRate() > 0 {
							stats = append(stats, localFormatBytes(int64(jb.GetRate()))+"/s")
						}
						if jb.GetLeftSeconds() > 0 {
							stats = append(stats, localFormatDurationLeft(jb.GetLeftSeconds()))
						}
					}
				default:
					if detail := cleanLocalGuidance(jb.GetDetail()); detail != "" && detail != phase {
						stats = append(stats, detail)
					}
				}
				if len(stats) > 0 {
					jRows = append(jRows, m.Text(strings.Join(stats, " · "), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()).Key("lm-job-stats"))
					jobH += 2
				} else {
					jobH++
				}
			} else if jState == "running" && jb.GetTotal() == 0 {
				spinLabel := cmp.Or(cleanLocalGuidance(jb.GetDetail()), state.CleanText(jb.GetPhase()), "Working…")
				jRows = append(jRows, m.Box(m.Props{
					Key:   "lm-job-spin",
					Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).GapAll(1).Clip(),
				},
					m.Spinner(m.SpinnerProps{Role: m.RolePrimary, Style: m.NewStyle().Fixed()}),
					m.Text(spinLabel, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).NoWrapText().Truncate()),
				))
				jobH++
			} else if detail := cmp.Or(cleanLocalGuidance(jb.GetError()), cleanLocalGuidance(jb.GetDetail()), state.CleanText(jb.GetPhase())); detail != "" {
				fg := th.FGSecondary
				if jState == "failed" {
					fg = th.Error
				}
				jRows = append(jRows, m.Text(detail, m.NewStyle().FGColor(fg).WrapMode(m.WrapWord)).Key("lm-job-detail"))
				jobH += estimateWrappedLines(leftTextW, detail)
			}
			var jBtns []m.Node
			jobToggleBusy := isBusy("pause-"+jid) || isBusy("resume-"+jid)
			jobToggleID := "lm-job-toggle-" + jid
			if jState == "running" && jb.GetPausable() {
				pauseKey := "pause-" + jid
				if focusedJobToggleRef.Current == jobToggleID {
					focusedJobTogglePresent = true
				}
				jBtns = append(jBtns, m.Box(m.Props{
					Key:            "lm-job-btn-toggle",
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { focusedJobToggleRef.Current = jobToggleID },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						if focusedJobToggleRef.Current == jobToggleID {
							focusedJobToggleRef.Current = ""
						}
					},
				}, uiBtnLoading(jobToggleID, "Pause", m.ButtonText, m.RoleWarning, jobToggleBusy, jobToggleBusy, func() {
					runLocalAction(pauseKey, "Pause job", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Pause(ctx, &llamacppv1.PauseRequest{Id: jid})
						if err != nil {
							return "", err
						}
						return cmp.Or(cleanLocalGuidance(res.GetSaid()), "Job paused."), nil
					})
				})))
			} else if jb.GetResumable() {
				resumeKey := "resume-" + jid
				if focusedJobToggleRef.Current == jobToggleID {
					focusedJobTogglePresent = true
				}
				jBtns = append(jBtns, m.Box(m.Props{
					Key:            "lm-job-btn-toggle",
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { focusedJobToggleRef.Current = jobToggleID },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						if focusedJobToggleRef.Current == jobToggleID {
							focusedJobToggleRef.Current = ""
						}
					},
				}, uiBtnLoading(jobToggleID, "Resume", m.ButtonSolid, m.RolePrimary, jobToggleBusy, jobToggleBusy, func() {
					runLocalAction(resumeKey, "Resume job", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Resume(ctx, &llamacppv1.ResumeRequest{Id: jid})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Resumed job."), nil
					})
				})))
			}
			if len(jBtns) > 0 {
				jRows = append(jRows, m.HStack(jBtns...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter)).Key("lm-job-actions"))
				jobH++
			}
			if len(jobItems) > 0 {
				jobItems = append(jobItems, m.Divider().Key("lm-job-div-"+jobKey))
				estLeftH++
			}
			estLeftH += jobH
			jobItems = append(jobItems, m.VStack(jRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("lm-job-"+jobKey))
		}
		leftNodes = append(leftNodes, keyedNode("lm-sec-jobs", editorialSection(L,
			microLabel(th, fmt.Sprintf("Jobs (%d)", len(jobs))),
			m.VStack(jobItems...).Gap(0).Style(m.NewStyle().WPct(100)),
		)))
		estLeftH++
	}

	// Discovered local servers and borderless inline Add Server row.
	{
		leftNodes = append(leftNodes, m.Divider().Key("lm-div-servers"))
		estLeftH++
		scanAction := uiBtnLoading("lm-scan-servers", "Scan", m.ButtonText, m.RoleDefault, serversLoading, serversLoading, explicitScanServers)
		totalServers := len(servers) + len(customServers)
		srvHeading := "Servers"
		if totalServers > 0 {
			srvHeading = fmt.Sprintf("Servers (%d)", totalServers)
		}
		srvHeaderRow := m.HStack(
			microLabel(th, srvHeading),
			scanAction,
		).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter))
		var srvSection []m.Node
		estLeftH += 2

		if serversErr != "" {
			errSt := m.NewStyle().WPct(100)
			if totalServers > 0 {
				errSt = errSt.PadTRBL(0, 0, 1, 0)
				estLeftH++
			}
			srvSection = append(srvSection, m.Box(m.Props{Key: "lm-srv-err", Style: errSt},
				m.Text(serversErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
			))
			estLeftH += estimateWrappedLines(leftTextW, serversErr)
		}
		if totalServers == 0 && !serversLoading && serversErr == "" {
			srvEmptyMsg := "None detected"
			if connecting {
				srvEmptyMsg = "Connecting…"
			} else if offline {
				srvEmptyMsg = "Not connected to server."
			}
			srvSection = append(srvSection, keyedNode("lm-srv-body", m.Text(srvEmptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))))
			estLeftH += estimateWrappedLines(leftTextW, srvEmptyMsg)
		} else if totalServers > 0 {
			srvRows := make([]m.Node, 0, totalServers*2)
			usedSrvKeys := make(map[string]int, totalServers)
			uniqueSrvKey := func(base string) string {
				n := usedSrvKeys[base]
				usedSrvKeys[base] = n + 1
				if n == 0 {
					return base
				}
				return fmt.Sprintf("%s-%d", base, n)
			}
			for _, sv := range servers {
				srv := sv
				port := srv.GetPort()
				addr := cmp.Or(state.CleanText(srv.GetAddress()), fmt.Sprintf("http://127.0.0.1:%d", port))
				meta := fmt.Sprintf("%d models", len(srv.GetModels()))
				if srv.GetKeyed() {
					meta = "API key required"
				} else if len(srv.GetLoaded()) > 0 {
					meta += fmt.Sprintf(" · %d loaded", len(srv.GetLoaded()))
				}
				var rightAct m.Node
				if srv.GetProvider() != "" {
					rightAct = statusTag(th, "Added", th.Success)
				} else {
					if focusedDiscoveredSrvPort != 0 && focusedDiscoveredSrvPort == port {
						focusedDiscoveredSrvPresent = true
					}
					addKey := fmt.Sprintf("addsrv-%d", port)
					rightAct = m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { addDiscoveredSrvFocusedRef.Current.Store(port) },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							addDiscoveredSrvFocusedRef.Current.CompareAndSwap(port, 0)
						},
					}, uiBtnLoading(fmt.Sprintf("lm-add-srv-%d", port), "Add", m.ButtonFlat, m.RolePrimary, isBusy(addKey), isBusy(addKey), func() {
						reqProfile := p.profile
						reqSwitchSeq := link.ProfileSwitchSeq
						runLocalAction(addKey, "Add local server", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.AddServer(ctx, &llamacppv1.AddServerRequest{Port: port})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), fmt.Sprintf("Added server on port %d.", port)), nil
						}, localActionOpts{
							resyncServers: true,
							onSuccess: func(gen uint64) {
								if !mountedRef.Current.Load() ||
									localGenRef.Current.Load() != gen ||
									curProfileRef.Current.Load() != reqProfile ||
									curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
									p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
									return
								}
								if !p.app.CheckProfileSeq(reqSwitchSeq) {
									markServersResync(gen, reqProfile, reqSwitchSeq)
									return
								}
								loadServersIfGen(gen)
							},
						})
					}))
				}
				rowKey := uniqueSrvKey("lm-srv-port-" + strconv.Itoa(int(port)))
				if len(srvRows) > 0 {
					srvRows = append(srvRows, m.Divider().Key("lm-srv-div-"+rowKey))
					estLeftH++
				}
				srvRows = append(srvRows, m.Box(m.Props{Key: rowKey, Style: m.NewStyle().WPct(100)},
					m.HStack(
						m.VStack(
							m.Text(addr, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
							m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).MinW(0).Truncate()),
						).Gap(0).Style(m.NewStyle().Grow(1).MinW(0)),
						rightAct,
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				))
				estLeftH += 2
			}
			for _, cpr := range customServers {
				title := cmp.Or(state.CleanText(cpr.GetDisplayName()), cpr.GetName())
				addr := strings.TrimSpace(cpr.GetBaseUrl())
				meta := addr + " · Providers"
				tagLabel, tagColor := "Added", th.Success
				if cpr.GetDisabled() {
					tagLabel, tagColor = "Disabled", th.FGSecondary
				} else if !cpr.GetReady() {
					tagLabel, tagColor = "Needs setup", th.Warning
				}
				rowKey := uniqueSrvKey("lm-custom-srv-" + cpr.GetName())
				if len(srvRows) > 0 {
					srvRows = append(srvRows, m.Divider().Key("lm-srv-div-"+rowKey))
					estLeftH++
				}
				srvRows = append(srvRows, m.Box(m.Props{Key: rowKey, Style: m.NewStyle().WPct(100)},
					m.HStack(
						m.VStack(
							m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
							m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).MinW(0).Truncate()),
						).Gap(0).Style(m.NewStyle().Grow(1).MinW(0)),
						statusTag(th, tagLabel, tagColor),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				))
				estLeftH += 2
			}
			srvSection = append(srvSection, m.VStack(srvRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("lm-srv-body"))
		}
		addSrvRow := m.Box(
			m.Props{Key: "lm-srv-add", Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.HStack(
				m.Box(m.Props{
					Style: m.NewStyle().Grow(1).MinW(0),
					OnFocusCapture: func(ev *m.FocusEvent) {
						clearUnrelatedPendingFocus(ev)
						addSrvFocusedRef.Current = true
						setAddSrvFocused(true)
						initFocusStageRef.Current = 2
					},
					OnBlurCapture: func(*m.FocusEvent) {
						setAddSrvFocused(false)
						if anyUIModalOpen() {
							return
						}
						addSrvFocusedRef.Current = false
					},
				}, m.Input(m.InputProps{
					ID:          "lm-add-server-input",
					Value:       &addServerInput,
					Placeholder: "Port (8080) or remote URL…",
					Rounded:     m.RadiusNone,
					OnChange:    setAddServerInput,
					OnSubmit: func(string) {
						if !addingServer {
							submitAddServer()
						}
					},
					OnKeyDown: func(ev *m.KeyEvent) {
						if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
							ev.StopPropagation()
							ev.PreventDefault()
							if addServerInput != "" {
								setAddServerInput("")
								return
							}
							if !sideBySide {
								addSrvFocusedRef.Current = false
								if openNarrowModelsRef.Current != nil {
									openNarrowModelsRef.Current()
								}
								return
							}
							if appHandle.SetFocus != nil {
								if overview != nil && !engineBusy {
									appHandle.SetFocus("lm-engine-action")
								} else {
									appHandle.SetFocus("lm-scan-servers")
								}
							}
						}
					},
					Style: formInputStyle(th).WPct(100),
				})),
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { addSrvBtnFocusedRef.Current.Store(true) },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						addSrvBtnFocusedRef.Current.Store(false)
					},
				}, uiBtnLoading("lm-add-server-btn", "Add", m.ButtonFlat, m.RolePrimary, strings.TrimSpace(addServerInput) == "" || addingServer, addingServer, func() {
					submitAddServer()
				})),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)
		srvSection = append(srvSection, addSrvRow)
		estLeftH += 2
		leftNodes = append(leftNodes, keyedNode("lm-sec-servers", editorialSection(L,
			srvHeaderRow,
			m.VStack(srvSection...).Gap(0).Style(m.NewStyle().WPct(100)),
		)))
	}
	estLeftH += max(0, len(leftNodes)-1) * L.GapBlock
	leftScrolls := estLeftH > availH

	// Determine effective right-pane tab (default to catalog when no models are downloaded yet).
	effRightTab := rightTab
	if effRightTab == "" {
		if len(downloaded) > 0 {
			effRightTab = "downloaded"
		} else {
			effRightTab = "catalog"
		}
	}
	prevRightTabRef := m.UseRef(c, effRightTab)
	modelsVisible := sideBySide || narrowPane != "server"
	serverVisible := sideBySide || narrowPane == "server"
	showDlFilter := len(downloaded) > 0 || dlFilter != ""
	showCatFilter := len(catalog) > 0 || catFilter != ""

	// Reset input and action focus refs when pane switches, tab changes, or empty lists unmount controls.
	m.UseEffect(c, func() m.Cleanup {
		if anyModalOpen || anyUIModalOpen() {
			return nil
		}
		if !serverVisible {
			addSrvFocusedRef.Current = false
			setAddSrvFocused(false)
			addSrvBtnFocusedRef.Current.Store(false)
			addDiscoveredSrvFocusedRef.Current.Store(0)
			focusedRetryBackendRef.Current = ""
			focusedJobToggleRef.Current = ""
			engineActionFocusedRef.Current = false
			retryOvFocusedRef.Current = false
		}
		if !modelsVisible {
			syncCatFocusedRef.Current = false
		}
		if sideBySide || narrowPane == "server" {
			narrowModelsRefreshFocusedRef.Current = false
		}
		if !(modelsVisible && effRightTab == "downloaded") {
			focusedDlUseRef.Current = ""
			focusedDlChooseRef.Current = ""
			focusedDlLoadRef.Current = ""
			focusedDlCheckRef.Current = ""
			focusedDlClearRef.Current = ""
			focusedDlDelRef.Current.Store("")
		}
		if !(modelsVisible && effRightTab == "downloaded" && len(downloaded) == 0) {
			emptyDlActionFocusedRef.Current = false
			emptyInstallFocusedRef.Current = false
		}
		if !(modelsVisible && effRightTab == "downloaded" && showDlFilter) {
			dlFilterFocusedRef.Current = false
			setDlFilterFocused(false)
		}
		if !(modelsVisible && effRightTab == "catalog") {
			focusedCatUseRef.Current = ""
			focusedCatActRef.Current = ""
			focusedCatClearRef.Current = ""
			catRetryFocusedRef.Current = false
			catSyncEmptyFocusedRef.Current = false
		}
		if !(modelsVisible && effRightTab == "catalog" && showCatFilter) {
			catFilterFocusedRef.Current = false
			setCatFilterFocused(false)
		}
		if !(modelsVisible && effRightTab == "search") {
			hfQueryFocusedRef.Current = false
			setHfQueryFocused(false)
			hfSearchBtnFocusedRef.Current.Store(false)
			hfClearFocusedRef.Current.Store(false)
			focusedHFBtnRef.Current.Store("")
		}
		return nil
	}, anyModalOpen, sideBySide, narrowPane, effRightTab, showDlFilter, showCatFilter, len(downloaded) == 0)

	onSubContextRef := m.UseRef(c, p.onSubContext)
	onSubContextRef.Current = p.onSubContext
	localSubCtx := "local:dl"
	switch {
	case (modelsVisible && effRightTab == "downloaded" && showDlFilter && dlFilterFocused) ||
		(modelsVisible && effRightTab == "catalog" && showCatFilter && catFilterFocused) ||
		(serverVisible && addSrvFocused):
		localSubCtx = "local:filter"
	case !sideBySide && narrowPane == "server":
		localSubCtx = "local:server"
	case effRightTab == "search" && hfQueryFocused && strings.TrimSpace(hfQuery) != "":
		localSubCtx = "local:hf:input"
	case effRightTab == "search" && hfQueryFocused:
		localSubCtx = "local:hf:focused"
	case effRightTab == "search" || (len(catalog) == 0 && catFilter == "" && len(downloaded) == 0 && dlFilter == ""):
		localSubCtx = "local:hf"
	case effRightTab == "catalog":
		localSubCtx = "local:cat"
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if onSubContextRef.Current != nil {
			onSubContextRef.Current(localSubCtx)
		}
		return nil
	}, localSubCtx, p.onSubContext != nil)

	catalogTabLabel := fmt.Sprintf("Catalog (%d)", len(catalog))
	if (catalogLoading || connecting) && len(catalog) == 0 {
		catalogTabLabel = "Catalog"
	}
	rightTabs := m.HStack(
		flushTabBtn("lm-tab-dl", fmt.Sprintf("Downloaded (%d)", len(downloaded)), effRightTab == "downloaded", false, func() {
			markPaneFocus()
			initFocusStageRef.Current = 2
			pendingFocusRef.Current.Clear()
			setRightTab("downloaded")
		}),
		flushTabBtn("lm-tab-cat", catalogTabLabel, effRightTab == "catalog", false, func() {
			markPaneFocus()
			initFocusStageRef.Current = 2
			pendingFocusRef.Current.Clear()
			setRightTab("catalog")
		}),
		flushTabBtn("lm-tab-hf", "Hugging Face", effRightTab == "search", false, func() {
			markPaneFocus()
			initFocusStageRef.Current = 2
			pendingFocusRef.Current.Clear()
			setRightTab("search")
		}),
	).Gap(L.GapCol).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())

	syncCatVisible := modelsVisible && effRightTab == "catalog" && (len(catalog) > 0 || (!catalogLoading && !connecting))
	var rightHeaderAction m.Node
	if syncCatVisible {
		syncLabel := "Sync Catalog"
		if rightPaneW < 72 {
			syncLabel = "Sync"
		}
		rightHeaderAction = m.Box(m.Props{
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { syncCatFocusedRef.Current = true },
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				syncCatFocusedRef.Current = false
			},
		}, uiBtnLoading("lm-sync-cat", syncLabel, m.ButtonText, m.RoleDefault, catalogLoading, catalogLoading, func() {
			if p.app.Client() != nil && len(catalog) == 0 {
				syncCatFocusedRef.Current = false
			}
			refreshCatalogFromHF(false, "lm-sync-cat")
		}))
	}

	// Route '/' to the inline filter on Downloaded or Catalog, jumping to Hugging Face search
	// only when Catalog is empty/syncing and Downloaded is empty, and step back from narrow Server on Esc.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyModalOpen || anyUIModalOpen() || ev.DefaultPrevented() || ev.PropagationStopped() {
			return
		}
		syncTopBarFocus(false)
		initFocusStageRef.Current = 2
		if confirmDel != nil || addSrvFocusedRef.Current || dlFilterFocusedRef.Current || catFilterFocusedRef.Current || hfQueryFocusedRef.Current {
			return
		}
		if paneFocusedRef.Current.Load() && !sideBySide && narrowPane == "server" && ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if openNarrowModelsRef.Current != nil {
				openNarrowModelsRef.Current()
			}
			return
		}
		if ev.Matches("/") && appHandle.SetFocus != nil {
			ev.StopPropagation()
			ev.PreventDefault()
			focusModelsTarget := func(targetID string) {
				if !sideBySide && narrowPane != "models" {
					pendingFocusRef.Current.Set(targetID, "", "lm-pane-models")
					appHandle.SetFocus("lm-pane-models")
					setNarrowPane("models")
					return
				}
				appHandle.SetFocus(targetID)
			}
			parkModelsTabID := func(tabID string) string {
				if !sideBySide {
					return "lm-pane-models"
				}
				return tabID
			}
			switch effRightTab {
			case "downloaded":
				if len(downloaded) > 0 || dlFilter != "" {
					focusModelsTarget("lm-dl-filter")
				} else if len(catalog) > 0 || catFilter != "" {
					parkID := parkModelsTabID("lm-tab-cat")
					pendingFocusRef.Current.Set("lm-cat-filter", "", parkID)
					appHandle.SetFocus(parkID)
					setRightTab("catalog")
					if !sideBySide {
						setNarrowPane("models")
					}
				} else {
					appHandle.SetFocus(parkModelsTabID("lm-tab-hf"))
					pendingSearchFocusRef.Current = true
					setRightTab("search")
					if !sideBySide {
						setNarrowPane("models")
					}
				}
			case "catalog":
				if len(catalog) > 0 || catFilter != "" {
					focusModelsTarget("lm-cat-filter")
				} else if len(downloaded) > 0 || dlFilter != "" {
					parkID := parkModelsTabID("lm-tab-dl")
					pendingFocusRef.Current.Set("lm-dl-filter", "", parkID)
					appHandle.SetFocus(parkID)
					setRightTab("downloaded")
					if !sideBySide {
						setNarrowPane("models")
					}
				} else {
					appHandle.SetFocus(parkModelsTabID("lm-tab-hf"))
					pendingSearchFocusRef.Current = true
					setRightTab("search")
					if !sideBySide {
						setNarrowPane("models")
					}
				}
			default:
				focusModelsTarget("lm-hf-query")
			}
		}
	})

	// Build right column: Downloaded models, Catalog models, or Hugging Face GGUF search.
	var pinnedRightFilter m.Node
	var rightNodes []m.Node
	rightBotPad := max(1, L.PaneY)
	estRightH := paneTopPad + rightBotPad
	rightCardW := max(16, rightTextW-L.CardX*2-2)
	estimateBtnRows := func(gapX, gapY int, widths ...int) int {
		if len(widths) == 0 {
			return 0
		}
		rows, lineW := 1, 0
		for _, w := range widths {
			if lineW > 0 && lineW+gapX+w > rightCardW {
				rows++
				lineW = w
			} else {
				if lineW > 0 {
					lineW += gapX
				}
				lineW += w
			}
		}
		return rows + max(0, rows-1)*gapY
	}
	primaryID := overview.GetPrimary()
	firstDlFocusID := ""
	firstCatUseID := ""
	dlUseHandoffTarget := ""
	dlChooseHandoffTarget := ""
	dlLoadHandoffTarget := ""
	focusedDlDel := focusedDlDelRef.Current.Load()
	focusedDlDelPresent := false
	focusedDlUsePresent := false
	focusedDlChoosePresent := false
	focusedDlLoadPresent := false
	focusedDlCheckPresent := false
	focusedDlClearPresent := false
	focusedCatUsePresent := false
	focusedCatActPresent := false
	focusedCatClearPresent := false
	catRetryPresent := false
	catSyncEmptyPresent := false
	catUseHandoffTarget := ""
	catActHandoffTarget := ""
	hfClearVisible := false
	hfSearchBtnHardDisabled := strings.TrimSpace(hfQuery) == "" && !hfSearching
	focusedHFBtn := focusedHFBtnRef.Current.Load()
	focusedHFBtnPresent := false

	switch effRightTab {
	case "downloaded":
		if showDlFilter {
			dlControls := []m.Node{
				m.Box(m.Props{
					Style: m.NewStyle().Grow(1).MinW(0),
					OnFocusCapture: func(ev *m.FocusEvent) {
						clearUnrelatedPendingFocus(ev)
						dlFilterFocusedRef.Current = true
						setDlFilterFocused(true)
						initFocusStageRef.Current = 2
					},
					OnBlurCapture: func(*m.FocusEvent) {
						setDlFilterFocused(false)
						if anyUIModalOpen() {
							return
						}
						dlFilterFocusedRef.Current = false
					},
				}, m.Input(m.InputProps{
					ID:          "lm-dl-filter",
					Value:       &dlFilter,
					Placeholder: "Filter downloaded models…",
					Rounded:     m.RadiusNone,
					OnChange:    setDlFilter,
					OnSubmit: func(string) {
						if firstDlFocusID != "" && appHandle.SetFocus != nil {
							appHandle.SetFocus(firstDlFocusID)
						}
					},
					OnKeyDown: func(ev *m.KeyEvent) {
						if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
							ev.StopPropagation()
							ev.PreventDefault()
							if dlFilter != "" {
								if len(downloaded) == 0 {
									pendingFocusRef.Current.Set("lm-empty-browse", "lm-dl-filter", "lm-tab-dl")
									if appHandle.SetFocus != nil {
										appHandle.SetFocus("lm-tab-dl")
									}
								}
								setDlFilter("")
							} else if firstDlFocusID != "" && appHandle.SetFocus != nil {
								appHandle.SetFocus(firstDlFocusID)
							} else if appHandle.SetFocus != nil {
								appHandle.SetFocus("lm-tab-dl")
							}
						}
					},
					Style: formInputStyle(th).WPct(100),
				})),
			}
			if dlFilter != "" {
				if focusedDlClearRef.Current == "lm-dl-clear" {
					focusedDlClearPresent = true
				}
				dlControls = append(dlControls, m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { focusedDlClearRef.Current = "lm-dl-clear" },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						if focusedDlClearRef.Current == "lm-dl-clear" {
							focusedDlClearRef.Current = ""
						}
					},
				}, uiBtn("lm-dl-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
					focusedDlClearRef.Current = ""
					if len(downloaded) > 0 {
						setDlFilter("")
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-dl-filter")
						}
					} else {
						pendingFocusRef.Current.Set("lm-empty-browse", "lm-dl-clear", "lm-tab-dl")
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-tab-dl")
						}
						setDlFilter("")
					}
				})))
			}
			pinnedRightFilter = m.HStack(dlControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		}
		if len(downloaded) == 0 {
			emptyHint := "Browse the catalog or search Hugging Face to add a model."
			if overview != nil && overview.GetEngine() == "" {
				emptyHint = "Install the engine or pick a catalog model to begin."
			}
			ctaBtns := []m.Node{
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { emptyDlActionFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						emptyDlActionFocusedRef.Current = false
					},
				}, uiBtn("lm-empty-browse", "Browse Catalog", m.ButtonSolid, m.RolePrimary, false, func() {
					emptyDlActionFocusedRef.Current = false
					pendingFocusRef.Current.Set("__lm-cat-auto__", "lm-empty-browse", "lm-tab-cat")
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("lm-tab-cat")
					}
					setRightTab("catalog")
				})),
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { emptyDlActionFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						emptyDlActionFocusedRef.Current = false
					},
				}, uiBtn("lm-empty-search", "Search Hugging Face →", m.ButtonFlat, m.RoleDefault, false, func() {
					emptyDlActionFocusedRef.Current = false
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("lm-tab-hf")
					}
					setRightTab("search")
				})),
			}
			ctaWidths := []int{m.StringWidth("Browse Catalog") + 4, m.StringWidth("Search Hugging Face →") + 4}
			if overview != nil && overview.GetEngine() == "" {
				ctaBtns = append(ctaBtns, m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { emptyInstallFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						emptyInstallFocusedRef.Current = false
					},
				}, uiBtnLoading("lm-empty-install", "Install Engine", m.ButtonText, m.RolePrimary, engineBusy, isBusy("install"), func() {
					runLocalAction("install", "Install engine", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Install(ctx, &llamacppv1.InstallRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Started llama.cpp engine install."), nil
					})
				})))
				instW := m.StringWidth("Install Engine")
				if isBusy("install") {
					instW += 2
				}
				ctaWidths = append(ctaWidths, instW)
			}
			rightNodes = append(rightNodes, m.VStack(
				m.Text("No downloaded models", m.NewStyle().FGColor(th.FGHighlightStrong).Bold()),
				m.Text(emptyHint, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)}, wrapActionRow(L, ctaBtns...)),
			).Gap(0).Style(m.NewStyle().WPct(100)))
			estRightH += 2 + estimateWrappedLines(rightTextW, emptyHint) + estimateBtnRows(L.GapInline, L.GapWrapY, ctaWidths...)
		} else {
			dq := strings.ToLower(strings.TrimSpace(dlFilter))
			dlCards := make([]m.Node, 0, len(downloaded))
			for _, dm := range downloaded {
				mdl := dm
				mid := mdl.GetId()
				title := cmp.Or(state.CleanText(mdl.GetName()), mid)
				if dq != "" {
					hay := strings.ToLower(title + " " + mid + " " + mdl.GetQuant() + " " + mdl.GetProblem())
					if !strings.Contains(hay, dq) {
						continue
					}
				}
				if focusedDlDel == mid {
					focusedDlDelPresent = true
				}
				if focusedDlUseRef.Current == mid {
					focusedDlUsePresent = true
				}
				if focusedDlChooseRef.Current == mid {
					focusedDlChoosePresent = true
				}
				if focusedDlLoadRef.Current == mid {
					focusedDlLoadPresent = true
				}
				if focusedDlCheckRef.Current == mid {
					focusedDlCheckPresent = true
				}
				useKey := "use-" + mid
				isPrimary := primaryID != "" && primaryID == mid
				ld := loadedByID[mid]
				useHardDisabled := isPrimary && ld != nil && !isBusy(useKey)
				useDisabled := (isPrimary && ld != nil) || isBusy(useKey)
				if modelsVisible && focusedDlUseRef.Current == mid && useHardDisabled {
					if ld != nil {
						dlUseHandoffTarget = "lm-load-toggle-" + mid
					} else {
						dlUseHandoffTarget = "lm-check-" + mid
					}
				}
				if firstDlFocusID == "" {
					if !useDisabled {
						firstDlFocusID = "lm-use-" + mid
					} else if ld != nil {
						firstDlFocusID = "lm-load-toggle-" + mid
					} else {
						firstDlFocusID = "lm-check-" + mid
					}
				}

				hdrParts := []m.Node{
					m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
				}
				if isPrimary {
					hdrParts = append(hdrParts, statusTag(th, "Default", th.Success))
				}
				if ld != nil {
					if ld.GetStatus() == "loading" {
						hdrParts = append(hdrParts, statusDot(th, "●", fmt.Sprintf("Loading %d%%", ld.GetPercent()), th.Primary, th.Primary, m.Color{}))
					} else {
						hdrParts = append(hdrParts, statusDot(th, "●", "Loaded", th.Success, th.Success, m.Color{}))
					}
				}
				if mdl.GetProblem() != "" {
					hdrParts = append(hdrParts, statusTag(th, "Issue", th.Error))
				}

				var metaParts []string
				if q := state.CleanText(mdl.GetQuant()); q != "" {
					metaParts = append(metaParts, q)
				}
				if mdl.GetSize() > 0 {
					metaParts = append(metaParts, localFormatBytes(mdl.GetSize()))
				}
				if mdl.GetReach() > 0 {
					metaParts = append(metaParts, localFormatContext(mdl.GetReach()))
				}
				if mdl.GetTools() {
					metaParts = append(metaParts, "Tools")
				}
				if mdl.GetThinks() {
					metaParts = append(metaParts, "Reasoning")
				}
				if mdl.GetSees() {
					metaParts = append(metaParts, "Vision")
				}

				cardRows := []m.Node{
					m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()).Key("lm-dl-hdr"),
				}
				cardH := 3
				if len(metaParts) > 0 {
					metaLine := strings.Join(metaParts, " · ")
					cardRows = append(cardRows, m.Text(metaLine, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("lm-dl-meta"))
					cardH += estimateWrappedLines(rightCardW, metaLine)
				}
				if prob := cleanLocalGuidance(mdl.GetProblem()); prob != "" {
					cardRows = append(cardRows, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key("lm-dl-prob"))
					cardH += estimateWrappedLines(rightCardW, prob)
				}

				chooseKey := "choose-" + mid
				unloadKey := "unload-" + mid
				loadKey := "load-" + mid
				checkKey := "check-" + mid
				delKey := "del-" + mid
				var actBtns []m.Node
				textBtnW := func(lbl string, busy bool) int {
					w := m.StringWidth(lbl)
					if busy {
						w += 2
					}
					return w
				}
				useW := m.StringWidth("Use") + 4
				if isBusy(useKey) {
					useW += 2
				}
				actWidths := []int{useW, textBtnW("Set default", isBusy(chooseKey))}
				chooseHardDisabled := isPrimary && !isBusy(chooseKey)
				if modelsVisible && focusedDlChooseRef.Current == mid && chooseHardDisabled {
					dlChooseHandoffTarget = "lm-check-" + mid
				}
				actBtns = append(actBtns,
					m.Box(m.Props{
						Key:            "lm-dl-btn-use",
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedDlUseRef.Current = mid },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedDlUseRef.Current == mid {
								focusedDlUseRef.Current = ""
							}
						},
					}, uiBtnLoading("lm-use-"+mid, "Use", m.ButtonFlat, m.RolePrimary, useDisabled, isBusy(useKey), func() {
						runLocalAction(useKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Use(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Preparing "+title+" as default model."), nil
						})
					})),
					m.Box(m.Props{
						Key:            "lm-dl-btn-choose",
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedDlChooseRef.Current = mid },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedDlChooseRef.Current == mid {
								focusedDlChooseRef.Current = ""
							}
						},
					}, uiBtnLoading("lm-choose-"+mid, "Set default", m.ButtonText, m.RoleDefault, isPrimary || isBusy(chooseKey), isBusy(chooseKey), func() {
						runLocalAction(chooseKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Choose(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Set "+title+" as default."), nil
						})
					})),
				)
				loadBusy := isBusy(loadKey) || isBusy(unloadKey)
				loadHardDisabled := ld == nil && mdl.GetProblem() != "" && !loadBusy
				if modelsVisible && focusedDlLoadRef.Current == mid && loadHardDisabled {
					dlLoadHandoffTarget = "lm-check-" + mid
				}
				var loadToggleBtn m.Node
				if ld != nil {
					actWidths = append(actWidths, textBtnW("Unload", loadBusy))
					loadToggleBtn = uiBtnLoading("lm-load-toggle-"+mid, "Unload", m.ButtonText, m.RoleWarning, loadBusy, loadBusy, func() {
						runLocalAction(unloadKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Unload(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Unloaded "+title+"."), nil
						})
					})
				} else {
					actWidths = append(actWidths, textBtnW("Load", loadBusy))
					loadToggleBtn = uiBtnLoading("lm-load-toggle-"+mid, "Load", m.ButtonText, m.RoleDefault, mdl.GetProblem() != "" || loadBusy, loadBusy, func() {
						runLocalAction(loadKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Load(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Loading "+title+"."), nil
						})
					})
				}
				actBtns = append(actBtns, m.Box(m.Props{
					Key:            "lm-dl-btn-load",
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { focusedDlLoadRef.Current = mid },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						if focusedDlLoadRef.Current == mid {
							focusedDlLoadRef.Current = ""
						}
					},
				}, loadToggleBtn))
				actWidths = append(actWidths, textBtnW("Verify", isBusy(checkKey)), textBtnW("Delete", isBusy(delKey)))
				actBtns = append(actBtns,
					m.Box(m.Props{
						Key:            "lm-dl-btn-check",
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedDlCheckRef.Current = mid },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedDlCheckRef.Current == mid {
								focusedDlCheckRef.Current = ""
							}
						},
					}, uiBtnLoading("lm-check-"+mid, "Verify", m.ButtonText, m.RoleDefault, isBusy(checkKey), isBusy(checkKey), func() {
						runLocalAction(checkKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Check(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Verifying "+title+" checksums."), nil
						})
					})),
					m.Box(m.Props{
						Key:            "lm-dl-btn-del",
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedDlDelRef.Current.Store(mid) },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedDlDelRef.Current.ClearIf(mid) {
								pendingFocusRef.Current.ClearIf("__lm-dl-after-del__")
							}
						},
					}, uiBtnLoading("lm-del-"+mid, "Delete", m.ButtonText, m.RoleDanger, isBusy(delKey), isBusy(delKey), func() {
						if anyModalOpen || anyUIModalOpen() {
							return
						}
						setConfirmDel(&confirmAction{
							Title:   "Delete local model",
							Message: fmt.Sprintf("Unload and delete %s (%s) from disk?", title, localFormatBytes(mdl.GetSize())),
							Confirm: "Delete files",
							Role:    m.RoleDanger,
							Run: func() {
								reqProfile := p.profile
								reqSwitchSeq := link.ProfileSwitchSeq
								tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
								if !mountedRef.Current.Load() ||
									curProfileRef.Current.Load() != reqProfile ||
									curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
									!tokOK || tokSeq != reqSwitchSeq ||
									p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
									return
								}
								if rightTab == "" {
									setRightTab("downloaded")
								}
								runLocalAction(delKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
									res, err := svc.Delete(ctx, &llamacppv1.ModelRequest{Model: mid})
									if err != nil {
										return "", err
									}
									return cmp.Or(res.GetSaid(), "Deleted "+title+"."), nil
								}, localActionOpts{
									resyncCatalog: true,
									onSuccess: func(gen uint64) {
										delSameScope := func() bool {
											return mountedRef.Current.Load() &&
												localGenRef.Current.Load() == gen &&
												curProfileRef.Current.Load() == reqProfile &&
												curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
												p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
										}
										delStillCurrent := func() bool {
											return delSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
										}
										delStable := func() bool {
											return delSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
										}
										if !delStillCurrent() {
											if delSameScope() {
												markCatalogResync(gen, reqProfile, reqSwitchSeq)
											}
											return
										}
										if delStable() && focusedDlDelRef.Current.Load() == mid {
											deletingMidRef.Current.Store(mid)
											pendingFocusRef.Current.Set("__lm-dl-after-del__", "lm-del-"+mid, "")
											if !delStable() || focusedDlDelRef.Current.Load() != mid {
												deletingMidRef.Current.ClearIf(mid)
												pendingFocusRef.Current.ClearIf("__lm-dl-after-del__")
												if !delStillCurrent() {
													if delSameScope() {
														markCatalogResync(gen, reqProfile, reqSwitchSeq)
													}
													return
												}
											} else {
												bumpFocusTick(func(n uint64) uint64 {
													if !delStable() {
														deletingMidRef.Current.ClearIf(mid)
														pendingFocusRef.Current.ClearIf("__lm-dl-after-del__")
														return n
													}
													return n + 1
												})
											}
										}
										if !delStillCurrent() {
											if delSameScope() {
												markCatalogResync(gen, reqProfile, reqSwitchSeq)
											}
											return
										}
										nextReq := lmPendingCatalogRefresh{
											seq:       pendingCatalogRefreshSeqRef.Current.Add(1),
											gen:       gen,
											profile:   reqProfile,
											switchSeq: reqSwitchSeq,
										}
										updatePendingCatalogRefresh(func(prev lmPendingCatalogRefresh) lmPendingCatalogRefresh {
											if !delSameScope() {
												return prev
											}
											return nextReq
										})
									},
								})
							},
						})
					})),
				)
				cardRows = append(cardRows, m.HStack(actBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapTextBtn, L.GapWrapY).WrapItems().Align(m.AlignCenter)).Key("lm-dl-actions"))
				cardH += estimateBtnRows(L.GapTextBtn, L.GapWrapY, actWidths...)
				estRightH += cardH
				dlCards = append(dlCards, m.Box(m.Props{Key: "lm-dl-" + mid, Style: m.NewStyle().WPct(100)}, cardBox(L, th, true, cardRows...)))
			}
			if len(dlCards) > 0 {
				estRightH += max(0, len(dlCards)-1) * L.GapBlock
				rightNodes = append(rightNodes, m.VStack(dlCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
			} else {
				if focusedDlClearRef.Current == "lm-dl-clear-empty" {
					focusedDlClearPresent = true
				}
				msg := fmt.Sprintf("No downloaded models match %q.", strings.TrimSpace(dlFilter))
				rightNodes = append(rightNodes, m.HStack(
					m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedDlClearRef.Current = "lm-dl-clear-empty" },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedDlClearRef.Current == "lm-dl-clear-empty" {
								focusedDlClearRef.Current = ""
							}
						},
					}, uiBtn("lm-dl-clear-empty", "Clear", m.ButtonFlat, m.RoleDefault, false, func() {
						focusedDlClearRef.Current = ""
						setDlFilter("")
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-dl-filter")
						}
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				estRightH += max(1, estimateWrappedLines(max(16, rightTextW-m.StringWidth("Clear")-4-L.GapInline), msg))
			}
		}

	case "catalog":
		if showCatFilter {
			catControls := []m.Node{
				m.Box(m.Props{
					Style: m.NewStyle().Grow(1).MinW(0),
					OnFocusCapture: func(ev *m.FocusEvent) {
						clearUnrelatedPendingFocus(ev)
						catFilterFocusedRef.Current = true
						setCatFilterFocused(true)
						initFocusStageRef.Current = 2
					},
					OnBlurCapture: func(*m.FocusEvent) {
						setCatFilterFocused(false)
						if anyUIModalOpen() {
							return
						}
						catFilterFocusedRef.Current = false
					},
				}, m.Input(m.InputProps{
					ID:          "lm-cat-filter",
					Value:       &catFilter,
					Placeholder: "Filter catalog models…",
					Rounded:     m.RadiusNone,
					OnChange:    setCatFilter,
					OnSubmit: func(string) {
						if firstCatUseID != "" && appHandle.SetFocus != nil {
							appHandle.SetFocus(firstCatUseID)
						}
					},
					OnKeyDown: func(ev *m.KeyEvent) {
						if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
							ev.StopPropagation()
							ev.PreventDefault()
							if catFilter != "" {
								if len(catalog) == 0 {
									pendingFocusRef.Current.Set("lm-tab-cat", "lm-cat-filter", "lm-tab-cat")
									if appHandle.SetFocus != nil {
										appHandle.SetFocus("lm-tab-cat")
									}
								}
								setCatFilter("")
							} else if firstCatUseID != "" && appHandle.SetFocus != nil {
								appHandle.SetFocus(firstCatUseID)
							} else if appHandle.SetFocus != nil {
								appHandle.SetFocus("lm-tab-cat")
							}
						}
					},
					Style: formInputStyle(th).WPct(100),
				})),
			}
			if catFilter != "" {
				if focusedCatClearRef.Current == "lm-cat-clear" {
					focusedCatClearPresent = true
				}
				catControls = append(catControls, m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { focusedCatClearRef.Current = "lm-cat-clear" },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						if focusedCatClearRef.Current == "lm-cat-clear" {
							focusedCatClearRef.Current = ""
						}
					},
				}, uiBtn("lm-cat-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
					focusedCatClearRef.Current = ""
					if len(catalog) > 0 {
						setCatFilter("")
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-cat-filter")
						}
					} else {
						pendingFocusRef.Current.Set("lm-tab-cat", "lm-cat-clear", "lm-tab-cat")
						if appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-tab-cat")
						}
						setCatFilter("")
					}
				})))
			}
			pinnedRightFilter = m.HStack(catControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		}
		if overview != nil && len(downloaded) == 0 && len(catalog) > 0 {
			intro := "No local models yet. Pick a model below."
			rightNodes = append(rightNodes, m.Text(intro, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("lm-cat-intro"))
			estRightH += estimateWrappedLines(rightTextW, intro)
		}

		if connecting && len(catalog) == 0 {
			rightNodes = append(rightNodes, m.Spinner(m.SpinnerProps{Label: "Connecting to server…", Role: m.RolePrimary}).Key("lm-cat-loading"))
			estRightH++
		} else if !offline && catalogLoading && len(catalog) == 0 {
			syncNote := "First sync queries Hugging Face."
			rightNodes = append(rightNodes, m.VStack(
				m.Spinner(m.SpinnerProps{Label: "Syncing catalog…", Role: m.RolePrimary}),
				m.Text(syncNote, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				m.Box(m.Props{
					Style:          m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0),
					OnFocusCapture: func(*m.FocusEvent) { catLoadingSearchFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						catLoadingSearchFocusedRef.Current = false
					},
				},
					m.HStack(
						uiBtn("lm-cat-loading-search", "Search Hugging Face →", m.ButtonFlat, m.RoleDefault, false, func() {
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("lm-tab-hf")
							}
							setRightTab("search")
						}),
					).Style(m.NewStyle().Align(m.AlignCenter)),
				),
			).Gap(0).Style(m.NewStyle().WPct(100)).Key("lm-cat-loading"))
			estRightH += 3 + estimateWrappedLines(rightTextW, syncNote)
		} else if offline && len(catalog) == 0 {
			offMsg := "Not connected to server."
			rightNodes = append(rightNodes, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("lm-cat-offline"))
			estRightH += estimateWrappedLines(rightTextW, offMsg)
		} else if catalogErr != "" && len(catalog) == 0 {
			catRetryPresent = true
			rightNodes = append(rightNodes, m.HStack(
				m.Text("Catalog error: "+catalogErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { catRetryFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						catRetryFocusedRef.Current = false
					},
				}, uiBtn("lm-cat-retry", "Retry", m.ButtonFlat, m.RolePrimary, false, func() {
					if p.app.Client() != nil {
						catRetryFocusedRef.Current = false
					}
					refreshCatalogFromHF(true, "lm-cat-retry")
				})),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("lm-cat-err"))
			estRightH += max(1, estimateWrappedLines(max(16, rightTextW-m.StringWidth("Retry")-4-L.GapInline), "Catalog error: "+catalogErr))
		} else {
			if catalogErr != "" {
				catRetryPresent = true
				rightNodes = append(rightNodes, m.HStack(
					m.Text("Catalog sync error: "+catalogErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { catRetryFocusedRef.Current = true },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							catRetryFocusedRef.Current = false
						},
					}, uiBtn("lm-cat-retry", "Retry", m.ButtonFlat, m.RolePrimary, false, func() {
						if p.app.Client() != nil {
							catRetryFocusedRef.Current = false
						}
						refreshCatalogFromHF(true, "lm-cat-retry")
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("lm-cat-err"))
				estRightH += max(1, estimateWrappedLines(max(16, rightTextW-m.StringWidth("Retry")-4-L.GapInline), "Catalog sync error: "+catalogErr))
			}
			q := strings.ToLower(strings.TrimSpace(catFilter))
			var catCards []m.Node
			usedCatKeys := make(map[string]bool, len(catalog))
			for i, f := range catalog {
				fit := f
				fid := fit.GetId()
				catKey := fid
				if catKey == "" {
					catKey = strconv.Itoa(i)
				}
				if usedCatKeys[catKey] {
					for suffix := 1; ; suffix++ {
						cand := fmt.Sprintf("%s-%d", catKey, suffix)
						if !usedCatKeys[cand] {
							catKey = cand
							break
						}
					}
				}
				usedCatKeys[catKey] = true
				fname := cmp.Or(state.CleanText(fit.GetName()), fid)
				if q != "" {
					hay := strings.ToLower(fname + " " + fid + " " + fit.GetQuant() + " " + fit.GetWhy() + " " + fit.GetDescription())
					if !strings.Contains(hay, q) {
						continue
					}
				}
				titleNode := m.Text(fname, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate())
				var badges []m.Node
				var badgeWidths []int
				if fit.GetRecommended() {
					badges = append(badges, statusTag(th, "Recommended", th.Primary))
					badgeWidths = append(badgeWidths, m.StringWidth("Recommended"))
				}
				if fit.GetDownloaded() != "" {
					badges = append(badges, statusTag(th, "Downloaded", th.Success))
					badgeWidths = append(badgeWidths, m.StringWidth("Downloaded"))
				}
				switch {
				case !fit.GetFits():
					badges = append(badges, statusTag(th, "Too large", th.Error))
					badgeWidths = append(badgeWidths, m.StringWidth("Too large"))
				case fit.GetSpilled():
					badges = append(badges, statusTag(th, "Partial GPU", th.Warning))
					badgeWidths = append(badgeWidths, m.StringWidth("Partial GPU"))
				default:
					badges = append(badges, statusTag(th, "Fits", th.Success))
					badgeWidths = append(badgeWidths, m.StringWidth("Fits"))
				}
				stackBadges := rightCardW < 68 || (len(badges) > 1 && rightCardW < 76)
				hdr := []m.Node{titleNode}
				if !stackBadges {
					hdr = append(hdr, badges...)
				}

				var meta []string
				if fit.GetQuant() != "" {
					meta = append(meta, fit.GetQuant())
				}
				if fit.GetSize() > 0 {
					meta = append(meta, localFormatBytes(fit.GetSize()))
				}
				if fit.GetWindow() > 0 {
					meta = append(meta, localFormatContext(fit.GetWindow()))
				}
				if fit.GetSpeed() > 0 {
					meta = append(meta, fmt.Sprintf("%.1f tok/s", fit.GetSpeed()))
				}
				if fit.GetSees() {
					meta = append(meta, "Vision")
				}

				useVar := m.ButtonFlat
				if fit.GetRecommended() {
					useVar = m.ButtonSolid
				}
				dlID := fit.GetDownloaded()
				useTarget := cmp.Or(dlID, fid)
				useKey := "use-" + useTarget
				pullKey := "pull-" + fid
				catUseID := "lm-cat-use-" + catKey
				catActID := "lm-cat-act-" + catKey
				if focusedCatUseRef.Current == catUseID {
					focusedCatUsePresent = true
				}
				if focusedCatActRef.Current == catActID {
					focusedCatActPresent = true
				}
				catUseHardDisabled := dlID != "" && dlID == primaryID && loadedByID[dlID] != nil && !isBusy(useKey)
				catUseDisabled := (dlID != "" && dlID == primaryID && loadedByID[dlID] != nil) || isBusy(useKey)
				if modelsVisible && focusedCatUseRef.Current == catUseID && catUseHardDisabled {
					if showCatFilter {
						catUseHandoffTarget = "lm-cat-filter"
					} else {
						catUseHandoffTarget = "lm-tab-cat"
					}
				}
				if firstCatUseID == "" && !catUseDisabled {
					firstCatUseID = catUseID
				}
				var btns []m.Node
				if dlID == "" {
					btns = append(btns, m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedCatActRef.Current = catActID },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedCatActRef.Current == catActID {
								focusedCatActRef.Current = ""
							}
						},
					}, uiBtnLoading(catActID, "Download", m.ButtonText, m.RoleDefault, isBusy(pullKey), isBusy(pullKey), func() {
						runLocalAction(pullKey, fname, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Download(ctx, &llamacppv1.DownloadRequest{Entry: fid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Downloading "+fname+"."), nil
						})
					})))
				} else {
					chooseKey := "choose-" + dlID
					catActHardDisabled := dlID == primaryID && !isBusy(chooseKey)
					if modelsVisible && focusedCatActRef.Current == catActID && catActHardDisabled {
						switch {
						case !catUseDisabled:
							catActHandoffTarget = catUseID
						case showCatFilter:
							catActHandoffTarget = "lm-cat-filter"
						default:
							catActHandoffTarget = "lm-tab-cat"
						}
					}
					btns = append(btns, m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedCatActRef.Current = catActID },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedCatActRef.Current == catActID {
								focusedCatActRef.Current = ""
							}
						},
					}, uiBtnLoading(catActID, "Set default", m.ButtonText, m.RoleDefault, dlID == primaryID || isBusy(chooseKey), isBusy(chooseKey), func() {
						runLocalAction(chooseKey, fname, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Choose(ctx, &llamacppv1.ModelRequest{Model: dlID})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Selected "+fname+" as default."), nil
						})
					})))
				}
				btns = append(btns, m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { focusedCatUseRef.Current = catUseID },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						if focusedCatUseRef.Current == catUseID {
							focusedCatUseRef.Current = ""
						}
					},
				}, uiBtnLoading(catUseID, "Use", useVar, m.RolePrimary, catUseDisabled, isBusy(useKey), func() {
					runLocalAction(useKey, fname, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Use(ctx, &llamacppv1.ModelRequest{Model: useTarget})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Preparing "+fname+"."), nil
					})
				})))

				cardLines := []m.Node{
					m.HStack(
						m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
						m.HStack(btns...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
				}
				cardH := 3
				if stackBadges && len(badges) > 0 {
					cardLines = append(cardLines, m.HStack(badges...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)))
					cardH += estimateBtnRows(L.GapInline, 0, badgeWidths...)
				}
				if len(meta) > 0 {
					cardLines = append(cardLines, m.Text(strings.Join(meta, " · "), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()))
					cardH++
				}
				var fitNote string
				if !fit.GetFits() {
					fitNote = cmp.Or(cleanLocalGuidance(fit.GetWhy()), cleanLocalGuidance(fit.GetReason()))
				} else if fit.GetRecommended() {
					fitNote = cleanLocalGuidance(fit.GetReason())
				} else if len(meta) == 0 {
					fitNote = cmp.Or(cleanLocalGuidance(fit.GetWhy()), cleanLocalGuidance(fit.GetDescription()))
				}
				if fitNote != "" {
					noteColor := th.FGSecondary
					if !fit.GetFits() {
						noteColor = th.Warning
					}
					cardLines = append(cardLines, m.Text(fitNote, m.NewStyle().FGColor(noteColor).WrapMode(m.WrapWord)))
					cardH += estimateWrappedLines(rightCardW, fitNote)
				}

				estRightH += cardH
				catCards = append(catCards, m.Box(m.Props{Key: "lm-cat-" + catKey, Style: m.NewStyle().WPct(100)}, cardBox(L, th, true, cardLines...)))
			}
			if len(catCards) > 0 {
				estRightH += max(0, len(catCards)-1) * L.GapBlock
				rightNodes = append(rightNodes, m.VStack(catCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)).Key("lm-cat-list"))
			} else if q != "" {
				if focusedCatClearRef.Current == "lm-cat-clear-empty" {
					focusedCatClearPresent = true
				}
				msg := fmt.Sprintf("No models match %q.", strings.TrimSpace(catFilter))
				rightNodes = append(rightNodes, m.HStack(
					m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { focusedCatClearRef.Current = "lm-cat-clear-empty" },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							if focusedCatClearRef.Current == "lm-cat-clear-empty" {
								focusedCatClearRef.Current = ""
							}
						},
					}, uiBtn("lm-cat-clear-empty", "Clear", m.ButtonFlat, m.RoleDefault, false, func() {
						focusedCatClearRef.Current = ""
						if len(catalog) > 0 {
							setCatFilter("")
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("lm-cat-filter")
							}
						} else {
							pendingFocusRef.Current.Set("lm-tab-cat", "lm-cat-clear-empty", "lm-tab-cat")
							if appHandle.SetFocus != nil {
								appHandle.SetFocus("lm-tab-cat")
							}
							setCatFilter("")
						}
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("lm-cat-empty-match"))
				estRightH += max(1, estimateWrappedLines(max(16, rightTextW-m.StringWidth("Clear")-4-L.GapInline), msg))
			} else {
				catSyncEmptyPresent = true
				msg := "No catalog entries."
				rightNodes = append(rightNodes, m.HStack(
					m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { catSyncEmptyFocusedRef.Current = true },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							catSyncEmptyFocusedRef.Current = false
						},
					}, uiBtn("lm-cat-sync-empty", "Sync Catalog", m.ButtonFlat, m.RolePrimary, false, func() {
						if p.app.Client() != nil {
							catSyncEmptyFocusedRef.Current = false
						}
						refreshCatalogFromHF(false, "lm-cat-sync-empty")
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("lm-cat-empty"))
				estRightH++
			}
		}

	case "search":
		clearHFSearch := func() {
			hfSeqRef.Current.Add(1)
			cancelHFSearch()
			setHfQuery("")
			updateHFState(func(localHFState) localHFState { return localHFState{} })
		}
		hfControls := []m.Node{
			m.Box(m.Props{
				Key:   "lm-hf-query-wrap",
				Style: m.NewStyle().Grow(1).MinW(0),
				OnFocusCapture: func(ev *m.FocusEvent) {
					clearUnrelatedPendingFocus(ev)
					hfQueryFocusedRef.Current = true
					setHfQueryFocused(true)
					initFocusStageRef.Current = 2
				},
				OnBlurCapture: func(*m.FocusEvent) {
					setHfQueryFocused(false)
					if anyUIModalOpen() {
						return
					}
					hfQueryFocusedRef.Current = false
				},
			}, m.Input(m.InputProps{
				ID:          "lm-hf-query",
				Value:       &hfQuery,
				Placeholder: "Search Hugging Face GGUF…",
				Rounded:     m.RadiusNone,
				OnChange:    setHfQuery,
				OnSubmit:    func(string) { runHFSearch() },
				OnKeyDown: func(ev *m.KeyEvent) {
					if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
						ev.StopPropagation()
						ev.PreventDefault()
						if hfQuery != "" || hfSearchedQuery != "" || hfErr != "" || hfSearching {
							clearHFSearch()
						} else if appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-tab-hf")
						}
					}
				},
				Style: formInputStyle(th).WPct(100),
			})),
		}
		hfClearVisible = hfQuery != "" || hfSearchedQuery != "" || hfErr != "" || hfSearching
		if hfClearVisible {
			hfControls = append(hfControls, m.Box(m.Props{
				Key:            "lm-hf-clear-wrap",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { hfClearFocusedRef.Current.Store(true) },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					hfClearFocusedRef.Current.Store(false)
				},
			}, uiBtn("lm-hf-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
				hfClearFocusedRef.Current.Store(false)
				clearHFSearch()
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("lm-hf-query")
				}
			})))
		}
		hfControls = append(hfControls, m.Box(m.Props{
			Key:            "lm-hf-search-wrap",
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { hfSearchBtnFocusedRef.Current.Store(true) },
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				hfSearchBtnFocusedRef.Current.Store(false)
			},
		}, uiBtnLoading("lm-hf-search-btn", "Search", m.ButtonSolid, m.RolePrimary, strings.TrimSpace(hfQuery) == "" || hfSearching, hfSearching, runHFSearch)))
		pinnedRightFilter = m.HStack(hfControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))

		if hfErr != "" {
			rightNodes = append(rightNodes, m.Text(hfErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estRightH += estimateWrappedLines(rightTextW, hfErr)
		} else if hfSearching && len(hfRepos) == 0 {
			rightNodes = append(rightNodes, m.Spinner(m.SpinnerProps{Label: "Searching Hugging Face…", Role: m.RolePrimary}))
			estRightH++
		} else if len(hfRepos) == 0 {
			if hfSearchedQuery != "" {
				emptyMsg := fmt.Sprintf("No GGUF models found for %q.", hfSearchedQuery)
				rightNodes = append(rightNodes, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				estRightH += estimateWrappedLines(rightTextW, emptyMsg)
			} else {
				emptyTitle := "Search Hugging Face for GGUF models."
				emptyHint := `Try "qwen", "llama", "gemma", or "deepseek" and press Enter.`
				rightNodes = append(rightNodes, m.VStack(
					m.Text(emptyTitle, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
					m.Text(emptyHint, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				).Gap(0).Style(m.NewStyle().WPct(100)))
				estRightH += estimateWrappedLines(rightTextW, emptyTitle) + estimateWrappedLines(rightTextW, emptyHint)
			}
		} else {
			hfCards := make([]m.Node, 0, len(hfRepos))
			for i, rp := range hfRepos {
				repo := rp
				rid := repo.GetId()
				hdr := []m.Node{
					m.Text(rid, m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()),
				}
				if repo.GetGated() {
					hdr = append(hdr, statusTag(th, "Gated", th.Warning))
				}
				meta := fmt.Sprintf("%s downloads · %s likes", localFormatCount(repo.GetDownloads()), localFormatCount(repo.GetLikes()))
				pullKey := "pull-" + rid
				useKey := "use-" + rid
				pullID := fmt.Sprintf("lm-hf-pull-%d", i)
				useID := fmt.Sprintf("lm-hf-use-%d", i)
				if focusedHFBtn == pullID || focusedHFBtn == useID {
					focusedHFBtnPresent = true
				}
				hfCards = append(hfCards, m.Box(m.Props{Key: fmt.Sprintf("lm-hf-%d-%s", i, rid), Style: m.NewStyle().WPct(100)}, cardBox(L, th, true,
					m.HStack(
						m.VStack(
							m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()),
							m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()),
						).Gap(0).Style(m.NewStyle().Grow(1).MinW(0)),
						m.HStack(
							m.Box(m.Props{
								Style:          m.NewStyle().Fixed(),
								OnFocusCapture: func(*m.FocusEvent) { focusedHFBtnRef.Current.Store(pullID) },
								OnBlurCapture: func(*m.FocusEvent) {
									if anyUIModalOpen() {
										return
									}
									focusedHFBtnRef.Current.ClearIf(pullID)
								},
							}, uiBtnLoading(pullID, "Download", m.ButtonText, m.RoleDefault, isBusy(pullKey), isBusy(pullKey), func() {
								runLocalAction(pullKey, rid, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
									res, err := svc.Download(ctx, &llamacppv1.DownloadRequest{Repo: rid})
									if err != nil {
										return "", err
									}
									return cmp.Or(res.GetJob().GetTitle(), "Downloading "+rid+"."), nil
								})
							})),
							m.Box(m.Props{
								Style:          m.NewStyle().Fixed(),
								OnFocusCapture: func(*m.FocusEvent) { focusedHFBtnRef.Current.Store(useID) },
								OnBlurCapture: func(*m.FocusEvent) {
									if anyUIModalOpen() {
										return
									}
									focusedHFBtnRef.Current.ClearIf(useID)
								},
							}, uiBtnLoading(useID, "Use", m.ButtonFlat, m.RolePrimary, isBusy(useKey), isBusy(useKey), func() {
								runLocalAction(useKey, rid, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
									res, err := svc.Use(ctx, &llamacppv1.ModelRequest{Model: rid})
									if err != nil {
										return "", err
									}
									return cmp.Or(res.GetJob().GetTitle(), "Preparing "+rid+"."), nil
								})
							})),
						).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
					).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				)))
				estRightH += 4
			}
			estRightH += max(0, len(hfCards)-1) * L.GapBlock
			rightNodes = append(rightNodes, m.VStack(hfCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
		}
	}
	rightScrollAvailH := availH
	if sideBySide && pinnedRightFilter != nil {
		rightScrollAvailH = max(4, availH-(paneTopPad+2))
		estRightH = max(0, estRightH-paneTopPad)
	}
	estRightH += max(0, len(rightNodes)-1) * L.GapBlock
	rightScrolls := estRightH > rightScrollAvailH
	narrowTabsTopPad := 0
	modelsPinnedH := narrowTabsTopPad + 2
	narrowContentTopPad := 1
	if pinnedRightFilter != nil {
		modelsPinnedH = narrowTabsTopPad + 5
		narrowContentTopPad = 0
	}
	narrowModelsAvailH := max(4, availH-modelsPinnedH)
	narrowRightBodyH := max(0, estRightH-paneTopPad) + narrowContentTopPad
	narrowModelsScrolls := narrowRightBodyH > narrowModelsAvailH

	// Focus a visible primary control on mount so keyboard focus is always clear and Enter activates immediately.
	// Do not finalize stage-2 focus on Install Engine while Catalog is still syncing on mount.
	catalogSyncing := modelsVisible && effRightTab == "catalog" && !connecting && !offline && catalogLoading && len(catalog) == 0
	var strongFocusTarget, fallbackFocusTarget string
	switch {
	case modelsVisible && effRightTab == "search":
		strongFocusTarget = "lm-hf-query"
	case modelsVisible && effRightTab == "catalog" && firstCatUseID != "":
		strongFocusTarget = firstCatUseID
	case modelsVisible && effRightTab == "downloaded" && firstDlFocusID != "":
		strongFocusTarget = firstDlFocusID
	case !catalogSyncing && serverVisible && overview != nil && !engineBusy:
		strongFocusTarget = "lm-engine-action"
	}
	if strongFocusTarget == "" {
		switch {
		case catalogSyncing:
			fallbackFocusTarget = "lm-cat-loading-search"
		case modelsVisible && effRightTab == "catalog" && !connecting && !offline && catalogErr != "":
			fallbackFocusTarget = "lm-cat-retry"
		case modelsVisible && effRightTab == "catalog" && !connecting && !offline && !catalogLoading && len(catalog) == 0 && catFilter == "":
			fallbackFocusTarget = "lm-cat-sync-empty"
		case modelsVisible && effRightTab == "downloaded" && len(downloaded) == 0:
			fallbackFocusTarget = "lm-empty-browse"
		}
	}
	modelsPaneFocusID := func() string {
		switch effRightTab {
		case "search":
			return "lm-hf-query"
		case "catalog":
			if firstCatUseID != "" {
				return firstCatUseID
			}
			if len(catalog) > 0 || catFilter != "" {
				return "lm-cat-filter"
			}
			if connecting {
				return "lm-tab-cat"
			}
			if catalogLoading {
				return "lm-cat-loading-search"
			}
			if offline {
				return "lm-tab-cat"
			}
			if catalogErr != "" {
				return "lm-cat-retry"
			}
			return "lm-cat-sync-empty"
		default:
			if firstDlFocusID != "" {
				return firstDlFocusID
			}
			if len(downloaded) > 0 || dlFilter != "" {
				return "lm-dl-filter"
			}
			return "lm-empty-browse"
		}
	}
	openNarrowServer := func() {
		markPaneFocus()
		initFocusStageRef.Current = 2
		target := serverPaneFocusID()
		if narrowPane == "server" {
			pendingFocusRef.Current.Clear()
			if appHandle.SetFocus != nil {
				appHandle.SetFocus(target)
			}
			return
		}
		if overview == nil && overviewLoading {
			target = "lm-engine-action"
		}
		pendingFocusRef.Current.Set(target, "lm-pane-server", "lm-pane-server")
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("lm-pane-server")
		}
		setNarrowPane("server")
	}
	markCatTargetFocused := func(target string) {
		switch target {
		case "lm-cat-loading-search":
			catLoadingSearchFocusedRef.Current = true
		case "lm-cat-retry":
			catRetryFocusedRef.Current = true
		case "lm-cat-sync-empty":
			catSyncEmptyFocusedRef.Current = true
		}
	}
	openNarrowModels := func() {
		markPaneFocus()
		initFocusStageRef.Current = 2
		if narrowPane != "server" {
			target := modelsPaneFocusID()
			pendingFocusRef.Current.Clear()
			if appHandle.SetFocus != nil {
				markCatTargetFocused(target)
				appHandle.SetFocus(target)
			}
			return
		}
		pendingFocusRef.Current.Set("__lm-models-auto__", "lm-pane-models", "lm-pane-models")
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("lm-pane-models")
		}
		setNarrowPane("models")
	}
	openNarrowModelsRef.Current = openNarrowModels

	// Hand off focus before focus repair whenever a focused action button or filter becomes hard-disabled
	// or unmounts (Add server, Use, Load, Verify, Delete row, Set default, Catalog row, empty filter,
	// job Pause/Resume, overview/backend/catalog Retry, empty catalog Sync, empty-state Install Engine,
	// catalog sync completion, or automatic catalog/downloaded tab switch).
	engineActionHandoff := serverVisible && engineActionFocusedRef.Current && overview == nil
	retryOvHandoff := serverVisible && retryOvFocusedRef.Current && !retryOvVisible
	retryBackendHandoff := serverVisible && focusedRetryBackendRef.Current != "" && !focusedRetryBackendPresent
	jobToggleHandoff := serverVisible && focusedJobToggleRef.Current != "" && !focusedJobTogglePresent
	addSrvBtnHandoff := serverVisible && addSrvBtnFocusedRef.Current.Load() && strings.TrimSpace(addServerInput) == "" && !addingServer
	addDiscoveredSrvHandoff := serverVisible && focusedDiscoveredSrvPort != 0 && !focusedDiscoveredSrvPresent
	dlRowUnmountHandoff := modelsVisible && effRightTab == "downloaded" &&
		((focusedDlDel != "" && !focusedDlDelPresent) ||
			(focusedDlUseRef.Current != "" && !focusedDlUsePresent) ||
			(focusedDlChooseRef.Current != "" && !focusedDlChoosePresent) ||
			(focusedDlLoadRef.Current != "" && !focusedDlLoadPresent) ||
			(focusedDlCheckRef.Current != "" && !focusedDlCheckPresent))
	dlFilterUnmountHandoff := modelsVisible && effRightTab == "downloaded" && !showDlFilter && dlFilterFocusedRef.Current
	dlClearUnmountHandoff := modelsVisible && effRightTab == "downloaded" && focusedDlClearRef.Current != "" && !focusedDlClearPresent
	catRowUnmountHandoff := modelsVisible && effRightTab == "catalog" &&
		((focusedCatUseRef.Current != "" && !focusedCatUsePresent) ||
			(focusedCatActRef.Current != "" && !focusedCatActPresent))
	catFilterUnmountHandoff := modelsVisible && effRightTab == "catalog" && !showCatFilter && catFilterFocusedRef.Current
	catClearUnmountHandoff := modelsVisible && effRightTab == "catalog" && focusedCatClearRef.Current != "" && !focusedCatClearPresent
	catRetryUnmountHandoff := modelsVisible && effRightTab == "catalog" && catRetryFocusedRef.Current && !catRetryPresent
	catSyncEmptyUnmountHandoff := modelsVisible && effRightTab == "catalog" && catSyncEmptyFocusedRef.Current && !catSyncEmptyPresent
	syncCatUnmountHandoff := modelsVisible && syncCatFocusedRef.Current && !syncCatVisible
	narrowModelsRefreshHandoff := !sideBySide && narrowPane != "server" && syncCatVisible && narrowModelsRefreshFocusedRef.Current
	emptyInstallHandoff := modelsVisible && effRightTab == "downloaded" && len(downloaded) == 0 && (overview == nil || overview.GetEngine() != "" || (engineBusy && !isBusy("install"))) && emptyInstallFocusedRef.Current
	emptyDlActionHandoff := modelsVisible && effRightTab == "downloaded" && len(downloaded) > 0 && (emptyDlActionFocusedRef.Current || emptyInstallFocusedRef.Current)
	hfSearchBtnHandoff := modelsVisible && effRightTab == "search" && hfSearchBtnFocusedRef.Current.Load() && hfSearchBtnHardDisabled
	hfClearUnmountHandoff := modelsVisible && effRightTab == "search" && hfClearFocusedRef.Current.Load() && !hfClearVisible
	hfRowUnmountHandoff := modelsVisible && effRightTab == "search" && focusedHFBtn != "" && !focusedHFBtnPresent
	prevLayoutModalOpenRef := m.UseRef(c, anyModalOpen)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevLayoutModalOpenRef.Current
		prevLayoutModalOpenRef.Current = modalNow
		if modalNow {
			postModalPendingRef.Current = false
			return nil
		}
		layoutChanged := layoutMode != prevLayoutModeRef.Current
		prevLayoutModeRef.Current = layoutMode
		if isNavRailFocused() {
			postModalPendingRef.Current = false
			syncTopBarFocus(wasModalOpen)
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		preservePostModal := (wasModalOpen || postModalPendingRef.Current) && !isNavRailFocused() && (pendingFocusRef.Current.Target() != "" || (layoutChanged && paneFocusedRef.Current.Load()) || modelsPaneFocusedRef.Current.Load())
		if !preservePostModal {
			syncTopBarFocus(wasModalOpen)
			if !wasModalOpen && topBarFocused.Load() {
				return nil
			}
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		claimFocus := func(id string) {
			if wasModalOpen {
				pendingFocusRef.Current.Set(id, "", "")
				postModalPendingRef.Current = true
				markPaneFocus()
				return
			}
			appHandle.SetFocus(id)
		}
		if !serverVisible {
			engineActionFocusedRef.Current = false
		}
		if !modelsVisible {
			syncCatFocusedRef.Current = false
		}
		if sideBySide || narrowPane == "server" {
			narrowModelsRefreshFocusedRef.Current = false
		}
		wasCatalogSyncing := prevCatalogSyncingRef.Current
		prevCatalogSyncingRef.Current = catalogSyncing
		wasCatLoadingFocused := catLoadingSearchFocusedRef.Current
		if !catalogSyncing {
			catLoadingSearchFocusedRef.Current = false
		}
		if layoutChanged && paneFocusedRef.Current.Load() && pendingFocusRef.Current.Target() == "" {
			if narrowPane == "server" {
				target := serverPaneFocusID()
				if addSrvFocusedRef.Current {
					target = "lm-add-server-input"
				}
				if target != "lm-engine-action" {
					engineActionFocusedRef.Current = false
				}
				initFocusStageRef.Current = 2
				claimFocus(target)
				return nil
			}
			target := modelsPaneFocusID()
			if effRightTab == "downloaded" && dlFilterFocusedRef.Current && showDlFilter {
				target = "lm-dl-filter"
			} else if effRightTab == "catalog" && catFilterFocusedRef.Current && showCatFilter {
				target = "lm-cat-filter"
			}
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			markCatTargetFocused(target)
			claimFocus(target)
			return nil
		}
		if engineActionHandoff {
			engineActionFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if overviewLoading && overviewErr == "" {
					parkID := "lm-refresh"
					if !sideBySide {
						parkID = "lm-pane-server"
					}
					pendingFocusRef.Current.Set("lm-engine-action", "", parkID)
					if wasModalOpen {
						postModalPendingRef.Current = true
						markPaneFocus()
					} else {
						appHandle.SetFocus(parkID)
					}
				} else {
					claimFocus(serverPaneFocusID())
				}
				return nil
			}
		}
		if retryOvHandoff {
			retryOvFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(serverPaneFocusID())
				return nil
			}
		}
		if retryBackendHandoff {
			focusedRetryBackendRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(serverPaneFocusID())
				return nil
			}
		}
		if jobToggleHandoff {
			focusedJobToggleRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(serverPaneFocusID())
				return nil
			}
		}
		if addSrvBtnHandoff {
			addSrvBtnFocusedRef.Current.Store(false)
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-add-server-input")
				return nil
			}
		}
		if addDiscoveredSrvHandoff {
			addDiscoveredSrvFocusedRef.Current.Store(0)
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-scan-servers")
				return nil
			}
		}
		if dlRowUnmountHandoff {
			focusedDlDelRef.Current.Store("")
			focusedDlUseRef.Current = ""
			focusedDlChooseRef.Current = ""
			focusedDlLoadRef.Current = ""
			focusedDlCheckRef.Current = ""
			deletingMidRef.Current.Store("")
			if pt := pendingFocusRef.Current.Target(); pt == "" || pt == "__lm-dl-after-del__" {
				pendingFocusRef.Current.ClearIf("__lm-dl-after-del__")
				if len(downloaded) > 0 {
					claimFocus("lm-dl-filter")
				} else {
					if dlFilter != "" {
						setDlFilter("")
					}
					claimFocus("lm-empty-browse")
				}
				return nil
			}
		}
		if dlFilterUnmountHandoff {
			dlFilterFocusedRef.Current = false
			setDlFilterFocused(false)
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(modelsPaneFocusID())
				return nil
			}
		}
		if dlClearUnmountHandoff {
			focusedDlClearRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				if showDlFilter {
					claimFocus("lm-dl-filter")
				} else {
					claimFocus(modelsPaneFocusID())
				}
				return nil
			}
		}
		if dlUseHandoffTarget != "" {
			focusedDlUseRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(dlUseHandoffTarget)
				return nil
			}
		}
		if dlChooseHandoffTarget != "" {
			focusedDlChooseRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(dlChooseHandoffTarget)
				return nil
			}
		}
		if dlLoadHandoffTarget != "" {
			focusedDlLoadRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(dlLoadHandoffTarget)
				return nil
			}
		}
		if catRowUnmountHandoff {
			focusedCatUseRef.Current = ""
			focusedCatActRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				if showCatFilter {
					claimFocus("lm-cat-filter")
				} else {
					claimFocus("lm-tab-cat")
				}
				return nil
			}
		}
		if catFilterUnmountHandoff {
			catFilterFocusedRef.Current = false
			setCatFilterFocused(false)
			if pendingFocusRef.Current.Target() == "" {
				target := modelsPaneFocusID()
				markCatTargetFocused(target)
				claimFocus(target)
				return nil
			}
		}
		if catClearUnmountHandoff {
			focusedCatClearRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				if showCatFilter {
					claimFocus("lm-cat-filter")
				} else {
					target := modelsPaneFocusID()
					markCatTargetFocused(target)
					claimFocus(target)
				}
				return nil
			}
		}
		if catRetryUnmountHandoff {
			catRetryFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-tab-cat")
				return nil
			}
		}
		if catSyncEmptyUnmountHandoff {
			catSyncEmptyFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-tab-cat")
				return nil
			}
		}
		if syncCatUnmountHandoff {
			syncCatFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if effRightTab != "catalog" {
					prevRightTabRef.Current = effRightTab
					initFocusStageRef.Current = 2
					target := modelsPaneFocusID()
					markCatTargetFocused(target)
					claimFocus(target)
				} else {
					claimFocus("lm-tab-cat")
				}
				return nil
			}
		}
		if narrowModelsRefreshHandoff {
			narrowModelsRefreshFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				prevRightTabRef.Current = effRightTab
				initFocusStageRef.Current = 2
				if !catalogLoading {
					claimFocus("lm-sync-cat")
				} else {
					claimFocus("lm-tab-cat")
				}
				return nil
			}
		}
		if catUseHandoffTarget != "" {
			focusedCatUseRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(catUseHandoffTarget)
				return nil
			}
		}
		if catActHandoffTarget != "" {
			focusedCatActRef.Current = ""
			if pendingFocusRef.Current.Target() == "" {
				claimFocus(catActHandoffTarget)
				return nil
			}
		}
		if emptyInstallHandoff {
			emptyInstallFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-empty-browse")
				return nil
			}
		}
		if emptyDlActionHandoff {
			emptyDlActionFocusedRef.Current = false
			emptyInstallFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				initFocusStageRef.Current = 2
				claimFocus(modelsPaneFocusID())
				return nil
			}
		}
		if hfSearchBtnHandoff {
			hfSearchBtnFocusedRef.Current.Store(false)
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-hf-query")
				return nil
			}
		}
		if hfClearUnmountHandoff {
			hfClearFocusedRef.Current.Store(false)
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-hf-query")
				return nil
			}
		}
		if hfRowUnmountHandoff {
			focusedHFBtnRef.Current.Store("")
			if pendingFocusRef.Current.Target() == "" {
				claimFocus("lm-hf-query")
				return nil
			}
		}
		if wasCatalogSyncing && !catalogSyncing && wasCatLoadingFocused && modelsVisible && effRightTab == "catalog" &&
			pendingFocusRef.Current.Target() == "" &&
			(p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current) {
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			target := modelsPaneFocusID()
			markCatTargetFocused(target)
			claimFocus(target)
			return nil
		}
		if modelsVisible && rightTab == "" && prevRightTabRef.Current == "catalog" && effRightTab == "downloaded" &&
			(modelsPaneFocusedRef.Current.Load() ||
				focusedCatUseRef.Current != "" ||
				focusedCatActRef.Current != "" ||
				focusedCatClearRef.Current != "" ||
				catFilterFocusedRef.Current ||
				catRetryFocusedRef.Current ||
				catSyncEmptyFocusedRef.Current ||
				wasCatLoadingFocused) &&
			pendingFocusRef.Current.Target() == "" &&
			(p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current) {
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			focusedCatUseRef.Current = ""
			focusedCatActRef.Current = ""
			focusedCatClearRef.Current = ""
			catLoadingSearchFocusedRef.Current = false
			catRetryFocusedRef.Current = false
			catSyncEmptyFocusedRef.Current = false
			syncCatFocusedRef.Current = false
			catFilterFocusedRef.Current = false
			setCatFilterFocused(false)
			claimFocus(modelsPaneFocusID())
			return nil
		}
		if modelsVisible && rightTab == "" && prevRightTabRef.Current == "downloaded" && effRightTab == "catalog" &&
			(modelsPaneFocusedRef.Current.Load() ||
				focusedDlDel != "" ||
				focusedDlUseRef.Current != "" ||
				focusedDlChooseRef.Current != "" ||
				focusedDlLoadRef.Current != "" ||
				focusedDlCheckRef.Current != "" ||
				focusedDlClearRef.Current != "" ||
				dlFilterFocusedRef.Current ||
				emptyDlActionFocusedRef.Current ||
				emptyInstallFocusedRef.Current) &&
			pendingFocusRef.Current.Target() == "" &&
			(p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current) {
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			focusedDlDelRef.Current.Store("")
			focusedDlUseRef.Current = ""
			focusedDlChooseRef.Current = ""
			focusedDlLoadRef.Current = ""
			focusedDlCheckRef.Current = ""
			focusedDlClearRef.Current = ""
			deletingMidRef.Current.Store("")
			dlFilterFocusedRef.Current = false
			setDlFilterFocused(false)
			emptyDlActionFocusedRef.Current = false
			emptyInstallFocusedRef.Current = false
			target := modelsPaneFocusID()
			markCatTargetFocused(target)
			claimFocus(target)
			return nil
		}
		if modelsVisible && rightTab == "" && prevRightTabRef.Current == "search" && effRightTab != "search" &&
			(modelsPaneFocusedRef.Current.Load() ||
				hfQueryFocusedRef.Current ||
				hfSearchBtnFocusedRef.Current.Load() ||
				hfClearFocusedRef.Current.Load() ||
				focusedHFBtnRef.Current.Load() != "") &&
			pendingFocusRef.Current.Target() == "" &&
			(p.focusSeq == 0 || p.focusSeq == lastFocusSeqRef.Current) {
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			hfQueryFocusedRef.Current = false
			setHfQueryFocused(false)
			hfSearchBtnFocusedRef.Current.Store(false)
			hfClearFocusedRef.Current.Store(false)
			focusedHFBtnRef.Current.Store("")
			target := modelsPaneFocusID()
			markCatTargetFocused(target)
			claimFocus(target)
			return nil
		}
		if preservePostModal && pendingFocusRef.Current.Target() != "" && topBarFocused.Load() {
			topBarFocused.Store(false)
			lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		}
		return nil
	}, layoutMode, sideBySide, narrowPane, syncCatVisible, narrowModelsRefreshHandoff, engineActionHandoff, retryOvHandoff, focusedRetryBackendRef.Current, retryBackendHandoff, focusedJobToggleRef.Current, jobToggleHandoff, addSrvBtnHandoff, focusedDiscoveredSrvPort, addDiscoveredSrvHandoff, focusedDlDel, focusedDlUseRef.Current, focusedDlChooseRef.Current, focusedDlLoadRef.Current, focusedDlCheckRef.Current, dlRowUnmountHandoff, dlFilterUnmountHandoff, focusedDlClearRef.Current, dlClearUnmountHandoff, showDlFilter, len(downloaded) > 0, dlUseHandoffTarget, dlChooseHandoffTarget, dlLoadHandoffTarget, focusedCatUseRef.Current, focusedCatActRef.Current, catRowUnmountHandoff, catFilterUnmountHandoff, focusedCatClearRef.Current, catClearUnmountHandoff, catRetryUnmountHandoff, catSyncEmptyUnmountHandoff, syncCatUnmountHandoff, showCatFilter, catUseHandoffTarget, catActHandoffTarget, emptyInstallHandoff, emptyDlActionHandoff, hfSearchBtnHandoff, hfClearUnmountHandoff, focusedHFBtn, hfRowUnmountHandoff, catalogSyncing, modelsVisible, rightTab, effRightTab, anyModalOpen, overview != nil, overviewLoading, overviewErr != "", engineBusy, isBusy("install"), firstDlFocusID, firstCatUseID, len(catalog) > 0, dlFilter != "", catFilter != "", connecting, offline, catalogLoading, catalogErr != "", p.focusSeq)

	// Hand off focus before focus repair if a focused conditional ScrollView stops being focusable.
	prevScrollModalOpenRef := m.UseRef(c, anyModalOpen)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevScrollModalOpenRef.Current
		prevScrollModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		wasLeft := prevLeftScrollsRef.Current
		prevLeftScrollsRef.Current = sideBySide && leftScrolls
		wasRight := prevRightScrollsRef.Current
		prevRightScrollsRef.Current = sideBySide && rightScrolls
		wasNarrowServer := prevNarrowServerScrollsRef.Current
		prevNarrowServerScrollsRef.Current = !sideBySide && narrowPane == "server" && leftScrolls
		wasNarrowModels := prevNarrowModelsScrollsRef.Current
		prevNarrowModelsScrollsRef.Current = !sideBySide && narrowPane != "server" && narrowModelsScrolls
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}

		if !sideBySide {
			leftScrollFocusedRef.Current = false
			rightScrollFocusedRef.Current = false
		}
		if sideBySide || narrowPane != "server" {
			narrowServerScrollFocusedRef.Current = false
		}
		if sideBySide || narrowPane == "server" {
			narrowModelsScrollFocusedRef.Current = false
		}

		if sideBySide && wasLeft && !leftScrolls && leftScrollFocusedRef.Current {
			leftScrollFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(serverPaneFocusID())
				}
				return nil
			}
		}
		if sideBySide && wasRight && !rightScrolls && rightScrollFocusedRef.Current {
			rightScrollFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					target := modelsPaneFocusID()
					markCatTargetFocused(target)
					appHandle.SetFocus(target)
				}
				return nil
			}
		}
		if !sideBySide && narrowPane == "server" && wasNarrowServer && !leftScrolls && narrowServerScrollFocusedRef.Current {
			narrowServerScrollFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(serverPaneFocusID())
				}
				return nil
			}
		}
		if !sideBySide && narrowPane != "server" && wasNarrowModels && !narrowModelsScrolls && narrowModelsScrollFocusedRef.Current {
			narrowModelsScrollFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					target := modelsPaneFocusID()
					markCatTargetFocused(target)
					appHandle.SetFocus(target)
				}
				return nil
			}
		}
		if !leftScrolls {
			leftScrollFocusedRef.Current = false
			narrowServerScrollFocusedRef.Current = false
		}
		if !rightScrolls {
			rightScrollFocusedRef.Current = false
		}
		if !narrowModelsScrolls {
			narrowModelsScrollFocusedRef.Current = false
		}
		return nil
	}, sideBySide, narrowPane, leftScrolls, rightScrolls, narrowModelsScrolls, anyModalOpen, overview != nil, engineBusy, effRightTab, firstDlFocusID, firstCatUseID, len(downloaded) > 0, dlFilter != "", len(catalog) > 0, catFilter != "", connecting, offline, catalogLoading, catalogErr != "", p.focusSeq)

	prevUseEffectModalOpenRef := m.UseRef(c, anyModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		modalNow := anyModalOpen || anyUIModalOpen()
		wasModalOpen := prevUseEffectModalOpenRef.Current
		prevUseEffectModalOpenRef.Current = modalNow
		if modalNow {
			postModalPendingRef.Current = false
			return nil
		}
		wasPostModalPending := postModalPendingRef.Current
		postModalPendingRef.Current = false
		enteredEmbedded := p.embedded && !prevLayoutEmbeddedRef.Current
		prevLayoutEmbeddedRef.Current = p.embedded
		if enteredEmbedded {
			initFocusStageRef.Current = 2
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			lastFocusSeqRef.Current = p.focusSeq
			clearModalPreservedFocusRefs()
			topBarFocused.Store(false)
			lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
			initFocusStageRef.Current = 2
			pendingFocusRef.Current.Clear()
			pendingSearchFocusRef.Current = false
			prevRightTabRef.Current = effRightTab
			if appHandle.SetFocus != nil {
				var target string
				if !sideBySide && narrowPane == "server" {
					if overview == nil && overviewLoading {
						pendingFocusRef.Current.Set("lm-engine-action", "", "lm-pane-server")
						appHandle.SetFocus("lm-pane-server")
						return nil
					}
					target = serverPaneFocusID()
				} else {
					target = modelsPaneFocusID()
				}
				markCatTargetFocused(target)
				appHandle.SetFocus(target)
			}
			return nil
		}
		preservePostModal := (wasModalOpen || wasPostModalPending) && pendingFocusRef.Current.Target() != "" && !isNavRailFocused()
		if !preservePostModal {
			syncTopBarFocus(wasModalOpen)
		}
		if appHandle.SetFocus == nil {
			return nil
		}
		if pf := pendingFocusRef.Current.Load(); pf != nil && pf.target != "" {
			target := pf.target
			isServerTarget := target == "lm-engine-action" ||
				target == "lm-add-server-input" || target == "lm-scan-servers" || target == "lm-refresh-sm"
			parkPostModalWait := func() {
				if !preservePostModal {
					return
				}
				parkID := "lm-tab-cat"
				if !sideBySide {
					if narrowPane == "server" {
						parkID = "lm-pane-server"
					} else {
						parkID = "lm-pane-models"
					}
				} else if isServerTarget {
					parkID = "lm-refresh"
				} else if effRightTab == "downloaded" {
					parkID = "lm-tab-dl"
				} else if effRightTab == "search" {
					parkID = "lm-tab-hf"
				}
				pendingFocusRef.Current.Set(target, pf.source, parkID)
				markPaneFocus()
				appHandle.SetFocus(parkID)
			}
			if !sideBySide {
				if isServerTarget && narrowPane != "server" {
					if preservePostModal {
						pendingFocusRef.Current.Set(target, pf.source, "lm-pane-server")
						markPaneFocus()
						initFocusStageRef.Current = 2
						appHandle.SetFocus("lm-pane-server")
						setNarrowPane("server")
					}
					return nil
				}
				if !isServerTarget && narrowPane == "server" {
					if preservePostModal {
						modelsTargetValid := !(((target == "lm-dl-filter" || target == "lm-empty-browse" || target == "__lm-dl-after-del__") && effRightTab != "downloaded") ||
							((target == "lm-cat-filter" || target == "__lm-cat-auto__" || target == "lm-cat-loading-search" || target == "lm-cat-retry" || target == "lm-cat-sync-empty") && effRightTab != "catalog") ||
							(target == "lm-hf-query" && effRightTab != "search"))
						if modelsTargetValid {
							pendingFocusRef.Current.Set(target, pf.source, "lm-pane-models")
							markPaneFocus()
							initFocusStageRef.Current = 2
							appHandle.SetFocus("lm-pane-models")
							setNarrowPane("models")
						} else {
							pendingFocusRef.Current.ClearIf(target)
							if target == "__lm-dl-after-del__" {
								focusedDlDelRef.Current.Store("")
								deletingMidRef.Current.Store("")
							}
							initFocusStageRef.Current = 2
							markPaneFocus()
							if overview == nil && overviewLoading && overviewErr == "" {
								pendingFocusRef.Current.Set("lm-engine-action", "", "lm-pane-server")
								appHandle.SetFocus("lm-pane-server")
							} else {
								appHandle.SetFocus(serverPaneFocusID())
							}
						}
					}
					return nil
				}
			}
			if ((target == "lm-dl-filter" || target == "lm-empty-browse" || target == "__lm-dl-after-del__") && effRightTab != "downloaded") ||
				((target == "lm-cat-filter" || target == "__lm-cat-auto__" || target == "lm-cat-loading-search" || target == "lm-cat-retry" || target == "lm-cat-sync-empty") && effRightTab != "catalog") ||
				(target == "lm-hf-query" && effRightTab != "search") {
				if preservePostModal {
					pendingFocusRef.Current.ClearIf(target)
					if target == "__lm-dl-after-del__" {
						focusedDlDelRef.Current.Store("")
						deletingMidRef.Current.Store("")
					}
					markPaneFocus()
					prevRightTabRef.Current = effRightTab
					initFocusStageRef.Current = 2
					next := modelsPaneFocusID()
					markCatTargetFocused(next)
					appHandle.SetFocus(next)
				}
				return nil
			}
			origTarget := target
			if target == "lm-engine-action" {
				if overview == nil && overviewLoading && overviewErr == "" {
					parkPostModalWait()
					return nil
				}
				target = serverPaneFocusID()
			}
			if target == "__lm-dl-after-del__" {
				if overviewLoading || (deletingMidPresent && overviewErr == "") {
					parkPostModalWait()
					return nil
				}
				if focusedDlDelRef.Current.Load() == "" || (deletingMid != "" && focusedDlDelRef.Current.Load() != deletingMid) {
					pendingFocusRef.Current.ClearIf(origTarget)
					deletingMidRef.Current.ClearIf(deletingMid)
					return nil
				}
				focusedDlDelRef.Current.Store("")
				deletingMidRef.Current.Store("")
				if len(downloaded) > 0 {
					target = "lm-dl-filter"
				} else {
					if dlFilter != "" {
						setDlFilter("")
					}
					target = "lm-empty-browse"
				}
			}
			if target == "lm-dl-filter" && !showDlFilter {
				target = "lm-empty-browse"
			}
			if target == "lm-empty-browse" && len(downloaded) > 0 {
				if overviewLoading || (deletingMidPresent && overviewErr == "") {
					parkPostModalWait()
					return nil
				}
				if showDlFilter {
					target = "lm-dl-filter"
				} else {
					pendingFocusRef.Current.ClearIf(origTarget)
					return nil
				}
			}
			if target == "lm-cat-filter" && !showCatFilter {
				target = "lm-tab-cat"
			}
			if target == "__lm-models-auto__" {
				if effRightTab == "downloaded" && overview == nil && overviewLoading && overviewErr == "" {
					parkPostModalWait()
					return nil
				}
				target = modelsPaneFocusID()
			} else if target == "__lm-cat-auto__" {
				target = modelsPaneFocusID()
			} else if target == "lm-cat-loading-search" && !catalogSyncing {
				target = modelsPaneFocusID()
			} else if target == "lm-cat-retry" && !(catalogErr != "" && len(catalog) == 0 && !catalogLoading && !connecting && !offline) {
				target = modelsPaneFocusID()
			} else if target == "lm-cat-sync-empty" && !(len(catalog) == 0 && catFilter == "" && !connecting && !catalogLoading && !offline && catalogErr == "") {
				target = modelsPaneFocusID()
			}
			pendingFocusRef.Current.ClearIf(origTarget)
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			markCatTargetFocused(target)
			if preservePostModal {
				markPaneFocus()
			}
			appHandle.SetFocus(target)
			return nil
		}
		if modelsVisible && effRightTab == "search" && !topBarFocused.Load() && !isNavRailFocused() && (pendingSearchFocusRef.Current || (prevRightTabRef.Current != "" && prevRightTabRef.Current != "search")) {
			pendingSearchFocusRef.Current = false
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			appHandle.SetFocus("lm-hf-query")
			return nil
		}
		prevRightTabRef.Current = effRightTab
		if initFocusStageRef.Current >= 2 {
			return nil
		}
		if strongFocusTarget != "" {
			initFocusStageRef.Current = 2
			lastFallbackFocusRef.Current = ""
			appHandle.SetFocus(strongFocusTarget)
		} else if fallbackFocusTarget != "" && (initFocusStageRef.Current == 0 || lastFallbackFocusRef.Current != fallbackFocusTarget) {
			initFocusStageRef.Current = 1
			lastFallbackFocusRef.Current = fallbackFocusTarget
			markCatTargetFocused(fallbackFocusTarget)
			appHandle.SetFocus(fallbackFocusTarget)
		}
		return nil
	}, strongFocusTarget, fallbackFocusTarget, rightTab, effRightTab, anyModalOpen, sideBySide, narrowPane, overview != nil, overviewLoading, overviewErr != "", deletingMidPresent, catalogLoading, catalogSyncing, catalogErr != "", connecting, offline, showDlFilter, showCatFilter, len(downloaded), focusTick, p.embedded, p.focusSeq)

	var confirmModal m.Node
	confirmModalScrolls := false
	if confirmDel != nil {
		ca := confirmDel
		confirmW, confirmHint := confirmModalMetrics(L, winW, "Cancel", ca.Confirm)
		confirmInnerW := modalInnerW(confirmW, winW)
		modalBodyH := modalMaxBodyH(winH, false, true)
		estH := estimateWrappedLines(confirmInnerW, ca.Message)
		confirmScrolls := estH > modalBodyH
		confirmModalScrolls = confirmScrolls
		confirmBody := m.Text(ca.Message, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
		if confirmScrolls {
			scrollH := max(1, modalBodyH)
			rightPad := 0
			if scrollH >= 2 {
				rightPad = L.ScrollGap
			}
			confirmBody = m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "lm-confirm-scroll" {
						setConfirmDelScrollFocused(true)
					} else {
						setConfirmDelScrollFocused(false)
					}
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "lm-confirm-scroll" {
						setConfirmDelScrollFocused(false)
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "lm-confirm-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(scrollH).MaxH(scrollH).Fixed(),
			}, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, rightPad, 0, 0)}, confirmBody)))
		}
		if confirmScrolls && confirmDelScrollFocused {
			confirmBtnsW := m.StringWidth("Cancel") + 4 + L.GapInline + m.StringWidth(ca.Confirm) + 4
			confirmHintBudget := confirmInnerW - L.GapCol - confirmBtnsW
			confirmHint = pickFitHint(confirmHintBudget, "↑↓ scroll · esc close", "↑↓ scroll · esc", "esc close", "esc", "")
		}
		confirmModal = keyedNode("lm-confirm-modal", uiModal(
			true,
			ca.Title,
			"",
			confirmW,
			winW,
			winH,
			modalFooter(L, th, confirmHint,
				uiBtnAutoFocus("lm-confirm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirmDel(nil) }),
				uiBtn("lm-confirm-ok", ca.Confirm, m.ButtonSolid, ca.Role, false, func() {
					setConfirmDel(nil)
					ca.Run()
				}),
			),
			func() { setConfirmDel(nil) },
			confirmBody,
		))
	}
	m.UseEffect(c, func() m.Cleanup {
		setConfirmDelScrollFocused(false)
		return nil
	}, confirmDel != nil)
	m.UseEffect(c, func() m.Cleanup {
		if !confirmModalScrolls && confirmDelScrollFocused {
			setConfirmDelScrollFocused(false)
		}
		return nil
	}, confirmModalScrolls, confirmDelScrollFocused)

	// Reset models ScrollView offsets when switching tabs, filters, HF search query, or profile.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if h := rightScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		if h := narrowModelsScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		return nil
	}, effRightTab, dlFilter, catFilter, hfSearchedQuery, p.profile, link.ProfileSwitchSeq)

	// Reset server ScrollView offsets when the active profile changes.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if h := leftScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		if h := narrowServerScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		return nil
	}, p.profile, link.ProfileSwitchSeq)

	if sideBySide {
		leftContent := m.VStack(leftNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).PadTRBL(paneTopPad, wsScrollRightPad(L, leftScrolls, 1), rightBotPad, L.PaneX),
		)
		rightTopPad := paneTopPad
		if pinnedRightFilter != nil {
			rightTopPad = 0
		}
		rightPadR := L.PaneX
		scrollBarW := 0
		if rightScrolls {
			rightPadR = L.ScrollGap
			scrollBarW = 1
		}
		rightContent := m.VStack(rightNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(rightTopPad, rightPadR, rightBotPad, L.PaneX),
		)
		leftPaneStyle := m.NewStyle().Grow(2).MinW(0).Basis(m.Cells(0)).HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
		rightPaneStyle := m.NewStyle().Grow(3).MinW(0).Basis(m.Cells(0)).HPct(100).Col()
		if wideLeftCap {
			leftPaneStyle = m.NewStyle().W(leftPaneCapW).Fixed().HPct(100).Col().
				WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
			rightPaneStyle = m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).HPct(100).Col()
		}
		leftPane := m.Box(m.Props{
			Style: leftPaneStyle,
			OnFocusCapture: func(ev *m.FocusEvent) {
				modelsPaneFocusedRef.Current.Store(false)
				clearUnrelatedPendingFocus(ev)
				initFocusStageRef.Current = 2
				if dlFilterFocusedRef.Current || dlFilterFocused {
					dlFilterFocusedRef.Current = false
					setDlFilterFocused(false)
				}
				if catFilterFocusedRef.Current || catFilterFocused {
					catFilterFocusedRef.Current = false
					setCatFilterFocused(false)
				}
				if hfQueryFocusedRef.Current || hfQueryFocused {
					hfQueryFocusedRef.Current = false
					setHfQueryFocused(false)
				}
				hfSearchBtnFocusedRef.Current.Store(false)
				hfClearFocusedRef.Current.Store(false)
				focusedHFBtnRef.Current.Store("")
				syncCatFocusedRef.Current = false
				narrowModelsRefreshFocusedRef.Current = false
				emptyDlActionFocusedRef.Current = false
				emptyInstallFocusedRef.Current = false
				focusedDlUseRef.Current = ""
				focusedDlChooseRef.Current = ""
				focusedDlLoadRef.Current = ""
				focusedDlCheckRef.Current = ""
				focusedDlClearRef.Current = ""
				focusedDlDelRef.Current.Store("")
				catLoadingSearchFocusedRef.Current = false
				catRetryFocusedRef.Current = false
				focusedCatActRef.Current = ""
				focusedCatUseRef.Current = ""
				focusedCatClearRef.Current = ""
				catSyncEmptyFocusedRef.Current = false
				rightScrollFocusedRef.Current = false
				narrowModelsScrollFocusedRef.Current = false
			},
		},
			paneHeader(L, th, m.Text("Local Server", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()), refreshBtn("lm-refresh", "Refresh", explicitReloadAll)),
			wsScrollWrapPad(1, 0, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					leftScrollFocusedRef.Current = ev != nil && ev.Target != nil && ev.Target.ID() == "lm-left-scroll"
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					if ev != nil && ev.Target != nil && ev.Target.ID() == "lm-left-scroll" {
						leftScrollFocusedRef.Current = false
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("lm-left-scroll", leftScrolls),
				HandleRef: leftScrollRef,
				Focusable: leftScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, leftContent))),
		)
		rightPaneChildren := []m.Node{
			keyedNode("lm-right-hdr", paneHeader(L, th, rightTabs, rightHeaderAction)),
		}
		if pinnedRightFilter != nil {
			filterBoxW := min(rightPaneW, L.MaxFormW)
			rightContentW := max(0, filterBoxW-scrollBarW)
			filterRightPad := rightPadR + max(0, filterBoxW-rightContentW)
			rightPaneChildren = append(rightPaneChildren, m.Box(m.Props{
				Key:   "lm-filter-" + effRightTab,
				Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Fixed().PadTRBL(paneTopPad, filterRightPad, 1, L.PaneX),
			}, pinnedRightFilter))
		}
		rightPaneChildren = append(rightPaneChildren, m.Box(m.Props{
			Key:   "lm-right-scroll-" + effRightTab,
			Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				rightScrollFocusedRef.Current = ev != nil && ev.Target != nil && ev.Target.ID() == "lm-right-scroll"
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				if ev != nil && ev.Target != nil && ev.Target.ID() == "lm-right-scroll" {
					rightScrollFocusedRef.Current = false
				}
			},
		}, m.ScrollView(m.ScrollViewProps{
			ID:        focusableID("lm-right-scroll", rightScrolls),
			HandleRef: rightScrollRef,
			Focusable: rightScrolls,
			Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
		}, rightContent)))
		rightPane := m.Box(m.Props{
			Style: rightPaneStyle,
			OnFocusCapture: func(ev *m.FocusEvent) {
				modelsPaneFocusedRef.Current.Store(true)
				clearUnrelatedPendingFocus(ev)
				if addSrvFocusedRef.Current || addSrvFocused {
					addSrvFocusedRef.Current = false
					setAddSrvFocused(false)
				}
				engineActionFocusedRef.Current = false
				retryOvFocusedRef.Current = false
				focusedRetryBackendRef.Current = ""
				focusedJobToggleRef.Current = ""
				addDiscoveredSrvFocusedRef.Current.Store(0)
				addSrvBtnFocusedRef.Current.Store(false)
				leftScrollFocusedRef.Current = false
				narrowServerScrollFocusedRef.Current = false
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					modelsPaneFocusedRef.Current.Store(false)
				}
			},
		}, rightPaneChildren...)
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Row(),
			OnFocusCapture: func(*m.FocusEvent) {
				markPaneFocus()
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil {
						initFocusStageRef.Current = 2
						pendingFocusRef.Current.Clear()
						pendingSearchFocusRef.Current = false
					}
				}
			},
		},
			leftPane,
			rightPane,
			confirmModal,
		)
	}

	narrowSwitcher := m.HStack(
		segmentedChip("lm-pane-server", "Server", m.Color{}, narrowPane == "server", openNarrowServer),
		segmentedChip("lm-pane-models", "Models", m.Color{}, narrowPane != "server", openNarrowModels),
	).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	if narrowPane == "server" {
		narrowServerPadR := L.PaneX
		if leftScrolls {
			narrowServerPadR = L.ScrollGap
		}
		narrowServerContent := m.VStack(leftNodes...).Gap(L.GapBlock).Style(
			m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(paneTopPad, narrowServerPadR, rightBotPad, L.PaneX),
		)
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				markPaneFocus()
				clearUnrelatedPendingFocus(ev)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil {
						initFocusStageRef.Current = 2
						pendingFocusRef.Current.Clear()
						pendingSearchFocusRef.Current = false
					}
				}
			},
		},
			paneHeader(L, th, narrowSwitcher, refreshBtn("lm-refresh-sm", "Refresh", explicitReloadAll)),
			m.Box(m.Props{
				Key:   "lm-narrow-server",
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(*m.FocusEvent) {
					modelsPaneFocusedRef.Current.Store(false)
					initFocusStageRef.Current = 2
				},
			},
				m.Box(m.Props{
					Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
					OnFocusCapture: func(ev *m.FocusEvent) {
						narrowServerScrollFocusedRef.Current = ev != nil && ev.Target != nil && ev.Target.ID() == "lm-narrow-server-scroll"
					},
					OnBlurCapture: func(ev *m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						if ev != nil && ev.Target != nil && ev.Target.ID() == "lm-narrow-server-scroll" {
							narrowServerScrollFocusedRef.Current = false
						}
					},
				}, m.ScrollView(m.ScrollViewProps{
					ID:        focusableID("lm-narrow-server-scroll", leftScrolls),
					HandleRef: narrowServerScrollRef,
					Focusable: leftScrolls,
					Style:     m.NewStyle().WPct(100).Grow(1),
				}, narrowServerContent)),
			),
			confirmModal,
		)
	}

	var narrowHdrRight m.Node
	if effRightTab == "catalog" && rightHeaderAction != nil {
		narrowHdrRight = rightHeaderAction
	} else {
		narrowHdrRight = m.Box(m.Props{
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { narrowModelsRefreshFocusedRef.Current = true },
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				narrowModelsRefreshFocusedRef.Current = false
			},
		}, refreshBtn("lm-refresh-sm", "Refresh", explicitReloadAll))
	}
	narrowPadR := L.PaneX
	narrowScrollBarW := 0
	if narrowModelsScrolls {
		narrowPadR = L.ScrollGap
		narrowScrollBarW = 1
	}
	narrowContentW := min(max(0, rightPaneW-narrowScrollBarW), L.MaxFormW)
	narrowFilterBoxW := min(rightPaneW, L.MaxFormW)
	narrowFilterPadR := narrowPadR + max(0, narrowFilterBoxW-narrowContentW)
	narrowModelsChildren := []m.Node{
		m.VStack(
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(narrowTabsTopPad, L.PaneX, 0, L.PaneX),
			}, rightTabs),
			m.Divider(),
		).Gap(0).Style(m.NewStyle().WPct(100).Fixed()).Key("lm-narrow-models-tabs"),
	}
	if pinnedRightFilter != nil {
		narrowModelsChildren = append(narrowModelsChildren, m.Box(m.Props{
			Key:   "lm-filter-" + effRightTab,
			Style: m.NewStyle().WPct(100).MaxW(L.MaxFormW).Fixed().PadTRBL(1, narrowFilterPadR, 1, L.PaneX),
		}, pinnedRightFilter))
	}
	narrowModelsChildren = append(narrowModelsChildren, m.Box(m.Props{
		Key:   "lm-narrow-models-scroll-" + effRightTab,
		Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			narrowModelsScrollFocusedRef.Current = ev != nil && ev.Target != nil && ev.Target.ID() == "lm-narrow-models-scroll"
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if anyUIModalOpen() {
				return
			}
			if ev != nil && ev.Target != nil && ev.Target.ID() == "lm-narrow-models-scroll" {
				narrowModelsScrollFocusedRef.Current = false
			}
		},
	}, m.ScrollView(m.ScrollViewProps{
		ID:        focusableID("lm-narrow-models-scroll", narrowModelsScrolls),
		HandleRef: narrowModelsScrollRef,
		Focusable: narrowModelsScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1),
	}, m.VStack(rightNodes...).Gap(L.GapBlock).Style(
		m.NewStyle().WPct(100).MaxW(L.MaxFormW).PadTRBL(narrowContentTopPad, narrowPadR, rightBotPad, L.PaneX),
	))))

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			markPaneFocus()
			clearUnrelatedPendingFocus(ev)
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil {
					initFocusStageRef.Current = 2
					pendingFocusRef.Current.Clear()
					pendingSearchFocusRef.Current = false
				}
			}
		},
	},
		paneHeader(L, th, narrowSwitcher, narrowHdrRight),
		m.Box(m.Props{
			Key:   "lm-narrow-models",
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
			OnFocusCapture: func(*m.FocusEvent) {
				modelsPaneFocusedRef.Current.Store(true)
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && !anyModalOpen && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					modelsPaneFocusedRef.Current.Store(false)
				}
			},
		}, narrowModelsChildren...),
		confirmModal,
	)
})

// voiceStageLabel formats a VoiceStage enum into a crisp display label.
func voiceStageLabel(st speechv1.VoiceStage) string {
	switch st {
	case speechv1.VoiceStage_VOICE_STAGE_IDLE:
		return "Idle"
	case speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE:
		return "Waiting for wake word"
	case speechv1.VoiceStage_VOICE_STAGE_LISTENING:
		return "Listening"
	case speechv1.VoiceStage_VOICE_STAGE_HEARING:
		return "Hearing speech"
	case speechv1.VoiceStage_VOICE_STAGE_TRANSCRIBING:
		return "Transcribing"
	case speechv1.VoiceStage_VOICE_STAGE_THINKING:
		return "Thinking"
	case speechv1.VoiceStage_VOICE_STAGE_SPEAKING:
		return "Speaking"
	case speechv1.VoiceStage_VOICE_STAGE_PAUSED:
		return "Paused"
	default:
		return "Stopped"
	}
}

// sentenceCase capitalizes the first rune while preserving intentional camelCase brand names
// (such as xAI, iOS, macOS, eSpeak) and ensures trailing terminal punctuation.
func sentenceCase(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	runes := []rune(s)
	preserveLeadingCase := false
	for i := 1; i < len(runes); i++ {
		if unicode.IsSpace(runes[i]) {
			break
		}
		if unicode.IsUpper(runes[i]) {
			preserveLeadingCase = true
			break
		}
		if !unicode.IsLetter(runes[i]) && !unicode.IsDigit(runes[i]) {
			break
		}
	}
	if !preserveLeadingCase {
		runes[0] = unicode.ToUpper(runes[0])
	}
	s = string(runes)
	last := runes[len(runes)-1]
	if last != '.' && last != '!' && last != '?' && last != '…' {
		s += "."
	}
	return s
}

// hasSlashCommand reports whether s contains a known CLI slash command token such as /wake.
func hasSlashCommand(s string) bool {
	for _, raw := range strings.Fields(s) {
		tok := strings.ToLower(strings.Trim(raw, ".,;:!?()[]\"'`"))
		switch tok {
		case "/wake", "/voice", "/setup", "/settings", "/programs", "/providers", "/speech", "/recognition", "/model":
			return true
		}
	}
	return false
}

// formatVoiceInstallHint formats a backend hindrance install instruction, rewriting CLI slash
// commands into TUI guidance while preserving shell install commands verbatim without sentence-casing.
func formatVoiceInstallHint(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	if hasSlashCommand(s) {
		cleaned := cleanVoiceGuidance(s)
		if cleaned == "" || hasSlashCommand(cleaned) {
			return ""
		}
		return cleaned
	}
	return "Install with: " + s
}

// indexFoldASCII finds the first ASCII case-insensitive occurrence of phrase in s[from:],
// returning its byte offset in s or -1 if not found. Matching bytes directly on s avoids
// UTF-8 byte-offset shifts when non-ASCII runes change byte length under strings.ToLower.
func indexFoldASCII(s, phrase string, from int) int {
	n := len(phrase)
	if n == 0 {
		if from >= 0 && from <= len(s) {
			return from
		}
		return -1
	}
	if from < 0 {
		from = 0
	}
	limit := len(s) - n
	if from > limit {
		return -1
	}
	foldByte := func(b byte) byte {
		if b >= 'A' && b <= 'Z' {
			return b + ('a' - 'A')
		}
		return b
	}
	first := foldByte(phrase[0])
	for i := from; i <= limit; i++ {
		if foldByte(s[i]) != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if foldByte(s[i+j]) != foldByte(phrase[j]) {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// replaceSlashPhrase replaces case-insensitive occurrences of phrase (plus up to argCount
// trailing argument tokens) with replacement while ignoring slashes inside URLs or paths.
func replaceSlashPhrase(s, phrase string, argCount int, replacement string) string {
	if phrase == "" {
		return s
	}
	searchFrom := 0
	for searchFrom < len(s) {
		idx := indexFoldASCII(s, phrase, searchFrom)
		if idx < 0 {
			return s
		}
		if idx > 0 {
			prev := s[idx-1]
			if strings.HasPrefix(phrase, "/") {
				if prev != ' ' && prev != '\t' && prev != '\n' && prev != '\r' && prev != '(' && prev != '[' && prev != '"' && prev != '\'' && prev != '`' {
					searchFrom = idx + 1
					continue
				}
			} else if (phrase[0] >= 'a' && phrase[0] <= 'z') || (phrase[0] >= 'A' && phrase[0] <= 'Z') {
				if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_' || prev == '/' {
					searchFrom = idx + 1
					continue
				}
			}
		}
		end := idx + len(phrase)
		if end < len(s) {
			next := s[end]
			if next == '/' || next == '_' || next == '-' ||
				(next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9') {
				searchFrom = idx + 1
				continue
			}
		}
		var wrapClose byte
		if idx > 0 {
			switch s[idx-1] {
			case '[':
				wrapClose = ']'
			case '"', '\'', '`':
				wrapClose = s[idx-1]
			}
		}
		for range argCount {
			rest := s[end:]
			if len(rest) == 0 || rest[0] != ' ' {
				break
			}
			j := 1
			for j < len(rest) && rest[j] == ' ' {
				j++
			}
			if j >= len(rest) || rest[j] == '(' {
				break
			}
			k := j
			for k < len(rest) && rest[k] != ' ' && rest[k] != '\t' && rest[k] != '\n' && rest[k] != '\r' {
				k++
			}
			for k > j {
				b := rest[k-1]
				if b == '.' || b == ',' || b == ';' || b == ':' || b == '!' || b == '?' || b == ')' ||
					(wrapClose != 0 && b == wrapClose && rest[j] != s[idx-1]) {
					k--
					continue
				}
				break
			}
			if k == j {
				break
			}
			tok := strings.ToLower(rest[j:k])
			if tok == "or" || tok == "and" || tok == "then" || tok == "to" || tok == "in" || tok == "from" {
				break
			}
			end += k
		}
		s = s[:idx] + replacement + s[end:]
		searchFrom = idx + len(replacement)
	}
	return s
}

// isOnlyWakeDisabledHint reports whether raw only states that the wake word is turned off,
// without any leading or trailing audio, device, engine, or runtime problem.
func isOnlyWakeDisabledHint(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" || strings.Contains(low, "/wake off") {
		return false
	}
	if !strings.Contains(low, "/wake on") && !strings.Contains(low, "wake word is off") {
		return false
	}
	rest := low
	for _, part := range []string{
		"the wake word is off",
		"wake word is off",
		"turn it on with /wake on",
		"turn it on using /wake on",
		"enable it with /wake on",
		"enable wake word with /wake on",
		"run /wake on",
		"with /wake on",
		"/wake on",
	} {
		rest = strings.ReplaceAll(rest, part, "")
	}
	return strings.Trim(rest, " \t\r\n.,;:!?-") == ""
}

// voiceErrorMessage formats a voice RPC error for display, scrubbing CLI slash commands
// while preserving the raw error message if normalization returns empty.
func voiceErrorMessage(err error) string {
	raw := state.ErrorMessage(err)
	return cmp.Or(cleanVoiceGuidance(raw), raw)
}

// cleanVoiceGuidance normalizes backend voice hints into TUI-native sentence-cased copy.
func cleanVoiceGuidance(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	if isOnlyWakeDisabledHint(s) {
		return "Enable Wake Word using the Wake enabled toggle."
	}
	s = replaceSlashPhrase(s, "with /wake off and /wake on", 0, "using the Wake enabled toggle")
	s = replaceSlashPhrase(s, "/wake off and /wake on", 0, "the Wake enabled toggle")
	s = replaceSlashPhrase(s, "Run /wake on", 0, "Enable Wake Word using the Wake enabled toggle")
	s = replaceSlashPhrase(s, "with /wake on", 0, "using the Wake enabled toggle")
	s = replaceSlashPhrase(s, "/wake on", 0, "the Wake enabled toggle")
	s = replaceSlashPhrase(s, "Run /wake install", 1, "Use the Install button")
	s = replaceSlashPhrase(s, "with /wake install", 1, "using the Install button")
	s = replaceSlashPhrase(s, "/wake install", 1, "Use the Install button")
	s = replaceSlashPhrase(s, "Run /wake off", 0, "Turn off the Wake enabled toggle")
	s = replaceSlashPhrase(s, "with /wake off", 0, "using the Wake enabled toggle")
	s = replaceSlashPhrase(s, "/wake off", 0, "the Wake enabled toggle")
	s = replaceSlashPhrase(s, "Run /wake key", 1, "Set the access key in Settings")
	s = replaceSlashPhrase(s, ", as in /wake key", 1, " in Settings")
	s = replaceSlashPhrase(s, "with /wake key", 1, "in Settings")
	s = replaceSlashPhrase(s, "/wake key", 1, "Settings")
	s = replaceSlashPhrase(s, "Run /wake provider", 1, "Choose an engine using Engine")
	s = replaceSlashPhrase(s, "with /wake provider", 1, "using Engine")
	s = replaceSlashPhrase(s, "/wake provider", 1, "Engine")
	s = replaceSlashPhrase(s, "Run /wake phrase", 1, "Change the phrase using Phrase")
	s = replaceSlashPhrase(s, "with /wake phrase", 1, "using Phrase")
	s = replaceSlashPhrase(s, "/wake phrase", 1, "Phrase")
	s = replaceSlashPhrase(s, "Run /wake", 1, "Use the Wake Word controls")
	s = replaceSlashPhrase(s, "with /wake", 1, "using the Wake Word controls")
	s = replaceSlashPhrase(s, "/wake", 1, "Wake Word")
	s = replaceSlashPhrase(s, "with /programs install", 1, "from System > Programs")
	s = replaceSlashPhrase(s, "/programs install", 1, "Install from System > Programs")
	s = replaceSlashPhrase(s, "in /programs", 0, "in System > Programs")
	s = replaceSlashPhrase(s, "with /programs", 0, "in System > Programs")
	s = replaceSlashPhrase(s, "/programs", 0, "System > Programs")
	s = replaceSlashPhrase(s, "Run /setup", 0, "Open Setup")
	s = replaceSlashPhrase(s, "in /setup", 0, "in Setup")
	s = replaceSlashPhrase(s, "with /setup", 0, "in Setup")
	s = replaceSlashPhrase(s, "using /setup", 0, "in Setup")
	s = replaceSlashPhrase(s, "/setup", 0, "Setup")
	s = replaceSlashPhrase(s, "or type /model", 0, "or open the Model picker")
	s = replaceSlashPhrase(s, "type /model", 0, "Open the Model picker")
	s = replaceSlashPhrase(s, "or run /model", 0, "or open the Model picker")
	s = replaceSlashPhrase(s, "run /model", 0, "Open the Model picker")
	s = replaceSlashPhrase(s, "using /model", 0, "in the Model picker")
	s = replaceSlashPhrase(s, "in /model", 0, "in the Model picker")
	s = replaceSlashPhrase(s, "with /model", 0, "in the Model picker")
	s = replaceSlashPhrase(s, "/model", 0, "Model picker")
	s = replaceSlashPhrase(s, "/settings tts or /settings stt", 0, "Settings")
	s = replaceSlashPhrase(s, "/settings", 1, "Settings")
	s = replaceSlashPhrase(s, "with /providers", 0, "in Providers")
	s = replaceSlashPhrase(s, "/providers", 0, "Providers")
	s = replaceSlashPhrase(s, "Run /recognition on", 0, "Turn on the Speech-to-Text Enabled toggle")
	s = replaceSlashPhrase(s, "with /recognition on", 0, "using the Speech-to-Text Enabled toggle")
	s = replaceSlashPhrase(s, "/recognition on", 0, "the Speech-to-Text Enabled toggle")
	s = replaceSlashPhrase(s, "with /recognition", 1, "using Engine")
	s = replaceSlashPhrase(s, "/recognition", 1, "Speech-to-Text settings")
	s = replaceSlashPhrase(s, "with /speech", 1, "using Engine")
	s = replaceSlashPhrase(s, "/speech", 1, "Text-to-Speech settings")
	s = replaceSlashPhrase(s, "with /voice here on", 0, "using Host Voice")
	s = replaceSlashPhrase(s, "with /voice live", 1, "in Settings")
	s = replaceSlashPhrase(s, "/voice", 2, "Voice settings")
	s = strings.NewReplacer(
		"Speech to Text", "Speech-to-Text",
		"Speech to text", "Speech-to-text",
		"speech to text", "speech-to-text",
	).Replace(s)
	return sentenceCase(s)
}

// cleanLocalGuidance rewrites backend llama.cpp CLI slash hints into TUI-native wording.
func cleanLocalGuidance(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	s = replaceSlashPhrase(s, "a server /llamacpp servers found", 0, "a local server in Local Models")
	s = replaceSlashPhrase(s, "See /llamacpp servers", 0, "Scan Servers in Local Models")
	s = replaceSlashPhrase(s, "/llamacpp servers", 0, "Local Models")
	s = replaceSlashPhrase(s, "and /llamacpp resume", 1, "and Resume")
	s = replaceSlashPhrase(s, "Run /llamacpp resume", 1, "Use Resume")
	s = replaceSlashPhrase(s, "/llamacpp resume", 1, "Resume")
	s = replaceSlashPhrase(s, "See /llamacpp jobs", 0, "Check Jobs in Local Models")
	s = replaceSlashPhrase(s, "/llamacpp jobs", 0, "Jobs in Local Models")
	s = replaceSlashPhrase(s, "then run /llamacpp install", 0, "then use Install Engine")
	s = replaceSlashPhrase(s, "then /llamacpp install", 0, "then use Install Engine")
	s = replaceSlashPhrase(s, "Run /llamacpp install", 0, "Use Install Engine")
	s = replaceSlashPhrase(s, "/llamacpp install", 0, "Install Engine")
	s = replaceSlashPhrase(s, "Run /llamacpp start", 0, "Use Start Server")
	s = replaceSlashPhrase(s, "/llamacpp start", 0, "Start Server")
	s = replaceSlashPhrase(s, "Run /llamacpp stop", 0, "Use Stop Server")
	s = replaceSlashPhrase(s, "/llamacpp stop", 0, "Stop Server")
	s = replaceSlashPhrase(s, "Run /llamacpp delete", 1, "Delete it in Local Models")
	s = replaceSlashPhrase(s, "/llamacpp delete", 1, "Delete in Local Models")
	s = replaceSlashPhrase(s, "Run /llamacpp use", 1, "Use it in Local Models")
	s = replaceSlashPhrase(s, "with /llamacpp use", 1, "in Local Models")
	s = replaceSlashPhrase(s, "/llamacpp use", 1, "Use in Local Models")
	s = replaceSlashPhrase(s, "with /llamacpp download", 1, "in Local Models")
	s = replaceSlashPhrase(s, "/llamacpp download", 1, "Local Models")
	s = replaceSlashPhrase(s, "with /llamacpp engine", 1, "in Settings")
	s = replaceSlashPhrase(s, "run /llamacpp engine", 1, "choose an engine in Settings")
	s = replaceSlashPhrase(s, "/llamacpp engine", 1, "Settings")
	s = replaceSlashPhrase(s, "Run /llamacpp models", 0, "Check Local Models")
	s = replaceSlashPhrase(s, "See /llamacpp models", 0, "Check Local Models")
	s = replaceSlashPhrase(s, "/llamacpp models", 0, "Local Models")
	s = replaceSlashPhrase(s, "/llamacpp catalog", 0, "the Catalog tab")
	s = replaceSlashPhrase(s, "/llamacpp search", 0, "Hugging Face search")
	s = replaceSlashPhrase(s, "/llamacpp status", 0, "Local Models")
	s = replaceSlashPhrase(s, "/llamacpp", 1, "Local Models")
	s = replaceSlashPhrase(s, "with /programs update", 0, "in System -> Programs")
	s = replaceSlashPhrase(s, "/programs update", 1, "System -> Programs")
	s = replaceSlashPhrase(s, "with /programs check", 1, "in System -> Programs")
	s = replaceSlashPhrase(s, "/programs check", 1, "Checking in System -> Programs")
	s = replaceSlashPhrase(s, "with /programs pin", 2, "in System -> Programs")
	s = replaceSlashPhrase(s, "/programs pin", 2, "System -> Programs")
	s = replaceSlashPhrase(s, "with /programs install", 1, "from System -> Programs")
	s = replaceSlashPhrase(s, "/programs install", 1, "Install from System -> Programs")
	s = replaceSlashPhrase(s, "/programs", 1, "System -> Programs")
	s = replaceSlashPhrase(s, "or type /model", 0, "or open the Model picker")
	s = replaceSlashPhrase(s, "type /model", 0, "Open the Model picker")
	s = replaceSlashPhrase(s, "or run /model", 0, "or open the Model picker")
	s = replaceSlashPhrase(s, "run /model", 0, "Open the Model picker")
	s = replaceSlashPhrase(s, "using /model", 0, "in the Model picker")
	s = replaceSlashPhrase(s, "in /model", 0, "in the Model picker")
	s = replaceSlashPhrase(s, "with /model", 0, "in the Model picker")
	s = replaceSlashPhrase(s, "/model", 0, "Model picker")
	s = replaceSlashPhrase(s, "/settings llamacpp", 0, "Settings")
	s = replaceSlashPhrase(s, "/settings", 1, "Settings")
	s = replaceSlashPhrase(s, "or type /providers", 0, "or open Providers")
	s = replaceSlashPhrase(s, "type /providers", 0, "Open Providers")
	s = replaceSlashPhrase(s, "under /providers", 0, "in Providers")
	s = replaceSlashPhrase(s, "with /providers enable", 1, "in Providers")
	s = replaceSlashPhrase(s, "with /providers connect", 3, "in Providers")
	s = replaceSlashPhrase(s, "with /providers add", 2, "in Providers")
	s = replaceSlashPhrase(s, "in /providers", 0, "in Providers")
	s = replaceSlashPhrase(s, "with /providers", 0, "in Providers")
	s = replaceSlashPhrase(s, "/providers", 0, "Providers")
	s = replaceSlashPhrase(s, "Run /setup", 0, "Open Setup")
	s = replaceSlashPhrase(s, "in /setup", 0, "in Setup")
	s = replaceSlashPhrase(s, "with /setup", 0, "in Setup")
	s = replaceSlashPhrase(s, "using /setup", 0, "in Setup")
	s = replaceSlashPhrase(s, "/setup", 0, "Setup")
	return s
}

// cleanAudioDeviceDesc shortens verbose OS default audio descriptions into concise labels.
func cleanAudioDeviceDesc(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "whichever input") ||
		strings.HasPrefix(low, "whichever output") ||
		strings.Contains(low, "system uses") {
		return "System default"
	}
	return s
}

// isRedundantSpeechHindrance reports whether a hindrance only repeats the inline "! Not ready" badge.
func isRedundantSpeechHindrance(cause, install string) bool {
	if strings.TrimSpace(state.CleanText(install)) != "" {
		return false
	}
	low := strings.ToLower(strings.TrimRight(strings.TrimSpace(state.CleanText(cause)), ".!"))
	switch low {
	case "", "not ready",
		"no speech-to-text service is ready",
		"no speech to text service is ready",
		"no text-to-speech service is ready",
		"no text to speech service is ready",
		"no speech service is ready",
		"no voice service is ready",
		"no recognizer is ready":
		return true
	}
	return false
}

// compactHostHint formats a concise note for a running silent host-voice microphone
// or an unavailable host-voice state, returning warn=true for active silent-mic warnings.
func compactHostHint(here *speechv1.HereState) (string, bool) {
	if here == nil {
		return "", false
	}
	if here.GetRunning() && here.GetSilent() {
		s := strings.TrimSpace(cleanVoiceGuidance(here.GetHint()))
		if s == "" {
			return "Microphone input is silent.", true
		}
		if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "!") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "…") {
			s += "."
		}
		return s, true
	}
	if here.GetAvailable() {
		return "", false
	}
	raw := strings.TrimSpace(state.CleanText(here.GetHint()))
	if raw == "" || isOnlyWakeDisabledHint(raw) {
		return "Enable Wake Word for host voice.", false
	}
	s := strings.TrimSpace(cleanVoiceGuidance(raw))
	if s != "" && !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "!") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "…") {
		s += "."
	}
	return s, false
}

// compactWakeHint returns a concise inline status hint for the Wake Word section.
func compactWakeHint(ws *speechv1.WakeStatusReply, eng *speechv1.WakeEngine, canInstall bool) string {
	if canInstall && eng != nil {
		name := cmp.Or(state.CleanText(eng.GetTitle()), eng.GetName())
		if name != "" {
			return name + " not installed"
		}
		return "Engine not installed"
	}
	raw := cmp.Or(ws.GetHint(), ws.GetReadiness().GetFix(), ws.GetReadiness().GetCause())
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	cleaned := cleanVoiceGuidance(raw)
	low := strings.ToLower(cleaned)
	if strings.HasPrefix(low, "wake word is not ready:") {
		cleaned = strings.TrimSpace(cleaned[len("wake word is not ready:"):])
	}
	for _, tail := range []string{
		" Install it using the Install button.",
		" Use the Install button.",
		" Install using the Install button.",
	} {
		cleaned = strings.TrimSuffix(cleaned, tail)
	}
	cleaned = strings.TrimSuffix(strings.TrimSpace(cleaned), ".")
	if cleaned == "" {
		return ""
	}
	runes := []rune(cleaned)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// speechOptionDetail formats a concise description for TTS/STT engine chooser options,
// replacing verbose missing-key notices so they stay readable on narrow screens.
func speechOptionDetail(stateLabel, missing, about string) string {
	if strings.EqualFold(strings.TrimSpace(state.CleanText(stateLabel)), "Needs an API key") {
		lowMissing := strings.ToLower(state.CleanText(missing))
		if strings.Contains(lowMissing, "cannot synthesize speech with the current settings") ||
			strings.Contains(lowMissing, "cannot transcribe") {
			return "Add an API key in Providers."
		}
	}
	return cleanVoiceGuidance(cmp.Or(missing, about))
}

// voiceProviderName selects the first usable display name, mapping raw "none" to "Not configured".
func voiceProviderName(fallback string, candidates ...string) string {
	sawNone := false
	for _, raw := range candidates {
		s := strings.TrimSpace(state.CleanText(raw))
		if s == "" {
			continue
		}
		if strings.EqualFold(s, "none") {
			sawNone = true
			continue
		}
		return s
	}
	if sawNone {
		return "Not configured"
	}
	return fallback
}

type voiceEngineOption struct {
	ID          string
	Title       string
	StatusLabel string
	Detail      string
	Active      bool
	Ready       bool
	CanInstall  bool
	Installing  bool
	InstallName string
	OnSelect    func()
	OnInstall   func()
}

type pointerRowBtnProps struct {
	id       string
	label    string
	disabled bool
	loading  bool
	selected bool
	onClick  func()
}

// pointerRowBtn renders a non-focusable pointer-only flat primary action inside VirtualList rows
// so Tab exits the list instead of trapping keyboard focus across every row's action button.
var pointerRowBtn = m.Component(func(c *m.Ctx, p pointerRowBtnProps) m.Node {
	th := m.UseTheme(c)
	hovered, setHovered := m.UseState(c, false)
	var bg, fg m.Color
	bold := false
	if p.loading {
		bg = th.BGInset
		fg = th.FGSecondary
		if p.selected {
			bg = m.Mix(th.BGInset, th.Primary, 0.20)
			fg = th.FGHighlight
		}
	} else if p.disabled {
		bg = th.BGInset
		fg = th.FGDisabled
	} else {
		fg = th.Primary
		bg = m.Mix(th.BG, th.Primary, 0.16)
		if th.Mode == m.ModeLight {
			bg = m.Mix(th.BG, th.Primary, 0.12)
			fg = m.Mix(th.FGHighlightStrong, th.Primary, 0.72)
		}
		if p.selected {
			bg = m.Mix(th.FGHighlightBG, th.Primary, 0.24)
			fg = th.FGHighlightStrong
			bold = true
			if hovered {
				bg = m.Mix(th.FGHighlightBG, th.Primary, 0.36)
			}
		} else if hovered {
			bg = m.Mix(th.BGSecondaryHover, th.Primary, 0.18)
			fg = th.FGHighlightStrong
		}
	}
	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).Justify(m.JustifyCenter).
		GapAll(1).PadXY(2, 0).BGColor(bg).FGColor(fg)
	if !p.disabled && !p.loading {
		st.MouseShape = m.MouseShapePointer
	}
	lblSt := m.NewStyle().FGColor(fg).BGColor(bg).NoWrapText()
	if bold {
		lblSt = lblSt.Bold()
	}
	var parts []m.Node
	if p.loading {
		spinSt := m.NewStyle()
		if bg.IsSet() {
			spinSt = spinSt.BGColor(bg)
		}
		parts = append(parts, m.Spinner(m.SpinnerProps{Style: spinSt}))
	}
	parts = append(parts, m.Text(p.label, lblSt))
	return m.Surface(m.SurfaceProps{
		ID:         p.id,
		Focusable:  false,
		Borderless: true,
		Rounded:    m.RadiusNone,
		Hovered:    hovered && !p.disabled && !p.loading,
		Focused:    false,
		Style:      st,
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			if !p.disabled && !p.loading && p.onClick != nil {
				p.onClick()
			}
		},
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
	}, parts...)
})

type stagedDeviceChoice struct {
	val string
}

type voiceSpeechState struct {
	voice    *speechv1.VoiceReply
	wake     *speechv1.WakeStatusReply
	services *speechv1.ServicesReply
	here     *speechv1.HereState
	loaded   bool
	loading  bool
	err      string
	resync   bool
}

type voiceDevicesState struct {
	micOpts     []*configv1.Option
	micNote     string
	micDiverged bool
	micIdx      int
	spkOpts     []*configv1.Option
	spkNote     string
	spkIdx      int
	loaded      bool
	loading     bool
	err         string
	resync      bool
}

type voicePhraseState struct {
	open     bool
	saving   bool
	saveKind string // "", "save", or "reset"
	err      string
}

// voiceSpeechComp renders the Voice view backed by SpeechService, VoiceService, and ConfigService.Options.
var voiceSpeechComp = m.Component(func(c *m.Ctx, p provSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout
	link := m.UseStore(c, p.app.Link)
	connecting := link.Phase == state.PhaseConnecting && p.app.Client() == nil
	offline := p.app.Client() == nil && link.Phase != state.PhaseConnecting
	ptt := m.UseStore(c, p.app.Voice)
	wakeInst := m.UseStore(c, p.app.WakeInstall)
	globalModalOpen := useAnyUIModalOpen(c)
	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	effW := p.paneW
	if effW <= 0 {
		effW = winW
	}
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	sideBySide := effW >= provSplitBreakpoint

	narrowPane, setNarrowPane := m.UseState(c, "voice") // "voice" or "devices"
	speechState, updateSpeechState := m.UseUpdater(c, voiceSpeechState{
		loading: !offline,
	})
	voiceReply := speechState.voice
	wakeStatus := speechState.wake
	servicesReply := speechState.services
	hereState := speechState.here
	speechLoading := speechState.loading
	speechErr := speechState.err

	devState, updateDevState := m.UseUpdater(c, voiceDevicesState{
		loading: !offline,
	})
	micOpts := devState.micOpts
	micNote := devState.micNote
	micDiverged := devState.micDiverged
	micIdx := devState.micIdx
	spkOpts := devState.spkOpts
	spkNote := devState.spkNote
	spkIdx := devState.spkIdx
	devLoading := devState.loading
	devErr := devState.err
	setMicIdx := func(i int) {
		updateDevState(func(prev voiceDevicesState) voiceDevicesState {
			prev.micIdx = i
			return prev
		})
	}
	setSpkIdx := func(i int) {
		updateDevState(func(prev voiceDevicesState) voiceDevicesState {
			prev.spkIdx = i
			return prev
		})
	}
	voiceToggleFocus, updateVoiceToggleFocus := m.UseUpdater(c, "")
	setVoiceToggleFocus := func(id string) {
		updateVoiceToggleFocus(func(string) string { return id })
	}
	clearVoiceToggleFocus := func(id string) {
		updateVoiceToggleFocus(func(cur string) string {
			if cur == id {
				return ""
			}
			return cur
		})
	}
	micFocused, setMicFocused := m.UseState(c, false)
	micApplyFocused, setMicApplyFocused := m.UseState(c, false)
	spkFocused, setSpkFocused := m.UseState(c, false)
	spkApplyFocused, setSpkApplyFocused := m.UseState(c, false)

	savingKeys, updateSavingKeys := m.UseUpdater(c, map[string]bool{})
	savingMuRef := m.UseRef(c, &sync.Mutex{})
	savingMapRef := m.UseRef(c, map[string]bool{})
	savingKeySeqRef := m.UseRef(c, map[string]*atomic.Uint64{})
	voiceGenRef := m.UseRef(c, &atomic.Uint64{})
	mountedRef := m.UseRef(c, &atomic.Bool{})
	hostVoiceSaving, updateHostVoiceSaving := m.UseUpdater(c, false)
	setHostVoiceSaving := func(v bool) {
		updateHostVoiceSaving(func(bool) bool { return v })
	}
	hostVoiceGateRef := m.UseRef(c, &seqBusyGate{})
	setSaving := func(key string, tok busyToken) {
		if !mountedRef.Current.Load() {
			return
		}
		updateSavingKeys(func(prev map[string]bool) map[string]bool {
			if !mountedRef.Current.Load() || voiceGenRef.Current.Load() != tok.gen || !tok.keyCurrent() {
				return prev
			}
			if prev[key] {
				return prev
			}
			next := make(map[string]bool, len(prev)+1)
			for k, v := range prev {
				if v {
					next[k] = true
				}
			}
			next[key] = true
			return next
		})
	}
	tryAcquireSaving := func(key string) (busyToken, bool) {
		savingMuRef.Current.Lock()
		defer savingMuRef.Current.Unlock()
		if savingMapRef.Current[key] {
			return busyToken{}, false
		}
		savingMapRef.Current[key] = true
		keyAtom := savingKeySeqRef.Current[key]
		if keyAtom == nil {
			keyAtom = &atomic.Uint64{}
			savingKeySeqRef.Current[key] = keyAtom
		}
		return busyToken{
			gen:     voiceGenRef.Current.Load(),
			keySeq:  keyAtom.Add(1),
			keyAtom: keyAtom,
		}, true
	}
	releaseSaving := func(key string, tok busyToken) {
		savingMuRef.Current.Lock()
		stillCurrent := voiceGenRef.Current.Load() == tok.gen && tok.keyCurrent()
		if stillCurrent {
			delete(savingMapRef.Current, key)
		}
		savingMuRef.Current.Unlock()
		if stillCurrent && mountedRef.Current.Load() {
			updateSavingKeys(func(prev map[string]bool) map[string]bool {
				if !mountedRef.Current.Load() || voiceGenRef.Current.Load() != tok.gen || !tok.keyCurrent() {
					return prev
				}
				if !prev[key] {
					return prev
				}
				next := make(map[string]bool, len(prev))
				for k, v := range prev {
					if v && k != key {
						next[k] = true
					}
				}
				return next
			})
		}
	}
	isSaving := func(key string) bool { return savingKeys[key] }
	isSavingBusy := func(key string) bool {
		savingMuRef.Current.Lock()
		busy := savingMapRef.Current[key]
		savingMuRef.Current.Unlock()
		return busy
	}
	engineBusyKey := func(kind string) string {
		switch kind {
		case "tts":
			return fmt.Sprintf("choose-%d", speechv1.Kind_KIND_VOICE)
		case "stt":
			return fmt.Sprintf("choose-%d", speechv1.Kind_KIND_RECOGNIZER)
		case "wake":
			return "wake-engine"
		default:
			return ""
		}
	}

	engineModal, setEngineModal := m.UseState(c, "") // "", "tts", "stt", "wake"
	engineSelIdx, setEngineSelIdx := m.UseState(c, 0)
	phraseGateRef := m.UseRef(c, &seqBusyGate{})
	phraseState, updatePhraseState := m.UseUpdater(c, voicePhraseState{})
	phraseModal := phraseState.open
	phraseSaving := phraseState.saving
	phraseSaveKind := phraseState.saveKind
	phraseErr := phraseState.err
	setPhraseModal := func(open bool) {
		updatePhraseState(func(prev voicePhraseState) voicePhraseState {
			prev.open = open
			prev.err = ""
			if !open {
				prev.saving = false
				prev.saveKind = ""
			}
			return prev
		})
	}
	phraseDraft, setPhraseDraft := m.UseState(c, "")
	phraseFocusKind, updatePhraseFocusKind := m.UseUpdater(c, "")
	setPhraseFocusKind := func(kind string) {
		updatePhraseFocusKind(func(string) string { return kind })
	}
	clearPhraseFocusKind := func(kind string) {
		updatePhraseFocusKind(func(cur string) string {
			if cur == kind {
				return ""
			}
			return cur
		})
	}

	pttBtnLabel := "Start"
	pttBtnRole := m.RolePrimary
	pttShowEnd := false
	if ptt.Active {
		switch ptt.Stage {
		case "Listening", "Hearing speech":
			pttBtnLabel = "Send"
			pttBtnRole = m.RolePrimary
			pttShowEnd = true
		case "Idle", "Waiting for wake word":
			pttBtnLabel = "Talk"
			pttBtnRole = m.RolePrimary
			pttShowEnd = true
		case "Speaking", "Thinking":
			pttBtnLabel = "Interrupt"
			pttBtnRole = m.RoleWarning
			pttShowEnd = true
		case "Paused":
			pttBtnLabel = "Resume"
			pttBtnRole = m.RolePrimary
			pttShowEnd = true
		default:
			pttBtnLabel = "Stop"
			pttBtnRole = m.RoleWarning
		}
	}

	pttDisabled := offline && !ptt.Active
	voicePrimaryFocusID := func() string {
		if !pttDisabled {
			return "voice-ptt-toggle"
		}
		if sideBySide {
			return "voice-refresh"
		}
		return "voice-refresh-sm"
	}

	speechSeqRef := m.UseRef(c, &atomic.Uint64{})
	devMuRef := m.UseRef(c, &sync.Mutex{})
	devSeqRef := m.UseRef(c, &atomic.Uint64{})
	prevProfileRef := m.UseRef(c, p.profile)
	prevProfileSwitchSeqRef := m.UseRef(c, link.ProfileSwitchSeq)
	prevLinkRevRef := m.UseRef(c, p.linkRev)
	curProfileRef := m.UseRef(c, &uiAtomicString{})
	curProfileRef.Current.Store(p.profile)
	curProfileSwitchSeqRef := m.UseRef(c, &atomic.Uint64{})
	curProfileSwitchSeqRef.Current.Store(link.ProfileSwitchSeq)
	externalInstallRef := m.UseRef(c, wakeInst.Active)
	prevWakeInstActiveRef := m.UseRef(c, wakeInst.Active)
	prevCanInstallWakeRef := m.UseRef(c, false)
	prevPTTEndVisibleRef := m.UseRef(c, pttShowEnd)
	wakeInstallBtnFocusedRef := m.UseRef(c, false)
	hostToggleFocusedRef := m.UseRef(c, false)
	speakRepliesFocusedRef := m.UseRef(c, false)
	sttEnabledFocusedRef := m.UseRef(c, false)
	wakeToggleFocusedRef := m.UseRef(c, false)
	chooseTTSFocusedRef := m.UseRef(c, false)
	chooseSTTFocusedRef := m.UseRef(c, false)
	chooseWakeFocusedRef := m.UseRef(c, false)
	editPhraseFocusedRef := m.UseRef(c, false)
	pttToggleFocusedRef := m.UseRef(c, false)
	pttEndFocusedRef := m.UseRef(c, false)
	micListFocusedRef := m.UseRef(c, false)
	spkListFocusedRef := m.UseRef(c, false)
	micApplyFocusedRef := m.UseRef(c, false)
	spkApplyFocusedRef := m.UseRef(c, false)
	micRetryFocusedRef := m.UseRef(c, false)
	spkRetryFocusedRef := m.UseRef(c, false)
	speechRetryFocusedRef := m.UseRef(c, false)
	devScrollFocusedRef := m.UseRef(c, false)
	prevDevOverflowsRef := m.UseRef(c, false)
	leftScrollFocusedRef := m.UseRef(c, false)
	prevLeftScrollsRef := m.UseRef(c, false)
	narrowScrollFocusedRef := m.UseRef(c, false)
	prevNarrowScrollsRef := m.UseRef(c, false)
	stagedMicRef := m.UseRef(c, &atomic.Pointer[stagedDeviceChoice]{})
	stagedSpkRef := m.UseRef(c, &atomic.Pointer[stagedDeviceChoice]{})
	micJustSavedRef := m.UseRef(c, &atomic.Bool{})
	spkJustSavedRef := m.UseRef(c, &atomic.Bool{})
	micPickSeqRef := m.UseRef(c, &atomic.Uint64{})
	spkPickSeqRef := m.UseRef(c, &atomic.Uint64{})
	userFocusMovedRef := m.UseRef(c, false)
	initFocusedRef := m.UseRef(c, p.embedded || topBarFocused.Load() || isNavRailFocused())
	paneFocusedRef := m.UseRef(c, &atomic.Bool{})
	lastFocusSeqRef := m.UseRef(c, uint64(0))
	pendingFocusRef := m.UseRef(c, &uiPendingFocus{})
	postModalPendingRef := m.UseRef(c, false)
	lastTopBarSeqRef := m.UseRef(c, &atomic.Uint64{})
	m.UseLayoutEffect(c, func() m.Cleanup {
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		return nil
	}, m.OnMount)
	wakeCombinedScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	wakeCombinedScrollYRef := m.UseRef(c, 0)
	voiceLeftScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	voiceNarrowScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	voiceDevScrollRef := m.UseRef(c, (*m.ScrollHandle)(nil))
	voiceLocalModalCount := int32(0)
	if engineModal != "" && servicesReply != nil {
		voiceLocalModalCount++
	}
	if phraseModal {
		voiceLocalModalCount++
	}
	voiceModalOpen := voiceLocalModalCount > 0
	anyVoiceModal := voiceModalOpen || globalModalOpen || anyUIModalOpen()
	markPaneFocus := func() {
		topBarFocused.Store(false)
		lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
		paneFocusedRef.Current.Store(true)
	}
	clearModalPreservedFocusRefs := func() {
		speechRetryFocusedRef.Current = false
		pttToggleFocusedRef.Current = false
		pttEndFocusedRef.Current = false
		hostToggleFocusedRef.Current = false
		chooseTTSFocusedRef.Current = false
		speakRepliesFocusedRef.Current = false
		chooseSTTFocusedRef.Current = false
		sttEnabledFocusedRef.Current = false
		wakeInstallBtnFocusedRef.Current = false
		chooseWakeFocusedRef.Current = false
		editPhraseFocusedRef.Current = false
		wakeToggleFocusedRef.Current = false
		micListFocusedRef.Current = false
		spkListFocusedRef.Current = false
		micApplyFocusedRef.Current = false
		spkApplyFocusedRef.Current = false
		micRetryFocusedRef.Current = false
		spkRetryFocusedRef.Current = false
		devScrollFocusedRef.Current = false
		leftScrollFocusedRef.Current = false
		narrowScrollFocusedRef.Current = false
	}
	syncTopBarFocus := func(wasModalOpen bool) {
		cur := topBarFocusSeq.Load()
		navFocused := isNavRailFocused()
		topFocused := topBarFocused.Load()
		if topFocused || cur != lastTopBarSeqRef.Current.Load() || navFocused {
			lastTopBarSeqRef.Current.Store(cur)
			paneFocusedRef.Current.Store(false)
			pendingFocusRef.Current.Clear()
			initFocusedRef.Current = true
			userFocusMovedRef.Current = true
			if navFocused || (!wasModalOpen && topFocused) {
				clearModalPreservedFocusRefs()
			}
		}
	}
	markFocusMoved := func() {
		userFocusMovedRef.Current = true
		initFocusedRef.Current = true
	}
	clearUnrelatedPendingFocus := func(ev *m.FocusEvent) {
		if ev == nil || ev.Target == nil || ev.RelatedTarget == nil || anyVoiceModal || anyUIModalOpen() || postModalPendingRef.Current {
			return
		}
		pf := pendingFocusRef.Current.Load()
		if pf == nil || pf.target == "" {
			return
		}
		id := ev.Target.ID()
		if id == "" || pf.allows(id) ||
			id == "voice-pane-voice" || id == "voice-pane-devices" {
			return
		}
		pendingFocusRef.Current.Clear()
	}
	openEngineModal := func(kind string) {
		if offline || anyVoiceModal || anyUIModalOpen() {
			return
		}
		if bk := engineBusyKey(kind); bk != "" && (isSaving(bk) || isSavingBusy(bk)) {
			return
		}
		markFocusMoved()
		initIdx := 0
		if servicesReply != nil {
			switch kind {
			case "tts":
				curVoice := servicesReply.GetVoice()
				if curVoice != "" && curVoice != "auto" {
					for i, sv := range servicesReply.GetVoices() {
						if sv.GetName() == curVoice {
							initIdx = i + 1
							break
						}
					}
				}
			case "stt":
				curRec := servicesReply.GetRecognizer()
				if curRec != "" && curRec != "auto" {
					for i, sv := range servicesReply.GetRecognizers() {
						if sv.GetName() == curRec {
							initIdx = i + 1
							break
						}
					}
				}
			case "wake":
				curEng := servicesReply.GetEngine()
				if curEng != "" && curEng != "auto" {
					for i, we := range servicesReply.GetEngines() {
						if we.GetName() == curEng {
							initIdx = i + 1
							break
						}
					}
				}
			}
		}
		setEngineSelIdx(initIdx)
		setEngineModal(kind)
	}
	m.UseEffect(c, func() m.Cleanup {
		mountedRef.Current.Store(true)
		return func() {
			mountedRef.Current.Store(false)
			savingMuRef.Current.Lock()
			voiceGenRef.Current.Add(1)
			speechSeqRef.Current.Add(1)
			clear(savingMapRef.Current)
			savingMuRef.Current.Unlock()
			hostVoiceGateRef.Current.invalidate()
			phraseGateRef.Current.invalidate()
			devMuRef.Current.Lock()
			devSeqRef.Current.Add(1)
			devMuRef.Current.Unlock()
		}
	}, m.OnMount)
	m.UseEffect(c, func() m.Cleanup {
		if voiceModalOpen {
			markFocusMoved()
		}
		return nil
	}, voiceModalOpen)
	m.UseEffect(c, func() m.Cleanup {
		setPhraseFocusKind("")
		return nil
	}, phraseModal)

	updateSpeechIfCurrent := func(seq uint64, fn func(*voiceSpeechState)) {
		if !mountedRef.Current.Load() || speechSeqRef.Current.Load() != seq {
			return
		}
		updateSpeechState(func(prev voiceSpeechState) voiceSpeechState {
			if !mountedRef.Current.Load() || speechSeqRef.Current.Load() != seq {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	updateDevIfCurrent := func(seq uint64, fn func(*voiceDevicesState)) {
		if !mountedRef.Current.Load() || devSeqRef.Current.Load() != seq {
			return
		}
		updateDevState(func(prev voiceDevicesState) voiceDevicesState {
			if !mountedRef.Current.Load() || devSeqRef.Current.Load() != seq {
				return prev
			}
			next := prev
			fn(&next)
			return next
		})
	}

	markSpeechResync := func(expectedGen uint64, reqProfile string, reqSwitchSeq uint64) {
		same := func() bool {
			return mountedRef.Current.Load() &&
				(expectedGen == 0 || voiceGenRef.Current.Load() == expectedGen) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !same() {
			return
		}
		updateSpeechState(func(prev voiceSpeechState) voiceSpeechState {
			if !same() || prev.resync {
				return prev
			}
			prev.resync = true
			return prev
		})
	}

	markDevResync := func(expectedGen uint64, reqProfile string, reqSwitchSeq uint64) {
		same := func() bool {
			return mountedRef.Current.Load() &&
				(expectedGen == 0 || voiceGenRef.Current.Load() == expectedGen) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		if !same() {
			return
		}
		updateDevState(func(prev voiceDevicesState) voiceDevicesState {
			if !same() || prev.resync {
				return prev
			}
			prev.resync = true
			return prev
		})
	}

	reloadSpeechIfGen := func(expectedGen uint64) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		cli := p.app.Client()
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || tokSeq != reqSwitchSeq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			if cli != nil {
				markSpeechResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		savingMuRef.Current.Lock()
		tokSeq, startRollbackSeq, ok = p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			(expectedGen != 0 && voiceGenRef.Current.Load() != expectedGen) ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			savingMuRef.Current.Unlock()
			return
		}
		if !ok || tokSeq != reqSwitchSeq {
			savingMuRef.Current.Unlock()
			if cli != nil {
				markSpeechResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		seq := speechSeqRef.Current.Add(1)
		savingMuRef.Current.Unlock()
		speechSameScope := func() bool {
			return mountedRef.Current.Load() &&
				speechSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		speechStillCurrent := func() bool {
			return speechSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		clearSpeechLoading := func(markResync bool) {
			if !speechSameScope() {
				return
			}
			updateSpeechIfCurrent(seq, func(st *voiceSpeechState) {
				if !speechSameScope() {
					return
				}
				st.loading = false
				if markResync {
					st.resync = true
				}
			})
		}
		if cli == nil {
			if !speechStillCurrent() {
				clearSpeechLoading(false)
				return
			}
			updateSpeechIfCurrent(seq, func(st *voiceSpeechState) {
				if !speechStillCurrent() {
					if speechSameScope() {
						st.loading = false
					}
					return
				}
				st.loading = false
				st.resync = false
			})
			return
		}
		if !speechStillCurrent() {
			clearSpeechLoading(true)
			return
		}
		updateSpeechIfCurrent(seq, func(st *voiceSpeechState) {
			if !speechStillCurrent() {
				if speechSameScope() {
					st.loading = false
					st.resync = true
				}
				return
			}
			st.loading = true
			st.err = ""
			st.resync = false
		})
		go func() {
			committed := false
			defer func() {
				if !committed && speechSameScope() {
					updateSpeechIfCurrent(seq, func(st *voiceSpeechState) {
						if !speechSameScope() {
							return
						}
						st.loading = false
						st.resync = true
					})
				}
			}()
			if !speechStillCurrent() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			sSvc := speechv1connect.NewSpeechServiceClient(cli.Conn())
			vSvc := speechv1connect.NewVoiceServiceClient(cli.Conn())

			var (
				wg    sync.WaitGroup
				vRep  *speechv1.VoiceReply
				vErr  error
				wRep  *speechv1.WakeStatusReply
				wErr  error
				svRep *speechv1.ServicesReply
				svErr error
				hRep  *speechv1.HereState
				hErr  error
			)
			wg.Add(4)
			go func() { defer wg.Done(); vRep, vErr = sSvc.Voice(ctx, &speechv1.VoiceRequest{}) }()
			go func() { defer wg.Done(); wRep, wErr = sSvc.WakeStatus(ctx, &speechv1.WakeStatusRequest{}) }()
			go func() { defer wg.Done(); svRep, svErr = sSvc.Services(ctx, &speechv1.ServicesRequest{}) }()
			go func() { defer wg.Done(); hRep, hErr = vSvc.HereStatus(ctx, &speechv1.HereStatusRequest{}) }()
			wg.Wait()

			if !speechStillCurrent() {
				return
			}
			var errs []string
			seenErr := make(map[string]bool)
			addErr := func(prefix string, err error) {
				if err == nil {
					return
				}
				msg := voiceErrorMessage(err)
				if seenErr[msg] {
					return
				}
				seenErr[msg] = true
				if prefix != "" {
					errs = append(errs, prefix+": "+msg)
				} else {
					errs = append(errs, msg)
				}
			}
			if vErr != nil {
				addErr("", vErr)
			}
			if wErr != nil {
				addErr("Wake status", wErr)
			}
			if svErr != nil {
				addErr("Speech services", svErr)
			}
			if hErr != nil {
				addErr("Host voice", hErr)
			}
			errText := strings.Join(errs, " · ")
			if !speechStillCurrent() {
				return
			}
			committed = true
			updateSpeechIfCurrent(seq, func(st *voiceSpeechState) {
				if !speechStillCurrent() {
					if speechSameScope() {
						st.loading = false
						st.resync = true
					}
					return
				}
				st.loaded = true
				st.loading = false
				st.resync = false
				if vErr == nil && vRep != nil {
					st.voice = vRep
				}
				if wErr == nil && wRep != nil {
					st.wake = wRep
				}
				if svErr == nil && svRep != nil {
					st.services = svRep
				}
				if hErr == nil && hRep != nil {
					st.here = hRep
				}
				if errText != "" {
					st.err = errText
				}
			})
		}()
	}
	reloadSpeech := func() {
		reloadSpeechIfGen(0)
	}

	reloadDevicesIfGen := func(expectedGen uint64) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		cli := p.app.Client()
		tokSeq, startRollbackSeq, ok := p.app.ProfileSwitchToken()
		if !ok || tokSeq != reqSwitchSeq || p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			if cli != nil {
				markDevResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		devMuRef.Current.Lock()
		tokSeq, startRollbackSeq, ok = p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			(expectedGen != 0 && voiceGenRef.Current.Load() != expectedGen) ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			devMuRef.Current.Unlock()
			return
		}
		if !ok || tokSeq != reqSwitchSeq {
			devMuRef.Current.Unlock()
			if cli != nil {
				markDevResync(expectedGen, reqProfile, reqSwitchSeq)
			}
			return
		}
		seq := devSeqRef.Current.Add(1)
		devMuRef.Current.Unlock()
		devSameScope := func() bool {
			return mountedRef.Current.Load() &&
				devSeqRef.Current.Load() == seq &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		devStillCurrent := func() bool {
			return devSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		clearDevLoading := func(markResync bool) {
			if !devSameScope() {
				return
			}
			updateDevIfCurrent(seq, func(st *voiceDevicesState) {
				if !devSameScope() {
					return
				}
				st.loading = false
				if markResync {
					st.resync = true
				}
			})
		}
		if cli == nil {
			if !devStillCurrent() {
				clearDevLoading(false)
				return
			}
			updateDevIfCurrent(seq, func(st *voiceDevicesState) {
				if !devStillCurrent() {
					if devSameScope() {
						st.loading = false
					}
					return
				}
				st.loading = false
				st.resync = false
			})
			return
		}
		if !devStillCurrent() {
			clearDevLoading(true)
			return
		}
		updateDevIfCurrent(seq, func(st *voiceDevicesState) {
			if !devStillCurrent() {
				if devSameScope() {
					st.loading = false
					st.resync = true
				}
				return
			}
			st.loading = true
			st.err = ""
			st.resync = false
		})
		go func() {
			committed := false
			defer func() {
				if !committed && devSameScope() {
					updateDevIfCurrent(seq, func(st *voiceDevicesState) {
						if !devSameScope() {
							return
						}
						st.loading = false
						st.resync = true
					})
				}
			}()
			if !devStillCurrent() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			cfgSvc := configv1connect.NewConfigServiceClient(cli.Conn())

			var (
				wg         sync.WaitGroup
				mRes       *configv1.OptionsResponse
				mErr       error
				wakeCfgRes *configv1.GetResponse
				wakeCfgErr error
				hereCfgRes *configv1.GetResponse
				hereCfgErr error
				sRes       *configv1.OptionsResponse
				sErr       error
			)
			wg.Add(4)
			go func() {
				defer wg.Done()
				mRes, mErr = cfgSvc.Options(ctx, &configv1.OptionsRequest{
					Key:   "wake_word.input_device",
					Picks: "speech.microphone",
				})
			}()
			go func() {
				defer wg.Done()
				wakeCfgRes, wakeCfgErr = cfgSvc.Get(ctx, &configv1.GetRequest{
					Key: "wake_word.input_device",
				})
			}()
			go func() {
				defer wg.Done()
				hereCfgRes, hereCfgErr = cfgSvc.Get(ctx, &configv1.GetRequest{
					Key: "voice.here.input_device",
				})
			}()
			go func() {
				defer wg.Done()
				sRes, sErr = cfgSvc.Options(ctx, &configv1.OptionsRequest{
					Key:   "voice.here.output_device",
					Picks: "speech.speaker",
				})
			}()
			wg.Wait()

			if !devStillCurrent() {
				return
			}
			var devErrMsg string
			if mErr != nil || sErr != nil {
				mMsg := voiceErrorMessage(mErr)
				sMsg := voiceErrorMessage(sErr)
				if mErr != nil && sErr != nil && mMsg == sMsg {
					devErrMsg = mMsg
				} else {
					var devErrs []string
					if mErr != nil {
						devErrs = append(devErrs, "Microphones: "+mMsg)
					}
					if sErr != nil {
						devErrs = append(devErrs, "Speakers: "+sMsg)
					}
					devErrMsg = strings.Join(devErrs, " · ")
				}
			}
			hasDiverged := wakeCfgErr == nil && hereCfgErr == nil && wakeCfgRes != nil && hereCfgRes != nil
			diverged := false
			if hasDiverged {
				wakeVal := strings.TrimSpace(icebath.ValueText(wakeCfgRes.GetSetting().GetValue()))
				hereVal := strings.TrimSpace(icebath.ValueText(hereCfgRes.GetSetting().GetValue()))
				diverged = wakeVal != hereVal
			}
			pickDeviceIdx := func(opts []*configv1.Option, stagedRef *atomic.Pointer[stagedDeviceChoice], justSavedRef *atomic.Bool) int {
				if len(opts) == 0 {
					justSavedRef.Store(false)
					stagedRef.Store(nil)
					return 0
				}
				justSaved := justSavedRef.Swap(false)
				if !justSaved {
					if staged := stagedRef.Load(); staged != nil {
						for i, o := range opts {
							if o.GetValue() == staged.val {
								if o.GetCurrent() {
									stagedRef.Store(nil)
								}
								return i
							}
						}
					}
				}
				stagedRef.Store(nil)
				for i, o := range opts {
					if o.GetCurrent() {
						return i
					}
				}
				return 0
			}
			var (
				hasMic      bool
				nextMicOpts []*configv1.Option
				nextMicNote string
				nextMicIdx  int
				snapMicPick uint64
				hasSpk      bool
				nextSpkOpts []*configv1.Option
				nextSpkNote string
				nextSpkIdx  int
				snapSpkPick uint64
			)
			devMuRef.Current.Lock()
			if !devStillCurrent() {
				devMuRef.Current.Unlock()
				return
			}
			if mRes != nil {
				hasMic = true
				nextMicOpts = mRes.GetOptions()
				nextMicNote = state.CleanText(mRes.GetNote())
				nextMicIdx = pickDeviceIdx(nextMicOpts, stagedMicRef.Current, micJustSavedRef.Current)
				snapMicPick = micPickSeqRef.Current.Load()
			}
			if sRes != nil {
				hasSpk = true
				nextSpkOpts = sRes.GetOptions()
				nextSpkNote = state.CleanText(sRes.GetNote())
				nextSpkIdx = pickDeviceIdx(nextSpkOpts, stagedSpkRef.Current, spkJustSavedRef.Current)
				snapSpkPick = spkPickSeqRef.Current.Load()
			}
			devMuRef.Current.Unlock()
			resolveLiveIdx := func(opts []*configv1.Option, staged *stagedDeviceChoice) int {
				if len(opts) == 0 {
					return 0
				}
				if staged != nil {
					for i, o := range opts {
						if o.GetValue() == staged.val {
							return i
						}
					}
				}
				for i, o := range opts {
					if o.GetCurrent() {
						return i
					}
				}
				return 0
			}
			if !devStillCurrent() {
				return
			}
			committed = true
			updateDevIfCurrent(seq, func(st *voiceDevicesState) {
				if !devStillCurrent() {
					if devSameScope() {
						st.loading = false
						st.resync = true
					}
					return
				}
				st.loaded = true
				st.loading = false
				st.resync = false
				if devErrMsg != "" {
					st.err = devErrMsg
				}
				if hasDiverged {
					st.micDiverged = diverged
				}
				if hasMic {
					st.micOpts = nextMicOpts
					st.micNote = nextMicNote
					idx := nextMicIdx
					if micPickSeqRef.Current.Load() != snapMicPick && !micJustSavedRef.Current.Load() {
						idx = resolveLiveIdx(nextMicOpts, stagedMicRef.Current.Load())
					}
					st.micIdx = idx
				}
				if hasSpk {
					st.spkOpts = nextSpkOpts
					st.spkNote = nextSpkNote
					idx := nextSpkIdx
					if spkPickSeqRef.Current.Load() != snapSpkPick && !spkJustSavedRef.Current.Load() {
						idx = resolveLiveIdx(nextSpkOpts, stagedSpkRef.Current.Load())
					}
					st.spkIdx = idx
				}
			})
		}()
	}
	reloadDevices := func() {
		reloadDevicesIfGen(0)
	}

	reloadAllIfGen := func(expectedGen uint64) {
		reloadSpeechIfGen(expectedGen)
		reloadDevicesIfGen(expectedGen)
	}
	reloadAll := func() {
		reloadAllIfGen(0)
	}
	explicitReloadSpeech := func() {
		if p.app.Client() == nil {
			p.app.Notify("error", "Voice", "Not connected to server.")
			return
		}
		reloadSpeech()
	}
	explicitReloadDevices := func() {
		if p.app.Client() == nil {
			p.app.Notify("error", "Voice", "Not connected to server.")
			return
		}
		reloadDevices()
	}

	m.UseEffect(c, func() m.Cleanup {
		profileSwitched := prevProfileSwitchSeqRef.Current != link.ProfileSwitchSeq
		prevProfileSwitchSeqRef.Current = link.ProfileSwitchSeq
		profileChanged := prevProfileRef.Current != p.profile || profileSwitched
		savingMuRef.Current.Lock()
		voiceGenRef.Current.Add(1)
		speechSeqRef.Current.Add(1)
		clear(savingMapRef.Current)
		savingMuRef.Current.Unlock()
		devMuRef.Current.Lock()
		devSeqRef.Current.Add(1)
		if profileChanged {
			stagedMicRef.Current.Store(nil)
			stagedSpkRef.Current.Store(nil)
			micJustSavedRef.Current.Store(false)
			spkJustSavedRef.Current.Store(false)
		}
		devMuRef.Current.Unlock()
		updateSavingKeys(func(map[string]bool) map[string]bool { return map[string]bool{} })
		hostVoiceGateRef.Current.invalidate()
		setHostVoiceSaving(false)
		phraseGateRef.Current.invalidate()
		updatePhraseState(func(prev voicePhraseState) voicePhraseState {
			prev.saving = false
			prev.saveKind = ""
			return prev
		})
		linkChanged := prevLinkRevRef.Current != p.linkRev
		prevLinkRevRef.Current = p.linkRev
		if profileChanged {
			prevProfileRef.Current = p.profile
			pendingFocusRef.Current.Clear()
			setVoiceToggleFocus("")
			updateSpeechState(func(voiceSpeechState) voiceSpeechState { return voiceSpeechState{} })
			updateDevState(func(voiceDevicesState) voiceDevicesState { return voiceDevicesState{} })
			externalModalOpen := uiModalCount() > voiceLocalModalCount || (voiceLocalModalCount == 0 && globalModalOpen)
			clearModalPreservedFocusRefs()
			setMicFocused(false)
			setSpkFocused(false)
			setMicApplyFocused(false)
			setSpkApplyFocused(false)
			syncTopBarFocus(anyVoiceModal || anyUIModalOpen())
			if paneFocusedRef.Current.Load() {
				if externalModalOpen {
					if !sideBySide && narrowPane == "devices" {
						pendingFocusRef.Current.Set("voice-mic-list", "", "")
					} else {
						pendingFocusRef.Current.Set("voice-ptt-toggle", "", "")
					}
				} else if !anyVoiceModal && !anyUIModalOpen() {
					if appHandle.SetFocus != nil {
						if !sideBySide && narrowPane == "devices" {
							pendingFocusRef.Current.Set("voice-mic-list", "", "voice-dev-refresh-sm")
							appHandle.SetFocus("voice-dev-refresh-sm")
						} else {
							appHandle.SetFocus(voicePrimaryFocusID())
						}
					}
				} else if voiceModalOpen {
					if !sideBySide && narrowPane == "devices" {
						pendingFocusRef.Current.Set("voice-mic-list", "", "")
					} else {
						pendingFocusRef.Current.Set("voice-ptt-toggle", "", "")
					}
				}
			}
		} else {
			updateSpeechState(func(prev voiceSpeechState) voiceSpeechState {
				if linkChanged {
					prev.loaded = false
				}
				prev.loading = false
				prev.resync = false
				return prev
			})
			updateDevState(func(prev voiceDevicesState) voiceDevicesState {
				if linkChanged {
					prev.loaded = false
				}
				prev.loading = false
				prev.resync = false
				return prev
			})
		}
		if profileChanged || linkChanged {
			externalInstallRef.Current = false
			setEngineModal("")
			setPhraseModal(false)
		}
		reloadAll()
		return func() {
			savingMuRef.Current.Lock()
			speechSeqRef.Current.Add(1)
			savingMuRef.Current.Unlock()
			devMuRef.Current.Lock()
			devSeqRef.Current.Add(1)
			devMuRef.Current.Unlock()
			hostVoiceGateRef.Current.invalidate()
			phraseGateRef.Current.invalidate()
		}
	}, p.linkRev, p.profile, link.ProfileSwitchSeq)

	resetPending := prevLinkRevRef.Current != p.linkRev ||
		prevProfileRef.Current != p.profile ||
		prevProfileSwitchSeqRef.Current != link.ProfileSwitchSeq
	lastRollbackSeqRef := m.UseRef(c, link.SwitchRollbackSeq)
	m.UseEffect(c, func() m.Cleanup {
		if resetPending {
			lastRollbackSeqRef.Current = link.SwitchRollbackSeq
			return nil
		}
		rollbackChanged := link.SwitchRollbackSeq != lastRollbackSeqRef.Current
		anyResync := speechState.resync || devState.resync
		if (!rollbackChanged && !anyResync) ||
			!p.app.CheckProfileSeq(link.ProfileSwitchSeq) ||
			(p.app.Link != nil && p.app.Link.Get().ProfileSwitchSeq != link.ProfileSwitchSeq) {
			return nil
		}
		lastRollbackSeqRef.Current = link.SwitchRollbackSeq
		if p.app.Client() == nil {
			return nil
		}
		if (rollbackChanged && !speechState.loaded) || speechState.resync {
			if speechState.resync {
				updateSpeechState(func(prev voiceSpeechState) voiceSpeechState {
					if !prev.resync {
						return prev
					}
					prev.resync = false
					return prev
				})
			}
			reloadSpeech()
		}
		if (rollbackChanged && !devState.loaded) || devState.resync {
			if devState.resync {
				updateDevState(func(prev voiceDevicesState) voiceDevicesState {
					if !prev.resync {
						return prev
					}
					prev.resync = false
					return prev
				})
			}
			reloadDevices()
		}
		return nil
	}, link.SwitchRollbackSeq, speechState.resync, devState.resync)

	m.UseEffect(c, func() m.Cleanup {
		if !wakeInst.Active && externalInstallRef.Current {
			externalInstallRef.Current = false
			if p.app.CheckProfileSeq(link.ProfileSwitchSeq) && p.app.Link.Get().ProfileSwitchSeq == link.ProfileSwitchSeq {
				reloadSpeech()
			} else if p.app.Client() != nil {
				markSpeechResync(0, p.profile, link.ProfileSwitchSeq)
			}
		}
		return nil
	}, wakeInst.Active)

	saveConfigKeys := func(keys []string, busyKey, title string, rawVal any, okMsg string, reloadFn func(uint64), resyncDevs bool, onSuccess ...func(uint64)) {
		if len(keys) == 0 {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Voice", "Not connected to server.")
			}
			return
		}
		encoded, err := icebath.EncodeValue(rawVal)
		if err != nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", title, voiceErrorMessage(err))
			}
			return
		}
		tok, ok := tryAcquireSaving(busyKey)
		if !ok {
			return
		}
		gen := tok.gen
		sameScope := func() bool {
			return mountedRef.Current.Load() &&
				voiceGenRef.Current.Load() == gen &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		stillCurrent := func() bool {
			return sameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		stable := func() bool {
			return sameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		markSavedResync := func() {
			if !sameScope() {
				return
			}
			markSpeechResync(gen, reqProfile, reqSwitchSeq)
			if resyncDevs {
				markDevResync(gen, reqProfile, reqSwitchSeq)
			}
		}
		if !stable() {
			releaseSaving(busyKey, tok)
			return
		}
		setSaving(busyKey, tok)
		go func() {
			defer releaseSaving(busyKey, tok)
			if !stable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			cfgSvc := configv1connect.NewConfigServiceClient(cli.Conn())
			anyApplied := false
			for _, key := range keys {
				if !stable() {
					if anyApplied {
						if reloadFn != nil && stillCurrent() {
							reloadFn(gen)
						} else {
							markSavedResync()
						}
					}
					return
				}
				if _, err := cfgSvc.Set(ctx, &configv1.SetRequest{Key: key, Value: encoded}); err != nil {
					if stable() {
						p.app.Notify("error", title, voiceErrorMessage(err))
						if reloadFn != nil && stillCurrent() {
							reloadFn(gen)
						} else if anyApplied {
							markSavedResync()
						}
					} else if anyApplied {
						if reloadFn != nil && stillCurrent() {
							reloadFn(gen)
						} else {
							markSavedResync()
						}
					}
					return
				}
				anyApplied = true
			}
			if !stable() {
				if reloadFn != nil && stillCurrent() {
					reloadFn(gen)
				} else {
					markSavedResync()
				}
				return
			}
			for _, cb := range onSuccess {
				if cb != nil {
					if !stable() {
						if reloadFn != nil && stillCurrent() {
							reloadFn(gen)
						} else {
							markSavedResync()
						}
						return
					}
					cb(gen)
				}
			}
			if stable() && okMsg != "" {
				p.app.Notify("success", title, okMsg)
			}
			if stillCurrent() {
				if reloadFn != nil {
					reloadFn(gen)
				}
			} else {
				markSavedResync()
			}
		}()
	}

	saveConfigValue := func(key, title string, rawVal any, okMsg string) {
		saveConfigKeys([]string{key}, key, title, rawVal, okMsg, reloadSpeechIfGen, false)
	}

	chooseSpeechEngine := func(kind speechv1.Kind, service, label string) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Voice", "Not connected to server.")
			}
			return
		}
		busyKey := fmt.Sprintf("choose-%d", kind)
		tok, ok := tryAcquireSaving(busyKey)
		if !ok {
			return
		}
		gen := tok.gen
		sameScope := func() bool {
			return mountedRef.Current.Load() &&
				voiceGenRef.Current.Load() == gen &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		stillCurrent := func() bool {
			return sameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		stable := func() bool {
			return sameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		if !stable() {
			releaseSaving(busyKey, tok)
			return
		}
		setSaving(busyKey, tok)
		go func() {
			defer releaseSaving(busyKey, tok)
			if !stable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			sSvc := speechv1connect.NewSpeechServiceClient(cli.Conn())
			if !stable() {
				return
			}
			if _, err := sSvc.Choose(ctx, &speechv1.ChooseRequest{Kind: kind, Service: service}); err != nil {
				if stable() {
					p.app.Notify("error", label, voiceErrorMessage(err))
				}
				return
			}
			if stable() {
				p.app.Notify("success", label, "Updated selection.")
			}
			if stillCurrent() {
				reloadSpeechIfGen(gen)
			} else if sameScope() {
				markSpeechResync(gen, reqProfile, reqSwitchSeq)
			}
		}()
	}

	saveWake := func(busyKey string, provider, phrase *string, label string) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			if p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) {
				p.app.Notify("error", "Voice", "Not connected to server.")
			}
			return
		}
		tok, ok := tryAcquireSaving(busyKey)
		if !ok {
			return
		}
		gen := tok.gen
		sameScope := func() bool {
			return mountedRef.Current.Load() &&
				voiceGenRef.Current.Load() == gen &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		stillCurrent := func() bool {
			return sameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		stable := func() bool {
			return sameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		if !stable() {
			releaseSaving(busyKey, tok)
			return
		}
		setSaving(busyKey, tok)
		go func() {
			defer releaseSaving(busyKey, tok)
			if !stable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			sSvc := speechv1connect.NewSpeechServiceClient(cli.Conn())
			if !stable() {
				return
			}
			if _, err := sSvc.SetWake(ctx, &speechv1.SetWakeRequest{Provider: provider, Phrase: phrase}); err != nil {
				if stable() {
					p.app.Notify("error", label, voiceErrorMessage(err))
				}
				return
			}
			if stable() {
				p.app.Notify("success", label, "Wake settings updated.")
			}
			if stillCurrent() {
				reloadSpeechIfGen(gen)
			} else if sameScope() {
				markSpeechResync(gen, reqProfile, reqSwitchSeq)
			}
		}()
	}

	startWakeInstall := func(engineName string) {
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!p.app.CheckProfileSeq(reqSwitchSeq) ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		startGen := voiceGenRef.Current.Load()
		installSameScope := func() bool {
			return mountedRef.Current.Load() &&
				voiceGenRef.Current.Load() == startGen &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		installStillCurrent := func() bool {
			return installSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		if !installStillCurrent() {
			return
		}
		p.app.StartWakeInstall(engineName, func() {
			if installStillCurrent() {
				reloadSpeechIfGen(startGen)
			} else if installSameScope() {
				markSpeechResync(startGen, reqProfile, reqSwitchSeq)
			}
		})
	}

	toggleHostVoice := func() {
		if hereState == nil || hostVoiceSaving {
			return
		}
		reqProfile := p.profile
		reqSwitchSeq := link.ProfileSwitchSeq
		tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
		if !mountedRef.Current.Load() ||
			curProfileRef.Current.Load() != reqProfile ||
			curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
			!tokOK || tokSeq != reqSwitchSeq ||
			p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			p.app.Notify("error", "Voice", "Not connected to server.")
			return
		}
		running := hereState.GetRunning()
		persistStop := hereState.GetEnabled()
		gen := voiceGenRef.Current.Load()
		seq, ok := hostVoiceGateRef.Current.tryStart()
		if !ok {
			return
		}
		sameScope := func() bool {
			return mountedRef.Current.Load() &&
				voiceGenRef.Current.Load() == gen &&
				hostVoiceGateRef.Current.isCurrent(seq) &&
				curProfileRef.Current.Load() == reqProfile &&
				curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
				p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
		}
		stillCurrent := func() bool {
			return sameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
		}
		stable := func() bool {
			return sameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
		}
		if !stable() {
			hostVoiceGateRef.Current.finish(seq)
			return
		}
		clearHostVoiceSaving := func() {
			updateHostVoiceSaving(func(prev bool) bool {
				if !sameScope() {
					return prev
				}
				return false
			})
		}
		updateHostVoiceSaving(func(prev bool) bool {
			if !stable() {
				return prev
			}
			return true
		})
		go func() {
			committed := false
			defer func() {
				if !committed && hostVoiceGateRef.Current.finish(seq) && sameScope() {
					clearHostVoiceSaving()
				}
			}()
			if !stable() {
				return
			}
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			vSvc := speechv1connect.NewVoiceServiceClient(cli.Conn())
			if !stable() {
				return
			}
			var (
				res     *speechv1.HereState
				err     error
				doneMsg string
			)
			if running {
				res, err = vSvc.StopHere(ctx, &speechv1.HereStopRequest{Persist: persistStop})
				doneMsg = "Stopped host voice mode."
			} else {
				res, err = vSvc.StartHere(ctx, &speechv1.HereStartRequest{})
				doneMsg = "Started host voice mode."
			}
			if !stillCurrent() || !hostVoiceGateRef.Current.finish(seq) {
				if err == nil && sameScope() {
					markSpeechResync(gen, reqProfile, reqSwitchSeq)
				}
				return
			}
			committed = true
			clearHostVoiceSaving()
			if err != nil {
				if stable() {
					p.app.Notify("error", "Host voice", voiceErrorMessage(err))
				}
				return
			}
			if !stable() {
				if stillCurrent() {
					reloadSpeechIfGen(gen)
				} else if sameScope() {
					markSpeechResync(gen, reqProfile, reqSwitchSeq)
				}
				return
			}
			if res != nil && stable() {
				nextHere := res
				updateSpeechState(func(prev voiceSpeechState) voiceSpeechState {
					if !stable() {
						if sameScope() {
							prev.resync = true
						}
						return prev
					}
					prev.here = nextHere
					return prev
				})
			}
			if !stable() {
				if stillCurrent() {
					reloadSpeechIfGen(gen)
				} else if sameScope() {
					markSpeechResync(gen, reqProfile, reqSwitchSeq)
				}
				return
			}
			p.app.Notify("success", "Host voice", doneMsg)
			if !stillCurrent() {
				if sameScope() {
					markSpeechResync(gen, reqProfile, reqSwitchSeq)
				}
				return
			}
			reloadSpeechIfGen(gen)
		}()
	}

	shortH := winH <= 32
	wideLeftCap := sideBySide && effW >= 140
	voiceLeftCapW := min(72, max(54, effW*2/5))
	availH := max(4, winH-6)
	leftPaneW := max(24, effW*2/5)
	if wideLeftCap {
		leftPaneW = voiceLeftCapW
	} else if !sideBySide {
		leftPaneW = effW
	}
	leftBorderW := 0
	if sideBySide {
		leftBorderW = 2 // 1 col for BorderRight + 1 col scrollbar clearance before the divider.
	}
	devPaneW := effW
	if sideBySide {
		devPaneW = max(24, effW-leftPaneW)
	}
	leftTextW := max(16, leftPaneW-leftBorderW-L.PaneX*2)

	prevSideBySideRef := m.UseRef(c, sideBySide)
	prevLayoutEmbeddedRef := m.UseRef(c, p.embedded)
	var activeWakeEng *speechv1.WakeEngine
	if servicesReply != nil {
		readinessEng := wakeStatus.GetReadiness().GetEngine()
		cfgEng := servicesReply.GetEngine()
		for _, we := range servicesReply.GetEngines() {
			if we.GetInUse() {
				activeWakeEng = we
				break
			}
			if readinessEng != "" && strings.EqualFold(we.GetName(), readinessEng) {
				activeWakeEng = we
			} else if activeWakeEng == nil && cfgEng != "" && cfgEng != "auto" && strings.EqualFold(we.GetName(), cfgEng) {
				activeWakeEng = we
			}
		}
	}
	canInstallWake := activeWakeEng != nil && !activeWakeEng.GetInstalled() && activeWakeEng.GetSupported()
	voiceControlsVisible := sideBySide || narrowPane != "devices"
	voiceToggleStale := voiceToggleFocus != "" && (!voiceControlsVisible || offline ||
		(voiceReply == nil && (voiceToggleFocus == "voice-speak-replies" || voiceToggleFocus == "voice-stt-enabled")) ||
		(voiceReply == nil && wakeStatus == nil))
	voiceToggleFocused := voiceToggleFocus != "" && !voiceToggleStale

	// Clear stale control and device focus flags when narrow pane transitions, disabled switches, or empty lists unmount them.
	m.UseEffect(c, func() m.Cleanup {
		if voiceToggleStale {
			setVoiceToggleFocus("")
		}
		if (!sideBySide && narrowPane != "devices") || len(micOpts) == 0 {
			setMicFocused(false)
			setMicApplyFocused(false)
		}
		if (!sideBySide && narrowPane != "devices") || len(spkOpts) == 0 {
			setSpkFocused(false)
			setSpkApplyFocused(false)
		}
		return nil
	}, sideBySide, narrowPane, voiceControlsVisible, voiceToggleStale, len(micOpts) == 0, len(spkOpts) == 0)

	voiceDeviceFocusTarget := func() string {
		if len(micOpts) > 0 {
			return "voice-mic-list"
		}
		if len(spkOpts) > 0 {
			return "voice-spk-list"
		}
		return "voice-dev-refresh-sm"
	}

	// Synchronously preserve focus across wide <-> narrow transitions before focus.repair()
	// so unmounting the side-by-side or narrow pane never bounces focus to the top bar.
	prevLayoutVoiceModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevLayoutVoiceModalOpenRef.Current
		prevLayoutVoiceModalOpenRef.Current = modalNow
		if modalNow {
			postModalPendingRef.Current = false
			return nil
		}
		layoutChanged := sideBySide != prevSideBySideRef.Current
		prevSideBySideRef.Current = sideBySide
		if isNavRailFocused() {
			postModalPendingRef.Current = false
			syncTopBarFocus(wasModalOpen)
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		preservePostModal := (wasModalOpen || postModalPendingRef.Current) && !isNavRailFocused() && (pendingFocusRef.Current.Target() != "" || (layoutChanged && paneFocusedRef.Current.Load()))
		if !preservePostModal {
			syncTopBarFocus(wasModalOpen)
			if !wasModalOpen && topBarFocused.Load() {
				return nil
			}
		}
		if !layoutChanged || !paneFocusedRef.Current.Load() || pendingFocusRef.Current.Target() != "" || appHandle.SetFocus == nil {
			if preservePostModal && pendingFocusRef.Current.Target() != "" && topBarFocused.Load() {
				topBarFocused.Store(false)
				lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
			}
			return nil
		}
		initFocusedRef.Current = true
		userFocusMovedRef.Current = true
		if narrowPane == "devices" {
			if (devLoading || connecting) && len(micOpts) == 0 && len(spkOpts) == 0 {
				parkID := "voice-dev-refresh"
				if !sideBySide {
					parkID = "voice-pane-devices"
				}
				pendingFocusRef.Current.Set("voice-mic-list", "", parkID)
				if wasModalOpen {
					postModalPendingRef.Current = true
					markPaneFocus()
					return nil
				}
				appHandle.SetFocus(parkID)
				return nil
			}
			target := "voice-dev-refresh"
			if !sideBySide {
				target = "voice-dev-refresh-sm"
			}
			if spkListFocusedRef.Current && len(spkOpts) > 0 {
				target = "voice-spk-list"
			} else if len(micOpts) > 0 {
				target = "voice-mic-list"
			} else if len(spkOpts) > 0 {
				target = "voice-spk-list"
			}
			if wasModalOpen {
				pendingFocusRef.Current.Set(target, "", "")
				postModalPendingRef.Current = true
				markPaneFocus()
				return nil
			}
			appHandle.SetFocus(target)
			return nil
		}
		target := voicePrimaryFocusID()
		if wasModalOpen {
			pendingFocusRef.Current.Set(target, "", "")
			postModalPendingRef.Current = true
			markPaneFocus()
			return nil
		}
		appHandle.SetFocus(target)
		return nil
	}, sideBySide, narrowPane, anyVoiceModal, devLoading, connecting, offline, pttDisabled, len(micOpts) > 0, len(spkOpts) > 0, p.focusSeq)

	// Resolve deferred pane focus after narrow Voice / Devices switches or post-modal transitions,
	// and handle live focus activation from the workspace navigation rail or drawer.
	prevUseEffectVoiceModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevUseEffectVoiceModalOpenRef.Current
		prevUseEffectVoiceModalOpenRef.Current = modalNow
		if modalNow {
			postModalPendingRef.Current = false
			return nil
		}
		wasPostModalPending := postModalPendingRef.Current
		postModalPendingRef.Current = false
		enteredEmbedded := p.embedded && !prevLayoutEmbeddedRef.Current
		prevLayoutEmbeddedRef.Current = p.embedded
		if enteredEmbedded {
			initFocusedRef.Current = true
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			lastFocusSeqRef.Current = p.focusSeq
			clearModalPreservedFocusRefs()
			topBarFocused.Store(false)
			lastTopBarSeqRef.Current.Store(topBarFocusSeq.Load())
			initFocusedRef.Current = true
			userFocusMovedRef.Current = true
			pendingFocusRef.Current.Clear()
			if !sideBySide && narrowPane == "devices" {
				if (devLoading || connecting) && len(micOpts) == 0 && len(spkOpts) == 0 {
					pendingFocusRef.Current.Set("voice-mic-list", "", "voice-pane-devices")
					if appHandle.SetFocus != nil {
						appHandle.SetFocus("voice-pane-devices")
					}
					return nil
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voiceDeviceFocusTarget())
				}
				return nil
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus(voicePrimaryFocusID())
			}
			return nil
		}
		preservePostModal := (wasModalOpen || wasPostModalPending) && pendingFocusRef.Current.Target() != "" && !isNavRailFocused()
		if !preservePostModal {
			syncTopBarFocus(wasModalOpen)
		}
		pf := pendingFocusRef.Current.Load()
		if pf == nil || pf.target == "" || appHandle.SetFocus == nil {
			return nil
		}
		target := pf.target
		parkPostModalWait := func() {
			if !preservePostModal {
				return
			}
			parkID := voicePrimaryFocusID()
			if !sideBySide && narrowPane == "devices" {
				parkID = "voice-pane-devices"
			} else if sideBySide && (target == "voice-mic-list" || target == "voice-spk-list") {
				parkID = "voice-dev-refresh"
			}
			pendingFocusRef.Current.Set(target, pf.source, parkID)
			markPaneFocus()
			appHandle.SetFocus(parkID)
		}
		if !sideBySide {
			if (target == "voice-ptt-toggle" || target == "voice-wake-toggle" || target == "voice-refresh-sm") && narrowPane == "devices" {
				if preservePostModal {
					pendingFocusRef.Current.Set(target, pf.source, "voice-pane-voice")
					markPaneFocus()
					appHandle.SetFocus("voice-pane-voice")
					setNarrowPane("voice")
				}
				return nil
			}
			if (target == "voice-mic-list" || target == "voice-spk-list" || target == "voice-dev-refresh-sm") && narrowPane != "devices" {
				if preservePostModal {
					pendingFocusRef.Current.Set(target, pf.source, "voice-pane-devices")
					markPaneFocus()
					appHandle.SetFocus("voice-pane-devices")
					setNarrowPane("devices")
				}
				return nil
			}
		}
		if target == "voice-mic-list" && (devLoading || connecting) && len(micOpts) == 0 {
			parkPostModalWait()
			return nil
		}
		if target == "voice-spk-list" && (devLoading || connecting) && len(spkOpts) == 0 {
			parkPostModalWait()
			return nil
		}
		origTarget := target
		if target == "voice-ptt-toggle" && pttDisabled {
			target = voicePrimaryFocusID()
		} else if target == "voice-wake-toggle" && (offline || (voiceReply == nil && wakeStatus == nil)) && !isSaving("wake_word.enabled") {
			target = voicePrimaryFocusID()
		} else if target == "voice-refresh" && !sideBySide {
			target = voicePrimaryFocusID()
		} else if target == "voice-refresh-sm" && sideBySide {
			target = voicePrimaryFocusID()
		} else if target == "voice-dev-refresh" && !sideBySide {
			target = voiceDeviceFocusTarget()
		} else if target == "voice-dev-refresh-sm" && sideBySide {
			target = "voice-dev-refresh"
		} else if target == "voice-mic-list" && len(micOpts) == 0 {
			if len(spkOpts) > 0 {
				target = "voice-spk-list"
			} else if sideBySide {
				target = "voice-dev-refresh"
			} else {
				target = "voice-dev-refresh-sm"
			}
		} else if target == "voice-spk-list" && len(spkOpts) == 0 {
			if len(micOpts) > 0 {
				target = "voice-mic-list"
			} else if sideBySide {
				target = "voice-dev-refresh"
			} else {
				target = "voice-dev-refresh-sm"
			}
		}
		pendingFocusRef.Current.ClearIf(origTarget)
		initFocusedRef.Current = true
		userFocusMovedRef.Current = true
		if preservePostModal {
			markPaneFocus()
		}
		appHandle.SetFocus(target)
		return nil
	}, sideBySide, narrowPane, anyVoiceModal, devLoading, connecting, offline, pttDisabled, len(micOpts), len(spkOpts), p.embedded, p.focusSeq)

	// Claim initial focus once when Voice mounts (or once device detection completes on wide Voice),
	// without re-triggering AutoFocus when modals open and close later.
	prevInitVoiceModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevInitVoiceModalOpenRef.Current
		prevInitVoiceModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		syncTopBarFocus(wasModalOpen)
		if initFocusedRef.Current || userFocusMovedRef.Current || pendingFocusRef.Current.Target() != "" || appHandle.SetFocus == nil {
			return nil
		}
		if !sideBySide {
			if narrowPane == "devices" {
				if (devLoading || connecting) && len(micOpts) == 0 && len(spkOpts) == 0 {
					return nil
				}
				initFocusedRef.Current = true
				if len(micOpts) > 0 {
					appHandle.SetFocus("voice-mic-list")
				} else if len(spkOpts) > 0 {
					appHandle.SetFocus("voice-spk-list")
				} else {
					appHandle.SetFocus("voice-dev-refresh-sm")
				}
				return nil
			}
			initFocusedRef.Current = true
			appHandle.SetFocus(voicePrimaryFocusID())
			return nil
		}
		if (devLoading || connecting) && len(micOpts) == 0 {
			return nil
		}
		initFocusedRef.Current = true
		if len(micOpts) > 0 {
			appHandle.SetFocus("voice-mic-list")
		} else if len(spkOpts) > 0 {
			appHandle.SetFocus("voice-spk-list")
		} else {
			appHandle.SetFocus(voicePrimaryFocusID())
		}
		return nil
	}, sideBySide, narrowPane, devLoading, connecting, offline, pttDisabled, len(micOpts) > 0, len(spkOpts) > 0, anyVoiceModal)

	// Move focus to voicePrimaryFocusID before focus repair if voice-retry unmounts while focused.
	speechRetryVisible := speechErr != "" && !((offline || connecting) && voiceReply == nil)
	prevSpeechRetryModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevSpeechRetryModalOpenRef.Current
		prevSpeechRetryModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !voiceControlsVisible {
			speechRetryFocusedRef.Current = false
			return nil
		}
		if speechRetryFocusedRef.Current && !speechRetryVisible {
			speechRetryFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
			}
			return nil
		}
		if !speechRetryVisible {
			speechRetryFocusedRef.Current = false
		}
		return nil
	}, speechRetryVisible, voiceControlsVisible, anyVoiceModal, pttDisabled, sideBySide, p.focusSeq)

	// Move focus to voicePrimaryFocusID before focus repair if voice-host-toggle becomes hard-disabled or unmounts while focused.
	hostToggleHardDisabled := offline || hereState == nil || (!hereState.GetRunning() && !hereState.GetAvailable() && !hostVoiceSaving)
	prevHostToggleModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevHostToggleModalOpenRef.Current
		prevHostToggleModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !voiceControlsVisible {
			hostToggleFocusedRef.Current = false
			return nil
		}
		if hostToggleFocusedRef.Current && hostToggleHardDisabled {
			hostToggleFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
			}
			return nil
		}
		if hostToggleHardDisabled {
			hostToggleFocusedRef.Current = false
		}
		return nil
	}, hostToggleHardDisabled, voiceControlsVisible, anyVoiceModal, pttDisabled, sideBySide, p.focusSeq)

	// Move focus to voicePrimaryFocusID before focus repair if any Voice toggle or Engine/Phrase button
	// becomes hard-disabled while focused.
	speakRepliesHardDisabled := (offline || voiceReply == nil) && !isSaving("voice.speak_replies")
	sttEnabledHardDisabled := (offline || voiceReply == nil) && !isSaving("stt.enabled")
	wakeToggleHardDisabled := (offline || (voiceReply == nil && wakeStatus == nil)) && !isSaving("wake_word.enabled")
	chooseTTSHardDisabled := (offline || servicesReply == nil) && !isSaving(engineBusyKey("tts"))
	chooseSTTHardDisabled := (offline || servicesReply == nil) && !isSaving(engineBusyKey("stt"))
	chooseWakeHardDisabled := (offline || servicesReply == nil) && !isSaving(engineBusyKey("wake"))
	editPhraseHardDisabled := offline || (voiceReply == nil && wakeStatus == nil) || p.app.Client() == nil
	prevVoiceCtrlModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevVoiceCtrlModalOpenRef.Current
		prevVoiceCtrlModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !voiceControlsVisible {
			speakRepliesFocusedRef.Current = false
			sttEnabledFocusedRef.Current = false
			wakeToggleFocusedRef.Current = false
			chooseTTSFocusedRef.Current = false
			chooseSTTFocusedRef.Current = false
			chooseWakeFocusedRef.Current = false
			editPhraseFocusedRef.Current = false
			return nil
		}
		handoff := false
		if speakRepliesFocusedRef.Current && speakRepliesHardDisabled {
			speakRepliesFocusedRef.Current = false
			handoff = true
		}
		if sttEnabledFocusedRef.Current && sttEnabledHardDisabled {
			sttEnabledFocusedRef.Current = false
			handoff = true
		}
		if wakeToggleFocusedRef.Current && wakeToggleHardDisabled {
			wakeToggleFocusedRef.Current = false
			handoff = true
		}
		if chooseTTSFocusedRef.Current && chooseTTSHardDisabled {
			chooseTTSFocusedRef.Current = false
			handoff = true
		}
		if chooseSTTFocusedRef.Current && chooseSTTHardDisabled {
			chooseSTTFocusedRef.Current = false
			handoff = true
		}
		if chooseWakeFocusedRef.Current && chooseWakeHardDisabled {
			chooseWakeFocusedRef.Current = false
			handoff = true
		}
		if editPhraseFocusedRef.Current && editPhraseHardDisabled {
			editPhraseFocusedRef.Current = false
			handoff = true
		}
		if handoff {
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
			}
			return nil
		}
		if speakRepliesHardDisabled {
			speakRepliesFocusedRef.Current = false
		}
		if sttEnabledHardDisabled {
			sttEnabledFocusedRef.Current = false
		}
		if wakeToggleHardDisabled {
			wakeToggleFocusedRef.Current = false
		}
		if chooseTTSHardDisabled {
			chooseTTSFocusedRef.Current = false
		}
		if chooseSTTHardDisabled {
			chooseSTTFocusedRef.Current = false
		}
		if chooseWakeHardDisabled {
			chooseWakeFocusedRef.Current = false
		}
		if editPhraseHardDisabled {
			editPhraseFocusedRef.Current = false
		}
		return nil
	}, speakRepliesHardDisabled, sttEnabledHardDisabled, wakeToggleHardDisabled, chooseTTSHardDisabled, chooseSTTHardDisabled, chooseWakeHardDisabled, editPhraseHardDisabled, voiceControlsVisible, anyVoiceModal, pttDisabled, sideBySide, p.focusSeq)

	wakeInstallSpin := canInstallWake && wakeInst.Active && (wakeInst.Engine == "" || strings.EqualFold(wakeInst.Engine, activeWakeEng.GetName()))
	wakeInstallHardDisabled := offline || (wakeInst.Active && !wakeInstallSpin)
	// Move focus to voice-wake-toggle (or Refresh when offline) before focus repair if voice-install-wake finishes installing, disables, or unmounts while focused.
	prevWakeInstModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevWakeInstModalOpenRef.Current
		prevWakeInstModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		wasActive := prevWakeInstActiveRef.Current
		wasInstallable := prevCanInstallWakeRef.Current
		prevWakeInstActiveRef.Current = wakeInst.Active
		prevCanInstallWakeRef.Current = canInstallWake
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !voiceControlsVisible {
			wakeInstallBtnFocusedRef.Current = false
			return nil
		}
		if wakeInstallBtnFocusedRef.Current &&
			(wakeInstallHardDisabled || (wasActive && !wakeInst.Active) || (wasInstallable && !canInstallWake)) {
			wakeInstallBtnFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				target := "voice-wake-toggle"
				if offline || (voiceReply == nil && wakeStatus == nil) {
					target = voicePrimaryFocusID()
				}
				if wasModalOpen {
					pendingFocusRef.Current.Set(target, "", "")
					postModalPendingRef.Current = true
					markPaneFocus()
					return nil
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(target)
				}
			}
			return nil
		}
		if !canInstallWake || wakeInstallHardDisabled {
			wakeInstallBtnFocusedRef.Current = false
		}
		return nil
	}, wakeInst.Active, canInstallWake, wakeInstallHardDisabled, offline, pttDisabled, sideBySide, voiceControlsVisible, anyVoiceModal, p.focusSeq)

	// Move focus off voice-ptt-toggle or voice-ptt-end before focus repair if they disable offline or unmount while focused.
	prevPTTModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevPTTModalOpenRef.Current
		prevPTTModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		wasVisible := prevPTTEndVisibleRef.Current
		prevPTTEndVisibleRef.Current = pttShowEnd
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !voiceControlsVisible {
			pttEndFocusedRef.Current = false
			pttToggleFocusedRef.Current = false
			return nil
		}
		if pttToggleFocusedRef.Current && pttDisabled {
			pttToggleFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
				return nil
			}
		}
		if pttDisabled {
			pttToggleFocusedRef.Current = false
		}
		if wasVisible && !pttShowEnd && pttEndFocusedRef.Current {
			pttEndFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
				return nil
			}
		}
		if !pttShowEnd {
			pttEndFocusedRef.Current = false
		}
		return nil
	}, pttShowEnd, pttDisabled, sideBySide, voiceControlsVisible, anyVoiceModal, p.focusSeq)

	var selMicOpt *configv1.Option
	if len(micOpts) > 0 {
		idx := micIdx
		if idx < 0 || idx >= len(micOpts) {
			idx = 0
		}
		selMicOpt = micOpts[idx]
	}
	micApplyHardDisabled := offline || (!isSaving("wake_word.input_device") &&
		(selMicOpt == nil || (selMicOpt.GetCurrent() && !micDiverged) || selMicOpt.GetUnavailable()))

	var selSpkOpt *configv1.Option
	if len(spkOpts) > 0 {
		idx := spkIdx
		if idx < 0 || idx >= len(spkOpts) {
			idx = 0
		}
		selSpkOpt = spkOpts[idx]
	}
	spkApplyHardDisabled := offline || (!isSaving("voice.here.output_device") &&
		(selSpkOpt == nil || selSpkOpt.GetCurrent() || selSpkOpt.GetUnavailable()))

	canApplyFocusedDevice := ((micFocused || micApplyFocused) && !micApplyHardDisabled) ||
		((spkFocused || spkApplyFocused) && !spkApplyHardDisabled)
	onSubContextRef := m.UseRef(c, p.onSubContext)
	onSubContextRef.Current = p.onSubContext
	voiceSubCtx := "voice:controls"
	if !sideBySide {
		if narrowPane == "devices" {
			if canApplyFocusedDevice {
				voiceSubCtx = "voice:devices"
			} else {
				voiceSubCtx = "voice:devices:readonly"
			}
		} else if voiceToggleFocused {
			voiceSubCtx = "voice:controls:toggle"
		}
	} else if micFocused || spkFocused || micApplyFocused || spkApplyFocused {
		if canApplyFocusedDevice {
			voiceSubCtx = "voice:devices:wide"
		} else {
			voiceSubCtx = "voice:devices:wide:readonly"
		}
	} else if voiceToggleFocused {
		voiceSubCtx = "voice:controls:toggle"
	}
	m.UseLayoutEffect(c, func() m.Cleanup {
		if onSubContextRef.Current != nil {
			onSubContextRef.Current(voiceSubCtx)
		}
		return nil
	}, voiceSubCtx, p.onSubContext != nil)

	// Move focus off voice-mic-list, voice-spk-list, voice-mic-apply, voice-spk-apply,
	// voice-mic-retry, or voice-spk-retry before focus repair if disabled or unmounted while focused.
	devicesVisible := sideBySide || narrowPane == "devices"
	micRetryVisible := !connecting && !devLoading && !offline && len(micOpts) == 0
	spkRetryVisible := !connecting && !devLoading && !offline && len(spkOpts) == 0
	prevDevCtrlModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevDevCtrlModalOpenRef.Current
		prevDevCtrlModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}
		if !devicesVisible {
			micListFocusedRef.Current = false
			spkListFocusedRef.Current = false
			micApplyFocusedRef.Current = false
			spkApplyFocusedRef.Current = false
			micRetryFocusedRef.Current = false
			spkRetryFocusedRef.Current = false
			return nil
		}
		devRefreshID := "voice-dev-refresh-sm"
		if sideBySide {
			devRefreshID = "voice-dev-refresh"
		}
		if micListFocusedRef.Current && len(micOpts) == 0 {
			micListFocusedRef.Current = false
			setMicFocused(false)
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					switch {
					case len(spkOpts) > 0:
						appHandle.SetFocus("voice-spk-list")
					case micRetryVisible:
						appHandle.SetFocus("voice-mic-retry")
					case spkRetryVisible:
						appHandle.SetFocus("voice-spk-retry")
					default:
						appHandle.SetFocus(devRefreshID)
					}
				}
				return nil
			}
		}
		if spkListFocusedRef.Current && len(spkOpts) == 0 {
			spkListFocusedRef.Current = false
			setSpkFocused(false)
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					switch {
					case len(micOpts) > 0:
						appHandle.SetFocus("voice-mic-list")
					case spkRetryVisible:
						appHandle.SetFocus("voice-spk-retry")
					case micRetryVisible:
						appHandle.SetFocus("voice-mic-retry")
					default:
						appHandle.SetFocus(devRefreshID)
					}
				}
				return nil
			}
		}
		if micApplyFocusedRef.Current && micApplyHardDisabled {
			micApplyFocusedRef.Current = false
			setMicApplyFocused(false)
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					if len(micOpts) > 0 {
						appHandle.SetFocus("voice-mic-list")
					} else {
						appHandle.SetFocus(devRefreshID)
					}
				}
				return nil
			}
		}
		if spkApplyFocusedRef.Current && spkApplyHardDisabled {
			spkApplyFocusedRef.Current = false
			setSpkApplyFocused(false)
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					if len(spkOpts) > 0 {
						appHandle.SetFocus("voice-spk-list")
					} else {
						appHandle.SetFocus(devRefreshID)
					}
				}
				return nil
			}
		}
		if micRetryFocusedRef.Current && !micRetryVisible {
			micRetryFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(devRefreshID)
				}
				return nil
			}
		}
		if spkRetryFocusedRef.Current && !spkRetryVisible {
			spkRetryFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(devRefreshID)
				}
				return nil
			}
		}
		if len(micOpts) == 0 {
			micListFocusedRef.Current = false
		}
		if len(spkOpts) == 0 {
			spkListFocusedRef.Current = false
		}
		if micApplyHardDisabled {
			micApplyFocusedRef.Current = false
		}
		if spkApplyHardDisabled {
			spkApplyFocusedRef.Current = false
		}
		if !micRetryVisible {
			micRetryFocusedRef.Current = false
		}
		if !spkRetryVisible {
			spkRetryFocusedRef.Current = false
		}
		return nil
	}, micApplyHardDisabled, spkApplyHardDisabled, micRetryVisible, spkRetryVisible, devicesVisible, sideBySide, len(micOpts) > 0, len(spkOpts) > 0, anyVoiceModal, p.focusSeq)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyVoiceModal || anyUIModalOpen() || ev.DefaultPrevented() || ev.PropagationStopped() {
			return
		}
		syncTopBarFocus(false)
		if paneFocusedRef.Current.Load() && !sideBySide && narrowPane == "devices" && ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			pendingFocusRef.Current.Set("voice-ptt-toggle", "", "voice-pane-voice")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("voice-pane-voice")
			}
			setNarrowPane("voice")
		}
	})

	// Build left column: 4 hairline-separated editorial sections for Voice, TTS, STT, and Wake Word.
	leftTopPad := L.PaneY
	if L.PaneX >= 2 {
		leftTopPad = max(1, L.PaneY)
	}
	leftBotPadStatic := max(1, L.PaneY)
	leftBotPadScroll := max(1, L.PaneY)
	toggleTopPad := 0
	leftGap := L.GapBlock
	if shortH {
		leftGap = 0
	}
	var leftNodes []m.Node
	var divIndices []int
	estLeftH := leftTopPad + leftBotPadStatic
	appendLeftDivider := func() {
		divIndices = append(divIndices, len(leftNodes))
		divKey := fmt.Sprintf("voice-div-%d", len(divIndices))
		leftNodes = append(leftNodes, m.Divider().Key(divKey))
		estLeftH++
	}
	if connecting && voiceReply == nil {
		padB := 0
		if leftGap == 0 {
			padB = 1
		}
		leftNodes = append(leftNodes, m.Box(m.Props{Key: "voice-status-spin", Style: m.NewStyle().WPct(100).PadTRBL(0, 0, padB, 0)},
			m.Spinner(m.SpinnerProps{Label: "Connecting to server…", Role: m.RolePrimary}),
		))
		estLeftH += 1 + padB
	} else if !offline && speechLoading && voiceReply == nil {
		padB := 0
		if leftGap == 0 {
			padB = 1
		}
		leftNodes = append(leftNodes, m.Box(m.Props{Key: "voice-status-spin", Style: m.NewStyle().WPct(100).PadTRBL(0, 0, padB, 0)},
			m.Spinner(m.SpinnerProps{Label: "Loading voice status…", Role: m.RolePrimary}),
		))
		estLeftH += 1 + padB
	}
	if speechRetryVisible {
		padB := 0
		if leftGap == 0 {
			padB = 1
		}
		leftNodes = append(leftNodes, m.Box(m.Props{Key: "voice-speech-err", Style: m.NewStyle().WPct(100).PadTRBL(0, 0, padB, 0)},
			m.HStack(
				m.Text(speechErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { speechRetryFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						speechRetryFocusedRef.Current = false
					},
				}, uiBtn("voice-retry", "Retry", m.ButtonFlat, m.RolePrimary, false, func() {
					if p.app.Client() != nil {
						speechRetryFocusedRef.Current = false
						if appHandle.SetFocus != nil {
							appHandle.SetFocus(voicePrimaryFocusID())
						}
					}
					explicitReloadSpeech()
				})),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		))
		estLeftH += max(1, estimateWrappedLines(max(16, leftTextW-m.StringWidth("Retry")-4-L.GapInline), speechErr)) + padB
	}

	// Section 1: Push-to-Talk and Host Voice controls.
	{
		pttGlyph, pttLabel, pttFG := "◦", "Idle", th.FGSecondary
		if ptt.Active {
			pttGlyph, pttLabel, pttFG = "●", cmp.Or(ptt.Stage, "Active"), th.Success
		} else if ptt.Error != "" {
			pttGlyph, pttLabel, pttFG = "!", "Error", th.Error
		}

		reqSwitchSeq := link.ProfileSwitchSeq
		expectActive := ptt.Active
		isStoppingStage := ptt.Active && !pttShowEnd

		pttBtn := m.Box(m.Props{
			Key:            "voice-act-ptt",
			Style:          m.NewStyle().Fixed(),
			OnFocusCapture: func(*m.FocusEvent) { pttToggleFocusedRef.Current = true },
			OnBlurCapture: func(*m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				pttToggleFocusedRef.Current = false
			},
		}, uiBtn("voice-ptt-toggle", pttBtnLabel, m.ButtonSolid, pttBtnRole, pttDisabled, func() {
			if !p.app.CheckProfileSeq(reqSwitchSeq) {
				return
			}
			if isStoppingStage {
				p.app.StopVoice()
				return
			}
			p.app.ToggleVoiceFor(reqSwitchSeq, expectActive)
		}))
		actionBtns := []m.Node{pttBtn}
		actionW := m.StringWidth(pttBtnLabel) + 4
		if pttShowEnd {
			actionBtns = append(actionBtns, m.Box(m.Props{
				Key:            "voice-act-end",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { pttEndFocusedRef.Current = true },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					pttEndFocusedRef.Current = false
				},
			}, uiBtn("voice-ptt-end", "End", m.ButtonText, m.RoleDanger, false, func() {
				if !p.app.CheckProfileSeq(reqSwitchSeq) {
					return
				}
				pttEndFocusedRef.Current = false
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
				p.app.StopVoice()
			})))
			actionW += L.GapTextBtn + m.StringWidth("End")
		}
		if hereState != nil {
			hBtnLabel := "Host Voice"
			hBtnRole := m.RoleDefault
			hostSaving := hostVoiceSaving
			hDisabled := offline || !hereState.GetAvailable() || hostSaving
			if hereState.GetRunning() {
				hBtnLabel = "Stop Host"
				hBtnRole = m.RoleWarning
				hDisabled = offline || hostSaving
			}
			actionBtns = append(actionBtns, m.Box(m.Props{
				Key:            "voice-act-host",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { hostToggleFocusedRef.Current = true },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					hostToggleFocusedRef.Current = false
				},
			}, uiBtnLoading("voice-host-toggle", hBtnLabel, m.ButtonText, hBtnRole, hDisabled, hostSaving, func() {
				toggleHostVoice()
			})))
			actionW += L.GapTextBtn + m.StringWidth(hBtnLabel)
			if hostSaving {
				actionW += 2
			}
		}

		pttStatusNode := statusDotTrunc(th, pttGlyph, pttLabel, pttFG, pttFG, m.Color{})
		hdrEstW := m.StringWidth("Push-to-Talk") + L.GapInline + 2 + m.StringWidth(pttLabel)
		if hereState != nil && hereState.GetRunning() {
			hostLive := "Host: " + voiceStageLabel(hereState.GetStage())
			pttStatusNode = m.HStack(
				pttStatusNode,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				m.Text(hostLive, m.NewStyle().FGColor(th.Success).MinW(0).Truncate()),
			).Gap(1).Style(m.NewStyle().MinW(0).Align(m.AlignCenter).Clip())
			hdrEstW += 3 + m.StringWidth(hostLive)
		}
		hdr := []m.Node{
			m.Text("Push-to-Talk", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText().Fixed()),
			pttStatusNode,
		}
		inlineActions := leftTextW >= hdrEstW+actionW+L.GapInline

		var statusNotes []m.Node
		statusNoteH := 0
		if ptt.Error != "" {
			errLine := cleanVoiceGuidance(ptt.Error)
			statusNotes = append(statusNotes, m.Text(errLine, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			statusNoteH += estimateWrappedLines(leftTextW, errLine)
		}
		if hint, isWarn := compactHostHint(hereState); hint != "" && (isWarn || ptt.Error == "") {
			noteColor := th.FGSecondary
			if isWarn {
				noteColor = th.Warning
			}
			statusNotes = append(statusNotes, m.Text(hint, m.NewStyle().FGColor(noteColor).WrapMode(m.WrapWord)))
			statusNoteH += estimateWrappedLines(leftTextW, hint)
		}

		var rows []m.Node
		secH := 0
		if inlineActions {
			rows = []m.Node{
				m.HStack(
					m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					m.HStack(actionBtns...).Gap(L.GapTextBtn).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			}
			secH = 1
		} else {
			actionRow := m.Box(
				m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
				wrapTextActionRow(L, actionBtns...),
			)
			rows = []m.Node{
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()),
				actionRow,
			}
			actionRows := 1
			if len(actionBtns) > 1 && leftTextW < actionW {
				actionRows = 2
			}
			secH = 1 + 1 + actionRows
			if actionRows > 1 {
				secH += L.GapWrapY
			}
		}
		if len(statusNotes) > 0 {
			rows = append(rows, statusNotes...)
			secH += statusNoteH
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("voice-sec-ptt"))
		estLeftH += secH
	}

	appendLeftDivider()

	// Section 2: Text-to-Speech (TTS).
	{
		sp := voiceReply.GetSpeaking()
		ttsFallback := "Automatic"
		if sp != nil && sp.GetHindrance() != nil {
			ttsFallback = "Not configured"
		}
		ttsName := voiceProviderName(ttsFallback, sp.GetTitle(), sp.GetVoice())
		rawTTSState := state.CleanText(sp.GetState())
		ttsReady := sp != nil && sp.GetReady()
		ttsExtraTag := ""
		var ttsStatusNode m.Node
		if sp == nil {
			if connecting {
				ttsStatusNode = statusDotTrunc(th, "◦", "Connecting", th.FGSecondary, th.FGSecondary, m.Color{})
			} else if !offline {
				ttsStatusNode = statusDotTrunc(th, "◦", cmp.Or(rawTTSState, "Not configured"), th.FGSecondary, th.FGSecondary, m.Color{})
			}
		} else if ttsReady {
			ttsStatusNode = statusDotTrunc(th, "●", ttsName, th.Success, th.FG, m.Color{})
			if rawTTSState != "" &&
				!strings.EqualFold(rawTTSState, "ready") &&
				!strings.EqualFold(rawTTSState, "available") &&
				!strings.EqualFold(rawTTSState, ttsName) {
				ttsExtraTag = rawTTSState
			}
		} else {
			if rawTTSState == "" || strings.EqualFold(rawTTSState, "unknown") {
				rawTTSState = "Not ready"
			}
			ttsStatusNode = statusDotTrunc(th, "!", rawTTSState, th.Warning, th.Warning, m.Color{})
		}
		ttsCompactBreak := voiceHeaderCompactBreak
		if ttsExtraTag != "" && sp.GetStreams() {
			ttsCompactBreak = max(ttsCompactBreak, 64)
		}
		compactVoiceHdr := leftTextW < ttsCompactBreak
		ttsTitleSt := m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Fixed().NoWrapText()
		if leftTextW < 46 {
			ttsTitleSt = m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()
		}
		var ttsMeta []m.Node
		if !ttsReady && sp != nil && ttsName != "Not configured" && !strings.EqualFold(ttsName, rawTTSState) {
			ttsMeta = append(ttsMeta, m.Text(ttsName, m.NewStyle().FGColor(th.FG).MinW(0).Truncate()))
		}
		if ttsExtraTag != "" {
			if len(ttsMeta) > 0 {
				ttsMeta = append(ttsMeta, m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()))
			}
			ttsMeta = append(ttsMeta, m.Text(ttsExtraTag, m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()))
		}
		if sp.GetStreams() {
			if len(ttsMeta) > 0 {
				ttsMeta = append(ttsMeta, m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()))
			}
			ttsMeta = append(ttsMeta, statusTag(th, "Streams", th.Primary))
		}
		ttsStatusGroup := ttsStatusNode
		if !compactVoiceHdr && len(ttsMeta) > 0 {
			statusParts := make([]m.Node, 0, 2+len(ttsMeta))
			statusParts = append(statusParts,
				ttsStatusNode,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
			)
			statusParts = append(statusParts, ttsMeta...)
			ttsStatusGroup = m.HStack(statusParts...).Gap(1).Style(m.NewStyle().MinW(0).Align(m.AlignCenter).Clip())
		}
		hdr := []m.Node{
			m.Text("Text-to-Speech", ttsTitleSt),
		}
		if ttsStatusGroup != nil {
			hdr = append(hdr, ttsStatusGroup)
		}
		ttsSaving := isSaving(engineBusyKey("tts"))
		rows := []m.Node{
			m.HStack(
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { chooseTTSFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						chooseTTSFocusedRef.Current = false
					},
				}, uiBtnLoading("voice-choose-tts", "Engine", m.ButtonText, m.RoleDefault, offline || servicesReply == nil || ttsSaving, ttsSaving, func() {
					openEngineModal("tts")
				})),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("voice-tts-hdr"),
		}
		secH := 1
		if sp == nil && offline {
			offMsg := "Not connected to server."
			rows = append(rows, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("voice-tts-offline"))
			secH += estimateWrappedLines(leftTextW, offMsg)
		}
		if compactVoiceHdr && len(ttsMeta) > 0 {
			rows = append(rows, m.HStack(ttsMeta...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(1, 0).WrapItems().Align(m.AlignCenter)).Key("voice-tts-meta"))
			secH++
		}
		speakOn := voiceReply.GetMode().GetSpeak()
		speakToggle := uiSwitchBusy("voice-speak-replies", speakOn, offline || voiceReply == nil, isSaving("voice.speak_replies"), "Speak replies", func(v bool) {
			saveConfigValue("voice.speak_replies", "Speak replies", v, "")
		})
		rows = append(rows, m.Box(m.Props{
			Key:   "voice-tts-toggle",
			Style: m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				speakRepliesFocusedRef.Current = true
				setVoiceToggleFocus("voice-speak-replies")
			},
			OnBlurCapture: func(*m.FocusEvent) {
				clearVoiceToggleFocus("voice-speak-replies")
				if anyUIModalOpen() {
					return
				}
				speakRepliesFocusedRef.Current = false
			},
		}, speakToggle))
		secH += 1 + toggleTopPad
		if h := sp.GetHindrance(); h != nil && !isRedundantSpeechHindrance(h.GetCause(), h.GetInstall()) {
			line := cleanVoiceGuidance(h.GetCause())
			rawInst := strings.TrimSpace(state.CleanText(h.GetInstall()))
			if inst := formatVoiceInstallHint(rawInst); inst != "" && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(rawInst, "."))) && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(inst, "."))) {
				line += " " + inst
			}
			rows = append(rows, m.Text(line, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("voice-tts-hindrance"))
			secH += estimateWrappedLines(leftTextW, line)
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("voice-sec-tts"))
		estLeftH += secH
	}

	appendLeftDivider()

	// Section 3: Speech-to-Text (STT).
	{
		rec := voiceReply.GetRecognition()
		sttFallback := "Automatic"
		if rec != nil && rec.GetHindrance() != nil {
			sttFallback = "Not configured"
		}
		sttName := voiceProviderName(sttFallback, rec.GetTitle(), rec.GetProvider())
		rawSTTState := state.CleanText(rec.GetState())
		sttReady := false
		var sttStatusNode m.Node
		if rec == nil {
			if connecting {
				sttStatusNode = statusDotTrunc(th, "◦", "Connecting", th.FGSecondary, th.FGSecondary, m.Color{})
			} else if !offline {
				sttStatusNode = statusDotTrunc(th, "◦", cmp.Or(rawSTTState, "Not configured"), th.FGSecondary, th.FGSecondary, m.Color{})
			}
		} else {
			provTrim := strings.TrimSpace(rec.GetProvider())
			if !rec.GetEnabled() {
				sttStatusNode = statusDotTrunc(th, "◦", "Off", th.FGSecondary, th.FGSecondary, m.Color{})
			} else if rec.GetHindrance() == nil && provTrim != "" && !strings.EqualFold(provTrim, "none") {
				sttReady = true
				sttStatusNode = statusDotTrunc(th, "●", sttName, th.Success, th.FG, m.Color{})
			} else {
				if rawSTTState == "" || strings.EqualFold(rawSTTState, "unknown") {
					rawSTTState = "Not ready"
				}
				sttStatusNode = statusDotTrunc(th, "!", rawSTTState, th.Warning, th.Warning, m.Color{})
			}
		}
		compactVoiceHdr := leftTextW < voiceHeaderCompactBreak
		sttTitleSt := m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Fixed().NoWrapText()
		if leftTextW < 46 {
			sttTitleSt = m.NewStyle().FGColor(th.FGHighlightStrong).Bold().MinW(0).Truncate()
		}
		var sttMeta []m.Node
		if !sttReady && rec != nil && rec.GetEnabled() && sttName != "Not configured" && !strings.EqualFold(sttName, rawSTTState) {
			sttMeta = append(sttMeta, m.Text(sttName, m.NewStyle().FGColor(th.FG).MinW(0).Truncate()))
		}
		if rec.GetLive() {
			if len(sttMeta) > 0 {
				sttMeta = append(sttMeta, m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()))
			}
			sttMeta = append(sttMeta, statusTag(th, "Live", th.Primary))
		}
		sttStatusGroup := sttStatusNode
		if !compactVoiceHdr && len(sttMeta) > 0 {
			statusParts := make([]m.Node, 0, 2+len(sttMeta))
			statusParts = append(statusParts,
				sttStatusNode,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
			)
			statusParts = append(statusParts, sttMeta...)
			sttStatusGroup = m.HStack(statusParts...).Gap(1).Style(m.NewStyle().MinW(0).Align(m.AlignCenter).Clip())
		}
		hdr := []m.Node{
			m.Text("Speech-to-Text", sttTitleSt),
		}
		if sttStatusGroup != nil {
			hdr = append(hdr, sttStatusGroup)
		}
		sttSaving := isSaving(engineBusyKey("stt"))
		rows := []m.Node{
			m.HStack(
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
				m.Box(m.Props{
					Style:          m.NewStyle().Fixed(),
					OnFocusCapture: func(*m.FocusEvent) { chooseSTTFocusedRef.Current = true },
					OnBlurCapture: func(*m.FocusEvent) {
						if anyUIModalOpen() {
							return
						}
						chooseSTTFocusedRef.Current = false
					},
				}, uiBtnLoading("voice-choose-stt", "Engine", m.ButtonText, m.RoleDefault, offline || servicesReply == nil || sttSaving, sttSaving, func() {
					openEngineModal("stt")
				})),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("voice-stt-hdr"),
		}
		secH := 1
		if rec == nil && offline {
			offMsg := "Not connected to server."
			rows = append(rows, m.Text(offMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("voice-stt-offline"))
			secH += estimateWrappedLines(leftTextW, offMsg)
		}
		if compactVoiceHdr && len(sttMeta) > 0 {
			rows = append(rows, m.HStack(sttMeta...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(1, 0).WrapItems().Align(m.AlignCenter)).Key("voice-stt-meta"))
			secH++
		}
		sttOn := voiceReply.GetRecognition().GetEnabled()
		sttToggle := uiSwitchBusy("voice-stt-enabled", sttOn, offline || voiceReply == nil, isSaving("stt.enabled"), "Enabled", func(v bool) {
			saveConfigValue("stt.enabled", "Speech-to-text", v, "")
		})
		rows = append(rows, m.Box(m.Props{
			Key:   "voice-stt-toggle",
			Style: m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				sttEnabledFocusedRef.Current = true
				setVoiceToggleFocus("voice-stt-enabled")
			},
			OnBlurCapture: func(*m.FocusEvent) {
				clearVoiceToggleFocus("voice-stt-enabled")
				if anyUIModalOpen() {
					return
				}
				sttEnabledFocusedRef.Current = false
			},
		}, sttToggle))
		secH += 1 + toggleTopPad
		sttHintShown := false
		if h := rec.GetHindrance(); h != nil && !isRedundantSpeechHindrance(h.GetCause(), h.GetInstall()) {
			line := cleanVoiceGuidance(h.GetCause())
			rawInst := strings.TrimSpace(state.CleanText(h.GetInstall()))
			if inst := formatVoiceInstallHint(rawInst); inst != "" && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(rawInst, "."))) && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(inst, "."))) {
				line += " " + inst
			}
			rows = append(rows, m.Text(line, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key("voice-stt-hindrance"))
			secH += estimateWrappedLines(leftTextW, line)
			sttHintShown = true
		}
		if !sttHintShown && rec != nil && rec.GetEnabled() && !sttReady {
			hint := "Choose a Speech-to-Text engine to enable voice input."
			rows = append(rows, m.Text(hint, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key("voice-stt-hint"))
			secH += estimateWrappedLines(leftTextW, hint)
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("voice-sec-stt"))
		estLeftH += secH
	}

	appendLeftDivider()

	// Section 4: Wake Word status and controls.
	wk := voiceReply.GetWake()
	defaultWakePhrase := "hey icebath"
	if prof := strings.ToLower(strings.TrimSpace(p.profile)); prof != "" && prof != "default" && (wk == nil || wk.GetRouting()) {
		defaultWakePhrase = "hey " + prof
	}
	rawWakePhrase := cmp.Or(state.CleanText(wakeStatus.GetPhrase()), state.CleanText(wk.GetPhrase()))
	wakePhrase := cmp.Or(rawWakePhrase, defaultWakePhrase)
	wakeIsDefault := rawWakePhrase == "" || strings.EqualFold(rawWakePhrase, defaultWakePhrase)
	{
		wakeEnabled := wk.GetEnabled()
		if wakeStatus != nil {
			wakeEnabled = wakeStatus.GetEnabled()
		}
		wakeEngine := voiceProviderName("Automatic", wakeStatus.GetProvider(), wk.GetProvider())
		wGlyph, wFG := "◦", th.FGSecondary
		wListening := false
		switch {
		case wakeStatus != nil && wakeStatus.GetListening():
			wGlyph, wFG, wListening = "●", th.Success, true
		case wakeEnabled && wakeStatus != nil && wakeStatus.GetAvailable():
			wGlyph, wFG = "●", th.Success
		case wakeEnabled:
			wGlyph, wFG = "!", th.Warning
		}

		wakeHdrW := m.StringWidth("Wake Word")
		var wakeStatusNode m.Node
		if wk == nil && wakeStatus == nil && connecting {
			wakeStatusNode = statusDotTrunc(th, "◦", "Connecting", th.FGSecondary, th.FGSecondary, m.Color{})
			wakeHdrW += L.GapInline + 2 + m.StringWidth("Connecting")
		} else if !(wk == nil && wakeStatus == nil && offline) {
			wakeSummary := fmt.Sprintf("%s (%q)", wakeEngine, wakePhrase)
			wakeStatusNode = statusDotTrunc(th, wGlyph, wakeSummary, wFG, th.FG, m.Color{})
			wakeHdrW += L.GapInline + 2 + m.StringWidth(wakeSummary)
			if wListening {
				wakeStatusNode = m.HStack(
					wakeStatusNode,
					m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
					m.Text("Listening", m.NewStyle().FGColor(th.Success).Fixed().NoWrapText()),
				).Gap(1).Style(m.NewStyle().MinW(0).Align(m.AlignCenter).Clip())
				wakeHdrW += 3 + m.StringWidth("Listening")
			}
		}
		hdr := []m.Node{
			m.Text("Wake Word", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Fixed().NoWrapText()),
		}
		if wakeStatusNode != nil {
			hdr = append(hdr, wakeStatusNode)
		}

		var wakeBtnNodes []m.Node
		wakeEngineSaving := isSaving(engineBusyKey("wake"))
		wakeBtnsW := m.StringWidth("Engine") + L.GapTextBtn + m.StringWidth("Phrase")
		if wakeEngineSaving {
			wakeBtnsW += 2
		}
		if canInstallWake {
			engName := activeWakeEng.GetName()
			wakeBtnNodes = append(wakeBtnNodes, m.Box(m.Props{
				Key:            "voice-wake-install",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { wakeInstallBtnFocusedRef.Current = true },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					wakeInstallBtnFocusedRef.Current = false
				},
			}, uiBtnLoading(
				"voice-install-wake",
				"Install",
				m.ButtonFlat,
				m.RolePrimary,
				offline || wakeInst.Active,
				wakeInstallSpin,
				func() {
					markFocusMoved()
					startWakeInstall(engName)
				},
			)))
			wakeBtnsW += L.GapTextBtn + m.StringWidth("Install") + 4
			if wakeInstallSpin {
				wakeBtnsW += 2
			}
		}
		wakeBtnNodes = append(wakeBtnNodes,
			m.Box(m.Props{
				Key:            "voice-wake-engine",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { chooseWakeFocusedRef.Current = true },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					chooseWakeFocusedRef.Current = false
				},
			}, uiBtnLoading("voice-choose-wake", "Engine", m.ButtonText, m.RoleDefault, offline || servicesReply == nil || wakeEngineSaving, wakeEngineSaving, func() {
				openEngineModal("wake")
			})),
			m.Box(m.Props{
				Key:            "voice-wake-phrase",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { editPhraseFocusedRef.Current = true },
				OnBlurCapture: func(*m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					editPhraseFocusedRef.Current = false
				},
			}, uiBtn("voice-edit-phrase", "Phrase", m.ButtonText, m.RoleDefault, offline || (voiceReply == nil && wakeStatus == nil) || p.app.Client() == nil, func() {
				if anyVoiceModal || anyUIModalOpen() {
					return
				}
				markFocusMoved()
				phraseGateRef.Current.invalidate()
				if wakeIsDefault {
					setPhraseDraft("")
				} else {
					setPhraseDraft(wakePhrase)
				}
				updatePhraseState(func(voicePhraseState) voicePhraseState {
					return voicePhraseState{open: true}
				})
			})),
		)
		wakeBtns := m.HStack(wakeBtnNodes...).Gap(L.GapTextBtn).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		wakeToggle := m.Box(m.Props{
			Style: m.NewStyle().MinW(0),
			OnFocusCapture: func(*m.FocusEvent) {
				wakeToggleFocusedRef.Current = true
				setVoiceToggleFocus("voice-wake-toggle")
			},
			OnBlurCapture: func(*m.FocusEvent) {
				clearVoiceToggleFocus("voice-wake-toggle")
				if anyUIModalOpen() {
					return
				}
				wakeToggleFocusedRef.Current = false
			},
		}, uiSwitchBusy("voice-wake-toggle", wakeEnabled, offline || (voiceReply == nil && wakeStatus == nil), isSaving("wake_word.enabled"), "Wake enabled", func(v bool) {
			saveConfigValue("wake_word.enabled", "Wake word", v, "")
		}))
		wakeHint := compactWakeHint(wakeStatus, activeWakeEng, canInstallWake)
		wakeToggleW := 3 + m.StringWidth("Wake enabled")

		var rows []m.Node
		secH := 0
		if leftTextW >= wakeHdrW+wakeBtnsW+L.GapInline {
			var row2 m.Node
			row2Lines := 1
			if wakeHint == "" {
				row2 = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0)}, wakeToggle)
			} else if wakeToggleW+3+m.StringWidth(wakeHint) <= leftTextW {
				row2 = m.HStack(
					wakeToggle,
					m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
					m.Text(wakeHint, m.NewStyle().FGColor(th.Warning).MinW(0).Truncate()),
				).Gap(1).Style(m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0).Align(m.AlignCenter))
			} else {
				row2 = m.VStack(
					wakeToggle,
					m.Text(wakeHint, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)),
				).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0))
				row2Lines = 1 + estimateWrappedLines(leftTextW, wakeHint)
			}
			rows = []m.Node{
				m.HStack(
					m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					wakeBtns,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				row2,
			}
			secH = 1 + toggleTopPad + row2Lines
		} else {
			rows = []m.Node{
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()),
				m.HStack(
					wakeToggle,
					wakeBtns,
				).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0).GapXY(L.GapCol, L.GapWrapY).Justify(m.JustifySpaceBetween).WrapItems().Align(m.AlignCenter)),
			}
			secH = 2 + toggleTopPad
			if leftTextW < wakeToggleW+L.GapCol+wakeBtnsW {
				secH += 1 + L.GapWrapY
			}
			if wakeHint != "" {
				rows = append(rows, m.Text(wakeHint, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				secH += estimateWrappedLines(leftTextW, wakeHint)
			}
		}
		if wakeInst.Active {
			stepLabel := cmp.Or(cleanVoiceGuidance(wakeInst.Step), "Installing wake engine…")
			rows = append(rows, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).GapAll(1).Clip(),
			},
				m.Spinner(m.SpinnerProps{Role: m.RolePrimary, Style: m.NewStyle().Fixed()}),
				m.Text(stepLabel, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).NoWrapText().Truncate()),
			))
			secH++
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("voice-sec-wake"))
		estLeftH += secH
	}
	estLeftH += max(0, len(leftNodes)-1) * leftGap
	if leftGap == 0 && len(divIndices) > 0 {
		nDiv := len(divIndices)
		if estLeftH+2*nDiv <= availH {
			for i, idx := range divIndices {
				leftNodes[idx] = m.Box(m.Props{
					Key:   fmt.Sprintf("voice-div-%d", i+1),
					Style: m.NewStyle().WPct(100).Fixed().PadXY(0, 1),
				}, m.Divider())
			}
			estLeftH += 2 * nDiv
		}
	}
	leftScrolls := estLeftH > availH
	compactDevDivider := winH <= 26

	// Helper to render one populated selectable audio device list (Microphone or Speaker).
	renderDevicePicker := func(
		idPrefix, heading string,
		settingKeys []string,
		emptyText, note string,
		allowResync bool,
		opts []*configv1.Option,
		selIdx int,
		setSelIdx func(int),
		listFocused bool,
		setListFocused func(bool),
		listFocusedRef *m.Ref[bool],
		applyFocused bool,
		setApplyFocused func(bool),
		applyFocusedRef *m.Ref[bool],
		retryFocusedRef *m.Ref[bool],
		stagedRef *atomic.Pointer[stagedDeviceChoice],
		justSavedRef *atomic.Bool,
		pickSeqRef *atomic.Uint64,
		autoFocus bool,
		flush bool,
		outerScrolls bool,
		listH int,
	) m.Node {
		busyKey := idPrefix
		if len(settingKeys) > 0 {
			busyKey = settingKeys[0]
		}
		if selIdx < 0 || selIdx >= len(opts) {
			selIdx = 0
		}
		activeTitle := "Default"
		for _, o := range opts {
			if o.GetCurrent() {
				activeTitle = cmp.Or(state.CleanText(o.GetTitle()), state.CleanText(o.GetValue()), "Default")
				break
			}
		}
		var selOpt *configv1.Option
		if len(opts) > 0 {
			selOpt = opts[selIdx]
		}
		recordPick := func(o *configv1.Option) {
			devMuRef.Current.Lock()
			justSavedRef.Store(false)
			if o != nil && !o.GetCurrent() {
				stagedRef.Store(&stagedDeviceChoice{val: o.GetValue()})
			} else {
				stagedRef.Store(nil)
			}
			pickSeqRef.Add(1)
			devMuRef.Current.Unlock()
		}
		applyOpt := func(o *configv1.Option) {
			if o == nil || o.GetUnavailable() || (o.GetCurrent() && !allowResync) || isSaving(busyKey) {
				return
			}
			reqProfile := p.profile
			reqSwitchSeq := link.ProfileSwitchSeq
			tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
			if !mountedRef.Current.Load() ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!tokOK || tokSeq != reqSwitchSeq ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				return
			}
			title := cmp.Or(state.CleanText(o.GetTitle()), state.CleanText(o.GetValue()), "Default")
			saveConfigKeys(settingKeys, busyKey, heading, o.GetValue(), "Selected "+title+".", reloadAllIfGen, true, func(gen uint64) {
				var seq uint64
				devMuRef.Current.Lock()
				if mountedRef.Current.Load() &&
					voiceGenRef.Current.Load() == gen &&
					curProfileRef.Current.Load() == reqProfile &&
					curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
					p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) &&
					p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq {
					justSavedRef.Store(true)
					seq = devSeqRef.Current.Add(1)
				}
				devMuRef.Current.Unlock()
				if seq != 0 {
					updateDevIfCurrent(seq, func(st *voiceDevicesState) {
						st.loading = false
					})
				}
			})
		}

		visH := min(max(1, listH), max(1, len(opts)))
		listScrolls := visH >= 2 && len(opts) > visH
		hasSystemDefault := false
		for _, opt := range opts {
			t := strings.ToLower(strings.TrimSpace(state.CleanText(opt.GetTitle())))
			if opt.GetValue() == "" || strings.HasPrefix(t, "default ") {
				hasSystemDefault = true
				break
			}
		}
		hdrLeftPad, hdrRightPad := 0, 1
		hdrBotPad := 1
		if compactDevDivider {
			hdrBotPad = 0
		}
		rowLeftPad, rowRightPad := 0, 0
		sectionRightPad := L.PaneX
		if flush {
			hdrLeftPad = L.PaneX
			rowLeftPad = max(0, L.PaneX-2)
			if outerScrolls {
				hdrRightPad = 0
				rowRightPad = 0
				sectionRightPad = 0
			} else {
				hdrRightPad = L.PaneX
				rowRightPad = max(0, L.PaneX-1)
			}
			if listScrolls {
				hdrRightPad = L.ScrollGap + 2
				rowRightPad = L.ScrollGap
			}
		} else if listScrolls {
			hdrRightPad = L.ScrollGap + 2
			rowRightPad = L.ScrollGap
		}

		hdrTitleParts := []m.Node{
			microLabel(th, fmt.Sprintf("%s (%d)", heading, len(opts))),
		}
		if len(opts) > 0 || (!offline && !connecting) {
			hdrTitleParts = append(hdrTitleParts,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				m.Text(activeTitle, m.NewStyle().FGColor(th.Primary).MinW(0).Truncate()),
			)
		}
		hdr := m.HStack(
			m.HStack(hdrTitleParts...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
			m.Box(m.Props{
				Style: m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) {
					applyFocusedRef.Current = true
					setApplyFocused(true)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					setApplyFocused(false)
					if anyUIModalOpen() {
						return
					}
					applyFocusedRef.Current = false
				},
			}, uiBtnLoading(
				idPrefix+"-apply",
				"Use",
				m.ButtonText,
				m.RolePrimary,
				offline || selOpt == nil || (selOpt.GetCurrent() && !allowResync) || selOpt.GetUnavailable() || isSaving(busyKey),
				isSaving(busyKey),
				func() {
					applyFocusedRef.Current = false
					setApplyFocused(false)
					if len(opts) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus(idPrefix + "-list")
					}
					applyOpt(selOpt)
				},
			)),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(0, hdrRightPad, hdrBotPad, hdrLeftPad))

		padSection := func(n m.Node) m.Node {
			if !flush {
				return n
			}
			return m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, sectionRightPad, 0, L.PaneX)}, n)
		}

		parts := []m.Node{hdr.Key(idPrefix + "-hdr")}
		if note != "" {
			noteBotPad := 1
			if compactDevDivider {
				noteBotPad = 0
			}
			notePadL, notePadR := 0, 0
			if flush {
				notePadL = L.PaneX
				notePadR = sectionRightPad
			}
			parts = append(parts, m.Box(
				m.Props{Key: idPrefix + "-note", Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, notePadR, noteBotPad, notePadL)},
				m.Text(note, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)),
			))
		}
		if connecting && len(opts) == 0 {
			parts = append(parts, keyedNode(idPrefix+"-body", padSection(m.Spinner(m.SpinnerProps{Label: "Connecting to server…"}))))
		} else if !offline && devLoading && len(opts) == 0 {
			parts = append(parts, keyedNode(idPrefix+"-body", padSection(m.Spinner(m.SpinnerProps{Label: "Detecting " + strings.ToLower(heading) + "s…"}))))
		} else if offline && len(opts) == 0 {
			parts = append(parts, keyedNode(idPrefix+"-body", padSection(
				m.Text(emptyText, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			)))
		} else if len(opts) == 0 {
			parts = append(parts, keyedNode(idPrefix+"-body", padSection(
				m.HStack(
					m.Text(emptyText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					m.Box(m.Props{
						Style:          m.NewStyle().Fixed(),
						OnFocusCapture: func(*m.FocusEvent) { retryFocusedRef.Current = true },
						OnBlurCapture: func(*m.FocusEvent) {
							if anyUIModalOpen() {
								return
							}
							retryFocusedRef.Current = false
						},
					}, uiBtn(idPrefix+"-retry", "Retry", m.ButtonText, m.RolePrimary, false, func() {
						if p.app.Client() != nil {
							retryFocusedRef.Current = false
							parkID := "voice-dev-refresh-sm"
							if sideBySide {
								parkID = "voice-dev-refresh"
							}
							pendingFocusRef.Current.Set(idPrefix+"-list", idPrefix+"-retry", parkID)
							if appHandle.SetFocus != nil {
								appHandle.SetFocus(parkID)
							}
						}
						explicitReloadDevices()
					})),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)))
		} else {
			listBoxStyle := m.NewStyle().WPct(100).H(visH).Fixed()
			parts = append(parts, m.Box(m.Props{
				Key:   idPrefix + "-body",
				Style: listBoxStyle,
				OnFocusCapture: func(*m.FocusEvent) {
					listFocusedRef.Current = true
					setListFocused(true)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					setListFocused(false)
					if anyUIModalOpen() {
						return
					}
					listFocusedRef.Current = false
				},
			}, m.VirtualList(m.VirtualListProps[*configv1.Option]{
				ID:         idPrefix + "-list",
				AutoFocus:  autoFocus,
				Items:      opts,
				Selected:   &selIdx,
				ItemHeight: 1,
				ItemKey:    func(o *configv1.Option) string { return idPrefix + ":" + o.GetValue() + ":" + o.GetTitle() },
				Style:      m.NewStyle().WPct(100).HPct(100),
				OnSelect: func(i int, o *configv1.Option) {
					recordPick(o)
					setSelIdx(i)
				},
				OnActivate: func(i int, o *configv1.Option) {
					recordPick(o)
					setSelIdx(i)
					applyOpt(o)
				},
				RenderItem: func(o *configv1.Option, _ int, selected, vlFocused bool) m.Node {
					focused := listFocused || vlFocused
					showSel := selected && (focused || !o.GetCurrent() || applyFocused)
					mark, markFG := "◦", th.FGSecondary
					if o.GetCurrent() {
						mark, markFG = "●", th.Success
					} else if o.GetUnavailable() {
						mark, markFG = "!", th.Warning
					}
					var rowBG m.Color
					markSt := m.NewStyle().W(1).Fixed().FGColor(markFG)
					titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					if showSel && focused {
						rowBG = th.FGHighlightBG
						if !o.GetCurrent() && !o.GetUnavailable() {
							markSt = markSt.FGColor(th.FGHighlight)
						} else {
							markSt = markSt.FGColor(selectedAccentFG(th, markFG, true))
						}
						markSt = markSt.BGColor(rowBG)
						titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(rowBG).Bold()
					} else if showSel {
						rowBG = unfocusedSelBG(th)
						if !o.GetCurrent() && !o.GetUnavailable() {
							markSt = markSt.FGColor(th.FGSecondaryHover)
						} else {
							markSt = markSt.FGColor(selectedAccentFG(th, markFG, true))
						}
						markSt = markSt.BGColor(rowBG)
						if o.GetCurrent() {
							titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(rowBG).Bold()
						} else {
							titleSt = titleSt.FGColor(th.FGHighlight).BGColor(rowBG)
						}
					} else if o.GetCurrent() {
						titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
					}
					title := cmp.Or(state.CleanText(o.GetTitle()), state.CleanText(o.GetValue()), "Default")
					leftSt := m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()
					if rowBG.IsSet() {
						leftSt = leftSt.BGColor(rowBG)
					}
					rowItems := []m.Node{
						m.HStack(
							m.Text(mark, markSt),
							m.Text(title, titleSt),
						).Gap(1).Style(leftSt),
					}
					var rightParts []m.Node
					desc := cleanAudioDeviceDesc(o.GetDescription())
					if devPaneW < 68 && m.StringWidth(desc) > 16 {
						desc = ""
					}
					if desc != "" {
						descSt := m.NewStyle().FGColor(th.FGSecondary).MaxW(max(8, min(32, devPaneW/3))).MinW(0).Truncate()
						if showSel && focused {
							descSt = descSt.FGColor(th.FGHighlight).BGColor(rowBG)
						} else if showSel {
							descSt = descSt.FGColor(th.FGSecondaryHover).BGColor(rowBG)
						}
						rightParts = append(rightParts, m.Text(desc, descSt))
					}
					if o.GetCurrent() {
						actSt := m.NewStyle().FGColor(th.Success).Bold().Fixed().NoWrapText()
						if showSel && focused {
							actSt = actSt.FGColor(m.Mix(th.Success, th.FGHighlightStrong, 0.35)).BGColor(rowBG)
						} else if showSel {
							actSt = actSt.FGColor(selectedAccentFG(th, th.Success, true)).BGColor(rowBG)
						}
						rightParts = append(rightParts, m.Text("Active", actSt))
					} else if badge := state.CleanText(o.GetBadge()); badge != "" {
						isDupRawDefault := hasSystemDefault && strings.EqualFold(badge, "Default") &&
							(strings.EqualFold(strings.TrimSpace(title), "default") || strings.EqualFold(strings.TrimSpace(o.GetValue()), "default"))
						if !isDupRawDefault {
							muteDefault := hasSystemDefault && strings.EqualFold(badge, "Default")
							bSt := m.NewStyle().FGColor(th.Primary).Bold().Fixed().NoWrapText()
							if muteDefault {
								bSt = m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()
							}
							if showSel && focused {
								if muteDefault {
									bSt = bSt.FGColor(th.FGHighlight).BGColor(rowBG)
								} else {
									bSt = bSt.FGColor(m.Mix(th.Primary, th.FGHighlightStrong, 0.45)).BGColor(rowBG)
								}
							} else if showSel {
								if muteDefault {
									bSt = bSt.FGColor(th.FGSecondaryHover).BGColor(rowBG)
								} else {
									bSt = bSt.FGColor(selectedAccentFG(th, th.Primary, true)).BGColor(rowBG)
								}
							}
							rightParts = append(rightParts, m.Text(badge, bSt))
						}
					}
					if len(rightParts) > 0 {
						rightSt := m.NewStyle().Fixed().Align(m.AlignCenter)
						if rowBG.IsSet() {
							rightSt = rightSt.BGColor(rowBG)
						}
						rowItems = append(rowItems, m.HStack(rightParts...).Gap(L.GapCol).Style(rightSt))
					}
					rowSt := m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)
					if rowBG.IsSet() {
						rowSt = rowSt.BGColor(rowBG)
					}
					return listRowFocusPad(L, th, showSel, focused, rowLeftPad, rowRightPad, m.HStack(rowItems...).Gap(L.GapCol).Style(rowSt))
				},
			})))
		}
		return m.VStack(parts...).Gap(0).Style(m.NewStyle().WPct(100).Col()).Key(idPrefix + "-section")
	}

	var hereProbMsg string
	if hereState != nil && len(hereState.GetProblems()) > 0 {
		p0 := hereState.GetProblems()[0]
		hereProbMsg = cleanVoiceGuidance(p0.GetCause())
		if fix := cleanVoiceGuidance(p0.GetFix()); fix != "" {
			if hereProbMsg != "" {
				hereProbMsg += " " + fix
			} else {
				hereProbMsg = fix
			}
		}
	}
	showDevErr := devErr != "" && !((offline || connecting) && len(micOpts) == 0 && len(spkOpts) == 0)
	micEmptyText := "No microphones detected."
	spkEmptyText := "No speakers detected."
	if offline {
		micEmptyText = "Not connected to server."
		spkEmptyText = "Not connected to server."
	} else if devErr != "" {
		micEmptyText = "Failed to detect microphones."
		spkEmptyText = "Failed to detect speakers."
	}
	micNoteText := micNote
	if micDiverged {
		const syncNote = "Host Voice mic differs. Press Enter or Use to sync both."
		if micNoteText != "" {
			micNoteText += " " + syncNote
		} else {
			micNoteText = syncNote
		}
	}
	calcRightExtraRows := func(innerW int) int {
		// Outer PadTRBL(1, 0, 1, 0) plus two picker headers and devDivider.
		// On compactDevDivider, picker headers drop bottom pad (2 rows saved) while devDivider adds 1-row top/bottom clearance (2 rows).
		extra := 7
		if !compactDevDivider && L.CardY == 0 {
			extra += 2
		} else if !compactDevDivider {
			extra += 2 * L.CardY
		}
		if showDevErr {
			extra += estimateWrappedLines(innerW, "Device detection error: "+devErr) + max(1, L.CardY)
		}
		noteExtra := 0
		if !compactDevDivider {
			noteExtra = 1
		}
		if micNoteText != "" {
			extra += estimateWrappedLines(innerW, micNoteText) + noteExtra
		}
		if spkNote != "" {
			extra += estimateWrappedLines(innerW, spkNote) + noteExtra
		}
		if hereProbMsg != "" {
			extra += estimateWrappedLines(innerW, hereProbMsg) + max(1, L.CardY)
		}
		return extra
	}

	devInnerW := max(16, devPaneW-L.PaneX*2)
	rightExtraRows := calcRightExtraRows(devInnerW)

	// Balance Microphone and Speaker list heights so a shorter list donates unused rows to a longer list,
	// keeping listScrolls in exact sync with each VirtualList's fixed row height on wide and narrow screens.
	rightOverflows := availH-rightExtraRows < 4
	devRightPad := L.PaneX
	if rightOverflows {
		devRightPad = 0
		devInnerW = max(16, devPaneW-L.PaneX-L.ScrollGap-1)
		rightExtraRows = calcRightExtraRows(devInnerW)
	}
	totalBudget := max(4, availH-rightExtraRows)
	half := totalBudget / 2
	micListH := half
	spkListH := totalBudget - half
	micNeed := len(micOpts)
	if micNeed == 0 {
		micNeed = estimateWrappedLines(devInnerW, micEmptyText)
	}
	spkNeed := len(spkOpts)
	if spkNeed == 0 {
		spkNeed = estimateWrappedLines(devInnerW, spkEmptyText)
	}
	if micNeed < micListH && spkNeed > spkListH {
		give := min(micListH-micNeed, spkNeed-spkListH)
		micListH -= give
		spkListH += give
	} else if spkNeed < spkListH && micNeed > micListH {
		give := min(spkListH-spkNeed, micNeed-micListH)
		spkListH -= give
		micListH += give
	}
	micListH = max(1, micListH)
	spkListH = max(1, spkListH)

	var rightNodes []m.Node
	if showDevErr {
		errPad := m.NewStyle().WPct(100).Fixed().PadTRBL(0, devRightPad, 0, L.PaneX)
		if L.CardY == 0 {
			errPad = m.NewStyle().WPct(100).Fixed().PadTRBL(0, devRightPad, 1, L.PaneX)
		}
		errNode := m.Box(
			m.Props{Key: "voice-dev-err", Style: errPad},
			m.Text("Device detection error: "+devErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
		)
		rightNodes = append(rightNodes, errNode)
	}
	var devDivider m.Node
	if compactDevDivider || L.CardY == 0 {
		devDivider = m.Box(m.Props{Key: "voice-dev-div", Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, devRightPad, 1, L.PaneX)}, m.Divider())
	} else {
		devDivider = m.Box(m.Props{Key: "voice-dev-div", Style: m.NewStyle().WPct(100).Fixed().PadTRBL(0, devRightPad, 0, L.PaneX)}, m.Divider())
	}
	rightNodes = append(rightNodes,
		renderDevicePicker("voice-mic", "Microphone", []string{"wake_word.input_device", "voice.here.input_device"}, micEmptyText, micNoteText, micDiverged, micOpts, micIdx, setMicIdx, micFocused, setMicFocused, micListFocusedRef, micApplyFocused, setMicApplyFocused, micApplyFocusedRef, micRetryFocusedRef, stagedMicRef.Current, micJustSavedRef.Current, micPickSeqRef.Current, false, true, rightOverflows, micListH),
		devDivider,
		renderDevicePicker("voice-spk", "Speaker", []string{"voice.here.output_device"}, spkEmptyText, spkNote, false, spkOpts, spkIdx, setSpkIdx, spkFocused, setSpkFocused, spkListFocusedRef, spkApplyFocused, setSpkApplyFocused, spkApplyFocusedRef, spkRetryFocusedRef, stagedSpkRef.Current, spkJustSavedRef.Current, spkPickSeqRef.Current, false, true, rightOverflows, spkListH),
	)
	if hereProbMsg != "" {
		probPad := m.NewStyle().WPct(100).Fixed().PadTRBL(0, devRightPad, 0, L.PaneX)
		if L.CardY == 0 {
			probPad = m.NewStyle().WPct(100).Fixed().PadTRBL(1, devRightPad, 0, L.PaneX)
		}
		probNode := m.Box(
			m.Props{Key: "voice-here-prob", Style: probPad},
			m.Text(hereProbMsg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)),
		)
		rightNodes = append(rightNodes, probNode)
	}

	// Engine chooser modal for TTS, STT, or Wake Word backed by a borderless 2-line VirtualList.
	var (
		enginePickerModal  m.Node
		wakeCombinedScroll bool
		wakeCombinedIdx    int
		wakeCombinedGap    int
		wakeCombinedH      int
		wakeCombinedEstH   int
	)
	if engineModal != "" && servicesReply != nil {
		var (
			modalTitle string
			engineOpts []voiceEngineOption
		)
		resolveVoiceTitle := func(raw string) string {
			id := strings.TrimSpace(state.CleanText(raw))
			if id == "" {
				return ""
			}
			for _, sv := range servicesReply.GetVoices() {
				if strings.EqualFold(sv.GetName(), id) || strings.EqualFold(sv.GetTitle(), id) {
					return cmp.Or(state.CleanText(sv.GetTitle()), sv.GetName())
				}
			}
			return id
		}
		resolveRecognizerTitle := func(raw string) string {
			id := strings.TrimSpace(state.CleanText(raw))
			if id == "" {
				return ""
			}
			for _, sv := range servicesReply.GetRecognizers() {
				if strings.EqualFold(sv.GetName(), id) || strings.EqualFold(sv.GetTitle(), id) {
					return cmp.Or(state.CleanText(sv.GetTitle()), sv.GetName())
				}
			}
			return id
		}
		resolveWakeTitle := func(raw string) string {
			id := strings.TrimSpace(state.CleanText(raw))
			if id == "" {
				return ""
			}
			for _, we := range servicesReply.GetEngines() {
				if strings.EqualFold(we.GetName(), id) || strings.EqualFold(we.GetTitle(), id) {
					return cmp.Or(state.CleanText(we.GetTitle()), we.GetName())
				}
			}
			return id
		}

		switch engineModal {
		case "tts":
			modalTitle = "Choose Text-to-Speech Voice"
			curVoice := servicesReply.GetVoice()
			resolved := resolveVoiceTitle(servicesReply.GetSpeaking())
			autoDesc := "Selects the best ready voice automatically."
			if resolved != "" {
				autoDesc = "Currently resolves to " + resolved + "."
			}
			engineOpts = append(engineOpts, voiceEngineOption{
				ID:     "tts-auto",
				Title:  "Automatic",
				Detail: autoDesc,
				Active: curVoice == "" || curVoice == "auto",
				Ready:  resolved != "",
				OnSelect: func() {
					chooseSpeechEngine(speechv1.Kind_KIND_VOICE, "", "Text-to-Speech")
				},
			})
			for _, sv := range servicesReply.GetVoices() {
				s := sv
				name := s.GetName()
				title := cmp.Or(state.CleanText(s.GetTitle()), name)
				detail := speechOptionDetail(s.GetState(), s.GetMissing(), s.GetAbout())
				engineOpts = append(engineOpts, voiceEngineOption{
					ID:          "tts-" + name,
					Title:       title,
					StatusLabel: state.CleanText(s.GetState()),
					Detail:      detail,
					Active:      curVoice == name,
					Ready:       s.GetReady(),
					OnSelect: func() {
						chooseSpeechEngine(speechv1.Kind_KIND_VOICE, name, "Text-to-Speech")
					},
				})
			}
		case "stt":
			modalTitle = "Choose Speech-to-Text Recognizer"
			curRec := servicesReply.GetRecognizer()
			resolved := resolveRecognizerTitle(servicesReply.GetAutomatic())
			autoDesc := "Selects the best ready recognizer automatically."
			if resolved != "" {
				autoDesc = "Currently resolves to " + resolved + "."
			}
			engineOpts = append(engineOpts, voiceEngineOption{
				ID:     "stt-auto",
				Title:  "Automatic",
				Detail: autoDesc,
				Active: curRec == "" || curRec == "auto",
				Ready:  resolved != "",
				OnSelect: func() {
					chooseSpeechEngine(speechv1.Kind_KIND_RECOGNIZER, "", "Speech-to-Text")
				},
			})
			for _, sv := range servicesReply.GetRecognizers() {
				s := sv
				name := s.GetName()
				title := cmp.Or(state.CleanText(s.GetTitle()), name)
				detail := speechOptionDetail(s.GetState(), s.GetMissing(), s.GetAbout())
				engineOpts = append(engineOpts, voiceEngineOption{
					ID:          "stt-" + name,
					Title:       title,
					StatusLabel: state.CleanText(s.GetState()),
					Detail:      detail,
					Active:      curRec == name,
					Ready:       s.GetReady(),
					OnSelect: func() {
						chooseSpeechEngine(speechv1.Kind_KIND_RECOGNIZER, name, "Speech-to-Text")
					},
				})
			}
		case "wake":
			modalTitle = "Choose Wake-Word Engine"
			curEng := servicesReply.GetEngine()
			resolved := resolveWakeTitle(servicesReply.GetWaking())
			autoDesc := "Selects the best compatible wake engine automatically."
			if resolved != "" {
				autoDesc = "Currently resolves to " + resolved + "."
			}
			engineOpts = append(engineOpts, voiceEngineOption{
				ID:     "wake-auto",
				Title:  "Automatic",
				Detail: autoDesc,
				Active: curEng == "" || curEng == "auto",
				Ready:  resolved != "",
				OnSelect: func() {
					auto := "auto"
					saveWake("wake-engine", &auto, nil, "Wake Word")
				},
			})
			for _, we := range servicesReply.GetEngines() {
				eng := we
				name := eng.GetName()
				title := cmp.Or(state.CleanText(eng.GetTitle()), name)
				detail := cleanVoiceGuidance(cmp.Or(eng.GetFix(), eng.GetCause(), eng.GetAbout()))
				canInst := !eng.GetInstalled() && eng.GetSupported()
				engineOpts = append(engineOpts, voiceEngineOption{
					ID:          "wake-" + name,
					Title:       title,
					StatusLabel: state.CleanText(eng.GetState()),
					Detail:      detail,
					Active:      curEng == name,
					Ready:       eng.GetReady(),
					CanInstall:  canInst,
					Installing:  wakeInst.Active && (wakeInst.Engine == "" || strings.EqualFold(wakeInst.Engine, name)),
					InstallName: name,
					OnSelect: func() {
						prov := name
						saveWake("wake-engine", &prov, nil, "Wake Word")
					},
					OnInstall: func() { startWakeInstall(name) },
				})
			}
		}

		clampedEngIdx := 0
		if len(engineOpts) > 0 {
			clampedEngIdx = min(max(0, engineSelIdx), len(engineOpts)-1)
		}
		var spinNode m.Node
		modalSpinReserve := 0
		if engineModal == "wake" && wakeInst.Active {
			stepLabel := cmp.Or(cleanVoiceGuidance(wakeInst.Step), "Installing wake engine…")
			spinNode = m.Box(m.Props{
				Key:   "voice-engine-install-spin",
				Style: m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).GapAll(1).Clip().BGColor(th.BG),
			},
				m.Spinner(m.SpinnerProps{Role: m.RolePrimary, Style: m.NewStyle().BGColor(th.BG).Fixed()}),
				m.Text(stepLabel, m.NewStyle().FGColor(th.FG).BGColor(th.BG).Grow(1).MinW(0).NoWrapText().Truncate()),
			)
			modalSpinReserve = 2
		}
		modalBodyH := modalMaxBodyH(winH, false, true)
		availListH := modalBodyH - modalSpinReserve
		needListH := max(2, len(engineOpts)*2)
		combinedScroll := spinNode != nil && availListH < 2
		listH := needListH
		if !combinedScroll {
			listH = min(needListH, max(1, availListH))
			if listH < needListH && listH%2 == 1 && listH > 2 {
				listH--
			}
		}
		engineListScrolls := !combinedScroll && listH >= 2 && needListH > listH
		engRowRightPad := 0
		if engineListScrolls {
			engRowRightPad = L.ScrollGap
		}

		selCanInstall := clampedEngIdx >= 0 && clampedEngIdx < len(engineOpts) && engineOpts[clampedEngIdx].CanInstall
		engineListNode := m.Box(m.Props{
			Key:   "voice-engine-list-wrap",
			Style: m.NewStyle().WPct(100).H(listH).Fixed(),
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Matches("i") || ev.Matches("shift+i") || (ev.Key == m.KeyRune && ev.Rune == 'I' && (ev.Mod == m.ModNone || ev.Mod == m.ModShift)) {
					if clampedEngIdx >= 0 && clampedEngIdx < len(engineOpts) {
						opt := engineOpts[clampedEngIdx]
						if opt.CanInstall && opt.OnInstall != nil && !wakeInst.Active {
							ev.StopPropagation()
							ev.PreventDefault()
							opt.OnInstall()
						}
					}
				}
			},
		}, m.VirtualList(m.VirtualListProps[voiceEngineOption]{
			ID:         "voice-engine-modal-list-" + engineModal,
			AutoFocus:  true,
			Items:      engineOpts,
			Selected:   &clampedEngIdx,
			ItemHeight: 2,
			ItemKey:    func(o voiceEngineOption) string { return o.ID },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect:   func(i int, _ voiceEngineOption) { setEngineSelIdx(i) },
			OnActivate: func(i int, opt voiceEngineOption) {
				if bk := engineBusyKey(engineModal); bk != "" && (isSaving(bk) || isSavingBusy(bk)) {
					return
				}
				setEngineSelIdx(i)
				setEngineModal("")
				if !opt.Active && opt.OnSelect != nil {
					opt.OnSelect()
				}
			},
			RenderItem: func(opt voiceEngineOption, _ int, selected, vlFocused bool) m.Node {
				var rowBG m.Color
				if selected && vlFocused {
					rowBG = th.FGHighlightBG
				} else if selected {
					rowBG = unfocusedSelBG(th)
				}
				var rail m.Node
				if selected {
					railFG := th.BorderHighlight
					if vlFocused {
						railFG = th.Primary
					}
					railSt := m.NewStyle().W(2).H(1).Fixed().FGColor(railFG).BGColor(rowBG)
					rail = m.VStack(
						m.Text("▎ ", railSt),
						m.Text("▎ ", railSt),
					).Gap(0).Style(m.NewStyle().W(2).H(2).Fixed().BGColor(rowBG))
				} else {
					rail = m.Box(m.Props{Style: m.NewStyle().W(2).H(2).Fixed()})
				}

				mark, markFG := "!", th.Warning
				switch {
				case opt.Active && opt.Ready:
					mark, markFG = "●", th.Success
				case !opt.Active && opt.Ready:
					mark, markFG = "◦", th.Success
				case !opt.Ready && opt.StatusLabel == "":
					mark, markFG = "◦", th.FGSecondary
				}
				markSt := m.NewStyle().W(2).H(1).Fixed().FGColor(markFG).NoWrapText()
				titleSt := m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()
				if opt.Active {
					titleSt = titleSt.FGColor(th.FGHighlightStrong)
				}
				if selected && vlFocused {
					if markFG == th.Success {
						markSt = markSt.FGColor(m.Mix(th.Success, th.FGHighlightStrong, 0.35))
					} else if markFG == th.Warning {
						markSt = markSt.FGColor(m.Mix(th.Warning, th.FGHighlightStrong, 0.35))
					} else {
						markSt = markSt.FGColor(th.FGHighlight)
					}
					markSt = markSt.BGColor(rowBG)
					titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(rowBG)
				} else if selected {
					if markFG == th.FGSecondary {
						markSt = markSt.FGColor(th.FGSecondaryHover)
					} else {
						markSt = markSt.FGColor(selectedAccentFG(th, markFG, true))
					}
					markSt = markSt.BGColor(rowBG)
					titleSt = titleSt.FGColor(th.FGHighlight).BGColor(rowBG)
				}

				titleParts := []m.Node{m.Text(opt.Title, titleSt)}
				if opt.StatusLabel != "" {
					dotSt := m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()
					sFG := th.Warning
					if opt.Ready {
						sFG = th.Success
					}
					tagSt := m.NewStyle().FGColor(sFG).Bold().NoWrapText().Fixed()
					if selected && vlFocused {
						dotSt = dotSt.FGColor(th.FGHighlight).BGColor(rowBG)
						tagSt = tagSt.FGColor(m.Mix(sFG, th.FGHighlightStrong, 0.35)).BGColor(rowBG)
					} else if selected {
						dotSt = dotSt.FGColor(th.FGSecondaryHover).BGColor(rowBG)
						tagSt = tagSt.FGColor(selectedAccentFG(th, sFG, true)).BGColor(rowBG)
					}
					titleParts = append(titleParts, m.Text("·", dotSt), m.Text(opt.StatusLabel, tagSt))
				}

				titleRowSt := m.NewStyle().Grow(1).MinW(0).H(1).Align(m.AlignCenter).Clip()
				leftGroupSt := m.NewStyle().Grow(1).MinW(0).H(1).Align(m.AlignCenter).Clip()
				rightGroupSt := m.NewStyle().Fixed().H(1).Align(m.AlignCenter)
				line1St := m.NewStyle().WPct(100).H(1).Fixed().Justify(m.JustifySpaceBetween).Align(m.AlignCenter)
				line2St := m.NewStyle().WPct(100).H(1).Fixed().Row().Align(m.AlignCenter).PadTRBL(0, 0, 0, 2).Clip()
				contentSt := m.NewStyle().Grow(1).MinW(0).H(2).Col().PadTRBL(0, 1, 0, 0)
				detailSt := m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()
				if rowBG.IsSet() {
					titleRowSt = titleRowSt.BGColor(rowBG)
					leftGroupSt = leftGroupSt.BGColor(rowBG)
					rightGroupSt = rightGroupSt.BGColor(rowBG)
					line1St = line1St.BGColor(rowBG)
					line2St = line2St.BGColor(rowBG)
					contentSt = contentSt.BGColor(rowBG)
					detailSt = detailSt.BGColor(rowBG)
					if selected && vlFocused {
						detailSt = detailSt.FGColor(th.FGHighlight)
					} else if selected {
						detailSt = detailSt.FGColor(th.FGSecondaryHover)
					}
				}

				rightParts := make([]m.Node, 0, 2)
				if opt.CanInstall {
					rightParts = append(rightParts, pointerRowBtn(pointerRowBtnProps{
						id:       "eng-install-" + opt.InstallName,
						label:    "Install",
						disabled: wakeInst.Active,
						loading:  opt.Installing,
						selected: selected && vlFocused,
						onClick:  opt.OnInstall,
					}))
				}
				if opt.Active {
					actSt := m.NewStyle().FGColor(th.Success).Bold().Fixed().NoWrapText()
					if selected && vlFocused {
						actSt = actSt.FGColor(m.Mix(th.Success, th.FGHighlightStrong, 0.35)).BGColor(rowBG)
					} else if selected {
						actSt = actSt.FGColor(selectedAccentFG(th, th.Success, true)).BGColor(rowBG)
					}
					rightParts = append(rightParts, m.Text("Active", actSt))
				} else if selected {
					selLblSt := m.NewStyle().FGColor(selectedAccentFG(th, th.Primary, true)).Fixed().NoWrapText()
					if vlFocused {
						selLblSt = selLblSt.FGColor(th.FGHighlightStrong).Bold().BGColor(rowBG)
					} else {
						selLblSt = selLblSt.BGColor(rowBG)
					}
					rightParts = append(rightParts, m.Text("Select", selLblSt))
				}

				line1Parts := []m.Node{
					m.HStack(
						m.Text(mark, markSt),
						m.HStack(titleParts...).Gap(1).Style(titleRowSt),
					).Gap(0).Style(leftGroupSt),
				}
				if len(rightParts) > 0 {
					line1Parts = append(line1Parts, m.HStack(rightParts...).Gap(L.GapInline).Style(rightGroupSt))
				}
				line1 := m.HStack(line1Parts...).Gap(L.GapInline).Style(line1St)

				line2 := m.Box(m.Props{Style: line2St}, m.Text(opt.Detail, detailSt))

				return m.Box(m.Props{
					Style: m.NewStyle().WPct(100).H(2).Fixed().PadTRBL(0, engRowRightPad, 0, 0),
				}, m.Box(m.Props{
					Style: m.NewStyle().WPct(100).H(2).Fixed().Row(),
				}, rail, m.Box(m.Props{Style: contentSt}, line1, line2)))
			},
		}))

		var modalBody []m.Node
		if combinedScroll {
			combinedGap := 1
			if modalBodyH <= 2 {
				combinedGap = 0
			}
			combinedEstH := 1 + combinedGap + needListH
			combinedH := max(1, min(modalBodyH, combinedEstH))
			wakeCombinedScroll = true
			wakeCombinedIdx = clampedEngIdx
			wakeCombinedGap = combinedGap
			wakeCombinedH = combinedH
			wakeCombinedEstH = combinedEstH
			combinedRightPad := 0
			if combinedH >= 2 && combinedEstH > combinedH {
				combinedRightPad = L.ScrollGap
			}
			scrollBody := m.VStack(spinNode, engineListNode).Gap(combinedGap).Style(
				m.NewStyle().WPct(100).PadTRBL(0, combinedRightPad, 0, 0),
			)
			modalBody = []m.Node{
				m.ScrollView(m.ScrollViewProps{
					ID:        "voice-engine-modal-scroll-" + engineModal,
					Focusable: true,
					HandleRef: wakeCombinedScrollRef,
					OnScroll: func(off m.ScrollOffset) {
						wakeCombinedScrollYRef.Current = off.Y
					},
					Style: m.NewStyle().WPct(100).H(combinedH).MaxH(modalBodyH).Fixed(),
				}, scrollBody),
			}
		} else {
			if spinNode != nil {
				modalBody = append(modalBody, spinNode)
			}
			modalBody = append(modalBody, engineListNode)
		}

		engineHintBudget := modalInnerW(L.DialogAuthW, winW) - L.GapCol
		var engineFooterHint string
		if selCanInstall && !wakeInst.Active {
			engineFooterHint = pickFitHint(
				engineHintBudget,
				"↑↓ select · ⏎ choose · i install · esc close",
				"↑↓ · ⏎ choose · i install · esc close",
				"⏎ choose · i install · esc close",
				"⏎ choose · i install · esc",
				"⏎ choose · esc close",
				"esc close",
				"esc",
			)
		} else {
			engineFooterHint = pickFitHint(
				engineHintBudget,
				"↑↓ select · ⏎ choose · esc close",
				"↑↓ · ⏎ choose · esc close",
				"⏎ choose · esc close",
				"esc close",
				"esc",
			)
		}
		enginePickerModal = keyedNode("voice-engine-modal", uiModal(
			true,
			modalTitle,
			"",
			L.DialogAuthW,
			winW,
			winH,
			modalFooter(L, th, engineFooterHint),
			func() { setEngineModal("") },
			modalBody...,
		))
	}

	// Keep the selected 2-row wake engine visible inside the combined ScrollView at very short heights.
	m.UseEffect(c, func() m.Cleanup {
		if !wakeCombinedScroll {
			wakeCombinedScrollYRef.Current = 0
			return nil
		}
		h := wakeCombinedScrollRef.Current
		if h == nil || h.ScrollTo == nil {
			return nil
		}
		rowTop := 1 + wakeCombinedGap + wakeCombinedIdx*2
		rowBot := rowTop + 2
		curY := wakeCombinedScrollYRef.Current
		nextY := curY
		if rowBot > nextY+wakeCombinedH {
			nextY = rowBot - wakeCombinedH
		}
		if rowTop < nextY {
			nextY = rowTop
		}
		maxY := max(0, wakeCombinedEstH-wakeCombinedH)
		nextY = max(0, min(maxY, nextY))
		if nextY != curY {
			wakeCombinedScrollYRef.Current = nextY
			h.ScrollTo(0, nextY)
		}
		return nil
	}, wakeCombinedScroll, wakeCombinedIdx, wakeCombinedGap, wakeCombinedH, wakeCombinedEstH)

	// Wake phrase edit modal.
	var wakePhraseModal m.Node
	phraseModalScrolls := false
	if phraseModal {
		modalW := clampDialogW(max(L.DialogFormW, 60), winW)
		resetLoading := phraseSaving && phraseSaveKind == "reset"
		saveLoading := phraseSaving && phraseSaveKind != "reset"
		isNoOpPhrase := func(val string) bool {
			t := strings.TrimSpace(val)
			return (wakeIsDefault && t == "") || strings.EqualFold(t, wakePhrase)
		}
		submitPhrase := func(val, kind string) {
			reqProfile := p.profile
			reqSwitchSeq := link.ProfileSwitchSeq
			tokSeq, startRollbackSeq, tokOK := p.app.ProfileSwitchToken()
			if !mountedRef.Current.Load() ||
				curProfileRef.Current.Load() != reqProfile ||
				curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
				!tokOK || tokSeq != reqSwitchSeq ||
				p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
				return
			}
			if isNoOpPhrase(val) || phraseSaving {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				updatePhraseState(func(prev voicePhraseState) voicePhraseState {
					if !mountedRef.Current.Load() ||
						curProfileRef.Current.Load() != reqProfile ||
						curProfileSwitchSeqRef.Current.Load() != reqSwitchSeq ||
						!p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq) ||
						p.app.Link.Get().ProfileSwitchSeq != reqSwitchSeq {
						return prev
					}
					prev.err = "Not connected to server."
					return prev
				})
				return
			}
			gen := voiceGenRef.Current.Load()
			seq, ok := phraseGateRef.Current.tryStart()
			if !ok {
				return
			}
			phraseSameScope := func() bool {
				return mountedRef.Current.Load() &&
					voiceGenRef.Current.Load() == gen &&
					phraseGateRef.Current.isCurrent(seq) &&
					curProfileRef.Current.Load() == reqProfile &&
					curProfileSwitchSeqRef.Current.Load() == reqSwitchSeq &&
					p.app.Link.Get().ProfileSwitchSeq == reqSwitchSeq
			}
			phraseStillCurrent := func() bool {
				return phraseSameScope() && p.app.CheckProfileSeq(reqSwitchSeq)
			}
			phraseStable := func() bool {
				return phraseSameScope() && p.app.CheckProfileStable(reqSwitchSeq, startRollbackSeq)
			}
			if !phraseStable() {
				phraseGateRef.Current.finish(seq)
				return
			}
			updatePhraseIfCurrent := func(fn func(*voicePhraseState)) {
				if !phraseStable() {
					return
				}
				updatePhraseState(func(prev voicePhraseState) voicePhraseState {
					if !phraseStable() {
						return prev
					}
					next := prev
					fn(&next)
					return next
				})
			}
			finishPhraseIfCurrent := func(fn func(*voicePhraseState)) {
				if !phraseSameScope() {
					return
				}
				updatePhraseState(func(prev voicePhraseState) voicePhraseState {
					if !phraseSameScope() {
						return prev
					}
					if !phraseStable() {
						prev.saving = false
						prev.saveKind = ""
						return prev
					}
					next := prev
					fn(&next)
					return next
				})
			}
			t := strings.TrimSpace(val)
			updatePhraseIfCurrent(func(st *voicePhraseState) {
				st.saving = true
				st.saveKind = kind
				st.err = ""
			})
			go func() {
				committed := false
				defer func() {
					if !committed && phraseGateRef.Current.finish(seq) && phraseSameScope() {
						updatePhraseState(func(prev voicePhraseState) voicePhraseState {
							if !phraseSameScope() {
								return prev
							}
							prev.saving = false
							prev.saveKind = ""
							return prev
						})
					}
				}()
				if !phraseStable() {
					return
				}
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				sSvc := speechv1connect.NewSpeechServiceClient(cli.Conn())
				if !phraseStable() {
					return
				}
				if _, err := sSvc.SetWake(ctx, &speechv1.SetWakeRequest{Phrase: &t}); err != nil {
					if !phraseStable() {
						return
					}
					errMsg := voiceErrorMessage(err)
					if !phraseStable() || !phraseGateRef.Current.finish(seq) {
						return
					}
					committed = true
					finishPhraseIfCurrent(func(st *voicePhraseState) {
						st.saving = false
						st.saveKind = ""
						st.err = errMsg
					})
					return
				}
				if !phraseSameScope() || !phraseGateRef.Current.finish(seq) {
					if !phraseStillCurrent() {
						markSpeechResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
				committed = true
				updatePhraseState(func(prev voicePhraseState) voicePhraseState {
					if !phraseSameScope() {
						return prev
					}
					prev.open = false
					prev.saving = false
					prev.saveKind = ""
					prev.err = ""
					return prev
				})
				if !phraseStillCurrent() {
					if phraseSameScope() {
						markSpeechResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
				if phraseStable() {
					p.app.Notify("success", "Wake Phrase", "Wake settings updated.")
				}
				if !phraseStillCurrent() {
					if phraseSameScope() {
						markSpeechResync(gen, reqProfile, reqSwitchSeq)
					}
					return
				}
				reloadSpeechIfGen(gen)
			}()
		}
		saveDisabled := isNoOpPhrase(phraseDraft) || phraseSaving
		blankResetsDefault := !wakeIsDefault && strings.TrimSpace(phraseDraft) == ""
		saveLabel := "Save"
		if blankResetsDefault {
			saveLabel = "Use default"
		}
		showResetBtn := !wakeIsDefault && !blankResetsDefault
		closePhraseModal := func() {
			if phraseSaving || phraseGateRef.Current.isActive() {
				return
			}
			phraseGateRef.Current.invalidate()
			setPhraseModal(false)
		}
		phraseFooterBtns := []m.Node{
			m.Box(m.Props{
				Key:            "voice-phrase-btn-cancel",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { setPhraseFocusKind("cancel") },
				OnBlurCapture:  func(*m.FocusEvent) { clearPhraseFocusKind("cancel") },
			}, uiBtn("voice-phrase-cancel", "Cancel", m.ButtonText, m.RoleDefault, phraseSaving, closePhraseModal)),
		}
		phraseBtnsW := m.StringWidth("Cancel") + L.GapInline + m.StringWidth(saveLabel) + 4
		if saveLoading {
			phraseBtnsW += 2
		}
		if showResetBtn {
			phraseFooterBtns = append(phraseFooterBtns, m.Box(m.Props{
				Key:            "voice-phrase-btn-reset",
				Style:          m.NewStyle().Fixed(),
				OnFocusCapture: func(*m.FocusEvent) { setPhraseFocusKind("reset") },
				OnBlurCapture:  func(*m.FocusEvent) { clearPhraseFocusKind("reset") },
			}, uiBtnLoading("voice-phrase-reset", "Use default", m.ButtonFlat, m.RoleDefault, phraseSaving, resetLoading, func() {
				submitPhrase("", "reset")
			})))
			phraseBtnsW += L.GapInline + m.StringWidth("Use default") + 4
			if resetLoading {
				phraseBtnsW += 2
			}
		}
		phraseFooterBtns = append(phraseFooterBtns, keyedNode("voice-phrase-btn-save", uiBtnLoading("voice-phrase-save", saveLabel, m.ButtonSolid, m.RolePrimary, saveDisabled, saveLoading, func() { submitPhrase(phraseDraft, "save") })))
		phrasePrompt := "Wake phrase (leave blank for default)"
		if wakeIsDefault {
			phrasePrompt = "Custom wake phrase (currently default)"
		}
		phraseInnerW := modalInnerW(modalW, winW)
		modalBodyH := modalMaxBodyH(winH, false, true)
		phraseBody := []m.Node{
			m.Text(phrasePrompt, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			m.Input(m.InputProps{
				ID:          "voice-phrase-input",
				Value:       &phraseDraft,
				Placeholder: "Default: " + defaultWakePhrase,
				ReadOnly:    phraseSaving,
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					setPhraseDraft(v)
					if phraseErr != "" {
						updatePhraseState(func(prev voicePhraseState) voicePhraseState {
							prev.err = ""
							return prev
						})
					}
				},
				OnSubmit: func(val string) { submitPhrase(val, "save") },
				Style:    formInputStyle(th).WPct(100),
			}),
		}
		estH := estimateWrappedLines(phraseInnerW, phrasePrompt) + 1
		if phraseErr != "" {
			phraseBody = append(phraseBody, m.Text(phraseErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estH += estimateWrappedLines(phraseInnerW, phraseErr)
		}
		estH += max(0, len(phraseBody)-1) * L.GapBlock
		phraseScrolls := estH > modalBodyH
		phraseModalScrolls = phraseScrolls
		var phraseBodyNode m.Node
		if phraseScrolls {
			scrollH := max(1, modalBodyH)
			rightPad := 0
			if scrollH >= 2 {
				rightPad = L.ScrollGap
			}
			phraseBodyNode = m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "voice-phrase-scroll" {
						setPhraseFocusKind("scroll")
					} else {
						clearPhraseFocusKind("scroll")
					}
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if ev != nil && ev.Target != nil && ev.Target.ID() == "voice-phrase-scroll" {
						clearPhraseFocusKind("scroll")
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        "voice-phrase-scroll",
				Focusable: true,
				Style:     m.NewStyle().WPct(100).H(scrollH).MaxH(scrollH).Fixed(),
			}, m.VStack(phraseBody...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, rightPad, 0, 0))))
		} else {
			phraseBodyNode = m.VStack(phraseBody...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		}
		phraseHintBudget := phraseInnerW - L.GapCol - phraseBtnsW
		var phraseFooterHint string
		switch {
		case phraseSaving:
			phraseFooterHint = pickFitHint(phraseHintBudget, "saving…", "")
		case phraseFocusKind == "cancel":
			phraseFooterHint = pickFitHint(phraseHintBudget, "⏎ cancel · esc", "esc cancel", "esc", "")
		case phraseFocusKind == "reset" && showResetBtn:
			phraseFooterHint = pickFitHint(phraseHintBudget, "⏎ use default · esc cancel", "⏎ default · esc", "esc cancel", "esc", "")
		case phraseScrolls && phraseFocusKind == "scroll":
			phraseFooterHint = pickFitHint(phraseHintBudget, "↑↓ scroll · esc cancel", "↑↓ scroll · esc", "esc cancel", "esc", "")
		case !saveDisabled:
			if blankResetsDefault {
				phraseFooterHint = pickFitHint(phraseHintBudget, "⏎ use default · esc cancel", "⏎ default · esc", "esc cancel", "esc", "")
			} else {
				phraseFooterHint = pickFitHint(phraseHintBudget, "⏎ save · esc cancel", "⏎ save · esc", "esc cancel", "esc", "")
			}
		default:
			phraseFooterHint = pickFitHint(phraseHintBudget, "esc cancel", "esc", "")
		}
		wakePhraseModal = keyedNode("voice-phrase-modal", uiModal(
			true,
			"Wake Phrase",
			"",
			modalW,
			winW,
			winH,
			modalFooter(L, th, phraseFooterHint, phraseFooterBtns...),
			closePhraseModal,
			phraseBodyNode,
		))
	}
	m.UseEffect(c, func() m.Cleanup {
		if !phraseModalScrolls && phraseFocusKind == "scroll" {
			clearPhraseFocusKind("scroll")
		}
		return nil
	}, phraseModalScrolls, phraseFocusKind == "scroll")

	// Hand off focus before focus repair if a focused conditional ScrollView stops being focusable or unmounts.
	prevVoiceScrollModalOpenRef := m.UseRef(c, anyVoiceModal)
	m.UseLayoutEffect(c, func() m.Cleanup {
		modalNow := anyVoiceModal || anyUIModalOpen()
		wasModalOpen := prevVoiceScrollModalOpenRef.Current
		prevVoiceScrollModalOpenRef.Current = modalNow
		if modalNow {
			return nil
		}
		wasDevOverflows := prevDevOverflowsRef.Current
		prevDevOverflowsRef.Current = devicesVisible && rightOverflows
		wasLeftScrolls := prevLeftScrollsRef.Current
		prevLeftScrollsRef.Current = sideBySide && leftScrolls
		wasNarrowScrolls := prevNarrowScrollsRef.Current
		prevNarrowScrollsRef.Current = !sideBySide && narrowPane != "devices" && leftScrolls
		if p.focusSeq != 0 && p.focusSeq != lastFocusSeqRef.Current {
			return nil
		}
		if isNavRailFocused() || (!wasModalOpen && topBarFocused.Load()) {
			clearModalPreservedFocusRefs()
			return nil
		}

		if !devicesVisible {
			devScrollFocusedRef.Current = false
		}
		if !sideBySide {
			leftScrollFocusedRef.Current = false
		}
		if sideBySide || narrowPane == "devices" {
			narrowScrollFocusedRef.Current = false
		}

		if devicesVisible && wasDevOverflows && !rightOverflows && devScrollFocusedRef.Current {
			devScrollFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					if len(micOpts) > 0 {
						appHandle.SetFocus("voice-mic-list")
					} else if len(spkOpts) > 0 {
						appHandle.SetFocus("voice-spk-list")
					} else if sideBySide {
						appHandle.SetFocus("voice-dev-refresh")
					} else {
						appHandle.SetFocus("voice-dev-refresh-sm")
					}
				}
				return nil
			}
		}
		if sideBySide && wasLeftScrolls && !leftScrolls && leftScrollFocusedRef.Current {
			leftScrollFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
				return nil
			}
		}
		if !sideBySide && narrowPane != "devices" && wasNarrowScrolls && !leftScrolls && narrowScrollFocusedRef.Current {
			narrowScrollFocusedRef.Current = false
			if pendingFocusRef.Current.Target() == "" {
				if wasModalOpen {
					markPaneFocus()
				}
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
				return nil
			}
		}
		if !rightOverflows {
			devScrollFocusedRef.Current = false
		}
		if !leftScrolls {
			leftScrollFocusedRef.Current = false
			narrowScrollFocusedRef.Current = false
		}
		return nil
	}, devicesVisible, sideBySide, narrowPane, rightOverflows, leftScrolls, anyVoiceModal, pttDisabled, len(micOpts) > 0, len(spkOpts) > 0, p.focusSeq)

	// Reset Voice and Audio Devices ScrollView offsets when the active profile changes.
	m.UseLayoutEffect(c, func() m.Cleanup {
		if h := voiceLeftScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		if h := voiceNarrowScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		if h := voiceDevScrollRef.Current; h != nil && h.ScrollTo != nil {
			h.ScrollTo(0, 0)
		}
		return nil
	}, p.profile, link.ProfileSwitchSeq)

	var rightBody m.Node
	if rightOverflows {
		rightBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				devScrollFocusedRef.Current = ev != nil && ev.Target != nil && ev.Target.ID() == "voice-dev-scroll"
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if anyUIModalOpen() {
					return
				}
				if ev != nil && ev.Target != nil && ev.Target.ID() == "voice-dev-scroll" {
					devScrollFocusedRef.Current = false
				}
			},
		}, m.ScrollView(m.ScrollViewProps{
			ID:        "voice-dev-scroll",
			HandleRef: voiceDevScrollRef,
			Focusable: true,
			Style:     m.NewStyle().WPct(100).Grow(1).MinH(0),
		}, m.VStack(rightNodes...).Gap(L.CardY).Style(m.NewStyle().WPct(100).PadTRBL(1, L.ScrollGap, 1, 0))))
	} else {
		rightBody = m.VStack(rightNodes...).Gap(L.CardY).Style(m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(1, 0, 1, 0))
	}

	leftBotPad := leftBotPadStatic
	if leftScrolls {
		leftBotPad = leftBotPadScroll
	}
	leftPadWide := m.NewStyle().WPct(100).PadTRBL(leftTopPad, wsScrollRightPad(L, leftScrolls, 1), leftBotPad, L.PaneX)
	leftPadNarrow := m.NewStyle().WPct(100).PadTRBL(leftTopPad, wsScrollRightPad(L, leftScrolls, 0), leftBotPad, L.PaneX)

	if sideBySide {
		leftPaneStyle := m.NewStyle().Grow(2).MinW(0).Basis(m.Cells(0)).HPct(100).Col().
			WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
		rightPaneStyle := m.NewStyle().Grow(3).MinW(0).Basis(m.Cells(0)).HPct(100).Col()
		if wideLeftCap {
			leftPaneStyle = m.NewStyle().W(voiceLeftCapW).Fixed().HPct(100).Col().
				WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)
			rightPaneStyle = m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).HPct(100).Col()
		}
		var voiceHdrLeft m.Node = m.Text("Voice", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText())
		if connecting && voiceReply == nil {
			voiceHdrLeft = m.HStack(
				m.Text("Voice", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText().Fixed()),
				statusTag(th, "Connecting", th.FGSecondary),
			).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
		} else if offline {
			voiceHdrLeft = m.HStack(
				m.Text("Voice", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText().Fixed()),
				statusTag(th, "Disconnected", th.FGSecondary),
			).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
		}
		leftPane := m.Box(m.Props{
			Style: leftPaneStyle,
			OnFocusCapture: func(ev *m.FocusEvent) {
				clearUnrelatedPendingFocus(ev)
				markFocusMoved()
				if micFocused {
					setMicFocused(false)
				}
				if spkFocused {
					setSpkFocused(false)
				}
				if micApplyFocused {
					setMicApplyFocused(false)
				}
				if spkApplyFocused {
					setSpkApplyFocused(false)
				}
				micListFocusedRef.Current = false
				spkListFocusedRef.Current = false
				micApplyFocusedRef.Current = false
				spkApplyFocusedRef.Current = false
				micRetryFocusedRef.Current = false
				spkRetryFocusedRef.Current = false
				devScrollFocusedRef.Current = false
			},
		},
			paneHeader(L, th, voiceHdrLeft, refreshBtn("voice-refresh", "Refresh", explicitReloadSpeech)),
			wsScrollWrapPad(1, 0, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Col(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					leftScrollFocusedRef.Current = ev != nil && ev.Target != nil && ev.Target.ID() == "voice-left-scroll"
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					if ev != nil && ev.Target != nil && ev.Target.ID() == "voice-left-scroll" {
						leftScrollFocusedRef.Current = false
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("voice-left-scroll", leftScrolls),
				HandleRef: voiceLeftScrollRef,
				Focusable: leftScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			}, m.VStack(leftNodes...).Gap(leftGap).Style(leftPadWide)))),
		)
		rightPane := m.Box(m.Props{
			Style: rightPaneStyle,
			OnFocusCapture: func(ev *m.FocusEvent) {
				clearUnrelatedPendingFocus(ev)
				markFocusMoved()
				if voiceToggleFocus != "" {
					setVoiceToggleFocus("")
				}
				speechRetryFocusedRef.Current = false
				pttToggleFocusedRef.Current = false
				pttEndFocusedRef.Current = false
				hostToggleFocusedRef.Current = false
				speakRepliesFocusedRef.Current = false
				sttEnabledFocusedRef.Current = false
				wakeInstallBtnFocusedRef.Current = false
				wakeToggleFocusedRef.Current = false
				chooseTTSFocusedRef.Current = false
				chooseSTTFocusedRef.Current = false
				chooseWakeFocusedRef.Current = false
				editPhraseFocusedRef.Current = false
				leftScrollFocusedRef.Current = false
			},
		},
			paneHeader(L, th, m.Text("Audio Devices", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()), refreshBtn("voice-dev-refresh", "Rescan", explicitReloadDevices)),
			rightBody,
		)
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Row(),
			OnFocusCapture: func(*m.FocusEvent) {
				markPaneFocus()
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && !anyVoiceModal && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil {
						pendingFocusRef.Current.Clear()
					}
				}
			},
		},
			leftPane,
			rightPane,
			enginePickerModal,
			wakePhraseModal,
		)
	}

	voiceSwitcher := m.HStack(
		segmentedChip("voice-pane-voice", "Voice", m.Color{}, narrowPane != "devices", func() {
			markPaneFocus()
			if narrowPane != "devices" {
				pendingFocusRef.Current.Clear()
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voicePrimaryFocusID())
				}
				return
			}
			pendingFocusRef.Current.Set("voice-ptt-toggle", "voice-pane-voice", "voice-pane-voice")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("voice-pane-voice")
			}
			setNarrowPane("voice")
		}),
		segmentedChip("voice-pane-devices", "Devices", m.Color{}, narrowPane == "devices", func() {
			markPaneFocus()
			markFocusMoved()
			if narrowPane == "devices" {
				if (devLoading || connecting) && len(micOpts) == 0 && len(spkOpts) == 0 {
					pendingFocusRef.Current.Set("voice-mic-list", "voice-pane-devices", "")
					return
				}
				pendingFocusRef.Current.Clear()
				if appHandle.SetFocus != nil {
					appHandle.SetFocus(voiceDeviceFocusTarget())
				}
				return
			}
			pendingFocusRef.Current.Set("voice-mic-list", "voice-pane-devices", "voice-pane-devices")
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("voice-pane-devices")
			}
			setNarrowPane("devices")
		}),
	).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	var narrowVoiceHdrLeft m.Node = voiceSwitcher
	if connecting && voiceReply == nil {
		narrowVoiceHdrLeft = m.HStack(
			voiceSwitcher,
			statusTag(th, "Connecting", th.FGSecondary),
		).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
	} else if offline {
		narrowVoiceHdrLeft = m.HStack(
			voiceSwitcher,
			statusTag(th, "Disconnected", th.FGSecondary),
		).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
	}

	if narrowPane == "devices" {
		return m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100).Col(),
			OnFocusCapture: func(ev *m.FocusEvent) {
				markPaneFocus()
				clearUnrelatedPendingFocus(ev)
				markFocusMoved()
			},
			OnBlurCapture: func(ev *m.FocusEvent) {
				if !anyUIModalOpen() && !anyVoiceModal && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
					paneFocusedRef.Current.Store(false)
					if ev != nil && ev.RelatedTarget != nil {
						pendingFocusRef.Current.Clear()
					}
				}
			},
		},
			paneHeader(L, th, narrowVoiceHdrLeft, refreshBtn("voice-dev-refresh-sm", "Rescan", explicitReloadDevices)),
			m.Box(m.Props{Key: "voice-narrow-devices", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()},
				rightBody,
			),
			enginePickerModal,
			wakePhraseModal,
		)
	}

	return m.Box(m.Props{
		Style: m.NewStyle().WPct(100).HPct(100).Col(),
		OnFocusCapture: func(ev *m.FocusEvent) {
			markPaneFocus()
			clearUnrelatedPendingFocus(ev)
			markFocusMoved()
		},
		OnBlurCapture: func(ev *m.FocusEvent) {
			if !anyUIModalOpen() && !anyVoiceModal && (ev == nil || !wsNodeContains(ev.CurrentTarget, ev.RelatedTarget)) {
				paneFocusedRef.Current.Store(false)
				if ev != nil && ev.RelatedTarget != nil {
					pendingFocusRef.Current.Clear()
				}
			}
		},
	},
		paneHeader(L, th, narrowVoiceHdrLeft, refreshBtn("voice-refresh-sm", "Refresh", explicitReloadSpeech)),
		m.Box(m.Props{Key: "voice-narrow-voice", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()},
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col(),
				OnFocusCapture: func(ev *m.FocusEvent) {
					narrowScrollFocusedRef.Current = ev != nil && ev.Target != nil && ev.Target.ID() == "voice-narrow-scroll"
				},
				OnBlurCapture: func(ev *m.FocusEvent) {
					if anyUIModalOpen() {
						return
					}
					if ev != nil && ev.Target != nil && ev.Target.ID() == "voice-narrow-scroll" {
						narrowScrollFocusedRef.Current = false
					}
				},
			}, m.ScrollView(m.ScrollViewProps{
				ID:        focusableID("voice-narrow-scroll", leftScrolls),
				HandleRef: voiceNarrowScrollRef,
				Focusable: leftScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, m.VStack(leftNodes...).Gap(leftGap).Style(leftPadNarrow))),
		),
		enginePickerModal,
		wakePhraseModal,
	)
})
