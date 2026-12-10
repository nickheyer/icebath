package sessions

import "errors"

// LetGo releases open file handles and cached metadata across all registered stores so they reopen fresh files on next access.
func (r *Registry) LetGo() error {
	var errs []error
	for _, store := range r.Stores() {
		errs = append(errs, store.LetGo())
	}
	return errors.Join(errs...)
}
