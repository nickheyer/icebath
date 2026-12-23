package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	loopsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// writtenOr returns the trimmed raw config string for key when it contains a variable reference, or fallback otherwise.
func writtenOr(cfg *config.Config, key, fallback string) string {
	if text, ok := cfg.Written(key).(string); ok && config.Referencing(text) {
		return strings.TrimSpace(text)
	}
	return fallback
}

// Control verbs for /loop and /heartbeat.
const (
	verbStatus = "status"
	verbPause  = "pause"
	verbResume = "resume"
	verbStop   = "stop"
	verbHelp   = "help"
	// verbWritable shows, replaces or clears the folders that wakeups may change without asking.
	verbWritable = "writable"
)

// control parses a /loop or /heartbeat argument as a control verb, or returns "" for a new loop or heartbeat definition.
func control(text string) string {
	switch word := strings.ToLower(strings.TrimSpace(text)); word {
	case "", verbStatus:
		return verbStatus
	case verbPause, verbResume, verbHelp:
		return word
	case verbStop, "clear", "cancel", "off":
		return verbStop
	case "--help", "-h":
		return verbHelp
	}
	return ""
}

// LoopSpec describes a loop to set.
type LoopSpec struct {
	// Interval is the fixed time between wakeups, or zero for a self-paced loop.
	Interval time.Duration
	Prompt   string
	// Times ends the loop after that many wakeups, or zero for no count.
	Times int
	// Until is the condition the judge checks after each wakeup.
	Until string
	// Later holds the first wakeup for one interval, and Forever lifts the profile's default run limit.
	Later, Forever bool
	// Writable lists directories that wakeups may modify without confirmation, besides the session directory.
	Writable []string
}

// widens rejects a new loop or heartbeat specifying unattended writable folders when the sender carries a guard (tools.GuardOf),
// matching Writable's restriction on existing entries, and holds a client to CanLower for them (server.Demand), as LoopsService.SetWritable
// is, since LoopsService.SetLoop and SetHeartbeat set such folders too.
func widens(ctx context.Context, kind string, folders []string) error {
	if len(folders) == 0 {
		return nil
	}
	if why := tools.GuardOf(ctx); why != "" {
		return fmt.Errorf("Could not configure the %s because it specifies writable folders that skip approval. %s", kind, why)
	}
	return server.Demand(ctx, server.CanLower, "Setting a "+kind+" that changes files without asking")
}

// owned verifies that session exists and belongs to the active profile, and returns it.
func (l *Loops) owned(ctx context.Context, cfg *config.Config, session string) (*sessionsv1.Session, error) {
	store, err := l.host.Store(cfg)
	if err != nil {
		return nil, err
	}
	found, err := store.Get(ctx, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return nil, fmt.Errorf("Session %s was not found.", session)
	case err != nil:
		return nil, err
	case found.GetProfile() != cfg.Profile():
		return nil, fmt.Errorf("Session %s belongs to a different profile.", session)
	}
	return found, nil
}

// earlier returns ancestor session IDs (nearest first) from the compression lineage when session is the active tip.
func (l *Loops) earlier(ctx context.Context, cfg *config.Config, session string) []string {
	store, err := l.host.Store(cfg)
	if err != nil {
		return nil
	}
	if tip, err := store.Tip(ctx, session); err != nil || tip != session {
		return nil
	}
	chain, err := store.Lineage(ctx, session)
	if err != nil {
		return nil
	}
	var out []string
	for i := len(chain) - 1; i >= 0; i-- {
		if chain[i] != session {
			out = append(out, chain[i])
		}
	}
	return out
}

// owners holds a session's loop and heartbeat as one set, with the session each one is stored on.
type owners struct {
	set        *Set
	loop, beat string
}

