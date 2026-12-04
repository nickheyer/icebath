package skills

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A Python set the scripts of a skill run on, as it stands on this computer
type PythonSet struct {
	// Name the skill gives it, which installing it takes, and what a user calls it
	Name, Title string
	// Its interpreter, empty while it is not installed
	Python string
	// Why it can't be installed on this computer, empty when it can
	Unsupported string
}

// The Python set a dependency of a skill names, read without installing anything. false for one naming a program or nothing icebath
// declares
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

// Python sets the scripts of a skill run on, as the dependencies of its frontmatter name them, each once, read without installing anything
func (s *Scope) PythonSets(fm Frontmatter) []PythonSet {
	return pythonSets(fm, s.pythonSet)
}

// Reads the Python sets of many skills one after another, as PythonSets does, each dependency looked up on this computer once however many
// skills name it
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

// Python sets of the dependencies a frontmatter names, each once, as find finds each
func pythonSets(fm Frontmatter, find func(dep string) (PythonSet, bool)) []PythonSet {
	var out []PythonSet
	for _, dep := range fm.List("deps") {
		if set, ok := find(dep); ok && !slices.ContainsFunc(out, func(o PythonSet) bool { return o.Title == set.Title }) {
			out = append(out, set)
		}
	}
	return out
}

// Provides what a skill declares it needs where its commands run, answering the interpreter of the first Python set ready, which
// ${ICEBATH_PYTHON} becomes, and a note naming what could not be had and how to get it, empty when all is there. On this machine the
// programs of the package manager and the Python sets are installed when missing and the profile lets features download what they need,
// and any other program is looked for on the search path of the skill's commands. A remote backend can use nothing of this machine, so
// the note says to set them up there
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
				notes = append(notes, "Its scripts need "+set.Title+", which can't be installed on this computer: "+strs.Full(set.Unsupported))
			default:
				got, err := pm.UseExtra(ctx, s.Config, dep)
				switch {
				case err != nil:
					notes = append(notes, "Its scripts need "+set.Title+", which is not ready. "+cause(err)+" Ask the user to install it on the page of "+
						skill+" in /skills.")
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
		notes = append(notes, "Install "+strs.And(failed)+" in /programs, then load the skill again.")
	}
	if len(internal) > 0 {
		notes = append(notes, "Load the skill again once "+strs.And(internal)+" can be installed.")
	}
	if len(missing) > 0 {
		them := "them"
		if len(missing) == 1 {
			them = "it"
		}
		notes = append(notes, "It needs "+strs.And(missing)+", which this computer does not have. Install "+them+", then load the skill again.")
	}
	if s.Remote != "" {
		if len(sets) > 0 {
			notes = append(notes, "Its scripts need "+strs.And(sets)+", which icebath installs on this computer, where commands run in "+
				s.Remote+" can't reach it. Follow the skill's instructions to set them up inside "+s.Remote+".")
		}
		if len(programs) > 0 {
			notes = append(notes, "Commands run on "+s.Remote+", so "+strs.And(programs)+" must be installed there.")
		}
	}
	return python, strings.Join(notes, " ")
}

// Why an install failed, in a sentence, leaving out what to do about it, which the page of the skill offers
func cause(err error) string {
	if ie, ok := errors.AsType[*packages.InstallError](err); ok && strings.TrimSpace(ie.Cause) != "" {
		return strs.Full(ie.Cause)
	}
	return strs.Full(err.Error())
}

// What the user can do about a failed install, as a sentence after its cause, for a program no page offers to install: empty when the
// failure says nothing they can act on
func remedy(err error) string {
	if ie, ok := errors.AsType[*packages.InstallError](err); ok {
		if text := strings.TrimSpace(ie.Remedy); text != "" && !strings.EqualFold(text, "none") {
			return " " + strs.Full(text)
		}
	}
	return ""
}

// Whether a program is on the search path of the commands run for the skill
func (s *Scope) onPath(name string) bool {
	return s.which(name, s.environment()) != ""
}
