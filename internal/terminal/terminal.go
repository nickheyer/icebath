package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often unused environments are checked for expiration.
const reapEvery = time.Minute

// Maximum wait time for backend cleanup during shutdown.
const teardownWait = 15 * time.Second

type Registrant interface {
	Backends() []Backend
}

type Registry struct {
	registrants []Registrant
	// Parent Terminal owning this registry (nil on the root registry).
	host *Terminal
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Backends() []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		backends = append(backends, registrant.Backends()...)
	}
	return backends
}

// Live is a Registrant with backends that change dynamically per profile (such as profile extensions).
type Live interface {
	Registrant
	Live(profile string) []Backend
}

// Live returns dynamic backends currently available for profile.
func (r *Registry) Live(profile string) []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			backends = append(backends, live.Live(profile)...)
		}
	}
	return backends
}

// Returns fixed backends plus dynamic backends for cfg's profile, skipping duplicate names.
func (r *Registry) Of(cfg *config.Config) []Backend {
	backends := r.Backends()
	for _, backend := range r.Live(cfg.Profile()) {
		if !slices.ContainsFunc(backends, func(b Backend) bool { return b.Name == backend.Name }) {
			backends = append(backends, backend)
		}
	}
	return backends
}

// Backend returns the registered fixed backend with the given name.
func (r *Registry) Backend(name string) (Backend, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, backend := range r.Backends() {
		if backend.Name == name {
			return backend, true
		}
	}
	return Backend{}, false
}

// Options returns config options for all backends available to values' profile.
func (r *Registry) Options(values *config.Config) []config.Option {
	var options []config.Option
	for _, backend := range r.Of(values) {
		options = append(options, config.Option{Value: backend.Name, Title: backend.Title, About: backend.About})
	}
	return options
}

// Host returns the parent Terminal owning this registry.
func (r *Registry) Host() *Terminal {
	return r.host
}

// Proxy describes the egress proxy that swaps provider keys out of sandbox traffic.
type Proxy struct {
	// Whether sandbox traffic routes through the proxy and refuses to start if unready.
	Enabled, Enforce bool
	// Proxy setup and runtime state; Port is the HTTPS proxy port and Port+1 is plain HTTP.
	Configured, Running bool
	Port                int
	// Host path to the proxy CA certificate trusted by sandboxes.
	CA string
	// Provider keys replaced by the proxy.
	Tokens []ProxyToken
}

// ProxyToken maps a provider key and its aliases to a synthetic proxy token.
type ProxyToken struct {
	// Primary environment variable name and any aliases for the same key.
	Name    string
	Aliases []string
	Token   string
}

// Proxier is optionally implemented by Registrants that configure the egress proxy.
type Proxier interface {
	Proxy(cfg *config.Config) Proxy
}

// Sweeper is optionally implemented by Registrants that perform cleanup after all environments stop.
type Sweeper interface {
	Sweep()
}

// Supplier is optionally implemented by Registrants that inject extra per-command environment variables.
type Supplier interface {
	// Supplies returns extra variables for profile commands; empty values unset previously supplied variables.
	Supplies(cfg *config.Config) map[string]string
}

// Supplies collects extra environment variables from all Supplier registrants.
func (r *Registry) Supplies(cfg *config.Config) map[string]string {
	out := map[string]string{}
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			maps.Copy(out, nested.Supplies(cfg))
			continue
		}
		if supplier, ok := registrant.(Supplier); ok {
			maps.Copy(out, supplier.Supplies(cfg))
		}
	}
	return out
}

// Withholder is optionally implemented by Registrants that block specific environment variables from commands.
type Withholder interface {
	Withholds(cfg *config.Config) []string
}

// Withholds collects environment variable names blocked by all Withholder registrants.
func (r *Registry) Withholds(cfg *config.Config) []string {
	var out []string
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.Withholds(cfg)...)
			continue
		}
		if withholder, ok := registrant.(Withholder); ok {
			out = append(out, withholder.Withholds(cfg)...)
		}
	}
	return out
}

// Proxy returns the egress proxy configuration for the profile, or a zero Proxy if none.
func (r *Registry) Proxy(cfg *config.Config) Proxy {
	proxy, _ := r.proxy(cfg)
	return proxy
}

func (r *Registry) proxy(cfg *config.Config) (Proxy, bool) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if proxy, ok := nested.proxy(cfg); ok {
				return proxy, true
			}
			continue
		}
		if proxier, ok := registrant.(Proxier); ok {
			return proxier.Proxy(cfg), true
		}
	}
	return Proxy{}, false
}

