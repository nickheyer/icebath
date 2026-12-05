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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the peers
const Screen = "peers"

const peersContext = "peers"

var peerKeys = []keys.Action{
	{ID: "peers.check", Context: peersContext, Label: "check", Doc: "Ask the selected peer whether it answers and takes its key",
		Default: []string{"c"}},
	{ID: "peers.run", Context: peersContext, Label: "run", Doc: "Start a run at the selected peer that answers what you write",
		Default: []string{"r"}},
	{ID: "peers.runs", Context: peersContext, Label: "runs", Doc: "See and stop the runs started at the selected peer",
		Default: []string{"s"}},
}

// How often the runs started at a peer are read again while they are shown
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

// A run started at a peer from this screen, as it was last read
type run struct {
	target string
	text   string
	stood  *peersv1.Standing
	err    error
}

// The peers of one profile
type page struct {
	kit     *tui.Kit
	service peersv1connect.PeersServiceClient
	// Profile the list was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	listed  *peersv1.ListResponse
	loaded  bool
	err     error
	// Rows as last made: the peers, then the row that adds one
	rows []*peersv1.Peer
	// Runs started from this screen, by the peer they were started at
	runs map[string][]*run
	// reading is the number of the busy note that shows while the peers are read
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
		// The address other icebaths reach this one at sits in the frame's trailer, so no row moves when the peers are read
		Status:  func() string { return p.listed.GetReachedAt() },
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
				p.reading = p.hub.Busy("Reading the peers...")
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
	p.reading = p.hub.Busy("Reading the peers...")
	return tea.Batch(cmd, p.load())
}

// An action on the peer of the row, nothing for a row that is none
func (p *page) with(act func(peer *peersv1.Peer) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return act(p.rows[i])
	}
}

// load reads the peers again and ends the reading's busy note. A failed read raises a toast with the reason.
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
				return p.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
}

// Cells of the rows: the name, where it is, and whether its key is kept
func (p *page) cells() [][]string {
	t := p.kit.Env.Theme
	rows := make([][]string, len(p.rows))
	for i, peer := range p.rows {
		where := peer.GetUrl()
		if peer.GetProfile() != "" {
			where += " · " + peer.GetProfile()
		}
		key := render.Good("Key kept", t)
		if !peer.GetKeyed() {
			key = render.Warm("No key", t)
		}
		rows[i] = []string{peer.GetName(), render.Dim(where, t), key}
	}
	return rows
}

// detail returns the lines under the list about a peer: its note, and what to do while it has no key.
func (p *page) detail(peer *peersv1.Peer) []string {
	t := p.kit.Env.Theme
	var lines []string
	if note := peer.GetNote(); note != "" {
		lines = append(lines, note)
	}
	if !peer.GetKeyed() {
		lines = append(lines, render.Warm("It has no key. Edit it to enter its profile's key, or put the key in this "+
			"profile's .env as "+peer.GetVariable()+".", t))
	}
	return lines
}

// facts returns a peer's labeled values: the variable that stores its key, what uses it, and each run started at it from here.
func (p *page) facts(peer *peersv1.Peer) []render.Fact {
	variable := ""
	if peer.GetKeyed() {
		variable = peer.GetVariable()
	}
	facts := []render.Fact{{Label: "Key variable", Value: variable}, {Label: "Used by", Value: strs.And(peer.GetNeeds())}}
	for _, started := range p.runs[peer.GetName()] {
		facts = append(facts, render.Fact{Label: "Run " + started.stood.GetRun(), Value: runStatus(started) + " · " + strs.Line(started.text)})
	}
	return facts
}

// runStatus returns the status of a run started from here, in words.
func runStatus(started *run) string {
	switch {
	case started.err != nil:
		return "Status unknown"
	case started.stood != nil:
		return strs.Capital(strings.ReplaceAll(started.stood.GetStatus(), "_", " "))
	}
	return "Starting"
}

// webAddress refuses an address without http:// or https:// at its start.
func webAddress(typed string) string {
	if typed = strings.TrimSpace(typed); typed != "" && !strings.HasPrefix(typed, "http://") && !strings.HasPrefix(typed, "https://") {
		return "http:// or https://"
	}
	return ""
}

