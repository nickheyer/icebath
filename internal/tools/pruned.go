package tools

import "slices"

// Pruned lists directory names (dependencies, build outputs, caches, VCS, backups) skipped at any depth during broad directory scans.
var Pruned = []string{".archive", ".backups", ".cache", ".git", ".gradle", ".hg", ".m2", ".mypy_cache", ".next", ".nox", ".npm", ".nuget", ".nuxt",
	".parcel-cache", ".pnpm-store", ".pytest_cache", ".ruff_cache", ".svelte-kit", ".svn", ".tox", ".Trash", ".turbo", ".venv", ".yarn", "__pycache__",
	"backup", "backups", "build", "coverage", "dist", "dist-packages", "node_modules", "out", "site-packages", "target", "third_party", "vendor", "venv"}

// Skipped reports whether directory name is in Pruned.
func Skipped(name string) bool {
	return slices.Contains(Pruned, name)
}
