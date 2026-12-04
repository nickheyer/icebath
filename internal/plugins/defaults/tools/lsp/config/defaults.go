package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Language servers",
		About:  "Check edited code with language servers",
		Area:   true,
		Group:  config.GroupAbilities,
		Order:  14,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Checks", About: "Check the files the agent edits for problems, using language servers.", Default: true},
			{Key: InstallWhenNeeded, Title: "Autoinstall", About: "Install a missing language server the first time a file needs it.",
				Help: "When off, the agent offers to install it in /lsp.", Default: false},
			{Key: WaitMode, Title: "Wait", About: "How much diagnostic information to wait for after an edit.", Default: WaitDocument,
				Options: config.Options(
					config.Option{Value: WaitDocument, Title: WaitDocumentTitle, About: "Wait for diagnostics for the edited file"},
					config.Option{Value: WaitFull, Title: WaitFullTitle, About: "Wait longer for more complete diagnostics"},
				)},
			{Key: ExcludeRoots, Title: "Skipped", About: "Folders excluded from code checks.",
				Help: "Enter folder paths or patterns using * as a wildcard.", Default: []string{}, Entry: &config.Entry{Noun: "folder"},
				Path: &config.Path{Kind: config.PathFolder}, Split: config.SplitLines},
			{Key: Servers, Title: "Servers", About: "Custom language servers and overrides for built-in servers.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "server", Fields: ServerFields()}},
			{Key: WaitTimeout, Title: "Timeout", About: "Timeout for diagnostics after an edit.", Default: 5 * time.Second,
				Min: config.Bound(0), Advanced: true},
			{Key: WarmupTimeout, Title: "Startup", About: "Time to wait for a language server to start.",
				Help: "Applies only when longer than the diagnostic timeout.", Default: time.Duration(0), Min: config.Bound(0), Advanced: true},
			{Key: BrokenRetry, Title: "Retry", About: "How long to wait before a server that failed is tried again.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: IdleTimeout, Title: "Idle", About: "How long an unused language server runs before it is stopped.", Default: 10 * time.Minute,
				Empty: true, Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: PackageManager, Title: "Installer", About: "Package manager for Node-based language servers.", Default: "npm",
				Options: config.Options(
					config.Option{Value: "npm", Title: "npm"},
					config.Option{Value: "pnpm", Title: "pnpm"},
					config.Option{Value: "yarn", Title: "yarn"},
				), Advanced: true},
			{Key: PowerShellBundle, Title: "PowerShell", About: "PowerShell Editor Services installation folder.",
				Default: "lsp/PowerShellEditorServices", Env: []string{"PSES_BUNDLE_PATH"}, Advanced: true,
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}},
		},
	}})
}

// Fields returns one server's settings keyed under prefix.
// An added server has a whole command line and its own file types and project files.
func Fields(prefix string, added bool) []config.Setting {
	fields := declared(added)
	for i := range fields {
		fields[i].Key = prefix + "." + fields[i].Key
	}
	return fields
}

// Every field a server's entry holds as the servers table declares them, each keyed inside the entry: those of a server a person added,
// which holds every field of a server icebath knows and its own file types, project files, language name and description. An entry under
// a name no server has is read as one a person added
func ServerFields() []config.Setting {
	return declared(true)
}

// Keys of the fields of a server's entry, in the order they are declared: those of a server icebath knows, and for added those of a server
// a person added, which holds those and its own besides
func Keys(added bool) []string {
	fields := declared(added)
	keys := make([]string, len(fields))
	for i, field := range fields {
		keys[i] = field.Key
	}
	return keys
}

// The one declaration of the fields of a server's entry, each keyed inside the entry, as Fields describes them. The value of each of its
// variables is a secret, as a variable a server starts with often holds a token
func declared(added bool) []config.Setting {
	command := config.Setting{Key: Command, Title: "Command", About: "Executable to use instead of the detected server.", Default: "",
		Empty: true, Path: &config.Path{Kind: config.PathProgram, Exists: true}}
	if added {
		// A whole command line, which is no path
		command.About, command.Help = "The command that starts the server.", "Use shell quoting for arguments."
		command.Empty, command.Path = false, nil
	}
	fields := []config.Setting{command,
		{Key: Env, Title: "Variables", About: "Environment variables passed at startup.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{
				{Title: "Value", Default: "", Secret: true},
			}}},
		{Key: Init, Title: "Options", About: "Server initialization options.",
			Help: "Nested options open in separate lists.", Default: map[string]any{}, Entry: &config.Entry{Noun: "option"}},
		{Key: Disabled, Title: "Off", About: "Never start this server.", Default: false, Custom: true},
	}
	if !added {
		return fields
	}
	return append(fields,
		config.Setting{Key: Extensions, Title: "Types", About: "File extensions checked by this server.",
			Help: "Use extensions with dots, or full file names.", Default: []string{}, Entry: &config.Entry{Noun: "file type"}},
		config.Setting{Key: RootMarkers, Title: "Markers", About: "Files used to identify the project root.",
			Help: "Start the server in the folder containing a marker.", Default: []string{}, Entry: &config.Entry{Noun: "project file"}},
		config.Setting{Key: LanguageID, Title: "Language", About: "Language ID sent to the server for each file.", Default: "",
			Empty: true, Advanced: true},
		config.Setting{Key: Description, Title: "Description", About: "Short description shown beside the server.", Default: "",
			Advanced: true},
	)
}
