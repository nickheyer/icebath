package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

const (
	Name    = "session_search"
	toolset = "session_search"
	// Characters of a message a read shows
	readChars = 2000
	// Session ids a discovery may be told to leave out
	excludeCap = 20
	// Matches a discovery reads before folding them into sessions
	scanLimit = 300
	// Messages a read shows from the start and the end of a long session
	ReadHead, ReadTail = 20, 10
	// Layout of when a session started, in the zone of its profile and with that zone's offset, so a reader in another zone places it
	Layout = "January 02, 2006 at 03:04 PM (UTC-07:00)"
)

var (
	// Sources whose sessions are never searched or listed: integrations, delegated runs and board workers
	hiddenSources = []string{"kanban", "subagent", "tool"}
	// Sources searched but ranked below sessions a person had
	demotedSources = map[string]bool{"cron": true}
	roles          = []sessionsv1.Role{sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT}
)

const (
	noMatches = "No matching sessions found. FTS5 ANDs all terms by default. Broaden with OR (`alpha OR beta`), exact-match with quoted " +
		"phrases, exclude with NOT, or prefix-match with `deploy*`."
	linkHint = "When referring the user to a session, write its `link` value verbatim inline mid-sentence, where it renders as a titled link. " +
		"Never write it as markdown, in backticks, on its own line, or next to the title, id or date. To read more around a compact result, " +
		"scroll: session_search(session_id=..., around_message_id=match_message_id)."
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

// discoverFields are the hit fields a search of this tool reads, named as sessions.HitFields names them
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
		Name:    Name,
		Toolset: toolset,
		Title:   "Session search",
		About:   "Search and read your past sessions",
		Group:   "Sessions",
		Icon:    tools.IconSearch,
		Subject: "query",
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
				"role_filter": tools.Property("string", "Optional. Comma-separated roles to include. Discovery defaults to 'user,assistant' (tool output is "+
					"usually noise). Pass 'user,assistant,tool' to include tool output (debugging tool behaviour) or 'tool' to search tool output only."),
			},
		),
		Check: func(*tools.Env) bool { _, err := r.store(); return err == nil },
		Lacks: func(*tools.Env) string {
			if _, err := r.store(); err != nil {
				return "The sessions can't be read. " + err.Error()
			}
			return ""
		},
		Handler:  r.handle,
		Effect:   tools.ReadOnly,
		Parallel: true,
		Search:   tools.Rare,
		// A look at the agent's own past sessions
		Housekeeping: true,
		// The messages of past sessions it returns are long text, so a cut keeps their start
		Preview: tools.Preview{Long: true},
	}}
}

func (r registrant) store() (sessions.Store, error) {
	return r.sessions.Of(r.config)
}

// One call: the store and profile it reads, the session it runs in, whose own lineage is left out of what it finds, and the zone the
// profile tells times in
type search struct {
	store   sessions.Store
	profile string
	current string
	zone    *time.Location
	// Data use limits of the stored rows the answer shows
	used map[string]bool
}

func (r registrant) handle(ctx context.Context, call *tools.Call) string {
	store, err := r.store()
	if err != nil {
		return failure("The session history can't be opened right now.", "Sessions will not be saved until this is fixed. The user can check "+
			"it with Check in /storage.")
	}
	// Only the sessions of the profile of the session the call runs in are searched and read, so no profile learns what another's hold
	cfg := call.Env.Config
	zone, err := cfg.Zone()
	if err != nil || zone == nil {
		zone = time.Local
	}
	s := search{store: store, profile: cfg.Profile(), current: call.SessionID, zone: zone, used: map[string]bool{}}
	answer := s.answer(ctx, call.Args)
	// Rows recalled from a past session bind the request that reads them as they bound the one that first brought their data in
	if len(s.used) > 0 {
		call.DataUse = slices.Sorted(maps.Keys(s.used))
	}
	return answer
}

