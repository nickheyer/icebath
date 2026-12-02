package tools

import "slices"

// Folders of dependencies, builds, caches, version control and backups that broad scans skip, by name, at any depth
var Pruned = []string{".archive", ".backups", ".cache", ".git", ".gradle", ".hg", ".m2", ".mypy_cache", ".next", ".nox", ".npm", ".nuget", ".nuxt",
	".parcel-cache", ".pnpm-store", ".pytest_cache", ".ruff_cache", ".svelte-kit", ".svn", ".tox", ".Trash", ".turbo", ".venv", ".yarn", "__pycache__",
	"backup", "backups", "build", "coverage", "dist", "dist-packages", "node_modules", "out", "site-packages", "target", "third_party", "vendor", "venv"}

// Whether a folder of the name is one broad scans skip
func Skipped(name string) bool {
	return slices.Contains(Pruned, name)
}
