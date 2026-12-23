package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ClientStatus describes a running or starting LSP client.
type ClientStatus struct {
	Server  string
	Root    string
	Folders []string
	State   string
	Running bool
}

// ServerState describes the status and configuration of a language server.
type ServerState struct {
	ID          string
	Description string
	Extensions  []string
	// Server state constant.
	State string
	// Resolved executable path, or empty if not found.
	Path string
	// Installation status or manual instructions when Path is empty.
	Install string
	// True if the server is missing and has an automated installer recipe.
	Installable bool
	// True for user-configured custom servers, with their unexpanded command string.
	Added   bool
	Command string
	// True if the server is safe to run in untrusted workspaces.
	UntrustedSafe bool
	// Active, failed, and untrusted-skipped workspace folders.
	Running, Failed, Skipped []string
	// Formatted backoff interval before retrying a failed server, or empty until restart.
	Retry string
	// Fallback server ID for native checkers and roots where this checker deferred.
	StandsInFor string
	Declined    []string
}

// Report summarizes LSP configuration, server states, active clients, and warnings for a profile.
type Report struct {
	Checking      bool
	Auto          bool
	WaitMode      string
	WaitTimeout   float64
	WarmupTimeout float64
	RetrySeconds  float64
	Servers       []ServerState
	// Unique untrusted workspace folders skipped by servers.
	Skipped         []string
	Excludes        []string
	ExcludesInvalid bool
	Trusted         []string
	Clients         []ClientStatus
	// Broken and untrusted-skipped [server, root] pairs.
	Broken, Untrusted [][2]string
	Disabled          []string
	Warnings          []string
}

// snapshot returns sorted snapshots of live clients, broken entries, and untrusted roots.
func (s *service) snapshot() (clients []ClientStatus, broken, untrusted [][2]string) {
	s.mu.Lock()
	live := slices.Collect(maps.Values(s.clients))
	var failed, kept []key
	for k, f := range s.broken {
		if f.forever || time.Now().Before(f.until) {
			failed = append(failed, k)
		}
	}
	for k := range s.untrusted {
		kept = append(kept, k)
	}
	s.mu.Unlock()
	for _, c := range live {
		state, folders, isRunning := c.snapshot()
		clients = append(clients, ClientStatus{Server: c.server, Root: c.root, Folders: folders, State: state, Running: isRunning})
	}
	slices.SortFunc(clients, func(a, b ClientStatus) int { return strings.Compare(a.Server+"\x00"+a.Root, b.Server+"\x00"+b.Root) })
	for _, k := range sortedKeys(failed) {
		broken = append(broken, [2]string{k.server, k.root})
	}
	// Cache trust checks per root across multiple servers.
	trust := map[string]bool{}
	for _, k := range sortedKeys(kept) {
		ok, asked := trust[k.root]
		if !asked {
			ok = s.trusted(k.root)
			trust[k.root] = ok
		}
		if !ok {
			untrusted = append(untrusted, [2]string{k.server, k.root})
		}
	}
	return clients, broken, untrusted
}

func sortedKeys(keys []key) []key {
	slices.SortFunc(keys, func(a, b key) int { return strings.Compare(a.server+"\x00"+a.root, b.server+"\x00"+b.root) })
	return keys
}

// handedBack returns roots where a native checker deferred to its fallback server.
func (s *service) handedBack() map[string][]string {
	s.mu.Lock()
	judged := slices.Collect(maps.Keys(s.verdicts))
	s.mu.Unlock()
	out := map[string][]string{}
	for _, k := range sortedKeys(judged) {
		if srv := s.byID(k.server); srv != nil && srv.declines != nil && !s.pinned(srv) && s.judged(srv, k.root) {
			out[k.server] = append(out[k.server], k.root)
		}
	}
	return out
}

// known returns custom servers followed by built-in servers.
func (s *service) known() []*server {
	return append(slices.Clone(s.customs), builtins()...)
}

// locate finds the executable path for srv from config, PATH, or managed installs.
func (l *look) locate(s *service, srv *server) (string, error) {
	if srv.custom {
		return l.which(fsx.ExpandHome(srv.program)), nil
	}
	if command := s.settings.commands[srv.id]; len(command) > 0 && command[0] != "" && fsx.Exists(command[0]) {
		return command[0], nil
	}
	if found := l.which(srv.names...); found != "" {
		return found, nil
	}
	return l.existing(binOf(recipeKey(srv.id)))
}

// automatic reports whether icebath has an automated installer recipe for srv.
func automatic(srv *server) bool {
	r, ok := recipes()[recipeKey(srv.id)]
	return ok && !srv.custom && r.strategy != manualInstall
}

// installs reports whether auto-install on first use is permitted.
func (s *service) installs() bool { return s.settings.auto && s.m.packages.LazyAllowed(s.cfg) }

