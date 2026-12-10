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

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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
}

// SecretCaches lists secret-cache paths relative to the profile directory.
var SecretCaches = []string{"bws_cache.json", "bws_cache.enc.json", "op_cache.json", "photon-sidecar.json", "cache/bws_cache.json", "cache/bws_cache.enc.json",
	"cache/op_cache.json", "runtime/photon-sidecar.json"}

// CredentialStores lists profile credential stores withheld from sandboxes and file tools.
var CredentialStores = append([]string{"auth.json", "auth.lock", ".anthropic_oauth.json", ".env", ".op.env", "webhook_subscriptions.json", "auth/google_oauth.json",
	"vault/vault.key", "vault/vault.json.enc", "vault/vault.keyref", "proxy/ca.key", "proxy/management.token", "server.bin"}, SecretCaches...)

// credentialStore reports whether host matches a protected profile credential store.
func credentialStore(dir, host string) bool {
	for _, name := range CredentialStores {
		if host == fsx.Written(filepath.Join(dir, filepath.FromSlash(name))) {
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
		if credentialStore(dir, host) {
			log.Warn().Str("path", rel).Msg("credential_files: refused protected credential store; skills may mount service tokens but not master key files")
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
			log.Debug().Str("path", host).Err(err).Msg("Failed to create sandbox cache directory")
			continue
		}
		folder(host, base+"/"+cache, host)
	}
	return files, folders
}

// CacheDirs lists profile-relative cache directories mounted under the backend's Home.
var CacheDirs = []string{"cache/documents", "cache/images", "cache/audio", "cache/videos", "cache/screenshots", "cache/web", "cache/delegation",
	"cache/spillover", "cache/terminal-output", "cache/generated", "cache/computer_use", "images", "attachments", "composer-pastes"}

// Sandboxed reports whether the configured backend uses an isolated filesystem or remote host.
func (t *Terminal) Sandboxed(cfg *config.Config) bool {
	backend, err := t.Configured(cfg)
	return err == nil && (backend.Home != "" || backend.Container || backend.Remote)
}

// Hosted maps a sandbox or host cache path back to its host file path, or returns empty if outside CacheDirs.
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
					return path.Join(backend.Home, cache, filepath.ToSlash(rel))
				}
			}
		}
	}
	return host
}
