package drivers

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
)

// Backend drives one screen for one icebath session. Input actions go to the sticky target chosen by the last capture or focus_app.
type Backend interface {
	Start(ctx context.Context) error
	Stop() error
	// App names the targeted application, or is empty when nothing is targeted.
	App() string
	// Target returns the targeted PID and window ID, or nil when they are unknown.
	Target() (pid, window *int)
	Capture(ctx context.Context, mode, app string, pid, window *int) (*cua.Capture, error)
	Click(ctx context.Context, c cua.Click) *cua.Action
	Drag(ctx context.Context, d cua.Drag) *cua.Action
	Scroll(ctx context.Context, s cua.Scroll) *cua.Action
	Type(ctx context.Context, text string, d cua.Delivery) *cua.Action
	Key(ctx context.Context, keys string, d cua.Delivery) *cua.Action
	SetValue(ctx context.Context, value string, element *int) *cua.Action
	FocusApp(ctx context.Context, app string, raise bool) (*cua.Action, error)
	ListApps(ctx context.Context) ([]any, error)
	ListWindows(ctx context.Context) ([]map[string]any, error)
	Wait(ctx context.Context, seconds float64) *cua.Action
}

// Driver is one computer use driver the Driver setting can select.
type Driver struct {
	Name  string
	Title string
	About string
	// Name and title of the extension providing the driver, both empty for the built-in cua-driver.
	Extension string
	From      string
	// Available reports whether the driver can run for cfg now without starting anything slow.
	Available func(ctx context.Context, cfg *config.Config) bool
	// Open creates an unstarted backend for one session in a permission mode.
	Open func(cfg *config.Config, session, mode string) (Backend, error)
	// Running reports whether the driver's own process runs now. Nil for the built-in cua-driver, since each session starts its program.
	Running func(cfg *config.Config) bool
	// Doctor runs the driver's own health checks, limited to the checks include names when it names any and without those skip names.
	// Nil when the driver does not ship any.
	Doctor func(ctx context.Context, cfg *config.Config, include, skip []string) (*computerusev1.DoctorResponse, error)
}

// Builtin reports whether d is the cua-driver built into icebath.
func (d Driver) Builtin() bool { return d.Extension == "" }

// Missing reports that the configured driver is not installed or its extension could not start.
type Missing struct {
	Name string
	// Names of the drivers that can be selected instead.
	Choices []string
	// Why the extension that may provide the driver did not load, or empty when no extension failed.
	Problem string
}

func (m *Missing) Error() string {
	choices := strings.Join(m.Choices, ", ")
	if m.Problem != "" {
		return fmt.Sprintf("The computer use driver %q is not available because %s. The drivers you can select are: %s. Check the extension "+
			"with /extensions, or set %s to another driver.", m.Name, strings.TrimSuffix(m.Problem, "."), choices, cuconfig.Backend)
	}
	return fmt.Sprintf("The computer use driver %q is not installed. The drivers you can select are: %s. Install the extension that "+
		"provides it with /extensions, or set %s to another driver.", m.Name, choices, cuconfig.Backend)
}

// Catalog lists the built-in driver and the drivers provided by a profile's extensions.
type Catalog struct {
	cua  *cua.Driver
	host *extensions.Extensions
}

// Register adds the extension registration kind for computer use drivers and returns the catalog that reads it.
func Register(kinds *extensions.Registry, driver *cua.Driver) *Catalog {
	// A driver often needs a credential, such as the key of a remote desktop service, so every variable a driver extension declares is
	// withheld from the agent's commands and from other extensions' processes. The driver reads its own values from the host when it
	// needs them, and passes them to any program it starts itself.
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "computer use driver", Spec: &computerusev1.Driver{}, Grant: grant, Trust: trust,
		Private: true, Faults: faults}}})
	return &Catalog{cua: driver, host: kinds.Host()}
}

// Selected returns the configured driver name, reading the stored value so a driver whose extension has not started yet is never
// replaced by the default.
func Selected(cfg *config.Config) string {
	if name, ok := cfg.Stored(cuconfig.Backend).(string); ok && strings.TrimSpace(name) != "" {
		return strings.ToLower(strings.TrimSpace(name))
	}
	return cuconfig.Cua
}

