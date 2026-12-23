package skills

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Kinds of copies a run records before it writes them.
const (
	// A built-in skill folder, which the manifest vouches for
	copyingSkill = "skill"
	// An official optional skill folder, which the hub lock vouches for
	copyingOptional = "optional"
	// A category description, which nothing vouches for and which is written only where none exists
	copyingDescription = "description"
)

// copying is a skill folder or category description that a sync, an Ensure or a Repair is about to write. The list of them reaches the
// disk before the first byte of any is written and goes once the record vouching for them is on the disk, so a start after a crash
// tells a copy that stopped partway from a skill the user changed, and mend puts it right.
type copying struct {
	// One of copyingSkill, copyingOptional or copyingDescription
	Kind string `json:"kind"`
	// Built-in skill the folder holds, which names its manifest entry
	Name string `json:"name,omitempty"`
	// Path below the profile skills folder, with forward slashes
	Path string `json:"path"`
	// Digest of the complete folder
	Digest string `json:"digest,omitempty"`
	// Digest the manifest held for the skill before the copy, which a folder an update has not touched still matches
	Origin string `json:"origin,omitempty"`
	// True when the folder existed before and the copy only adds Files to it
	Into bool `json:"into,omitempty"`
	// Files the copy adds to a folder that existed before, the only ones taken out of a copy that stopped partway
	Files []string `json:"files,omitempty"`
}

func (s *Scope) copyingPath() string { return filepath.Join(s.Dir(), copyingRecord) }

// startCopying puts the list of copies about to be written on the disk before the first of them is written. Callers mend any list a
// stopped run left first, so the list only ever holds the copies of the run writing it.
func (s *Scope) startCopying(list []copying) error {
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return fsx.Write(s.copyingPath(), data, 0o644)
}

// endCopying removes the list of copies once the record vouching for them is on the disk. A crash before the removal reaches the disk
// leaves a list whose copies mend finds complete and vouched for, so it changes nothing.
func (s *Scope) endCopying() {
	if err := os.Remove(s.copyingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn().Str("path", s.copyingPath()).Err(err).Msg("skills: failed to remove the record of built-in skill copies")
	}
}

// copies returns the list of copies on the disk, which only an earlier round of the running sync can have left there, or nothing when
// there is none or it cannot be read.
func (s *Scope) copies() []copying {
	data, err := os.ReadFile(s.copyingPath())
	if err != nil {
		return nil
	}
	var list []copying
	if json.Unmarshal(data, &list) != nil {
		return nil
	}
	return list
}

// mend puts right the copies a stopped run recorded, before anything else reads or writes the skills folder. For each built-in skill
// folder:
//   - A manifest entry that already holds the new digest vouches for the folder, which stays, since the stopped run wrote that entry
//     only after the folder's files were on the disk.
//   - A folder holding exactly the new content stays and its manifest entry takes the new digest, since every file of it is whole.
//   - A folder an update had not touched yet still matches the digest the manifest holds, and stays for the next sync to update.
//   - Anything else is a copy that stopped partway. The files it added to a folder that existed before are removed, or else the whole
//     folder, which the run made.
//   - An update's backup of the previous copy goes back in place when the folder is gone, and is removed when the folder stayed.
//
// An optional skill folder stays when it holds exactly the shipped content, which the next backfill then records, and is removed
// otherwise. A category description is removed, and the sync copies it again whole. The manifest is written before the list is removed,
// so a crash in between leaves a list that a later mend finds vouched for. Callers hold the record file lock. mend returns the paths it
// touched, for the locked-skill seal, and nothing when no stopped run left a list.
func (s *Scope) mend() ([]string, error) {
	data, err := os.ReadFile(s.copyingPath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	}
	var list []copying
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("The record of built-in skill copies in %s cannot be read: %s. Remove that file and restart icebath to copy "+
			"the built-in skills again.", s.copyingPath(), pathError(err))
	}
	manifest, err := s.manifest()
	if err != nil {
		return nil, err
	}
	touched := []string{s.copyingPath(), s.manifestPath()}
	changed := false
	for _, c := range list {
		if !filepath.IsLocal(filepath.FromSlash(c.Path)) {
			continue
		}
		dest := filepath.Join(s.Dir(), filepath.FromSlash(c.Path))
		touched = append(touched, dest, backupOf(dest))
		switch c.Kind {
		case copyingDescription:
			if err := os.Remove(dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return touched, err
			}
		case copyingOptional:
			if fsx.Exists(dest) && dirHash(dest) != c.Digest {
				if err := s.removeTree(dest); err != nil {
					return touched, err
				}
			}
		case copyingSkill:
			adopted, err := s.mendSkill(c, dest, manifest)
			if err != nil {
				return touched, err
			}
			changed = changed || adopted
		}
	}
	if changed {
		if err := s.writeManifest(manifest); err != nil {
			return touched, err
		}
	}
	s.endCopying()
	return touched, nil
}

// mendSkill puts right one built-in skill folder from a stopped run, as mend describes, reporting whether its manifest entry took the new
// digest.
func (s *Scope) mendSkill(c copying, dest string, manifest map[string]string) (bool, error) {
	adopted := false
	switch {
	case c.Digest != "" && manifest[c.Name] == c.Digest && c.Origin != c.Digest:
	case fsx.Exists(dest) && dirHash(dest) == c.Digest:
		manifest[c.Name], adopted = c.Digest, true
	case fsx.Exists(dest) && c.Origin != "" && pristine(dest, c.Origin):
	case c.Into:
		for _, rel := range c.Files {
			if !filepath.IsLocal(filepath.FromSlash(rel)) {
				continue
			}
			if err := os.Remove(filepath.Join(dest, filepath.FromSlash(rel))); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false, err
			}
		}
	case fsx.Lexists(dest):
		if err := s.removeTree(dest); err != nil {
			return false, err
		}
	}
	aside := backupOf(dest)
	switch {
	case !fsx.Lexists(aside):
	case fsx.Exists(dest):
		if err := s.removeTree(aside); err != nil {
			return adopted, err
		}
	default:
		if err := os.Rename(aside, dest); err != nil {
			return adopted, err
		}
	}
	return adopted, nil
}
