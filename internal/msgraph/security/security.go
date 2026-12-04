package security

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

// Shortest Notification secret set by hand that is no guess: the secrets icebath makes are 43 characters
const shortest = 32

type checks struct {
	graph *msgraph.Graph
}

// What the subscriptions of Microsoft Graph expose: their secrets and the keys of the resource data in files others read, a secret set by
// hand that can be guessed, and the content of what changes reaching this computer
func Register(host *security.Security, graph *msgraph.Graph) {
	host.Register(checks{graph: graph})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "msgraph.files", Title: "Microsoft Graph secrets", Run: c.files},
		{Name: "msgraph.secret", Title: "Notification secret", Run: secret},
		{Name: "msgraph.data", Title: "Microsoft Graph resource data", Run: c.data},
	}
}

// The folder of the profile's Microsoft Graph, and the files in it, that others may read or change: the secret of every subscription,
// which lets whoever holds it post notifications as Microsoft, and the private keys that decrypt resource data
func (c checks) files(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	folder := msgraph.Folder(cfg)
	paths := []string{folder}
	if entries, err := os.ReadDir(folder); err == nil {
		for _, entry := range entries {
			paths = append(paths, filepath.Join(folder, entry.Name()))
		}
	}
	var out []security.Finding
	for _, path := range paths {
		reach, err := security.Others(path)
		if err != nil {
			return nil, err
		}
		if !reach.Open() {
			continue
		}
		out = append(out, security.Finding{Key: path, Severity: security.High,
			Title: "Others may " + reach.Said() + " the Microsoft Graph secrets in " + path,
			About: reach.Subject() + " may " + reach.Said() + " it. It has each subscription's secret, which lets anyone post " +
				"notifications as Microsoft and trigger the features that receive them, and the keys that decrypt resource data.",
			Fix: "Make it readable only by your user.", Repairs: "Makes " + path + " readable and writable only by its owner.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return path + " is its owner's alone.", nil
			}})
	}
	return out, nil
}

// A Notification secret set by hand that is short enough to guess
func secret(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	value := strings.TrimSpace(cfg.GetString(msgraphconfig.ClientState))
	if value == "" || len(value) >= shortest {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "The Microsoft Graph Notification secret is short",
		About:   "Every subscription uses it, and anyone who guesses it can post notifications as Microsoft to the receiver.",
		Fix:     "Clear Notification secret under Microsoft Graph, so each subscription gets its own long secret.",
		Repairs: "Clears Notification secret, so new subscriptions get their own secret.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(msgraphconfig.ClientState, ""); err != nil {
				return "", err
			}
			return "Each new subscription gets its own long secret.", nil
		}}}, nil
}

// Subscriptions whose notifications carry the changed resource itself, such as the text of a chat message
func (c checks) data(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var titles []string
	for _, want := range c.graph.Wants(cfg) {
		if want.Data {
			titles = append(titles, want.Title)
		}
	}
	if len(titles) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Microsoft Graph sends what changes to this computer",
		About: "The subscriptions for " + strings.Join(titles, ", ") + " include the changed resource itself, which is decrypted here and " +
			"given to the agent, so its contents reach the profile's model.",
		Fix: "Turn Resource data off for subscriptions that only need a change notice."}}, nil
}
