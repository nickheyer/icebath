package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Scope holds profile configuration, working directory, platform, tools, and callbacks for skill operations.
type Scope struct {
	registry *Registry
	Config   *config.Config
	// Working directory for discovering trusted project skills, or empty if none.
	Cwd string
	// Surface identifier (e.g. "tui", "cron") used by platform_disabled, session_platforms, and kanban checks.
	Platform string
	// Active session ID for ${ICEBATH_SESSION_ID} expansion and usage tracking.
	Session string
	// Enabled tool and toolset names on the current turn, or nil if unknown.
	Tools, Toolsets map[string]bool
	// Masked prompt callback for missing skill environment variables, or nil to never prompt.
	Ask func(ctx context.Context, skill string, variable Variable) (string, error)
	// True when missing skill secrets must not be asked for at all, as in delegated subagents.
	Silent bool
	// Remote execution backend name if commands do not run locally, or empty.
	Remote string
	// Read-only mode that inspects disabled skills without installing missing dependencies.
	Peek bool
	// Approval prompt callback invoked strictly on every skill write, or nil if unavailable.
	Gate func(ctx context.Context, gate tools.Gate) error
	// Callback invoked right before the first mutating action in a skill operation (after approvals and prompts), covering skill writes,
	// secret saves, dependency installs, inline shell snippets, and bundled skill seeding. Nil when no listener is attached, and skipped
	// for staged, denied, refused, or cancelled operations.
	Start func(ctx context.Context)
}

// startedKey marks contexts for skill operations that have already notified Start (for example, individual writes in a batch).
type startedKey struct{}

// started invokes Start unless ctx belongs to an operation that already notified Start.
func (s *Scope) started(ctx context.Context) {
	if s.Start != nil && ctx.Value(startedKey{}) == nil {
		s.Start(ctx)
	}
}

// Scope returns a new Scope for cfg and cwd, populating Remote from any registered Shell capability.
func (r *Registry) Scope(cfg *config.Config, cwd string) *Scope {
	s := &Scope{registry: r, Config: cfg, Cwd: cwd}
	if shell, ok := capability[Shell](r); ok {
		s.Remote = shell.Remote(cfg)
	}
	if cfg != nil {
		// This profile's locked skills are held in the operating system from the first scope made for it, or from the first moment the
		// fence asks for them when that comes later, which is before any command starts. Later lock changes update the hold through the
		// lock record writer.
		if _, held := r.shared().fenced.LoadOrStore(s.Dir(), ""); !held {
			s.Fence()
		}
	}
	return s
}

// Precedence tiers for skill discovery roots; lower values take precedence.
const (
	TierProject = iota
	TierLocal
	TierCreate
	TierExternal
)

// excludedDir reports whether name is a directory name skipped during skill scanning.
func excludedDir(name string) bool {
	switch name {
	case ".git", ".github", ".hub", ".archive", ".curator_backups", ".locks", ".icebath-dist", ".venv", "venv", "node_modules", "site-packages",
		"__pycache__", ".tox", ".nox", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".restore-backups":
		return true
	}
	return false
}

// Skill subdirectories reserved for supporting files rather than nested skills.
var supportDirs = []string{"references", "templates", "assets", "scripts"}

// Essentials lists built-in skills referenced by the system prompt that cannot be disabled or deleted.
var Essentials = []string{"icebath-agent"}

// Essential reports whether name is one of the Essentials.
func Essential(name string) bool {
	return slices.Contains(Essentials, name)
}

// Home returns the active profile directory.
func (s *Scope) Home() string {
	return s.Config.ProfileDir(s.Config.Profile())
}

// Dir returns the profile's own skills directory.
func (s *Scope) Dir() string {
	return filepath.Join(s.Home(), "skills")
}

// path expands ~ and env vars in entry, resolving relative paths against the profile directory.
func (s *Scope) path(entry string) string {
	p := fsx.ExpandHome(s.expandVars(s.expanded(entry)))
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.Home(), p)
	}
	return fsx.Resolved(p)
}

// expanded resolves ${NAME} and ${env:NAME} config variable references in entry.
func (s *Scope) expanded(entry string) string {
	if s.Config == nil {
		return entry
	}
	return cast.ToString(s.Config.Expanded(entry))
}

// expandVars expands profile environment variables in value, leaving unset variables literal.
func (s *Scope) expandVars(value string) string {
	return os.Expand(value, func(name string) string {
		if v, ok := s.Config.LookupEnv(name); ok {
			return v
		}
		return "${" + name + "}"
	})
}

