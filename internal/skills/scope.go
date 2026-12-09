package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What a skills operation is done for: the settings and folder of a profile, the folder a session works in, the surface it is shown on
// and the tools it is offered
type Scope struct {
	registry *Registry
	Config   *config.Config
	// Folder the session works in, where the skills of a trusted project are found. None for no project
	Cwd string
	// Surface the session is shown on, such as "tui" or "cron", which skills.platform_disabled, a skill's session_platforms and its kanban
	// environment read. None for no session
	Platform string
	// Session the operation is for, which ${ICEBATH_SESSION_ID} becomes and usage records
	Session string
	// Names of the tools offered on the turn and of their toolsets, which a skill's conditions read. nil when not known
	Tools, Toolsets map[string]bool
	// Asks the user for the value of an environment variable the skill needs, the answer kept for the profile. nil where no one can be
	// asked
	Ask func(ctx context.Context, skill string, variable Variable) (string, error)
	// Backend the session's commands run on when it is off this machine, as the settings pick it, where what a skill needs must be too; none
	// for this machine
	Remote string
	// A view only reads how a skill stands, as the page of a skill does: one turned off is read too, and nothing it needs is installed
	Peek bool
	// The call's approval gate, which asks the user every time a write of skills needs approval, showing the file edits, with no answer
	// that lasts. nil where nobody can be asked
	Gate func(ctx context.Context, gate tools.Gate) error
}

// Scope over the profile of the settings and the folder a session works in, with the backend its commands run on when that is off this
// machine, on no surface: the surface is the session's own, which a caller working for a session sets from it, never from an environment
// other windows and sessions share
func (r *Registry) Scope(cfg *config.Config, cwd string) *Scope {
	s := &Scope{registry: r, Config: cfg, Cwd: cwd}
	if shell, ok := capability[Shell](r); ok {
		s.Remote = shell.Remote(cfg)
	}
	return s
}

// Precedence tiers of skill folders, lowest wins
const (
	TierProject = iota
	TierLocal
	TierCreate
	TierExternal
)

// Folder names never scanned for skills
var excluded = map[string]bool{
	".git": true, ".github": true, ".hub": true, ".archive": true, ".curator_backups": true, ".locks": true, ".icebath-dist": true,
	".venv": true, "venv": true, "node_modules": true, "site-packages": true, "__pycache__": true, ".tox": true, ".nox": true,
	".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".restore-backups": true,
}

// Folders of a skill's supporting files, never skills themselves
var supportDirs = []string{"references", "templates", "assets", "scripts"}

// Skills that can never be disabled or deleted, since the system prompt points at them
var Essential = map[string]bool{"icebath-agent": true}

// Project folders holding a repository's own skills
var projectSkillDirs = []string{filepath.Join(".icebath", "skills"), filepath.Join(".agents", "skills")}

// Folder of the profile
func (s *Scope) Home() string {
	return s.Config.ProfileDir(s.Config.Profile())
}

// The profile's own skills folder
func (s *Scope) Dir() string {
	return filepath.Join(s.Home(), "skills")
}

// Expands ~ and environment variables in a configured path, a relative one taken from the profile's folder
func (s *Scope) path(entry string) string {
	p := fsx.ExpandHome(s.expandVars(s.expanded(entry)))
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.Home(), p)
	}
	return fsx.Resolved(p)
}

// Entry with every reference of the settings in it, ${NAME} and ${env:NAME}, read as the variable it names, as a value of the settings is
// read for use: an entry written as the settings keep it stands for the folder its variables name
func (s *Scope) expanded(entry string) string {
	if s.Config == nil {
		return entry
	}
	return cast.ToString(s.Config.Expanded(entry))
}

// Variables of the profile's environment in a value replaced, those it has not set left as they are
func (s *Scope) expandVars(value string) string {
	return os.Expand(value, func(name string) string {
		if v, ok := s.Config.LookupEnv(name); ok {
			return v
		}
		return "${" + name + "}"
	})
}

