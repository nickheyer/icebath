// Places the agent's commands run that the extensions of a profile bring, such as a sandbox service or a machine of another network: each
// runs the commands through icebath's own shell over the processes of the extension, and is picked in /sandbox as icebath's own places are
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	sdkwire "github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the places of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.TerminalBackend{})

// Word of the grants of a manifest whose extension brings places commands run, and what one may do, as the user is told
const (
	grant = "terminal"
	trust = "Runs the agent's commands in a place of its own: it sees every command, what it prints and every file sent there, and says " +
		"whether risky commands there need your approval."
)

// Longest a quick call of a place may take: a check, an argv, a wake, a decision, a sweep
const quick = 30 * time.Second

// The places the extensions of each profile bring, and the environments of them kept now
type places struct {
	host   *extensions.Extensions
	skills *skills.Registry
	// Where what befalls the places is told, nil where nothing measures
	told *monitoring.Monitoring

	mu sync.Mutex
	// Environments kept now, by profile
	kept map[string]int
	// Profiles whose extensions were started for a listing that found none of them yet
	started map[string]bool
}

func Register(registry *terminal.Registry, kinds *extensions.Registry, skillset *skills.Registry, measures *monitoring.Registry,
	leftovers *uninstall.Registry, audit *security.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "place for commands", Spec: &protocolv1.TerminalBackend{}, Grant: grant,
		Trust: trust}}})
	p := &places{host: kinds.Host(), skills: skillset, told: measures.Host(), kept: map[string]int{}, started: map[string]bool{}}
	registry.Register(p)
	measures.Register(counts{places: p})
	leftovers.Register(left{places: p})
	audit.Register(checks{places: p})
}

// No place is fixed, every one comes and goes with its extension
func (*places) Backends() []terminal.Backend { return nil }

// One registration of a place: the extension that brought it, its key among the places it registered, what a user calls the extension,
// and whether it runs as a program, the one form that may name programs of this computer to run
type site struct {
	extension, key, from string
	program              bool
}

// Places of the profile from what its extensions registered, the extensions in the order of their names: a name once, only a name a
// setting can hold, and one an extension running as a module brings with no argv of this computer. A profile none of whose extensions was
// started yet has them started behind the listing, once, so the place it chose is there by its next command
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

// The place one registration brings, as the terminal host runs it
func (p *places) backend(guest *extensions.Guest, key string, spec *protocolv1.TerminalBackend, name string) terminal.Backend {
	e := guest.Extension()
	at := site{extension: e.Name, key: key, from: e.Title(), program: program(e)}
	title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	out := terminal.Backend{Name: name, Title: title, About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "From the extension "+at.from),
		Where: cmp.Or(strings.TrimSpace(spec.GetWhere()), title), Remote: spec.GetRemote(), Container: spec.GetContainer(),
		Isolated: spec.GetIsolated(), Home: strings.TrimSpace(spec.GetHome()), Cwd: strings.TrimSpace(spec.GetCwd()),
		Secrets: variables(spec.GetSecrets()), Readies: strings.TrimSpace(spec.GetReadies())}
	// Only a program of the extension may name programs of this computer to run, so a module's place keeps no streams
	out.Streams = spec.GetStreams() && at.program
	if image := strings.TrimSpace(spec.GetImage()); config.Named(image) {
		out.Image = extensionsconfig.Of(e.Name, image)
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
	out.Create = func(ctx context.Context, asked *terminal.Spec) (terminal.Environment, error) {
		return p.create(ctx, at, name, spec, asked)
	}
	return out
}