// sweep runs Sweep on all Sweeper registrants during shutdown.
func (r *Registry) sweep() {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			nested.sweep()
			continue
		}
		if sweeper, ok := registrant.(Sweeper); ok {
			sweeper.Sweep()
		}
	}
}

// Terminal manages command execution backends, session environments, and background jobs.
type Terminal struct {
	Registry
	config *config.Config
	// Ensures command process groups terminate if icebath exits.
	Supervisor *Supervisor
	// Background job manager.
	Jobs *Jobs
	// Hook points for background process output.
	hooks *hooks.Hooks
	// Tool name with a log action that reads full background job output, used in truncation notices.
	logTool atomic.Value
	// Callback returning managed secret/endpoint variable names excluded from command environments.
	managing func(cfg *config.Config) []string
	// Cancelled on shutdown to stop background probes.
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	kept     map[string]*kept
	creating map[string]*sync.Mutex
	// Last working directory per profile and session.
	folders map[string]string
	// Cached sudo password per profile and session (see sudoask.go).
	sudo map[string]string
	asks *sudoAsks
	// Frozen client shell metadata per profile and session.
	clients map[string]*tools.Client
	// Maps subagent sessions to their shared parent session.
	aliases  map[string]string
	probes   map[string]string
	reaping  bool
	stop     chan struct{}
	reaped   chan struct{}
	live     foreground
	ports    forwards
	teardown sync.WaitGroup
}

// kept tracks an active environment and its idle-reaping state.
type kept struct {
	env      Environment
	backend  Backend
	config   *config.Config
	shared   bool
	sessions map[string]bool
	last     time.Time
	calls    int
}

func New(cfg *config.Config, hk *hooks.Hooks) *Terminal {
	t := &Terminal{
		config:     cfg,
		hooks:      hk,
		Supervisor: NewSupervisor(),
		kept:       map[string]*kept{},
		creating:   map[string]*sync.Mutex{},
		folders:    map[string]string{},
		aliases:    map[string]string{},
		sudo:       map[string]string{},
		asks:       newSudoAsks(),
		clients:    map[string]*tools.Client{},
		probes:     map[string]string{},
	}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	t.Registry.host = t
	t.live.cond = sync.NewCond(&t.live.mu)
	t.live.procs = map[Proc]Runner{}
	t.Jobs = newJobs(t)
	terminalconfig.Register(cfg, t.Options)
	// Validate and apply backend changes whenever terminal.backend is written.
	cfg.Guard(terminalconfig.Backend, config.Guard{Write: func(cfg *config.Config, _ string, value any) (bool, error) {
		name, ok := value.(string)
		if !ok || strings.TrimSpace(name) == "" {
			return false, nil
		}
		_, _, err := t.Use(cfg, name, "")
		return true, err
	}})
	cfg.Guard(terminalconfig.CredentialFiles, config.Guard{Check: checkProfileFiles})
	return t
}

// checkProfileFiles ensures credential file paths are relative to the profile directory.
func checkProfileFiles(_ *config.Config, _ string, value any) error {
	var names []string
	switch held := value.(type) {
	case []string:
		names = held
	case []any:
		for _, item := range held {
			if name, ok := item.(string); ok {
				names = append(names, name)
			}
		}
	}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if rel := filepath.Clean(name); filepath.IsAbs(name) || strings.HasPrefix(name, "~") || !filepath.IsLocal(rel) {
			return fmt.Errorf("%s is not inside the profile folder. Use a path relative to the profile folder, such as auth.json.", name)
		}
	}
	return nil
}

// Logging sets the tool name with a log action that reads full background output.
func (t *Terminal) Logging(tool string) {
	t.logTool.Store(strings.TrimSpace(tool))
}

// logging returns the configured background log tool name, if any.
func (t *Terminal) logging() string {
	tool, _ := t.logTool.Load().(string)
	return tool
}

// Register adds a registrant, binding nested registries to this Terminal.
func (t *Terminal) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = t
	}
	t.Registry.Register(registrant)
}

