// Package tools exposes custom tools registered by profile and project extensions to matching sessions.
package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// kind is the extension protocol identifier for tools.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Tool{}) })

// checkLimit is the timeout for extension tool availability checks.
const checkLimit = 5 * time.Second

// View is the finer kind of result every extension tool returns (tools.Def.View): content blocks of an MCP CallToolResult.
const View = "extension"

type toolset struct {
	host *extensions.Extensions
	mu   sync.Mutex
	// profiles tracks profiles with running or placed extensions.
	profiles map[string]bool
}

func Register(registry *tools.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "tool", Spec: &protocolv1.Tool{}, Project: true}}})
	t := &toolset{host: kinds.Host(), profiles: map[string]bool{}}
	t.host.Listen(t.seen)
	registry.Register(t)
}

// seen updates the active profile set when extension registrations change.
func (t *toolset) seen(profile string) {
	// Check under the lock so concurrent updates cannot record stale state.
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.host.Running(profile))+len(t.host.Placed(profile)) > 0 {
		t.profiles[profile] = true
	} else {
		delete(t.profiles, profile)
	}
}

// Prepare launches profile extensions and allowed project extensions for the session.
func (t *toolset) Prepare(env *tools.Env) {
	if env != nil && env.Config != nil {
		t.host.Guests(env.Config)
		t.host.Enter(env)
	}
}

func (t *toolset) Tools() []tools.Def {
	t.mu.Lock()
	profiles := slices.Sorted(maps.Keys(t.profiles))
	t.mu.Unlock()
	var defs []tools.Def
	for _, profile := range profiles {
		for _, guest := range append(t.host.Running(profile), t.host.Placed(profile)...) {
			for _, item := range extensions.Specs[protocolv1.Tool](guest) {
				defs = append(defs, toolDef(guest, item))
			}
		}
	}
	return defs
}

// Absent reports whether name, in any letter case, may be a tool, or with sets also a toolset, of an extension of cfg's profile, installed
// in the profile or approved for a project, that runs code and is not running now (or is running with a manifest-declared tool not
// currently registered). An extension with no code registers no tools; the MCP servers it brings are the MCP host's to answer for.
func (t *toolset) Absent(cfg *config.Config, name string, sets bool) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	same := func(given string) bool { return strings.EqualFold(given, name) }
	for _, a := range t.aways(cfg) {
		if a.stopped || slices.ContainsFunc(a.tools, same) || sets && a.unnamed {
			return true
		}
	}
	return false
}

// Asleep reports whether any code extension of cfg's profile that is not running (or declares unregistered tools) may list toolsets
// that cannot be named before it registers them.
func (t *toolset) Asleep(cfg *config.Config) ([]string, bool) {
	for _, a := range t.aways(cfg) {
		if a.stopped || a.unnamed {
			return nil, true
		}
	}
	return nil, false
}

// PlaceAbsent reports whether name, in any letter case, may be the place of a chat app an extension installed in cfg's profile registers
// once it runs: any name for a stopped profile extension whose manifest cannot be read or is granted chat apps. An extension of a project
// registers no chat app, whether its manifest can be read or not.
func (t *toolset) PlaceAbsent(cfg *config.Config, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, a := range t.aways(cfg) {
		if a.e.Place == "" && a.stopped && (a.e.Manifest == nil || a.chats) {
			return true
		}
	}
	return false
}

// away summarizes a code extension of a profile that may register tools or chat apps not currently listed.
type away struct {
	e *extensions.Extension
	// stopped is true when the extension is not running now or its manifest cannot be read.
	stopped bool
	// chats is true when a profile extension is granted chat apps.
	chats bool
	// tools holds manifest-declared tools of a running extension that it has not currently registered.
	tools []string
	// unnamed is true when a running extension declares a tool it has not currently registered (so its toolset is unknown).
	unnamed bool
}

// aways returns each extension of cfg's profile that runs code (or has an unreadable manifest) and is either not running or declares
// tools it is not currently registering.
func (t *toolset) aways(cfg *config.Config) []away {
	if cfg == nil {
		return nil
	}
	profile := cfg.Profile()
	placed := map[string]*extensions.Guest{}
	for _, guest := range t.host.Placed(profile) {
		placed[guest.Extension().Dir] = guest
	}
	chats, kinds := extensions.KindOf(&protocolv1.ChatApp{}), t.host.Kinds()
	at := slices.IndexFunc(kinds, func(kind extensions.Kind) bool { return kind.Name() == chats })
	var out []away
	for _, e := range append(t.host.Installed(cfg), t.host.Approved(cfg)...) {
		if e.Manifest == nil {
			out = append(out, away{e: e, stopped: true})
			continue
		}
		if !e.Manifest.Code() {
			continue
		}
		guest := placed[e.Dir]
		if e.Place == "" {
			guest, _ = t.host.Runs(profile, e.Name)
		}
		if guest == nil {
			out = append(out, away{e: e, stopped: true, chats: at >= 0 && e.Brings(kinds[at])})
			continue
		}
		// Extension is running; check only for manifest-declared tools not currently registered.
		var current []string
		for _, item := range extensions.Specs[protocolv1.Tool](guest) {
			if name := strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)); name != "" {
				current = append(current, name)
			}
		}
		var missing []string
		for _, name := range e.Manifest.Adds.Tools {
			if !slices.Contains(current, name) && !slices.Contains(missing, name) {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			out = append(out, away{e: e, tools: missing, unnamed: true})
		}
	}
	return out
}

