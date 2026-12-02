package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	mcptools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Word of the setting of what the person allows an extension of the MCP servers: servers, or a server's tool as server/tool
const word = "mcp"

type answers struct {
	manager *mcptools.Manager
	toolset *tools.Registry
}

// What the MCP servers answer the code of extensions: a call of a tool of a server the person allows the extension, run as the agent's own
// call of it, and the list of what it may call
func Register(registry *extensions.Registry, manager *mcptools.Manager, toolset *tools.Registry) {
	a := answers{manager: manager, toolset: toolset}
	allow := []config.Setting{{Key: word, Title: "MCP servers", About: "MCP servers whose tools it may call, or server/tool for one tool alone.",
		Help:    "An extension calls only what is listed here, as the agent calls it: the server's trust and spending limit still ask you.",
		Default: []string{}, Entry: &config.Entry{Noun: "server"}}}
	trust := "Calls the tools of the MCP servers you allow it under Allowed in its settings, as the agent calls them, reaching what they reach."
	registry.Register(extensions.Parts{Serve: []extensions.Answer{
		{Request: &protocolv1.McpCall{}, Name: "mcp_call", Grant: "mcp", Noun: "calls of your MCP servers", Trust: trust,
			Starts: true, Limit: 30 * time.Second, Most: 10 * time.Minute, Often: 120, Together: 4, Allow: allow, Lacks: a.lacks, Serve: a.call},
		{Request: &protocolv1.McpList{}, Name: "mcp_list", Grant: "mcp", Noun: "calls of your MCP servers", Trust: trust,
			Limit: 30 * time.Second, Often: 60, Together: 2, Allow: allow, Serve: a.list},
	}})
}

// Whether the person's list allows the tool of the server: the server whole, or the server's tool
func allowed(list []string, server, tool string) bool {
	return slices.ContainsFunc(list, func(item string) bool {
		item = strings.TrimSpace(item)
		return item == server || item == server+"/"+tool
	})
}

// Calls a tool of an MCP server the person allows the extension, for the session named or none, as the agent's own call of it runs there
func (a answers) call(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.McpCall)
	server, tool := strings.TrimSpace(asked.GetServer()), strings.TrimSpace(asked.GetTool())
	if server == "" || tool == "" {
		return nil, errors.New("Name the MCP server and the tool of it to call.")
	}
	if !allowed(asker.Allowed(word), server, tool) {
		return nil, wire.Denied("%s may not call %s of the MCP server %s. Allow %s, or %s/%s alone, under Allowed in its settings in "+
			"/extensions.", asker.Title(), tool, server, server, server, tool)
	}
	session := asked.GetSession()
	if session != "" {
		if err := asker.Owned(ctx, session); err != nil {
			return nil, err
		}
	}
	if !slices.ContainsFunc(a.manager.Offers(asker.Config, server), func(o mcptools.Offered) bool { return o.Tool == tool }) {
		return nil, wire.Unknown("The MCP server %s offers no tool %s now. Its tools, as the profile lets them through, are listed with McpList.",
			server, tool)
	}
	args, err := json.Marshal(asked.GetArguments().AsMap())
	if err != nil {
		return nil, err
	}
	env, done, err := asker.Env(ctx, session, "")
	if err != nil {
		return nil, err
	}
	defer done()
	raw := a.toolset.Invoke(ctx, &tools.Call{Name: mcptools.ToolName(server, tool), RawArgs: string(args), SessionID: session, Env: env})
	return result(raw)
}

// What the tool gave as the extension reads it: the text of its result or why it failed, the structured content it gave, and the result
// as the model is handed it
func result(raw string) (*protocolv1.McpResult, error) {
	out := &protocolv1.McpResult{Text: raw, Raw: raw}
	var body map[string]any
	if json.Unmarshal([]byte(raw), &body) != nil {
		return out, nil
	}
	if failure, ok := body["error"]; ok && failure != nil {
		out.Failed, out.Text = true, fmt.Sprint(failure)
		return out, nil
	}
	var structured any
	switch held := body["result"].(type) {
	case string:
		out.Text = held
	case nil:
	default:
		out.Text, structured = "", held
	}
	if given, ok := body["structuredContent"]; ok {
		structured = given
	}
	if structured != nil {
		value, err := structpb.NewValue(structured)
		if err != nil {
			return nil, err
		}
		out.Structured = value
	}
	return out, nil
}

// Tools of the MCP servers the person allows the extension, as each offers them now
func (a answers) list(_ context.Context, asker extensions.Asker, _ proto.Message) (proto.Message, error) {
	list := asker.Allowed(word)
	out := &protocolv1.McpTools{}
	var servers []string
	for _, item := range list {
		server, _, _ := strings.Cut(strings.TrimSpace(item), "/")
		if server != "" && !slices.Contains(servers, server) {
			servers = append(servers, server)
		}
	}
	for _, server := range servers {
		for _, offer := range a.manager.Offers(asker.Config, server) {
			if allowed(list, server, offer.Tool) {
				out.Tools = append(out.Tools, &protocolv1.McpTool{Server: server, Name: offer.Tool, Title: offer.Title, About: offer.About,
					ReadOnly: offer.ReadOnly})
			}
		}
	}
	return out, nil
}

// Servers the person allows the extension that the profile does not have, said in a sentence; empty when it has them all
func (a answers) lacks(cfg *config.Config, e *extensions.Extension) string {
	had := map[string]bool{}
	for _, status := range a.manager.Status(cfg) {
		had[status.Name] = true
	}
	var missing []string
	for _, item := range cfg.GetStringSlice(extensionsconfig.Allow(e.Name, word)) {
		server, _, _ := strings.Cut(strings.TrimSpace(item), "/")
		if server != "" && !had[server] && !slices.Contains(missing, server) {
			missing = append(missing, server)
		}
	}
	switch len(missing) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("%s may call the MCP server %s, which this profile does not have.", e.Title(), missing[0])
	}
	return fmt.Sprintf("%s may call the MCP servers %s, which this profile does not have.", e.Title(), strings.Join(missing, ", "))
}
