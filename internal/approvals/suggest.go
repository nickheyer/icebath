package approvals

import (
	"cmp"
	"context"
	"encoding/json"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Commands the user kept approving are mined from the sessions into entries the allowlist could hold, never for classes too risky to allow

// Descriptions of risky classes never proposed, however often they were approved
var unsafeClass = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`delete`, `\brm\b`, `destro`, `wipe`, `format`, `\bdisk\b`, `block device`, `\bdd\b`, `fork bomb`, `kill (?:all )?process`, `kill all`,
	`self-termination`, `shutdown`, `reboot`, `\bsudo\b`, `privilege`, `credential`, `\bssh\b`, `shell.rc`, `system config`, `system file`,
	`\bsql\b`, `\bchown\b`, `\bchmod\b`, `writable`, `overwrite`, `in-place edit`, `pipe`, `obfuscation`, `remote content`, `remote script`,
	`heredoc`, `encoded`, `command substitution`, `process substitution`, `hardline`,
}, "|"))

// Programs a proposed glob never starts with
var unsafeRoots = strs.Set("rm", "rmdir", "unlink", "shred", "dd", "fdisk", "parted", "wipefs", "sudo", "doas", "su", "chmod", "chown", "chgrp", "kill",
	"killall", "pkill", "halt", "shutdown", "reboot", "poweroff", "init", "del", "format", "truncate", "mkswap")

// Text of a tool result saying the command did not run with the user's consent
var blockMarkers = []string{"BLOCKED (hardline)", "BLOCKED: User denied", "BLOCKED: Action ", "BLOCKED: Command flagged as dangerous",
	"BLOCKED: approval required", "BLOCKED: Failed to send approval request", "The user has NOT consented", "Asking the user for approval",
	"approval_required", "BLOCKED by user deny rule"}

// Entry the allowlist could hold, from the commands approved like it
type Proposal struct {
	Pattern string
	// glob for a command pattern, class for a kind of risky action
	Kind  string
	Count int
	// Kinds of risky action the commands were flagged as, sorted
	Classes []string
	// Up to three of the commands, shortened
	Examples []string
}

// A flagged terminal command that ran, as it is proposed
type approvedCommand struct {
	// Kind of risky action it was flagged as
	description string
	// Entry the allowlist could hold for it: a glob, or the class it was flagged as
	pattern, kind string
	// The command as a person is shown it, shortened
	example string
}

// One terminal command the model ran, with the time of its message, and what it proposes once it is judged
type minedCall struct {
	id string
	at time.Time
	// The command as it ran, let go once it is judged
	command string
	judged  bool
	// Whether it proposes anything: flagged, not hardline, and of a class that may be allowed
	proposes bool
	approved approvedCommand
}

// A result of a tool call saying the command did not run with the user's consent, with the time of its message
type minedBlock struct {
	id string
	at time.Time
}

// What one session's transcript holds for Suggest, as it stood while the session's record bore the stamp, its calls judged by the reader of
// the key. Once kept it is never changed: judging more of its calls, or reading the messages after the last one read, makes another
type mined struct {
	stamp stamp
	// Id of the last message the session stored as it was read, 0 when the store did not tell it
	head   int64
	reader string
	// Id of the last message read, every call of a tool and result after it not read yet; 0 while none was read
	last   int64
	calls  []minedCall
	blocks []minedBlock
}

// Marks of a session's record that move as messages are stored in it, taken back or folded away
type stamp struct {
	updated, messages, calls, rewinds int64
}

func stampOf(session *sessionsv1.Session) stamp {
	return stamp{updated: session.GetUpdated().AsTime().UnixNano(), messages: session.GetMessages(), calls: session.GetToolCalls(),
		rewinds: session.GetRewinds()}
}

// Sessions mined for Suggest, by store, the database it read, and profile, and then by session id
type mines struct {
	mu     sync.Mutex
	groups map[mineGroup]map[string]*mined
	// Groups kept, the one asked for longest ago first
	order []mineGroup
}

// Store by its name, the database it reads as it names it, empty for a store that names none, and profile
type mineGroup struct {
	store, database, profile string
}

// Name of the database the store reads, so what was mined of one database is never answered for another; empty for a store that names none
func databaseOf(store sessions.Store) string {
	if namer, ok := store.(sessions.DatabaseNamer); ok {
		return namer.Database()
	}
	return ""
}

