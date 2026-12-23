package approvals

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Transport presents approval prompts to the user through an external channel instead of or alongside the session.
type Transport struct {
	// Name is the approvals.transport value selecting this transport.
	Name  string
	Title string
	About string
	// Present displays the request and returns the user's decision bound to that request.
	Present func(ctx context.Context, request Request) (Decision, error)
	// Settled notifies the transport when a pending request ends without a response from it, or nil if unused.
	Settled func(ctx context.Context, request Request, settlement Settlement)
}

// Settlement describes how a request ended when not answered by the transport.
type Settlement struct {
	// How is SettledElsewhere, SettledExpired, or SettledWithdrawn.
	How string
	// Choice and Where identify the external answer and its source, or remain empty if unanswered.
	Choice, Where string
}

// Settlement reasons for requests not answered by a transport.
const (
	SettledElsewhere = "elsewhere"
	SettledExpired   = "expired"
	SettledWithdrawn = "withdrawn"
)

type Registrant interface {
	Transports() []Transport
}

// Live is a Registrant with per-profile transports queried dynamically on each lookup.
type Live interface {
	Registrant
	Live(profile string) []Transport
}

type Registry struct {
	registrants []Registrant
	// host is the parent Approvals instance when nested, or nil on the top-level registry.
	host *Approvals
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Transports() []Transport {
	var transports []Transport
	for _, registrant := range r.registrants {
		transports = append(transports, registrant.Transports()...)
	}
	return transports
}

// Live returns the dynamic transports provided by live registrants for profile.
func (r *Registry) Live(profile string) []Transport {
	var transports []Transport
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			transports = append(transports, live.Live(profile)...)
		}
	}
	return transports
}

// Returns static transports followed by unique live transports for the config's active profile.
func (r *Registry) Of(cfg *config.Config) []Transport {
	transports := r.Transports()
	for _, transport := range r.Live(cfg.Profile()) {
		if transport.Name != approvalsconfig.Builtin && !slices.ContainsFunc(transports, func(t Transport) bool { return t.Name == transport.Name }) {
			transports = append(transports, transport)
		}
	}
	return transports
}

// Host returns the parent Approvals instance for a nested registry.
func (r *Registry) Host() *Approvals {
	return r.host
}

// Approvals evaluates command and action safety rules, manages session and persistent grants, and coordinates user approval prompts.
type Approvals struct {
	Registry
	config *config.Config
	// launch is true when ICEBATH_YOLO_MODE was set at startup, bypassing prompts for all sessions.
	launch bool
	// serving is true when running inside icebath server, blocking commands that would stop the server.
	serving atomic.Bool
	// slots bounds concurrent external transport prompt calls.
	slots chan struct{}

	mu       sync.Mutex
	sessions map[string]*session
	// denials tracks consecutive smart-approval denials per session, evicting the least recently updated past the cap.
	denials map[string]int
	order   []string
	// allow serializes modifications to the allowlist.
	allow sync.Mutex
	// risks returns the action kinds that can trigger tool prompts.
	risks func() []config.Option
	// observers are notified whenever pending prompts change for any session, keyed by registration ID.
	observers map[int]func(session string, prompts []Prompt)
	observed  int
	// modeChanged callbacks run whenever a session's approval mode changes.
	modeChanged []func(session string)
	// follows maps an inheriting session (via Inherit) to its parent session until it sets an explicit mode override.
	follows map[string]string
	// hooks receives approval request, response, and human-input events.
	hooks *hooks.Hooks
	// transportEnds records transport prompt outcomes by transport name, or nil.
	transportEnds atomic.Pointer[func(transport, outcome string)]
	// mines caches Suggest verdicts keyed by detector configuration.
	mines mines
	// leases tracks active background child leases per session, guarded by a.mu.
	leases map[string]map[*Lease]struct{}
	// guarding lists the procedures the server holds to any of capabilities, nil until the server hands it over (Routes)
	guarding atomic.Pointer[func(capabilities ...string) []string]
	// words answers the allowlist, suggestion and check words of /approvals, nil until the approvals service hands them over
	words atomic.Pointer[Words]
}

// WordsUsage is the usage of the words of /approvals that read or change the allowlist and check commands, after an optional @profile.
const WordsUsage = "list | kinds | allow <command|pattern|kind> | remove <entry> | change <old> <new> | " +
	"suggest [--days N] [--min N] [--limit N] [apply N,...] | test [--backend name] <command>"