// Answer of the shape the arguments pick
func (s search) answer(ctx context.Context, args map[string]any) string {
	id, foreign := s.bare(transport.Text(args["session_id"]))
	if foreign {
		return failure("That session belongs to another profile.", fmt.Sprintf("%s belongs to another profile, and a session can only read "+
			"sessions from its own profile, %s.", id, s.profile))
	}
	query := strings.TrimSpace(transport.Text(args["query"]))
	if id != "" {
		if anchor, present := args["around_message_id"]; present && anchor != nil {
			return s.scroll(ctx, id, anchor, argOr(args, "window", 5))
		}
		// A query with a session searches inside the session's lineage, and a session alone is read whole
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

// Id of a session a reference names, its id or its link, and whether the link names another profile than the one searched
func (s search) bare(ref string) (string, bool) {
	id := strings.TrimPrefix(strings.TrimSpace(ref), "@session:")
	named, rest, ok := strings.Cut(id, "/")
	if !ok || rest == "" {
		return id, false
	}
	canonical, err := profile.Normalize(named)
	return rest, err != nil || canonical != s.profile
}

func argOr(args map[string]any, key string, fallback any) any {
	if value, ok := args[key]; ok {
		return value
	}
	return fallback
}

// Whole number of an argument, false for one that is not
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

// Number of an argument held within bounds, the default for one that is no number
func clamp(value any, fallback, low, high int) int {
	n, ok := integer(value)
	if !ok {
		return fallback
	}
	return int(min(max(n, int64(low)), int64(high)))
}

// Sessions a discovery leaves out, by id or link, each once, at most twenty. A link to another profile's names none it could find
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
		if id, foreign := s.bare(transport.Text(item)); id != "" && !foreign && !slices.Contains(out, id) {
			out = append(out, id)
		}
		if len(out) >= excludeCap {
			break
		}
	}
	return out
}

// Start of sessions a discovery is bounded by, nil when empty: an ISO date or time read as UTC when it names no zone, or a number of days or
// a length back from now, one reaching past the earliest time the store holds coming to that time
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

// Whether a session started within the bounds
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

// Result the model reads when the call fails: why, in words the user reads too, and what the model alone needs to know of it
func failure(message, hint string) string {
	return tools.JSON(struct {
		Error   string `json:"error"`
		Hint    string `json:"hint,omitempty"`
		Success bool   `json:"success"`
	}{strs.Clip(message, 2000), hint, false})
}

// Session, empty when it is not there or belongs to another profile than the one searched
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

// First session of the session's lineage, through every parent of the profile searched, and whether a compression lies on the way; empty
// for a session the profile does not hold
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

// Whether a session's conversation left the agent's live context: compressed into a child, or ended on purpose
func (s search) leftContext(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	reason := s.session(ctx, id).GetEndReason()
	return reason == sessions.EndCompression || sessions.Boundary(reason)
}

// Message by id and its session, nil when there is none or its session is of another profile than the one searched
func (s search) locate(ctx context.Context, id int64) (string, *sessionsv1.Message) {
	session, message, err := s.store.Locate(ctx, id)
	if err != nil || s.session(ctx, session).GetId() == "" {
		return "", nil
	}
	return session, message
}

// When a session started, as a model reads it, in the zone of the profile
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

// Message as a result shows it
type shaped struct {
	ID         int64   `json:"id"`
	Role       string  `json:"role"`
	Content    string  `json:"content"`
	Timestamp  float64 `json:"timestamp"`
	ToolName   string  `json:"tool_name,omitempty"`
	ToolCalls  []call  `json:"tool_calls,omitempty"`
	ToolCallID string  `json:"tool_call_id,omitempty"`
	Anchor     bool    `json:"anchor,omitempty"`
	Truncated  bool    `json:"content_truncated,omitempty"`
	Original   int     `json:"original_content_chars,omitempty"`
	// Data use limits the stored row carries, which the answer's call carries and the model never reads
	use []string
}

// Message as a result shows it, the anchor marked and its text cut to the limit, none when zero
func shape(m *sessionsv1.Message, anchor int64, limit int) shaped {
	content := m.GetText()
	if strings.Contains(content, "\x1b") {
		content = term.StripANSI(content)
	}
	out := shaped{ID: m.GetId(), Role: export.Role(m), Content: content, ToolName: m.GetToolName(), ToolCallID: m.GetToolCallId(),
		Anchor: anchor != 0 && m.GetId() == anchor, use: m.GetDataUse()}
	if t := m.GetTime(); t != nil {
		out.Timestamp = float64(t.AsTime().UnixNano()) / 1e9
	}
	for _, c := range m.GetToolCalls() {
		entry := call{ID: c.GetId(), Type: "function"}
		entry.Function.Name, entry.Function.Arguments = c.GetName(), c.GetArguments()
		out.ToolCalls = append(out.ToolCalls, entry)
	}
	if limit > 0 {
		if fitted := strs.Fit(content, limit+1, "..."); fitted != content {
			out.Content, out.Truncated, out.Original = fitted, true, utf8.RuneCountInString(content)
		}
	}
	return out
}

