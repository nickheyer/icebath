package extensions

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/manifests"
	"github.com/lotekrelay/icebath/v2/internal/extensions/packs"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Go module path required by Go extensions using the extensionsdk.
const sdkModule = "github.com/lotekrelay/icebath/v2"

// Report summarizes validation findings for an extension directory or pack file.
type Report struct {
	// Validated absolute path and whether the target is a pack file.
	Path string
	Pack bool
	// Extension or pack name and title from the manifest, if present.
	Name, Title string
	// Permission summary lines for an extension (empty for packs).
	Allows []string
	// Capabilities registered during the validation trial run, keyed by kind noun.
	Registered map[string][]string
	Findings   []manifests.Finding
}

// Refused reports whether any finding has level manifests.Refused.
func (r *Report) Refused() bool {
	return slices.ContainsFunc(r.Findings, func(f manifests.Finding) bool { return f.Level == manifests.Refused })
}

// Verdict says whether an install of what was validated would go ahead: refused when a finding refuses it, warned when a finding
// warns, and valid otherwise.
func (r *Report) Verdict() extensionsv1.Verdict {
	switch {
	case r.Refused():
		return extensionsv1.Verdict_VERDICT_REFUSED
	case slices.ContainsFunc(r.Findings, func(f manifests.Finding) bool { return f.Level == manifests.Warned }):
		return extensionsv1.Verdict_VERDICT_WARNED
	}
	return extensionsv1.Verdict_VERDICT_VALID
}

// Sorted returns the findings most serious first (refused, then warned, then noted), each level in the order the checks found them.
func (r *Report) Sorted() []manifests.Finding {
	findings := slices.Clone(r.Findings)
	slices.SortStableFunc(findings, func(a, b manifests.Finding) int { return cmp.Compare(b.Level, a.Level) })
	return findings
}

// Commanding registers a callback returning profile slash commands so validation can detect command name conflicts.
func (h *Extensions) Commanding(commands func(cfg *config.Config) []slash.Command) {
	h.commands = commands
}

// Validate checks an extension directory or pack file against all install and runtime rules without modifying the profile.
func (h *Extensions) Validate(ctx context.Context, cfg *config.Config, path string) (*Report, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("Specify an absolute path to an extension folder or pack file.")
	}
	whole, ok := localFolder(path)
	if !ok {
		// The server may run in a different working directory than the client, so require an absolute path.
		return nil, errors.New("Specify an absolute path, such as ~/code/my-extension.")
	}
	info, err := os.Stat(whole)
	switch {
	case err != nil:
		return nil, fmt.Errorf("Path not found: %s.", whole)
	case info.Mode().IsRegular() && (filepath.Base(whole) == ManifestFile || filepath.Base(whole) == portableFile):
		whole = filepath.Dir(whole)
	case info.Mode().IsRegular():
		return h.validatePack(ctx, cfg, whole)
	case !info.IsDir():
		return nil, fmt.Errorf("%s is neither a directory nor a regular file.", whole)
	}
	return h.validateFolder(ctx, cfg, whole)
}

// manifestShape builds the YAML validation schema from Manifest, supplying custom shapes for types with custom unmarshalers.
func manifestShape() *manifests.Shape {
	scalar := &manifests.Shape{Text: true}
	return manifests.ShapeOf(reflect.TypeFor[Manifest](), map[reflect.Type]*manifests.Shape{
		reflect.TypeFor[words]():  {Text: true, Items: scalar},
		reflect.TypeFor[person](): {Text: true, Keys: map[string]*manifests.Shape{"name": scalar, "email": scalar, "url": scalar}},
		reflect.TypeFor[choice](): {Text: true, Keys: map[string]*manifests.Shape{"value": scalar, "title": scalar, "about": scalar}},
		reflect.TypeFor[EnvSpec](): {Text: true, Keys: map[string]*manifests.Shape{"name": scalar, "about": scalar, "url": scalar,
			"secret": scalar, "private": scalar}},
		reflect.TypeFor[yaml.Node](): nil,
	})
}