// advice returns installation instructions or status text for a missing server.
func (s *service) advice(srv *server) string {
	switch {
	case srv.custom && srv.shown.program == "":
		return "No command is set. Set " + lspconfig.Servers + "." + srv.id + "." + lspconfig.Command + " to start it."
	case srv.custom:
		if unset := s.cfg.Unset(config.Setting{}, srv.shown.command); unset != "" {
			return unset
		}
		return "Install " + srv.shown.program + " manually; custom servers are not installed automatically."
	case automatic(srv) && s.installs():
		return "icebath installs it the first time a file needs it."
	case automatic(srv) && s.settings.auto:
		return "icebath installs it with " + installer(recipes()[recipeKey(srv.id)].strategy) + " when you run /lsp install " + srv.id +
			", since " + packagesconfig.LazyInstalls + " is off."
	case automatic(srv):
		return "icebath installs it with " + installer(recipes()[recipeKey(srv.id)].strategy) + "."
	case srv.install != "":
		return srv.install
	}
	return "Install " + srv.names[0] + " on your PATH."
}

// installer returns the display name of an installation strategy, or "" for a manual one.
func installer(strategy string) string {
	switch strategy {
	case npmInstall:
		return "npm"
	case goInstall:
		return "Go"
	case pipInstall:
		return "pip"
	}
	return ""
}

// Builds the ServerState summary for srv.
func (m *Servers) stand(l *look, s *service, srv *server, clients []ClientStatus, broken, untrusted [][2]string,
	declined map[string][]string) (ServerState, error) {
	path, err := l.locate(s, srv)
	if err != nil {
		return ServerState{}, err
	}
	st := ServerState{ID: srv.id, Description: srv.about, Extensions: slices.Clone(srv.extensions), Path: path, Added: srv.custom,
		UntrustedSafe: slices.Contains(untrustedSafe, srv.id), StandsInFor: srv.defersTo, Declined: slices.Clone(declined[srv.id])}
	// Display unexpanded command and extensions for custom servers.
	if srv.custom {
		st.Command, st.Extensions = srv.shown.command, slices.Clone(srv.shown.types)
	}
	errored := false
	for _, c := range clients {
		if c.Server != srv.id {
			continue
		}
		switch {
		case c.Running || c.State == starting:
			folders := c.Folders
			if len(folders) == 0 {
				folders = []string{c.Root}
			}
			st.Running = append(st.Running, folders...)
		case c.State == failed:
			errored = true
			st.Failed = append(st.Failed, c.Root)
		}
	}
	for _, pair := range broken {
		if pair[0] == srv.id && !slices.Contains(st.Failed, pair[1]) {
			st.Failed = append(st.Failed, pair[1])
		}
	}
	for _, pair := range untrusted {
		if pair[0] == srv.id {
			st.Skipped = append(st.Skipped, pair[1])
		}
	}
	if len(st.Failed) > 0 && s.settings.retry > 0 {
		st.Retry = strs.Span(s.settings.retry)
	}
	switch {
	case s.settings.disabled[srv.id] || srv.defersTo != "" && s.settings.disabled[srv.defersTo]:
		st.State = lspconfig.Off
	case len(st.Failed) > 0 || errored:
		st.State = lspconfig.Failed
	case len(st.Running) > 0:
		st.State = lspconfig.Running
	case path != "":
		st.State = lspconfig.Installed
	default:
		st.State = lspconfig.NotInstalled
	}
	if path == "" {
		st.Install, st.Installable = s.advice(srv), automatic(srv)
	}
	return st, nil
}

// Report builds the full LSP status report for cfg's profile.
func (m *Servers) Report(cfg *config.Config) (Report, error) {
	s := m.service(cfg)
	l := m.recent(s.cfg)
	excludes, _ := foldersOf(s.cfg.Written(lspconfig.ExcludeRoots))
	trusted, _ := foldersOf(s.cfg.Written(toolsconfig.TrustedWorkspaces))
	report := Report{Checking: s.settings.enabled, Auto: s.settings.auto, WaitMode: s.settings.waitMode,
		WaitTimeout: s.settings.wait.Seconds(), WarmupTimeout: s.settings.warmup.Seconds(), RetrySeconds: s.settings.retry.Seconds(),
		Excludes: excludes, ExcludesInvalid: s.settings.excludeInvalid, Trusted: trusted, Disabled: slices.Sorted(maps.Keys(s.settings.disabled))}
	report.Clients, report.Broken, report.Untrusted = s.snapshot()
	for _, pair := range report.Untrusted {
		if !slices.Contains(report.Skipped, pair[1]) {
			report.Skipped = append(report.Skipped, pair[1])
		}
	}
	declined := s.handedBack()
	for _, srv := range s.known() {
		st, err := m.stand(l, s, srv, report.Clients, report.Broken, report.Untrusted, declined)
		if err != nil {
			return Report{}, err
		}
		report.Servers = append(report.Servers, st)
	}
	report.Warnings = l.warnings(s)
	return report, nil
}

// byID returns the server matching id, or nil if unknown.
func (s *service) byID(id string) *server {
	for _, srv := range s.known() {
		if srv.id == id {
			return srv
		}
	}
	return nil
}

