package terminal

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Where a sandbox keeps the profile folder's files when its backend says nothing else
const SandboxProfile = "/root/.icebath"

// A host file and where a sandbox sees it
type Mount struct {
	Host    string
	Sandbox string
	// Both paths as a person is told them, where a setting names the file: its path as the setting writes it, every ${NAME} kept. Empty
	// for a mount no setting names in words of its own, which is told as it is
	ShownHost, ShownSandbox string
}

// Host and sandbox paths of the mount as a person is told them
func (m Mount) Told() (string, string) {
	return cmp.Or(m.ShownHost, m.Host), cmp.Or(m.ShownSandbox, m.Sandbox)
}

// Credential files the profile hands its remote sandboxes: the files the credential files setting names under the profile folder that
// exist there, each under SandboxProfile; an absolute path or one leaving the folder is refused. Each is told by its path as the setting
// writes it
func CredentialFiles(cfg *config.Config) []Mount {
	dir := cfg.ProfileDir(cfg.Profile())
	used := cfg.GetStringSlice(terminalconfig.CredentialFiles)
	said := Said{}
	said.Add(used, cast.ToStringSlice(cfg.Written(terminalconfig.CredentialFiles)))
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

// Regular file at a path relative to the profile folder dir, resolved through links; an absolute path or one leaving the folder is
// refused with the message, which names the path as told, the path as the setting that names it writes it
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

// What the skills a session can use need of a sandbox
type Skills struct {
	// The profile's own skill folder, the extra ones and the trusted project's
	Own      string
	External []string
	// The extra folders as a person is told them, each in the place of the folder of External it stands for: the entry of the settings that
	// names it as the settings write it where that holds a reference, else the folder
	ShownExternal []string
	Project       []string
	// Credential files of the profile folder the session's skills read, by path in it
	Files []string
}

// Caches of secret values and the sidecar token, relative to the profile folder
var SecretCaches = []string{"bws_cache.json", "bws_cache.enc.json", "op_cache.json", "photon-sidecar.json", "cache/bws_cache.json", "cache/bws_cache.enc.json",
	"cache/op_cache.json", "runtime/photon-sidecar.json"}

// Credential stores of the profile folder a sandbox is never handed for a skill, which mounts its own service token, never the master keys,
// and the file tools never read
var CredentialStores = append([]string{"auth.json", "auth.lock", ".anthropic_oauth.json", ".env", ".op.env", "webhook_subscriptions.json", "auth/google_oauth.json",
	"vault/vault.key", "vault/vault.json.enc", "vault/vault.keyref", "proxy/ca.key", "proxy/management.token", "server.bin"}, SecretCaches...)

// Whether the resolved host path is one of the profile folder's credential stores
func credentialStore(dir, host string) bool {
	for _, name := range CredentialStores {
		if host == fsx.Written(filepath.Join(dir, filepath.FromSlash(name))) {
			return true
		}
	}
	return false
}

// Files and folders of the profile a sandbox is handed read only, and where it sees each under base, its profile folder. Files: the
// credential files the session's skills read, then those the settings name. Folders: the skill folders, the profile's own as skills, the
// extra ones as external_skills/<n> and the trusted project's as project_skills/<n>, then the cache folders of CacheDirs, made when missing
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
		if credentialStore(dir, host) {
			log.Warn().Str("path", rel).Msg("credential_files: refused a credential store the agent is denied from reading. A skill may " +
				"mount its own service token, not the master key files")
			continue
		}
		add(&files, Mount{Host: host, Sandbox: base + "/" + filepath.ToSlash(rel)})
	}
	for _, mount := range CredentialFiles(cfg) {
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
			log.Debug().Str("path", host).Err(err).Msg("Could not make a cache folder a sandbox is handed")
			continue
		}
		folder(host, base+"/"+cache, host)
	}
	return files, folders
}

// Folders of the profile, relative to its folder, that a sandbox is handed under the backend's Home: the caches tools save files in for
// the agent to read, such as the full text of a web page
var CacheDirs = []string{"cache/documents", "cache/images", "cache/audio", "cache/videos", "cache/screenshots", "cache/web", "cache/delegation",
	"cache/spillover", "cache/terminal-output", "cache/generated", "cache/computer_use", "images", "attachments", "composer-pastes"}

// Whether the commands of the profile's backend see files of their own rather than those of this computer, so a path they name is
// no path here
func (t *Terminal) Sandboxed(cfg *config.Config) bool {
	backend, err := t.Configured(cfg)
	return err == nil && (backend.Home != "" || backend.Container || backend.Remote)
}

// File of this computer a path the commands of the profile's backend named stands for, where it names a file of the profile's caches:
// as the sandbox sees the cache, or by the path it has here. Empty for a path outside the caches
func (t *Terminal) Hosted(cfg *config.Config, named string) string {
	dir := cfg.ProfileDir(cfg.Profile())
	if backend, err := t.Configured(cfg); err == nil && backend.Home != "" {
		clean := path.Clean(filepath.ToSlash(named))
		home := strings.TrimRight(backend.Home, "/")
		for _, cache := range CacheDirs {
			root := home + "/" + cache
			if strings.HasPrefix(clean, root+"/") {
				return filepath.Join(dir, filepath.FromSlash(cache), filepath.FromSlash(clean[len(root)+1:]))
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

// Path the commands of the profile's backend see a file of the profile's caches at: where the backend's Home holds the cache folder in
// a sandbox, its sandboxes that keep copies brought up to date first; the host path itself where host paths hold or the file is in no
// cache folder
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
					return path.Join(backend.Home, cache, filepath.ToSlash(rel))
				}
			}
		}
	}
	return host
}