// manifestRules constructs validation rules from the runtimes, grants, and version supported by this build.
func (h *Extensions) manifestRules() manifests.Rules {
	var kinds, requests []string
	for _, kind := range h.Kinds() {
		if kind.Grant != "" && !slices.Contains(kinds, kind.Grant) {
			kinds = append(kinds, kind.Grant)
		}
	}
	for _, answer := range h.Answers() {
		if answer.Grant != "" && !slices.Contains(requests, answer.Grant) {
			requests = append(requests, answer.Grant)
		}
	}
	return manifests.Rules{Format: manifestFormat, Name: ValidName, Runtimes: h.Forms(), Slots: slotKinds, Kinds: kinds, Requests: requests,
		Reserved: extensionsconfig.Reserved,
		Roots:    []string{"$ICEBATH_HOME", "$EXTENSION_DIR", "$EXTENSION_DATA"}, Version: provider.Version()}
}

// validateFolder validates an extension directory's manifest, ignored parts, skills, examiners, binaries/SDK, security scan, name collisions,
// and trial run.
func (h *Extensions) validateFolder(ctx context.Context, cfg *config.Config, dir string) (*Report, error) {
	r := &Report{Path: dir}
	add := func(file string, line int, level manifests.Level, format string, args ...any) {
		r.Findings = append(r.Findings, manifests.Finding{File: file, Line: line, Level: level, Text: fmt.Sprintf(format, args...)})
	}
	if data, err := os.ReadFile(filepath.Join(dir, ManifestFile)); err == nil {
		r.Findings = append(r.Findings, manifests.Check(ManifestFile, data, manifestShape(), h.manifestRules())...)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else {
		h.portableFindings(dir, add)
	}
	m, err := ReadManifest(dir)
	if err != nil {
		if !r.Refused() {
			add(ManifestFile, 0, manifests.Refused, "Install would reject this extension: %s", strs.Full(err.Error()))
		}
		return r, nil
	}
	r.Name, r.Title, r.Allows = m.Name, cmp.Or(m.Title, m.Name), h.Allows(m)
	if !m.Code() && len(m.Commands)+len(m.Skills)+len(m.Locales)+len(m.Servers)+len(m.Jobs) == 0 {
		add(ManifestFile, 0, manifests.Warned, "Extension has no code, commands, skills, locales, MCP servers, or jobs.")
	}
	// A warning the manifest check already gave with its line is not repeated.
	for _, said := range m.Ignored {
		if !slices.ContainsFunc(r.Findings, func(f manifests.Finding) bool { return f.Text == said }) {
			add(ManifestFile, 0, manifests.Warned, "%s", said)
		}
	}
	for _, folder := range m.Skills {
		if !fsx.IsDir(filepath.Join(dir, filepath.FromSlash(folder))) {
			add(ManifestFile, 0, manifests.Warned, "Skills directory %s does not exist.", folder)
		}
	}
	for _, line := range slices.Concat(m.availabilityLines(), m.liveLines(ctx, cfg.Getenv)) {
		add(ManifestFile, 0, manifests.Noted, "%s", line)
	}
	if why := m.unavailable(); why != "" {
		add(ManifestFile, 0, manifests.Warned, "Install would refuse this extension on this computer: %s", why)
	}
	notes, err := h.Examine(cfg, m, dir)
	if err != nil {
		add(ManifestFile, 0, manifests.Refused, "Install would reject this extension: %s", strs.Full(err.Error()))
	}
	for _, note := range notes {
		add(ManifestFile, 0, manifests.Noted, "%s", strs.Full(note))
	}
	builds := h.codeFindings(dir, m, add)
	oauthFindings(dir, m, add)
	h.scanFindings(ctx, cfg, dir, m, add)
	h.takenFindings(cfg, m, nil, add)
	if m.Code() && !r.Refused() {
		r.Registered = h.tryOut(ctx, cfg, dir, m, builds, add)
	}
	slices.SortStableFunc(r.Findings, func(a, b manifests.Finding) int {
		if a.File != b.File {
			return strings.Compare(a.File, b.File)
		}
		return a.Line - b.Line
	})
	return r, nil
}

// portableFindings checks an Agent Plugins plugin.json manifest for JSON syntax errors, ignored keys, and missing metadata.
func (h *Extensions) portableFindings(dir string, add func(file string, line int, level manifests.Level, format string, args ...any)) {
	for _, file := range []string{portableFile, ".claude-plugin/" + portableFile} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil {
			continue
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(data, &doc); err != nil {
			line := 0
			if syntax, ok := errors.AsType[*json.SyntaxError](err); ok {
				line = bytes.Count(data[:min(int(syntax.Offset), len(data))], []byte("\n")) + 1
			}
			add(file, line, manifests.Refused, "Invalid JSON: %s", strs.Full(err.Error()))
			return
		}
		add(file, 0, manifests.Noted, "Loaded as an Agent Plugins manifest (using name, version, description, author, homepage, "+
			"repository, license, keywords, commands, skills, mcp.json servers, and the extensions.%s namespace).", portableVendors[0])
		read := []string{"name", "version", "description", "author", "homepage", "repository", "license", "keywords", "extensions"}
		for _, key := range slices.Sorted(maps.Keys(doc)) {
			if !slices.Contains(read, key) {
				add(file, 0, manifests.Noted, "Key %s is ignored by icebath.", key)
			}
		}
		var namespaces map[string]json.RawMessage
		if raw, ok := doc["extensions"]; ok && json.Unmarshal(raw, &namespaces) == nil {
			for _, vendor := range slices.Sorted(maps.Keys(namespaces)) {
				if !slices.Contains(portableVendors, vendor) {
					add(file, 0, manifests.Noted, "Namespace extensions.%s belongs to another program and is ignored by icebath.", vendor)
				}
			}
		}
		for _, field := range []string{"version", "description"} {
			if _, ok := doc[field]; !ok {
				add(file, 0, manifests.Warned, "Missing %s, which is shown in the catalog and extension details.", field)
			}
		}
		return
	}
	add(ManifestFile, 0, manifests.Refused, "Missing %s or %s; directory is not an extension.", ManifestFile, portableFile)
}

// codeFindings verifies the extension entrypoint binary or Go module setup and reports whether install must build from source.
func (h *Extensions) codeFindings(dir string, m *Manifest, add func(file string, line int, level manifests.Level, format string,
	args ...any)) bool {
	if !m.Code() {
		return false
	}
	entry := filepath.Join(dir, filepath.FromSlash(m.Entry[0]))
	source := fsx.IsFile(filepath.Join(dir, "go.mod"))
	builds := false
	switch {
	case !fsx.Exists(entry) && source:
		builds = true
		add("go.mod", 0, manifests.Noted, "Entry %s is absent; installation will compile it from Go source.", m.Entry[0])
	case !fsx.Exists(entry):
		add(ManifestFile, 0, manifests.Refused, "Missing declared entry %s and no go.mod found to build it from source.",
			m.Entry[0])
	default:
		if why := entryForm(entry, m.Runtime); why != "" {
			add(m.Entry[0], 0, manifests.Refused, "Entry %s %s", m.Entry[0], why)
		} else if m.Runtime == Program && goruntime.GOOS != "windows" && !fsx.Executable(entry) {
			add(m.Entry[0], 0, manifests.Warned, "Entry %s is not executable; set executable permissions before running.", m.Entry[0])
		}
	}
	if source {
		sdkFindings(filepath.Join(dir, "go.mod"), add)
	}
	return builds
}

// entryForm validates the magic header of path for the declared runtime, returning empty if valid.
func entryForm(path, form string) string {
	file, err := os.Open(path)
	if err != nil {
		return "cannot be read: " + strs.Sentence(err.Error())
	}
	defer file.Close()
	head := make([]byte, 4)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	if form == Wasm {
		if !bytes.Equal(head, []byte{0x00, 0x61, 0x73, 0x6d}) {
			return "is not a valid WebAssembly module; build with GOOS=wasip1 GOARCH=wasm or update entry."
		}
		return ""
	}
	switch {
	case bytes.HasPrefix(head, []byte("#!")) && goruntime.GOOS != "windows":
	case goruntime.GOOS == "windows" && bytes.HasPrefix(head, []byte("MZ")):
	case goruntime.GOOS == "linux" && bytes.Equal(head, []byte{0x7f, 'E', 'L', 'F'}):
	case goruntime.GOOS == "darwin" && machO(head):
	default:
		return "cannot run on this system (wrong architecture/OS or not a valid executable)."
	}
	return ""
}

// machO reports whether head starts with a Mach-O single-arch or universal binary magic header.
func machO(head []byte) bool {
	for _, magic := range [][]byte{{0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf}, {0xce, 0xfa, 0xed, 0xfe}, {0xcf, 0xfa, 0xed, 0xfe},
		{0xca, 0xfe, 0xba, 0xbe}} {
		if bytes.Equal(head, magic) {
			return true
		}
	}
	return false
}

// go.mod dependency and replace directive patterns and pseudo-version pattern.
var (
	goRequire     = lazyRegexp(`^\s*(?:require\s+)?([A-Za-z0-9][^\s]*)\s+(v[0-9][^\s]*)`)
	goReplace     = lazyRegexp(`^\s*(?:replace\s+)?([A-Za-z0-9][^\s]*)(?:\s+v[^\s]*)?\s+=>\s+([^\s]+)`)
	pseudoVersion = lazyRegexp(`-[0-9]{14}-[0-9a-f]{12}$`)
)

// sdkFindings checks the extensionsdk dependency version and replace directives in go.mod.
func sdkFindings(path string, add func(file string, line int, level manifests.Level, format string, args ...any)) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	version, line, replaced := "", 0, ""
	scanner := bufio.NewScanner(file)
	requirePattern := goRequire()
	replacePattern := goReplace()
	for n := 1; scanner.Scan(); n++ {
		text := strings.TrimSpace(scanner.Text())
		if m := replacePattern.FindStringSubmatch(text); m != nil && strings.Contains(text, "=>") && m[1] == sdkModule {
			replaced = m[2]
			continue
		}
		if m := requirePattern.FindStringSubmatch(text); m != nil && m[1] == sdkModule {
			version, line = m[2], n
		}
	}
	this := provider.Version()
	switch {
	case version == "":
		add("go.mod", 0, manifests.Noted, "Does not require %s; implements extension protocol version %d directly.",
			sdkModule, wire.Version)
	case replaced != "":
		add("go.mod", line, manifests.Noted, "Uses local icebath replace %s instead of %s.", replaced, version)
	case pseudoVersion().MatchString(version):
		add("go.mod", line, manifests.Noted, "Pins icebath to commit pseudo-version %s rather than a release.", version)
	case this != "dev" && strs.CompareVersions(strings.TrimPrefix(version, "v"), strings.TrimPrefix(this, "v")) > 0:
		add("go.mod", line, manifests.Warned, "Built against extensionsdk %s, which is newer than this icebath (%s); some requests may be unsupported.",
			version, this)
	}
}

