package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Language servers",
		About:  "Check edited code",
		Area:   true,
		Group:  config.GroupAbilities,
		Order:  14,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Checks", About: "Run language server checks on edited files.", Default: true},
			{Key: InstallWhenNeeded, Title: "Autoinstall", About: "Automatically install a missing language server when a file needs it.",
				Help: "When disabled, install a server with /lsp install.", Default: true},
			{Key: WaitMode, Title: "Wait", About: "How much diagnostic information to wait for after an edit.", Default: WaitDocument,
				Options: config.Options(
					config.Option{Value: WaitDocument, Title: WaitDocumentTitle, About: "Wait for diagnostics for the edited file"},
					config.Option{Value: WaitFull, Title: WaitFullTitle, About: "Wait longer for more complete diagnostics"},
				)},
			{Key: ExcludeRoots, Title: "Skipped", About: "Folders excluded from code checks.",
				Help: "Enter folder paths or patterns using * as a wildcard.", Default: []string{}, Entry: &config.Entry{Noun: "folder"},
				Path: &config.Path{Kind: config.PathFolder}, Split: config.SplitLines},
			{Key: Servers, Title: "Servers", About: "Custom language servers and overrides for built-in servers.", Default: map[string]any{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "lsp",
					Service: lspv1connect.LspServiceName,
					RPCs:    []string{"Status", "Add", "Remove", "Turn", "Install", "Which", "Stop", "Trust"},
					Label:   "Language servers",
				},
				Entry: &config.Entry{Noun: "server", Fields: ServerFields()}},
			{Key: WaitTimeout, Title: "Timeout", About: "Timeout for diagnostics after an edit.", Default: 5 * time.Second,
				Min: config.Bound(0), Advanced: true},
			{Key: WarmupTimeout, Title: "Startup", About: "Time to wait for a language server to start.",
				Help: "Applies only when longer than the diagnostic timeout.", Default: time.Duration(0), Min: config.Bound(0), Advanced: true},
			{Key: BrokenRetry, Title: "Retry", About: "Wait time before retrying a failed language server.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: IdleTimeout, Title: "Idle", About: "Duration an idle language server stays running before shutdown.", Default: 10 * time.Minute,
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

// Fields returns configuration settings for a server entry keyed under prefix.
func Fields(prefix string, added bool) []config.Setting {
	fields := declared(added)
	for i := range fields {
		fields[i].Key = prefix + "." + fields[i].Key
	}
	return fields
}

// ServerFields returns the setting schema for a custom server entry.
func ServerFields() []config.Setting {
	return declared(true)
}

// Keys returns the field keys for a built-in or custom server entry in declaration order.
func Keys(added bool) []string {
	fields := declared(added)
	keys := make([]string, len(fields))
	for i, field := range fields {
		keys[i] = field.Key
	}
	return keys
}

// Returns field definitions for a server entry; environment variable values are marked secret.
func declared(added bool) []config.Setting {
	command := config.Setting{Key: Command, Title: "Command", About: "Executable to use instead of the detected server.", Default: "",
		Empty: true, Path: &config.Path{Kind: config.PathProgram, Exists: true}}
	if added {
		// Custom servers specify a full command line rather than a binary path.
		command.About, command.Help = "Command line used to start this server.", "Use shell quoting for arguments."
		command.Empty, command.Path = false, nil
	}
	fields := []config.Setting{command,
		{Key: Env, Title: "Variables", About: "Environment variables passed at startup.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{
				{Title: "Value", Default: "", Secret: true},
			}}},
		{Key: Init, Title: "Options", About: "Server initialization options.",
			Help: "Nested options open in separate lists.", Default: map[string]any{}, Entry: &config.Entry{Noun: "option"}},
		{Key: Disabled, Title: "Off", About: "Disable this language server.", Default: false, Custom: true,
			Domain: &config.Domain{
				Domain:  "lsp",
				Service: lspv1connect.LspServiceName,
				RPCs:    []string{"Status", "Turn"},
				Label:   "Language servers",
			}},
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
