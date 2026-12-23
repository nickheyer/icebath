// Package slash implements /signin-proxy, which shows the sign-in proxy, starts or stops it, and chooses its upstream.
package slash

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/proxy"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/proxy/config"
	proxyserver "github.com/lotekrelay/icebath/v2/internal/proxy/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage describes the /signin-proxy arguments.
const usage = "[status | start [<upstream>] [confirm] | stop | upstream <upstream>]"

type commands struct {
	verbs *proxyserver.Verbs
	proxy *proxy.Proxy
}

func Register(host *slash.Slash, verbs *proxyserver.Verbs, px *proxy.Proxy) {
	host.Register(commands{verbs: verbs, proxy: px})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: proxyconfig.Name, Usage: usage,
		Help: "Show the sign-in proxy, start or stop it, or choose the provider sign-in it forwards with", Run: c.run, Values: c.upstreams,
		// The proxy is a service for the whole server that shares the operator's sign-in with local apps, so only an icebath client
		// connected for every profile turns it on or off or retargets it. Turning it on and retargeting it hold the caller as
		// SignInProxyService.Start and Choose do, and turning it off, which only takes the sign-in away, as Stop does.
		Who: []slash.Who{
			{Verbs: []string{"start", "stop", "upstream"}, Callers: slash.Clients, Host: true,
				Because: "changes the sign-in proxy of the whole server"},
			{Verbs: []string{"start", "upstream"}, Grant: server.CanLower,
				Because: "shares your provider sign-in with apps on the server's computer"},
		}}}
}

// upstreams offers the upstream names for the <upstream> placeholder.
func (c commands) upstreams(_ context.Context, ask slash.Ask) []slash.Value {
	if !strings.EqualFold(ask.Hole, "upstream") {
		return nil
	}
	out := []slash.Value{{Text: proxyconfig.Automatic, About: "The first upstream with a ready sign-in"}}
	for _, offer := range c.proxy.Offers(ask.Config) {
		about := offer.Title + ", sign in to " + offer.Label + " in /providers"
		if offer.Ready {
			about = offer.Title + ", ready"
		}
		out = append(out, slash.Value{Text: offer.Name, About: about})
	}
	return out
}

// run handles /signin-proxy status, start, stop and upstream. Who may start, stop or retarget the proxy is the command's rules (Who).
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong(proxyconfig.Name, usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse(proxyconfig.Name, "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb := "status"
	if len(given.Words) > 0 {
		verb = strings.ToLower(given.Words[0])
	}
	switch {
	case slash.Helping(verb):
		return help(), nil
	case verb == "status" && len(given.Words) <= 1:
		return strings.Join(c.verbs.Lines(call.Config, reveals(ctx, call)), "\n"), nil
	case verb == "start" && len(given.Words) <= 3, verb == "stop" && len(given.Words) == 1, verb == "upstream" && len(given.Words) == 2:
		var lines []string
		switch verb {
		case "start":
			upstream, confirmed, ok := starting(given.Words[1:])
			if !ok {
				return slash.Answered("", given.Wrong("/"+proxyconfig.Name+" start takes an upstream and the word confirm."))
			}
			// signin_proxy.enabled carries this consent, which ConfigService and SignInProxyService.Start ask for too.
			if !confirmed && !call.Config.GetBool(proxyconfig.Enabled) {
				return "Turn the sign-in proxy on? " + proxyconfig.Notice + " Run /" + proxyconfig.Name + " start " +
					strings.TrimSpace(upstream+" confirm") + " to turn it on.", nil
			}
			lines, err = c.verbs.Start(call.Config, upstream)
		case "stop":
			lines, err = c.verbs.Stop(call.Config)
		default:
			lines, err = c.verbs.Choose(call.Config, given.Words[1])
		}
		if err != nil {
			return "", err
		}
		return strings.Join(lines, "\n"), nil
	}
	return slash.Answered("", given.Wrong("Unknown /"+proxyconfig.Name+" arguments: "+strings.Join(given.Words, " ")+"."))
}

// reveals reports whether the status shows the call's sender the proxy's access key: an icebath client, never a chat app or a chat
// sender, whose connection carries what SignInProxyService.Status asks for to reveal it (server.CanLower), and who may lower a
// protection (tools.GuardOf).
func reveals(ctx context.Context, call *slash.Call) bool {
	caller := call.From(ctx)
	return caller.Kind()&slash.Clients != 0 && caller.Link.Carries(server.CanLower) && tools.GuardOf(ctx) == ""
}

// starting reads the words after start: an optional upstream, then an optional confirm. Any other words make it report false.
func starting(words []string) (upstream string, confirmed bool, ok bool) {
	if len(words) > 0 && strings.EqualFold(words[len(words)-1], "confirm") {
		confirmed, words = true, words[:len(words)-1]
	}
	switch len(words) {
	case 0:
		return "", confirmed, true
	case 1:
		return words[0], confirmed, true
	}
	return "", false, false
}

// help returns the usage text of /signin-proxy.
func help() string {
	return "/" + proxyconfig.Name + " " + usage + "\n" +
		"Show the sign-in proxy, the address it listens at, and the upstreams it can forward to.\n" +
		"  start [<upstream>]: turn the proxy on, optionally choosing the upstream first. Add confirm once you have read the provider terms\n" +
		"  stop: turn the proxy off\n" +
		"  upstream <upstream>: choose the provider sign-in forwarded requests carry, or auto for the first ready one\n" +
		"Apps point at the address with /v1 and any key, and the proxy adds your sign-in.\n" + proxyconfig.Notice
}
