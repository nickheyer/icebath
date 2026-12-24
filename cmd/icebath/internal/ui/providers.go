package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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
	provTwoColBreakpoint    = 150 // Minimum window width for 2-column sign-in method cards.
	provSplitBreakpoint     = 110 // Minimum window width for side-by-side Local Models and Voice panes.
	provNarrowBreakpoint    = 96  // Below this width, Cloud & Accounts uses a Providers/Details switcher.
	voiceHeaderCompactBreak = 62  // Below this inner card width, move TTS/STT/Wake secondary metadata or buttons to line 2.
)

type providersProps struct {
	app       *state.App
	layout    Layout
	activeTab string // "cloud", "local", "voice"
	onTab     func(string)
	linkRev   uint64
	profile   string
	openChat  func()
}

type provSubProps struct {
	app      *state.App
	layout   Layout
	linkRev  uint64
	profile  string
	openChat func()
}

var providersComp = m.Component(func(c *m.Ctx, p providersProps) m.Node {
	th := m.UseTheme(c)
	L := p.layout
	tab := cmp.Or(p.activeTab, "cloud")
	onTab := p.onTab
	if onTab == nil {
		onTab = func(string) {}
	}

	subTabs := []subTab{
		{ID: "cloud", Label: "Cloud & Accounts"},
		{ID: "local", Label: "Local Models"},
		{ID: "voice", Label: "Voice & Speech"},
	}

	sub := provSubProps{
		app:      p.app,
		layout:   L,
		linkRev:  p.linkRev,
		profile:  p.profile,
		openChat: p.openChat,
	}

	var body m.Node
	switch tab {
	case "local":
		body = localModelsComp(sub)
	case "voice":
		body = voiceSpeechComp(sub)
	default:
		body = cloudProvidersComp(sub)
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
		renderSubNav(L, th, "prov-sub", tab, subTabs, onTab),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Clip()}, body),
	)
})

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
	Lines        []string
	Link         string
	Code         string
	Stage        string
	Prompts      []*signInAskPrompt
	DoneMsg      string
	ErrorMsg     string
	Advice       []string
}

// seqBusyGate synchronizes single-flight async actions and invalidates stale responses across selection or profile changes.
type seqBusyGate struct {
	mu        sync.Mutex
	seq       uint64
	activeSeq uint64
}

func (g *seqBusyGate) tryStart() (uint64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeSeq != 0 {
		return 0, false
	}
	g.seq++
	g.activeSeq = g.seq
	return g.seq, true
}

func (g *seqBusyGate) finish(seq uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeSeq == seq {
		g.activeSeq = 0
	}
	return g.seq == seq
}

func (g *seqBusyGate) isCurrent(seq uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seq == seq
}

func (g *seqBusyGate) invalidate() {
	g.mu.Lock()
	g.seq++
	g.activeSeq = 0
	g.mu.Unlock()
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

type renameAccountState struct {
	ProvName    string
	ProvDisplay string
	AcctName    string
	Current     string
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

// promptPlaceholder selects a contextual input placeholder using Unicode ellipsis.
func promptPlaceholder(pr *signInAskPrompt) string {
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

// dialogFooter renders a left hint and right-aligned action buttons inside uiModal's footer slot.
func dialogFooter(l Layout, th m.Theme, hint string, buttons ...m.Node) m.Node {
	right := m.HStack(buttons...).Gap(l.GapInline).Style(m.NewStyle().Align(m.AlignCenter).BGColor(th.BG).Fixed())
	if hint != "" {
		return m.HStack(
			m.Text(hint, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).Fixed().NoWrapText()),
			right,
		).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter).BGColor(th.BG))
	}
	return m.HStack(right).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).Align(m.AlignCenter).BGColor(th.BG))
}

// provDetailWrap pads the provider detail column, reserving ScrollGap only when scrolling.
// Wide 2-column method grids span the full pane width so paired cards stay roomy.
func provDetailWrap(l Layout, scrolls, fullWidth bool, children ...m.Node) m.Node {
	if fullWidth {
		if scrolls {
			return l.paneWrap(children...)
		}
		return l.paneWrapStatic(children...)
	}
	if scrolls {
		topPad := l.PaneY
		if l.PaneX >= 2 {
			topPad = max(1, l.PaneY)
		}
		botPad := max(1, l.PaneY)
		return m.VStack(children...).Gap(l.GapBlock).Style(
			m.NewStyle().WPct(100).MaxW(l.MaxFormW).PadTRBL(topPad, l.ScrollGap, botPad, l.PaneX),
		)
	}
	return l.detailWrap(children...)
}

// estimateMethodCardH estimates the rendered row height of one compact sign-in method card.
func estimateMethodCardH(l Layout, cardW int, mt *providerv1.SignInMethod) int {
	innerW := max(16, cardW-l.CardX*2-2)
	rows := 1
	if about := state.CleanText(mt.GetAbout()); about != "" {
		rows += estimateWrappedLines(innerW, about)
	}
	if mt.GetOutside() && mt.GetElsewhere() != "" {
		rows += estimateWrappedLines(innerW, state.CleanText(mt.GetElsewhere()))
	}
	return rows + 2
}