// placeKeys lists terminal settings that control where and how commands run.
var placeKeys = []string{terminalconfig.Backend, terminalconfig.Cwd, terminalconfig.HomeMode, terminalconfig.SudoPassword,
	terminalconfig.EnvPassthrough, terminalconfig.ClientEnvPassthrough, terminalconfig.CredentialFiles, terminalconfig.ContainerCPU,
	terminalconfig.ContainerMemory, terminalconfig.ContainerDisk, terminalconfig.LocalMemoryMax, terminalconfig.TempDir,
	terminalconfig.SandboxDir, terminalconfig.ContainerProgram}

// Configured returns the active backend for cfg, or an error if unknown or misconfigured.
func (t *Terminal) Configured(cfg *config.Config) (Backend, error) {
	if err := tools.Unusable(cfg, terminalconfig.Backend); err != nil {
		return Backend{}, err
	}
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
	backend, ok := t.Named(cfg, name)
	if !ok {
		return Backend{}, fmt.Errorf("Unknown command environment %q. Choose %s in /sandbox.",
			Written(cfg, terminalconfig.Backend), t.titles(cfg))
	}
	if err := unusable(cfg, backend); err != nil {
		return Backend{}, err
	}
	return backend, nil
}

// unusable returns an error if any terminal or backend setting has an invalid value.
func unusable(cfg *config.Config, backend Backend) error {
	// Reject relative directories so commands do not depend on the process cwd.
	if cwd := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd)); cwd != "" && !strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "~") &&
		!filepath.IsAbs(cwd) {
		return fmt.Errorf("Folder %q is not an absolute path. Use a path starting with / or ~, or leave it empty.", cwd)
	}
	keys := slices.Clone(placeKeys)
	// Include backend-specific settings such as target, image, mounts, resources, and credentials.
	if section, ok := cfg.Section(terminalconfig.Key + "." + backend.Name); ok {
		for _, setting := range section.Settings {
			keys = append(keys, setting.Key)
		}
	}
	return tools.Unusable(cfg, keys...)
}

// titles formats available backend titles as an "or"-separated list.
func (r *Registry) titles(cfg *config.Config) string {
	var titles []string
	for _, backend := range r.Of(cfg) {
		titles = append(titles, backend.Title)
	}
	if len(titles) == 0 {
		return "an installed environment"
	}
	return strs.Or(titles)
}

// Named looks up a backend by name for cfg, clearing Isolated if its host folders are exposed.
func (t *Terminal) Named(cfg *config.Config, name string) (Backend, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	backends := t.Of(cfg)
	i := slices.IndexFunc(backends, func(b Backend) bool { return b.Name == name })
	if i < 0 {
		return Backend{}, false
	}
	backend := backends[i]
	if backend.Exposed != nil && backend.Exposed(cfg) {
		backend.Isolated = false
	}
	return backend, true
}

// Check validates that the configured backend can run.
func (t *Terminal) Check(cfg *config.Config) error {
	backend, err := t.Configured(cfg)
	if err != nil {
		return err
	}
	if backend.Check != nil {
		return backend.Check(cfg)
	}
	return nil
}

// CheckFor caches the backend readiness check once per tool listing or dispatch.
func (t *Terminal) CheckFor(env *tools.Env) error {
	return tools.Once(env, "terminal", func() error { return t.Check(env.Config) })
}

// sessionKey returns the internal map key for a profile and session.
func sessionKey(cfg *config.Config, session string) string {
	return cfg.Profile() + "/" + cmp.Or(session, "default")
}

// key returns the environment lookup key and whether the environment is shared.
func (t *Terminal) key(cfg *config.Config, backend Backend, session, dir string) (string, bool) {
	if backend.Shared != nil {
		if shared := backend.Shared(cfg, dir); shared != "" {
			return cfg.Profile() + "/" + backend.Name + "/" + shared, true
		}
	}
	return cfg.Profile() + "/" + backend.Name + "/session:" + cmp.Or(t.aliasOf(cfg, session), "default"), false
}

// Task strips the profile and backend prefix from an environment key.
func Task(cfg *config.Config, backend, key string) string {
	return strings.TrimPrefix(key, cfg.Profile()+"/"+backend+"/")
}

// Kept reports whether an environment is currently active for the session.
func (t *Terminal) Kept(cfg *config.Config, session string) bool {
	backend, err := t.Configured(cfg)
	if err != nil {
		return false
	}
	key, _ := t.key(cfg, backend, session, "")
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.kept[key] != nil {
		return true
	}
	for _, k := range t.kept {
		if k.config.Profile() == cfg.Profile() && k.backend.Name == backend.Name && k.sessions[session] {
			return true
		}
	}
	return false
}

