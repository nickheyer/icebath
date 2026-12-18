// Package slash implements /signin-proxy, which shows the sign-in proxy, starts or stops it, and chooses its upstream.
package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/proxy"
	proxyconfig "github.com/nickheyer/icebath/v2/internal/proxy/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage describes the /signin-proxy arguments.
const usage = "[status | start [<upstream>] | stop | upstream <upstream>]"

type commands struct {
	proxy  *proxy.Proxy
	runner *runner.Runner
}

func Register(host *slash.Slash, px *proxy.Proxy, rn *runner.Runner) {
	host.Register(commands{proxy: px, runner: rn})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: proxyconfig.Name, Usage: usage,
		Help: "Show the sign-in proxy, start or stop it, or choose the provider sign-in it forwards with", Run: c.run, Values: c.upstreams}}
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

// run handles /signin-proxy status, start, stop and upstream.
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
		return c.status(call.Config, access.Local(call.Platform) && call.Commands == nil), nil
	case verb == "start" && len(given.Words) <= 2, verb == "stop" && len(given.Words) == 1, verb == "upstream" && len(given.Words) == 2:
		// The proxy shares the operator's sign-in with local apps, so only a local user can
		// enable, disable, or retarget it, never a chat app or background run.
		if !access.Local(call.Platform) || call.Commands != nil {
			return "", errors.New("The sign-in proxy can only be changed from a local icebath session, not from a chat app or " +
				"background run. Run /" + proxyconfig.Name + " locally.")
		}
		// Profile-scoped tickets cannot control the server-wide sign-in proxy.
		if _, scoped := server.Scoped(ctx); scoped {
			return "", errors.New("The sign-in proxy is server-wide, but this connection's ticket is scoped to a single profile. " +
				"Run /" + proxyconfig.Name + " in a local icebath window.")
		}
		switch verb {
		case "start":
			return c.start(call.Config, given.Text(1))
		case "stop":
			if err := call.Config.Set(proxyconfig.Enabled, false); err != nil {
				return "", err
			}
			return "The sign-in proxy will stop within a few seconds.", nil
		}
		return c.choose(call.Config, given.Words[1])
	}
	return slash.Answered("", given.Wrong("Unknown /"+proxyconfig.Name+" arguments: "+strings.Join(given.Words, " ")+"."))
}

// help returns the usage text of /signin-proxy.
func help() string {
	return "/" + proxyconfig.Name + " " + usage + "\n" +
		"Show the sign-in proxy, the address it listens at, and the upstreams it can forward to.\n" +
		"  start [<upstream>]: turn the proxy on, optionally choosing the upstream first\n" +
		"  stop: turn the proxy off\n" +
		"  upstream <upstream>: choose the provider sign-in forwarded requests carry, or auto for the first ready one\n" +
		"Apps point at the address with /v1 and any key; the proxy adds your sign-in.\n" + proxyconfig.Notice
}

// upstream checks that name is auto or a registered upstream.
func (c commands) upstream(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == proxyconfig.Automatic {
		return name, nil
	}
	if _, ok := c.proxy.Upstream(name); ok {
		return name, nil
	}
	var names []string
	for _, upstream := range c.proxy.Upstreams() {
		names = append(names, upstream.Name)
	}
	if len(names) == 0 {
		return "", errors.New("No provider offers a sign-in the sign-in proxy can use.")
	}
	return "", fmt.Errorf("No upstream is called %q. Choose %s.", name, strs.Or(append([]string{proxyconfig.Automatic}, names...)))
}

// choose saves the upstream forwarded requests carry.
func (c commands) choose(cfg *config.Config, name string) (string, error) {
	name, err := c.upstream(name)
	if err != nil {
		return "", err
	}
	if err := cfg.Set(proxyconfig.Upstream, name); err != nil {
		return "", err
	}
	standing := c.proxy.Standing(cfg)
	said := "The sign-in proxy forwards with " + standing.Upstream.Title + "."
	if !standing.On {
		said += " Turn it on with /" + proxyconfig.Name + " start."
	}
	return said + c.unready(cfg, standing.Upstream), nil
}

