package extensions

import (
	"context"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// DataDir returns the extension's data folder, defaulting to the profile's extension-data folder.
func (e *Extension) DataDir(cfg *config.Config) string {
	if e.data != "" {
		return e.data
	}
	return DataFolder(cfg, e.Name)
}

// LogFile returns the extension's log file path, defaulting to the profile's extension log path.
func (e *Extension) LogFile(cfg *config.Config) string {
	if e.log != "" {
		return e.log
	}
	return LogPath(cfg, e.Name)
}

// LogName returns the name /logs reads the extension's log under, such as "extensions/clock", or "" when the log lies outside the
// profile's logs folder.
func (e *Extension) LogName(cfg *config.Config) string {
	rel, err := filepath.Rel(filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs"), e.LogFile(cfg))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return strings.TrimSuffix(filepath.ToSlash(rel), ".log")
}

// Remedy returns the sentence that tells a person how to look into the extension when it stopped: read its log, then restart it.
func (e *Extension) Remedy(cfg *config.Config) string {
	read := "Read its log"
	if name := e.LogName(cfg); name != "" {
		read += " with /logs " + name
	}
	if e.Place != "" {
		return read + ", then start a new session in the project to load it again."
	}
	return read + ", then restart it with /extensions restart " + e.Name + " or with the doctor repair."
}

// trial records registrations offered and host requests attempted during a validation trial run.
type trial struct {
	mu      sync.Mutex
	offered []*protocolv1.Registration
	asked   []string
}

func (t *trial) note(said string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !slices.Contains(t.asked, said) {
		t.asked = append(t.asked, said)
	}
}

// used tracks consumed manifest grants, offered registrations, and recent call timeouts for diagnostics.
type used struct {
	mu sync.Mutex
	// Grants used by each guest since startup: read:<path>, write:<path>, net:<host>, env:<name>, request:<word>.
	grants map[*Guest]map[string]bool
	// Most recent registrations offered by each extension, keyed by directory.
	offered map[string][]*protocolv1.Registration
	// Call timeouts per guest within the retention window.
	silent map[*Guest][]timedOut
}

// timedOut records a single timed-out guest call.
type timedOut struct {
	at   time.Time
	kind string
}

// silentFor is the retention window for call timeout records.
const silentFor = time.Hour

// aside records grant usage for every frame and intercepts frames that trial runs or project extensions handle specially.
func (g *Guest) aside(_ context.Context, cfg *config.Config, frame *protocolv1.Frame) (proto.Message, bool, error) {
	e := g.extension
	if e.Place != "" {
		if answer, done, err := g.placeFrame(cfg, frame); done {
			return answer, true, err
		}
	}
	roots := g.roots(cfg)
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_GetEnv:
		name := body.GetEnv.GetName()
		g.host.use(g, "env:"+name)
		if e.trial != nil {
			e.trial.note("Requested environment variable " + name + ", which validation treats as unset.")
			return &protocolv1.Variable{}, true, nil
		}
	case *protocolv1.Frame_ReadFile, *protocolv1.Frame_ListFolder, *protocolv1.Frame_WriteFile, *protocolv1.Frame_RemoveFile:
		path, write := pathOf(frame)
		target, err := resolve(path, roots)
		if err != nil {
			return nil, false, nil
		}
		g.host.use(g, granting(e, target, write, roots))
		if e.trial == nil {
			return nil, false, nil
		}
		own := fsx.Within(target, e.DataDir(cfg)) || !write && fsx.Within(target, e.Dir)
		if !own {
			verb := "read"
			if write {
				verb = "write"
			}
			e.trial.note("Requested " + verb + " access to " + path + " outside its own folder and data, which validation blocks.")
			return nil, true, wire.Denied("Validation blocks %s access outside the extension's folder and data.", verb)
		}
	case *protocolv1.Frame_Fetch:
		target, err := url.Parse(body.Fetch.GetUrl())
		if err != nil {
			return nil, false, nil
		}
		host := strings.ToLower(target.Hostname())
		pattern := ""
		for _, granted := range e.Manifest.Grants.Net {
			if reaches([]string{granted}, host) {
				pattern = granted
				break
			}
		}
		if pattern != "" {
			g.host.use(g, "net:"+pattern)
		}
		if e.trial != nil {
			said := "Attempted network access to " + host + ", which its manifest allows. Validation runs have no network access."
			if pattern == "" {
				said = "Attempted network access to " + host + ", which its manifest does not grant, so an install would block it too."
			}
			e.trial.note(said)
			return nil, true, wire.Unavailable("Validation runs have no network access.")
		}
	case *protocolv1.Frame_SetSetting:
		if e.trial != nil {
			e.trial.note("Updated setting " + body.SetSetting.GetKey() + ", which validation does not persist.")
			return nil, true, nil
		}
	case *protocolv1.Frame_Emit:
		if e.trial != nil {
			e.trial.note("Emitted event " + body.Emit.GetEvent() + " to profile extensions. Validation runs do not deliver events.")
			return &protocolv1.Count{}, true, nil
		}
	}
	return nil, false, nil
}

// requesting records trusted request grant usage and blocks requests forbidden to trial runs or project extensions.
func (g *Guest) requesting(answer Answer) error {
	if answer.Grant != "" {
		g.host.use(g, "request:"+answer.Grant)
	}
	e := g.extension
	what := answer.Noun
	if what == "" {
		what = answer.Name
	}
	switch {
	case e.trial != nil:
		e.trial.note("Requested " + what + " from icebath, which validation runs do not serve.")
		return wire.Unavailable("Validation runs cannot make host requests to icebath.")
	case e.Place != "" && answer.Grant != "":
		return wire.Denied("%s is a project extension at %s; project extensions cannot be granted %s.", e.Title(), e.Place, what)
	}
	return nil
}

// pathOf extracts the file path and whether the frame is a write operation.
func pathOf(frame *protocolv1.Frame) (string, bool) {
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_ReadFile:
		return body.ReadFile.GetPath(), false
	case *protocolv1.Frame_ListFolder:
		return body.ListFolder.GetPath(), false
	case *protocolv1.Frame_WriteFile:
		return body.WriteFile.GetPath(), true
	case *protocolv1.Frame_RemoveFile:
		return body.RemoveFile.GetPath(), true
	}
	return "", false
}

