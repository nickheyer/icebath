// Package terminals registers terminal backends provided by profile extensions (such as cloud sandboxes or remote hosts).
// Commands run through icebath's shell wrapper over extension-managed processes and appear in /sandbox.
package terminals

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	sdkwire "github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind is the extension protocol identifier for terminal backends.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.TerminalBackend{}) })

// Capability grant and trust description for extension terminal backends.
const (
	grant = "terminal"
	trust = "Runs agent commands in an external environment: receives every command, its output, and synced files, and controls whether " +
		"risky commands require approval."
)

// quick is the timeout for short terminal extension RPCs.
const quick = 30 * time.Second

// places manages extension terminal backends and active environment counts per profile.
type places struct {
	host   *extensions.Extensions
	skills *skills.Registry
	// told records terminal loss events when monitoring is enabled.
	told *monitoring.Monitoring

	mu sync.Mutex
	// kept tracks active environment counts by profile.
	kept map[string]int
	// started records profiles for which extensions were warmed once during backend listing.
	started map[string]bool
}

func Register(registry *terminal.Registry, kinds *extensions.Registry, skillset *skills.Registry, measures *monitoring.Registry,
	leftovers *uninstall.Registry, audit *security.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "place for commands", Spec: &protocolv1.TerminalBackend{}, Grant: grant,
		Trust: trust}}})
	p := &places{host: kinds.Host(), skills: skillset, told: measures.Host(), kept: map[string]int{}, started: map[string]bool{}}
	registry.Register(p)
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "session variables", Spec: &protocolv1.SessionEnv{}, Grant: "session_env",
		Trust: "Sets environment variables in the commands your sessions run, resolved each time a command starts."}}})
	// Extension session variables reach each command a session starts.
	registry.Register(&sessionEnv{host: kinds.Host(), terminals: registry, declared: map[string]map[string]bool{}})
	measures.Register(counts{places: p})
	leftovers.Register(left{places: p})
	audit.Register(checks{places: p})
}

// Backends returns nil because extension terminal backends are registered dynamically.
func (*places) Backends() []terminal.Backend { return nil }

// site identifies a registered terminal backend within an extension.
type site struct {
	extension, key, from string
	program              bool
}

// Live returns terminal backends registered by initialized extensions for a profile, warming uninitialized profiles once.
func (p *places) Live(profile string) []terminal.Backend {
	guests := p.host.Known(profile)
	if len(guests) == 0 {
		p.mu.Lock()
		tried := p.started[profile]
		p.started[profile] = true
		p.mu.Unlock()
		if !tried {
			p.host.Go(func() { p.host.Guests(p.host.Config(profile)) })
		}
	}
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []terminal.Backend
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.TerminalBackend](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, p.backend(guest, item.Key, item.Spec, name))
		}
	}
	return out
}

// backend converts an extension TerminalBackend registration into a terminal.Backend.
func (p *places) backend(guest *extensions.Guest, key string, spec *protocolv1.TerminalBackend, name string) terminal.Backend {
	e := guest.Extension()
	return p.shaped(site{extension: e.Name, key: key, from: e.Title(), program: program(e)}, spec, name)
}

