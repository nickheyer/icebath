package packages

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Install stamp keys a Nix package of icebath writes to describe the Python environment its build closed over.
const (
	// Interpreter of the package's Python environment.
	nixPython = "python"
	// Site directory the environment imports from, repeated in import order.
	nixPythonPath = "pythonpath"
)

// nixRemedy tells the user how to admit what a Nix package lacks. Admission never changes anything.
const nixRemedy = "Add them to the icebath Nix package (extraPythonPackages) and rebuild it. Nothing was changed."

// nixRepair tells the user how to repair a Python environment that belongs to the Nix package.
const nixRepair = "Rebuild or reinstall the icebath Nix package to repair it."

// nixClosure is the immutable dependency environment a Nix package of icebath was built with.
type nixClosure struct {
	// Interpreter of the closure's Python environment, or "" when the package carries no Python environment.
	python string
	// Site directories the interpreter imports from, where the first holding a distribution wins
	importPath []string
	// Interpreter version, probed once, and the probe's failure.
	probe       sync.Once
	short, full string
	probed      error
}

// nixPackage returns the closure of the Nix package this process runs from, or nil when icebath was installed another way.
var nixPackage = sync.OnceValue(func() *nixClosure {
	in := installation()
	if in.Method != install.Nix {
		return nil
	}
	closure := &nixClosure{}
	if in.Tree == "" {
		return closure
	}
	f, err := os.Open(filepath.Join(in.Tree, install.StampName))
	if err != nil {
		return closure
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(lines.Text(), "\xef\xbb\xbf")), "=")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}
		switch value = strings.TrimSpace(value); strings.TrimSpace(key) {
		case nixPython:
			closure.python = value
		case nixPythonPath:
			if value != "" {
				closure.importPath = append(closure.importPath, value)
			}
		}
	}
	if lines.Err() != nil {
		// A stamp that cannot be read whole names no environment, so sets are built as on any other install.
		return &nixClosure{}
	}
	return closure
})

// pythonClosure returns the Nix package's Python environment when it carries one, which then serves every Python set.
func pythonClosure() *nixClosure {
	if c := nixPackage(); c != nil && c.python != "" {
		return c
	}
	return nil
}

// distribution is an installed Python distribution's core metadata.
type distribution struct {
	name, version string
	// Requires-Dist entries, markers included.
	requires []string
}

// distributions reads every distribution on the closure's import path keyed by normalized name, the first on the path winning.
func (c *nixClosure) distributions() map[string]distribution {
	found := map[string]distribution{}
	for _, site := range c.importPath {
		infos, _ := filepath.Glob(filepath.Join(site, "*.dist-info"))
		eggs, _ := filepath.Glob(filepath.Join(site, "*.egg-info"))
		for _, info := range slices.Concat(infos, eggs) {
			metadata := filepath.Join(info, "METADATA")
			if strings.HasSuffix(info, ".egg-info") {
				metadata = filepath.Join(info, "PKG-INFO")
			}
			d, ok := readMetadata(metadata)
			if !ok {
				continue
			}
			if _, taken := found[normalName(d.name)]; !taken {
				found[normalName(d.name)] = d
			}
		}
	}
	return found
}

// readMetadata parses the RFC 822 header block of a METADATA or PKG-INFO file.
func readMetadata(path string) (distribution, bool) {
	f, err := os.Open(path)
	if err != nil {
		return distribution{}, false
	}
	defer f.Close()
	var d distribution
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 64*1024), 1024*1024)
	for lines.Scan() {
		line := lines.Text()
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(key) {
		case "name":
			d.name = value
		case "version":
			d.version = value
		case "requires-dist":
			d.requires = append(d.requires, value)
		}
	}
	return d, lines.Err() == nil && d.name != ""
}