// Sessions returns the sorted list of session IDs served by the environment under key.
func (t *Terminal) Sessions(key string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.kept[key]
	if k == nil {
		return nil
	}
	sessions := make([]string, 0, len(k.sessions))
	for session := range k.sessions {
		sessions = append(sessions, session)
	}
	slices.Sort(sessions)
	return sessions
}

// Lease pins an active environment against idle reaping until released.
type Lease struct {
	Env     Environment
	Backend Backend
	Key     string
	t       *Terminal
	cfg     *config.Config
	// Session associated with this lease.
	session string
	once    sync.Once
}

// Release decrements the active call count and updates the idle timestamp.
func (l *Lease) Release() {
	l.once.Do(func() {
		l.t.mu.Lock()
		defer l.t.mu.Unlock()
		if k := l.t.kept[l.Key]; k != nil {
			k.calls--
			k.last = time.Now()
		}
	})
}

// Acquire returns the active environment for the session, creating one if needed.
func (t *Terminal) Acquire(ctx context.Context, cfg *config.Config, session, dir string) (*Lease, error) {
	backend, err := t.Configured(cfg)
	if err != nil {
		return nil, err
	}
	key, shared := t.key(cfg, backend, session, dir)
	if lease := t.hold(key, cfg, backend, session); lease != nil {
		return lease, nil
	}
	lock := t.creation(key)
	lock.Lock()
	defer lock.Unlock()
	if lease := t.hold(key, cfg, backend, session); lease != nil {
		return lease, nil
	}
	cwd, host := t.plan(cfg, backend, session, dir)
	spec := &Spec{
		Terminal: t,
		Config:   cfg,
		Dir:      cfg.ProfileDir(cfg.Profile()),
		Key:      key,
		Cwd:      cwd,
		HostCwd:  host,
		Folder:   dir,
		Timeout:  cfg.GetDuration(terminalconfig.Timeout),
	}
	if !shared {
		spec.Session = t.aliasOf(cfg, session)
	}
	log.Info().Msgf("Creating new %s environment for %s...", backend.Name, key)
	env, err := backend.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	stampHome(env, backend, cwd)
	t.mu.Lock()
	t.kept[key] = &kept{env: env, backend: backend, config: cfg, shared: shared, sessions: map[string]bool{session: true}, last: time.Now()}
	t.mu.Unlock()
	t.startReaper()
	log.Info().Msgf("%s environment ready for %s", backend.Name, key)
	if lease := t.hold(key, cfg, backend, session); lease != nil {
		return lease, nil
	}
	return nil, errors.New("Command environment was removed during setup. Run the command again.")
}

// stampHome sets the environment's home directory if the backend did not detect one.
func stampHome(env Environment, backend Backend, cwd string) {
	if env.SandboxHome() != "" {
		return
	}
	home := backend.Cwd
	if home == "~" {
		home = ""
		if cwd == "~" {
			home = env.Cwd()
		}
	}
	if !strings.HasPrefix(home, "/") || home == "/" {
		return
	}
	if s, ok := env.(interface{ StampHome(string) }); ok {
		s.StampHome(home)
	}
}

// Held returns a lease for an existing active environment without creating one.
func (t *Terminal) Held(cfg *config.Config, session, dir string) *Lease {
	backend, err := t.Configured(cfg)
	if err != nil {
		return nil
	}
	key, _ := t.key(cfg, backend, session, dir)
	return t.hold(key, cfg, backend, session)
}

// Evict removes the active environment for the session so the next command recreates it.
func (t *Terminal) Evict(cfg *config.Config, session, dir string) {
	if lease := t.Held(cfg, session, dir); lease != nil {
		lease.Evict()
	}
}

// hold increments the active call count and returns a lease if key exists.
func (t *Terminal) hold(key string, cfg *config.Config, backend Backend, session string) *Lease {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.kept[key]
	if k == nil {
		return nil
	}
	k.calls++
	k.last = time.Now()
	k.sessions[session] = true
	return &Lease{Env: k.env, Backend: backend, Key: key, t: t, cfg: cfg, session: session}
}

func (t *Terminal) creation(key string) *sync.Mutex {
	t.mu.Lock()
	defer t.mu.Unlock()
	lock := t.creating[key]
	if lock == nil {
		lock = new(sync.Mutex)
		t.creating[key] = lock
	}
	return lock
}