// The fields of a peer: its name when it is new, its address, the profile there, a note, and its key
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

// Asks for a new peer and adds it
func (p *page) add() tea.Cmd {
	flow := p.kit.Flow(p.hub, "Add a peer")
	return flow.Ask("Remote icebath server, profile, and API key", fields(nil, true), "Add",
		func(values map[string]string) tea.Cmd {
			return p.save(&peersv1.Peer{Name: values["name"], Url: values["url"], Profile: values["profile"], Note: values["note"]},
				values["key"], "Added")
		})
}

// Asks what changes of the peer and keeps it
func (p *page) change(peer *peersv1.Peer) tea.Cmd {
	flow := p.kit.Flow(p.hub, "Change "+peer.GetName())
	return flow.Ask("Where "+peer.GetName()+" is and the key its profile takes", fields(peer, false), "Save",
		func(values map[string]string) tea.Cmd {
			return p.save(&peersv1.Peer{Name: peer.GetName(), Url: values["url"], Profile: values["profile"], Note: values["note"]},
				values["key"], "Changed")
		})
}

// Keeps the peer with the key typed, back on the list once it is kept
func (p *page) save(peer *peersv1.Peer, key, done string) tea.Cmd {
	p.hub.Busy("Saving the peer...")
	return tui.Call(p.hub, func() (*peersv1.SaveResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &peersv1.SaveRequest{Profile: p.profile, Peer: peer, Key: strings.TrimSpace(key)})
	}, func(saved *peersv1.SaveResponse) tea.Cmd {
		note := done + " the peer " + saved.GetPeer().GetName() + "."
		if !saved.GetPeer().GetKeyed() {
			note += " Enter its profile's key before using it."
		}
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(note), p.load())
	})
}

// Asks to take the peer out with its key
func (p *page) remove(peer *peersv1.Peer) tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Remove " + peer.GetName() + "?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing " + peer.GetName() + "...")
		return tui.Call(p.hub, func() (*peersv1.RemoveResponse, error) {
			return p.service.Remove(p.kit.Env.Ctx, &peersv1.RemoveRequest{Profile: p.profile, Name: peer.GetName()})
		}, func(*peersv1.RemoveResponse) tea.Cmd {
			delete(p.runs, peer.GetName())
			return tea.Batch(p.hub.Done("Removed the peer "+peer.GetName()+"."), p.load())
		})
	})
	return nil
}

// Asks the peer whether it answers and takes its key, and says what it found
func (p *page) check(peer *peersv1.Peer) tea.Cmd {
	p.hub.Busy("Asking " + peer.GetName() + "...")
	return tui.Call(p.hub, func() (*peersv1.CheckResponse, error) {
		return p.service.Check(p.kit.Env.Ctx, &peersv1.CheckRequest{Profile: p.profile, Target: peer.GetName()})
	}, func(health *peersv1.CheckResponse) tea.Cmd {
		if problem := health.GetProblem(); problem != "" {
			return p.hub.Fail(problem)
		}
		said := fmt.Sprintf("%s answers in %s and takes its key: icebath %s, profile %s.", peer.GetName(),
			strs.Span(time.Duration(health.GetTook())*time.Millisecond), strs.Filled(health.GetVersion(), "of an unknown version"),
			strs.Filled(health.GetProfile(), "unnamed"))
		if serves := health.GetServes(); len(serves) > 0 {
			said += " It can " + strs.And(serves) + "."
		}
		if lacks := health.GetLacks(); len(lacks) > 0 {
			said += " It can't " + strs.And(lacks) + "."
		}
		return p.hub.Done(said)
	})
}

