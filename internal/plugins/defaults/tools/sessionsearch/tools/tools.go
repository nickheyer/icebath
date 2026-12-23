package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

const (
	Name    = "session_search"
	toolset = "session_search"
	// Maximum characters per message when reading a full session
	readChars = 2000
	// Maximum number of session IDs accepted in exclude_session_ids
	excludeCap = 20
	// Maximum raw FTS hits scanned before deduplicating by session
	scanLimit = 300
	// Head and tail message counts shown for truncated session reads
	ReadHead, ReadTail = 20, 10
	// Timestamp format with profile timezone offset
	Layout = "January 02, 2006 at 03:04 PM (UTC-07:00)"
)

var (
	roles = []sessionsv1.Role{sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT}
)

const (
	noMatches = "No matching sessions found. FTS5 ANDs all terms by default. Broaden with OR (`alpha OR beta`), exact-match with quoted " +
		"phrases, exclude with NOT, or prefix-match with `deploy*`."
	linkHint = "When referring the user to a session, write its `link` value verbatim inline mid-sentence, where it renders as a titled link. " +
		"Never write it as markdown, in backticks, on its own line, or next to the title, id or date. To read more around a compact result, " +
		"scroll: session_search(session_id=..., around_message_id=match_message_id). " + resumeHint
	// resumeHint tells the model how the user reopens a found session, which every client and chat app offers as /resume.
	resumeHint = "To resume one, the user runs /resume <session_id>."
	scrollHint = "To scroll forward, call again with around_message_id set to the LAST message's id. To scroll backward, use the FIRST " +
		"message's id. The boundary message repeats as an orientation marker. messages_before or messages_after below window means you reached " +
		"that end of the session."
	sessionHint = "Results are matching messages inside this session. To read around one, scroll: session_search(session_id=<result " +
		"session_id>, around_message_id=match_message_id)."
	noSessionMatches = "No matching messages in this session. FTS5 ANDs all terms by default. Broaden with OR (`alpha OR beta`) or " +
		"prefix-match with `deploy*`."
	liveMatchesOnly = "Matches exist only in your active context; nothing earlier in this session matched."
	relaxedNote     = "No other session matched every term; showing sessions that match any term."
)

// Hit fields requested from the session store during discovery
var discoverFields = []string{"id", "session_id", "role", "snippet", "time", "source", "model", "session_started", "superseded"}

type registrant struct {
	config   *config.Config
	sessions *sessions.Registry
}

func Register(registry *tools.Registry, cfg *config.Config, stores *sessions.Registry) {
	registry.Register(registrant{config: cfg, sessions: stores})
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:     Name,
		Toolset:  toolset,
		Title:    "Session search",
		About:    "Search and read your past sessions",
		Group:    "Sessions",
		Icon:     tools.IconSearch,
		Subject:  "query",
		ViewKind: tools.ViewSearchResults,
		Schema: tools.Schema("Search or read this profile's past Icebath conversations (FTS5), or scroll inside one. The arguments pick one of "+
			"five shapes. `query` is discovery: the top matching sessions, the best one fully hydrated. `session_id` with `around_message_id` is "+
			"scroll: a message window around an anchor. `query` with `session_id` searches inside that session's compression lineage: the "+
			"matching messages, with ids to scroll around. `session_id` alone reads a whole session, which is how you open an "+
			"`@session:<profile>/<id>` link, passing the whole link as session_id. No arguments browse recent sessions. Results are actual DB "+
			"messages, no LLM. Searches conversation history ONLY. When the user gave a direct source (URL, file, contact, live system), inspect "+
			"that first, and never conclude 'not found' only from history. Use for questions about past conversations: 'what did we do about X', "+
			"'where did we leave Y'. When referring the user to a session, write its `link` value verbatim inline, where it renders as a titled link.",
			[]string{},
			map[string]any{
				"query": tools.Property("string", "Search query (discovery shape). Keywords, phrases, or boolean expressions to find in past sessions. "+
					"With session_id, searches inside that session's compression lineage. Omit to browse recent sessions. Ignored when session_id + "+
					"around_message_id are set (scroll shape)."),
				"limit": tools.Property("integer", "Max sessions to return. Discovery defaults to 3, browse (no args) to 10. Max 10. Raise discovery "+
					"to 5 or up to 10 when the topic likely spans several sessions and you want to pick the right one to scroll into."),
				"sort": map[string]any{"type": "string", "enum": []string{"newest", "oldest"}, "description": "Discovery shape only. Temporal bias on " +
					"top of FTS5 ranking: omit for relevance-only (exploratory recall), 'newest' for \"where did we leave X\", 'oldest' for \"how did X start\"."},
				"detail": map[string]any{"type": "string", "enum": []string{"adaptive", "full"}, "default": "adaptive", "description": "Discovery shape " +
					"only. 'adaptive' (default) fully hydrates the top-ranked result and returns only the exact anchor message for lower-ranked results. " +
					"'full' returns bookends and the complete anchored window for every result."},
				"after": tools.Property("string", "Discovery shape only. Inclusive lower bound on session start time. ISO date/datetime (e.g. 2026-06-01) "+
					"or relative duration (7d, 24h, 2w = within the last N). Use only when the user gives a time frame. sort is a ranking bias, not a bound."),
				"before": tools.Property("string", "Discovery shape only. Exclusive upper bound on session start time. ISO date/datetime (a date-only value "+
					"is midnight UTC that day) or relative duration (7d = older than a week). Use only when the user gives a time frame."),
				"exclude_session_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Discovery shape only. " +
					"Session ids already inspected this task. Those sessions and their lineage are omitted so a later query explores instead of repeating " +
					"the same hit. Cap 20."},
				"session_id": tools.Property("string", "Read, search and scroll shapes. Session to read in full, to search inside with query, or to "+
					"scroll inside with around_message_id. With query, each result's session_id is the one to scroll. Use a session_id or link a prior "+
					"result returned."),
				"around_message_id": tools.Property("integer", "Scroll shape. Message id to center the window on: match_message_id from a discovery "+
					"result, or any id from a prior window."),
				"window": map[string]any{"type": "integer", "default": 5, "description": "Scroll shape only. Messages to return on each side of the anchor " +
					"(anchor itself always included). Clamped to [1, 20]. Default 5."},
				"profile": tools.Property("string", "Optional. Read sessions from another profile (read-only). Use when resolving an "+
					"`@session:<profile>/<id>` link: pass the profile segment here with session_id as the id segment, or pass the whole link as "+
					"session_id. Omit to use the current profile."),
				"role_filter": tools.Property("string", "Optional. Comma-separated roles to include. Discovery defaults to 'user,assistant' (tool output is "+
					"usually noise). Pass 'user,assistant,tool' to include tool output (debugging tool behaviour) or 'tool' to search tool output only."),
			},
		),
		Check: func(env *tools.Env) bool { _, err := r.store(env); return err == nil },
		Lacks: func(env *tools.Env) string {
			if _, err := r.store(env); err != nil {
				return "The sessions can't be read. " + err.Error()
			}
			return ""
		},
		Handler:  r.handle,
		Returns:  map[string]any{"anyOf": []any{tools.Shape(discovery{}), tools.Shape(read{}), tools.Shape(scrolled{}), tools.Shape(browsed{})}},
		Effect:   tools.ReadOnly,
		Parallel: true,
		Search:   tools.Rare,
		// Searches the agent's own past sessions
		Housekeeping: true,
		// Preserve the beginning of long transcript previews
		Preview: tools.Preview{Long: true},
	}}
}

