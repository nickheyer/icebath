package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// ImportRecord is the filename storing synced agent import metadata (e.g., from Claude Code and Codex).
const ImportRecord = "import-sync.json"

// folder validates name and returns its canonical name and directory path if the profile exists.
func (p *Profiles) folder(name string) (string, string, error) {
	canon, err := Normalize(name)
	if err != nil {
		return "", "", err
	}
	if canon != Default {
		if canon, err = Canon(canon); err != nil {
			return "", "", err
		}
	}
	if !p.Exists(canon) {
		return "", "", missing(canon)
	}
	return canon, p.Dir(canon), nil
}

// bundled reports whether dir includes all bundled skills rather than only essential ones.
func bundled(dir string) bool {
	return !fsx.Exists(filepath.Join(dir, noSkillsMarker))
}

// SetBundled enables or disables optional bundled skills for profile name starting on the next startup.
func (p *Profiles) SetBundled(name string, on bool) (string, error) {
	p.acting.Lock()
	defer p.acting.Unlock()
	canon, dir, err := p.folder(name)
	if err != nil {
		return "", err
	}
	marker := filepath.Join(dir, noSkillsMarker)
	if on {
		if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return fmt.Sprintf("Bundled skills is now On. %s will receive all bundled skills on next startup.", canon), nil
	}
	if err := seedFile(marker, "Only essential bundled skills are copied into this profile.\nDelete this file to copy "+
		"all bundled skills into this profile on next startup.\n", 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Bundled skills is now Off. %s keeps existing skills and will only receive essential ones going forward.", canon), nil
}

// syncing reports whether dir keeps agent imports synchronized.
func syncing(dir string) bool {
	return fsx.IsFile(filepath.Join(dir, ImportRecord))
}

// SetSyncImports enables or disables syncing agent imports from profile from (or the startup profile if empty).
func (p *Profiles) SetSyncImports(name, from string, on bool) (string, error) {
	p.acting.Lock()
	defer p.acting.Unlock()
	canon, dir, err := p.folder(name)
	if err != nil {
		return "", err
	}
	if !on {
		if err := os.Remove(filepath.Join(dir, ImportRecord)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return "Sync imports is now Off for " + canon + ".", nil
	}
	if from == "" {
		from = p.Start()
	}
	if from == canon {
		return "", &ValueError{"This terminal is using " + canon + ", so there is no other profile to sync imports from. Switch to another profile first."}
	}
	if !fsx.IsFile(filepath.Join(p.Dir(from), ImportRecord)) {
		return "", &ValueError{from + " has no agent imports (from Claude Code or Codex) to sync."}
	}
	if err := copyFile(p.Dir(from), dir, ImportRecord); err != nil {
		return "", err
	}
	return "Sync imports is now On. " + canon + " will sync agent imports from " + from + ".", nil
}
