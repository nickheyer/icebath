package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"
)

// Ticket purposes a local client may ask the control channel for.
const (
	// PurposeInteractive admits a client connection to the Connect services.
	PurposeInteractive = "interactive"
	// PurposeNativeHTTP admits HTTP API requests as the profile's owner.
	PurposeNativeHTTP = "native-http"
	// PurposeProfileCreate admits creating a profile on this host, never reading or changing another one.
	PurposeProfileCreate = "native-profile-create"
	// PurposeProfileRegistry admits renaming or deleting the one profile the ticket was minted for.
	PurposeProfileRegistry = "native-profile-registry"
	// PurposeExposure admits delegating this server's transport.
	PurposeExposure = "exposure"
	// PurposeWorkerAdoption admits adopting a worker.
	PurposeWorkerAdoption = "worker-adoption"
)

// Ticket scopes: a grant reaches its own profile, or every profile this server hosts (interactive only).
const (
	ScopeProfile = "profile"
	ScopeHost    = "host"
)

// Guarded procedure capabilities restricted to user-initiated callers.
const (
	// CanApprove answers a pending approval, question, or other interactive session prompt.
	CanApprove = "session:approve"
	// CanLower relaxes a protection (command approvals, auto-writable directories, enabled tools,
	// extensions, servers, chat allowlists, or emergency stop).
	CanLower = "protections:lower"
	// CanLock changes a skill lock or edits a locked skill.
	CanLock = "skills:locks"
	// CanRead is the sole capability granted to agent-spawned processes.
	CanRead = "session:read"
)

// purposeCapabilities lists the capabilities each purpose grants.
var purposeCapabilities = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		PurposeInteractive: {"session:create", CanRead, "session:submit", "session:control", CanApprove, "session:respond", CanLower,
			CanLock},
		PurposeNativeHTTP:      {"http:owner"},
		PurposeProfileCreate:   {"profiles:create"},
		PurposeProfileRegistry: {"profiles:registry"},
		PurposeExposure:        {"transport:delegate"},
		PurposeWorkerAdoption:  {"worker:adopt"},
	}
})

// TicketLife is how long a minted ticket stays redeemable.
const TicketLife = 30 * time.Second

// Ticket store limits.
const (
	ticketsMax = 1024
	// ticketLongest is the longest ticket text accepted for redemption.
	ticketLongest = 256
)

// Ticket refusals. Their text never says which part of a binding failed.
var (
	ErrTicketBinding  = errors.New("The ticket binding was rejected. Ask the control channel for a new ticket.")
	ErrTicketFull     = errors.New("Too many tickets are waiting to be redeemed. Try again in a few seconds.")
	ErrTicketInvalid  = errors.New("The ticket is not valid. Ask the control channel for a new ticket.")
	ErrTicketExpired  = errors.New("The ticket expired before it was redeemed. Ask the control channel for a new ticket.")
	ErrTicketStore    = errors.New("Tickets need a server instance and at least one hosted profile.")
	ErrTicketDisabled = errors.New("This server mints tickets only while it is serving.")
)

// Grant is what a redeemed ticket admits.
type Grant struct {
	Instance, Profile string
	// Verified identity of the local peer that asked for the ticket, such as uid:1000 or sid:S-1-5-21-....
	Subject string
	Purpose string
	Scope   string
	// Capabilities the purpose grants, sorted.
	Capabilities []string
	// RefuseDrain refuses the connection while the server is stopping, for machine pollers that must not attach to a server on its
	// way out.
	RefuseDrain bool
	// Agent reports that the ticket was minted for a process this one started for the agent. Such a grant carries CanRead alone and
	// reaches only the procedures registrants list as Readable.
	Agent bool
	// Seated reports that the ticket was minted for a process running at a terminal somebody opened.
	Seated bool
	// PID is the peer process ID recorded for display in interactive confirmation prompts.
	PID int
	// window is the terminal window publication that minted the ticket, nil for a server's ticket.
	window *Hosted
}

// Can reports whether the grant carries capability.
func (g Grant) Can(capability string) bool {
	_, found := slices.BinarySearch(g.Capabilities, capability)
	return found
}

// Reaches reports whether the grant may act for profile.
func (g Grant) Reaches(profile string) bool {
	return g.Scope == ScopeHost || g.Profile == profile
}

// ticket is one minted, unredeemed ticket.
type ticket struct {
	expires time.Time
	grant   Grant
}

