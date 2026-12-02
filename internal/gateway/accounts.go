package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the icebath that holds the lock on an account says of it beside the lock: the profile that connects the account, the process, and
// since when
type holder struct {
	Profile string    `json:"profile"`
	PID     int       `json:"pid"`
	Since   time.Time `json:"since"`
}

// Files in the shared config folder of the lock on the account an app is signed in as, by the app and the account's id, and of what its
// holder says
func accountFiles(cfg *config.Config, platform, id string) (lock, said string) {
	sum := sha256.Sum256([]byte(platform + "\x00" + id))
	base := filepath.Join(cfg.Dir(), "gateway", "accounts", platform+"-"+hex.EncodeToString(sum[:8]))
	return base + ".lock", base + ".json"
}

// Takes the lock on the account the connection is signed in as, so no two profiles and no two icebaths of this computer connect the same
// account at once, which every app answers by taking messages from one of them or from neither: nil once the lock is held, or while the
// connection tells no account. Why the profile may not connect it, said for the person, when another holds it or no lock can be taken
func (g *Gateway) claim(link *Link, conn Connection) error {
	identified, ok := conn.(Identified)
	if !ok {
		return nil
	}
	account := identified.Identity()
	if account.ID == "" {
		return nil
	}
	lock, said := accountFiles(g.config, link.Platform.Name, account.ID)
	release, free, err := fsx.TryLock(lock)
	if err != nil {
		return fmt.Errorf("%s was not connected, as the lock that keeps its account to one profile at a time could not be taken in %s. "+
			"Make that folder yours to write in, and %s connects again on its own. The error was: %w", link.Platform.Title,
			filepath.Dir(lock), link.Platform.Title, err)
	}
	if !free {
		link.mu.Lock()
		link.refused = account
		link.mu.Unlock()
		return elsewhere(link, account, said)
	}
	data, _ := json.Marshal(holder{Profile: link.Profile(), PID: os.Getpid(), Since: time.Now()})
	if err := fsx.Write(said, data, 0o600); err != nil {
		link.Log().Warn().Err(err).Msg("Who connects the account of a chat app could not be kept beside its lock")
	}
	link.mu.Lock()
	link.refused = Person{}
	link.account = func() {
		// What the holder said goes before the lock does, so it never stands for the next holder
		os.Remove(said)
		release()
	}
	link.mu.Unlock()
	return nil
}

// Why the connection is not made again yet: the account it was refused last, which another profile or another icebath of this computer
// still connects, as two connections of one account disturb each other, such as by taking each other's messages. Nil once that one let go
// of the account, and when no account was refused
func (g *Gateway) waiting(link *Link) error {
	link.mu.Lock()
	account := link.refused
	link.mu.Unlock()
	if account.ID == "" {
		return nil
	}
	lock, said := accountFiles(g.config, link.Platform.Name, account.ID)
	release, free, err := fsx.TryLock(lock)
	if err != nil {
		return nil
	}
	if free {
		release()
		return nil
	}
	return elsewhere(link, account, said)
}

// Why the account is not the profile's to connect: the profile that connects it already, in this icebath or another of this computer
func elsewhere(link *Link, account Person, said string) error {
	title, who := link.Platform.Title, strs.Filled(account.Name, account.ID)
	var held holder
	if data, err := os.ReadFile(said); err == nil {
		json.Unmarshal(data, &held)
	}
	where := "another icebath of this computer"
	switch {
	case held.Profile != "" && held.PID == os.Getpid():
		where = "the profile " + held.Profile
	case held.Profile != "":
		where = "the profile " + held.Profile + " in another icebath of this computer"
	}
	return fmt.Errorf("%s is signed in as %s, which %s connects already. One account is connected by one profile at a time: turn %s off "+
		"in one of them, or give each its own account. It is tried again on its own.", title, who, where, title)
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
