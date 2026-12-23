package server

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// Rename renames an entry of a table setting, or of a table a field of an entry holds, keeping every field of the entry, its secrets
// included, and its place in the settings file. A name another entry holds is refused, without regard to letter case when the table
// ignores case, and so are a name the table does not take, a locked entry and an entry of a table a feature manages through its own
// service. It answers with the table setting read back.
func (s *service) Rename(ctx context.Context, request *configv1.RenameRequest) (*configv1.RenameResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.renamed.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*configv1.RenameResponse, error) {
		g := s.writes(ctx, cfg, "", false)
		table, from, top, err := g.holder(strings.TrimSpace(request.GetKey()))
		if err != nil {
			return nil, err
		}
		to := request.GetTo()
		if err := g.renamable(table, to, from); err != nil {
			return nil, err
		}
		key := table.key + "." + config.Escape(from)
		response := &configv1.RenameResponse{}
		if to != from {
			for _, each := range []string{key, table.key + "." + config.Escape(to)} {
				if locked := cfg.Lock(each); locked != nil {
					return nil, refusal(locked, connect.CodePermissionDenied)
				}
			}
			if err := cfg.Rename(key, to); err != nil {
				return nil, refusal(err, connect.CodeFailedPrecondition)
			}
			response.Note = fmt.Sprintf(g.l.Copy("note:renamed:entry", "Renamed %s to %s."), from, to)
		}
		if setting, err := s.read(g.l, cfg, top); err == nil {
			response.Setting = setting
		}
		return response, nil
	})
}

// holder resolves key, the key of an entry of a table setting or of a table a field of an entry holds, to that table, the name the
// table holds the entry by and the key of the top-level setting the table sits in. It refuses a key that names no entry and an entry
// of a table a feature manages through its own service.
func (g *writing) holder(key string) (spot, string, string, error) {
	parts := config.Parts(key)
	if len(parts) < 2 || parts[len(parts)-1] == "" {
		return spot{}, "", "", connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is not an entry of a table, so it cannot be "+
			"renamed. Nothing was renamed.", key))
	}
	name := parts[len(parts)-1]
	w, _, ok := target(g.cfg, joinParts(parts[:len(parts)-1]))
	if !ok {
		return spot{}, "", "", g.s.unknown(g.cfg, key, true)
	}
	reached, err := g.reach(&w)
	if err != nil {
		return spot{}, "", "", err
	}
	if !reached.declared || reached.at.setting.Kind() != config.Table {
		return spot{}, "", "", connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is not an entry of a table, so it cannot be "+
			"renamed. Nothing was renamed.", key))
	}
	table := reached.at
	held, _ := g.cfg.Written(table.key).(map[string]any)
	from, there := entryNamed(held, name, table.setting.Entry != nil && table.setting.Entry.IgnoreCase)
	if !there {
		return spot{}, "", "", connect.NewError(connect.CodeNotFound, fmt.Sprintf(g.l.Copy("refusal:config_entries:missing",
			"%s holds no %s named %s. Nothing was changed."), g.title(table), g.noun(table), name))
	}
	return table, from, w.whole.Key, nil
}

// renamable refuses to as the name of an entry of the table at: a name that is blank or holds a dot, a name the table does not take,
// and the name of another entry, without regard to letter case when the table ignores case. from is the name of the entry being
// renamed, which is no conflict, or empty for a new entry.
func (g *writing) renamable(at spot, to, from string) error {
	if err := config.KeyName(to); err != nil {
		return invalid(err)
	}
	entry := at.setting.Entry
	fold := entry != nil && entry.IgnoreCase
	if entry != nil {
		if err := g.named(at, to); err != nil {
			return err
		}
	}
	held, _ := g.cfg.Written(at.key).(map[string]any)
	for _, have := range sortedKeys(held) {
		if have != from && (have == to || fold && strings.EqualFold(have, to)) {
			return connect.NewError(connect.CodeAlreadyExists, fmt.Sprintf(g.l.Copy("refusal:config_entries:taken",
				"%s already holds %s named %s. Choose another name."), g.title(at), article(g.noun(at)), have))
		}
	}
	return nil
}

// article returns noun after the indefinite article English gives it.
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiouAEIOU", rune(noun[0])) {
		return "an " + noun
	}
	return "a " + noun
}