// redirect reports whether p is a symlink or Windows junction.
func redirect(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && (info.Mode()&os.ModeSymlink != 0 || runtime.GOOS == "windows" && info.Mode()&os.ModeIrregular != 0)
}

// External returns existing configured external skill directories, deduplicated and excluding Dir.
func (s *Scope) External() []string {
	folders, _ := s.ExternalWritten()
	return folders
}

// ExternalWritten returns resolved external directories alongside their raw configured forms when referencing variables.
func (s *Scope) ExternalWritten() (folders, told []string) {
	local := fsx.Resolved(s.Dir())
	used, written := list(s.Config.Get(skillsconfig.ExternalDirs)), list(s.Config.Written(skillsconfig.ExternalDirs))
	for i, entry := range used {
		p := s.path(entry)
		if p == local || slices.Contains(folders, p) || !fsx.IsDir(p) {
			continue
		}
		// Preserve variable references for display rather than exposing expanded paths.
		said := p
		switch {
		case len(written) == len(used) && config.Referencing(written[i]):
			said = written[i]
		case len(written) == 1 && len(used) > 1 && config.Referencing(written[0]):
			said = written[0]
		}
		folders, told = append(folders, p), append(told, said)
	}
	return folders, told
}

// CreateDir returns the configured skill creation directory if it differs from Dir.
func (s *Scope) CreateDir() string {
	raw := strings.TrimSpace(s.Config.GetPath(skillsconfig.CreateDir))
	if raw == "" {
		return ""
	}
	if p := s.path(raw); p != fsx.Resolved(s.Dir()) {
		return p
	}
	return ""
}

// CreateDisplay returns the creation directory path for display, preserving variable references.
func (s *Scope) CreateDisplay() string {
	if dir := s.CreateDir(); dir != "" {
		if written := strings.TrimSpace(cast.ToString(s.Config.Written(skillsconfig.CreateDir))); config.Referencing(written) {
			return strings.TrimSuffix(written, "/") + "/"
		}
		return filepath.Clean(dir) + "/"
	}
	return filepath.Clean(s.Dir()) + "/"
}

// root pairs a precedence tier with its directory path.
type root struct {
	tier int
	dir  string
}

// roots returns deduplicated skill roots in precedence order.
func (s *Scope) roots(project bool) []root {
	var roots []root
	if project {
		for _, dir := range s.ProjectDirs() {
			roots = append(roots, root{TierProject, dir})
		}
	}
	roots = append(roots, root{TierLocal, s.Dir()})
	if dir := s.CreateDir(); dir != "" && fsx.IsDir(dir) {
		roots = append(roots, root{TierCreate, dir})
	}
	for _, dir := range s.External() {
		roots = append(roots, root{TierExternal, dir})
	}
	var out []root
	for _, r := range roots {
		if !slices.ContainsFunc(out, func(o root) bool { return o.dir == r.dir }) {
			out = append(out, r)
		}
	}
	return out
}

// searched returns roots to scan, omitting Dir if it does not exist.
func (s *Scope) searched() []root {
	return slices.DeleteFunc(s.roots(true), func(r root) bool { return r.tier == TierLocal && !fsx.Exists(r.dir) })
}

// Dirs returns non-project skill root directories in precedence order.
func (s *Scope) Dirs() []string {
	var out []string
	for _, r := range s.roots(false) {
		out = append(out, r.dir)
	}
	return out
}

