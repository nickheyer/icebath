package config

const (
	Key = "projects"
	// Active stores the default project ID for new sessions without an explicit folder.
	Active = Key + ".active"
	// PickProject is the picker type registered by the projects UI screen.
	PickProject = "project"
)
