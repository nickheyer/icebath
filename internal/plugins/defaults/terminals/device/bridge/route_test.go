package bridge

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
)

// A declined standing grant is remembered until a call brings a grant or the device is declared again.
func TestADeclinedStandingGrantIsNotAskedForAgain(t *testing.T) {
	var g grants
	if g.declined() {
		t.Fatal("a route nobody asked reports a declined grant")
	}
	g.refuse()
	if !g.declined() || g.standing() != "" {
		t.Fatalf("after a refusal: declined=%v standing=%q", g.declined(), g.standing())
	}
	// A grant a call left for its background command clears the refusal and stands for the polls.
	g.keepForBackground("once-1")
	if g.declined() || g.standing() != "once-1" {
		t.Fatalf("after a kept grant: declined=%v standing=%q", g.declined(), g.standing())
	}
	// The client forgot that grant and the user declined a new one.
	g.drop("once-1")
	g.refuse()
	if !g.declined() || g.standing() != "" {
		t.Fatalf("after the grant was dropped and refused: declined=%v standing=%q", g.declined(), g.standing())
	}
	// A session grant clears the refusal as well. It lasts a week, so the check after it never runs past its end however slow the computer.
	g.keepSession("session-1", grantLongest)
	if g.declined() || g.standing() != "session-1" {
		t.Fatalf("after a session grant: declined=%v standing=%q", g.declined(), g.standing())
	}
	// A device declared again starts with no grant and no refusal.
	g.refuse()
	g.drop("")
	if g.declined() || g.standing() != "" {
		t.Fatalf("after the device was declared again: declined=%v standing=%q", g.declined(), g.standing())
	}
}

// A window's Serve stream carries requests only while the window declares that device with execution on: off, another device and the
// window going away each end it, while declaring the same device again in another mode keeps it.
func TestADeclarationEndsTheServeStreamItNoLongerAllows(t *testing.T) {
	const win, device = "win-1", "device-1234"
	for _, c := range []struct {
		name string
		next *server.Device
		ends bool
	}{
		{"the same device in another mode", &server.Device{ID: device, Mode: "always"}, false},
		{"execution turned off", &server.Device{ID: device, Mode: "off"}, true},
		{"another device", &server.Device{ID: "device-5678", Mode: "ask"}, true},
		{"the window gone", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := New(nil)
			b.Declared(win, &server.Device{ID: device, Mode: "ask"})
			serving := b.Serve(t.Context(), win, device)
			b.Declared(win, c.next)
			if ended := serving.closing(); ended != c.ends {
				t.Fatalf("the Serve stream ended %t, want %t", ended, c.ends)
			}
			if !c.ends {
				b.Unserve(serving)
				if !serving.closing() {
					t.Fatal("Unserve left the Serve stream open")
				}
			}
		})
	}
}

// TestMovedWithdrawsContinuationRouteAndRepointsEnvs verifies that Moved withdraws a pre-existing continuation route,
// repoints bound environments onto the moved route, and leaves view counts managed by Showing alone.
func TestMovedWithdrawsContinuationRouteAndRepointsEnvs(t *testing.T) {
	b := New(nil)
	const (
		win     = "win-1"
		profile = "default"
		devID   = "device-1234"
	)
	b.Declared(win, &server.Device{ID: devID, Mode: "ask"})
	b.Showing(win, profile, "from", true)
	fromRoute := b.route(profile, "from", "")
	if fromRoute == nil {
		t.Fatal("expected route for source session")
	}
	b.bindEnv(profile, "env-from", fromRoute)

	b.Showing(win, profile, "to", true)
	toRoute := b.route(profile, "to", "")
	if toRoute == nil || toRoute == fromRoute {
		t.Fatalf("expected distinct route for continuation session, got %v", toRoute)
	}
	b.bindEnv(profile, "env-to", toRoute)

	b.Moved(profile, "from", "to")
	if !toRoute.Withdrawn() {
		t.Fatal("expected overwritten continuation route to be withdrawn immediately")
	}
	if got := b.EnvRoute(profile, "env-to"); got != fromRoute {
		t.Fatalf("env-to route = %v, want moved route %v", got, fromRoute)
	}
	if views := b.clients[win].views[sessionKey{profile: profile, session: "to"}]; views != 1 {
		t.Fatalf("continuation view count = %d, want 1", views)
	}

	b.Declared(win, &server.Device{ID: devID, Mode: "off"})
	if !b.EnvRoute(profile, "env-from").Withdrawn() {
		t.Fatal("expected env-from route to be withdrawn after Declared(off)")
	}
	if !b.EnvRoute(profile, "env-to").Withdrawn() {
		t.Fatal("expected env-to route to be withdrawn after Declared(off)")
	}
}