// ownersOf finds the loop and heartbeat of session. Each comes from the session itself, or else from the nearest earlier session in
// its compression lineage whose wakeup is still running: such entries move to the continuation only once that wakeup ends, and
// until then they are the session's own.
func ownersOf(sets map[string]*Set, session string, earlier []string) owners {
	out := owners{set: &Set{}}
	for i, id := range append([]string{session}, earlier...) {
		set := sets[id]
		if set == nil || (i > 0 && !set.waiting()) {
			continue
		}
		if out.loop == "" && set.Loop != nil {
			out.set.Loop, out.loop = set.Loop, id
		}
		if out.beat == "" && set.Heartbeat != nil {
			out.set.Heartbeat, out.beat = set.Heartbeat, id
		}
	}
	return out
}

// keep stores a stopped loop or heartbeat back into sets. Other changes already reached sets through the shared entries.
func (o owners) keep(sets map[string]*Set) {
	if o.loop != "" && sets[o.loop] != nil {
		sets[o.loop].Loop = o.set.Loop
	}
	if o.beat != "" && sets[o.beat] != nil {
		sets[o.beat].Heartbeat = o.set.Heartbeat
	}
}

// at returns the session that holds the entry of kind, or session when none does.
func (o owners) at(kind, session string) string {
	switch {
	case kind == KindLoop && o.loop != "":
		return o.loop
	case kind == KindHeartbeat && o.beat != "":
		return o.beat
	}
	return session
}

// Loop handles a /loop command by dispatching a control verb or creating a new loop. Without a loop on the session, the control verbs
// reach its heartbeat.
func (l *Loops) Loop(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	if word, rest := firstWord(argument); strings.EqualFold(word, verbWritable) {
		return l.folders(ctx, cfg, session, KindLoop, rest)
	}
	if verb := control(argument); verb != "" {
		return l.apply(ctx, cfg, session, KindLoop, verb, true)
	}
	spec, err := parseLoop(argument)
	if err != nil {
		return "", err
	}
	return l.SetLoop(ctx, cfg, session, spec)
}

// Heartbeat handles a /heartbeat command by dispatching a control verb or creating a new heartbeat.
func (l *Loops) Heartbeat(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	if word, rest := firstWord(argument); strings.EqualFold(word, verbWritable) {
		return l.folders(ctx, cfg, session, KindHeartbeat, rest)
	}
	if verb := control(argument); verb != "" {
		return l.apply(ctx, cfg, session, KindHeartbeat, verb, false)
	}
	interval, prompt, err := parseHeartbeat(argument)
	if err != nil {
		return "", err
	}
	return l.SetHeartbeat(ctx, cfg, session, interval, prompt, nil)
}