// defaultCwd returns the initial working directory when none is explicitly configured.
func defaultCwd(backend Backend, dir string) string {
	if !backend.Remote {
		return dir
	}
	return cmp.Or(backend.Cwd, "/root")
}

// inPlace resolves cwd for the target backend, preserving ~ for remote backends.
func inPlace(cwd string, backend Backend) string {
	if backend.Remote && strings.HasPrefix(cwd, "~") {
		return cwd
	}
	return fsx.ExpandHome(cwd)
}

// plan resolves the initial working directory and host mount path for a new environment.
func (t *Terminal) plan(cfg *config.Config, backend Backend, session, dir string) (string, string) {
	fallback := defaultCwd(backend, dir)
	cwd := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd))
	// Preserve the raw written path for log messages.
	shown := ""
	if cwd == "" {
		cwd = fallback
	} else {
		cwd, shown = inPlace(cwd, backend), Written(cfg, terminalconfig.Cwd)
	}
	host := ""
	if backend.Mount != nil {
		var sandbox string
		if host, sandbox = backend.Mount(cfg, cmp.Or(dir, cwd)); host != "" {
			cwd, shown = sandbox, ""
		}
	}
	if recorded := t.Folder(cfg, session); recorded != "" {
		cwd, shown = recorded, ""
	}
	if backend.Container && unusableInContainer(cwd, host) {
		remapped := fallback
		if host != "" {
			_, remapped = backend.Mount(cfg, cmp.Or(dir, cwd))
		}
		if cwd != remapped {
			log.Info().Str("cwd", cmp.Or(shown, cwd)).Str("backend", backend.Name).Str("using", remapped).
				Msg("Ignoring configured working directory for backend (host or relative path is unsupported in sandbox)")
		}
		cwd = remapped
	}
	return t.remap(cfg, backend, cwd), host
}

func (t *Terminal) remap(cfg *config.Config, backend Backend, cwd string) string {
	if backend.Remap != nil {
		return backend.Remap(cfg, cwd)
	}
	return cwd
}

// visible translates a host path into the sandbox through its mounted directory.
func visible(p string, backend Backend, env Environment) string {
	if p == "" || !backend.Container {
		return p
	}
	host, mount := env.Mount()
	if translated := TranslateMounted(p, host, mount); translated != "" {
		return translated
	}
	return p
}

// Folder returns the effective working directory for a command, falling back to the session's recorded cwd.
func (l *Lease) Folder(workdir string) string {
	backend, env := l.Backend, l.Env
	if workdir != "" {
		return l.t.remap(l.cfg, backend, visible(workdir, backend, env))
	}
	recorded := l.t.Folder(l.cfg, l.session)
	host, mount := env.Mount()
	if recorded != "" && backend.Container && unusableInContainer(recorded, host) && !inSandboxHome(recorded, env) {
		if shown := visible(recorded, backend, env); shown != recorded {
			return shown
		}
		if mountedHost(recorded, host) && mount != "" {
			log.Info().Str("cwd", recorded).Str("backend", backend.Name).Str("using", mount).
				Msg("Remapping recorded session cwd for backend (mounted host directory)")
			return mount
		}
		log.Info().Str("cwd", recorded).Str("backend", backend.Name).
			Msg("Ignoring recorded session cwd for backend (host/relative path won't work in sandbox)")
		return l.t.remap(l.cfg, backend, cmp.Or(mount, env.Cwd()))
	}
	if recorded == "" {
		recorded = env.Cwd()
	}
	return l.t.remap(l.cfg, backend, recorded)
}

// Record saves the last working directory for the lease's session.
func (l *Lease) Record(cwd string) {
	if strings.TrimSpace(cwd) == "" {
		return
	}
	l.t.mu.Lock()
	l.t.folders[sessionKey(l.cfg, l.session)] = cwd
	l.t.mu.Unlock()
}

// Folder returns the last recorded working directory for session, or "" if none.
func (t *Terminal) Folder(cfg *config.Config, session string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.folders[sessionKey(cfg, session)]
}

// Moved describes the result of moving a session's working directory.
type Moved struct {
	// Effective starting directory in the command environment.
	Folder string
	// True if commands now start in the target directory.
	Followed bool
	// Human-readable backend title, or empty if unconfigured.
	Place string
	// Target host directory.
	to string
}

// Line returns a status message describing the session's current working directory.
func (m Moved) Line() string {
	if m.Followed {
		return "Commands and file tools now work in " + filepath.Clean(m.to) + "."
	}
	return "Commands and file tools still run in " + m.Place + ", which cannot access " + filepath.Clean(m.to) + ", so they still start in " +
		m.Folder + "."
}

