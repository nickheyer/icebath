package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// claimProbe registers the commands, quick commands and pre_command hook the claim rule tests send, and records what the session's
// stored surface was as each command ran and as each hook delivery was made.
type claimProbe struct {
	w     *windowRig
	ran   chan ranAt
	heard chan ranAt
	// programs is where the test commands that need a program (/askpoke, /askpeek, /askstop, /askskill) install it on demand. No
	// store holds the program, so each install asks first.
	programs *packages.Packages
	// asked gets what each of those installs came to.
	asked chan error
	// quicks is the profile's quick commands as the rig set them, which the hook writes again with one of them changed.
	quicks map[string]any
	// stopped is set when a running reply is asked to stop.
	stopped atomic.Bool
}

// requick makes the quick command name one of kind that runs or stands for command, as a person changing it in the settings would
// while the command's hooks still run.
func (p *claimProbe) requick(name, kind, command string) error {
	quicks := maps.Clone(p.quicks)
	quicks[name] = map[string]any{"type": kind, "command": command}
	return p.w.cfg.In("default").Set(agentconfig.QuickCommands, quicks)
}

// ranAt is a command run or a hook delivery: the command's name, the surface the stored session was on then, and for a hook delivery
// the platform the hook was told the command came from.
type ranAt struct {
	name, surface, told string
}

// stored returns the surface the stored session is on.
func (p *claimProbe) stored() string {
	session, err := p.w.store.Get(context.Background(), p.w.id)
	if err != nil {
		return "unread: " + err.Error()
	}
	return platformOf(session)
}

func (p *claimProbe) Commands(cfg *config.Config) []slash.Command {
	ran := func(name string) func(context.Context, *slash.Call) (string, error) {
		return func(context.Context, *slash.Call) (string, error) {
			p.ran <- ranAt{name: name, surface: p.stored()}
			return name + " ran", nil
		}
	}
	// A skill that does not load where it was sent refuses itself as it runs (skills/slash invoke, design/slash impeccable).
	unloaded := func(name string) func(context.Context, *slash.Call) (string, error) {
		return func(context.Context, *slash.Call) (string, error) {
			p.ran <- ranAt{name: name, surface: p.stored()}
			return "", fmt.Errorf("/%s is disabled in this app. Enable it in /skills.", name)
		}
	}
	// A command that needs a program installs it on demand, as a command that installs a missing dependency does: the install asks
	// whoever the command's prompts are asked of whether the program may be downloaded.
	install := func(ctx context.Context, call *slash.Call) error {
		_, err := p.programs.Ensure(ctx, call.Config, claimProgram, packages.Ensuring{})
		p.asked <- err
		return err
	}
	asks := func(ctx context.Context, call *slash.Call) (string, error) {
		return "", install(ctx, call)
	}
	return append([]slash.Command{
		{Name: "poke", Help: "Mutating test command", Run: ran("poke")},
		{Name: "failpoke", Help: "Mutating test command whose own run refuses it", Run: func(context.Context, *slash.Call) (string, error) {
			p.ran <- ranAt{name: "failpoke", surface: p.stored()}
			return "", fmt.Errorf("Usage: /failpoke <thing>")
		}},
		// A command another client takes the session from as it runs, before it queues text for the model as /btw or /queue does.
		{Name: "oncepoke", Help: "Mutating test command another client takes the session from as it runs", Run: func(ctx context.Context,
			call *slash.Call) (string, error) {
			p.ran <- ranAt{name: "oncepoke", surface: p.stored()}
			r, err := p.w.a.run(call.SessionID)
			if err != nil {
				return "", err
			}
			if err := p.w.a.takeUp(ctx, r, "web"); err != nil {
				return "", err
			}
			return "", p.w.a.Submit(ctx, call.SessionID, "Follow up on the test.", "/oncepoke")
		}},
		{Name: "askpoke", Help: "Mutating test command that installs a program it needs", Run: asks},
		{Name: "askpeek", Help: "Read-only test command that installs a program it needs", ReadOnly: true, Run: asks},
		{Name: "askstop", Help: "Mutating test command that stops a running reply and installs a program it needs", Busy: slash.BusyStop,
			Run: asks},
		// A skill that installs a program it needs as it loads, and submits what it loaded once the program is there.
		{Name: "askskill", Help: "Test skill that installs a program it needs as it loads", Skill: true, Run: func(ctx context.Context,
			call *slash.Call) (string, error) {
			if err := install(ctx, call); err != nil {
				return "", err
			}
			return "", p.w.a.Submit(ctx, call.SessionID, "Follow the test skill.", "/askskill")
		}},
		{Name: "hookask", Help: "Mutating test command whose hook installs a program it needs", Run: ran("hookask")},
		{Name: "rwask", Help: "Test command a hook rewrites into /askpoke", Run: ran("rwask")},
		{Name: "rwaskpeek", Help: "Read-only test command a hook rewrites into /askpoke", ReadOnly: true, Run: ran("rwaskpeek")},
		{Name: "peekpoke", Help: "Read-only test command", ReadOnly: true, Run: ran("peekpoke")},
		{Name: "localpoke", Help: "Mutating test command offered only in icebath's own clients", LocalOnly: true, Run: ran("localpoke")},
		{Name: "chatpoke", Help: "Mutating test command chat apps get only with its setting on", ChatGate: "claimtest.chat_gate",
			Run: ran("chatpoke")},
		{Name: "needpoke", Help: "Mutating test command done by a client feature", Needs: []string{"claimtest.feature"},
			Run: ran("needpoke")},
		{Name: "formpoke", Help: "Mutating test command with a form of its own", Usage: "[--hard]",
			Forms: []slash.Form{{Key: "formpoke-hard", Flag: "--hard", Usage: "--hard"}}, Run: ran("formpoke")},
		{Name: "idlepoke", Help: "Mutating test command that waits for an idle session", Busy: slash.BusyIdle, Run: ran("idlepoke")},
		{Name: "stoppoke", Help: "Mutating test command that stops a running reply", Busy: slash.BusyStop, Run: ran("stoppoke")},
		{Name: "skillon", Help: "Test skill that loads", Skill: true, Run: func(ctx context.Context, call *slash.Call) (string, error) {
			p.ran <- ranAt{name: "skillon", surface: p.stored()}
			if err := p.w.a.Submit(ctx, call.SessionID, "Follow the test skill.", "/skillon"); err != nil {
				return "", err
			}
			p.ran <- ranAt{name: "skillon submitted", surface: p.stored()}
			return "", nil
		}},
		// A skill turned off in code editors on its own, and one whose refusal no listing names, such as /impeccable turned off in the
		// app or a bundle none of whose skills loads there.
		{Name: "skilloff", Help: "Test skill turned off in code editors", Skill: true, Off: []string{"acp"}, Run: unloaded("skilloff")},
		{Name: "skillself", Help: "Test skill that does not load here", Skill: true, Run: unloaded("skillself")},
		{Name: "rwpeek", Help: "Read-only test command a hook rewrites into /poke", ReadOnly: true, Run: ran("rwpeek")},
		{Name: "blockpoke", Help: "Test command a hook blocks", Run: ran("blockpoke")},
		{Name: "handlepoke", Help: "Test command a hook handles", Run: ran("handlepoke")},
		{Name: "rwpoke", Help: "Test command a hook rewrites into /poke", Run: ran("rwpoke")},
		{Name: "rwunknown", Help: "Test command a hook rewrites into no command", Run: ran("rwunknown")},
		{Name: "rwlocal", Help: "Test command a hook rewrites into /localpoke", Run: ran("rwlocal")},
	}, p.w.a.Quicks(cfg)...)
}