// shaped converts an extension's TerminalBackend proto registration into a terminal.Backend named name.
func (p *places) shaped(at site, spec *protocolv1.TerminalBackend, name string) terminal.Backend {
	title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	out := terminal.Backend{Name: name, Title: title, About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "Provided by extension "+at.from),
		Where: cmp.Or(strings.TrimSpace(spec.GetWhere()), title), Remote: spec.GetRemote(), Container: spec.GetContainer(),
		Isolated: spec.GetIsolated(), Home: strings.TrimSpace(spec.GetHome()), Cwd: strings.TrimSpace(spec.GetCwd()),
		Secrets: variables(spec.GetSecrets()), Readies: strings.TrimSpace(spec.GetReadies())}
	// On shared remote hosts, give each profile and host its own isolated subdirectory under the declared home folder.
	if home := out.Home; spec.GetPerProfile() && home != "" {
		out.HomeFor = func(cfg *config.Config) string { return terminal.ProfileFolder(home, cfg) }
	}
	// Only program extensions can provide local exec prefixes for streaming.
	out.Streams = spec.GetStreams() && at.program
	// A hosted profile needs a sandbox that suspends when idle and runs long-lived processes inside it.
	out.ServesHosted = spec.GetServesHosted() && spec.GetProcesses() && spec.GetIdles()
	if image := strings.TrimSpace(spec.GetImage()); config.Named(image) {
		out.Image = extensionsconfig.Of(at.extension, image)
	}
	if mount := strings.TrimSpace(spec.GetMount()); mount != "" {
		out.Exposed = func(*config.Config) bool { return true }
		out.Mount = func(_ *config.Config, dir string) (string, string) {
			if dir == "" || !fsx.IsDir(dir) {
				return "", ""
			}
			return dir, mount
		}
	}
	if spec.GetShared() {
		out.Shared = func(_ *config.Config, dir string) string { return "folder:" + cmp.Or(dir, "default") }
	}
	if spec.GetRemaps() {
		out.Remap = remap
	}
	needs := variables(spec.GetNeeds())
	out.Check = func(cfg *config.Config) error { return p.check(cfg, at, title, needs) }
	if spec.GetDoctor() {
		out.Doctor = func(cfg *config.Config, dir string, recent bool) ([]terminal.Check, error) {
			return p.doctor(cfg, at, title, needs, dir, recent)
		}
	}
	if out.Readies != "" {
		out.Prepare = func(ctx context.Context, cfg *config.Config, dir string, say func(line string)) error {
			return p.prepare(ctx, cfg, at, title, dir, say)
		}
	}
	if spec.GetSwitches() {
		out.Switch = func(cfg *config.Config) *terminal.Switch { return p.change(cfg, at) }
		out.Decide = func(cfg *config.Config, s *terminal.Switch, approve bool) (string, error) {
			return p.decide(cfg, at, s, approve)
		}
	}
	// Each environment syncs the profile's files with the profile's own folder, read when it is made.
	out.Create = func(ctx context.Context, asked *terminal.Spec) (terminal.Environment, error) {
		return p.create(ctx, at, name, spec, asked, out.ProfileHome(asked.Config))
	}
	return out
}

// variables trims environment variable names and drops empty entries.
func variables(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// remap translates local paths under the home directory to ~-relative paths for remote environments.
func remap(cfg *config.Config, cwd string) string {
	text := strings.TrimSpace(cwd)
	if text == "" {
		return "~"
	}
	if strings.HasPrefix(text, "~") {
		return text
	}
	env := cfg.Environ()
	home := terminal.SubprocessHome(cfg, env)
	if home == "" || !path.IsAbs(text) || path.Clean(home) == path.Clean(terminal.RealHome(cfg, env)) {
		return text
	}
	rel, err := filepath.Rel(path.Clean(home), path.Clean(text))
	if err != nil {
		return text
	}
	switch rel = filepath.ToSlash(rel); {
	case rel == ".":
		return "~"
	case rel == ".." || strings.HasPrefix(rel, "../"):
		return text
	}
	return "~/" + rel
}

// call invokes an RPC on the extension providing the backend, restarting it if stopped.
func (p *places) call(ctx context.Context, cfg *config.Config, at site, request, result proto.Message, limit time.Duration) error {
	guest, err := p.host.Up(cfg, at.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), at.key, request, result, limit)
}

