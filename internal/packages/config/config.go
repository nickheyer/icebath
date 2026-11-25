package config

const (
	Key          = "packages"
	LazyInstalls = Key + ".allow_lazy_installs"
)

// Settings of the commands of the programs on the PATH of this computer, kept once for every profile
const (
	PathKey = "packages_path"
	// The commands of the programs installed are linked into the folder of commands on the person's PATH, which the image does always
	LinkPrograms = PathKey + ".link_programs"
)
