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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the process that holds the lock on an account says of it beside the lock: the profile that connects the account and its settings
// folder, the process, and since when
type holder struct {
	Profile string    `json:"profile"`
	Folder  string    `json:"folder,omitempty"`
	PID     int       `json:"pid"`
	Since   time.Time `json:"since"`
}

// One lock on an account and the file of what its holder says
type accountLock struct {
	lock, said string
}

// accountLocks returns the locks for the account an app is signed in as, by app and account id: one in the settings folder, which every
// folder user sees, and one for this user, which all of this user's settings folders see, so no two profiles in any folder connect the same
// account.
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

// AccountLocks returns the folder in this user's icebath cache with the chat account locks that all the user's settings folders share.
func AccountLocks() string {
	return filepath.Join(install.Cache(), "gateway-accounts")
}

// Takes the locks on the account the connection is signed in as, so no two profiles and no two processes connect the same account at once,
// which every app answers by taking messages from one of them or from neither: nil once the locks are held, or while the connection tells
// no account. Why the profile may not connect it, said for the user, when another holds it or no lock can be taken
func (g *Gateway) claim(link *Link, conn Connection) error {
	identified, ok := conn.(Identified)
	if !ok {
		return nil
	}
	account := identified.Identity()
	if account.ID == "" {
		return nil
	}
	var releases []func()
	letGo := func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
	data, _ := json.Marshal(holder{Profile: link.Profile(), Folder: g.config.Dir(), PID: os.Getpid(), Since: time.Now()})
	for _, held := range accountLocks(g.config, link.Platform.Name, account.ID) {
		release, free, err := fsx.TryLock(held.lock)
		if err != nil {
			letGo()
			return fmt.Errorf("%s didn't connect: icebath can't write to %s. Make the folder writable and %s reconnects automatically: %w",
				link.Platform.Title, filepath.Dir(held.lock), link.Platform.Title, err)
		}
		if !free {
			letGo()
			link.mu.Lock()
			link.refused = account
			link.mu.Unlock()
			return g.elsewhere(link, account, held.said)
		}
		if err := fsx.Write(held.said, data, 0o600); err != nil {
			link.Log().Warn().Err(err).Msg("The owner record for a chat app account lock could not be saved")
		}
		said := held.said
		// What the holder said goes before the lock does, so it never stands for the next holder
		releases = append(releases, func() {
			os.Remove(said)
			release()
		})
	}
	link.mu.Lock()
	link.refused = Person{}
	link.account = letGo
	link.mu.Unlock()
	return nil
}

// Why the connection is not made again yet: the account it was refused last, which another profile or another process still connects, as
// two connections of one account disturb each other, such as by taking each other's messages. Nil once that one let go of the account, and
// when no account was refused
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

// Why the account is not the profile's to connect: the profile that connects it already, in this process, another terminal or another
// settings folder
func (g *Gateway) elsewhere(link *Link, account Person, said string) error {
	title, who := link.Platform.Title, strs.Filled(account.Name, account.ID)
	var held holder
	if data, err := os.ReadFile(said); err == nil {
		json.Unmarshal(data, &held)
	}
	where := "another terminal"
	switch {
	case held.Profile != "" && held.Folder != "" && held.Folder != g.config.Dir():
		where = "profile " + held.Profile + " in the settings folder " + filepath.Clean(held.Folder)
	case held.Profile != "" && held.PID == os.Getpid():
		where = "profile " + held.Profile
	case held.Profile != "":
		where = "profile " + held.Profile + " in another terminal"
	}
	return fmt.Errorf("%s account %s is already connected by %s. Only one profile can use an account at a time: turn %s off in one "+
		"of them, or give each its own account. icebath retries automatically.", title, who, where, title)
}

// Takes the account of each connection that told it only once it was made, and lets go of a connection whose account another profile or
// another icebath of this computer connects by then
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

// Lets go of the lock on the account the connection was signed in as, so another profile may connect that account
func (l *Link) letGo() {
	l.mu.Lock()
	release := l.account
	l.account = nil
	l.mu.Unlock()
	if release != nil {
		release()
	}
}