// granting returns the matching read:<path> or write:<path> grant for target, or "" if target is within the extension's own directories.
func granting(e *Extension, target string, write bool, roots map[string]string) string {
	grants, verb := e.Manifest.Grants.Read, "read:"
	if write {
		grants, verb = e.Manifest.Grants.Write, "write:"
	}
	for _, granted := range grants {
		if root, err := resolve(granted, roots); err == nil && fsx.Within(target, root) {
			return verb + granted
		}
	}
	return ""
}

// use records that guest accessed the given grant.
func (h *Extensions) use(g *Guest, grant string) {
	if grant == "" || strings.HasSuffix(grant, ":") {
		return
	}
	h.prune()
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	if h.used.grants == nil {
		h.used.grants = map[*Guest]map[string]bool{}
	}
	if h.used.grants[g] == nil {
		h.used.grants[g] = map[string]bool{}
	}
	h.used.grants[g][grant] = true
}

// offer stores the registrations most recently offered by an extension before filtering.
func (h *Extensions) offer(e *Extension, registrations []*protocolv1.Registration) {
	if e.trial != nil {
		e.trial.mu.Lock()
		e.trial.offered = registrations
		e.trial.mu.Unlock()
		return
	}
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	if h.used.offered == nil {
		h.used.offered = map[string][]*protocolv1.Registration{}
	}
	h.used.offered[e.Dir] = registrations
}

// silence records a timed-out call for guest under the given registration kind.
func (h *Extensions) silence(g *Guest, kind string) {
	h.prune()
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	if h.used.silent == nil {
		h.used.silent = map[*Guest][]timedOut{}
	}
	now := time.Now()
	kept := slices.DeleteFunc(h.used.silent[g], func(s timedOut) bool { return now.Sub(s.at) > silentFor })
	h.used.silent[g] = append(kept, timedOut{at: now, kind: kind})
}

// Used returns the grants consumed by guest since its last start and its start timestamp (zero if not currently running).
func (h *Extensions) Used(g *Guest) (map[string]bool, time.Time) {
	g.mu.Lock()
	var since time.Time
	if len(g.starts) > 0 && g.conn != nil {
		since = g.starts[len(g.starts)-1]
	}
	g.mu.Unlock()
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	out := map[string]bool{}
	for grant := range h.used.grants[g] {
		out[grant] = true
	}
	return out, since
}

// Offers returns the unfiltered registrations most recently offered by e, or nil if it has not run.
func (h *Extensions) Offers(e *Extension) []*protocolv1.Registration {
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	return h.used.offered[e.Dir]
}

// Silent returns the count of timed-out calls per registration kind for guest within the last hour.
func (h *Extensions) Silent(g *Guest) map[string]int {
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	out := map[string]int{}
	for _, s := range h.used.silent[g] {
		if time.Since(s.at) <= silentFor {
			out[s.kind]++
		}
	}
	return out
}

// prune evicts tracking entries for guests no longer managed by the host once the cache grows beyond 64 entries.
func (h *Extensions) prune() {
	h.used.mu.Lock()
	many := len(h.used.grants)+len(h.used.silent) > 64
	h.used.mu.Unlock()
	if !many {
		return
	}
	held := map[*Guest]bool{}
	h.mu.Lock()
	for _, g := range h.guests {
		held[g] = true
	}
	h.mu.Unlock()
	for _, g := range h.placedGuests() {
		held[g] = true
	}
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	for g := range h.used.grants {
		if !held[g] {
			delete(h.used.grants, g)
		}
	}
	for g := range h.used.silent {
		if !held[g] {
			delete(h.used.silent, g)
		}
	}
}

// Spent reports whether the guest crashed too frequently to be auto-restarted until restarted manually.
func (g *Guest) Spent() bool {
	held := g.Held()
	return held != nil && held != errStopped
}