func shapeAll(messages []*sessionsv1.Message, anchor int64, limit int) []shaped {
	out := make([]shaped, 0, len(messages))
	for _, m := range messages {
		out = append(out, shape(m, anchor, limit))
	}
	return out
}

// Notes the data use limits of the rows the answer shows
func (s search) record(rows ...[]shaped) {
	for _, list := range rows {
		for _, row := range list {
			s.mark(row.use)
		}
	}
}

// Notes the data use limits
func (s search) mark(uses []string) {
	for _, use := range uses {
		if use != "" {
			s.used[use] = true
		}
	}
}

// Session reference the agent writes, which the app shows as a titled link
func (s search) link(id string) string {
	return "@session:" + s.profile + "/" + id
}

// Session a discovery found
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
	// Lineage the session belongs to, which no other result repeats
	root string
	// Data use limits of the matched row when its words show only in the snippet
	use []string
}

type rebuild struct {
	Percent int32  `json:"percent"`
	Note    string `json:"note"`
}

// Sessions of the caller's own lineage whose matches a discovery left out, because the agent still takes them for its live context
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

// Discovery result, noting a rebuild of the search index under way so thin results are explained
func (s search) discovered(ctx context.Context, d discovery) string {
	d.Success, d.Mode, d.Count = true, "discover", len(d.Results)
	if d.Results == nil {
		d.Results = []*found{}
	}
	for _, result := range d.Results {
		s.record(result.BookendStart, result.Messages, result.BookendEnd)
		s.mark(result.use)
	}
	// The share done alone, as the counts of messages are of every profile's
	if indexing, err := s.store.Indexing(ctx); err == nil && indexing != nil {
		d.Rebuild = &rebuild{Percent: indexing.GetPercent(), Note: fmt.Sprintf("The search index is rebuilding in the background, %d%% done. Results "+
			"from older messages may be incomplete until it finishes.", indexing.GetPercent())}
	}
	return tools.JSON(d)
}

// searchRows runs the search every query shape runs: over the roles, user and assistant when none are given, at most limit hits, in the
// order asked for, with the hit fields a discovery reads, and narrowed as narrow sets. A tool role sends a search down the scan of the
// stored rows, so the conversation roles search the index apart from it, and the two answers merge: by time and id for a sort by time,
// and taking turns for relevance, which the two routes do not share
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

// mergeLegs merges the hits of the searches of the role groups, at most limit of them: by time and then id, newest first for newest and
// oldest first for oldest, and taking turns for relevance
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

// ahead reports whether hit a comes before hit b in the order by time and then id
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

// echo reports whether a stored assistant row holds no text and calls only lookups of past sessions or of tools, alone or bridged, so it
// holds the words of a query because an earlier agent searched for them, not because it did the work
func echo(m *sessionsv1.Message) bool {
	if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || strings.TrimSpace(m.GetText()) != "" || len(m.GetToolCalls()) == 0 {
		return false
	}
	return !slices.ContainsFunc(m.GetToolCalls(), func(c *sessionsv1.ToolCall) bool { return !lookup(c.GetName(), c.GetArguments()) })
}

// lookup reports whether a call is a lookup of past sessions or of tools, or a tool call bridge whose calls are all such lookups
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

// compactedHit reports whether a hit's row left the live context in a compaction: a row a compaction folded away, or an original a
// compaction cut down while its copy stays
func compactedHit(hit *sessionsv1.Hit, located *sessionsv1.Message) bool {
	return located.GetCompacted() || hit.GetSuperseded()
}