// projectRoot walks upward from Cwd for .git, returning empty if not found or at the user's home directory.
func (s *Scope) projectRoot() string {
	if s.Cwd == "" {
		return ""
	}
	home := ""
	if dir, err := os.UserHomeDir(); err == nil {
		home = fsx.Resolved(dir)
	}
	cur := fsx.Resolved(s.Cwd)
	for range 64 {
		if fsx.Lexists(filepath.Join(cur, ".git")) {
			if cur == home {
				return ""
			}
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
	return ""
}

// Trusted reports whether root is listed in skills.trusted_project_dirs.
func (s *Scope) Trusted(root string) bool {
	root = fsx.Resolved(root)
	for _, entry := range list(s.Config.Get(skillsconfig.TrustedProjectDirs)) {
		if s.path(entry) == root {
			return true
		}
	}
	return false
}

// project returns the current git root if project discovery is enabled and its trust matches trusted.
func (s *Scope) project(trusted bool) string {
	if !s.Config.GetBool(skillsconfig.ProjectDiscovery) {
		return ""
	}
	root := s.projectRoot()
	if root == "" || s.Trusted(root) != trusted {
		return ""
	}
	return root
}

// projectDirs returns existing project skill subdirectories under root, excluding Dir.
func (s *Scope) projectDirs(root string) []string {
	local := fsx.Resolved(s.Dir())
	var out []string
	for _, sub := range ProjectSkillDirs() {
		if dir := filepath.Join(root, sub); fsx.IsDir(dir) && fsx.Resolved(dir) != local {
			out = append(out, fsx.Resolved(dir))
		}
	}
	return out
}

// ProjectDirs returns skill directories for the current trusted project.
func (s *Scope) ProjectDirs() []string {
	root := s.project(true)
	if root == "" {
		return nil
	}
	return s.projectDirs(root)
}

// Project returns the current git root, whether it is trusted, and its skill count.
func (s *Scope) Project() (string, bool, int) {
	if !s.Config.GetBool(skillsconfig.ProjectDiscovery) {
		return "", false, 0
	}
	root := s.projectRoot()
	if root == "" {
		return "", false, 0
	}
	count := 0
	for _, dir := range s.projectDirs(root) {
		count += len(skillFiles(dir))
	}
	return root, s.Trusted(root), count
}

// ExternalPath reports whether p resides inside an external or trusted project skills directory.
func (s *Scope) ExternalPath(p string) bool {
	return s.Origins().ExternalPath(p)
}

// Disabled returns the set of skill names disabled globally or for the current platform, excluding Essential.
func (s *Scope) Disabled() map[string]bool {
	out := namesOf(s.Config.Get(skillsconfig.Disabled))
	if s.Platform != "" {
		perPlatform, _ := s.Config.Get(skillsconfig.PlatformDisabled).(map[string]any)
		for name := range namesOf(perPlatform[SurfaceOf(s.Platform)]) {
			out[name] = true
		}
	}
	for _, name := range Essentials {
		delete(out, name)
	}
	return out
}

// namesOf extracts trimmed non-empty names from a string, slice, or map config value.
func namesOf(v any) map[string]bool {
	out := map[string]bool{}
	switch t := v.(type) {
	case string:
		if name := strings.TrimSpace(t); name != "" {
			out[name] = true
		}
	case []any, []string:
		for _, name := range list(t) {
			out[name] = true
		}
	case map[string]any:
		for name := range t {
			if name = strings.TrimSpace(name); name != "" {
				out[name] = true
			}
		}
	}
	return out
}

// platform returns the normalized OS identifier (linux, darwin, win32); Android Termux maps to linux.
func platform() string {
	switch runtime.GOOS {
	case "windows":
		return "win32"
	case "android":
		return "linux"
	}
	return runtime.GOOS
}

// platformMatches reports whether platforms includes the current OS, returning true if unset.
func platformMatches(platforms any) bool {
	if !config.Truthy(platforms) {
		return true
	}
	items, ok := platforms.([]any)
	if !ok {
		items = []any{platforms}
	}
	for _, item := range items {
		name := strings.TrimSpace(strings.ToLower(text(item)))
		// Frontmatter platform aliases map to runtime platform identifiers.
		switch name {
		case "macos":
			name = "darwin"
		case "windows":
			name = "win32"
		}
		if strings.HasPrefix(platform(), name) {
			return true
		}
	}
	return false
}

// Supported reports whether fm targets the current OS.
func Supported(fm Frontmatter) bool {
	return platformMatches(fm["platforms"])
}

// environmentMatches reports whether fm environments include the active runtime (kanban, docker, s6), or true if unset.
func (s *Scope) environmentMatches(fm Frontmatter) bool {
	declared := list(fm["environments"])
	if len(declared) == 0 {
		return true
	}
	for _, name := range declared {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "kanban":
			if s.Toolsets["kanban"] || s.Platform == "kanban" {
				return true
			}
		case "docker":
			if container() {
				return true
			}
		case "s6":
			if fsx.Exists("/run/s6") || fsx.Exists("/package/admin/s6-overlay") {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// container caches whether the process is running inside a container.
var container = sync.OnceValue(func() bool {
	if fsx.Exists("/.dockerenv") || fsx.Exists("/run/.containerenv") || os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return true
	}
	if data, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		for _, marker := range []string{"docker", "podman", "/lxc/", "kubepods", "containerd", "crio"} {
			if strings.Contains(string(data), marker) {
				return true
			}
		}
	}
	if data, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if fields := strings.Fields(line); len(fields) >= 5 && fields[4] == "/" {
				for _, marker := range []string{"kubepods", "containerd", "crio"} {
					if strings.Contains(line, marker) {
						return true
					}
				}
			}
		}
	}
	return false
})

// appsMatch reports whether all apps required by fm are registered and offerable.
func (s *Scope) appsMatch(fm Frontmatter) bool {
	required := list(fm["requires_apps"])
	if len(required) == 0 {
		return true
	}
	apps, ok := capability[Apps](s.registry)
	if !ok {
		return false
	}
	for _, name := range required {
		if declared, offerable := apps.App(s.Config, name); !declared || !offerable {
			return false
		}
	}
	return true
}

// compatible reports whether fm satisfies platform, environment, and app requirements.
func (s *Scope) compatible(fm Frontmatter) bool {
	return platformMatches(fm["platforms"]) && s.environmentMatches(fm) && s.appsMatch(fm)
}

// shows reports whether fm conditional visibility rules match the current platform and active tools.
func (s *Scope) shows(conditions map[string][]string) bool {
	if wanted := conditions["session_platforms"]; len(wanted) > 0 && s.Platform != "" &&
		!slices.ContainsFunc(wanted, func(p string) bool { return strings.EqualFold(strings.TrimSpace(p), s.Platform) }) {
		return false
	}
	if s.Tools == nil && s.Toolsets == nil {
		return true
	}
	for _, toolset := range conditions["fallback_for_toolsets"] {
		if s.Toolsets[toolset] {
			return false
		}
	}
	for _, tool := range conditions["fallback_for_tools"] {
		if s.Tools[tool] {
			return false
		}
	}
	for _, toolset := range conditions["requires_toolsets"] {
		if !s.Toolsets[toolset] {
			return false
		}
	}
	for _, tool := range conditions["requires_tools"] {
		if !s.Tools[tool] {
			return false
		}
	}
	return true
}

// excludedPath reports whether p passes through an excluded directory or a skill support subdirectory.
func excludedPath(p string) bool {
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if excludedDir(part) {
			return true
		}
	}
	return supportPath(p)
}