func (p *claimProbe) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{{
		Point: hooks.PreCommand,
		Name:  "test-claim-rule",
		Owner: "test",
		Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			cmd, ok := event.(hooks.Command)
			if !ok {
				return nil, nil
			}
			told := ""
			if cmd.Platform != nil {
				told = *cmd.Platform
			}
			p.heard <- ranAt{name: cmd.Name, surface: p.stored(), told: told}
			rewrite := func(to string) *hooks.Result {
				return &hooks.Result{Action: hooks.Rewrite, Set: map[string]string{"command": to}}
			}
			switch cmd.Name {
			case "blockpoke":
				return &hooks.Result{Action: hooks.Block, Message: "Not here."}, nil
			case "handlepoke":
				return &hooks.Result{Action: hooks.Handled, Message: "The hook did it."}, nil
			case "rwpoke", "rwpeek":
				return rewrite("poke"), nil
			case "rwunknown":
				return rewrite("nosuchpoke"), nil
			case "rwlocal":
				return rewrite("localpoke"), nil
			case "rwask", "rwaskpeek":
				return rewrite("askpoke"), nil
			case "qflipexec":
				// The quick command, sent as one that runs a shell command, is made to stand for a read-only command meanwhile.
				return nil, p.requick("qflipexec", agentconfig.QuickAlias, "/peekpoke")
			case "qflipalias":
				// The quick command, sent as one that stands for a read-only command, is made to run a shell command meanwhile.
				return nil, p.requick("qflipalias", agentconfig.QuickExec, "true")
			case "hookask":
				// A hook that needs a program installs it on demand too, and asks whoever the command it was run for asks.
				_, err := p.programs.Ensure(ctx, p.w.cfg.In("default"), claimProgram, packages.Ensuring{})
				p.asked <- err
			}
			return nil, nil
		},
	}}
}

// claimProgram is the program the test commands that need one install on demand.
const claimProgram = "claimtest-program"

// claimPrograms declares claimProgram, which no store holds, so an install of it on demand always asks before it downloads.
type claimPrograms struct{}

func (claimPrograms) Packages() []packages.Package {
	return []packages.Package{{Name: claimProgram, About: "A program the claim test commands need", Feature: "Claim tests",
		Optional: true}}
}

func (claimPrograms) Extras() []packages.Extra { return nil }

// drain returns what ch holds now.
func drain(ch chan ranAt) []ranAt {
	var got []ranAt
	for {
		select {
		case one := <-ch:
			got = append(got, one)
		default:
			return got
		}
	}
}

// claimRig is a session held by a window on tui, with the claim test commands and hook registered and these quick commands: qpoke,
// qpeek, qlocal, qidle, qskillon, qskilloff, qskillself and qblock standing for /poke, /peekpoke, /localpoke, /idlepoke, /skillon,
// /skilloff, /skillself and /blockpoke, qqpoke standing for qpoke, qexec running a shell command, qqexec standing for qexec, qtypo
// standing for /nosuchpoke, which names no command, qtext standing for "/42 is the answer", which names none either and is text for
// the model, qodd of a kind that is neither exec nor alias, poke standing for /peekpoke, which the built-in /poke hides, qask
// standing for /askpoke, qhookask standing for /hookask, qflipexec running a shell command and qflipalias standing for /peekpoke, each
// of which the hook makes the other kind while it runs. Each of stores wraps the rig's session store in a store of the test's own, put
// in place before the session is loaded: from then on the session's own work reads the stores too, and they are not registered under
// a lock.
func claimRig(t *testing.T, stores ...func(sessions.Store) sessions.Registrant) (*claimProbe, *run) {
	t.Helper()
	ctx := t.Context()
	w := newWindowRig(t)
	p := &claimProbe{w: w, ran: make(chan ranAt, 16), heard: make(chan ranAt, 16), programs: packages.New(w.cfg),
		asked: make(chan error, 4)}
	p.programs.Register(claimPrograms{})
	w.a.slash.Register(p)
	w.hooks.Register(p)
	alias := func(target string) map[string]any {
		return map[string]any{"type": agentconfig.QuickAlias, "command": target}
	}
	exec := map[string]any{"type": agentconfig.QuickExec, "command": "true"}
	// A kind the settings do not offer reaches the quick command through a variable, as one written by hand would.
	t.Setenv("ICEBATH_CLAIMTEST_KIND", "macro")
	// Programs are offered for download when needed, and looked for in the test's own folder, whatever the environment the tests run
	// in says, so an install asks first and reads nobody's programs.
	t.Setenv("ICEBATH_LAZY_INSTALLS", "true")
	t.Setenv(packages.RuntimeDirEnv, "")
	p.quicks = map[string]any{
		"qpoke": alias("/poke"), "qpeek": alias("/peekpoke"), "qlocal": alias("/localpoke"), "qidle": alias("/idlepoke"),
		"qskillon": alias("/skillon"), "qskilloff": alias("/skilloff"), "qskillself": alias("/skillself"), "qblock": alias("/blockpoke"),
		"qqpoke": alias("/qpoke"), "qexec": exec, "qqexec": alias("/qexec"),
		"qtypo": alias("/nosuchpoke"), "qtext": alias("/42 is the answer"), "poke": alias("/peekpoke"), "qask": alias("/askpoke"),
		"qodd":      map[string]any{"type": "${ICEBATH_CLAIMTEST_KIND}", "command": "/poke"},
		"qflipexec": exec, "qflipalias": alias("/peekpoke"), "qhookask": alias("/hookask"),
	}
	if err := w.cfg.In("default").Set(agentconfig.QuickCommands, p.quicks); err != nil {
		t.Fatal(err)
	}
	for _, wrap := range stores {
		w.a.sessions.Register(wrap(w.store))
	}
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder, r.surface = windowA, "tui"
	r.mu.Unlock()
	tui := "tui"
	if err := w.store.Update(ctx, w.id, sessions.Change{Surface: &tui}); err != nil {
		t.Fatal(err)
	}
	return p, r
}

// busyFor marks r as running a reply until the test ends. A stop asked of the reply is recorded and ends it.
func (p *claimProbe) busyFor(t *testing.T, r *run) {
	t.Helper()
	r.mu.Lock()
	r.markBusy(true)
	r.stop = func() {
		// halts calls this with r.mu held.
		p.stopped.Store(true)
		r.markBusy(false)
	}
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.markBusy(false)
		r.stop = nil
		r.mu.Unlock()
	})
}

