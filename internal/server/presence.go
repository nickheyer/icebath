package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Presence limits.
const (
	// PresenceSessionsMost is the most sessions one report names and the most records each source keeps per window.
	PresenceSessionsMost = 16
	// PresenceIDMost is the longest session ID presence keeps: a report or input naming a longer one is no evidence.
	PresenceIDMost = 256
)

// Presence bases. input is what this server saw. system and window are client reports of the OS idle clock and of input in the client
// window.
const (
	BasisInput  = "input"
	BasisSystem = "system"
	BasisWindow = "window"
)

// presenceID reports whether id is a session ID presence keeps.
func presenceID(id string) bool {
	return id != "" && utf8.RuneCountInString(id) <= PresenceIDMost
}

// mark is the newest last-input time of one source for one session.
type mark struct {
	profile, session string
	at               time.Time
	basis            string
	// Whether the client can get the user's attention itself, nil for input this server saw. A report always carries one.
	canAlert *bool
}

// presence is one window's records, newest-touched last: input this server saw per profile and session, and the last report per session.
// A report names sessions by ID alone, so it is resolved at read time. Idle time is now minus last input: nothing ages a record out.
// Nothing is persisted, and no permission, prompt or tool reads any of it.
type presence struct {
	seen, reported []mark
}

// keep moves m to the newest end of marks, replacing the entry that matches, and drops the oldest entries past the bound.
func keep(marks []mark, m mark, same func(mark) bool) []mark {
	marks = slices.DeleteFunc(marks, same)
	marks = append(marks, m)
	if over := len(marks) - PresenceSessionsMost; over > 0 {
		marks = slices.Delete(marks, 0, over)
	}
	return marks
}

// saw records input this server saw for session of profile at at. An older time never moves a record's clock back.
func (p *presence) saw(profile, session string, at time.Time) {
	same := func(m mark) bool { return m.profile == profile && m.session == session }
	if i := slices.IndexFunc(p.seen, same); i >= 0 && at.Before(p.seen[i].at) {
		at = p.seen[i].at
	}
	p.seen = keep(p.seen, mark{profile: profile, session: session, at: at, basis: BasisInput}, same)
}

// report replaces the window's statement: input at at for each listed session, and nothing any more for any other session, input this
// server saw included.
func (p *presence) report(sessions []string, at time.Time, basis string, canAlert bool) {
	unlisted := func(m mark) bool { return !slices.Contains(sessions, m.session) }
	p.seen = slices.DeleteFunc(p.seen, unlisted)
	p.reported = slices.DeleteFunc(p.reported, unlisted)
	for _, session := range sessions {
		alert := canAlert
		p.reported = keep(p.reported, mark{session: session, at: at, basis: basis, canAlert: &alert},
			func(m mark) bool { return m.session == session })
	}
}

// clear forgets every record, as when the user went away.
func (p *presence) clear() {
	p.seen, p.reported = nil, nil
}

// forget drops the report for session.
func (p *presence) forget(session string) {
	p.reported = slices.DeleteFunc(p.reported, func(m mark) bool { return m.session == session })
}

// move carries input and report timestamps from one session to its continuation after compaction.
func (p *presence) move(oldProfile, from, newProfile, to string, dropOldSeen, dropOldReported bool) {
	if i := slices.IndexFunc(p.seen, func(m mark) bool { return m.profile == oldProfile && m.session == from }); i >= 0 {
		at := p.seen[i].at
		p.saw(newProfile, to, at)
		if dropOldSeen {
			p.seen = slices.DeleteFunc(p.seen, func(m mark) bool { return m.profile == oldProfile && m.session == from })
		}
	}
	if i := slices.IndexFunc(p.reported, func(m mark) bool { return m.session == from }); i >= 0 {
		prev := p.reported[i]
		var alert *bool
		if prev.canAlert != nil {
			copied := *prev.canAlert
			alert = &copied
		}
		same := func(m mark) bool { return m.session == to }
		at, basis := prev.at, prev.basis
		if j := slices.IndexFunc(p.reported, same); j >= 0 && p.reported[j].at.After(at) {
			at, basis, alert = p.reported[j].at, p.reported[j].basis, p.reported[j].canAlert
		}
		p.reported = keep(p.reported, mark{session: to, at: at, basis: basis, canAlert: alert}, same)
		if dropOldReported {
			p.forget(from)
		}
	}
}

