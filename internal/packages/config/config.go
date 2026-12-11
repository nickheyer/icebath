package config

const (
	Key          = "packages"
	LazyInstalls = Key + ".allow_lazy_installs"
	// ReleaseAge holds back Node package versions published fewer than this many days ago (0 turns the hold off)
	ReleaseAge = Key + ".release_age"
	// ReleaseExempt lists exact name@version Node packages the release age does not hold back
	ReleaseExempt = Key + ".release_exempt"
)

// Global settings for linking managed program commands onto PATH.
const (
	PathKey = "packages_path"
	// LinkPrograms links installed program commands into the PATH directory (always enabled in container images)
	LinkPrograms = PathKey + ".link_programs"
	// StoreFirst puts managed program directories ahead of the user's PATH entries for the commands icebath runs
	StoreFirst = PathKey + ".store_first"
)

// Global settings for where shared program downloads come from.
const (
	DownloadsKey = "packages_downloads"
	// Mirrors lists content-addressed artifact mirrors (each serving <mirror>/<sha256>) tried in order after a download's own source fails
	Mirrors = DownloadsKey + ".mirrors"
)
