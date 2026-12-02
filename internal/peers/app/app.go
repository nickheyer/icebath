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
	{ID: "peers.check", Context: peersContext, Label: "check", Doc: "Ask the peer in hand whether it answers and takes its key",
		Default: []string{"c"}},
	{ID: "peers.run", Context: peersContext, Label: "run", Doc: "Start a run at the peer in hand that answers what you write",
		Default: []string{"r"}},
	{ID: "peers.runs", Context: peersContext, Label: "runs", Doc: "See and stop the runs started at the peer in hand",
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
		Short:   "Other icebaths this profile reaches, and runs started there",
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
		Intro:   p.intro,
		Columns: []render.Column{{}, {}, {}},
		Rows:    p.cells,
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No peers yet. Press the key of add to give the address of another icebath and its key.")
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
				p.hub.Busy("Reading the peers…")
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
	p.hub.Busy("Reading the peers…")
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

// Line above the rows: the address other icebaths reach this one at, or that they can't
func (p *page) intro() []string {
	if p.listed == nil {
		return nil
	}
	t := p.kit.Env.Theme
	if reached := p.listed.GetReachedAt(); reached != "" {
		return []string{render.Dim("Other icebaths reach this one at "+reached+".", t)}
	}
	return []string{render.Dim("Other icebaths can't reach this one until Public address is set in Settings, under Server.", t)}
}

// Reads the peers again, the note that says they are being read going once they are
func (p *page) load() tea.Cmd {
	before := p.listed
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &peersv1.ListRequest{Profile: p.profile})
		same := err == nil && before != nil && proto.Equal(listed, before)
		return func() tea.Cmd {
			if p.hub.Waiting() {
				p.hub.Quiet()
			}
			p.loaded, p.err = true, err
			if err == nil && !same {
				p.listed = listed
				p.rows = listed.GetPeers()
			}
			p.list.Refresh()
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

// Lines under the list about a peer: its note, where its key is kept, what counts on it and the runs started at it from here
func (p *page) detail(peer *peersv1.Peer) []string {
	t := p.kit.Env.Theme
	var lines []string
	if note := peer.GetNote(); note != "" {
		lines = append(lines, note)
	}
	if peer.GetKeyed() {
		lines = append(lines, render.Dim("Its key is kept in the .env of the profile as "+peer.GetVariable()+".", t))
	} else {
		lines = append(lines, render.Warm("No key is kept for it. Change it to give the key of its profile, or put it in the .env of the "+
			"profile as "+peer.GetVariable()+".", t))
	}
	if needs := peer.GetNeeds(); len(needs) > 0 {
		lines = append(lines, render.Dim("Used by "+strs.And(needs)+".", t))
	}
	for _, started := range p.runs[peer.GetName()] {
		lines = append(lines, render.Dim(runLine(started), t))
	}
	return lines
}

// One run started from here as a line: what it answers and how it stands
func runLine(started *run) string {
	status := "starting"
	switch {
	case started.err != nil:
		status = tui.Reason(started.err)
	case started.stood != nil:
		status = strings.ReplaceAll(started.stood.GetStatus(), "_", " ")
	}
	return fmt.Sprintf("Run %s at %s: %s — %s", started.stood.GetRun(), started.target, status, strs.Clip(strs.Line(started.text), 60))
}

// The fields of a peer: its name when it is new, its address, the profile there, a note, and its key
func fields(peer *peersv1.Peer, adding bool) []cards.Field {
	var out []cards.Field
	if adding {
		out = append(out, cards.Field{ID: "name", Label: "Name", Required: true,
			Help: "What you call it: lower case letters, digits, dashes and underscores"})
	}
	key := cards.Field{ID: "key", Label: "Key", Kind: cards.FieldSecret,
		Help: "The key of the API of its profile, API_SERVER_KEY in the .env of that profile there"}
	if peer.GetKeyed() {
		key.Placeholder = "Kept as it is"
	}
	return append(out,
		cards.Field{ID: "url", Label: "Address", Value: peer.GetUrl(), Required: true,
			Help: "The address of the server of that icebath, such as http://spark.lan:7433"},
		cards.Field{ID: "profile", Label: "Profile there", Value: peer.GetProfile(),
			Help: "The profile of that icebath this peer stands for, the one its server runs on when empty"},
		cards.Field{ID: "note", Label: "Note", Value: peer.GetNote(), Help: "What this peer is, in your words"},
		key)
}

// Asks for a new peer and adds it
func (p *page) add() tea.Cmd {
	flow := p.kit.Flow(p.hub, "Add a peer")
	return flow.Ask("Another icebath this profile reaches, and the key its profile takes", fields(nil, true), "Add",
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
	p.hub.Busy("Keeping the peer…")
	return tui.Call(p.hub, func() (*peersv1.SaveResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &peersv1.SaveRequest{Profile: p.profile, Peer: peer, Key: strings.TrimSpace(key)})
	}, func(saved *peersv1.SaveResponse) tea.Cmd {
		note := done + " the peer " + saved.GetPeer().GetName() + "."
		if !saved.GetPeer().GetKeyed() {
			note += " Give it the key of its profile before it is used."
		}
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(note), p.load())
	})
}

// Asks to take the peer out with its key
func (p *page) remove(peer *peersv1.Peer) tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Remove the peer " + peer.GetName() + " and its key?", Verb: "Remove"}, func() tea.Cmd {
		p.hub.Busy("Removing " + peer.GetName() + "…")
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
	p.hub.Busy("Asking " + peer.GetName() + "…")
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
	return flow.Ask("A run at "+peer.GetName()+" answers what you write and goes on while you do something else", []cards.Field{
		{ID: "text", Label: "Prompt", Required: true, Help: "What the agent of the profile there answers"},
		{ID: "profile", Label: "Profile there", Placeholder: strs.Filled(peer.GetProfile(), "The peer's own"), More: true,
			Help: "Another profile of that icebath that takes the same key, the peer's own when empty"},
		{ID: "session", Label: "Session there", More: true, Help: "A session of that profile the run answers in, one of its own when empty"},
	}, "Start", func(values map[string]string) tea.Cmd {
		target := peer.GetName()
		if there := strings.TrimSpace(values["profile"]); there != "" {
			target += "/" + there
		}
		text := strings.TrimSpace(values["text"])
		p.hub.Busy("Starting the run at " + target + "…")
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
		Columns: []render.Column{{}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(started))
			for i, each := range started {
				status := "starting"
				switch {
				case each.err != nil:
					status = render.Warm(tui.Reason(each.err), t)
				case each.stood != nil:
					status = strings.ReplaceAll(each.stood.GetStatus(), "_", " ")
				}
				rows[i] = []string{strs.Clip(strs.Line(each.text), 60), status}
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(started) || started[i].stood == nil {
				return nil
			}
			stood := started[i].stood
			lines := []string{render.Dim("Run "+stood.GetRun()+" at "+started[i].target+", session "+strs.Filled(stood.GetSession(),
				"not known yet"), t)}
			if stood.GetWaiting() > 0 {
				lines = append(lines, render.Warm(fmt.Sprintf("It waits on %s there.", strs.Count(int(stood.GetWaiting()), "approval")), t))
			}
			if failed := stood.GetError(); failed != "" {
				lines = append(lines, render.Warm(strs.Full(failed), t))
			}
			if output := strings.TrimSpace(stood.GetOutput()); output != "" {
				lines = append(lines, "", output)
			}
			return lines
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
	return tui.Behind(func() func() tea.Cmd {
		for _, each := range started {
			if each.stood == nil || each.stood.GetRun() == "" {
				continue
			}
			answered, err := p.service.Status(p.kit.Env.Ctx, &peersv1.StatusRequest{Profile: p.profile, Target: each.target,
				Run: each.stood.GetRun()})
			if err == nil {
				each.stood, each.err = answered.GetStanding(), nil
			} else {
				each.err = err
			}
		}
		return func() tea.Cmd {
			list.Refresh()
			if !p.hub.Holds(list) {
				return nil
			}
			return tui.Behind(func() func() tea.Cmd {
				time.Sleep(refresh)
				return func() tea.Cmd {
					if !p.hub.Holds(list) {
						return nil
					}
					return p.watch(list, started)
				}
			})
		}
	})
}

// Stops the run and shows how it stands after
func (p *page) stop(list *cards.List, each *run) tea.Cmd {
	p.hub.Busy("Stopping the run " + each.stood.GetRun() + "…")
	return tui.Call(p.hub, func() (*peersv1.StopResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &peersv1.StopRequest{Profile: p.profile, Target: each.target, Run: each.stood.GetRun()})
	}, func(stopped *peersv1.StopResponse) tea.Cmd {
		each.stood = stopped.GetStanding()
		list.Refresh()
		return p.hub.Done("Stopping the run " + each.stood.GetRun() + ".")
	})
}
