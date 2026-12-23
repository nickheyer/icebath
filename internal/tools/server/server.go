package server

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

type service struct {
	config *config.Config
	tools  *tools.Tools
	// Session stores the stored tool results ToolService.Saved reads are looked up in.
	sessions *sessions.Sessions
	// Terminal that maps a path a session's sandbox reads to the file on this computer and reads a sandbox's own results folder, or
	// nil when no terminal is composed and every saved file is on this computer.
	terminal *terminal.Terminal
}

// Register adds the ToolService to host. stores holds the sessions whose stored tool results name the files ToolService.Saved reads,
// and tm reaches the sandboxes those sessions ran in.
func Register(host *server.Server, cfg *config.Config, t *tools.Tools, stores *sessions.Sessions, tm *terminal.Terminal) {
	host.Register(&service{config: cfg, tools: t, sessions: stores, terminal: tm})
}

func (s *service) Mount(services *connect.Server) {
	toolsv1connect.RegisterToolServiceHandler(services, s)
}

// Reads opens to an agent process the procedures that only read the profile's tools and the rules of a client's environment. Saved is
// not among them, because reading a file a sandbox holds can start that sandbox.
func (s *service) Reads() []string {
	return []string{toolsv1connect.ToolServiceListProcedure, toolsv1connect.ToolServiceSearchProcedure,
		toolsv1connect.ToolServiceClientEnvRulesProcedure}
}

// Guards keeps turning tools on and rearranging them to the user: an agent process never does it, and a program nothing shows to be
// the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		toolsv1connect.ToolServiceTurnProcedure:    server.CanLower,
		toolsv1connect.ToolServiceArrangeProcedure: server.CanLower,
	}
}

// List returns the profile's tool groups, individual tools, search configuration, toolsets, and places.
func (s *service) List(ctx context.Context, request *toolsv1.ListRequest) (*toolsv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return Listed(ctx, s.tools, cfg, request.Place), nil
}

// Listed builds the tool listing for the profile in cfg: group standings, every tool with its readiness and definition token weight,
// tool search status, toolsets, and places. When place is set, Offered names the tools a new session in that place is offered.
// The ToolService List RPC and the /tools slash command both read it.
func Listed(ctx context.Context, t *tools.Tools, cfg *config.Config, place *string) *toolsv1.ListResponse {
	disabled := map[string]bool{}
	for _, name := range cfg.GetStringSlice(toolsconfig.Disabled) {
		disabled[name] = true
	}
	// Tool, section, and group copy is worded in the request language, falling back to English.
	said := lang.Of(ctx)
	sections, english := map[string]string{}, map[string]string{}
	for _, section := range cfg.Sections() {
		english[section.Key] = section.Title
		sections[section.Key] = safetext.CleanText(said.Copy("section:"+section.Key+":title", section.Title))
	}
	standings, defs, lacks := t.Listing(cfg)
	response := &toolsv1.ListResponse{}
	for _, standing := range standings {
		group := standing.Group
		message := &toolsv1.Group{
			Title:      group.Title,
			State:      standing.State,
			Note:       standing.Note,
			Total:      int32(standing.Total),
			On:         int32(standing.On),
			Management: tools.GroupManagementProto(group.Management),
			Link:       groupLink(said, group.Link, sections, english),
		}
		if group.External() {
			message.ManagedState = safetext.CleanText(said.Copy("", group.ManagedState))
			message.ManagedNote = safetext.CleanText(said.Copy("", group.Note()))
		}
		for _, key := range group.Sections {
			message.SectionRefs = append(message.SectionRefs, &toolsv1.SectionRef{Key: key, Title: cmp.Or(sections[key], key)})
		}
		for _, blocked := range standing.Blocked {
			message.Blocked = append(message.Blocked, &toolsv1.Blocked{Tool: blocked.Tool.Label(), Why: blocked.Why})
		}
		response.Groups = append(response.Groups, message)
	}
	// Include tools from all profiles so any session can resolve called tool names.
	groups := tools.Groups(defs)
	rows := make([]row, len(defs))
	for i, def := range defs {
		rows[i] = row{def: def, lacks: lacks[i], group: strings.ToLower(groups[def.Toolset]), label: strings.ToLower(def.Label())}
	}
	slices.SortFunc(rows, func(a, b row) int {
		return cmp.Or(cmp.Compare(a.group, b.group), cmp.Compare(a.label, b.label), cmp.Compare(a.def.Name, b.def.Name))
	})
	// Compute tool-search visibility and token budget status for a new session.
	assembly := t.Catalog(cfg)
	weights := t.Weights(cfg)
	for _, r := range rows {
		def := r.def
		description, _ := def.Schema["description"].(string)
		response.Tools = append(response.Tools, &toolsv1.Tool{
			Name:        def.Name,
			Toolset:     def.Toolset,
			Description: description,
			Available:   r.lacks == "",
			Title:       said.Copy("tool:"+def.Name+":title", def.Label()),
			Disabled:    disabled[def.Name],
			About:       said.Copy("tool:"+def.Name+":about", def.About),
			Group:       groups[def.Toolset],
			Lacks:       r.lacks,
			Search:      assembly.Searching.Why(def),
			Tokens:      int32(weights[def.Name]),
			Display:     def.ProtoDisplay(),
		})
	}
	response.Searching = &toolsv1.Searching{When: assembly.Searching.Enabled, On: assembly.On, About: assembly.About(), Found: int32(assembly.Found),
		Tokens: int32(assembly.Tokens), Threshold: int32(assembly.Threshold), Listing: assembly.Searching.Listing}
	response.Sets, response.Places, response.Problems = toolsets(t, cfg, disabled, weights)
	if place != nil {
		for _, def := range t.Offered(&tools.Env{Config: cfg, Platform: *place}) {
			response.Offered = append(response.Offered, def.Name)
		}
	}
	// Steps a transport runs on its own are described, never offered, so a client can show their stored calls.
	recorded := t.Recorded()
	recordedGroups := tools.Groups(recorded)
	for _, def := range recorded {
		response.Recorded = append(response.Recorded, &toolsv1.Tool{
			Name:    def.Name,
			Toolset: def.Toolset,
			Title:   said.Copy("tool:"+def.Name+":title", def.Label()),
			About:   said.Copy("tool:"+def.Name+":about", def.About),
			Group:   recordedGroups[def.Toolset],
			Display: def.ProtoDisplay(),
		})
	}
	return response
}

