//go:build !linux

package server

// Becomes no one: no process here starts from the container image of icebath, which is Linux alone, so the account is always the zero one
func (s *Server) Become(Account) error {
	return nil
}