// replyEnded waits for the reply a command started to end, so it outlives nothing of the test.
func replyEnded(t *testing.T, r *run) {
	t.Helper()
	select {
	case <-r.idled():
	case <-t.Context().Done():
		t.Fatal("the reply the command started never ended")
	}
}

// claimRow is one kind of command and what it must come to: the commands that ran, the hook deliveries, and the surface the session is
// on afterwards. Each command that ran comes with the surface the stored session was on as it started, and each hook delivery with the
// surface the session was on and the platform the hook was told. In the surface afterwards, tui is the one it was on, with the window
// that held it still holding it.
type claimRow struct {
	name string
	sent writing
	// The command is sent while a reply runs.
	busy bool
	// The sender asks for the command's answer.
	answered bool
	ran      []ranAt
	heard    []ranAt
	claims   string
	// The quick command runs a shell command, whose answer is posted to the session afterwards.
	exec bool
}

// The rule a slash command follows on the session's surface, one row per kind of line that reaches wroteRun: a command claims the
// session for the surface it came from, as a message does, only when it runs and changes the session. The claim is made after the
// pre_command hooks, which are told the command came from where it was sent, and before the command's own run, so what the command asks
// is asked there. A skill, which refuses itself as it loads when it is turned off where it was sent, claims it as it submits what it
// loaded. A quick command that stands for another claims nothing itself: its target claims the session for the surface the quick
// command came from, as it would have if it had been typed there.
func TestTheClaimRule(t *testing.T) {
	heard := func(name, told string) ranAt { return ranAt{name: name, surface: "tui", told: told} }
	rows := []claimRow{
		{name: "a mutating command claims the session for its surface before it runs",
			sent: writing{text: "/poke", surface: "acp"}, answered: true,
			ran: []ranAt{{name: "poke", surface: "acp"}}, heard: []ranAt{heard("poke", "acp")}, claims: "acp"},
		{name: "a mutating command a live voice session delegated claims the session for voice-live",
			sent: writing{text: "/poke", surface: "voice-live"}, answered: true,
			ran: []ranAt{{name: "poke", surface: "voice-live"}}, heard: []ranAt{heard("poke", "voice-live")}, claims: "voice-live"},
		{name: "a mutating command whose own run refuses it claims the session, since it ran",
			sent: writing{text: "/failpoke", surface: "acp"}, answered: true,
			ran: []ranAt{{name: "failpoke", surface: "acp"}}, heard: []ranAt{heard("failpoke", "acp")}, claims: "acp"},
		{name: "a mutating command sent from no surface claims nothing",
			sent: writing{text: "/poke", derived: true, app: "chatapp-a"},
			ran:  []ranAt{{name: "poke", surface: "tui"}}, heard: []ranAt{heard("poke", "chatapp-a")}, claims: "tui"},
		{name: "a mutating command sent from no surface or app claims nothing, and its hooks are told the surface the session is on",
			sent: writing{text: "/poke"}, answered: true,
			ran: []ranAt{{name: "poke", surface: "tui"}}, heard: []ranAt{heard("poke", "tui")}, claims: "tui"},
		{name: "a read-only command claims nothing",
			sent: writing{text: "/peekpoke", surface: "acp"}, answered: true,
			ran: []ranAt{{name: "peekpoke", surface: "tui"}}, heard: []ranAt{heard("peekpoke", "acp")}, claims: "tui"},
		{name: "a read-only command posted as a notice claims nothing",
			sent: writing{text: "/peekpoke", surface: "acp", notify: true}, answered: true,
			ran: []ranAt{{name: "peekpoke", surface: "tui"}}, heard: []ranAt{heard("peekpoke", "acp")}, claims: "tui"},
		{name: "a command a hook blocks claims nothing",
			sent: writing{text: "/blockpoke", surface: "acp"}, answered: true,
			heard: []ranAt{heard("blockpoke", "acp")}, claims: "tui"},
		{name: "a command a hook handles claims nothing",
			sent:  writing{text: "/handlepoke", surface: "acp"},
			heard: []ranAt{heard("handlepoke", "acp")}, claims: "tui"},
		{name: "a command a hook rewrites claims the session as the command it became",
			sent: writing{text: "/rwpoke", surface: "acp"}, answered: true,
			ran: []ranAt{{name: "poke", surface: "acp"}}, heard: []ranAt{heard("rwpoke", "acp")}, claims: "acp"},
		{name: "a command a hook rewrites into no command claims nothing",
			sent: writing{text: "/rwunknown", surface: "acp"}, answered: true,
			heard: []ranAt{heard("rwunknown", "acp")}, claims: "tui"},
		{name: "a command a hook rewrites into no command claims nothing when its answer is posted",
			sent:  writing{text: "/rwunknown", surface: "acp"},
			heard: []ranAt{heard("rwunknown", "acp")}, claims: "tui"},
		{name: "a read-only command a hook rewrites into a mutating one claims the session",
			sent: writing{text: "/rwpeek", surface: "acp"}, answered: true,
			ran: []ranAt{{name: "poke", surface: "acp"}}, heard: []ranAt{heard("rwpeek", "acp")}, claims: "acp"},
		{name: "a command a hook rewrites into one refused here claims nothing",
			sent: writing{text: "/rwlocal", surface: "acp"}, answered: true,
			heard: []ranAt{heard("rwlocal", "acp")}, claims: "tui"},
		{name: "a command not offered on its surface claims nothing",
			sent: writing{text: "/localpoke", surface: "acp"}, answered: true,
			heard: []ranAt{heard("localpoke", "acp")}, claims: "tui"},
		{name: "a command turned off for chat apps claims nothing",
			sent: writing{text: "/chatpoke", surface: "chatapp-a"}, answered: true,
			heard: []ranAt{heard("chatpoke", "chatapp-a")}, claims: "tui"},
		{name: "a command needing a feature the client lacks claims nothing",
			sent: writing{text: "/needpoke", surface: "acp"}, answered: true,
			heard: []ranAt{heard("needpoke", "acp")}, claims: "tui"},
		{name: "a form the sender has no permission for claims nothing",
			sent: writing{text: "/formpoke --hard", surface: "acp", commands: []string{"formpoke"}}, answered: true,
			heard: []ranAt{heard("formpoke", "acp")}, claims: "tui"},
		{name: "the plain form the sender may run claims the session",
			sent: writing{text: "/formpoke", surface: "acp", commands: []string{"formpoke"}}, answered: true,
			ran: []ranAt{{name: "formpoke", surface: "acp"}}, heard: []ranAt{heard("formpoke", "acp")}, claims: "acp"},
		{name: "an indirect command the sender has no permission for claims nothing",
			sent: writing{text: "/poke", surface: "acp", derived: true, commands: []string{"peekpoke"}}, answered: true,
			heard: []ranAt{heard("poke", "acp")}, claims: "tui"},
		{name: "a command that waits for an idle session claims nothing while a reply runs",
			sent: writing{text: "/idlepoke", surface: "acp"}, busy: true, answered: true,
			heard: []ranAt{heard("idlepoke", "acp")}, claims: "tui"},
		{name: "a command that stops the reply, refused to its sender, neither stops it nor claims the session",
			sent: writing{text: "/stoppoke", surface: "acp", derived: true, commands: []string{"peekpoke"}}, busy: true, answered: true,
			heard: []ranAt{heard("stoppoke", "acp")}, claims: "tui"},
		{name: "a command that stops the reply claims the session once the reply stopped",
			sent: writing{text: "/stoppoke", surface: "acp"}, busy: true, answered: true,
			ran: []ranAt{{name: "stoppoke", surface: "acp"}}, heard: []ranAt{heard("stoppoke", "acp")}, claims: "acp"},
		{name: "a skill that loads claims the session as it submits what it loaded",
			sent: writing{text: "/skillon", surface: "acp"}, answered: true,
			ran:   []ranAt{{name: "skillon", surface: "tui"}, {name: "skillon submitted", surface: "acp"}},
			heard: []ranAt{heard("skillon", "acp")}, claims: "acp"},
		{name: "a skill turned off on its surface claims nothing",
			sent: writing{text: "/skilloff", surface: "acp"}, answered: true,
			ran: []ranAt{{name: "skilloff", surface: "tui"}}, heard: []ranAt{heard("skilloff", "acp")}, claims: "tui"},
		{name: "a skill that does not load where it was sent claims nothing, though no listing names it off",
			sent: writing{text: "/skillself", surface: "acp"}, answered: true,
			ran: []ranAt{{name: "skillself", surface: "tui"}}, heard: []ranAt{heard("skillself", "acp")}, claims: "tui"},
		{name: "a quick command standing for a mutating command claims the session for its surface through its target",
			sent: writing{text: "/qpoke", surface: "web"}, answered: true,
			ran:   []ranAt{{name: "poke", surface: "web"}},
			heard: []ranAt{heard("qpoke", "web"), heard("poke", "web")}, claims: "web"},
		{name: "a quick command standing for a quick command claims the session as the last target would",
			sent: writing{text: "/qqpoke", surface: "web"}, answered: true,
			ran:   []ranAt{{name: "poke", surface: "web"}},
			heard: []ranAt{heard("qqpoke", "web"), heard("poke", "web")}, claims: "web"},
		{name: "a quick command standing for a read-only command claims nothing",
			sent: writing{text: "/qpeek", surface: "web"}, answered: true,
			ran:   []ranAt{{name: "peekpoke", surface: "tui"}},
			heard: []ranAt{heard("qpeek", "web"), heard("peekpoke", "web")}, claims: "tui"},
		{name: "a quick command standing for a command not offered on its surface claims nothing",
			sent: writing{text: "/qlocal", surface: "acp"}, answered: true,
			heard: []ranAt{heard("qlocal", "acp"), heard("localpoke", "acp")}, claims: "tui"},
		{name: "a quick command standing for a command offered on its surface claims the session for it",
			sent: writing{text: "/qlocal", surface: "web"}, answered: true,
			ran:   []ranAt{{name: "localpoke", surface: "web"}},
			heard: []ranAt{heard("qlocal", "web"), heard("localpoke", "web")}, claims: "web"},
		{name: "a quick command standing for a command that waits for an idle session claims nothing while a reply runs",
			sent: writing{text: "/qidle", surface: "acp"}, busy: true, answered: true,
			heard: []ranAt{heard("qidle", "acp"), heard("idlepoke", "acp")}, claims: "tui"},
		{name: "a quick command standing for a command a hook blocks claims nothing",
			sent: writing{text: "/qblock", surface: "acp"}, answered: true,
			heard: []ranAt{heard("qblock", "acp"), heard("blockpoke", "acp")}, claims: "tui"},
		{name: "a quick command standing for a skill that loads claims the session as the skill submits",
			sent: writing{text: "/qskillon", surface: "web"}, answered: true,
			ran:   []ranAt{{name: "skillon", surface: "tui"}, {name: "skillon submitted", surface: "web"}},
			heard: []ranAt{heard("qskillon", "web"), heard("skillon", "web")}, claims: "web"},
		{name: "a quick command standing for a skill turned off on its surface claims nothing",
			sent: writing{text: "/qskilloff", surface: "acp"}, answered: true,
			ran:   []ranAt{{name: "skilloff", surface: "tui"}},
			heard: []ranAt{heard("qskilloff", "acp"), heard("skilloff", "acp")}, claims: "tui"},
		{name: "a quick command standing for a skill that does not load claims nothing",
			sent: writing{text: "/qskillself", surface: "acp"}, answered: true,
			ran:   []ranAt{{name: "skillself", surface: "tui"}},
			heard: []ranAt{heard("qskillself", "acp"), heard("skillself", "acp")}, claims: "tui"},
		{name: "a quick command that runs a shell command claims the session before it runs",
			sent: writing{text: "/qexec", surface: "acp"}, answered: true, exec: true,
			heard: []ranAt{heard("qexec", "acp")}, claims: "acp"},
		{name: "a quick command standing for one that runs a shell command claims the session for its surface",
			sent: writing{text: "/qqexec", surface: "web"}, answered: true, exec: true,
			heard: []ranAt{heard("qqexec", "web"), heard("qexec", "web")}, claims: "web"},
		{name: "a quick command of a kind that is neither exec nor alias claims nothing, since it is refused",
			sent: writing{text: "/qodd", surface: "acp"}, answered: true,
			heard: []ranAt{heard("qodd", "acp")}, claims: "tui"},
		// A quick command claims the session by the kind it runs as: the kind it had when the line was taken, whatever the settings
		// were changed to while its hooks ran.
		{name: "a quick command that runs a shell command claims the session, though made to stand for a read-only command meanwhile",
			sent: writing{text: "/qflipexec", surface: "acp"}, answered: true, exec: true,
			heard: []ranAt{heard("qflipexec", "acp")}, claims: "acp"},
		{name: "a quick command standing for a read-only command claims nothing, though made to run a shell command meanwhile",
			sent: writing{text: "/qflipalias", surface: "acp"}, answered: true,
			ran:   []ranAt{{name: "peekpoke", surface: "tui"}},
			heard: []ranAt{heard("qflipalias", "acp"), heard("peekpoke", "acp")}, claims: "tui"},
		{name: "a quick command standing for a mistyped command, posted to the session, claims it for its surface as a message does",
			sent:  writing{text: "/qtypo", surface: "web"},
			heard: []ranAt{heard("qtypo", "web")}, claims: "web"},
		{name: "a quick command standing for a mistyped command whose answer the sender takes claims nothing",
			sent: writing{text: "/qtypo", surface: "web"}, answered: true,
			heard: []ranAt{heard("qtypo", "web")}, claims: "tui"},
		{name: "a quick command standing for text for the model claims the session for its surface as a message does",
			sent: writing{text: "/qtext", surface: "web"}, answered: true,
			heard: []ranAt{heard("qtext", "web")}, claims: "web"},
		{name: "a mistyped command posted to the session claims it as a message does",
			sent: writing{text: "/nosuchpoke", surface: "web"}, claims: "web"},
		{name: "a mistyped command whose answer the sender takes claims nothing",
			sent: writing{text: "/nosuchpoke", surface: "web"}, answered: true, claims: "tui"},
		{name: "a mistyped command sent from no surface claims nothing",
			sent: writing{text: "/nosuchpoke"}, claims: "tui"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			ctx := t.Context()
			writes := &surfaceWrites{}
			p, r := claimRig(t, writes.over)
			if row.busy {
				p.busyFor(t, r)
			}
			var notices chan *agentv1.WatchResponse
			if row.exec {
				notices = make(chan *agentv1.WatchResponse, 32)
				r.mu.Lock()
				r.watchers[notices] = nil
				r.mu.Unlock()
				t.Cleanup(func() {
					r.mu.Lock()
					delete(r.watchers, notices)
					r.mu.Unlock()
				})
			}
			sent := row.sent
			if row.answered {
				sent.outcome = &commandOutcome{}
			}
			if err := p.w.a.wrote(ctx, p.w.id, sent); err != nil {
				t.Fatalf("wrote(%s) = %v", sent.text, err)
			}
			if row.exec {
				// The shell command's answer is posted once it ran.
				for posted := false; !posted; {
					select {
					case event := <-notices:
						posted = noticeText(event) != ""
					case <-ctx.Done():
						t.Fatal("the quick command's answer was never posted")
					}
				}
			}
			if !row.busy {
				replyEnded(t, r)
			}
			if got := drain(p.ran); !slices.Equal(got, row.ran) {
				t.Errorf("ran %v, want %v", got, row.ran)
			}
			if got := drain(p.heard); !slices.Equal(got, row.heard) {
				t.Errorf("the pre_command hook heard %v, want %v", got, row.heard)
			}
			if got := p.stored(); got != row.claims {
				t.Errorf("the stored session is on %q, want %q", got, row.claims)
			}
			r.mu.Lock()
			holder, surfaced := r.holder, r.surface
			r.mu.Unlock()
			if surfaced != row.claims {
				t.Errorf("the session is on %q, want %q", surfaced, row.claims)
			}
			if row.claims == "tui" && holder != windowA {
				t.Errorf("the session is held by %q, want %q, the window that held it", holder, windowA)
			}
			// What claims nothing never writes the session's surface, not even an empty one, which the store keeps out while the run
			// would take it in until the store's next change reached it (followTitles).
			if got := writes.surfaces(); row.claims == "tui" && len(got) > 0 {
				t.Errorf("the session's surface was written as %q, want no write", got)
			}
			if p.stopped.Load() != (len(row.ran) > 0 && row.ran[0].name == "stoppoke") {
				t.Errorf("the running reply was asked to stop: %v", p.stopped.Load())
			}
		})
	}
}