// groupLink converts a group's link to its message in the request language. A link with no label of its own, or one labeled with
// the English title of the settings section it leads to, takes that section's title as the section list words it.
func groupLink(said *lang.Language, link *tools.GroupLink, sections, english map[string]string) *toolsv1.GroupLink {
	if link == nil {
		return nil
	}
	label := sections[link.ConfigSection]
	if link.Label != "" && link.Label != english[link.ConfigSection] {
		label = safetext.CleanText(said.Copy("", link.Label))
	}
	return &toolsv1.GroupLink{
		ConfigSection: link.ConfigSection,
		ResourceId:    link.ResourceID,
		Label:         label,
		Guidance:      safetext.CleanText(said.Copy("", link.Guidance)),
		SlashCommand:  link.SlashCommand,
	}
}

// toolsets builds the toolset, place, and problem lists for the ListResponse.
func toolsets(t *tools.Tools, cfg *config.Config, disabled map[string]bool, weights map[string]int) ([]*toolsv1.Set, []*toolsv1.Place, []string) {
	sets := t.Sets(cfg)
	var listed []*toolsv1.Set
	for _, set := range sets.List() {
		names := slices.Sorted(maps.Keys(set.Tools))
		message := &toolsv1.Set{Name: set.Name, Title: set.Title, About: set.About, Members: set.Members, Tools: names, Off: set.Off, Own: set.Own,
			Loose: set.Loose, Problems: set.Problems(), Tokens: int32(weigh(weights, names))}
		for _, name := range names {
			if disabled[name] {
				message.Disabled = append(message.Disabled, name)
			}
		}
		listed = append(listed, message)
	}
	troubles := t.PlaceProblems(cfg)
	var places []*toolsv1.Place
	for _, bundle := range t.Places() {
		held := sets.Select(cfg, bundle.Surface, bundle)
		// Keep toolset cycle/self-reference problems, and append place validation diagnostics.
		problems := slices.DeleteFunc(slices.Clone(held.Problems), func(problem string) bool {
			return strings.HasPrefix(problem, "No toolset or tool is called ")
		})
		for _, trouble := range troubles {
			if trouble.Place.Surface == bundle.Surface || trouble.Place.Surface == "" {
				problems = append(problems, trouble.Said)
			}
		}
		names := slices.Sorted(maps.Keys(held.Tools))
		place := &toolsv1.Place{Name: bundle.Surface, Title: bundle.Title, About: bundle.About, Bundle: bundle.Toolset, Base: held.Base,
			Open: bundle.Open, Adds: bundle.Adds, Leaves: bundle.Leaves, On: held.On, Off: held.Off, Problems: problems, Tokens: int32(weigh(weights, names))}
		for _, name := range names {
			place.Tools = append(place.Tools, &toolsv1.Reached{Tool: name, From: held.Tools[name].Said()})
		}
		places = append(places, place)
	}
	return listed, places, sets.Problems()
}