// Words answers the words of /approvals that read or change the allowlist and check commands. The approvals service hands them over
// (Answering), and the /approvals command routes a line there when its first word is one of them.
type Words interface {
	// Answers reports whether line, the words after /approvals, starts with one of these words.
	Answers(line string) bool
	// Loosens reports whether line would loosen the approval rules: an allow, a change, or a suggest apply.
	Loosens(line string) bool
	// Run answers line for the profile of cfg, in session when the command was typed in one, and refuses a word that loosens the rules
	// to a sender the context holds back.
	Run(ctx context.Context, cfg *config.Config, session, line string) (string, error)
}

// Answering hands over the words of /approvals the approvals service answers.
func (a *Approvals) Answering(words Words) {
	a.words.Store(&words)
}

// Words returns the words of /approvals the approvals service answers, or nil before it hands them over.
func (a *Approvals) Words() Words {
	if words := a.words.Load(); words != nil {
		return *words
	}
	return nil
}

// session stores per-session approval grants, the mode override, and pending prompts.
type session struct {
	// approved stores session-scoped grant keys scoped by profile via grantKey.
	approved map[string]bool
	// Explicit per-session approval mode ("manual", "smart", or "off"), or "" when inheriting the profile mode. Off is what skipping
	// approvals (yolo) means for a session: there is no second field that could say otherwise.
	mode string
	// queue stores pending prompts in FIFO order.
	queue []*prompt
	// Bounded FIFO ring of recently settled prompt IDs mapped to their settlement reason so late ObserveSettle calls fire immediately.
	settled      map[string]string
	settledOrder []string
	// notify signals attached clients when the session prompt queue changes.
	notify func()
	// deliverable reports whether an attached client handles approval prompts, or nil when delivery is unrestricted.
	deliverable func() bool
	// rechecked increments on deliverable changes and undeliverable withdrawals to catch concurrent enqueue races.
	rechecked uint64
}

// Maximum recently settled prompt IDs retained per session for late settlement observers.
const maxSettledPrompts = 64

// noteSettled records reason for prompt id in s.settled, evicting the oldest entry past maxSettledPrompts. Caller must hold a.mu.
func (s *session) noteSettled(id, reason string) {
	if s == nil || id == "" {
		return
	}
	if s.settled == nil {
		s.settled = map[string]string{}
	}
	if _, exists := s.settled[id]; !exists {
		s.settledOrder = append(s.settledOrder, id)
		for len(s.settledOrder) > maxSettledPrompts {
			oldest := s.settledOrder[0]
			s.settledOrder = s.settledOrder[1:]
			delete(s.settled, oldest)
		}
	}
	s.settled[id] = reason
}

// Maximum number of sessions tracked for consecutive denial counts.
const maxDenialSessions = 256

// Maximum number of concurrent transport prompt presentations.
const maxTransports = 8

func New(cfg *config.Config, helpers *auxiliary.Auxiliary, points *hooks.Hooks) *Approvals {
	a := &Approvals{
		config:   cfg,
		launch:   config.Yes(os.Getenv("ICEBATH_YOLO_MODE")),
		slots:    make(chan struct{}, maxTransports),
		sessions: map[string]*session{},
		denials:  map[string]int{},
		hooks:    points,
	}
	a.Registry.host = a
	a.declare(cfg)
	helpers.Register(tasks{})
	return a
}

// declare registers approval settings and config write guards.
func (a *Approvals) declare(cfg *config.Config) {
	approvalsconfig.Register(cfg, func(values *config.Config) []config.Option {
		var options []config.Option
		for _, transport := range a.Of(values) {
			options = append(options, config.Option{Value: transport.Name, Title: transport.Title, About: transport.About})
		}
		return options
	})
	cfg.Guard(approvalsconfig.Allowlist, config.Guard{Write: a.writeAllowlist})
	cfg.Guard(approvalsconfig.Mode, config.Guard{Check: checkMode, Write: a.writeMode})
}

// Register adds a transport registrant. Nested registries are bound to this Approvals host.
func (a *Approvals) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// Serve marks this process as an active session server, blocking lifecycle commands that would stop it.
func (a *Approvals) Serve() {
	a.serving.Store(true)
}

// Transported registers a callback invoked with the transport name and outcome for each external transport request.
func (a *Approvals) Transported(told func(transport, outcome string)) {
	a.transportEnds.Store(&told)
}

// Outcomes lists valid outcome values reported to Transported callbacks.
var Outcomes = []string{"allowed", "denied", SettledElsewhere, SettledExpired, SettledWithdrawn, "timeout", "interrupted", "busy", "error",
	"invalid", "stale", "unavailable"}