// estimateMethodCardsH estimates the rendered row height of sign-in method cards in 1 or 2 columns.
func estimateMethodCardsH(l Layout, areaW int, list []*providerv1.SignInMethod, twoCol bool) int {
	if len(list) == 0 {
		return 1
	}
	rowGap := l.GapBlock
	if twoCol && len(list) > 1 {
		colW := max(24, (areaW-l.GapInline)/2)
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

// cloudProvidersComp renders the Cloud & Accounts provider and sign-in management view.
var cloudProvidersComp = m.Component(func(c *m.Ctx, p provSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	clip := m.UseClipboard(c)
	link := m.UseStore(c, p.app.Link)
	L := p.layout
	checkLocalEnv := link.Local || link.Server == ""

	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	narrowSingle := winW < provNarrowBreakpoint

	listMode, setListMode := m.UseState(c, "configured") // "configured" or "add"
	narrowPane, setNarrowPane := m.UseState(c, "list")   // "list" or "detail"
	provFilter, setProvFilter := m.UseState(c, "")
	resp, setResp := m.UseState(c, (*providerv1.ListResponse)(nil))
	specs, setSpecs := m.UseState(c, []*providerv1.Spec(nil))
	loading, setLoading := m.UseState(c, p.app.Client() != nil || link.Phase == state.PhaseConnecting)
	loadErr, setLoadErr := m.UseState(c, "")

	selectedKey, setSelectedKey := m.UseState(c, "")
	selectedModel, setSelectedModel := m.UseState(c, "")
	methods, setMethods := m.UseState(c, []*providerv1.SignInMethod(nil))
	methodsLoading, setMethodsLoading := m.UseState(c, false)
	methodsErr, setMethodsErr := m.UseState(c, "")
	models, setModels := m.UseState(c, []string(nil))
	baseURL, setBaseURL := m.UseState(c, "")
	baseURLEdited, setBaseURLEdited := m.UseState(c, false)
	accountTitle, setAccountTitle := m.UseState(c, "")

	addrEditProv, setAddrEditProv := m.UseState(c, "")
	addrDraft, setAddrDraft := m.UseState(c, "")
	addrKeyDraft, setAddrKeyDraft := m.UseState(c, "")
	addrNeedsKey, setAddrNeedsKey := m.UseState(c, false)
	addrErr, setAddrErr := m.UseState(c, "")
	addrSaving, setAddrSaving := m.UseState(c, false)

	confirm, setConfirm := m.UseState(c, (*confirmAction)(nil))
	methodPicker, setMethodPicker := m.UseState(c, (*methodPickerState)(nil))
	renameAcct, setRenameAcct := m.UseState(c, (*renameAccountState)(nil))
	renameDraft, setRenameDraft := m.UseState(c, "")
	renameSaving, setRenameSaving := m.UseState(c, false)
	primarySaving, setPrimarySaving := m.UseState(c, false)
	reSignInLoadingKey, setReSignInLoadingKey := m.UseState(c, "")
	detailRefreshSeq, bumpDetailRefresh := m.UseUpdater(c, uint64(0))

	listSeqRef := m.UseRef(c, &atomic.Uint64{})
	detailSeqRef := m.UseRef(c, &atomic.Uint64{})
	detailCancelRef := m.UseRef(c, (context.CancelFunc)(nil))
	forceModelsRefreshRef := m.UseRef(c, false)
	prevDetailKeyRef := m.UseRef(c, "")
	prevProfileRef := m.UseRef(c, p.profile)
	reSignInSeqRef := m.UseRef(c, &atomic.Uint64{})
	reSignInMuRef := m.UseRef(c, &sync.Mutex{})
	reSignInBusyKeyRef := m.UseRef(c, "")
	addrGateRef := m.UseRef(c, &seqBusyGate{})
	renameGateRef := m.UseRef(c, &seqBusyGate{})
	primaryGateRef := m.UseRef(c, &seqBusyGate{})
	provFilterFocusedRef := m.UseRef(c, false)
	acctLabelFocusedRef := m.UseRef(c, false)
	baseURLFocusedRef := m.UseRef(c, false)
	modelsFocusedRef := m.UseRef(c, false)
	listInitFocusedRef := m.UseRef(c, false)
	userFocusMovedRef := m.UseRef(c, false)
	pendingFocusIDRef := m.UseRef(c, "")
	provListAutoFocus, setProvListAutoFocus := m.UseState(c, true)
	provListFocused, setProvListFocused := m.UseState(c, false)

	// Active server-driven Client.SignIn session state.
	flow, updateFlowState := m.UseUpdater(c, signInFlowState{})
	setFlow := func(next signInFlowState) { updateFlowState(func(signInFlowState) signInFlowState { return next }) }
	flowInput, setFlowInput := m.UseState(c, "")
	flowCancelRef := m.UseRef(c, (context.CancelFunc)(nil))
	flowSeqRef := m.UseRef(c, uint64(0))
	flowPromptSeqRef := m.UseRef(c, &atomic.Uint64{})
	flowActivePromptSeqRef := m.UseRef(c, uint64(0))
	flowMuRef := m.UseRef(c, &sync.Mutex{})

	modalOpen := flow.Active || flow.DoneMsg != "" || flow.ErrorMsg != "" || confirm != nil || methodPicker != nil || renameAcct != nil
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() || modalOpen || ev.DefaultPrevented() || ev.PropagationStopped() {
			return
		}
		if narrowSingle && narrowPane == "detail" && addrEditProv == "" && ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			pendingFocusIDRef.Current = "providers-list"
			setNarrowPane("list")
			return
		}
		if provFilterFocusedRef.Current || acctLabelFocusedRef.Current || baseURLFocusedRef.Current || modelsFocusedRef.Current {
			return
		}
		if ev.Matches("/") {
			ev.StopPropagation()
			ev.PreventDefault()
			if narrowSingle && narrowPane == "detail" {
				pendingFocusIDRef.Current = "prov-filter"
				setNarrowPane("list")
				return
			}
			appHandle.SetFocus("prov-filter")
		}
	})

	reload := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := listSeqRef.Current.Add(1)
		setLoading(true)
		setLoadErr("")
		go func() {
			defer func() {
				if listSeqRef.Current.Load() == seq {
					setLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			r, err := svc.List(ctx, &providerv1.ListRequest{})
			if listSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				setLoadErr(state.ErrorMessage(err))
			} else if r != nil {
				setResp(r)
				if len(r.GetProviders()) == 0 {
					setListMode("add")
				}
			}
			sr, serr := svc.Specs(ctx, &providerv1.SpecsRequest{})
			if listSeqRef.Current.Load() != seq {
				return
			}
			if serr != nil {
				if err == nil {
					setLoadErr(state.ErrorMessage(serr))
				}
			} else if sr != nil {
				setSpecs(sr.GetSpecs())
			}
			bumpDetailRefresh(func(n uint64) uint64 { return n + 1 })
		}()
	}

	m.UseEffect(c, func() m.Cleanup {
		if prevProfileRef.Current != p.profile {
			prevProfileRef.Current = p.profile
			setResp(nil)
			setSpecs(nil)
			setSelectedKey("")
			setMethods(nil)
			setModels(nil)
			setRenameAcct(nil)
			setConfirm(nil)
			setMethodPicker(nil)
		}
		renameGateRef.Current.invalidate()
		setRenameSaving(false)
		reload()
		return nil
	}, p.linkRev, p.profile)

	// Cancel any in-flight sign-in or detail request if the component unmounts.
	m.UseEffect(c, func() m.Cleanup {
		return func() {
			listSeqRef.Current.Add(1)
			reSignInMuRef.Current.Lock()
			reSignInSeqRef.Current.Add(1)
			reSignInBusyKeyRef.Current = ""
			reSignInMuRef.Current.Unlock()
			addrGateRef.Current.invalidate()
			renameGateRef.Current.invalidate()
			primaryGateRef.Current.invalidate()
			if detailCancelRef.Current != nil {
				detailCancelRef.Current()
				detailCancelRef.Current = nil
			}
			flowMuRef.Current.Lock()
			flowSeqRef.Current++
			flowActivePromptSeqRef.Current = 0
			cancel := flowCancelRef.Current
			flowCancelRef.Current = nil
			flowMuRef.Current.Unlock()
			if cancel != nil {
				cancel()
			}
		}
	}, m.OnMount)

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
	selectEntryAt := func(idx int) {
		if idx < 0 || idx >= len(activeRows) {
			return
		}
		if !activeRows[idx].IsHeader && !activeRows[idx].IsSpacer {
			setSelectedKey(activeRows[idx].Key)
			return
		}
		// Skip non-selectable group headers and spacer rows in the direction of movement.
		step := 1
		if idx < pIdx {
			step = -1
		}
		for j := idx + step; j >= 0 && j < len(activeRows); j += step {
			if !activeRows[j].IsHeader && !activeRows[j].IsSpacer {
				setSelectedKey(activeRows[j].Key)
				return
			}
		}
		for j := idx - step; j >= 0 && j < len(activeRows); j -= step {
			if !activeRows[j].IsHeader && !activeRows[j].IsSpacer {
				setSelectedKey(activeRows[j].Key)
				return
			}
		}
	}

	curKey := ""
	if cur != nil {
		curKey = cur.Key
	}

	// Ensure the providers master list receives active focus once populated, including after an
	// empty configured list auto-switches to All, unless the user explicitly focused elsewhere.
	hasRows := len(activeRows) > 0
	m.UseEffect(c, func() m.Cleanup {
		if !hasRows {
			setProvListFocused(false)
			return nil
		}
		if modalOpen || userFocusMovedRef.Current || (narrowSingle && narrowPane == "detail") {
			return nil
		}
		if !listInitFocusedRef.Current && appHandle.SetFocus != nil {
			listInitFocusedRef.Current = true
			appHandle.SetFocus("providers-list")
		}
		return nil
	}, hasRows, effectiveMode, modalOpen, narrowSingle, narrowPane)

	// Resolve deferred pane focus after narrow switcher transitions mount the target widget.
	m.UseEffect(c, func() m.Cleanup {
		target := pendingFocusIDRef.Current
		if target == "" || modalOpen || appHandle.SetFocus == nil {
			return nil
		}
		if narrowSingle {
			if (target == "providers-list" || target == "prov-filter") && narrowPane != "list" {
				return nil
			}
			if target != "providers-list" && target != "prov-filter" && narrowPane != "detail" {
				return nil
			}
		}
		if target == "signin-meth-0" && methodsLoading {
			return nil
		}
		pendingFocusIDRef.Current = ""
		if target == "signin-meth-0" && (methodsErr != "" || len(methods) == 0) {
			return nil
		}
		appHandle.SetFocus(target)
		return nil
	}, narrowSingle, narrowPane, modalOpen, curKey, methodsLoading, len(methods))

	// Invalidate pending primary-model, re-sign-in, and address requests when selection or profile changes.
	m.UseEffect(c, func() m.Cleanup {
		primaryGateRef.Current.invalidate()
		setPrimarySaving(false)
		addrGateRef.Current.invalidate()
		setAddrSaving(false)
		reSignInMuRef.Current.Lock()
		reSignInSeqRef.Current.Add(1)
		reSignInBusyKeyRef.Current = ""
		reSignInMuRef.Current.Unlock()
		setReSignInLoadingKey("")
		return nil
	}, curKey, p.profile, p.linkRev)

	// Fetch SignInMethods and Models whenever selection or refresh changes, cancelling stale requests.
	m.UseEffect(c, func() m.Cleanup {
		if detailCancelRef.Current != nil {
			detailCancelRef.Current()
			detailCancelRef.Current = nil
		}
		seq := detailSeqRef.Current.Add(1)
		if prevDetailKeyRef.Current != curKey {
			prevDetailKeyRef.Current = curKey
			acctLabelFocusedRef.Current = false
			baseURLFocusedRef.Current = false
			modelsFocusedRef.Current = false
			setMethods(nil)
			setAccountTitle("")
			setSelectedModel("")
			setBaseURLEdited(false)
			setAddrEditProv("")
			setAddrNeedsKey(false)
			setAddrKeyDraft("")
			setAddrErr("")
			setAddrSaving(false)
		}
		setMethodsErr("")
		if cur == nil {
			setMethodsLoading(false)
			setModels(nil)
			setBaseURL("")
			return nil
		}
		cli := p.app.Client()
		if cli == nil {
			setMethodsLoading(false)
			return nil
		}
		forceRefresh := forceModelsRefreshRef.Current
		forceModelsRefreshRef.Current = false
		var req *providerv1.SignInMethodsRequest
		var provName string
		if cur.Prov != nil {
			provName = cur.Prov.GetName()
			setBaseURL(cur.Prov.GetBaseUrl())
			setBaseURLEdited(false)
			setModels(cur.Prov.GetModels())
			req = &providerv1.SignInMethodsRequest{Provider: provName}
		} else {
			setBaseURL("")
			setBaseURLEdited(false)
			setModels(nil)
			req = &providerv1.SignInMethodsRequest{Spec: cur.Spec.GetName()}
		}
		ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
		detailCancelRef.Current = cancel
		setMethodsLoading(true)
		go func() {
			defer func() {
				cancel()
				if detailSeqRef.Current.Load() == seq {
					setMethodsLoading(false)
				}
			}()
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			if mr, err := svc.SignInMethods(ctx, req); detailSeqRef.Current.Load() != seq {
				return
			} else if err != nil {
				if !errors.Is(ctx.Err(), context.Canceled) {
					setMethodsErr(state.ErrorMessage(err))
				}
			} else if mr != nil {
				setMethods(mr.GetMethods())
			}
			if provName != "" {
				modelsReq := &providerv1.ModelsRequest{Provider: provName, Cached: true}
				if forceRefresh {
					modelsReq = &providerv1.ModelsRequest{Provider: provName, Refresh: true}
				}
				if ml, err := svc.Models(ctx, modelsReq); detailSeqRef.Current.Load() == seq && err == nil && ml != nil {
					if forceRefresh || len(ml.GetModels()) > 0 {
						setModels(ml.GetModels())
					}
				}
			}
		}()
		return func() {
			cancel()
			detailSeqRef.Current.CompareAndSwap(seq, seq+1)
		}
	}, curKey, p.profile, p.linkRev, detailRefreshSeq)

	var curPrompt *signInAskPrompt
	if len(flow.Prompts) > 0 {
		curPrompt = flow.Prompts[0]
	}
	curPromptSeq := uint64(0)
	if curPrompt != nil {
		curPromptSeq = curPrompt.Seq
	}
	m.UseEffect(c, func() m.Cleanup {
		if flowActivePromptSeqRef.Current != curPromptSeq {
			flowActivePromptSeqRef.Current = curPromptSeq
			setFlowInput("")
		}
		return nil
	}, curPromptSeq)

	updateFlowFor := func(seq uint64, fn func(*signInFlowState)) {
		flowMuRef.Current.Lock()
		defer flowMuRef.Current.Unlock()
		if seq != 0 && flowSeqRef.Current != seq {
			return
		}
		updateFlowState(func(prev signInFlowState) signInFlowState {
			next := prev
			next.Lines = append([]string(nil), prev.Lines...)
			next.Advice = append([]string(nil), prev.Advice...)
			next.Prompts = append([]*signInAskPrompt(nil), prev.Prompts...)
			fn(&next)
			return next
		})
	}

	cancelSignIn := func() {
		flowMuRef.Current.Lock()
		flowSeqRef.Current++
		flowActivePromptSeqRef.Current = 0
		cancel := flowCancelRef.Current
		flowCancelRef.Current = nil
		flowMuRef.Current.Unlock()
		if cancel != nil {
			cancel()
		}
		updateFlowFor(0, func(f *signInFlowState) {
			for _, pr := range f.Prompts {
				if pr != nil {
					select {
					case pr.ReplyCh <- signInReply{Err: context.Canceled}:
					default:
					}
				}
			}
			f.Prompts = nil
			f.Active = false
		})
	}

	// startSignIn launches the server-driven icebath.Client.SignIn flow.
	startSignIn := func(provName, displayName, specName, accountName string, method *providerv1.SignInMethod) {
		cli := p.app.Client()
		if cli == nil || method == nil {
			return
		}
		title := cmp.Or(state.CleanText(displayName), provName, specName)
		mTitle := cmp.Or(state.CleanText(method.GetTitle()), method.GetName(), "Sign in")
		if method.GetOutside() {
			p.app.Notify("info", title, cmp.Or(state.CleanText(method.GetElsewhere()), "This sign-in method runs outside icebath."))
			return
		}

		flowMuRef.Current.Lock()
		prevCancel := flowCancelRef.Current
		flowSeqRef.Current++
		mySeq := flowSeqRef.Current
		flowActivePromptSeqRef.Current = 0
		sctx, cancel := context.WithCancel(p.app.Context())
		flowCancelRef.Current = cancel
		flowMuRef.Current.Unlock()
		if prevCancel != nil {
			prevCancel()
		}

		setFlowInput("")
		setFlow(signInFlowState{
			Active:       true,
			Title:        fmt.Sprintf("%s · %s", title, mTitle),
			ProviderName: title,
			MethodTitle:  mTitle,
			Stage:        "Starting sign-in…",
		})

		settings := map[string]string{}
		if trimmedURL := strings.TrimSpace(baseURL); trimmedURL != "" && (provName == "" || baseURLEdited) {
			settings["base_url"] = trimmedURL
		}
		acctTitle := strings.TrimSpace(accountTitle)

		go func() {
			defer func() {
				cancel()
				flowMuRef.Current.Lock()
				if flowSeqRef.Current == mySeq {
					flowCancelRef.Current = nil
				}
				flowMuRef.Current.Unlock()
			}()
			askUser := func(qctx context.Context, kind, text string, secret, isFile bool, refused string) (string, error) {
				ch := make(chan signInReply, 1)
				flowMuRef.Current.Lock()
				if flowSeqRef.Current != mySeq {
					flowMuRef.Current.Unlock()
					return "", context.Canceled
				}
				promptSeq := flowPromptSeqRef.Current.Add(1)
				flowMuRef.Current.Unlock()
				entry := &signInAskPrompt{
					Seq:     promptSeq,
					Kind:    kind,
					Text:    text,
					Secret:  secret,
					File:    isFile,
					Refused: refused,
					ReplyCh: ch,
				}
				updateFlowFor(mySeq, func(f *signInFlowState) {
					f.Prompts = append(f.Prompts, entry)
				})
				defer func() {
					updateFlowFor(mySeq, func(f *signInFlowState) {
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
				select {
				case <-qctx.Done():
					return "", qctx.Err()
				case ans := <-ch:
					return ans.Value, ans.Err
				}
			}
			opts := icebath.SignInOptions{
				Provider: provName,
				Spec:     specName,
				Method:   cmp.Or(method.GetName(), method.GetType(), method.GetTitle()),
				Account:  accountName,
				Title:    acctTitle,
				Settings: settings,
				Say: func(line string) {
					clean := state.CleanText(line)
					if clean == "" {
						return
					}
					updateFlowFor(mySeq, func(f *signInFlowState) {
						f.Lines = append(f.Lines, clean)
						if len(f.Lines) > 12 {
							f.Lines = f.Lines[len(f.Lines)-12:]
						}
					})
				},
				Show: func(linkURL, code string) {
					updateFlowFor(mySeq, func(f *signInFlowState) {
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
					switch pr.Stage {
					case icebath.SignInStarted:
						msg = "Waiting for sign-in details…"
					case icebath.SignInOpened:
						msg = "Opened sign-in link in your browser."
					case icebath.SignInOpenFailed:
						msg = "Could not open browser automatically. Open the link below manually."
					case icebath.SignInListening:
						msg = "Waiting for browser return on " + pr.Redirect + "…"
					case icebath.SignInListenFailed:
						msg = "Could not listen locally. Paste the final browser URL below."
					case icebath.SignInListenEnded:
						msg = "Local callback listener stopped waiting. Paste the final browser URL below."
						updateFlowFor(mySeq, func(f *signInFlowState) {
							f.Stage = msg
							if len(f.Lines) == 0 || f.Lines[len(f.Lines)-1] != msg {
								f.Lines = append(f.Lines, msg)
								if len(f.Lines) > 12 {
									f.Lines = f.Lines[len(f.Lines)-12:]
								}
							}
						})
						return
					case icebath.SignInReturned:
						if pr.Accepted {
							msg = "Browser callback accepted. Completing sign-in…"
						} else if pr.Err != nil {
							msg = "Browser callback was not accepted: " + state.ErrorMessage(pr.Err)
						} else {
							msg = "Browser callback was not accepted. Complete sign-in in your browser or paste the final URL below."
						}
					case icebath.SignInPasted:
						msg = "Submitted pasted address. Completing sign-in…"
					}
					if msg != "" {
						updateFlowFor(mySeq, func(f *signInFlowState) { f.Stage = msg })
					}
				},
				Ask: func(qctx context.Context, q icebath.SignInQuestion) (string, error) {
					return askUser(qctx, "ask", state.CleanText(q.Text), q.Secret, q.File, "")
				},
				File: func(fctx context.Context, q icebath.SignInQuestion) (string, error) {
					promptText := cmp.Or(state.CleanText(q.Text), "Enter the path to the credential file:")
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
					return path, nil
				},
				Paste: func(pctx context.Context, ps icebath.SignInPaste) (string, error) {
					promptText := "Paste the final URL your browser landed on:"
					if ps.Redirect != "" {
						promptText = fmt.Sprintf("Paste the final URL (redirect: %s):", ps.Redirect)
					}
					return askUser(pctx, "paste", promptText, false, false, state.CleanText(ps.Refused))
				},
			}

			signed, err := cli.SignIn(sctx, opts)
			flowMuRef.Current.Lock()
			stale := flowSeqRef.Current != mySeq
			flowMuRef.Current.Unlock()
			if stale {
				return
			}
			if err != nil {
				reason := state.ErrorMessage(err)
				var advice []string
				var se *icebath.SignInError
				if errors.As(err, &se) && se != nil {
					if se.Reason != "" {
						reason = state.CleanText(se.Reason)
					}
					for _, a := range se.Advice {
						advice = append(advice, state.CleanText(a))
					}
				}
				updateFlowFor(mySeq, func(f *signInFlowState) {
					f.Prompts = nil
					f.Stage = ""
					f.ErrorMsg = reason
					f.Advice = advice
				})
				return
			}
			who := "Account saved."
			if signed != nil {
				if signed.Identity != "" {
					who = "Signed in as " + state.CleanText(signed.Identity) + "."
				} else if signed.Account != nil && signed.Account.GetTitle() != "" {
					who = "Connected " + state.CleanText(signed.Account.GetTitle()) + "."
				}
				if signed.Provider != nil && signed.Provider.GetName() != "" {
					setListMode("configured")
					setSelectedKey("p:" + signed.Provider.GetName())
				}
			}
			setAccountTitle("")
			updateFlowFor(mySeq, func(f *signInFlowState) {
				f.Prompts = nil
				f.Stage = ""
				f.DoneMsg = who
			})
			p.app.Notify("success", title, who)
			reload()
		}()
	}

	// openAccountReSignIn fetches methods valid for a specific account instead of blindly calling methods[0].
	openAccountReSignIn := func(provName, provDisplay, acctName, acctAuth string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		key := provName + ":" + acctName
		reSignInMuRef.Current.Lock()
		if reSignInBusyKeyRef.Current == key {
			reSignInMuRef.Current.Unlock()
			return
		}
		seq := reSignInSeqRef.Current.Add(1)
		reSignInBusyKeyRef.Current = key
		reSignInMuRef.Current.Unlock()
		setReSignInLoadingKey(key)
		go func() {
			defer func() {
				reSignInMuRef.Current.Lock()
				stillCurrent := reSignInSeqRef.Current.Load() == seq
				if stillCurrent && reSignInBusyKeyRef.Current == key {
					reSignInBusyKeyRef.Current = ""
				}
				reSignInMuRef.Current.Unlock()
				if stillCurrent {
					setReSignInLoadingKey("")
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			mr, err := svc.SignInMethods(ctx, &providerv1.SignInMethodsRequest{
				Provider: provName,
				Account:  acctName,
			})
			if reSignInSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				p.app.Notify("error", provDisplay, state.ErrorMessage(err))
				return
			}
			list := mr.GetMethods()
			switch len(list) {
			case 0:
				p.app.Notify("warning", provDisplay, "No sign-in methods available for this account.")
			case 1:
				startSignIn(provName, provDisplay, "", acctName, list[0])
			default:
				setMethodPicker(&methodPickerState{
					ProvName:    provName,
					ProvDisplay: provDisplay,
					AcctName:    acctName,
					AcctAuth:    acctAuth,
					Methods:     list,
				})
			}
		}()
	}

	// runProvRPC executes a provider RPC, notifies on error or success, and refreshes lists.
	runProvRPC := func(title, okMsg string, fn func(context.Context, providerv1connect.ProviderServiceClient) error) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			if err := fn(ctx, providerv1connect.NewProviderServiceClient(cli.Conn())); err != nil {
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			if okMsg != "" {
				p.app.Notify("success", title, okMsg)
			}
			reload()
		}()
	}

	// Left master column header tabs. Only effectiveMode is ever highlighted as active.
	modeTabs := m.HStack(
		flushTabBtn("prov-mode-configured", fmt.Sprintf("Active (%d)", len(configured)), effectiveMode == "configured", len(configured) == 0, func() {
			setListMode("configured")
			setSelectedKey("")
		}),
		flushTabBtn("prov-mode-add", fmt.Sprintf("All (%d)", len(addable)), effectiveMode == "add", false, func() {
			setListMode("add")
			setSelectedKey("")
		}),
	).Gap(L.GapCol).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())

	filterControls := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) {
				provFilterFocusedRef.Current = true
				userFocusMovedRef.Current = true
				if provListAutoFocus {
					setProvListAutoFocus(false)
				}
			},
			OnBlurCapture: func(*m.FocusEvent) { provFilterFocusedRef.Current = false },
		}, m.Input(m.InputProps{
			ID:          "prov-filter",
			Value:       &provFilter,
			Placeholder: "Filter providers…",
			Rounded:     m.RadiusNone,
			OnChange:    setProvFilter,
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
						setProvFilter("")
					} else if len(activeRows) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("providers-list")
					} else if appHandle.Blur != nil {
						appHandle.Blur()
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if provFilter != "" {
		filterControls = append(filterControls, uiBtn(
			"prov-filter-clear",
			"Clear",
			m.ButtonText,
			m.RoleDefault,
			false,
			func() { setProvFilter("") },
		))
	}

	leftTopPad := L.PaneY
	if L.PaneX >= 2 {
		leftTopPad = max(1, L.PaneY)
	}
	leftBotPad := max(1, L.PaneY)
	// Account for top bar (2), sub-nav (2), pane header (2), and footer bar (2).
	availDetailH := max(6, winH-8)
	// Filter input takes leftTopPad top pad, 1 input row, and 1 bottom pad; leftBody adds leftBotPad bottom pad.
	leftListAvailH := max(1, availDetailH-2-leftTopPad-leftBotPad)
	leftListScrolls := len(activeRows) > leftListAvailH
	leftRowRightPad := max(0, L.PaneX-1)
	filterRightPad := max(0, L.PaneX-1)
	if leftListScrolls {
		leftRowRightPad = L.ScrollGap
		filterRightPad = L.ScrollGap + 1
	}

	detailScrolls := false
	var leftBody m.Node
	if !loading && len(activeRows) == 0 {
		emptyMsg := "No providers found."
		if loadErr != "" {
			emptyMsg = "Failed to load providers."
		} else if filterQuery != "" {
			emptyMsg = fmt.Sprintf("No providers match %q.", strings.TrimSpace(provFilter))
		}
		leftBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadTRBL(0, L.PaneX, leftBotPad, L.PaneX)},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	} else {
		rowStyle := m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)
		selBG := unfocusedSelBG(th)
		leftBody = m.Box(m.Props{
			Style:          m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(0, 0, leftBotPad, 0),
			OnFocusCapture: func(*m.FocusEvent) { setProvListFocused(true) },
			OnBlurCapture:  func(*m.FocusEvent) { setProvListFocused(false) },
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if ev.Key != m.KeyEnter || ev.Mod != m.ModNone || !provListFocused || provFilterFocusedRef.Current || modalOpen {
					return
				}
				if cur == nil || cur.IsHeader || cur.IsSpacer {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				if narrowSingle {
					setProvListAutoFocus(false)
					switch {
					case cur.Prov != nil:
						pendingFocusIDRef.Current = "prov-en-" + cur.Prov.GetName()
					case cur.Spec != nil && cur.Spec.GetSkipsCredentials():
						pendingFocusIDRef.Current = "spec-add-" + cur.Spec.GetName()
					case methodsLoading && cur.Spec != nil:
						pendingFocusIDRef.Current = "signin-meth-0"
					case methodsErr == "" && len(methods) > 0:
						pendingFocusIDRef.Current = "signin-meth-0"
					case cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()):
						pendingFocusIDRef.Current = "spec-baseurl"
					default:
						pendingFocusIDRef.Current = "providers-detail-scroll"
					}
					setNarrowPane("detail")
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
				case methodsLoading && cur.Spec != nil:
					// Wait for sign-in methods to finish loading instead of jumping to Refresh.
					return
				case methodsErr == "" && len(methods) > 0:
					target = "signin-meth-0"
				case cur.Spec != nil && (cur.Spec.GetOwn() || cur.Spec.GetNeedsAddress() || cur.Spec.GetLocal()):
					target = "spec-baseurl"
				case methodsErr == "" && detailScrolls:
					target = "providers-detail-scroll"
				}
				appHandle.SetFocus(target)
			},
		}, m.VirtualList(m.VirtualListProps[provEntry]{
			ID:         "providers-list",
			AutoFocus:  provListAutoFocus,
			Items:      activeRows,
			Selected:   &pIdx,
			ItemHeight: 1,
			ItemKey:    func(e provEntry) string { return e.Key },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect:   func(i int, _ provEntry) { selectEntryAt(i) },
			OnActivate: func(i int, e provEntry) {
				if e.IsHeader || e.IsSpacer {
					return
				}
				selectEntryAt(i)
				if narrowSingle {
					setProvListAutoFocus(false)
					setNarrowPane("detail")
				}
			},
			RenderItem: func(e provEntry, _ int, selected, vlFocused bool) m.Node {
				focused := provListFocused || vlFocused
				if e.IsSpacer {
					return m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed()})
				}
				if e.IsHeader {
					return listGroupHeader(L, th, e.Header)
				}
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
						markStyle = markStyle.BGColor(th.FGHighlightBG)
						nameStyle = nameStyle.FGColor(th.FGHighlightStrong).BGColor(th.FGHighlightBG).Bold()
					} else if selected {
						markStyle = markStyle.BGColor(selBG)
						nameStyle = nameStyle.FGColor(th.FGHighlight).BGColor(selBG)
					}
					name := cmp.Or(state.CleanText(e.Prov.GetDisplayName()), e.Prov.GetName())
					return listRowFocus(L, th, selected, focused, leftRowRightPad, m.HStack(
						m.Text(mark, markStyle),
						m.Text(name, nameStyle),
					).Style(rowStyle))
				}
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
						detStyle = detStyle.BGColor(selBG)
					}
					parts = append(parts, m.Text("●", detStyle))
				}
				return listRowFocus(L, th, selected, focused, leftRowRightPad, m.HStack(parts...).Gap(L.GapInline).Style(rowStyle))
			},
		}))
	}

	provFilterRow := m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(leftTopPad, filterRightPad, 1, max(0, L.PaneX-1))},
		m.HStack(filterControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	)
	leftCol := m.Box(m.Props{Style: L.listColStyle(th)},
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
	} else {
		detailHdrLeft = m.Text("Providers", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText())
	}

	// Right detail geometry: use 2-column method grid when terminal width >= 150,
	// expanding past MaxFormW only for multi-method unconfigured specs so configured providers stay bounded.
	wideMethods := winW >= provTwoColBreakpoint
	fullWidthDetail := wideMethods && len(methods) > 1 && cur != nil && cur.Spec != nil
	paneW := max(24, winW-L.ListColW)
	if narrowSingle {
		paneW = winW
	}
	detailFormW := paneW
	if !fullWidthDetail {
		detailFormW = min(L.MaxFormW, paneW)
	}
	detailTextW := max(20, detailFormW-L.PaneX*2)
	detailTopPad := L.PaneY
	if L.PaneX >= 2 {
		detailTopPad = max(1, L.PaneY)
	}
	estDetailH := detailTopPad + max(1, L.PaneY)
	var detailNodes []m.Node
	if narrowSingle && cur != nil {
		detailNodes = append(detailNodes, detailHdrLeft)
		estDetailH++
	}
	if loading && len(activeRows) == 0 {
		detailNodes = append(detailNodes, m.Spinner(m.SpinnerProps{Label: "Loading providers…"}))
		estDetailH++
	}
	if loadErr != "" {
		msg := "Failed to load providers: " + loadErr
		detailNodes = append(detailNodes, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		estDetailH += estimateWrappedLines(detailTextW, msg)
	}

	// Renders sign-in method cards with a single frosted-ice primary CTA and flat secondary actions.
	renderMethodCards := func(provName, displayName, specName, acctName, preferAuth, idPrefix string, list []*providerv1.SignInMethod, twoCol bool, onPicked func()) m.Node {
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
			actionBtn := uiBtn(
				fmt.Sprintf("%s-%d", idPrefix, i),
				btnLabel,
				btnVariant,
				btnRole,
				false,
				func() {
					if onPicked != nil {
						onPicked()
					}
					startSignIn(provName, displayName, specName, acctName, mt)
				},
			)
			bodyLines := []m.Node{
				m.HStack(
					m.HStack(headerNodes...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					actionBtn,
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			}
			if about := state.CleanText(mt.GetAbout()); about != "" {
				bodyLines = append(bodyLines, m.Text(about, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			}
			if mt.GetOutside() && mt.GetElsewhere() != "" {
				bodyLines = append(bodyLines, m.Text(state.CleanText(mt.GetElsewhere()), m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			}
			cardBodies = append(cardBodies, bodyLines)
			keys = append(keys, fmt.Sprintf("%s-card-%d-%s", idPrefix, i, mt.GetName()))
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
				gridRows = append(gridRows, m.HStack(leftCard, rightCard).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStretch)))
			}
			return m.VStack(gridRows...).Gap(rowGap).Style(m.NewStyle().WPct(100))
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
		return estimateMethodCardsH(L, detailTextW, methods, wideMethods)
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
		return renderMethodCards(provName, displayName, specName, acctName, "", "signin-meth", methods, wideMethods, nil)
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
		if pr.GetWhy() != "" {
			why := state.CleanText(pr.GetWhy())
			metaLines = append(metaLines, m.Text(why, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			estDetailH += estimateWrappedLines(detailTextW, why)
		}
		if len(metaLines) > 0 {
			detailNodes = append(detailNodes, m.VStack(metaLines...).Gap(0).Style(m.NewStyle().WPct(100)))
		}

		// Provider controls row separating safe toggles from danger actions.
		safeToggles := m.HStack(
			uiSwitch("prov-en-"+provName, enabled, false, "Enabled", func(v bool) {
				runProvRPC(provDisplay, "", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
					_, err := svc.SetEnabled(ctx, &providerv1.SetEnabledRequest{Provider: provName, On: v})
					return err
				})
			}),
			uiSwitch("prov-off-"+provName, offered, false, "Show in model picker", func(v bool) {
				runProvRPC(provDisplay, "", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
					_, err := svc.SetOffered(ctx, &providerv1.SetOfferedRequest{Provider: provName, On: v})
					return err
				})
			}),
		).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, 0).WrapItems().Align(m.AlignCenter))

		dangerActions := m.HStack(
			uiBtn("prov-signout-"+provName, "Sign out", m.ButtonText, m.RoleWarning, false, func() {
				signOutAll := pr.GetRotate() || len(pr.GetAccounts()) > 1
				signOutMsg := fmt.Sprintf("Sign out of saved credentials for %s in profile %s?", provDisplay, cmp.Or(p.profile, "default"))
				confirmLabel := "Sign out"
				if signOutAll {
					confirmLabel = "Sign out all"
					if nAccts := len(pr.GetAccounts()); nAccts > 1 {
						signOutMsg = fmt.Sprintf("Sign out of all %d accounts and saved credentials for %s in profile %s?", nAccts, provDisplay, cmp.Or(p.profile, "default"))
					} else {
						signOutMsg = fmt.Sprintf("Sign out of all accounts and saved credentials for %s in profile %s?", provDisplay, cmp.Or(p.profile, "default"))
					}
				}
				setConfirm(&confirmAction{
					Title:   "Sign out of " + provDisplay,
					Message: signOutMsg,
					Confirm: confirmLabel,
					Role:    m.RoleWarning,
					Run: func() {
						runProvRPC(provDisplay, "Signed out.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
							_, err := svc.SignOut(ctx, &providerv1.SignOutRequest{Provider: provName, All: signOutAll})
							return err
						})
					},
				})
			}),
			uiBtn("prov-remove-"+provName, "Remove", m.ButtonText, m.RoleDanger, false, func() {
				setConfirm(&confirmAction{
					Title:   "Remove " + provDisplay,
					Message: fmt.Sprintf("Remove %s and its settings from profile %s?", provDisplay, cmp.Or(p.profile, "default")),
					Confirm: "Remove provider",
					Role:    m.RoleDanger,
					Run: func() {
						runProvRPC(provDisplay, "Removed provider.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
							_, err := svc.Remove(ctx, &providerv1.RemoveRequest{Provider: provName})
							return err
						})
					},
				})
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

		detailNodes = append(detailNodes, m.HStack(
			safeToggles,
			dangerActions,
		).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapCol, 0).Justify(m.JustifySpaceBetween).WrapItems().Align(m.AlignCenter)))
		if detailTextW < 58 {
			estDetailH += 2
		} else {
			estDetailH++
		}

		if pr.GetOwn() {
			submitAddress := func() {
				cli := p.app.Client()
				if cli == nil || addrSaving {
					return
				}
				seq, ok := addrGateRef.Current.tryStart()
				if !ok {
					return
				}
				nextAddr := strings.TrimSpace(addrDraft)
				var keyPtr *string
				if addrNeedsKey {
					k := strings.TrimSpace(addrKeyDraft)
					keyPtr = &k
				}
				setAddrSaving(true)
				setAddrErr("")
				go func() {
					defer func() {
						if addrGateRef.Current.finish(seq) {
							setAddrSaving(false)
						}
					}()
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					svc := providerv1connect.NewProviderServiceClient(cli.Conn())
					res, err := svc.SetAddress(ctx, &providerv1.SetAddressRequest{
						Provider: provName,
						Address:  nextAddr,
						Key:      keyPtr,
					})
					if !addrGateRef.Current.isCurrent(seq) {
						return
					}
					if err != nil {
						setAddrErr(state.ErrorMessage(err))
						return
					}
					if res != nil && res.GetNeedsKey() {
						setAddrNeedsKey(true)
						setAddrErr(cmp.Or(state.CleanText(res.GetSaid()), "Changing server origin requires an API key for the new address."))
						return
					}
					setAddrEditProv("")
					setAddrNeedsKey(false)
					setAddrKeyDraft("")
					setAddrErr("")
					setBaseURLEdited(false)
					p.app.Notify("success", provDisplay, cmp.Or(state.CleanText(res.GetSaid()), "Updated server address."))
					reload()
				}()
			}

			if addrEditProv == provName {
				addrRows := []m.Node{
					m.Text("Server address (leave blank for default)", m.NewStyle().FGColor(th.FGSecondary)),
					m.Box(m.Props{
						Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
						OnFocusCapture: func(*m.FocusEvent) { baseURLFocusedRef.Current = true },
						OnBlurCapture:  func(*m.FocusEvent) { baseURLFocusedRef.Current = false },
					}, m.Input(m.InputProps{
						ID:          "prov-addr-input-" + provName,
						Value:       &addrDraft,
						Placeholder: "https://…",
						AutoFocus:   true,
						Rounded:     m.RadiusNone,
						OnChange: func(v string) {
							setAddrDraft(v)
							if addrNeedsKey {
								setAddrNeedsKey(false)
								setAddrKeyDraft("")
								setAddrErr("")
							}
						},
						OnSubmit: func(string) { submitAddress() },
						OnKeyDown: func(ev *m.KeyEvent) {
							if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
								ev.StopPropagation()
								ev.PreventDefault()
								if !addrSaving {
									setAddrEditProv("")
									setAddrNeedsKey(false)
									setAddrKeyDraft("")
									setAddrErr("")
								}
							}
						},
						Style: formInputStyle(th).WPct(100),
					})),
				}
				addrCardH := 5
				if addrErr != "" {
					errColor := th.Error
					if addrNeedsKey {
						errColor = th.Warning
					}
					addrRows = append(addrRows, m.Text(addrErr, m.NewStyle().FGColor(errColor).WrapMode(m.WrapWord)))
					addrCardH += estimateWrappedLines(max(16, detailTextW-L.CardX*2-2), addrErr)
				}
				if addrNeedsKey {
					addrRows = append(addrRows,
						m.Text("API key for new address (leave blank to clear stored key)", m.NewStyle().FGColor(th.FGSecondary)),
						m.Box(m.Props{
							Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
							OnFocusCapture: func(*m.FocusEvent) { baseURLFocusedRef.Current = true },
							OnBlurCapture:  func(*m.FocusEvent) { baseURLFocusedRef.Current = false },
						}, m.Input(m.InputProps{
							ID:          "prov-addr-key-" + provName,
							Value:       &addrKeyDraft,
							Password:    true,
							Placeholder: "Enter API key…",
							AutoFocus:   true,
							Rounded:     m.RadiusNone,
							OnChange:    setAddrKeyDraft,
							OnSubmit:    func(string) { submitAddress() },
							OnKeyDown: func(ev *m.KeyEvent) {
								if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
									ev.StopPropagation()
									ev.PreventDefault()
									if !addrSaving {
										setAddrEditProv("")
										setAddrNeedsKey(false)
										setAddrKeyDraft("")
										setAddrErr("")
									}
								}
							},
							Style: formInputStyle(th).WPct(100),
						})),
					)
					addrCardH += 2
				}
				addrRows = append(addrRows, m.HStack(
					uiBtnLoading("prov-addr-save-"+provName, "Save", m.ButtonSolid, m.RolePrimary, addrSaving, addrSaving, submitAddress),
					uiBtn("prov-addr-cancel-"+provName, "Cancel", m.ButtonText, m.RoleDefault, addrSaving, func() {
						if !addrSaving {
							setAddrEditProv("")
							setAddrNeedsKey(false)
							setAddrKeyDraft("")
							setAddrErr("")
						}
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0).Align(m.AlignCenter)))
				detailNodes = append(detailNodes, cardBox(L, th, true, addrRows...))
				estDetailH += addrCardH + 1
			} else {
				shownAddr := cmp.Or(strings.TrimSpace(pr.GetBaseUrl()), "Default")
				detailNodes = append(detailNodes, m.HStack(
					m.HStack(
						m.Text("Address:", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
						m.Text(shownAddr, m.NewStyle().FGColor(th.FG).MinW(0).Truncate()),
					).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					uiBtn("prov-edit-addr-"+provName, "Edit", m.ButtonText, m.RoleDefault, false, func() {
						setAddrDraft(pr.GetBaseUrl())
						setAddrKeyDraft("")
						setAddrNeedsKey(false)
						setAddrErr("")
						setAddrEditProv(provName)
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)))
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
				if !acct.GetActive() {
					actControls = append(actControls, uiBtn("acct-use-"+provName+"-"+acctName, "Use", m.ButtonFlat, m.RolePrimary, false, func() {
						runProvRPC(provDisplay, "Pinned account "+acctDisplay+".", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
							_, err := svc.UseAccount(ctx, &providerv1.UseAccountRequest{Provider: provName, Account: acctName})
							return err
						})
					}))
				}
				reSignInBusy := reSignInLoadingKey == provName+":"+acctName
				for _, act := range acct.GetActions() {
					switch act {
					case providerv1.AccountAction_ACCOUNT_ACTION_SIGN_IN:
						actControls = append(actControls, uiBtnLoading("acct-signin-"+provName+"-"+acctName, "Re-sign in", m.ButtonText, m.RoleDefault, reSignInBusy, reSignInBusy, func() {
							openAccountReSignIn(provName, provDisplay, acctName, acct.GetAuth())
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_EDIT_KEY:
						actControls = append(actControls, uiBtnLoading("acct-editkey-"+provName+"-"+acctName, "Update key", m.ButtonText, m.RoleDefault, reSignInBusy, reSignInBusy, func() {
							openAccountReSignIn(provName, provDisplay, acctName, acct.GetAuth())
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_RENEW:
						actControls = append(actControls, uiBtn("acct-renew-"+provName+"-"+acctName, "Renew", m.ButtonText, m.RoleDefault, false, func() {
							runProvRPC(acctDisplay, "Renewed token.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.Renew(ctx, &providerv1.RenewRequest{Provider: provName, Account: acctName})
								return err
							})
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_CLEAR_LIMIT:
						actControls = append(actControls, uiBtn("acct-reset-"+provName+"-"+acctName, "Reset limit", m.ButtonText, m.RoleDefault, false, func() {
							runProvRPC(acctDisplay, "Cleared rate limit.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.Reset(ctx, &providerv1.ResetRequest{Provider: provName, Account: acctName})
								return err
							})
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_ROTATION:
						rotOn := acct.GetRotate()
						actControls = append(actControls, uiSwitch(
							"acct-rot-"+provName+"-"+acctName,
							rotOn,
							false,
							"Rotation",
							func(v bool) {
								runProvRPC(acctDisplay, "", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
									_, err := svc.SetTurns(ctx, &providerv1.SetTurnsRequest{Provider: provName, Account: acctName, On: v})
									return err
								})
							},
						))
					case providerv1.AccountAction_ACCOUNT_ACTION_MOVE_UP:
						targetPlace := max(int32(0), acct.GetPlace()-1)
						actControls = append(actControls, uiBtn("acct-up-"+provName+"-"+acctName, "Move up", m.ButtonText, m.RoleDefault, false, func() {
							runProvRPC(acctDisplay, "Moved account up.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.MoveAccount(ctx, &providerv1.MoveAccountRequest{Provider: provName, Account: acctName, Priority: targetPlace})
								return err
							})
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_MOVE_DOWN:
						targetPlace := acct.GetPlace() + 1
						actControls = append(actControls, uiBtn("acct-down-"+provName+"-"+acctName, "Move down", m.ButtonText, m.RoleDefault, false, func() {
							runProvRPC(acctDisplay, "Moved account down.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.MoveAccount(ctx, &providerv1.MoveAccountRequest{Provider: provName, Account: acctName, Priority: targetPlace})
								return err
							})
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_STORE_KEY:
						actControls = append(actControls, uiBtn("acct-store-"+provName+"-"+acctName, "Save key", m.ButtonText, m.RoleDefault, false, func() {
							runProvRPC(acctDisplay, "Stored API key in profile.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
								_, err := svc.KeepKey(ctx, &providerv1.KeepKeyRequest{Provider: provName, Account: acctName})
								return err
							})
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_RENAME:
						actControls = append(actControls, uiBtn("acct-rename-"+provName+"-"+acctName, "Rename", m.ButtonText, m.RoleDefault, false, func() {
							setRenameDraft(acctDisplay)
							setRenameAcct(&renameAccountState{
								ProvName:    provName,
								ProvDisplay: provDisplay,
								AcctName:    acctName,
								Current:     acctDisplay,
							})
						}))
					case providerv1.AccountAction_ACCOUNT_ACTION_REMOVE:
						actControls = append(actControls, uiBtn("acct-rm-"+provName+"-"+acctName, "Remove", m.ButtonText, m.RoleDanger, false, func() {
							setConfirm(&confirmAction{
								Title:   "Remove account",
								Message: fmt.Sprintf("Remove account %s from %s?", acctDisplay, provDisplay),
								Confirm: "Remove account",
								Role:    m.RoleDanger,
								Run: func() {
									runProvRPC(acctDisplay, "Removed account.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
										_, err := svc.RemoveAccount(ctx, &providerv1.RemoveAccountRequest{Provider: provName, Account: acctName})
										return err
									})
								},
							})
						}))
					}
				}

				cardRows := []m.Node{
					m.HStack(hdrBadges...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)),
				}
				acctInnerW := max(16, detailTextW-L.CardX*2-2)
				acctH := 1
				sub := cmp.Or(state.CleanText(acct.GetIdentity()), state.CleanText(acct.GetStanding()), state.CleanText(acct.GetCredentialSource()))
				if sub != "" {
					cardRows = append(cardRows, m.Text(sub, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
					acctH += estimateWrappedLines(acctInnerW, sub)
				}
				if tr := state.CleanText(acct.GetTrouble()); tr != "" {
					cardRows = append(cardRows, m.Text(tr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
					acctH += estimateWrappedLines(acctInnerW, tr)
				}
				if len(actControls) > 0 {
					cardRows = append(cardRows, m.HStack(actControls...).Gap(0).Style(m.NewStyle().GapXY(L.GapCol, 0).WrapItems().Align(m.AlignCenter)))
					acctH++
					if len(actControls) > 4 && acctInnerW < 76 {
						acctH++
					}
				}
				estDetailH += 2 + acctH
				acctCards = append(acctCards, m.Box(m.Props{
					Key:   "acct-" + acctName,
					Style: m.NewStyle().WPct(100),
				}, cardBox(L, th, true, cardRows...)))
			}
			estDetailH += max(0, len(acctCards)-1) * L.GapBlock
			detailNodes = append(detailNodes, m.VStack(
				microLabel(th, fmt.Sprintf("Accounts (%d)", len(accts))),
				m.VStack(acctCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
			).Gap(0).Style(m.NewStyle().WPct(100)))
		}

		// Connect / Add another account section with optional account label input.
		detailNodes = append(detailNodes,
			m.Divider(),
			m.VStack(
				microLabel(th, "Add account"),
				m.VStack(
					m.Text("Label (optional)", m.NewStyle().FGColor(th.FGSecondary)),
					m.Box(m.Props{
						Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
						OnFocusCapture: func(*m.FocusEvent) { acctLabelFocusedRef.Current = true },
						OnBlurCapture:  func(*m.FocusEvent) { acctLabelFocusedRef.Current = false },
					}, m.Input(m.InputProps{
						ID:          "prov-account-label",
						Value:       &accountTitle,
						Placeholder: "e.g., Work, Personal…",
						Rounded:     m.RadiusNone,
						OnChange:    setAccountTitle,
						Style:       formInputStyle(th).WPct(100),
					})),
				).Gap(0).Style(m.NewStyle().WPct(100)),
			).Gap(0).Style(m.NewStyle().WPct(100)),
			renderSignInMethods(provName, provDisplay, "", ""),
		)
		estDetailH += 4 + estimateMethodsH()

		// Models section with explicit Set primary button and active primary indicator.
		mIdx := 0
		selModelID := ""
		if len(models) > 0 {
			selModelID = models[0]
			for i, mid := range models {
				if mid == selectedModel {
					mIdx = i
					selModelID = mid
					break
				}
			}
		}
		selIsPrimary := resp != nil && resp.GetPrimaryProvider() == provName && resp.GetPrimaryModel() == selModelID && selModelID != ""
		executeSetPrimary := func(ctx context.Context, cli *icebath.Client, seq uint64, mid, token string) {
			svc := providerv1connect.NewProviderServiceClient(cli.Conn())
			if _, err := svc.SetPrimary(ctx, &providerv1.SetPrimaryRequest{Provider: provName, Model: mid, Token: token}); err != nil {
				if primaryGateRef.Current.isCurrent(seq) {
					p.app.Notify("error", "Primary model", state.ErrorMessage(err))
				}
				return
			}
			if !primaryGateRef.Current.isCurrent(seq) {
				return
			}
			if sid := p.app.Active.Get().ID; sid != "" {
				if curCli := p.app.Client(); curCli != nil {
					if _, err := agentv1connect.NewAgentServiceClient(curCli.Conn()).SetModel(ctx, &agentv1.SetModelRequest{
						SessionId: sid,
						Provider:  provName,
						Model:     mid,
						Confirm:   token,
					}); err != nil {
						if primaryGateRef.Current.isCurrent(seq) {
							p.app.Notify("warning", "Primary model", fmt.Sprintf("Primary model set to %s, but switching the active session failed: %s", mid, state.ErrorMessage(err)))
							reload()
						}
						return
					}
				}
			}
			if !primaryGateRef.Current.isCurrent(seq) {
				return
			}
			p.app.Notify("success", "Primary model", fmt.Sprintf("Primary model set to %s.", mid))
			reload()
		}
		applyPrimaryModel := func(mid, token string) {
			cli := p.app.Client()
			if cli == nil {
				return
			}
			seq, ok := primaryGateRef.Current.tryStart()
			if !ok {
				return
			}
			setPrimarySaving(true)
			go func() {
				defer func() {
					if primaryGateRef.Current.finish(seq) {
						setPrimarySaving(false)
					}
				}()
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				executeSetPrimary(ctx, cli, seq, mid, token)
			}()
		}
		setPrimaryModel := func(mid string) {
			if mid == "" || primarySaving {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				return
			}
			seq, ok := primaryGateRef.Current.tryStart()
			if !ok {
				return
			}
			setPrimarySaving(true)
			go func() {
				defer func() {
					if primaryGateRef.Current.finish(seq) {
						setPrimarySaving(false)
					}
				}()
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				svc := providerv1connect.NewProviderServiceClient(cli.Conn())
				gr, err := svc.Guard(ctx, &providerv1.GuardRequest{
					Provider: provName,
					Model:    mid,
					Setting:  "model",
				})
				if !primaryGateRef.Current.isCurrent(seq) {
					return
				}
				if err != nil {
					p.app.Notify("error", "Primary model", state.ErrorMessage(err))
					return
				}
				if gr != nil && gr.GetNever() {
					refusal := cmp.Or(state.CleanText(gr.GetText()), fmt.Sprintf("%s cannot be set as the primary model.", mid))
					p.app.Notify("error", cmp.Or(state.CleanText(gr.GetTitle()), "Model blocked"), refusal)
					return
				}
				if gr != nil && len(gr.GetWarnings()) > 0 {
					warnMsg := state.CleanText(gr.GetText())
					if warnMsg == "" {
						var lines []string
						for _, w := range gr.GetWarnings() {
							if txt := state.CleanText(w.GetText()); txt != "" {
								lines = append(lines, txt)
							}
						}
						warnMsg = cmp.Or(strings.Join(lines, "\n"), fmt.Sprintf("Allow %s as the primary model?", mid))
					}
					token := gr.GetToken()
					setConfirm(&confirmAction{
						Title:   cmp.Or(state.CleanText(gr.GetTitle()), "Confirm primary model"),
						Message: warnMsg,
						Confirm: "Allow and set primary",
						Role:    m.RoleWarning,
						Run: func() {
							applyPrimaryModel(mid, token)
						},
					})
					return
				}
				token := ""
				if gr != nil {
					token = gr.GetToken()
				}
				executeSetPrimary(ctx, cli, seq, mid, token)
			}()
		}

		if len(models) == 0 {
			detailNodes = append(detailNodes,
				m.Divider(),
				m.VStack(
					microLabel(th, "Models"),
					m.Text("No models", m.NewStyle().FGColor(th.FGSecondary)),
				).Gap(0).Style(m.NewStyle().WPct(100)),
			)
			estDetailH += 3
		} else {
			listH := min(10, max(5, len(models)+2))
			estDetailH += 2 + listH
			detailNodes = append(detailNodes,
				m.Divider(),
				m.VStack(
					m.HStack(
						microLabel(th, fmt.Sprintf("Models (%d)", len(models))),
						uiBtnLoading("prov-set-primary-"+provName, "Set primary", m.ButtonText, m.RolePrimary, selModelID == "" || selIsPrimary || primarySaving, primarySaving, func() {
							setPrimaryModel(selModelID)
						}),
					).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
					m.Box(m.Props{
						Style:          m.NewStyle().WPct(100).H(listH),
						OnFocusCapture: func(*m.FocusEvent) { modelsFocusedRef.Current = true },
						OnBlurCapture:  func(*m.FocusEvent) { modelsFocusedRef.Current = false },
					}, m.VirtualList(m.VirtualListProps[string]{
						ID:         "prov-models-" + provName,
						Items:      models,
						Selected:   &mIdx,
						ItemHeight: 1,
						Filterable: true,
						ItemKey:    func(s string) string { return s },
						FilterKey:  func(s string) string { return s },
						Style:      m.NewStyle().WPct(100).HPct(100),
						OnSelect:   func(_ int, mid string) { setSelectedModel(mid) },
						OnActivate: func(_ int, mid string) {
							setSelectedModel(mid)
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
									pSt = pSt.BGColor(selBG)
								}
								parts = append(parts, m.Text("Primary", pSt))
							}
							modelsRowRightPad := 0
							if len(models) > max(1, listH-1) {
								modelsRowRightPad = L.ScrollGap
							}
							return listRowFocusPad(L, th, selected, focused, 0, modelsRowRightPad, m.HStack(parts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)))
						},
					})),
				).Gap(0).Style(m.NewStyle().WPct(100)),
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
			detailNodes = append(detailNodes, m.VStack(metaLines...).Gap(0).Style(m.NewStyle().WPct(100)))
		}
		if sp.GetOwn() || sp.GetNeedsAddress() || sp.GetLocal() {
			detailNodes = append(detailNodes, m.VStack(
				m.Text("Base URL", m.NewStyle().FGColor(th.FGSecondary)),
				m.Box(m.Props{
					Style:          m.NewStyle().WPct(100).MaxW(provInputMaxW),
					OnFocusCapture: func(*m.FocusEvent) { baseURLFocusedRef.Current = true },
					OnBlurCapture:  func(*m.FocusEvent) { baseURLFocusedRef.Current = false },
				}, m.Input(m.InputProps{
					ID:          "spec-baseurl",
					Value:       &baseURL,
					Placeholder: "Server base URL…",
					Rounded:     m.RadiusNone,
					OnChange: func(v string) {
						setBaseURL(v)
						setBaseURLEdited(true)
					},
					Style: formInputStyle(th).WPct(100),
				})),
			).Gap(0).Style(m.NewStyle().WPct(100)))
			estDetailH += 2
		}
		if sp.GetSkipsCredentials() {
			detailNodes = append(detailNodes, m.HStack(
				uiBtn("spec-add-"+specName, "Add Provider", m.ButtonSolid, m.RolePrimary, false, func() {
					runProvRPC(specDisplay, "Provider added.", func(ctx context.Context, svc providerv1connect.ProviderServiceClient) error {
						res, err := svc.Add(ctx, &providerv1.AddRequest{Spec: specName, BaseUrl: strings.TrimSpace(baseURL)})
						if err != nil {
							return err
						}
						if res != nil && res.GetProvider() != nil {
							setListMode("configured")
							setSelectedKey("p:" + res.GetProvider().GetName())
						}
						return nil
					})
				}),
			))
			estDetailH++
		}
		if !(sp.GetSkipsCredentials() && !methodsLoading && methodsErr == "" && len(methods) == 0) {
			detailNodes = append(detailNodes, m.VStack(
				microLabel(th, "Sign in"),
				renderSignInMethods("", specDisplay, specName, ""),
			).Gap(0).Style(m.NewStyle().WPct(100)))
			estDetailH += 1 + estimateMethodsH()
		}
	}

	// Interactive Sign-In Modal driven by (*icebath.Client).SignIn.
	var signInModal m.Node
	if flow.Active || flow.DoneMsg != "" || flow.ErrorMsg != "" {
		textWFull := modalInnerW(L.DialogAuthW, winW)
		textWScroll := max(16, textWFull-L.ScrollGap-1)

		var infoNodes []m.Node
		var estTexts []string
		extraLines := 0
		if curPrompt == nil && flow.Stage != "" {
			infoNodes = append(infoNodes, m.Spinner(m.SpinnerProps{Label: flow.Stage, Role: m.RolePrimary}))
			estTexts = append(estTexts, flow.Stage)
		}
		for i, ln := range flow.Lines {
			infoNodes = append(infoNodes, m.Text(ln, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)).Key(fmt.Sprintf("sl-%d", i)))
			estTexts = append(estTexts, ln)
		}
		if flow.Code != "" {
			codeVal := flow.Code
			codeLine := "Code: " + codeVal
			infoNodes = append(infoNodes, cardBox(L, th, true,
				m.HStack(
					m.Text(codeLine, m.NewStyle().FGColor(th.Primary).Bold().Grow(1).MinW(0).WrapMode(m.WrapWord)),
					uiBtn("signin-copy-code", "Copy code", m.ButtonFlat, m.RoleDefault, false, func() {
						clip.Copy(codeVal)
						p.app.Notify("success", cmp.Or(flow.ProviderName, "Sign-In"), "Copied verification code.")
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			))
			estTexts = append(estTexts, codeLine)
			extraLines += 2
		}
		if flow.Link != "" {
			linkVal := flow.Link
			urlLine := "URL: " + linkVal
			infoNodes = append(infoNodes, m.HStack(
				m.Text(urlLine, m.NewStyle().FGColor(th.Primary).Underline().Link(linkVal).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				uiBtn("signin-copy-url", "Copy URL", m.ButtonFlat, m.RoleDefault, false, func() {
					clip.Copy(linkVal)
					p.app.Notify("success", cmp.Or(flow.ProviderName, "Sign-In"), "Copied sign-in URL.")
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
			urlBtnReserve := m.StringWidth("Copy URL") + 4 + L.GapInline
			extraLines += estimateWrappedLines(max(16, textWFull-urlBtnReserve), urlLine)
		}
		if flow.DoneMsg != "" {
			infoNodes = append(infoNodes, m.Text(flow.DoneMsg, m.NewStyle().FGColor(th.Success).Bold().WrapMode(m.WrapWord)))
			estTexts = append(estTexts, flow.DoneMsg)
		}
		if flow.ErrorMsg != "" {
			infoNodes = append(infoNodes, m.Text(flow.ErrorMsg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estTexts = append(estTexts, flow.ErrorMsg)
			for i, adv := range flow.Advice {
				line := "· " + adv
				infoNodes = append(infoNodes, m.Text(line, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)).Key(fmt.Sprintf("adv-%d", i)))
				estTexts = append(estTexts, line)
			}
		}

		var modalChildren []m.Node
		if len(infoNodes) > 0 {
			maxScrollH := max(8, winH-12)
			promptReserve := 0
			if curPrompt != nil {
				promptReserve = 3
				if curPrompt.Refused != "" {
					promptReserve = 5
				}
			}
			scrollCap := max(3, min(maxScrollH, winH-12-promptReserve))
			estHFull := estimateWrappedLines(textWFull, estTexts...) + extraLines + max(0, len(infoNodes)-1)*L.GapBlock
			if estHFull <= scrollCap {
				modalChildren = append(modalChildren, m.VStack(infoNodes...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
			} else {
				estH := estimateWrappedLines(textWScroll, estTexts...) + extraLines + max(0, len(infoNodes)-1)*L.GapBlock
				scrollH := max(1, min(scrollCap, estH))
				modalChildren = append(modalChildren, m.ScrollView(m.ScrollViewProps{
					ID:        "signin-modal-scroll",
					Focusable: estHFull > scrollCap,
					Style:     m.NewStyle().WPct(100).H(scrollH).MaxH(maxScrollH),
				}, m.VStack(infoNodes...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0))))
			}
		}

		var submitPrompt func(string, bool)
		canEnterManually := false
		if curPrompt != nil {
			pr := curPrompt
			canEnterManually = pr.Kind == "file"
			submitPrompt = func(val string, allowEmpty bool) {
				if !allowEmpty && strings.TrimSpace(val) == "" {
					return
				}
				select {
				case pr.ReplyCh <- signInReply{Value: val}:
				default:
				}
				setFlowInput("")
			}
			var promptLabel m.Node = m.Text(pr.Text, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord))
			if pr.Secret {
				promptLabel = m.HStack(
					m.Text(pr.Text, m.NewStyle().FGColor(th.FG).MinW(0).WrapMode(m.WrapWord)),
					m.Text("(hidden)", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter))
			}
			promptHeader := []m.Node{promptLabel}
			promptGap := 0
			if pr.Refused != "" {
				promptHeader = append(promptHeader, m.Text(pr.Refused, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
				promptGap = 1
			}
			inputNode := m.Input(m.InputProps{
				ID:          "signin-prompt-input",
				Value:       &flowInput,
				Password:    pr.Secret,
				Placeholder: promptPlaceholder(pr),
				AutoFocus:   true,
				Rounded:     m.RadiusNone,
				OnChange:    setFlowInput,
				OnSubmit:    func(val string) { submitPrompt(val, false) },
				Style:       formInputStyle(th).WPct(100),
			}).Key(fmt.Sprintf("signin-prompt-%s-%d", pr.Kind, pr.Seq))
			modalChildren = append(modalChildren, m.VStack(
				m.VStack(promptHeader...).Gap(0).Style(m.NewStyle().WPct(100)),
				inputNode,
			).Gap(promptGap).Style(m.NewStyle().WPct(100)))
		}

		var footer m.Node
		if flow.DoneMsg != "" || flow.ErrorMsg != "" {
			footer = dialogFooter(L, th, "Esc to close",
				uiBtnAutoFocus("signin-modal-close", "Close", m.ButtonSolid, m.RolePrimary, false, func() {
					setFlow(signInFlowState{})
				}),
			)
		} else {
			btns := []m.Node{
				uiBtn("signin-modal-cancel", "Cancel", m.ButtonText, m.RoleDefault, false, func() {
					cancelSignIn()
					setFlow(signInFlowState{})
				}),
			}
			if submitPrompt != nil {
				if canEnterManually {
					btns = append(btns, uiBtn("signin-modal-manual", "Enter manually", m.ButtonText, m.RoleDefault, false, func() {
						submitPrompt("", true)
					}))
				}
				hasValue := strings.TrimSpace(flowInput) != ""
				canSubmit := hasValue
				submitVariant := m.ButtonFlat
				submitRole := m.RoleDefault
				if hasValue {
					submitVariant = m.ButtonSolid
					submitRole = m.RolePrimary
				}
				btns = append(btns, uiBtn("signin-modal-submit", "Submit", submitVariant, submitRole, !canSubmit, func() {
					if canSubmit {
						submitPrompt(flowInput, false)
					}
				}))
			}
			footer = dialogFooter(L, th, "Esc to cancel", btns...)
		}

		signInModal = uiModal(
			true,
			cmp.Or(flow.Title, "Provider Sign-In"),
			"",
			L.DialogAuthW,
			winW,
			winH,
			footer,
			func() { cancelSignIn(); setFlow(signInFlowState{}) },
			modalChildren...,
		)
	}

	// Confirmation modal for destructive Sign out and Remove actions.
	var confirmModal m.Node
	if confirm != nil {
		ca := confirm
		confirmModal = uiModal(
			true,
			ca.Title,
			"",
			L.DialogFormW,
			winW,
			winH,
			dialogFooter(L, th, "Esc to cancel",
				uiBtnAutoFocus("prov-confirm-cancel", "Cancel", m.ButtonText, m.RoleDefault, false, func() { setConfirm(nil) }),
				uiBtn("prov-confirm-ok", ca.Confirm, m.ButtonSolid, ca.Role, false, func() {
					setConfirm(nil)
					ca.Run()
				}),
			),
			func() { setConfirm(nil) },
			m.Text(ca.Message, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	}

	// Method chooser modal when re-signing in an account with multiple valid methods.
	var pickerModal m.Node
	if methodPicker != nil {
		mp := methodPicker
		pickerInnerW := modalInnerW(L.DialogFormW, winW)
		estH := estimateMethodCardsH(L, pickerInnerW, mp.Methods, false)
		maxListH := max(4, winH-12)
		pickerScrolls := estH > maxListH
		if pickerScrolls {
			estH = estimateMethodCardsH(L, max(16, pickerInnerW-(L.ScrollGap+1)), mp.Methods, false)
		}
		cards := renderMethodCards(mp.ProvName, mp.ProvDisplay, "", mp.AcctName, mp.AcctAuth, "resignin-meth", mp.Methods, false, func() { setMethodPicker(nil) })
		if pickerScrolls {
			cards = m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(0, L.ScrollGap, 0, 0)}, cards)
		}
		pickerModal = uiModal(
			true,
			fmt.Sprintf("Re-sign in · %s", mp.ProvDisplay),
			"",
			L.DialogFormW,
			winW,
			winH,
			dialogFooter(L, th, "Esc to cancel",
				uiBtn("prov-picker-cancel", "Cancel", m.ButtonText, m.RoleDefault, false, func() { setMethodPicker(nil) }),
			),
			func() { setMethodPicker(nil) },
			m.Text("Choose how to reconnect this account:", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			m.ScrollView(m.ScrollViewProps{
				ID:        "prov-picker-scroll",
				Focusable: pickerScrolls,
				Style:     m.NewStyle().WPct(100).H(min(maxListH, estH)).Fixed(),
			}, cards),
		)
	}

	// Rename account modal backed by ProviderService.RenameAccount.
	var renameModal m.Node
	if renameAcct != nil {
		ra := renameAcct
		submitRename := func(val string) {
			nextName := strings.TrimSpace(val)
			if nextName == "" || renameSaving {
				return
			}
			cli := p.app.Client()
			if cli == nil {
				return
			}
			seq, ok := renameGateRef.Current.tryStart()
			if !ok {
				return
			}
			setRenameSaving(true)
			go func() {
				defer func() {
					if renameGateRef.Current.finish(seq) {
						setRenameSaving(false)
					}
				}()
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				svc := providerv1connect.NewProviderServiceClient(cli.Conn())
				_, err := svc.RenameAccount(ctx, &providerv1.RenameAccountRequest{
					Provider: ra.ProvName,
					Account:  ra.AcctName,
					Name:     nextName,
				})
				if !renameGateRef.Current.isCurrent(seq) {
					return
				}
				if err != nil {
					p.app.Notify("error", ra.ProvDisplay, state.ErrorMessage(err))
					return
				}
				setRenameAcct(nil)
				p.app.Notify("success", ra.ProvDisplay, "Renamed account to "+nextName+".")
				reload()
			}()
		}
		renameModal = uiModal(
			true,
			fmt.Sprintf("Rename account · %s", ra.ProvDisplay),
			"",
			L.DialogFormW,
			winW,
			winH,
			dialogFooter(L, th, "Esc to cancel",
				uiBtn("prov-rename-cancel", "Cancel", m.ButtonText, m.RoleDefault, renameSaving, func() { setRenameAcct(nil) }),
				uiBtnLoading("prov-rename-save", "Rename", m.ButtonSolid, m.RolePrimary, strings.TrimSpace(renameDraft) == "" || renameSaving, renameSaving, func() {
					submitRename(renameDraft)
				}),
			),
			func() {
				if !renameSaving {
					setRenameAcct(nil)
				}
			},
			m.VStack(
				m.Text("New display name for this account:", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				m.Input(m.InputProps{
					ID:          "prov-acct-rename-input",
					Value:       &renameDraft,
					Placeholder: "Account name…",
					AutoFocus:   true,
					Rounded:     m.RadiusNone,
					OnChange:    setRenameDraft,
					OnSubmit:    submitRename,
					Style:       formInputStyle(th).WPct(100),
				}),
			).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
		)
	}

	estDetailH += max(0, len(detailNodes)-1) * L.GapBlock
	detailScrolls = estDetailH > availDetailH
	explicitRefresh := func() {
		forceModelsRefreshRef.Current = true
		reload()
	}
	var detailHeader m.Node
	if fullWidthDetail {
		detailHeader = paneHeader(L, th, detailHdrLeft, refreshBtn("prov-refresh", "Refresh", explicitRefresh))
	} else {
		headerBarSt := m.NewStyle().WPct(100).MaxW(L.MaxFormW).H(1).Fixed().Row().
			Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
			GapAll(L.GapCol).PadXY(L.PaneX, 0).Clip()
		detailHeader = m.VStack(
			m.Box(m.Props{Style: headerBarSt}, detailHdrLeft, refreshBtn("prov-refresh", "Refresh", explicitRefresh)),
			m.Divider(),
		).Style(m.NewStyle().WPct(100).Fixed())
	}

	detailScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "providers-detail-scroll",
		Focusable: detailScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1),
	}, provDetailWrap(L, detailScrolls, fullWidthDetail, detailNodes...))

	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("prov-pane-list", "Providers", m.Color{}, narrowPane != "detail", func() {
				setNarrowPane("list")
			}),
			segmentedChip("prov-pane-detail", "Details", m.Color{}, narrowPane == "detail", func() {
				setProvListAutoFocus(false)
				setNarrowPane("detail")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

		if narrowPane == "detail" {
			return m.Box(m.Props{
				Style: m.NewStyle().WPct(100).HPct(100).Col(),
				OnFocusCapture: func(*m.FocusEvent) {
					userFocusMovedRef.Current = true
					if provListAutoFocus {
						setProvListAutoFocus(false)
					}
				},
			},
				paneHeader(L, th, switcher, refreshBtn("prov-refresh", "Refresh", explicitRefresh)),
				m.Box(m.Props{Key: "prov-narrow-detail", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()}, detailScroll),
				signInModal,
				confirmModal,
				pickerModal,
				renameModal,
			)
		}
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, switcher, modeTabs),
			m.Box(m.Props{Key: "prov-narrow-list", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()}, provFilterRow, leftBody),
			signInModal,
			confirmModal,
			pickerModal,
			renameModal,
		)
	}

	rightCol := m.Box(m.Props{
		Style: m.NewStyle().Grow(1).MinW(0).HPct(100).Col(),
		OnFocusCapture: func(*m.FocusEvent) {
			userFocusMovedRef.Current = true
			if provListAutoFocus {
				setProvListAutoFocus(false)
			}
		},
	},
		detailHeader,
		detailScroll,
	)

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()},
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
// or a local loopback URL (localhost:8080, 127.0.0.1:8080, [::1]:8080, http(s)://localhost:8080).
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
	if u.Scheme != "http" && u.Scheme != "https" {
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

// localModelsComp renders the Local Models (llama.cpp) sub-tab backed by LocalModelsService.
var localModelsComp = m.Component(func(c *m.Ctx, p provSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	catState := m.UseStore(c, p.app.LocalCatalog)
	L := p.layout

	overview, setOverview := m.UseState(c, (*llamacppv1.OverviewResponse)(nil))
	overviewLoading, setOverviewLoading := m.UseState(c, false)
	overviewErr, setOverviewErr := m.UseState(c, "")

	servers, setServers := m.UseState(c, []*llamacppv1.Other(nil))
	customServers, setCustomServers := m.UseState(c, []*providerv1.Provider(nil))
	serversLoading, setServersLoading := m.UseState(c, false)
	serversErr, setServersErr := m.UseState(c, "")

	var catalog []*llamacppv1.Fit
	var catalogLoading bool
	var catalogErr string
	if catState.Profile == p.profile {
		catalog = catState.Resp.GetFits()
		catalogLoading = catState.Loading
		catalogErr = catState.Error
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
	addServerInput, setAddServerInput := m.UseState(c, "")
	addingServer, setAddingServer := m.UseState(c, false)

	hfQuery, setHfQuery := m.UseState(c, "")
	hfSearchedQuery, setHfSearchedQuery := m.UseState(c, "")
	hfRepos, setHfRepos := m.UseState(c, []*llamacppv1.Repo(nil))
	hfSearching, setHfSearching := m.UseState(c, false)
	hfErr, setHfErr := m.UseState(c, "")

	busyActions, updateBusyActions := m.UseUpdater(c, map[string]bool{})
	busyMuRef := m.UseRef(c, &sync.Mutex{})
	busyRef := m.UseRef(c, map[string]bool{})
	setActionBusy := func(key string, busy bool) {
		busyMuRef.Current.Lock()
		if busy {
			busyRef.Current[key] = true
		} else {
			delete(busyRef.Current, key)
		}
		busyMuRef.Current.Unlock()
		updateBusyActions(func(prev map[string]bool) map[string]bool {
			next := make(map[string]bool, len(prev)+1)
			for k, v := range prev {
				if v {
					next[k] = true
				}
			}
			if busy {
				next[key] = true
			} else {
				delete(next, key)
			}
			return next
		})
	}
	tryAcquireBusy := func(key string) bool {
		busyMuRef.Current.Lock()
		defer busyMuRef.Current.Unlock()
		if busyRef.Current[key] {
			return false
		}
		busyRef.Current[key] = true
		return true
	}
	isBusy := func(key string) bool { return busyActions[key] }
	engineBusy := isBusy("install") || isBusy("start") || isBusy("stop")
	confirmDel, setConfirmDel := m.UseState(c, (*confirmAction)(nil))

	ovSeqRef := m.UseRef(c, &atomic.Uint64{})
	watchSeqRef := m.UseRef(c, &atomic.Uint64{})
	srvSeqRef := m.UseRef(c, &atomic.Uint64{})
	addSrvSeqRef := m.UseRef(c, &atomic.Uint64{})
	hfSeqRef := m.UseRef(c, &atomic.Uint64{})
	mountedRef := m.UseRef(c, &atomic.Bool{})
	prevProfileRef := m.UseRef(c, p.profile)
	addSrvFocusedRef := m.UseRef(c, false)
	dlFilterFocusedRef := m.UseRef(c, false)
	catFilterFocusedRef := m.UseRef(c, false)
	hfQueryFocusedRef := m.UseRef(c, false)
	pendingSearchFocusRef := m.UseRef(c, false)
	pendingFocusIDRef := m.UseRef(c, "")
	initFocusStageRef := m.UseRef(c, 0) // 0=unfocused, 1=fallback focused, 2=settled or user interacted
	prevRightTabRef := m.UseRef(c, "")

	m.UseEffect(c, func() m.Cleanup {
		mountedRef.Current.Store(true)
		return func() {
			mountedRef.Current.Store(false)
			ovSeqRef.Current.Add(1)
			srvSeqRef.Current.Add(1)
			addSrvSeqRef.Current.Add(1)
			hfSeqRef.Current.Add(1)
		}
	}, m.OnMount)

	loadOverviewOnce := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := ovSeqRef.Current.Add(1)
		setOverviewLoading(true)
		setOverviewErr("")
		go func() {
			defer func() {
				if ovSeqRef.Current.Load() == seq {
					setOverviewLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			res, err := svc.Overview(ctx, &llamacppv1.OverviewRequest{})
			if ovSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				setOverviewErr(state.ErrorMessage(err))
				return
			}
			if res != nil {
				setOverview(res)
			}
		}()
	}

	loadServers := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := srvSeqRef.Current.Add(1)
		setServersLoading(true)
		setServersErr("")
		go func() {
			defer func() {
				if srvSeqRef.Current.Load() == seq {
					setServersLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			provSvc := providerv1connect.NewProviderServiceClient(cli.Conn())

			var (
				wg      sync.WaitGroup
				res     *llamacppv1.ServersResponse
				err     error
				provRes *providerv1.ListResponse
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				res, err = svc.Servers(ctx, &llamacppv1.ServersRequest{})
			}()
			go func() {
				defer wg.Done()
				provRes, _ = provSvc.List(ctx, &providerv1.ListRequest{})
			}()
			wg.Wait()

			if srvSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				setServersErr(state.ErrorMessage(err))
			} else if res != nil {
				setServers(res.GetServers())
			}
			if provRes != nil {
				normAddr := func(raw string) string {
					return strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), "/")
				}
				seen := make(map[string]bool)
				seenProv := make(map[string]bool)
				if res != nil {
					for _, sv := range res.GetServers() {
						if pName := sv.GetProvider(); pName != "" {
							seenProv[pName] = true
						}
						if a := normAddr(sv.GetAddress()); a != "" {
							seen[a] = true
							seen[a+"/v1"] = true
						}
					}
				}
				var custom []*providerv1.Provider
				for _, pr := range provRes.GetProviders() {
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
				setCustomServers(custom)
			}
		}()
	}

	// Stream live overview updates from LocalModelsService.WatchOverview with automatic cleanup.
	// Catalog sync lives on state.App so switching views never cancels an in-flight Hugging Face sync.
	m.UseEffect(c, func() m.Cleanup {
		if prevProfileRef.Current != p.profile {
			prevProfileRef.Current = p.profile
			setOverview(nil)
			setOverviewErr("")
			setServers(nil)
			setCustomServers(nil)
			setServersErr("")
			setConfirmDel(nil)
		}
		ovSeqRef.Current.Add(1)
		srvSeqRef.Current.Add(1)
		addSrvSeqRef.Current.Add(1)
		hfSeqRef.Current.Add(1)
		cli := p.app.Client()
		if cli == nil {
			return nil
		}
		streamCtx, cancel := context.WithCancel(p.app.Context())
		wseq := watchSeqRef.Current.Add(1)
		setOverviewLoading(true)
		setOverviewErr("")
		go func() {
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			fallbackOnce := func() {
				ovCtx, ovCancel := context.WithTimeout(streamCtx, 20*time.Second)
				defer ovCancel()
				res, oerr := svc.Overview(ovCtx, &llamacppv1.OverviewRequest{})
				if watchSeqRef.Current.Load() != wseq || streamCtx.Err() != nil {
					return
				}
				ovSeqRef.Current.Add(1)
				setOverviewLoading(false)
				if oerr != nil {
					setOverviewErr(state.ErrorMessage(oerr))
				} else if res != nil {
					setOverviewErr("")
					setOverview(res)
				}
			}
			waitBackoff := func(d time.Duration) bool {
				t := time.NewTimer(d)
				defer t.Stop()
				select {
				case <-streamCtx.Done():
					return false
				case <-t.C:
					return watchSeqRef.Current.Load() == wseq
				}
			}

			backoff := time.Second
			for {
				if streamCtx.Err() != nil || watchSeqRef.Current.Load() != wseq {
					return
				}
				stream, err := svc.WatchOverview(streamCtx, &llamacppv1.OverviewRequest{})
				if err != nil {
					if streamCtx.Err() != nil || watchSeqRef.Current.Load() != wseq {
						return
					}
					fallbackOnce()
					if connect.CodeOf(err) == connect.CodeUnimplemented {
						return
					}
					if !waitBackoff(backoff) {
						return
					}
					backoff = min(15*time.Second, backoff*2)
					continue
				}

				gotMsg := false
				rerr := func() error {
					defer func() { _ = stream.Close() }()
					for {
						msg, recvErr := stream.Receive()
						if recvErr != nil {
							return recvErr
						}
						if watchSeqRef.Current.Load() != wseq {
							return context.Canceled
						}
						gotMsg = true
						ovSeqRef.Current.Add(1)
						setOverviewLoading(false)
						setOverviewErr("")
						if msg != nil {
							setOverview(msg)
						}
					}
				}()

				if streamCtx.Err() != nil || watchSeqRef.Current.Load() != wseq {
					return
				}
				if connect.CodeOf(rerr) == connect.CodeUnimplemented {
					fallbackOnce()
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

		loadServers()
		p.app.EnsureLocalCatalog(p.profile, false)

		return func() {
			cancel()
			watchSeqRef.Current.CompareAndSwap(wseq, wseq+1)
			ovSeqRef.Current.Add(1)
			srvSeqRef.Current.Add(1)
			addSrvSeqRef.Current.Add(1)
			hfSeqRef.Current.Add(1)
		}
	}, p.linkRev, p.profile)

	runLocalAction := func(actionKey, title string, fn func(context.Context, llamacppv1connect.LocalModelsServiceClient) (string, error)) {
		cli := p.app.Client()
		if cli == nil || !tryAcquireBusy(actionKey) {
			return
		}
		setActionBusy(actionKey, true)
		go func() {
			defer func() {
				if mountedRef.Current.Load() {
					setActionBusy(actionKey, false)
				} else {
					busyMuRef.Current.Lock()
					delete(busyRef.Current, actionKey)
					busyMuRef.Current.Unlock()
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			said, err := fn(ctx, svc)
			if err != nil {
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			if msg := state.CleanText(said); msg != "" {
				p.app.Notify("success", title, msg)
			}
			if mountedRef.Current.Load() {
				loadOverviewOnce()
			}
		}()
	}

	submitAddServer := func() {
		raw := strings.TrimSpace(addServerInput)
		if raw == "" || addingServer {
			return
		}
		cli := p.app.Client()
		if cli == nil || !tryAcquireBusy("add-server") {
			return
		}
		seq := addSrvSeqRef.Current.Add(1)
		setAddingServer(true)
		go func() {
			defer func() {
				busyMuRef.Current.Lock()
				delete(busyRef.Current, "add-server")
				busyMuRef.Current.Unlock()
				if mountedRef.Current.Load() {
					setAddingServer(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			if port, ok := parseLocalServerPort(raw); ok {
				svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
				res, err := svc.AddServer(ctx, &llamacppv1.AddServerRequest{Port: port})
				if !mountedRef.Current.Load() || addSrvSeqRef.Current.Load() != seq {
					return
				}
				if err != nil {
					p.app.Notify("error", "Add server", state.ErrorMessage(err))
					return
				}
				setAddServerInput("")
				p.app.Notify("success", "Add server", cmp.Or(state.CleanText(res.GetSaid()), fmt.Sprintf("Added local server on port %d.", port)))
				loadServers()
				return
			}
			provSvc := providerv1connect.NewProviderServiceClient(cli.Conn())
			res, err := provSvc.Add(ctx, &providerv1.AddRequest{Spec: "llamacpp", BaseUrl: raw})
			if !mountedRef.Current.Load() || addSrvSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				p.app.Notify("error", "Add server", state.ErrorMessage(err))
				return
			}
			setAddServerInput("")
			addedName := raw
			if res != nil && res.GetProvider() != nil {
				addedName = cmp.Or(state.CleanText(res.GetProvider().GetDisplayName()), res.GetProvider().GetName(), raw)
			}
			p.app.Notify("success", "Add server", fmt.Sprintf("Added %s (%s). Custom remote URLs are managed in Cloud & Accounts.", addedName, raw))
			loadServers()
		}()
	}

	runHFSearch := func() {
		q := strings.TrimSpace(hfQuery)
		if q == "" {
			return
		}
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := hfSeqRef.Current.Add(1)
		setHfSearching(true)
		setHfErr("")
		go func() {
			defer func() {
				if hfSeqRef.Current.Load() == seq {
					setHfSearching(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			svc := llamacppv1connect.NewLocalModelsServiceClient(cli.Conn())
			res, err := svc.Search(ctx, &llamacppv1.SearchRequest{Words: q})
			if hfSeqRef.Current.Load() != seq {
				return
			}
			if err != nil {
				setHfErr(state.ErrorMessage(err))
				return
			}
			setHfSearchedQuery(q)
			if res != nil {
				setHfRepos(res.GetRepos())
			} else {
				setHfRepos(nil)
			}
		}()
	}

	refreshCatalogFromHF := func() {
		p.app.EnsureLocalCatalog(p.profile, true)
	}

	reloadAll := func() {
		loadOverviewOnce()
		loadServers()
		p.app.EnsureLocalCatalog(p.profile, false)
	}

	downloaded := overview.GetModels()
	jobs := overview.GetJobs()
	loadedByID := make(map[string]*llamacppv1.Loaded, len(overview.GetLoaded()))
	for _, ld := range overview.GetLoaded() {
		if ld != nil && ld.GetId() != "" {
			loadedByID[ld.GetId()] = ld
		}
	}

	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	sideBySide := winW >= provSplitBreakpoint
	availH := max(6, winH-8)
	leftPaneW := max(24, winW*2/5-1)
	if !sideBySide {
		leftPaneW = winW
	}
	leftTextW := max(16, leftPaneW-L.PaneX*2)
	rightPaneW := max(24, winW-leftPaneW-1)
	if !sideBySide {
		rightPaneW = winW
	}
	rightTextW := max(16, rightPaneW-L.PaneX*2)
	paneTopPad := L.PaneY
	if L.PaneX >= 2 {
		paneTopPad = max(1, L.PaneY)
	}

	// Build left column: hairline-separated Engine, Jobs, and Servers editorial sections.
	var leftNodes []m.Node
	estLeftH := paneTopPad + max(1, L.PaneY)
	if overviewLoading && overview == nil {
		leftNodes = append(leftNodes, m.Spinner(m.SpinnerProps{Label: "Checking llama.cpp status…", Role: m.RolePrimary}))
		estLeftH++
	}
	if overviewErr != "" {
		leftNodes = append(leftNodes, m.HStack(
			m.Text(overviewErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			uiBtn("lm-retry-ov", "Retry", m.ButtonFlat, m.RolePrimary, false, loadOverviewOnce),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		estLeftH += estimateWrappedLines(leftTextW, overviewErr)
	}

	// Managed engine & server editorial section.
	{
		srv := overview.GetServer()
		engName := state.CleanText(overview.GetEngine())
		engVer := state.CleanText(overview.GetEngineVersion())
		var srvStatus m.Node
		switch {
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
			microLabel(th, "Engine"),
			m.HStack(hdrItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()),
		}
		engSecH := 2
		if hw := localHardwareLine(overview); hw != "" {
			secRows = append(secRows, m.Text(hw, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			engSecH += estimateWrappedLines(leftTextW, hw)
		}
		if prim := state.CleanText(overview.GetPrimary()); prim != "" {
			secRows = append(secRows, m.HStack(
				m.Text("Default:", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				statusTag(th, prim, th.Success),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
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
			secRows = append(secRows, m.Text(loadedLine, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)))
			engSecH += estimateWrappedLines(leftTextW, loadedLine)
		}
		if unready := state.CleanText(overview.GetUnready()); unready != "" {
			secRows = append(secRows, m.Text(unready, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			engSecH += estimateWrappedLines(leftTextW, unready)
		}

		var srvBtns []m.Node
		if overview != nil {
			if engName == "" {
				srvBtns = append(srvBtns, uiBtnLoading("lm-install", "Install Engine", m.ButtonSolid, m.RolePrimary, engineBusy, isBusy("install"), func() {
					runLocalAction("install", "Install engine", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Install(ctx, &llamacppv1.InstallRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Started llama.cpp engine install."), nil
					})
				}))
			} else if srv != nil && srv.GetRunning() {
				srvBtns = append(srvBtns, uiBtnLoading("lm-stop", "Stop Server", m.ButtonFlat, m.RoleDanger, engineBusy, isBusy("stop"), func() {
					runLocalAction("stop", "Stop server", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Stop(ctx, &llamacppv1.StopRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetSaid(), "Stopped local llama.cpp server."), nil
					})
				}))
			} else {
				srvBtns = append(srvBtns, uiBtnLoading("lm-start", "Start Server", m.ButtonSolid, m.RolePrimary, engineBusy, isBusy("start"), func() {
					runLocalAction("start", "Start server", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Start(ctx, &llamacppv1.StartRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Starting local llama.cpp server."), nil
					})
				}))
			}
			for _, rung := range overview.GetLadder() {
				if rung.GetFailed() != "" {
					backend := rung.GetBackend()
					label := cmp.Or(state.CleanText(rung.GetTitle()), backend)
					retryKey := "retry-" + backend
					srvBtns = append(srvBtns, uiBtnLoading("lm-retry-"+backend, "Retry "+label, m.ButtonText, m.RoleWarning, isBusy(retryKey), isBusy(retryKey), func() {
						runLocalAction(retryKey, "Retry "+label, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Retry(ctx, &llamacppv1.RetryRequest{Backend: backend})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Cleared engine startup failure."), nil
						})
					}))
				}
			}
		}
		if len(srvBtns) > 0 {
			secRows = append(secRows, m.HStack(srvBtns...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)))
			engSecH += 2
		}
		leftNodes = append(leftNodes, m.VStack(secRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		estLeftH += engSecH
	}

	// Background jobs (downloads, installs, loads, checksums) shown newest first.
	if len(jobs) > 0 {
		leftNodes = append(leftNodes, m.Divider())
		estLeftH++
		jobItems := make([]m.Node, 0, len(jobs)*2)
		estLeftH++
		for i := len(jobs) - 1; i >= 0; i-- {
			jb := jobs[i]
			jid := jb.GetId()
			jTitle := cmp.Or(state.CleanText(jb.GetTitle()), state.CleanText(jb.GetModel()), jb.GetKind())
			jState := jb.GetState()
			jRows := []m.Node{
				m.HStack(
					m.Text(jTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, localJobStateLabel(jState), localJobStateColor(th, jState)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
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
				}))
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
					if detail := state.CleanText(jb.GetDetail()); detail != "" && detail != phase {
						stats = append(stats, detail)
					}
				}
				if len(stats) > 0 {
					jRows = append(jRows, m.Text(strings.Join(stats, " · "), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()))
					jobH += 2
				} else {
					jobH++
				}
			} else if jState == "running" && jb.GetTotal() == 0 {
				spinLabel := cmp.Or(state.CleanText(jb.GetDetail()), state.CleanText(jb.GetPhase()), "Working…")
				jRows = append(jRows, m.Spinner(m.SpinnerProps{Label: spinLabel, Role: m.RolePrimary}))
				jobH++
			} else if detail := cmp.Or(state.CleanText(jb.GetError()), state.CleanText(jb.GetDetail()), state.CleanText(jb.GetPhase())); detail != "" {
				fg := th.FGSecondary
				if jState == "failed" {
					fg = th.Error
				}
				jRows = append(jRows, m.Text(detail, m.NewStyle().FGColor(fg).WrapMode(m.WrapWord)))
				jobH += estimateWrappedLines(leftTextW, detail)
			}
			var jBtns []m.Node
			if jState == "running" && jb.GetPausable() {
				pauseKey := "pause-" + jid
				jBtns = append(jBtns, uiBtnLoading("lm-pause-"+jid, "Pause", m.ButtonText, m.RoleWarning, isBusy(pauseKey), isBusy(pauseKey), func() {
					runLocalAction(pauseKey, "Pause job", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Pause(ctx, &llamacppv1.PauseRequest{Id: jid})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetSaid(), "Job paused."), nil
					})
				}))
			}
			if jb.GetResumable() {
				resumeKey := "resume-" + jid
				jBtns = append(jBtns, uiBtnLoading("lm-resume-"+jid, "Resume", m.ButtonSolid, m.RolePrimary, isBusy(resumeKey), isBusy(resumeKey), func() {
					runLocalAction(resumeKey, "Resume job", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Resume(ctx, &llamacppv1.ResumeRequest{Id: jid})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Resumed job."), nil
					})
				}))
			}
			if len(jBtns) > 0 {
				jRows = append(jRows, m.HStack(jBtns...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter)))
				jobH++
			}
			if len(jobItems) > 0 {
				jobItems = append(jobItems, m.Divider())
				estLeftH++
			}
			estLeftH += jobH
			jobItems = append(jobItems, m.VStack(jRows...).Gap(0).Style(m.NewStyle().WPct(100)).Key("lm-job-"+jid))
		}
		leftNodes = append(leftNodes, m.VStack(
			microLabel(th, fmt.Sprintf("Jobs (%d)", len(jobs))),
			m.VStack(jobItems...).Gap(0).Style(m.NewStyle().WPct(100)),
		).Gap(0).Style(m.NewStyle().WPct(100)))
	}

	// Discovered local servers & borderless inline Add Server row.
	{
		leftNodes = append(leftNodes, m.Divider())
		estLeftH++
		var scanAction m.Node
		if serversLoading {
			scanAction = m.Spinner(m.SpinnerProps{Label: "Scanning…"})
		} else {
			scanAction = flushTextBtn("lm-scan-servers", "Scan", th.FGSecondary, loadServers)
		}
		totalServers := len(servers) + len(customServers)
		srvHeading := "Servers"
		if totalServers > 0 {
			srvHeading = fmt.Sprintf("Servers (%d)", totalServers)
		}
		srvSection := []m.Node{
			m.HStack(
				microLabel(th, srvHeading),
				scanAction,
			).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
		}
		estLeftH++

		if serversErr != "" {
			srvSection = append(srvSection, m.Text(serversErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estLeftH += estimateWrappedLines(leftTextW, serversErr)
		} else if totalServers == 0 && !serversLoading {
			srvSection = append(srvSection, m.Text("None detected", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			estLeftH++
		} else if totalServers > 0 {
			srvRows := make([]m.Node, 0, totalServers*2)
			for idx, sv := range servers {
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
					addKey := fmt.Sprintf("addsrv-%d", port)
					rightAct = uiBtnLoading(fmt.Sprintf("lm-add-srv-%d", port), "Add", m.ButtonFlat, m.RolePrimary, isBusy(addKey), isBusy(addKey), func() {
						runLocalAction(addKey, "Add local server", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.AddServer(ctx, &llamacppv1.AddServerRequest{Port: port})
							if err != nil {
								return "", err
							}
							loadServers()
							return cmp.Or(res.GetSaid(), fmt.Sprintf("Added server on port %d.", port)), nil
						})
					})
				}
				if len(srvRows) > 0 {
					srvRows = append(srvRows, m.Divider())
					estLeftH++
				}
				srvRows = append(srvRows, m.Box(m.Props{Key: fmt.Sprintf("lm-srv-%d-%d", idx, port), Style: m.NewStyle().WPct(100)},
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
			for idx, cpr := range customServers {
				title := cmp.Or(state.CleanText(cpr.GetDisplayName()), cpr.GetName())
				addr := strings.TrimSpace(cpr.GetBaseUrl())
				meta := addr + " · Cloud & Accounts"
				tagLabel, tagColor := "Added", th.Success
				if cpr.GetDisabled() {
					tagLabel, tagColor = "Disabled", th.FGSecondary
				} else if !cpr.GetReady() {
					tagLabel, tagColor = "Needs setup", th.Warning
				}
				if len(srvRows) > 0 {
					srvRows = append(srvRows, m.Divider())
					estLeftH++
				}
				srvRows = append(srvRows, m.Box(m.Props{Key: fmt.Sprintf("lm-custom-srv-%d-%s", idx, cpr.GetName()), Style: m.NewStyle().WPct(100)},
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
			srvSection = append(srvSection, m.VStack(srvRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		}
		addSrvRow := m.Box(
			m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			m.HStack(
				m.Box(m.Props{
					Style: m.NewStyle().Grow(1).MinW(0),
					OnFocusCapture: func(*m.FocusEvent) {
						addSrvFocusedRef.Current = true
						initFocusStageRef.Current = 2
					},
					OnBlurCapture: func(*m.FocusEvent) { addSrvFocusedRef.Current = false },
				}, m.Input(m.InputProps{
					ID:          "lm-add-server-input",
					Value:       &addServerInput,
					Placeholder: "Port (8080) or remote URL",
					Rounded:     m.RadiusNone,
					OnChange:    setAddServerInput,
					OnSubmit: func(string) {
						if !addingServer {
							submitAddServer()
						}
					},
					Style: formInputStyle(th).WPct(100),
				})),
				uiBtnLoading("lm-add-server-btn", "Add", m.ButtonFlat, m.RolePrimary, strings.TrimSpace(addServerInput) == "" || addingServer, addingServer, submitAddServer),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)
		srvSection = append(srvSection, addSrvRow)
		estLeftH += 2
		leftNodes = append(leftNodes, m.VStack(srvSection...).Gap(0).Style(m.NewStyle().WPct(100)))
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

	catalogTabLabel := fmt.Sprintf("Catalog (%d)", len(catalog))
	if catalogLoading && len(catalog) == 0 {
		catalogTabLabel = "Catalog"
	}
	rightTabs := m.HStack(
		flushTabBtn("lm-tab-dl", fmt.Sprintf("Downloaded (%d)", len(downloaded)), effRightTab == "downloaded", false, func() { setRightTab("downloaded") }),
		flushTabBtn("lm-tab-cat", catalogTabLabel, effRightTab == "catalog", false, func() { setRightTab("catalog") }),
		flushTabBtn("lm-tab-hf", "Hugging Face", effRightTab == "search", false, func() { setRightTab("search") }),
	).Gap(L.GapCol).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())

	var rightHeaderAction m.Node
	if effRightTab == "catalog" {
		if catalogLoading && len(catalog) > 0 {
			rightHeaderAction = m.Text("Syncing…", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed())
		} else if !catalogLoading {
			syncLabel := "Sync Catalog"
			if rightPaneW < 72 {
				syncLabel = "Sync"
			}
			rightHeaderAction = refreshBtn("lm-sync-cat", syncLabel, refreshCatalogFromHF)
		}
	}

	// Route '/' to the inline filter on Downloaded or Catalog, jumping to Hugging Face search
	// only when Catalog is empty/syncing and Downloaded is empty.
	m.UseKey(c, func(ev *m.KeyEvent) {
		if anyUIModalOpen() {
			return
		}
		initFocusStageRef.Current = 2
		if confirmDel != nil || addSrvFocusedRef.Current || dlFilterFocusedRef.Current || catFilterFocusedRef.Current || hfQueryFocusedRef.Current {
			return
		}
		if ev.Matches("/") && appHandle.SetFocus != nil {
			ev.StopPropagation()
			ev.PreventDefault()
			focusModelsTarget := func(targetID string) {
				if !sideBySide && narrowPane != "models" {
					pendingFocusIDRef.Current = targetID
					setNarrowPane("models")
					return
				}
				appHandle.SetFocus(targetID)
			}
			switch effRightTab {
			case "downloaded":
				if len(downloaded) > 0 || dlFilter != "" {
					focusModelsTarget("lm-dl-filter")
				} else if len(catalog) > 0 || catFilter != "" {
					pendingFocusIDRef.Current = "lm-cat-filter"
					setRightTab("catalog")
					if !sideBySide {
						setNarrowPane("models")
					}
				} else {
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
					pendingFocusIDRef.Current = "lm-dl-filter"
					setRightTab("downloaded")
					if !sideBySide {
						setNarrowPane("models")
					}
				} else {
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
	estimateBtnRows := func(widths ...int) int {
		rows, lineW := 1, 0
		for _, w := range widths {
			if lineW > 0 && lineW+L.GapInline+w > rightCardW {
				rows++
				lineW = w
			} else {
				if lineW > 0 {
					lineW += L.GapInline
				}
				lineW += w
			}
		}
		return rows
	}
	primaryID := overview.GetPrimary()
	firstDlFocusID := ""
	firstCatUseID := ""

	switch effRightTab {
	case "downloaded":
		showDlFilter := len(downloaded) > 0 || dlFilter != ""
		if showDlFilter {
			dlControls := []m.Node{
				m.Box(m.Props{
					Style: m.NewStyle().Grow(1).MinW(0),
					OnFocusCapture: func(*m.FocusEvent) {
						dlFilterFocusedRef.Current = true
						initFocusStageRef.Current = 2
					},
					OnBlurCapture: func(*m.FocusEvent) { dlFilterFocusedRef.Current = false },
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
								setDlFilter("")
							} else if firstDlFocusID != "" && appHandle.SetFocus != nil {
								appHandle.SetFocus(firstDlFocusID)
							} else if appHandle.Blur != nil {
								appHandle.Blur()
							}
						}
					},
					Style: formInputStyle(th).WPct(100),
				})),
			}
			if dlFilter != "" {
				dlControls = append(dlControls, uiBtn("lm-dl-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() { setDlFilter("") }))
			}
			pinnedRightFilter = m.HStack(dlControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		}
		if len(downloaded) == 0 {
			emptyHint := "Browse the catalog or search Hugging Face to add a model."
			if overview != nil && overview.GetEngine() == "" {
				emptyHint = "Install the engine or pick a catalog model to begin."
			}
			ctaBtns := []m.Node{
				uiBtn("lm-empty-browse", "Browse Catalog", m.ButtonSolid, m.RolePrimary, false, func() { setRightTab("catalog") }),
				uiBtn("lm-empty-search", "Search Hugging Face →", m.ButtonFlat, m.RoleDefault, false, func() { setRightTab("search") }),
			}
			ctaWidths := []int{m.StringWidth("Browse Catalog") + 4, m.StringWidth("Search Hugging Face →") + 4}
			if overview != nil && overview.GetEngine() == "" {
				ctaBtns = append(ctaBtns, uiBtnLoading("lm-empty-install", "Install Engine", m.ButtonText, m.RolePrimary, engineBusy, isBusy("install"), func() {
					runLocalAction("install", "Install engine", func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
						res, err := svc.Install(ctx, &llamacppv1.InstallRequest{})
						if err != nil {
							return "", err
						}
						return cmp.Or(res.GetJob().GetTitle(), "Started llama.cpp engine install."), nil
					})
				}))
				instW := m.StringWidth("Install Engine")
				if isBusy("install") {
					instW += 2
				}
				ctaWidths = append(ctaWidths, instW)
			}
			rightNodes = append(rightNodes, m.VStack(
				m.Text("No downloaded models", m.NewStyle().FGColor(th.FGHighlightStrong).Bold()),
				m.Text(emptyHint, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				m.HStack(ctaBtns...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)),
			).Gap(0).Style(m.NewStyle().WPct(100)))
			estRightH += 2 + estimateWrappedLines(rightTextW, emptyHint) + estimateBtnRows(ctaWidths...)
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
				isPrimary := primaryID != "" && primaryID == mid
				ld := loadedByID[mid]
				useDisabled := (isPrimary && ld != nil) || isBusy("use-"+mid)
				if firstDlFocusID == "" {
					if !useDisabled {
						firstDlFocusID = "lm-use-" + mid
					} else if ld != nil {
						firstDlFocusID = "lm-unload-" + mid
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
					m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()),
				}
				cardH := 3
				if len(metaParts) > 0 {
					metaLine := strings.Join(metaParts, " · ")
					cardRows = append(cardRows, m.Text(metaLine, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
					cardH += estimateWrappedLines(rightCardW, metaLine)
				}
				if prob := state.CleanText(mdl.GetProblem()); prob != "" {
					cardRows = append(cardRows, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
					cardH += estimateWrappedLines(rightCardW, prob)
				}

				useKey := "use-" + mid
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
				actBtns = append(actBtns,
					uiBtnLoading("lm-use-"+mid, "Use", m.ButtonFlat, m.RolePrimary, useDisabled, isBusy(useKey), func() {
						runLocalAction(useKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Use(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Preparing "+title+" as default model."), nil
						})
					}),
					uiBtnLoading("lm-choose-"+mid, "Set default", m.ButtonText, m.RoleDefault, isPrimary || isBusy(chooseKey), isBusy(chooseKey), func() {
						runLocalAction(chooseKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Choose(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Set "+title+" as default."), nil
						})
					}),
				)
				if ld != nil {
					actWidths = append(actWidths, textBtnW("Unload", isBusy(unloadKey)))
					actBtns = append(actBtns, uiBtnLoading("lm-unload-"+mid, "Unload", m.ButtonText, m.RoleWarning, isBusy(unloadKey), isBusy(unloadKey), func() {
						runLocalAction(unloadKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Unload(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Unloaded "+title+"."), nil
						})
					}))
				} else {
					actWidths = append(actWidths, textBtnW("Load", isBusy(loadKey)))
					actBtns = append(actBtns, uiBtnLoading("lm-load-"+mid, "Load", m.ButtonText, m.RoleDefault, mdl.GetProblem() != "" || isBusy(loadKey), isBusy(loadKey), func() {
						runLocalAction(loadKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Load(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Loading "+title+"."), nil
						})
					}))
				}
				actWidths = append(actWidths, textBtnW("Verify", isBusy(checkKey)), textBtnW("Delete", isBusy(delKey)))
				actBtns = append(actBtns,
					uiBtnLoading("lm-check-"+mid, "Verify", m.ButtonText, m.RoleDefault, isBusy(checkKey), isBusy(checkKey), func() {
						runLocalAction(checkKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Check(ctx, &llamacppv1.ModelRequest{Model: mid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Verifying "+title+" checksums."), nil
						})
					}),
					uiBtnLoading("lm-del-"+mid, "Delete", m.ButtonText, m.RoleDanger, isBusy(delKey), isBusy(delKey), func() {
						setConfirmDel(&confirmAction{
							Title:   "Delete local model",
							Message: fmt.Sprintf("Unload and delete %s (%s) from disk?", title, localFormatBytes(mdl.GetSize())),
							Confirm: "Delete files",
							Role:    m.RoleDanger,
							Run: func() {
								runLocalAction(delKey, title, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
									res, err := svc.Delete(ctx, &llamacppv1.ModelRequest{Model: mid})
									if err != nil {
										return "", err
									}
									p.app.EnsureLocalCatalog(p.profile, false)
									return cmp.Or(res.GetSaid(), "Deleted "+title+"."), nil
								})
							},
						})
					}),
				)
				cardRows = append(cardRows, m.HStack(actBtns...).Gap(0).Style(m.NewStyle().GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)))
				cardH += estimateBtnRows(actWidths...)
				estRightH += cardH
				dlCards = append(dlCards, m.Box(m.Props{Key: "lm-dl-" + mid, Style: m.NewStyle().WPct(100)}, cardBox(L, th, true, cardRows...)))
			}
			if len(dlCards) > 0 {
				estRightH += max(0, len(dlCards)-1) * L.GapBlock
				rightNodes = append(rightNodes, m.VStack(dlCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
			} else {
				msg := fmt.Sprintf("No downloaded models match %q.", strings.TrimSpace(dlFilter))
				rightNodes = append(rightNodes, m.HStack(
					m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					uiBtn("lm-dl-clear-empty", "Clear", m.ButtonFlat, m.RoleDefault, false, func() { setDlFilter("") }),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				estRightH += estimateWrappedLines(rightTextW, msg)
			}
		}

	case "catalog":
		showFilter := len(catalog) > 0 || catFilter != ""
		if showFilter {
			catControls := []m.Node{
				m.Box(m.Props{
					Style: m.NewStyle().Grow(1).MinW(0),
					OnFocusCapture: func(*m.FocusEvent) {
						catFilterFocusedRef.Current = true
						initFocusStageRef.Current = 2
					},
					OnBlurCapture: func(*m.FocusEvent) { catFilterFocusedRef.Current = false },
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
								setCatFilter("")
							} else if firstCatUseID != "" && appHandle.SetFocus != nil {
								appHandle.SetFocus(firstCatUseID)
							} else if appHandle.Blur != nil {
								appHandle.Blur()
							}
						}
					},
					Style: formInputStyle(th).WPct(100),
				})),
			}
			if catFilter != "" {
				catControls = append(catControls, uiBtn("lm-cat-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() { setCatFilter("") }))
			}
			pinnedRightFilter = m.HStack(catControls...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		}
		if overview != nil && len(downloaded) == 0 && len(catalog) > 0 {
			intro := "No local models yet. Pick a model below."
			rightNodes = append(rightNodes, m.Text(intro, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			estRightH += estimateWrappedLines(rightTextW, intro)
		}

		if catalogLoading && len(catalog) == 0 {
			syncNote := "First sync queries Hugging Face."
			rightNodes = append(rightNodes, m.VStack(
				m.Spinner(m.SpinnerProps{Label: "Syncing catalog…", Role: m.RolePrimary}),
				m.Text(syncNote, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
					m.HStack(
						uiBtn("lm-cat-loading-search", "Search Hugging Face →", m.ButtonFlat, m.RoleDefault, false, func() { setRightTab("search") }),
					).Style(m.NewStyle().Align(m.AlignCenter)),
				),
			).Gap(0).Style(m.NewStyle().WPct(100)))
			estRightH += 3 + estimateWrappedLines(rightTextW, syncNote)
		} else if catalogErr != "" && len(catalog) == 0 {
			rightNodes = append(rightNodes, m.HStack(
				m.Text("Catalog error: "+catalogErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				uiBtn("lm-cat-retry", "Retry", m.ButtonFlat, m.RolePrimary, false, refreshCatalogFromHF),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
			estRightH += estimateWrappedLines(rightTextW, "Catalog error: "+catalogErr)
		} else {
			if catalogErr != "" {
				rightNodes = append(rightNodes, m.HStack(
					m.Text("Catalog sync error: "+catalogErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					uiBtn("lm-cat-retry", "Retry", m.ButtonFlat, m.RolePrimary, false, refreshCatalogFromHF),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				estRightH += 2
			}
			q := strings.ToLower(strings.TrimSpace(catFilter))
			var catCards []m.Node
			for i, f := range catalog {
				fit := f
				fid := fit.GetId()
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
				useKey := "use-" + fid
				pullKey := "pull-" + fid
				dlID := fit.GetDownloaded()
				catUseDisabled := (dlID != "" && dlID == primaryID && loadedByID[dlID] != nil) || isBusy(useKey)
				if firstCatUseID == "" && !catUseDisabled {
					firstCatUseID = fmt.Sprintf("lm-cat-use-%d", i)
				}
				btns := []m.Node{
					uiBtnLoading(fmt.Sprintf("lm-cat-use-%d", i), "Use", useVar, m.RolePrimary, catUseDisabled, isBusy(useKey), func() {
						runLocalAction(useKey, fname, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Use(ctx, &llamacppv1.ModelRequest{Model: fid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Preparing "+fname+"."), nil
						})
					}),
				}
				if dlID == "" {
					btns = append(btns, uiBtnLoading(fmt.Sprintf("lm-cat-pull-%d", i), "Download", m.ButtonText, m.RoleDefault, isBusy(pullKey), isBusy(pullKey), func() {
						runLocalAction(pullKey, fname, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Download(ctx, &llamacppv1.DownloadRequest{Entry: fid})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetJob().GetTitle(), "Downloading "+fname+"."), nil
						})
					}))
				} else {
					chooseKey := "choose-" + dlID
					btns = append(btns, uiBtnLoading(fmt.Sprintf("lm-cat-choose-%d", i), "Set default", m.ButtonText, m.RoleDefault, dlID == primaryID || isBusy(chooseKey), isBusy(chooseKey), func() {
						runLocalAction(chooseKey, fname, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
							res, err := svc.Choose(ctx, &llamacppv1.ModelRequest{Model: dlID})
							if err != nil {
								return "", err
							}
							return cmp.Or(res.GetSaid(), "Selected "+fname+" as default."), nil
						})
					}))
				}

				cardLines := []m.Node{
					m.HStack(
						m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
						m.HStack(btns...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
				}
				cardH := 3
				if stackBadges && len(badges) > 0 {
					cardLines = append(cardLines, m.HStack(badges...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter)))
					cardH += estimateBtnRows(badgeWidths...)
				}
				if len(meta) > 0 {
					cardLines = append(cardLines, m.Text(strings.Join(meta, " · "), m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()))
					cardH++
				}
				var fitNote string
				if !fit.GetFits() {
					fitNote = cmp.Or(state.CleanText(fit.GetWhy()), state.CleanText(fit.GetReason()))
				} else if fit.GetRecommended() {
					fitNote = state.CleanText(fit.GetReason())
				} else if len(meta) == 0 {
					fitNote = cmp.Or(state.CleanText(fit.GetWhy()), state.CleanText(fit.GetDescription()))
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
				catCards = append(catCards, m.Box(m.Props{Key: fmt.Sprintf("lm-cat-%d-%s", i, fid), Style: m.NewStyle().WPct(100)}, cardBox(L, th, true, cardLines...)))
			}
			if len(catCards) > 0 {
				estRightH += max(0, len(catCards)-1) * L.GapBlock
				rightNodes = append(rightNodes, m.VStack(catCards...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
			} else {
				msg := "No catalog entries."
				if q != "" {
					msg = fmt.Sprintf("No models match %q.", strings.TrimSpace(catFilter))
				}
				rightNodes = append(rightNodes, m.HStack(
					m.Text(msg, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					uiBtn("lm-cat-sync-empty", "Sync Catalog", m.ButtonFlat, m.RolePrimary, false, refreshCatalogFromHF),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				estRightH++
			}
		}

	case "search":
		pinnedRightFilter = m.HStack(
			m.Box(m.Props{
				Style: m.NewStyle().Grow(1).MinW(0),
				OnFocusCapture: func(*m.FocusEvent) {
					hfQueryFocusedRef.Current = true
					initFocusStageRef.Current = 2
				},
				OnBlurCapture: func(*m.FocusEvent) { hfQueryFocusedRef.Current = false },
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
						if hfQuery != "" {
							setHfQuery("")
						} else if len(hfRepos) > 0 && appHandle.SetFocus != nil {
							appHandle.SetFocus("lm-hf-pull-0")
						} else if appHandle.Blur != nil {
							appHandle.Blur()
						}
					}
				},
				Style: formInputStyle(th).WPct(100),
			})),
			uiBtnLoading("lm-hf-search-btn", "Search", m.ButtonSolid, m.RolePrimary, strings.TrimSpace(hfQuery) == "" || hfSearching, hfSearching, runHFSearch),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))

		if hfErr != "" {
			rightNodes = append(rightNodes, m.Text(hfErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estRightH += estimateWrappedLines(rightTextW, hfErr)
		} else if hfSearching && len(hfRepos) == 0 {
			rightNodes = append(rightNodes, m.Spinner(m.SpinnerProps{Label: "Searching Hugging Face…", Role: m.RolePrimary}))
			estRightH++
		} else if len(hfRepos) == 0 {
			emptyMsg := "Search Hugging Face for GGUF models."
			if hfSearchedQuery != "" {
				emptyMsg = fmt.Sprintf("No GGUF models found for %q.", hfSearchedQuery)
			}
			rightNodes = append(rightNodes, m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			estRightH += estimateWrappedLines(rightTextW, emptyMsg)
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
				hfCards = append(hfCards, m.Box(m.Props{Key: fmt.Sprintf("lm-hf-%d-%s", i, rid), Style: m.NewStyle().WPct(100)}, cardBox(L, th, true,
					m.HStack(
						m.VStack(
							m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()),
							m.Text(meta, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Truncate()),
						).Gap(0).Style(m.NewStyle().Grow(1).MinW(0)),
						m.HStack(
							uiBtnLoading(fmt.Sprintf("lm-hf-pull-%d", i), "Download", m.ButtonText, m.RoleDefault, isBusy(pullKey), isBusy(pullKey), func() {
								runLocalAction(pullKey, rid, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
									res, err := svc.Download(ctx, &llamacppv1.DownloadRequest{Repo: rid})
									if err != nil {
										return "", err
									}
									return cmp.Or(res.GetJob().GetTitle(), "Downloading "+rid+"."), nil
								})
							}),
							uiBtnLoading(fmt.Sprintf("lm-hf-use-%d", i), "Use", m.ButtonFlat, m.RolePrimary, isBusy(useKey), isBusy(useKey), func() {
								runLocalAction(useKey, rid, func(ctx context.Context, svc llamacppv1connect.LocalModelsServiceClient) (string, error) {
									res, err := svc.Use(ctx, &llamacppv1.ModelRequest{Model: rid})
									if err != nil {
										return "", err
									}
									return cmp.Or(res.GetJob().GetTitle(), "Preparing "+rid+"."), nil
								})
							}),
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

	// Focus a visible primary control on mount so keyboard focus is always clear and Enter activates immediately.
	modelsVisible := sideBySide || narrowPane != "server"
	serverVisible := sideBySide || narrowPane == "server"
	var strongFocusTarget, fallbackFocusTarget string
	switch {
	case modelsVisible && effRightTab == "search":
		strongFocusTarget = "lm-hf-query"
	case modelsVisible && effRightTab == "catalog" && firstCatUseID != "":
		strongFocusTarget = firstCatUseID
	case modelsVisible && effRightTab == "downloaded" && firstDlFocusID != "":
		strongFocusTarget = firstDlFocusID
	case serverVisible && overview != nil && !engineBusy:
		if overview.GetEngine() == "" {
			strongFocusTarget = "lm-install"
		} else if overview.GetServer() != nil && overview.GetServer().GetRunning() {
			strongFocusTarget = "lm-stop"
		} else {
			strongFocusTarget = "lm-start"
		}
	}
	if strongFocusTarget == "" && modelsVisible {
		switch {
		case effRightTab == "catalog" && catalogLoading && len(catalog) == 0:
			fallbackFocusTarget = "lm-cat-loading-search"
		case effRightTab == "catalog" && catalogErr != "":
			fallbackFocusTarget = "lm-cat-retry"
		case effRightTab == "downloaded" && len(downloaded) == 0:
			fallbackFocusTarget = "lm-empty-browse"
		}
	}
	m.UseEffect(c, func() m.Cleanup {
		if confirmDel != nil || appHandle.SetFocus == nil {
			return nil
		}
		if target := pendingFocusIDRef.Current; target != "" {
			if !sideBySide && narrowPane != "models" {
				return nil
			}
			if (target == "lm-dl-filter" && effRightTab != "downloaded") ||
				(target == "lm-cat-filter" && effRightTab != "catalog") ||
				(target == "lm-hf-query" && effRightTab != "search") {
				return nil
			}
			pendingFocusIDRef.Current = ""
			prevRightTabRef.Current = effRightTab
			initFocusStageRef.Current = 2
			appHandle.SetFocus(target)
			return nil
		}
		if modelsVisible && effRightTab == "search" && (pendingSearchFocusRef.Current || (prevRightTabRef.Current != "" && prevRightTabRef.Current != "search")) {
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
			appHandle.SetFocus(strongFocusTarget)
		} else if fallbackFocusTarget != "" && initFocusStageRef.Current == 0 {
			initFocusStageRef.Current = 1
			appHandle.SetFocus(fallbackFocusTarget)
		}
		return nil
	}, strongFocusTarget, fallbackFocusTarget, effRightTab, confirmDel != nil, sideBySide, narrowPane)

	var confirmModal m.Node
	if confirmDel != nil {
		ca := confirmDel
		confirmModal = uiModal(
			true,
			ca.Title,
			"",
			L.DialogFormW,
			winW,
			winH,
			dialogFooter(L, th, "Esc to cancel",
				uiBtnAutoFocus("lm-confirm-cancel", "Cancel", m.ButtonText, m.RoleDefault, false, func() { setConfirmDel(nil) }),
				uiBtn("lm-confirm-ok", ca.Confirm, m.ButtonSolid, ca.Role, false, func() {
					setConfirmDel(nil)
					ca.Run()
				}),
			),
			func() { setConfirmDel(nil) },
			m.Text(ca.Message, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	}

	if sideBySide {
		leftContent := L.paneWrapStatic(leftNodes...)
		if leftScrolls {
			leftContent = L.paneWrap(leftNodes...)
		}
		var rightContent m.Node
		if pinnedRightFilter != nil {
			padR := L.PaneX
			if rightScrolls {
				padR = L.ScrollGap
			}
			rightContent = m.VStack(rightNodes...).Gap(L.GapBlock).Style(
				m.NewStyle().WPct(100).PadTRBL(0, padR, rightBotPad, L.PaneX),
			)
		} else if rightScrolls {
			rightContent = L.paneWrap(rightNodes...)
		} else {
			rightContent = L.paneWrapStatic(rightNodes...)
		}
		leftPane := m.Box(m.Props{
			Style: m.NewStyle().Grow(2).MinW(0).Basis(m.Cells(0)).HPct(100).Col().
				WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border),
		},
			paneHeader(L, th, m.Text("Local Server & Hardware", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()), refreshBtn("lm-refresh", "Refresh", reloadAll)),
			m.ScrollView(m.ScrollViewProps{
				ID:        "lm-left-scroll",
				Focusable: leftScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, leftContent),
		)
		rightPaneChildren := []m.Node{
			paneHeader(L, th, rightTabs, rightHeaderAction),
		}
		if pinnedRightFilter != nil {
			filterRightPad := L.PaneX
			if rightScrolls {
				filterRightPad = L.ScrollGap + 1
			}
			rightPaneChildren = append(rightPaneChildren, m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().PadTRBL(paneTopPad, filterRightPad, 1, L.PaneX),
			}, pinnedRightFilter))
		}
		rightPaneChildren = append(rightPaneChildren, m.ScrollView(m.ScrollViewProps{
			ID:        "lm-right-scroll",
			Focusable: rightScrolls,
			Style:     m.NewStyle().WPct(100).Grow(1),
		}, rightContent))
		rightPane := m.Box(m.Props{
			Style: m.NewStyle().Grow(3).MinW(0).Basis(m.Cells(0)).HPct(100).Col(),
		}, rightPaneChildren...)
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()},
			leftPane,
			rightPane,
			confirmModal,
		)
	}

	narrowSwitcher := m.HStack(
		segmentedChip("lm-pane-server", "Server", m.Color{}, narrowPane == "server", func() {
			setNarrowPane("server")
		}),
		segmentedChip("lm-pane-models", "Models", m.Color{}, narrowPane != "server", func() {
			setNarrowPane("models")
		}),
	).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())

	if narrowPane == "server" {
		narrowServerContent := L.paneWrapStatic(leftNodes...)
		if leftScrolls {
			narrowServerContent = L.paneWrap(leftNodes...)
		}
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
			paneHeader(L, th, narrowSwitcher, refreshBtn("lm-refresh-sm", "Refresh", reloadAll)),
			m.Box(m.Props{Key: "lm-narrow-server", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()},
				m.ScrollView(m.ScrollViewProps{
					ID:        "lm-narrow-server-scroll",
					Focusable: leftScrolls,
					Style:     m.NewStyle().WPct(100).Grow(1),
				}, narrowServerContent),
			),
			confirmModal,
		)
	}

	narrowHdrRight := refreshBtn("lm-refresh-sm", "Refresh", reloadAll)
	if effRightTab == "catalog" && rightHeaderAction != nil {
		narrowHdrRight = rightHeaderAction
	}
	tabsBotPad := 1
	modelsPinnedH := paneTopPad + 2
	if pinnedRightFilter != nil {
		tabsBotPad = 0
		modelsPinnedH = paneTopPad + 4
	}
	narrowModelsAvailH := max(4, availH-modelsPinnedH)
	narrowRightBodyH := max(0, estRightH-paneTopPad)
	narrowModelsScrolls := narrowRightBodyH > narrowModelsAvailH
	narrowPadR := L.PaneX
	narrowFilterPadR := L.PaneX
	if narrowModelsScrolls {
		narrowPadR = L.ScrollGap
		narrowFilterPadR = L.ScrollGap + 1
	}
	narrowModelsChildren := []m.Node{
		m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(paneTopPad, L.PaneX, tabsBotPad, L.PaneX),
		}, rightTabs),
	}
	if pinnedRightFilter != nil {
		narrowModelsChildren = append(narrowModelsChildren, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, narrowFilterPadR, 1, L.PaneX),
		}, pinnedRightFilter))
	}
	narrowModelsChildren = append(narrowModelsChildren, m.ScrollView(m.ScrollViewProps{
		ID:        "lm-narrow-models-scroll",
		Focusable: narrowModelsScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1),
	}, m.VStack(rightNodes...).Gap(L.GapBlock).Style(
		m.NewStyle().WPct(100).PadTRBL(0, narrowPadR, rightBotPad, L.PaneX),
	)))

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
		paneHeader(L, th, narrowSwitcher, narrowHdrRight),
		m.Box(m.Props{Key: "lm-narrow-models", Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Col()}, narrowModelsChildren...),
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

// sentenceCase capitalizes the first rune and ensures trailing terminal punctuation.
func sentenceCase(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	runes := []rune(s)
	runes[0] = unicode.ToUpper(runes[0])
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

// replaceSlashPhrase replaces case-insensitive occurrences of phrase (plus up to argCount
// trailing argument tokens) with replacement while ignoring slashes inside URLs or paths.
func replaceSlashPhrase(s, phrase string, argCount int, replacement string) string {
	lowPhrase := strings.ToLower(phrase)
	searchFrom := 0
	for searchFrom < len(s) {
		low := strings.ToLower(s[searchFrom:])
		rel := strings.Index(low, lowPhrase)
		if rel < 0 {
			return s
		}
		idx := searchFrom + rel
		if strings.HasPrefix(phrase, "/") && idx > 0 {
			prev := s[idx-1]
			if prev != ' ' && prev != '\t' && prev != '(' && prev != '[' && prev != '"' && prev != '\'' && prev != '`' {
				searchFrom = idx + 1
				continue
			}
		}
		end := idx + len(phrase)
		for range argCount {
			rest := s[end:]
			if len(rest) == 0 || rest[0] != ' ' {
				break
			}
			j := 1
			for j < len(rest) && rest[j] == ' ' {
				j++
			}
			if j >= len(rest) {
				break
			}
			k := j
			for k < len(rest) && rest[k] != ' ' && rest[k] != '.' && rest[k] != ',' && rest[k] != ';' && rest[k] != ')' {
				k++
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

// cleanVoiceGuidance normalizes backend voice hints into TUI-native sentence-cased copy.
func cleanVoiceGuidance(raw string) string {
	s := strings.TrimSpace(state.CleanText(raw))
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "/wake on") && !strings.Contains(low, "/wake off") {
		if strings.Contains(low, "host voice") || strings.Contains(low, "voice.here") {
			return "Enable Wake Word to use host voice."
		}
		return "Enable Wake Word using the Wake enabled toggle."
	}
	s = replaceSlashPhrase(s, "with /wake off and /wake on", 0, "using the Wake enabled toggle")
	s = replaceSlashPhrase(s, "/wake off and /wake on", 0, "the Wake enabled toggle")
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
	s = replaceSlashPhrase(s, "with /programs install", 1, "from System > Tools & Programs")
	s = replaceSlashPhrase(s, "/programs install", 1, "Install from System > Tools & Programs")
	s = replaceSlashPhrase(s, "/settings tts or /settings stt", 0, "Settings")
	s = replaceSlashPhrase(s, "/settings", 1, "Settings")
	s = replaceSlashPhrase(s, "with /providers", 0, "in Cloud & Accounts")
	s = replaceSlashPhrase(s, "/providers", 0, "Cloud & Accounts")
	s = replaceSlashPhrase(s, "with /recognition on", 0, "using the Speech-to-Text Enabled toggle")
	s = replaceSlashPhrase(s, "with /recognition", 1, "using Engine")
	s = replaceSlashPhrase(s, "/recognition", 1, "Speech-to-Text settings")
	s = replaceSlashPhrase(s, "with /speech", 1, "using Engine")
	s = replaceSlashPhrase(s, "/speech", 1, "Text-to-Speech settings")
	s = replaceSlashPhrase(s, "with /voice here on", 0, "using Start Host Voice")
	s = replaceSlashPhrase(s, "with /voice live", 1, "in Settings")
	s = replaceSlashPhrase(s, "/voice", 2, "Voice settings")
	s = strings.NewReplacer(
		"Speech to Text", "Speech-to-Text",
		"Speech to text", "Speech-to-text",
		"speech to text", "speech-to-text",
	).Replace(s)
	return sentenceCase(s)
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

// compactHostHint formats a concise 1-line note explaining why host voice is unavailable.
func compactHostHint(here *speechv1.HereState) string {
	if here == nil || here.GetAvailable() {
		return ""
	}
	raw := strings.TrimSpace(state.CleanText(here.GetHint()))
	low := strings.ToLower(raw)
	if raw == "" || strings.Contains(low, "/wake") || strings.Contains(low, "wake word") {
		return "Enable Wake Word for host voice"
	}
	return strings.TrimSuffix(cleanVoiceGuidance(raw), ".")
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

// voiceSpeechComp renders the Voice & Speech sub-tab backed by SpeechService, VoiceService, and ConfigService.Options.
var voiceSpeechComp = m.Component(func(c *m.Ctx, p provSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	L := p.layout
	ptt := m.UseStore(c, p.app.Voice)
	wakeInst := m.UseStore(c, p.app.WakeInstall)

	voiceReply, setVoiceReply := m.UseState(c, (*speechv1.VoiceReply)(nil))
	wakeStatus, setWakeStatus := m.UseState(c, (*speechv1.WakeStatusReply)(nil))
	servicesReply, setServicesReply := m.UseState(c, (*speechv1.ServicesReply)(nil))
	hereState, setHereState := m.UseState(c, (*speechv1.HereState)(nil))
	speechLoading, setSpeechLoading := m.UseState(c, false)
	speechErr, setSpeechErr := m.UseState(c, "")

	micOpts, setMicOpts := m.UseState(c, []*configv1.Option(nil))
	micNote, setMicNote := m.UseState(c, "")
	micDiverged, setMicDiverged := m.UseState(c, false)
	micIdx, setMicIdx := m.UseState(c, 0)
	micFocused, setMicFocused := m.UseState(c, false)
	spkOpts, setSpkOpts := m.UseState(c, []*configv1.Option(nil))
	spkNote, setSpkNote := m.UseState(c, "")
	spkIdx, setSpkIdx := m.UseState(c, 0)
	spkFocused, setSpkFocused := m.UseState(c, false)
	devLoading, setDevLoading := m.UseState(c, false)
	devErr, setDevErr := m.UseState(c, "")

	savingKeys, updateSavingKeys := m.UseUpdater(c, map[string]bool{})
	savingMuRef := m.UseRef(c, &sync.Mutex{})
	savingMapRef := m.UseRef(c, map[string]bool{})
	setSaving := func(key string, active bool) {
		savingMuRef.Current.Lock()
		if active {
			savingMapRef.Current[key] = true
		} else {
			delete(savingMapRef.Current, key)
		}
		savingMuRef.Current.Unlock()
		updateSavingKeys(func(prev map[string]bool) map[string]bool {
			next := make(map[string]bool, len(prev)+1)
			for k, v := range prev {
				if v {
					next[k] = true
				}
			}
			if active {
				next[key] = true
			} else {
				delete(next, key)
			}
			return next
		})
	}
	tryAcquireSaving := func(key string) bool {
		savingMuRef.Current.Lock()
		defer savingMuRef.Current.Unlock()
		if savingMapRef.Current[key] {
			return false
		}
		savingMapRef.Current[key] = true
		return true
	}
	isSaving := func(key string) bool { return savingKeys[key] }

	engineModal, setEngineModal := m.UseState(c, "") // "", "tts", "stt", "wake"
	phraseModal, setPhraseModal := m.UseState(c, false)
	phraseDraft, setPhraseDraft := m.UseState(c, "")

	speechSeqRef := m.UseRef(c, &atomic.Uint64{})
	devSeqRef := m.UseRef(c, &atomic.Uint64{})
	mountedRef := m.UseRef(c, &atomic.Bool{})
	prevProfileRef := m.UseRef(c, p.profile)
	externalInstallRef := m.UseRef(c, wakeInst.Active)
	userFocusMovedRef := m.UseRef(c, false)
	micAutoFocus, setMicAutoFocus := m.UseState(c, true)
	voiceModalOpen := engineModal != "" || phraseModal
	markFocusMoved := func() {
		userFocusMovedRef.Current = true
		if micAutoFocus {
			setMicAutoFocus(false)
		}
	}
	m.UseEffect(c, func() m.Cleanup {
		mountedRef.Current.Store(true)
		return func() {
			mountedRef.Current.Store(false)
			speechSeqRef.Current.Add(1)
			devSeqRef.Current.Add(1)
		}
	}, m.OnMount)
	m.UseEffect(c, func() m.Cleanup {
		if voiceModalOpen {
			markFocusMoved()
		}
		return nil
	}, voiceModalOpen)

	reloadSpeech := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := speechSeqRef.Current.Add(1)
		setSpeechLoading(true)
		setSpeechErr("")
		go func() {
			defer func() {
				if speechSeqRef.Current.Load() == seq {
					setSpeechLoading(false)
				}
			}()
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

			if speechSeqRef.Current.Load() != seq {
				return
			}
			var errs []string
			seenErr := make(map[string]bool)
			addErr := func(prefix string, err error) {
				if err == nil {
					return
				}
				msg := state.ErrorMessage(err)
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
			} else if vRep != nil {
				setVoiceReply(vRep)
			}
			if wErr != nil {
				addErr("Wake status", wErr)
			} else if wRep != nil {
				setWakeStatus(wRep)
			}
			if svErr != nil {
				addErr("Speech services", svErr)
			} else if svRep != nil {
				setServicesReply(svRep)
			}
			if hErr != nil {
				addErr("Host voice", hErr)
			} else if hRep != nil {
				setHereState(hRep)
			}
			if len(errs) > 0 {
				setSpeechErr(strings.Join(errs, " · "))
			}
		}()
	}

	reloadDevices := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := devSeqRef.Current.Add(1)
		setDevLoading(true)
		setDevErr("")
		go func() {
			defer func() {
				if devSeqRef.Current.Load() == seq {
					setDevLoading(false)
				}
			}()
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

			if devSeqRef.Current.Load() != seq {
				return
			}
			if mErr != nil || sErr != nil {
				if mErr != nil && sErr != nil && state.ErrorMessage(mErr) == state.ErrorMessage(sErr) {
					setDevErr(state.ErrorMessage(mErr))
				} else {
					var devErrs []string
					if mErr != nil {
						devErrs = append(devErrs, "Microphones: "+state.ErrorMessage(mErr))
					}
					if sErr != nil {
						devErrs = append(devErrs, "Speakers: "+state.ErrorMessage(sErr))
					}
					setDevErr(strings.Join(devErrs, " · "))
				}
			}
			diverged := false
			if wakeCfgErr == nil && hereCfgErr == nil && wakeCfgRes != nil && hereCfgRes != nil {
				wakeVal := strings.TrimSpace(icebath.ValueText(wakeCfgRes.GetSetting().GetValue()))
				hereVal := strings.TrimSpace(icebath.ValueText(hereCfgRes.GetSetting().GetValue()))
				diverged = wakeVal != hereVal
			}
			setMicDiverged(diverged)
			if mRes != nil {
				opts := mRes.GetOptions()
				setMicOpts(opts)
				note := state.CleanText(mRes.GetNote())
				if diverged {
					syncNote := "Host Voice mic differs. Click Use to sync both."
					if note != "" {
						note += " " + syncNote
					} else {
						note = syncNote
					}
				}
				setMicNote(note)
				if len(opts) == 0 {
					setMicIdx(0)
				} else {
					for i, o := range opts {
						if o.GetCurrent() {
							setMicIdx(i)
							break
						}
					}
				}
			}
			if sRes != nil {
				opts := sRes.GetOptions()
				setSpkOpts(opts)
				setSpkNote(state.CleanText(sRes.GetNote()))
				if len(opts) == 0 {
					setSpkIdx(0)
				} else {
					for i, o := range opts {
						if o.GetCurrent() {
							setSpkIdx(i)
							break
						}
					}
				}
			}
		}()
	}

	reloadAll := func() {
		reloadSpeech()
		reloadDevices()
	}

	m.UseEffect(c, func() m.Cleanup {
		if prevProfileRef.Current != p.profile {
			prevProfileRef.Current = p.profile
			setVoiceReply(nil)
			setWakeStatus(nil)
			setServicesReply(nil)
			setHereState(nil)
			setSpeechErr("")
			setMicOpts(nil)
			setMicNote("")
			setMicDiverged(false)
			setMicIdx(0)
			setSpkOpts(nil)
			setSpkNote("")
			setSpkIdx(0)
			setDevErr("")
			setEngineModal("")
			setPhraseModal(false)
		}
		reloadAll()
		return nil
	}, p.linkRev, p.profile)

	m.UseEffect(c, func() m.Cleanup {
		if !wakeInst.Active && externalInstallRef.Current {
			externalInstallRef.Current = false
			reloadSpeech()
		}
		return nil
	}, wakeInst.Active)

	saveConfigKeys := func(keys []string, busyKey, title string, rawVal any, okMsg string, reloadFn func()) {
		cli := p.app.Client()
		if cli == nil || len(keys) == 0 {
			return
		}
		encoded, err := icebath.EncodeValue(rawVal)
		if err != nil {
			p.app.Notify("error", title, state.ErrorMessage(err))
			return
		}
		if !tryAcquireSaving(busyKey) {
			return
		}
		setSaving(busyKey, true)
		go func() {
			defer func() {
				if mountedRef.Current.Load() {
					setSaving(busyKey, false)
				} else {
					savingMuRef.Current.Lock()
					delete(savingMapRef.Current, busyKey)
					savingMuRef.Current.Unlock()
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			cfgSvc := configv1connect.NewConfigServiceClient(cli.Conn())
			for _, key := range keys {
				if _, err := cfgSvc.Set(ctx, &configv1.SetRequest{Key: key, Value: encoded}); err != nil {
					p.app.Notify("error", title, state.ErrorMessage(err))
					if mountedRef.Current.Load() && reloadFn != nil {
						reloadFn()
					}
					return
				}
			}
			if okMsg != "" {
				p.app.Notify("success", title, okMsg)
			}
			if mountedRef.Current.Load() && reloadFn != nil {
				reloadFn()
			}
		}()
	}

	saveConfigValue := func(key, title string, rawVal any, okMsg string) {
		saveConfigKeys([]string{key}, key, title, rawVal, okMsg, reloadSpeech)
	}

	chooseSpeechEngine := func(kind speechv1.Kind, service, label string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		busyKey := fmt.Sprintf("choose-%d", kind)
		if !tryAcquireSaving(busyKey) {
			return
		}
		setSaving(busyKey, true)
		go func() {
			defer func() {
				if mountedRef.Current.Load() {
					setSaving(busyKey, false)
				} else {
					savingMuRef.Current.Lock()
					delete(savingMapRef.Current, busyKey)
					savingMuRef.Current.Unlock()
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			sSvc := speechv1connect.NewSpeechServiceClient(cli.Conn())
			if _, err := sSvc.Choose(ctx, &speechv1.ChooseRequest{Kind: kind, Service: service}); err != nil {
				p.app.Notify("error", label, state.ErrorMessage(err))
				return
			}
			p.app.Notify("success", label, "Updated selection.")
			if mountedRef.Current.Load() {
				reloadSpeech()
			}
		}()
	}

	saveWake := func(provider, phrase *string, label string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		if !tryAcquireSaving("wake") {
			return
		}
		setSaving("wake", true)
		go func() {
			defer func() {
				if mountedRef.Current.Load() {
					setSaving("wake", false)
				} else {
					savingMuRef.Current.Lock()
					delete(savingMapRef.Current, "wake")
					savingMuRef.Current.Unlock()
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			sSvc := speechv1connect.NewSpeechServiceClient(cli.Conn())
			if _, err := sSvc.SetWake(ctx, &speechv1.SetWakeRequest{Provider: provider, Phrase: phrase}); err != nil {
				p.app.Notify("error", label, state.ErrorMessage(err))
				return
			}
			p.app.Notify("success", label, "Wake settings updated.")
			if mountedRef.Current.Load() {
				reloadSpeech()
			}
		}()
	}

	startWakeInstall := func(engineName string) {
		p.app.StartWakeInstall(engineName, func() {
			if mountedRef.Current.Load() {
				reloadSpeech()
			}
		})
	}

	toggleHostVoice := func() {
		cli := p.app.Client()
		if cli == nil || hereState == nil {
			return
		}
		running := hereState.GetRunning()
		persistStop := hereState.GetEnabled()
		if !tryAcquireSaving("host-voice") {
			return
		}
		setSaving("host-voice", true)
		go func() {
			defer func() {
				if mountedRef.Current.Load() {
					setSaving("host-voice", false)
				} else {
					savingMuRef.Current.Lock()
					delete(savingMapRef.Current, "host-voice")
					savingMuRef.Current.Unlock()
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			vSvc := speechv1connect.NewVoiceServiceClient(cli.Conn())
			if running {
				res, err := vSvc.StopHere(ctx, &speechv1.HereStopRequest{Persist: persistStop})
				if err != nil {
					p.app.Notify("error", "Host voice", state.ErrorMessage(err))
					return
				}
				if res != nil && mountedRef.Current.Load() {
					setHereState(res)
				}
				p.app.Notify("success", "Host voice", "Stopped host voice mode.")
			} else {
				res, err := vSvc.StartHere(ctx, &speechv1.HereStartRequest{})
				if err != nil {
					p.app.Notify("error", "Host voice", state.ErrorMessage(err))
					return
				}
				if res != nil && mountedRef.Current.Load() {
					setHereState(res)
				}
				p.app.Notify("success", "Host voice", "Started host voice mode.")
			}
			if mountedRef.Current.Load() {
				reloadSpeech()
			}
		}()
	}

	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	sideBySide := winW >= provSplitBreakpoint
	availH := max(10, winH-8)
	leftPaneW := max(24, winW/2-1)
	if !sideBySide {
		leftPaneW = winW
	}
	devPaneW := winW
	if sideBySide {
		devPaneW = max(24, winW-leftPaneW-1)
	}
	leftTextW := max(16, leftPaneW-L.PaneX*2)

	// Build left column: 4 hairline-separated editorial sections for Voice, TTS, STT, and Wake Word.
	leftTopPad := L.PaneY
	if L.PaneX >= 2 {
		leftTopPad = max(1, L.PaneY)
	}
	leftBotPadStatic := L.PaneY
	leftBotPadScroll := max(1, L.PaneY)
	toggleTopPad := L.PaneY
	var leftNodes []m.Node
	estLeftH := leftTopPad + leftBotPadStatic
	if speechLoading && voiceReply == nil {
		leftNodes = append(leftNodes, m.Spinner(m.SpinnerProps{Label: "Loading voice status…", Role: m.RolePrimary}))
		estLeftH++
	}
	if speechErr != "" {
		leftNodes = append(leftNodes, m.HStack(
			m.Text(speechErr, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
			uiBtn("voice-retry", "Retry", m.ButtonFlat, m.RolePrimary, false, reloadSpeech),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		estLeftH += estimateWrappedLines(leftTextW, speechErr)
	}

	// Section 1: Push-to-Talk & Host Voice controls.
	{
		pttGlyph, pttLabel, pttFG := "◦", "Idle", th.FGSecondary
		if ptt.Active {
			pttGlyph, pttLabel, pttFG = "●", cmp.Or(ptt.Stage, "Active"), th.Success
		} else if ptt.Error != "" {
			pttGlyph, pttLabel, pttFG = "!", "Error", th.Error
		}
		hostUnavailable := hereState != nil && !hereState.GetAvailable()

		pttBtnLabel := "Start"
		pttBtnRole := m.RolePrimary
		if ptt.Active {
			switch ptt.Stage {
			case "Listening", "Hearing speech":
				pttBtnLabel = "Send"
				pttBtnRole = m.RolePrimary
			case "Idle":
				pttBtnLabel = "Talk"
				pttBtnRole = m.RolePrimary
			default:
				pttBtnLabel = "Stop"
				pttBtnRole = m.RoleDanger
			}
		}
		pttBtn := uiBtn("voice-ptt-toggle", pttBtnLabel, m.ButtonSolid, pttBtnRole, false, p.app.ToggleVoice)
		if !sideBySide && micAutoFocus && !userFocusMovedRef.Current && !voiceModalOpen {
			pttBtn = uiBtnAutoFocus("voice-ptt-toggle", pttBtnLabel, m.ButtonSolid, pttBtnRole, false, p.app.ToggleVoice)
		}
		actionBtns := []m.Node{pttBtn}
		actionW := m.StringWidth(pttBtnLabel) + 4
		if ptt.Active {
			actionBtns = append(actionBtns, uiBtn("voice-ptt-end", "End", m.ButtonText, m.RoleDanger, false, p.app.StopVoice))
			actionW += L.GapInline + m.StringWidth("End")
		}
		if hereState != nil {
			hBtnLabel := "Host Voice"
			hBtnRole := m.RoleDefault
			hostSaving := isSaving("host-voice")
			hDisabled := !hereState.GetAvailable() || hostSaving
			if hereState.GetRunning() {
				hBtnLabel = "Stop Host"
				hBtnRole = m.RoleWarning
				hDisabled = hostSaving
			}
			actionBtns = append(actionBtns, uiBtnLoading("voice-host-toggle", hBtnLabel, m.ButtonText, hBtnRole, hDisabled, hostSaving, toggleHostVoice))
			actionW += L.GapInline + m.StringWidth(hBtnLabel)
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

		var statusNoteNode m.Node
		statusNoteH := 0
		if ptt.Error != "" {
			errLine := cleanVoiceGuidance(ptt.Error)
			statusNoteNode = m.Text(errLine, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))
			statusNoteH = estimateWrappedLines(leftTextW, errLine)
		} else if hostUnavailable {
			if hint := compactHostHint(hereState); hint != "" {
				statusNoteNode = m.Text(hint, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord))
				statusNoteH = estimateWrappedLines(leftTextW, hint)
			}
		}

		var rows []m.Node
		secH := 0
		if inlineActions {
			rows = []m.Node{
				m.HStack(
					m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					m.HStack(actionBtns...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifySpaceBetween).Align(m.AlignCenter)),
			}
			secH = 1
		} else {
			actionRow := m.HStack(actionBtns...).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0).GapXY(L.GapInline, 0).WrapItems().Align(m.AlignCenter))
			rows = []m.Node{
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter).Clip()),
				actionRow,
			}
			actionRows := 1
			if (ptt.Active || hereState != nil) && leftTextW < actionW {
				actionRows = 2
			}
			secH = 1 + 1 + actionRows
		}
		if statusNoteNode != nil {
			rows = append(rows, statusNoteNode)
			secH += statusNoteH
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)))
		estLeftH += secH
	}

	leftNodes = append(leftNodes, m.Divider())
	estLeftH++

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
			ttsStatusNode = statusDotTrunc(th, "◦", cmp.Or(rawTTSState, "Not configured"), th.FGSecondary, th.FGSecondary, m.Color{})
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
		if ttsExtraTag != "" || sp.GetStreams() {
			ttsCompactBreak = max(ttsCompactBreak, 68)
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
			ttsStatusGroup,
		}
		rows := []m.Node{
			m.HStack(
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
				uiBtn("voice-choose-tts", "Engine", m.ButtonText, m.RoleDefault, servicesReply == nil, func() {
					markFocusMoved()
					setEngineModal("tts")
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		}
		secH := 1
		if compactVoiceHdr && len(ttsMeta) > 0 {
			rows = append(rows, m.HStack(ttsMeta...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(1, 0).WrapItems().Align(m.AlignCenter)))
			secH++
		}
		speakOn := voiceReply.GetMode().GetSpeak()
		speakToggle := uiSwitch("voice-speak-replies", speakOn, voiceReply == nil || isSaving("voice.speak_replies"), "Speak replies", func(v bool) {
			saveConfigValue("voice.speak_replies", "Speak replies", v, "")
		})
		rows = append(rows, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0)}, speakToggle))
		secH += 1 + toggleTopPad
		if h := sp.GetHindrance(); h != nil && !isRedundantSpeechHindrance(h.GetCause(), h.GetInstall()) {
			line := cleanVoiceGuidance(h.GetCause())
			rawInst := strings.TrimSpace(state.CleanText(h.GetInstall()))
			if inst := formatVoiceInstallHint(rawInst); inst != "" && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(rawInst, "."))) && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(inst, "."))) {
				line += " " + inst
			}
			rows = append(rows, m.Text(line, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			secH += estimateWrappedLines(leftTextW, line)
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)))
		estLeftH += secH
	}

	leftNodes = append(leftNodes, m.Divider())
	estLeftH++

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
			sttStatusNode = statusDotTrunc(th, "◦", cmp.Or(rawSTTState, "Not configured"), th.FGSecondary, th.FGSecondary, m.Color{})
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
			sttStatusGroup,
		}
		rows := []m.Node{
			m.HStack(
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
				uiBtn("voice-choose-stt", "Engine", m.ButtonText, m.RoleDefault, servicesReply == nil, func() {
					markFocusMoved()
					setEngineModal("stt")
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		}
		secH := 1
		if compactVoiceHdr && len(sttMeta) > 0 {
			rows = append(rows, m.HStack(sttMeta...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(1, 0).WrapItems().Align(m.AlignCenter)))
			secH++
		}
		sttOn := voiceReply.GetRecognition().GetEnabled()
		sttToggle := uiSwitch("voice-stt-enabled", sttOn, voiceReply == nil || isSaving("stt.enabled"), "Enabled", func(v bool) {
			saveConfigValue("stt.enabled", "Speech-to-text", v, "")
		})
		rows = append(rows, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0)}, sttToggle))
		secH += 1 + toggleTopPad
		if h := rec.GetHindrance(); h != nil && !isRedundantSpeechHindrance(h.GetCause(), h.GetInstall()) {
			line := cleanVoiceGuidance(h.GetCause())
			rawInst := strings.TrimSpace(state.CleanText(h.GetInstall()))
			if inst := formatVoiceInstallHint(rawInst); inst != "" && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(rawInst, "."))) && !strings.Contains(strings.ToLower(line), strings.ToLower(strings.TrimSuffix(inst, "."))) {
				line += " " + inst
			}
			rows = append(rows, m.Text(line, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			secH += estimateWrappedLines(leftTextW, line)
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)))
		estLeftH += secH
	}

	leftNodes = append(leftNodes, m.Divider())
	estLeftH++

	// Section 4: Wake Word status and controls.
	{
		wk := voiceReply.GetWake()
		wakeEnabled := wk.GetEnabled()
		if wakeStatus != nil {
			wakeEnabled = wakeStatus.GetEnabled()
		}
		wakeEngine := voiceProviderName("Automatic", wakeStatus.GetProvider(), wk.GetProvider())
		wakePhrase := cmp.Or(state.CleanText(wakeStatus.GetPhrase()), state.CleanText(wk.GetPhrase()), "hey icebath")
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

		wakeSummary := fmt.Sprintf("%s (%q)", wakeEngine, wakePhrase)
		wakeStatusNode := statusDotTrunc(th, wGlyph, wakeSummary, wFG, th.FG, m.Color{})
		wakeHdrW := m.StringWidth("Wake Word") + L.GapInline + 2 + m.StringWidth(wakeSummary)
		if wListening {
			wakeStatusNode = m.HStack(
				wakeStatusNode,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				m.Text("Listening", m.NewStyle().FGColor(th.Success).Fixed().NoWrapText()),
			).Gap(1).Style(m.NewStyle().MinW(0).Align(m.AlignCenter).Clip())
			wakeHdrW += 3 + m.StringWidth("Listening")
		}
		hdr := []m.Node{
			m.Text("Wake Word", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().Fixed().NoWrapText()),
			wakeStatusNode,
		}

		var wakeBtnNodes []m.Node
		wakeBtnsW := m.StringWidth("Engine") + L.GapInline + m.StringWidth("Phrase")
		wakeInstallSpin := false
		if canInstallWake {
			engName := activeWakeEng.GetName()
			wakeInstallSpin = wakeInst.Active && (wakeInst.Engine == "" || strings.EqualFold(wakeInst.Engine, engName))
			wakeBtnNodes = append(wakeBtnNodes, uiBtnLoading(
				"voice-install-wake",
				"Install",
				m.ButtonFlat,
				m.RolePrimary,
				wakeInst.Active,
				wakeInstallSpin,
				func() {
					markFocusMoved()
					startWakeInstall(engName)
				},
			))
			wakeBtnsW += L.GapInline + m.StringWidth("Install") + 4
			if wakeInstallSpin {
				wakeBtnsW += 2
			}
		}
		wakeBtnNodes = append(wakeBtnNodes,
			uiBtn("voice-choose-wake", "Engine", m.ButtonText, m.RoleDefault, servicesReply == nil, func() {
				markFocusMoved()
				setEngineModal("wake")
			}),
			uiBtn("voice-edit-phrase", "Phrase", m.ButtonText, m.RoleDefault, false, func() {
				markFocusMoved()
				setPhraseDraft(wakePhrase)
				setPhraseModal(true)
			}),
		)
		wakeBtns := m.HStack(wakeBtnNodes...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		wakeToggle := uiSwitch("voice-wake-toggle", wakeEnabled, isSaving("wake_word.enabled"), "Wake enabled", func(v bool) {
			saveConfigValue("wake_word.enabled", "Wake word", v, "")
		})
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
				).Gap(0).Style(m.NewStyle().WPct(100).PadTRBL(toggleTopPad, 0, 0, 0).GapXY(L.GapCol, 0).Justify(m.JustifySpaceBetween).WrapItems().Align(m.AlignCenter)),
			}
			secH = 2 + toggleTopPad
			if leftTextW < wakeToggleW+L.GapCol+wakeBtnsW {
				secH++
			}
			if wakeHint != "" {
				rows = append(rows, m.Text(wakeHint, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				secH += estimateWrappedLines(leftTextW, wakeHint)
			}
		}
		if wakeInst.Active {
			stepLabel := cmp.Or(cleanVoiceGuidance(wakeInst.Step), "Installing wake engine…")
			rows = append(rows, m.Spinner(m.SpinnerProps{Label: stepLabel, Role: m.RolePrimary}))
			secH++
		}
		leftNodes = append(leftNodes, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)))
		estLeftH += secH
	}
	estLeftH += max(0, len(leftNodes)-1) * L.GapBlock
	leftScrolls := estLeftH > availH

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
		autoFocus bool,
		flush bool,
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
		applyOpt := func(o *configv1.Option) {
			if o == nil || o.GetUnavailable() || (o.GetCurrent() && !allowResync) || isSaving(busyKey) {
				return
			}
			title := cmp.Or(state.CleanText(o.GetTitle()), state.CleanText(o.GetValue()), "Default")
			saveConfigKeys(settingKeys, busyKey, heading, o.GetValue(), "Selected "+title+".", reloadAll)
		}

		visH := min(max(1, listH), max(1, len(opts)))
		listScrolls := len(opts) > visH
		hdrLeftPad, hdrRightPad := 0, 1
		rowLeftPad, rowRightPad := 0, 0
		if flush {
			hdrLeftPad = L.PaneX
			hdrRightPad = L.PaneX
			rowLeftPad = max(0, L.PaneX-1)
			rowRightPad = max(0, L.PaneX-1)
			if listScrolls {
				hdrRightPad = L.ScrollGap + 2
				rowRightPad = L.ScrollGap
			}
		} else if listScrolls {
			hdrRightPad = L.ScrollGap + 2
			rowRightPad = L.ScrollGap
		}

		hdr := m.HStack(
			m.HStack(
				microLabel(th, fmt.Sprintf("%s (%d)", heading, len(opts))),
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
				m.Text(activeTitle, m.NewStyle().FGColor(th.Primary).MinW(0).Truncate()),
			).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
			uiBtnLoading(
				idPrefix+"-apply",
				"Use",
				m.ButtonText,
				m.RolePrimary,
				selOpt == nil || (selOpt.GetCurrent() && !allowResync) || selOpt.GetUnavailable() || isSaving(busyKey),
				isSaving(busyKey),
				func() { applyOpt(selOpt) },
			),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(0, hdrRightPad, 1, hdrLeftPad))

		padSection := func(n m.Node) m.Node {
			if !flush {
				return n
			}
			return m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)}, n)
		}

		parts := []m.Node{hdr}
		if note != "" {
			parts = append(parts, padSection(m.Text(note, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord))))
		}
		if devLoading && len(opts) == 0 {
			parts = append(parts, padSection(m.Spinner(m.SpinnerProps{Label: "Detecting " + strings.ToLower(heading) + "s…"})))
		} else if len(opts) == 0 {
			parts = append(parts, padSection(
				m.HStack(
					m.Text(emptyText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					uiBtn(idPrefix+"-retry", "Retry", m.ButtonText, m.RolePrimary, false, reloadDevices),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			))
		} else {
			listBoxStyle := m.NewStyle().WPct(100).H(visH).Fixed()
			parts = append(parts, m.Box(m.Props{
				Style:          listBoxStyle,
				OnFocusCapture: func(*m.FocusEvent) { setListFocused(true) },
				OnBlurCapture:  func(*m.FocusEvent) { setListFocused(false) },
			}, m.VirtualList(m.VirtualListProps[*configv1.Option]{
				ID:         idPrefix + "-list",
				AutoFocus:  autoFocus,
				Items:      opts,
				Selected:   &selIdx,
				ItemHeight: 1,
				ItemKey:    func(o *configv1.Option) string { return idPrefix + ":" + o.GetValue() + ":" + o.GetTitle() },
				Style:      m.NewStyle().WPct(100).HPct(100),
				OnSelect:   func(i int, _ *configv1.Option) { setSelIdx(i) },
				OnActivate: func(i int, o *configv1.Option) {
					setSelIdx(i)
					applyOpt(o)
				},
				RenderItem: func(o *configv1.Option, _ int, selected, vlFocused bool) m.Node {
					focused := listFocused || vlFocused
					mark, markFG := "◦", th.FGSecondary
					if o.GetCurrent() {
						mark, markFG = "●", th.Success
					} else if o.GetUnavailable() {
						mark, markFG = "!", th.Warning
					}
					selBG := unfocusedSelBG(th)
					var rowBG m.Color
					markSt := m.NewStyle().W(1).Fixed().FGColor(markFG)
					titleSt := m.NewStyle().Grow(1).MinW(0).Truncate()
					if selected && focused {
						rowBG = th.FGHighlightBG
						if !o.GetCurrent() && !o.GetUnavailable() {
							markSt = markSt.FGColor(th.FGHighlight)
						}
						markSt = markSt.BGColor(rowBG)
						titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(rowBG).Bold()
					} else if selected {
						rowBG = selBG
						markSt = markSt.BGColor(rowBG)
						titleSt = titleSt.FGColor(th.FGHighlight).BGColor(rowBG)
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
						if selected && focused {
							descSt = descSt.FGColor(th.FGHighlight).BGColor(rowBG)
						} else if selected {
							descSt = descSt.FGColor(th.FGSecondary).BGColor(rowBG)
						}
						rightParts = append(rightParts, m.Text(desc, descSt))
					}
					if o.GetCurrent() {
						actSt := m.NewStyle().FGColor(th.Success).Bold().Fixed().NoWrapText()
						if selected && focused {
							actSt = actSt.FGColor(m.Mix(th.Success, th.FGHighlightStrong, 0.35)).BGColor(rowBG)
						} else if selected {
							actSt = actSt.BGColor(rowBG)
						}
						rightParts = append(rightParts, m.Text("Active", actSt))
					} else if badge := state.CleanText(o.GetBadge()); badge != "" {
						bSt := m.NewStyle().FGColor(th.Primary).Bold().Fixed().NoWrapText()
						if selected && focused {
							bSt = bSt.FGColor(m.Mix(th.Primary, th.FGHighlightStrong, 0.45)).BGColor(rowBG)
						} else if selected {
							bSt = bSt.FGColor(th.Primary).BGColor(rowBG)
						}
						rightParts = append(rightParts, m.Text(badge, bSt))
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
					return listRowFocusPad(L, th, selected, focused, rowLeftPad, rowRightPad, m.HStack(rowItems...).Gap(L.GapCol).Style(rowSt))
				},
			})))
		}
		return m.VStack(parts...).Gap(0).Style(m.NewStyle().WPct(100).Col())
	}

	devInnerW := max(16, devPaneW-L.PaneX*2)
	rightExtraRows := 5
	if sideBySide {
		// Outer PadTRBL(1, 0, 1, 0) plus 1 row of separation above and below devDivider.
		rightExtraRows += 4
	}
	if devErr != "" {
		rightExtraRows += estimateWrappedLines(devInnerW, "Device detection error: "+devErr) + L.CardY
	}
	if micNote != "" {
		rightExtraRows += estimateWrappedLines(devInnerW, micNote)
	}
	if spkNote != "" {
		rightExtraRows += estimateWrappedLines(devInnerW, spkNote)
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
		if hereProbMsg != "" {
			rightExtraRows += estimateWrappedLines(devInnerW, hereProbMsg) + L.CardY
		}
	}

	// Balance Microphone and Speaker list heights so a shorter list donates unused rows to a longer list,
	// keeping listScrolls in exact sync with each VirtualList's fixed row height.
	var micListH, spkListH int
	if sideBySide {
		totalBudget := max(4, availH-rightExtraRows)
		half := totalBudget / 2
		micListH = half
		spkListH = totalBudget - half
		micNeed := max(1, len(micOpts))
		spkNeed := max(1, len(spkOpts))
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
	} else {
		micListH = min(6, max(1, len(micOpts)))
		spkListH = min(6, max(1, len(spkOpts)))
	}

	var rightNodes []m.Node
	if devErr != "" {
		errNode := m.Text("Device detection error: "+devErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))
		if sideBySide {
			errNode = m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)}, errNode)
		}
		rightNodes = append(rightNodes, errNode)
	}
	devDivider := m.Divider()
	if sideBySide {
		if L.CardY == 0 {
			devDivider = m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 1, L.PaneX)}, m.Divider())
		} else {
			devDivider = m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)}, m.Divider())
		}
	}
	rightNodes = append(rightNodes,
		renderDevicePicker("voice-mic", "Microphone", []string{"wake_word.input_device", "voice.here.input_device"}, "No microphones detected.", micNote, micDiverged, micOpts, micIdx, setMicIdx, micFocused, setMicFocused, sideBySide && micAutoFocus && !userFocusMovedRef.Current && !voiceModalOpen, sideBySide, micListH),
		devDivider,
		renderDevicePicker("voice-spk", "Speaker", []string{"voice.here.output_device"}, "No speakers detected.", spkNote, false, spkOpts, spkIdx, setSpkIdx, spkFocused, setSpkFocused, false, sideBySide, spkListH),
	)
	if hereProbMsg != "" {
		probNode := m.Text(hereProbMsg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord))
		if sideBySide {
			probNode = m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0)}, probNode)
		}
		rightNodes = append(rightNodes, probNode)
	}

	// Engine chooser modal for TTS, STT, or Wake Word.
	var enginePickerModal m.Node
	if engineModal != "" && servicesReply != nil {
		var (
			modalTitle        string
			rows              []m.Node
			estModalHNoScroll int
			estModalHScroll   int
		)
		engineModalW := modalInnerW(L.DialogFormW, winW)
		engineCardOverhead := 2 + L.CardX*2 + L.GapCol + m.StringWidth("Select")
		engineInfoWNoScroll := max(16, engineModalW-engineCardOverhead)
		engineInfoWScroll := max(16, engineModalW-(L.ScrollGap+1)-engineCardOverhead)
		addServiceRow := func(id, title, stateLabel, detail string, active, ready bool, onSelect func(), extraBtns ...m.Node) {
			mark, markFG := "◦", th.FGSecondary
			if active {
				mark, markFG = "●", th.Success
			} else if ready {
				mark, markFG = "●", th.Primary
			}
			sFG := th.FGSecondary
			if active || ready {
				sFG = th.Success
			} else if stateLabel != "" {
				sFG = th.Warning
			}
			hdr := []m.Node{
				m.Text(mark, m.NewStyle().FGColor(markFG).Fixed().NoWrapText()),
				m.Text(title, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
			}
			if stateLabel != "" {
				hdr = append(hdr,
					m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed().NoWrapText()),
					statusTag(th, stateLabel, sFG),
				)
			}
			info := []m.Node{
				m.HStack(hdr...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter)),
			}
			extraW := 0
			if len(extraBtns) > 0 {
				extraW = m.StringWidth("Install") + 4 + L.GapInline
			}
			rowHNoScroll, rowHScroll := 3, 3
			if detail != "" {
				info = append(info, m.Text(detail, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				rowHNoScroll += estimateWrappedLines(max(14, engineInfoWNoScroll-extraW), detail)
				rowHScroll += estimateWrappedLines(max(14, engineInfoWScroll-extraW), detail)
			}
			estModalHNoScroll += rowHNoScroll
			estModalHScroll += rowHScroll
			btnLabel := "Select"
			btnVar := m.ButtonText
			btnRole := m.RolePrimary
			if active {
				btnLabel = "Active"
				btnRole = m.RoleDefault
			}
			actNodes := make([]m.Node, 0, len(extraBtns)+1)
			actNodes = append(actNodes, extraBtns...)
			actNodes = append(actNodes, uiBtn("eng-btn-"+id, btnLabel, btnVar, btnRole, active, func() {
				setEngineModal("")
				onSelect()
			}))
			rows = append(rows, m.Box(m.Props{Key: "eng-" + id, Style: m.NewStyle().WPct(100)}, cardBox(L, th, true,
				m.HStack(
					m.VStack(info...).Gap(0).Style(m.NewStyle().Grow(1).MinW(0)),
					m.HStack(actNodes...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
				).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)))
		}

		switch engineModal {
		case "tts":
			modalTitle = "Choose Text-to-Speech Voice"
			curVoice := servicesReply.GetVoice()
			autoDesc := "Selects the best ready voice automatically."
			if sp := state.CleanText(servicesReply.GetSpeaking()); sp != "" {
				autoDesc = "Currently resolves to " + sp + "."
			}
			addServiceRow("tts-auto", "Automatic", "", autoDesc, curVoice == "" || curVoice == "auto", true, func() {
				chooseSpeechEngine(speechv1.Kind_KIND_VOICE, "", "Text-to-Speech")
			})
			for _, sv := range servicesReply.GetVoices() {
				s := sv
				name := s.GetName()
				title := cmp.Or(state.CleanText(s.GetTitle()), name)
				detail := cleanVoiceGuidance(cmp.Or(s.GetMissing(), s.GetAbout()))
				addServiceRow("tts-"+name, title, state.CleanText(s.GetState()), detail, curVoice == name, s.GetReady(), func() {
					chooseSpeechEngine(speechv1.Kind_KIND_VOICE, name, "Text-to-Speech")
				})
			}
		case "stt":
			modalTitle = "Choose Speech-to-Text Recognizer"
			curRec := servicesReply.GetRecognizer()
			autoDesc := "Selects the best ready recognizer automatically."
			if au := state.CleanText(servicesReply.GetAutomatic()); au != "" {
				autoDesc = "Currently resolves to " + au + "."
			}
			addServiceRow("stt-auto", "Automatic", "", autoDesc, curRec == "" || curRec == "auto", true, func() {
				chooseSpeechEngine(speechv1.Kind_KIND_RECOGNIZER, "", "Speech-to-Text")
			})
			for _, sv := range servicesReply.GetRecognizers() {
				s := sv
				name := s.GetName()
				title := cmp.Or(state.CleanText(s.GetTitle()), name)
				detail := cleanVoiceGuidance(cmp.Or(s.GetMissing(), s.GetAbout()))
				addServiceRow("stt-"+name, title, state.CleanText(s.GetState()), detail, curRec == name, s.GetReady(), func() {
					chooseSpeechEngine(speechv1.Kind_KIND_RECOGNIZER, name, "Speech-to-Text")
				})
			}
		case "wake":
			modalTitle = "Choose Wake-Word Engine"
			curEng := servicesReply.GetEngine()
			autoDesc := "Selects the best compatible wake engine automatically."
			if wk := state.CleanText(servicesReply.GetWaking()); wk != "" {
				autoDesc = "Currently resolves to " + wk + "."
			}
			addServiceRow("wake-auto", "Automatic", "", autoDesc, curEng == "" || curEng == "auto", true, func() {
				auto := "auto"
				saveWake(&auto, nil, "Wake Word")
			})
			for _, we := range servicesReply.GetEngines() {
				eng := we
				name := eng.GetName()
				title := cmp.Or(state.CleanText(eng.GetTitle()), name)
				detail := cleanVoiceGuidance(cmp.Or(eng.GetFix(), eng.GetCause(), eng.GetAbout()))
				var extra []m.Node
				if !eng.GetInstalled() && eng.GetSupported() {
					instVar := m.ButtonFlat
					if curEng == name || eng.GetInUse() {
						instVar = m.ButtonSolid
					}
					extra = append(extra, uiBtnLoading(
						"eng-install-"+name,
						"Install",
						instVar,
						m.RolePrimary,
						wakeInst.Active,
						wakeInst.Active && strings.EqualFold(wakeInst.Engine, name),
						func() { startWakeInstall(name) },
					))
				}
				addServiceRow("wake-"+name, title, state.CleanText(eng.GetState()), detail, curEng == name, eng.GetReady(), func() {
					prov := name
					saveWake(&prov, nil, "Wake Word")
				}, extra...)
			}
		}

		gapH := max(0, len(rows)-1) * L.GapBlock
		estModalHNoScroll += gapH
		estModalHScroll += gapH
		var modalBody []m.Node
		modalSpinReserve := 0
		if engineModal == "wake" && wakeInst.Active {
			modalBody = append(modalBody, m.Spinner(m.SpinnerProps{Label: cmp.Or(cleanVoiceGuidance(wakeInst.Step), "Installing wake engine…"), Role: m.RolePrimary}))
			modalSpinReserve = 2
		}
		maxModalH := max(6, winH-10-modalSpinReserve)
		engineScrolls := estModalHNoScroll > maxModalH
		estModalH := estModalHNoScroll
		if engineScrolls {
			estModalH = estModalHScroll
		}
		engineListStyle := m.NewStyle().WPct(100)
		if engineScrolls {
			engineListStyle = engineListStyle.PadTRBL(0, L.ScrollGap, 0, 0)
		}
		modalBody = append(modalBody, m.ScrollView(m.ScrollViewProps{
			ID:        "voice-engine-modal-scroll",
			Focusable: engineScrolls,
			Style:     m.NewStyle().WPct(100).H(min(maxModalH, max(4, estModalH))).MaxH(maxModalH),
		}, m.VStack(rows...).Gap(L.GapBlock).Style(engineListStyle)))
		enginePickerModal = uiModal(
			true,
			modalTitle,
			"",
			L.DialogFormW,
			winW,
			winH,
			dialogFooter(L, th, "Esc to cancel",
				uiBtn("voice-eng-close", "Close", m.ButtonText, m.RoleDefault, false, func() { setEngineModal("") }),
			),
			func() { setEngineModal("") },
			modalBody...,
		)
	}

	// Wake phrase edit modal.
	var wakePhraseModal m.Node
	if phraseModal {
		submitPhrase := func(val string) {
			trimmed := strings.TrimSpace(val)
			setPhraseModal(false)
			saveWake(nil, &trimmed, "Wake Phrase")
		}
		wakePhraseModal = uiModal(
			true,
			"Wake Phrase",
			"",
			L.DialogFormW,
			winW,
			winH,
			dialogFooter(L, th, "Esc to cancel",
				uiBtn("voice-phrase-reset", "Use default", m.ButtonText, m.RoleDefault, false, func() { submitPhrase("") }),
				uiBtn("voice-phrase-cancel", "Cancel", m.ButtonText, m.RoleDefault, false, func() { setPhraseModal(false) }),
				uiBtn("voice-phrase-save", "Save", m.ButtonSolid, m.RolePrimary, false, func() { submitPhrase(phraseDraft) }),
			),
			func() { setPhraseModal(false) },
			m.VStack(
				m.Text("Phrase the wake listener waits for (leave blank to restore default):", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
				m.Input(m.InputProps{
					ID:          "voice-phrase-input",
					Value:       &phraseDraft,
					Placeholder: "hey icebath…",
					AutoFocus:   true,
					Rounded:     m.RadiusNone,
					OnChange:    setPhraseDraft,
					OnSubmit:    submitPhrase,
					Style:       formInputStyle(th).WPct(100),
				}),
			).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)),
		)
	}

	if sideBySide {
		leftPad := m.NewStyle().WPct(100).PadTRBL(leftTopPad, L.PaneX, leftBotPadStatic, L.PaneX)
		if leftScrolls {
			leftPad = m.NewStyle().WPct(100).PadTRBL(leftTopPad, L.ScrollGap, leftBotPadScroll, L.PaneX)
		}
		leftPane := m.Box(m.Props{
			Style: m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).HPct(100).Col().
				WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border),
			OnFocusCapture: func(*m.FocusEvent) { markFocusMoved() },
		},
			paneHeader(L, th, m.Text("Speech Engines & Voice", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()), refreshBtn("voice-refresh", "Refresh", reloadSpeech)),
			m.ScrollView(m.ScrollViewProps{
				ID:        "voice-left-scroll",
				Focusable: leftScrolls,
				Style:     m.NewStyle().WPct(100).Grow(1),
			}, m.VStack(leftNodes...).Gap(L.GapBlock).Style(leftPad)),
		)
		rightPane := m.Box(m.Props{
			Style:          m.NewStyle().Grow(1).MinW(0).Basis(m.Cells(0)).HPct(100).Col(),
			OnFocusCapture: func(*m.FocusEvent) { markFocusMoved() },
		},
			paneHeader(L, th, m.Text("Audio Devices", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()), refreshBtn("voice-dev-refresh", "Rescan", reloadDevices)),
			m.VStack(rightNodes...).Gap(L.CardY).Style(m.NewStyle().WPct(100).Grow(1).MinH(0).PadTRBL(1, 0, 1, 0)),
		)
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()},
			leftPane,
			rightPane,
			enginePickerModal,
			wakePhraseModal,
		)
	}

	combined := make([]m.Node, 0, len(leftNodes)+len(rightNodes)+1)
	combined = append(combined, leftNodes...)
	combined = append(combined, m.Divider())
	combined = append(combined, rightNodes...)
	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
		paneHeader(L, th, m.Text("Voice & Speech", m.NewStyle().FGColor(th.FGHighlightStrong).Bold().NoWrapText()), refreshBtn("voice-refresh-sm", "Refresh", reloadAll)),
		m.ScrollView(m.ScrollViewProps{
			ID:        "voice-narrow-scroll",
			Focusable: true,
			Style:     m.NewStyle().WPct(100).Grow(1),
		}, L.paneWrap(combined...)),
		enginePickerModal,
		wakePhraseModal,
	)
})