// Id of the last message each listed session stores, asked of the store in one call; nil when the store can't tell them or failed to, and
// a session missing from it stores no message
func headsOf(ctx context.Context, store sessions.Store, list []*sessionsv1.Session) map[string]int64 {
	reader, ok := store.(sessions.HeadReader)
	if !ok || len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	for i, session := range list {
		ids[i] = session.GetId()
	}
	heads, err := reader.Heads(ctx, ids)
	if err != nil {
		return nil
	}
	return heads
}

// Most groups of sessions kept, the one asked for longest ago dropped past it, and most each keeps, a session counting one and one more for
// each of its commands and refusals: one past the budget is read again on the next call
const (
	minedGroups = 4
	minedBudget = 1 << 15
)

// Sessions of the group as last mined, which are never changed once kept
func (m *mines) of(group mineGroup) map[string]*mined {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.groups[group]
}

// Keeps what the sessions of the listing hold over what the group kept, while the budget lasts: the sessions listed first, newest first,
// then those kept before that the listing left out, such as older ones a shorter window did not reach
func (m *mines) keep(group mineGroup, list []*sessionsv1.Session, found []*mined) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := map[string]*mined{}
	budget := minedBudget
	add := func(id string, f *mined) {
		if _, taken := kept[id]; taken || f == nil {
			return
		}
		if cost := 1 + len(f.calls) + len(f.blocks); cost <= budget {
			kept[id] = f
			budget -= cost
		}
	}
	for i, session := range list {
		add(session.GetId(), found[i])
	}
	for id, f := range m.groups[group] {
		add(id, f)
	}
	if m.groups == nil {
		m.groups = map[mineGroup]map[string]*mined{}
	}
	m.groups[group] = kept
	m.order = append(slices.DeleteFunc(m.order, func(g mineGroup) bool { return g == group }), group)
	for len(m.order) > minedGroups {
		delete(m.groups, m.order[0])
		m.order = m.order[1:]
	}
}

// Sessions read at once by a call that lists n: a few, leaving cores to the rest of icebath
func readers(n int) int {
	return max(1, min(n, 4, runtime.GOMAXPROCS(0)/2))
}

// Flagged terminal commands that ran in the profile's sessions active in the last days, every one when days is 0 or less, as they are
// proposed: those whose result says the user did not consent, hardline ones and those of classes too risky to allow left out. A session
// whose record and last message did not move since a call read it is not read again, and those not read yet are read a few at once
func (a *Approvals) history(ctx context.Context, cfg *config.Config, store sessions.Store, name string, days int) ([]approvedCommand, error) {
	filter := &sessionsv1.Filter{Profile: cfg.Profile(), IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeOpen: true,
		IncludePinned: true}
	var since time.Time
	if days > 0 {
		since = time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		filter.ActiveAfter = timestamppb.New(since)
	}
	list, _, err := sessions.ListBare(ctx, store, filter)
	if err != nil {
		return nil, err
	}
	r := reading(cfg)
	key := r.key()
	group := mineGroup{store: name, database: databaseOf(store), profile: cfg.Profile()}
	known := a.mines.of(group)
	heads := headsOf(ctx, store, list)
	found := make([]*mined, len(list))
	proposed := make([][]approvedCommand, len(list))
	errs := make([]error, len(list))
	// Sessions are taken in the order listed and none past the first that failed, so the error told is the one the first failing session
	// gave
	var next, failed atomic.Int64
	failed.Store(int64(len(list)))
	var work sync.WaitGroup
	for range readers(len(list)) {
		work.Go(func() {
			for {
				i := next.Add(1) - 1
				if i >= failed.Load() {
					return
				}
				session := list[i]
				found[i], proposed[i], errs[i] = settle(ctx, store, session, heads[session.GetId()], known[session.GetId()], r, key, since)
				if errs[i] != nil {
					lowest(&failed, i)
				}
			}
		})
	}
	work.Wait()
	// What was read while the store let go of one database and opened another is of neither alone, so it is not kept
	if databaseOf(store) == group.database {
		a.mines.keep(group, list, found)
	}
	var out []approvedCommand
	for i := range list {
		if errs[i] != nil {
			return nil, errs[i]
		}
		out = append(out, proposed[i]...)
	}
	return out, nil
}

// Lowers the value to n unless it is as low already
func lowest(value *atomic.Int64, n int64) {
	for {
		current := value.Load()
		if n >= current || value.CompareAndSwap(current, n) {
			return
		}
	}
}