// weigh sums the definition token weights of the named tools, each counted once.
func weigh(weights map[string]int, names []string) int {
	total := 0
	for _, name := range names {
		total += weights[name]
	}
	return total
}

// Arrange updates the tools configured for a profile's place.
func (s *service) Arrange(ctx context.Context, request *toolsv1.ArrangeRequest) (*toolsv1.ArrangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := Arranged(s.tools, cfg, request.GetPlace(), tools.Arrangement{Base: request.Base, Turn: request.GetTurn(), On: request.GetOn(),
		Reset: request.GetReset_()})
	if err != nil {
		return nil, err
	}
	return &toolsv1.ArrangeResponse{Said: said}, nil
}

// Arranged changes the base toolset, toolset additions and exclusions, or defaults of a place and returns the user-facing summary.
// A refused arrangement comes back as an invalid-argument error carrying the reason.
func Arranged(t *tools.Tools, cfg *config.Config, place string, arrangement tools.Arrangement) (string, error) {
	said, err := t.Arrange(cfg, place, arrangement)
	if err != nil {
		return "", connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return said, nil
}

// Search queries the profile's tool index for matching tools.
func (s *service) Search(ctx context.Context, request *toolsv1.SearchRequest) (*toolsv1.SearchResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return Searched(s.tools, cfg, request.GetQueries(), int(request.GetLimit()))
}

// Searched runs tool_search queries against the profile's searchable tools, best match first per query. Blank queries are dropped,
// and a request with none left is refused.
func Searched(t *tools.Tools, cfg *config.Config, asked []string, limit int) (*toolsv1.SearchResponse, error) {
	var queries []string
	for _, query := range asked {
		if query = strings.TrimSpace(query); query != "" {
			queries = append(queries, query)
		}
	}
	if len(queries) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify search queries, such as github create issue.")
	}
	found, total := t.Find(cfg, queries, limit)
	response := &toolsv1.SearchResponse{Total: int32(total)}
	for i, query := range queries {
		answer := &toolsv1.Answer{Query: query}
		for _, entry := range found[i] {
			title := entry.Name
			if def, ok := t.Def(entry.Name); ok {
				title = def.Label()
			}
			answer.Tools = append(answer.Tools, &toolsv1.Found{Name: entry.Name, Title: title, Group: entry.Label, Description: entry.Description})
		}
		response.Answers = append(response.Answers, answer)
	}
	return response, nil
}

// row stores a tool definition with its availability error and lowercase sort keys.
type row struct {
	def          tools.Def
	lacks        string
	group, label string
}

func (s *service) Turn(ctx context.Context, request *toolsv1.TurnRequest) (*toolsv1.TurnResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return Turned(s.tools, cfg, request.GetWords(), request.GetOn())
}

// Turned enables or disables the tools that words name (tool names or titles, toolsets, group titles, or "server:tool" for one MCP
// server tool) in the profile in cfg and reports what changed.
func Turned(t *tools.Tools, cfg *config.Config, words []string, on bool) (*toolsv1.TurnResponse, error) {
	turned, err := t.Turn(cfg, words, on)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	response := &toolsv1.TurnResponse{Said: turned.Said, Unknown: turned.Unknown}
	for _, def := range turned.Tools {
		response.Turned = append(response.Turned, def.Label())
	}
	// Words for tools that are not listed (a stopped MCP server's "server:tool") were turned through their owner.
	response.Turned = append(response.Turned, turned.Targeted...)
	return response, nil
}
