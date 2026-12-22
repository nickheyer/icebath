package update

// Announce runs what a finished check tells the followers, for the tests of package update_test.
func (u *Updater) Announce(before Offer, had bool, o Offer) {
	u.announce(before, had, o)
}
