package speech

import (
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Environ builds the subprocess environment for a profile job, stripping sensitive credentials except extra.
func (j *Job) Environ(extra map[string]string) []string {
	return proc.Environ(j.Speech.terminal.ChildEnv(j.Config, extra))
}

// Which finds executable name on the profile environment PATH, caching results across survey lookups.
func (j *Job) Which(name string) string {
	if j.survey != nil {
		programs := j.survey.programs()
		return programs.get(name, func() string { return packages.Which(name, programs.with) })
	}
	return packages.Which(name, j.searchPath())
}

// searchPath returns the PATH value from the profile child environment.
func (j *Job) searchPath() string {
	env := j.Speech.terminal.ChildEnv(j.Config, nil)
	key, _ := terminal.PathKey(env)
	return env[key]
}

// Scratch returns the profile scratch directory (also used as TMPDIR for subprocesses), or empty if unavailable.
func (j *Job) Scratch() string {
	return terminal.Scratch(j.Config.ProfileDir(j.Config.Profile()))
}

// Passed returns set profile environment variables keyed with _ICEBATH_FORCE_ for subprocess passthrough.
func (j *Job) Passed(names []string) map[string]string {
	out := map[string]string{}
	for _, name := range names {
		if value, ok := j.Config.LookupEnv(name); ok {
			out["_ICEBATH_FORCE_"+name] = value
		}
	}
	return out
}

// Python returns the interpreter path for a provisioned Python extra, or an AbsentError with install instructions.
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

// Provisioned reports whether the Python extra is installed, caching results across survey lookups.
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

// Unsupported returns the reason a Python extra cannot run on this computer, or empty if supported.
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