// SetLoop configures a loop on session, replacing any existing loop. A zero interval selects self-paced mode.
func (l *Loops) SetLoop(ctx context.Context, cfg *config.Config, session string, spec LoopSpec) (string, error) {
	if _, err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		return "", errors.New("The loop requires a prompt.")
	}
	checked, err := toolsconfig.JobFolders(spec.Writable)
	if err != nil {
		return "", err
	}
	if err := widens(ctx, KindLoop, checked); err != nil {
		return "", err
	}
	now := time.Now()
	// A loop set with both --later and --forever is the fixed-schedule heartbeat form, which delivers as quietly as heartbeats do.
	loop := &Loop{Prompt: strings.TrimSpace(spec.Prompt), Status: active, Mode: modePaced, Times: max(spec.Times, 0),
		Until: strings.TrimSpace(spec.Until), Created: now, Next: now, Delay: cfg.GetDuration(loopsconfig.Floor), Quiet: spec.Later && spec.Forever,
		Writable: checked, By: tools.AuthorOf(ctx)}
	raised := false
	if spec.Interval > 0 {
		shortest := cfg.GetDuration(loopsconfig.MinInterval)
		raised = spec.Interval < shortest
		loop.Mode, loop.Interval = modeInterval, max(spec.Interval, shortest)
		loop.Delay = loop.Interval
	}
	if loop.Times == 0 && !spec.Forever {
		loop.MaxTicks = cfg.GetInt(loopsconfig.MaxTicks)
	}
	if spec.Later {
		loop.Next = now.Add(loop.Delay)
	}
	replacing := false
	earlier := l.earlier(ctx, cfg, session)
	err = l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		held := ownersOf(sets, session, earlier).set
		replacing = held.Loop != nil && held.Loop.Status != done
		of(sets, session).Loop = loop
		return nil
	})
	if err != nil {
		return "", err
	}
	lines := []string{"Loop set (" + loop.cadence() + "): " + loop.Prompt}
	if replacing {
		lines = append(lines, "Replaces the previous loop on this session.")
	}
	if raised {
		lines = append(lines, "Interval raised to the minimum loop interval ("+
			writtenOr(cfg, loopsconfig.MinInterval, strs.Span(loop.Interval))+").")
	}
	if loop.Mode == modePaced {
		lines = append(lines, fmt.Sprintf("Self-paced mode: waits %s after a changed response, backing off up to %s when output is unchanged.",
			writtenOr(cfg, loopsconfig.Floor, strs.Span(cfg.GetDuration(loopsconfig.Floor))),
			writtenOr(cfg, loopsconfig.Ceiling, strs.Span(cfg.GetDuration(loopsconfig.Ceiling)))))
	}
	switch {
	case loop.Times > 0:
		lines = append(lines, "Runs "+strs.Count(loop.Times, "time")+", then stops.")
	case loop.MaxTicks > 0:
		lines = append(lines, "Pauses after "+writtenOr(cfg, loopsconfig.MaxTicks, strs.Count(loop.MaxTicks, "wakeup"))+".")
	default:
		lines = append(lines, "No run limit: it runs until /loop stop.")
	}
	if loop.Until != "" {
		lines = append(lines, "Stops when: "+loop.Until+".")
	}
	first := "First wakeup runs once the session is idle."
	if spec.Later {
		first = "First wakeup in " + strs.Span(loop.Delay) + "."
	}
	lines = append(lines, first+" Use /loop status, /loop pause, /loop resume, or /loop stop to control it.")
	return strings.Join(lines, "\n"), nil
}

// SetHeartbeat configures a heartbeat on session, replacing any existing heartbeat.
func (l *Loops) SetHeartbeat(ctx context.Context, cfg *config.Config, session string, interval time.Duration, prompt string,
	writable []string) (string, error) {
	if _, err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	if interval < minHeartbeat {
		return "", fmt.Errorf("Heartbeat interval must be at least %s.", strs.Span(minHeartbeat))
	}
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("The heartbeat requires a prompt.")
	}
	checked, err := toolsconfig.JobFolders(writable)
	if err != nil {
		return "", err
	}
	if err := widens(ctx, KindHeartbeat, checked); err != nil {
		return "", err
	}
	beat := &Heartbeat{Prompt: strings.TrimSpace(prompt), Interval: interval, Status: active, Created: time.Now(), Writable: checked,
		By: tools.AuthorOf(ctx)}
	replacing := false
	earlier := l.earlier(ctx, cfg, session)
	err = l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		held := ownersOf(sets, session, earlier).set
		replacing = held.Heartbeat != nil && held.Heartbeat.Status != done
		of(sets, session).Heartbeat = beat
		return nil
	})
	if err != nil {
		return "", err
	}
	msg := "Heartbeat set. Triggers after " + strs.Span(interval) + " of inactivity: " + beat.Prompt
	if replacing {
		msg += "\nReplaces the previous heartbeat on this session."
	}
	return msg, nil
}

// firstWord splits text into its first word and the trimmed rest.
func firstWord(text string) (string, string) {
	text = strings.TrimSpace(text)
	if at := strings.IndexFunc(text, unicode.IsSpace); at >= 0 {
		return text[:at], strings.TrimSpace(text[at:])
	}
	return text, ""
}