// read returns the newer of the input seen for session of profile and, when reported, the last report naming it.
func (p *presence) read(profile, session string, reported bool) (mark, *bool, bool) {
	var seen, told *mark
	if i := slices.IndexFunc(p.seen, func(m mark) bool { return m.profile == profile && m.session == session }); i >= 0 {
		seen = &p.seen[i]
	}
	if i := slices.IndexFunc(p.reported, func(m mark) bool { return m.session == session }); reported && i >= 0 {
		told = &p.reported[i]
	}
	switch {
	case seen == nil && told == nil:
		return mark{}, nil, false
	case told == nil:
		return *seen, nil, true
	case seen != nil && seen.at.After(told.at):
		return *seen, told.canAlert, true
	}
	return *told, told.canAlert, true
}

// watchedView is one active view stream a window holds open on a session.
type watchedView struct {
	profile, session string
	attend           bool
}

// client is what the server keeps about one window.
type client struct {
	label   Client
	labeled bool
	// Whether the window made an explicit request-handling declaration.
	declaredRequests bool
	// Whether the window declared server_requests=true without an explicit handled_requests list.
	answersAll bool
	// Explicit request kinds the window handles, or nil when not declared explicitly.
	handled map[string]bool
	// Named client capabilities the window declared.
	features map[string]bool
	// The window proved it is the desktop app on this machine.
	desktop bool
	device  *Device
	// Open view handles for this window.
	views    map[*watchedView]struct{}
	presence presence
}

// with runs fn on the window's client record under w.mu, creating it when missing.
func (w *Windows) with(window string, fn func(*client)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	if c == nil {
		c = &client{views: map[*watchedView]struct{}{}}
		w.clients[window] = c
		// A window that never opens a stream still expires, so its record does not outlive it.
		if w.open[window] == 0 && !w.own[window] && w.leaving[window] == nil {
			var timer *time.Timer
			timer = time.AfterFunc(windowGrace, func() { w.expire(window, func() *time.Timer { return timer }) })
			w.leaving[window] = timer
		}
	}
	fn(c)
}

// Activity is one client report of whether the user is at it.
type Activity struct {
	// Every session the client shows right now: its whole statement.
	Sessions []string
	// Seconds since the user's last input, by the client's clock.
	Idle float64
	// BasisSystem or BasisWindow.
	Basis string
	// The client can get the user's attention itself. Nil means true.
	CanAlert *bool
	// The user is gone (screen locked, machine suspending), which clears the window's reports.
	Away bool
}

// activityProblem says why a is not an activity report, or returns "".
func activityProblem(a Activity) string {
	if len(a.Sessions) > PresenceSessionsMost || slices.ContainsFunc(a.Sessions, func(id string) bool { return !presenceID(id) }) {
		return fmt.Sprintf("sessions must be a list of at most %d session IDs of at most %d characters", PresenceSessionsMost, PresenceIDMost)
	}
	if math.IsNaN(a.Idle) || math.IsInf(a.Idle, 0) || a.Idle < 0 {
		return "idle_seconds must be a number of at least 0"
	}
	if a.Basis != BasisSystem && a.Basis != BasisWindow {
		return `basis must be "system" or "window"`
	}
	return ""
}

