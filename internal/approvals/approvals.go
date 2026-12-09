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

// Channel that shows approval prompts to the user, such as an app on their phone or a company's approval system: in place of the session, or
// beside it as the profile asks, the first answer taken
type Transport struct {
	// Value of approvals.transport that picks it
	Name  string
	Title string
	About string
	// Shows the request and gives the user's answer, which must be bound to the request and be one of its choices
	Present func(ctx context.Context, request Request) (Decision, error)
	// Tells the transport what became of a request it showed and did not answer, so it takes back what it showed. nil for one with nothing
	// to take back
	Settled func(ctx context.Context, request Request, settlement Settlement)
}

// What became of a request a transport showed and did not answer
type Settlement struct {
	// SettledElsewhere, SettledExpired or SettledWithdrawn
	How string
	// Answer given elsewhere, and where, such as in the session. Empty for a request nobody answered
	Choice, Where string
}

// Ways a request a transport did not answer ends: answered elsewhere first, out of time, or withdrawn as the turn stopped
const (
	SettledElsewhere = "elsewhere"
	SettledExpired   = "expired"
	SettledWithdrawn = "withdrawn"
)

type Registrant interface {
	Transports() []Transport
}

// Registrant whose transports come and go as it runs, such as those the extensions of a profile bring: its Transports has none, and the
// transports it brings a profile are listed again on every read, which reads no setting and starts nothing
type Live interface {
	Registrant
	Live(profile string) []Transport
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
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

// Transports the live registrants bring the profile now, those of the registries nested in this one among them
func (r *Registry) Live(profile string) []Transport {
	var transports []Transport
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			transports = append(transports, live.Live(profile)...)
		}
	}
	return transports
}

// Transports fixed once they are registered, then those the live registrants bring the profile of the settings now, one of a name a fixed
// one or the session has left out
func (r *Registry) Of(cfg *config.Config) []Transport {
	transports := r.Transports()
	for _, transport := range r.Live(cfg.Profile()) {
		if transport.Name != approvalsconfig.Builtin && !slices.ContainsFunc(transports, func(t Transport) bool { return t.Name == transport.Name }) {
			transports = append(transports, transport)
		}
	}
	return transports
}

// Host the registry is nested in, through which plugins reach the approvals and the command guards
func (r *Registry) Host() *Approvals {
	return r.host
}

// What decides whether the agent's risky commands and actions go ahead: the rules, the modes, the answers remembered for each session and
// for good, and the prompts waiting for the user
type Approvals struct {
	Registry
	config *config.Config
	// Every session runs without asking, as ICEBATH_YOLO_MODE said when icebath started, so nothing run later can turn it on
	launch bool
	// This process serves sessions as icebath server, where commands that would stop it are refused
	serving atomic.Bool
	// Transports presenting a prompt now, at most so many
	slots chan struct{}

	mu       sync.Mutex
	sessions map[string]*session
	// Smart approval denials in a row by session, the least recent dropped past the cap
	denials map[string]int
	order   []string
	// Writes of the allowlist, one at a time
	allow sync.Mutex
	// Kinds of risky action the tools ask about, which the allowlist may hold by name
	risks func() []config.Option
	// Told of every change of the prompts of any session, by the key Observe gave them
	observers map[int]func(session string, prompts []Prompt)
	observed  int
	// Told when yolo turns on or off for a session, such as a driver whose permissions follow it
	yoloed []func(session string)
	// Hook points that hear of each approval asked and answered and of each wait for the user
	hooks *hooks.Hooks
	// Told what came of each request put through a transport, by the transport's name, such as what measures the approvals. nil for none
	transportEnds atomic.Pointer[func(transport, outcome string)]
	// Verdicts Suggest gave the commands it read, by the reader that judged them, so a command read again is not judged again
	mines mines
	// Leases the background children hold on the prompts of each session, by session; a.mu guards them
	leases map[string]map[*Lease]struct{}
	// The approval policy rule over the launch flags the hand-over gave, built once on first use; nil before the hand-over
	rule atomic.Pointer[func() *regexp2.Regexp]
}

// What one session's approvals keep
type session struct {
	// Keys allowed for the rest of the session, each under the profile that allowed it, as grantKey spells it
	approved map[string]bool
	yolo     bool
	// Prompts waiting for an answer, oldest first
	queue []*prompt
	// Tells the windows of the session that its prompts changed, nil while nothing listens
	notify func()
}

// Sessions whose denials are counted at once
const maxDenialSessions = 256

// Transports presenting prompts at once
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

// Declares the settings of the approvals and guards those the approvals write themselves: the allowlist and Mode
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

// Adds a registrant. A registry nested in the host reaches it through Host
func (a *Approvals) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// Marks this process as the server that hosts sessions, where commands that would stop it are refused
func (a *Approvals) Serve() {
	a.serving.Store(true)
}

// Has told hear what came of each request put through a transport: the transport's name, and the outcome, the answer given or why there
// was none, one of the Outcomes
func (a *Approvals) Transported(told func(transport, outcome string)) {
	a.transportEnds.Store(&told)
}

// What came of requests put through a transport, as Transported tells them: answered allowing, answered denying, or why no answer counted
var Outcomes = []string{"allowed", "denied", SettledElsewhere, SettledExpired, SettledWithdrawn, "timeout", "interrupted", "busy", "error",
	"invalid", "stale", "unavailable"}

