package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen that searches what was written in the sessions of a profile, and the keymap context of its list
const (
	Search        = "search"
	searchContext = "search"
)

// Most matches one search lists
const searchLimit = 100

// How long typing rests before the words are searched
const searchRest = 200 * time.Millisecond

// Orders of the matches, each followed by the next on the key that changes it: by relevance, newest first, oldest first
var searchOrders = []struct{ sort, title string }{{"", "best match first"}, {"newest", "newest first"}, {"oldest", "oldest first"}}

func searchScreen(service sessionsv1connect.SessionServiceClient, toolset toolsv1connect.ToolServiceClient) tui.Screen {
	return tui.Screen{
		ID:    Search,
		Group: tui.GroupSessions,
		Order: 15,
		Title: "Search",
		Short: "Find what you or the agent wrote in a session",
		Slash: []string{"search"},
		Usage: "[@profile] [words]",
		Where: map[string]string{searchContext: "session search"},
		Actions: []keys.Action{
			{ID: "search.order", Context: searchContext, Label: "order", Doc: "Order the matches by relevance, newest first or oldest first",
				Default: []string{"ctrl+o"}},
			{ID: "search.more", Context: searchContext, Label: "more", Doc: "Show the next matches under those shown", Default: []string{"ctrl+l"}},
			{ID: "search.clone", Context: searchContext, Label: "clone", Doc: "Clone the session of the match into a new session of this terminal",
				Default: []string{"ctrl+t"}},
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			return (&search{kit: kit, service: service, tools: toolset, profile: name}).open(words)
		},
	}
}

// The search over the sessions of one profile
type search struct {
	kit     *tui.Kit
	service sessionsv1connect.SessionServiceClient
	tools   toolsv1connect.ToolServiceClient
	// Titles of the profile's tools by name, which a match a tool gave back is said by, its name for a tool the profile has no more; read with
	// the first page holding one, and with the next while they could not be read
	titles map[string]string
	// Profile whose sessions are searched, the one in use when empty, and the one the server searched, which a match opens on
	profile, searched string
	hub               *cards.Hub
	list              *cards.List
	hits              []*sessionsv1.Hit
	// Process that runs the session of each match, as the session store names it, read with each page of matches
	owners map[string]*tui.Owner
	// Order of the matches, one of searchOrders
	order int
	// Words of the last search asked, so an answer to older words is dropped, and a count of searches asked the wait reads
	asked string
	gen   atomic.Int64
	busy  bool
	err   error
	// The last page of matches was full, so more may follow it
	more bool
	// Ends the search under way, which a newer one or the dialog closing stops; nil while none runs
	stop context.CancelFunc
	// Count of the changes of the matches, and the rows and the snippets last made of them with the count, the look and the day they were
	// made at: a match of today shows its time, one of another day its date
	changes int
	made    struct {
		ok       bool
		changes  int
		sessions uint64
		look     theme.ID
		day      int
		rows     [][]string
		snips    []string
	}
}

// Who runs the session of the match when this terminal may not write it, empty when it may
func (s *search) runBy(hit *sessionsv1.Hit) string {
	return s.kit.RunBy(hit.GetSessionId(), s.owners[hit.GetSessionId()])
}

