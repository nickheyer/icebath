// Package apps reads the desktop applications an extension's MCP servers drive, and judges whether each is installed here, new enough,
// on a computer with the GPU it needs, and running. It reads files, the Windows registry and the process table only: it never starts a
// program, and only Answering opens a connection.
package apps

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Presence kinds: an executable file, or a macOS application bundle.
const (
	Executable = "executable"
	Bundle     = "bundle"
)

// Liveness kinds a server declares: static (running whenever installed), interactive_session (needs a desktop session), and
// server_json (a runtime file the running application writes).
const (
	Static      = "static"
	Interactive = "interactive_session"
	ServerJSON  = "server_json"
)

// families maps the operating system names an app block uses to Go's names for them.
var families = sync.OnceValue(func() map[string]string {
	return map[string]string{"linux": "linux", "darwin": "darwin", "macos": "darwin", "windows": "windows", "win32": "windows"}
})

// Location is one place an application is looked for: a path (Kind "path", Value the path, where a * segment stands for a versioned
// folder), or a named kind of place, with Value the name that kind finds and File the path inside an uninstall entry's folder.
type Location struct {
	Kind, Value, File string
}

// place describes a named location kind: the one operating system it is valid on ("" for any), the field holding what it finds, the
// presence kind it finds, and whether it also takes a relative file.
type place struct {
	os, key, yields string
	file            bool
}

// places are the named location kinds.
var places = sync.OnceValue(func() map[string]place {
	return map[string]place{
		"command":            {key: "name", yields: Executable},
		"uninstall_registry": {os: "windows", key: "display_name_prefix", yields: Executable, file: true},
		"app_bundle":         {os: "darwin", key: "name", yields: Bundle},
		"flatpak":            {os: "linux", key: "app_id", yields: Executable},
		"snap":               {os: "linux", key: "name", yields: Executable},
	}
})

// versions maps each version source to the one operating system it reads on ("" for any).
var versions = sync.OnceValue(func() map[string]string {
	return map[string]string{"pe_resource": "windows", "uninstall_registry": "windows", "plist": "darwin", "none": ""}
})

// Def is one application on one operating system: what kind of thing it is, where it is looked for in order, where its version is read,
// and the runtime file it writes while it runs.
type Def struct {
	OS       string
	Presence string
	Places   []Location
	// Version source (pe_resource, uninstall_registry, plist or none), and the display name prefix of an uninstall_registry source.
	Version, VersionArg string
	Live                Live
}

// Live is how a running application is found. For server_json, Path is the runtime file, PIDKey, URLKey and TokenKey the fields of it
// holding the process ID, the loopback address and the bearer token, and EndpointPath the MCP path on that address.
type Live struct {
	Kind                     string
	Path                     string
	PIDKey, URLKey, TokenKey string
	EndpointPath             string
}

// Requires is what a server needs before it is offered: the application of its app block, a lowest version of it, and a GPU.
type Requires struct {
	App        bool
	MinVersion string
	GPU        string
}

// Declaration is what one MCP server declares about the application it drives.
type Declaration struct {
	Name string
	// Apps holds the application per operating system, by Go's name for it, or nil when the server declares none.
	Apps     map[string]Def
	Requires Requires
	// Live is the server's own liveness, empty when it declares none, which counts as static.
	Live Live
}

// Declared reports whether the declaration asks for anything at all.
func (d Declaration) Declared() bool {
	return d.Apps != nil || d.Requires.App || d.Requires.GPU != "" || d.Live.Kind != ""
}

// gpuLabels names how a sentence names each requires.gpu value. Only NVIDIA: the host's GPU class names the highest-priority vendor
// present, which answers whether an NVIDIA GPU is here exactly and would not answer it for another vendor beside one.
var gpuLabels = sync.OnceValue(func() map[string]string { return map[string]string{"nvidia": "an NVIDIA GPU"} })

// GPULabel returns how a sentence names a requires.gpu value.
func GPULabel(gpu string) string {
	if label, ok := gpuLabels()[gpu]; ok {
		return label
	}
	return "a supported GPU"
}

