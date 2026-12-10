package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// utilityHandler returns the handler for a server utility tool. The handler checks the required argument before it sends anything,
// answers with JSON, and puts what the user reads in the call Display.
func (p *pool) utilityHandler(server, key string) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		if key == listEvents || key == subscribe || key == unsubscribe {
			return p.eventUtility(ctx, call, server, key)
		}
		return told(call, server, p.utility(ctx, call, server, key))
	}
}

// utility runs one utility on a server
func (p *pool) utility(ctx context.Context, call *tools.Call, server, key string) string {
	p.mu.Lock()
	srv := p.servers[server]
	p.mu.Unlock()
	if srv == nil {
		return failure(fmt.Sprintf("MCP server '%s' is not connected", server))
	}
	timeout := p.timeout(srv.currentSpec())
	live, err := p.live(ctx, server, min(5*time.Second, timeout))
	if err != nil || live == nil {
		return failure(fmt.Sprintf("MCP server '%s' is not connected", server))
	}
	args := call.Args
	if args == nil {
		args = map[string]any{}
	}
	for _, u := range utilities {
		if u.key == key && len(u.required) > 0 && !present(args[u.required[0]]) {
			return failure(fmt.Sprintf("Missing required parameter '%s'", u.required[0]))
		}
	}
	r := &rendering{pool: p, server: server}
	once := func() (string, error) {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if err := live.lock(callCtx); err != nil {
			return "", err
		}
		defer live.unlock()
		live.called()
		_, session, _ := live.snapshot()
		if session == nil {
			return "", fmt.Errorf("MCP server '%s' has no active session", server)
		}
		payload, shown, err := utilityCall(callCtx, session, key, args, r)
		if err != nil {
			return "", err
		}
		call.Display = tools.JSON(shown.Shown())
		return tools.JSON(payload), nil
	}
	text := p.dispatch(ctx, live, strings.ReplaceAll(key, "_", "/"), once, true, false)
	call.DataUse = r.use
	return text
}

// Whether an argument holds something
func present(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	}
	return true
}

