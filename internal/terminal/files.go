package terminal

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// SandboxProfile is the default sandbox path for profile files.
const SandboxProfile = "/root/.icebath"

// Mount pairs a host path with its sandbox mount path.
type Mount struct {
	Host    string
	Sandbox string
	// Display paths preserving config variable references (${NAME}), or empty to display the resolved paths.
	ShownHost, ShownSandbox string
}

// Display host and sandbox paths for the mount.
func (m Mount) Told() (string, string) {
	return cmp.Or(m.ShownHost, m.Host), cmp.Or(m.ShownSandbox, m.Sandbox)
}

// CredentialFiles returns sandbox mounts under SandboxProfile for valid relative files configured in credential_files.
func CredentialFiles(cfg *config.Config) []Mount {
	dir := cfg.ProfileDir(cfg.Profile())
	said := Said{}
	used := said.Items(cfg.Items(terminalconfig.CredentialFiles))
	var mounts []Mount
	for _, rel := range used {
		told := strings.TrimSpace(said.Say(rel))
		if rel = strings.TrimSpace(rel); rel == "" {
			continue
		}
		host, ok := profileFile(dir, rel, told, "credential_files: rejected absolute config path",
			"credential_files: rejected config path traversal")
		if !ok {
			continue
		}
		mount := Mount{Host: host, Sandbox: SandboxProfile + "/" + filepath.ToSlash(rel)}
		if told != rel {
			mount.ShownHost, mount.ShownSandbox = filepath.Join(dir, told), SandboxProfile+"/"+filepath.ToSlash(told)
		}
		if !slices.ContainsFunc(mounts, func(m Mount) bool { return m.Sandbox == mount.Sandbox }) {
			mounts = append(mounts, mount)
		}
	}
	return mounts
}

// profileFile resolves a relative file inside dir, logging and rejecting absolute paths or directory traversal.
func profileFile(dir, rel, told, absolute, traversal string) (string, bool) {
	if filepath.IsAbs(rel) {
		log.Warn().Str("path", told).Msg(absolute)
		return "", false
	}
	host := filepath.Join(dir, rel)
	if !fsx.Within(host, dir) {
		log.Warn().Str("path", told).Msg(traversal)
		return "", false
	}
	host = fsx.Resolved(host)
	if !fsx.IsFile(host) {
		return "", false
	}
	return host, true
}

// Skills describes skill directories and credential files required by a session in a sandbox.
type Skills struct {
	// Profile, external, and trusted project skill directories.
	Own      string
	External []string
	// Display paths for External preserving config references where present.
	ShownExternal []string
	Project       []string
	// Relative paths of profile credential files read by active skills.
	Files []string
	// Resolved directories for user-locked skills (or all skills if the lock record cannot be read). Sync-back never creates,
	// replaces, or modifies files inside these directories.
	Locked []string
}

// Homes returns the home folders of this computer whose credential locations are withheld, with links resolved: the user's home, the
// home folder used by the profile's commands, and the profile's own home folder when it exists.
func Homes(cfg *config.Config) []string {
	user, _ := os.UserHomeDir()
	var out []string
	for _, home := range []string{user, RealHome(cfg, nil), filepath.Join(cfg.ProfileDir(cfg.Profile()), "home")} {
		if home == "" || !fsx.IsDir(home) {
			continue
		}
		if resolved := fsx.Resolved(home); !slices.Contains(out, resolved) {
			out = append(out, resolved)
		}
	}
	return out
}

// credentialStore reports whether host (symlinks resolved) is a credential location or a session store of the profile folder dir, or a
// credential location of a home folder, or lies inside one. A file its plugin declares mountable, sitting itself where it was declared,
// is allowed, because a skill's own sandboxed scripts are its intended consumer; comparing against the resolved file path instead would
// follow the same planted link, so a mountable name symlinked at .env would pass.
func credentialStore(cfg *config.Config, dir, host string) bool {
	for _, file := range cfg.CredentialFiles() {
		if file.Mountable && filepath.Dir(host) == fsx.Written(filepath.Join(dir, filepath.FromSlash(path.Dir(file.Path)))) &&
			filepath.Base(host) == path.Base(file.Path) {
			return false
		}
	}
	if cfg.Secrets().Held(host, Homes(cfg), []string{dir, cfg.Dir()}) {
		return true
	}
	for _, store := range config.ProtectedStores {
		if fsx.Within(host, fsx.Written(filepath.Join(dir, filepath.FromSlash(store)))) {
			return true
		}
	}
	return false
}