var (
	// dotted matches a version of dot-separated numbers.
	dotted = lazyRegexp(`^\d+(?:\.\d+)*$`)
	// endpointPath matches a plain URL path: it is joined onto a loopback address, so it holds no user information, query, fragment,
	// scheme or space that could move the address elsewhere.
	endpointPath = lazyRegexp(`^/[A-Za-z0-9._~/-]*$`)
	// keyName matches a field name of a runtime file.
	keyName = lazyRegexp(`^[A-Za-z0-9_.-]+$`)
	// drive matches a Windows path that starts with a drive letter.
	drive = lazyRegexp(`^[A-Za-z]:[\\/]`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Parse reads the app, requires and liveness blocks server name declares, each the decoded YAML or JSON value or nil when absent.
func Parse(name string, app, requires, liveness any) (Declaration, error) {
	where := "server " + name
	d := Declaration{Name: name}
	if app != nil {
		apps, err := parseApps(where, app)
		if err != nil {
			return Declaration{}, err
		}
		d.Apps = apps
	}
	needs, err := parseRequires(where, requires, d.Apps)
	if err != nil {
		return Declaration{}, err
	}
	d.Requires = needs
	if liveness != nil {
		if app == nil && requires == nil {
			return Declaration{}, fmt.Errorf("%s declares liveness without app or requires", where)
		}
		if d.Live, err = parseLive(where, liveness); err != nil {
			return Declaration{}, err
		}
	}
	return d, nil
}

// object returns raw as a mapping, or an error naming label.
func object(where, label string, raw any) (map[string]any, error) {
	switch value := raw.(type) {
	case map[string]any:
		return value, nil
	case map[any]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			text, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("%s %s must be a mapping with text keys", where, label)
			}
			out[text] = item
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s %s must be a mapping", where, label)
}

// text returns raw trimmed when it is a string.
func text(raw any) (string, bool) {
	value, ok := raw.(string)
	return strings.TrimSpace(value), ok
}

// unknown returns the keys of block outside known, sorted.
func unknown(block map[string]any, known ...string) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(block)) {
		if !slices.Contains(known, key) {
			out = append(out, key)
		}
	}
	return out
}

// parseApps reads the app block: one block per operating system.
func parseApps(where string, raw any) (map[string]Def, error) {
	block, err := object(where, "app", raw)
	if err != nil {
		return nil, err
	}
	if len(block) == 0 {
		return nil, fmt.Errorf("%s app needs at least one operating system block", where)
	}
	out := map[string]Def{}
	named := families()
	for _, key := range slices.Sorted(maps.Keys(block)) {
		family, ok := named[key]
		if !ok {
			return nil, fmt.Errorf("%s app names the unknown operating system %q; use linux, darwin or windows", where, key)
		}
		if _, twice := out[family]; twice {
			return nil, fmt.Errorf("%s app names %s twice", where, family)
		}
		def, err := parseDef(where, "app."+key, family, block[key])
		if err != nil {
			return nil, err
		}
		out[family] = def
	}
	return out, nil
}

// parseDef reads one operating system block of the app block.
func parseDef(where, label, family string, raw any) (Def, error) {
	block, err := object(where, label, raw)
	if err != nil {
		return Def{}, err
	}
	def := Def{OS: family}
	if def.Presence, _ = text(block["presence"]); def.Presence != Executable && def.Presence != Bundle {
		return Def{}, fmt.Errorf("%s %s.presence must be executable or bundle", where, label)
	}
	switch locations := block["location"].(type) {
	case string:
		at, err := parseLocation(where, label+".location", family, def.Presence, locations)
		if err != nil {
			return Def{}, err
		}
		def.Places = []Location{at}
	case []any:
		if len(locations) == 0 {
			return Def{}, fmt.Errorf("%s %s.location is required", where, label)
		}
		for i, item := range locations {
			at, err := parseLocation(where, fmt.Sprintf("%s.location[%d]", label, i), family, def.Presence, item)
			if err != nil {
				return Def{}, err
			}
			def.Places = append(def.Places, at)
		}
	default:
		return Def{}, fmt.Errorf("%s %s.location is required", where, label)
	}
	def.Version = "none"
	if block["version"] != nil {
		version, err := object(where, label+".version", block["version"])
		if err != nil {
			return Def{}, err
		}
		if kind, _ := text(version["kind"]); kind != "" {
			def.Version = kind
		}
		only, known := versions()[def.Version]
		switch {
		case !known:
			return Def{}, fmt.Errorf("%s %s.version.kind must be none, plist, pe_resource or uninstall_registry", where, label)
		case only != "" && only != family:
			return Def{}, fmt.Errorf("%s %s.version.kind %s reads only on %s", where, label, def.Version, only)
		}
		def.VersionArg, _ = text(version["display_name_prefix"])
		if def.Version == "uninstall_registry" && def.VersionArg == "" {
			return Def{}, fmt.Errorf("%s %s.version.display_name_prefix is required for uninstall_registry", where, label)
		}
	}
	if block["liveness"] != nil {
		live, err := object(where, label+".liveness", block["liveness"])
		if err != nil {
			return Def{}, err
		}
		kind, _ := text(live["kind"])
		switch kind {
		case "", "none":
		case ServerJSON:
			def.Live.Kind = ServerJSON
			if def.Live.Path, _ = text(live["path"]); def.Live.Path == "" {
				return Def{}, fmt.Errorf("%s %s.liveness.path is required for server_json", where, label)
			}
			if !rooted(def.Live.Path, family) {
				return Def{}, fmt.Errorf("%s %s.liveness.path must be absolute or start with ~, %%VAR%% or $VAR, without .. or a URL scheme",
					where, label)
			}
		default:
			return Def{}, fmt.Errorf("%s %s.liveness.kind must be server_json or none", where, label)
		}
		if path, ok := text(live["endpoint_path"]); ok && path != "" {
			if !endpointPath().MatchString(path) || slices.Contains(strings.Split(path, "/"), "..") {
				return Def{}, fmt.Errorf("%s %s.liveness.endpoint_path must be a plain path starting with /, without user information, "+
					"query, scheme or space", where, label)
			}
			def.Live.EndpointPath = path
		}
		keyPattern := keyName()
		for key, field := range map[string]*string{"pid_key": &def.Live.PIDKey, "url_key": &def.Live.URLKey, "token_key": &def.Live.TokenKey} {
			value, _ := text(live[key])
			if value == "" {
				continue
			}
			if !keyPattern.MatchString(value) {
				return Def{}, fmt.Errorf("%s %s.liveness.%s must be a simple key name", where, label, key)
			}
			*field = value
		}
	}
	return def, nil
}