// Follow updates the session's recorded working directory to dir if the backend can reach it.
func (t *Terminal) Follow(cfg *config.Config, session, dir string) Moved {
	moved := Moved{Folder: dir, Followed: true, to: dir}
	backend, err := t.Configured(cfg)
	var lease *Lease
	if err == nil {
		moved.Place = cmp.Or(backend.Title, backend.Name)
		if lease = t.Held(cfg, session, dir); lease != nil {
			defer lease.Release()
		}
		switch {
		case backend.Container && lease != nil:
			host, mount := lease.Env.Mount()
			moved.Followed = TranslateMounted(dir, host, mount) != ""
		case backend.Container && backend.Mount != nil:
			host, sandbox := backend.Mount(cfg, dir)
			moved.Followed = TranslateMounted(dir, host, sandbox) != ""
		case backend.Container || backend.Remote:
			moved.Followed = false
		}
	}
	if moved.Followed {
		t.mu.Lock()
		t.folders[sessionKey(cfg, session)] = dir
		t.mu.Unlock()
	}
	switch {
	case err != nil:
	case lease != nil:
		moved.Folder = lease.Folder("")
	default:
		moved.Folder, _ = t.plan(cfg, backend, session, dir)
	}
	return moved
}

// SudoPassword returns the cached sudo password for session, or "" if none.
func (t *Terminal) SudoPassword(cfg *config.Config, session string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sudo[sessionKey(cfg, session)]
}

// SetSudoPassword caches password for session, or clears it if empty.
func (t *Terminal) SetSudoPassword(cfg *config.Config, session, password string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if password == "" {
		delete(t.sudo, sessionKey(cfg, session))
		return
	}
	t.sudo[sessionKey(cfg, session)] = password
}

// Evict removes a failed environment so the next call recreates it.
func (l *Lease) Evict() {
	l.Release()
	l.t.mu.Lock()
	k := l.t.kept[l.Key]
	delete(l.t.kept, l.Key)
	delete(l.t.creating, l.Key)
	l.t.mu.Unlock()
	if k != nil {
		l.t.closeForwards(k.env)
		if err := k.env.Cleanup(false); err != nil {
			log.Debug().Err(err).Msg("cleanup of degraded environment failed")
		}
	}
}

// Bind stores the frozen client shell metadata for session, or clears it if nil.
func (t *Terminal) Bind(cfg *config.Config, session string, client *tools.Client) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if client == nil {
		delete(t.clients, sessionKey(cfg, session))
		return
	}
	t.clients[sessionKey(cfg, session)] = client
}

// Client returns the frozen client shell metadata for session, or nil.
func (t *Terminal) Client(cfg *config.Config, session string) *tools.Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.clients[sessionKey(cfg, session)]
}

// Release stops non-persistent background jobs for session and cleans up its unshared environments and state.
func (t *Terminal) Release(ctx context.Context, session string) {
	t.Jobs.Release(ctx, session)
	t.mu.Lock()
	var gone []*kept
	var keys []string
	for key, k := range t.kept {
		// Keep shared or parent-owned environments running when a subagent session exits.
		if !k.shared && k.sessions[session] && strings.HasSuffix(key, "/session:"+session) {
			gone = append(gone, k)
			keys = append(keys, key)
		}
		delete(k.sessions, session)
	}
	for _, key := range keys {
		delete(t.kept, key)
		delete(t.creating, key)
	}
	for _, table := range []map[string]string{t.folders, t.sudo, t.aliases} {
		for key := range table {
			if strings.HasSuffix(key, "/"+session) {
				delete(table, key)
			}
		}
	}
	for key := range t.clients {
		if strings.HasSuffix(key, "/"+session) {
			delete(t.clients, key)
		}
	}
	t.mu.Unlock()
	for i, k := range gone {
		t.tearDown(k, keys[i], false, false)
	}
}

// Stop tears down background jobs and environments for profile while preserving persistent sandbox storage.
func (t *Terminal) Stop(profile string) error {
	return t.drop(profile, false)
}

// Delete tears down all background jobs, environments, and persistent storage for a deleted profile.
func (t *Terminal) Delete(profile string) error {
	return t.drop(profile, true)
}