// Builds read-only file and directory mounts under base for skill files, configured credentials, skill directories, and CacheDirs.
func Handed(cfg *config.Config, base string, skills Skills) (files, folders []Mount) {
	base = strings.TrimRight(base, "/")
	dir := cfg.ProfileDir(cfg.Profile())
	add := func(list *[]Mount, mount Mount) {
		if !slices.ContainsFunc(files, func(m Mount) bool { return m.Sandbox == mount.Sandbox }) &&
			!slices.ContainsFunc(folders, func(m Mount) bool { return m.Sandbox == mount.Sandbox }) {
			*list = append(*list, mount)
		}
	}
	needed := slices.Clone(skills.Files)
	slices.Sort(needed)
	for _, rel := range slices.Compact(needed) {
		if rel = strings.TrimSpace(rel); rel == "" {
			continue
		}
		host, ok := profileFile(dir, rel, rel, "credential_files: rejected absolute path (must be relative to the profile folder)",
			"credential_files: rejected path traversal")
		if !ok {
			continue
		}
		if credentialStore(cfg, dir, host) {
			log.Warn().Str("path", rel).Msg("credential_files: refused protected credential store; skills may mount service tokens but not master key files")
			continue
		}
		add(&files, Mount{Host: host, Sandbox: base + "/" + filepath.ToSlash(rel)})
	}
	for _, mount := range CredentialFiles(cfg) {
		if credentialStore(cfg, dir, mount.Host) {
			told, _ := mount.Told()
			log.Warn().Str("path", told).Msg("credential_files: refused configured protected credential store")
			continue
		}
		handed := Mount{Host: mount.Host, Sandbox: strings.Replace(mount.Sandbox, SandboxProfile, base, 1), ShownHost: mount.ShownHost}
		if mount.ShownSandbox != "" {
			handed.ShownSandbox = strings.Replace(mount.ShownSandbox, SandboxProfile, base, 1)
		}
		add(&files, handed)
	}
	folder := func(host, sandbox, shown string) {
		if host != "" && fsx.IsDir(host) {
			mount := Mount{Host: host, Sandbox: sandbox}
			if shown != host {
				mount.ShownHost = shown
			}
			add(&folders, mount)
		}
	}
	// Always include the profile's own skills folder alongside cache folders so even a profile without skills yet syncs newly created skills back.
	if skills.Own != "" {
		if err := os.MkdirAll(skills.Own, 0o755); err != nil {
			log.Debug().Str("path", skills.Own).Err(err).Msg("Failed to create the profile skills folder")
		}
	}
	folder(skills.Own, base+"/skills", skills.Own)
	for i, external := range skills.External {
		shown := external
		if i < len(skills.ShownExternal) && skills.ShownExternal[i] != "" {
			shown = skills.ShownExternal[i]
		}
		folder(external, fmt.Sprintf("%s/external_skills/%d", base, i), shown)
	}
	for i, project := range skills.Project {
		folder(project, fmt.Sprintf("%s/project_skills/%d", base, i), project)
	}
	for _, cache := range CacheDirs {
		host := filepath.Join(dir, filepath.FromSlash(cache))
		if err := os.MkdirAll(host, 0o755); err != nil {
			log.Debug().Str("path", host).Err(err).Msg("Failed to create sandbox cache directory")
			continue
		}
		folder(host, base+"/"+cache, host)
	}
	return files, folders
}

// CacheDirs lists profile-relative cache directories mounted under the profile's sandbox folder (Backend.ProfileHome). pastes holds the
// long pastes ProfileService.CollapsePaste saves, which a message names for the agent to read.
var CacheDirs = []string{"cache/documents", "cache/images", "cache/audio", "cache/videos", "cache/screenshots", "cache/web", "cache/delegation",
	"cache/spillover", "cache/pruned", "cache/terminal-output", "cache/generated", "cache/computer_use", "images", "attachments", "pastes"}

// Sandboxed reports whether the configured backend uses an isolated filesystem or remote host.
func (t *Terminal) Sandboxed(cfg *config.Config) bool {
	backend, err := t.Configured(cfg)
	return err == nil && (backend.Home != "" || backend.Container || backend.Remote)
}

