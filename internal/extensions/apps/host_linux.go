package apps

// applicationDirs are where macOS keeps application bundles, which Linux does not have.
func applicationDirs() []string { return nil }

// flatpakDirs are where flatpak links each installed app's launcher, named by its app ID: system-wide, then per user.
func flatpakDirs() []string {
	return []string{"/var/lib/flatpak/exports/bin", "~/.local/share/flatpak/exports/bin"}
}

// snapDirs are where snap links each installed snap's commands.
func snapDirs() []string { return []string{"/snap/bin"} }

// commandDirs are where tools install outside PATH.
func commandDirs() []string {
	return []string{"~/.local/bin", "~/.cargo/bin", "~/.npm-global/bin", "~/.bun/bin", "~/.volta/bin"}
}

// uninstallEntries reads the Windows uninstall entries, which Linux does not have.
func uninstallEntries(string) []uninstall { return nil }

// peVersion reads a Windows executable's version resource, which only Windows reads.
func peVersion(string) (string, error) { return "", errNoVersion }

// expandPercent expands %VAR% references, which only Windows paths use.
func expandPercent(path string) string { return path }
