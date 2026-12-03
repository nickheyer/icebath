package sessions

import "errors"

// Has every store let go of the files it holds and of what it found of them, so each opens the files a restore left on its next use
func (r *Registry) LetGo() error {
	var errs []error
	for _, store := range r.Stores() {
		errs = append(errs, store.LetGo())
	}
	return errors.Join(errs...)
}