// folders handles /loop writable and /heartbeat writable for session: prints current folders with no arguments, clears them
// with clear/none/off, or replaces them with the provided paths (quote paths containing spaces).
func (l *Loops) folders(ctx context.Context, cfg *config.Config, session, kind, rest string) (string, error) {
	words, err := strs.Chat(rest)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		held, _, err := l.viewed(ctx, cfg, session)
		if err != nil {
			return "", err
		}
		switch {
		case kind == KindLoop && held.set.Loop != nil:
			return writableSaid(kind, held.set.Loop.Writable), nil
		case kind == KindHeartbeat && held.set.Heartbeat != nil:
			return writableSaid(kind, held.set.Heartbeat.Writable), nil
		}
		return "", unset(kind)
	}
	var given []string
	if len(words) > 1 || !cleared(words[0].Text) {
		for _, word := range words {
			given = append(given, word.Text)
		}
	}
	return l.Writable(ctx, cfg, session, kind, given)
}

// cleared reports whether word asks /loop writable or /heartbeat writable to remove every writable folder.
func cleared(word string) bool {
	switch strings.ToLower(word) {
	case "clear", "none", "off":
		return true
	}
	return false
}

// Control applies status, pause, resume, stop, or help to a session's loop or heartbeat.
func (l *Loops) Control(ctx context.Context, cfg *config.Config, session, kind, verb string) (string, error) {
	return l.apply(ctx, cfg, session, kind, verb, false)
}

// apply applies a control verb to the loop or heartbeat of session. When reach is set, a loop verb on a session without a loop acts on
// its heartbeat instead, and a loop status also describes the heartbeat.
func (l *Loops) apply(ctx context.Context, cfg *config.Config, session, kind, verb string, reach bool) (string, error) {
	if verb == verbHelp {
		if kind == KindHeartbeat {
			return HeartbeatHelp, nil
		}
		return LoopHelp, nil
	}
	if !slices.Contains([]string{verbStatus, verbPause, verbResume, verbStop}, verb) {
		return "", fmt.Errorf("Cannot apply %q to a %s; expected status, pause, resume, or stop.", verb, kind)
	}
	found, err := l.owned(ctx, cfg, session)
	if err != nil {
		return "", err
	}
	used := usedAt(found)
	var msg, acted, holder string
	earlier := l.earlier(ctx, cfg, session)
	err = l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		held := ownersOf(sets, session, earlier)
		if kind == KindHeartbeat {
			msg, acted = heartbeatControl(held.set, verb, used)
		} else {
			msg, acted = loopControl(held.set, verb, used, reach)
		}
		holder = held.at(acted, session)
		held.keep(sets)
		return nil
	})
	if err != nil {
		return "", err
	}
	if verb == verbStop && acted != "" {
		l.host.CancelOf(cfg.Profile(), acted, holder, "The "+acted+" was stopped.")
	}
	return msg, nil
}

// loopControl applies verb to the loop of set and returns the confirmation with the kind it acted on, or "" when nothing changed.
// When reach is set and the session has no loop to act on, a pause, resume, or stop acts on its heartbeat, and the status describes
// both.
func loopControl(set *Set, verb string, used time.Time, reach bool) (string, string) {
	loop, beat := set.Loop, set.Heartbeat
	live := loop != nil && loop.Status != done
	if reach && beat != nil && beat.Status != done {
		switch {
		case verb == verbStatus && live:
			return loop.status() + "\n" + beat.status(used), ""
		case verb == verbStatus:
			return beat.status(used), ""
		// A loop that ended can still be resumed, so resume reaches the heartbeat only when there is no loop at all.
		case verb == verbResume && loop == nil, verb != verbResume && !live:
			return heartbeatControl(set, verb, used)
		}
	}
	switch {
	case verb == verbStatus:
		return loop.status(), ""
	case loop == nil:
		return "No loop is set.", ""
	case verb == verbStop:
		set.Loop = nil
		return "Loop stopped.", KindLoop
	case verb == verbPause && loop.Status == done:
		return "The loop has already ended. Use /loop resume to run it again, or set a new one with /loop.", ""
	case verb == verbPause:
		loop.Status, loop.Reason = paused, "Paused by user."
		return "Loop paused: " + loop.Prompt + "\nUse /loop resume to continue.", KindLoop
	}
	now := time.Now()
	if loop.Status != active {
		loop.Resumed = now
	}
	loop.Status, loop.Reason = active, ""
	if !loop.Awaiting {
		loop.Next = now
	}
	// A loop that used up its runs gets the same number again.
	if loop.Times > 0 && loop.Fired >= loop.Times {
		loop.Times = loop.Fired + loop.Times
	}
	if loop.Times == 0 && loop.MaxTicks > 0 && loop.Fired >= loop.MaxTicks {
		loop.MaxTicks = loop.Fired + loop.MaxTicks
	}
	return "Loop running (" + loop.cadence() + "): " + loop.Prompt, KindLoop
}