// drop tears down all jobs and environments for profile, optionally removing persistent storage.
func (t *Terminal) drop(profile string, force bool) error {
	t.Jobs.Forget(profile)
	t.mu.Lock()
	gone := map[string]*kept{}
	for key, k := range t.kept {
		if k.config.Profile() == profile {
			gone[key] = k
			delete(t.kept, key)
			delete(t.creating, key)
		}
	}
	for _, table := range []map[string]string{t.folders, t.sudo} {
		for key := range table {
			if strings.HasPrefix(key, profile+"/") {
				delete(table, key)
			}
		}
	}
	for key := range t.clients {
		if strings.HasPrefix(key, profile+"/") {
			delete(t.clients, key)
		}
	}
	t.mu.Unlock()
	for key, k := range gone {
		t.tearDown(k, key, force, false)
	}
	return nil
}

// tearDown stops an idle persistent sandbox or cleans up a non-persistent environment.
func (t *Terminal) tearDown(k *kept, key string, force, idle bool) {
	t.closeForwards(k.env)
	var err error
	if stopper, ok := k.env.(Stopper); ok && idle && k.shared {
		err = stopper.StopIdle()
	} else {
		err = k.env.Cleanup(force)
	}
	switch {
	case err == nil:
		log.Info().Str("key", key).Msg("Cleaned up environment")
	case strings.Contains(err.Error(), "404") || strings.Contains(strings.ToLower(err.Error()), "not found"):
		log.Info().Str("key", key).Msg("Environment already cleaned up")
	default:
		log.Warn().Str("key", key).Err(err).Msg("Error cleaning up environment")
	}
}

// startReaper starts the background idle-environment reaper if not already running.
func (t *Terminal) startReaper() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reaping {
		return
	}
	t.reaping = true
	t.stop, t.reaped = make(chan struct{}), make(chan struct{})
	go func(stop, reaped chan struct{}) {
		defer close(reaped)
		for {
			t.reap()
			// Stop the reaper once no environments remain; it restarts when a new environment is created.
			t.mu.Lock()
			if len(t.kept) == 0 && t.stop == stop {
				t.reaping, t.stop, t.reaped = false, nil, nil
				t.mu.Unlock()
				return
			}
			t.mu.Unlock()
			select {
			case <-stop:
				return
			case <-time.After(reapEvery):
			}
		}
	}(t.stop, t.reaped)
}

// reap removes environments that have been idle past their lifetime unless their sessions have active jobs.
func (t *Terminal) reap() {
	now := time.Now()
	t.mu.Lock()
	var gone []*kept
	var keys []string
	for key, k := range t.kept {
		var sessions []string
		for session := range k.sessions {
			sessions = append(sessions, session)
		}
		if t.Jobs.Running(sessions...) {
			k.last = now
			continue
		}
		lifetime := k.config.GetDuration(terminalconfig.Lifetime)
		if k.calls == 0 && now.Sub(k.last) > lifetime {
			gone = append(gone, k)
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		delete(t.kept, key)
		delete(t.creating, key)
	}
	t.mu.Unlock()
	for i, k := range gone {
		t.tearDown(k, keys[i], false, true)
	}
}

// Close stops all foreground commands, background jobs, and active environments on shutdown.
func (t *Terminal) Close() error {
	t.cancel()
	t.mu.Lock()
	stop, reaped := t.stop, t.reaped
	t.reaping, t.stop, t.reaped = false, nil, nil
	t.mu.Unlock()
	if stop != nil {
		close(stop)
		select {
		case <-reaped:
		case <-time.After(5 * time.Second):
		}
	}
	t.KillForeground(true)
	t.Jobs.Close()
	t.mu.Lock()
	remaining := t.kept
	t.kept, t.creating = map[string]*kept{}, map[string]*sync.Mutex{}
	t.mu.Unlock()
	if len(remaining) > 0 {
		log.Info().Int("count", len(remaining)).Msg("Shutting down remaining sandboxes")
	}
	for key, k := range remaining {
		t.tearDown(k, key, false, false)
	}
	for _, k := range remaining {
		if waiter, ok := k.env.(CleanupWaiter); ok {
			waiter.WaitCleanup(teardownWait)
		}
	}
	done := make(chan struct{})
	go func() {
		t.teardown.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(teardownWait):
	}
	t.sweep()
	return nil
}

// Background tracks an asynchronous sandbox teardown task waited on during shutdown.
func (t *Terminal) Background(work func()) {
	t.teardown.Go(work)
}

// foreground tracks in-flight foreground commands and blocks new ones during shutdown.
type foreground struct {
	mu       sync.Mutex
	cond     *sync.Cond
	procs    map[Proc]Runner
	fenced   bool
	spawning int
}

// enter registers an in-flight command start, returning false if shutdown has begun.
func (t *Terminal) enter() bool {
	t.live.mu.Lock()
	defer t.live.mu.Unlock()
	if t.live.fenced {
		return false
	}
	t.live.spawning++
	return true
}

// leave records a started command and returns whether shutdown has begun.
func (t *Terminal) leave(runner Runner, p Proc) bool {
	t.live.mu.Lock()
	defer t.live.mu.Unlock()
	t.live.spawning--
	if p != nil {
		t.live.procs[p] = runner
	}
	t.live.cond.Broadcast()
	return t.live.fenced
}

func (t *Terminal) forget(p Proc) {
	t.live.mu.Lock()
	delete(t.live.procs, p)
	t.live.mu.Unlock()
}

// KillForeground terminates all in-flight foreground commands; when now is true, it fences new starts and kills immediately.
func (t *Terminal) KillForeground(now bool) int {
	t.live.mu.Lock()
	if now {
		t.live.fenced = true
		deadline := time.Now().Add(500 * time.Millisecond)
		wake := time.AfterFunc(500*time.Millisecond, func() {
			t.live.mu.Lock()
			t.live.cond.Broadcast()
			t.live.mu.Unlock()
		})
		for t.live.spawning != 0 && time.Now().Before(deadline) {
			t.live.cond.Wait()
		}
		wake.Stop()
	}
	live := make(map[Proc]Runner, len(t.live.procs))
	for p, runner := range t.live.procs {
		live[p] = runner
	}
	t.live.mu.Unlock()
	var wg sync.WaitGroup
	for p, runner := range live {
		if !now {
			runner.Kill(p)
			continue
		}
		wg.Go(func() { runner.ForceKill(p) })
	}
	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(500 * time.Millisecond):
	}
	return len(live)
}