// pythonVersion matches the output of python --version.
var pythonVersion = lazyRegexp(`Python (\d+)\.(\d+)\.(\d+)`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// version reports the closure interpreter's short and full Python version, probed once.
func (c *nixClosure) version() (string, string, error) {
	c.probe.Do(func() {
		out, err := run(context.Background(), command{argv: []string{c.python, "--version"}, env: proc.Machine(), timeout: 15 * time.Second})
		if err != nil {
			c.probed = err
			return
		}
		m := pythonVersion().FindStringSubmatch(out.stdout + out.stderr)
		if m == nil {
			c.probed = fmt.Errorf("%s did not report its version", c.python)
			return
		}
		c.short, c.full = m[1]+"."+m[2], m[1]+"."+m[2]+"."+m[3]
	})
	return c.short, c.full, c.probed
}

// unmet returns each requirement in specs the installed distributions do not satisfy, as readable entries. A requested feature of an
// installed distribution is followed into what that distribution requires for it. walked ends cycles between features.
func unmet(specs []requirement, installed map[string]distribution, env map[string]string, walked map[[2]string]bool) []string {
	var missing []string
	for _, r := range specs {
		if ok, err := r.applies(withExtra(env, "")); err != nil || !ok {
			continue
		}
		d, found := installed[r.key]
		if !found {
			missing = append(missing, r.String())
			continue
		}
		for _, feature := range slices.Sorted(slices.Values(r.extras)) {
			edge := [2]string{r.key, feature}
			if walked[edge] {
				continue
			}
			walked[edge] = true
			missing = append(missing, unmet(featureRequirements(d.requires, feature, env), installed, env, walked)...)
		}
		if r.url == "" && !satisfies(d.version, r.specifier) {
			missing = append(missing, fmt.Sprintf("%s (found %s)", r, d.version))
		}
	}
	return missing
}

// lacks returns what the closure is missing for Python set e on target, as readable entries naming the set.
func (c *nixClosure) lacks(e *Extra, target string) ([]string, error) {
	if reason := e.Unsupported[target]; reason != "" {
		return []string{fmt.Sprintf("set %s (not supported on this system: %s)", e.Title, strs.Line(reason))}, nil
	}
	short, full, err := c.version()
	if err != nil {
		return nil, Failure(e.Title, "Could not run the Nix package's Python at "+c.python+": "+err.Error(), nixRepair)
	}
	env, err := markerEnv(target, short, full)
	if err != nil {
		return nil, err
	}
	var specs []requirement
	for _, spec := range e.Requires {
		r, err := parseRequirement(spec)
		if err != nil {
			return nil, Failure(e.Title, err.Error(), "")
		}
		specs = append(specs, r)
	}
	var out []string
	for _, entry := range unmet(specs, c.distributions(), env, map[[2]string]bool{}) {
		out = append(out, fmt.Sprintf("%s (set %s)", entry, e.Title))
	}
	return out, nil
}

// admit checks Python set e against the Nix package's Python environment, returning its interpreter when every requirement is met
// and refusing by name otherwise. Admission never builds an environment.
func (c *nixClosure) admit(e *Extra, target string) (string, error) {
	if !fsx.Executable(c.python) {
		return "", Failure(e.Title, "The Nix package names a Python interpreter at "+c.python+" that is missing.", nixRepair)
	}
	lacking, err := c.lacks(e, target)
	if err != nil {
		return "", err
	}
	if len(lacking) > 0 {
		return "", Failure(e.Title, "The Nix package's Python environment lacks "+strs.And(lacking)+".", nixRemedy)
	}
	return c.python, nil
}

// admitted reports whether the Nix package's Python environment satisfies set e on target.
func (c *nixClosure) admitted(e *Extra, target string) bool {
	_, err := c.admit(e, target)
	return err == nil
}

// commands returns the command names p puts on PATH on target: its linked names, or its binary's name.
func (p *Package) commands(target string) []string {
	if len(p.Linked) > 0 {
		return p.Linked
	}
	rel := p.Binary[target]
	if rel == "" {
		if strings.HasPrefix(target, "win32") {
			rel = p.Binary["win32"]
		} else {
			rel = p.Binary["posix"]
		}
	}
	if rel == "" {
		return nil
	}
	base := filepath.Base(filepath.FromSlash(rel))
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		base = strings.TrimSuffix(base, ext)
	}
	return []string{base}
}

// provided returns where the Nix package supplies required program p on the server PATH, or "" when icebath was not installed by Nix
// or p is optional. Store directories and icebath's link folder are skipped, so only programs outside the managed store count.
func (h *Packages) provided(cfg *config.Config, p *Package) string {
	target := CurrentTarget()
	if nixPackage() == nil || p.Internal || p.optionalOn(target) {
		return ""
	}
	env := h.spawned(cfg)
	skip := map[string]bool{filepath.Clean(LinkFolder()): true}
	for _, dir := range h.storeDirs() {
		skip[filepath.Clean(dir)] = true
	}
	var dirs []string
	for _, dir := range filepath.SplitList(env[pathKey(env)]) {
		if dir != "" && !skip[filepath.Clean(dir)] && !strings.HasPrefix(filepath.Clean(dir), h.storeRoot()+string(filepath.Separator)) {
			dirs = append(dirs, dir)
		}
	}
	path := strings.Join(dirs, string(os.PathListSeparator))
	for _, name := range p.commands(target) {
		if found := Which(name, path); found != "" {
			return found
		}
	}
	return ""
}