// scanFindings runs the security scanner in community trust mode.
func (h *Extensions) scanFindings(ctx context.Context, cfg *config.Config, dir string, m *Manifest,
	add func(file string, line int, level manifests.Level, format string, args ...any)) {
	verdict, scanned, err := h.skills.Scan(ctx, cfg, dir, "community")
	switch {
	case err != nil:
		add(ManifestFile, 0, manifests.Warned, "Security scan failed: %s", strs.Full(err.Error()))
		return
	case !scanned:
		add(ManifestFile, 0, manifests.Noted, "Security scanner is not available in this build; scan skipped.")
		return
	case !cfg.GetBool(extensionsconfig.Scan):
		add(ManifestFile, 0, manifests.Noted, "Security scan is disabled in this profile, though other profiles still scan.")
	}
	report := strings.TrimSpace(verdict.Report)
	switch {
	case !verdict.Allowed:
		add(ManifestFile, 0, manifests.Refused, "Security scan flagged dangerous content in %s; installation blocked unless forced: %s",
			m.Name, report)
	case verdict.Level != "safe":
		add(ManifestFile, 0, manifests.Warned, "Security scan flagged caution items in %s: %s", m.Name, report)
	}
}

// takenFindings warns on tool or slash command name collisions with existing profile tools and commands.
func (h *Extensions) takenFindings(cfg *config.Config, m *Manifest, registered []string,
	add func(file string, line int, level manifests.Level, format string, args ...any)) {
	for _, tool := range m.Adds.Tools {
		if def, ok := h.tools.Def(tool); ok && def.Toolset != m.Name {
			add(ManifestFile, 0, manifests.Warned, "Tool name %s collides with an existing tool; one will be shadowed.", tool)
		}
	}
	if h.commands == nil {
		return
	}
	own := map[string]bool{}
	if installed, ok := h.Extension(cfg, m.Name); ok && installed.Manifest != nil {
		for _, command := range installed.Manifest.Commands {
			own[command.Name] = true
		}
		if guest, ok := h.Runs(cfg.Profile(), m.Name); ok {
			for _, item := range Specs[protocolv1.Command](guest) {
				own[cmp.Or(item.Spec.GetName(), item.Key)] = true
			}
		}
	}
	taken := map[string]bool{}
	for _, command := range h.commands(cfg) {
		// Project-scoped commands yield to extension commands.
		if len(command.Folders) > 0 {
			continue
		}
		for _, name := range append([]string{command.Name}, command.Aliases...) {
			if !own[name] {
				taken[name] = true
			}
		}
	}
	names := registered
	for _, command := range m.Commands {
		names = append(names, command.Name)
	}
	for _, name := range strs.Unique(names) {
		if taken[name] {
			add(ManifestFile, 0, manifests.Warned, "Command /%s conflicts with an existing profile command and will be skipped.", name)
		}
	}
}

