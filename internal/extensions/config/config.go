package config

import "time"

// Settings of the extensions a profile installed, and those of each extension under extensions.<name>
const (
	Key = "extensions"
	// Updates go in without asking when they ask nothing of the user: what an extension may do stays within what was agreed, no value is
	// missing, nothing is built and the scan flags nothing
	AutoApply = Key + ".auto_apply"
	// How often the installed extensions are checked for updates
	UpdateCheck = Key + ".update_check"
	// Longest a download or build of an extension may take, and an extension's start
	DownloadLimit = Key + ".download_limit"
	LoadLimit     = Key + ".load_limit"
	// Command an extension's program runs under, such as a sandbox
	Launcher = Key + ".launcher"
	// Extensions are checked for risky code as they are installed and updated
	Scan = Key + ".scan"
	// What extensions write goes to the log as warnings
	Debug = Key + ".debug"
	// Address of the catalog document of extensions
	CatalogURL = Key + ".catalog_url"
	// Extensions a project keeps in its own folder load in the sessions working there, each once the user allows it
	Projects = Key + ".projects"
	// How long the code of a project's extension runs once no session works in the project
	ProjectIdle = Key + ".project_idle"
	// Agent tools the background runs of each extension may use beside its own, by the extension's name
	ForkTools = Key + ".fork_tools"
)

// Time one extension may take to start unless the settings say otherwise
const DefaultLoadLimit = 10 * time.Second

// Names of the settings of the area itself, which no extension may take as its name
var Own = []string{"auto_apply", "update_check", "download_limit", "load_limit", "launcher", "scan", "debug", "catalog_url", "projects",
	"project_idle", "fork_tools"}

// Setting every extension has under its own section, extensions.<name>: whether it loads
const Enabled = "enabled"

// Section under an extension's own settings holding the models its image services draw with, a name no setting of the extension may take
const Images = "images"

// Section under an extension's own settings holding the models its video services make videos with, a name no setting of the extension
// may take
const Videos = "videos"

// Sections under an extension's own settings holding what its voices speak with and what its recognizers hear with, names no setting of
// the extension may take
const (
	Voices      = "voices"
	Recognizers = "recognizers"
)

// Section under an extension's own settings holding what the user allows it to reach through the requests it is granted, such as the MCP
// servers it may call: a name no setting of the extension may take, and settings the extension never writes itself
const Allowed = "allowed"

// Names under an extension's own settings that icebath keeps, which no setting the extension declares may take and the extension never
// writes
var Reserved = []string{Enabled, Images, Videos, Voices, Recognizers, Allowed}

// Setting of what the user allows the extension with the name to reach through one kind of request, under its section Allowed
func Allow(name, word string) string {
	return Of(name, Allowed) + "." + word
}

// Section of the extension with the name, its own settings beside whether it loads
func Section(name string) string {
	return Key + "." + name
}

// Setting of the extension with the name
func Of(name, setting string) string {
	return Section(name) + "." + setting
}