// A command that stops the running reply before it runs, whose wait for the reply to end fails, never ran, so it leaves the session
// where it was.
func TestACommandWhoseStopFailedLeavesTheSessionWhereItWas(t *testing.T) {
	p, r := claimRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The caller gives up as the reply is asked to stop, so the command never gets to run.
	r.mu.Lock()
	r.markBusy(true)
	r.stop = func() { cancel() }
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.markBusy(false)
		r.stop = nil
		r.mu.Unlock()
	})
	if err := p.w.a.wrote(ctx, p.w.id, writing{text: "/stoppoke", surface: "acp", outcome: &commandOutcome{}}); err == nil {
		t.Fatal("wrote(/stoppoke) whose caller gave up succeeded")
	}
	if got := drain(p.ran); len(got) > 0 {
		t.Fatalf("ran %v, want nothing", got)
	}
	if got := p.stored(); got != "tui" {
		t.Fatalf("the stored session is on %q, want tui, where it was", got)
	}
}

// beginning is the session store of a claim rig, which begins a reply on r as a command claims the session, as a message sent
// meanwhile from another client would.
type beginning struct {
	sessions.Store
	// r is the run of the session once the rig loaded it.
	r *run
}

func (b *beginning) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": b}
}

// over makes b the store of a claim rig, around the rig's own (claimRig).
func (b *beginning) over(store sessions.Store) sessions.Registrant {
	b.Store = store
	return b
}