// tryOut executes a staged copy of the extension in an isolated trial run and validates its offered registrations.
func (h *Extensions) tryOut(ctx context.Context, cfg *config.Config, dir string, m *Manifest, builds bool,
	add func(file string, line int, level manifests.Level, format string, args ...any)) map[string][]string {
	base := filepath.Join(cacheFolder(cfg, "trials"), strs.Random(12))
	defer os.RemoveAll(base)
	files := filepath.Join(base, "files")
	if err := copyFolder(dir, files); err != nil {
		add(ManifestFile, 0, manifests.Refused, "Failed to copy extension directory for trial run: %s", strs.Full(err.Error()))
		return nil
	}
	if builds {
		if err := h.build(ctx, cfg, files, m); err != nil {
			add("go.mod", 0, manifests.Refused, "%s", strs.Full(err.Error()))
			return nil
		}
	}
	e := &Extension{Name: m.Name, Dir: files, Manifest: m, On: true, data: filepath.Join(base, "data"),
		log: filepath.Join(base, m.Name+".log"), trial: &trial{}}
	g := &Guest{host: h, profile: cfg.Profile(), extension: e}
	err := g.ensure(ctx, true)
	g.Stop()
	if err != nil {
		add(m.Entry[0], 0, manifests.Refused, "Failed to load in trial run: %s", strs.Full(err.Error()))
		return nil
	}
	if m.Runtime == Program {
		add(m.Entry[0], 0, manifests.Noted, "Native program extensions can access network and files directly; trial mode only blocks icebath host requests.")
	}
	e.trial.mu.Lock()
	offered, asked := slices.Clone(e.trial.offered), slices.Clone(e.trial.asked)
	e.trial.mu.Unlock()
	for _, said := range asked {
		add(m.Entry[0], 0, manifests.Noted, "%s", said)
	}
	registered, commands := h.offeredFindings(e, offered, add)
	h.takenFindings(cfg, &Manifest{Name: m.Name}, commands, add)
	return registered
}

