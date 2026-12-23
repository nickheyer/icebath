package slash

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	remoteserver "github.com/lotekrelay/icebath/v2/internal/remote/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is how /server is called.
const usage = "[@profile] [connect <address> [password] | disconnect | check [address] [password] | link]"

// guide is what /server help answers.
const guide = "**/server**: this server, and the server the clients of a profile use on this server's computer.\n" +
	"\n" +
	"  `/server`                               This server, the saved server of the profile and the link for another computer\n" +
	"  `connect <address> [password]`          Save the server the clients of the profile connect to, such as a link /server link shows\n" +
	"  `disconnect`                            Clear the saved server, so the clients of the profile connect to this server\n" +
	"  `check [address] [password]`            Check that the saved server, or another, answers and accepts its password\n" +
	"  `link`                                  The link a client on another computer connects to this server with\n" +
	"\n" +
	"Start with @profile to act on another profile. An address without http:// or https:// means http and port 7433."

type commands struct {
	verbs  *remoteserver.Verbs
	status *status.Status
}

// Register adds /server to registry. verbs are what RemoteService does, and su is the status host whose server section the bare command
// answers with.
func Register(registry *slash.Registry, verbs *remoteserver.Verbs, su *status.Status) {
	c := commands{verbs: verbs, status: su}
	registry.Register(slash.Commands{views.Of("server", usage, "Manage local and remote server connections", c.said)})
}

// said answers /server for cfg's profile: bare, with this server and the link another computer connects with, and after a verb, with
// the outcome of that verb.
func (c commands) said(ctx context.Context, cfg *config.Config, _ *slash.Call, rest string) (string, error) {
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong("server", usage, err.Error()))
	}
	if len(words) == 0 {
		return c.shown(ctx, cfg), nil
	}
	verb := strings.ToLower(words[0].Text)
	if slash.Helping(verb) || slash.Asked(words[1:], 0) {
		return guide, nil
	}
	given, err := slash.Parse("server", verb, usage, slash.Options{}, rest, words[1:])
	if err != nil {
		return slash.Answered("", err)
	}
	return slash.Answered(c.run(ctx, cfg, verb, given))
}

// run does what verb says with the words given after it.
func (c commands) run(ctx context.Context, cfg *config.Config, verb string, given slash.Given) (string, error) {
	switch verb {
	case "connect":
		if len(given.Words) < 1 || len(given.Words) > 2 {
			return "", given.Wrong("Give the address of the server, and its password unless the address is a link that carries it.")
		}
		password := ""
		if len(given.Words) == 2 {
			password = given.Words[1]
		}
		_, note, err := c.verbs.Set(ctx, cfg, given.Words[0], password, "/server connect")
		return note, err
	case "disconnect":
		if len(given.Words) > 0 {
			return "", given.Wrong("/server disconnect takes nothing after it.")
		}
		return c.verbs.Clear(cfg)
	case "check":
		if len(given.Words) > 2 {
			return "", given.Wrong("Give at most an address and a password.")
		}
		address, password := "", ""
		if len(given.Words) > 0 {
			address = given.Words[0]
		}
		if len(given.Words) > 1 {
			password = given.Words[1]
		}
		checked, err := c.verbs.Check(ctx, cfg, address, password)
		switch {
		case err != nil:
			return "", err
		case checked.Answers:
			return "The server at " + checked.Shown + " answers and accepts the password.", nil
		}
		return checked.Problem, nil
	case "link":
		if len(given.Words) > 0 {
			return "", given.Wrong("/server link takes nothing after it.")
		}
		linked, err := c.verbs.Link(ctx)
		if err != nil {
			return "", err
		}
		return connection(linked), nil
	}
	return "", given.Wrong("/server has no " + strs.Typed(verb) + ". Send /server help for what it does.")
}

// shown answers the bare /server: the server section of the status report, which holds the saved server of the profile, and the link a
// client on another computer connects with. Secrets are shown in part to a caller that may see the server password, and only as set to
// any other.
func (c commands) shown(ctx context.Context, cfg *config.Config) string {
	form, sees := status.Set, remoteserver.Sees(ctx)
	if sees {
		form = status.Ends
	}
	said := strings.TrimRight(c.status.Report(ctx, cfg, status.Full, form, status.Server).Markdown(), "\n")
	linked, err := c.verbs.Link(ctx)
	if !sees || err != nil {
		return said + "\n\n" + remote.Withheld
	}
	return said + "\n\n" + connection(linked)
}

// connection says the link a client on another computer connects with, its address and password apart, or why there is none.
func connection(linked remote.Linked) string {
	lines := []string{"**Connect from another computer**"}
	if linked.URL != "" {
		lines = append(lines, "- Link: "+linked.URL)
	}
	if linked.Address != "" {
		lines = append(lines, "- Address: "+linked.Address)
	}
	if linked.Password != "" {
		lines = append(lines, "- Password: "+linked.Password)
	}
	if linked.Problem != "" {
		lines = append(lines, linked.Problem)
	} else {
		lines = append(lines, "Send /server connect with the link on the other computer, or enter the address and the password in its "+
			"icebath client.")
	}
	return strings.Join(lines, "\n")
}
