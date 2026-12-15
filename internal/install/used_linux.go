//go:build linux

package install

import "path/filepath"

// platformServiceHomes scans systemd units and their drop-ins across all user and system unit
// directories (unitFolders, unitDropIns) to collect referenced data directories. This complements
// serviceHomes by covering runtime, generated, vendor, and cross-directory drop-in units. System
// units are included only if they run as the current account. Masked or shadowed units are still
// inspected conservatively so uncertain directories are treated as in use.
func platformServiceHomes(homeDir string, protected []string) []string {
	var out []string
	for _, own := range []bool{true, false} {
		folders := unitFolders(own)
		for _, folder := range folders {
			files, _ := filepath.Glob(filepath.Join(folder, "*.service"))
			for _, file := range files {
				if inside(file, protected) {
					continue
				}
				data, err := readSmall(file)
				if err != nil {
					continue
				}
				text := decodeDefinitionText(data)
				for _, dropIn := range unitDropIns(folders, filepath.Base(file)) {
					if inside(dropIn, protected) {
						continue
					}
					if extra, err := readSmall(dropIn); err == nil {
						text += "\n" + decodeDefinitionText(extra)
					}
				}
				if !own && !runsAsMe(text) {
					continue
				}
				homes, envFiles, _ := definitionHomes(text, homeDir)
				out = append(out, homes...)
				for _, envFile := range envFiles {
					out = append(out, homesFromDefinitionFile(envFile, homeDir, protected, false, false)...)
				}
			}
		}
	}
	return out
}