// Tickets is the single-use bootstrap ticket store for local clients. Tickets live in memory only, expire after 30 seconds and are
// kept by hash, so the store never holds a redeemable credential.
type Tickets struct {
	instance string
	// Reports whether profile is hosted by this server.
	hosted func(profile string) bool
	// window is the terminal window publication minting the tickets, nil for a server.
	window    *Hosted
	mu        sync.Mutex
	kept      map[[sha256.Size]byte]ticket
	lastSpent time.Time
}

// NewTickets returns a ticket store for the server instance, admitting tickets only for profiles hosted reports.
func NewTickets(instance string, hosted func(profile string) bool) (*Tickets, error) {
	if instance == "" || hosted == nil {
		return nil, ErrTicketStore
	}
	return &Tickets{instance: instance, hosted: hosted, kept: map[[sha256.Size]byte]ticket{}}, nil
}

// Instance returns the server instance the store mints tickets for.
func (t *Tickets) Instance() string {
	return t.instance
}

// Mint creates a single-use ticket valid for 30 seconds for subject, purpose, and profile.
// ScopeHost lets an interactive connection access every hosted profile, while the default scope
// binds only profile. Agent peers are restricted to read-only interactive tickets with CanRead.
func (t *Tickets) Mint(profile, subject, purpose, scope string, refuseDrain bool, peer Peer) (string, error) {
	if scope == "" {
		scope = ScopeProfile
	}
	capabilities, known := purposeCapabilities()[purpose]
	if !known || subject == "" || len(subject) > ticketLongest || !t.hosted(profile) || scope != ScopeProfile && scope != ScopeHost ||
		scope == ScopeHost && purpose != PurposeInteractive || peer.Agent && purpose != PurposeInteractive {
		return "", ErrTicketBinding
	}
	if peer.Agent {
		capabilities = []string{CanRead}
	}
	raw := make([]byte, 32)
	rand.Read(raw)
	text := base64.RawURLEncoding.EncodeToString(raw)
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(t.kept, func(_ [sha256.Size]byte, kept ticket) bool { return !kept.expires.After(now) })
	if len(t.kept) >= ticketsMax {
		return "", ErrTicketFull
	}
	t.kept[sha256.Sum256([]byte(text))] = ticket{expires: now.Add(TicketLife), grant: Grant{Instance: t.instance, Profile: profile,
		Subject: subject, Purpose: purpose, Scope: scope, Capabilities: slices.Sorted(slices.Values(capabilities)), RefuseDrain: refuseDrain,
		Agent: peer.Agent, Seated: peer.Seated && !peer.Agent, PID: peer.PID, window: t.window}}
	return text, nil
}

// Spend redeems text for whatever purpose it was minted, so the grant itself decides what the connection may do. An empty profile
// accepts a ticket minted for any hosted profile, and the grant's profile then selects it. A named profile must match a profile-scoped
// grant or be hosted for a host-scoped grant. A ticket is spent only when its binding matches.
func (t *Tickets) Spend(text, profile string) (Grant, error) {
	if text == "" || len(text) > ticketLongest {
		return Grant{}, ErrTicketInvalid
	}
	key := sha256.Sum256([]byte(text))
	t.mu.Lock()
	defer t.mu.Unlock()
	kept, found := t.kept[key]
	switch {
	case !found:
		return Grant{}, ErrTicketInvalid
	case !kept.expires.After(time.Now()):
		delete(t.kept, key)
		return Grant{}, ErrTicketExpired
	}
	served := t.hosted(kept.grant.Profile)
	if profile != "" {
		if kept.grant.Scope == ScopeHost {
			served = t.hosted(profile)
		} else {
			served = served && kept.grant.Profile == profile
		}
	}
	if !served {
		return Grant{}, ErrTicketBinding
	}
	delete(t.kept, key)
	t.lastSpent = time.Now()
	kept.grant.Capabilities = slices.Clone(kept.grant.Capabilities)
	return kept.grant, nil
}

// Outstanding reports whether an unexpired ticket was minted and not yet redeemed, or redeemed within TicketLife while its client
// finishes attaching.
func (t *Tickets) Outstanding() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if !t.lastSpent.IsZero() && now.Sub(t.lastSpent) < TicketLife {
		return true
	}
	for _, kept := range t.kept {
		if kept.expires.After(now) {
			return true
		}
	}
	return false
}

// Revoke forgets every unredeemed ticket.
func (t *Tickets) Revoke() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.kept)
	t.lastSpent = time.Time{}
}
