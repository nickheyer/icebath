package approvals

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	// yoloed callbacks run when per-session yolo mode changes.
	yoloed []func(session string)
	// hooks receives approval request, response, and human-input events.
	hooks *hooks.Hooks
	// transportEnds records transport prompt outcomes by transport name, or nil.
	transportEnds atomic.Pointer[func(transport, outcome string)]
	// mines caches Suggest verdicts keyed by detector configuration.
	mines mines
	// leases tracks active background child leases per session, guarded by a.mu.
	leases map[string]map[*Lease]struct{}
	// rule builds and caches the launch-flag policy regex on first use.
	rule atomic.Pointer[func() *regexp2.Regexp]
}

// session stores per-session approval grants, mode overrides, yolo state, and pending prompts.
type session struct {
	// approved stores session-scoped grant keys scoped by profile via grantKey.
	approved map[string]bool
	yolo     bool
	// Explicit per-session approval mode ("manual", "smart", or "off"), or "" when inheriting the profile mode.
	mode string
	// queue stores pending prompts in FIFO order.
	queue []*prompt
	// Bounded FIFO ring of recently settled prompt IDs mapped to their settlement reason so late ObserveSettle calls fire immediately.
	settled      map[string]string
	settledOrder []string
	// notify signals attached clients when the session prompt queue changes.
	notify func()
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

// Skips reports whether session id bypasses approval prompts via launch flag or session yolo mode.
func (a *Approvals) Skips(id string) bool {
	return a.launch || a.Yolo(id)
}

// Yolo reports whether per-session yolo mode is enabled for session id.
func (a *Approvals) Yolo(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[id]
	return s != nil && (s.yolo || s.mode == approvalsconfig.Off)
}

// SessionMode returns the active per-session mode override ("manual", "smart", or "off") for id, or "" when inheriting the profile mode.
func (a *Approvals) SessionMode(id string) string {
	if id == "" {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[id]
	if s == nil {
		return ""
	}
	if s.mode != "" {
		return s.mode
	}
	if s.yolo {
		return approvalsconfig.Off
	}
	return ""
}

// EffectiveMode returns the approval mode governing session id ("manual", "smart", or "off"), honoring launch and per-session overrides.
func (a *Approvals) EffectiveMode(cfg *config.Config, id string) string {
	if a.launch {
		return approvalsconfig.Off
	}
	if id != "" {
		a.mu.Lock()
		s := a.sessions[id]
		var override string
		if s != nil {
			switch {
			case s.yolo || s.mode == approvalsconfig.Off:
				override = approvalsconfig.Off
			case s.mode != "":
				override = s.mode
			}
		}
		a.mu.Unlock()
		if override != "" {
			return override
		}
	}
	return Mode(cfg)
}

// Launched reports whether ICEBATH_YOLO_MODE was enabled at startup.
func (a *Approvals) Launched() bool {
	return a.launch
}

// SetYolo enables or disables per-session yolo mode for id, clearing any per-session mode override when disabled, and notifies OnYolo hooks on changes.
func (a *Approvals) SetYolo(id string, on bool) {
	a.mu.Lock()
	s := a.session(id)
	changed := s.yolo != on
	s.yolo = on
	if on {
		s.mode = approvalsconfig.Off
	} else {
		s.mode = ""
	}
	hooks := a.yoloed
	a.mu.Unlock()
	if changed {
		for _, hook := range hooks {
			hook(id)
		}
	}
}

// OnYolo registers a callback invoked whenever per-session yolo mode changes.
func (a *Approvals) OnYolo(fn func(session string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.yoloed = append(a.yoloed, fn)
}

// Restore enables yolo mode for a session loaded with persisted=true, returning true if changed. Ignored under launch-level yolo.
func (a *Approvals) Restore(id string, persisted bool) bool {
	if !persisted || a.launch {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.session(id)
	if s.yolo {
		return false
	}
	s.yolo = true
	if s.mode == "" {
		s.mode = approvalsconfig.Off
	}
	return true
}

// Mode returns the effective approval mode (manual, smart, or off). Boolean YAML values map false to off and true to manual, and unknown strings
// default to manual with a warning.
func Mode(cfg *config.Config) string {
	switch value := cfg.Get(approvalsconfig.Mode).(type) {
	case bool:
		if !value {
			return approvalsconfig.Off
		}
	case string:
		switch mode := strings.ToLower(strings.TrimSpace(value)); mode {
		case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
			return mode
		case "":
		default:
			log.Warn().Msgf("Unknown approvals.mode %q, defaulting to 'manual'. Valid values: manual, smart, off",
				cast.ToString(cfg.Written(approvalsconfig.Mode)))
		}
	}
	return approvalsconfig.Manual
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