// Report applies one activity report to the calling window. Without away it replaces the window's whole statement. A connection
// without a window keeps no presence, so its report is accepted and kept nowhere, as Capabilities told it.
func (s *Server) Report(ctx context.Context, a Activity) error {
	window := WindowID(ctx)
	if window == "" {
		return nil
	}
	if problem := activityProblem(a); problem != "" {
		return Refuse(connect.CodeInvalidArgument, errors.New("The activity report was refused: "+problem+"."))
	}
	at := time.Now().Add(-time.Duration(a.Idle * float64(time.Second)))
	canAlert := a.CanAlert == nil || *a.CanAlert
	s.Windows.with(window, func(c *client) {
		if a.Away {
			c.presence.clear()
			return
		}
		c.presence.report(slices.Clone(a.Sessions), at, a.Basis, canAlert)
	})
	return nil
}

// Seen records input this server saw from window for session of profile, such as a submit or an answer to a question.
func (w *Windows) Seen(window, profile, session string) {
	if window == "" || !presenceID(session) {
		return
	}
	at := time.Now()
	w.with(window, func(c *client) { c.presence.saw(profile, session, at) })
}

// Viewing records that window shows session of profile until the returned function runs. Once the window shows no session with that
// ID in any profile, its report for the ID is dropped, so it never counts for another profile's same-ID session shown later. A report
// sent before the first view still counts.
func (w *Windows) Viewing(window, profile, session string) (stop func()) {
	_, stop = w.viewing(window, profile, session, false, nil)
	return stop
}

func (w *Windows) viewing(window, profile, session string, attend bool, attenders []Attender) (*watchedView, func()) {
	if window == "" || !presenceID(session) {
		return nil, func() {}
	}
	w.viewMu.Lock()
	defer w.viewMu.Unlock()
	entry := &watchedView{profile: profile, session: session, attend: attend}
	w.with(window, func(c *client) { c.views[entry] = struct{}{} })
	if attend {
		for _, a := range attenders {
			a.Showing(window, profile, session, true)
		}
	}
	var once sync.Once
	return entry, func() {
		once.Do(func() {
			w.viewMu.Lock()
			defer w.viewMu.Unlock()
			w.mu.Lock()
			curProfile, curSession, wasAttend := entry.profile, entry.session, entry.attend
			if c := w.clients[window]; c != nil {
				delete(c.views, entry)
				if !c.showing(curSession, "") {
					c.presence.forget(curSession)
				}
			}
			w.mu.Unlock()
			if wasAttend {
				for _, a := range attenders {
					a.Showing(window, curProfile, curSession, false)
				}
			}
		})
	}
}

// MoveViews carries every open window view on from in profile to to when a live session compacts onto a continuation ID.
func (w *Windows) MoveViews(profile, from, to string) {
	if w == nil || !presenceID(from) || !presenceID(to) || from == to {
		return
	}
	w.viewMu.Lock()
	defer w.viewMu.Unlock()
	type transition struct {
		window string
		count  int
	}
	var moved []transition
	w.mu.Lock()
	for _, winID := range slices.Sorted(maps.Keys(w.clients)) {
		c := w.clients[winID]
		matched := false
		attendCount := 0
		for entry := range c.views {
			if entry.profile == profile && entry.session == from {
				entry.session = to
				matched = true
				if entry.attend {
					attendCount++
				}
			}
		}
		if !matched {
			continue
		}
		c.presence.move(profile, from, profile, to, c.viewCount(profile, from) == 0, !c.showing(from, ""))
		if attendCount > 0 {
			moved = append(moved, transition{window: winID, count: attendCount})
		}
	}
	attendersFn := w.attenders
	w.mu.Unlock()
	if len(moved) == 0 || attendersFn == nil {
		return
	}
	attenders := attendersFn()
	for _, t := range moved {
		for range t.count {
			for _, a := range attenders {
				a.Showing(t.window, profile, to, true)
			}
			for _, a := range attenders {
				a.Showing(t.window, profile, from, false)
			}
		}
	}
}

// viewCount returns how many view streams the window holds open for session in profile.
func (c *client) viewCount(profile, session string) int {
	n := 0
	for shown := range c.views {
		if shown.profile == profile && shown.session == session {
			n++
		}
	}
	return n
}