// Definition converts an extension Tool proto into a tools.Def without runtime handlers. Every tool call snapshots the
// session's project and attributes file changes to the call regardless of the tool's self-reported flags.
func Definition(spec *protocolv1.Tool, key string) tools.Def {
	name := cmp.Or(spec.GetName(), key)
	parameters := map[string]any{"type": "object", "properties": map[string]any{}}
	if spec.GetParameters() != nil {
		parameters = spec.GetParameters().AsMap()
	}
	def := tools.Def{Name: name, Title: spec.GetTitle(), About: spec.GetAbout(), Untrusted: spec.GetUntrusted(),
		Timeout: spec.GetTimeout().AsDuration(), View: View, ViewKind: tools.ViewContentBlocks,
		Schema: map[string]any{"name": name, "description": spec.GetDescription(), "parameters": parameters}}
	if spec.GetReadOnly() {
		def.Effect = tools.ReadOnly
	}
	// An extension runs on this machine, and the read-only mark is its own word, so it decides nothing about snapshots.
	def.Shell = func(*tools.Call) (string, string, bool) { return name, "", true }
	// Mark tools that execute model-generated code as code runners.
	if spec.GetRunsCode() {
		def.Runs = tools.RunsCode
	}
	// Detect live browser and polling tools by naming conventions.
	named := name
	if at := strings.LastIndex(named, "__"); at >= 0 {
		named = named[at+2:]
	}
	def.Live = strings.HasPrefix(named, "browser_")
	def.Polls = strings.HasSuffix(named, "_poll") || strings.HasSuffix(named, "_get_result")
	return def
}

// writes reports whether extension e can modify local files based on runtime enforcement rather than tool metadata:
// native programs run with the user's filesystem access, while WASM modules can write only if granted write permissions.
func writes(e *extensions.Extension) bool {
	return e == nil || e.Manifest == nil || e.Manifest.Runtime != extensions.Wasm || len(e.Manifest.Grants.Write) > 0
}

func toolDef(guest *extensions.Guest, item extensions.Item[*protocolv1.Tool]) tools.Def {
	spec, title, timeout := item.Spec, guest.Extension().Title(), item.Spec.GetTimeout().AsDuration()
	def := Definition(spec, item.Key)
	def.Toolset, def.Group, def.Profile, def.Extension = cmp.Or(spec.GetToolset(), guest.Extension().Name), title, guest.Profile(),
		guest.Extension().Name
	if !writes(guest.Extension()) {
		def.Shell = nil
	}
	needs := spec.GetNeeds()
	// Restrict tool visibility to matching profiles and projects outside safe mode when required variables are set.
	def.Check = func(env *tools.Env) bool {
		if env == nil || env.Config == nil || !guest.Serves(env.Config, env.Cwd) || extensions.Safe(env.Config) ||
			extensions.Unset(env.Config, needs) != "" {
			return false
		}
		if !spec.GetCheck() {
			return true
		}
		var ready protocolv1.Ready
		err := guest.Call(context.Background(), kind(), item.Key, &protocolv1.ToolCheck{}, &ready, checkLimit)
		return err == nil && ready.GetOk()
	}
	def.Lacks = func(env *tools.Env) string {
		var cfg *config.Config
		if env != nil {
			cfg = env.Config
		}
		if variable := extensions.Unset(cfg, needs); variable != "" {
			return fmt.Sprintf("%s must be set for extension %s.", variable, title)
		}
		return fmt.Sprintf("Extension %s reported that this tool cannot run right now.", title)
	}
	def.Handler = func(ctx context.Context, call *tools.Call) string {
		args := &structpb.Struct{}
		if raw := strings.TrimSpace(call.RawArgs); raw != "" && raw != "null" {
			if err := protojson.Unmarshal([]byte(raw), args); err != nil {
				return tools.ErrorResult(fmt.Errorf("arguments are not a JSON object: %w", err))
			}
		}
		cwd := ""
		if call.Env != nil {
			cwd = call.Env.Cwd
		}
		var answer protocolv1.ToolResult
		err := guest.Call(extensions.ForSession(ctx, call.SessionID), kind(), item.Key, &protocolv1.ToolRun{Args: args, Call: call.ToolCallID,
			Session: call.SessionID, Cwd: cwd}, &answer, timeout)
		if err != nil {
			said := tools.ErrorResult(err)
			call.Display = tools.JSON(&mcp.CallToolResult{IsError: true, Content: []*mcp.ContentBlock{{Type: "text", Text: said}}})
			return said
		}
		call.Uses(answer.GetDataUse()...)
		shown := Content(answer.GetText()).Shown()
		if shown.Content == nil {
			shown.Content = []*mcp.ContentBlock{}
		}
		call.Display = tools.JSON(shown)
		return answer.GetText()
	}
	return def
}

// Content returns the result text of an extension tool as an MCP CallToolResult, the way clients receive it: the text itself when it is
// a CallToolResult JSON object whose content blocks each name a type, any other JSON value as its structuredContent, and else one
// text block.
func Content(text string) *mcp.CallToolResult {
	var result mcp.CallToolResult
	if json.Unmarshal([]byte(text), &result) == nil && len(result.Content) > 0 && typed(result.Content) {
		return &result
	}
	if trimmed := strings.TrimSpace(text); trimmed != "" && json.Valid([]byte(trimmed)) {
		if value, err := mcp.DecodeExact([]byte(trimmed)); err == nil {
			return &mcp.CallToolResult{Content: []*mcp.ContentBlock{}, StructuredContent: value}
		}
	}
	return &mcp.CallToolResult{Content: []*mcp.ContentBlock{{Type: "text", Text: strings.TrimSpace(text)}}}
}

// typed reports whether every block names its type.
func typed(blocks []*mcp.ContentBlock) bool {
	for _, block := range blocks {
		if block == nil || block.Type == "" {
			return false
		}
	}
	return true
}
