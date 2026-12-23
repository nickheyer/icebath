package config

import (
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// ProtectedStores lists the session history stores of a profile or icebath folder, as slash-separated paths relative to it, that file and
// shell tools must not overwrite or delete without confirmation. Credential stores are protected through Secrets.
var ProtectedStores = []string{"sessions.db", "state.db", "sessions"}

// ownStores lists icebath's own credential stores in a profile or icebath folder, as slash-separated paths relative to it: sign-ins and
// their lock, the keys files, webhook secrets, a credentials file, MCP sign-in tokens, paired chat users, the credential vault and its
// files, the egress proxy's key and token, the copied browser profile, the web app's sign-ins, the server each profile's clients use on
// this computer with its password (internal/remote), and the records icebath keeps about each extension, such as its sign-ins.
var ownStores = []string{"auth.json", "auth.lock", ".env", ".op.env", "webhook_subscriptions.json", "credentials", "mcp-tokens", "pairing",
	"vault", "vault/vault.key", "vault/vault.json.enc", "vault/vault.keyref", "proxy/ca.key", "proxy/management.token", "browser-profile",
	"webapp", "server.json", "extension-state"}

// placedStores are the stores of ownStores whose names are common outside icebath (a vault, webapp or browser profile folder in a
// project, the server.json another program keeps, an extension's state folder in a project that makes one), so only their place in an
// icebath folder makes them stores. The vault's own files mark it wherever it sits.
var placedStores = []string{"vault", "browser-profile", "webapp", "server.json", "extension-state"}

// homeStores lists where command-line tools keep credentials in a home folder, on every system, as slash-separated paths relative to
// it: SSH and GPG keys, password files of network tools and databases, git and package registry tokens, the folders of cloud,
// container and code host command-line tools, and the system keychains and password stores. A folder's whole tree is credential
// material.
var homeStores = []string{".ssh", ".gnupg", ".netrc", "_netrc", ".pgpass", ".git-credentials", ".npmrc", ".pypirc", ".gem/credentials",
	".cargo/credentials", ".cargo/credentials.toml", ".terraform.d/credentials.tfrc.json", ".aws", ".azure", ".kube", ".docker",
	".config/gcloud", ".gcloud", "AppData/Roaming/gcloud", ".config/gh", "AppData/Roaming/GitHub CLI", ".config/hub", "Library/Keychains",
	".password-store", ".local/share/keyrings"}

// Secrets is every credential location core and the plugins know: icebath's own credential stores and the files plugins declare in a
// profile or icebath folder, and the credential files and folders of a home, the well-known ones and those plugins declare. It is the one
// answer to whether a path holds credentials: file tools, the workspace service, sandbox mounts, files sent to chats, profile exports,
// backups and the shell approval rules all ask it. The zero value knows the locations core names itself.
type Secrets struct {
	// Credential files plugins declare, relative to a profile folder.
	files []string
	// Credential locations plugins declare, relative to a home folder.
	home []string
}

// Secrets returns the credential locations core names and every plugin declares.
func (c *Config) Secrets() Secrets {
	var s Secrets
	for _, file := range c.CredentialFiles() {
		s.files = append(s.files, file.Path)
	}
	for _, held := range c.credentials() {
		for _, place := range held.Home {
			if place = strings.Trim(strings.TrimSpace(filepath.ToSlash(place)), "/"); place != "" && !slices.Contains(s.home, place) {
				s.home = append(s.home, place)
			}
		}
	}
	return s
}

// Stores returns the credential stores of a profile or icebath folder as slash-separated paths relative to it: icebath's own and the
// files plugins declare.
func (s Secrets) Stores() []string {
	return slices.Concat(ownStores, s.files)
}

// Home returns the credential locations of a home folder as slash-separated paths relative to it: the well-known ones and those plugins
// declare.
func (s Secrets) Home() []string {
	return slices.Concat(homeStores, s.home)
}

// Places returns every credential location in homes and folders (icebath and profile folders) as paths of this computer, each as named
// and, when a link leads elsewhere, also where it leads. A location that is a folder covers everything inside it.
func (s Secrets) Places(homes, folders []string) []string {
	var out []string
	add := func(base string, rels []string) {
		if base == "" {
			return
		}
		for _, rel := range rels {
			named := filepath.Join(base, filepath.FromSlash(rel))
			out = append(out, named)
			if real := fsx.Resolved(named); real != named {
				out = append(out, real)
			}
		}
	}
	for _, home := range homes {
		add(home, s.Home())
	}
	for _, folder := range folders {
		add(folder, s.Stores())
	}
	return out
}

// Held reports whether p, an absolute path of this computer, is one of the Places of homes and folders or lies inside one. Paths are
// compared without case where the file system ignores it, so a different spelling cannot slip a credential past.
func (s Secrets) Held(p string, homes, folders []string) bool {
	p = fsx.Fold(filepath.Clean(p))
	return slices.ContainsFunc(s.Places(homes, folders), func(place string) bool { return fsx.Within(p, fsx.Fold(place)) })
}

// Under reports whether p, a slash-separated path of a sandbox or another computer, is a credential location of the home folder home or
// lies inside one. Names are compared without case.
func (s Secrets) Under(p, home string) bool {
	home = strings.TrimSuffix(home, "/")
	if home == "" {
		return false
	}
	p = strings.ToLower(path.Clean(p))
	return slices.ContainsFunc(s.Home(), func(place string) bool {
		root := strings.ToLower(home + "/" + place)
		return p == root || strings.HasPrefix(p, root+"/")
	})
}

// Marked reports whether p, a path of any computer with either separator, names a credential location wherever it sits: its last element
// is an environment file, or a run of its elements is one of the home locations, one of the files plugins declare, or one of icebath's
// own stores whose name is not common elsewhere. Names are compared without case. It serves paths whose home and icebath folders are not
// known: another computer's files, an archive's entries, a sandbox whose home is not known.
func (s Secrets) Marked(p string) bool {
	elements := elementsOf(p)
	if len(elements) == 0 {
		return false
	}
	if redact.EnvFile(elements[len(elements)-1]) {
		return true
	}
	marks := slices.Concat(s.Home(), s.files, slices.DeleteFunc(slices.Clone(ownStores), func(store string) bool {
		return slices.Contains(placedStores, store)
	}))
	for _, mark := range marks {
		run := elementsOf(mark)
		for i := 0; len(run) > 0 && i+len(run) <= len(elements); i++ {
			if slices.Equal(elements[i:i+len(run)], run) {
				return true
			}
		}
	}
	return false
}

// elementsOf returns the lower-cased elements of p, split on either separator.
func elementsOf(p string) []string {
	return strings.FieldsFunc(strings.ToLower(p), func(r rune) bool { return r == '/' || r == '\\' })
}
