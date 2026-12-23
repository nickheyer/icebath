package skills

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// PythonSet describes a Python environment required by a skill's scripts.
type PythonSet struct {
	// Identifier used in dependencies and display title.
	Name, Title string
	// Path to the Python interpreter, or empty if not installed.
	Python string
	// Reason this environment cannot be installed on this host, or empty if supported.
	Unsupported string
}

// pythonSet looks up a Python environment dependency without installing it, returning false for regular packages or unknown entries.
func (s *Scope) pythonSet(dep string) (PythonSet, bool) {
	pm := s.registry.shared().packages
	if pm == nil {
		return PythonSet{}, false
	}
	if _, err := pm.Package(dep); err == nil {
		return PythonSet{}, false
	}
	reason, known := pm.ExtraUnsupported(dep)
	if !known {
		return PythonSet{}, false
	}
	set := PythonSet{Name: dep, Title: pm.ExtraTitle(dep), Unsupported: reason}
	set.Python, _ = pm.ExtraPython(dep)
	return set, true
}

// PythonSets returns deduplicated Python environments declared in fm dependencies without installing them.
func (s *Scope) PythonSets(fm Frontmatter) []PythonSet {
	return pythonSets(fm, s.pythonSet)
}

// PythonSetsOnce returns a cached lookup function for resolving PythonSets across multiple skills.
func (s *Scope) PythonSetsOnce() func(fm Frontmatter) []PythonSet {
	type found struct {
		set PythonSet
		ok  bool
	}
	looked := map[string]found{}
	once := func(dep string) (PythonSet, bool) {
		if f, seen := looked[dep]; seen {
			return f.set, f.ok
		}
		set, ok := s.pythonSet(dep)
		looked[dep] = found{set, ok}
		return set, ok
	}
	return func(fm Frontmatter) []PythonSet {
		return pythonSets(fm, once)
	}
}

// pythonSets resolves deduplicated Python environments from fm dependencies using find.
func pythonSets(fm Frontmatter, find func(dep string) (PythonSet, bool)) []PythonSet {
	var out []PythonSet
	for _, dep := range fm.List("deps") {
		if set, ok := find(dep); ok && !slices.ContainsFunc(out, func(o PythonSet) bool { return o.Title == set.Title }) {
			out = append(out, set)
		}
	}
	return out
}

// provide prepares declared skill dependencies in the execution environment, returning the Python interpreter path
// for ${ICEBATH_PYTHON} and a note describing any missing or failed dependencies.
func (s *Scope) provide(ctx context.Context, fm Frontmatter, skill string) (string, string) {
	pm := s.registry.shared().packages
	python := ""
	var notes, sets, programs, failed, internal, missing []string
	for _, dep := range fm.List("deps") {
		if set, ok := s.pythonSet(dep); ok {
			if slices.Contains(sets, set.Title) {
				continue
			}
			sets = append(sets, set.Title)
			switch {
			case s.Remote != "":
			case set.Unsupported != "":
				notes = append(notes, "Its scripts require "+set.Title+", which cannot be installed on this machine: "+strs.Full(set.Unsupported))
			default:
				s.started(ctx)
				got, err := pm.UseExtra(ctx, s.Config, dep)
				switch {
				case err != nil:
					notes = append(notes, "Its scripts require "+set.Title+", which is not installed. "+cause(err)+" Ask the user to install "+
						set.Title+" with their icebath client. /programs shows whether it is installed.")
				case python == "":
					python = got
				}
			}
			continue
		}
		programs = append(programs, dep)
		if s.Remote != "" {
			continue
		}
		if pm != nil {
			if p, err := pm.Package(dep); err == nil {
				s.started(ctx)
				if _, err := pm.Ensure(ctx, s.Config, dep, packages.Ensuring{}); err != nil {
					if p.Internal {
						notes = append(notes, dep+" could not be installed. "+cause(err)+remedy(err))
						internal = append(internal, dep)
					} else {
						notes = append(notes, dep+" could not be installed. "+cause(err))
						failed = append(failed, dep)
					}
				}
				continue
			}
		}
		if !s.onPath(dep) {
			missing = append(missing, dep)
		}
	}
	if len(failed) > 0 {
		notes = append(notes, "Install "+strs.And(failed)+" with your icebath client, then load the skill again. /programs shows which "+
			"programs are installed.")
	}
	if len(internal) > 0 {
		notes = append(notes, "Load the skill again once "+strs.And(internal)+" can be installed.")
	}
	if len(missing) > 0 {
		them := "them"
		if len(missing) == 1 {
			them = "it"
		}
		notes = append(notes, "This skill requires "+strs.And(missing)+", which is missing on this machine. Install "+them+" and reload the skill.")
	}
	if s.Remote != "" {
		if len(sets) > 0 {
			notes = append(notes, "Its scripts require "+strs.And(sets)+", which icebath installs locally where commands in "+
				s.Remote+" cannot reach them. Follow the skill's instructions to install them in "+s.Remote+".")
		}
		if len(programs) > 0 {
			notes = append(notes, "Commands run on "+s.Remote+", so "+strs.And(programs)+" must be installed there.")
		}
	}
	return python, strings.Join(notes, " ")
}

// cause extracts a concise sentence explaining an installation failure.
func cause(err error) string {
	if ie, ok := errors.AsType[*packages.InstallError](err); ok && strings.TrimSpace(ie.Cause) != "" {
		return strs.Full(ie.Cause)
	}
	return strs.Full(err.Error())
}

// remedy formats an actionable installation remedy sentence if one is present.
func remedy(err error) string {
	if ie, ok := errors.AsType[*packages.InstallError](err); ok {
		if text := strings.TrimSpace(ie.Remedy); text != "" && !strings.EqualFold(text, "none") {
			return " " + strs.Full(text)
		}
	}
	return ""
}

// onPath reports whether a binary is available in the skill command environment's PATH.
func (s *Scope) onPath(name string) bool {
	return s.which(name, s.environment()) != ""
}