// Which returns the resolved executable path for a server or recipe ID.
func (m *Servers) Which(cfg *config.Config, id string) (string, error) {
	s := m.service(cfg)
	if srv := s.byID(id); srv != nil {
		return m.fresh(s.cfg).locate(s, srv)
	}
	if _, ok := recipes()[id]; ok {
		return m.existing(s.cfg, binOf(id))
	}
	return "", fmt.Errorf("Unknown language server “%s”. Check /lsp for available servers.", id)
}

// Install installs a single server by ID, streaming progress lines to out.
func (m *Servers) Install(ctx context.Context, cfg *config.Config, id string, out func(text string)) (Outcome, error) {
	s := m.service(cfg)
	srv := s.byID(id)
	if srv == nil {
		return Outcome{}, fmt.Errorf("Unknown language server “%s”. Check /lsp for available servers.", id)
	}
	return gather([]attempt{m.installOne(ctx, m.fresh(s.cfg), s, srv, out)}), nil
}

// InstallAll installs all missing auto-installable servers, streaming progress lines to out.
func (m *Servers) InstallAll(ctx context.Context, cfg *config.Config, out func(text string)) Outcome {
	s := m.service(cfg)
	l := m.fresh(s.cfg)
	var results []attempt
	for _, srv := range s.known() {
		if ctx.Err() != nil {
			break
		}
		if path, err := l.locate(s, srv); err == nil && path != "" {
			continue
		}
		results = append(results, m.installOne(ctx, l, s, srv, out))
		// Re-seed lookup cache after auto-install so subsequent servers see new tools.
		if automatic(srv) {
			l = m.fresh(s.cfg)
		}
	}
	return gather(results)
}

// Outcome summarizes the result of installing one or more language servers.
type Outcome struct {
	Installed []Installed
	// Summary sentence of installed and already-present servers.
	Done  string
	Needs []Need
}

// Installed describes a server with a binary present after an install run.
type Installed struct {
	Server, Path string
	Already      bool
}

// Need describes a missing prerequisite or manual install step blocking one or more servers.
type Need struct {
	// Blocked server IDs in installation order.
	Servers []string
	// Formatted explanation of the missing prerequisite or manual steps.
	Text string
	// Optional config setting and value to resolve the blocker.
	Setting, Value string
	// True when the blocker requires manual installation.
	ByHand bool
}

// attempt records the outcome of trying to locate or install a single server.
type attempt struct {
	server  string
	path    string
	already bool
	lack    *lack
}

// gather summarizes install attempts into installed servers and grouped missing prerequisites.
func gather(results []attempt) Outcome {
	var outcome Outcome
	var lacks []lack
	held := map[lack][]string{}
	for _, r := range results {
		if r.lack == nil {
			outcome.Installed = append(outcome.Installed, Installed{Server: r.server, Path: r.path, Already: r.already})
			continue
		}
		if _, seen := held[*r.lack]; !seen {
			lacks = append(lacks, *r.lack)
		}
		held[*r.lack] = append(held[*r.lack], r.server)
	}
	for _, l := range lacks {
		outcome.Needs = append(outcome.Needs, Need{Servers: held[l], Text: l.text(held[l]), Setting: l.setting, Value: l.value, ByHand: l.named})
	}
	var installed, there []string
	for _, done := range outcome.Installed {
		if done.Already {
			there = append(there, done.Server)
		} else {
			installed = append(installed, done.Server)
		}
	}
	var said []string
	if len(installed) > 0 {
		said = append(said, "Installed "+strs.And(installed)+".")
	}
	switch {
	case len(there) == 1:
		said = append(said, there[0]+" is already installed.")
	case len(there) > 1:
		said = append(said, strs.And(there)+" are already installed.")
	case len(results) == 0:
		said = append(said, "Every language server is already installed.")
	}
	outcome.Done = strings.Join(said, " ")
	return outcome
}

// installOne attempts to locate or install srv, streaming output to out.
func (m *Servers) installOne(ctx context.Context, l *look, s *service, srv *server, out func(text string)) attempt {
	done := attempt{server: srv.id}
	path, err := l.locate(s, srv)
	switch {
	case err != nil:
		done.lack = &lack{say: strs.Full(err.Error())}
		return done
	case path != "":
		done.path, done.already = path, true
		return done
	case !automatic(srv):
		done.lack = &lack{say: s.advice(srv), named: true}
		return done
	}
	out("Installing " + srv.id + "...\n")
	// Capture any blocker while streaming installer output lines.
	var stopped *lack
	ctx = withSay(withLack(ctx, func(l lack) { stopped = &l }), func(text string) { out(text + "\n") })
	path, err = m.install(ctx, s.cfg, recipeKey(srv.id), true, true)
	switch {
	case err != nil:
		done.lack = &lack{say: strs.Full(err.Error())}
	case path == "" && stopped != nil:
		done.lack = stopped
	case path == "":
		done.lack = &lack{say: "Installation failed without an error message."}
	default:
		done.path = path
	}
	return done
}