// builtin describes the cua-driver built into icebath.
func (c *Catalog) builtin() Driver {
	return Driver{Name: cuconfig.Cua, Title: "cua-driver", About: "Built-in driver that works without taking over your cursor",
		Available: func(_ context.Context, cfg *config.Config) bool {
			if !cua.Supported() {
				return false
			}
			installed, err := c.cua.Installed(cfg)
			if err != nil {
				log.Debug().Err(err).Msg("computer_use: driver lookup failed")
			}
			// Sandboxed desktops provide cua-driver inside the container.
			return installed || c.cua.Desktop.InSandbox(cfg)
		},
		Open: func(cfg *config.Config, _, mode string) (Backend, error) { return c.cua.Backend(cfg, mode) }, Doctor: c.cua.Doctor}
}

// List returns the built-in driver first, then extension drivers in extension name order. The built-in name wins on a collision.
func (c *Catalog) List(cfg *config.Config) []Driver {
	return c.listed(c.host.Known(cfg.Profile()))
}

// listed builds the driver list from guests.
func (c *Catalog) listed(guests []*extensions.Guest) []Driver {
	out := []Driver{c.builtin()}
	taken := map[string]bool{cuconfig.Cua: true}
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	for _, guest := range guests {
		for _, item := range extensions.Specs[computerusev1.Driver](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, c.extension(guest.Extension(), item.Key, name, item.Spec))
		}
	}
	return out
}

// Settled returns every driver the profile can select, waiting for its extensions to start so their drivers are listed.
func (c *Catalog) Settled(ctx context.Context, cfg *config.Config) []Driver {
	return c.listed(c.host.Settled(ctx, cfg))
}

// Known returns the selected driver when it is among the drivers already known, without starting or waiting for any extension. When
// no extension of the profile is known yet, their start begins in the background so a later call finds their drivers.
func (c *Catalog) Known(cfg *config.Config) (Driver, bool) {
	guests := c.host.Known(cfg.Profile())
	if found, ok := named(c.listed(guests), Selected(cfg)); ok {
		return found, true
	}
	if len(guests) == 0 {
		c.host.Go(func() { c.host.Guests(cfg) })
	}
	return Driver{}, false
}

// Active returns the selected driver, starting the profile's extensions when the name is not among the known drivers.
func (c *Catalog) Active(cfg *config.Config) (Driver, error) {
	name := Selected(cfg)
	listed := c.List(cfg)
	if found, ok := named(listed, name); ok {
		return found, nil
	}
	guests := c.host.Guests(cfg)
	listed = c.listed(guests)
	if found, ok := named(listed, name); ok {
		return found, nil
	}
	missing := &Missing{Name: name}
	for _, d := range listed {
		missing.Choices = append(missing.Choices, d.Name)
	}
	for _, guest := range guests {
		if err := cmp.Or(guest.Held(), guest.Failed()); err != nil {
			missing.Problem = fmt.Sprintf("extension %s failed to start (%v)", guest.Extension().Title(), err)
			break
		}
	}
	return Driver{}, missing
}

// named finds the driver called name.
func named(list []Driver, name string) (Driver, bool) {
	at := slices.IndexFunc(list, func(d Driver) bool { return d.Name == name })
	if at < 0 {
		return Driver{}, false
	}
	return list[at], true
}

// Options returns the Driver setting choices: the known drivers plus the configured name when no known driver has it, so a driver
// whose extension has not started keeps its selection and reports why it cannot run when used.
func (c *Catalog) Options(cfg *config.Config) []config.Option {
	guests := c.host.Known(cfg.Profile())
	if len(guests) == 0 {
		c.host.Go(func() { c.host.Guests(cfg) })
	}
	var out []config.Option
	for _, d := range c.listed(guests) {
		out = append(out, config.Option{Value: d.Name, Title: clip(d.Title, 24), About: strings.TrimSuffix(clip(d.About, 70), ".")})
	}
	if name := Selected(cfg); !slices.ContainsFunc(out, func(o config.Option) bool { return o.Value == name }) {
		out = append(out, config.Option{Value: name, Title: clip(name, 24), About: "Not installed"})
	}
	return out
}

// clip shortens text to at most n runes.
func clip(text string, n int) string {
	if runes := []rune(strings.TrimSpace(text)); len(runes) > n {
		return strings.TrimSpace(string(runes[:n]))
	}
	return strings.TrimSpace(text)
}