func (r registrant) store(env *tools.Env) (sessions.Store, error) {
	cfg := r.config
	if env != nil && env.Config != nil {
		cfg = env.Config
	}
	return r.sessions.Of(cfg)
}

// Per-call search context scoped to a single profile and timezone
type search struct {
	store   sessions.Store
	profile string
	current string
	zone    *time.Location
	// Data-use labels collected from returned rows
	used map[string]bool
	// Whether the caller may read only its own profile's sessions
	confined bool
}

// confined reports whether a session may read only its own profile's sessions: every session of a secondary profile, except the
// operator's own interactive session (a client created it, and no chat peer or other author speaks in it). The default profile keeps
// cross-profile reads, which is how its @session:<profile>/<id> links resolve.
func confined(env *tools.Env) bool {
	if env.Config.Profile() == profile.Default {
		return false
	}
	return env.Peer != nil || env.Author.ID != "" || env.Client == nil
}

func (r registrant) handle(ctx context.Context, call *tools.Call) string {
	// A hosted agent's history is never read from this computer's state database, whichever path reached the handler.
	if call.Env.Hosted() {
		return failure("Session search is not available for a hosted profile.", "")
	}
	store, err := r.store(call.Env)
	if err != nil {
		return failure("The session history can't be opened right now.", "Sessions will not be saved until this is fixed. The user can check "+
			"it with /storage check.")
	}
	cfg := call.Env.Config
	zone, err := cfg.Zone()
	if err != nil || zone == nil {
		zone = time.Local
	}
	s := search{store: store, profile: cfg.Profile(), current: call.SessionID, zone: zone, used: map[string]bool{}, confined: confined(call.Env)}
	// A link names its profile; adopt it only when the call named none.
	named, id := split(transport.Text(call.Args["session_id"]))
	target := cmp.Or(strings.TrimSpace(transport.Text(call.Args["profile"])), named)
	if target != "" {
		canonical, err := profile.Normalize(target)
		if err != nil {
			return failure(fmt.Sprintf("profile '%s': %s", target, err), "")
		}
		if canonical != s.profile {
			if s.confined {
				return failure("That session belongs to another profile.", fmt.Sprintf("profile '%s': this profile may only search its own sessions, "+
					"and reading another profile's sessions is limited to the default profile.", canonical))
			}
			other, err := cfg.Of(canonical)
			if err != nil {
				return failure(fmt.Sprintf("profile '%s' does not exist.", canonical), "")
			}
			foreign, err := r.sessions.Of(other)
			if err != nil {
				return failure("The other profile's session history can't be opened right now.", "")
			}
			// Current-lineage guards key off ids from this profile, so they stay inert in another one.
			s.store, s.profile, s.current = foreign, canonical, ""
		}
	}
	answer := s.answer(ctx, call.Args, id)
	// Propagate data-use restrictions from recalled rows to the current call
	if len(s.used) > 0 {
		call.DataUse = slices.Sorted(maps.Keys(s.used))
	}
	return answer
}

// Dispatches the call to discover, browse, read, or scroll based on arguments
func (s search) answer(ctx context.Context, args map[string]any, id string) string {
	query := strings.TrimSpace(transport.Text(args["query"]))
	if id != "" {
		if anchor, present := args["around_message_id"]; present && anchor != nil {
			return s.scroll(ctx, id, anchor, argOr(args, "window", 5))
		}
		// A query with session_id searches the session's lineage; session_id alone reads the session
		if query == "" {
			result, _ := s.read(ctx, id)
			return result
		}
	}
	limit := clamp(args["limit"], 3, 1, 10)
	if query == "" {
		return s.browse(ctx, clamp(args["limit"], 10, 1, 10))
	}
	order := ""
	if sorted := strings.ToLower(strings.TrimSpace(transport.Text(args["sort"]))); sorted == "newest" || sorted == "oldest" {
		order = sorted
	}
	now := time.Now()
	after, err := parseBound(args["after"], now)
	if err != nil {
		return failure(err.Error(), sessions.MomentHelp)
	}
	before, err := parseBound(args["before"], now)
	if err != nil {
		return failure(err.Error(), sessions.MomentHelp)
	}
	var roleFilter []string
	if filter, ok := args["role_filter"].(string); ok {
		for _, role := range strings.Split(filter, ",") {
			if role = strings.TrimSpace(role); role != "" {
				roleFilter = append(roleFilter, role)
			}
		}
	}
	detail := "adaptive"
	if strings.ToLower(strings.TrimSpace(transport.Text(args["detail"]))) == "full" {
		detail = "full"
	}
	if id != "" {
		return s.searchSession(ctx, id, query, roleFilter, limit, order, detail, after, before)
	}
	return s.discover(ctx, query, roleFilter, limit, order, detail, after, before, s.excluded(args["exclude_session_ids"]), "")
}

// split separates a raw session id or @session:<profile>/<id> link into the profile it names ("" when none) and the session id.
func split(ref string) (string, string) {
	id := strings.TrimPrefix(strings.TrimSpace(ref), "@session:")
	named, rest, ok := strings.Cut(id, "/")
	if !ok || rest == "" {
		return "", id
	}
	return named, rest
}

func argOr(args map[string]any, key string, fallback any) any {
	if value, ok := args[key]; ok {
		return value
	}
	return fallback
}

// Parses value as an integer, returning false for non-numeric or infinite values
func integer(value any) (int64, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return int64(math.Max(math.Min(v, math.MaxInt64), math.MinInt64)), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case string:
		text := strings.ReplaceAll(strings.TrimSpace(v), "_", "")
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(text, 64); err == nil && f == math.Trunc(f) {
			return int64(f), true
		}
	}
	return 0, false
}

// Parses value as an integer clamped to [low, high], returning fallback if non-numeric
func clamp(value any, fallback, low, high int) int {
	n, ok := integer(value)
	if !ok {
		return fallback
	}
	return int(min(max(n, int64(low)), int64(high)))
}

// Parses up to excludeCap unique session IDs within the current profile
func (s search) excluded(raw any) []string {
	var items []any
	switch v := raw.(type) {
	case string:
		items = []any{v}
	case []any:
		items = v
	}
	out := []string{}
	for _, item := range items {
		named, id := split(transport.Text(item))
		if canonical, err := profile.Normalize(named); named != "" && (err != nil || canonical != s.profile) {
			continue
		}
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
		if len(out) >= excludeCap {
			break
		}
	}
	return out
}

