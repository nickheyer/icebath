package config

import "time"

// Settings for installed profile extensions, with per-extension settings under extensions.<name>.
const (
	Key = "extensions"
	// Applies updates automatically when permissions are unchanged, required settings are present, no build is needed, and scanning finds no warnings.
	AutoApply = Key + ".auto_apply"
	// Interval between update checks for installed extensions.
	UpdateCheck = Key + ".update_check"
	// Maximum duration allowed for downloading/building or starting an extension.
	DownloadLimit = Key + ".download_limit"
	LoadLimit     = Key + ".load_limit"
	// Wrapper command used to launch an extension process (such as a sandbox).
	Launcher = Key + ".launcher"
	// Scans extensions for risky code during install and update.
	Scan = Key + ".scan"
	// Forwards extension stderr/stdout lines to the main log as warnings.
	Debug = Key + ".debug"
	// URL of the extension catalog JSON document.
	CatalogURL = Key + ".catalog_url"
	// Enables loading extensions from project directories after per-project user approval.
	Projects = Key + ".projects"
	// Idle timeout before stopping a project extension once no session is active in that project.
	ProjectIdle = Key + ".project_idle"
	// Extra agent tools allowed in background runs per extension name.
	ForkTools = Key + ".fork_tools"
)

// DefaultLoadLimit is the default startup timeout for an extension.
const DefaultLoadLimit = 10 * time.Second

// Own lists reserved top-level extension config keys that cannot match an extension name.
var Own = []string{"auto_apply", "update_check", "download_limit", "load_limit", "launcher", "scan", "debug", "catalog_url", "projects",
	"project_idle", "fork_tools"}

// Enabled is the per-extension setting key controlling whether the extension loads.
const Enabled = "enabled"

// Images is the per-extension section storing model assignments for image services; reserved against user settings.
const Images = "images"

// Videos is the per-extension section storing model assignments for video services; reserved against user settings.
const Videos = "videos"

// Per-extension sections storing voice and speech-recognizer assignments; reserved against user settings.
const (
	Voices      = "voices"
	Recognizers = "recognizers"
)

// Allowed is the per-extension section storing user-approved capability targets (such as allowed MCP servers); extensions cannot write it.
const Allowed = "allowed"

// Reserved lists per-extension keys managed by icebath that extensions cannot declare or write.
var Reserved = []string{Enabled, Images, Videos, Voices, Recognizers, Allowed}

// Allow returns the config key for a user-approved capability target under extensions.<name>.allowed.
func Allow(name, word string) string {
	return Of(name, Allowed) + "." + word
}

// Section returns the config section prefix for an extension's settings.
func Section(name string) string {
	return Key + "." + name
}

// Qualified setting key under extensions.<name> returned by Of.
func Of(name, setting string) string {
	return Section(name) + "." + setting
}