// supportPath reports whether p resides inside a support subdirectory of a skill directory.
func supportPath(p string) bool {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i := 1; i < len(parts)-1; i++ {
		if !slices.Contains(supportDirs, parts[i]) {
			continue
		}
		dir := filepath.FromSlash(strings.Join(parts[:i], "/"))
		if filepath.IsAbs(p) && !filepath.IsAbs(dir) {
			dir = string(filepath.Separator) + dir
		}
		if fsx.IsFile(filepath.Join(dir, "SKILL.md")) {
			return true
		}
	}
	return false
}

// walk traverses dir, which real names with links resolved, following directory links once. Each folder's version and listing are
// recorded before its entries are acted on, together with each link's target. Only links and junctions are resolved, since any other
// entry resolves to its folder's resolved path joined with its name.
func walk(dir, real string, visited map[string]bool, record *folderWalk, visit func(folder string, files []string)) {
	if visited[real] {
		return
	}
	visited[real] = true
	version, settled := fsx.Settled(dir)
	record.settled = record.settled && settled
	folder := folderTime{path: dir, real: real, version: version}
	entries, err := os.ReadDir(dir)
	if err != nil {
		record.failed = record.failed || version != "" && !errors.Is(err, fs.ErrNotExist)
		record.folders = append(record.folders, folder)
		return
	}
	folder.listing = entryMark(entries)
	record.folders = append(record.folders, folder)
	type child struct{ name, real string }
	var dirs []child
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		at := filepath.Join(dir, name)
		linked := entry.Type()&os.ModeSymlink != 0
		isDir := entry.IsDir() || linked && fsx.IsDir(at)
		next := filepath.Join(real, name)
		if linked || entry.Type()&os.ModeIrregular != 0 {
			next = fsx.Resolved(at)
			record.links = append(record.links, linkKind{path: at, real: next, dir: isDir, symlink: linked})
		}
		if isDir {
			dirs = append(dirs, child{name, next})
			continue
		}
		files = append(files, name)
	}
	slices.SortFunc(dirs, func(a, b child) int { return strings.Compare(a.name, b.name) })
	slices.Sort(files)
	skill := slices.Contains(files, "SKILL.md")
	visit(dir, files)
	for _, d := range dirs {
		if excludedDir(d.name) || skill && slices.Contains(supportDirs, d.name) {
			continue
		}
		walk(filepath.Join(dir, d.name), d.real, visited, record, visit)
	}
}

// same reports whether all paths resolve to the same file or have identical byte contents.
func same(paths []string) bool {
	real := map[string]bool{}
	for _, p := range paths {
		real[fsx.Resolved(p)] = true
	}
	if len(real) == 1 {
		return true
	}
	digests := map[string]bool{}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return false
		}
		sum := sha256.Sum256(data)
		digests[hex.EncodeToString(sum[:])] = true
	}
	return len(digests) == 1
}
