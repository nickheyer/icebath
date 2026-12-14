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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Search is the screen ID for full-text session search. searchContext is its keymap context.
const (
	Search        = "search"
	searchContext = "search"
)

// searchLimit caps matches returned per search request.
const searchLimit = 100

// searchRest is the debounce delay after typing before running a search.
const searchRest = 200 * time.Millisecond

// searchOrders lists available sort orders cycled by search.order.
var searchOrders = []struct{ sort, title string }{{"", "best match first"}, {"newest", "newest first"}, {"oldest", "oldest first"}}

func searchScreen(service sessionsv1connect.SessionServiceClient, toolset toolsv1connect.ToolServiceClient) tui.Screen {
	return tui.Screen{
		ID:    Search,
		Group: tui.GroupSessions,
		Order: 15,
		Title: "Search",
		Short: "Search session messages",
		Slash: []string{"search"},
		Usage: "[@profile] [words]",
		Where: map[string]string{searchContext: "session search"},
		Actions: []keys.Action{
			{ID: "search.order", Context: searchContext, Label: "order", Doc: "Sort results by relevance or date",
				Default: []string{"ctrl+o"}},
			{ID: "search.more", Context: searchContext, Label: "more", Doc: "Load more results", Default: []string{"ctrl+l"}},
			{ID: "search.clone", Context: searchContext, Label: "clone", Doc: "Duplicate the matching session in the current terminal",
				Default: []string{"ctrl+t"}},
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			return (&search{kit: kit, service: service, tools: toolset, profile: name}).open(words)
		},
	}
}

// search manages the full-text message search screen for a single profile.
type search struct {
	kit     *tui.Kit
	service sessionsv1connect.SessionServiceClient
	tools   toolsv1connect.ToolServiceClient
	// titles maps tool names to display titles, loaded on demand when tool hits appear.
	titles map[string]string
	// profile is the requested profile filter (empty for active profile); searched is the resolved profile returned by the server.
	profile, searched string
	hub               *cards.Hub
	list              *cards.List
	hits              []*sessionsv1.Hit
	// owners maps matching session IDs to their owning processes.
	owners map[string]*tui.Owner
	// order indexes into searchOrders.
	order int
	// asked stores the latest query; gen discards stale responses and debounced ticks.
	asked string
	gen   atomic.Int64
	busy  bool
	err   error
	// more indicates whether another page of results may be available.
	more bool
	// stop cancels the active search request, or nil when idle.
	stop context.CancelFunc
	// changes tracks hit list mutations; made caches rendered rows and snippets.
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

// runBy returns a description of the external owner if this terminal cannot write to hit's session, or empty otherwise.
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
		Title:    title,
		Glyph:    t.Glyphs.Grep,
		Key:      Search,
		Context:  searchContext,
		Shared:   []string{cards.HubContext},
		Primary:  "hub.use",
		Pick:     true,
		Unranked: true,
		Columns:  []render.Column{{}, {}, {Flex: 1}},
		Rows:     s.rows,
		// Pass the query through so list filtering keeps server-matched hits.
		Words: func(int) string { return s.list.Query() },
		Detail: func(i int) []string {
			hit := s.hits[i]
			var snippet string
			if i < len(s.made.snips) {
				snippet = s.made.snips[i]
			} else {
				snippet = Snippet(hit.GetSnippet(), s.kit.Env.Theme)
			}
			lines := []string{s.who(hit) + " in " + s.title(hit), snippet}
			if said := s.runBy(hit); said != "" {
				lines = append(lines, render.Warm(said+" You can view it or clone it.", s.kit.Env.Theme))
			}
			return lines
		},
		Empty: func() string {
			if s.busy {
				// Leave body blank while the footer spinner indicates an active search.
				return ""
			}
			return tui.Waiting(true, s.err, "No matches yet.")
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
	unwatch := s.kit.WatchSessions(func() tea.Cmd { return s.kit.WM.Touch(s.hub) })
	s.hub.OnClose(func() tea.Cmd {
		unwatch()
		s.gen.Add(1)
		s.end()
		return nil
	})
	var first tea.Cmd
	if words != "" {
		s.list.Filter(words)
		// Initial query arguments run immediately without waiting for the typing debounce.
		first = s.fetch(words, 0, 0)
	}
	return tea.Batch(s.kit.WM.ShowOverlay(s.hub), first)
}

// search debounces query execution and ignores results from superseded queries.
func (s *search) search(query string) tea.Cmd {
	return s.fetch(query, 0, searchRest)
}

// end cancels any active search request.
func (s *search) end() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
}

// fetch loads a page of hits for query starting at offset after wait, canceling any prior in-flight search.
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
				return s.hub.Fail(lang.Reason(err))
			}
			s.err = err
			if err != nil {
				s.hits = nil
				s.changes++
				s.list.Refresh()
				return s.hub.Fail(lang.Reason(err))
			}
			s.searched = response.GetProfile()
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
	// Debounce off the UI loop; superseded generations exit without dispatching a message.
	return tea.Tick(wait, func(time.Time) tea.Msg {
		if s.gen.Load() != gen {
			return nil
		}
		return read()
	})
}

// rows returns rendered match rows, rebuilding only when hits, session ownership, theme, or calendar day changes.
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
		rows[i] = []string{strs.When(hit.GetTime().AsTime()), title, snips[i]}
	}
	m.ok, m.changes, m.sessions, m.look, m.day, m.rows, m.snips = true, s.changes, sessions, t.ID(), day, rows, snips
	return rows
}

// Owners fetches owning processes for items in things by session ID, returning an empty map on error.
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

// OwnerOf converts a protobuf session owner to a *tui.Owner, or nil if unowned.
func OwnerOf(owner *sessionsv1.Owner) *tui.Owner {
	if owner.GetProcess() == "" {
		return nil
	}
	return &tui.Owner{Process: owner.GetProcess(), Pid: owner.GetPid(), Purpose: owner.GetPurpose(), Host: owner.GetHost(), Here: owner.GetHere()}
}

// title returns the sanitized session title or session ID for hit.
func (s *search) title(hit *sessionsv1.Hit) string {
	return cmp.Or(plain(hit.GetTitle()), plain(hit.GetSessionId()))
}

// who returns the sanitized sender label ("User", "Assistant", or tool title/name) for hit.
func (s *search) who(hit *sessionsv1.Hit) string {
	switch hit.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		return "Assistant"
	case sessionsv1.Role_ROLE_TOOL:
		return cmp.Or(plain(s.titles[hit.GetToolName()]), plain(hit.GetToolName()), "Tool")
	}
	return "User"
}

// Snippet sanitizes text and highlights >>>...<<< match spans on a single line.
func Snippet(text string, t theme.Theme) string {
	text = plain(text)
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