// start enables the proxy, optionally selecting name as the upstream first, and clears any /services stop marker.
func (c commands) start(cfg *config.Config, name string) (string, error) {
	if name != "" {
		chosen, err := c.upstream(name)
		if err != nil {
			return "", err
		}
		if err := cfg.Set(proxyconfig.Upstream, chosen); err != nil {
			return "", err
		}
	}
	if err := cfg.Set(proxyconfig.Enabled, true); err != nil {
		return "", err
	}
	for _, standing := range c.runner.Services() {
		if standing.Name == proxyconfig.Name && (standing.Held || standing.Gone != "") {
			if _, err := c.runner.Control(proxyconfig.Name, runner.VerbUp, 0); err != nil {
				return "", err
			}
			break
		}
	}
	standing := c.proxy.Standing(cfg)
	if standing.Upstream.Name == "" {
		return "", errors.New(strs.Full(standing.Problem))
	}
	authHint := "Point apps there with any key."
	if !standing.Local {
		if standing.Key != "" {
			authHint = "Send access key " + standing.Key + " as Authorization: Bearer <key> or X-Api-Key: <key>."
		} else {
			authHint = "An access key will be generated in " + proxyconfig.KeyVariable + " when the proxy opens. Run /" +
				proxyconfig.Name + " status to view it."
		}
	}
	return "The sign-in proxy will listen at http://" + standing.Address + "/v1 within a few seconds and forward with " +
		standing.Upstream.Title + ". " + authHint + c.unready(cfg, standing.Upstream) + "\n" + proxyconfig.Notice, nil
}

// unready returns a leading-space prompt to sign in when upstream is not ready, or "".
func (c commands) unready(cfg *config.Config, upstream proxy.Upstream) string {
	for _, offer := range c.proxy.Offers(cfg) {
		if offer.Name == upstream.Name && !offer.Ready {
			return " Sign in to " + offer.Label + " in /providers first."
		}
	}
	return ""
}

// status describes the profile's proxy and every upstream it can forward to.
func (c commands) status(cfg *config.Config, showKey bool) string {
	standing := c.proxy.Standing(cfg)
	var b strings.Builder
	switch {
	case !standing.On:
		b.WriteString("The sign-in proxy is off. Start it with /" + proxyconfig.Name + " start.\n")
	case standing.Listening:
		b.WriteString("The sign-in proxy listens at http://" + standing.Address + "/v1 and forwards with " + standing.Upstream.Title + ".\n")
		if !standing.Local {
			switch {
			case standing.Key != "" && showKey:
				b.WriteString("Access key (" + proxyconfig.KeyVariable + "): " + standing.Key + "\n")
				b.WriteString("Send it as Authorization: Bearer <key> or X-Api-Key: <key>.\n")
			case standing.Key != "":
				b.WriteString("Protected by access key " + proxyconfig.KeyVariable + " (run /" + proxyconfig.Name + " status locally to view it).\n")
			default:
				b.WriteString("Non-loopback requests require an access key (" + proxyconfig.KeyVariable + "), generated when the proxy opens.\n")
			}
		}
		if standing.Problem != "" {
			b.WriteString(strs.Full(standing.Problem) + "\n")
		}
	default:
		b.WriteString("The sign-in proxy is on but not listening. " + strs.Full(standing.Problem) + "\n")
	}
	offers := c.proxy.Offers(cfg)
	if len(offers) == 0 {
		b.WriteString("No provider offers a sign-in the proxy can use.\n")
	}
	for _, offer := range offers {
		line := "- " + offer.Name + ": " + offer.Title
		switch {
		case !offer.Ready:
			line += ", needs a sign-in to " + offer.Label + " in /providers"
		case !offer.Expires.IsZero():
			line += ", ready, current token valid until " + offer.Expires.Local().Format(time.DateTime)
		default:
			line += ", ready"
		}
		if standing.On && offer.Name == standing.Upstream.Name {
			line += " (in use)"
		}
		b.WriteString(line + "\n")
	}
	b.WriteString(proxyconfig.Notice)
	return b.String()
}
