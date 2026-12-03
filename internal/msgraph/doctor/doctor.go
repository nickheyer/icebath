package doctor

import (
	"context"
	"net/http"
	"strings"
	"time"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest the reach of Microsoft and of the receiver's address takes
const reachLimit = 20 * time.Second

// How long the keeper may go without looking at the subscriptions before nothing is taken to look after them
const unkept = 30 * time.Minute

type checks struct {
	graph *msgraph.Graph
}

// What keeps the subscriptions of Microsoft Graph from being kept or their notifications from being taken
func Register(host *doctor.Doctor, graph *msgraph.Graph) {
	host.Register(checks{graph: graph})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "msgraph.subscriptions", Title: "Microsoft Graph", Area: doctor.AreaAutomation, Order: 25, Run: c.subscriptions},
		{Name: "msgraph.reach", Title: "Microsoft Graph from outside", Area: doctor.AreaAutomation, Order: 26, Reach: doctor.Online,
			Limit: reachLimit, Run: c.reach},
	}
}

// Has the keeper look after the subscriptions of the profile now, saying what it did
func (c checks) keep(cfg *config.Config) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		upkept, err := c.graph.Keep(ctx, cfg, false)
		if err != nil {
			return "", err
		}
		said := "Made " + strs.Count(len(upkept.Made), "subscription") + " and renewed " + strs.Count(len(upkept.Renewed), "subscription") + "."
		if len(upkept.Problems) > 0 {
			said += " " + strings.Join(upkept.Problems, " ")
		}
		return said, nil
	}
}

// Whether the subscriptions the features of the profile keep can be made and their notifications taken: the app, the address, the API
// that serves it, the sources allowed, what Graph refused and the subscriptions that ended; nothing for a profile that keeps none
func (c checks) subscriptions(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !c.graph.Used(cfg) {
		return nil, nil
	}
	var out []doctor.Finding
	if _, missing := c.graph.Credentials(cfg); missing != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Microsoft Graph has no app to sign in with", Detail: missing,
			Fix: missing, Key: "app"})
	}
	if problem := c.graph.Unaddressed(cfg); problem != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Microsoft has no https address to post notifications to",
			Detail: problem, Fix: problem, Key: "address"})
	}
	if !cfg.GetBool(apiconfig.Enabled) {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The HTTP API of the profile is off, so the receiver of Microsoft Graph answers nothing",
			Fix: "Turn on Answer programs in /settings api: the receiver is a route of the API that takes no key.", Key: "api",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(apiconfig.Enabled, true); err != nil {
					return "", err
				}
				return "The HTTP API of the profile answers programs, the receiver of Microsoft Graph among them.", nil
			}})
	}
	if closed := c.graph.Closed(cfg); closed != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Notifications of Microsoft Graph are refused whoever sends them",
			Detail: closed, Fix: closed, Key: "sources"})
	}
	if _, wrong := msgraph.Sources(cfg); len(wrong) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Allowed sources of Microsoft Graph names what is no network",
			Detail: strings.Join(wrong, ", "), Fix: "Write each as an address or a network, such as 52.159.0.0/16.", Key: "wrong"})
	}
	refusals, problems := c.graph.Refusals(cfg, "")
	for _, refusal := range refusals {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Microsoft Graph refused the subscription of " + refusal.Title,
			Detail: refusal.Resource + ": " + refusal.Problem, Fix: strs.Full(refusal.Problem), Key: "refused:" + refusal.Owner,
			Repair: c.keep(cfg)})
	}
	if len(refusals) == 0 {
		for _, problem := range problems {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The last look at the subscriptions of Microsoft Graph went wrong",
				Detail: problem, Fix: "Repair looks again now.", Key: "problem", Repair: c.keep(cfg)})
		}
	}
	live := 0
	for _, s := range c.graph.Kept(cfg, "") {
		if s.Missed() {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Microsoft could not deliver some notifications of " +
				strs.Filled(s.Title, s.Owner), Detail: s.Resource + ", told " + s.MissedAt.Local().Format(time.DateTime),
				Fix: "What changed around then reached no feature: look for it where it happened. The subscription goes on.",
				Key: "missed:" + s.Owner})
		}
		if s.Live() {
			live++
			continue
		}
		said := map[string]string{msgraph.Missing: "Microsoft no longer has", msgraph.Removed: "Microsoft removed"}[s.Status]
		if said == "" {
			said = "It ended:"
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A subscription of " + strs.Filled(s.Title, s.Owner) + " does not tell of " +
			s.Resource + " now", Detail: said + " " + s.ID, Fix: "Repair makes it again now; the keeper does within minutes.",
			Key: "ended:" + s.Owner, Repair: c.keep(cfg)})
	}
	if looked := c.graph.Looked(cfg); time.Since(looked) > unkept && len(c.graph.Wants(cfg)) > 0 {
		detail := ""
		if !looked.IsZero() {
			detail = "Last look " + looked.Local().Format(time.DateTime)
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Nothing looked after the subscriptions of Microsoft Graph lately",
			Detail: detail,
			Fix:    "Start icebath server, or bring the service up with /services up msgraph. Repair looks now.", Key: "unkept",
			Repair: c.keep(cfg)})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Microsoft Graph tells of what the features of the profile subscribe to",
			Detail: strs.Count(live, "subscription") + " live"})
	}
	return out, nil
}

// Whether Microsoft signs the app in, and whether the receiver's address answers a check as Graph makes it, from outside this computer as
// far as it can tell: the address goes out through the network and back
func (c checks) reach(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !c.graph.Used(cfg) {
		return nil, nil
	}
	client, err := c.graph.Client(cfg)
	if err != nil {
		return nil, nil
	}
	if _, err := client.Token(ctx, true); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Microsoft does not sign the app in", Detail: doctor.Said(err), Key: "token",
			Fix: "Check the app id, the client secret and the organisation under Microsoft Graph, or those of the Teams chat app."}}, nil
	}
	address := c.graph.Address(cfg)
	if !strings.HasPrefix(address, "https://") {
		return nil, nil
	}
	probe := "icebath-check-" + strs.Random(12)
	separator := "?"
	if strings.Contains(address, "?") {
		separator = "&"
	}
	status, body, err := doctor.Probe(ctx, cfg, http.MethodPost, address+separator+"validationToken="+probe, nil, nil)
	sources, _ := msgraph.Sources(cfg)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The address Microsoft posts to does not answer", Detail: address + ": " +
			doctor.Said(err), Key: "unreachable", Fix: "Check that the server's public address, or Notification address under Microsoft " +
			"Graph, reaches icebath server from outside, through the tunnel or the proxy that adds HTTPS."}}, nil
	case status == http.StatusForbidden && len(sources) > 0:
		// The receiver takes notifications from the networks Allowed sources names alone, which this computer is not among
		return []doctor.Finding{{Status: doctor.Note, Text: "The address Microsoft posts to answers, and refuses this computer",
			Detail: address + " answered " + http.StatusText(status) + ", as a receiver whose Allowed sources leave this computer out does",
			Key:    "refused", Fix: "Nothing to do while Allowed sources names the networks Microsoft posts from. To check the address from " +
				"here, add this computer's address to Allowed sources for a moment."}}, nil
	case status != http.StatusOK || strings.TrimSpace(string(body)) != probe:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The address Microsoft posts to is not the receiver of this profile",
			Detail: address + " answered " + http.StatusText(status), Key: "elsewhere",
			Fix: "Point it at icebath server, with /p/" + cfg.Profile() + "/api/msgraph/notify after its address."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Microsoft signs the app in and its posts reach the receiver", Detail: address}}, nil
}