// heartbeatControl applies verb to the heartbeat of set and returns the confirmation with the kind it acted on, or "" when nothing
// changed.
func heartbeatControl(set *Set, verb string, used time.Time) (string, string) {
	beat := set.Heartbeat
	switch {
	case verb == verbStatus:
		return beat.status(used), ""
	case beat == nil:
		return "No heartbeat is set.", ""
	case verb == verbStop:
		set.Heartbeat = nil
		return "Heartbeat stopped.", KindHeartbeat
	case verb == verbPause && beat.Status == done:
		return "The heartbeat has already ended. Use /heartbeat resume to run it again, or set a new one with /heartbeat.", ""
	case verb == verbPause:
		beat.Status, beat.Reason = paused, "Paused by user."
		return "Heartbeat paused: " + beat.Prompt + "\nUse /heartbeat resume to continue.", KindHeartbeat
	}
	// Idle time counts from the resume, so resuming never fires a tick that came due while the heartbeat was paused.
	if beat.Status != active {
		beat.Resumed = time.Now()
	}
	beat.Status, beat.Reason = active, ""
	return "Heartbeat running (every " + strs.Span(beat.Interval) + " of inactivity): " + beat.Prompt, KindHeartbeat
}

// Entry represents a loop or heartbeat entry for listing.
type Entry struct {
	Session, Title, Kind string
	Loop                 *Loop
	Heartbeat            *Heartbeat
	// Used is when the session was last used, which moves a heartbeat's next wakeup.
	Used time.Time
	// Deferred reports that wakeups wait because the session's goal is still being pursued.
	Deferred bool
}

// Next returns when the entry fires next, or zero while it is inactive or a wakeup runs.
func (e Entry) Next() time.Time {
	switch {
	case e.Loop != nil && e.Loop.Status == active && !e.Loop.Awaiting:
		return e.Loop.Next
	case e.Heartbeat != nil:
		return e.Heartbeat.next(e.Used)
	}
	return time.Time{}
}

// entriesOf lists the loop and heartbeat of one session, loop first. The deferred state is read only for active entries.
func (l *Loops) entriesOf(ctx context.Context, session, title string, set *Set, used time.Time) []Entry {
	if set == nil {
		return nil
	}
	deferred := func(status string) bool { return status == active && l.host.Owned(ctx, session) }
	var out []Entry
	if set.Loop != nil {
		out = append(out, Entry{Session: session, Title: title, Kind: KindLoop, Loop: set.Loop, Used: used, Deferred: deferred(set.Loop.Status)})
	}
	if set.Heartbeat != nil {
		out = append(out, Entry{Session: session, Title: title, Kind: KindHeartbeat, Heartbeat: set.Heartbeat, Used: used,
			Deferred: deferred(set.Heartbeat.Status)})
	}
	return out
}