func (b *beginning) Update(ctx context.Context, id string, change sessions.Change) error {
	if err := b.Store.Update(ctx, id, change); err != nil {
		return err
	}
	if change.Surface != nil && b.r != nil {
		b.r.mu.Lock()
		b.r.markBusy(true)
		b.r.mu.Unlock()
	}
	return nil
}

// A command that waits for an idle session is checked once more as it starts, and the session is claimed only after that check, so a
// reply that begins meanwhile never leaves the session claimed by a command that did not run: the command either runs and claims it,
// or is refused and leaves it where it was.
func TestAReplyBegunMeanwhileNeverLeavesARefusedCommandsClaim(t *testing.T) {
	begins := &beginning{}
	p, r := claimRig(t, begins.over)
	begins.r = r
	t.Cleanup(func() {
		r.mu.Lock()
		r.markBusy(false)
		r.mu.Unlock()
	})
	outcome := &commandOutcome{}
	if err := p.w.a.wrote(t.Context(), p.w.id, writing{text: "/idlepoke", surface: "acp", outcome: outcome}); err != nil {
		t.Fatalf("wrote(/idlepoke) = %v", err)
	}
	ran := drain(p.ran)
	switch got := p.stored(); {
	case len(ran) == 0 && got != "tui":
		t.Fatalf("/idlepoke was refused (%q) and still claimed the session for %q", outcome.output, got)
	case len(ran) > 0 && got != "acp":
		t.Fatalf("/idlepoke ran and the session is on %q, want acp", got)
	}
}

