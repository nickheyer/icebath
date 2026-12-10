package app

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	peersconfig "github.com/nickheyer/icebath/v2/internal/peers/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	peersv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen identifies the Peers settings screen.
const Screen = "peers"

const peersContext = "peers"

var peerKeys = []keys.Action{
	{ID: "peers.check", Context: peersContext, Label: "check", Doc: "Check connectivity and key authentication for the selected peer",
		Default: []string{"c"}},
	{ID: "peers.run", Context: peersContext, Label: "run", Doc: "Start a background run on the selected peer",
		Default: []string{"r"}},
	{ID: "peers.runs", Context: peersContext, Label: "runs", Doc: "View and stop runs started on the selected peer",
		Default: []string{"s"}},
}

// refresh is the polling interval for the active remote runs view
const refresh = 2 * time.Second

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := peersv1connect.NewPeersServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   45,
		Title:   "Peers",
		Short:   "Manage remote icebath connections and runs",
		Slash:   []string{"peers"},
		Usage:   "[@profile]",
		Actions: peerKeys,
		Where:   map[string]string{peersContext: "peers"},
		Area:    peersconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name, runs: map[string][]*run{}}).open()
		},
	}}
}

// run tracks a remote run launched from this screen
type run struct {
	target string
	text   string
	stood  *peersv1.Standing
	err    error
}

// page manages the Peers screen state for a single profile
type page struct {
	kit     *tui.Kit
	service peersv1connect.PeersServiceClient
	// profile is the selected profile (empty uses the active profile)
	profile string
	hub     *cards.Hub
	list    *cards.List
	listed  *peersv1.ListResponse
	loaded  bool
	err     error
	// rows caches the listed peers
	rows []*peersv1.Peer
	// runs maps each peer name to runs launched from this screen
	runs map[string][]*run
	// reading tracks the active busy indicator ID
	reading int
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Peers",
		Glyph:   t.Glyphs.Server,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{peersContext},
		Primary: "hub.use",
		// Show this server's public peer URL in the status trailer so list rows stay stable
		Status:  func() string { return plain(p.listed.GetReachedAt()) },
		Columns: []render.Column{{}, {Flex: 1}, {}},
		Rows:    p.cells,
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.facts(p.rows[i])
		},
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No peers yet.")
		},
		Free: map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "peers.check", Label: "check"},
				{Action: "peers.run", Label: "run"}}
			if len(p.runs[p.rows[i].GetName()]) > 0 {
				hints = append(hints, wm.Hint{Action: "peers.runs", Label: "runs"})
			}
			return append(hints, wm.Hint{Action: "hub.remove", Label: "remove"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    p.with(p.change),
			"hub.add":    func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.remove": p.with(p.remove),
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.reading = p.hub.Busy("Loading peers...")
				return p.load()
			},
			"peers.check": p.with(p.check),
			"peers.run":   p.with(p.start),
			"peers.runs":  p.with(p.follow),
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.reading = p.hub.Busy("Loading peers...")
	return tea.Batch(cmd, p.load())
}

// with adapts a peer handler to a list row callback.
func (p *page) with(act func(peer *peersv1.Peer) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return act(p.rows[i])
	}
}

// load refreshes the peer list and shows an error toast on failure.
func (p *page) load() tea.Cmd {
	before := p.listed
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &peersv1.ListRequest{Profile: p.profile})
		same := err == nil && before != nil && proto.Equal(listed, before)
		return func() tea.Cmd {
			p.hub.Over(p.reading)
			p.loaded, p.err = true, err
			if err == nil && !same {
				p.listed = listed
				p.rows = listed.GetPeers()
			}
			p.list.Refresh()
			if err != nil {
				return p.hub.Fail(plain(lang.Reason(err)))
			}
			return nil
		}
	})
}

// plain sanitizes remote or stored peer text into a single display-safe line.
func plain(text string) string {
	return strs.Line(term.SanitizeDisplay(text))
}

// cells formats list columns for each peer.
func (p *page) cells() [][]string {
	t := p.kit.Env.Theme
	rows := make([][]string, len(p.rows))
	for i, peer := range p.rows {
		where := plain(peer.GetUrl())
		if there := plain(peer.GetProfile()); there != "" {
			where += " · " + there
		}
		key := render.Good("Key saved", t)
		if !peer.GetKeyed() {
			key = render.Warm("Missing key", t)
		}
		rows[i] = []string{plain(peer.GetName()), render.Dim(where, t), key}
	}
	return rows
}