// What the session proposes within the window, and what to keep of it: what was mined of it before while the same reader judged it and both
// its record and its last message, the head, 0 when the store did not tell it, stand as they stood, else what its transcript holds, read
// from the store. A head the store did not tell leaves the record alone to say so, as it does for a store that never tells one. Each call in
// the window is judged once, what it proposes kept with it
func settle(ctx context.Context, store sessions.Store, session *sessionsv1.Session, head int64, kept *mined, r *reader, key string,
	since time.Time) (*mined, []approvedCommand, error) {
	m, mark := kept, stampOf(session)
	// Whether the calls in hand are this call's alone, which it may judge in place
	owned := false
	if m == nil || m.reader != key || m.stamp != mark || head != 0 && m.head != head {
		var err error
		if m, owned, err = mineAgain(ctx, store, session.GetId(), kept, mark, key); err != nil {
			return nil, nil, err
		}
		m.head = head
	}
	blocked := map[string]bool{}
	for _, b := range m.blocks {
		if since.IsZero() || !b.at.Before(since) {
			blocked[b.id] = true
		}
	}
	// What was kept is shared with other calls, so its calls are copied before any of them is judged
	calls := m.calls
	var out []approvedCommand
	for i := range calls {
		if !since.IsZero() && calls[i].at.Before(since) || blocked[calls[i].id] {
			continue
		}
		if !calls[i].judged {
			if !owned {
				calls, owned = slices.Clone(calls), true
			}
			calls[i] = judge(r, calls[i])
		}
		if calls[i].proposes {
			out = append(out, calls[i].approved)
		}
	}
	switch {
	case m != kept:
		m.calls = calls
	case owned:
		m = &mined{stamp: m.stamp, head: m.head, reader: m.reader, last: m.last, calls: calls, blocks: m.blocks}
	}
	return m, out, nil
}

// What the session's transcript holds, read from the store, its record bearing the stamp, and whether its calls are this call's alone. Only
// the messages after the last one read are read when what was kept of the session still stands: the same reader judged it, no rewind came
// since, and the last message read is still the session's. Message ids are never given twice and stored messages never change what is read
// of them, so that message is gone only when the session was deleted, its id perhaps taken again. Anything else is read from the first
// message, what was kept thrown away
func mineAgain(ctx context.Context, store sessions.Store, id string, kept *mined, mark stamp, key string) (*mined, bool, error) {
	if kept != nil && kept.reader == key && kept.last > 0 && kept.stamp.rewinds == mark.rewinds {
		traffic, err := store.ToolTraffic(ctx, id, kept.last-1)
		if err != nil {
			return nil, false, err
		}
		if len(traffic) > 0 && traffic[0].GetId() == kept.last {
			later := mine(traffic[1:], mark, key)
			m := &mined{stamp: mark, reader: key, last: max(kept.last, later.last), calls: kept.calls, blocks: kept.blocks}
			owned := false
			if len(later.calls) > 0 {
				m.calls, owned = slices.Concat(kept.calls, later.calls), true
			}
			if len(later.blocks) > 0 {
				m.blocks = slices.Concat(kept.blocks, later.blocks)
			}
			return m, owned, nil
		}
	}
	traffic, err := store.ToolTraffic(ctx, id, 0)
	if err != nil {
		return nil, false, err
	}
	return mine(traffic, mark, key), true, nil
}

// What the messages hold for Suggest: each terminal command the model ran and each result saying a command did not run with the user's
// consent, with the time of its message, and the id of the last message
func mine(messages []*sessionsv1.Message, mark stamp, key string) *mined {
	m := &mined{stamp: mark, reader: key}
	if len(messages) > 0 {
		m.last = messages[len(messages)-1].GetId()
	}
	for _, message := range messages {
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_TOOL:
			if message.GetToolCallId() != "" && unconsented(message.GetText()) {
				m.blocks = append(m.blocks, minedBlock{id: message.GetToolCallId(), at: message.GetTime().AsTime()})
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			for _, tc := range message.GetToolCalls() {
				if tc.GetName() != "terminal" {
					continue
				}
				var args struct {
					Command string `json:"command"`
				}
				if json.Unmarshal([]byte(cmp.Or(tc.GetArguments(), "{}")), &args) == nil && strings.TrimSpace(args.Command) != "" {
					m.calls = append(m.calls, minedCall{id: tc.GetId(), at: message.GetTime().AsTime(), command: args.Command})
				}
			}
		}
	}
	return m
}

