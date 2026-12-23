package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// branchHere is the leading /branch word that keeps the branch in the current chat instead of a new thread.
const branchHere = "here"

// branchWords splits the /branch argument into whether to branch in place and the branch title. Only a leading "here" (or "--here")
// is a word of its own; everything else is the title.
func branchWords(argument string) (here bool, title string) {
	argument = strings.TrimSpace(argument)
	head, rest, _ := strings.Cut(argument, " ")
	if strings.EqualFold(strings.TrimLeft(head, "-"), branchHere) {
		return true, strings.TrimSpace(rest)
	}
	return false, argument
}

// Branch runs /branch [here] [title] from session: it copies the chat's session into a new branch. Where the chat app can open a
// thread, the branch continues in a new sibling thread and this chat stays on the original session, so both paths stay alive; with
// "here", or where no thread can be opened, this chat switches to the branch. Replies are posted to the chat directly, because the
// command's own reply would land in the session the chat may just have left.
func (g *Gateway) Branch(ctx context.Context, cfg *config.Config, session, argument string) (said, branch string, err error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return g.branchApart(ctx, cfg, session, argument)
	}
	return "", "", g.branchChat(ctx, link, r, argument)
}

// branchApart branches a session no chat is linked to (a local window or a client session), names the branch and returns its ID,
// leaving the caller on the original session.
func (g *Gateway) branchApart(ctx context.Context, cfg *config.Config, session, argument string) (string, string, error) {
	store, err := g.store(cfg)
	if err != nil {
		return "", "", err
	}
	said, err := store.Conversation(ctx, session, sessions.Display, true)
	if err != nil {
		return "", "", err
	}
	if !slices.ContainsFunc(said, func(m *sessionsv1.Message) bool {
		return (m.GetRole() == sessionsv1.Role_ROLE_USER || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT) && strings.TrimSpace(m.GetText()) != ""
	}) {
		return "There is nothing to branch yet. Send a message first.", "", nil
	}
	_, title := branchWords(argument)
	branched, err := store.Branch(ctx, &sessionsv1.BranchRequest{Id: session, Title: strs.Line(title), Profile: cfg.Profile()})
	if err != nil {
		return "", "", fmt.Errorf("Could not create the branch. %s", strs.Full(err.Error()))
	}
	return "Branched into " + titled(branched) + " (" + branched.GetId() + "). This session stays as it was; open the branch from " +
		"your session list.", branched.GetId(), nil
}

// branchChat branches the session of the chat on route r.
func (g *Gateway) branchChat(ctx context.Context, link *Link, r *route, argument string) error {
	agent, ok := g.agent()
	if !ok {
		return ErrNoAgent
	}
	store, err := g.store(link.Config)
	if err != nil {
		return err
	}
	r.mu.Lock()
	current, from := r.Session, r.User
	r.mu.Unlock()
	said, err := store.Conversation(ctx, current, sessions.Display, true)
	if err != nil {
		return err
	}
	asked := 0
	spoken := slices.ContainsFunc(said, func(m *sessionsv1.Message) bool {
		return (m.GetRole() == sessionsv1.Role_ROLE_USER || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT) && strings.TrimSpace(m.GetText()) != ""
	})
	for _, m := range said {
		if m.GetRole() == sessionsv1.Role_ROLE_USER && strings.TrimSpace(m.GetText()) != "" {
			asked++
		}
	}
	if !spoken {
		g.brief(ctx, link, r, "There is nothing to branch yet. Send a message first.")
		return nil
	}
	here, title := branchWords(argument)
	title = terminal.RedactChat(link.Config, strs.Line(title))
	// The thread is opened before the copy, so a thread that cannot be opened never leaves a branch nobody can reach.
	var thread Chat
	threaded := false
	if !here {
		thread, threaded = g.sibling(ctx, link, r, title)
	}
	branched, err := store.Branch(ctx, &sessionsv1.BranchRequest{Id: current, Title: title, Profile: link.Profile(), Source: link.Platform.Name})
	if err != nil {
		return fmt.Errorf("Could not create the branch. %s", strs.Full(err.Error()))
	}
	copied := strs.Count(asked, "message")
	if threaded {
		// A branch named by nobody takes the next title of its lineage from the store, and its thread takes the same name.
		if title == "" {
			thread = g.renameBranch(ctx, link, thread, terminal.RedactChat(link.Config, strs.Line(titled(branched))))
		}
		if err := g.branchInto(ctx, link, store, thread, from, branched); err != nil {
			return err
		}
		g.tell(ctx, link, r, "Branched into "+titled(branched)+" ("+branched.GetId()+") with "+copied+" in "+threadNamed(link, thread)+
			". This chat stays on the original session.")
		return nil
	}
	if err := g.bind(ctx, link, r, store, branched.GetId()); err != nil {
		return err
	}
	if err := g.stampPeer(ctx, link, r, store, branched.GetId()); err != nil {
		return err
	}
	if err := agent.Leave(ctx, current, branched.GetId(), sessions.EndSwitch); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", current).Err(err).Msg("Previous session did not end cleanly after a branch")
	}
	used(ctx, link, store, branched.GetId())
	g.followed(link, r, true)
	told := "Branched into " + titled(branched) + " (" + branched.GetId() + ") with " + copied + ". This chat continues the branch; send " +
		"/resume to go back to the original."
	if !here {
		told += " This chat cannot open a thread for it, so the branch continues here."
	}
	g.tell(ctx, link, r, told)
	return nil
}

