package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// A connection of the test's own that lists chats and marks messages
type marking struct {
	*wire
	chats  []Chat
	marked []string
	refuse error
}

func (m *marking) Chats(context.Context) ([]Chat, error) { return m.chats, nil }

func (m *marking) React(_ context.Context, chat Chat, id, emoji string) error {
	m.marked = append(m.marked, "on "+chat.ID+" "+id+" "+emoji)
	return m.refuse
}

func (m *marking) Unreact(_ context.Context, chat Chat, id, emoji string) error {
	m.marked = append(m.marked, "off "+chat.ID+" "+id+" "+emoji)
	return m.refuse
}

// The runs of the test's own: where the answer of a session's run goes, and what sessions were noted
type running struct {
	promised map[string]string
	noted    []string
}

func (r *running) Promised(session string) string { return r.promised[session] }

func (r *running) Note(_ context.Context, session, text string) error {
	r.noted = append(r.noted, session+": "+text)
	return nil
}

// What a tool that sends messages asks the host: the places there are, a message posted to one, and a mark set on a message
func TestPlacesAToolSendsTo(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	ctx := context.Background()
	apps := &marking{wire: conn, chats: []Chat{{ID: "g9", Kind: Group, Title: "Weekend"}, {ID: "g8", Kind: Group, Title: "weekend"},
		{ID: "c1", Kind: Direct, Title: "Ada"}}}
	link.mu.Lock()
	link.conn = apps
	link.mu.Unlock()
	runs := &running{promised: map[string]string{}}
	g.runs = runs
	if err := cfg.Set(gatewayconfig.Home("testapp"), "h1"); err != nil {
		t.Fatal(err)
	}
	// Two chats the host talks in: one with a person alone, and one of several people
	direct := talk(t, g, link, wrote(Chat{ID: "c1", Kind: Direct}, "u1", "hello"))
	talk(t, g, link, wrote(Chat{ID: "g1", Kind: Group, Title: "#Lab"}, "u2", "hello all"))

	var listed []string
	for _, place := range g.Places(ctx, "default") {
		listed = append(listed, place.Target+"="+place.Chat.Title+"/"+place.Chat.Kind)
		if place.App != "testapp" || place.AppTitle != "Test App" || place.Home != (place.Chat.ID == "h1") {
			t.Errorf("a place is told of as %+v", place)
		}
	}
	if got := strings.Join(listed, " "); got != "testapp:h1=/ testapp:g1=#Lab/group testapp:c1=Ada/dm testapp:g9=Weekend/group testapp:g8=weekend/group" {
		t.Errorf("the places are %s", got)
	}

	// A message goes to the home chat for the app alone, to a chat by its id, by what it is called, and into a thread of it
	posted, err := g.Post(ctx, "default", "", "TestApp", "to the **home** chat")
	if err != nil || !posted.Place.Home || posted.Place.Target != "testapp:h1" || conn.last() != "h1 to the **home** chat" || posted.Sent.ID() == "" {
		t.Errorf("a message for the app alone went as %+v, %v, %q", posted, err, conn.last())
	}
	if posted, err = g.Post(ctx, "default", "", "testapp:c7", "by id"); err != nil || posted.Place.Home || posted.Place.Chat.ID != "c7" || conn.last() != "c7 by id" {
		t.Errorf("a message by id went as %+v, %v", posted, err)
	}
	if posted, err = g.Post(ctx, "default", "", "testapp:#lab", "by name"); err != nil || posted.Place.Chat.ID != "g1" || posted.Place.Chat.Kind != Group ||
		conn.last() != "g1 by name" {
		t.Errorf("a message by name went as %+v, %v", posted, err)
	}
	if posted, err = g.Post(ctx, "default", "", "testapp: Lab :t5", "into a thread"); err != nil || posted.Place.Chat.ID != "g1" ||
		posted.Place.Chat.Thread != "t5" || posted.Place.Target != "testapp:g1:t5" {
		t.Errorf("a message into a thread went as %+v, %v", posted, err)
	}
	before := len(conn.posted)
	for aim, want := range map[string]string{
		"nowhere:c1":       `There is no chat app named "nowhere". The ones connected are testapp.`,
		"":                 `There is no chat app named "". The ones connected are testapp.`,
		"testapp:weekend":  `Test App has 2 chats called "weekend": testapp:g9 and testapp:g8. Name the one meant by its id.`,
		"testapp:#nothing": `Test App knows no chat called "#nothing". List the places that can be sent to and name one of them.`,
	} {
		if _, err := g.Post(ctx, "default", "", aim, "lost"); err == nil || err.Error() != want {
			t.Errorf("a message for %q gave %v", aim, err)
		}
	}
	if len(conn.posted) != before {
		t.Errorf("a message for nowhere was posted: %v", conn.posted[before:])
	}

	// The session of a chat with one person has what was posted there from elsewhere noted, and the one that posted it is told nothing
	if posted, err = g.Post(ctx, "default", "another session", "testapp:c1", "see you at five"); err != nil || !posted.Told || len(runs.noted) != 1 ||
		!strings.HasPrefix(runs.noted[0], direct+": [You posted this in this chat from another session of yours.") ||
		!strings.HasSuffix(runs.noted[0], "\n\nsee you at five") {
		t.Errorf("a message into a chat with a session went as %+v, %v, noted %q", posted, err, runs.noted)
	}
	if posted, err = g.Post(ctx, "default", direct, "testapp:c1", "from the chat itself"); err != nil || posted.Told || len(runs.noted) != 1 {
		t.Errorf("a message a chat's own session posted was noted: %+v, %v, %q", posted, err, runs.noted)
	}
	// A chat of several people keeps it with what else was said there
	if posted, err = g.Post(ctx, "default", "another session", "testapp:g1", "meeting moved"); err != nil || !posted.Told || len(runs.noted) != 1 {
		t.Errorf("a message into a chat of several went as %+v, %v, noted %q", posted, err, runs.noted)
	}
	p := g.place(ctx, link, Chat{ID: "g1", Kind: Group})
	p.mu.Lock()
	kept := p.Remarks[len(p.Remarks)-1]
	p.mu.Unlock()
	if !kept.Own || kept.Text != "meeting moved" || kept.Route != "" {
		t.Errorf("what was posted in the chat of several is kept as %+v", kept)
	}

	// Nothing is posted where the answer of the session's run goes anyway: the chat named, or the home chat for the app alone
	runs.promised["cron session"] = "local, testapp:g1 , testapp"
	before = len(conn.posted)
	for _, aim := range []string{"testapp:g1", "testapp", "testapp:h1", "testapp:#lab"} {
		if posted, err = g.Post(ctx, "default", "cron session", aim, "the answer"); err != nil || !posted.Promised || posted.Sent.ID() != "" {
			t.Errorf("a message to %s, where the answer goes anyway, went as %+v, %v", aim, posted, err)
		}
	}
	if posted, err = g.Post(ctx, "default", "cron session", "testapp:g1:t5", "elsewhere"); err != nil || posted.Promised || len(conn.posted) != before+1 {
		t.Errorf("a message to another place of a run that delivers went as %+v, %v", posted, err)
	}

	// A mark goes on the message named, or on the last one a person wrote there, and comes off again
	if place, message, err := g.Mark(ctx, "default", "testapp:c1", "m77", "👍", false); err != nil || message != "m77" || place.Chat.ID != "c1" ||
		apps.marked[0] != "on c1 m77 👍" {
		t.Errorf("a mark on a message named went as %+v, %q, %v, %v", place, message, err, apps.marked)
	}
	hello := wrote(Chat{ID: "c1", Kind: Direct}, "u1", "hello")
	if _, message, err := g.Mark(ctx, "default", "testapp:c1", "", "👀", true); err != nil || message != hello.ID || apps.marked[1] != "off c1 "+hello.ID+" 👀" {
		t.Errorf("a mark on the last message went on %q, %v, %v", message, err, apps.marked)
	}
	if _, _, err := g.Mark(ctx, "default", "testapp:c404", "", "👀", false); err == nil || !strings.HasPrefix(err.Error(), "Name the message to mark by its id") {
		t.Errorf("a mark on no message gave %v", err)
	}
	apps.refuse = errors.New("no such emoji")
	if _, _, err := g.Mark(ctx, "default", "testapp:c1", "m77", "🦄", false); err == nil || err.Error() != "no such emoji" {
		t.Errorf("a mark the app refuses gave %v", err)
	}
	// An app that marks nothing says so
	link.mu.Lock()
	link.conn = conn
	link.mu.Unlock()
	if _, _, err := g.Mark(ctx, "default", "testapp:c1", "m77", "👍", false); !errors.Is(err, ErrNoMarks) {
		t.Errorf("a mark on an app that has none gave %v", err)
	}
}