// offeredFindings checks registrations offered by extension code against host kinds, grants, duplicates, and manifest adds declarations.
func (h *Extensions) offeredFindings(e *Extension, offered []*protocolv1.Registration,
	add func(file string, line int, level manifests.Level, format string, args ...any)) (map[string][]string, []string) {
	m := e.Manifest
	kinds := map[string]Kind{}
	for _, kind := range h.Kinds() {
		kinds[kind.Name()] = kind
	}
	registered := map[string][]string{}
	seen := map[string]bool{}
	var tools, hooks, commands []string
	for _, registration := range offered {
		spec := registration.GetSpec()
		if spec == nil {
			add(m.Entry[0], 0, manifests.Warned, "Registration %s has a nil spec and will be ignored.", registration.GetKey())
			continue
		}
		name := string(spec.MessageName())
		kind, ok := kinds[name]
		key := registration.GetKey()
		switch {
		case !ok:
			add(m.Entry[0], 0, manifests.Warned, "Registration %s uses unsupported spec %s and will be ignored.", key, name)
			continue
		case key == "":
			add(m.Entry[0], 0, manifests.Warned, "Registered a %s with an empty key; ignoring.", kind.Noun)
			continue
		case seen[name+"\n"+key]:
			add(m.Entry[0], 0, manifests.Warned, "Duplicate %s registration key %s; ignoring duplicate.", kind.Noun, key)
			continue
		case kind.Grant != "" && !slices.Contains(m.Grants.Kinds, kind.Grant):
			add(ManifestFile, 0, manifests.Warned, "Registers %s %s, which requires %q under grants.kinds to activate.", kind.Noun, key, kind.Grant)
		case kind.Vetted:
			add(ManifestFile, 0, manifests.Noted, "%s %s is only accepted from official or verified catalog extensions.",
				strs.Capital(kind.Noun), key)
		}
		seen[name+"\n"+key] = true
		message := kind.Spec.ProtoReflect().New().Interface()
		if err := spec.UnmarshalTo(message); err != nil {
			add(m.Entry[0], 0, manifests.Warned, "Invalid %s %s spec: %s", kind.Noun, key, strs.Full(err.Error()))
			continue
		}
		if kind.Faults != nil {
			for _, fault := range kind.Faults(message) {
				add(m.Entry[0], 0, manifests.Warned, "Invalid %s %s: %s", kind.Noun, key, strs.Lower(strs.Full(fault)))
			}
		}
		shown := key
		switch spec := message.(type) {
		case *protocolv1.Tool:
			shown = cmp.Or(spec.GetName(), key)
			tools = append(tools, shown)
		case *protocolv1.Hook:
			hooks = append(hooks, key, spec.GetPoint())
		case *protocolv1.Command:
			shown = cmp.Or(spec.GetName(), key)
			commands = append(commands, shown)
		}
		registered[kind.Noun] = append(registered[kind.Noun], shown)
	}
	for _, check := range []struct {
		noun               string
		declared, actually []string
	}{{"tool", m.Adds.Tools, tools}, {"hook", m.Adds.Hooks, hooks}} {
		for _, declared := range check.declared {
			if !slices.Contains(check.actually, declared) {
				add(ManifestFile, 0, manifests.Warned, "Manifest declares %s %s in adds, but extension code did not register it.", check.noun,
					declared)
			}
		}
		for _, actual := range check.actually {
			if check.noun == "tool" && !slices.Contains(check.declared, actual) {
				add(ManifestFile, 0, manifests.Warned, "Extension registers tool %s, which is missing from adds.tools in the manifest.", actual)
			}
		}
	}
	return registered, commands
}