// utilityCall returns the utility answer for the model, and the copy that the user sees in the content of an MCP tool result. Server
// text loses its Unicode TAG characters through term.StripTags and term.StripTagsDeep, and exact keeps each URI and identifier that
// the server matches byte for byte.
func utilityCall(ctx context.Context, session *mcp.Session, key string, args map[string]any, r *rendering) (any, *mcp.CallToolResult, error) {
	shown := &mcp.CallToolResult{}
	switch key {
	case "list_resources":
		resources, err := session.ListResources(ctx)
		if err != nil {
			return nil, nil, err
		}
		out := []any{}
		for _, res := range resources {
			if res == nil {
				continue
			}
			entry := map[string]any{"uri": res.URI, "name": res.Name}
			if res.Description != "" {
				entry["description"] = res.Description
			}
			if res.MimeType != "" {
				entry["mimeType"] = res.MimeType
			}
			entry = term.StripTagsDeep(entry).(map[string]any)
			entry["uri"] = exact(res.URI, "resource uri")
			out = append(out, entry)
			shown.Content = append(shown.Content, &mcp.ContentBlock{Type: "resource_link", URI: res.URI,
				Name: term.StripTags(cmp.Or(res.Title, res.Name)), Description: term.StripTags(res.Description),
				MimeType: term.StripTags(res.MimeType), Size: res.Size})
		}
		return map[string]any{"resources": out}, shown, nil
	case "read_resource":
		uri, ok := args["uri"].(string)
		if !ok {
			return nil, nil, fmt.Errorf("1 validation error for ReadResourceRequestParams\nuri\n  Input should be a valid string")
		}
		result, err := session.ReadResource(ctx, uri)
		if err != nil {
			return nil, nil, err
		}
		r.used(result.Meta)
		var parts []string
		for _, block := range result.Contents {
			switch {
			case block == nil:
			case block.Text != nil:
				parts = append(parts, term.StripTags(*block.Text))
			case block.Blob != nil:
				rendered := r.resource(&mcp.ContentBlock{Type: "resource", Resource: block})
				if rendered == "" {
					rendered = fmt.Sprintf("[binary data, %d bytes]", utf8.RuneCountInString(*block.Blob))
				}
				parts = append(parts, rendered)
			}
			if block != nil {
				r.used(block.Meta)
				shown.Content = append(shown.Content, &mcp.ContentBlock{Type: "resource", Resource: block})
			}
		}
		return map[string]any{"result": strings.Join(parts, "\n")}, shown, nil
	case "list_prompts":
		prompts, err := session.ListPrompts(ctx)
		if err != nil {
			return nil, nil, err
		}
		out := []any{}
		var lines []string
		for _, prompt := range prompts {
			if prompt == nil {
				continue
			}
			entry := map[string]any{"name": exact(prompt.Name, "prompt name")}
			line := []string{term.StripTags(cmp.Or(prompt.Title, prompt.Name))}
			if prompt.Description != "" {
				entry["description"] = term.StripTags(prompt.Description)
				line = append(line, strs.Line(term.StripTags(prompt.Description)))
			}
			if len(prompt.Arguments) > 0 {
				var arguments []any
				var named []string
				for _, a := range prompt.Arguments {
					if a == nil {
						continue
					}
					argument := map[string]any{"name": exact(a.Name, "prompt "+strconv.Quote(prompt.Name)+" argument name"),
						"required": a.Required != nil && *a.Required}
					if a.Description != "" {
						argument["description"] = term.StripTags(a.Description)
					}
					arguments = append(arguments, argument)
					named = append(named, term.StripTags(a.Name))
				}
				entry["arguments"] = arguments
				line = append(line, "takes "+strs.And(named))
			}
			out = append(out, entry)
			lines = append(lines, strings.Join(line, " · "))
		}
		shown.Content = append(shown.Content, &mcp.ContentBlock{Type: "text", Text: strings.Join(lines, "\n")})
		return map[string]any{"prompts": out}, shown, nil
	case "get_prompt":
		name, ok := args["name"].(string)
		if !ok {
			return nil, nil, fmt.Errorf("1 validation error for GetPromptRequestParams\nname\n  Input should be a valid string")
		}
		values, err := promptArguments(args)
		if err != nil {
			return nil, nil, err
		}
		result, err := session.GetPrompt(ctx, name, values)
		if err != nil {
			return nil, nil, err
		}
		r.used(result.Meta)
		messages := []any{}
		var lines []string
		description := term.StripTags(result.Description)
		if description != "" {
			lines = append(lines, description, "")
		}
		for i, msg := range result.Messages {
			if msg == nil {
				return nil, nil, fmt.Errorf("1 validation error for GetPromptResult\nmessages.%d\n  Input should be a prompt message object", i)
			}
			content, err := r.promptContent(msg.Content)
			if err != nil {
				return nil, nil, fmt.Errorf("1 validation error for GetPromptResult\nmessages.%d.content\n  %s", i, err)
			}
			entry := term.StripTagsDeep(map[string]any{"role": msg.Role, "content": term.StripTags(content)}).(map[string]any)
			messages = append(messages, entry)
			lines = append(lines, strs.Capital(entry["role"].(string))+": "+entry["content"].(string))
		}
		out := map[string]any{"messages": messages}
		if result.Description != "" {
			out["description"] = description
		}
		shown.Content = append(shown.Content, &mcp.ContentBlock{Type: "text", Text: strings.Join(lines, "\n")})
		return out, shown, nil
	}
	return nil, nil, fmt.Errorf("unknown utility %s", key)
}

// Prompt arguments as the text table prompts/get takes, a validation error for any other shape
func promptArguments(args map[string]any) (map[string]string, error) {
	raw, ok := args["arguments"]
	if !ok || raw == nil {
		return map[string]string{}, nil
	}
	table, isTable := raw.(map[string]any)
	if !isTable {
		return nil, fmt.Errorf("1 validation error for GetPromptRequestParams\narguments\n  Input should be a valid dictionary")
	}
	out := make(map[string]string, len(table))
	var bad []string
	for _, k := range slices.Sorted(maps.Keys(table)) {
		text, ok := table[k].(string)
		if !ok {
			bad = append(bad, "arguments."+k+"\n  Input should be a valid string")
			continue
		}
		out[k] = text
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s for GetPromptRequestParams\n%s", strs.Count(len(bad), "validation error"), strings.Join(bad, "\n"))
	}
	return out, nil
}
