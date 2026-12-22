package sessions

import (
	"context"
	"errors"
	"maps"
)

// Live is what the server running a session is doing with it now, as the window asking sees it.
type Live struct {
	// Busy is true while the session runs a turn, and Waiting while it waits for a person to answer. WaitingOn says what it waits on:
	// "approval", "questions" or "account".
	Busy, Waiting bool
	WaitingOn     string
	// Failed is true when the latest turn of the session failed.
	Failed bool
	// Holder is the window that holds the session for writing, or empty when no window does. Mine is true when that is the asking window,
	// and Shared when the asking window shares the sessions of the window that holds it.
	Holder       string
	Mine, Shared bool
	// Activity is what the session does in the background, such as the tool it runs, or empty.
	Activity string
}

// Living is a registrant that runs sessions on this server and tells what each of them is doing now.
type Living interface {
	// Living returns the sessions of profile the registrant runs, keyed by session ID, as the window of ctx sees them.
	Living(ctx context.Context, profile string) map[string]Live
}

// Unblocker is a registrant that runs sessions on this server and can clear what keeps one of them from being deleted.
type Unblocker interface {
	// Unblock takes out the messages queued in session while no turn of it runs, and reports whether it took any out. release lets go of
	// what Unblock opened only to do that, and is never nil.
	Unblock(ctx context.Context, session string) (cleared bool, release func(), err error)
}

// Lives returns what the registrants that run sessions say about the sessions of profile, keyed by session ID, as the window of ctx sees
// them. A session no registrant runs is missing from the map.
func (r *Registry) Lives(ctx context.Context, profile string) map[string]Live {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Lives(ctx, profile)
	}
	out := map[string]Live{}
	r.each(func(registrant Registrant) {
		if living, ok := registrant.(Living); ok {
			maps.Copy(out, living.Living(ctx, profile))
		}
	})
	return out
}

// Unblocked asks the registrants that run sessions to take out the messages queued in session while no turn of it runs. It reports
// whether any took one out and returns a release for what they opened only to do that, which is never nil.
func (r *Registry) Unblocked(ctx context.Context, session string) (bool, func(), error) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Unblocked(ctx, session)
	}
	var cleared bool
	var releases []func()
	var errs []error
	r.each(func(registrant Registrant) {
		unblocker, ok := registrant.(Unblocker)
		if !ok {
			return
		}
		took, release, err := unblocker.Unblock(ctx, session)
		if release != nil {
			releases = append(releases, release)
		}
		cleared = cleared || took
		errs = append(errs, err)
	})
	return cleared, func() {
		for _, release := range releases {
			release()
		}
	}, errors.Join(errs...)
}

// each calls visit for every registrant of r and of the registries nested in it.
func (r *Registry) each(visit func(Registrant)) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			nested.each(visit)
			continue
		}
		visit(registrant)
	}
}
