// Package tools exposes custom tools registered by profile and project extensions to matching sessions.
package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// kind is the extension protocol identifier for tools.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Tool{}) })

// checkLimit is the timeout for extension tool availability checks.
const checkLimit = 5 * time.Second

// View is the UI view name for extension tool calls.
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

// Definition converts an extension Tool proto into a tools.Def without runtime handlers. Every tool call snapshots the
// session's project and attributes file changes to the call regardless of the tool's self-reported flags.
func Definition(spec *protocolv1.Tool, key string) tools.Def {
	name := cmp.Or(spec.GetName(), key)
	parameters := map[string]any{"type": "object", "properties": map[string]any{}}
	if spec.GetParameters() != nil {
		parameters = spec.GetParameters().AsMap()
	}
	def := tools.Def{Name: name, Title: spec.GetTitle(), About: spec.GetAbout(), Untrusted: spec.GetUntrusted(),
		Timeout: spec.GetTimeout().AsDuration(), View: View,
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
		err := guest.Call(extensions.ForSession(ctx, call.SessionID), kind(), item.Key, &protocolv1.ToolRun{Args: args, Call: call.ToolCallID, Session: call.SessionID, Cwd: cwd}, &answer,
			timeout)
		if err != nil {
			return tools.ErrorResult(err)
		}
		call.Uses(answer.GetDataUse()...)
		return answer.GetText()
	}
	return def
}
