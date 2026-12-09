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
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/extensions/manifests"
	"github.com/nickheyer/icebath/v2/internal/extensions/packs"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// The icebath module that a Go extension requires for the extensionsdk
const sdkModule = "github.com/nickheyer/icebath/v2"

// Report lists the findings from validating an extension folder or a pack, for the user writing it
type Report struct {
	// The absolute path that was validated, and whether it is a pack
	Path string
	Pack bool
	// The name and title from the manifest. Empty when the manifest leaves them out
	Name, Title string
	// The grants an install shows for the extension. Empty when a pack was validated
	Allows []string
	// The names the code registered during a trial run, keyed by the word a user calls each kind. Empty when the extension brings only
	// files, or when its code did not load
	Registered map[string][]string
	Findings   []manifests.Finding
}

// Whether an install refuses what was validated
func (r *Report) Refused() bool {
	return slices.ContainsFunc(r.Findings, func(f manifests.Finding) bool { return f.Level == manifests.Refused })
}

// Commanding gives the validation a way to list the slash commands in a profile, so it can warn when an extension takes a command name
// that another command has
func (h *Extensions) Commanding(commands func(cfg *config.Config) []slash.Command) {
	h.commands = commands
}

// Validate checks an extension folder or a pack file for the user writing it, against everything an install refuses or warns about.
// For a folder it checks the manifest key by key at the lines they are on, that the code is there and in the right form, the SDK the
// source uses, the notes from examiners, the style files, the scan, the names the extension takes, and a trial run that checks what the
// code registers against what the manifest declares and grants. For a pack it checks every key, pin and seed. The path is absolute or
// under ~
func (h *Extensions) Validate(ctx context.Context, cfg *config.Config, path string) (*Report, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("Give the absolute path to an extension folder or a pack file.")
	}
	whole, ok := localFolder(path)
	if !ok {
		// The server may run in another folder than the window, so a path is named whole
		return nil, errors.New("Give an absolute folder or file path, such as ~/code/my-extension.")
	}
	info, err := os.Stat(whole)
	switch {
	case err != nil:
		return nil, fmt.Errorf("There is nothing at %s.", whole)
	case info.Mode().IsRegular() && (filepath.Base(whole) == ManifestFile || filepath.Base(whole) == portableFile):
		whole = filepath.Dir(whole)
	case info.Mode().IsRegular():
		return h.validatePack(ctx, cfg, whole)
	case !info.IsDir():
		return nil, fmt.Errorf("%s is neither a folder nor a file.", whole)
	}
	return h.validateFolder(ctx, cfg, whole)
}

// manifestShape gives the manifest shape the host reads, built from the Manifest type, with the shapes for the types that read themselves
// given separately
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

// manifestRules gives the manifest rules this build knows: the format it reads, the forms of code it runs, the slot kinds, the grant words
// for its kinds and answers, the words it keeps for itself under an extension section, and the folders where a grant path may start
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

// Validates an extension's folder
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
			add(ManifestFile, 0, manifests.Refused, "An install refuses it: %s", strs.Full(err.Error()))
		}
		return r, nil
	}
	r.Name, r.Title, r.Allows = m.Name, cmp.Or(m.Title, m.Name), h.Allows(m)
	if !m.Code() && len(m.Commands)+len(m.Skills)+len(m.Styles)+len(m.Locales)+len(m.Servers)+len(m.Jobs) == 0 {
		add(ManifestFile, 0, manifests.Warned, "It has no code, commands, skills, styles, language packs, MCP servers or jobs, "+
			"so it adds nothing.")
	}
	for _, file := range m.Styles {
		style, err := readStyle(dir, file)
		if err != nil {
			line := 0
			if refusal, ok := errors.AsType[*stylefile.Error](err); ok {
				line = refusal.Line
			}
			add(file, line, manifests.Refused, "The style %s can't be used. %s", file, strs.Full(err.Error()))
			continue
		}
		for _, unread := range style.Unread {
			said := fmt.Sprintf("The style %s sets %s, which style files do not have, so it is left out.", file, unread.Key)
			if near := manifests.Nearest(unread.Key, unread.Known); near != "" {
				said += " Did you mean " + near + "?"
			}
			add(file, unread.Line, manifests.Warned, "%s", said)
		}
	}
	for _, folder := range m.Skills {
		if !fsx.IsDir(filepath.Join(dir, filepath.FromSlash(folder))) {
			add(ManifestFile, 0, manifests.Warned, "Its skills folder %s does not exist.", folder)
		}
	}
	notes, err := h.Examine(cfg, m, dir)
	if err != nil {
		add(ManifestFile, 0, manifests.Refused, "An install refuses it: %s", strs.Full(err.Error()))
	}
	for _, note := range notes {
		add(ManifestFile, 0, manifests.Noted, "%s", strs.Full(note))
	}
	builds := h.codeFindings(dir, m, add)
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

