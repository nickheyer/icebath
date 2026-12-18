package drivers

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	computerusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// kind identifies the Driver extension registration, read from the message descriptor on first use.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&computerusev1.Driver{}) })

// Grant key and user-facing trust description for computer use driver extensions.
const (
	grant = "computer_use"
	trust = "Controls the screen for the agent, seeing everything shown on it and sending mouse and keyboard input to any app."
)

// Time limits for opening a session or running health checks, and for one capture or action.
const (
	openLimit   = 2 * time.Minute
	actionLimit = time.Minute
	quickLimit  = 15 * time.Second
)

// faults rejects Driver registrations whose name cannot be stored as the Driver setting.
func faults(spec proto.Message) []string {
	d, ok := spec.(*computerusev1.Driver)
	if !ok {
		return nil
	}
	name := strings.TrimSpace(d.GetName())
	switch {
	case name == "":
	case !config.Named(strings.ToLower(name)):
		return []string{fmt.Sprintf("Computer use driver name %q may only use lowercase letters, digits, dashes, and underscores.", name)}
	case strings.EqualFold(name, cuconfig.Cua):
		return []string{fmt.Sprintf("Computer use driver name %q is reserved for the built-in cua-driver.", name)}
	}
	return nil
}

// extension builds the Driver for a registration of extension e.
func (c *Catalog) extension(e *extensions.Extension, key, name string, spec *computerusev1.Driver) Driver {
	at := site{host: c.host, extension: e.Name, title: e.Title(), key: key}
	needs, title := spec.GetNeeds(), cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	d := Driver{Name: name, Title: title, Extension: e.Name, From: e.Title(),
		About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "From the "+e.Title()+" extension"),
		Available: func(ctx context.Context, cfg *config.Config) bool {
			if extensions.Unset(cfg, needs) != "" || at.held(cfg) != nil {
				return false
			}
			if !spec.GetChecks() {
				return true
			}
			guest, running := at.running(cfg)
			if !running {
				return true
			}
			var ready computerusev1.DriverReady
			if err := guest.Ask(ctx, kind(), key, &computerusev1.DriverCheck{}, &ready, quickLimit); err != nil {
				return false
			}
			return ready.GetOk()
		},
		Open: func(cfg *config.Config, session, mode string) (Backend, error) {
			if unset := extensions.Unset(cfg, needs); unset != "" {
				return nil, fmt.Errorf("The %s computer use driver from the %s extension needs %s to be set. Set it on the extension's page in "+
					"/extensions.", title, e.Title(), unset)
			}
			return &remote{site: at, config: cfg, session: session, mode: mode}, nil
		}}
	if spec.GetDoctor() {
		d.Doctor = func(ctx context.Context, cfg *config.Config, say cua.Say, out io.Writer, include, skip []string, asJSON bool) (int, error) {
			var report computerusev1.DriverReport
			if err := at.call(ctx, cfg, &computerusev1.DriverDoctor{Include: include, Skip: skip, Json: asJSON}, &report, openLimit); err != nil {
				say(fmt.Sprintf("The %s driver could not run its health checks: %v", d.Title, err), cua.Bad)
				return 2, nil
			}
			for _, line := range report.GetLines() {
				say(line.GetText(), toneOf(line.GetTone()))
			}
			if text := report.GetOut(); text != "" {
				fmt.Fprint(out, text)
			}
			return int(report.GetExitCode()), nil
		}
	}
	return d
}

// toneOf returns the display tone of a driver report line.
func toneOf(tone computerusev1.Tone) cua.Tone {
	switch tone {
	case computerusev1.Tone_TONE_STEP:
		return cua.Step
	case computerusev1.Tone_TONE_GOOD:
		return cua.Good
	case computerusev1.Tone_TONE_WARN:
		return cua.Warn
	case computerusev1.Tone_TONE_BAD:
		return cua.Bad
	case computerusev1.Tone_TONE_DIM:
		return cua.Dim
	}
	return cua.Plain
}

// site locates one driver registration of an extension.
type site struct {
	host      *extensions.Extensions
	extension string
	title     string
	key       string
}