// Names of variables with their spaces trimmed, the empty ones left out
func variables(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// Folder of the place a folder of this computer stands for: one under the home here is the same one under the home there, as over SSH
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

// Asks the extension of the place one thing, starting it first when it does not run: the guest of the profile is found again for every
// call, so one updated or started again since is the one asked
func (p *places) call(ctx context.Context, cfg *config.Config, at site, request, result proto.Message, limit time.Duration) error {
	guest, err := p.host.Up(cfg, at.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind, at.key, request, result, limit)
}

// Whether the extension answered that it knows no such thing, such as an environment it made before it started again
func unknown(err error) bool {
	answered, ok := errors.AsType[*sdkwire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNKNOWN
}

// Why the place can't run with the profile's settings: a variable it needs unset, or its extension ended too often of late
func (p *places) check(cfg *config.Config, at site, title string, needs []string) error {
	if variable := extensions.Unset(cfg, needs); variable != "" {
		return fmt.Errorf("Set %s first: %s, the place the extension %s brings, needs it.", variable, title, at.from)
	}
	for _, guest := range p.host.Known(cfg.Profile()) {
		if guest.Extension().Name != at.extension {
			continue
		}
		if held := guest.Held(); held != nil {
			return fmt.Errorf("The extension %s that brings %s ended too often of late and is not started again: %s Start it again in "+
				"/extensions.", at.from, title, strs.Full(held.Error()))
		}
	}
	return nil
}

// What the extension checked of what the place needs, and why it can't run as Check says it and as the extension does
func (p *places) doctor(cfg *config.Config, at site, title string, needs []string, dir string, recent bool) ([]terminal.Check, error) {
	if err := p.check(cfg, at, title, needs); err != nil {
		return []terminal.Check{{Label: "Extension", State: "Not ready", Detail: err.Error()}}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	var checked protocolv1.TerminalChecks
	if err := p.call(ctx, cfg, at, &protocolv1.TerminalDoctor{Dir: dir, Recent: recent}, &checked, quick); err != nil {
		return []terminal.Check{{Label: "Extension", State: "Not answering", Detail: strs.Full(err.Error()),
			Fix: "Look at the log of the extension " + at.from + " in /extensions."}}, err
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
		return out, errors.New("The extension " + at.from + " found the place can't run: " + strs.Full(problem))
	}
	return out, nil
}

// Readies the place for the profile ahead of its first command, saying each line the extension writes as it goes
func (p *places) prepare(ctx context.Context, cfg *config.Config, at site, title, dir string, say func(line string)) error {
	var started protocolv1.TerminalProcess
	if err := p.call(ctx, cfg, at, &protocolv1.TerminalPrepare{Dir: dir}, &started, quick); err != nil {
		return fmt.Errorf("The extension %s did not ready %s: %w", at.from, title, err)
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
		return fmt.Errorf("%s could not be readied: %s", title, strs.Full(cmp.Or(last, fmt.Sprintf("it ended with code %d", code))))
	}
	return nil
}

// Default image of the place that changed under sandboxes still running the one before, nil when none waits or the extension can't say
func (p *places) change(cfg *config.Config, at site) *terminal.Switch {
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	var switched protocolv1.TerminalSwitched
	if err := p.call(ctx, cfg, at, &protocolv1.TerminalSwitch{}, &switched, quick); err != nil || switched.GetTarget() == "" {
		return nil
	}
	return &terminal.Switch{Current: switched.GetCurrent(), Target: switched.GetTarget(), Sandboxes: switched.GetSandboxes()}
}

// Keeps the profile's sandboxes on the image they run, or with approve moves them to the new one, answering the image chosen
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

// Work every extension that runs a place has left as icebath stops, once every environment is gone. An extension that does not run has
// nothing left of this process
func (p *places) Sweep() {
	for _, profile := range p.host.Profiles() {
		for _, guest := range p.host.Running(profile) {
			for _, item := range extensions.Specs[protocolv1.TerminalBackend](guest) {
				if !item.Spec.GetSweeps() {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), quick)
				if err := guest.Ask(ctx, kind, item.Key, &protocolv1.TerminalSweep{}, nil, quick); err != nil && !unknown(err) {
					p.log(profile, guest.Extension().Title(), err, "A place of an extension did not sweep what it left as icebath stopped")
				}
				cancel()
			}
		}
	}
}

// Counts an environment of the profile made, or one gone for a negative change
func (p *places) counted(profile string, change int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.kept[profile] += change; p.kept[profile] <= 0 {
		delete(p.kept, profile)
	}
}
