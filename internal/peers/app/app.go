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

// Screen is the peers screen ID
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

// run is a run that this screen started at a peer, with its state from the last read
type run struct {
	target string
	text   string
	stood  *peersv1.Standing
	err    error
}

// page lists the peers for one profile
type page struct {
	kit     *tui.Kit
	service peersv1connect.PeersServiceClient
	// profile selects the profile for the list, and empty means the profile in use
	profile string
	hub     *cards.Hub
	list    *cards.List
	listed  *peersv1.ListResponse
	loaded  bool
	err     error
	// Rows as last made: the peers, then the row that adds one
	rows []*peersv1.Peer
	// runs maps each peer name to the runs that this screen started at that peer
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

// with returns a list action that runs act on the peer in the selected row, and does nothing when the row has no peer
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
				return p.hub.Fail(plain(lang.Reason(err)))
			}
			return nil
		}
	})
}

// plain returns text that a peer sent, or that the profile stores about a peer, as one line that is safe to draw. term.SanitizeDisplay
// removes the escape sequences and control characters that could clear the screen, retitle the window or hide a line, and every run of
// spaces and line breaks becomes one space. Requests to the peer still carry the text unchanged.
func plain(text string) string {
	return strs.Line(term.SanitizeDisplay(text))
}

// cells returns the row cells: the peer name, its address and remote profile, and whether its key is stored
func (p *page) cells() [][]string {
	t := p.kit.Env.Theme
	rows := make([][]string, len(p.rows))
	for i, peer := range p.rows {
		where := plain(peer.GetUrl())
		if there := plain(peer.GetProfile()); there != "" {
			where += " · " + there
		}
		key := render.Good("Key kept", t)
		if !peer.GetKeyed() {
			key = render.Warm("No key", t)
		}
		rows[i] = []string{plain(peer.GetName()), render.Dim(where, t), key}
	}
	return rows
}

// detail returns the lines under the list about a peer: its note, and what to do while it has no key.
func (p *page) detail(peer *peersv1.Peer) []string {
	t := p.kit.Env.Theme
	var lines []string
	if note := plain(peer.GetNote()); note != "" {
		lines = append(lines, note)
	}
	if !peer.GetKeyed() {
		lines = append(lines, render.Warm("It has no key. Edit it to enter its profile's key, or put the key in this "+
			"profile's .env as "+plain(peer.GetVariable())+".", t))
	}
	return lines
}

// facts returns a peer's labeled values: the variable that stores its key, what uses it, and each run started at it from here.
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

// runStatus returns the status of a run started from here, in words. The peer sends the status, so it comes through plain.
func runStatus(started *run) string {
	switch {
	case started.err != nil:
		return "Status unknown"
	case started.stood != nil:
		return strs.Capital(strings.ReplaceAll(plain(started.stood.GetStatus()), "_", " "))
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

// fields returns the peer fields: the name for a new peer, the address, the remote profile, a note and the key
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

// change asks for changes to the peer and saves it
func (p *page) change(peer *peersv1.Peer) tea.Cmd {
	flow := p.kit.Flow(p.hub, "Change "+plain(peer.GetName()))
	return flow.Ask("Where "+plain(peer.GetName())+" is and the key its profile takes", fields(peer, false), "Save",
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
		note := done + " the peer " + plain(saved.GetPeer().GetName()) + "."
		if !saved.GetPeer().GetKeyed() {
			note += " Enter its profile's key before using it."
		}
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(note), p.load())
	})
}

// Asks to take the peer out with its key
func (p *page) remove(peer *peersv1.Peer) tea.Cmd {
	name := plain(peer.GetName())
	p.list.Confirm(cards.Question{Text: "Remove " + name + "?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing " + name + "...")
		return tui.Call(p.hub, func() (*peersv1.RemoveResponse, error) {
			return p.service.Remove(p.kit.Env.Ctx, &peersv1.RemoveRequest{Profile: p.profile, Name: peer.GetName()})
		}, func(*peersv1.RemoveResponse) tea.Cmd {
			delete(p.runs, peer.GetName())
			return tea.Batch(p.hub.Done("Removed the peer "+name+"."), p.load())
		})
	})
	return nil
}