// parseLocation reads one location: a path, or a mapping naming a location kind.
func parseLocation(where, label, family, presence string, raw any) (Location, error) {
	if path, ok := raw.(string); ok {
		path = strings.TrimSpace(path)
		switch {
		case path == "":
			return Location{}, fmt.Errorf("%s %s is required", where, label)
		case !rooted(path, family) || strings.Contains(path, "**"):
			return Location{}, fmt.Errorf("%s %s must be absolute or start with ~, %%VAR%% or $VAR, without .., ** or a URL scheme", where,
				label)
		}
		return Location{Kind: "path", Value: path}, nil
	}
	block, err := object(where, label, raw)
	if err != nil {
		return Location{}, fmt.Errorf("%s %s must be a path or a mapping with a kind", where, label)
	}
	kind, _ := text(block["kind"])
	spec, ok := places()[kind]
	switch {
	case !ok:
		return Location{}, fmt.Errorf("%s %s.kind must be one of %s", where, label, strings.Join(slices.Sorted(maps.Keys(places())), ", "))
	case spec.os != "" && spec.os != family:
		return Location{}, fmt.Errorf("%s %s.kind %s is valid only under app.%s", where, label, kind, spec.os)
	case spec.yields != presence:
		return Location{}, fmt.Errorf("%s %s.kind %s needs presence %s", where, label, kind, spec.yields)
	case !relative(block[spec.key], false):
		return Location{}, fmt.Errorf("%s %s.%s must be a bare name", where, label, spec.key)
	case spec.file && !relative(block["file"], true):
		return Location{}, fmt.Errorf("%s %s.file must be a relative path inside the install folder", where, label)
	}
	value, _ := text(block[spec.key])
	file, _ := text(block["file"])
	return Location{Kind: kind, Value: value, File: file}, nil
}

