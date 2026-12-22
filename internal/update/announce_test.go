package update

import (
	"testing"
	"time"
)

// TestACheckAnnouncesANewerVersionAndRetractsOneThatIsGone verifies what a finished check tells the followers: a newer version once, no
// second announcement of the same version, nothing after a failed check, and a "none" event when the offer that stood is gone.
func TestACheckAnnouncesANewerVersionAndRetractsOneThatIsGone(t *testing.T) {
	u := &Updater{followers: map[chan Event]struct{}{}}
	events := u.Follow(t.Context())
	next := func() (Event, bool) {
		select {
		case e := <-events:
			return e, true
		default:
			return Event{}, false
		}
	}
	offer := Offer{Checked: time.Now(), Channel: "stable", Version: "9.0.0", Moves: true}
	u.announce(Offer{}, false, offer)
	if e, ok := next(); !ok || e.Kind != Offered || e.Version != "9.0.0" || !e.At.Equal(offer.Checked) {
		t.Fatalf("first check finding 9.0.0 told %+v, %v, want an offer of 9.0.0 at the time of the check", e, ok)
	}
	u.announce(offer, true, offer)
	if e, ok := next(); ok {
		t.Fatalf("a check finding the same version again told %+v, want nothing", e)
	}
	u.announce(offer, true, Offer{Checked: time.Now(), Failure: "The release archive could not be reached."})
	if e, ok := next(); ok {
		t.Fatalf("a failed check told %+v, want nothing", e)
	}
	current := Offer{Checked: time.Now(), Channel: "stable", Version: "9.0.0"}
	u.announce(offer, true, current)
	if e, ok := next(); !ok || e.Kind != None || e.Text != current.Said() {
		t.Fatalf("a check finding the offer gone told %+v, %v, want a none event saying %q", e, ok, current.Said())
	}
}
