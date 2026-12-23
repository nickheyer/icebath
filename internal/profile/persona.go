package profile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// personaFile is the persona the agent takes on in a profile.
const personaFile = "SOUL.md"

// personaLimit caps the size of a persona file read or written through Persona and SetPersona.
const personaLimit = 1 << 20

// Persona returns the text of the profile's SOUL.md and its path; exists is false when the profile has none. Invalid UTF-8 is
// replaced rather than refused, so a mis-encoded file still opens in an editor.
func (p *Profiles) Persona(name string) (text, path string, exists bool, err error) {
	canon, err := Canon(name)
	if err != nil {
		return "", "", false, err
	}
	if !p.Exists(canon) {
		return "", "", false, missing(canon)
	}
	path, err = p.personaPath(canon)
	if err != nil {
		return "", "", false, err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", path, false, nil
	}
	if err != nil {
		return "", path, false, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", path, false, &ValueError{fmt.Sprintf("SOUL.md in profile %s is not a regular file, so it was not read.", canon)}
	}
	data, err := io.ReadAll(io.LimitReader(f, personaLimit+1))
	if err != nil {
		return "", path, false, err
	}
	if len(data) > personaLimit {
		return "", path, false, &ValueError{fmt.Sprintf("SOUL.md in profile %s is larger than 1 MiB, so it was not read.", canon)}
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), path, true, nil
}

// SetPersona replaces the profile's SOUL.md with text and returns its path. A SOUL.md that links to a file inside the data folder is
// written through the link.
func (p *Profiles) SetPersona(name, text string) (string, error) {
	canon, err := Canon(name)
	if err != nil {
		return "", err
	}
	if len(text) > personaLimit {
		return "", &ValueError{fmt.Sprintf("A persona can hold at most 1 MiB, and this one holds %d bytes.", len(text))}
	}
	// Profile operations move and delete folders under this lock, so the write never lands in a folder that is going away.
	p.acting.Lock()
	defer p.acting.Unlock()
	if !p.Exists(canon) {
		return "", missing(canon)
	}
	path, err := p.personaPath(canon)
	if err != nil {
		return "", err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return "", &ValueError{fmt.Sprintf("SOUL.md in profile %s is not a regular file, so it was not changed.", canon)}
	}
	return path, fsx.Write(path, []byte(text), 0o644)
}

// personaPath returns the file that holds profile canon's persona: SOUL.md itself, or the file it links to when that file is inside
// the data folder. A link that leaves the data folder is refused, so a planted link cannot read or overwrite an outside file.
func (p *Profiles) personaPath(canon string) (string, error) {
	path := filepath.Join(p.Dir(canon), personaFile)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return path, nil
	}
	target := fsx.Resolved(path)
	rel, err := filepath.Rel(fsx.Resolved(p.config.Dir()), target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", &ValueError{fmt.Sprintf("SOUL.md in profile %s links outside the icebath data folder, so it is not used here.", canon)}
	}
	return target, nil
}
