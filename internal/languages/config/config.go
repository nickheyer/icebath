package config

const (
	Key = "language"
	// Use defaults to the system language when empty.
	Use = Key + ".use"
	// Agent controls whether the agent is instructed to reply in the user's language.
	Agent = Key + ".agent"
	// Folder overrides the bundled translation catalogs with a custom directory.
	Folder = Key + ".folder"
)

// Environment variable names for language settings.
const (
	UseVariable    = "ICEBATH_LANGUAGE"
	FolderVariable = "ICEBATH_LANGUAGE_FOLDER"
)

// PickLanguage identifies the language picker option kind.
const PickLanguage = "language"