// Parses a date, timestamp, or relative duration bound, returning nil if empty
func parseBound(value any, now time.Time) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(fmt.Sprint(value))
	if raw == "" {
		return nil, nil
	}
	at, ok := sessions.Moment(raw, now, time.UTC)
	if !ok {
		return nil, fmt.Errorf("“%s” is not a time.", raw)
	}
	return &at, nil
}

// Reports whether started falls within [after, before)
func within(started *timestamppb.Timestamp, after, before *time.Time) bool {
	if after == nil && before == nil {
		return true
	}
	if started == nil {
		return false
	}
	at := started.AsTime()
	return (after == nil || !at.Before(*after)) && (before == nil || at.Before(*before))
}

// Formats a structured tool error response with an optional hint
func failure(message, hint string) string {
	return tools.JSON(struct {
		Error   string `json:"error"`
		Hint    string `json:"hint,omitempty"`
		Success bool   `json:"success"`
	}{strs.Clip(message, 2000), hint, false})
}

// Fetches session id if it exists and belongs to the current profile
func (s search) session(ctx context.Context, id string) *sessionsv1.Session {
	if id == "" {
		return &sessionsv1.Session{}
	}
	found, err := s.store.Get(ctx, id)
	if err != nil || found.GetProfile() != s.profile {
		return &sessionsv1.Session{}
	}
	return found
}

// Walks parent links within the profile to find the lineage root and whether compression occurred
func (s search) root(ctx context.Context, id string) (string, bool) {
	seen := map[string]bool{}
	root, compressed := "", false
	for current := id; current != "" && !seen[current]; {
		seen[current] = true
		session := s.session(ctx, current)
		if session.GetId() == "" {
			break
		}
		root, compressed = current, compressed || session.GetEndReason() == sessions.EndCompression
		current = session.GetParentId()
	}
	return root, compressed
}

func (s search) lineage(ctx context.Context, id string) string {
	root, _ := s.root(ctx, id)
	return root
}

func (s search) sameLineage(ctx context.Context, a, b string) bool {
	root := s.lineage(ctx, a)
	return root != "" && root == s.lineage(ctx, b)
}

// Reports whether session id ended via compression or an explicit boundary
func (s search) leftContext(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	reason := s.session(ctx, id).GetEndReason()
	return reason == sessions.EndCompression || sessions.Boundary(reason)
}

// Looks up message id and its session, returning nil if missing or in another profile
func (s search) locate(ctx context.Context, id int64) (string, *sessionsv1.Message) {
	session, message, err := s.store.Locate(ctx, id)
	if err != nil || s.session(ctx, session).GetId() == "" {
		return "", nil
	}
	return session, message
}

// Formats timestamp t in the profile's timezone
func (s search) when(t *timestamppb.Timestamp) string {
	if t == nil {
		return "unknown"
	}
	return t.AsTime().In(s.zone).Format(Layout)
}

type meta struct {
	When   string  `json:"when"`
	Source *string `json:"source"`
	Model  *string `json:"model"`
	Title  *string `json:"title"`
}

func optional(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

func (s search) metaOf(session *sessionsv1.Session) meta {
	return meta{When: s.when(session.GetCreated()), Source: optional(session.GetSource()), Model: optional(session.GetModel()),
		Title: optional(session.GetTitle())}
}

type call struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Serialized message entry in tool output
type shaped struct {
	ID         int64    `json:"id"`
	Role       string   `json:"role"`
	Content    string   `json:"content"`
	Timestamp  float64  `json:"timestamp"`
	ToolName   string   `json:"tool_name,omitempty"`
	ToolCalls  []call   `json:"tool_calls,omitempty"`
	ToolCallID string   `json:"tool_call_id,omitempty"`
	DataUse    []string `json:"data_use,omitempty"`
	Anchor     bool     `json:"anchor,omitempty"`
	Truncated  bool     `json:"content_truncated,omitempty"`
	Original   int      `json:"original_content_chars,omitempty"`
	// Data-use labels propagated to call.DataUse
	use []string
}

// derived shapes rows a discovery query surfaced.
var derived = shaping{derived: true}

// Caps on tool-call arguments in shaped rows: every row but the anchor, and the anchor of a discovery or in-session search result.
const argsPreview, anchorArgs = 200, 2000

// Scroll neighbour caps: tool output is most of a window and rarely the answer, while user and assistant text keeps the answer.
const scrollTool, scrollText = 1500, 8000

// Placeholder for an inline base64 data URL, which is opaque to redaction and never useful in recall output.
const dataPlaceholder = "[inline data omitted]"

// Matches a stored value that is an inline base64 data URL, compiled on first use.
var dataURL = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^data:[^\s,]*;base64,`) })

// shaping selects how a stored row is shaped: derived rows (surfaced by a discovery query rather than an explicit read) resurface
// across sessions, so their text and tool-call arguments are strictly redacted; whole keeps the anchor's arguments uncut (scroll).
type shaping struct {
	derived, whole bool
}

// derive strictly redacts text derived from stored conversation data, whatever the profile's redaction setting, and replaces an
// inline data URL outright.
func (s search) derive(text string) string {
	if dataURL().MatchString(text) {
		return dataPlaceholder
	}
	return redact.Text(s.profile, text, redact.Mode{Force: true, URLs: true})
}

// shape converts a stored message to output format, truncating content to limit if positive and cutting tool-call arguments after
// redaction, so a cut never splits a secret the redactor would have matched.
func (s search) shape(m *sessionsv1.Message, anchor int64, limit int, how shaping) shaped {
	content := m.GetText()
	if strings.Contains(content, "\x1b") {
		content = safetext.StripANSI(content)
	}
	if how.derived {
		content = s.derive(content)
	}
	isAnchor := anchor != 0 && m.GetId() == anchor
	out := shaped{ID: m.GetId(), Role: export.Role(m), Content: content, ToolName: m.GetToolName(), ToolCallID: m.GetToolCallId(),
		Anchor: isAnchor, use: m.GetDataUse(), DataUse: slices.DeleteFunc(slices.Clone(m.GetDataUse()), func(use string) bool { return use == "" })}
	if t := m.GetTime(); t != nil {
		out.Timestamp = float64(t.AsTime().UnixNano()) / 1e9
	}
	most := argsPreview
	switch {
	case isAnchor && how.whole:
		most = 0
	case isAnchor:
		most = anchorArgs
	}
	for _, c := range m.GetToolCalls() {
		entry := call{ID: c.GetId(), Type: "function"}
		arguments := c.GetArguments()
		if how.derived {
			arguments = s.derive(arguments)
		}
		if most > 0 && utf8.RuneCountInString(arguments) > most {
			arguments = string([]rune(arguments)[:most]) + "..."
		}
		entry.Function.Name, entry.Function.Arguments = c.GetName(), arguments
		out.ToolCalls = append(out.ToolCalls, entry)
	}
	if limit > 0 {
		if fitted := strs.Fit(content, limit+1, "..."); fitted != content {
			out.Content, out.Truncated, out.Original = fitted, true, utf8.RuneCountInString(content)
		}
	}
	return out
}

func (s search) shapeAll(messages []*sessionsv1.Message, anchor int64, limit int, how shaping) []shaped {
	out := make([]shaped, 0, len(messages))
	for _, m := range messages {
		out = append(out, s.shape(m, anchor, limit, how))
	}
	return out
}

// Snippet window around the first highlighted term: characters kept before and after it.
const snippetBefore, snippetAfter = 100, 200

// Matches an FTS highlight in a snippet, compiled on first use.
var snippetMark = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?s)>>>(.*?)<<<`) })

