package server

// Variable that keeps a process started as root in the container image of icebath root, rather than becoming the account of the image,
// such as for one command run with docker exec
const StayRoot = "ICEBATH_DOCKER_EXEC_AS_ROOT"

// Who a process started as root in the container image of icebath becomes before it serves: the account of the image, as its start left it
type Account struct {
	Name     string
	UID, GID int
	// Groups it is a member of besides its own, by id
	Groups []int
	// Its home folder and login shell, as /etc/passwd of the image gives them
	Home, Shell string
	// Folder only it may use while it runs, its XDG_RUNTIME_DIR; empty for none
	Runtime string
}

// Whether the account is one, rather than the zero account of a process that becomes no one
func (a Account) Named() bool {
	return a.Name != ""
}

// Account this process became as it started as root in the container image, the zero one for a process that became no one
func (s *Server) Became() Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.became
}
