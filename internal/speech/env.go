package speech

import (
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Environment of a program speech runs for the profile: its own, without the credentials programs may not see, extra on top
func (j *Job) Environ(extra map[string]string) []string {
	return proc.Environ(j.Speech.terminal.ChildEnv(j.Config, extra))
}

// Program of the name on the search path of the profile's environment, the one its programs run with. Empty when there is none. A reading
// looks each name up once, on the search path it read once
func (j *Job) Which(name string) string {
	if j.survey != nil {
		programs := j.survey.programs()
		return programs.get(name, func() string { return packages.Which(name, programs.with) })
	}
	return packages.Which(name, j.searchPath())
}

// Search path of the profile's environment, the one its programs run with
func (j *Job) searchPath() string {
	env := j.Speech.terminal.ChildEnv(j.Config, nil)
	key, _ := terminal.PathKey(env)
	return env[key]
}

// Folder the job's passing files go in, such as a recording a window sent to be transcribed or speech on its way to a file: the profile's
// scratch folder, where its commands' TMPDIR points, so those of one profile never sit where another's do; empty, the system's own, when
// it can't be made
func (j *Job) Scratch() string {
	return terminal.Scratch(j.Config.ProfileDir(j.Config.Profile()))
}

// Variables of the profile's environment by name, those set
func (j *Job) Passed(names []string) map[string]string {
	out := map[string]string{}
	for _, name := range names {
		if value, ok := j.Config.LookupEnv(name); ok {
			out["_ICEBATH_FORCE_"+name] = value
		}
	}
	return out
}

// Interpreter of a provisioned Python set of a local engine, the refusal saying where to install it when it is not installed
func (j *Job) Python(extra string) (string, error) {
	h := j.Speech.packages
	if python, ok := h.ExtraPython(extra); ok {
		return python, nil
	}
	title := h.ExtraTitle(extra)
	if reason, known := h.ExtraUnsupported(extra); known && reason != "" {
		return "", Absent(title + " can't run on this computer: " + reason)
	}
	return "", Absent(title + " is not installed. " + h.InstallHint(extra))
}

// Whether a provisioned Python set is there, looked up once by a reading
func (j *Job) Provisioned(extra string) bool {
	look := func() bool {
		_, ok := j.Speech.packages.ExtraPython(extra)
		return ok
	}
	if j.survey != nil {
		return j.survey.pythons.get(extra, look)
	}
	return look()
}

// Why a Python set can't run on this computer, empty when it can or no feature declares it. Looked up once by a reading
func (j *Job) Unsupported(extra string) string {
	look := func() string {
		reason, _ := j.Speech.packages.ExtraUnsupported(extra)
		return reason
	}
	if j.survey != nil {
		return j.survey.unsupported.get(extra, look)
	}
	return look()
}