// rooted reports whether location is a path the declaring operating system reads from a fixed place: absolute, or starting with ~, a
// %VAR% or a $VAR, with no .. segment and no URL scheme.
func rooted(location, family string) bool {
	if slices.Contains(strings.Split(strings.ReplaceAll(location, `\`, "/"), "/"), "..") || strings.Contains(location, "://") {
		return false
	}
	if strings.HasPrefix(location, "~") || strings.HasPrefix(location, "%") || strings.HasPrefix(location, "$") {
		return true
	}
	if family == "windows" {
		return drive().MatchString(location)
	}
	return strings.HasPrefix(location, "/")
}

// relative reports whether raw is a relative name: text without a URL scheme, a .. or empty segment, or a drive, and one segment
// unless dirs is set.
func relative(raw any, dirs bool) bool {
	value, ok := text(raw)
	if !ok || value == "" || strings.Contains(value, "://") {
		return false
	}
	parts := strings.Split(strings.ReplaceAll(value, `\`, "/"), "/")
	return !slices.Contains(parts, "..") && !slices.Contains(parts, "") && (dirs || len(parts) == 1) && !strings.Contains(parts[0], ":")
}

// parseRequires reads the requires block, checking its version policy against apps.
func parseRequires(where string, raw any, apps map[string]Def) (Requires, error) {
	if raw == nil {
		return Requires{}, nil
	}
	block, err := object(where, "requires", raw)
	if err != nil {
		return Requires{}, err
	}
	if extra := unknown(block, "app", "min_version", "gpu"); len(extra) > 0 {
		return Requires{}, fmt.Errorf("%s requires has the unknown keys %s", where, strings.Join(extra, ", "))
	}
	var out Requires
	if block["gpu"] != nil {
		gpu, ok := block["gpu"].(string)
		if _, known := gpuLabels()[gpu]; !ok || !known {
			return Requires{}, fmt.Errorf("%s requires.gpu must be one of %s", where, strings.Join(slices.Sorted(maps.Keys(gpuLabels())), ", "))
		}
		out.GPU = gpu
	}
	if block["app"] != nil {
		needs, ok := block["app"].(bool)
		if !ok {
			return Requires{}, fmt.Errorf("%s requires.app must be true or false", where)
		}
		out.App = needs
	}
	if out.App && apps == nil {
		return Requires{}, fmt.Errorf("%s requires.app is true, but the server declares no app block", where)
	}
	if block["min_version"] != nil {
		version, ok := block["min_version"].(string)
		if !ok || !dotted().MatchString(version) {
			return Requires{}, fmt.Errorf("%s requires.min_version must be a quoted version of dot-separated numbers", where)
		}
		if !out.App {
			return Requires{}, fmt.Errorf("%s requires.min_version needs requires.app: true", where)
		}
		// Linux has no version source, so a Linux block is judged by presence alone; Windows and macOS read one, and a Linux-only
		// declaration has nothing to compare.
		for _, family := range slices.Sorted(maps.Keys(apps)) {
			if apps[family].Version == "none" && (family != "linux" || len(apps) == 1) {
				return Requires{}, fmt.Errorf("%s requires.min_version needs a version source under app.%s", where, family)
			}
		}
		out.MinVersion = version
	}
	return out, nil
}

// parseLive reads the server's own liveness block.
func parseLive(where string, raw any) (Live, error) {
	block, err := object(where, "liveness", raw)
	if err != nil {
		return Live{}, err
	}
	kind, _ := text(block["kind"])
	switch kind {
	case Static, Interactive:
		if extra := unknown(block, "kind"); len(extra) > 0 {
			return Live{}, fmt.Errorf("%s liveness of kind %s takes only kind", where, kind)
		}
		return Live{Kind: kind}, nil
	case ServerJSON:
	default:
		return Live{}, fmt.Errorf("%s liveness.kind must be static, interactive_session or server_json", where)
	}
	if extra := unknown(block, "kind", "path", "fields"); len(extra) > 0 {
		return Live{}, fmt.Errorf("%s liveness has the unknown keys %s", where, strings.Join(extra, ", "))
	}
	out := Live{Kind: ServerJSON, URLKey: "http", TokenKey: "token", PIDKey: "pid"}
	if out.Path, _ = text(block["path"]); out.Path == "" {
		return Live{}, fmt.Errorf("%s liveness.path is required for server_json", where)
	}
	if !rooted(out.Path, "linux") && !rooted(out.Path, "windows") {
		return Live{}, fmt.Errorf("%s liveness.path must be absolute or start with ~, %%VAR%% or $VAR, without .. or a URL scheme", where)
	}
	if block["fields"] != nil {
		fields, err := object(where, "liveness.fields", block["fields"])
		if err != nil {
			return Live{}, err
		}
		if extra := unknown(fields, "url", "token", "pid"); len(extra) > 0 {
			return Live{}, fmt.Errorf("%s liveness.fields may name only url, token and pid", where)
		}
		keyPattern := keyName()
		for key, field := range map[string]*string{"url": &out.URLKey, "token": &out.TokenKey, "pid": &out.PIDKey} {
			if fields[key] == nil {
				continue
			}
			value, ok := text(fields[key])
			if !ok || !keyPattern.MatchString(value) {
				return Live{}, fmt.Errorf("%s liveness.fields.%s must be a simple key name", where, key)
			}
			*field = value
		}
	}
	return out, nil
}