// Whether the path is a symlink or a junction a recursive delete could leave the tree through
func redirect(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && (info.Mode()&os.ModeSymlink != 0 || runtime.GOOS == "windows" && info.Mode()&os.ModeIrregular != 0)
}

// Configured extra skill folders that exist, without repeats or the profile's own folder
func (s *Scope) External() []string {
	folders, _ := s.ExternalWritten()
	return folders
}

// The extra skill folders as External finds them, and each as a user is told it: the folder, or the entry of the settings that names it
// as the settings write it where that entry holds a reference, ${NAME} and all, so nothing told shows the value of a variable it names
func (s *Scope) ExternalWritten() (folders, told []string) {
	local := fsx.Resolved(s.Dir())
	used, written := list(s.Config.Get(skillsconfig.ExternalDirs)), list(s.Config.Written(skillsconfig.ExternalDirs))
	for i, entry := range used {
		p := s.path(entry)
		if p == local || slices.Contains(folders, p) || !fsx.IsDir(p) {
			continue
		}
		// An entry is told by the entry written in its place, or by the one written reference the whole list comes from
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

// CreateDir returns the folder for new skills when it is not the profile's own folder.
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

// CreateDisplay returns the folder where new skills are created, in full, and a folder the settings give as a variable reference is shown
// the way the settings write it.
func (s *Scope) CreateDisplay() string {
	if dir := s.CreateDir(); dir != "" {
		if written := strings.TrimSpace(cast.ToString(s.Config.Written(skillsconfig.CreateDir))); config.Referencing(written) {
			return strings.TrimSuffix(written, "/") + "/"
		}
		return filepath.Clean(dir) + "/"
	}
	return filepath.Clean(s.Dir()) + "/"
}

// One skill folder with its precedence
type root struct {
	tier int
	dir  string
}

// Every skill folder in precedence order: the trusted project's, the profile's, the create folder, the extra ones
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

// Roots a lookup searches: every root, the profile's own only when it exists
func (s *Scope) searched() []root {
	return slices.DeleteFunc(s.roots(true), func(r root) bool { return r.tier == TierLocal && !fsx.Exists(r.dir) })
}

// Skill folders in precedence order, without the project's
func (s *Scope) Dirs() []string {
	var out []string
	for _, r := range s.roots(false) {
		out = append(out, r.dir)
	}
	return out
}

// Nearest folder above the working folder holding .git, none when there is none or it is the user's home folder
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

// Whether the project folder is one the user trusts with its own skills
func (s *Scope) Trusted(root string) bool {
	root = fsx.Resolved(root)
	for _, entry := range list(s.Config.Get(skillsconfig.TrustedProjectDirs)) {
		if s.path(entry) == root {
			return true
		}
	}
	return false
}

// Project root of the working folder when project skills are on and its trust is as asked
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

// Skill folders of a project that exist, never the profile's own folder
func (s *Scope) projectDirs(root string) []string {
	local := fsx.Resolved(s.Dir())
	var out []string
	for _, sub := range projectSkillDirs {
		if dir := filepath.Join(root, sub); fsx.IsDir(dir) && fsx.Resolved(dir) != local {
			out = append(out, fsx.Resolved(dir))
		}
	}
	return out
}

// Skill folders of the trusted project the session works in
func (s *Scope) ProjectDirs() []string {
	root := s.project(true)
	if root == "" {
		return nil
	}
	return s.projectDirs(root)
}

// Project the session works in, whether it is trusted, and how many skills it keeps in its own folder. None when project skills are off or
// the folder is in no project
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

// Whether the path lies in an extra skill folder or a trusted project's, which belong to others and are never changed by maintenance
func (s *Scope) ExternalPath(p string) bool {
	return s.Origins().ExternalPath(p)
}

// Disabled skill names: the global list and the surface's, never the essential skills
func (s *Scope) Disabled() map[string]bool {
	out := namesOf(s.Config.Get(skillsconfig.Disabled))
	if s.Platform != "" {
		perPlatform, _ := s.Config.Get(skillsconfig.PlatformDisabled).(map[string]any)
		for name := range namesOf(perPlatform[appOf(s.Platform)]) {
			out[name] = true
		}
	}
	for name := range Essential {
		delete(out, name)
	}
	return out
}

// Names of a configured list: a list, one name, or a mapping's keys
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

// Platform a skill names, as the platform of this machine is spelled
var platformNames = map[string]string{"macos": "darwin", "linux": "linux", "windows": "win32"}

// This machine's platform as skills spell it: linux, darwin, win32, otherwise the name Go knows it by. Android's Termux, a Linux userland,
// is linux
func platform() string {
	switch runtime.GOOS {
	case "windows":
		return "win32"
	case "android":
		return "linux"
	}
	return runtime.GOOS
}

// Whether a skill declaring the platforms runs on this machine, none meaning all. A name matches this platform's start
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
		if mapped, ok := platformNames[name]; ok {
			name = mapped
		}
		if strings.HasPrefix(platform(), name) {
			return true
		}
	}
	return false
}