// sibling opens a new thread beside the route's chat for a branch titled title, reporting false when the chat app cannot open one
// there (no threads, a direct chat that cannot hold threads, or a failure), so the branch continues in place.
func (g *Gateway) sibling(ctx context.Context, link *Link, r *route, title string) (Chat, bool) {
	conn, err := link.connection()
	if err != nil {
		return Chat{}, false
	}
	threader, ok := conn.(Threader)
	if !ok {
		return Chat{}, false
	}
	parent := r.chat()
	parent.Thread, parent.Topic = "", ""
	name := title
	if name == "" {
		name = "Branch"
	}
	thread, err := threader.Thread(ctx, parent, "", name)
	if err != nil || thread.Thread == "" {
		if err != nil {
			link.Log().Debug().Str("chat", parent.ID).Err(err).Msg("Could not open a thread for a branch; branching in place")
		}
		return Chat{}, false
	}
	thread = merged(parent, thread)
	if thread.Topic == "" {
		thread.Topic = name
	}
	return thread, true
}

// Pointer is implemented by connections that can write a reference to a thread that the chat app renders as a link to it, such as a
// channel mention, so a notice can point at a thread icebath opened.
type Pointer interface {
	Pointer(thread Chat) string
}

// threadNamed refers to the new thread for a notice in the chat it was opened from: the chat app's own link to it when it has one,
// else its name.
func threadNamed(link *Link, thread Chat) string {
	if conn, err := link.connection(); err == nil {
		if pointer, ok := conn.(Pointer); ok {
			if ref := strings.TrimSpace(pointer.Pointer(thread)); ref != "" {
				return ref
			}
		}
	}
	if thread.Topic != "" {
		return "the new thread " + thread.Topic
	}
	return "a new thread"
}

// renameBranch renames a branch thread opened under a placeholder name to title, on chat apps that can rename threads, and returns
// the thread as it is named now.
func (g *Gateway) renameBranch(ctx context.Context, link *Link, thread Chat, title string) Chat {
	if title == "" || title == thread.Topic {
		return thread
	}
	conn, err := link.connection()
	if err != nil {
		return thread
	}
	renamer, ok := conn.(Renamer)
	if !ok {
		return thread
	}
	if err := renamer.Rename(ctx, thread, thread.Topic, title); err != nil {
		link.Log().Debug().Str("chat", thread.ID).Str("thread", thread.Thread).Err(err).Msg("Could not name a branch thread after its branch")
		return thread
	}
	thread.Topic = title
	return thread
}

// branchInto binds the new thread chat to the branched session for the person who asked, follows it, and opens the thread with a
// recap so the person can continue there.
func (g *Gateway) branchInto(ctx context.Context, link *Link, store sessions.Store, chat Chat, from Person, branched *sessionsv1.Session) error {
	if shared(chat) {
		g.access.Engage(ctx, link.Config, link.Platform.Name, chat.ID, chat.Thread)
	}
	key := g.key(link, chat, from)
	personalChat := personal(link.Config, chat) && from.ID != ""
	g.mu.Lock()
	r := g.routes[key]
	if r == nil {
		r = &route{Key: key, Profile: link.Profile(), Platform: link.Platform.Name, Chat: chat, User: from, Personal: personalChat,
			Updated: time.Now(), mu: memlock.New("route")}
		g.routes[key] = r
	}
	g.mu.Unlock()
	r.mu.Lock()
	r.Chat, r.User, r.Personal, r.Updated = merged(r.Chat, chat), from, personalChat, time.Now()
	r.Threaded, r.Titled = true, chat.Topic
	r.mu.Unlock()
	// A thread may answer more people than the session it was branched from, so a protection that was off there does not come along
	// unless this person may turn it off in the thread too, and it is back on before the thread reaches the branch (principal.go).
	tightened, err := g.tighten(ctx, link, r, branched.GetId(), from)
	if err != nil {
		g.forget(ctx, store, link, r)
		return err
	}
	if err := g.bind(ctx, link, r, store, branched.GetId()); err != nil {
		g.forget(ctx, store, link, r)
		return err
	}
	if err := g.stampPeer(ctx, link, r, store, branched.GetId()); err != nil {
		return err
	}
	if tightened != "" {
		g.tell(ctx, link, r, tightened)
	}
	used(ctx, link, store, branched.GetId())
	g.followed(link, r, true)
	g.tell(ctx, link, r, "This thread continues "+titled(branched)+", a branch of the chat it was opened from."+
		g.recap(ctx, store, branched.GetId()))
	return nil
}
