// Package server serves the background service of a settings folder to clients, with the verbs its slash command shares.
package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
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
var ErrElsewhere = errors.New("The background service of this computer can be changed only from this computer. Run /service in an " +
	"icebath terminal on it.")

// Here reports whether a request comes from this computer with the reach of the whole settings folder, which installing, starting,
// stopping, restarting and removing its background service need: the server's own process, or a process of this account on this
// computer that redeemed a ticket reaching every profile on its own behalf. A client that signed in with the server password, a
// connection bound to one profile and a ticket a web front end redeemed for a signed-in person do not qualify.
func Here(ctx context.Context) bool {
	if server.Own(ctx) {
		return true
	}
	grant, ticketed := server.Granted(ctx)
	return ticketed && grant.Purpose == server.PurposeInteractive && grant.Scope == server.ScopeHost &&
		!strings.HasPrefix(grant.Subject, server.LoginSubjectPrefix)
}

// Parked is a profile the server of the settings folder does not serve on this computer, and why.
type Parked struct {
	Profile, Why string
}

// Report is the background service of a settings folder and how a client on this computer reaches the folder's server.
type Report struct {
	install.Standing
	// Runtime is what a client observes for the folder, Action what it does next, and Detail why, in sentences.
	Runtime        client.Observation
	Action, Detail string
	Parked         []Parked
	// SessionZero reports that this process runs elevated in Windows session 0.
	SessionZero bool
	// Working says what the server is running now, which stopping or restarting it interrupts, empty when it is idle.
	Working string
}

// Look reports the background service and the server of the daemon's settings folder without changing anything.
func Look(ctx context.Context, d *install.Daemon, cfg *config.Config) Report {
	report := Report{Standing: d.Look(ctx), Runtime: client.Observe(ctx, d.Dir()), SessionZero: install.SessionZero(),
		Working: d.Working(ctx)}
	if report.Action, _ = client.Next(report.Runtime); report.Runtime.Older() {
		report.Action = ActReplaceOwner
	}
	if report.Runtime.Why != nil {
		report.Detail = report.Runtime.Why.Error()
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

// Ticket mints one single-use ticket for purpose from the server of the settings folder dir. named is the profile the ticket binds,
// or nil for own, the profile of the request. An interactive ticket takes no profile. Only the server's own process and a connection
// a ticket authenticated may ask, as a ticket stands for a process of this account on this computer: a client that signed in with the
// server password uses the password for its helpers too. The request must already reach the profile it asks for, so a connection bound
// to one profile never obtains a ticket for another, and a ticket a web front end redeemed for a signed-in person passes that person
// on to the new ticket instead of becoming one of this account.
func Ticket(ctx context.Context, cfg *config.Config, dir, purpose string, named *string, own string) (server.TicketAnswer, error) {
	var answer server.TicketAnswer
	caller, ticketed := server.Granted(ctx)
	if !ticketed && !server.Own(ctx) {
		return answer, &TicketError{TicketDenied, "Tickets are minted for clients on this computer that connected with a ticket. A client " +
			"that signed in with the server password uses the password for its helpers too."}
	}
	subject := ""
	if ticketed && strings.HasPrefix(caller.Subject, server.LoginSubjectPrefix) {
		subject = caller.Subject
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
	var identity server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); err != nil {
		return answer, &TicketError{TicketUnavailable, "No icebath server answers for this settings folder, so no ticket was minted: " +
			err.Error()}
	}
	err := server.Query(ctx, dir, server.VerbTicket, server.TicketAsk{Profile: bound, Instance: identity.Instance, Purpose: purpose,
		Scope: scope, Subject: subject}, &answer)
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
