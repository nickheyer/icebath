package config

const (
	Key = "projects"
	// Project whose main folder new sessions of the profile start in when nothing names a folder, by its id
	Active = Key + ".active"
	// Kind of thing Active names, which the screen of the projects registers a picker for
	PickProject = "project"
)
