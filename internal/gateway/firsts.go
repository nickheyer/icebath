package gateway

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/app/tips"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// What a chat hears, and what the agent is told, the first time: a chat on a chat app with no home chat is told once how to set one,
// and the first message after an automatic reset tells the agent that the session is new and where the chat's earlier one is.

// homeTip tells a chat how to make itself the home chat of a chat app that has none.
const homeTip = "📬 No home chat is set for %s. A home chat is where icebath delivers the results of scheduled jobs and messages " +
	"sent to %s without a chat. Send %s here to make this chat the home chat, or ignore this to skip."

// setHome is the chat command that makes a chat the home chat, named here only to check that the person may run it.
const setHome = "sethome"

// Spelling is implemented by connections whose chat app reaches a command another way than /name, such as a command it offers only
// through its own parent command.
type Spelling interface {
	// Spelled returns how a person types the named command, without its slash, in a chat of this chat app, such as /icebath sethome.
	Spelled(command string) string
}

// typedAs returns how a person types the named command in link's chat app: /name, or the form the connection gives (Spelling).
func typedAs(link *Link, command string) string {
	if conn, err := link.connection(); err == nil {
		if spelling, ok := conn.(Spelling); ok {
			if typed := strings.TrimSpace(spelling.Spelled(command)); typed != "" {
				return typed
			}
		}
	}
	return "/" + command
}

// resetTip returns what the notice of a session someone started with a reset word ends with: one feature tip about a command that
// chat app offers, in ctx's language. It is empty where the profile turned feature tips off.
func (g *Gateway) resetTip(ctx context.Context, cfg *config.Config, platform string) string {
	if !cfg.GetBool(appconfig.Tips) {
		return ""
	}
	tip, ok := tips.Random(tips.For(g.commands, cfg, surface.Client{Surface: platform}))
	if !ok {
		return ""
	}
	return "\n\n💡 Tip: " + lang.Of(ctx).Copy(tip.Key, tip.Text)
}

// interruptedNote tells the agent, before a person's message, that the reply before it was cut short when icebath stopped and is not
// being resumed by itself, so the new message decides what becomes of the unfinished task.
const interruptedNote = "[System note: Your previous turn in this chat was interrupted mid-run when icebath stopped. Any command in " +
	"the history that restarts or stops icebath has already run. Do not run it again and do not check that it ran. The person's new " +
	"message below comes first. If it asks to continue, or steers or corrects the interrupted task, carry on with that task from the " +
	"history. If it cancels the task or asks about something else, follow the new message and do not resume the old task unasked. " +
	"Do not run again a tool call whose result is in the history: resume from the first step that has no recorded result. A tool " +
	"call with no recorded result has an unknown effect, so look at the current state before trying it again. If the effect cannot " +
	"be checked and trying again could repeat something external or irreversible, stop and ask the person one specific question " +
	"about that step.]"

// interruptedBefore returns interruptedNote when a message about to be sent on r follows a reply that icebath's stop cut short and
// that is not running again: the route still records the interruption, no reply runs there, and the session's ledger still holds the
// unsettled turn. A turn the agent resumed by itself carries its own note, and one that ended since needs none.
func (g *Gateway) interruptedBefore(ctx context.Context, link *Link, r *route) string {
	r.mu.Lock()
	session, pending, busy := r.Session, !r.ResumePending.IsZero() && !r.Suspended, r.busy
	r.mu.Unlock()
	if !pending || busy {
		return ""
	}
	store, err := g.store(link.Config)
	if err != nil {
		return ""
	}
	if cut, _, err := cutTurn(ctx, store, session); err != nil || !cut {
		return ""
	}
	return interruptedNote
}

// automatic lists the reasons a chat's session is replaced without anyone asking.
var automatic = []string{sessions.EndIdle, sessions.EndDaily, sessions.EndSuspended, sessions.EndResumeExpired}

// reset is what the first message of a session an automatic reset started tells the agent.
type reset struct {
	// why is the reason the earlier session ended, and from is that session.
	why, from string
}

// noted records on r that an automatic reset replaced session from, so the agent hears of it with the next message.
func (r *route) noted(why, from string) {
	if !slices.Contains(automatic, why) || from == "" {
		return
	}
	r.mu.Lock()
	r.restarted = reset{why: why, from: from}
	r.mu.Unlock()
}

// renewed returns, once, the note that tells the agent an automatic reset started this session: why, that nothing of the earlier
// session is in context, and which session to recall when the person refers to earlier work in this chat, so the agent does not take
// an unrelated recent session for it.
func (r *route) renewed() string {
	r.mu.Lock()
	was, thread := r.restarted, r.Chat.Thread != ""
	r.restarted = reset{}
	r.mu.Unlock()
	if was.from == "" {
		return ""
	}
	why := "this chat was idle for longer than the idle reset allows"
	switch was.why {
	case sessions.EndDaily:
		why = "the daily reset came due"
	case sessions.EndSuspended, sessions.EndResumeExpired:
		why = "a reply that was interrupted could not be resumed"
	}
	where := "chat"
	if thread {
		where = "thread"
	}
	return "[System note: A new session was started for this " + where + " because " + why + ". Nothing of the earlier session is in " +
		"your context. This " + where + " had an earlier session (session ID " + was.from + "). If the person refers to earlier work " +
		"here, or the request depends on this " + where + "'s history, recall that session before acting, and do not assume an " +
		"unrelated recent session is the right context.]"
}