// held returns why the extension is held back after repeated crashes, or nil.
func (s site) held(cfg *config.Config) error {
	for _, guest := range s.host.Known(cfg.Profile()) {
		if guest.Extension().Name == s.extension {
			return guest.Held()
		}
	}
	return nil
}

// running returns the extension's guest when it is already running.
func (s site) running(cfg *config.Config) (*extensions.Guest, bool) {
	for _, guest := range s.host.Known(cfg.Profile()) {
		if guest.Extension().Name == s.extension && guest.Running() {
			return guest, true
		}
	}
	return nil, false
}

// call sends request to the driver registration, starting the extension when needed.
func (s site) call(ctx context.Context, cfg *config.Config, request, result proto.Message, limit time.Duration) error {
	guest, err := s.host.Up(cfg, s.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), s.key, request, result, limit)
}

// remote is a Backend whose driver runs in an extension.
type remote struct {
	site
	config  *config.Config
	session string
	mode    string

	mu     sync.Mutex
	handle string
	app    string
	pid    *int
	window *int
}

// Start opens the driver session. The capability file goes with every mode above standard: Bounded is limited to it, and an
// unrestricted session keeps it as a ceiling when one is configured.
func (r *remote) Start(ctx context.Context) error {
	open := &computerusev1.DriverOpen{Session: r.session, Mode: r.mode}
	if r.mode != cuconfig.Standard {
		open.Manifest = r.config.GetPath(cuconfig.CapabilityManifest)
	}
	var opened computerusev1.DriverOpened
	if err := r.call(ctx, r.config, open, &opened, openLimit); err != nil {
		return fmt.Errorf("extension %s could not open a computer use session: %w", r.title, err)
	}
	if opened.GetHandle() == "" {
		return fmt.Errorf("extension %s did not return a computer use session handle", r.title)
	}
	r.mu.Lock()
	r.handle = opened.GetHandle()
	r.mu.Unlock()
	return nil
}

// Stop closes the driver session. An extension that is no longer running took its sessions with it, so it is not started again
// just to close one.
func (r *remote) Stop() error {
	r.mu.Lock()
	handle := r.handle
	r.handle, r.app, r.pid, r.window = "", "", nil, nil
	r.mu.Unlock()
	guest, running := r.running(r.config)
	if handle == "" || !running {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), quickLimit)
	defer cancel()
	var closed computerusev1.DriverClosed
	if err := guest.Ask(ctx, kind(), r.key, &computerusev1.DriverClose{Handle: handle}, &closed, quickLimit); err != nil && !stale(err) {
		return fmt.Errorf("extension %s could not close its computer use session: %w", r.title, err)
	}
	return nil
}

// stale reports whether err is the extension saying it does not know the request's session handle, as after it restarted.
func stale(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNKNOWN
}

// errRestarted reports that the driver session was opened again, so the target of the previous capture is gone.
var errRestarted = errors.New("the computer use driver restarted and lost the previous capture, so the action did not run. " +
	"Call capture again, then retry")

// ask sends the request built for the session handle. When the extension no longer knows the handle, the session is opened again
// with its target cleared, and the request is retried once if again is set; a request that depends on the previous capture's
// target returns errRestarted instead.
func (r *remote) ask(ctx context.Context, made func(handle string) proto.Message, result proto.Message, limit time.Duration, again bool) error {
	handle := r.current()
	err := r.call(ctx, r.config, made(handle), result, limit)
	if !stale(err) {
		return err
	}
	r.mu.Lock()
	if r.handle == handle {
		r.handle, r.app, r.pid, r.window = "", "", nil, nil
	}
	r.mu.Unlock()
	if err := r.Start(ctx); err != nil {
		return err
	}
	if !again {
		return errRestarted
	}
	return r.call(ctx, r.config, made(r.current()), result, limit)
}

// current returns the session handle.
func (r *remote) current() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handle
}

func (r *remote) App() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.app
}

func (r *remote) Target() (pid, window *int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pid, r.window
}

