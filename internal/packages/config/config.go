package config

const (
	Key          = "packages"
	LazyInstalls = Key + ".allow_lazy_installs"
)

// Global settings for linking managed program commands onto PATH.
const (
	PathKey = "packages_path"
	// LinkPrograms links installed program commands into the PATH directory (always enabled in container images)
	LinkPrograms = PathKey + ".link_programs"
)
