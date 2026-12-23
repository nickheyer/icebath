// Package server serves the background service of a settings folder to clients, with the verbs its slash command shares.
package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// ActReplaceOwner is the action for a server an older icebath left running: it is stopped so the current one can start.
const ActReplaceOwner = "replace-owner"

// TicketProtocol is the version of the ticket contract Purposes and Ticket speak.
const TicketProtocol = 1

// TicketSeconds is how long a minted ticket stays valid, which is the lifetime the server's ticket store gives every ticket.
const TicketSeconds = int32(server.TicketLife / time.Second)

// TicketPurposes are the purposes Ticket mints. An interactive ticket reaches every profile the server serves. The others bind one
// profile: owner access to the HTTP API, creating a profile, and renaming or deleting the profile.
var TicketPurposes = []string{server.PurposeNativeHTTP, server.PurposeProfileCreate, server.PurposeProfileRegistry, server.PurposeInteractive}

// ErrElsewhere refuses a change to the background service asked from anywhere but this computer.
var ErrElsewhere = errors.New("This computer's background service can be changed only from this computer. Run /service in your " +
	"icebath client on it.")

// Parked is a profile the server of the settings folder does not serve on this computer, and why.
type Parked struct {
	Profile, Why string
}

// Report is the background service of a settings folder and the server that answers for the folder.
type Report struct {
	install.Standing
	// Runtime says which server run answers, where it listens and what it serves.
	Runtime server.Identity
	// Observed is what a client on this computer observes for the folder's server through its control channel, which points to
	// another process than the one that answers when that one serves its sessions without sharing them. Action is what such a client
	// does next, ActReplaceOwner for a server an older icebath left running, and Detail says why in sentences.
	Observed       client.Observation
	Action, Detail string
	// UpdatePaused reports that an update to this installation is in progress, which pauses starting anything.
	UpdatePaused bool
	Parked       []Parked
	// SessionZero reports that this process runs elevated in Windows session 0.
	SessionZero bool
	// Working says what the server is running now, which stopping or restarting it interrupts, empty when it is idle.
	Working string
}

// Look reports the daemon's background service for its settings folder and host, the server that answers for the folder, and what a
// client on this computer observes for the folder's server, without changing anything.
func Look(ctx context.Context, host *server.Server, d *install.Daemon, cfg *config.Config) Report {
	observed := client.Observe(ctx, d.Dir())
	report := Report{Standing: d.Look(ctx), Runtime: host.Identity(), Observed: observed, UpdatePaused: observed.UpdatePaused,
		SessionZero: install.SessionZero(), Working: d.Working(ctx)}
	if report.Action, _ = client.Next(observed); observed.Older() {
		report.Action = ActReplaceOwner
	}
	if observed.Why != nil {
		report.Detail = observed.Why.Error()
	}
	for _, name := range cfg.Profiles() {
		if why := profile.RunsElsewhere(cfg.In(name)); why != "" {
			report.Parked = append(report.Parked, Parked{Profile: name, Why: why})
		}
	}
	return report
}

// Codes of a TicketError.
const (
	TicketUnsupported = "unsupported_purpose"
	TicketInvalid     = "invalid_request"
	TicketUnknown     = "unknown_profile"
	TicketUnserved    = "profile_not_served"
	TicketUnavailable = "ticket_unavailable"
	TicketDenied      = "profile_out_of_reach"
)

// TicketError refuses a ticket with a stable code and a sentence.
type TicketError struct {
	Code, Message string
}

func (e *TicketError) Error() string {
	return e.Message
}

// Ticket mints one single-use ticket for purpose: host mints it for a connection a ticket authenticated, with that connection's standing
// (server.Server.Mint), and the server of the settings folder dir for the server's own process. named is the profile the ticket binds,
// or nil for own, the profile of the request. An interactive ticket takes no profile. Only the server's own process and a connection
// a ticket authenticated may ask, as a ticket stands for a process of this account on this computer: a client that signed in with the
// server password uses the password for its helpers too. The request must already reach the profile it asks for, so a connection bound
// to one profile never obtains a ticket for another, and a ticket a web front end redeemed for a signed-in person passes that person
// on to the new ticket instead of becoming one of this account.
func Ticket(ctx context.Context, host *server.Server, cfg *config.Config, dir, purpose string, named *string, own string) (
	server.TicketAnswer, error) {
	var answer server.TicketAnswer
	caller, ticketed := server.Granted(ctx)
	if !ticketed && !server.Own(ctx) {
		return answer, &TicketError{TicketDenied, "Tickets are minted for clients on this computer that connected with a ticket. A client " +
			"that signed in with the server password uses the password for its helpers too."}
	}
	if !slices.Contains(TicketPurposes, purpose) {
		return answer, &TicketError{TicketUnsupported, "The purpose must be one of " + strings.Join(TicketPurposes, ", ") + "."}
	}
	bound, scope := own, ""
	switch {
	case purpose == server.PurposeInteractive && named != nil:
		return answer, &TicketError{TicketInvalid, "An interactive ticket takes no profile, because it reaches every profile."}
	case purpose == server.PurposeInteractive:
		scope = server.ScopeHost
		if ticketed && caller.Scope != server.ScopeHost {
			return answer, &TicketError{TicketDenied, "This connection reaches one profile, so it cannot ask for a ticket that reaches every profile."}
		}
	case named != nil:
		bound = strings.TrimSpace(*named)
		if profile.Validate(bound) != nil {
			return answer, &TicketError{TicketInvalid, "The profile must be a profile name."}
		}
		if !cfg.Exists(bound) {
			return answer, &TicketError{TicketUnknown, "This computer has no profile named " + bound + "."}
		}
	}
	if !server.Reaches(ctx, bound) {
		return answer, &TicketError{TicketDenied, "This connection does not reach the profile " + bound + "."}
	}
	// A ticket this process asked the control channel for would carry the seat of this process, and let a client nothing proves the user
	// started skip /confirm through its helper, so a ticketed client's helper gets the client's own standing.
	if ticketed {
		answer, err := host.Mint(ctx, bound, purpose, scope)
		switch {
		case errors.Is(err, server.ErrTicketBinding):
			return answer, &TicketError{TicketUnserved, "The running icebath server does not serve the profile " + bound + "."}
		case err != nil:
			return answer, &TicketError{TicketUnavailable, "The icebath server refused the ticket: " + err.Error()}
		}
		return answer, nil
	}
	var identity server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); err != nil {
		return answer, &TicketError{TicketUnavailable, "No icebath server answers for this settings folder, so no ticket was minted: " +
			err.Error()}
	}
	err := server.Query(ctx, dir, server.VerbTicket, server.TicketAsk{Profile: bound, Instance: identity.Instance, Purpose: purpose,
		Scope: scope}, &answer)
	switch {
	case err == nil:
		return answer, nil
	case identity.State == server.StateReady && !slices.Contains(identity.Profiles, bound):
		return answer, &TicketError{TicketUnserved, "The running icebath server does not serve the profile " + bound + "."}
	}
	refusal := err.Error()
	if _, answered := errors.AsType[*server.ControlError](err); !answered {
		refusal = "The control channel did not answer."
	}
	return answer, &TicketError{TicketUnavailable, "The icebath server refused the ticket: " + refusal}
}
