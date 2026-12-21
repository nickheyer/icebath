package tools

import (
	"context"
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Name is the computer_use tool identifier.
const Name = "computer_use"

//go:embed schema.json
var schemaJSON []byte

// Decoded JSON schema exposed to function-calling models, decoded on first use.
var schema = sync.OnceValue(func() map[string]any {
	var s map[string]any
	if err := json.Unmarshal(schemaJSON, &s); err != nil {
		panic("computer_use schema: " + err.Error())
	}
	delete(s, "name")
	return s
})

type registrant struct {
	driver    *cua.Driver
	catalog   *drivers.Catalog
	approvals *approvals.Approvals

	mu sync.Mutex
	// Active backends keyed by profile, session, and device.
	held map[slot]*held
	// Sessions already warned about yolo mode escalating driver permissions.
	warned map[string]bool
	// Most recent screenshot digest per profile, session, and device to omit duplicate captures.
	shots map[slot]*shot
}

// slot identifies one session's backend. Two profiles sharing a session ID never share a driver, and each user computer a session
// reaches gets its own.
type slot struct {
	profile string
	session string
	// Device environment key for a backend on the user's computer, empty for this computer.
	device string
}

type held struct {
	backend drivers.Backend
	call    sync.Mutex
	// Driver name, permission mode, and display the backend was started with; a change replaces the backend.
	driver  string
	mode    string
	display string
}

// shot tracks the last screenshot shown to a session and consecutive omitted duplicates.
type shot struct {
	digest string
	target [2]string
	streak int
}

// Maximum consecutive unchanged screenshots omitted before sending an image again.
const omittedMax = 2

func Register(registry *tools.Registry, stores *sessions.Registry, driver *cua.Driver, catalog *drivers.Catalog, checks *approvals.Approvals) {
	r := &registrant{driver: driver, catalog: catalog, approvals: checks, held: map[slot]*held{}, warned: map[string]bool{}, shots: map[slot]*shot{}}
	registry.Register(r)
	stores.OnRelease(func(_ context.Context, session string) { r.release(session) })
	checks.OnMode(r.release)
}

// risks returns approval risk keys for all destructive actions across background and foreground modes.
func risks() []string {
	var out []string
	for _, action := range append(slices.Sorted(func(yield func(string) bool) {
		for name, spec := range actions() {
			if spec.destructive && !yield(name) {
				return
			}
		}
	}), "bring_to_front") {
		out = append(out, "cua:"+action+":background", "cua:"+action+":foreground")
	}
	return out
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:    Name,
		Toolset: "computer_use",
		Title:   "Computer",
		About:   "See a screen and use its mouse and keyboard",
		Group:   "Computer use",
		Subject: "action",
		Shown:   shownTyped,
		Risks:   risks(),
		Schema:  schema(),
		Handler: r.handle,
		Check:   r.available,
		// A driver that starts answering mid-session, here or on the user's computer, brings the tool with it.
		Joins:  true,
		Lacks:  r.lacks,
		Effect: tools.MayChange,
		// Desktop control is independent of code editing.
		Unfocused: true,
		Search:    tools.Rare,
		Live:      true,
		// The user's own computer can be driven when its app found a driver there, and alone when this machine has none.
		Device: &tools.DeviceUse{Screen: true, Describe: describeScreen},
		// Destructive actions wait for the user to approve them, so the handler reports when the action starts.
		Starts: true,
		// Input on this machine's desktop can drive any program, an editor saving project files or a shell among them.
		Shell: acting,
	}}
}

// acting reports the desktop action a computer_use call performs when it can change something: input, and bringing an app forward.
// Capturing the screen, waiting and listing change nothing.
func acting(call *tools.Call) (string, string, bool) {
	action := strings.ToLower(strings.TrimSpace(text(call.Args, "action", "")))
	if s, ok := actions()[action]; ok && (s.input || s.destructive) {
		return action, "", true
	}
	return "", "", false
}

// describeScreen is the consent card for one action on the user's own screen, with every argument in the detail.
func describeScreen(args map[string]any) (string, string) {
	return "Use your screen: " + text(args, "action", ""), tools.JSON(args)
}

// available reports whether the selected driver can run, without starting or waiting for an extension. A driver that is not known
// stays available so the call starts the profile's extensions and explains why when it is still missing.
func (r *registrant) available(env *tools.Env) bool {
	d, known := r.catalog.Known(env.Config)
	if !known {
		return true
	}
	return d.Available(context.Background(), env.Config)
}

// mode returns the effective cua-driver permission mode, escalating to unrestricted when approvals are bypassed.
func (r *registrant) mode(cfg *config.Config, session string) string {
	configured := cuconfig.Standard
	if strings.ToLower(strings.TrimSpace(cfg.GetString(cuconfig.PermissionMode))) == cuconfig.Bounded {
		configured = cuconfig.Bounded
	}
	// A mode the managed policy pins keeps a session asking whatever its own mode or the launch setting says.
	if !r.approvals.Skipping(cfg, session) {
		return configured
	}
	r.mu.Lock()
	warn := !r.warned[session]
	r.warned[session] = true
	r.mu.Unlock()
	if warn {
		log.Warn().Msgf("computer_use: approval bypass (--yolo / -z) escalated the cua-driver permission mode from the configured '%s' "+
			"to 'unrestricted' for this session. Runtime approval prompts are disabled and the driver's residual ceilings no longer "+
			"apply. Drop the bypass flag to keep '%s', or declare a version-3 computer_use.capability_manifest to keep a ceiling on "+
			"bypassed runs.", configured, configured)
	}
	return cuconfig.Unrestricted
}

