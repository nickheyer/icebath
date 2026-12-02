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
		About:  "Programs that check the code the agent writes for errors",
		Area:   true,
		Group:  config.GroupAbilities,
		Order:  14,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Checks", About: "Check the files the agent edits for problems, using language servers.", Default: true},
			{Key: InstallWhenNeeded, Title: "Autoinstall", About: "Install a missing language server the first time a file needs it.",
				Help: "When off, only the servers you installed are used.", Default: true},
			{Key: WaitMode, Title: "Wait", About: "How much a check waits for after an edit before it reports problems.", Default: WaitDocument,
				Options: config.Options(
					config.Option{Value: WaitDocument, Title: WaitDocumentTitle, About: "A shorter wait, for the edited file alone"},
					config.Option{Value: WaitFull, Title: WaitFullTitle, About: "A longer wait, for a fuller result"},
				)},
			{Key: ExcludeRoots, Title: "Skipped", About: "Folders where code is never checked.",
				Help: "A folder or a pattern, such as ~/big-monorepo or /srv/*/vendor.", Default: []string{}, Entry: &config.Entry{Noun: "folder"},
				Path: &config.Path{Kind: config.PathFolder}},
			{Key: Servers, Title: "Servers", About: "Language servers you added, and your changes to the others.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "server", Fields: ServerFields()}},
			{Key: WaitTimeout, Title: "Timeout", About: "How long a check waits for problems after an edit.", Default: 5 * time.Second,
				Min: config.Bound(0), Advanced: true},
			{Key: WarmupTimeout, Title: "Startup", About: "How long a check waits for a server that has not started yet.",
				Help: "Only counts when longer than Timeout.", Default: time.Duration(0), Zero: "No extra wait", Min: config.Bound(0), Advanced: true},
			{Key: BrokenRetry, Title: "Retry", About: "How long to wait before a server that failed is tried again.", Default: time.Duration(0),
				Zero: "Not until restart", Min: config.Bound(0), Advanced: true},
			{Key: IdleTimeout, Title: "Idle", About: "How long an unused language server runs before it is stopped.",
				Help: "At least 30 seconds.", Default: 10 * time.Minute, Zero: "Never", Min: config.Bound(0), Advanced: true},
			{Key: PackageManager, Title: "Installer", About: "Which program installs language servers written for Node.", Default: "npm",
				Options: config.Options(
					config.Option{Value: "npm", Title: "npm", About: "Install with npm"},
					config.Option{Value: "pnpm", Title: "pnpm", About: "Install with pnpm"},
					config.Option{Value: "yarn", Title: "yarn", About: "Install with yarn"},
				), Advanced: true},
			{Key: PowerShellBundle, Title: "PowerShell", About: "The folder of the editor services bundle that the PowerShell language server runs.",
				Default: "", Zero: "Profile's lsp folder", Env: []string{"PSES_BUNDLE_PATH"}, Advanced: true, Path: &config.Path{Kind: config.PathFolder}},
		},
	}})
}

// Settings of one server, each a field of its entry under Servers keyed under the prefix, which its page shows as option rows; whether it
// is off is the page's to change with its own row. Program is the name its program goes by, for the example of its command. Added is a
// server a person added, whose command is the whole command line and whose file types and project files are theirs to give
func Fields(prefix, program string, added bool) []config.Setting {
	fields := declared(program, added)
	for i := range fields {
		fields[i].Key = prefix + "." + fields[i].Key
	}
	return fields
}

// Every field a server's entry holds as the servers table declares them, each keyed inside the entry: those of a server a person added,
// which holds every field of a server icebath knows and its own file types, project files, language name and description. An entry under
// a name no server has is read as one a person added
func ServerFields() []config.Setting {
	return declared("", true)
}

// Keys of the fields of a server's entry, in the order they are declared: those of a server icebath knows, and for added those of a server
// a person added, which holds those and its own besides
func Keys(added bool) []string {
	fields := declared("", added)
	keys := make([]string, len(fields))
	for i, field := range fields {
		keys[i] = field.Key
	}
	return keys
}

// The one declaration of the fields of a server's entry, each keyed inside the entry, as Fields describes them. The value of each of its
// variables is a secret, as a variable a server starts with often holds a token
func declared(program string, added bool) []config.Setting {
	command := config.Setting{Key: Command, Title: "Command", About: "The program to run in place of the one icebath finds.",
		Help: "Such as /usr/local/bin/" + program + ".", Default: "", Zero: "The one icebath finds",
		Path: &config.Path{Kind: config.PathProgram, Exists: true}}
	if added {
		// A whole command line, which is no path
		command.About, command.Help = "The command that starts the server.", "It is split as a shell splits a line."
		command.Zero, command.Path = "", nil
	}
	fields := []config.Setting{command,
		{Key: Env, Title: "Variables", About: "Variables the server gets as it starts.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{
				{Title: "Value", About: "The text that the variable holds, such as ${API_TOKEN}.", Default: "", Secret: true},
			}}},
		{Key: Init, Title: "Options", About: "Options handed to the server as it starts.",
			Help: "Such as the ones its own documentation lists. A group of options opens as a list of its own.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "option"}},
		{Key: Disabled, Title: "Off", About: "Never start this server.", Default: false, Custom: true},
	}
	if !added {
		return fields
	}
	return append(fields,
		config.Setting{Key: Extensions, Title: "Types", About: "The file endings the server checks.",
			Help: "Such as .go or .mod, or the whole name of a file such as Dockerfile.", Default: []string{},
			Entry: &config.Entry{Noun: "file type"}},
		config.Setting{Key: RootMarkers, Title: "Markers", About: "Files that mark the top folder of a project.",
			Help: "Such as go.mod. The folder that holds one is where the server starts.", Default: []string{},
			Entry: &config.Entry{Noun: "project file"}},
		config.Setting{Key: LanguageID, Title: "Language", About: "The name of the language the server is told for each file.",
			Help: "Such as go. Leave it empty and icebath tells it the name it knows for the file type.", Default: "",
			Zero: "Known from the file type", Advanced: true},
		config.Setting{Key: Description, Title: "Description", About: "A few words about the server, shown with it.", Default: "",
			Advanced: true},
	)
}
