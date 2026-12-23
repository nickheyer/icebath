package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	chatconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
)

// Register adds the Google Chat guided setup check: how events arrive, the subscription and its project, the credentials, the allowlist
// and the home space.
func Register(registry *doctor.Registry) {
	registry.Register(doctor.Checks{
		{Name: "google_chat.setup", Title: "Google Chat setup", Area: doctor.AreaChats, Order: 55, Reach: doctor.Local, Run: setup},
	})
}

// walkthrough is the Google Cloud setup a Pub/Sub Chat app needs.
const walkthrough = "In Google Cloud, enable the Google Chat API and Cloud Pub/Sub API, create a service account, create a Pub/Sub topic " +
	"and a pull subscription, add chat-api-push@system.gserviceaccount.com as Pub/Sub Publisher on the topic, grant the service account " +
	"Pub/Sub Subscriber on the subscription, then point the Chat API configuration at the topic and install the app in a space."

// setup checks the settings a first configuration needs.
func setup(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	subscription := strings.TrimSpace(cfg.GetString(chatconfig.Subscription))
	audience := strings.TrimSpace(cfg.GetString(chatconfig.EventsAudience))
	if !cfg.GetBool(gatewayconfig.Enabled(chatconfig.Name)) && subscription == "" && audience == "" {
		return nil, nil
	}
	project := strings.TrimSpace(cfg.GetString(chatconfig.Project))
	account := strings.TrimSpace(cfg.GetString(chatconfig.ServiceAccount))
	var out []doctor.Finding
	switch {
	case subscription == "" && audience == "":
		out = append(out, doctor.Finding{Status: doctor.Fail, Key: "inbound", Text: "Google Chat has no way to receive messages",
			Fix: walkthrough + " Then set Subscription in /settings google chat, or set Event audience to receive HTTP events instead."})
	case strings.HasPrefix(subscription, "projects/"):
		parts := strings.Split(subscription, "/")
		switch {
		case len(parts) != 4 || parts[1] == "" || parts[2] != "subscriptions" || parts[3] == "":
			out = append(out, doctor.Finding{Status: doctor.Fail, Key: "subscription", Text: "The Google Chat subscription name is malformed",
				Fix: "Set Subscription to projects/<project>/subscriptions/<name> in /settings google chat."})
		case project != "" && project != parts[1]:
			out = append(out, doctor.Finding{Status: doctor.Fail, Key: "project", Text: "Project does not match the subscription's project",
				Fix: "Clear Project or set it to " + parts[1] + " in /settings google chat."})
		}
	case subscription != "" && project == "" && account == "":
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "project", Text: "The short subscription name has no project",
			Fix: "Set Project, or the full projects/<project>/subscriptions/<name> form of Subscription, in /settings google chat."})
	}
	if account == "" {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "credentials", Text: "Google Chat uses Application Default Credentials",
			Fix: "This works on Google Cloud with a service account attached, or after gcloud auth application-default login. Elsewhere, " +
				"paste the service account key JSON or its path into Service account in /settings google chat."})
	}
	allowed := cfg.GetStringSlice(accessconfig.Of(chatconfig.Key, accessconfig.AllowFrom))
	if len(allowed) == 0 && !cfg.GetBool(accessconfig.Of(chatconfig.Key, accessconfig.AllowEveryone)) && !cfg.GetBool(accessconfig.AllowAll) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "allowlist", Text: "No one is allowed to message the Google Chat app",
			Fix: "List the email addresses of the people who may use it under Allowed users in /settings google chat."})
	}
	if strings.TrimSpace(cfg.GetString(gatewayconfig.Home(chatconfig.Name))) == "" {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "home", Text: "Google Chat has no home space",
			Fix: "Scheduled jobs and notifications need a home space. Send /sethome in the space, or set it to a name such as spaces/AAAA."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Google Chat settings look complete"})
	}
	return out, nil
}
