package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// loginWait bounds a sign-in started from a chat, so an abandoned code stops holding the one sign-in slot.
const loginWait = 15 * time.Minute

// Confidential is implemented by connections that can vouch that a direct chat reaches only the one person in it, so /login may post a
// sign-in link and code there. /login refuses in every chat its connection does not vouch for: on some chat apps a "direct" chat is a
// published topic, a shared stream, or another agent, and a sign-in posted there would be published rather than delivered.
type Confidential interface {
	Confidential(chat Chat) bool
}

// signing is a provider sign-in running from a chat. One runs at a time in this process, because each holds its flow's polling or
// callback for as long as its code lives.
type signing struct {
	// key names the profile, chat, and person it runs for.
	key    string
	cancel context.CancelFunc
	// cancelled is set when another /login replaced it or its person cancelled it, and saving once its account is being written.
	cancelled, saving bool
}

// signIns is what /login needs from the provider host, handed over by the kernel.
type signIns struct {
	providers *provider.Registry
	ways      func() []credentials.SignIn
}

// loginState guards the sign-in hand-over and the running sign-in.
type loginState struct {
	mu      sync.Mutex
	from    *signIns
	running *signing
}

// SigningIn hands over the provider accounts /login fills and the sign-in flows plugins offer.
func (g *Gateway) SigningIn(providers *provider.Registry, ways func() []credentials.SignIn) {
	g.login.mu.Lock()
	defer g.login.mu.Unlock()
	g.login.from = &signIns{providers: providers, ways: ways}
}

// chatWay returns the sign-in flow /login runs for instance: one a person can finish from a phone or another computer (a link and a
// code), never one that reads files on this computer, needs a person at it, or happens outside icebath.
func chatWay(ways []credentials.SignIn, instance provider.Instance) (credentials.SignIn, bool) {
	for _, way := range ways {
		_, preset := way.For[instance.Spec.Name]
		if (way.Spec == instance.Spec.Name || preset) && way.Type == credentials.OAuth && !way.Attended && way.Elsewhere == "" {
			return way, true
		}
	}
	return credentials.SignIn{}, false
}

// Login runs /login [provider | cancel] from session: a provider sign-in a person finishes on their own device from a direct chat. The
// link and code arrive in the chat, the sign-in waits in the background, and the result is posted when it ends. A sign-in that needs a
// browser that comes back to the computer icebath runs on, or input icebath cannot ask for in a chat, is refused with where to do it
// instead.
func (g *Gateway) Login(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "Sign in to providers with /providers. /login is for chat apps, where it posts a link and a code.", nil
	}
	g.login.mu.Lock()
	from := g.login.from
	g.login.mu.Unlock()
	if from == nil {
		return "", errors.New("Provider sign-in is not available in this icebath instance.")
	}
	chat := r.chat()
	r.mu.Lock()
	person := r.User
	r.mu.Unlock()
	conn, err := link.connection()
	if err != nil {
		return "", err
	}
	if cmp.Or(chat.Kind, Direct) != Direct {
		return "", errors.New("For safety, /login only works in a direct chat that only you can read, so sign-in links and codes are " +
			"never posted where others can see them. Message the bot directly, or sign in from your icebath client with /providers.")
	}
	if confidential, ok := conn.(Confidential); !ok || !confidential.Confidential(chat) {
		return "", fmt.Errorf("%s cannot confirm that this chat reaches only you, so /login posts no sign-in link or code here. Sign in "+
			"from your icebath client with /providers.", link.Platform.Title)
	}
	if who := g.answererOf(link, r, person); who.limited && !who.admin {
		return "", errors.New("Only an admin of this chat app can sign icebath in to providers from a chat.")
	}
	key := strings.Join([]string{cfg.Profile(), link.Platform.Name, chat.ID, chat.Thread, person.ID}, "\x00")
	word := strings.ToLower(strings.TrimSpace(argument))
	if word == "cancel" {
		g.login.mu.Lock()
		defer g.login.mu.Unlock()
		running := g.login.running
		if running == nil || running.key != key {
			return "No sign-in of yours is running.", nil
		}
		if running.saving {
			return "That sign-in already finished and its account is being saved.", nil
		}
		running.cancelled = true
		running.cancel()
		return "Cancelled the sign-in.", nil
	}
	ways := from.ways()
	var offered []string
	var instance provider.Instance
	found := false
	for _, each := range from.providers.Instances(link.Config) {
		if _, ok := chatWay(ways, each); !ok {
			continue
		}
		offered = append(offered, each.ID)
		if word != "" && (strings.EqualFold(each.ID, word) || strings.EqualFold(each.Spec.DisplayName, word)) {
			instance, found = each, true
		}
	}
	slices.Sort(offered)
	switch {
	case word == "" && len(offered) == 0:
		return "No provider in this profile offers a sign-in you can finish from a chat. Add one or sign in from your icebath client " +
			"with /providers.", nil
	case word == "":
		return "Send /login <provider> to sign in with a link and a code on your own device. Providers you can sign in to here: " +
			strings.Join(offered, ", ") + ". Send /login cancel to stop a sign-in.", nil
	case !found:
		if _, ok := from.providers.Instance(link.Config, word); ok {
			return "", fmt.Errorf("Signing in to %s needs a browser that comes back to the computer icebath runs on, or files there. Sign "+
				"in from your icebath client with /providers.", word)
		}
		if len(offered) == 0 {
			return "", fmt.Errorf("No provider named %s exists in this profile, and none offers a sign-in you can finish from a chat.", word)
		}
		return "", fmt.Errorf("No provider named %s exists in this profile. Providers you can sign in to here: %s.", word,
			strings.Join(offered, ", "))
	}
	way, _ := chatWay(ways, instance)
	g.login.mu.Lock()
	if running := g.login.running; running != nil {
		if running.key != key || running.saving {
			g.login.mu.Unlock()
			return "", errors.New("Another sign-in is running from a chat right now. Try again once it finishes.")
		}
		running.cancelled = true
		running.cancel()
	}
	signed, cancel := context.WithTimeout(g.ctx, loginWait)
	attempt := &signing{key: key, cancel: cancel}
	g.login.running = attempt
	g.login.mu.Unlock()
	g.background(func() {
		defer cancel()
		g.signIn(signed, link, r, from, instance, way, attempt)
	})
	return "Starting sign-in to " + strs.Filled(instance.Spec.DisplayName, instance.ID) + ". A link and a code will arrive here.", nil
}

