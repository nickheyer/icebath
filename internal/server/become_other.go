//go:build !linux

package server

// Become is a no-op outside Linux container images.
func (s *Server) Become(Account) error {
	return nil
}
