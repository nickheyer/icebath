package server

// StayRoot is the environment variable that leaves a root container process running as root instead of switching to the image user (for example, during docker exec).
const StayRoot = "ICEBATH_DOCKER_EXEC_AS_ROOT"

// Account describes the unprivileged container user that a root icebath process switches to before serving.
type Account struct {
	Name     string
	UID, GID int
	// Supplementary group IDs for the account.
	Groups []int
	// Home directory and login shell from /etc/passwd.
	Home, Shell string
	// Private XDG_RUNTIME_DIR path for the account, or empty if unset.
	Runtime string
}

// Named reports whether the account is configured.
func (a Account) Named() bool {
	return a.Name != ""
}

// Became returns the container user account this process switched to, or a zero Account if no switch occurred.
func (s *Server) Became() Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.became
}