// Hosted maps a sandbox or host cache path back to its host file path, or returns empty if outside CacheDirs. Sandbox paths match
// against Backend.ProfileHome directly and, when ~ is used, against each running environment's resolved sandbox home so absolute paths
// printed by commands map identically to ~ paths. When no environment is running, only the configured form is matched.
func (t *Terminal) Hosted(cfg *config.Config, named string) string {
	dir := cfg.ProfileDir(cfg.Profile())
	if backend, err := t.Configured(cfg); err == nil && backend.Home != "" {
		clean := path.Clean(filepath.ToSlash(named))
		folder := strings.TrimRight(backend.ProfileHome(cfg), "/")
		if host := cached(dir, folder, clean); host != "" {
			return host
		}
		if strings.HasPrefix(folder, "~") || strings.HasPrefix(clean, "~") {
			for _, home := range t.sandboxHomes(cfg, backend) {
				placed, ok := rooted(folder, home)
				at, fine := rooted(clean, home)
				if !ok || !fine {
					continue
				}
				if host := cached(dir, strings.TrimRight(path.Clean(placed), "/"), path.Clean(at)); host != "" {
					return host
				}
			}
		}
	}
	if filepath.IsAbs(named) {
		for _, cache := range CacheDirs {
			if fsx.Below(filepath.Clean(named), filepath.Join(dir, filepath.FromSlash(cache))) {
				return filepath.Clean(named)
			}
		}
	}
	return ""
}

// cached returns the file on this computer that at, a clean sandbox path, stands for when it lies in a media cache folder (CacheDirs) of
// folder, the profile's sandbox folder written without a trailing slash, or empty when it lies anywhere else.
func cached(dir, folder, at string) string {
	for _, cache := range CacheDirs {
		if named, ok := strings.CutPrefix(at, folder+"/"+cache+"/"); ok && named != "" {
			return filepath.Join(dir, filepath.FromSlash(cache), filepath.FromSlash(named))
		}
	}
	return ""
}

// sandboxHomes returns the sandbox user's home, cleaned, of each environment cfg's profile keeps running on backend.
func (t *Terminal) sandboxHomes(cfg *config.Config, backend Backend) []string {
	t.mu.Lock()
	var envs []Environment
	for _, k := range t.kept {
		if k.backend.Name == backend.Name && k.config.Profile() == cfg.Profile() {
			envs = append(envs, k.env)
		}
	}
	t.mu.Unlock()
	var homes []string
	for _, env := range envs {
		if home := strings.TrimSpace(env.SandboxHome()); strings.HasPrefix(home, "/") && !slices.Contains(homes, path.Clean(home)) {
			homes = append(homes, path.Clean(home))
		}
	}
	slices.Sort(homes)
	return homes
}

// Shared returns the host folder mounted into a session's sandbox for dir along with its sandbox path.
// Both are empty when cfg's backend does not mount a local host folder (such as local, remote, or hosted sandboxes).
// Uses configuration alone so it works before the sandbox starts.
func (t *Terminal) Shared(cfg *config.Config, dir string) (host, sandbox string) {
	backend, err := t.Configured(cfg)
	if err != nil || backend.Mount == nil || dir == "" {
		return "", ""
	}
	if _, hosted := Hosted(cfg); hosted {
		return "", ""
	}
	return backend.Mount(cfg, dir)
}

// Visible maps a host file path inside CacheDirs to its sandbox path (syncing sandbox copies first), or returns host unchanged.
func (t *Terminal) Visible(cfg *config.Config, host string) string {
	backend, err := t.Configured(cfg)
	if err != nil || backend.Home == "" {
		return host
	}
	dir := cfg.ProfileDir(cfg.Profile())
	for _, candidate := range []string{host, fsx.Written(host)} {
		for _, cache := range CacheDirs {
			root := filepath.Join(dir, filepath.FromSlash(cache))
			for _, base := range []string{root, fsx.Written(root)} {
				if rel, err := filepath.Rel(base, candidate); err == nil && filepath.IsLocal(rel) {
					t.push(cfg)
					return path.Join(backend.ProfileHome(cfg), cache, filepath.ToSlash(rel))
				}
			}
		}
	}
	return host
}

// VisibleIn rewrites every path in text of a file in a cache folder of cfg's profile (CacheDirs), as this computer spells it, into the
// path the sandbox of cfg's backend sees, as Visible does for one path, and returns text unchanged when commands run on this computer.
// A message that names a collapsed paste names its file this way.
func (t *Terminal) VisibleIn(cfg *config.Config, text string) string {
	backend, err := t.Configured(cfg)
	if err != nil || backend.Home == "" || text == "" {
		return text
	}
	shown := visibleIn(text, cfg.ProfileDir(cfg.Profile()), backend.ProfileHome(cfg))
	if shown != text {
		t.push(cfg)
	}
	return shown
}

// visibleIn rewrites in text each spelling of a cache folder of the profile folder dir, followed by a separator, into the same folder
// under the sandbox folder home.
func visibleIn(text, dir, home string) string {
	for _, cache := range CacheDirs {
		root := filepath.Join(dir, filepath.FromSlash(cache))
		sandbox := path.Join(home, cache) + "/"
		for _, spelled := range slices.Compact([]string{root, fsx.Written(root)}) {
			for _, separator := range slices.Compact([]string{string(filepath.Separator), "/"}) {
				text = strings.ReplaceAll(text, spelled+separator, sandbox)
			}
		}
	}
	return text
}