// portableFindings reports where an Agent Plugins manifest may install differently from what its writer means: JSON that can't be parsed,
// at its line, the keys icebath reads, and MCP servers over SSE, which the format leaves out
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
			add(file, line, manifests.Refused, "It is not JSON icebath can read: %s", strs.Full(err.Error()))
			return
		}
		add(file, 0, manifests.Noted, "It is read as an Agent Plugins manifest. icebath uses its name, version, description, "+
			"author, homepage, repository, license and keywords, its commands and skills folders, and the servers in its mcp.json.")
		read := []string{"name", "version", "description", "author", "homepage", "repository", "license", "keywords"}
		for key := range doc {
			if !slices.Contains(read, key) {
				add(file, 0, manifests.Noted, "It has the key %s, which icebath does not read.", key)
			}
		}
		for _, field := range []string{"version", "description"} {
			if _, ok := doc[field]; !ok {
				add(file, 0, manifests.Warned, "It has no %s, which the catalog, its review and its page show.", field)
			}
		}
		return
	}
	add(ManifestFile, 0, manifests.Refused, "The folder has no %s or %s, so it is not an extension.", ManifestFile, portableFile)
}

// codeFindings checks that the extension code is there and in the form its runtime starts, and what the source requires from the icebath
// SDK. It returns whether an install builds the code from Go source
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
		add("go.mod", 0, manifests.Noted, "Its entry %s is not there, so an install builds it from its Go source with Go, which icebath "+
			"fetches.", m.Entry[0])
	case !fsx.Exists(entry):
		add(ManifestFile, 0, manifests.Refused, "It has no %s, the file its manifest says starts it, and no go.mod to build it from.",
			m.Entry[0])
	default:
		if why := entryForm(entry, m.Runtime); why != "" {
			add(m.Entry[0], 0, manifests.Refused, "Its entry %s %s", m.Entry[0], why)
		} else if m.Runtime == Program && goruntime.GOOS != "windows" && !fsx.Executable(entry) {
			add(m.Entry[0], 0, manifests.Warned, "Its entry %s may not be run, so it can't start: make it executable.", m.Entry[0])
		}
	}
	if source {
		sdkFindings(filepath.Join(dir, "go.mod"), add)
	}
	return builds
}

// entryForm says why the file can't start in the given form, in a sentence that follows the file name. Empty when it can. The form wasm
// takes a WebAssembly module, and the form program takes a program built for this system or a script that says what runs it
func entryForm(path, form string) string {
	file, err := os.Open(path)
	if err != nil {
		return "can't be read: " + strs.Sentence(err.Error())
	}
	defer file.Close()
	head := make([]byte, 4)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	if form == Wasm {
		if !bytes.Equal(head, []byte{0x00, 0x61, 0x73, 0x6d}) {
			return "is not a WebAssembly module. Build it with GOOS=wasip1 GOARCH=wasm, or point the entry at the module."
		}
		return ""
	}
	switch {
	case bytes.HasPrefix(head, []byte("#!")) && goruntime.GOOS != "windows":
	case goruntime.GOOS == "windows" && bytes.HasPrefix(head, []byte("MZ")):
	case goruntime.GOOS == "linux" && bytes.Equal(head, []byte{0x7f, 'E', 'L', 'F'}):
	case goruntime.GOOS == "darwin" && machO(head):
	default:
		return "can't run on this computer. It is built for another system, or is not a program."
	}
	return ""
}

