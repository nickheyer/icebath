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

// A skill of this computer brought in from another agent, such as one another coding agent keeps in its own skills folder
type Local struct {
	// What it is installed as
	Name string
	// Where it is read from, or, for none, the files it is made of by their path inside it
	Folder string
	Files  map[string]string
	// Which category's folder it goes in, none for the top of the skills folder
	Category string
	// Program it comes from, which the lock and the audit name as its source, the other agent's name
	Source string
}

// What bringing a skill in came to, or would come to
type Adopted struct {
	Outcome Outcome
	// What the scan found, safe, caution or dangerous, and the decision of the hub's policy in words
	Verdict, Why string
	// The scan's findings as a user reads them
	Report string
	// It goes in only when the user takes it all the same, as a skill the scan found risky patterns in
	Asks bool
	// Folder it was installed in
	Dir string
}

// Most a skill brought in may hold, as a download of the hub may
const (
	adoptFiles = 500
	adoptBytes = 16 << 20
)

// Gathers the files of a local skill as a bundle holds them: those of its folder, the folder's links followed at its top alone, with
// folders of version control and of dependencies left out. Refused for a link inside it or a folder too big to be a skill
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
			return fmt.Errorf("%s is a link, which a skill may not hold", filepath.ToSlash(rel))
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
			return fmt.Errorf("it holds more than %d files or %s, more than a skill may", adoptFiles, strs.Size(adoptBytes))
		}
		out = append(out, File{Path: filepath.ToSlash(rel), Data: data})
		return nil
	})
	return out, err
}

// Brings a skill of this computer in through the pipeline a download goes through: its files set aside in quarantine, scanned with the guard
// of the hub as a skill of the community, then placed and recorded in the lock and the audit. A skill the scan finds risky patterns in
// goes in only when force says the user took it all the same, and one the scan finds dangerous never. With look alone nothing is
// installed: what the scan says is all it comes to
func (h *Hub) Adopt(ctx context.Context, scope *skills.Scope, local Local, force, look bool, say Say) (Adopted, error) {
	r := h.run(scope, say)
	if err := r.ensure(); err != nil {
		return Adopted{Outcome: Failed}, err
	}
	h.expire(r)
	files, err := local.files()
	if err != nil {
		return Adopted{Outcome: Failed, Why: "It can't be brought in: " + strs.Sentence(err.Error())}, nil
	}
	if !slices.ContainsFunc(files, func(f File) bool { return f.Path == "SKILL.md" }) {
		return Adopted{Outcome: Failed, Why: "It holds no SKILL.md."}, nil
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
	// The program it comes from and the name it has are the other agent's words: they name the source, never its trust, which stays the
	// community's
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
