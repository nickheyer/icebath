package skills

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Local represents a skill imported from another coding agent on this machine.
type Local struct {
	// Name under which the skill will be installed.
	Name string
	// Folder is the source directory on disk; if empty, Files maps relative paths to file contents.
	Folder string
	Files  map[string]string
	// Category is the target subdirectory in the skills folder, or empty to install at the root.
	Category string
	// Source is the originating agent name recorded in the lockfile and audit log.
	Source string
}

// Adopted describes the actual or dry-run outcome of importing a local skill.
type Adopted struct {
	Outcome Outcome
	// Verdict is the scan result (safe, caution, or dangerous), and Why explains the hub policy decision.
	Verdict, Why string
	// Report is the user-facing scan summary.
	Report string
	// Asks is true when risky patterns require user confirmation before installation.
	Asks bool
	// Dir is the installed skill directory.
	Dir string
}

// Maximum file count and total byte size allowed for an imported skill, matching hub downloads.
const (
	adoptFiles = 500
	adoptBytes = 16 << 20
)

// files collects the files of a local skill, following top-level directory symlinks while
// skipping VCS and dependency directories. It rejects internal symlinks and oversized directories.
func (l Local) files() ([]File, error) {
	if l.Folder == "" {
		var out []File
		for _, path := range slices.Sorted(func(yield func(string) bool) {
			for path := range l.Files {
				if !yield(path) {
					return
				}
			}
		}) {
			out = append(out, File{Path: path, Data: []byte(l.Files[path])})
		}
		return out, nil
	}
	root, err := filepath.EvalSymlinks(l.Folder)
	if err != nil {
		return nil, err
	}
	var out []File
	total := 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if entry.IsDir() {
			if name := entry.Name(); name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".venv" {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink, which skills cannot contain", filepath.ToSlash(rel))
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		total += len(data)
		if len(out) >= adoptFiles || total > adoptBytes {
			return fmt.Errorf("exceeds limit of %d files or %s", adoptFiles, strs.Size(adoptBytes))
		}
		out = append(out, File{Path: filepath.ToSlash(rel), Data: data})
		return nil
	})
	return out, err
}

// Adopt imports a local skill through the standard download pipeline: quarantine files, scan with
// community trust, and install with lockfile and audit entries. Risky skills require force,
// dangerous skills are always blocked, and look=true runs the scan without installing.
func (h *Hub) Adopt(ctx context.Context, scope *skills.Scope, local Local, force, look bool, say Say) (Adopted, error) {
	r := h.run(scope, say)
	if err := r.ensure(); err != nil {
		return Adopted{Outcome: Failed}, err
	}
	h.expire(r)
	files, err := local.files()
	if err != nil {
		return Adopted{Outcome: Failed, Why: "Cannot import skill: " + strs.Sentence(err.Error())}, nil
	}
	if !slices.ContainsFunc(files, func(f File) bool { return f.Path == "SKILL.md" }) {
		return Adopted{Outcome: Failed, Why: "Missing SKILL.md."}, nil
	}
	bundle := &Bundle{Name: local.Name, Files: files, Source: local.Source, Identifier: local.Source + "/" + local.Name, Trust: "community",
		Metadata: map[string]any{"imported_from": local.Folder}}
	id := strs.Random(8)
	holder := filepath.Join(r.quarantine(), id)
	defer os.RemoveAll(holder)
	dir, err := r.quarantineBundle(bundle, id)
	if err != nil {
		if refusal, ok := errors.AsType[*refused](err); ok {
			return Adopted{Outcome: Failed, Why: strs.Sentence(refusal.message)}, nil
		}
		return Adopted{Outcome: Failed}, err
	}
	// Use the source and name only as metadata; trust always stays community.
	req := skills.ScanRequest{Dir: dir, Source: untrusted(bundle.Identifier, bundle.Source), Trust: bundle.Trust, Skill: true}
	result, prov, err := r.scan(ctx, req, "file://"+filepath.ToSlash(local.Folder), r.scanCache())
	if err != nil {
		return Adopted{Outcome: Failed}, err
	}
	out := Adopted{Verdict: result.Verdict, Report: report(result)}
	decision, why := decide(result, force)
	out.Why = why
	switch {
	case decision == "allow":
	case result.unforceable():
		out.Outcome = Failed
		if !look {
			r.audit("BLOCKED", bundle.Name, bundle.Source, bundle.Trust, result.Verdict, fmt.Sprintf("%d_findings", len(result.Findings)))
		}
		return out, nil
	default:
		out.Asks = true
		if !force {
			out.Outcome = Failed
			return out, nil
		}
	}
	if look {
		return out, nil
	}
	st := &staged{home: scope.Home(), dir: dir, holder: holder, bundle: bundle, result: result, prov: prov, category: local.Category,
		at: time.Now()}
	out.Outcome = h.commit(ctx, r, st, local.Category)
	if out.Outcome == Installed {
		out.Dir, _ = scope.Find(bundle.Name)
		if out.Dir == "" {
			out.Dir = filepath.Join(scope.Dir(), filepath.FromSlash(strings.Trim(local.Category+"/"+bundle.Name, "/")))
		}
		if !fsx.IsDir(out.Dir) {
			out.Dir = ""
		}
	}
	return out, nil
}
