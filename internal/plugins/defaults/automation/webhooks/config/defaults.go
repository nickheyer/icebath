package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Webhooks",
		About: "Events other services post that start runs of the agent",
		Group: config.GroupSessions,
		Order: 35,
		Settings: []config.Setting{
			{Key: RateLimit, Title: "Rate", About: "How many events one webhook takes a minute before the rest are refused.",
				Default: 30, Counts: "events", Least: config.Num(1), Advanced: true},
			{Key: MaxBody, Title: "Size", About: "The largest event taken, refused when bigger.", Default: 1 << 20,
				Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
			{Key: Script, Title: "Timeout", About: "How long a webhook's script may run before the event is dropped.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: Kept, Title: "History", About: "How many events received stay in the list of this profile.", Default: 200,
				Counts: "events", Least: config.Num(10), Advanced: true},
			{Key: Overlap, Title: "Old secret kept", About: "How long a webhook takes its old secret too after it is given a new one.",
				Help:    "The service has that long to move to the new secret before events signed with the old one are refused.",
				Default: 24 * time.Hour, Max: config.Bound(30 * 24 * time.Hour), Advanced: true},
			{Key: Routes, Title: "Declared routes", About: "Webhooks this profile declares here, beside those made in /webhooks.",
				Help: "Each a name and the fields of a webhook. A change takes hold at once, and a route an administrator declares can't be " +
					"changed or removed here.", Default: map[string]any{}, Empty: true, Advanced: true,
				Entry: &config.Entry{Noun: "route", Fields: routeFields()}},
			{Key: Secret, Title: "Shared secret", About: "The secret of every declared route that sets none of its own.",
				Help: "Write ${NAME} to take it from a variable of the profile, which a secret store may give.", Default: "", Secret: true,
				Empty: true, Env: []string{"WEBHOOK_SECRET"}, Advanced: true},
		},
	}, {
		Key:    ListenerKey,
		Global: true,
		Title:  "Listener",
		About:  "The one address of this computer services post the events of every profile to",
		Into:   Key,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Receive", About: "Take the events that other services post to icebath while it runs.",
				Help: "GitHub, GitLab, Stripe and the like post to the address of each webhook. One icebath of this computer listens and hands " +
					"each event to the icebath that runs its profile.", Default: false, Env: []string{"WEBHOOK_ENABLED"}},
			{Key: Address, Title: "Address", About: "The address and port of this computer that takes the events.",
				Help:    "Only this computer reaches an address that starts with 127, so a tunnel or a proxy forwards events from outside.",
				Default: DefaultAddress, Apply: config.Restart, Advanced: true},
			{Key: Public, Title: "Public", About: "The address services reach the listener at, shown as the start of each webhook's.",
				Help: "Set it when a tunnel or a proxy forwards to icebath.", Default: "", Empty: true, Starts: []string{"http://", "https://"},
				Advanced: true},
		},
	}})
}

// The fields of one declared route, each named as the route writes it, the same a webhook made in /webhooks has
func routeFields() []config.Setting {
	return []config.Setting{
		{Key: "description", Title: "About", About: "What the route is for, for you to read.", Default: "", Empty: true},
		{Key: "kind", Title: "Kind", About: "How the events reach the route: signed for those services post, or graph.", Default: "signed"},
		{Key: "secret", Title: "Secret", About: "The secret the events are signed with, best written as ${NAME}.",
			Help: "INSECURE_NO_AUTH takes events with no signature, from this computer alone.", Default: "", Secret: true, Empty: true},
		{Key: "unsigned", Title: "Unsigned", About: "It takes events with no signature, from this computer alone.", Default: false},
		{Key: "scheme", Title: "Signature", About: "How the service signs each event.", Default: "", Empty: true, Options: schemes},
		{Key: "events", Title: "Events", About: "The types of event it takes, as the service names them.", Default: []string{}, Empty: true},
		{Key: "prompt", Title: "Prompt", About: "What the agent is sent, with {fields} of the event filled in.", Default: "", Empty: true},
		{Key: "skills", Title: "Skills", About: "Skills each run loads.", Default: []string{}},
		{Key: "writable", Title: "Writable folders", About: "Folders its runs change without asking, besides the session's folder.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "folder"}, Path: &config.Path{Kind: config.PathFolder},
			Split: config.SplitLines},
		{Key: "deliver", Title: "Deliver", About: "Where each result goes, as places split by commas.", Default: "", Empty: true},
		{Key: "deliver_only", Title: "Relay", About: "The prompt is delivered as it is, with no agent.", Default: false},
		{Key: "cron_job", Title: "Job", About: "A scheduled job each event runs instead of a run of its own.", Default: "", Empty: true},
		{Key: "script", Title: "Script", About: "A script of the scripts folder that drops or reshapes each event.", Default: "", Empty: true},
		{Key: "filters", Title: "Filters", About: "JSON each event must pass.", Default: "", Empty: true},
		{Key: "coalesce_key", Title: "Group", About: "A field naming the thing events are of, so a burst runs once.", Default: "", Empty: true},
		{Key: "coalesce_window", Title: "Quiet", About: "Seconds of quiet after the last event of a group before it runs.",
			Default: CoalesceWindow, Counts: "seconds", Least: config.Num(1)},
		{Key: "coalesce_max_wait", Title: "Longest", About: "Most seconds the first event of a group waits.", Default: CoalesceMaxWait,
			Counts: "seconds", Least: config.Num(1)},
		{Key: "toolsets", Title: "Toolsets", About: "The only toolsets runs may use, where Restricted says so.", Default: []string{}},
		{Key: "restricted", Title: "Restricted", About: "Runs keep to the toolsets named, none when none are.", Default: false},
		{Key: "enabled", Title: "On", About: "It takes events.", Default: true},
		{Key: "resources", Title: "Resources", About: "What a route of Microsoft Graph subscribes to.", Default: []string{},
			Split: config.SplitLines},
		{Key: "changes", Title: "Changes", About: "Kinds of change of Microsoft Graph it takes.", Default: []string{}, Empty: true},
		{Key: "resource_data", Title: "Content", About: "Each notification of Microsoft Graph brings what changed.", Default: false},
	}
}

// The schemes of signature a declared route may name, any first
func schemes() []config.Option {
	var out []config.Option
	for _, name := range hooksig.Names() {
		scheme, _ := hooksig.Named(name)
		out = append(out, config.Option{Value: scheme.Name, Title: scheme.Title, About: scheme.About})
	}
	return out
}
