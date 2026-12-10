// Tools the code of extensions registers, each offered to the sessions of its own profile, the extensions of a session's profile started
// before its tools are listed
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

// Kind of the tools of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.Tool{})

// Longest an extension may take to say whether its tool can run now
const checkLimit = 5 * time.Second

// View the app shows the calls of every tool of the extensions with, from the content of their results
const View = "extension"

type toolset struct {
	host *extensions.Extensions
	mu   sync.Mutex
	// Profiles whose extensions run code, the tools of their running ones offered
	profiles map[string]bool
}

func Register(registry *tools.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "tool", Spec: &protocolv1.Tool{}, Project: true}}})
	t := &toolset{host: kinds.Host(), profiles: map[string]bool{}}
	t.host.Listen(t.seen)
	registry.Register(t)
}

// Keeps the profile among those whose extensions run while any of them does, told whenever what its extensions registered changed, so a
// profile whose extensions all stopped, or that was deleted, is let go of
func (t *toolset) seen(profile string) {
	// Read under the lock, so of two changes told at once the one kept is the one read last
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.host.Running(profile))+len(t.host.Placed(profile)) > 0 {
		t.profiles[profile] = true
	} else {
		delete(t.profiles, profile)
	}
}

// Starts the extensions of the session's profile, and those of the project it works in once the user allowed each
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

// The tool an extension registered as the model reads it and the app shows it, named as its spec names it, otherwise by its key: its
// schema, its title and what it does, whether it only reads, whether what it returns comes from outside, whether it runs code the model
// writes and its time limit. No handler, check or toolset, which the kind it came with sets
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
	// One the extension says runs code the model writes goes with the terminal, as the code tools of icebath do
	if spec.GetRunsCode() {
		def.Runs = tools.RunsCode
	}
	// A tool named as a browser driver drives a live page, and one named as a poller is polled, as the conventions of tool names say
	named := name
	if at := strings.LastIndex(named, "__"); at >= 0 {
		named = named[at+2:]
	}
	def.Live = strings.HasPrefix(named, "browser_")
	def.Polls = strings.HasSuffix(named, "_poll") || strings.HasSuffix(named, "_get_result")
	return def
}

func toolDef(guest *extensions.Guest, item extensions.Item[*protocolv1.Tool]) tools.Def {
	spec, title, timeout := item.Spec, guest.Extension().Title(), item.Spec.GetTimeout().AsDuration()
	def := Definition(spec, item.Key)
	def.Toolset, def.Group, def.Profile, def.Extension = cmp.Or(spec.GetToolset(), guest.Extension().Name), title, guest.Profile(),
		guest.Extension().Name
	needs := spec.GetNeeds()
	// Offered only to the sessions of the extension's own profile, those of a project's extension only to the sessions working in it,
	// outside safe mode, with the variables it needs set
	def.Check = func(env *tools.Env) bool {
		if env == nil || env.Config == nil || !guest.Serves(env.Config, env.Cwd) || extensions.Safe(env.Config) ||
			extensions.Unset(env.Config, needs) != "" {
			return false
		}
		if !spec.GetCheck() {
			return true
		}
		var ready protocolv1.Ready
		err := guest.Call(context.Background(), kind, item.Key, &protocolv1.ToolCheck{}, &ready, checkLimit)
		return err == nil && ready.GetOk()
	}
	def.Lacks = func(env *tools.Env) string {
		var cfg *config.Config
		if env != nil {
			cfg = env.Config
		}
		if variable := extensions.Unset(cfg, needs); variable != "" {
			return fmt.Sprintf("It needs %s set, which the extension %s reads.", variable, title)
		}
		return fmt.Sprintf("The extension %s says it can't run now.", title)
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
		err := guest.Call(ctx, kind, item.Key, &protocolv1.ToolRun{Args: args, Call: call.ToolCallID, Session: call.SessionID, Cwd: cwd}, &answer,
			timeout)
		if err != nil {
			return tools.ErrorResult(err)
		}
		call.Uses(answer.GetDataUse()...)
		return answer.GetText()
	}
	return def
}