// Session whose title the query names, as the first result, nil when none does or it is in the session's own lineage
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
	if slices.Contains(hiddenSources, described.GetSource()) {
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
	shown := cmp.Or(described.GetTitle(), title)
	result := &found{SessionID: id, When: s.when(described.GetCreated()), Source: cmp.Or(described.GetSource(), "unknown"),
		Model: cmp.Or(described.GetModel(), "unknown"), Title: &shown, MatchedRole: "session_title", MatchMessageID: anchor,
		Snippet: "Session title matched: " + shown, BookendStart: shapeAll(or(window.Start, messages[:min(3, len(messages))]), 0, 1200),
		Messages:   shapeAll(or(window.Messages, messages[:min(5, len(messages))]), anchor, 4000),
		BookendEnd: shapeAll(or(window.End, messages[max(0, len(messages)-3):]), 0, 1200), MessagesBefore: window.Before, MessagesAfter: after,
		Detail: "full", root: root}
	if root != "" && root != id {
		result.Parent = root
	}
	return result
}

// Bookend messages of a window, summaries of compacted history left out
func bookends(messages []*sessionsv1.Message) []shaped {
	out := []shaped{}
	for _, m := range messages {
		if !sessions.IsSummary(m.GetText()) {
			out = append(out, shape(m, 0, 1200))
		}
	}
	return out
}

// Result of a match: the messages around it, all of them in full detail, only the match itself otherwise. nil when they can't be read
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
			messages = append(messages, shape(m, hit.GetId(), 4000))
		}
	}
	if full {
		start, end = bookends(window.Start), bookends(window.End)
	}
	started := described.GetCreated()
	if started == nil {
		started = hit.GetSessionStarted()
	}
	result := &found{SessionID: id, When: s.when(started), Source: cmp.Or(described.GetSource(), cmp.Or(hit.GetSource(), "unknown")),
		Model: cmp.Or(described.GetModel(), cmp.Or(hit.GetModel(), "unknown")), Title: optional(described.GetTitle()),
		MatchedRole: export.Role(&sessionsv1.Message{Role: hit.GetRole()}), MatchMessageID: hit.GetId(), Snippet: hit.GetSnippet(), BookendStart: start,
		Messages: messages, BookendEnd: end, MessagesBefore: window.Before, MessagesAfter: window.After, Detail: detail, root: root}
	if root != "" && root != id {
		result.Parent = root
	}
	if !slices.ContainsFunc(messages, func(m shaped) bool { return m.ID == hit.GetId() }) {
		_, anchor := s.locate(ctx, hit.GetId())
		result.use = anchor.GetDataUse()
	}
	return result
}

// Discovery: the sessions whose messages match, each lineage once, the best fully shown and the rest by their match unless full detail is
// asked. The rows of the caller's own lineage that its live context holds are left out, and so are rows that only searched, unless their
// session matched otherwise. When nothing is left, the query is tried once more with its words joined by OR, which relaxedFrom names on
// that try, because the asking session's own rows often hold the only match of every word. Rows of the lineage left out while their
// session did not end are named in the answer, since such a session may be one whose end was lost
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
		r.ExcludeSources = hiddenSources
	})
	if err != nil {
		return failure("The search failed: "+err.Error(), "")
	}
	slices.SortStableFunc(hits, func(a, b *sessionsv1.Hit) int {
		da, db := demotedSources[a.GetSource()], demotedSources[b.GetSource()]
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
			// A row of an earlier session of the lineage that never ended, such as one whose end was lost across a restart, is named in
			// the answer, so the agent does not conclude the conversation never happened. The caller's own rows are in its context already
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
		// The retry's query holds OR, so it is never loosened again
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
		hidden.Note = fmt.Sprintf("%s in %s of this conversation were left out, because they still count as your live context: those sessions "+
			"never ended. This can be a session whose end was lost. To read one anyway, pass only its session_id: session_search(session_id=...).",
			strs.Count(hidden.Count, "matching message"), strs.Count(len(hidden.Sessions), "earlier session"))
	}
	return s.discovered(ctx, d)
}

// hide counts one more row of an unended session of the caller's own lineage that a discovery left out, and names its session once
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

// inLiveContext reports whether a row the caller would be shown is still in its active context: a row of its own lineage that no
// compaction took out, while its session did not end or the row itself was taken back by an undo or a rewind, which never counts as
// history that left the context
func (s search) inLiveContext(ctx context.Context, hit *sessionsv1.Hit, located *sessionsv1.Message, owner string) bool {
	if !s.sameLineage(ctx, owner, s.current) || compactedHit(hit, located) {
		return false
	}
	return located.GetRemoved() || !s.leftContext(ctx, owner)
}