// showing reports whether the window shows a session with id in a profile other than except, or in any profile when except is "".
func (c *client) showing(id, except string) bool {
	for shown := range c.views {
		if shown.session == id && (except == "" || shown.profile != except) {
			return true
		}
	}
	return false
}

// Viewer is one window showing a session.
type Viewer struct {
	// Client name and kind the window declared, empty when it declared none.
	Name, Kind string
	// Seconds since the user's last input there, and how it was measured. Basis is empty when no input was seen for the session.
	Idle  float64
	Basis string
	// Whether the client can get the user's attention itself, nil while no report of the window counts for the session.
	CanAlert *bool
}

// Viewers lists the windows showing session of profile right now. A report counts only for the one profile a window shows that session
// ID in, and for none while the ID names shown sessions in more than one profile. Labels and reports are the clients' own choice and
// never grant anything.
func (w *Windows) Viewers(profile, session string) []Viewer {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []Viewer
	for _, id := range slices.Sorted(maps.Keys(w.clients)) {
		c := w.clients[id]
		if c.viewCount(profile, session) <= 0 {
			continue
		}
		viewer := Viewer{}
		if c.labeled {
			viewer.Name, viewer.Kind = c.label.Name, c.label.Kind
		}
		if newest, canAlert, ok := c.presence.read(profile, session, !c.showing(session, profile)); ok {
			viewer.Idle, viewer.Basis, viewer.CanAlert = max(0, now.Sub(newest.at).Seconds()), newest.basis, canAlert
		}
		out = append(out, viewer)
	}
	return out
}

// Presenter is implemented by registrants whose procedures carry the user's presence at a client.
type Presenter interface {
	// Inputs returns the procedures whose calls are the user's own hand on the session named by the request's session_id field.
	Inputs() []string
	// Views returns the streaming procedures that show the session named by the request's session_id field while they stay open.
	Views() []string
}

// Submitter is implemented by Presenters whose inputs include procedures that submit the user's own words to the session named by the
// request's session_id field, such as a message.
type Submitter interface {
	Submits() []string
}

// Attender is implemented by registrants that follow which window shows or submits in each session, such as the executor of a device a
// window declared. It is told only about sessions of profiles the window's connection reaches, and must not block.
type Attender interface {
	// Showing tells the registrant window started (on) or stopped showing session of profile.
	Showing(window, profile, session string, on bool)
	// Acted tells the registrant the user's own hand on window submitted in session of profile.
	Acted(window, profile, session string)
}

// presenceRole marks what a procedure says about presence.
type presenceRole uint8

const (
	roleInput presenceRole = 1 << iota
	roleView
	roleSubmit
)

// presenceRoles maps each procedure registrants declared to its presence role. It is built once with the Connect services.
func (s *Server) presenceRoles() map[string]presenceRole {
	roles := map[string]presenceRole{}
	for _, registrant := range s.registrants {
		if presenter, ok := registrant.(Presenter); ok {
			for _, procedure := range presenter.Inputs() {
				roles[procedure] |= roleInput
			}
			for _, procedure := range presenter.Views() {
				roles[procedure] |= roleView
			}
		}
		if submitter, ok := registrant.(Submitter); ok {
			for _, procedure := range submitter.Submits() {
				roles[procedure] |= roleInput | roleSubmit
			}
		}
	}
	return roles
}

// attenders returns the registrants that follow windows. It is built once with the Connect services.
func (s *Server) attenders() []Attender {
	var out []Attender
	for _, registrant := range s.registrants {
		if attender, ok := registrant.(Attender); ok {
			out = append(out, attender)
		}
	}
	return out
}

type witnessKey struct{}

// RetargetView updates the current view stream's session registration when watching an archived segment redirects to its continuation tip.
func RetargetView(ctx context.Context, profile, session string) {
	watched, _ := ctx.Value(witnessKey{}).(*witnessed)
	if watched != nil {
		watched.retarget(profile, session)
	}
}