// safeCopies keeps a symlink-free copy of each skill folder that holds a symlink. A copy is reused while the folder is unchanged, so
// every sandbox mounts the same one; a changed folder gets a new copy, and the earlier one stays until Close because a live sandbox may
// still mount it.
type safeCopies struct {
	mu     sync.Mutex
	copies map[string]safeCopy
	// Earlier copies of changed folders, removed on Close.
	stale []string
}

// safeCopy is one sanitized copy and the signature of the folder it was made from.
type safeCopy struct {
	path, signature string
}

// SafeSkills returns folders with every skill folder that contains a symlink replaced by a temporary copy of its regular files. A bind
// mount follows symlinks, so a link in a skill folder would hand the sandbox whatever file on this computer it points at; a folder
// without symlinks is mounted as it is.
func (t *Terminal) SafeSkills(folders []Mount) []Mount {
	out := make([]Mount, 0, len(folders))
	for _, mount := range folders {
		if skillMount(mount.Sandbox) {
			safe := t.safeSkills.copy(mount.Host)
			if safe == "" {
				continue
			}
			if safe != mount.Host {
				mount.Host, mount.ShownHost = safe, ""
			}
		}
		out = append(out, mount)
	}
	return out
}

// skillMount reports whether sandbox is where Handed mounts a skill folder.
func skillMount(sandbox string) bool {
	return path.Base(sandbox) == "skills" || slices.Contains([]string{"external_skills", "project_skills"}, path.Base(path.Dir(sandbox)))
}

// copy returns dir directly if it has no symlinks, or a sanitized copy skipping symlinks and excluded upload entries
// (reusing the existing copy if dir is unchanged, or creating a new one otherwise).
func (c *safeCopies) copy(dir string) string {
	var links []string
	sum := sha256.New()
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		// Bookkeeping folders are left out of the copy but not of this walk: a link anywhere would reach the sandbox through the mount.
		rel, _ := filepath.Rel(dir, p)
		if d.Type()&fs.ModeSymlink != 0 {
			links = append(links, p)
			target, _ := os.Readlink(p)
			fmt.Fprintf(sum, "l\x00%s\x00%s\n", rel, target)
			return nil
		}
		if info, err := d.Info(); err == nil {
			fmt.Fprintf(sum, "%s\x00%s\x00%d\x00%d\n", info.Mode(), rel, info.Size(), info.ModTime().UnixNano())
		}
		return nil
	})
	if len(links) == 0 {
		return dir
	}
	signature := hex.EncodeToString(sum.Sum(nil))
	c.mu.Lock()
	existing, kept := c.copies[dir]
	c.mu.Unlock()
	if kept && existing.signature == signature && fsx.IsDir(existing.path) {
		return existing.path
	}
	for _, link := range links {
		target, _ := os.Readlink(link)
		log.Warn().Str("link", link).Str("target", target).Msg("credential_files: skipping symlink in skills folder")
	}
	safe, err := os.MkdirTemp("", "icebath-skills-safe-")
	if err != nil {
		log.Warn().Err(err).Str("folder", dir).Msg("credential_files: could not create a symlink-free skills copy, so the folder is not mounted")
		return ""
	}
	shaped := map[string]bool{}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(dir, p)
		if relErr != nil {
			return nil
		}
		left := p != dir && (skipped(d.Name(), false) || shaped[filepath.Dir(p)] && gitDirName(fsx.FoldAll(d.Name())))
		switch {
		case left && d.IsDir():
			return filepath.SkipDir
		case left:
			return nil
		case d.IsDir():
			shaped[p] = shapedFolder(p)
			os.MkdirAll(filepath.Join(safe, rel), 0o755)
		case d.Type().IsRegular():
			if err := fsx.Copy(p, filepath.Join(safe, rel)); err != nil {
				log.Debug().Err(err).Str("file", p).Msg("credential_files: could not copy a skill file")
			}
		}
		return nil
	})
	c.mu.Lock()
	if c.copies == nil {
		c.copies = map[string]safeCopy{}
	}
	if old, ok := c.copies[dir]; ok {
		c.stale = append(c.stale, old.path)
	}
	c.copies[dir] = safeCopy{path: safe, signature: signature}
	c.mu.Unlock()
	log.Info().Str("copy", safe).Str("folder", dir).Msg("credential_files: created a symlink-free skills copy")
	return safe
}

// removeAll deletes every sanitized copy.
func (c *safeCopies) removeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, copied := range c.copies {
		os.RemoveAll(copied.path)
	}
	for _, copied := range c.stale {
		os.RemoveAll(copied)
	}
	c.copies, c.stale = nil, nil
}