// retarget records the target the driver reported.
func (r *remote) retarget(t *computerusev1.DriverTarget) {
	if t == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.app, r.pid, r.window = t.GetApp(), positive(t.GetPid()), positive(t.GetWindowId())
}

// positive returns a pointer to n when it is a real identifier.
func positive(n int64) *int {
	if n <= 0 {
		return nil
	}
	v := int(n)
	return &v
}

// deref returns *p as an int64, or 0 when p is nil.
func deref(p *int) int64 {
	if p == nil {
		return 0
	}
	return int64(*p)
}

// small converts an optional int to an optional int32.
func small(p *int) *int32 {
	if p == nil {
		return nil
	}
	v := int32(*p)
	return &v
}

// Capture asks the driver for a capture. An exact target needs both a positive pid and window ID, and an invalid one is refused here
// with the target cleared, as the built-in driver does.
func (r *remote) Capture(ctx context.Context, mode, app string, pid, window *int) (*cua.Capture, error) {
	if pid != nil || window != nil {
		problem := ""
		switch {
		case pid == nil || window == nil:
			problem = "<capture targeting requires both pid and window_id>"
		case *pid <= 0 || *window <= 0:
			problem = "<capture targeting requires positive integer pid and window_id>"
		}
		if problem != "" {
			r.retarget(&computerusev1.DriverTarget{})
			return &cua.Capture{Mode: mode, Title: problem, Elements: []cua.Element{}}, nil
		}
	}
	var screen computerusev1.DriverScreen
	request := func(handle string) proto.Message {
		return &computerusev1.DriverCapture{Handle: handle, Mode: mode, App: app, Pid: deref(pid), WindowId: deref(window)}
	}
	if err := r.ask(ctx, request, &screen, actionLimit, true); err != nil {
		return nil, fmt.Errorf("extension %s could not capture the screen: %w", r.title, err)
	}
	r.retarget(screen.GetTarget())
	c := &cua.Capture{Mode: cmp.Or(screen.GetMode(), mode), Width: int(screen.GetWidth()), Height: int(screen.GetHeight()), Mime: screen.GetMime(),
		App: screen.GetApp(), Title: screen.GetWindowTitle(), Note: screen.GetNote(), AXMax: int(screen.GetMaxElements()), Elements: []cua.Element{}}
	if image := screen.GetImage(); len(image) > 0 {
		c.Image, c.Bytes = base64.StdEncoding.EncodeToString(image), len(image)
	}
	for _, e := range screen.GetElements() {
		c.Elements = append(c.Elements, cua.Element{Index: int(e.GetIndex()), Role: e.GetRole(), Label: e.GetLabel(), App: e.GetApp(),
			Bounds: [4]int{int(e.GetX()), int(e.GetY()), int(e.GetWidth()), int(e.GetHeight())}, PID: int(e.GetPid()), WindowID: int(e.GetWindowId())})
	}
	return c, nil
}

// act runs one action and converts the driver's outcome. Actions that do not depend on the previous capture's target (focus_app sets
// its own, wait has none) are retried on a reopened session; the others refuse with code driver_restarted.
func (r *remote) act(ctx context.Context, act *computerusev1.DriverAct, limit time.Duration) *cua.Action {
	var outcome computerusev1.DriverOutcome
	request := func(handle string) proto.Message {
		act.Handle = handle
		return act
	}
	again := act.GetAction() == "focus_app" || act.GetAction() == "wait"
	if err := r.ask(ctx, request, &outcome, limit, again); err != nil {
		a := &cua.Action{Action: act.GetAction(), Message: fmt.Sprintf("extension %s could not run %s: %v", r.title, act.GetAction(), err),
			Meta: map[string]any{}}
		if errors.Is(err, errRestarted) {
			code := "driver_restarted"
			a.Message, a.Code = strs.Full(err.Error()), &code
		}
		return a
	}
	r.retarget(outcome.GetTarget())
	a := &cua.Action{OK: outcome.GetOk(), Action: cmp.Or(outcome.GetAction(), act.GetAction()), Message: outcome.GetMessage(),
		Meta: outcome.GetMeta().AsMap(), Verified: outcome.Verified, Effect: outcome.Effect, Path: outcome.Path, Degraded: outcome.Degraded,
		Delivery: outcome.DeliveryMode, Code: outcome.Code}
	if escalation := outcome.GetEscalation(); escalation != nil {
		a.Escalation = escalation.AsMap()
	}
	return a
}