// machO says whether the first bytes in a file start a macOS program, built for one architecture or for several
func machO(head []byte) bool {
	for _, magic := range [][]byte{{0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf}, {0xce, 0xfa, 0xed, 0xfe}, {0xcf, 0xfa, 0xed, 0xfe},
		{0xca, 0xfe, 0xba, 0xbe}} {
		if bytes.Equal(head, magic) {
			return true
		}
	}
	return false
}

// A go.mod requirement, alone on its line or inside a require block, and a module replace
var (
	goRequire = regexp.MustCompile(`^\s*(?:require\s+)?([A-Za-z0-9][^\s]*)\s+(v[0-9][^\s]*)`)
	goReplace = regexp.MustCompile(`^\s*(?:replace\s+)?([A-Za-z0-9][^\s]*)(?:\s+v[^\s]*)?\s+=>\s+([^\s]+)`)
	// A module version made from a commit, such as v0.0.0-20250101000000-abcdef012345
	pseudoVersion = regexp.MustCompile(`-[0-9]{14}-[0-9a-f]{12}$`)
)

// sdkFindings notes what a Go extension's go.mod requires from the icebath module, which carries the extensionsdk: nothing at all, a
// version newer than this icebath, a commit, or a local copy in place of the module
func sdkFindings(path string, add func(file string, line int, level manifests.Level, format string, args ...any)) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	version, line, replaced := "", 0, ""
	scanner := bufio.NewScanner(file)
	for n := 1; scanner.Scan(); n++ {
		text := strings.TrimSpace(scanner.Text())
		if m := goReplace.FindStringSubmatch(text); m != nil && strings.Contains(text, "=>") && m[1] == sdkModule {
			replaced = m[2]
			continue
		}
		if m := goRequire.FindStringSubmatch(text); m != nil && m[1] == sdkModule {
			version, line = m[2], n
		}
	}
	this := provider.Version()
	switch {
	case version == "":
		add("go.mod", 0, manifests.Noted, "It does not require %s, so it does not use the extensionsdk and implements extension protocol "+
			"version %d directly.", sdkModule, wire.Version)
	case replaced != "":
		add("go.mod", line, manifests.Noted, "It builds against the copy of icebath at %s in place of %s.", replaced, version)
	case pseudoVersion.MatchString(version):
		add("go.mod", line, manifests.Noted, "It requires icebath at a commit, %s, rather than a release.", version)
	case this != "dev" && strs.CompareVersions(strings.TrimPrefix(version, "v"), strings.TrimPrefix(this, "v")) > 0:
		add("go.mod", line, manifests.Warned, "It is built with the extensionsdk from icebath %s, which is newer than this icebath (%s). "+
			"Some requests may be unsupported. Build it against %s or older.", version, this, this)
	}
}

// scanFindings runs the install scan over the folder the way an install runs it on a community source
func (h *Extensions) scanFindings(ctx context.Context, cfg *config.Config, dir string, m *Manifest,
	add func(file string, line int, level manifests.Level, format string, args ...any)) {
	verdict, scanned, err := h.skills.Scan(ctx, cfg, dir, "community")
	switch {
	case err != nil:
		add(ManifestFile, 0, manifests.Warned, "The scan of installs could not run: %s", strs.Full(err.Error()))
		return
	case !scanned:
		add(ManifestFile, 0, manifests.Noted, "No scan of installs is part of this build, so nothing was scanned.")
		return
	case !cfg.GetBool(extensionsconfig.Scan):
		add(ManifestFile, 0, manifests.Noted, "Scan is off in this profile's settings, so installs here skip it. Other profiles still scan.")
	}
	report := strings.TrimSpace(verdict.Report)
	switch {
	case !verdict.Allowed:
		add(ManifestFile, 0, manifests.Refused, "The install scan found something dangerous in %s. An install is refused "+
			"unless forced: %s", m.Name, report)
	case verdict.Level != "safe":
		add(ManifestFile, 0, manifests.Warned, "The scan of installs finds something to look at in %s, which its review shows: %s", m.Name,
			report)
	}
}