// compressionLineage lists the sessions of the session's compression lineage, oldest first: the sessions it continues, the session, and
// the sessions that continue it up to the tip. A lineage that can't be read is the session alone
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

// searchSession is the search inside the compression lineage of a session: one result for each matching message, each with the id to
// scroll around. Inside the calling session only the rows that left its live transcript match: rows a compaction folded away and the
// original of a tool result a compaction cut down, chosen by the store so live rows can't fill the page. Those lead, then the other
// sessions of the lineage under the live context rule of a scroll, with their own rows that left them, since the default visibility
// leaves a cut down original out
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
	// The rows that left the live transcript of a session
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
			// A session whose left rows can't be read adds none, and the others still do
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
		// The rows that left the other sessions join the order by time before the limit applies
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

// Read: the whole session, or its start and end with a pointer to scroll the middle
func (s search) read(ctx context.Context, id string) (string, bool) {
	session := s.session(ctx, id)
	if session.GetId() == "" {
		return failure("This profile has no such session.", "session_id not found in this profile: "+id), false
	}
	messages, err := s.store.Messages(ctx, id, sessions.Model)
	if err != nil {
		return failure("The session could not be read: "+err.Error(), ""), true
	}
	all := shapeAll(messages, 0, readChars)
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

// Browse: the most recent sessions, the session itself and the one it was compressed from left out
func (s search) browse(ctx context.Context, limit int) string {
	listed, _, err := s.store.List(ctx, &sessionsv1.Filter{Limit: int32(limit + 15), ExcludeSources: hiddenSources, Profile: s.profile})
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
		results = append(results, recent{ID: session.GetId(), Link: s.link(session.GetId()), Title: optional(session.GetTitle()),
			Source: session.GetSource(), Started: unix(session.GetCreated()), Active: unix(cmpTime(session.GetUpdated(), session.GetCreated())),
			Messages: session.GetMessages(), Preview: session.GetPreview()})
	}
	return tools.JSON(struct {
		Success bool     `json:"success"`
		Mode    string   `json:"mode"`
		Results []recent `json:"results"`
		Count   int      `json:"count"`
		Message string   `json:"message"`
	}{true, "browse", results, len(results), fmt.Sprintf("Showing %d most recent sessions. Pass a query= to search, or session_id+around_message_id "+
		"to scroll.", len(results))})
}

func cmpTime(a, b *timestamppb.Timestamp) *timestamppb.Timestamp {
	if a != nil {
		return a
	}
	return b
}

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

// Why a scroll anchor of the session's own lineage is refused, and what the model is told of it, empty when it is not: one taken back by
// an undo or a rewind, which nobody reads, and one still in its live context, which it already holds
func (s search) refused(ctx context.Context, message *sessionsv1.Message, owner string) (string, string) {
	switch {
	case message == nil || !s.sameLineage(ctx, owner, s.current) || message.GetCompacted():
		return "", ""
	case message.GetRemoved():
		return "That message was taken back by an undo or a rewind.", "scroll rejected: the anchor was taken back in the current session lineage"
	case !s.leftContext(ctx, owner):
		return "That message is part of this conversation already.", "scroll rejected: anchor lives in the current session lineage " +
			"(already in your active context)"
	}
	return "", ""
}

// Scroll: the messages around an anchor, no search and no bookends
func (s search) scroll(ctx context.Context, id string, raw any, size any) string {
	anchor, ok := integer(raw)
	if _, isBool := raw.(bool); !ok || isBool {
		return failure("The call did not say which message to read around.", "scroll requires integer around_message_id")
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
		return failure("That message is not in the session.", fmt.Sprintf("around_message_id %d not in session_id %s", anchor, id))
	}
	messages := shapeAll(window.Messages, anchor, 0)
	s.record(messages)
	return tools.JSON(scrolled{Success: true, Mode: "scroll", ID: id, Anchor: anchor, Meta: s.metaOf(session), Window: width,
		Messages: messages, Before: window.Before, After: window.After, Hint: scrollHint, Warning: warning})
}
