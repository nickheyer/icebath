package sessions

import "errors"

// A store that keeps its sessions in files a restore of a backup may write over, such as a database file
type Restorable interface {
	// Lets go of the files it holds open and of what it found of them, opening the files then there on its next use
	LetGo() error
}

// Has every store that keeps files let go of them and of what it found of them, so each opens the files as a restore left them on its next
// use
func (r *Registry) LetGo() error {
	var errs []error
	for _, store := range r.Stores() {
		if restorable, ok := store.(Restorable); ok {
			errs = append(errs, restorable.LetGo())
		}
	}
	return errors.Join(errs...)
}
