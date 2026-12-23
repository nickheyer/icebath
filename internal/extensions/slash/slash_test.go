package slash

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsserver "github.com/lotekrelay/icebath/v2/internal/extensions/server"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// sundial is a built-in widget that shows the place it was opened with.
type sundial struct{}

func (sundial) Runtimes() []extensions.Runtime { return nil }
func (sundial) Kinds() []extensions.Kind       { return nil }

func (sundial) Builtins(*config.Config) []extensions.Builtin {
	return []extensions.Builtin{{Spec: &protocolv1.Widget{Id: "sundial", Help: "Shows the sun", Usage: "[place]"},
		Serve: func(_ context.Context, _ *config.Config, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.WidgetOpen:
				data, err := json.Marshal(asked.GetArgument())
				return &protocolv1.WidgetState{State: data, Open: asked.GetArgument() != ""}, err
			case *protocolv1.WidgetRender:
				var place string
				json.Unmarshal(asked.GetState(), &place)
				return &protocolv1.WidgetView{Lines: []*protocolv1.WidgetLine{{Spans: []*protocolv1.Span{{Text: "Sun over " + place}}}}}, nil
			}
			return nil, nil
		}}}
}

// TestWidgetCommandOpensTheWidgetOrAnswersWithIt verifies a widget's slash command asks the caller's client to open the widget of its
// extension and key with the whole argument, answers a client that shows widgets with nothing more, and answers any other client with
// the widget rendered as text, or its usage line when the widget does not open.
func TestWidgetCommandOpensTheWidgetOrAnswersWithIt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	host.Register(sundial{})
	checks := doctor.New(cfg)
	srv := server.New(cfg)
	verbs := extensionsserver.Register(srv, cfg, host, checks, doctorserver.Register(srv, cfg, checks))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		tm.Close()
		cfg.Close()
	})
	var command slash.Command
	for _, c := range (commands{verbs: verbs}).Commands(cfg) {
		if c.Name == "sundial" {
			command = c
		}
	}
	if command.Run == nil {
		t.Fatal("no /sundial command")
	}
	if command.Usage != "[place]" || command.Extra || !command.Sessionless || !command.ReadOnly || command.LocalOnly {
		t.Errorf("/sundial = %+v, want usage [place], built in, sessionless, read-only and offered everywhere", command)
	}
	if command.UiAction == nil || command.UiAction.Kind != slash.UiActionOpenWidget || command.UiAction.Target != "sundial" ||
		command.UiAction.Extension != extensions.Itself {
		t.Errorf("/sundial UiAction = %+v, want OpenWidget(%s, sundial)", command.UiAction, extensions.Itself)
	}

	shows := &slash.Call{Argument: " Paris ", Config: cfg, Platform: "desktop",
		Client: surface.Client{Features: []string{extensionsserver.WidgetsFeature}}}
	said, err := command.Run(t.Context(), shows)
	if err != nil || said != "" {
		t.Errorf("/sundial Paris for a client that shows widgets = %q, %v, want nothing more than the widget to open", said, err)
	}
	if action := shows.UiAction; action == nil || action.Kind != slash.UiActionOpenWidget || action.Target != "sundial" ||
		action.Extension != extensions.Itself || action.Argument != "Paris" {
		t.Errorf("/sundial Paris asked the client for %+v, want the widget opened with Paris", action)
	}

	plain := &slash.Call{Argument: "Paris", Config: cfg, Platform: "chatapp-a"}
	said, err = command.Run(t.Context(), plain)
	if err != nil || !strings.Contains(said, "Sun over Paris") || !strings.HasPrefix(said, "```") {
		t.Errorf("/sundial Paris from a chat app = %q, %v, want the widget as text", said, err)
	}
	if said, err := command.Run(t.Context(), &slash.Call{Config: cfg, Platform: "chatapp-a"}); err != nil || said != "Usage: /sundial [place]" {
		t.Errorf("/sundial with no place = %q, %v, want the usage line", said, err)
	}
}
