package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Verbs is what RemoteService and /server do: read, follow, save, clear and check the server the clients of a profile use on this
// server's computer, and build the link a client on another computer connects to this server with.
type Verbs struct {
	config *config.Config
	remote *remote.Remote
	server *server.Server
}

// Saved is the server the clients of a profile use, in the form the caller may see.
type Saved struct {
	Profile string
	// URL of the saved server, with its password for a caller on this computer with host scope, empty when none is saved
	Address string
	// URL of the saved server without credentials, empty when none is saved
	Shown string
	// The saved address carries a password
	Password bool
	// The saved server is on another computer and reached over plain HTTP
	Cleartext bool
	// Why the saved server cannot be read, empty when it can
	Problem string
}

// Checked is what a check of a server found.
type Checked struct {
	// The server answered and accepted the password, or answered and refused it
	Answers, Rejected bool
	// URL of the server checked, without credentials
	Shown string
	// Why the server cannot be used, empty when it answers
	Problem string
}

// Profile returns the configuration of the profile a request names, or of the calling window's profile when the name is empty, and
// refuses a profile the connection does not reach.
func (v *Verbs) Profile(ctx context.Context, name string) (*config.Config, error) {
	if name = strings.TrimSpace(name); name != "" && !server.Reaches(ctx, name) {
		return nil, connect.NewError(connect.CodePermissionDenied, "This connection cannot access profile "+name+".")
	}
	return server.Profile(ctx, v.config, name)
}

// Saved reads the server the clients of cfg's profile use on this server's computer. Only a caller on this computer with host scope
// gets the password (server.Here).
func (v *Verbs) Saved(ctx context.Context, cfg *config.Config) Saved {
	address, err := v.remote.Saved(cfg.Profile())
	return seen(ctx, cfg.Profile(), address, err)
}

// Follow calls changed at once with the answer Saved gives, and again each time the saved server of cfg's profile changes, until ctx
// ends.
func (v *Verbs) Follow(ctx context.Context, cfg *config.Config, changed func(Saved)) {
	v.remote.Follow(ctx, cfg.Profile(), func(address string, err error) {
		changed(seen(ctx, cfg.Profile(), address, err))
	})
}

// seen is the saved server address of profile, or err reading it, in the form the caller in ctx may see.
func seen(ctx context.Context, profile, address string, err error) Saved {
	saved := Saved{Profile: profile}
	switch {
	case err != nil:
		saved.Problem = err.Error()
	case address != "":
		_, saved.Password = remote.Password(address)
		saved.Shown, saved.Cleartext = remote.Address(address), security.Cleartext(address)
		saved.Address = saved.Shown
		if server.Here(ctx) {
			saved.Address = address
		}
	}
	return saved
}

// Set saves the server at address with password as the server the clients of cfg's profile use on this server's computer, and says where
// they connect from now on. It needs a caller allowed to lower a protection, since the clients send their work and their credentials
// to it, and a password, since every icebath server asks for one. what names the request in a refusal.
func (v *Verbs) Set(ctx context.Context, cfg *config.Config, address, password, what string) (string, string, error) {
	profile := cfg.Profile()
	target, err := v.resolve(profile, address, password)
	if err != nil {
		return "", "", connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if _, ok := remote.Password(target); !ok {
		return "", "", connect.NewError(connect.CodeInvalidArgument, "Give the password of the server at "+remote.Address(target)+
			", or the whole link /server link shows on the computer of that server.")
	}
	if why := tools.GuardOf(ctx); why != "" {
		return "", "", connect.NewError(connect.CodePermissionDenied, what+" changes where the clients of profile "+profile+" send their "+
			"work and their credentials, so it was not run. "+why)
	}
	if err := server.Demand(ctx, server.CanLower, what); err != nil {
		return "", "", err
	}
	if err := v.remote.Save(profile, target); err != nil {
		return "", "", err
	}
	shown := remote.Address(target)
	return shown, "Clients of profile " + profile + " on this server's computer connect to the server at " + shown + ".", nil
}

// Clear clears the saved server of cfg's profile, so the clients of the profile on this server's computer use this server, and says so.
// It does not lower a protection, so the profile is all it needs.
func (v *Verbs) Clear(cfg *config.Config) (string, error) {
	profile := cfg.Profile()
	if err := v.remote.Save(profile, ""); err != nil {
		return "", err
	}
	return "Clients of profile " + profile + " on this server's computer connect to this server.", nil
}

// Check checks whether the saved server of cfg's profile, or the server at address when one is given, answers and accepts its password,
// within remote.ReachWait.
func (v *Verbs) Check(ctx context.Context, cfg *config.Config, address, password string) (Checked, error) {
	profile := cfg.Profile()
	target := ""
	if strings.TrimSpace(address) == "" {
		saved, err := v.remote.Saved(profile)
		switch {
		case err != nil:
			return Checked{}, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		case saved == "":
			return Checked{}, connect.NewError(connect.CodeFailedPrecondition, "Profile "+profile+" has no saved server, so its "+
				"clients connect to this server. Save one with /server connect.")
		}
		address, target = saved, saved
	}
	if target == "" || password != "" {
		resolved, err := v.resolve(profile, address, password)
		if err != nil {
			return Checked{}, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		target = resolved
	}
	checked := Checked{Shown: remote.Address(target)}
	err := v.remote.Reach(ctx, cfg, target)
	if unreached, ok := errors.AsType[*remote.Unreached](err); ok {
		checked.Rejected, checked.Problem = unreached.Rejected, unreached.Error()+" "+unreached.Fix()
		return checked, nil
	}
	if err != nil {
		return Checked{}, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	checked.Answers = true
	return checked, nil
}

// Link builds the link a client on another computer connects to this server with, for a caller that may see the server password
// (Sees).
func (v *Verbs) Link(ctx context.Context) (remote.Linked, error) {
	if !Sees(ctx) {
		return remote.Linked{}, connect.NewError(connect.CodePermissionDenied, remote.Withheld)
	}
	return serverserver.Linked(v.server), nil
}

// Sees reports whether the caller in ctx may see the password of this server: a caller that reaches every profile, never the process of
// an agent nor a command another sender wrote. A caller that connected with the password already holds it.
func Sees(ctx context.Context) bool {
	if _, scoped := server.Scoped(ctx); scoped {
		return false
	}
	if grant, ok := server.Granted(ctx); ok && grant.Agent {
		return false
	}
	return tools.AuthorOf(ctx) == (tools.Author{})
}

// resolve turns an address and a password a caller gave for profile into the URL a client connects with, keeping the saved password
// when the address is on the host of the saved server and is without a password (remote.Keep).
func (v *Verbs) resolve(profile, address, password string) (string, error) {
	target, err := remote.Normalize(address, password)
	if err != nil {
		return "", err
	}
	if saved, err := v.remote.Saved(profile); err == nil && saved != "" {
		target = remote.Keep(target, saved)
	}
	return target, nil
}
