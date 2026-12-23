package doctor

import (
	"context"
	"net/http"
	"strings"
	"time"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// reachLimit caps how long connectivity checks wait for Microsoft and the webhook URL.
const reachLimit = 20 * time.Second

// unkept is the staleness threshold for warning that subscription maintenance has not run.
const unkept = 30 * time.Minute

type checks struct {
	graph *msgraph.Graph
}

// Register adds Microsoft Graph diagnostic checks.
func Register(host *doctor.Doctor, graph *msgraph.Graph) {
	host.Register(checks{graph: graph})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "msgraph.subscriptions", Title: "Microsoft Graph", Area: doctor.AreaAutomation, Order: 25, Run: c.subscriptions},
		{Name: "msgraph.reach", Title: "Microsoft Graph connectivity", Area: doctor.AreaAutomation, Order: 26, Reach: doctor.Online,
			Limit: reachLimit, Run: c.reach},
	}
}

// keep returns a repair function that reconciles profile subscriptions immediately.
func (c checks) keep(cfg *config.Config) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		upkept, err := c.graph.Keep(ctx, cfg, false)
		if err != nil {
			return "", err
		}
		said := "Created " + strs.Count(len(upkept.Made), "subscription") + " and renewed " + strs.Count(len(upkept.Renewed), "subscription") + "."
		if len(upkept.Problems) > 0 {
			said += " " + strings.Join(upkept.Problems, " ")
		}
		return said, nil
	}
}

// subscriptions checks Microsoft Graph credentials, webhook configuration, refusals, and subscription status.
func (c checks) subscriptions(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !c.graph.Used(cfg) {
		return nil, nil
	}
	var out []doctor.Finding
	if _, missing := c.graph.Credentials(cfg); missing != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Microsoft Graph app credentials are missing", Detail: missing,
			Fix: missing, Key: "app"})
	}
	if problem := c.graph.Unaddressed(cfg); problem != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Microsoft Graph has no HTTPS notification URL",
			Detail: problem, Fix: problem, Key: "address"})
	}
	if !cfg.GetBool(apiconfig.Enabled) {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Microsoft Graph notifications cannot arrive while the profile's HTTP API is disabled",
			Fix: "Enable the HTTP API in /settings api. The notification endpoint does not require an API key.", Key: "api",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(apiconfig.Enabled, true); err != nil {
					return "", err
				}
				return "The HTTP API and Microsoft Graph notification endpoint are now enabled.", nil
			}})
	}
	if closed := c.graph.Closed(cfg); closed != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "All Microsoft Graph notifications are blocked",
			Detail: closed, Fix: closed, Key: "sources"})
	}
	if _, wrong := msgraph.Sources(cfg); len(wrong) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Microsoft Graph has invalid allowed source addresses",
			Detail: strings.Join(wrong, ", "), Fix: "Use IP addresses or networks, such as 52.159.0.0/16.", Key: "wrong"})
	}
	refusals, problems := c.graph.Refusals(cfg, "")
	for _, refusal := range refusals {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Microsoft Graph rejected the subscription for " + refusal.Title,
			Detail: refusal.Resource + ": " + refusal.Problem, Fix: strs.Full(refusal.Problem), Key: "refused:" + refusal.Owner,
			Repair: c.keep(cfg)})
	}
	if len(refusals) == 0 {
		for _, problem := range problems {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The last Microsoft Graph subscription check failed",
				Detail: problem, Fix: "Select Repair to check again.", Key: "problem", Repair: c.keep(cfg)})
		}
	}
	live := 0
	for _, s := range c.graph.Kept(cfg, "") {
		if s.Missed() {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Microsoft could not deliver some notifications for " +
				strs.Filled(s.Title, s.Owner), Detail: s.Resource + ", reported " + s.MissedAt.Local().Format(time.DateTime),
				Fix: "Changes from around that time were not delivered. Check the resource directly. The subscription is still active.",
				Key: "missed:" + s.Owner})
		}
		if s.Live() {
			live++
			continue
		}
		said := map[string]string{msgraph.Missing: "Missing from Microsoft Graph:", msgraph.Removed: "Removed by Microsoft Graph:"}[s.Status]
		if said == "" {
			said = "Expired:"
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The " + strs.Filled(s.Title, s.Owner) + " subscription for " +
			s.Resource + " is not active", Detail: said + " " + s.ID, Fix: "Repair recreates it now. Otherwise the keeper recreates it within minutes.",
			Key: "ended:" + s.Owner, Repair: c.keep(cfg)})
	}
	if looked := c.graph.Looked(cfg); time.Since(looked) > unkept && len(c.graph.Wants(cfg)) > 0 {
		detail := ""
		if !looked.IsZero() {
			detail = "Last checked " + looked.Local().Format(time.DateTime)
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The Microsoft Graph subscriptions have not been checked recently",
			Detail: detail,
			Fix:    "Start icebath server, or enable the msgraph service with /services up msgraph. Repair checks now.", Key: "unkept",
			Repair: c.keep(cfg)})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The profile's Microsoft Graph subscriptions are active",
			Detail: strs.Count(live, "subscription") + " live"})
	}
	return out, nil
}

// reach verifies Microsoft Graph app authentication and external webhook validation reachability.
func (c checks) reach(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !c.graph.Used(cfg) {
		return nil, nil
	}
	client, err := c.graph.Client(cfg)
	if err != nil {
		return nil, nil
	}
	if _, err := client.Token(ctx, true); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Microsoft Graph app authentication failed", Detail: doctor.Said(err), Key: "token",
			Fix: "Verify the App ID, Client secret, and Tenant ID under Microsoft Graph or Teams chat settings."}}, nil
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
		return []doctor.Finding{{Status: doctor.Fail, Text: "Microsoft Graph notification URL is unreachable", Detail: address + ": " +
			doctor.Said(err), Key: "unreachable", Fix: "Verify that the server Public address or Notification address reaches icebath server " +
			"externally over HTTPS."}}, nil
	case status == http.StatusForbidden && len(sources) > 0:
		// The receiver only accepts requests from Allowed sources, which excludes this host.
		return []doctor.Finding{{Status: doctor.Note, Text: "Notification URL responded 403 Forbidden to this host",
			Detail: address + " returned " + http.StatusText(status) + " because this host's IP is not in Allowed sources",
			Key:    "refused", Fix: "No action is needed if Allowed sources lists Microsoft's IP ranges. Temporarily add this host's IP to " +
				"Allowed sources to verify locally."}}, nil
	case status != http.StatusOK || strings.TrimSpace(string(body)) != probe:
		return []doctor.Finding{{Status: doctor.Fail, Text: "Notification URL does not point to this profile's receiver",
			Detail: address + " returned " + http.StatusText(status), Key: "elsewhere",
			Fix: "Point the URL to icebath server at path /p/" + cfg.Profile() + "/api/msgraph/notify."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Microsoft Graph authentication and notification delivery succeeded", Detail: address}}, nil
}