// List returns all loops and heartbeats for the profile, sorted by session title.
func (l *Loops) List(ctx context.Context, cfg *config.Config) ([]Entry, error) {
	sets, err := l.storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	store, err := l.host.Store(cfg)
	if err != nil {
		return nil, err
	}
	found := sessionsOf(ctx, store, cfg.Profile(), slices.Collect(maps.Keys(sets)))
	var out []Entry
	for session, set := range sets {
		record := found[session]
		out = append(out, l.entriesOf(ctx, session, record.GetTitle(), set, usedAt(record))...)
	}
	slices.SortFunc(out, func(a, b Entry) int {
		if c := strings.Compare(a.Title, b.Title); c != 0 {
			return c
		}
		if c := strings.Compare(a.Session, b.Session); c != 0 {
			return c
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return out, nil
}

// Listing describes every loop and heartbeat of the profile in plain text, one line each, sorted by session title.
func (l *Loops) Listing(ctx context.Context, cfg *config.Config) (string, error) {
	entries, err := l.List(ctx, cfg)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "No loops or heartbeats are set in this profile. Start one with /loop [interval] <prompt> or /heartbeat every <interval> " +
			"<prompt>.", nil
	}
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		said := entry.Heartbeat.status(entry.Used)
		if entry.Loop != nil {
			said = entry.Loop.status()
		}
		if entry.Deferred {
			said += " (waiting while the session's goal runs)"
		}
		lines = append(lines, strs.Filled(entry.Title, entry.Session)+": "+said)
	}
	return strings.Join(lines, "\n"), nil
}

// viewed returns the loop and heartbeat of session, including those still held by an earlier session in its compression lineage,
// and the session record. It changes nothing stored.
func (l *Loops) viewed(ctx context.Context, cfg *config.Config, session string) (owners, *sessionsv1.Session, error) {
	found, err := l.owned(ctx, cfg, session)
	if err != nil {
		return owners{}, nil, err
	}
	sets, err := l.storeOf(cfg).Load()
	if err != nil {
		return owners{}, nil, err
	}
	earlier := l.earlier(ctx, cfg, session)
	adopt(sets, session, earlier)
	return ownersOf(sets, session, earlier), found, nil
}

// Status describes the loop, the heartbeat, or both (an empty kind) of session in plain text, and returns the entries it describes.
func (l *Loops) Status(ctx context.Context, cfg *config.Config, session, kind string) (string, []Entry, error) {
	held, found, err := l.viewed(ctx, cfg, session)
	if err != nil {
		return "", nil, err
	}
	set, used := held.set, usedAt(found)
	var lines []string
	var out []Entry
	if kind != KindHeartbeat {
		lines = append(lines, set.Loop.status())
		out = append(out, l.entriesOf(ctx, held.at(KindLoop, session), found.GetTitle(), &Set{Loop: set.Loop}, used)...)
	}
	if kind != KindLoop {
		lines = append(lines, set.Heartbeat.status(used))
		out = append(out, l.entriesOf(ctx, held.at(KindHeartbeat, session), found.GetTitle(), &Set{Heartbeat: set.Heartbeat}, used)...)
	}
	if kind == "" && set.Loop == nil && set.Heartbeat == nil {
		lines = []string{"No loop or heartbeat is set. Start one with /loop [interval] <prompt> or /heartbeat every <interval> <prompt>."}
	}
	return strings.Join(lines, "\n"), out, nil
}

// sessionsOf looks up session records for ids, querying the profile in bulk and falling back to individual lookups.
func sessionsOf(ctx context.Context, store sessions.Store, profile string, ids []string) map[string]*sessionsv1.Session {
	out := make(map[string]*sessionsv1.Session, len(ids))
	if len(ids) == 0 {
		return out
	}
	found, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Ids: ids, Profile: profile, IncludeArchived: true, IncludeHidden: true,
		IncludeChildren: true, IncludeEmpty: true})
	if err == nil {
		for _, session := range found {
			out[session.GetId()] = session
		}
	}
	for _, id := range ids {
		if _, listed := out[id]; listed {
			continue
		}
		if session, err := store.Get(ctx, id); err == nil {
			out[id] = session
		}
	}
	return out
}