// Asks what a run at the peer answers, and the profile there when it is not the peer's own, then starts it and shows the runs
func (p *page) start(peer *peersv1.Peer) tea.Cmd {
	flow := p.kit.Flow(p.hub, "Run at "+peer.GetName())
	return flow.Ask("A run at "+peer.GetName()+" answers your message and keeps running while you do something else", []cards.Field{
		{ID: "text", Label: "Prompt", Required: true},
		{ID: "profile", Label: "Remote profile", More: true},
		{ID: "session", Label: "Session there", More: true},
	}, "Start", func(values map[string]string) tea.Cmd {
		target := peer.GetName()
		if there := strings.TrimSpace(values["profile"]); there != "" {
			target += "/" + there
		}
		text := strings.TrimSpace(values["text"])
		p.hub.Busy("Starting the run at " + target + "...")
		return tui.Call(p.hub, func() (*peersv1.RunResponse, error) {
			return p.service.Run(p.kit.Env.Ctx, &peersv1.RunRequest{Profile: p.profile, Target: target, Text: text,
				Session: strings.TrimSpace(values["session"])})
		}, func(started *peersv1.RunResponse) tea.Cmd {
			p.runs[peer.GetName()] = append(p.runs[peer.GetName()], &run{target: target, text: text,
				stood: &peersv1.Standing{Run: started.GetRun(), Status: started.GetStatus(), Session: started.GetSession()}})
			note := "Started the run " + started.GetRun() + " at " + target + "."
			if !started.GetDurable() {
				note += " The peer does not keep its key across a restart."
			}
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(note), p.follow(peer))
		})
	})
}

// The runs started at the peer from here, read again while they are shown, each stopped from the list
func (p *page) follow(peer *peersv1.Peer) tea.Cmd {
	started := p.runs[peer.GetName()]
	if len(started) == 0 {
		return p.hub.Say("No run was started at "+peer.GetName()+" from here yet.", cards.NoteInfo)
	}
	t := p.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Runs at " + peer.GetName(),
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
				rows[i] = []string{strs.Line(each.text), status}
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(started) || started[i].stood == nil {
				return nil
			}
			stood := started[i].stood
			var said []string
			if stood.GetWaiting() > 0 {
				said = append(said, render.Warm(fmt.Sprintf("It waits on %s there.", strs.Count(int(stood.GetWaiting()), "approval")), t))
			}
			if failed := stood.GetError(); failed != "" {
				said = append(said, render.Warm(strs.Full(failed), t))
			}
			output := strings.Split(render.Untab(strings.TrimSpace(stood.GetOutput())), "\n")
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
			return []render.Fact{{Label: "Run", Value: stood.GetRun()}, {Label: "At", Value: started[i].target},
				{Label: "Session", Value: strs.Filled(stood.GetSession(), "Not known yet")}}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint { return []wm.Hint{{Action: "hub.remove", Label: "stop"}} },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(started) || started[i].stood == nil {
					return nil
				}
				each := started[i]
				l.Confirm(cards.Question{Text: "Stop the run " + each.stood.GetRun() + "?", Verb: "Stop"}, func() tea.Cmd {
					return p.stop(list, each)
				})
				return nil
			},
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), p.watch(list, started))
}

// Reads how the runs stand, again every little while as long as their list is shown
func (p *page) watch(list *cards.List, started []*run) tea.Cmd {
	// The runs to ask about are taken on the UI loop, and the answers are kept there too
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
			// A run with a status that can no longer be read raises one toast, and its row says its status is unknown
			var fresh []string
			for i, each := range started {
				switch {
				case ids[i] == "":
				case failed[i] == nil:
					each.stood, each.err = stood[i], nil
				default:
					if each.err == nil {
						fresh = append(fresh, "Run "+ids[i]+"'s status could not be read. "+strs.Full(tui.Reason(failed[i])))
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
			return tea.Batch(told, tui.Behind(func() func() tea.Cmd {
				time.Sleep(refresh)
				return func() tea.Cmd {
					if !p.hub.Holds(list) {
						return nil
					}
					return p.watch(list, started)
				}
			}))
		}
	})
}

// Stops the run and shows how it stands after
func (p *page) stop(list *cards.List, each *run) tea.Cmd {
	p.hub.Busy("Stopping the run " + each.stood.GetRun() + "...")
	return tui.Call(p.hub, func() (*peersv1.StopResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &peersv1.StopRequest{Profile: p.profile, Target: each.target, Run: each.stood.GetRun()})
	}, func(stopped *peersv1.StopResponse) tea.Cmd {
		each.stood = stopped.GetStanding()
		list.Refresh()
		return p.hub.Done("Stopping the run " + each.stood.GetRun() + ".")
	})
}
