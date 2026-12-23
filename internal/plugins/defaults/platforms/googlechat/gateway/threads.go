package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	chatconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// threadCounts counts messages per direct-message thread to tell the main flow from side threads. Google Chat starts a thread for every
// top-level direct message, so a thread seen for the first time is the main flow (one shared session, top-level replies), while a thread
// seen before is a side thread the user chose to reply in (its own session, in-thread replies). Counts persist so a restart does not
// demote active side threads to the main flow and mix their context.
type threadCounts struct {
	path string

	mu     sync.Mutex
	counts map[string]map[string]int
}

// openThreadCounts loads the counts kept at path, starting empty when the file is missing or unreadable.
func openThreadCounts(path string) *threadCounts {
	t := &threadCounts{path: path, counts: map[string]map[string]int{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return t
	}
	var kept map[string]map[string]int
	if json.Unmarshal(data, &kept) == nil {
		for chat, threads := range kept {
			if len(threads) > 0 {
				t.counts[chat] = threads
			}
		}
	}
	return t
}

// note counts one more message in the thread and returns how many were counted before it. A save error leaves the in-memory counts
// in place.
func (t *threadCounts) note(chat, thread string) (int, error) {
	if chat == "" || thread == "" {
		return 0, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	threads := t.counts[chat]
	if threads == nil {
		threads = map[string]int{}
		t.counts[chat] = threads
	}
	before := threads[thread]
	threads[thread] = before + 1
	return before, t.save()
}

// save writes the counts atomically.
func (t *threadCounts) save() error {
	data, err := json.Marshal(t.counts)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return err
	}
	return fsx.Write(t.path, data, 0o600)
}

// counted notes one more message in a direct-message thread and returns how many came before it, logging a failed save.
func (a *app) counted(chat, thread string) int {
	if a.threads == nil {
		return 0
	}
	before, err := a.threads.note(chat, thread)
	if err != nil {
		a.link.Log().Warn().Err(err).Msg("Failed to save Google Chat thread counts")
	}
	return before
}

// botFile keeps the resolved bot user resource name across restarts.
const botFile = "bot.json"

// selfName returns the bot's own user resource name (users/<id>), or "" while it is unknown.
func (a *app) selfName() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bot
}

// learnSelf records the bot's own user resource name and caches it.
func (a *app) learnSelf(name string) {
	if name = strings.TrimSpace(name); name == "" {
		return
	}
	a.mu.Lock()
	known := a.bot == name
	a.bot = name
	a.mu.Unlock()
	if known {
		return
	}
	data, _ := json.Marshal(map[string]string{"bot_user_id": name})
	if err := os.MkdirAll(a.link.Folder(), 0o700); err == nil {
		if err := fsx.Write(filepath.Join(a.link.Folder(), botFile), data, 0o600); err != nil {
			a.link.Log().Debug().Err(err).Msg("Failed to cache the Google Chat bot user ID")
		}
	}
}

// resolveSelf finds the bot's own user resource name: from the cache, else from the members of the home channel space and then the
// startup spaces. Until it is known, any bot sender is treated as this app.
func (a *app) resolveSelf(ctx context.Context, cfg *config.Config) {
	if data, err := os.ReadFile(filepath.Join(a.link.Folder(), botFile)); err == nil {
		var kept struct {
			Bot string `json:"bot_user_id"`
		}
		if json.Unmarshal(data, &kept) == nil && kept.Bot != "" {
			a.mu.Lock()
			a.bot = kept.Bot
			a.mu.Unlock()
			return
		}
	}
	var spaces []string
	if home := strings.TrimSpace(cfg.GetString(gatewayconfig.Home(chatconfig.Name))); strings.HasPrefix(home, "spaces/") {
		spaces = append(spaces, home)
	}
	for _, space := range cfg.GetStringSlice(chatconfig.BootstrapSpaces) {
		if space = strings.TrimSpace(space); space != "" && !slices.Contains(spaces, space) {
			spaces = append(spaces, space)
		}
	}
	for _, space := range spaces {
		var listed struct {
			Memberships []struct {
				Member person `json:"member"`
			} `json:"memberships"`
		}
		address := a.api + "/v1/" + space + "/members?" + url.Values{"pageSize": {"50"}}.Encode()
		if err := a.call(ctx, http.MethodGet, address, nil, &listed); err != nil {
			a.link.Log().Debug().Str("space", space).Err(err).Msg("Failed to list Google Chat space members")
			continue
		}
		for _, membership := range listed.Memberships {
			if membership.Member.Type == "BOT" && membership.Member.Name != "" {
				a.learnSelf(membership.Member.Name)
				return
			}
		}
	}
}