// Whether the text of a tool result says the command did not run with the user's consent
func unconsented(text string) bool {
	return slices.ContainsFunc(blockMarkers, func(marker string) bool { return strings.Contains(text, marker) })
}

// The call judged by the reader, its command let go: a hardline command, one not flagged and one of a class too risky to allow propose
// nothing, any other the entry the allowlist could hold for it
func judge(r *reader, call minedCall) minedCall {
	command := call.command
	call.command, call.judged = "", true
	if r.hardline(command) != "" {
		return call
	}
	description := r.dangerous(command)
	if description == "" || unsafeClass.MatchString(description) {
		return call
	}
	raw := r.plain(command)
	shown := redact.File(raw, true)
	pattern, kind := derive(raw), "glob"
	if pattern != "" && derive(shown) != pattern {
		pattern = ""
	}
	if pattern == "" {
		pattern, kind = description, "class"
	}
	call.proposes = true
	call.approved = approvedCommand{description: description, pattern: pattern, kind: kind, example: strs.Fit(strings.TrimSpace(shown), 100, "...")}
	return call
}

// What the reader reads commands by, the same for two readers that read every command alike: its profile and its folds
func (r *reader) key() string {
	parts := []string{r.profile}
	for _, f := range r.folds {
		parts = append(parts, f.replacement, f.re.String())
	}
	return strings.Join(parts, "\x00")
}

// Command with the homes folded to their ~ forms and whitespace collapsed
func (r *reader) plain(command string) string {
	for _, f := range r.folds {
		tail := f.re.SubexpIndex("tail")
		command = f.re.ReplaceAllStringFunc(command, func(m string) string {
			return f.replacement + strings.ReplaceAll(f.re.FindStringSubmatch(m)[tail], `\`, "/")
		})
	}
	return strs.Line(command)
}

// Narrow glob for a simple command: the program, or the program and its subcommand, then anything; empty for a compound or risky one
func derive(command string) string {
	words := strings.Fields(command)
	if compound(command) || len(words) == 0 || unsafeRoot(words[0]) {
		return ""
	}
	if len(words) == 1 {
		return words[0]
	}
	if second := words[1]; strings.HasPrefix(second, "-") || strings.ContainsAny(second, "*?[$") {
		return words[0] + " *"
	}
	return words[0] + " " + words[1] + " *"
}

func unsafeRoot(word string) bool {
	name := strings.ToLower(word)
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return unsafeRoots[name] || strings.HasPrefix(name, "mkfs")
}

// Proposals from the approval history of the profile's sessions active in the last days, the most approved first; entries the allowlist
// holds already, as written or as an entry that refers to a variable reads, risky classes and patterns approved fewer than min times are
// left out. The store is the one of the name, what was read of it kept under that name
func (a *Approvals) Suggest(ctx context.Context, cfg *config.Config, store sessions.Store, name string, days, least, limit int) ([]Proposal, error) {
	approved, err := a.history(ctx, cfg, store, name, days)
	if err != nil {
		return nil, err
	}
	held := items(cfg, approvalsconfig.Allowlist)
	type key struct{ pattern, kind string }
	byPattern := map[key]*Proposal{}
	var order []key
	for _, c := range approved {
		if slices.ContainsFunc(held, func(each item) bool { return each.is(c.pattern) }) {
			continue
		}
		k := key{c.pattern, c.kind}
		p := byPattern[k]
		if p == nil {
			p = &Proposal{Pattern: c.pattern, Kind: c.kind}
			byPattern[k] = p
			order = append(order, k)
		}
		p.Count++
		if !slices.Contains(p.Classes, c.description) {
			p.Classes = append(p.Classes, c.description)
		}
		if !slices.Contains(p.Examples, c.example) && len(p.Examples) < 3 {
			p.Examples = append(p.Examples, c.example)
		}
	}
	var ranked []Proposal
	for _, k := range order {
		if p := byPattern[k]; p.Count >= max(least, 1) {
			sort.Strings(p.Classes)
			ranked = append(ranked, *p)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Count != ranked[j].Count {
			return ranked[i].Count > ranked[j].Count
		}
		return ranked[i].Pattern < ranked[j].Pattern
	})
	return ranked[:min(len(ranked), max(limit, 1))], nil
}