func (s *search) open(words string) tea.Cmd {
	t := s.kit.Env.Theme
	title := "Search"
	if s.profile != "" {
		title += " · " + s.profile
	}
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Grep,
		Key:     Search,
		Context: searchContext,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		Pick:    true,
		Bar:     true,
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows:    s.rows,
		// A match was found by the server for the words typed, so each row holds them
		Words: func(int) string { return s.list.Query() },
		Detail: func(i int) []string {
			hit := s.hits[i]
			var snippet string
			if i < len(s.made.snips) {
				snippet = s.made.snips[i]
			} else {
				snippet = Snippet(hit.GetSnippet(), s.kit.Env.Theme)
			}
			who := "You wrote this"
			switch hit.GetRole() {
			case sessionsv1.Role_ROLE_ASSISTANT:
				who = "The agent wrote this"
			case sessionsv1.Role_ROLE_TOOL:
				who = "A tool gave this back"
				if title := cmp.Or(s.titles[hit.GetToolName()], hit.GetToolName()); title != "" {
					who = title + " gave this back"
				}
			}
			lines := []string{who + " in " + s.title(hit) + ".", snippet}
			if said := s.runBy(hit); said != "" {
				lines = append(lines, render.Warm(said+" You can view it or clone it.", s.kit.Env.Theme))
			}
			return lines
		},
		Empty: func() string {
			switch {
			case s.err != nil:
				return tui.Reason(s.err)
			case s.busy:
				// The note under the list spins while the search runs
				return ""
			case s.list.Query() == "":
				return "Type the words to look for."
			}
			return "Nothing matches."
		},
		Status: func() string {
			if s.list.Query() == "" {
				return ""
			}
			return "Matches " + searchOrders[s.order].title
		},
		Searched: func(_ *cards.List, query string) tea.Cmd { return s.search(query) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			hints := []wm.Hint{{Action: "search.order", Label: searchOrders[(s.order+1)%len(searchOrders)].title}}
			if s.more && !s.busy {
				hints = append(hints, wm.Hint{Action: "search.more", Label: "more"})
			}
			if i < 0 || i >= len(s.hits) {
				return hints
			}
			if s.runBy(s.hits[i]) != "" {
				return append([]wm.Hint{{Action: "hub.use", Label: "view"}, {Action: "search.clone"}}, hints...)
			}
			return append([]wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "search.clone"}}, hints...)
		},
		Free: map[string]bool{"search.order": true, "search.more": true},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return tea.Batch(s.hub.Leave(), s.kit.OpenSession(cmp.Or(s.searched, s.profile), s.hits[i].GetSessionId()))
			},
			"search.clone": func(_ *cards.List, i int) tea.Cmd {
				return tea.Batch(s.hub.Leave(), s.kit.CloneSession(cmp.Or(s.searched, s.profile), s.hits[i].GetSessionId()))
			},
			"search.order": func(l *cards.List, _ int) tea.Cmd {
				s.order = (s.order + 1) % len(searchOrders)
				l.Refresh()
				return s.search(l.Query())
			},
			"search.more": func(l *cards.List, _ int) tea.Cmd {
				if !s.more || s.busy {
					return nil
				}
				return s.fetch(l.Query(), len(s.hits), 0)
			},
		},
	})
	s.list.ToggleDetail()
	s.hub = s.kit.Hub(Search, s.list)
	// Who runs each session follows what the server runs while the dialog shows
	unwatch := s.kit.WatchSessions(func() tea.Cmd { return s.kit.WM.Touch(s.hub) })
	// A search still running once the dialog closed is stopped, and its answer dropped
	s.hub.OnClose(func() tea.Cmd {
		unwatch()
		s.gen.Add(1)
		s.end()
		return nil
	})
	var first tea.Cmd
	if words != "" {
		s.list.Filter(words)
		// Words handed as the dialog opens are searched at once, as nothing is being typed
		first = s.fetch(words, 0, 0)
	}
	return tea.Batch(s.kit.WM.ShowOverlay(s.hub), first)
}

// Searches the words once typing rests, an answer to words typed since dropped
func (s *search) search(query string) tea.Cmd {
	return s.fetch(query, 0, searchRest)
}

// Stops the search under way, if one is
func (s *search) end() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
}