// homeTipped tells the chat of a route that was just made, after its first reply, how to set a home chat, when its chat app has
// none, nobody was told before, and the person who wrote may run the command that sets one. A chat of people who cannot set it would
// only learn how the bot is set up.
func (g *Gateway) homeTipped(ctx context.Context, f *follow) {
	link, r := f.link, f.route
	r.mu.Lock()
	fresh, chat, user := r.fresh, r.Chat, r.starter
	r.fresh = false
	r.mu.Unlock()
	cfg, name := link.Config, link.Platform.Name
	if !fresh || user.ID == "" || user.Bot || cfg.GetString(gatewayconfig.Home(name)) != "" || cfg.GetBool(gatewayconfig.HomeTipped(name)) {
		return
	}
	var titles []string
	if chat.Title != "" {
		titles = append(titles, chat.Title)
	}
	// Who may run a command in the chat is decided by the profile whose bot the chat reached, as for every command typed there.
	bot := link
	if link.parent != nil {
		bot = link.parent
	}
	may, _, _ := g.access.Commanding(bot.Config, access.Request{Platform: name, Chat: chat.ID, Kind: kindOf(chat.Kind), Thread: chat.Thread,
		User: user.ID, Aliases: user.Aliases, Name: user.Name, Bot: user.Bot, Roles: user.Roles, ChatAliases: titles,
		Trusted: link.Platform.Access.Trusted}, setHome)
	if !may {
		return
	}
	if err := cfg.Change(gatewayconfig.HomeTipped(name), true); err != nil {
		link.Log().Debug().Err(err).Msg("Could not record that the home chat tip was shown")
		return
	}
	title := cmp.Or(link.Platform.Title, name)
	g.tell(ctx, link, r, fmt.Sprintf(homeTip, title, title, typedAs(link, setHome)))
}

// Outfit says what a session runs on, for the notice that tells a chat an automatic reset started a new session.
type Outfit struct {
	// Model and Provider name the route the session's next reply takes.
	Model, Provider string
	// Mixture names the mixture of models that writes the session's replies, whose acting model Model and Provider then name. It is
	// empty for a session without one.
	Mixture string
	// Window is the model's context window in tokens, 0 when unknown, and Known says how it is known: WindowSet, WindowDetected or
	// WindowAssumed.
	Window int64
	Known  string
	// Endpoint is the address requests go to when it is on this machine, else empty.
	Endpoint string
}

// How a context window is known (Outfit.Known).
const (
	// WindowSet marks a window a setting gives.
	WindowSet = "set"
	// WindowDetected marks a window the provider or a model catalog reported.
	WindowDetected = "detected"
	// WindowAssumed marks a default no source confirmed, which a setting can correct.
	WindowAssumed = "assumed"
)

// Outfitter is implemented by agents that can tell what a session runs on before its first reply.
type Outfitter interface {
	// Outfit returns what session runs on, and false when it cannot be told.
	Outfit(ctx context.Context, session string) (Outfit, bool)
}

// outfitted returns the lines that follow an automatic reset notice: the model, the provider and the context window of the new
// session with how the window is known, and the address when the model runs on this machine. A window that is only assumed shows
// here, where the person can correct it before a long session depends on it. It is empty when the agent cannot tell.
func (g *Gateway) outfitted(ctx context.Context, link *Link, r *route) string {
	agent, ok := g.agent()
	outfitter, able := agent.(Outfitter)
	if !ok || !able {
		return ""
	}
	// The chat's own model is part of what the session runs on, so the chat's rules reach the new session before it is asked.
	g.tune(ctx, link, r, agent)
	r.mu.Lock()
	session := r.Session
	r.mu.Unlock()
	outfit, ok := outfitter.Outfit(ctx, session)
	if !ok || outfit.Model == "" {
		return ""
	}
	lines := []string{"◆ Model: " + outfit.Model}
	if outfit.Provider != "" {
		lines = append(lines, "◆ Provider: "+outfit.Provider)
	}
	if outfit.Mixture != "" {
		lines = append(lines, "◆ Mixture: "+outfit.Mixture+", with this model acting on its advice")
	}
	if outfit.Window > 0 {
		how := "detected"
		switch outfit.Known {
		case WindowSet:
			how = "from the settings"
		case WindowAssumed:
			how = "assumed, not a detected limit: set the model's context window in the settings to correct it"
		}
		lines = append(lines, "◆ Context: "+windowSize(outfit.Window)+" tokens ("+how+")")
	}
	if outfit.Endpoint != "" {
		lines = append(lines, "◆ Endpoint: "+outfit.Endpoint)
	}
	return "\n\n" + strings.Join(lines, "\n")
}

// windowSize writes a token count the short way: 1.0M, 128K, or the number below a thousand.
func windowSize(tokens int64) string {
	switch {
	case tokens >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(tokens)/1_000_000)
	case tokens >= 1_000:
		return fmt.Sprintf("%dK", tokens/1_000)
	}
	return fmt.Sprint(tokens)
}
