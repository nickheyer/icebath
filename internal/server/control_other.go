//go:build !windows

package server

// ownerFacts has no logon session or elevation boundary to probe outside Windows.
func ownerFacts(int) (own, owner session, ownElevated bool, ownerElevated *bool, ok bool) {
	return session{}, session{}, false, nil, false
}
