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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Permission setting key for extension MCP server access.
const word = "mcp"

type answers struct {
	manager *mcptools.Servers
	toolset *tools.Registry
}

// Register wires mcp_call and mcp_list extension protocol handlers.
func Register(registry *extensions.Registry, manager *mcptools.Servers, toolset *tools.Registry) {
	a := answers{manager: manager, toolset: toolset}
	allow := []config.Setting{{Key: word, Title: "MCP servers", About: "MCP servers with tools it can call, or server/tool for a single tool.",
		Help:    "An extension can only call the listed entries. The server's trust and spending limit still apply.",
		Default: []string{}, Entry: &config.Entry{Noun: "server"}}}
	trust := "Calls tools on the MCP servers its MCP servers setting lists, with the agent's level of access."
	registry.Register(extensions.Parts{Serve: []extensions.Answer{
		{Request: &protocolv1.McpCall{}, Name: "mcp_call", Grant: "mcp", Noun: "calls to your MCP servers", Trust: trust,
			Starts: true, Limit: 30 * time.Second, Most: 10 * time.Minute, Often: 120, Together: 4, Allow: allow, Lacks: a.lacks, Serve: a.call},
		{Request: &protocolv1.McpList{}, Name: "mcp_list", Grant: "mcp", Noun: "calls to your MCP servers", Trust: trust,
			Limit: 30 * time.Second, Often: 60, Together: 2, Allow: allow, Serve: a.list},
	}})
	registry.Register(linker{manager: manager})
}

// linker connects the MCP servers an extension brings as soon as the extension goes live, so they are usable without a reload.
type linker struct {
	extensions.Parts
	manager *mcptools.Servers
}

// LinkServers connects the named servers extension brings in cfg's profile now and reports each one.
func (l linker) LinkServers(ctx context.Context, cfg *config.Config, extension string, names []string) []extensions.ServerState {
	linked := l.manager.Link(ctx, cfg, extension, names)
	out := make([]extensions.ServerState, 0, len(linked))
	for _, server := range linked {
		out = append(out, extensions.ServerState{Name: server.Name, Connected: server.Connected, Tools: server.Tools, Prefix: server.Prefix,
			Error: server.Error})
	}
	return out
}

// ForgetExtension drops the sign-ins, saved API keys, and setting changes this profile kept for the MCP servers a removed extension
// brought.
func (l linker) ForgetExtension(cfg *config.Config, name string, servers []string) error {
	return l.manager.ForgetExtension(cfg, name, servers)
}

// allowed reports whether list permits calling tool on server.
func allowed(list []string, server, tool string) bool {
	return slices.ContainsFunc(list, func(item string) bool {
		item = strings.TrimSpace(item)
		return item == server || item == server+"/"+tool
	})
}

// call executes an extension's MCP tool invocation after permission and session checks.
func (a answers) call(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.McpCall)
	server, tool := strings.TrimSpace(asked.GetServer()), strings.TrimSpace(asked.GetTool())
	if server == "" || tool == "" {
		return nil, errors.New("Specify both the MCP server and the tool to call.")
	}
	if !allowed(asker.Allowed(word), server, tool) {
		return nil, wire.Denied("%s is not allowed to call %s on the MCP server %s. List %s, or only %s/%s, in the extension's MCP servers "+
			"setting (its %s setting).", asker.Title(), tool, server, server, server, tool, word)
	}
	session := asked.GetSession()
	if session != "" {
		if err := asker.Owned(ctx, session); err != nil {
			return nil, err
		}
	}
	if !slices.ContainsFunc(a.manager.Offers(asker.Config, server), func(o mcptools.Offered) bool { return o.Tool == tool }) {
		return nil, wire.Unknown("MCP server %s currently has no tool named %s. Use McpList to inspect allowed tools.",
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

// result converts raw tool invocation JSON output into an McpResult proto.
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

// list returns all currently offered tools permitted by the extension's allowlist.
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

// lacks returns a warning sentence listing allowed MCP servers not configured in the profile.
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