// backend returns the session's locked backend, creating or recreating it when the driver, mode, or display changed. A non-nil dev
// selects the user's own computer. A new backend starts with its entry already recorded and locked, so other calls for the slot wait
// on that entry instead of starting a second backend, while other sessions never wait on a slow start.
func (r *registrant) backend(ctx context.Context, cfg *config.Config, session string, dev *device) (*held, error) {
	at := slot{profile: cfg.Profile(), session: session}
	if dev != nil {
		at.device = dev.key
	}
	for {
		name, mode, display := cuconfig.Cua, r.mode(cfg, session), ""
		var chosen drivers.Driver
		if dev == nil {
			var err error
			if chosen, err = r.catalog.Active(cfg); err != nil {
				return nil, err
			}
			name, display = chosen.Name, r.driver.Display(cfg)
		}
		r.mu.Lock()
		h := r.held[at]
		switch {
		case h == nil:
			h = &held{driver: name, mode: mode, display: display}
			h.call.Lock()
			r.held[at] = h
			r.mu.Unlock()
			backend, err := r.open(cfg, session, mode, chosen, dev)
			if err == nil {
				err = backend.Start(ctx)
			}
			if err != nil {
				r.mu.Lock()
				if r.held[at] == h {
					delete(r.held, at)
				}
				r.mu.Unlock()
				h.call.Unlock()
				return nil, err
			}
			h.backend = backend
		case h.driver != name || h.mode != mode || h.display != display:
			delete(r.held, at)
			r.mu.Unlock()
			stop(h, "computer_use backend replacement failed for session "+session)
			continue
		default:
			r.mu.Unlock()
			h.call.Lock()
		}
		// A release, or a mode or display change, may have retired the backend while this call waited for it.
		mode = r.mode(cfg, session)
		if dev == nil {
			display = r.driver.Display(cfg)
		}
		r.mu.Lock()
		current := r.held[at] == h && h.backend != nil && h.mode == mode && (dev != nil || h.display == display)
		r.mu.Unlock()
		if current {
			if b, ok := h.backend.(*cua.Backend); ok && dev != nil {
				b.Through(dev.shell)
			}
			return h, nil
		}
		h.call.Unlock()
	}
}

// open creates an unstarted backend from the selected driver, or for the cua-driver on the user's computer when dev is set.
func (r *registrant) open(cfg *config.Config, session, mode string, chosen drivers.Driver, dev *device) (drivers.Backend, error) {
	if dev != nil {
		return r.driver.Device(cfg, dev.shell, dev.temp, dev.windows, mode)
	}
	return chosen.Open(cfg, session, mode)
}

// stop waits for any in-flight call or start on h and shuts down its backend, if it started.
func stop(h *held, what string) {
	h.call.Lock()
	defer h.call.Unlock()
	if h.backend == nil {
		return
	}
	if err := h.backend.Stop(); err != nil {
		log.Debug().Msgf("%s: %v", what, err)
	}
}

// release tears down every backend of a session, including those on the user's computer, when the session closes or yolo mode
// changes.
func (r *registrant) release(session string) {
	var stale []*held
	r.mu.Lock()
	for at, h := range r.held {
		if at.session == session {
			stale = append(stale, h)
			delete(r.held, at)
		}
	}
	for at := range r.shots {
		if at.session == session {
			delete(r.shots, at)
		}
	}
	if !r.approvals.Yolo(session) {
		delete(r.warned, session)
	}
	r.mu.Unlock()
	for _, h := range stale {
		stop(h, "computer_use backend release failed for session "+session)
	}
}

// Close stops all active driver backends on shutdown.
func (r *registrant) Close() error {
	r.mu.Lock()
	all := r.held
	r.held, r.warned, r.shots = map[slot]*held{}, map[string]bool{}, map[slot]*shot{}
	r.mu.Unlock()
	for _, h := range all {
		stop(h, "cua-driver teardown at exit failed")
	}
	return nil
}

// Compacted clears the cached screenshot state for session across every device after context compaction, since the summary may have
// dropped the frame an unchanged note would point at.
func (r *registrant) Compacted(cfg *config.Config, session string) {
	profile := cfg.Profile()
	r.mu.Lock()
	defer r.mu.Unlock()
	for at := range r.shots {
		if at.profile == profile && at.session == session {
			delete(r.shots, at)
		}
	}
}

// unchanged reports whether digest repeats the previous capture for the same device and target within the omission streak limit.
func (r *registrant) unchanged(cfg *config.Config, session, device, digest string, target [2]string) bool {
	at := slot{profile: cfg.Profile(), session: session, device: device}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.shots[at]; s != nil && s.digest == digest && s.target == target && s.streak < omittedMax {
		s.streak++
		return true
	}
	r.shots[at] = &shot{digest: digest, target: target}
	return false
}

// lacks returns a human-readable reason why computer_use is unavailable.
func (r *registrant) lacks(env *tools.Env) string {
	if d, known := r.catalog.Known(env.Config); known && !d.Builtin() {
		return "The " + d.Title + " computer use driver from the " + d.From + " extension cannot run right now."
	}
	if !cua.Supported() {
		return "Computer use is not supported on this platform."
	}
	return "cua-driver is not installed."
}

// Groups registers the Computer use settings group.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{
		Title:    "Computer use",
		Sections: []string{cuconfig.Key},
		Order:    70,
		Link: &tools.GroupLink{
			ConfigSection: cuconfig.Key,
			Label:         "Computer use",
			Guidance:      "Manage computer use settings in /computer.",
			SlashCommand:  "computer",
		},
	}}
}