const probeCommand = "printf 'os=%s\\nkernel=%s\\n' \"$(uname -s 2>/dev/null || echo unknown)\" \"$(uname -r 2>/dev/null || echo unknown)\""

// Probe inspects the OS and kernel of a remote backend once per profile, backend, and cwd.
func (t *Terminal) Probe(ctx context.Context, cfg *config.Config, backend Backend) string {
	key := cfg.Profile() + "/" + backend.Name + "/" + cfg.GetString(terminalconfig.Cwd)
	t.mu.Lock()
	probed, ok := t.probes[key]
	t.mu.Unlock()
	if ok {
		return probed
	}
	probed = t.probe(ctx, cfg, backend)
	if ctx.Err() != nil {
		// Do not cache cancelled probes so the next attempt retries.
		return probed
	}
	t.mu.Lock()
	t.probes[key] = probed
	t.mu.Unlock()
	return probed
}

func (t *Terminal) probe(ctx context.Context, cfg *config.Config, backend Backend) string {
	cwd, host := t.plan(cfg, backend, "", "")
	env, err := backend.Create(ctx, &Spec{
		Terminal: t,
		Config:   cfg,
		Dir:      cfg.ProfileDir(cfg.Profile()),
		Key:      cfg.Profile() + "/" + backend.Name + "/prompt-backend-probe",
		Cwd:      cwd,
		HostCwd:  host,
		Timeout:  cfg.GetDuration(terminalconfig.Timeout),
		Probe:    true,
	})
	if err != nil {
		log.Debug().Str("backend", backend.Name).Err(err).Msg("Backend probe failed")
		return ""
	}
	result, err := env.Execute(ctx, probeCommand, Exec{Timeout: 4 * time.Second})
	if cleanup := env.Cleanup(true); cleanup != nil {
		log.Debug().Err(cleanup).Msg("Backend probe cleanup failed")
	}
	if err != nil || result.Code != 0 {
		log.Debug().Str("backend", backend.Name).Err(err).Msg("Backend probe failed")
		return ""
	}
	facts := map[string]string{}
	for _, line := range strings.Split(result.Output, "\n") {
		if name, value, ok := strings.Cut(line, "="); ok {
			facts[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
	}
	var parts []string
	for _, name := range []string{"os", "kernel"} {
		if value := facts[name]; value != "" && value != "unknown" {
			parts = append(parts, value)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "  OS: " + strings.Join(parts, " ")
}