// signIn runs way for instance in the background, posting the link, the code, and the outcome to the chat on r.
func (g *Gateway) signIn(ctx context.Context, link *Link, r *route, from *signIns, instance provider.Instance, way credentials.SignIn,
	attempt *signing) {
	title := strs.Filled(instance.Spec.DisplayName, instance.ID)
	defer func() {
		g.login.mu.Lock()
		if g.login.running == attempt {
			g.login.running = nil
		}
		g.login.mu.Unlock()
	}()
	quiet := context.WithoutCancel(ctx)
	var unsafe atomic.Bool
	prompter := &credentials.Prompter{Ctx: ctx, Out: io.Discard, Options: map[string]string{}, Settings: map[string]string{},
		Env: link.Config.Getenv, Profile: link.Profile(), Remote: true,
		// A person in a chat can type a code at a link, but cannot answer a question the flow asks.
		Ask: func(string, bool) (string, bool) { return "", false },
		Show: func(address, code string) {
			if strings.TrimSpace(code) == "" {
				// A link without a code finishes in a browser on this computer, which a chat cannot reach.
				unsafe.Store(true)
				attempt.cancel()
				return
			}
			g.tell(quiet, link, r, "Open this link to sign in to "+title+": "+address)
			g.tell(quiet, link, r, code)
			g.tell(quiet, link, r, "Enter the code above at that link. I will tell you here when the sign-in finishes. It stops waiting in "+
				strs.About(loginWait)+".")
		}}
	signed, err := way.Run(prompter)
	g.login.mu.Lock()
	cancelled := attempt.cancelled
	if err == nil && !cancelled {
		attempt.saving = true
	}
	g.login.mu.Unlock()
	switch {
	case cancelled:
		return
	case unsafe.Load():
		g.tell(quiet, link, r, "Signing in to "+title+" needs a browser that comes back to the computer icebath runs on. Sign in from "+
			"your icebath client with /providers.")
		return
	case credentials.Cancelled(err) && ctx.Err() == nil:
		g.tell(quiet, link, r, "Signing in to "+title+" needs input icebath cannot ask for in a chat. Sign in from your icebath client "+
			"with /providers.")
		return
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		g.tell(quiet, link, r, "The sign-in to "+title+" timed out. Send /login "+instance.ID+" to start again.")
		return
	case err != nil:
		g.tell(quiet, link, r, "The sign-in to "+title+" did not finish. "+strs.Full(err.Error()))
		return
	}
	name, err := from.providers.Connect(link.Config, instance.ID, "", "", signed.Identity, signed.Fields)
	if err != nil {
		link.Log().Warn().Str("provider", instance.ID).Err(err).Msg("Could not save a provider account signed in from a chat")
		g.tell(quiet, link, r, "Signed in to "+title+", but the account could not be saved. "+strs.Full(err.Error()))
		return
	}
	link.Log().Info().Str("provider", instance.ID).Str("account", name).Msg("Signed in to a provider from a chat")
	said := "Signed in to " + title
	if signed.Identity != "" {
		said += " as " + signed.Identity
	}
	g.tell(quiet, link, r, said+". The account is saved as "+name+".")
}
