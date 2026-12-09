package server

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type service struct {
	config *config.Config
	tools  *tools.Tools
}

func Register(host *server.Server, cfg *config.Config, t *tools.Tools) {
	host.Register(&service{config: cfg, tools: t})
}

func (s *service) Mount(services *connect.Server) {
	toolsv1connect.RegisterToolServiceHandler(services, s)
}

// The groups of the profile's tools, each as the one function that says how a group stands answers, and their tools under them by the names
// a user reads
func (s *service) List(ctx context.Context, request *toolsv1.ListRequest) (*toolsv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	disabled := map[string]bool{}
	for _, name := range cfg.GetStringSlice(toolsconfig.Disabled) {
		disabled[name] = true
	}
	standings, defs, lacks := s.tools.Listing(cfg)
	response := &toolsv1.ListResponse{}
	for _, standing := range standings {
		group := standing.Group
		message := &toolsv1.Group{Title: group.Title, State: standing.State, Note: standing.Note, Sections: group.Sections, Area: group.Area,
			Opens: group.Opens, Elsewhere: group.Elsewhere, Total: int32(standing.Total), On: int32(standing.On)}
		for _, blocked := range standing.Blocked {
			message.Blocked = append(message.Blocked, &toolsv1.Blocked{Tool: blocked.Tool.Label(), Why: blocked.Why})
		}
		response.Groups = append(response.Groups, message)
	}
	// Every tool, those of other profiles too, so a session of any profile can name the tools it calls
	groups := tools.Groups(defs)
	rows := make([]row, len(defs))
	for i, def := range defs {
		rows[i] = row{def: def, lacks: lacks[i], group: strings.ToLower(groups[def.Toolset]), label: strings.ToLower(def.Label())}
	}
	slices.SortFunc(rows, func(a, b row) int {
		return cmp.Or(cmp.Compare(a.group, b.group), cmp.Compare(a.label, b.label), cmp.Compare(a.def.Name, b.def.Name))
	})
	// The title and the line about each tool in the language of the request, by its structural name, otherwise by its English
	said := lang.Of(ctx)
	// Why tool search finds each tool, and how it stands for a new session of the profile
	assembly := s.tools.Catalog(cfg)
	for _, r := range rows {
		def := r.def
		description, _ := def.Schema["description"].(string)
		response.Tools = append(response.Tools, &toolsv1.Tool{Name: def.Name, Toolset: def.Toolset, Description: description, Available: r.lacks == "",
			Title: said.Copy("tool:"+def.Name+":title", def.Label()), Icon: def.Icon, Subject: def.Subject, Disabled: disabled[def.Name],
			About: said.Copy("tool:"+def.Name+":about", def.About), Group: groups[def.Toolset], Lacks: r.lacks, View: def.View,
			Search: assembly.Searching.Why(def)})
	}
	response.Searching = &toolsv1.Searching{When: assembly.Searching.Enabled, On: assembly.On, About: assembly.About(), Found: int32(assembly.Found),
		Tokens: int32(assembly.Tokens), Threshold: int32(assembly.Threshold), Listing: assembly.Searching.Listing}
	response.Sets, response.Places, response.Problems = toolsets(s.tools, cfg)
	return response, nil
}

// Every toolset of the profile as the screen and the API list it, every place with what it gets and where each of its tools comes from,
// and what is wrong with the toolsets
func toolsets(t *tools.Tools, cfg *config.Config) ([]*toolsv1.Set, []*toolsv1.Place, []string) {
	sets := t.Sets(cfg)
	var listed []*toolsv1.Set
	for _, set := range sets.List() {
		listed = append(listed, &toolsv1.Set{Name: set.Name, Title: set.Title, About: set.About, Members: set.Members,
			Tools: slices.Sorted(maps.Keys(set.Tools)), Off: set.Off, Own: set.Own, Loose: set.Loose, Problems: set.Problems()})
	}
	troubles := t.PlaceProblems(cfg)
	var places []*toolsv1.Place
	for _, bundle := range t.Places() {
		held := sets.Select(cfg, bundle.Surface, bundle)
		// What its toolsets meet that holds itself or names nothing, then what is wrong with the place as the doctor and the check of the
		// saved settings say it, which says each name of the place's own settings that is nothing with where it is written
		problems := slices.DeleteFunc(slices.Clone(held.Problems), func(problem string) bool {
			return strings.HasPrefix(problem, "No toolset or tool is called ")
		})
		for _, trouble := range troubles {
			if trouble.Place.Surface == bundle.Surface || trouble.Place.Surface == "" {
				problems = append(problems, trouble.Said)
			}
		}
		place := &toolsv1.Place{Name: bundle.Surface, Title: bundle.Title, About: bundle.About, Bundle: bundle.Toolset, Base: held.Base,
			Open: bundle.Open, Adds: bundle.Adds, Leaves: bundle.Leaves, On: held.On, Off: held.Off, Problems: problems}
		for _, name := range slices.Sorted(maps.Keys(held.Tools)) {
			place.Tools = append(place.Tools, &toolsv1.Reached{Tool: name, From: held.Tools[name].Said()})
		}
		places = append(places, place)
	}
	return listed, places, sets.Problems()
}

// Changes the tools of a place of the profile through the one function that does it
func (s *service) Arrange(ctx context.Context, request *toolsv1.ArrangeRequest) (*toolsv1.ArrangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.tools.Arrange(cfg, request.GetPlace(), tools.Arrangement{Base: request.Base, Turn: request.GetTurn(), On: request.GetOn(),
		Reset: request.GetReset_()})
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &toolsv1.ArrangeResponse{Said: said}, nil
}

// What tool search finds for each query among the tools of the profile it would find, as the agent's tool_search answers it
func (s *service) Search(ctx context.Context, request *toolsv1.SearchRequest) (*toolsv1.SearchResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var queries []string
	for _, query := range request.GetQueries() {
		if query = strings.TrimSpace(query); query != "" {
			queries = append(queries, query)
		}
	}
	if len(queries) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Say what to search the tools for, such as github create issue.")
	}
	found, total := s.tools.Find(cfg, queries, int(request.GetLimit()))
	response := &toolsv1.SearchResponse{Total: int32(total)}
	for i, query := range queries {
		answer := &toolsv1.Answer{Query: query}
		for _, entry := range found[i] {
			title := entry.Name
			if def, ok := s.tools.Def(entry.Name); ok {
				title = def.Label()
			}
			answer.Tools = append(answer.Tools, &toolsv1.Found{Name: entry.Name, Title: title, Group: entry.Label, Description: entry.Description})
		}
		response.Answers = append(response.Answers, answer)
	}
	return response, nil
}

// A tool as the listing sorts it: what it lacks to run, and its group's title and its label in lower case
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
	turned, err := s.tools.Turn(cfg, request.GetWords(), request.GetOn())
	if err != nil {
		return nil, err
	}
	response := &toolsv1.TurnResponse{Said: turned.Said, Unknown: turned.Unknown}
	for _, def := range turned.Tools {
		response.Turned = append(response.Turned, def.Label())
	}
	return response, nil
}