// snippet rebuilds a hit snippet from the strictly redacted anchor message. FTS snippet text cannot be redacted after the fact, since
// a highlight inside a token or the crop breaks the secret patterns, so the FTS row only contributes its highlighted terms and the text
// comes from the redacted anchor body or tool-call arguments, windowed and highlighted again.
func (s search) snippet(fts string, anchor *sessionsv1.Message) string {
	if anchor == nil {
		return ""
	}
	var terms []string
	for _, match := range snippetMark().FindAllStringSubmatch(fts, -1) {
		if term := match[1]; strings.TrimSpace(term) != "" && !slices.Contains(terms, term) {
			terms = append(terms, term)
		}
	}
	sources := []string{s.derive(anchor.GetText())}
	if calls := anchor.GetToolCalls(); len(calls) > 0 {
		var listed []call
		for _, c := range calls {
			entry := call{ID: c.GetId(), Type: "function"}
			entry.Function.Name, entry.Function.Arguments = c.GetName(), s.derive(c.GetArguments())
			listed = append(listed, entry)
		}
		sources = append(sources, tools.JSON(listed))
	}
	probes := terms
	if len(probes) == 0 {
		probes = []string{strs.Head(strings.Trim(strings.TrimSpace(fts), ". "), 20)}
	}
	text, at := []rune(sources[0]), -1
	for _, candidate := range sources {
		runes := []rune(candidate)
		lowered := []rune(strings.ToLower(candidate))
		for _, probe := range probes {
			if probe == "" || len(lowered) != len(runes) {
				continue
			}
			if i := runeIndex(lowered, []rune(strings.ToLower(probe))); i >= 0 && (at < 0 || i < at) {
				at = i
			}
		}
		if at >= 0 {
			text = runes
			break
		}
	}
	start := 0
	if at >= 0 {
		start = max(0, at-snippetBefore)
	}
	end := min(len(text), max(at, 0)+snippetAfter)
	window := string(text[start:end])
	if len(terms) > 0 {
		sorted := slices.Clone(terms)
		slices.SortStableFunc(sorted, func(a, b string) int { return len(b) - len(a) })
		quoted := make([]string, len(sorted))
		for i, term := range sorted {
			quoted[i] = regexp.QuoteMeta(term)
		}
		window = regexp.MustCompile(`(?i)`+strings.Join(quoted, "|")).ReplaceAllString(window, ">>>$0<<<")
	}
	if start > 0 {
		window = "..." + window
	}
	if end < len(text) {
		window += "..."
	}
	return window
}