// Declared checks registrations offered by a running extension against its manifest declarations and grants.
func (h *Extensions) Declared(e *Extension) []string {
	if e.Manifest == nil || !e.Manifest.Code() {
		return nil
	}
	var out []string
	h.offeredFindings(e, h.Offers(e), func(_ string, _ int, level manifests.Level, format string, args ...any) {
		if level != manifests.Noted {
			out = append(out, fmt.Sprintf(format, args...))
		}
	})
	return out
}

// PulledFrom checks whether e matches a removed catalog entry by name or repository URL.
func PulledFrom(removed []Removed, e *Extension) (Removed, bool) {
	return pulled(removed, cmp.Or(e.Record.Entry, e.Name), e.Record.URL)
}

// Told returns a user-facing notice explaining when and why r was removed from the catalog.
func (r Removed) Told(title string) string {
	return r.told(title)
}

// validatePack validates a pack YAML file against syntax rules, the catalog, and installed extension setting schemas.
func (h *Extensions) validatePack(ctx context.Context, cfg *config.Config, path string) (*Report, error) {
	r := &Report{Path: path, Pack: true}
	file := filepath.Base(path)
	add := func(line int, level manifests.Level, format string, args ...any) {
		r.Findings = append(r.Findings, manifests.Finding{File: file, Line: line, Level: level, Text: fmt.Sprintf(format, args...)})
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pack, err := packs.Read(data, file)
	if err != nil {
		line := 0
		if rest, ok := strings.CutPrefix(err.Error(), "Line "); ok {
			number, _, _ := strings.Cut(rest, ":")
			line, _ = strconv.Atoi(number)
		}
		add(line, manifests.Refused, "%s", err.Error())
		return r, nil
	}
	r.Name, r.Title = pack.Name, pack.Name
	if pack.Version == "" {
		add(0, manifests.Warned, "Pack has no version.")
	}
	if pack.Description == "" {
		add(0, manifests.Noted, "Pack has no description.")
	}
	entries, removed, catalogErr := h.Offered(ctx, cfg, false)
	if catalogErr != nil && len(entries) == 0 {
		add(0, manifests.Noted, "Catalog unavailable; skipping catalog entry checks: %s", strs.Full(catalogErr.Error()))
	}
	for _, entry := range pack.Extensions {
		if entry.Repo != "" {
			address := entry.Address()
			switch {
			case strings.HasPrefix(address, "http://"):
				add(0, manifests.Refused, "Extension %s uses http; use https or ssh instead.", entry.Shown())
			case !strings.HasPrefix(address, "https://") && !strings.HasPrefix(address, "ssh://") && !strings.HasPrefix(address, "git@"):
				add(0, manifests.Refused, "Extension %s has an invalid repository %q; specify owner/repo or a git URL.",
					entry.Shown(), entry.Repo)
			}
			if gone, ok := pulled(removed, "", address); ok {
				add(0, manifests.Refused, "%s", gone.told(entry.Shown()))
			}
			continue
		}
		if gone, ok := pulled(removed, entry.Name, ""); ok {
			add(0, manifests.Refused, "%s", gone.told(entry.Name))
			continue
		}
		at := slices.IndexFunc(entries, func(e Entry) bool { return e.Name == entry.Name })
		switch {
		case at < 0 && len(entries) > 0:
			add(0, manifests.Refused, "Catalog has no extension named %s; specify its repository under repo.", entry.Name)
		case at < 0:
		case entries[at].Commit != entry.Ref:
			add(0, manifests.Noted, "Pack pins %s at %s instead of catalog-reviewed commit %s, so it installs with community trust and will offer an update afterward.",
				entry.Name, entry.Ref, entries[at].Commit)
		case entries[at].Problem() != "":
			add(0, manifests.Warned, "%s cannot be installed here: %s", entry.Name, entries[at].Problem())
		}
	}
	for _, seed := range pack.Seeds {
		if !slices.ContainsFunc(pack.Extensions, func(e packs.Entry) bool { return e.Name == seed.Extension }) &&
			!h.Has(cfg, seed.Extension) {
			add(0, manifests.Noted, "Pack seeds settings for %s, which is not listed in plugins; they apply only if %s is already installed.",
				seed.Extension, seed.Extension)
		}
		installed, ok := h.Extension(cfg, seed.Extension)
		if !ok || installed.Manifest == nil {
			continue
		}
		for _, key := range seed.Keys {
			spec := slices.IndexFunc(installed.Manifest.Settings, func(s SettingSpec) bool { return s.Key == key })
			if spec < 0 {
				add(0, manifests.Warned, "Pack seeds %s for %s, which is not declared by the installed extension.", key, seed.Extension)
				continue
			}
			declared := setting(seed.Extension, installed.Manifest.Settings[spec])
			if declared.Secret {
				add(0, manifests.Refused, "Pack seeds secret setting %s for %s; packs cannot set secrets.", key, seed.Extension)
			} else if _, err := declared.Check(asDeclared(declared, seed.Values[key])); err != nil {
				add(0, manifests.Warned, "Pack seeds invalid value for %s (%s): %s", key, seed.Extension, strs.Full(err.Error()))
			}
		}
	}
	if len(pack.Skills) > 0 {
		add(0, manifests.Noted, "The skills hub resolves and scans %s at install time.",
			strs.Count(len(pack.Skills), "skill"))
	}
	return r, nil
}
