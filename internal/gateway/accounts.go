package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// holder stores lock metadata for the profile currently holding a chat account lock.
type holder struct {
	Profile string    `json:"profile"`
	Folder  string    `json:"folder,omitempty"`
	PID     int       `json:"pid"`
	Since   time.Time `json:"since"`
}

// accountLock pairs an account lock file path with its holder metadata file path.
type accountLock struct {
	lock, said string
}

// accountLocks returns the lock and metadata paths for an app account in both the config directory and the shared cache
// so no two profiles connect the same account.
func accountLocks(cfg *config.Config, platform, id string) []accountLock {
	sum := sha256.Sum256([]byte(platform + "\x00" + id))
	name := platform + "-" + hex.EncodeToString(sum[:8])
	var out []accountLock
	for _, dir := range []string{filepath.Join(cfg.Dir(), "gateway", "accounts"), AccountLocks()} {
		base := filepath.Join(dir, name)
		out = append(out, accountLock{lock: base + ".lock", said: base + ".json"})
	}
	return out
}

// AccountLocks returns the shared cache directory for chat account locks across all config directories.
func AccountLocks() string {
	return filepath.Join(install.Cache(), "gateway-accounts")
}

// claim acquires account locks for the connection's identity so only one profile or process connects an account at a time.
func (g *Gateway) claim(link *Link, conn Connection) error {
	identified, ok := conn.(Identified)
	if !ok {
		return nil
	}
	account := identified.Identity()
	if account.ID == "" {
		return nil
	}
	// A link that kept its account while it waited to reconnect still holds it (recovery.go); an account that changed is let go.
	link.mu.Lock()
	kept := link.account != nil && link.owned == account.ID
	link.mu.Unlock()
	if kept {
		return nil
	}
	link.letGo()
	var releases []func()
	releaseAll := func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
	data, _ := json.Marshal(holder{Profile: link.Profile(), Folder: g.config.Dir(), PID: os.Getpid(), Since: time.Now()})
	for _, held := range accountLocks(g.config, link.Platform.Name, account.ID) {
		release, free, err := fsx.TryLock(held.lock)
		if err != nil {
			releaseAll()
			return fmt.Errorf("%s could not connect: icebath cannot write to %s. Make the directory writable and %s will reconnect automatically: %w",
				link.Platform.Title, filepath.Dir(held.lock), link.Platform.Title, err)
		}
		if !free {
			releaseAll()
			link.mu.Lock()
			link.refused = account
			link.mu.Unlock()
			return g.elsewhere(link, account, held.said)
		}
		if err := fsx.Write(held.said, data, 0o600); err != nil {
			link.Log().Warn().Err(err).Msg("Could not save account lock owner record")
		}
		said := held.said
		// Remove the metadata file before releasing the lock so it never applies to the next holder.
		releases = append(releases, func() {
			os.Remove(said)
			release()
		})
	}
	link.mu.Lock()
	link.refused = Person{}
	link.account, link.owned = releaseAll, account.ID
	link.mu.Unlock()
	return nil
}

// waiting returns an error if the connection's previously rejected account is still locked by another profile or process.
func (g *Gateway) waiting(link *Link) error {
	link.mu.Lock()
	account := link.refused
	link.mu.Unlock()
	if account.ID == "" {
		return nil
	}
	for _, held := range accountLocks(g.config, link.Platform.Name, account.ID) {
		if taken, err := fsx.Locked(held.lock); err == nil && taken {
			return g.elsewhere(link, account, held.said)
		}
	}
	return nil
}

// elsewhere formats an error explaining which profile or process already owns the account lock.
func (g *Gateway) elsewhere(link *Link, account Person, said string) error {
	title, who := link.Platform.Title, strs.Filled(account.Name, account.ID)
	var held holder
	if data, err := os.ReadFile(said); err == nil {
		json.Unmarshal(data, &held)
	}
	where := "another icebath process"
	switch {
	case held.Profile != "" && held.Folder != "" && held.Folder != g.config.Dir():
		where = "profile " + held.Profile + " in the settings folder " + filepath.Clean(held.Folder)
	case held.Profile != "" && held.PID == os.Getpid():
		where = "profile " + held.Profile
	case held.Profile != "":
		where = "profile " + held.Profile + " in another icebath process"
	}
	return fmt.Errorf("%s account %s is already connected by %s. Only one profile can use an account at a time: turn %s off in one "+
		"profile with /chatapps off %s, or use separate accounts. icebath will retry automatically.", title, who, where, title,
		link.Platform.Name)
}

// signed acquires account locks for connected links after identity resolution and disconnects duplicates.
func (g *Gateway) signed() {
	g.mu.Lock()
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.mu.Unlock()
	for _, link := range links {
		link.mu.Lock()
		conn, locked := link.conn, link.account != nil
		connected := link.state == Connected
		link.mu.Unlock()
		if !connected || conn == nil || locked {
			continue
		}
		if refusal := g.claim(link, conn); refusal != nil {
			link.Lost(refusal)
		}
	}
}

// letGo releases the account lock for this connection so another profile can connect the account, and makes the connections that
// lost it to this one try again at once (recovery.go).
func (l *Link) letGo() {
	l.mu.Lock()
	release := l.account
	l.account, l.owned = nil, ""
	l.mu.Unlock()
	if release == nil {
		return
	}
	release()
	if l.host != nil {
		l.host.freed(l.Platform.Name)
	}
}