// tellTransported invokes the Transported callback if registered.
func (a *Approvals) tellTransported(transport, outcome string) {
	if told := a.transportEnds.Load(); told != nil {
		(*told)(transport, outcome)
	}
}

// Auxiliary task definition for smart-approval evaluation.
type tasks struct{}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: approvalsconfig.Task, Title: "Smart approvals", About: "Model that checks commands for smart approvals", Order: 50,
		Timeout: 30, Critical: true}}
}

// session returns or initializes state for session id. Caller must lock a.mu.
func (a *Approvals) session(id string) *session {
	s := a.sessions[id]
	if s == nil {
		s = &session{approved: map[string]bool{}}
		a.sessions[id] = s
	}
	return s
}

// Yolo reports whether the mode session id holds for itself is the off mode, whether or not that mode governs the session: Skipping
// reports whether the session runs without asking.
func (a *Approvals) Yolo(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[id]
	return s != nil && s.mode == approvalsconfig.Off
}

// SessionMode returns the active per-session mode override ("manual", "smart", or "off") for id, or "" when inheriting the profile mode.
func (a *Approvals) SessionMode(id string) string {
	if id == "" {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[id]; s != nil {
		return s.mode
	}
	return ""
}

// EffectiveMode returns the approval mode governing session id ("manual", "smart", or "off"), honoring launch and per-session overrides.
// A mode the managed policy pins is the least any session asks: neither the launch setting nor a session's own mode asks less.
func (a *Approvals) EffectiveMode(cfg *config.Config, id string) string {
	mode := Mode(cfg)
	switch override := a.SessionMode(id); {
	case a.launch:
		mode = approvalsconfig.Off
	case override != "":
		mode = override
	}
	if pin, ok := pinned(cfg); ok && Asking(mode) < Asking(pin) {
		return pin
	}
	return mode
}

// pinned returns the mode the managed policy pins approvals.mode to in cfg, and whether it pins one.
func pinned(cfg *config.Config) (string, bool) {
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	if source, _ := cfg.Source(setting); source != config.FromManaged {
		return "", false
	}
	return Mode(cfg), true
}

// Pinned returns the mode the managed policy pins the profile of cfg to ("manual", "smart" or "off"), or "" when it pins none. No
// session's own mode and no launch setting has the agent ask less than a pinned mode.
func Pinned(cfg *config.Config) string {
	pin, _ := pinned(cfg)
	return pin
}

// belowPin reports whether mode asks less than the mode the managed policy pins in cfg, so it cannot govern a session there.
func belowPin(cfg *config.Config, mode string) bool {
	pin, ok := pinned(cfg)
	return ok && Asking(mode) < Asking(pin)
}

// pinRefusal says why a session of cfg cannot be given a mode that asks less than the pinned one.
func pinRefusal(cfg *config.Config) error {
	return errors.New(cfg.Pinner() + " pins Mode to " + ModeTitle(cfg, Pinned(cfg)) + ", so this session cannot ask less.")
}

// Launching reports whether ICEBATH_YOLO_MODE disables approvals for cfg: set at startup and not overridden by a stricter managed pin.
func (a *Approvals) Launching(cfg *config.Config) bool {
	return a.launch && !belowPin(cfg, approvalsconfig.Off)
}

// Own returns the mode session id has for itself as it counts under cfg ("manual", "smart" or "off"), or "" when it follows its
// profile's mode, which it also does while its own mode asks less than the mode the managed policy pins.
func (a *Approvals) Own(cfg *config.Config, id string) string {
	if mode := a.SessionMode(id); mode != "" && !belowPin(cfg, mode) {
		return mode
	}
	return ""
}

// Skipping reports whether session id of cfg runs without asking on its own account: by the launch setting or by its own off mode,
// and never while the managed policy pins a mode that asks more.
func (a *Approvals) Skipping(cfg *config.Config, id string) bool {
	return a.Launching(cfg) || a.Own(cfg, id) == approvalsconfig.Off
}

// SetYolo makes session id skip approvals (the off mode) or follow the profile's mode again, and notifies the OnMode hooks when that
// changes the session's mode.
func (a *Approvals) SetYolo(id string, on bool) {
	mode := ""
	if on {
		mode = approvalsconfig.Off
	}
	a.setMode(id, mode)
}

// setMode updates session id's explicit mode override, detaches it from any inherited parent, propagates the mode to dependent sessions,
// and triggers OnMode hooks for every affected session.
func (a *Approvals) setMode(id, mode string) {
	a.mu.Lock()
	delete(a.follows, id)
	changed := a.spread(id, mode, nil)
	hooks := a.modeChanged
	a.mu.Unlock()
	for _, session := range changed {
		for _, hook := range hooks {
			hook(session)
		}
	}
}

// spread applies mode to session id and all dependent sessions, appending every updated session ID to changed.
// Caller must hold a.mu.
func (a *Approvals) spread(id, mode string, changed []string) []string {
	s := a.session(id)
	if s.mode != mode {
		s.mode = mode
		changed = append(changed, id)
	}
	for follower, followed := range a.follows {
		// A session is listed once, so a ring of followers, which nothing makes, would end here too.
		if followed == id && !slices.Contains(changed, follower) && a.sessions[follower] != nil && a.sessions[follower].mode != mode {
			changed = a.spread(follower, mode, changed)
		}
	}
	return changed
}

// Inherit copies session parent's mode override (or profile default) to child and keeps child synchronized until child sets an explicit
// override, so subagents mirror their parent session even across mid-run mode changes. Fires OnMode hooks if child's mode changes.
func (a *Approvals) Inherit(child, parent string) {
	if child == "" || parent == "" || child == parent {
		return
	}
	a.mu.Lock()
	mode := ""
	if s := a.sessions[parent]; s != nil {
		mode = s.mode
	}
	if a.follows == nil {
		a.follows = map[string]string{}
	}
	a.follows[child] = parent
	changed := a.spread(child, mode, nil)
	hooks := a.modeChanged
	a.mu.Unlock()
	for _, session := range changed {
		for _, hook := range hooks {
			hook(session)
		}
	}
}

// OnMode registers a callback invoked whenever a session's approval mode changes via SetSessionMode, SetYolo, Skip, or session
// continuation. SessionMode returns the new mode.
func (a *Approvals) OnMode(fn func(session string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.modeChanged = append(a.modeChanged, fn)
}

// Restore applies a persisted approval mode ("manual", "smart", "off", or "" for profile default) to a loaded session and reports whether
// it was applied. Unknown modes and modes less strict than cfg's managed policy pin are cleared. If the session already received an
// explicit override before loading, that override stays and OnMode hooks run to update storage. Ignored under launch-wide skip mode.
func (a *Approvals) Restore(cfg *config.Config, id, mode string) bool {
	if a.Launching(cfg) || id == "" {
		return false
	}
	if mode != "" && (!moded(mode) || belowPin(cfg, mode)) {
		mode = ""
	}
	a.mu.Lock()
	s := a.sessions[id]
	switch {
	case s != nil && s.mode != "" && s.mode != mode:
		hooks := a.modeChanged
		a.mu.Unlock()
		for _, hook := range hooks {
			hook(id)
		}
		return false
	case mode == "" || s != nil && s.mode == mode:
		a.mu.Unlock()
		return false
	}
	a.session(id).mode = mode
	a.mu.Unlock()
	return true
}

// Asking ranks approval modes by strictness: off=0, smart=1, manual=2. Lowering the rank reduces protection. Unrecognized mode strings
// default to manual's rank, matching Mode.
func Asking(mode string) int {
	switch mode {
	case approvalsconfig.Off:
		return 0
	case approvalsconfig.Smart:
		return 1
	}
	return 2
}

// Mode returns the effective approval mode (manual, smart, or off). Boolean YAML values map false to off and true to manual, and unknown strings
// default to manual with a warning.
func Mode(cfg *config.Config) string {
	mode, known := modeOf(cfg.Get(approvalsconfig.Mode))
	if !known {
		log.Warn().Msgf("Unknown approvals.mode %q, defaulting to 'manual'. Valid values: manual, smart, off",
			cast.ToString(cfg.Written(approvalsconfig.Mode)))
	}
	return mode
}

// DefaultMode returns the default approval mode for an unconfigured profile (used by ResetMode), parsed identically to Mode.
func DefaultMode(cfg *config.Config) string {
	_, setting, _ := cfg.Setting(approvalsconfig.Mode)
	mode, _ := modeOf(setting.Default)
	return mode
}

// modeOf parses a configured mode value: case-insensitive mode names, false as off, and anything else as manual.
// known is false for non-empty unrecognized strings.
func modeOf(value any) (mode string, known bool) {
	switch value := value.(type) {
	case bool:
		if !value {
			return approvalsconfig.Off, true
		}
	case string:
		switch mode := strings.ToLower(strings.TrimSpace(value)); mode {
		case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
			return mode, true
		case "":
		default:
			return approvalsconfig.Manual, false
		}
	}
	return approvalsconfig.Manual, true
}

// Confirms reports whether destructive slash commands require user confirmation.
func Confirms(cfg *config.Config) bool {
	if value, set := cfg.LookupEnv(approvalsconfig.NoConfirmEnv); set {
		return !config.Yes(value)
	}
	return cfg.GetBool(approvalsconfig.DestructiveConfirm)
}

// Approval grant scopes used in verdict notes.
const (
	scopeAllowlist = "allowlist"
	scopePermanent = "permanent"
	scopeSession   = "session"
)

// scope returns the grant scope covering key ("permanent", "session", or ""). ScanIncomplete never receives a persistent or session grant.
func (a *Approvals) scope(cfg *config.Config, id, key string) string {
	if key == detect.ScanIncomplete {
		return ""
	}
	if a.permanent(cfg, key) {
		return scopePermanent
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[id]; s != nil && s.approved[grantKey(cfg.Profile(), key)] {
		return scopeSession
	}
	return ""
}

// approved reports whether key is covered by a session or allowlist grant.
func (a *Approvals) approved(cfg *config.Config, id, key string) bool {
	return a.scope(cfg, id, key) != ""
}

// permanent reports whether key appears in the allowlist. Always false for detect.ScanIncomplete.
func (a *Approvals) permanent(cfg *config.Config, key string) bool {
	return key != detect.ScanIncomplete &&
		slices.ContainsFunc(items(cfg, approvalsconfig.Allowlist), func(each config.Item) bool { return slices.Contains(uses(each), key) })
}

// grantKey scopes session approval keys by profile so grants do not leak across profile switches or subagents.
func grantKey(profile, key string) string {
	return profile + "\x00" + key
}

// remember records a Session or Always grant for keys.
func (a *Approvals) remember(cfg *config.Config, id, choice string, keys []string) error {
	if choice != Session && choice != Always {
		return nil
	}
	a.mu.Lock()
	s := a.session(id)
	for _, key := range keys {
		s.approved[grantKey(cfg.Profile(), key)] = true
	}
	a.mu.Unlock()
	if choice != Always {
		return nil
	}
	_, _, err := a.Allow(cfg, keys)
	return err
}

// deny increments and returns the consecutive smart-approval denial count for session id.
func (a *Approvals) deny(id string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.denials[id]++
	a.order = append(slices.DeleteFunc(a.order, func(key string) bool { return key == id }), id)
	for len(a.denials) > maxDenialSessions {
		delete(a.denials, a.order[0])
		a.order = a.order[1:]
	}
	return a.denials[id]
}

// reset clears the consecutive denial count for session id after an approval.
func (a *Approvals) reset(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.denials, id)
	a.order = slices.DeleteFunc(a.order, func(key string) bool { return key == id })
}

// breaker returns the circuit-breaker warning appended to refusals once consecutive denials reach the configured threshold.
func (a *Approvals) breaker(cfg *config.Config, id string) string {
	a.mu.Lock()
	count := a.denials[id]
	a.mu.Unlock()
	limit := cfg.GetInt(approvalsconfig.DenialBreaker)
	if limit <= 0 || count < limit {
		return ""
	}
	log.Warn().Str("session", id).Int("denials", count).Int("threshold", limit).Msg("Smart-approval circuit breaker tripped")
	return " CIRCUIT BREAKER: " + strconv.Itoa(count) + " consecutive commands were blocked by the security reviewer. STOP attempting variants of this " +
		"operation. Report the blocked operation to the user and either ask them to run it manually or use /approve."
}

// timeout returns the configured prompt timeout clamped to MaxWait, or the setting default if invalid.
func timeout(cfg *config.Config) time.Duration {
	if _, ok := config.Length(cfg.Get(approvalsconfig.Timeout), time.Second); !ok {
		_, setting, _ := cfg.Setting(approvalsconfig.Timeout)
		fallback, _ := setting.Default.(time.Duration)
		return fallback
	}
	limit := cfg.GetDuration(approvalsconfig.Timeout)
	if limit > approvalsconfig.MaxWait {
		log.Warn().Msgf("approvals.timeout=%v exceeds the platform-safe maximum, clamping to %s", cfg.Written(approvalsconfig.Timeout),
			window(approvalsconfig.MaxWait))
		return approvalsconfig.MaxWait
	}
	return limit
}

// window formats d truncated to seconds.
func window(d time.Duration) string {
	return strs.Span(max(d, 0).Truncate(time.Second))
}
