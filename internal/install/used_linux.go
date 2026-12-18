//go:build linux

package install

import (
	"path/filepath"
	"strings"
)

// platformServiceHomes scans systemd units and their drop-ins across all user and system unit directories, listed once per scope the
// way systemdUnits lists them (listUnitTree, unitTree.dropIns), to collect referenced data directories. This complements serviceHomes
// by covering runtime, generated, vendor, and cross-directory drop-in units. System units are included only if they run as the current
// account. Masked or shadowed units are still inspected conservatively so uncertain directories are treated as in use. A drop-in that
// applies to many units is read once for all of them.
func platformServiceHomes(homeDir string, protected []string) []string {
	var out []string
	for _, own := range []bool{true, false} {
		tree := listUnitTree(unitFolders(own))
		// readable holds each drop-in looked at so far and whether it could be read, and read holds the text of each that could.
		read := map[string]string{}
		readable := map[string]bool{}
		for i, folder := range tree.folders {
			for _, entry := range tree.entries[i] {
				name := entry.Name()
				if !strings.HasSuffix(name, ".service") {
					continue
				}
				file := filepath.Join(folder, name)
				if inside(file, protected) {
					continue
				}
				data, err := readSmall(file)
				if err != nil {
					continue
				}
				text := decodeDefinitionText(data)
				for _, dropIn := range tree.dropIns(name) {
					if inside(dropIn, protected) {
						continue
					}
					if _, seen := readable[dropIn]; !seen {
						extra, err := readSmall(dropIn)
						readable[dropIn] = err == nil
						if err == nil {
							read[dropIn] = decodeDefinitionText(extra)
						}
					}
					if readable[dropIn] {
						text += "\n" + read[dropIn]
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