// detail returns the note and missing-key hint for a peer.
func (p *page) detail(peer *peersv1.Peer) []string {
	t := p.kit.Env.Theme
	var lines []string
	if note := plain(peer.GetNote()); note != "" {
		lines = append(lines, note)
	}
	if !peer.GetKeyed() {
		lines = append(lines, render.Warm("Missing API key. Edit this peer to enter its profile key, or add "+
			plain(peer.GetVariable())+" to .env.", t))
	}
	return lines
}

// facts returns metadata facts for a peer and its tracked runs.
func (p *page) facts(peer *peersv1.Peer) []render.Fact {
	variable := ""
	if peer.GetKeyed() {
		variable = plain(peer.GetVariable())
	}
	facts := []render.Fact{{Label: "Key variable", Value: variable}, {Label: "Used by", Value: strs.And(peer.GetNeeds())}}
	for _, started := range p.runs[peer.GetName()] {
		facts = append(facts, render.Fact{Label: "Run " + plain(started.stood.GetRun()),
			Value: runStatus(started) + " · " + plain(started.text)})
	}
	return facts
}

// runStatus formats a remote run status safely for display.
func runStatus(started *run) string {
	switch {
	case started.err != nil:
		return "Status unknown"
	case started.stood != nil:
		return strs.Capital(strings.ReplaceAll(plain(started.stood.GetStatus()), "_", " "))
	}
	return "Starting"
}

// webAddress validates that non-empty URLs begin with http:// or https://.
func webAddress(typed string) string {
	if typed = strings.TrimSpace(typed); typed != "" && !strings.HasPrefix(typed, "http://") && !strings.HasPrefix(typed, "https://") {
		return "http:// or https://"
	}
	return ""
}

// fields returns form fields for adding or editing a peer.
func fields(peer *peersv1.Peer, adding bool) []cards.Field {
	var out []cards.Field
	if adding {
		out = append(out, cards.Field{ID: "name", Label: "Name", Required: true,
			Help: "Use lowercase letters, digits, dashes, and underscores."})
	}
	key := cards.Field{ID: "key", Label: "Key", Kind: cards.FieldSecret,
		Help: "API_SERVER_KEY from the remote profile's .env file."}
	return append(out,
		cards.Field{ID: "url", Label: "Address", Value: peer.GetUrl(), Required: true, Check: webAddress},
		cards.Field{ID: "profile", Label: "Remote profile", Value: peer.GetProfile()},
		cards.Field{ID: "note", Label: "Note", Value: peer.GetNote()},
		key)
}

// add opens the add-peer form.
func (p *page) add() tea.Cmd {
	flow := p.kit.Flow(p.hub, "Add a peer")
	return flow.Ask("Remote icebath server, profile, and API key", fields(nil, true), "Add",
		func(values map[string]string) tea.Cmd {
			return p.save(&peersv1.Peer{Name: values["name"], Url: values["url"], Profile: values["profile"], Note: values["note"]},
				values["key"], "Added")
		})
}

// change opens the edit-peer form.
func (p *page) change(peer *peersv1.Peer) tea.Cmd {
	flow := p.kit.Flow(p.hub, "Change "+plain(peer.GetName()))
	return flow.Ask(plain(peer.GetName())+" connection details and profile API key", fields(peer, false), "Save",
		func(values map[string]string) tea.Cmd {
			return p.save(&peersv1.Peer{Name: peer.GetName(), Url: values["url"], Profile: values["profile"], Note: values["note"]},
				values["key"], "Updated")
		})
}

// save persists peer edits and returns to the peer list.
func (p *page) save(peer *peersv1.Peer, key, done string) tea.Cmd {
	p.hub.Busy("Saving peer...")
	return tui.Call(p.hub, func() (*peersv1.SaveResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &peersv1.SaveRequest{Profile: p.profile, Peer: peer, Key: strings.TrimSpace(key)})
	}, func(saved *peersv1.SaveResponse) tea.Cmd {
		note := done + " peer " + plain(saved.GetPeer().GetName()) + "."
		if !saved.GetPeer().GetKeyed() {
			note += " Add its profile key before using it."
		}
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(note), p.load())
	})
}