// A command a code editor has an action of its own for is answered by name and never run, so it claims nothing: the session stays on
// the surface it was on with the window that held it, and no pre_command hook hears of it.
func TestAnEditorsOwnActionClaimsNothing(t *testing.T) {
	p, r := claimRig(t)
	window, _, err := p.w.a.Editors().Watch(t.Context(), p.w.id, "editor-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(window.Close)
	if err := window.Send(t.Context(), acp.Said{ID: "said-1", Text: "/fork"}); err != nil {
		t.Fatalf("Send(/fork) = %v", err)
	}
	if got := drain(p.ran); len(got) > 0 {
		t.Errorf("ran %v, want nothing", got)
	}
	if got := drain(p.heard); len(got) > 0 {
		t.Errorf("the pre_command hook heard %v, want nothing", got)
	}
	if got := p.stored(); got != "tui" {
		t.Errorf("the stored session is on %q, want tui", got)
	}
	r.mu.Lock()
	holder, surfaced := r.holder, r.surface
	r.mu.Unlock()
	if surfaced != "tui" || holder != windowA {
		t.Errorf("the session is on %q held by %q, want tui held by %q", surfaced, holder, windowA)
	}
}

// refusingSurface is the session store of a claim rig, which fails every write of the session's surface.
type refusingSurface struct {
	sessions.Store
}

// surfaceWrites is the session store of a claim rig, which keeps the surfaces the session was written onto, in the order they were.
type surfaceWrites struct {
	sessions.Store
	mu      sync.Mutex
	written []string
}

func (s *surfaceWrites) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

// over makes s the store of a claim rig, around the rig's own (claimRig).
func (s *surfaceWrites) over(store sessions.Store) sessions.Registrant {
	s.Store = store
	return s
}

func (s *surfaceWrites) Update(ctx context.Context, id string, change sessions.Change) error {
	if change.Surface != nil {
		s.mu.Lock()
		s.written = append(s.written, *change.Surface)
		s.mu.Unlock()
	}
	return s.Store.Update(ctx, id, change)
}

// surfaces returns the surfaces the session was written onto so far.
func (s *surfaceWrites) surfaces() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.written)
}

// A command claims the session once, as it starts. Text it then queues for the model, as /btw and /queue do, claims nothing again, so a
// client that took the session while the command ran keeps it.
func TestACommandClaimsTheSessionOnce(t *testing.T) {
	writes := &surfaceWrites{}
	p, r := claimRig(t, writes.over)
	if err := p.w.a.wrote(t.Context(), p.w.id, writing{text: "/oncepoke", surface: "acp", outcome: &commandOutcome{}}); err != nil {
		t.Fatalf("wrote(/oncepoke) = %v", err)
	}
	replyEnded(t, r)
	if got, want := drain(p.ran), []ranAt{{name: "oncepoke", surface: "acp"}}; !slices.Equal(got, want) {
		t.Errorf("ran %v, want %v", got, want)
	}
	if got, want := writes.surfaces(), []string{"acp", "web"}; !slices.Equal(got, want) {
		t.Errorf("the session's surface was written as %q, want %q: the command's claim, then the client that took it", got, want)
	}
	if got := p.stored(); got != "web" {
		t.Errorf("the stored session is on %q, want web, the client that took it as the command ran", got)
	}
}

// errSurfaceRefused is the store failure refusingSurface answers a surface write with.
var errSurfaceRefused = errors.New("the session store is unavailable")

func (s *refusingSurface) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

// over makes s the store of a claim rig, around the rig's own (claimRig).
func (s *refusingSurface) over(store sessions.Store) sessions.Registrant {
	s.Store = store
	return s
}

func (s *refusingSurface) Update(ctx context.Context, id string, change sessions.Change) error {
	if change.Surface != nil {
		return errSurfaceRefused
	}
	return s.Store.Update(ctx, id, change)
}

// A store failure claiming the session fails the input as it fails a message, also for a skill, which claims it as it submits what
// it loaded, and for a quick command, whose target claims it: the command does not run, nothing is queued, and the session stays on the
// surface it was on with the window that held it, never with the failure shown as the command's own answer. A command that stops the
// running reply claims the session once the reply stopped, so the reply has stopped then, as it has when the command's caller gives up.
func TestAClaimTheStoreFailsFailsTheInput(t *testing.T) {
	for _, row := range []struct {
		name string
		sent writing
		ran  []ranAt
		// The input is sent while a reply runs, which it stops.
		busy bool
	}{
		{name: "a message", sent: writing{text: "Hello there.", surface: "acp"}},
		{name: "a mutating command", sent: writing{text: "/poke", surface: "acp", outcome: &commandOutcome{}}},
		{name: "a mutating command posted as a notice", sent: writing{text: "/poke", surface: "acp"}},
		{name: "a command that stops the reply, once the reply stopped", sent: writing{text: "/stoppoke", surface: "acp",
			outcome: &commandOutcome{}}, busy: true},
		{name: "a skill that loads", sent: writing{text: "/skillon", surface: "acp", outcome: &commandOutcome{}},
			ran: []ranAt{{name: "skillon", surface: "tui"}}},
		{name: "a quick command standing for a mutating command", sent: writing{text: "/qpoke", surface: "web", outcome: &commandOutcome{}}},
		{name: "a quick command standing for a mutating command, posted as a notice", sent: writing{text: "/qpoke", surface: "web"}},
		{name: "a quick command standing for a skill that loads", sent: writing{text: "/qskillon", surface: "web",
			outcome: &commandOutcome{}}, ran: []ranAt{{name: "skillon", surface: "tui"}}},
		// What a quick command stands for claims the session as a message does when it names no command, and fails the same way.
		{name: "a quick command standing for text for the model", sent: writing{text: "/qtext", surface: "web",
			outcome: &commandOutcome{}}},
		{name: "a quick command standing for text for the model, sent as a message", sent: writing{text: "/qtext", surface: "web"}},
		{name: "a quick command standing for a mistyped command, posted to the session", sent: writing{text: "/qtypo", surface: "web"}},
		{name: "a mistyped command posted to the session", sent: writing{text: "/nosuchpoke", surface: "web"}},
		// A quick command that does something itself claims the session as it runs, before anything it does, and fails the same way.
		{name: "a quick command that runs a shell command", sent: writing{text: "/qexec", surface: "acp", outcome: &commandOutcome{}}},
		{name: "a quick command that runs a shell command, posted as a notice", sent: writing{text: "/qexec", surface: "acp"}},
		{name: "a quick command standing for one that runs a shell command", sent: writing{text: "/qqexec", surface: "web",
			outcome: &commandOutcome{}}},
	} {
		t.Run(row.name, func(t *testing.T) {
			// The notices the session posts until its agent closed. A quick command that runs a shell command answers with a notice
			// from work of its own, which the agent waits for as it closes, so the notices are read once more after that: the claim
			// comes before anything the command does, so no such work began. The check is put in place before the rig, whose
			// closing it runs after.
			notices := make(chan *agentv1.WatchResponse, 32)
			posted := func() {
				for {
					select {
					case event, open := <-notices:
						if !open {
							return
						}
						notice := noticeText(event)
						if strings.Contains(notice, errSurfaceRefused.Error()) {
							t.Errorf("the failure was posted to the session as an answer: %q", notice)
						}
						if strings.Contains(notice, "quick command") {
							t.Errorf("the quick command ran, and answered %q", notice)
						}
					default:
						return
					}
				}
			}
			t.Cleanup(posted)
			p, r := claimRig(t, (&refusingSurface{}).over)
			r.mu.Lock()
			r.watchers[notices] = nil
			r.mu.Unlock()
			if row.busy {
				p.busyFor(t, r)
			}
			err := p.w.a.wrote(t.Context(), p.w.id, row.sent)
			if p.stopped.Load() != row.busy {
				t.Errorf("the running reply was asked to stop: %v, want %v", p.stopped.Load(), row.busy)
			}
			if !errors.Is(err, errSurfaceRefused) {
				t.Fatalf("wrote(%s) = %v, want the store failure", row.sent.text, err)
			}
			if outcome := row.sent.outcome; outcome != nil && outcome.outcome != "" {
				t.Errorf("the failure was answered as the command's outcome %q: %q", outcome.outcome, outcome.output)
			}
			if got := drain(p.ran); !slices.Equal(got, row.ran) {
				t.Errorf("ran %v, want %v", got, row.ran)
			}
			r.mu.Lock()
			holder, surfaced, queued, busy := r.holder, r.surface, len(r.queue), r.busy
			r.mu.Unlock()
			if surfaced != "tui" || holder != windowA {
				t.Errorf("the session is on %q held by %q, want tui held by %q", surfaced, holder, windowA)
			}
			if queued > 0 || busy {
				t.Errorf("the input queued %d messages and started a reply: %v", queued, busy)
			}
			if got := p.stored(); got != "tui" {
				t.Errorf("the stored session is on %q, want tui", got)
			}
			posted()
		})
	}
}