// unknown reports whether err indicates an unknown environment or process (e.g., after an extension restart).
func unknown(err error) bool {
	answered, ok := errors.AsType[*sdkwire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNKNOWN
}

// check verifies required environment variables and extension health before running a backend.
func (p *places) check(cfg *config.Config, at site, title string, needs []string) error {
	if variable := extensions.Unset(cfg, needs); variable != "" {
		return fmt.Errorf("Set %s first (%s from extension %s requires it).", variable, title, at.from)
	}
	for _, guest := range p.host.Known(cfg.Profile()) {
		if guest.Extension().Name != at.extension {
			continue
		}
		if held := guest.Held(); held != nil {
			return fmt.Errorf("Extension %s providing %s stopped repeatedly and will not auto-restart: %s Restart it with /extensions "+
				"restart %s.", at.from, title, strs.Full(held.Error()), at.extension)
		}
	}
	return nil
}

// doctor runs extension-provided diagnostic checks for a terminal backend.
func (p *places) doctor(cfg *config.Config, at site, title string, needs []string, dir string, recent bool) ([]terminal.Check, error) {
	if err := p.check(cfg, at, title, needs); err != nil {
		return []terminal.Check{{Label: "Extension", State: "Not ready", Detail: err.Error()}}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	var checked protocolv1.TerminalChecks
	if err := p.call(ctx, cfg, at, &protocolv1.TerminalDoctor{Dir: dir, Recent: recent}, &checked, quick); err != nil {
		return []terminal.Check{{Label: "Extension", State: "Not answering", Detail: strs.Full(err.Error()),
			Fix: "Read the log of extension " + at.from + " with /logs extensions/" + at.extension + "."}}, err
	}
	var out []terminal.Check
	for _, c := range checked.GetChecks() {
		check := terminal.Check{OK: c.GetOk(), Label: c.GetLabel(), State: c.GetState(), Detail: c.GetDetail(), Fix: c.GetFix()}
		if setting := strings.TrimSpace(c.GetSetting()); config.Named(setting) {
			check.Setting = extensionsconfig.Of(at.extension, setting)
		}
		out = append(out, check)
	}
	if problem := strings.TrimSpace(checked.GetProblem()); problem != "" {
		return out, errors.New("Extension " + at.from + " reported that the backend cannot run: " + strs.Full(problem))
	}
	return out, nil
}

// prepare runs the backend's setup script and streams output lines to say.
func (p *places) prepare(ctx context.Context, cfg *config.Config, at site, title, dir string, say func(line string)) error {
	var started protocolv1.TerminalProcess
	if err := p.call(ctx, cfg, at, &protocolv1.TerminalPrepare{Dir: dir}, &started, quick); err != nil {
		return fmt.Errorf("Extension %s failed to prepare %s: %w", at.from, title, err)
	}
	r := &runner{places: p, site: at, cfg: cfg}
	r.ctx, r.cancel = context.WithCancel(ctx)
	defer r.cancel()
	proc, err := r.follow(started.GetProcess())
	if err != nil {
		return err
	}
	last, code := proc.lines(say)
	if code != 0 {
		return fmt.Errorf("failed to prepare %s: %s", title, strs.Full(cmp.Or(last, fmt.Sprintf("command exited with code %d", code))))
	}
	return nil
}

// change checks if the backend's default image has a pending update for active sandboxes.
func (p *places) change(cfg *config.Config, at site) *terminal.Switch {
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	var switched protocolv1.TerminalSwitched
	if err := p.call(ctx, cfg, at, &protocolv1.TerminalSwitch{}, &switched, quick); err != nil || switched.GetTarget() == "" {
		return nil
	}
	return &terminal.Switch{Current: switched.GetCurrent(), Target: switched.GetTarget(), Sandboxes: switched.GetSandboxes()}
}

// decide retains or migrates active sandboxes when a default image update is available.
func (p *places) decide(cfg *config.Config, at site, s *terminal.Switch, approve bool) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	asked := &protocolv1.TerminalDecide{Approve: approve}
	if s != nil {
		asked.Change = &protocolv1.TerminalSwitched{Current: s.Current, Target: s.Target, Sandboxes: s.Sandboxes}
	}
	var chosen protocolv1.Text
	if err := p.call(ctx, cfg, at, asked, &chosen, quick); err != nil {
		return "", err
	}
	return chosen.GetText(), nil
}

// Sweep notifies running terminal extensions to clean up leftover state during shutdown.
func (p *places) Sweep() {
	for _, profile := range p.host.Profiles() {
		for _, guest := range p.host.Running(profile) {
			for _, item := range extensions.Specs[protocolv1.TerminalBackend](guest) {
				if !item.Spec.GetSweeps() {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), quick)
				if err := guest.Ask(ctx, kind(), item.Key, &protocolv1.TerminalSweep{}, nil, quick); err != nil && !unknown(err) {
					p.log(profile, guest.Extension().Title(), err, "Extension failed to clean up terminal state on shutdown")
				}
				cancel()
			}
		}
	}
}

// counted adjusts the active environment count for a profile.
func (p *places) counted(profile string, change int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.kept[profile] += change; p.kept[profile] <= 0 {
		delete(p.kept, profile)
	}
}
