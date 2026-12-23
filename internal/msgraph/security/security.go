package security

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	msgraphconfig "github.com/lotekrelay/icebath/v2/internal/msgraph/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

// shortest is the minimum safe length for a user-supplied ClientState secret.
const shortest = 32

type checks struct {
	graph *msgraph.Graph
}

// Register adds Microsoft Graph security checks.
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

// files checks that subscription secrets and decryption keys are not readable or writable by other users.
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
				return path + " is now readable only by its owner.", nil
			}})
	}
	return out, nil
}

// secret warns when a manual Notification secret is shorter than shortest.
func secret(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	value := strings.TrimSpace(cfg.GetString(msgraphconfig.ClientState))
	if value == "" || len(value) >= shortest {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Microsoft Graph Notification secret is too short",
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

// data warns when active Graph subscriptions include encrypted resource payloads.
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
	return []security.Finding{{Severity: security.Low, Title: "Microsoft Graph sends resource payloads to this host",
		About: "Subscriptions for " + strings.Join(titles, ", ") + " include full resource payloads, which are decrypted locally " +
			"and may reach the profile's model.",
		Fix: "Turn Resource data off for subscriptions that only need a change notice."}}, nil
}