// Asks the peer whether it answers and takes its key, and says what it found
func (p *page) check(peer *peersv1.Peer) tea.Cmd {
	name := plain(peer.GetName())
	p.hub.Busy("Asking " + name + "...")
	return tui.Call(p.hub, func() (*peersv1.CheckResponse, error) {
		return p.service.Check(p.kit.Env.Ctx, &peersv1.CheckRequest{Profile: p.profile, Target: peer.GetName()})
	}, func(health *peersv1.CheckResponse) tea.Cmd {
		// The problem can quote what the peer answered, and the profile is the name the peer gives its own profile
		if problem := health.GetProblem(); problem != "" {
			return p.hub.Fail(strs.Filled(plain(problem), "The peer "+name+" could not be checked."))
		}
		said := fmt.Sprintf("%s answered in %s (profile %s).", name, strs.Span(time.Duration(health.GetTook())*time.Millisecond),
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

// start asks for the prompt for a run at the peer, plus an optional remote profile and session, then starts the run and shows the runs
func (p *page) start(peer *peersv1.Peer) tea.Cmd {
	name := plain(peer.GetName())
	flow := p.kit.Flow(p.hub, "Run at "+name)
	return flow.Ask("A run at "+name+" answers your message and keeps running while you do something else", []cards.Field{
		{ID: "text", Label: "Prompt", Required: true},
		{ID: "profile", Label: "Remote profile", More: true},
		{ID: "session", Label: "Session there", More: true},
	}, "Start", func(values map[string]string) tea.Cmd {
		target := peer.GetName()
		if there := strings.TrimSpace(values["profile"]); there != "" {
			target += "/" + there
		}
		text := strings.TrimSpace(values["text"])
		p.hub.Busy("Starting the run at " + plain(target) + "...")
		return tui.Call(p.hub, func() (*peersv1.RunResponse, error) {
			return p.service.Run(p.kit.Env.Ctx, &peersv1.RunRequest{Profile: p.profile, Target: target, Text: text,
				Session: strings.TrimSpace(values["session"])})
		}, func(started *peersv1.RunResponse) tea.Cmd {
			p.runs[peer.GetName()] = append(p.runs[peer.GetName()], &run{target: target, text: text,
				stood: &peersv1.Standing{Run: started.GetRun(), Status: started.GetStatus(), Session: started.GetSession()}})
			note := "Started the run " + plain(started.GetRun()) + " at " + plain(target) + "."
			if !started.GetDurable() {
				note += " The peer does not keep its key across a restart."
			}
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(note), p.follow(peer))
		})
	})
}

// follow shows the runs started at the peer from here, reads them again while they are on screen, and lets the user stop each run from the
// list
func (p *page) follow(peer *peersv1.Peer) tea.Cmd {
	started := p.runs[peer.GetName()]
	if len(started) == 0 {
		return p.hub.Say("No run was started at "+plain(peer.GetName())+" from here yet.", cards.NoteInfo)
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
		// The error and the output come from the peer, so they go through term.SanitizeDisplay and keep their line breaks
		Detail: func(i int) []string {
			if i < 0 || i >= len(started) || started[i].stood == nil {
				return nil
			}
			stood := started[i].stood
			var said []string
			if stood.GetWaiting() > 0 {
				said = append(said, render.Warm(fmt.Sprintf("It waits on %s there.", strs.Count(int(stood.GetWaiting()), "approval")), t))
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
				{Label: "Session", Value: strs.Filled(plain(stood.GetSession()), "Not known yet")}}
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

// watch reads the run states again every little while, as long as their list is on screen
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
						fresh = append(fresh, "Run "+plain(ids[i])+"'s status could not be read. "+strs.Full(plain(lang.Reason(failed[i]))))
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
			// The next reading waits for the refresh time, and never comes once the app closes
			return tea.Batch(told, tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
				if !p.hub.Holds(list) {
					return nil
				}
				return p.watch(list, started)
			}))
		}
	})
}

// stop stops the run and shows its state afterward
func (p *page) stop(list *cards.List, each *run) tea.Cmd {
	p.hub.Busy("Stopping the run " + plain(each.stood.GetRun()) + "...")
	return tui.Call(p.hub, func() (*peersv1.StopResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &peersv1.StopRequest{Profile: p.profile, Target: each.target, Run: each.stood.GetRun()})
	}, func(stopped *peersv1.StopResponse) tea.Cmd {
		each.stood = stopped.GetStanding()
		list.Refresh()
		return p.hub.Done("Stopping the run " + plain(each.stood.GetRun()) + ".")
	})
}