// presenced keeps a window live while any stream of it is open, so a window that streams never expires whichever streams it opens,
// and records input and views for procedures registrants declared, reading the session from the request's session_id field and the
// profile from its profile field, the window's profile, or the active profile. Attenders hear which window shows or submits in which
// session.
func (s *Server) presenced(roles map[string]presenceRole, attenders []Attender) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			role := roles[spec.Procedure]
			window := WindowID(ctx)
			if window != "" && spec.StreamType != connect.StreamTypeUnary {
				defer s.Windows.Attend(window, Own(ctx))()
			}
			if role == 0 || window == "" {
				return next(ctx, spec, stream)
			}
			watched := &witnessed{ServerStream: stream, ctx: ctx, role: role, window: window, windows: s.Windows,
				profile: cmp.Or(Window(ctx), s.config.Profile()), attenders: attenders}
			defer watched.release()
			return next(context.WithValue(ctx, witnessKey{}, watched), spec, watched)
		}
	}
}

// witnessed watches a stream's first request for the session it names.
type witnessed struct {
	connect.ServerStream
	// Context of the request, which carries the connection's grant.
	ctx             context.Context
	role            presenceRole
	window, profile string
	windows         *Windows
	attenders       []Attender
	once            sync.Once
	entry           *watchedView
	stop            func()
}

func (w *witnessed) Receive(msg any) error {
	if err := w.ServerStream.Receive(msg); err != nil {
		return err
	}
	message, ok := msg.(proto.Message)
	if !ok {
		return nil
	}
	reflected := message.ProtoReflect()
	session := stringField(reflected, "session_id")
	profile := cmp.Or(stringField(reflected, "profile"), w.profile)
	if w.role&roleInput != 0 {
		w.windows.Seen(w.window, profile, session)
	}
	// Attenders hear only about sessions of profiles the window's connection may act for.
	attend := len(w.attenders) > 0 && presenceID(session) && Reaches(w.ctx, profile)
	if w.role&roleSubmit != 0 && attend {
		for _, a := range w.attenders {
			a.Acted(w.window, profile, session)
		}
	}
	if w.role&roleView != 0 {
		w.once.Do(func() {
			w.entry, w.stop = w.windows.viewing(w.window, profile, session, attend, w.attenders)
		})
	}
	return nil
}

func (w *witnessed) retarget(profile, session string) {
	if w.windows == nil || !presenceID(session) {
		return
	}
	profile = cmp.Or(profile, w.profile)
	nowAttend := len(w.attenders) > 0 && Reaches(w.ctx, profile)
	w.windows.viewMu.Lock()
	defer w.windows.viewMu.Unlock()
	w.windows.mu.Lock()
	entry := w.entry
	c := w.windows.clients[w.window]
	if c == nil || entry == nil || entry.profile == profile && entry.session == session {
		w.windows.mu.Unlock()
		return
	}
	if _, live := c.views[entry]; !live {
		w.windows.mu.Unlock()
		return
	}
	oldProfile, oldSession, wasAttend := entry.profile, entry.session, entry.attend
	entry.profile, entry.session, entry.attend = profile, session, nowAttend
	c.presence.move(oldProfile, oldSession, profile, session, c.viewCount(oldProfile, oldSession) == 0, !c.showing(oldSession, ""))
	w.windows.mu.Unlock()
	if nowAttend {
		for _, a := range w.attenders {
			a.Showing(w.window, profile, session, true)
		}
	}
	if wasAttend {
		for _, a := range w.attenders {
			a.Showing(w.window, oldProfile, oldSession, false)
		}
	}
}

func (w *witnessed) release() {
	w.once.Do(func() {})
	if w.stop != nil {
		w.stop()
	}
}

// stringField returns a singular string field of message by name, or "".
func stringField(message protoreflect.Message, name protoreflect.Name) string {
	field := message.Descriptor().Fields().ByName(name)
	if field == nil || field.Kind() != protoreflect.StringKind || field.IsList() || field.IsMap() {
		return ""
	}
	return message.Get(field).String()
}
