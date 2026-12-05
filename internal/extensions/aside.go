package extensions

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Own data folder of the extension: its own where it has one, as an extension of a project or one a validation tries out, otherwise the one
// of its name in the profile's folder
func (e *Extension) DataDir(cfg *config.Config) string {
	if e.data != "" {
		return e.data
	}
	return DataFolder(cfg, e.Name)
}

// Log of the extension's starts: its own where it has one, otherwise the one of its name in the profile's logs folder
func (e *Extension) LogFile(cfg *config.Config) string {
	if e.log != "" {
		return e.log
	}
	return LogPath(cfg, e.Name)
}

// What a validation's trial run of an extension's code was offered and asked: the registrations its load offered before the host took any,
// and each thing it asked of icebath that the trial refused or answered as nothing, a sentence each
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

// What the code of the extensions used of what their grants allow, the registrations each offered before the host took them, and the calls
// of each that ran out of time, which the doctor reads
type used struct {
	mu sync.Mutex
	// Grants each guest's code used since it started, as grants names them: read:<path>, write:<path>, net:<host>, env:<name>,
	// request:<word>
	grants map[*Guest]map[string]bool
	// Registrations the code of each extension offered last, by its folder
	offered map[string][]*protocolv1.Registration
	// When calls of each guest ran out of time, and of which kind, kept an hour
	silent map[*Guest][]timedOut
}

// One call of a guest that ran out of time
type timedOut struct {
	at   time.Time
	kind string
}

// How long the calls that ran out of time are kept
const silentFor = time.Hour

// What the host answers of a frame of an extension before its grants are read, and false when the grants decide: the settings of an
// extension of a project, which live in its record. And what a trial run asks beyond its own folder and data, refused and noted, as are the
// network, the variables of the profile and settings kept. Every frame of every extension is counted against the grant it uses first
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
			e.trial.note("It asked for the variable " + name + ", which a validation answers as not set.")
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
			e.trial.note("It asked to " + verb + " " + path + ", outside its own folder and data, which a validation refuses.")
			return nil, true, wire.Denied("A validation lets an extension %s nothing outside its own folder and data.", verb)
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
			said := "It asked to reach " + host + ", which its grants allow. A validation run has no network access."
			if pattern == "" {
				said = "It asked to reach " + host + ", which its grants do not name, so an install refuses that too."
			}
			e.trial.note(said)
			return nil, true, wire.Unavailable("A validation run has no network access.")
		}
	case *protocolv1.Frame_SetSetting:
		if e.trial != nil {
			e.trial.note("It set its setting " + body.SetSetting.GetKey() + ", which a validation keeps nowhere.")
			return nil, true, nil
		}
	case *protocolv1.Frame_Emit:
		if e.trial != nil {
			e.trial.note("It emitted the event " + body.Emit.GetEvent() + " to the profile's extensions. A validation run delivers it nowhere.")
			return &protocolv1.Count{}, true, nil
		}
	}
	return nil, false, nil
}

// requesting counts a trusted request from the guest's code against its grant word, and refuses requests that a trial run or a project
// extension is not allowed to make: a trial run can't make any requests, and a project extension is never granted trusted requests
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
		e.trial.note("It asked icebath for " + what + ", which a validation run does not answer.")
		return wire.Unavailable("A validation asks icebath for nothing.")
	case e.Place != "" && answer.Grant != "":
		return wire.Denied("%s comes from the project at %s, and project extensions are not granted %s.", e.Title(), e.Place, what)
	}
	return nil
}

// Path a frame about a file names, and whether it writes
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

// Grant of the extension a file it asked for falls under, as read:<path> or write:<path>. Empty for its own folder and data, which every
// extension reaches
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

// Counts a grant the guest's code used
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

// Keeps the registrations an extension's code offered as it loaded or changed them, before the host took any, and a trial run's as it
// ran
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

// Counts a call of the guest of the kind that ran out of time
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

// Grants the guest's code used since it started, as Used names them, and when it started. The zero time while it never ran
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

// Registrations the extension's code offered last, before the host took any. None while its code never ran
func (h *Extensions) Offers(e *Extension) []*protocolv1.Registration {
	h.used.mu.Lock()
	defer h.used.mu.Unlock()
	return h.used.offered[e.Dir]
}

// Calls of the guest that ran out of time in the last hour, by the kind of registration asked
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

// Lets go of what was kept of guests the host no longer holds, once more are kept than a few: those of profiles stopped, extensions
// removed and installed again, and projects left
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

// Whether the guest ended too often of late to be started again when it is needed, until a user starts it again
func (g *Guest) Spent() bool {
	held := g.Held()
	return held != nil && held != errStopped
}