// Reads the page of matches of the words that starts at the offset once the wait is over: the first page in place of the matches shown, the
// next after them. A newer search stops this one: one still waiting for typing to rest asks the server nothing and tells the UI loop nothing,
// one asked already is cancelled, and an answer to words typed or a page asked for since is dropped
func (s *search) fetch(query string, offset int, wait time.Duration) tea.Cmd {
	query = strings.TrimSpace(query)
	s.asked = query
	gen := s.gen.Add(1)
	s.end()
	if query == "" {
		s.hits, s.err, s.busy, s.more = nil, nil, false, false
		s.changes++
		s.hub.Quiet()
		s.list.Refresh()
		return nil
	}
	s.busy = true
	s.hub.Busy("Searching...")
	sort := searchOrders[s.order].sort
	titled := s.titles != nil
	ctx, stop := context.WithCancel(s.kit.Env.Ctx)
	s.stop = stop
	read := tui.Async(func() func() tea.Cmd {
		defer stop()
		response, err := s.service.Search(ctx, &sessionsv1.SearchRequest{Query: query, Limit: searchLimit, Offset: int32(offset), Sort: sort,
			Profile: s.profile})
		var titles map[string]string
		if err == nil && !titled && slices.ContainsFunc(response.GetHits(), func(hit *sessionsv1.Hit) bool { return hit.GetToolName() != "" }) {
			if listed, err := s.tools.List(ctx, &toolsv1.ListRequest{Profile: response.GetProfile()}); err == nil {
				titles = map[string]string{}
				for _, tool := range listed.GetTools() {
					titles[tool.GetName()] = tool.GetTitle()
				}
			}
		}
		owners := Owners(ctx, s.service, response.GetProfile(), response.GetHits(), (*sessionsv1.Hit).GetSessionId)
		return func() tea.Cmd {
			if titles != nil && s.titles == nil {
				s.titles = titles
			}
			if s.owners == nil {
				s.owners = map[string]*tui.Owner{}
			}
			for id, owner := range owners {
				s.owners[id] = owner
			}
			if query != s.asked || s.gen.Load() != gen {
				return nil
			}
			s.stop = nil
			s.hub.Quiet()
			s.busy = false
			if err != nil && offset > 0 {
				return s.hub.Fail(tui.Reason(err))
			}
			s.err = err
			if err == nil {
				s.searched = response.GetProfile()
			}
			if offset == 0 {
				s.hits = nil
			}
			page := response.GetHits()
			s.hits, s.more = append(s.hits, page...), len(page) == searchLimit
			s.changes++
			s.list.Refresh()
			return nil
		}
	})
	if wait <= 0 {
		return read
	}
	// The wait for typing to rest runs off the UI loop, and a search a newer one replaced meanwhile ends there without a message
	return tea.Tick(wait, func(time.Time) tea.Msg {
		if s.gen.Load() != gen {
			return nil
		}
		return read()
	})
}

// Rows of the matches, made again only once the matches, the look or the day changed
func (s *search) rows() [][]string {
	t := s.kit.Env.Theme
	day, sessions := dayOf(time.Now()), s.kit.SessionsVersion()
	m := &s.made
	if m.ok && m.changes == s.changes && m.sessions == sessions && m.look == t.ID() && m.day == day {
		return m.rows
	}
	rows, snips := make([][]string, len(s.hits)), make([]string, len(s.hits))
	for i, hit := range s.hits {
		snips[i] = Snippet(hit.GetSnippet(), t)
		title := s.title(hit)
		if runner := s.kit.Runner(hit.GetSessionId(), s.owners[hit.GetSessionId()]); runner != "" {
			title += render.Dim(", "+runner, t)
		}
		rows[i] = []string{render.When(hit.GetTime().AsTime()), title, snips[i]}
	}
	m.ok, m.changes, m.sessions, m.look, m.day, m.rows, m.snips = true, s.changes, sessions, t.ID(), day, rows, snips
	return rows
}

// Processes that run the sessions of the things given, by session id, as the session store names them: read in one list of the
// profile, none for a store that can't be read. Run off the UI loop
func Owners[T any](ctx context.Context, service sessionsv1connect.SessionServiceClient, name string, things []T,
	id func(T) string) map[string]*tui.Owner {
	var ids []string
	for _, thing := range things {
		if at := id(thing); at != "" && !slices.Contains(ids, at) {
			ids = append(ids, at)
		}
	}
	owners := map[string]*tui.Owner{}
	if len(ids) == 0 {
		return owners
	}
	listed, err := service.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: ids, Profile: name, IncludeArchived: true,
		IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true}})
	if err != nil {
		return owners
	}
	for _, session := range listed.GetSessions() {
		owners[session.GetId()] = OwnerOf(session.GetOwner())
	}
	return owners
}

// The process that runs a session as the kit names it, nil for none
func OwnerOf(owner *sessionsv1.Owner) *tui.Owner {
	if owner.GetProcess() == "" {
		return nil
	}
	return &tui.Owner{Process: owner.GetProcess(), Pid: owner.GetPid(), Purpose: owner.GetPurpose(), Host: owner.GetHost(), Here: owner.GetHere()}
}

// Title of the session a match is in, its id for one with none
func (s *search) title(hit *sessionsv1.Hit) string {
	return cmp.Or(hit.GetTitle(), hit.GetSessionId())
}

// Words around a match on one line, the match itself lit
func Snippet(text string, t theme.Theme) string {
	text = strs.Line(text)
	var out strings.Builder
	for {
		before, rest, found := strings.Cut(text, ">>>")
		if !found {
			out.WriteString(before)
			return out.String()
		}
		match, after, _ := strings.Cut(rest, "<<<")
		out.WriteString(before)
		out.WriteString(render.Warm(match, t))
		text = after
	}
}