// remove confirms and deletes a peer and its stored key.
func (p *page) remove(peer *peersv1.Peer) tea.Cmd {
	name := plain(peer.GetName())
	p.list.Confirm(cards.Question{Text: "Remove " + name + "?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing " + name + "...")
		return tui.Call(p.hub, func() (*peersv1.RemoveResponse, error) {
			return p.service.Remove(p.kit.Env.Ctx, &peersv1.RemoveRequest{Profile: p.profile, Name: peer.GetName()})
		}, func(*peersv1.RemoveResponse) tea.Cmd {
			delete(p.runs, peer.GetName())
			return tea.Batch(p.hub.Done("Removed peer "+name+"."), p.load())
		})
	})
	return nil
}

// check tests connectivity and authentication for a peer.
func (p *page) check(peer *peersv1.Peer) tea.Cmd {
	name := plain(peer.GetName())
	p.hub.Busy("Checking " + name + "...")
	return tui.Call(p.hub, func() (*peersv1.CheckResponse, error) {
		return p.service.Check(p.kit.Env.Ctx, &peersv1.CheckRequest{Profile: p.profile, Target: peer.GetName()})
	}, func(health *peersv1.CheckResponse) tea.Cmd {
		// Format sanitized problem message or probe summary.
		if problem := health.GetProblem(); problem != "" {
			return p.hub.Fail(strs.Filled(plain(problem), "Could not check peer "+name+"."))
		}
		said := fmt.Sprintf("%s responded in %s (profile %s).", name, strs.Span(time.Duration(health.GetTook())*time.Millisecond),
			strs.Filled(plain(health.GetProfile()), "unnamed"))
		if serves := health.GetServes(); len(serves) > 0 {
			said += " It can " + strs.And(serves) + "."
		}
		if lacks := health.GetLacks(); len(lacks) > 0 {
			said += " It can't " + strs.And(lacks) + "."
		}
		return p.hub.Done(said)
	})
}

// start prompts for a prompt and optional remote profile/session, then launches a remote run.
func (p *page) start(peer *peersv1.Peer) tea.Cmd {
	name := plain(peer.GetName())
	flow := p.kit.Flow(p.hub, "Run at "+name)
	return flow.Ask("Start a background run on "+name, []cards.Field{
		{ID: "text", Label: "Prompt", Required: true},
		{ID: "profile", Label: "Remote profile", More: true},
		{ID: "session", Label: "Remote session", More: true},
	}, "Start", func(values map[string]string) tea.Cmd {
		target := peer.GetName()
		if there := strings.TrimSpace(values["profile"]); there != "" {
			target += "/" + there
		}
		text := strings.TrimSpace(values["text"])
		p.hub.Busy("Starting run on " + plain(target) + "...")
		return tui.Call(p.hub, func() (*peersv1.RunResponse, error) {
			return p.service.Run(p.kit.Env.Ctx, &peersv1.RunRequest{Profile: p.profile, Target: target, Text: text,
				Session: strings.TrimSpace(values["session"])})
		}, func(started *peersv1.RunResponse) tea.Cmd {
			p.runs[peer.GetName()] = append(p.runs[peer.GetName()], &run{target: target, text: text,
				stood: &peersv1.Standing{Run: started.GetRun(), Status: started.GetStatus(), Session: started.GetSession()}})
			note := "Started run " + plain(started.GetRun()) + " on " + plain(target) + "."
			if !started.GetDurable() {
				note += " Peer does not persist keys across restarts."
			}
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(note), p.follow(peer))
		})
	})
}

