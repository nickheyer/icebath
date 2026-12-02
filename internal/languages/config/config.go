package config

const (
	Key = "language"
	// Language icebath speaks to the people of the profile, empty for Automatic
	Use = Key + ".use"
	// The agent is told the person's language
	Agent = Key + ".agent"
	// Folder of catalogs read in place of the bundled ones
	Folder = Key + ".folder"
)

// Variables that set the language and the catalog folder
const (
	UseVariable    = "ICEBATH_LANGUAGE"
	FolderVariable = "ICEBATH_LANGUAGE_FOLDER"
)

// Kind of thing the language setting names, which the Language screen registers its picker under
const PickLanguage = "language"
