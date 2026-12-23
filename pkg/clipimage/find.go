package clipimage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// windowsPowershell is the folder, in lower case with forward slashes, that holds Windows PowerShell on the Windows system drive.
const windowsPowershell = "/windows/system32/windowspowershell/v1.0"

// Find returns the absolute path of program in the first PATH folder that only this account and the system's administrators can
// change, where the program file is likewise theirs alone. A relative PATH entry, or a folder or file anyone else could write, is
// skipped, so a program planted under a clipboard tool's name in such a folder never runs. Under WSL the Windows PowerShell folder of
// the Windows drive counts as trusted: its permission bits are made up by the drive mount, and Windows itself protects the folder.
func Find(program string) (string, error) {
	wsl := underWSL()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		path, err := exec.LookPath(filepath.Join(dir, program))
		if err != nil {
			continue
		}
		if wsl && strings.HasSuffix(strings.ToLower(filepath.ToSlash(filepath.Clean(dir))), windowsPowershell) {
			return path, nil
		}
		if guarded(dir) && guarded(path) {
			return path, nil
		}
	}
	return "", &exec.Error{Name: program, Err: exec.ErrNotFound}
}

// guarded reports whether nobody besides this account and the system's administrators can change path.
func guarded(path string) bool {
	who, err := fsx.Writers(path)
	return err == nil && who == ""
}