// follow displays runs started on peer and polls their status while open.
func (p *page) follow(peer *peersv1.Peer) tea.Cmd {
	started := p.runs[peer.GetName()]
	if len(started) == 0 {
		return p.hub.Say("No runs started on "+plain(peer.GetName())+" yet.", cards.NoteInfo)
	}
	t := p.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Runs at " + plain(peer.GetName()),
		Glyph:   t.Glyphs.Jobs,
		Key:     Screen + ".runs",
		Context: cards.HubContext,
		Columns: []render.Column{{Flex: 1}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(started))
			for i, each := range started {
				status := runStatus(each)
				if each.err != nil {
					status = render.Warm(status, t)
				}
				rows[i] = []string{plain(each.text), status}
			}
			return rows
		},
		// Sanitize remote error and output text while preserving line breaks.
		Detail: func(i int) []string {
			if i < 0 || i >= len(started) || started[i].stood == nil {
				return nil
			}
			stood := started[i].stood
			var said []string
			if stood.GetWaiting() > 0 {
				said = append(said, render.Warm(fmt.Sprintf("Waiting on %s.", strs.Count(int(stood.GetWaiting()), "approval")), t))
			}
			if failed := strings.TrimSpace(term.SanitizeDisplay(stood.GetError())); failed != "" {
				for _, line := range strings.Split(render.Untab(strs.Full(failed)), "\n") {
					said = append(said, render.Warm(line, t))
				}
			}
			output := strings.Split(render.Untab(strings.TrimSpace(term.SanitizeDisplay(stood.GetOutput()))), "\n")
			if len(output) == 1 && output[0] == "" {
				output = nil
			}
			return render.Blocks(said, output)
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(started) || started[i].stood == nil {
				return nil
			}
			stood := started[i].stood
			return []render.Fact{{Label: "Run", Value: plain(stood.GetRun())}, {Label: "At", Value: plain(started[i].target)},
				{Label: "Session", Value: strs.Filled(plain(stood.GetSession()), "Unknown")}}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint { return []wm.Hint{{Action: "hub.remove", Label: "stop"}} },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(started) || started[i].stood == nil {
					return nil
				}
				each := started[i]
				l.Confirm(cards.Question{Text: "Stop the run " + plain(each.stood.GetRun()) + "?", Verb: "Stop"}, func() tea.Cmd {
					return p.stop(list, each)
				})
				return nil
			},
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), p.watch(list, started))
}

// watch polls status for tracked runs while the runs list remains visible.
func (p *page) watch(list *cards.List, started []*run) tea.Cmd {
	// Snapshot run IDs on the UI loop and apply results back on the UI loop.
	ids := make([]string, len(started))
	for i, each := range started {
		ids[i] = each.stood.GetRun()
	}
	return tui.Behind(func() func() tea.Cmd {
		stood, failed := make([]*peersv1.Standing, len(started)), make([]error, len(started))
		for i, each := range started {
			if ids[i] == "" {
				continue
			}
			answered, err := p.service.Status(p.kit.Env.Ctx, &peersv1.StatusRequest{Profile: p.profile, Target: each.target, Run: ids[i]})
			stood[i], failed[i] = answered.GetStanding(), err
		}
		return func() tea.Cmd {
			// Show a single toast when a run status poll first fails.
			var fresh []string
			for i, each := range started {
				switch {
				case ids[i] == "":
				case failed[i] == nil:
					each.stood, each.err = stood[i], nil
				default:
					if each.err == nil {
						fresh = append(fresh, "Could not read status for run "+plain(ids[i])+". "+strs.Full(plain(lang.Reason(failed[i]))))
					}
					each.err = failed[i]
				}
			}
			list.Refresh()
			var told tea.Cmd
			if len(fresh) > 0 {
				told = p.hub.Fail(strings.Join(fresh, " "))
			}
			if !p.hub.Holds(list) {
				return told
			}
			// Schedule the next poll while the screen remains open and active.
			return tea.Batch(told, tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
				if !p.hub.Holds(list) {
					return nil
				}
				return p.watch(list, started)
			}))
		}
	})
}

// stop requests cancellation of a remote run.
func (p *page) stop(list *cards.List, each *run) tea.Cmd {
	p.hub.Busy("Stopping run " + plain(each.stood.GetRun()) + "...")
	return tui.Call(p.hub, func() (*peersv1.StopResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &peersv1.StopRequest{Profile: p.profile, Target: each.target, Run: each.stood.GetRun()})
	}, func(stopped *peersv1.StopResponse) tea.Cmd {
		each.stood = stopped.GetStanding()
		list.Refresh()
		return p.hub.Done("Stopping run " + plain(each.stood.GetRun()) + ".")
	})
}