// A detached view of a session reads it as it is stored and never claims it, also for a command that changes the session: only the run
// the session is loaded in, which the gate gives its holder, writes where the session is.
func TestADetachedViewClaimsNothing(t *testing.T) {
	p, _ := claimRig(t)
	session, err := p.w.store.Get(t.Context(), p.w.id)
	if err != nil {
		t.Fatal(err)
	}
	view := p.w.a.detached(session)
	if _, err := p.w.a.wroteRun(t.Context(), view, writing{text: "/poke", surface: "acp", outcome: &commandOutcome{}}); err != nil {
		t.Fatalf("wroteRun(/poke) on a detached view = %v", err)
	}
	if got, want := drain(p.ran), []ranAt{{name: "poke", surface: "tui"}}; !slices.Equal(got, want) {
		t.Errorf("ran %v, want %v", got, want)
	}
	if got := p.stored(); got != "tui" {
		t.Errorf("the stored session is on %q, want tui", got)
	}
	// Neither does a mistyped command answered through the view, which a loaded session would be claimed for as a message claims it.
	if _, err := p.w.a.wroteRun(t.Context(), view, writing{text: "/nosuchpoke", surface: "acp"}); err != nil {
		t.Fatalf("wroteRun(/nosuchpoke) on a detached view = %v", err)
	}
	if got := p.stored(); got != "tui" {
		t.Errorf("the stored session is on %q after a mistyped command, want tui", got)
	}
}

// A command asks what it asks, such as whether a program it needs may be installed, on the surface the session is on as it runs: the
// surface the command claims it for as it starts, or, for a command that claims nothing, the surface the session was on. Here that
// surface is a webhook, where nobody can answer, so the question is refused there at once, never asked of the window that holds the
// session on tui. Every kind of line that claims the session asks on the surface it claims it for: a command, one a hook rewrote
// into it, a read-only one a hook rewrote into it, one that stops the running reply first, the target of a quick command, and a skill,
// which asks as it loads, before it claims the session as it submits what it loaded.
func TestACommandAsksOnTheSurfaceTheSessionIsOn(t *testing.T) {
	for _, row := range []struct {
		name string
		// The surface the session is on before the command.
		on   string
		sent writing
		// The command is sent while a reply runs, which it stops.
		busy bool
	}{
		{name: "a command that claims the session asks on the surface it came from", on: "tui",
			sent: writing{text: "/askpoke", surface: "webhook"}},
		{name: "a command from a surface written otherwise asks on the surface as the claim records it", on: "tui",
			sent: writing{text: "/askpoke", surface: " WebHook"}},
		{name: "a command a hook rewrites asks on the surface the command it became claims the session for", on: "tui",
			sent: writing{text: "/rwask", surface: "webhook"}},
		{name: "a read-only command a hook rewrites into one that claims the session asks on the surface it came from", on: "tui",
			sent: writing{text: "/rwaskpeek", surface: "webhook"}},
		{name: "a command that stops the reply asks on the surface it claims the session for once the reply stopped", on: "tui",
			sent: writing{text: "/askstop", surface: "webhook"}, busy: true},
		{name: "the target of a quick command asks on the surface the quick command came from", on: "tui",
			sent: writing{text: "/qask", surface: "webhook"}},
		// The hooks of a quick command's target run as part of the quick command, before the target makes a claim of its own.
		{name: "what the hooks of a quick command's target ask is asked on the surface the quick command came from", on: "tui",
			sent: writing{text: "/qhookask", surface: "webhook"}},
		{name: "a skill asks as it loads on the surface it claims the session for as it submits", on: "tui",
			sent: writing{text: "/askskill", surface: "webhook"}},
		{name: "a command sent from no surface asks on the surface the session is on", on: "webhook",
			sent: writing{text: "/askpoke"}},
		{name: "a read-only command, which claims nothing, asks on the surface the session is on", on: "webhook",
			sent: writing{text: "/askpeek", surface: "acp"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			p, r := claimRig(t)
			on := row.on
			if err := p.w.store.Update(t.Context(), p.w.id, sessions.Change{Surface: &on}); err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			r.surface = on
			r.mu.Unlock()
			if row.busy {
				p.busyFor(t, r)
			}
			sent := row.sent
			sent.outcome = &commandOutcome{}
			done := make(chan error, 1)
			go func() { done <- p.w.a.wrote(t.Context(), p.w.id, sent) }()
			// A question asked of the window instead waits for an answer, which the test gives once it sees the question.
			for waiting := true; waiting; {
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("wrote(%s) = %v", sent.text, err)
					}
					waiting = false
				case <-time.After(10 * time.Millisecond):
					if pending := p.w.a.approvals.Pending(p.w.id); len(pending) > 0 {
						t.Errorf("the install was asked of the window as %q, want it refused on the webhook", pending[0].Title)
						p.w.a.approvals.Resolve(p.w.id, approvals.Answer{Choice: approvals.Deny, All: true})
					}
				}
			}
			select {
			case asked := <-p.asked:
				if asked == nil || !strings.Contains(asked.Error(), "unattended platform (webhook)") {
					t.Errorf("the install came to %v, want it refused as asked on the webhook", asked)
				}
			default:
				t.Fatalf("%s never asked to install its program (outcome %q: %q)", sent.text, sent.outcome.outcome, sent.outcome.output)
			}
			if p.stopped.Load() != row.busy {
				t.Errorf("the running reply was asked to stop: %v, want %v", p.stopped.Load(), row.busy)
			}
		})
	}
}

// heldRead is the session store of a rig whose changes reach the agent's follower of the store (followTitles) only as the test hands
// them over, and which can hold a read the follower makes between reading the record and handing it back, as a slow store would. It
// files every session in the inbox.
type heldRead struct {
	sessions.Store
	// changes is what the follower is handed. It is unbuffered, so a change is taken only once the follower is done with the one
	// before.
	changes chan []string
	mu      sync.Mutex
	// read is closed once the follower's next read has its record, which it hands back once release is closed.
	read, release chan struct{}
	// holds lets each read the test held go on, once.
	holds []func()
}