// takenFindings warns when the extension takes a name that another tool or command has: tools from icebath or from other extensions, and
// slash commands in the profile. The commands its code registered count when given. An installed extension with the same name does not
// count against itself
func (h *Extensions) takenFindings(cfg *config.Config, m *Manifest, registered []string,
	add func(file string, line int, level manifests.Level, format string, args ...any)) {
	for _, tool := range m.Adds.Tools {
		if def, ok := h.tools.Def(tool); ok && def.Toolset != m.Name {
			add(ManifestFile, 0, manifests.Warned, "The tool %s is a name another tool has, so one of the two is left out.", tool)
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
		// A project command yields its name to every other command, so the extension keeps the name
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
			add(ManifestFile, 0, manifests.Warned, "The command /%s clashes with another command in the profile, so the extension's command is "+
				"skipped.", name)
		}
	}
}

// tryOut runs a staged copy of the folder through the real runtime and reads what the code registers while it loads, building the copy
// from Go source first when it needs building. No request from the code reaches the network, files outside its folder and data, the
// profile's variables, saved settings or icebath features, and each request is noted. The registrations are checked against the kinds this
// build takes, the trust kinds its grants list, keys registered twice, and the tools and hooks the manifest says it adds. It returns the
// names registered, by kind
func (h *Extensions) tryOut(ctx context.Context, cfg *config.Config, dir string, m *Manifest, builds bool,
	add func(file string, line int, level manifests.Level, format string, args ...any)) map[string][]string {
	base := filepath.Join(cacheFolder(cfg, "trials"), strs.Random(12))
	defer os.RemoveAll(base)
	files := filepath.Join(base, "files")
	if err := copyFolder(dir, files); err != nil {
		add(ManifestFile, 0, manifests.Refused, "Its folder could not be copied to try it out: %s", strs.Full(err.Error()))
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
		add(m.Entry[0], 0, manifests.Refused, "It failed to load in a trial run: %s", strs.Full(err.Error()))
		return nil
	}
	if m.Runtime == Program {
		add(m.Entry[0], 0, manifests.Noted, "A program can reach the network and local files directly, so a trial run only blocks "+
			"its requests to icebath.")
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

// offeredFindings checks what the code offered to register against the kinds this build takes, the manifest grants, the keys within each
// kind and what the manifest says it adds. It returns the names registered by the noun for each kind, and the names of the commands
// registered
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
			add(m.Entry[0], 0, manifests.Warned, "It registers %s with nothing in it, which is left out.", registration.GetKey())
			continue
		}
		name := string(spec.MessageName())
		kind, ok := kinds[name]
		key := registration.GetKey()
		switch {
		case !ok:
			add(m.Entry[0], 0, manifests.Warned, "It registers %s, of %s, which no kind of this icebath takes, so it is left out.", key, name)
			continue
		case key == "":
			add(m.Entry[0], 0, manifests.Warned, "It registers a %s with no key, which is left out.", kind.Noun)
			continue
		case seen[name+"\n"+key]:
			add(m.Entry[0], 0, manifests.Warned, "It registers the %s %s twice, so the second is left out.", kind.Noun, key)
			continue
		case kind.Grant != "" && !slices.Contains(m.Grants.Kinds, kind.Grant):
			add(ManifestFile, 0, manifests.Warned, "It registers the %s %s, which its grants must name under kinds as %s for an install to "+
				"take it.", kind.Noun, key, kind.Grant)
		case kind.Vetted:
			add(ManifestFile, 0, manifests.Noted, "Its %s %s is taken only from an extension the catalog lists as official or verified.",
				kind.Noun, key)
		}
		seen[name+"\n"+key] = true
		message := kind.Spec.ProtoReflect().New().Interface()
		if err := spec.UnmarshalTo(message); err != nil {
			add(m.Entry[0], 0, manifests.Warned, "Its %s %s is invalid: %s", kind.Noun, key, strs.Full(err.Error()))
			continue
		}
		if kind.Faults != nil {
			for _, fault := range kind.Faults(message) {
				add(m.Entry[0], 0, manifests.Warned, "Its %s %s: %s", kind.Noun, key, strs.Lower(strs.Full(fault)))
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
				add(ManifestFile, 0, manifests.Warned, "It says it adds the %s %s, which its code did not register as it loaded.", check.noun,
					declared)
			}
		}
		for _, actual := range check.actually {
			if check.noun == "tool" && !slices.Contains(check.declared, actual) {
				add(ManifestFile, 0, manifests.Warned, "Its code registers the tool %s, which adds.tools does not list, so its review and the "+
					"catalog do not say it.", actual)
			}
		}
	}
	return registered, commands
}