// Whether a skill runs on this machine's platform
func Supported(fm Frontmatter) bool {
	return platformMatches(fm["platforms"])
}

// Whether any environment a skill declares is the one it runs in, none meaning all, unknown names counting as present: a kanban one for a
// session of the board or one offered its tools, a container or s6 one for this machine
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

// Whether this machine is a container: what every profile and session of this process shares, read from the machine and the variable
// Kubernetes gives every process of a pod once, since neither changes while the process runs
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

// Whether every app a skill requires is known and can be offered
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
		if declared, offerable := apps.App(name); !declared || !offerable {
			return false
		}
	}
	return true
}

// Whether a skill can be offered here at all: its platforms, environments and apps
func (s *Scope) compatible(fm Frontmatter) bool {
	return platformMatches(fm["platforms"]) && s.environmentMatches(fm) && s.appsMatch(fm)
}

// Whether a skill's conditions let it show: its surfaces, and the tools and toolsets it requires or stands in for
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

// Whether a path has an excluded folder in it, or lies in a support folder of a skill
func excludedPath(p string) bool {
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if excluded[part] {
			return true
		}
	}
	return supportPath(p)
}

// Whether a path lies under a support folder directly inside a skill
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

// Walks a tree following symlinked folders, each real folder once, skipping excluded folders and the support folders of a skill,
// visiting each folder's files. The record keeps each folder read with its time, taken before it is read, and each link looked through
func walk(dir string, seen map[string]bool, record *folderWalk, visit func(folder string, files []string)) {
	real := fsx.Resolved(dir)
	if seen[real] {
		return
	}
	seen[real] = true
	folder := folderTime{path: dir}
	if fsx.IsDir(dir) {
		version, settled := fsx.Settled(dir)
		folder.version, folder.there = version, true
		record.settled = record.settled && settled
	}
	record.folders = append(record.folders, folder)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var dirs, files []string
	for _, entry := range entries {
		name := entry.Name()
		linked := entry.Type()&os.ModeSymlink != 0
		isDir := entry.IsDir() || linked && fsx.IsDir(filepath.Join(dir, name))
		if linked {
			record.links = append(record.links, linkKind{path: filepath.Join(dir, name), dir: isDir})
		}
		if isDir {
			dirs = append(dirs, name)
			continue
		}
		files = append(files, name)
	}
	slices.Sort(dirs)
	slices.Sort(files)
	skill := slices.Contains(files, "SKILL.md")
	visit(dir, files)
	for _, name := range dirs {
		if excluded[name] || skill && slices.Contains(supportDirs, name) {
			continue
		}
		walk(filepath.Join(dir, name), seen, record, visit)
	}
}

// Whether every path is the same skill: one file resolved, or the same bytes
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
