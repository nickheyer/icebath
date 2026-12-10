package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// marking is a mock connection supporting chat listing and reactions.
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

// running tracks promised deliveries and cross-session notes in tests.
type running struct {
	promised map[string]string
	noted    []string
}

func (r *running) Promised(session string) string { return r.promised[session] }

func (r *running) Note(_ context.Context, session, text string) error {
	r.noted = append(r.noted, session+": "+text)
	return nil
}

// TestPlacesAToolSendsTo verifies listing destinations, posting to targets, mirroring, and reacting.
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
	// Two active routes: one direct chat and one group chat.
	direct := talk(t, g, link, wrote(Chat{ID: "c1", Kind: Direct}, "u1", "hello"))
	talk(t, g, link, wrote(Chat{ID: "g1", Kind: Group, Title: "#Lab"}, "u2", "hello all"))

	var listed []string
	for _, place := range g.Places(ctx, "default") {
		listed = append(listed, place.Target+"="+place.Chat.Title+"/"+place.Chat.Kind)
		if place.App != "testapp" || place.AppTitle != "Test App" || place.Home != (place.Chat.ID == "h1") {
			t.Errorf("unexpected place metadata: %+v", place)
		}
	}
	if got := strings.Join(listed, " "); got != "testapp:h1=/ testapp:g1=#Lab/group testapp:c1=Ada/dm testapp:g9=Weekend/group testapp:g8=weekend/group" {
		t.Errorf("unexpected listed places: %s", got)
	}

	// Send to the home chat, by ID, by title, and into a thread.
	posted, err := g.Post(ctx, "default", "", "TestApp", "to the **home** chat")
	if err != nil || !posted.Place.Home || posted.Place.Target != "testapp:h1" || conn.last() != "h1 to the **home** chat" || posted.Sent.ID() == "" {
		t.Errorf("post to home chat failed: %+v, %v, %q", posted, err, conn.last())
	}
	if posted, err = g.Post(ctx, "default", "", "testapp:c7", "by id"); err != nil || posted.Place.Home || posted.Place.Chat.ID != "c7" || conn.last() != "c7 by id" {
		t.Errorf("post by ID failed: %+v, %v", posted, err)
	}
	if posted, err = g.Post(ctx, "default", "", "testapp:#lab", "by name"); err != nil || posted.Place.Chat.ID != "g1" || posted.Place.Chat.Kind != Group ||
		conn.last() != "g1 by name" {
		t.Errorf("post by title failed: %+v, %v", posted, err)
	}
	if posted, err = g.Post(ctx, "default", "", "testapp: Lab :t5", "into a thread"); err != nil || posted.Place.Chat.ID != "g1" ||
		posted.Place.Chat.Thread != "t5" || posted.Place.Target != "testapp:g1:t5" {
		t.Errorf("post into thread failed: %+v, %v", posted, err)
	}
	before := len(conn.posted)
	for aim, want := range map[string]string{
		"nowhere:c1":       `No chat app named "nowhere" exists. Connected apps: testapp.`,
		"":                 `No chat app named "" exists. Connected apps: testapp.`,
		"testapp:weekend":  `Test App has 2 chats named "weekend": testapp:g9 and testapp:g8. Use the chat ID instead.`,
		"testapp:#nothing": `Test App has no known chat named "#nothing". List available targets and use one of them.`,
	} {
		if _, err := g.Post(ctx, "default", "", aim, "lost"); err == nil || err.Error() != want {
			t.Errorf("Post(%q) error = %v, want %q", aim, err, want)
		}
	}
	if len(conn.posted) != before {
		t.Errorf("unexpected messages posted for invalid targets: %v", conn.posted[before:])
	}

	// Posts from another session are mirrored into a direct chat's session, excluding posts from that session itself.
	if posted, err = g.Post(ctx, "default", "another session", "testapp:c1", "see you at five"); err != nil || !posted.Told || len(runs.noted) != 1 ||
		!strings.HasPrefix(runs.noted[0], direct+": [You posted this in this chat from another session.") ||
		!strings.HasSuffix(runs.noted[0], "\n\nsee you at five") {
		t.Errorf("cross-session post to direct chat failed: %+v, %v, noted %q", posted, err, runs.noted)
	}
	if posted, err = g.Post(ctx, "default", direct, "testapp:c1", "from the chat itself"); err != nil || posted.Told || len(runs.noted) != 1 {
		t.Errorf("same-session post was mirrored unexpectedly: %+v, %v, %q", posted, err, runs.noted)
	}
	// Group chats record cross-session posts in shared chat history.
	if posted, err = g.Post(ctx, "default", "another session", "testapp:g1", "meeting moved"); err != nil || !posted.Told || len(runs.noted) != 1 {
		t.Errorf("cross-session post to group chat failed: %+v, %v, noted %q", posted, err, runs.noted)
	}
	p := g.place(ctx, link, Chat{ID: "g1", Kind: Group})
	p.mu.Lock()
	kept := p.Remarks[len(p.Remarks)-1]
	p.mu.Unlock()
	if !kept.Own || kept.Text != "meeting moved" || kept.Route != "" {
		t.Errorf("unexpected group remark recorded: %+v", kept)
	}

	// Skip posting when the session's active run already delivers to that chat or home chat.
	runs.promised["cron session"] = "local, testapp:g1 , testapp"
	before = len(conn.posted)
	for _, aim := range []string{"testapp:g1", "testapp", "testapp:h1", "testapp:#lab"} {
		if posted, err = g.Post(ctx, "default", "cron session", aim, "the answer"); err != nil || !posted.Promised || posted.Sent.ID() != "" {
			t.Errorf("Post(%s) should be promised: %+v, %v", aim, posted, err)
		}
	}
	if posted, err = g.Post(ctx, "default", "cron session", "testapp:g1:t5", "elsewhere"); err != nil || posted.Promised || len(conn.posted) != before+1 {
		t.Errorf("Post to different thread failed: %+v, %v", posted, err)
	}

	// Add and remove reactions by explicit ID or defaulting to the latest user message.
	if place, message, err := g.Mark(ctx, "default", "testapp:c1", "m77", "👍", false); err != nil || message != "m77" || place.Chat.ID != "c1" ||
		apps.marked[0] != "on c1 m77 👍" {
		t.Errorf("explicit Mark failed: %+v, %q, %v, %v", place, message, err, apps.marked)
	}
	hello := wrote(Chat{ID: "c1", Kind: Direct}, "u1", "hello")
	if _, message, err := g.Mark(ctx, "default", "testapp:c1", "", "👀", true); err != nil || message != hello.ID || apps.marked[1] != "off c1 "+hello.ID+" 👀" {
		t.Errorf("defaulted Mark failed: %q, %v, %v", message, err, apps.marked)
	}
	if _, _, err := g.Mark(ctx, "default", "testapp:c404", "", "👀", false); err == nil || !strings.HasPrefix(err.Error(), "Provide a message ID to react to") {
		t.Errorf("Mark with unknown chat error = %v", err)
	}
	apps.refuse = errors.New("no such emoji")
	if _, _, err := g.Mark(ctx, "default", "testapp:c1", "m77", "🦄", false); err == nil || err.Error() != "no such emoji" {
		t.Errorf("Mark error = %v, want 'no such emoji'", err)
	}
	// Connections without Reactor return ErrNoMarks.
	link.mu.Lock()
	link.conn = conn
	link.mu.Unlock()
	if _, _, err := g.Mark(ctx, "default", "testapp:c1", "m77", "👍", false); !errors.Is(err, ErrNoMarks) {
		t.Errorf("Mark without Reactor error = %v, want ErrNoMarks", err)
	}
}