func (r *remote) Click(ctx context.Context, c cua.Click) *cua.Action {
	action := "click"
	if c.Count == 2 {
		action = "double_click"
	}
	return r.act(ctx, &computerusev1.DriverAct{Action: action, Element: small(c.Element), X: small(c.X), Y: small(c.Y), Button: c.Button,
		Count: int32(c.Count), Modifiers: c.Modifiers, DeliveryMode: c.Mode, BringToFront: c.Front}, actionLimit)
}

func (r *remote) Drag(ctx context.Context, d cua.Drag) *cua.Action {
	act := &computerusev1.DriverAct{Action: "drag", Element: small(d.From), ToElement: small(d.To), Button: d.Button, Modifiers: d.Modifiers,
		DeliveryMode: d.Mode, BringToFront: d.Front}
	if d.FromXY != nil {
		act.X, act.Y = small(&d.FromXY[0]), small(&d.FromXY[1])
	}
	if d.ToXY != nil {
		act.ToX, act.ToY = small(&d.ToXY[0]), small(&d.ToXY[1])
	}
	return r.act(ctx, act, actionLimit)
}

func (r *remote) Scroll(ctx context.Context, s cua.Scroll) *cua.Action {
	return r.act(ctx, &computerusev1.DriverAct{Action: "scroll", Direction: s.Direction, Amount: int32(s.Amount), Element: small(s.Element),
		X: small(s.X), Y: small(s.Y), Modifiers: s.Modifiers, DeliveryMode: s.Mode, BringToFront: s.Front}, actionLimit)
}

func (r *remote) Type(ctx context.Context, text string, d cua.Delivery) *cua.Action {
	return r.act(ctx, &computerusev1.DriverAct{Action: "type", Text: text, DeliveryMode: d.Mode, BringToFront: d.Front}, actionLimit)
}

func (r *remote) Key(ctx context.Context, keys string, d cua.Delivery) *cua.Action {
	return r.act(ctx, &computerusev1.DriverAct{Action: "key", Text: keys, DeliveryMode: d.Mode, BringToFront: d.Front}, actionLimit)
}

func (r *remote) SetValue(ctx context.Context, value string, element *int) *cua.Action {
	return r.act(ctx, &computerusev1.DriverAct{Action: "set_value", Text: value, Element: small(element)}, actionLimit)
}

func (r *remote) FocusApp(ctx context.Context, app string, raise bool) (*cua.Action, error) {
	return r.act(ctx, &computerusev1.DriverAct{Action: "focus_app", App: app, Raise: raise}, actionLimit), nil
}

func (r *remote) Wait(ctx context.Context, seconds float64) *cua.Action {
	seconds = max(0, min(seconds, 30))
	return r.act(ctx, &computerusev1.DriverAct{Action: "wait", Seconds: seconds}, actionLimit+time.Duration(seconds*float64(time.Second)))
}

// list asks the driver for running apps or visible windows.
func (r *remote) list(ctx context.Context, what string) ([]map[string]any, error) {
	var listing computerusev1.DriverListing
	request := func(handle string) proto.Message { return &computerusev1.DriverList{Handle: handle, What: what} }
	if err := r.ask(ctx, request, &listing, actionLimit, true); err != nil {
		return nil, fmt.Errorf("extension %s could not list %s: %w", r.title, what, err)
	}
	out := make([]map[string]any, 0, len(listing.GetItems()))
	for _, item := range listing.GetItems() {
		out = append(out, item.AsMap())
	}
	return out, nil
}

func (r *remote) ListApps(ctx context.Context) ([]any, error) {
	items, err := r.list(ctx, "apps")
	if err != nil {
		return nil, err
	}
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out, nil
}

func (r *remote) ListWindows(ctx context.Context) ([]map[string]any, error) {
	return r.list(ctx, "windows")
}