// Tells what measures the approvals what came of a request put through the transport
func (a *Approvals) tellTransported(transport, outcome string) {
	if told := a.transportEnds.Load(); told != nil {
		(*told)(transport, outcome)
	}
}

// Helper task the smart reviewer runs on
type tasks struct{}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: approvalsconfig.Task, Title: "Smart approvals", About: "The model that checks commands for smart approvals", Order: 50,
		Timeout: 30, Critical: true}}
}

// State of the session, made on first use; a.mu held
func (a *Approvals) session(id string) *session {
	s := a.sessions[id]
	if s == nil {
		s = &session{approved: map[string]bool{}}
		a.sessions[id] = s
	}
	return s
}

// Whether the session runs without asking, from the launch or for the session: the one answer every page, command and status line reads
func (a *Approvals) Skips(id string) bool {
	return a.launch || a.Yolo(id)
}

// Whether yolo was turned on for the session
func (a *Approvals) Yolo(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id] != nil && a.sessions[id].yolo
}

// Whether every session runs without asking since icebath started with yolo on
func (a *Approvals) Launched() bool {
	return a.launch
}

// Turns asking off or on for the session, telling what follows it when that changed it
func (a *Approvals) SetYolo(id string, on bool) {
	a.mu.Lock()
	s := a.session(id)
	changed := s.yolo != on
	s.yolo = on
	hooks := a.yoloed
	a.mu.Unlock()
	if changed {
		for _, hook := range hooks {
			hook(id)
		}
	}
}

// Has fn told of each session whose yolo turns on or off, such as a driver that runs with wider permissions under it and must be made
// again
func (a *Approvals) OnYolo(fn func(session string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.yoloed = append(a.yoloed, fn)
}

// Turns asking off for a session whose record kept it off, true when this call did. A launch in yolo leaves it alone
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
	return true
}

// Mode the profile's approvals run in: manual, smart or off. A YAML false reads as off and a YAML true as manual. Text that names no mode,
// the words false and true among it, reads as manual, which the log says naming the mode as it is written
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
			log.Warn().Msgf("Unknown approvals.mode %q, so 'manual' is used. Valid values: manual, smart, off",
				cast.ToString(cfg.Written(approvalsconfig.Mode)))
		}
	}
	return approvalsconfig.Manual
}

// Whether slash commands that delete or reset things ask first. ICEBATH_TUI_NO_CONFIRM set to true says they don't, whatever the setting
func Confirms(cfg *config.Config) bool {
	if value, set := cfg.LookupEnv(approvalsconfig.NoConfirmEnv); set {
		return !config.Yes(value)
	}
	return cfg.GetBool(approvalsconfig.DestructiveConfirm)
}

// Where an earlier answer that covers a finding is kept: an entry of the allowlist that lets the whole command through, an always answer
// the allowlist holds, or an answer given earlier in the session
const (
	scopeAllowlist = "allowlist"
	scopePermanent = "permanent"
	scopeSession   = "session"
)

// Where the key is allowed, from one read of the allowlist and then of the session's answers: permanent when the allowlist holds it, as
// each entry reads for use, session when the session allowed it under the profile of the settings, empty when neither. The finding of a
// command too complex to read to the end is never allowed by either, so only a person decides it, one run at a time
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

// Whether the key is allowed for the session or always
func (a *Approvals) approved(cfg *config.Config, id, key string) bool {
	return a.scope(cfg, id, key) != ""
}

// Whether the allowlist holds the key, each entry read as it reads for use. Never for the finding of a command too complex to read to the end
func (a *Approvals) permanent(cfg *config.Config, key string) bool {
	return key != detect.ScanIncomplete &&
		slices.ContainsFunc(items(cfg, approvalsconfig.Allowlist), func(each config.Item) bool { return slices.Contains(uses(each), key) })
}

// How an answer for the rest of a session is kept: under the profile that gave it as well as its key, so an answer given under one profile
// never covers the same session running under another, such as a subagent of another profile
func grantKey(profile, key string) string {
	return profile + "\x00" + key
}

// Records an answer that lasts: session allows the keys for the rest of the session under the profile of the settings, always also adds
// them to the allowlist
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

// Counts one more smart denial in a row for the session, giving the count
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

// Clears the session's denials after something was approved
func (a *Approvals) reset(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.denials, id)
	a.order = slices.DeleteFunc(a.order, func(key string) bool { return key == id })
}

// Hard stop the agent reads once the session's denials reached the limit, empty before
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

// How long a prompt waits: the Timeout setting, its default where it spells no length, and never longer than every platform can wait,
// which the log says when a hand-written value asks for more
func timeout(cfg *config.Config) time.Duration {
	if _, ok := config.Length(cfg.Get(approvalsconfig.Timeout), time.Second); !ok {
		_, setting, _ := cfg.Setting(approvalsconfig.Timeout)
		fallback, _ := setting.Default.(time.Duration)
		return fallback
	}
	limit := cfg.GetDuration(approvalsconfig.Timeout)
	if limit > approvalsconfig.MaxWait {
		log.Warn().Msgf("approvals.timeout=%v exceeds the platform-safe maximum; clamping to %s", cfg.Written(approvalsconfig.Timeout),
			window(approvalsconfig.MaxWait))
		return approvalsconfig.MaxWait
	}
	return limit
}

// Wait spelled in the largest unit it is a whole number of
func window(d time.Duration) string {
	return strs.Span(max(d, 0).Truncate(time.Second))
}
