package apps

// applicationDirs are where macOS keeps application bundles: for every user, then for this one.
func applicationDirs() []string { return []string{"/Applications", "~/Applications"} }

// flatpakDirs are where flatpak links launchers, which macOS does not have.
func flatpakDirs() []string { return nil }

// snapDirs are where snap links commands, which macOS does not have.
func snapDirs() []string { return nil }

// commandDirs are where tools install outside PATH: Homebrew on Apple silicon and Intel, then per-user tool folders.
func commandDirs() []string {
	return []string{"/opt/homebrew/bin", "/usr/local/bin", "~/.local/bin", "~/.cargo/bin", "~/.npm-global/bin", "~/.bun/bin",
		"~/.volta/bin"}
}

// uninstallEntries reads the Windows uninstall entries, which macOS does not have.
func uninstallEntries(string) []uninstall { return nil }

// peVersion reads a Windows executable's version resource, which only Windows reads.
func peVersion(string) (string, error) { return "", errNoVersion }

// expandPercent expands %VAR% references, which only Windows paths use.
func expandPercent(path string) string { return path }