// runeIndex returns the rune offset of needle in haystack, or -1.
func runeIndex(haystack, needle []rune) int {
	if len(needle) == 0 {
		return -1
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

// Longest browse preview the store returns before it appends "...".
const previewChars = 200

// preview strictly redacts a browse preview, first dropping the word the store's crop cut, since a fixed-length key cut short no
// longer matches its pattern.
func (s search) preview(text string) string {
	if utf8.RuneCountInString(text) == previewChars+3 && strings.HasSuffix(text, "...") {
		trimmed := strings.TrimSuffix(text, "...")
		if at := strings.LastIndexFunc(trimmed, unicode.IsSpace); at >= 0 {
			trimmed = trimmed[:at+1]
		} else {
			trimmed = ""
		}
		text = trimmed + "..."
	}
	return redact.Text(s.profile, text, redact.Mode{Force: true, URLs: true})
}

// Records data-use labels from all included message slices
func (s search) record(rows ...[]shaped) {
	for _, list := range rows {
		for _, row := range list {
			s.mark(row.use)
		}
	}
}

// Adds non-empty data-use labels to s.used
func (s search) mark(uses []string) {
	for _, use := range uses {
		if use != "" {
			s.used[use] = true
		}
	}
}

// Formats an @session: link for session id
func (s search) link(id string) string {
	return "@session:" + s.profile + "/" + id
}

// Single session entry in discovery output
type found struct {
	SessionID      string   `json:"session_id"`
	When           string   `json:"when"`
	Source         string   `json:"source"`
	Model          string   `json:"model"`
	Title          *string  `json:"title"`
	MatchedRole    string   `json:"matched_role"`
	MatchMessageID int64    `json:"match_message_id"`
	Snippet        string   `json:"snippet"`
	BookendStart   []shaped `json:"bookend_start"`
	Messages       []shaped `json:"messages"`
	BookendEnd     []shaped `json:"bookend_end"`
	MessagesBefore int      `json:"messages_before"`
	MessagesAfter  int      `json:"messages_after"`
	Detail         string   `json:"detail"`
	Parent         string   `json:"parent_session_id,omitempty"`
	Link           string   `json:"link"`
	// Lineage root ID used to deduplicate discovery results
	root string
	// Data-use labels from the matched row when only its snippet is included
	use []string
}

type rebuild struct {
	Percent int32  `json:"percent"`
	Note    string `json:"note"`
}

// Summarizes active-lineage matches omitted from discovery results
type hiddenLineage struct {
	Count    int             `json:"count"`
	Sessions []hiddenSession `json:"sessions"`
	Note     string          `json:"note"`
}

type hiddenSession struct {
	ID           string  `json:"session_id"`
	EndReason    *string `json:"end_reason"`
	LastActivity string  `json:"last_activity"`
}

type discovery struct {
	Success     bool           `json:"success"`
	Mode        string         `json:"mode"`
	Query       string         `json:"query"`
	Detail      string         `json:"detail"`
	Results     []*found       `json:"results"`
	Count       int            `json:"count"`
	SessionID   string         `json:"session_id,omitempty"`
	Message     string         `json:"message,omitempty"`
	RelaxedFrom string         `json:"relaxed_from,omitempty"`
	Searched    *int           `json:"sessions_searched,omitempty"`
	Hidden      *hiddenLineage `json:"hidden_same_lineage,omitempty"`
	LinkHint    string         `json:"link_hint,omitempty"`
	Rebuild     *rebuild       `json:"index_rebuild,omitempty"`
}

// Serializes a discovery response and attaches index rebuild progress if active
func (s search) discovered(ctx context.Context, d discovery) string {
	d.Success, d.Mode, d.Count = true, "discover", len(d.Results)
	if d.Results == nil {
		d.Results = []*found{}
	}
	for _, result := range d.Results {
		s.record(result.BookendStart, result.Messages, result.BookendEnd)
		s.mark(result.use)
	}
	// Include only completion percentage because message counts span all profiles
	if indexing, err := s.store.Indexing(ctx); err == nil && indexing != nil {
		d.Rebuild = &rebuild{Percent: indexing.GetPercent(), Note: fmt.Sprintf("The search index is rebuilding in the background, %d%% done. Results "+
			"from older messages may be incomplete until it finishes.", indexing.GetPercent())}
	}
	return tools.JSON(d)
}

// Queries user/assistant messages via FTS and tool messages via scan, then merges results
func (s search) searchRows(ctx context.Context, query string, roles []string, limit int, order string, after, before *time.Time,
	narrow func(r *sessionsv1.SearchRequest)) ([]*sessionsv1.Hit, error) {
	if len(roles) == 0 {
		roles = []string{"user", "assistant"}
	}
	var talk, tool []string
	for _, role := range roles {
		if role == "tool" {
			tool = append(tool, role)
		} else {
			talk = append(talk, role)
		}
	}
	var legs [][]*sessionsv1.Hit
	for _, group := range [][]string{talk, tool} {
		if len(group) == 0 {
			continue
		}
		request := &sessionsv1.SearchRequest{Query: query, Roles: group, Limit: int32(limit), Sort: order, Profile: s.profile, Fields: discoverFields}
		if after != nil {
			request.After = timestamppb.New(*after)
		}
		if before != nil {
			request.Before = timestamppb.New(*before)
		}
		narrow(request)
		hits, err := s.store.Search(ctx, request)
		if err != nil {
			return nil, err
		}
		legs = append(legs, hits)
	}
	return mergeLegs(legs, order, limit), nil
}

// Merges hits across role groups by timestamp or interleaved relevance up to limit
func mergeLegs(legs [][]*sessionsv1.Hit, order string, limit int) []*sessionsv1.Hit {
	if len(legs) == 1 {
		return legs[0][:min(len(legs[0]), limit)]
	}
	var out []*sessionsv1.Hit
	if order == "" {
		for i := 0; i < max(len(legs[0]), len(legs[1])); i++ {
			for _, leg := range legs {
				if i < len(leg) {
					out = append(out, leg[i])
				}
			}
		}
		return out[:min(len(out), limit)]
	}
	first, second := legs[0], legs[1]
	for len(first) > 0 || len(second) > 0 {
		if len(second) == 0 || len(first) > 0 && !ahead(second[0], first[0], order) {
			out, first = append(out, first[0]), first[1:]
		} else {
			out, second = append(out, second[0]), second[1:]
		}
	}
	return out[:min(len(out), limit)]
}

// Reports whether hit a sorts before hit b by timestamp and ID
func ahead(a, b *sessionsv1.Hit, order string) bool {
	at, bt := unix(a.GetTime()), unix(b.GetTime())
	if at == bt {
		at, bt = float64(a.GetId()), float64(b.GetId())
	}
	if order == "newest" {
		return at > bt
	}
	return at < bt
}

// Reports whether m is a text-free assistant turn that only invoked search lookups
func echo(m *sessionsv1.Message) bool {
	if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || strings.TrimSpace(m.GetText()) != "" || len(m.GetToolCalls()) == 0 {
		return false
	}
	return !slices.ContainsFunc(m.GetToolCalls(), func(c *sessionsv1.ToolCall) bool { return !lookup(c.GetName(), c.GetArguments()) })
}

// Reports whether a tool call only performs session or tool lookups
func lookup(name, arguments string) bool {
	switch name {
	case Name, tools.SearchTool:
		return true
	case tools.CallTool:
		calls, refusal := toolsearch.Calls(arguments)
		return refusal == "" && len(calls) > 0 && !slices.ContainsFunc(calls, func(c toolsearch.Call) bool {
			return c.Name != Name && c.Name != tools.SearchTool
		})
	}
	return false
}

// Reports whether a search hit comes from compacted or superseded history
func compactedHit(hit *sessionsv1.Hit, located *sessionsv1.Message) bool {
	return located.GetCompacted() || hit.GetSuperseded()
}

// Returns a discovery entry if query matches a searchable session title
func (s search) titleMatch(ctx context.Context, query, currentRoot string) *found {
	title := strings.Trim(strings.TrimSpace(query), "`'\"")
	if title == "" {
		return nil
	}
	session, err := s.store.Titled(ctx, s.profile, title)
	if err != nil || session.GetId() == "" {
		return nil
	}
	id := session.GetId()
	root := s.lineage(ctx, id)
	if currentRoot != "" && root == currentRoot && !s.leftContext(ctx, id) {
		return nil
	}
	described := s.session(ctx, root)
	if described.GetId() == "" {
		described = s.session(ctx, id)
	}
	if slices.Contains(surface.Inner(), described.GetSource()) {
		return nil
	}
	messages, err := s.store.Messages(ctx, id, sessions.Model)
	if err != nil {
		messages = nil
	}
	var anchor int64
	var window sessions.Window
	if len(messages) > 0 {
		anchor = messages[0].GetId()
		if window, err = s.store.Around(ctx, id, anchor, 5, 3, roles); err != nil {
			window = sessions.Window{}
		}
	}
	or := func(view []*sessionsv1.Message, fallback []*sessionsv1.Message) []*sessionsv1.Message {
		if len(view) > 0 {
			return view
		}
		return fallback
	}
	after := window.After
	if len(window.Messages) == 0 {
		after = max(len(messages)-5, 0)
	}
	shown := s.derive(cmp.Or(described.GetTitle(), title))
	result := &found{SessionID: id, When: s.when(described.GetCreated()), Source: cmp.Or(described.GetSource(), "unknown"),
		Model: cmp.Or(described.GetModel(), "unknown"), Title: &shown, MatchedRole: "session_title", MatchMessageID: anchor,
		Snippet: "Session title matched: " + shown, BookendStart: s.shapeAll(or(window.Start, messages[:min(3, len(messages))]), 0, 1200, derived),
		Messages:   s.shapeAll(or(window.Messages, messages[:min(5, len(messages))]), anchor, 4000, derived),
		BookendEnd: s.shapeAll(or(window.End, messages[max(0, len(messages)-3):]), 0, 1200, derived), MessagesBefore: window.Before, MessagesAfter: after,
		Detail: "full", root: root}
	if root != "" && root != id {
		result.Parent = root
	}
	return result
}

// Shapes bookend messages while omitting compaction summaries
func (s search) bookends(messages []*sessionsv1.Message) []shaped {
	out := []shaped{}
	for _, m := range messages {
		if !sessions.IsSummary(m.GetText()) {
			out = append(out, s.shape(m, 0, 1200, derived))
		}
	}
	return out
}

// Hydrates a discovery hit with surrounding context or the anchor message alone
func (s search) hydrate(ctx context.Context, root string, hit *sessionsv1.Hit, detail string) *found {
	id := cmp.Or(hit.GetSessionId(), root)
	window, err := s.store.Around(ctx, id, hit.GetId(), 5, 3, roles)
	if err != nil {
		return nil
	}
	described, full := s.session(ctx, root), detail == "full"
	messages, start, end := []shaped{}, []shaped{}, []shaped{}
	for _, m := range window.Messages {
		if full || m.GetId() == hit.GetId() {
			messages = append(messages, s.shape(m, hit.GetId(), 4000, derived))
		}
	}
	if full {
		start, end = s.bookends(window.Start), s.bookends(window.End)
	}
	started := described.GetCreated()
	if started == nil {
		started = hit.GetSessionStarted()
	}
	var anchor *sessionsv1.Message
	for _, m := range window.Messages {
		if m.GetId() == hit.GetId() {
			anchor = m
		}
	}
	if anchor == nil {
		_, anchor = s.locate(ctx, hit.GetId())
	}
	result := &found{SessionID: id, When: s.when(started), Source: cmp.Or(described.GetSource(), cmp.Or(hit.GetSource(), "unknown")),
		Model: cmp.Or(described.GetModel(), cmp.Or(hit.GetModel(), "unknown")), Title: s.derivedTitle(described.GetTitle()),
		MatchedRole: export.Role(&sessionsv1.Message{Role: hit.GetRole()}), MatchMessageID: hit.GetId(), Snippet: s.snippet(hit.GetSnippet(), anchor),
		BookendStart: start, Messages: messages, BookendEnd: end, MessagesBefore: window.Before, MessagesAfter: window.After, Detail: detail, root: root}
	if root != "" && root != id {
		result.Parent = root
	}
	if !slices.ContainsFunc(messages, func(m shaped) bool { return m.ID == hit.GetId() }) {
		result.use = anchor.GetDataUse()
	}
	return result
}

// Searches across past sessions, deduplicating by lineage and retrying with OR if needed
func (s search) discover(ctx context.Context, query string, roleFilter []string, limit int, order, detail string, after, before *time.Time,
	exclude []string, relaxedFrom string) string {
	currentRoot := ""
	if s.current != "" {
		currentRoot = s.lineage(ctx, s.current)
	}
	excludedRoots := map[string]bool{}
	for _, id := range exclude {
		excludedRoots[id] = true
		excludedRoots[cmp.Or(s.lineage(ctx, id), id)] = true
	}
	title := s.titleMatch(ctx, query, currentRoot)
	if title != nil {
		described := s.session(ctx, title.root)
		if described.GetId() == "" {
			described = s.session(ctx, title.SessionID)
		}
		if excludedRoots[title.SessionID] || excludedRoots[title.root] || !within(described.GetCreated(), after, before) {
			title = nil
		}
	}
	hits, err := s.searchRows(ctx, query, roleFilter, scanLimit, order, after, before, func(r *sessionsv1.SearchRequest) {
		r.ExcludeSources = surface.Inner()
	})
	if err != nil {
		return failure("The search failed: "+err.Error(), "")
	}
	slices.SortStableFunc(hits, func(a, b *sessionsv1.Hit) int {
		da, db := surface.IsScheduled(a.GetSource()), surface.IsScheduled(b.GetSource())
		switch {
		case !da && db:
			return -1
		case da && !db:
			return 1
		}
		return 0
	})
	if len(hits) == 0 && title == nil {
		return s.discovered(ctx, discovery{Query: query, Detail: detail, Message: noMatches, RelaxedFrom: relaxedFrom})
	}
	type match struct {
		hit       *sessionsv1.Hit
		titleOnly bool
	}
	var ranked []string
	seen := map[string]match{}
	var results []*found
	if title != nil {
		results = append(results, title)
		if title.root != "" {
			ranked = append(ranked, title.root)
			seen[title.root] = match{titleOnly: true}
		}
	}
	var hidden *hiddenLineage
	for _, hit := range hits {
		if len(seen) >= limit {
			break
		}
		id := hit.GetSessionId()
		root := s.lineage(ctx, id)
		if excludedRoots[id] || excludedRoots[root] {
			continue
		}
		_, located := s.locate(ctx, hit.GetId())
		compacted := compactedHit(hit, located)
		if currentRoot != "" && root == currentRoot && !(s.leftContext(ctx, id) || compacted) {
			// Surface unended ancestor matches as hidden_same_lineage so the model knows prior sessions exist
			if id != s.current && !echo(located) {
				hidden = s.hide(ctx, hidden, id)
			}
			continue
		}
		if s.current != "" && id == s.current && !compacted {
			continue
		}
		if _, dup := seen[root]; !dup {
			if echo(located) {
				continue
			}
			ranked = append(ranked, root)
			seen[root] = match{hit: hit}
		}
	}
	if len(seen) == 0 && title == nil && hidden == nil && relaxedFrom == "" {
		// Only relax AND queries once
		if loose, ok := sessions.AnyTerm(query); ok {
			return s.discover(ctx, loose, roleFilter, limit, order, detail, after, before, exclude, query)
		}
	}
	for _, root := range ranked {
		entry := seen[root]
		if entry.titleOnly {
			continue
		}
		depth := "compact"
		if detail == "full" || len(results) == 0 {
			depth = "full"
		}
		if result := s.hydrate(ctx, root, entry.hit, depth); result != nil {
			results = append(results, result)
		}
	}
	for _, result := range results {
		result.Link = s.link(result.SessionID)
	}
	searched := len(seen)
	d := discovery{Query: query, Detail: detail, Results: results, Searched: &searched, Hidden: hidden, LinkHint: linkHint}
	if relaxedFrom != "" {
		d.RelaxedFrom, d.Message = relaxedFrom, relaxedNote
	}
	if hidden != nil {
		hidden.Note = fmt.Sprintf("%s in %s of this conversation were omitted because those sessions are still marked active (for example, after an ungraceful exit). Pass session_id alone to read one: session_search(session_id=...).",
			strs.Count(hidden.Count, "matching message"), strs.Count(len(hidden.Sessions), "earlier session"))
	}
	return s.discovered(ctx, d)
}

// Records an omitted match from an unended session in the current lineage
func (s search) hide(ctx context.Context, hidden *hiddenLineage, id string) *hiddenLineage {
	if hidden == nil {
		hidden = &hiddenLineage{Sessions: []hiddenSession{}}
	}
	hidden.Count++
	if !slices.ContainsFunc(hidden.Sessions, func(h hiddenSession) bool { return h.ID == id }) {
		session := s.session(ctx, id)
		last := "unknown"
		if stamp := cmpTime(session.GetUpdated(), session.GetCreated()); stamp != nil {
			last = s.when(stamp)
		}
		hidden.Sessions = append(hidden.Sessions, hiddenSession{ID: id, EndReason: optional(session.GetEndReason()), LastActivity: last})
	}
	return hidden
}

// Reports whether a hit belongs to the caller's active, uncompacted context
func (s search) inLiveContext(ctx context.Context, hit *sessionsv1.Hit, located *sessionsv1.Message, owner string) bool {
	if !s.sameLineage(ctx, owner, s.current) || compactedHit(hit, located) {
		return false
	}
	return located.GetRemoved() || !s.leftContext(ctx, owner)
}

// Returns all session IDs in id's compression lineage from oldest to newest
func (s search) compressionLineage(ctx context.Context, id string) []string {
	before, err := s.store.ResumeLineage(ctx, id)
	if err != nil || len(before) == 0 {
		before = []string{id}
	}
	after, err := s.store.Chain(ctx, id)
	if err != nil {
		return before
	}
	out := slices.Clone(before)
	for _, next := range after {
		if !slices.Contains(out, next) {
			out = append(out, next)
		}
	}
	return out
}

// Searches within a session's compression lineage, prioritizing compacted rows in the active session
func (s search) searchSession(ctx context.Context, id, query string, roleFilter []string, limit int, order, detail string, after,
	before *time.Time) string {
	if s.session(ctx, id).GetId() == "" {
		return failure("This profile has no such session.", "session_id not found in this profile: "+id)
	}
	scope := s.compressionLineage(ctx, id)
	own := ""
	if s.current != "" && slices.Contains(scope, s.current) {
		own = s.current
	}
	// Restrict search to rows compacted out of sid's live transcript
	leftOf := func(sid string) func(r *sessionsv1.SearchRequest) {
		return func(r *sessionsv1.SearchRequest) { r.CompactedIn = sid }
	}
	var hits []*sessionsv1.Hit
	if own != "" {
		var err error
		if hits, err = s.searchRows(ctx, query, roleFilter, limit, order, after, before, leftOf(own)); err != nil {
			return failure("The search failed: "+err.Error(), "")
		}
	}
	others := slices.DeleteFunc(slices.Clone(scope), func(sid string) bool { return sid == own })
	var raw []*sessionsv1.Hit
	if len(others) > 0 && len(hits) < limit {
		var err error
		raw, err = s.searchRows(ctx, query, roleFilter, scanLimit, order, after, before, func(r *sessionsv1.SearchRequest) {
			r.Sessions = &sessionsv1.SessionScope{Ids: others}
		})
		if err != nil {
			return failure("The search failed: "+err.Error(), "")
		}
		seen := map[int64]bool{}
		for _, hit := range append(slices.Clone(hits), raw...) {
			seen[hit.GetId()] = true
		}
		for _, sid := range others {
			// Ignore compacted-row search failures on individual ancestor sessions
			left, err := s.searchRows(ctx, query, roleFilter, limit, order, after, before, leftOf(sid))
			if err != nil {
				continue
			}
			for _, hit := range left {
				if !seen[hit.GetId()] {
					seen[hit.GetId()] = true
					raw = append(raw, hit)
				}
			}
		}
		// Re-sort combined hits by time before applying limit
		if order != "" {
			slices.SortStableFunc(raw, func(a, b *sessionsv1.Hit) int {
				switch {
				case ahead(a, b, order):
					return -1
				case ahead(b, a, order):
					return 1
				}
				return 0
			})
		}
	}
	skipped := 0
	for _, hit := range raw {
		if len(hits) >= limit {
			break
		}
		if s.current != "" {
			owner, located := s.locate(ctx, hit.GetId())
			if s.inLiveContext(ctx, hit, located, cmp.Or(owner, hit.GetSessionId())) {
				skipped++
				continue
			}
		}
		hits = append(hits, hit)
	}
	results := []*found{}
	for i, hit := range hits {
		depth := "compact"
		if detail == "full" || i == 0 {
			depth = "full"
		}
		if result := s.hydrate(ctx, scope[0], hit, depth); result != nil {
			result.Link = s.link(result.SessionID)
			results = append(results, result)
		}
	}
	d := discovery{Query: query, Detail: detail, Results: results, SessionID: id, LinkHint: sessionHint}
	switch {
	case len(results) > 0:
	case skipped > 0:
		d.Message = liveMatchesOnly
	default:
		d.Message = noSessionMatches
	}
	return s.discovered(ctx, d)
}

type read struct {
	Success  bool     `json:"success"`
	Mode     string   `json:"mode"`
	ID       string   `json:"session_id"`
	Link     string   `json:"link"`
	Meta     meta     `json:"session_meta"`
	Count    int      `json:"message_count"`
	Cut      bool     `json:"truncated"`
	Messages []shaped `json:"messages"`
	Message  string   `json:"message,omitempty"`
}

// Reads a session transcript, truncating long sessions to head and tail bookends
func (s search) read(ctx context.Context, id string) (string, bool) {
	session := s.session(ctx, id)
	if session.GetId() == "" {
		hint := "session_id not found in this profile: " + id
		if !s.confined {
			hint += ". If it belongs to another profile, pass profile=<name> (or the @session:<profile>/<id> link)."
		}
		return failure("This profile has no such session.", hint), false
	}
	messages, err := s.store.Messages(ctx, id, sessions.Model)
	if err != nil {
		return failure("The session could not be read: "+err.Error(), ""), true
	}
	all := s.shapeAll(messages, 0, readChars, shaping{})
	total := len(all)
	out := read{Success: true, Mode: "read", ID: id, Link: s.link(id), Meta: s.metaOf(session), Count: total, Cut: total > ReadHead+ReadTail,
		Messages: all}
	if out.Cut {
		out.Messages = append(append([]shaped{}, all[:ReadHead]...), all[total-ReadTail:]...)
		out.Message = fmt.Sprintf("Session has %d messages, showing the first %d and the last %d. Pass around_message_id (any id above) to scroll "+
			"the middle.", total, ReadHead, ReadTail)
	}
	s.record(out.Messages)
	return tools.JSON(out), true
}

type recent struct {
	ID       string  `json:"session_id"`
	Link     string  `json:"link"`
	Title    *string `json:"title"`
	Source   string  `json:"source"`
	Started  float64 `json:"started_at"`
	Active   float64 `json:"last_active"`
	Messages int64   `json:"message_count"`
	Preview  string  `json:"preview"`
}

func unix(t *timestamppb.Timestamp) float64 {
	if t == nil {
		return 0
	}
	return float64(t.AsTime().UnixNano()) / 1e9
}

// Lists recent sessions, omitting the current session and its compression parent
func (s search) browse(ctx context.Context, limit int) string {
	listed, _, err := s.store.List(ctx, &sessionsv1.Filter{Limit: int32(limit + 15), ExcludeSources: surface.Inner(), Profile: s.profile})
	if err != nil {
		return failure("The recent sessions could not be listed: "+err.Error(), "")
	}
	hidden := map[string]bool{}
	if s.current != "" {
		hidden[s.current] = true
		if root, compressed := s.root(ctx, s.current); compressed && root != "" {
			hidden[root] = true
		}
	}
	results := []recent{}
	for _, session := range listed {
		if hidden[session.GetId()] {
			continue
		}
		if len(results) >= limit {
			break
		}
		results = append(results, recent{ID: session.GetId(), Link: s.link(session.GetId()), Title: s.derivedTitle(session.GetTitle()),
			Source: session.GetSource(), Started: unix(session.GetCreated()), Active: unix(cmpTime(session.GetUpdated(), session.GetCreated())),
			Messages: session.GetMessages(), Preview: s.preview(session.GetPreview())})
	}
	return tools.JSON(browsed{true, "browse", results, len(results), fmt.Sprintf("Showing %d most recent sessions. Pass a query= to search, or session_id+around_message_id "+
		"to scroll. %s", len(results), resumeHint)})
}

func cmpTime(a, b *timestamppb.Timestamp) *timestamppb.Timestamp {
	if a != nil {
		return a
	}
	return b
}

// browsed is the result of session_search with no query: the most recent sessions.
type browsed struct {
	Success bool     `json:"success"`
	Mode    string   `json:"mode"`
	Results []recent `json:"results"`
	Count   int      `json:"count"`
	Message string   `json:"message"`
}

// scrolled is the result of session_search with session_id and around_message_id: the messages around one message of a session.
type scrolled struct {
	Success  bool     `json:"success"`
	Mode     string   `json:"mode"`
	ID       string   `json:"session_id"`
	Anchor   int64    `json:"around_message_id"`
	Meta     meta     `json:"session_meta"`
	Window   int      `json:"window"`
	Messages []shaped `json:"messages"`
	Before   int      `json:"messages_before"`
	After    int      `json:"messages_after"`
	Hint     string   `json:"hint"`
	Warning  string   `json:"warning,omitempty"`
}

// nearest finds the message of session id closest after anchor (else its latest message) and the window around it. Message ids are
// global and increasing, so a guessed id between two of this session's ids still names a position: scroll there instead of failing
// and inviting another guess. The snapped message passes the same live-context guard as any anchor.
func (s search) nearest(ctx context.Context, id string, anchor int64, width int) (int64, sessions.Window, bool) {
	messages, err := s.store.Messages(ctx, id, sessions.All)
	if err != nil || len(messages) == 0 {
		return 0, sessions.Window{}, false
	}
	nearest := messages[len(messages)-1].GetId()
	for _, m := range messages {
		if m.GetId() > anchor {
			nearest = m.GetId()
			break
		}
	}
	if s.current != "" {
		owner, message := s.locate(ctx, nearest)
		if refusal, _ := s.refused(ctx, message, cmp.Or(owner, id)); refusal != "" {
			return 0, sessions.Window{}, false
		}
	}
	window, err := s.store.Around(ctx, id, nearest, width, 0, nil)
	if err != nil || len(window.Messages) == 0 {
		return 0, sessions.Window{}, false
	}
	return nearest, window, true
}

// derivedTitle returns a strictly redacted session title, or nil when the session has none.
func (s search) derivedTitle(title string) *string {
	if title == "" {
		return nil
	}
	return optional(s.derive(title))
}

// Rejects scroll anchors that were removed or remain in the caller's active context
func (s search) refused(ctx context.Context, message *sessionsv1.Message, owner string) (string, string) {
	switch {
	case message == nil || !s.sameLineage(ctx, owner, s.current) || message.GetCompacted():
		return "", ""
	case message.GetRemoved():
		return "That message was removed by an undo or rewind.", "scroll rejected: anchor was removed in the current session lineage"
	case !s.leftContext(ctx, owner):
		return "That message is part of this conversation already.", "scroll rejected: anchor lives in the current session lineage " +
			"(already in your active context)"
	}
	return "", ""
}

// Returns a message window centered on anchor within session id
func (s search) scroll(ctx context.Context, id string, raw any, size any) string {
	anchor, ok := integer(raw)
	if _, isBool := raw.(bool); !ok || isBool {
		return failure("Missing target message ID for scroll.", "scroll requires integer around_message_id")
	}
	width := clamp(size, 5, 1, 20)
	owner, message := s.locate(ctx, anchor)
	if s.current != "" {
		if refusal, hint := s.refused(ctx, message, cmp.Or(owner, id)); refusal != "" {
			return failure(refusal, hint)
		}
	}
	session := s.session(ctx, id)
	if session.GetId() == "" {
		return failure("This profile has no such session.", "session_id not found: "+id)
	}
	window, err := s.store.Around(ctx, id, anchor, width, 0, nil)
	if err != nil {
		return failure("The messages could not be read: "+err.Error(), "")
	}
	warning := ""
	if len(window.Messages) == 0 && owner != "" && owner != id && s.sameLineage(ctx, id, owner) {
		if moved, err := s.store.Around(ctx, owner, anchor, width, 0, nil); err == nil && len(moved.Messages) > 0 {
			warning = fmt.Sprintf("around_message_id %d lives in %s, which shares a lineage with %s, so the window shown comes from %s.", anchor, owner, id,
				owner)
			window, id = moved, owner
			if described := s.session(ctx, owner); described.GetId() != "" {
				session = described
			}
		}
	}
	if len(window.Messages) == 0 {
		if nearest, snapped, ok := s.nearest(ctx, id, anchor, width); ok {
			warning = fmt.Sprintf("around_message_id %d is not in %s, so the window is centered on its nearest message, %d.", anchor, id, nearest)
			anchor, window = nearest, snapped
		}
	}
	if len(window.Messages) == 0 {
		return failure("That message is not in the session.", fmt.Sprintf("around_message_id %d not in session_id %s", anchor, id))
	}
	messages := make([]shaped, 0, len(window.Messages))
	for _, m := range window.Messages {
		limit := scrollText
		switch {
		case m.GetId() == anchor:
			limit = 0
		case m.GetRole() == sessionsv1.Role_ROLE_TOOL:
			limit = scrollTool
		}
		messages = append(messages, s.shape(m, anchor, limit, shaping{whole: true}))
	}
	s.record(messages)
	return tools.JSON(scrolled{Success: true, Mode: "scroll", ID: id, Anchor: anchor, Meta: s.metaOf(session), Window: width,
		Messages: messages, Before: window.Before, After: window.After, Hint: scrollHint, Warning: warning})
}
