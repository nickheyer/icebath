package config

const (
	Key = "projects"
	// Active stores the default project ID for new sessions without an explicit folder.
	Active = Key + ".active"
	// Scan enables repository discovery, Roots lists the folders scanned for repositories, and Skipped lists folders never scanned.
	Scan    = Key + ".scan"
	Roots   = Key + ".roots"
	Skipped = Key + ".skipped"
	// PickProject is the picker kind that lists projects, supplied by the projects plugin's server facet.
	PickProject = "project"
)