// Declared checks the registrations a running extension offered against what its manifest declares and grants, giving a sentence for
// each mismatch and none when they agree. It is the Plugin Doctor in alpha for an installed extension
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

// The entry the catalog pulled that names the extension or its repository, false when none does
func PulledFrom(removed []Removed, e *Extension) (Removed, bool) {
	return pulled(removed, cmp.Or(e.Record.Entry, e.Name), e.Record.URL)
}

// Told says in sentences that an extension with the title was pulled from the catalog, on the day the document gives, and why
func (r Removed) Told(title string) string {
	return r.told(title)
}

// validatePack validates a pack file: every reading refusal at its line, each extension against the saved catalog, and each seed against
// the setting that the installed extension with its name declares.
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
		add(0, manifests.Warned, "The pack has no version, so its record and page leave the version blank.")
	}
	if pack.Description == "" {
		add(0, manifests.Noted, "The pack has no description.")
	}
	entries, removed, catalogErr := h.Offered(ctx, cfg, false)
	if catalogErr != nil && len(entries) == 0 {
		add(0, manifests.Noted, "The catalog could not be read, so its entries were not checked: %s", strs.Full(catalogErr.Error()))
	}
	for _, entry := range pack.Extensions {
		if entry.Repo != "" {
			address := entry.Address()
			switch {
			case strings.HasPrefix(address, "http://"):
				add(0, manifests.Refused, "The extension %s is fetched over http, which an install refuses: use https or ssh.", entry.Shown())
			case !strings.HasPrefix(address, "https://") && !strings.HasPrefix(address, "ssh://") && !strings.HasPrefix(address, "git@"):
				add(0, manifests.Refused, "The extension %s has no fetchable repository. Give owner/repo or a git address.",
					entry.Shown())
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
			add(0, manifests.Refused, "The catalog has no extension named %s. Set its repository under repo.", entry.Name)
		case at < 0:
		case entries[at].Commit != entry.Ref:
			add(0, manifests.Noted, "The pack pins %s at %s, and the catalog reviewed %s, so it installs as any repository does and the "+
				"catalog's update is offered after.", entry.Name, entry.Ref, entries[at].Commit)
		case entries[at].Problem() != "":
			add(0, manifests.Warned, "%s can't be installed here. %s", entry.Name, entries[at].Problem())
		}
	}
	for _, seed := range pack.Seeds {
		if !slices.ContainsFunc(pack.Extensions, func(e packs.Entry) bool { return e.Name == seed.Extension }) &&
			!h.Has(cfg, seed.Extension) {
			add(0, manifests.Noted, "The pack seeds settings for %s, which is not in the catalog, so they are set when an extension with that "+
				"name is installed from its repository.", seed.Extension)
		}
		installed, ok := h.Extension(cfg, seed.Extension)
		if !ok || installed.Manifest == nil {
			continue
		}
		for _, key := range seed.Keys {
			spec := slices.IndexFunc(installed.Manifest.Settings, func(s SettingSpec) bool { return s.Key == key })
			if spec < 0 {
				add(0, manifests.Warned, "The pack seeds %s for %s, but the installed %s has no such setting.", key, seed.Extension,
					seed.Extension)
				continue
			}
			declared := setting(seed.Extension, installed.Manifest.Settings[spec])
			if declared.Secret {
				add(0, manifests.Refused, "The pack seeds %s for %s, which is a secret setting. Packs never set secrets.", key, seed.Extension)
			} else if _, err := declared.Check(asDeclared(declared, seed.Values[key])); err != nil {
				add(0, manifests.Warned, "The pack seeds %s for %s with an invalid value: %s", key, seed.Extension,
					strs.Full(err.Error()))
			}
		}
	}
	if len(pack.Skills) > 0 {
		add(0, manifests.Noted, "The skills hub looks up its %s at install time and scans each one.",
			strs.Count(len(pack.Skills), "skill"))
	}
	return r, nil
}