func (s *heldRead) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

func (s *heldRead) Inboxed(context.Context, *config.Config, string) (bool, error) { return true, nil }

// followerCalls reports whether the agent's follower of the store is what called the store.
func followerCalls() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".followTitles") {
			return true
		}
		if !more {
			return false
		}
	}
}

func (s *heldRead) Subscribe() (<-chan []string, func()) {
	if followerCalls() {
		return s.changes, func() {}
	}
	return s.Store.Subscribe()
}

func (s *heldRead) Get(ctx context.Context, id string) (*sessionsv1.Session, error) {
	session, err := s.Store.Get(ctx, id)
	if !followerCalls() {
		return session, err
	}
	s.mu.Lock()
	read, release := s.read, s.release
	s.read, s.release = nil, nil
	s.mu.Unlock()
	if read != nil {
		close(read)
		<-release
	}
	return session, err
}

// hold makes the follower's next read wait with its record. It returns what is closed once the read has the record, and what lets
// the read hand it back.
func (s *heldRead) hold() (<-chan struct{}, func()) {
	read, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	s.mu.Lock()
	s.read, s.release = read, release
	s.holds = append(s.holds, letGo)
	s.mu.Unlock()
	return read, letGo
}

// free lets every read still held go on, so a test that stopped early leaves the follower nothing to wait for as its rig closes.
func (s *heldRead) free() {
	s.mu.Lock()
	holds := slices.Clone(s.holds)
	s.mu.Unlock()
	for _, letGo := range holds {
		letGo()
	}
}

// changed hands the follower a change of session id, which it takes once it is done with the change before.
func (s *heldRead) changed(id string) {
	s.changes <- []string{id}
}

// The agent follows where the store says a session is, so a move another process made, such as a chat app's handover, reaches the run.
// It reads the record outside the run's lock, so a record it read before this process moved the session itself is older than that
// move: it neither puts the session back where it was nor takes it from the window that just claimed it.
func TestARecordReadBeforeAMoveNeverUndoesIt(t *testing.T) {
	// rig is a session held by a window on tui, whose store the test drives.
	rig := func(t *testing.T) (*windowRig, *heldRead) {
		t.Helper()
		w := newWindowRig(t)
		held := &heldRead{Store: w.store, changes: make(chan []string)}
		w.a.sessions.Register(held)
		// Runs before the rig closes, which waits for the follower.
		t.Cleanup(held.free)
		return w, held
	}
	at := func(r *run) (surface, holder string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.surface, r.holder
	}
	chat := "chatapp-a"
	t.Run("a move another process made reaches the run", func(t *testing.T) {
		w, held := rig(t)
		r := w.run(t)
		r.mu.Lock()
		r.holder, r.surface = windowA, "tui"
		r.mu.Unlock()
		// Onto a shell session, which a window comes back from, so the window keeps the session.
		shell := "cli"
		if err := w.store.Update(t.Context(), w.id, sessions.Change{Surface: &shell}); err != nil {
			t.Fatal(err)
		}
		held.changed(w.id)
		held.changed(w.id)
		if surface, holder := at(r); surface != shell || holder != windowA {
			t.Errorf("the session is on %q held by %q, want it on %s held by %q still", surface, holder, shell, windowA)
		}
		// Onto a chat app, which takes the session from the window.
		if err := w.store.Update(t.Context(), w.id, sessions.Change{Surface: &chat}); err != nil {
			t.Fatal(err)
		}
		held.changed(w.id)
		held.changed(w.id)
		if surface, holder := at(r); surface != chat || holder != "" {
			t.Errorf("the session is on %q held by %q, want it on %s with no window holding it", surface, holder, chat)
		}
		// A record that says where the session already is moves nothing, so the lists of running sessions are not woken for it.
		wake := make(chan struct{}, 1)
		w.a.ongoing.mu.Lock()
		if w.a.ongoing.streams == nil {
			w.a.ongoing.streams = map[chan struct{}]struct{}{}
		}
		w.a.ongoing.streams[wake] = struct{}{}
		w.a.ongoing.mu.Unlock()
		held.changed(w.id)
		held.changed(w.id)
		if len(wake) > 0 {
			t.Error("a record that says where the session already is woke the lists of running sessions")
		}
	})
	t.Run("a record read before a window claimed the session", func(t *testing.T) {
		ctx := t.Context()
		w, held := rig(t)
		r := w.run(t)
		w.windows.setLive(windowA, true)
		r.mu.Lock()
		r.holder, r.surface = windowA, "tui"
		r.mu.Unlock()
		// Another process hands the session to a chat app, and the follower reads the record, which says so.
		if err := w.store.Update(ctx, w.id, sessions.Change{Surface: &chat}); err != nil {
			t.Fatal(err)
		}
		read, release := held.hold()
		held.changed(w.id)
		<-read
		// Before the record is back, the window claims the session for tui, where the run still was.
		if err := w.a.takeUp(ctx, r, "tui"); err != nil {
			t.Fatal(err)
		}
		// The record comes back. The follower goes on to the change the claim made, and to one more, so both are behind it.
		release()
		held.changed(w.id)
		held.changed(w.id)
		if surface, holder := at(r); surface != "tui" || holder != windowA {
			t.Errorf("the session is on %q held by %q, want tui held by %q, the window that claimed it", surface, holder, windowA)
		}
		session, err := w.store.Get(ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		if got := platformOf(session); got != "tui" {
			t.Errorf("the stored session is on %q, want tui", got)
		}
	})
	t.Run("a record read before a client continued a scheduled run as its chat", func(t *testing.T) {
		ctx := t.Context()
		w, held := rig(t)
		session, err := w.store.Create(ctx, &sessionsv1.Session{Directory: t.TempDir(), Profile: "default", Source: sessions.SourceCron})
		if err != nil {
			t.Fatal(err)
		}
		id := session.GetId()
		r, err := w.a.run(id)
		if err != nil {
			t.Fatal(err)
		}
		// The follower reads the record of the scheduled run.
		read, release := held.hold()
		held.changed(id)
		<-read
		// Before the record is back, an in-process client continues the run as its chat.
		if _, err := w.a.continueInbox(ctx, held, session, ""); err != nil {
			t.Fatalf("continueInbox = %v", err)
		}
		// The record comes back. The follower goes on to the change the client made, whose read is held too, so what the follower did
		// with the first record is all it has done.
		again, proceed := held.hold()
		release()
		held.changed(id)
		<-again
		surface, _ := at(r)
		proceed()
		held.changed(id)
		// A client with no window declared no kind, so it continues the run on the unstated surface.
		if surface != "local" {
			t.Errorf("the session is on %q once the older record came back, want local, where the client continued it", surface)
		}
		if surface, _ := at(r); surface != "local" {
			t.Errorf("the session is on %q, want local", surface)
		}
	})
}
